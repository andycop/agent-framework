package store

// Blackboard persistence: sessions, tasks, findings and the append-only event
// log (tables created by the version 2 migration). Every mutation here runs in
// one IMMEDIATE transaction that also appends the event describing it, so the
// event log and the board never disagree, and two processes writing the same
// file (the board runner, a chat agent, the viewer) serialise on SQLite's
// write lock instead of failing half way. The readers are plain SELECTs and
// work on a read-only DB.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Task statuses.
const (
	TaskOpen    = "open"
	TaskClaimed = "claimed"
	TaskDone    = "done"
	TaskFailed  = "failed"
	TaskDropped = "dropped"
	// TaskInvalidated is a task the planner invalidated: its premise or
	// result no longer holds. Kept apart from dropped (no longer needed) and
	// failed (could not be done); see InvalidateTask.
	TaskInvalidated = "invalidated"
)

// Event types written by this file. Callers append their own types (agent
// runs starting and ending, planner wakes, limits) with AppendEvent.
const (
	EventSessionCreated = "session_created"
	EventSessionEnded   = "session_ended"
	EventTaskAdded      = "task_added"
	EventTaskClaimed    = "task_claimed"
	EventTaskReleased   = "task_released"
	EventTaskCompleted  = "task_completed"
	EventTaskDropped    = "task_dropped"
	EventFindingPosted  = "finding_posted"
	// EventTaskInvalidated and EventFindingRetracted record the planner
	// amending the board (invalidate.go).
	EventTaskInvalidated  = "task_invalidated"
	EventFindingRetracted = "finding_retracted"
)

// Board errors. Each is wrapped with a sentence saying what happened, so
// err.Error() can be shown to a model as is.
var (
	ErrSessionEnded = errors.New("store: the session has ended")
	ErrTaskLimit    = errors.New("store: the session's task limit is reached")
	ErrTaskState    = errors.New("store: the task is not in a state that allows this")
)

// Session is one goal worked by a planner and workers.
type Session struct {
	ID         string
	Goal       string
	ConfigJSON string
	StartedAt  time.Time
	EndedAt    time.Time // zero while running
	// Outcome is empty while running, then why the session ended (goal_met,
	// a limit, no_progress, error, cancelled).
	Outcome         string
	ParentSessionID string
	GroupID         string
	AxesJSON        string
	// StartedBy labels who started the session (af ... --started-by, such
	// as "viewer"); empty when not given. It is recorded in the
	// session_created event's data, not in a column.
	StartedBy string
	// BriefJSON and BriefSetBy, when BriefJSON is set, are stored by
	// CreateSession as the session's brief (session_briefs), in the same
	// transaction. They are not read back by the session queries: see
	// SessionBrief.
	BriefJSON  string
	BriefSetBy string
	// Draft: a session prepared (by the chat agent, a copy or af board
	// draft) for the person to review, change and run. Nothing runs and no
	// runner may start it until it is run (RunDraft).
	Draft bool
	// SeededFrom is the source of a seeded copy (seeds.go): the session
	// whose board it started with; "" for any other session. Read from
	// session_seeds; CreateSession ignores it.
	SeededFrom string
	// CopiedFrom is the session this one was copied from (CopySession),
	// empty when it was not a copy.
	CopiedFrom string
}

// Task is one unit of work on the board.
type Task struct {
	SessionID    string
	ID           string
	ParentTaskID string
	Title        string
	Detail       string
	Status       string
	CreatedBy    string
	ClaimedBy    string
	CreatedAt    time.Time
	ClaimedAt    time.Time // zero when never claimed (or released)
	DoneAt       time.Time // zero until done, failed or dropped
	Result       string
	// AutoCompleted is true when the runner, not the worker, completed the
	// task: the worker's run ended normally without calling complete_task,
	// and its final reply was recorded as the result (a
	// task_auto_completed event).
	AutoCompleted bool
	// ResumedAfterCutOff is true for an auto-completed task whose final reply
	// was cut off by the output token limit and resumed (its
	// task_auto_completed event has a resumed count above zero): the result
	// is the joined fragments.
	ResumedAfterCutOff bool
	// Replaces and ReplacedBy link a replacement task and the invalidated
	// task it replaces, both ways ("" when none). InvalidReason and
	// InvalidBy say why and by which wake a task was invalidated.
	Replaces      string
	ReplacedBy    string
	InvalidReason string
	InvalidBy     string
	// Round is the planner wake that added the task (0 when another agent
	// added it, or it was added before rounds were recorded). It is kept
	// on the task_added event.
	Round int
	// Goal is the session goal (1, 2, ...) that was current when the task
	// was added (goals.go); 0 for a task carried into a seeded copy.
	Goal int
	// Calls is the share of the work budget one attempt at the task gets:
	// the most model calls its worker may make. 0 for a task with no share
	// recorded (made before schema 12, or by a caller that set none).
	Calls int
	// CallsAllocated is what has been set aside for the task over all its
	// attempts, CallsUsed the model calls its worker runs have made. While
	// the task is in flight the difference is reserved; what an attempt did
	// not use goes back when it ends (RenewTaskCalls, or the task ending).
	CallsAllocated int
	CallsUsed      int
	// Scope is the file or folder the task is confined to, as a path
	// relative to the session's folder with forward slashes; "" for the
	// whole folder.
	Scope string
	// Uses are the findings the task builds on, as said when it was added,
	// and Used those its worker relied on, as said when it completed it
	// (uses.go); nil when not said.
	Uses []string
	Used []string
	// Origin is the session the task was made in, for a finished task
	// carried into a seeded copy (seeds.go); "" for the session's own.
	Origin string
}

// CallsLeft is what is set aside for the task and not used.
func (t Task) CallsLeft() int { return max(t.CallsAllocated-t.CallsUsed, 0) }

// InFlight reports whether the task is still to be finished: open, being
// worked on or waiting for a decision.
func (t Task) InFlight() bool {
	return t.Status == TaskOpen || t.Status == TaskClaimed || t.Status == TaskWaiting
}

// Carried reports whether the task was carried over from another session.
func (t Task) Carried() bool { return t.Origin != "" }

// Finding is something an agent learned and posted to the board.
type Finding struct {
	SessionID string
	ID        string
	TaskID    string
	Author    string
	Text      string
	// Headline is the finding in one short line of plain words, for a note a
	// person reads; "" for one posted before schema version 15.
	Headline  string
	CreatedAt time.Time
	// RefsJSON is a JSON array of task and finding ids this finding refers
	// to; "[]" when none.
	RefsJSON string
	// RetractedAt is zero unless the planner retracted the finding; then
	// RetractReason and RetractedBy say why and who. A retracted finding
	// stays in the record but leaves agents' views and search.
	RetractedAt   time.Time
	RetractReason string
	RetractedBy   string
	// Origin is the session the finding was made in, for a finding carried
	// into a seeded copy (seeds.go); "" for the session's own.
	Origin string
}

// Carried reports whether the finding was carried over from another
// session.
func (f Finding) Carried() bool { return f.Origin != "" }

// Retracted reports whether the finding was retracted.
func (f Finding) Retracted() bool { return !f.RetractedAt.IsZero() }

// Event is one entry of the append-only event log.
type Event struct {
	Seq       int64
	At        time.Time
	SessionID string
	RunID     string
	Agent     string
	Type      string
	// DataJSON is a JSON object; "{}" when empty.
	DataJSON string
}

// Actor says who made a board change: the agent's name and, when the change
// came from inside an agent run, that run's id. Both go on the event.
type Actor struct {
	RunID string
	Agent string
}

// execQuerier is what a write transaction needs: *sql.Conn satisfies it.
type execQuerier interface {
	querier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// writeTx runs fn inside BEGIN IMMEDIATE on one connection, committing when
// fn returns nil and rolling back otherwise. IMMEDIATE takes the write lock
// up front, so a read inside fn cannot be invalidated by another writer
// before fn's own write (no lost claims, no busy-snapshot failures). fn must
// use only the connection it is given.
func (s *DB) writeTx(ctx context.Context, fn func(q execQuerier) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	// Whatever ends fn, a panic included, the transaction does not outlive
	// it: this may be the only connection there is.
	done := false
	defer func() {
		if done {
			return
		}
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
			conn.Raw(func(any) error { return driver.ErrBadConn }) // do not reuse it
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	done = true
	return nil
}

// insertEvent appends one event; a zero At means now and an empty DataJSON
// means "{}".
func insertEvent(ctx context.Context, q execQuerier, e Event) (int64, error) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	if e.DataJSON == "" {
		e.DataJSON = "{}"
	}
	if e.Type == "" {
		return 0, errors.New("store: event needs a type")
	}
	if !json.Valid([]byte(e.DataJSON)) {
		return 0, fmt.Errorf("store: event %s data is not valid JSON", e.Type)
	}
	res, err := q.ExecContext(ctx, `INSERT INTO events (at, session_id, run_id, agent, type, data_json) VALUES (?,?,?,?,?,?)`,
		ts(e.At), nullStr(e.SessionID), nullStr(e.RunID), e.Agent, e.Type, e.DataJSON)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// eventData marshals an event payload. Payloads are maps of plain values, so
// marshalling cannot fail in practice; a failure is still returned.
func eventData(v map[string]any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func appendActorEvent(ctx context.Context, q execQuerier, sessionID string, a Actor, typ string, data map[string]any) error {
	d, err := eventData(data)
	if err != nil {
		return err
	}
	_, err = insertEvent(ctx, q, Event{SessionID: sessionID, RunID: a.RunID, Agent: a.Agent, Type: typ, DataJSON: d})
	return err
}

// AppendEvent appends one event to the log and returns its sequence number.
// A zero At means now; an empty DataJSON means "{}", and DataJSON must be
// valid JSON.
func (s *DB) AppendEvent(ctx context.Context, e Event) (int64, error) {
	var seq int64
	err := s.writeTx(ctx, func(q execQuerier) error {
		var err error
		seq, err = insertEvent(ctx, q, e)
		return err
	})
	return seq, err
}

// CreateSession inserts a session and its session_created event. The id and
// goal are required; a zero StartedAt means now, empty ConfigJSON and
// AxesJSON mean "{}". Any extra events are appended in the same transaction
// (an empty SessionID means this session), so either all of it is written or
// none of it.
func (s *DB) CreateSession(ctx context.Context, sess Session, a Actor, extra ...Event) error {
	sess, err := prepareSession(sess)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		return createSession(ctx, q, sess, a, extra...)
	})
}

// prepareSession checks a new session and fills its defaults.
func prepareSession(sess Session) (Session, error) {
	if strings.TrimSpace(sess.ID) == "" || strings.TrimSpace(sess.Goal) == "" {
		return sess, errors.New("store: a session needs an id and a goal")
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = time.Now()
	}
	if sess.ConfigJSON == "" {
		sess.ConfigJSON = "{}"
	}
	if sess.AxesJSON == "" {
		sess.AxesJSON = "{}"
	}
	for name, v := range map[string]string{"config": sess.ConfigJSON, "axes": sess.AxesJSON} {
		if !json.Valid([]byte(v)) {
			return sess, fmt.Errorf("store: session %s is not valid JSON", name)
		}
	}
	return sess, nil
}

// createSession inserts a prepared session inside a write transaction.
func createSession(ctx context.Context, q execQuerier, sess Session, a Actor, extra ...Event) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO sessions (id, goal, config_json, started_at, parent_session_id, group_id, axes_json, draft, copied_from)
			VALUES (?,?,?,?,?,?,?,?,?)`, sess.ID, sess.Goal, sess.ConfigJSON, ts(sess.StartedAt),
		nullStr(sess.ParentSessionID), nullStr(sess.GroupID), sess.AxesJSON, boolInt(sess.Draft), sess.CopiedFrom); err != nil {
		return err
	}
	data := map[string]any{"goal": sess.Goal}
	if sess.Draft {
		data["draft"] = true
	}
	if sess.CopiedFrom != "" {
		data["copied_from"] = sess.CopiedFrom
	}
	if sess.ParentSessionID != "" {
		data["parent_session_id"] = sess.ParentSessionID
	}
	if sess.GroupID != "" {
		data["group_id"] = sess.GroupID
	}
	if sess.StartedBy != "" {
		data["started_by"] = sess.StartedBy
	}
	if err := appendActorEvent(ctx, q, sess.ID, a, EventSessionCreated, data); err != nil {
		return err
	}
	if err := insertBrief(ctx, q, sess); err != nil {
		return err
	}
	if err := insertGoalOne(ctx, q, sess); err != nil {
		return err
	}
	for _, e := range extra {
		if e.SessionID == "" {
			e.SessionID = sess.ID
		}
		if _, err := insertEvent(ctx, q, e); err != nil {
			return err
		}
	}
	return nil
}

// EventSessionStarted marks that a runner took a session on.
const EventSessionStarted = "session_started"

// ErrSessionStarted is returned by StartSession for a session that a runner
// has already taken on.
var ErrSessionStarted = errors.New("store: the session has already been started by a runner")

// StartSession marks a session as taken on by a runner by appending its
// session_started event with data. It fails with ErrSessionStarted if a
// runner already started it (its current goal: a follow-on goal started by
// StartNextGoal takes a runner of its own), and with ErrSessionEnded if it
// has ended, so two processes cannot both run one session.
func (s *DB) StartSession(ctx context.Context, id string, data map[string]any, a Actor) error {
	return s.writeTx(ctx, func(q execQuerier) error {
		sess, err := sessionOpen(ctx, q, id)
		if err != nil {
			return err
		}
		if sess.Draft {
			return fmt.Errorf("%w: session %s", ErrDraft, id)
		}
		var n int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id = ?1 AND type = ?2 AND seq > `+goalStartSQL,
			id, EventSessionStarted), &n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSessionStarted
		}
		if _, err := q.ExecContext(ctx, `UPDATE session_goals SET started_at = COALESCE(started_at, ?) WHERE session_id = ? AND n = 1`, ts(time.Now()), id); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventSessionStarted, data)
	})
}

// EventSessionGrouped records that a session was put into a group.
const EventSessionGrouped = "session_grouped"

// SetSessionGroup puts a session (running or ended) into a group, for
// example when a fork of it starts a new group. It fails if the session is
// already in a different group.
func (s *DB) SetSessionGroup(ctx context.Context, id, groupID string, a Actor) error {
	if groupID == "" {
		return errors.New("store: SetSessionGroup needs a group id")
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		ss, err := querySessions(ctx, q, `WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if len(ss) == 0 {
			return fmt.Errorf("%w: no session %q", ErrNotFound, id)
		}
		switch ss[0].GroupID {
		case groupID:
			return nil
		case "":
		default:
			return fmt.Errorf("store: session %s is already in group %s", id, ss[0].GroupID)
		}
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET group_id = ? WHERE id = ?`, groupID, id); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventSessionGrouped, map[string]any{"group_id": groupID})
	})
}

// GroupSessions returns the sessions in a group, oldest first.
func (s *DB) GroupSessions(ctx context.Context, groupID string) ([]Session, error) {
	return querySessions(ctx, s.db, `WHERE group_id = ? ORDER BY rowid`, groupID)
}

// FinishSession records that a session ended with outcome, and appends a
// session_ended event carrying the outcome and detail. It returns an error
// wrapping ErrSessionEnded if the session had already ended, so an outcome is
// never overwritten.
func (s *DB) FinishSession(ctx context.Context, id, outcome, detail string, a Actor) error {
	if outcome == "" {
		return errors.New("store: FinishSession needs an outcome")
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, id); err != nil {
			return err
		}
		if err := cancelPending(ctx, q, id, "the session ended ("+outcome+") before anyone answered", a); err != nil {
			return err
		}
		now := time.Now()
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, outcome = ? WHERE id = ?`, ts(now), outcome, id); err != nil {
			return err
		}
		if err := endCurrentGoal(ctx, q, id, outcome, detail, now, a); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventSessionEnded, map[string]any{"outcome": outcome, "detail": detail})
	})
}

// sessionOpen loads a session inside a write transaction and fails if it is
// missing (ErrNotFound) or has ended (ErrSessionEnded).
func sessionOpen(ctx context.Context, q querier, id string) (Session, error) {
	ss, err := querySessions(ctx, q, `WHERE id = ?`, id)
	if err != nil {
		return Session{}, err
	}
	if len(ss) == 0 {
		return Session{}, fmt.Errorf("%w: no session %q", ErrNotFound, id)
	}
	if !ss[0].EndedAt.IsZero() {
		return Session{}, fmt.Errorf("%w (outcome %s)", ErrSessionEnded, ss[0].Outcome)
	}
	return ss[0], nil
}

// GetSession loads one session, returning ErrNotFound when it does not exist.
func (s *DB) GetSession(ctx context.Context, id string) (Session, error) {
	ss, err := querySessions(ctx, s.db, `WHERE id = ?`, id)
	if err != nil {
		return Session{}, err
	}
	if len(ss) == 0 {
		return Session{}, ErrNotFound
	}
	return ss[0], nil
}

func querySessions(ctx context.Context, q querier, tail string, args ...any) ([]Session, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, goal, config_json, started_at, COALESCE(ended_at,''), outcome,
		COALESCE(parent_session_id,''), COALESCE(group_id,''), axes_json, draft, copied_from,
		COALESCE((SELECT json_extract(e.data_json, '$.started_by') FROM events e
			WHERE e.session_id = sessions.id AND e.type = '`+EventSessionCreated+`' ORDER BY e.seq LIMIT 1), ''),
		COALESCE((SELECT source FROM session_seeds WHERE session_seeds.session_id = sessions.id), '')
		FROM sessions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var ss Session
		var started, ended string
		if err := scan(ctx, rows, &ss.ID, &ss.Goal, &ss.ConfigJSON, &started, &ended, &ss.Outcome,
			&ss.ParentSessionID, &ss.GroupID, &ss.AxesJSON, &ss.Draft, &ss.CopiedFrom, &ss.StartedBy, &ss.SeededFrom); err != nil {
			return nil, err
		}
		ss.StartedAt = parseTS(started)
		if ended != "" {
			ss.EndedAt = parseTS(ended)
		}
		out = append(out, ss)
	}
	return out, rows.Err()
}

// TaskCounts counts a session's tasks by status.
type TaskCounts struct {
	Open, Claimed, Done, Failed, Dropped int
	// Waiting counts tasks paused for a decision; they are neither active
	// (no worker can take them) nor finished.
	Waiting int
	// Invalidated counts tasks the planner invalidated.
	Invalidated int
}

// Total is the number of tasks of any status.
func (c TaskCounts) Total() int {
	return c.Open + c.Claimed + c.Done + c.Failed + c.Dropped + c.Waiting + c.Invalidated
}

// Active is the number of tasks still to be finished (open or claimed).
func (c TaskCounts) Active() int { return c.Open + c.Claimed }

// SessionSummary is one line of the sessions list.
type SessionSummary struct {
	Session
	Tasks    TaskCounts
	Findings int
	Runs     int
	// Calls and InputTokens total the model calls of the session's agent
	// runs (input tokens as reported; calls that reported none add 0).
	Calls       int
	InputTokens int
	// Started: a runner picked the session up (session_started).
	Started bool
	// ChatRun is the chat run that posted the session, "" when none did.
	ChatRun string
}

// ListSessions returns up to limit sessions, newest first, starting at
// offset, with task, finding and run counts, and the total number of
// sessions.
func (s *DB) ListSessions(ctx context.Context, limit, offset int) ([]SessionSummary, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions`), &total); err != nil {
		return nil, 0, err
	}
	ss, err := querySessions(ctx, s.db, `ORDER BY rowid DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	out := make([]SessionSummary, 0, len(ss))
	for _, sess := range ss {
		sum := SessionSummary{Session: sess}
		if sum.Tasks, err = taskCounts(ctx, s.db, sess.ID); err != nil {
			return nil, 0, err
		}
		if err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM findings WHERE session_id = ?1),
			(SELECT count(*) FROM runs WHERE session_id = ?1),
			(SELECT count(*) FROM calls c JOIN runs r ON r.id = c.run_id WHERE r.session_id = ?1),
			(SELECT coalesce(`+sumOf("c.input_tokens")+`, 0) FROM calls c JOIN runs r ON r.id = c.run_id WHERE r.session_id = ?1),
			EXISTS (SELECT 1 FROM events WHERE session_id = ?1 AND type = ?2 AND seq > `+goalStartSQL+`),
			coalesce((SELECT run_id FROM events WHERE session_id = ?1 AND type = ?3 ORDER BY seq LIMIT 1), '')`,
			sess.ID, EventSessionStarted, "goal_posted"), &sum.Findings, &sum.Runs, &sum.Calls, &sum.InputTokens, &sum.Started, &sum.ChatRun); err != nil {
			return nil, 0, err
		}
		out = append(out, sum)
	}
	return out, total, nil
}

// CountTasks counts a session's tasks by status.
func (s *DB) CountTasks(ctx context.Context, sessionID string) (TaskCounts, error) {
	return taskCounts(ctx, s.db, sessionID)
}

func taskCounts(ctx context.Context, q querier, sessionID string) (TaskCounts, error) {
	rows, err := q.QueryContext(ctx, `SELECT status, count(*) FROM tasks WHERE session_id = ? GROUP BY status`, sessionID)
	if err != nil {
		return TaskCounts{}, err
	}
	defer rows.Close()
	var c TaskCounts
	for rows.Next() {
		var st string
		var n int
		if err := scan(ctx, rows, &st, &n); err != nil {
			return TaskCounts{}, err
		}
		switch st {
		case TaskOpen:
			c.Open = n
		case TaskClaimed:
			c.Claimed = n
		case TaskDone:
			c.Done = n
		case TaskFailed:
			c.Failed = n
		case TaskDropped:
			c.Dropped = n
		case TaskWaiting:
			c.Waiting = n
		case TaskInvalidated:
			c.Invalidated = n
		}
	}
	return c, rows.Err()
}

// nextID returns prefix plus one more than the highest number used after
// prefix in a session's ids of table (tasks or findings): T1, T2, ...
func nextID(ctx context.Context, q querier, table, prefix, sessionID string) (string, error) {
	var n int
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(substr(id, ?) AS INTEGER)), 0) FROM `+table+
		` WHERE session_id = ? AND substr(id, 1, ?) = ?`, len(prefix)+1, sessionID, len(prefix), prefix), &n)
	if err != nil {
		return "", err
	}
	// A seeded copy continues after the source's highest id, including
	// tasks it did not carry (seeds.go).
	floor, err := seedFloor(ctx, q, table, sessionID)
	if err != nil {
		return "", err
	}
	n = max(n, floor)
	return fmt.Sprintf("%s%d", prefix, n+1), nil
}

// AddTask adds an open task to a running session and returns it with its
// assigned id (T1, T2, ...). Title is required; a ParentTaskID must name a
// task of the same session. maxTasks above zero caps the number of tasks the
// session may hold (any status): beyond it the error wraps ErrTaskLimit.
func (s *DB) AddTask(ctx context.Context, t Task, maxTasks int, a Actor) (Task, error) {
	if strings.TrimSpace(t.Title) == "" {
		return Task{}, errors.New("store: a task needs a title")
	}
	t.Replaces = ""
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, t.SessionID); err != nil {
			return err
		}
		var err error
		t, err = addTask(ctx, q, t, maxTasks, a)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// addTask inserts an open task inside a write transaction (the one rule
// for adding, used by AddTask and by InvalidateTask's replacement).
func addTask(ctx context.Context, q execQuerier, t Task, maxTasks int, a Actor) (Task, error) {
	if strings.TrimSpace(t.Title) == "" {
		return Task{}, errors.New("store: a task needs a title")
	}
	t.Status, t.ClaimedBy, t.Result = TaskOpen, "", ""
	t.ClaimedAt, t.DoneAt = time.Time{}, time.Time{}
	t.ReplacedBy, t.InvalidReason, t.InvalidBy, t.Used = "", "", "", nil
	if t.Calls < 0 {
		return Task{}, fmt.Errorf("store: a task cannot have %d calls", t.Calls)
	}
	t.CallsAllocated, t.CallsUsed = t.Calls, 0
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}
	if t.CreatedBy == "" {
		t.CreatedBy = a.Agent
	}
	err := func() error {
		goal, err := currentGoalN(ctx, q, t.SessionID)
		if err != nil {
			return err
		}
		t.Goal = goal
		if maxTasks > 0 {
			// The cap is per goal: each goal of a session has its own
			// allowance (goals.go).
			n, err := goalTasks(ctx, q, t.SessionID, goal)
			if err != nil {
				return err
			}
			if n >= maxTasks {
				return fmt.Errorf("%w (%d tasks)", ErrTaskLimit, maxTasks)
			}
		}
		if t.ParentTaskID != "" {
			if _, err := getTask(ctx, q, t.SessionID, t.ParentTaskID); err != nil {
				return fmt.Errorf("parent task: %w", err)
			}
		}
		if err := checkUses(ctx, q, t.SessionID, t.Uses); err != nil {
			return err
		}
		id, err := nextID(ctx, q, "tasks", "T", t.SessionID)
		if err != nil {
			return err
		}
		t.ID = id
		if _, err := q.ExecContext(ctx, `INSERT INTO tasks (session_id, id, parent_task_id, title, detail, status, created_by, created_at, replaces, goal,
				calls, calls_allocated, scope, uses_json)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.SessionID, t.ID, nullStr(t.ParentTaskID), t.Title, t.Detail, t.Status, t.CreatedBy, ts(t.CreatedAt), t.Replaces, t.Goal,
			t.Calls, t.CallsAllocated, t.Scope, usesJSON(t.Uses)); err != nil {
			return err
		}
		data := map[string]any{"task_id": t.ID, "title": t.Title}
		if t.ParentTaskID != "" {
			data["parent_task_id"] = t.ParentTaskID
		}
		if t.Replaces != "" {
			data["replaces"] = t.Replaces
		}
		if t.Round > 0 {
			data["round"] = t.Round
		}
		if t.Goal > 1 {
			data["goal"] = t.Goal
		}
		if t.Calls > 0 {
			data["calls"] = t.Calls
		}
		if t.Scope != "" {
			data["scope"] = t.Scope
		}
		if t.Uses != nil {
			data["uses"] = t.Uses
		}
		return appendActorEvent(ctx, q, t.SessionID, a, EventTaskAdded, data)
	}()
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

const taskCols = `tasks.session_id, tasks.id, COALESCE(parent_task_id,''), title, detail, status, created_by, claimed_by,
	created_at, COALESCE(claimed_at,''), COALESCE(done_at,''), result,
	COALESCE(ev.auto, 0), COALESCE(ev.cut, 0),
	replaces, replaced_by, invalid_reason, invalid_by,
	COALESCE(ev.round, 0), goal, origin,
	calls, calls_allocated, calls_used, scope, uses_json, used_json`

// taskEvents is what a session's events say of its tasks, read once for all
// of them.
const taskEvents = `WITH ev AS MATERIALIZED (SELECT json_extract(data_json, '$.task_id') AS task,
	max(type = '` + EventTaskAutoCompleted + `') AS auto,
	max(type = '` + EventTaskAutoCompleted + `' AND COALESCE(json_extract(data_json, '$.resumed'), 0) > 0) AS cut,
	max(CASE WHEN type = '` + EventTaskAdded + `' THEN json_extract(data_json, '$.round') END) AS round
	FROM events WHERE session_id = ? AND type IN ('` + EventTaskAutoCompleted + `', '` + EventTaskAdded + `') GROUP BY 1)
	SELECT ` + taskCols + ` FROM tasks LEFT JOIN ev ON ev.task = tasks.id `

// queryTasks reads tasks of one session, whose id is tail's first argument.
func queryTasks(ctx context.Context, q querier, tail string, args ...any) ([]Task, error) {
	rows, err := q.QueryContext(ctx, taskEvents+tail, append([]any{args[0]}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		var created, claimed, done, uses, used string
		if err := scan(ctx, rows, &t.SessionID, &t.ID, &t.ParentTaskID, &t.Title, &t.Detail, &t.Status, &t.CreatedBy, &t.ClaimedBy,
			&created, &claimed, &done, &t.Result, &t.AutoCompleted, &t.ResumedAfterCutOff,
			&t.Replaces, &t.ReplacedBy, &t.InvalidReason, &t.InvalidBy, &t.Round, &t.Goal, &t.Origin,
			&t.Calls, &t.CallsAllocated, &t.CallsUsed, &t.Scope, &uses, &used); err != nil {
			return nil, err
		}
		t.Uses, t.Used = usesOf(uses), usesOf(used)
		t.CreatedAt = parseTS(created)
		if claimed != "" {
			t.ClaimedAt = parseTS(claimed)
		}
		if done != "" {
			t.DoneAt = parseTS(done)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func getTask(ctx context.Context, q querier, sessionID, id string) (Task, error) {
	tasks, err := queryTasks(ctx, q, `WHERE session_id = ? AND id = ?`, sessionID, id)
	if err != nil {
		return Task{}, err
	}
	if len(tasks) == 0 {
		return Task{}, fmt.Errorf("%w: no task %q in this session", ErrNotFound, id)
	}
	return tasks[0], nil
}

// GetTask loads one task; the error wraps ErrNotFound when it does not exist.
func (s *DB) GetTask(ctx context.Context, sessionID, id string) (Task, error) {
	return getTask(ctx, s.db, sessionID, id)
}

// SessionTasks returns a session's tasks in the order they were added.
func (s *DB) SessionTasks(ctx context.Context, sessionID string) ([]Task, error) {
	return queryTasks(ctx, s.db, `WHERE session_id = ? ORDER BY rowid`, sessionID)
}

// ClaimNextTask atomically claims the oldest open task of a running session
// for worker. ok is false when no task is open. Two claimers, in this process
// or another, never get the same task: the claim is a conditional update
// under the database write lock.
func (s *DB) ClaimNextTask(ctx context.Context, sessionID, worker string, a Actor) (t Task, ok bool, err error) {
	if worker == "" {
		return Task{}, false, errors.New("store: a claim needs a worker name")
	}
	err = s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var id string
		err := scan(ctx, q.QueryRowContext(ctx, `SELECT id FROM tasks WHERE session_id = ? AND status = ? ORDER BY rowid LIMIT 1`,
			sessionID, TaskOpen), &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if t, err = claim(ctx, q, sessionID, id, worker, a); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return t, ok && err == nil, err
}

// ClaimTask atomically claims one named open task for worker. The error
// wraps ErrTaskState when the task is not open.
func (s *DB) ClaimTask(ctx context.Context, sessionID, taskID, worker string, a Actor) (Task, error) {
	if worker == "" {
		return Task{}, errors.New("store: a claim needs a worker name")
	}
	var t Task
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		t, err = claim(ctx, q, sessionID, taskID, worker, a)
		return err
	})
	return t, err
}

func claim(ctx context.Context, q execQuerier, sessionID, taskID, worker string, a Actor) (Task, error) {
	res, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = ?, claimed_at = ?
		WHERE session_id = ? AND id = ? AND status = ?`, TaskClaimed, worker, ts(time.Now()), sessionID, taskID, TaskOpen)
	if err != nil {
		return Task{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		t, err := getTask(ctx, q, sessionID, taskID)
		if err != nil {
			return Task{}, err
		}
		return Task{}, fmt.Errorf("%w: task %s is %s, not open", ErrTaskState, taskID, t.Status)
	}
	t, err := getTask(ctx, q, sessionID, taskID)
	if err != nil {
		return Task{}, err
	}
	return t, appendActorEvent(ctx, q, sessionID, a, EventTaskClaimed, map[string]any{"task_id": taskID, "worker": worker})
}

// claimedBy loads a task and checks that worker holds it.
func claimedBy(ctx context.Context, q querier, sessionID, taskID, worker string) (Task, error) {
	t, err := getTask(ctx, q, sessionID, taskID)
	if err != nil {
		return Task{}, err
	}
	if t.Status != TaskClaimed {
		return Task{}, fmt.Errorf("%w: task %s is %s, not claimed", ErrTaskState, taskID, t.Status)
	}
	if t.ClaimedBy != worker {
		return Task{}, fmt.Errorf("%w: task %s is claimed by %s, not %s", ErrTaskState, taskID, t.ClaimedBy, worker)
	}
	return t, nil
}

// CompleteTask finishes a task that worker holds, with status TaskDone or
// TaskFailed, a result text and the findings the worker relied on (nil: it did
// not say). The error wraps ErrTaskState when the task
// is not claimed by worker (for example it was dropped meanwhile).
func (s *DB) CompleteTask(ctx context.Context, sessionID, taskID, worker, status, result string, used []string, a Actor) (Task, error) {
	return s.completeTask(ctx, sessionID, taskID, worker, status, result, used, a, EventTaskCompleted, nil)
}

// EventTaskAutoCompleted records that the runner completed a task with the
// worker's final reply as the result, because the worker's run ended
// normally without calling complete_task. It is kept apart from
// task_completed so a result the worker never declared can be told apart.
const EventTaskAutoCompleted = "task_auto_completed"

// AutoCompleteTask is CompleteTask with status done, recorded as a
// task_auto_completed event (see Task.AutoCompleted). resumed is how many
// times the final reply was cut off by the output token limit and resumed;
// above zero, the event says "resumed after a cut-off" (see
// Task.ResumedAfterCutOff).
func (s *DB) AutoCompleteTask(ctx context.Context, sessionID, taskID, worker, result string, resumed int, a Actor) (Task, error) {
	var extra map[string]any
	if resumed > 0 {
		extra = map[string]any{"resumed": resumed, "note": "resumed after a cut-off"}
	}
	t, err := s.completeTask(ctx, sessionID, taskID, worker, TaskDone, result, nil, a, EventTaskAutoCompleted, extra)
	if err == nil {
		t.AutoCompleted, t.ResumedAfterCutOff = true, resumed > 0
	}
	return t, err
}

func (s *DB) completeTask(ctx context.Context, sessionID, taskID, worker, status, result string, used []string, a Actor, eventType string, extra map[string]any) (Task, error) {
	if status != TaskDone && status != TaskFailed {
		return Task{}, fmt.Errorf("store: completion status must be %s or %s, got %q", TaskDone, TaskFailed, status)
	}
	var t Task
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		if t, err = claimedBy(ctx, q, sessionID, taskID, worker); err != nil {
			return err
		}
		if err := checkUses(ctx, q, sessionID, used); err != nil {
			return err
		}
		t.Status, t.Result, t.DoneAt, t.Used = status, result, time.Now(), used
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, result = ?, done_at = ?, used_json = ? WHERE session_id = ? AND id = ?`,
			t.Status, t.Result, ts(t.DoneAt), usesJSON(used), sessionID, taskID); err != nil {
			return err
		}
		data := map[string]any{"task_id": taskID, "worker": worker, "status": status, "result_chars": len([]rune(result))}
		if used != nil {
			data["used"] = used
		}
		for k, v := range extra {
			data[k] = v
		}
		return appendActorEvent(ctx, q, sessionID, a, eventType, data)
	})
	return t, err
}

// ReleaseTask returns a task that worker holds to the open queue, so another
// worker can claim it, and records why. The error wraps ErrTaskState when the
// task is not claimed by worker.
func (s *DB) ReleaseTask(ctx context.Context, sessionID, taskID, worker, reason string, a Actor) (Task, error) {
	var t Task
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		if t, err = claimedBy(ctx, q, sessionID, taskID, worker); err != nil {
			return err
		}
		t.Status, t.ClaimedBy, t.ClaimedAt = TaskOpen, "", time.Time{}
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = '', claimed_at = NULL WHERE session_id = ? AND id = ?`,
			TaskOpen, sessionID, taskID); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, sessionID, a, EventTaskReleased, map[string]any{"task_id": taskID, "worker": worker, "reason": reason})
	})
	return t, err
}

// DropTask removes an open, claimed or waiting task from the work queue
// with a reason (a waiting task's pending decision is cancelled). The returned task keeps ClaimedBy, so the caller can stop the
// worker that held it. The error wraps ErrTaskState for a task already done,
// failed or dropped.
func (s *DB) DropTask(ctx context.Context, sessionID, taskID, reason string, a Actor) (Task, error) {
	var t Task
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		t, err = dropTask(ctx, q, sessionID, taskID, reason, a)
		return err
	})
	return t, err
}

// dropTask drops an open, claimed or waiting task inside a write
// transaction (the one rule for dropping, used by DropTask and by a
// person's direction).
func dropTask(ctx context.Context, q execQuerier, sessionID, taskID, reason string, a Actor) (Task, error) {
	t, err := getTask(ctx, q, sessionID, taskID)
	if err != nil {
		return t, err
	}
	if t.Status != TaskOpen && t.Status != TaskClaimed && t.Status != TaskWaiting {
		return t, fmt.Errorf("%w: task %s is already %s", ErrTaskState, taskID, t.Status)
	}
	prev := t.Status
	if prev == TaskWaiting {
		// Its question no longer matters: cancel it first (which would
		// reopen the task), then drop the task below.
		ds, err := queryDecisions(ctx, q, `WHERE session_id = ? AND task_id = ? AND status = ?`, sessionID, taskID, DecisionPending)
		if err != nil {
			return t, err
		}
		for _, d := range ds {
			if len(d.Needs) > 0 {
				continue // other tasks need the same site
			}
			d.Status, d.Note, d.AnsweredAt = DecisionCancelled, "the task was dropped: "+clipStr(reason, 300), time.Now()
			if err := applyResolution(ctx, q, d, a); err != nil {
				return t, err
			}
		}
	}
	t.Status, t.DoneAt = TaskDropped, time.Now()
	if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, done_at = ?, result = ? WHERE session_id = ? AND id = ?`,
		t.Status, ts(t.DoneAt), reason, sessionID, taskID); err != nil {
		return t, err
	}
	t.Result = reason
	return t, appendActorEvent(ctx, q, sessionID, a, EventTaskDropped, map[string]any{
		"task_id": taskID, "reason": reason, "was": prev, "claimed_by": t.ClaimedBy})
}

// TaskClaims counts how many times a task has been claimed (its attempts).
func (s *DB) TaskClaims(ctx context.Context, sessionID, taskID string) (int, error) {
	var n int
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id = ? AND type = ?
		AND json_extract(data_json, '$.task_id') = ?`, sessionID, EventTaskClaimed, taskID), &n)
	return n, err
}

// maxRefs caps the references one finding may carry.
const maxRefs = 50

// PostFinding adds a finding to a running session and returns it with its
// assigned id (F1, F2, ...). Text is required. TaskID, when set, must name a
// task of the session; RefsJSON, when set, must be a JSON array of at most 50
// ids, each naming a task or finding of the session.
func (s *DB) PostFinding(ctx context.Context, f Finding, a Actor) (Finding, error) {
	if strings.TrimSpace(f.Text) == "" {
		return Finding{}, errors.New("store: a finding needs text")
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now()
	}
	if f.Author == "" {
		f.Author = a.Agent
	}
	f.Headline = strings.Join(strings.Fields(f.Headline), " ")
	if n := utf8.RuneCountInString(f.Headline); n > MaxHeadline {
		return Finding{}, fmt.Errorf("store: a headline has at most %d characters, got %d", MaxHeadline, n)
	}
	var refs []string
	if f.RefsJSON == "" {
		f.RefsJSON = "[]"
	}
	if err := json.Unmarshal([]byte(f.RefsJSON), &refs); err != nil {
		return Finding{}, fmt.Errorf("store: finding refs must be a JSON array of ids: %w", err)
	}
	if len(refs) > maxRefs {
		return Finding{}, fmt.Errorf("store: a finding may carry at most %d refs, got %d", maxRefs, len(refs))
	}
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, f.SessionID); err != nil {
			return err
		}
		if f.TaskID != "" {
			if _, err := getTask(ctx, q, f.SessionID, f.TaskID); err != nil {
				return err
			}
		}
		for _, ref := range refs {
			var n int
			if err := scan(ctx, q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM tasks WHERE session_id = ?1 AND id = ?2)
				+ (SELECT count(*) FROM findings WHERE session_id = ?1 AND id = ?2)`, f.SessionID, ref), &n); err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: ref %q names no task or finding in this session", ErrNotFound, ref)
			}
		}
		id, err := nextID(ctx, q, "findings", "F", f.SessionID)
		if err != nil {
			return err
		}
		f.ID = id
		if _, err := q.ExecContext(ctx, `INSERT INTO findings (session_id, id, task_id, author, text, created_at, refs_json, headline)
			VALUES (?,?,?,?,?,?,?,?)`, f.SessionID, f.ID, nullStr(f.TaskID), f.Author, f.Text, ts(f.CreatedAt), f.RefsJSON, f.Headline); err != nil {
			return err
		}
		data := map[string]any{"finding_id": f.ID, "task_id": f.TaskID, "chars": len([]rune(f.Text))}
		if f.Headline != "" {
			data["headline"] = f.Headline
		}
		return appendActorEvent(ctx, q, f.SessionID, a, EventFindingPosted, data)
	})
	if err != nil {
		return Finding{}, err
	}
	return f, nil
}

func queryFindings(ctx context.Context, q querier, tail string, args ...any) ([]Finding, error) {
	rows, err := q.QueryContext(ctx, `SELECT session_id, id, COALESCE(task_id,''), author, text, created_at, refs_json,
		COALESCE(retracted_at,''), retract_reason, retracted_by, origin, headline
		FROM findings `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		var f Finding
		var created, retracted string
		if err := scan(ctx, rows, &f.SessionID, &f.ID, &f.TaskID, &f.Author, &f.Text, &created, &f.RefsJSON,
			&retracted, &f.RetractReason, &f.RetractedBy, &f.Origin, &f.Headline); err != nil {
			return nil, err
		}
		f.CreatedAt = parseTS(created)
		if retracted != "" {
			f.RetractedAt = parseTS(retracted)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SessionFindings returns a session's findings in the order they were
// posted.
func (s *DB) SessionFindings(ctx context.Context, sessionID string) ([]Finding, error) {
	return queryFindings(ctx, s.db, `WHERE session_id = ? ORDER BY rowid`, sessionID)
}

func queryEvents(ctx context.Context, q querier, tail string, args ...any) ([]Event, error) {
	var out []Event
	err := eachEvent(ctx, q, tail, func(e Event) error { out = append(out, e); return nil }, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// eachEvent reads events one at a time, until do returns an error.
func eachEvent(ctx context.Context, q querier, tail string, do func(Event) error, args ...any) error {
	return eachEventData(ctx, q, "data_json", tail, do, args...)
}

// eachEventData is eachEvent with the data read through an SQL expression.
func eachEventData(ctx context.Context, q querier, data, tail string, do func(Event) error, args ...any) error {
	rows, err := q.QueryContext(ctx, `SELECT seq, at, COALESCE(session_id,''), COALESCE(run_id,''), agent, type, `+data+`
		FROM events `+tail, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var at string
		if err := scan(ctx, rows, &e.Seq, &at, &e.SessionID, &e.RunID, &e.Agent, &e.Type, &e.DataJSON); err != nil {
			return err
		}
		e.At = parseTS(at)
		if err := do(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// SessionEvents returns up to limit events of a session with a sequence
// number above afterSeq, oldest first (limit 0 means 10000).
func (s *DB) SessionEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 10000
	}
	return queryEvents(ctx, s.db, `WHERE session_id = ? AND seq > ? ORDER BY seq LIMIT ?`, sessionID, afterSeq, limit)
}

// SessionEventsTail returns the last n events of a session, oldest first.
func (s *DB) SessionEventsTail(ctx context.Context, sessionID string, n int) ([]Event, error) {
	if n <= 0 {
		n = 20
	}
	evs, err := queryEvents(ctx, s.db, `WHERE session_id = ? ORDER BY seq DESC LIMIT ?`, sessionID, n)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, nil
}

// RunEvents returns up to limit events recorded against one run, oldest
// first (limit 0 means 10000).
func (s *DB) RunEvents(ctx context.Context, runID string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 10000
	}
	return queryEvents(ctx, s.db, `WHERE run_id = ? ORDER BY seq LIMIT ?`, runID, limit)
}

// BoardState is a consistent snapshot of one session's board.
type BoardState struct {
	Session  Session
	Tasks    []Task
	Findings []Finding
	// Decisions are the session's decisions needed, in the order asked.
	Decisions []Decision
	// Directions are the person's directions to the session, in the order
	// given (directions.go).
	Directions []Direction
	// LastSeq is the highest event sequence number of the session at the
	// time of the snapshot (0 when it has none).
	LastSeq int64
}

// GetBoard loads a session with its tasks and findings in one read
// transaction, so the parts agree even while agents are writing. It returns
// ErrNotFound for an unknown session.
func (s *DB) GetBoard(ctx context.Context, sessionID string) (BoardState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BoardState{}, err
	}
	defer tx.Rollback() // read only
	ss, err := querySessions(ctx, tx, `WHERE id = ?`, sessionID)
	if err != nil {
		return BoardState{}, err
	}
	if len(ss) == 0 {
		return BoardState{}, ErrNotFound
	}
	b := BoardState{Session: ss[0]}
	if b.Tasks, err = queryTasks(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return BoardState{}, err
	}
	if b.Findings, err = queryFindings(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return BoardState{}, err
	}
	if b.Directions, err = queryDirections(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return b, err
	}
	if b.Decisions, err = queryDecisions(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return BoardState{}, err
	}
	if err := scan(ctx, tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?`, sessionID), &b.LastSeq); err != nil {
		return BoardState{}, err
	}
	return b, nil
}

// SessionVersion is a cheap fingerprint of a session's progress: it changes
// whenever an event is appended (every board change appends one) or a run of
// the session records anything. ended reports whether the session has
// finished. It returns ErrNotFound for an unknown session.
func (s *DB) SessionVersion(ctx context.Context, sessionID string) (version string, ended bool, err error) {
	var endedAt string
	var seq int64
	var nRows, nCalls int
	var callState string
	err = scan(ctx, s.db.QueryRowContext(ctx, `SELECT COALESCE(ended_at,''),
		(SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?1),
		(SELECT count(*) FROM rows WHERE run_id IN (SELECT id FROM runs WHERE session_id = ?1)),
		(SELECT count(*) FROM calls WHERE run_id IN (SELECT id FROM runs WHERE session_id = ?1)),
		(SELECT COALESCE(MAX(since), '') FROM agent_calls WHERE session_id = ?1)
		FROM sessions WHERE id = ?1`, sessionID), &endedAt, &seq, &nRows, &nCalls, &callState)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, err
	}
	if callState != "" {
		// A change of an agent's call state (in a call, queued) is progress
		// the viewer shows; the latest change time stands for all of them.
		return fmt.Sprintf("%d.%d.%d.%s/%s", seq, nRows, nCalls, endedAt, callState), endedAt != "", nil
	}
	return fmt.Sprintf("%d.%d.%d.%s", seq, nRows, nCalls, endedAt), endedAt != "", nil
}

// SessionRuns returns the runs of a session (planner, workers, reviewer),
// oldest first, as summaries with the task clipped to taskChars characters.
func (s *DB) SessionRuns(ctx context.Context, sessionID string, taskChars int) ([]RunSummary, error) {
	return summaries(ctx, s.db, taskChars, `WHERE r.session_id = ? ORDER BY r.started_at, r.id`, sessionID)
}

// RunsByRole returns up to limit runs with the given agent role, newest
// first, as summaries with the task clipped to taskChars characters.
func (s *DB) RunsByRole(ctx context.Context, role string, limit, taskChars int) ([]RunSummary, error) {
	if limit <= 0 {
		limit = 200
	}
	return summaries(ctx, s.db, taskChars, `WHERE r.agent_role = ? ORDER BY r.started_at DESC, r.id DESC LIMIT ?`, role, limit)
}

// EventRunnerHeartbeat is appended by a runner every so often while it runs,
// so a session whose runner died can be told from one that is busy.
const EventRunnerHeartbeat = "runner_heartbeat"

// EventStopRequested records a request to stop a running session (data:
// reason). The runner checks for it and ends the session as cancelled.
const EventStopRequested = "stop_requested"

// RequestStop records a request that a session stop. It fails with
// ErrSessionEnded if the session has already ended. Recording it does not
// end the session: the runner does, when it next checks (see StopState),
// or EndSession for a session no runner holds.
func (s *DB) RequestStop(ctx context.Context, id, reason string, a Actor) error {
	return s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, id); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventStopRequested, map[string]any{"reason": reason})
	})
}

// StopState is what a runner or a stop command needs to know about a
// session: whether a runner took it on, whether a stop was requested (the
// first request's actor and reason), and whether it has ended.
type StopState struct {
	Started   bool
	RunnerPID int
	// LastBeat is when the runner last showed it was alive: its newest
	// runner_heartbeat event, session_started, or runner_resumed. Zero before a start.
	LastBeat  time.Time
	Requested bool
	By        string
	Reason    string
	Ended     bool
	Outcome   string
}

// StopState reads a session's StopState in one query.
func (s *DB) StopState(ctx context.Context, id string) (StopState, error) {
	return stopState(ctx, s.db, id)
}

func stopState(ctx context.Context, q querier, id string) (StopState, error) {
	var st StopState
	var ended, startData, runnerData, stopAgent, stopData, beat sql.NullString
	// The runner's pid is the latest runner's: the one that started the
	// session, or one that took it over later (runner_resumed, park.go).
	// Started and a stop request count only for the current goal: a
	// follow-on goal just run waits for its own runner, and a stop that
	// ended an earlier goal does not stop it (goals.go).
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(ended_at,''), outcome,
		(SELECT data_json FROM events WHERE session_id = ?1 AND type = ?2 AND seq > `+goalStartSQL+` ORDER BY seq LIMIT 1),
		(SELECT data_json FROM events WHERE session_id = ?1 AND type IN (?2, ?5) ORDER BY seq DESC LIMIT 1),
		(SELECT agent FROM events WHERE session_id = ?1 AND type = ?3 AND seq > `+goalStartSQL+` ORDER BY seq LIMIT 1),
		(SELECT data_json FROM events WHERE session_id = ?1 AND type = ?3 AND seq > `+goalStartSQL+` ORDER BY seq LIMIT 1),
		(SELECT at FROM events WHERE session_id = ?1 AND type IN (?2, ?4, ?5) ORDER BY seq DESC LIMIT 1)
		FROM sessions WHERE id = ?1`, id, EventSessionStarted, EventStopRequested, EventRunnerHeartbeat, EventRunnerResumed), &ended, &st.Outcome, &startData, &runnerData, &stopAgent, &stopData, &beat)
	if errors.Is(err, sql.ErrNoRows) {
		return st, fmt.Errorf("%w: no session %q", ErrNotFound, id)
	}
	if err != nil {
		return st, err
	}
	st.Ended = ended.String != ""
	if beat.Valid {
		st.LastBeat = parseTS(beat.String)
	}
	if startData.Valid {
		st.Started = true
		var d struct {
			PID int `json:"pid"`
		}
		json.Unmarshal([]byte(runnerData.String), &d)
		st.RunnerPID = d.PID
	}
	if stopData.Valid {
		st.Requested, st.By = true, stopAgent.String
		var d struct {
			Reason string `json:"reason"`
		}
		json.Unmarshal([]byte(stopData.String), &d)
		st.Reason = d.Reason
	}
	return st, nil
}

// EndSession ends a session that no runner is going to end (it was never
// taken on, or its runner is gone): in one transaction it returns every
// claimed task to the open queue, then records the outcome as
// FinishSession does. It returns how many tasks it released.
func (s *DB) EndSession(ctx context.Context, id, outcome, detail string, a Actor) (int, error) {
	if outcome == "" {
		return 0, errors.New("store: EndSession needs an outcome")
	}
	released := 0
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, id); err != nil {
			return err
		}
		tasks, err := queryTasks(ctx, q, `WHERE session_id = ? AND status = ? ORDER BY rowid`, id, TaskClaimed)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = '', claimed_at = NULL WHERE session_id = ? AND id = ?`,
				TaskOpen, id, t.ID); err != nil {
				return err
			}
			if err := appendActorEvent(ctx, q, id, a, EventTaskReleased, map[string]any{"task_id": t.ID, "worker": t.ClaimedBy, "reason": "the session was ended"}); err != nil {
				return err
			}
			released++
		}
		if err := cancelPending(ctx, q, id, "the session was ended before anyone answered", a); err != nil {
			return err
		}
		now := time.Now()
		if _, err := q.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, outcome = ? WHERE id = ?`, ts(now), outcome, id); err != nil {
			return err
		}
		if err := endCurrentGoal(ctx, q, id, outcome, detail, now, a); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, id, a, EventSessionEnded, map[string]any{"outcome": outcome, "detail": detail})
	})
	if err != nil {
		released = 0
	}
	return released, err
}

// RunningSession is a session that has not ended, for finding orphans: one
// whose runner never started or has gone quiet.
type RunningSession struct {
	Session
	StopState
	LastEventAt time.Time
}

// RunningSessions returns every session that has not ended, oldest first.
// Drafts are left out: nothing runs until the person runs one.
func (s *DB) RunningSessions(ctx context.Context) ([]RunningSession, error) {
	ss, err := querySessions(ctx, s.db, `WHERE (ended_at IS NULL OR ended_at = '') AND draft = 0 ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	out := make([]RunningSession, 0, len(ss))
	for _, sess := range ss {
		rs := RunningSession{Session: sess}
		if rs.StopState, err = s.StopState(ctx, sess.ID); err != nil {
			return nil, err
		}
		var last sql.NullString
		if err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT at FROM events WHERE session_id = ? ORDER BY seq DESC LIMIT 1`, sess.ID), &last); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if last.Valid {
			rs.LastEventAt = parseTS(last.String)
		}
		out = append(out, rs)
	}
	return out, nil
}

// SessionSnapshot is a session's state read in one transaction, so its
// parts agree with each other even while the session runs.
type SessionSnapshot struct {
	Session  Session
	Tasks    TaskCounts
	Findings int
	Runs     []RunSummary
	Events   []Event // every event, oldest first
	Stop     StopState
	// Decisions are the session's decisions needed, in the order asked.
	Decisions []Decision
	// Directions are the person's directions to the session, in the order
	// given (directions.go).
	Directions []Direction
}

// Snapshot reads a SessionSnapshot, with run tasks clipped to taskChars
// characters.
func (s *DB) Snapshot(ctx context.Context, sessionID string, taskChars int) (SessionSnapshot, error) {
	var snap SessionSnapshot
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return snap, err
	}
	defer tx.Rollback() // read only
	ss, err := querySessions(ctx, tx, `WHERE id = ?`, sessionID)
	if err != nil {
		return snap, err
	}
	if len(ss) == 0 {
		return snap, ErrNotFound
	}
	snap.Session = ss[0]
	if snap.Tasks, err = taskCounts(ctx, tx, sessionID); err != nil {
		return snap, err
	}
	if err := scan(ctx, tx.QueryRowContext(ctx, `SELECT count(*) FROM findings WHERE session_id = ?`, sessionID), &snap.Findings); err != nil {
		return snap, err
	}
	if snap.Runs, err = summaries(ctx, tx, taskChars, `WHERE r.session_id = ? ORDER BY r.started_at, r.id`, sessionID); err != nil {
		return snap, err
	}
	if snap.Events, err = queryEvents(ctx, tx, `WHERE session_id = ? ORDER BY seq`, sessionID); err != nil {
		return snap, err
	}
	if snap.Stop, err = stopState(ctx, tx, sessionID); err != nil {
		return snap, err
	}
	if snap.Directions, err = queryDirections(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return snap, err
	}
	if snap.Decisions, err = queryDecisions(ctx, tx, `WHERE session_id = ? ORDER BY rowid`, sessionID); err != nil {
		return snap, err
	}
	return snap, nil
}
