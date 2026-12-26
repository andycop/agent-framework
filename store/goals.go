package store

// Follow-on goals: a session holds an ordered list of goals on one board.
// Goal 1 is the goal it was created with (sessions.goal). A follow-on goal
// is added to a session that was run (running, parked or ended, whatever
// its outcome) and waits until the person runs it; then it is worked on the
// same board, with the tasks and findings of the earlier goals still there.
// One goal runs at a time. Each goal keeps its own outcome and answer: a
// goal's row is written once when it ends and never again.
//
// The session's ended_at and outcome follow its latest goal: starting a
// follow-on goal reopens the session (ended_at and outcome cleared) and
// ending that goal ends it again.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Goal events.
const (
	// EventGoalAdded: a follow-on goal was added; data: goal (its number),
	// text, by, person_said (when an agent added it on the person's behalf).
	EventGoalAdded = "goal_added"
	// EventGoalDeleted: a goal not yet run was deleted; data: goal, by.
	EventGoalDeleted = "goal_deleted"
	// EventGoalStarted: a follow-on goal started; data: goal, text, by.
	// Goal 1 starts with session_started and has no goal_started.
	EventGoalStarted = "goal_started"
	// EventGoalEnded: a goal ended; data: goal, outcome, detail. Written
	// just before session_ended at the end of every goal, goal 1
	// included, so every goal's end has the same marker.
	EventGoalEnded = "goal_ended"
)

// Caps on a session's goals.
const (
	// MaxGoals caps the goals one session may hold, deleted ones not
	// counted.
	MaxGoals = 10
	// MaxUnrunGoals caps the goals added and not yet run.
	MaxUnrunGoals = 3
	// MaxGoalText caps a goal's text, in bytes.
	MaxGoalText = 4000
)

// Goal errors.
var (
	// ErrGoalCap is wrapped when adding a goal would pass MaxGoals or
	// MaxUnrunGoals.
	ErrGoalCap = errors.New("store: the session has as many goals as it may hold")
	// ErrGoalStarted is wrapped when deleting a goal that has started
	// (goal 1 always has, in this sense: it cannot be deleted).
	ErrGoalStarted = errors.New("store: the goal has started; only a goal not yet run can be deleted")
	// ErrNoReadyGoal is wrapped by StartNextGoal when there is no goal to
	// start: none was added, or the current goal has not ended.
	ErrNoReadyGoal = errors.New("store: the session has no goal ready to run")
)

// goalError is a goal refusal: its text is one plain sentence for the
// person (no package prefix), and errors.Is matches its kind (ErrGoalCap,
// ErrGoalStarted, ErrNoReadyGoal, ErrDraft, ErrNotFound).
type goalError struct {
	kind error
	msg  string
}

func (e *goalError) Error() string        { return e.msg }
func (e *goalError) Is(target error) bool { return target == e.kind }

func refuse(kind error, format string, args ...any) error {
	return &goalError{kind: kind, msg: fmt.Sprintf(format, args...)}
}

// GoalRefusalCode is the API code of a goal refusal: goal_cap,
// goal_started, not_ready, draft or not_found; "" for any other error.
func GoalRefusalCode(err error) string {
	switch {
	case errors.Is(err, ErrGoalCap):
		return "goal_cap"
	case errors.Is(err, ErrGoalStarted):
		return "goal_started"
	case errors.Is(err, ErrNoReadyGoal):
		return "not_ready"
	case errors.Is(err, ErrDraft):
		return "draft"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	}
	return ""
}

// Goal states, as the viewer and the CLI show them.
const (
	GoalDone    = "done"    // it ended (any outcome)
	GoalRunning = "running" // the current goal of a session that has not ended
	GoalReady   = "ready"   // not run yet, and the current goal has ended: it can be run
	GoalWaiting = "waiting" // not run yet, and the current goal is still going
)

// Goal is one goal of a session.
type Goal struct {
	SessionID  string
	N          int
	Text       string
	AddedBy    string
	PersonSaid string
	AddedAt    time.Time
	StartedAt  time.Time // zero until it starts (goal 1: until a runner takes the session)
	EndedAt    time.Time // zero until it ends
	Outcome    string
	Detail     string
	// StartSeq is the seq of the goal's goal_started event (0 for goal 1):
	// events after it belong to this goal or later ones.
	StartSeq int64
	// Tasks counts the tasks added while this goal was current.
	Tasks int
	// State is GoalDone, GoalRunning, GoalReady or GoalWaiting.
	State string
	// Answer is the answer the goal ended with. The store does not read
	// it: the board package fills it from the events (board.GoalAnswers).
	Answer string
	// AnswerUses are the findings it rests on (uses.go), filled with it; nil
	// when not said.
	AnswerUses []string
	// LastProposed is the planner's last finish_goal summary for this
	// goal, whatever its outcome (filled by board.WithGoalAnswers): for a
	// goal not approved, the answer the reviewer last rejected.
	LastProposed string
	// LastRejection is the reviewer's last reason for rejecting this
	// goal's answer, whatever its outcome (filled by board.WithGoalAnswers).
	LastRejection string
	// Report is the goal's current report (the latest version, reports.go),
	// with its version number and when it was written; 0 and zero when the
	// planner wrote none.
	Report        string
	ReportVersion int
	ReportUpdated time.Time
	ReportUses    []string // the findings it rests on (uses.go)
}

// Started reports whether the goal has started.
func (g Goal) Started() bool { return g.N == 1 || !g.StartedAt.IsZero() }

// currentGoalSQL selects the current goal's number of session ?1: the
// highest goal that has started (goal 1 counts as started).
const currentGoalSQL = `(SELECT COALESCE(MAX(n), 1) FROM session_goals
	WHERE session_id = ?1 AND deleted_at IS NULL AND (n = 1 OR started_at IS NOT NULL))`

// goalStartSQL selects the seq of session ?1's latest goal_started event
// (0 when none): where the current goal's events begin.
const goalStartSQL = `(SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?1 AND type = '` + EventGoalStarted + `')`

func currentGoalN(ctx context.Context, q querier, id string) (int, error) {
	var n int
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT `+currentGoalSQL, id), &n)
	return n, err
}

const goalCols = `session_id, n, goal, added_by, person_said, added_at, COALESCE(started_at,''), COALESCE(ended_at,''),
	outcome, detail, start_seq,
	(SELECT count(*) FROM tasks t WHERE t.session_id = session_goals.session_id AND t.goal = session_goals.n)`

func queryGoals(ctx context.Context, q querier, tail string, args ...any) ([]Goal, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+goalCols+` FROM session_goals `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Goal
	for rows.Next() {
		var g Goal
		var added, started, ended string
		if err := scan(ctx, rows, &g.SessionID, &g.N, &g.Text, &g.AddedBy, &g.PersonSaid, &added, &started, &ended,
			&g.Outcome, &g.Detail, &g.StartSeq, &g.Tasks); err != nil {
			return nil, err
		}
		g.AddedAt = parseTS(added)
		if started != "" {
			g.StartedAt = parseTS(started)
		}
		if ended != "" {
			g.EndedAt = parseTS(ended)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// goalStates sets each goal's State, given whether the session has ended.
func goalStates(gs []Goal, sessionEnded bool) {
	cur := 1
	for _, g := range gs {
		if g.Started() && g.N > cur {
			cur = g.N
		}
	}
	for i := range gs {
		g := &gs[i]
		switch {
		case !g.EndedAt.IsZero():
			g.State = GoalDone
		case g.N == cur:
			if sessionEnded {
				g.State = GoalDone // an old session ended before goals were recorded
			} else {
				g.State = GoalRunning
			}
		case sessionEnded:
			g.State = GoalReady
		default:
			g.State = GoalWaiting
		}
	}
}

// sessionGoals reads a session's goals (deleted ones left out), oldest
// first, with their states. A session with no goal rows (written by a
// build before goals) reads as having its goal as goal 1.
func sessionGoals(ctx context.Context, q querier, sess Session) ([]Goal, error) {
	gs, err := queryGoals(ctx, q, `WHERE session_id = ? AND deleted_at IS NULL ORDER BY n`, sess.ID)
	if err != nil {
		return nil, err
	}
	if len(gs) == 0 {
		gs = []Goal{{SessionID: sess.ID, N: 1, Text: sess.Goal, AddedAt: sess.StartedAt, EndedAt: sess.EndedAt, Outcome: sess.Outcome}}
	}
	goalStates(gs, !sess.EndedAt.IsZero())
	if err := goalReports(ctx, q, sess.ID, gs); err != nil {
		return nil, err
	}
	return gs, nil
}

// SessionGoals returns a session's goals, oldest first, with their states
// and task counts. ErrNotFound for an unknown session.
func (s *DB) SessionGoals(ctx context.Context, id string) ([]Goal, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // read only
	ss, err := querySessions(ctx, tx, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(ss) == 0 {
		return nil, refuse(ErrNotFound, "There is no session %s.", id)
	}
	return sessionGoals(ctx, tx, ss[0])
}

// CurrentGoal returns the session's current goal: the latest that has
// started, or goal 1.
func (s *DB) CurrentGoal(ctx context.Context, id string) (Goal, error) {
	gs, err := s.SessionGoals(ctx, id)
	if err != nil {
		return Goal{}, err
	}
	cur := gs[0]
	for _, g := range gs {
		if g.Started() {
			cur = g
		}
	}
	return cur, nil
}

// insertGoalOne records a new session's goal as goal 1 (CreateSession).
func insertGoalOne(ctx context.Context, q execQuerier, sess Session) error {
	_, err := q.ExecContext(ctx, `INSERT INTO session_goals (session_id, n, goal, added_by, added_at) VALUES (?, 1, ?, ?, ?)`,
		sess.ID, sess.Goal, clipStr(sess.StartedBy, MaxDecisionBy), ts(sess.StartedAt))
	return err
}

// endCurrentGoal records the current goal's end (FinishSession,
// EndSession), inside their transaction, with its goal_ended event.
func endCurrentGoal(ctx context.Context, q execQuerier, id, outcome, detail string, at time.Time, a Actor) error {
	n, err := currentGoalN(ctx, q, id)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE session_goals SET ended_at = ?, outcome = ?, detail = ?
		WHERE session_id = ? AND n = ? AND ended_at IS NULL`, ts(at), outcome, clipStr(detail, MaxGoalText), id, n); err != nil {
		return err
	}
	return appendActorEvent(ctx, q, id, a, EventGoalEnded, map[string]any{"goal": n, "outcome": outcome, "detail": detail})
}

// AddGoal adds a follow-on goal to a session that was run (running, parked
// or ended). It does not start: it is ready once the current goal has
// ended, and runs when the person runs it (StartNextGoal). by says who
// added it; personSaid, when an agent added it on the person's behalf,
// what the person said. It fails with ErrDraft for a draft, ErrGoalCap past
// MaxGoals or MaxUnrunGoals, and ErrNotFound for an unknown session.
func (s *DB) AddGoal(ctx context.Context, id, text, by, personSaid string, a Actor) (Goal, error) {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return Goal{}, errors.New("The goal is empty: write what the team should do next.")
	case len(text) > MaxGoalText:
		return Goal{}, fmt.Errorf("A goal is at most %d characters.", MaxGoalText)
	}
	var g Goal
	err := s.writeTx(ctx, func(q execQuerier) error {
		ss, err := querySessions(ctx, q, `WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if len(ss) == 0 {
			return refuse(ErrNotFound, "There is no session %s.", id)
		}
		if ss[0].Draft {
			return refuse(ErrDraft, "Session %s is a draft: change its goal in its settings, or run it first.", id)
		}
		gs, err := sessionGoals(ctx, q, ss[0])
		if err != nil {
			return err
		}
		unrun := 0
		for _, g := range gs {
			if !g.Started() {
				unrun++
			}
		}
		switch {
		case len(gs) >= MaxGoals:
			return refuse(ErrGoalCap, "A session holds at most %d goals; start a new session for more.", MaxGoals)
		case unrun >= MaxUnrunGoals:
			return refuse(ErrGoalCap, "At most %d goals may wait to be run; run or delete one first.", MaxUnrunGoals)
		}
		var hasRows int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM session_goals WHERE session_id = ?`, id), &hasRows); err != nil {
			return err
		}
		if hasRows == 0 {
			// A session from before goals were recorded: write its goal 1.
			one := ss[0]
			if _, err := q.ExecContext(ctx, `INSERT INTO session_goals (session_id, n, goal, added_at, started_at, ended_at, outcome)
				VALUES (?, 1, ?, ?, ?, ?, ?)`, id, one.Goal, ts(one.StartedAt), ts(one.StartedAt), nullTime(one.EndedAt), one.Outcome); err != nil {
				return err
			}
		}
		var n int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM session_goals WHERE session_id = ?`, id), &n); err != nil {
			return err
		}
		by, personSaid = clipStr(by, MaxDecisionBy), clipStr(strings.TrimSpace(personSaid), MaxGoalText)
		now := time.Now()
		if _, err := q.ExecContext(ctx, `INSERT INTO session_goals (session_id, n, goal, added_by, person_said, added_at) VALUES (?,?,?,?,?,?)`,
			id, n, text, by, personSaid, ts(now)); err != nil {
			return err
		}
		data := map[string]any{"goal": n, "text": text, "by": by}
		if personSaid != "" {
			data["person_said"] = personSaid
		}
		if err := appendActorEvent(ctx, q, id, a, EventGoalAdded, data); err != nil {
			return err
		}
		g = Goal{SessionID: id, N: n, Text: text, AddedBy: by, PersonSaid: personSaid, AddedAt: now, State: GoalWaiting}
		if !ss[0].EndedAt.IsZero() {
			g.State = GoalReady
		}
		return nil
	})
	return g, err
}

// DeleteGoal deletes a goal not yet run. Its number is not reused. It
// fails with ErrGoalStarted for a goal that has started (goal 1 always
// has) and ErrNotFound for an unknown session or goal.
func (s *DB) DeleteGoal(ctx context.Context, id string, n int, by string, a Actor) error {
	if n == 1 {
		return refuse(ErrGoalStarted, "Goal 1 is the session's own goal; it cannot be deleted.")
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		gs, err := queryGoals(ctx, q, `WHERE session_id = ? AND n = ? AND deleted_at IS NULL`, id, n)
		if err != nil {
			return err
		}
		if len(gs) == 0 {
			return refuse(ErrNotFound, "Session %s has no goal %d.", id, n)
		}
		if gs[0].Started() {
			return refuse(ErrGoalStarted, "Goal %d has run or is running; only a goal not yet run can be deleted.", n)
		}
		if _, err := q.ExecContext(ctx, `UPDATE session_goals SET deleted_at = ? WHERE session_id = ? AND n = ?`, ts(time.Now()), id, n); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventGoalDeleted, map[string]any{"goal": n, "by": clipStr(by, MaxDecisionBy)})
	})
}

// DroppedForNextGoal is the reason a task of an earlier goal still open
// when the next goal starts is dropped with.
const DroppedForNextGoal = "dropped: the goal it was added for has ended and goal %d started"

// StartNextGoal starts the session's lowest goal not yet run, as running a
// draft does (RunDraft): in one transaction it drops the tasks of earlier
// goals still open or waiting (DroppedForNextGoal), records goal_started
// (data: goal, text, by), marks the goal started and reopens the session.
// The session then waits for its runner (StartSession), as a draft just
// run does. It fails with ErrNoReadyGoal when the current goal has not
// ended or no goal waits, and ErrDraft for a draft. Two callers cannot
// both start a goal: the second finds the session open.
func (s *DB) StartNextGoal(ctx context.Context, id, by string, a Actor) (Goal, error) {
	var g Goal
	err := s.writeTx(ctx, func(q execQuerier) error {
		ss, err := querySessions(ctx, q, `WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if len(ss) == 0 {
			return refuse(ErrNotFound, "There is no session %s.", id)
		}
		sess := ss[0]
		if sess.Draft {
			return refuse(ErrDraft, "Session %s is a draft: run the draft itself.", id)
		}
		if sess.EndedAt.IsZero() {
			return refuse(ErrNoReadyGoal, "The current goal of session %s has not ended; a follow-on goal runs once it has.", id)
		}
		gs, err := queryGoals(ctx, q, `WHERE session_id = ? AND deleted_at IS NULL AND n > 1 AND started_at IS NULL ORDER BY n LIMIT 1`, id)
		if err != nil {
			return err
		}
		if len(gs) == 0 {
			return refuse(ErrNoReadyGoal, "Session %s has ended (outcome %s) and no follow-on goal waits to be run; add one first.", id, sess.Outcome)
		}
		g = gs[0]
		left, err := queryTasks(ctx, q, `WHERE session_id = ? AND status IN (?, ?, ?) ORDER BY rowid`, id, TaskOpen, TaskClaimed, TaskWaiting)
		if err != nil {
			return err
		}
		for _, t := range left {
			if _, err := dropTask(ctx, q, id, t.ID, fmt.Sprintf(DroppedForNextGoal, g.N), a); err != nil {
				return err
			}
		}
		d, err := eventData(map[string]any{"goal": g.N, "text": g.Text, "by": clipStr(by, MaxDecisionBy)})
		if err != nil {
			return err
		}
		now := time.Now()
		seq, err := insertEvent(ctx, q, Event{At: now, SessionID: id, RunID: a.RunID, Agent: a.Agent, Type: EventGoalStarted, DataJSON: d})
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE session_goals SET started_at = ?, start_seq = ? WHERE session_id = ? AND n = ?`, ts(now), seq, id, g.N); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, outcome = '' WHERE id = ?`, id); err != nil {
			return err
		}
		g.StartedAt, g.StartSeq, g.State = now, seq, GoalRunning
		return nil
	})
	return g, err
}

// goalTasks counts the tasks added under goal n of a session.
func goalTasks(ctx context.Context, q querier, id string, n int) (int, error) {
	var c int
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE session_id = ? AND goal = ?`, id, n), &c)
	return c, err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return sql.NullString{}
	}
	return ts(t)
}
