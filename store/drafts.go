package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Draft session events.
const (
	// EventDraftChanged records a change to a draft's goal or settings,
	// with the keys changed and who changed them.
	EventDraftChanged = "draft_changed"
	// EventDraftRun records that the person ran a draft: from then on it
	// is an ordinary session waiting for its runner.
	EventDraftRun = "draft_run"
)

// ErrDraft is wrapped when something that needs a session that was run
// (a runner starting it) meets a draft.
var ErrDraft = errors.New("store: the session is a draft: nothing runs until the person runs it")

// ErrNotDraft is wrapped when a change only a draft allows (its settings,
// running it, deleting it) meets a session that is not a draft.
var ErrNotDraft = errors.New("store: the session is not a draft")

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// draftOpen loads a session inside a write transaction and fails unless it
// is a draft that has not ended.
func draftOpen(ctx context.Context, q querier, id string) (Session, error) {
	sess, err := sessionOpen(ctx, q, id)
	if err != nil {
		return sess, err
	}
	if !sess.Draft {
		return sess, fmt.Errorf("%w: session %s has been run; its settings are as it started", ErrNotDraft, id)
	}
	return sess, nil
}

// UpdateDraft replaces a draft's goal, configuration and brief (the caller
// has validated them), recording a draft_changed event with the keys
// changed and setBy. It fails with ErrNotDraft once the session was run.
func (s *DB) UpdateDraft(ctx context.Context, id, goal, configJSON, briefJSON, setBy string, changed []string, a Actor) error {
	goal = strings.TrimSpace(goal)
	switch {
	case goal == "":
		return errors.New("store: a session needs a goal")
	case !json.Valid([]byte(configJSON)):
		return errors.New("store: the session config is not valid JSON")
	case briefJSON != "" && (len(briefJSON) > MaxBriefJSON || !json.Valid([]byte(briefJSON))):
		return errors.New("store: the session brief is not valid JSON or is too long")
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		if _, err := draftOpen(ctx, q, id); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET goal = ?, config_json = ? WHERE id = ?`, goal, configJSON, id); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE session_goals SET goal = ? WHERE session_id = ? AND n = 1`, goal, id); err != nil {
			return err
		}
		if briefJSON != "" {
			if _, err := q.ExecContext(ctx, `INSERT INTO session_briefs (session_id, created_at, set_by, brief_json) VALUES (?,?,?,?)
				ON CONFLICT(session_id) DO UPDATE SET set_by = excluded.set_by, brief_json = excluded.brief_json`,
				id, ts(time.Now()), clipStr(setBy, MaxDecisionBy), briefJSON); err != nil {
				return err
			}
		}
		if changed == nil {
			changed = []string{}
		}
		return appendActorEvent(ctx, q, id, a, EventDraftChanged, map[string]any{"keys": changed, "by": clipStr(setBy, MaxDecisionBy)})
	})
}

// RunDraft turns a draft into a session waiting for its runner: the
// draft mark is cleared, its start time becomes now (when it was run, not
// prepared), and a draft_run event records by. It fails with ErrNotDraft
// for a session that is not a draft (run already, or never one).
func (s *DB) RunDraft(ctx context.Context, id, by string, a Actor) error {
	return s.runDraft(ctx, id, nil, by, a)
}

// ErrDraftChanged is wrapped when a draft no longer has the settings it was
// to be run with.
var ErrDraftChanged = errors.New("store: the draft's settings were changed meanwhile; run it again")

// RunDraftAs is RunDraft for a draft that still has these settings: whoever
// reserved money for them must not run others. It fails with ErrDraftChanged
// when they have changed.
func (s *DB) RunDraftAs(ctx context.Context, id, configJSON, by string, a Actor) error {
	return s.runDraft(ctx, id, &configJSON, by, a)
}

func (s *DB) runDraft(ctx context.Context, id string, config *string, by string, a Actor) error {
	return s.writeTx(ctx, func(q execQuerier) error {
		sess, err := draftOpen(ctx, q, id)
		if err != nil {
			return err
		}
		if config != nil && sess.ConfigJSON != *config {
			return fmt.Errorf("%w (session %s)", ErrDraftChanged, id)
		}
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET draft = 0, started_at = ? WHERE id = ?`, ts(time.Now()), id); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventDraftRun, map[string]any{"by": clipStr(by, MaxDecisionBy)})
	})
}

// DeleteDraft deletes a draft that was never run: the session, its brief
// and its own events. Events of type keep (the chat turn's record that it
// created the session) stay, with their data replaced by
// {"session_id", "session_deleted": true, "by"}, so the conversation knows
// the draft existed and was deleted, without its content. It fails with
// ErrNotDraft for a session that is not a draft.
func (s *DB) DeleteDraft(ctx context.Context, id, by, keep string) error {
	return s.writeTx(ctx, func(q execQuerier) error {
		if _, err := draftOpen(ctx, q, id); err != nil {
			return err
		}
		var started int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id = ? AND type = ?`, id, EventSessionStarted), &started); err != nil {
			return err
		}
		if started > 0 {
			return fmt.Errorf("%w: session %s was started by a runner", ErrNotDraft, id)
		}
		data, _ := json.Marshal(map[string]any{"session_id": id, "session_deleted": true, "by": clipStr(by, MaxDecisionBy), "deleted_at": ts(time.Now())})
		if _, err := q.ExecContext(ctx, `UPDATE events SET data_json = ? WHERE session_id = ? AND type = ?`, string(data), id, keep); err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM events WHERE session_id = ?1 AND type <> ?2`,
			`DELETE FROM board_decisions WHERE session_id = ?1`,
			`DELETE FROM assessments WHERE session_id = ?1`,
			`DELETE FROM findings WHERE session_id = ?1`,
			`DELETE FROM tasks WHERE session_id = ?1`,
			`DELETE FROM session_briefs WHERE session_id = ?1`,
			`DELETE FROM session_goals WHERE session_id = ?1`,
			`DELETE FROM session_reports WHERE session_id = ?1`,
			`DELETE FROM session_seeds WHERE session_id = ?1`,
			`DELETE FROM sessions WHERE id = ?1`,
		} {
			if _, err := q.ExecContext(ctx, stmt, id, keep); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeletedDraft reports whether id names a draft that was deleted, from the
// events of type keep DeleteDraft left behind, who deleted it and when.
func (s *DB) DeletedDraft(ctx context.Context, id, keep string) (bool, string, time.Time, error) {
	var data string
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT data_json FROM events WHERE session_id = ? AND type = ? ORDER BY seq DESC LIMIT 1`, id, keep), &data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", time.Time{}, nil
	}
	if err != nil {
		return false, "", time.Time{}, err
	}
	var d struct {
		Deleted bool   `json:"session_deleted"`
		By      string `json:"by"`
		At      string `json:"deleted_at"`
	}
	json.Unmarshal([]byte(data), &d)
	var at time.Time
	if d.At != "" {
		at = parseTS(d.At)
	}
	return d.Deleted, d.By, at, nil
}

// DraftsByIDs counts, among ids, the sessions that are drafts not yet run.
func (s *DB) DraftsByIDs(ctx context.Context, ids []string) (int, error) {
	n := 0
	for _, id := range ids {
		var d int
		err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT draft FROM sessions WHERE id = ?`, id), &d)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		n += d
	}
	return n, nil
}

// Agent call states (agent_calls).
const (
	CallIdle   = ""        // its run is not calling the model
	CallQueued = "queued"  // waiting for a model-call slot (max_concurrent_calls)
	CallIn     = "in_call" // a model call is in flight
)

// AgentCall is one agent's model-call state.
type AgentCall struct {
	Agent string
	RunID string
	State string
	Since time.Time
}

// SetAgentCall records an agent's model-call state in its run. It is not an
// event: the row is overwritten at each change.
func (s *DB) SetAgentCall(ctx context.Context, sessionID, agent, runID, state string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_calls (session_id, agent, run_id, state, since) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (session_id, agent) DO UPDATE SET run_id = excluded.run_id, state = excluded.state, since = excluded.since`,
		sessionID, agent, runID, state, ts(time.Now()))
	return err
}

// AgentCalls returns a session's agent call states by agent name.
func (s *DB) AgentCalls(ctx context.Context, sessionID string) (map[string]AgentCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, run_id, state, since FROM agent_calls WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AgentCall{}
	for rows.Next() {
		var c AgentCall
		var since string
		if err := scan(ctx, rows, &c.Agent, &c.RunID, &c.State, &since); err != nil {
			return nil, err
		}
		c.Since = parseTS(since)
		out[c.Agent] = c
	}
	return out, rows.Err()
}
