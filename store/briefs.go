package store

// Schema version 5: the brief recorded with each session, and the
// "decision needed" items agents post for the person (build plan track D).
//
// A decision needed is a question an agent (or the runner, or the approval
// gate) puts to the person, with a short list of options and its own
// default. When it concerns a task, the task is moved to the waiting state
// in the same transaction: no worker can claim it until the decision is
// answered, defaulted after its waiting limit, or cancelled when the
// session ends. Every change appends its event in the same transaction, as
// for the rest of the board.
//
// Every text here comes from a model or a page: it is stored as data, capped
// in length, and never interpreted.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// TaskWaiting is the status of a task paused until a person answers a
// decision about it. A waiting task is not claimable.
const TaskWaiting = "waiting"

// Decision statuses.
const (
	DecisionPending   = "pending"
	DecisionAnswered  = "answered"
	DecisionDefaulted = "defaulted" // nobody answered within the waiting limit; the default applied
	DecisionCancelled = "cancelled" // the session ended (or the task was dropped) first
)

// Events for decisions.
const (
	EventDecisionNeeded    = "decision_needed"
	EventDecisionAnswered  = "decision_answered"
	EventDecisionDefaulted = "decision_defaulted"
	EventDecisionCancelled = "decision_cancelled"
	// EventSiteNeeded: one more task needs the website of a request
	// (SiteNeed); EventSiteSeen: the person has seen such needs.
	EventSiteNeeded   = "site_needed"
	EventSiteSeen     = "site_needs_seen"
	EventTaskWaiting  = "task_waiting"
	EventTaskReopened = "task_reopened"
)

// Caps on decision text.
const (
	MaxDecisionQuestion = 2000
	MaxDecisionOption   = 200
	MaxDecisionOptions  = 5
	MaxDecisionNote     = 2000
	MaxDecisionContext  = 4000
	MaxDecisionBy       = 200
	// MaxDecisionsPerSession bounds how many questions one session may put
	// to the person in all.
	MaxDecisionsPerSession = 20
	// MaxBriefJSON caps a stored brief.
	MaxBriefJSON = 64 << 10
)

// ErrDecisionState is returned when a decision is not pending (already
// answered, defaulted or cancelled) and so cannot be answered.
var ErrDecisionState = errors.New("store: the decision is no longer waiting for an answer")

// Decision is one "decision needed" item.
type Decision struct {
	SessionID string
	ID        string // D1, D2, ...
	// TaskID is the task the decision concerns, paused while it waits;
	// empty for a question about the whole plan or a held tool call.
	TaskID  string
	Kind    string // who asked and why (board package constants)
	AskedBy string // agent name
	RunID   string // the run that asked
	// Question, Options and Default are the asker's.
	Question string
	Options  []string
	Default  string
	// FailOption, when set, is the option that resolves the task as
	// failed (with Context as its result) instead of reopening it.
	FailOption string
	// Context is extra text kept with the decision (for a failed task, the
	// reason it failed).
	Context   string
	CreatedAt time.Time
	// WaitUntil is when the default applies if nobody has answered. Zero
	// means the decision is held: it waits for the person with no time
	// limit, and no default ever applies by itself.
	WaitUntil  time.Time
	Status     string
	Answer     string
	Note       string
	AnsweredBy string
	AnsweredAt time.Time
	// DefaultedAt is when the default applied because nobody answered in
	// time (zero if it never did). A decision answered after its default
	// applied (a late answer) has Status answered and DefaultedAt set, so
	// the record shows both.
	DefaultedAt time.Time
	// Of a request for a website (siteask.go): what the agent would do there,
	// and what points to it. Empty in one made before schema version 14.
	Why, Evidence string
	// Needs are the further tasks that need the site, NeedsSeen how many of
	// them the person has had before them.
	Needs     []SiteNeed
	NeedsSeen int
	// Answers are all the answers the person gave, the one that holds last.
	Answers []SiteAnswer
}

// Resolved reports whether the decision has an answer that applies
// (answered or defaulted).
func (d Decision) Resolved() bool {
	return d.Status == DecisionAnswered || d.Status == DecisionDefaulted
}

// Held reports whether the decision waits for the person with no time
// limit (no default applies by itself).
func (d Decision) Held() bool { return d.WaitUntil.IsZero() }

// Late reports whether the decision was answered after its default had
// already applied.
func (d Decision) Late() bool { return d.Status == DecisionAnswered && !d.DefaultedAt.IsZero() }

// Answerable reports whether a person can still answer the decision: it is
// waiting, or its default applied and nobody has answered it since (a late
// answer can still change what happens).
func (d Decision) Answerable() bool {
	return d.Status == DecisionPending || d.Status == DecisionDefaulted
}

// cleanText trims s and checks it: required, at most max characters, valid
// UTF-8 and no NUL.
func cleanText(name, s string, required bool, max int) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "" && required:
		return "", fmt.Errorf("store: %s is required", name)
	case !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0:
		return "", fmt.Errorf("store: %s is not valid text", name)
	case utf8.RuneCountInString(s) > max:
		return "", fmt.Errorf("store: %s is %d characters; the limit is %d", name, utf8.RuneCountInString(s), max)
	}
	return s, nil
}

// CheckDecisionOptions validates a question's options and default: two to
// MaxDecisionOptions distinct one-line options, and a default that is one
// of them. It returns the cleaned options.
func CheckDecisionOptions(options []string, def string) ([]string, string, error) {
	if len(options) < 2 || len(options) > MaxDecisionOptions {
		return nil, "", fmt.Errorf("store: a decision needs 2 to %d options, got %d", MaxDecisionOptions, len(options))
	}
	out := make([]string, 0, len(options))
	for i, o := range options {
		o, err := cleanText(fmt.Sprintf("option %d", i+1), o, true, MaxDecisionOption)
		if err != nil {
			return nil, "", err
		}
		if strings.ContainsAny(o, "\r\n") {
			return nil, "", fmt.Errorf("store: option %d must be one line", i+1)
		}
		if slices.Contains(out, o) {
			return nil, "", fmt.Errorf("store: option %q is given twice", o)
		}
		out = append(out, o)
	}
	def = strings.TrimSpace(def)
	if !slices.Contains(out, def) {
		return nil, "", fmt.Errorf("store: the default %q is not one of the options", def)
	}
	return out, def, nil
}

// AskDecision records a decision needed and returns it with its id. When
// TaskID is set the task is moved to waiting in the same transaction: with
// worker set, the task must be claimed by that worker (a worker asking about
// its own task); with worker empty, it must be open (the planner asking
// about a task no one has started). A zero WaitUntil holds the decision
// for the person with no time limit. A request for a website is asked with
// AskSite, which words it.
func (s *DB) AskDecision(ctx context.Context, d Decision, worker string, a Actor) (Decision, error) {
	if d.Kind == KindSiteRequest {
		return Decision{}, errors.New("store: a request for a site is made with AskSite")
	}
	return s.askDecision(ctx, d, worker, a, nil)
}

// askDecision is AskDecision for any kind; first, when set, may refuse it
// inside the transaction, or settle it with nothing asked.
func (s *DB) askDecision(ctx context.Context, d Decision, worker string, a Actor, first func(q execQuerier, sess Session) (settled bool, err error)) (Decision, error) {
	var err error
	if d.Question, err = cleanText("the question", d.Question, true, MaxDecisionQuestion); err != nil {
		return Decision{}, err
	}
	if d.Options, d.Default, err = CheckDecisionOptions(d.Options, d.Default); err != nil {
		return Decision{}, err
	}
	if d.FailOption != "" && !slices.Contains(d.Options, d.FailOption) {
		return Decision{}, errors.New("store: the fail option is not one of the options")
	}
	if d.Context, err = cleanText("the context", d.Context, false, MaxDecisionContext); err != nil {
		return Decision{}, err
	}
	if strings.TrimSpace(d.Kind) == "" || d.Kind == KindDirection {
		return Decision{}, errors.New("store: a decision needs a kind (not " + KindDirection + ")")
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	if d.AskedBy == "" {
		d.AskedBy = a.Agent
	}
	if d.RunID == "" {
		d.RunID = a.RunID
	}
	d.Status, d.Answer, d.Note, d.AnsweredBy, d.AnsweredAt, d.DefaultedAt = DecisionPending, "", "", "", time.Time{}, time.Time{}
	opts, _ := json.Marshal(d.Options)
	err = s.writeTx(ctx, func(q execQuerier) error {
		sess, err := sessionOpen(ctx, q, d.SessionID)
		if err != nil {
			return err
		}
		if first != nil {
			if settled, err := first(q, sess); settled || err != nil {
				return err
			}
		}
		var n int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM board_decisions WHERE session_id = ? AND kind <> ?`, d.SessionID, KindDirection), &n); err != nil {
			return err
		}
		if n >= MaxDecisionsPerSession {
			return fmt.Errorf("store: this session has already asked %d questions, the most allowed", n)
		}
		if d.TaskID != "" {
			if err := pauseTask(ctx, q, d.SessionID, d.TaskID, worker); err != nil {
				return err
			}
		}
		id, err := nextID(ctx, q, "board_decisions", "D", d.SessionID)
		if err != nil {
			return err
		}
		d.ID = id
		if _, err := q.ExecContext(ctx, `INSERT INTO board_decisions (session_id, id, task_id, kind, asked_by, run_id, question,
			options_json, default_option, fail_option, context, created_at, wait_until, status, why, evidence) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.SessionID, d.ID, nullStr(d.TaskID), d.Kind, d.AskedBy, d.RunID, d.Question, string(opts), d.Default, d.FailOption,
			d.Context, ts(d.CreatedAt), tsOrEmpty(d.WaitUntil), d.Status, d.Why, d.Evidence); err != nil {
			return err
		}
		data := map[string]any{"decision_id": d.ID, "kind": d.Kind, "question": clipStr(d.Question, 300),
			"options": d.Options, "default": d.Default, "wait_until": tsOrEmpty(d.WaitUntil)}
		if d.Held() {
			data["held"] = true
		}
		if d.TaskID != "" {
			data["task_id"] = d.TaskID
		}
		if err := appendActorEvent(ctx, q, d.SessionID, a, EventDecisionNeeded, data); err != nil {
			return err
		}
		if d.TaskID != "" {
			return appendActorEvent(ctx, q, d.SessionID, a, EventTaskWaiting, map[string]any{"task_id": d.TaskID, "decision_id": d.ID})
		}
		return nil
	})
	if err != nil {
		return Decision{}, err
	}
	return d, nil
}

// pauseTask moves a task to waiting: the one worker has claimed, or with
// worker empty an open one. q is inside a write transaction.
func pauseTask(ctx context.Context, q execQuerier, sessionID, taskID, worker string) error {
	t, err := getTask(ctx, q, sessionID, taskID)
	if err != nil {
		return err
	}
	switch {
	case worker != "" && (t.Status != TaskClaimed || t.ClaimedBy != worker):
		return fmt.Errorf("%w: task %s is %s, not claimed by %s", ErrTaskState, t.ID, t.Status, worker)
	case worker == "" && t.Status != TaskOpen:
		return fmt.Errorf("%w: task %s is %s; only an open task can be paused for a question", ErrTaskState, t.ID, t.Status)
	}
	_, err = q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = '', claimed_at = NULL WHERE session_id = ? AND id = ?`,
		TaskWaiting, sessionID, taskID)
	return err
}

// AnswerDecision records a person's answer to a decision: answer must be
// one of its options; note is optional free text; by says who. A task the
// decision paused is reopened (or, for the decision's fail option, marked
// failed) in the same transaction.
//
// A decision whose default already applied can still be answered (a late
// answer): it is recorded as answered, keeping when the default applied
// (DefaultedAt). When the late answer differs from the default and the
// default left the task failed, the task is reopened for one more attempt,
// in the same transaction; otherwise the task is left as it is and the
// answer reaches whoever acts next (the runner wakes the planner for it).
//
// The answer to a request for a website can be changed whenever the person
// likes, also once the session has ended (Decision.Changeable): the team may
// use the site, or no longer, from then on, in the goals that follow too. Like
// a late answer that reopens no task.
//
// The error wraps ErrDecisionState when the decision was answered already
// or cancelled, and ErrSessionEnded when the session has ended.
func (s *DB) AnswerDecision(ctx context.Context, sessionID, id, answer, note, by string, a Actor) (Decision, error) {
	var err error
	if note, err = cleanText("the note", note, false, MaxDecisionNote); err != nil {
		return Decision{}, err
	}
	if by, err = cleanText("who answered", by, true, MaxDecisionBy); err != nil {
		return Decision{}, err
	}
	answer = strings.TrimSpace(answer)
	err = s.writeTx(ctx, func(q execQuerier) error {
		d, err := getDecision(ctx, q, sessionID, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err != nil || !d.Changeable() {
			if _, err := sessionOpen(ctx, q, sessionID); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		if !d.Answerable() && !(d.Changeable() && (answer != d.Answer || d.Status == DecisionCancelled)) {
			return fmt.Errorf("%w: %s is %s", ErrDecisionState, d.ID, d.Status)
		}
		if !slices.Contains(d.Options, answer) {
			return fmt.Errorf("store: %q is not one of the options of %s (%s)", answer, d.ID, strings.Join(d.Options, " | "))
		}
		if d.Status == DecisionPending {
			d.Status, d.Answer, d.Note, d.AnsweredBy, d.AnsweredAt = DecisionAnswered, answer, note, by, time.Now()
			return applyResolution(ctx, q, d, a)
		}
		return applyLateAnswer(ctx, q, d, answer, note, by, a)
	})
	if err != nil {
		return Decision{}, err
	}
	return getDecision(ctx, s.db, sessionID, id)
}

// applyLateAnswer records an answer to a decision whose default already
// applied, or another answer to a request for a website, and reopens a task the
// default left failed when the answer is not the fail option. q is inside a
// write transaction.
func applyLateAnswer(ctx context.Context, q execQuerier, d Decision, answer, note, by string, a Actor) error {
	was, before := d.Answer, d.Status
	noteBefore := d.Note
	d.Status, d.Answer, d.Note, d.AnsweredBy, d.AnsweredAt = DecisionAnswered, answer, note, by, time.Now()
	if _, err := q.ExecContext(ctx, `UPDATE board_decisions SET status = ?, answer = ?, note = ?, answered_by = ?, answered_at = ?
		WHERE session_id = ? AND id = ?`, d.Status, d.Answer, d.Note, d.AnsweredBy, ts(d.AnsweredAt), d.SessionID, d.ID); err != nil {
		return err
	}
	data := map[string]any{"decision_id": d.ID, "status": d.Status, "answer": d.Answer, "by": d.AnsweredBy}
	if before == DecisionDefaulted {
		data["late"], data["default_applied"] = true, was
	} else {
		data["changed_from"] = cmp.Or(was, before)
		if before == DecisionAnswered && noteBefore != clipStr(noteBefore, 300) {
			data["note_before"] = noteBefore // the event of that answer has only its start
		}
	}
	if d.TaskID != "" {
		data["task_id"] = d.TaskID
	}
	if d.Note != "" {
		data["note"] = clipStr(d.Note, 300)
	}
	if err := appendActorEvent(ctx, q, d.SessionID, a, EventDecisionAnswered, data); err != nil {
		return err
	}
	if d.TaskID == "" || d.FailOption == "" || was != d.FailOption || answer == d.FailOption {
		return nil
	}
	t, err := getTask(ctx, q, d.SessionID, d.TaskID)
	if err != nil || t.Status != TaskFailed {
		return err // the task moved on (dropped, invalidated, reopened): nothing to undo
	}
	if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = '', claimed_at = NULL, done_at = NULL WHERE session_id = ? AND id = ?`,
		TaskOpen, d.SessionID, d.TaskID); err != nil {
		return err
	}
	// decision_id makes TaskResumes count it: one more attempt.
	return appendActorEvent(ctx, q, d.SessionID, a, EventTaskReopened, map[string]any{"task_id": d.TaskID, "decision_id": d.ID,
		"status": "answered late", "late": true})
}

// DefaultDecision applies a pending decision's default because nobody
// answered within its waiting limit; it refuses before WaitUntil unless
// now is past it. The decision is recorded as defaulted, with no one as
// the answerer.
func (s *DB) DefaultDecision(ctx context.Context, sessionID, id string, now time.Time, a Actor) (Decision, error) {
	return s.resolveDecision(ctx, sessionID, id, a, func(d *Decision) error {
		if d.Held() {
			return fmt.Errorf("%w: %s is held for the person; no default applies by itself", ErrDecisionState, d.ID)
		}
		if now.Before(d.WaitUntil) {
			return fmt.Errorf("%w: %s still waits until %s", ErrDecisionState, d.ID, ts(d.WaitUntil))
		}
		d.Status, d.Answer, d.Note, d.AnsweredBy = DecisionDefaulted, d.Default, "", ""
		return nil
	})
}

// CancelDecision cancels one pending decision (for example a held tool
// call whose run ended while it waited), reopening a task it paused.
func (s *DB) CancelDecision(ctx context.Context, sessionID, id, reason string, a Actor) (Decision, error) {
	return s.resolveDecision(ctx, sessionID, id, a, func(d *Decision) error {
		d.Status, d.Note = DecisionCancelled, clipStr(reason, MaxDecisionNote)
		return nil
	})
}

func (s *DB) resolveDecision(ctx context.Context, sessionID, id string, a Actor, set func(*Decision) error) (Decision, error) {
	var d Decision
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		if d, err = getDecision(ctx, q, sessionID, id); err != nil {
			return err
		}
		if d.Status != DecisionPending {
			return fmt.Errorf("%w: %s is %s", ErrDecisionState, d.ID, d.Status)
		}
		if err := set(&d); err != nil {
			return err
		}
		d.AnsweredAt = time.Now()
		if d.Status == DecisionDefaulted {
			d.DefaultedAt = d.AnsweredAt
		}
		return applyResolution(ctx, q, d, a)
	})
	if err != nil {
		return Decision{}, err
	}
	return d, nil
}

// applyResolution writes d's new status and its effect on the task it
// paused, with their events. q is inside a write transaction.
func applyResolution(ctx context.Context, q execQuerier, d Decision, a Actor) error {
	if _, err := q.ExecContext(ctx, `UPDATE board_decisions SET status = ?, answer = ?, note = ?, answered_by = ?, answered_at = ?
		WHERE session_id = ? AND id = ?`, d.Status, d.Answer, d.Note, d.AnsweredBy, ts(d.AnsweredAt), d.SessionID, d.ID); err != nil {
		return err
	}
	typ := map[string]string{DecisionAnswered: EventDecisionAnswered, DecisionDefaulted: EventDecisionDefaulted,
		DecisionCancelled: EventDecisionCancelled}[d.Status]
	data := map[string]any{"decision_id": d.ID, "status": d.Status}
	if d.TaskID != "" {
		data["task_id"] = d.TaskID
	}
	if d.Status != DecisionCancelled {
		data["answer"] = d.Answer
	}
	if d.AnsweredBy != "" {
		data["by"] = d.AnsweredBy
	}
	if d.Note != "" {
		data["note"] = clipStr(d.Note, 300)
	}
	if err := appendActorEvent(ctx, q, d.SessionID, a, typ, data); err != nil {
		return err
	}
	if d.TaskID == "" {
		return nil
	}
	t, err := getTask(ctx, q, d.SessionID, d.TaskID)
	if err != nil || t.Status != TaskWaiting {
		return err // the task moved on (dropped): nothing to resume
	}
	if d.Status != DecisionCancelled && d.FailOption != "" && d.Answer == d.FailOption {
		result := d.Context
		if result == "" {
			result = "failed"
		}
		if d.Status == DecisionDefaulted {
			result += " (left failed: nobody answered decision " + d.ID + " in time, and that was its default)"
		} else {
			result += " (left failed by " + d.AnsweredBy + ", decision " + d.ID + ")"
		}
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, result = ?, done_at = ? WHERE session_id = ? AND id = ?`,
			TaskFailed, result, ts(time.Now()), d.SessionID, d.TaskID); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, d.SessionID, a, EventTaskCompleted, map[string]any{"task_id": d.TaskID,
			"status": TaskFailed, "decision_id": d.ID, "result_chars": utf8.RuneCountInString(result)})
	}
	if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ? WHERE session_id = ? AND id = ?`, TaskOpen, d.SessionID, d.TaskID); err != nil {
		return err
	}
	return appendActorEvent(ctx, q, d.SessionID, a, EventTaskReopened, map[string]any{"task_id": d.TaskID, "decision_id": d.ID, "status": d.Status})
}

// cancelPending cancels every pending decision of a session and returns
// every waiting task to the open queue, inside an ending transaction, so a
// session never ends with a question still open or a task held waiting.
func cancelPending(ctx context.Context, q execQuerier, sessionID, reason string, a Actor) error {
	ds, err := queryDecisions(ctx, q, `WHERE session_id = ? AND status = ? ORDER BY rowid`, sessionID, DecisionPending)
	if err != nil {
		return err
	}
	for _, d := range ds {
		d.Status, d.Note, d.AnsweredAt = DecisionCancelled, reason, time.Now()
		if err := applyResolution(ctx, q, d, a); err != nil {
			return err
		}
	}
	// Any task still waiting (its decision resolved but not yet applied
	// cannot happen; this covers a waiting task with no pending decision).
	tasks, err := queryTasks(ctx, q, `WHERE session_id = ? AND status = ? ORDER BY rowid`, sessionID, TaskWaiting)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ? WHERE session_id = ? AND id = ?`, TaskOpen, sessionID, t.ID); err != nil {
			return err
		}
		if err := appendActorEvent(ctx, q, sessionID, a, EventTaskReopened, map[string]any{"task_id": t.ID, "reason": reason}); err != nil {
			return err
		}
	}
	return nil
}

// decisionCols reads a decision; defaulted_at is derived from its
// decision_defaulted event (when its default applied), so a late answer
// keeps that record without a column of its own.
const decisionCols = `session_id, id, COALESCE(task_id,''), kind, asked_by, run_id, question, options_json, default_option,
	fail_option, context, created_at, wait_until, status, answer, note, answered_by, COALESCE(answered_at,''),
	COALESCE((SELECT e.at FROM events e WHERE e.session_id = board_decisions.session_id AND e.type = 'decision_defaulted'
		AND json_extract(e.data_json, '$.decision_id') = board_decisions.id ORDER BY e.seq LIMIT 1), ''), why, evidence`

func queryDecisions(ctx context.Context, q querier, tail string, args ...any) ([]Decision, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+decisionCols+` FROM board_decisions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		var opts, created, until, answered, defaulted string
		if err := scan(ctx, rows, &d.SessionID, &d.ID, &d.TaskID, &d.Kind, &d.AskedBy, &d.RunID, &d.Question, &opts, &d.Default,
			&d.FailOption, &d.Context, &created, &until, &d.Status, &d.Answer, &d.Note, &d.AnsweredBy, &answered, &defaulted,
			&d.Why, &d.Evidence); err != nil {
			return nil, err
		}
		if d.Kind == KindDirection {
			continue // the person's directions share the table (directions.go)
		}
		json.Unmarshal([]byte(opts), &d.Options)
		d.CreatedAt, d.WaitUntil = parseTS(created), parseTS(until)
		if answered != "" {
			d.AnsweredAt = parseTS(answered)
		}
		if defaulted != "" {
			d.DefaultedAt = parseTS(defaulted)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, siteEvents(ctx, q, out)
}

func getDecision(ctx context.Context, q querier, sessionID, id string) (Decision, error) {
	ds, err := queryDecisions(ctx, q, `WHERE session_id = ? AND id = ?`, sessionID, id)
	if err != nil {
		return Decision{}, err
	}
	if len(ds) == 0 {
		return Decision{}, fmt.Errorf("%w: no decision %q in this session", ErrNotFound, id)
	}
	return ds[0], nil
}

// GetDecision loads one decision; the error wraps ErrNotFound when it does
// not exist.
func (s *DB) GetDecision(ctx context.Context, sessionID, id string) (Decision, error) {
	return getDecision(ctx, s.db, sessionID, id)
}

// SessionDecisions returns a session's decisions in the order they were
// asked.
func (s *DB) SessionDecisions(ctx context.Context, sessionID string) ([]Decision, error) {
	return queryDecisions(ctx, s.db, `WHERE session_id = ? ORDER BY rowid`, sessionID)
}

// WaitingDecisions counts, for every session that has not ended, the
// decisions waiting for the person's answer (pending). Sessions with none
// are left out.
func (s *DB) WaitingDecisions(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.session_id, count(*) FROM board_decisions d JOIN sessions s ON s.id = d.session_id
		WHERE d.status = ? AND d.kind <> ? AND s.ended_at IS NULL GROUP BY d.session_id`, DecisionPending, KindDirection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := scan(ctx, rows, &id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// tsOrEmpty is ts, or "" for the zero time (a held decision has no
// waiting limit).
func tsOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return ts(t)
}

// TaskResumes counts how many times a decision reopened a task: the runner
// gives a task that many attempts beyond its limit, so a question does not
// use one up.
func (s *DB) TaskResumes(ctx context.Context, sessionID, taskID string) (int, error) {
	var n int
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id = ? AND type = ?
		AND json_extract(data_json, '$.task_id') = ? AND json_extract(data_json, '$.decision_id') IS NOT NULL`,
		sessionID, EventTaskReopened, taskID), &n)
	return n, err
}

// BriefRecord is the brief stored with a session: its JSON (the board
// package's Brief) and who set it.
type BriefRecord struct {
	SessionID string
	CreatedAt time.Time
	SetBy     string
	JSON      string
}

// SessionBrief returns the brief stored with a session. The error wraps
// ErrNotFound when the session has none (it was recorded before schema
// version 5).
func (s *DB) SessionBrief(ctx context.Context, sessionID string) (BriefRecord, error) {
	b := BriefRecord{SessionID: sessionID}
	var created string
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT created_at, set_by, brief_json FROM session_briefs WHERE session_id = ?`, sessionID),
		&created, &b.SetBy, &b.JSON)
	if errors.Is(err, sql.ErrNoRows) {
		return b, fmt.Errorf("%w: session %s has no recorded brief", ErrNotFound, sessionID)
	}
	if err != nil {
		return b, err
	}
	b.CreatedAt = parseTS(created)
	return b, nil
}

// insertBrief stores a session's brief inside CreateSession's transaction.
func insertBrief(ctx context.Context, q execQuerier, sess Session) error {
	if sess.BriefJSON == "" {
		return nil
	}
	if len(sess.BriefJSON) > MaxBriefJSON || !json.Valid([]byte(sess.BriefJSON)) {
		return errors.New("store: the session brief is not valid JSON or is too long")
	}
	_, err := q.ExecContext(ctx, `INSERT INTO session_briefs (session_id, created_at, set_by, brief_json) VALUES (?,?,?,?)`,
		sess.ID, ts(sess.StartedAt), clipStr(sess.BriefSetBy, MaxDecisionBy), sess.BriefJSON)
	return err
}
