package store

// Directions from the person: the other direction to a decision needed.
// The person tells a running session something (what to change, that it
// has got confused, to replan), addressed to the session, the planner or
// one task. A direction is free text recorded with who gave it and when;
// the runner puts it in front of the planner at its next wake, or of the
// worker that next takes the task it names, and records when and to whom
// it was delivered.
//
// A direction may also ask for one action, applied through the board's
// existing rules and nothing else:
//
//   - replan: the runner wakes the planner for it (the wake counts against
//     the planner wake limit like any other);
//   - cancel: the named task is dropped, by the same rule as the planner's
//     drop_task (open, claimed or waiting tasks only);
//   - reopen: a failed task is opened again for one more attempt, as the
//     "try it once more" answer to a failed task gives it.
//
// It is not a privilege: it carries no settings, so it cannot raise a
// limit, name a tool or a folder, or touch the approval gate.
//
// Directions share the board_decisions table (no schema change): kind
// "direction", ids P1, P2, ...; question holds the text, answer the action,
// context who it is for; status is posted until delivered. Every change
// appends its event in the same transaction.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// KindDirection is the board_decisions kind of a person's direction.
const KindDirection = "direction"

// Direction actions.
const (
	DirectionNote   = ""       // text only
	DirectionReplan = "replan" // wake the planner for it
	DirectionCancel = "cancel" // drop the named task
	DirectionReopen = "reopen" // reopen the named failed task for one more attempt
)

// Direction statuses.
const (
	DirectionPosted    = "posted"    // not yet put in front of an agent
	DirectionDelivered = "delivered" // shown to DeliveredTo at DeliveredAt
)

// Direction addressees.
const (
	DirectedToSession = "session"
	DirectedToPlanner = "planner"
	DirectedToTask    = "task"
)

// Direction events.
const (
	EventDirectionPosted    = "direction_posted"
	EventDirectionDelivered = "direction_delivered"
)

// Caps on directions.
const (
	MaxDirectionText        = 2000
	MaxDirectionsPerSession = 20
)

// Direction is one direction from the person.
type Direction struct {
	SessionID string
	ID        string // P1, P2, ...
	// To is who it is for: session, planner or task (TaskID set).
	To     string
	TaskID string
	Text   string
	Action string // "", replan, cancel, reopen
	By     string // who gave it, in their own words
	// Result says what the action did (empty for none).
	Result    string
	CreatedAt time.Time
	Status    string
	// DeliveredTo and DeliveredAt: the agent it was put in front of, and
	// when.
	DeliveredTo string
	DeliveredAt time.Time
}

// ErrDirection is wrapped by every refusal of a direction's content.
var ErrDirection = errors.New("store: direction")

// PostDirection records a direction from the person and applies its action
// in the same transaction. The session must be running. A cancel or reopen
// needs a task; a direction with a task is for that task.
func (s *DB) PostDirection(ctx context.Context, d Direction, a Actor) (Direction, error) {
	var err error
	if d.Text, err = cleanText("the direction", d.Text, true, MaxDirectionText); err != nil {
		return Direction{}, err
	}
	if d.By, err = cleanText("who gave the direction", d.By, true, MaxDecisionBy); err != nil {
		return Direction{}, err
	}
	d.TaskID = strings.TrimSpace(d.TaskID)
	switch d.Action {
	case DirectionNote, DirectionReplan:
	case DirectionCancel, DirectionReopen:
		if d.TaskID == "" {
			return Direction{}, fmt.Errorf("%w: %s needs a task", ErrDirection, d.Action)
		}
	default:
		return Direction{}, fmt.Errorf("%w: unknown action %q (have: replan, cancel, reopen)", ErrDirection, d.Action)
	}
	switch {
	case d.TaskID != "":
		d.To = DirectedToTask
	case d.To == "":
		d.To = DirectedToSession
	case d.To != DirectedToSession && d.To != DirectedToPlanner:
		return Direction{}, fmt.Errorf("%w: it is for the session, the planner or one task, not %q", ErrDirection, d.To)
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	d.Status, d.Result, d.DeliveredTo, d.DeliveredAt = DirectionPosted, "", "", time.Time{}
	err = s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, d.SessionID); err != nil {
			return err
		}
		var n int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM board_decisions WHERE session_id = ? AND kind = ?`, d.SessionID, KindDirection), &n); err != nil {
			return err
		}
		if n >= MaxDirectionsPerSession {
			return fmt.Errorf("%w: this session already has %d directions, the most allowed", ErrDirection, n)
		}
		id, err := nextID(ctx, q, "board_decisions", "P", d.SessionID)
		if err != nil {
			return err
		}
		d.ID = id
		if d.TaskID != "" {
			t, err := getTask(ctx, q, d.SessionID, d.TaskID)
			if err != nil {
				return err
			}
			switch d.Action {
			case DirectionCancel:
				if _, err := dropTask(ctx, q, d.SessionID, d.TaskID, "dropped by "+d.By+" (direction "+d.ID+"): "+clipStr(d.Text, 300), a); err != nil {
					return err
				}
				d.Result = "task " + d.TaskID + " dropped (it was " + t.Status + ")"
			case DirectionReopen:
				if t.Status != TaskFailed {
					return fmt.Errorf("%w: task %s is %s; only a failed task can be reopened", ErrTaskState, t.ID, t.Status)
				}
				if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, claimed_by = '', claimed_at = NULL, done_at = NULL WHERE session_id = ? AND id = ?`,
					TaskOpen, d.SessionID, d.TaskID); err != nil {
					return err
				}
				// decision_id makes TaskResumes count it: one more attempt,
				// as "try it once more" gives a failed task.
				if err := appendActorEvent(ctx, q, d.SessionID, a, EventTaskReopened, map[string]any{"task_id": d.TaskID,
					"decision_id": d.ID, "status": "reopened by the person"}); err != nil {
					return err
				}
				d.Result = "task " + d.TaskID + " reopened for one more attempt"
			}
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO board_decisions (session_id, id, task_id, kind, asked_by, run_id, question,
			options_json, default_option, fail_option, context, created_at, wait_until, status, answer, note)
			VALUES (?,?,?,?,?,'',?,'[]','','',?,?,?,?,?,?)`,
			d.SessionID, d.ID, nullStr(d.TaskID), KindDirection, d.By, d.Text, d.To, ts(d.CreatedAt), ts(d.CreatedAt),
			d.Status, d.Action, d.Result); err != nil {
			return err
		}
		data := map[string]any{"direction_id": d.ID, "to": d.To, "by": d.By, "text": clipStr(d.Text, 300)}
		if d.TaskID != "" {
			data["task_id"] = d.TaskID
		}
		if d.Action != "" {
			data["action"] = d.Action
		}
		if d.Result != "" {
			data["result"] = d.Result
		}
		return appendActorEvent(ctx, q, d.SessionID, a, EventDirectionPosted, data)
	})
	if err != nil {
		return Direction{}, err
	}
	return d, nil
}

// DeliverDirection records that a posted direction was put in front of an
// agent. Delivering one already delivered is a no-op.
func (s *DB) DeliverDirection(ctx context.Context, sessionID, id, to string, a Actor) error {
	return s.writeTx(ctx, func(q execQuerier) error {
		res, err := q.ExecContext(ctx, `UPDATE board_decisions SET status = ?, answered_by = ?, answered_at = ?
			WHERE session_id = ? AND id = ? AND kind = ? AND status = ?`,
			DirectionDelivered, to, ts(time.Now()), sessionID, id, KindDirection, DirectionPosted)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return appendActorEvent(ctx, q, sessionID, a, EventDirectionDelivered, map[string]any{"direction_id": id, "to": to})
	})
}

// SessionDirections returns a session's directions in the order given.
func (s *DB) SessionDirections(ctx context.Context, sessionID string) ([]Direction, error) {
	return queryDirections(ctx, s.db, `WHERE session_id = ? ORDER BY rowid`, sessionID)
}

func queryDirections(ctx context.Context, q querier, tail string, args ...any) ([]Direction, error) {
	rows, err := q.QueryContext(ctx, `SELECT session_id, id, COALESCE(task_id,''), kind, asked_by, question, context, created_at,
		status, answer, note, answered_by, COALESCE(answered_at,'') FROM board_decisions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Direction
	for rows.Next() {
		var d Direction
		var kind, created, delivered string
		if err := scan(ctx, rows, &d.SessionID, &d.ID, &d.TaskID, &kind, &d.By, &d.Text, &d.To, &created, &d.Status, &d.Action,
			&d.Result, &d.DeliveredTo, &delivered); err != nil {
			return nil, err
		}
		if kind != KindDirection {
			continue
		}
		d.CreatedAt = parseTS(created)
		if delivered != "" {
			d.DeliveredAt = parseTS(delivered)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
