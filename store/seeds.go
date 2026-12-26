package store

// Seeded copies: a new draft that starts with a snapshot of another
// session's board, for experiments (copy a session that mapped a repo,
// change one thing, run both). The snapshot is a copy: the source is only
// read, and nothing links the two afterwards.
//
// What is carried: every finding (its id, text, refs and retraction kept)
// and every finished task (done, failed, dropped, invalidated: id, title,
// result and status kept, as history nothing can claim; goal 0). Tasks
// still open, claimed or waiting are the source's live work and are not
// carried. Carried rows record the session they were made in (origin),
// kept through copies of copies. The copy's own ids continue after the
// source's highest task and finding ids (the floors), so an id never names
// two different things across the pair.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// EventSessionSeeded records on a seeded copy what it was seeded from;
// data: source, source_seq, findings, tasks, goals, by, person_said?.
const EventSessionSeeded = "session_seeded"

// SeedGoal is one of the source's goals as a seeded copy records it.
type SeedGoal struct {
	N       int    `json:"n"`
	Text    string `json:"text"`
	Outcome string `json:"outcome"`
	Answer  string `json:"answer"`
	// Report is the goal's last report, when it had no answer (clipped).
	Report string `json:"report,omitempty"`
}

// Seed is where a seeded copy came from: the source, the fork point (the
// source's last event seq and the time) and what was carried.
type Seed struct {
	SessionID  string
	Source     string
	SourceSeq  int64
	At         time.Time
	Findings   int
	Tasks      int
	Goals      []SeedGoal
	By         string
	PersonSaid string
}

// MaxSeedAnswer caps each goal answer a seed records.
const MaxSeedAnswer = 4000

// seedFloor is the highest id number a seeded copy's source used in table
// (tasks or findings), 0 for a session that is not a seeded copy.
func seedFloor(ctx context.Context, q querier, table, sessionID string) (int, error) {
	col := "task_floor"
	if table == "findings" {
		col = "finding_floor"
	}
	var n int
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT `+col+` FROM session_seeds WHERE session_id = ?`, sessionID), &n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// maxIDNumber is the highest number after prefix among a session's ids in
// table.
func maxIDNumber(ctx context.Context, q querier, table, prefix, sessionID string) (int, error) {
	id, err := nextID(ctx, q, table, prefix, sessionID)
	if err != nil {
		return 0, err
	}
	var n int
	fmt.Sscanf(strings.TrimPrefix(id, prefix), "%d", &n)
	return n - 1, nil
}

// CreateSeededSession creates sess (a draft) and, in the same
// transaction, carries the source's board into it as it stands: its
// findings and finished tasks, with the source's last event seq as the
// fork point. goals are the source's goals with their answers (worked out
// by the caller from the events). The source is only read. It fails with
// ErrNotFound for an unknown source and ErrDraft for a source that is a
// draft (it has no board).
func (s *DB) CreateSeededSession(ctx context.Context, sess Session, source string, goals []SeedGoal, by, personSaid string, a Actor, extra ...Event) (Seed, error) {
	sess, err := prepareSession(sess)
	if err != nil {
		return Seed{}, err
	}
	if !sess.Draft {
		return Seed{}, errors.New("store: a seeded copy is a draft")
	}
	for i := range goals {
		goals[i].Answer = clipStr(goals[i].Answer, MaxSeedAnswer)
		goals[i].Text = clipStr(goals[i].Text, MaxGoalText)
	}
	if goals == nil {
		goals = []SeedGoal{}
	}
	seed := Seed{SessionID: sess.ID, Source: source, At: time.Now(), Goals: goals,
		By: clipStr(by, MaxDecisionBy), PersonSaid: clipStr(strings.TrimSpace(personSaid), MaxGoalText)}
	err = s.writeTx(ctx, func(q execQuerier) error {
		src, err := querySessions(ctx, q, `WHERE id = ?`, source)
		if err != nil {
			return err
		}
		if len(src) == 0 {
			return refuse(ErrNotFound, "There is no session %s.", source)
		}
		if src[0].Draft {
			return refuse(ErrDraft, "Session %s is a draft that has not run: it has no board to carry. Copy it without the board.", source)
		}
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?`, source), &seed.SourceSeq); err != nil {
			return err
		}
		taskFloor, err := maxIDNumber(ctx, q, "tasks", "T", source)
		if err != nil {
			return err
		}
		findingFloor, err := maxIDNumber(ctx, q, "findings", "F", source)
		if err != nil {
			return err
		}
		if err := createSession(ctx, q, sess, a, extra...); err != nil {
			return err
		}
		res, err := q.ExecContext(ctx, `INSERT INTO findings (session_id, id, task_id, author, text, created_at, refs_json,
				retracted_at, retract_reason, retracted_by, origin, headline)
			SELECT ?1, id, task_id, author, text, created_at, refs_json, retracted_at, retract_reason, retracted_by,
				CASE WHEN origin = '' THEN ?2 ELSE origin END, headline
			FROM findings WHERE session_id = ?2 ORDER BY rowid`, sess.ID, source)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		seed.Findings = int(n)
		res, err = q.ExecContext(ctx, `INSERT INTO tasks (session_id, id, parent_task_id, title, detail, status, created_by, claimed_by,
				created_at, claimed_at, done_at, result, replaces, replaced_by, invalid_reason, invalid_by, goal, origin,
				calls, calls_allocated, calls_used, scope, uses_json, used_json)
			SELECT ?1, id, parent_task_id, title, detail, status, created_by, claimed_by, created_at, claimed_at, done_at, result,
				replaces, replaced_by, invalid_reason, invalid_by, 0, CASE WHEN origin = '' THEN ?2 ELSE origin END,
				calls, calls_allocated, calls_used, scope, uses_json, used_json
			FROM tasks WHERE session_id = ?2 AND status IN (?3, ?4, ?5, ?6) ORDER BY rowid`,
			sess.ID, source, TaskDone, TaskFailed, TaskDropped, TaskInvalidated)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		seed.Tasks = int(n)
		gj, err := json.Marshal(goals)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO session_seeds (session_id, source, source_seq, at, findings, tasks, goals_json,
				set_by, person_said, task_floor, finding_floor) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			sess.ID, source, seed.SourceSeq, ts(seed.At), seed.Findings, seed.Tasks, string(gj), seed.By, seed.PersonSaid,
			taskFloor, findingFloor); err != nil {
			return err
		}
		data := map[string]any{"source": source, "source_seq": seed.SourceSeq, "findings": seed.Findings, "tasks": seed.Tasks,
			"goals": len(goals), "by": seed.By}
		if seed.PersonSaid != "" {
			data["person_said"] = seed.PersonSaid
		}
		return appendActorEvent(ctx, q, sess.ID, a, EventSessionSeeded, data)
	})
	if err != nil {
		return Seed{}, err
	}
	return seed, nil
}

// SessionSeed returns where a seeded copy came from; ok is false for a
// session that is not one.
func (s *DB) SessionSeed(ctx context.Context, id string) (Seed, bool, error) {
	return sessionSeed(ctx, s.db, id)
}

func sessionSeed(ctx context.Context, q querier, id string) (Seed, bool, error) {
	sd := Seed{SessionID: id}
	var at, goals string
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT source, source_seq, at, findings, tasks, goals_json, set_by, person_said
		FROM session_seeds WHERE session_id = ?`, id), &sd.Source, &sd.SourceSeq, &at, &sd.Findings, &sd.Tasks, &goals, &sd.By, &sd.PersonSaid)
	if errors.Is(err, sql.ErrNoRows) {
		return Seed{}, false, nil
	}
	if err != nil {
		return Seed{}, false, err
	}
	sd.At = parseTS(at)
	if json.Unmarshal([]byte(goals), &sd.Goals) != nil || sd.Goals == nil {
		sd.Goals = []SeedGoal{}
	}
	return sd, true, nil
}
