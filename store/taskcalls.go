package store

// What a task may spend of its session's work budget, and what the
// session's agents have spent. The limit itself, and who may take a share
// of it, belong to the board package; the store keeps the figures.

import (
	"context"
	"fmt"
	"math"
)

// EventTaskCallsRenewed records that a task's next attempt was given a
// fresh share ({"task_id", "calls": the share, "allocated": set aside for
// the task in all, "used": what its earlier attempts used}).
const EventTaskCallsRenewed = "task_calls_renewed"

// RenewTaskCalls sets aside a fresh share for a task's next attempt: from
// now on the task has what its earlier attempts used plus one share of
// Calls. What they did not use is given up by the same change. The error
// wraps ErrTaskState for a task that is finished.
func (s *DB) RenewTaskCalls(ctx context.Context, sessionID, taskID string, a Actor) (Task, error) {
	var t Task
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		var err error
		if t, err = getTask(ctx, q, sessionID, taskID); err != nil {
			return err
		}
		if !t.InFlight() {
			return fmt.Errorf("%w: task %s is already %s", ErrTaskState, taskID, t.Status)
		}
		t.CallsAllocated = t.CallsUsed + t.Calls
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET calls_allocated = ? WHERE session_id = ? AND id = ?`, t.CallsAllocated, sessionID, taskID); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, sessionID, a, EventTaskCallsRenewed, map[string]any{
			"task_id": taskID, "calls": t.Calls, "allocated": t.CallsAllocated, "used": t.CallsUsed})
	})
	return t, err
}

// SetTaskCallsUsed records how many model calls a task's worker runs have
// made in all. The figure only grows: a lower one, written late, is
// ignored. It is not an event (each run's run_ended carries its calls), and
// it may still be written once the task or the session has ended, since the
// last call of a run can outlast both.
func (s *DB) SetTaskCallsUsed(ctx context.Context, sessionID, taskID string, used int) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET calls_used = MAX(calls_used, ?) WHERE session_id = ? AND id = ?`, used, sessionID, taskID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: no task %q in this session", ErrNotFound, taskID)
	}
	return nil
}

// CallUse is how many model calls the agents of a goal have made, as
// recorded: the calls of the agent loop and those of the context policies.
// A call that was refused before it was sent is not counted, nor is one
// still in flight.
type CallUse struct {
	Work    int // workers and the reviewer: what counts against limits.max_model_calls
	Planner int // the planner's ordinary wakes
	Closing int // the planner's closing turn (limits.closing_calls)
}

// notSent matches the recorded error of a call the bench refused before it
// was sent (adapter: Config.Gate, Config.ModelHook).
const notSent = `(error LIKE 'adapter: gate:%' OR error LIKE 'adapter: held before the model call:%')`

// GoalCalls counts the model calls made for a session's goal n (0: for all
// its goals).
func (s *DB) GoalCalls(ctx context.Context, sessionID string, n int) (CallUse, error) {
	from, to := int64(0), int64(math.MaxInt64)
	if n > 0 {
		if err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT
			COALESCE((SELECT start_seq FROM session_goals WHERE session_id = ?1 AND n = ?2), 0),
			COALESCE((SELECT MIN(start_seq) FROM session_goals WHERE session_id = ?1 AND n > ?2 AND start_seq > 0), ?3)`,
			sessionID, n, to), &from, &to); err != nil {
			return CallUse{}, err
		}
	}
	// A run belongs to the goal its run_started event falls under. That
	// event also tells the session's own runs from forks of them.
	rows, err := s.db.QueryContext(ctx, `SELECT r.agent_role, COALESCE(json_extract(e.data_json, '$.closing'), 0),
			(SELECT count(*) FROM calls WHERE run_id = r.id AND NOT `+notSent+`) + (SELECT count(*) FROM aux_calls WHERE run_id = r.id AND NOT `+notSent+`)
		FROM events e JOIN runs r ON r.id = e.run_id
		WHERE e.session_id = ? AND e.type = 'run_started' AND e.seq > ? AND e.seq < ?`, sessionID, from, to)
	if err != nil {
		return CallUse{}, err
	}
	defer rows.Close()
	var u CallUse
	for rows.Next() {
		var role string
		var closing bool
		var calls int
		if err := scan(ctx, rows, &role, &closing, &calls); err != nil {
			return CallUse{}, err
		}
		switch {
		case closing:
			u.Closing += calls
		case role == "planner":
			u.Planner += calls
		default:
			u.Work += calls
		}
	}
	return u, rows.Err()
}
