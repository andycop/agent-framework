package store

// Forks, groups and aux calls (schema version 2). The readers work on a
// read-only DB as well as a read-write one.

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
)

// Group is a set of runs forked from one point, shown as a grid.
type Group struct {
	ID        string
	CreatedAt time.Time
	Label     string
	// ParentRunID and ForkStep say where the group's runs were forked from;
	// empty and 0 when the group is not tied to one fork point.
	ParentRunID string
	ForkStep    int
	// SpecJSON is the request that produced the group (axes, repeats and so
	// on) as a JSON object; "{}" when empty.
	SpecJSON string
}

// CreateGroup inserts a group. An empty SpecJSON is stored as "{}".
func (s *DB) CreateGroup(ctx context.Context, g Group) error {
	if g.SpecJSON == "" {
		g.SpecJSON = "{}"
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO groups (id, created_at, label, parent_run_id, fork_step, spec_json)
		VALUES (?,?,?,?,?,?)`, g.ID, ts(g.CreatedAt), g.Label, nullStr(g.ParentRunID), nullZero(g.ForkStep), g.SpecJSON)
	return err
}

// GetGroup loads one group, returning ErrNotFound when it does not exist.
func (s *DB) GetGroup(ctx context.Context, id string) (Group, error) {
	gs, err := queryGroups(ctx, s.db, `WHERE id = ?`, id)
	if err != nil {
		return Group{}, err
	}
	if len(gs) == 0 {
		return Group{}, ErrNotFound
	}
	return gs[0], nil
}

// ListGroups returns every group, newest first.
func (s *DB) ListGroups(ctx context.Context) ([]Group, error) {
	return queryGroups(ctx, s.db, `ORDER BY created_at DESC, id DESC`)
}

func queryGroups(ctx context.Context, q querier, tail string, args ...any) ([]Group, error) {
	return selectGroups(ctx, q, "spec_json", tail, args...)
}

func selectGroups(ctx context.Context, q querier, spec, tail string, args ...any) ([]Group, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, created_at, label, COALESCE(parent_run_id,''), COALESCE(fork_step,0), `+spec+`
		FROM groups `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		var created string
		if err := scan(ctx, rows, &g.ID, &created, &g.Label, &g.ParentRunID, &g.ForkStep, &g.SpecJSON); err != nil {
			return nil, err
		}
		g.CreatedAt = parseTS(created)
		out = append(out, g)
	}
	return out, rows.Err()
}

// GroupRuns returns the runs in a group, oldest first, as summaries with the
// task clipped to taskChars characters. An unknown group has no runs.
func (s *DB) GroupRuns(ctx context.Context, groupID string, taskChars int) ([]RunSummary, error) {
	return summaries(ctx, s.db, taskChars, `WHERE r.group_id = ? ORDER BY r.started_at, r.id`, groupID)
}

// RunChildren returns the runs forked directly from runID, oldest first, as
// summaries with the task clipped to taskChars characters.
func (s *DB) RunChildren(ctx context.Context, runID string, taskChars int) ([]RunSummary, error) {
	return summaries(ctx, s.db, taskChars, `WHERE r.parent_run_id = ? ORDER BY r.started_at, r.id`, runID)
}

// maxLineage bounds RunLineage, so a cycle in hand-edited data cannot loop.
const maxLineage = 1000

// RunLineage returns runID and its ancestors, root first and runID last. It
// returns ErrNotFound for an unknown run. A parent id that names no stored
// run ends the chain there.
func (s *DB) RunLineage(ctx context.Context, runID string) ([]Run, error) {
	return lineage(runID, func(id string) ([]Run, error) { return s.queryRuns(ctx, `WHERE id = ?`, id) })
}

func lineage(runID string, find func(id string) ([]Run, error)) ([]Run, error) {
	var out []Run
	seen := map[string]bool{}
	for id := runID; id != "" && len(out) < maxLineage && !seen[id]; {
		seen[id] = true
		runs, err := find(id)
		if err != nil {
			return nil, err
		}
		if len(runs) == 0 {
			if id == runID {
				return nil, ErrNotFound
			}
			break
		}
		out = append(out, runs[0])
		id = runs[0].ParentRunID
	}
	slices.Reverse(out)
	return out, nil
}

// AuxCall is a model call made on a run's behalf that is not a turn of its
// conversation, for example a policy summarising rows.
type AuxCall struct {
	RunID string
	// Seq numbers the run's aux calls from 1.
	Seq int
	// Step is the model request the call was made for (the policy was
	// deciding that request's view).
	Step      int
	Purpose   string
	Model     string
	StartedAt time.Time
	Latency   time.Duration
	// Reported token counts; nil when the provider did not report usage.
	InputTokens  *int
	OutputTokens *int
	Error        string
}

// RecordAuxCall inserts one aux call.
func (s *DB) RecordAuxCall(ctx context.Context, a AuxCall) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO aux_calls
		(run_id, seq, step, purpose, model, started_at, latency_ms, input_tokens, output_tokens, error)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		a.RunID, a.Seq, a.Step, a.Purpose, a.Model, ts(a.StartedAt), a.Latency.Milliseconds(),
		nullInt(a.InputTokens), nullInt(a.OutputTokens), a.Error)
	return err
}

// RunAuxCalls returns up to limit aux calls of a run in seq order (limit 0
// means 2000). truncated reports that the run has more.
func (s *DB) RunAuxCalls(ctx context.Context, runID string, limit int) (out []AuxCall, truncated bool, err error) {
	if limit <= 0 {
		limit = 2000
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, step, purpose, model, started_at, latency_ms, input_tokens, output_tokens, error
		FROM aux_calls WHERE run_id = ? ORDER BY seq LIMIT ?`, runID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		a := AuxCall{RunID: runID}
		var started string
		var latency int64
		var in, outT sql.NullInt64
		if err := scan(ctx, rows, &a.Seq, &a.Step, &a.Purpose, &a.Model, &started, &latency, &in, &outT, &a.Error); err != nil {
			return nil, false, err
		}
		a.StartedAt, a.Latency = parseTS(started), time.Duration(latency)*time.Millisecond
		a.InputTokens, a.OutputTokens = intPtr(in), intPtr(outT)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// Usage is what some runs recorded of one model: their calls, the policies'
// own included, and the tokens. Input is the estimate for a call that
// reported none.
type Usage struct {
	Endpoint     string // host and port, as Run.Endpoint
	Model        string
	Calls        int
	InputTokens  int
	OutputTokens int
}

// RunsUsage returns the usage of each run by model, keyed by run id.
func (s *DB) RunsUsage(ctx context.Context, runIDs []string) (map[string][]Usage, error) {
	return s.usage(ctx, "id", runIDs)
}

// SessionsUsage returns the usage of each session's runs by model, keyed by
// session id.
func (s *DB) SessionsUsage(ctx context.Context, sessionIDs []string) (map[string][]Usage, error) {
	return s.usage(ctx, "session_id", sessionIDs)
}

func (s *DB) usage(ctx context.Context, col string, ids []string) (map[string][]Usage, error) {
	out := map[string][]Usage{}
	for len(ids) > 0 {
		part := ids[:min(len(ids), 400)]
		ids = ids[len(part):]
		in := "(?" + strings.Repeat(",?", len(part)-1) + ")"
		var args []any
		for range 2 {
			for _, id := range part {
				args = append(args, id)
			}
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT r.`+col+`, r.endpoint, r.model, count(*), `+sumOf("COALESCE(c.input_tokens, c.est_view_tokens, 0)")+`, `+sumOf("COALESCE(c.output_tokens, 0)")+`
			FROM runs r JOIN calls c ON c.run_id = r.id WHERE r.`+col+` IN `+in+` GROUP BY 1, 2, 3
			UNION ALL
			SELECT r.`+col+`, r.endpoint, a.model, count(*), `+sumOf("COALESCE(a.input_tokens, 0)")+`, `+sumOf("COALESCE(a.output_tokens, 0)")+`
			FROM runs r JOIN aux_calls a ON a.run_id = r.id WHERE r.`+col+` IN `+in+` GROUP BY 1, 2, 3`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var u Usage
			if err := scan(ctx, rows, &id, &u.Endpoint, &u.Model, &u.Calls, &u.InputTokens, &u.OutputTokens); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = append(out[id], u)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GroupEdit is a context edit a fork group used (see package fork's Edit).
type GroupEdit struct {
	GroupID string
	// SHA256 is the hex digest of JSON, which is the edit file's bytes.
	SHA256 string
	Name   string
	Note   string
	JSON   string
}

// RecordGroupEdit stores an edit used by a group; recording the same edit
// twice for a group (joining it again) is not an error.
func (s *DB) RecordGroupEdit(ctx context.Context, e GroupEdit) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO group_edits (group_id, sha256, name, note, edit_json) VALUES (?,?,?,?,?)`,
		e.GroupID, e.SHA256, e.Name, e.Note, e.JSON)
	return err
}

// GroupEdits returns the edits a group used, by name.
func (s *DB) GroupEdits(ctx context.Context, groupID string) ([]GroupEdit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT group_id, sha256, name, note, edit_json FROM group_edits WHERE group_id = ? ORDER BY name, sha256`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupEdit
	for rows.Next() {
		var e GroupEdit
		if err := scan(ctx, rows, &e.GroupID, &e.SHA256, &e.Name, &e.Note, &e.JSON); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
