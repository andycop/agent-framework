package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Invalidation and retraction: how the planner amends the board when later
// facts show a task or a finding to be wrong. Nothing is deleted: the task
// and the finding stay in the record, marked, with the reason.

// InvalidateTask marks a task invalidated with a reason and who did it (by,
// for example "planner wake 3"), and, when repl has a title, adds repl as
// an open task that replaces it, linked both ways, in the same transaction.
// Any task not already dropped or invalidated can be invalidated: an open,
// claimed or waiting one (a waiting task's pending decision is cancelled)
// and a done or failed one whose result no longer holds (its result is kept
// in the record but is no longer the task's answer). The returned old task
// keeps ClaimedBy, so the caller can stop the worker on it. The
// replacement counts against maxTasks like any task. The error wraps
// ErrTaskState for a task already dropped or invalidated.
func (s *DB) InvalidateTask(ctx context.Context, sessionID, taskID, reason, by string, repl *Task, maxTasks int, a Actor) (old, added Task, err error) {
	if strings.TrimSpace(reason) == "" {
		return old, added, fmt.Errorf("store: invalidating a task needs a reason")
	}
	err = s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		t, err := getTask(ctx, q, sessionID, taskID)
		if err != nil {
			return err
		}
		if t.Status == TaskDropped || t.Status == TaskInvalidated {
			return fmt.Errorf("%w: task %s is already %s", ErrTaskState, taskID, t.Status)
		}
		prev := t.Status
		if prev == TaskWaiting {
			ds, err := queryDecisions(ctx, q, `WHERE session_id = ? AND task_id = ? AND status = ?`, sessionID, taskID, DecisionPending)
			if err != nil {
				return err
			}
			for _, d := range ds {
				if len(d.Needs) > 0 {
					continue // other tasks need the same site
				}
				d.Status, d.Note, d.AnsweredAt = DecisionCancelled, "the task was invalidated: "+clipStr(reason, 300), time.Now()
				if err := applyResolution(ctx, q, d, a); err != nil {
					return err
				}
			}
		}
		if repl != nil && strings.TrimSpace(repl.Title) != "" {
			r := *repl
			r.SessionID, r.Replaces = sessionID, taskID
			if r.ParentTaskID == "" {
				r.ParentTaskID = t.ParentTaskID
			}
			// The replacement takes a place under max_tasks like any task.
			if added, err = addTask(ctx, q, r, maxTasks, a); err != nil {
				return err
			}
			t.ReplacedBy = added.ID
		}
		t.Status, t.InvalidReason, t.InvalidBy = TaskInvalidated, reason, by
		if t.DoneAt.IsZero() {
			t.DoneAt = time.Now()
		}
		if _, err := q.ExecContext(ctx, `UPDATE tasks SET status = ?, done_at = ?, invalid_reason = ?, invalid_by = ?, replaced_by = ?
			WHERE session_id = ? AND id = ?`, t.Status, ts(t.DoneAt), reason, by, t.ReplacedBy, sessionID, taskID); err != nil {
			return err
		}
		old = t
		data := map[string]any{"task_id": taskID, "reason": reason, "by": by, "was": prev, "claimed_by": t.ClaimedBy}
		if t.ReplacedBy != "" {
			data["replaced_by"] = t.ReplacedBy
		}
		return appendActorEvent(ctx, q, sessionID, a, EventTaskInvalidated, data)
	})
	if err != nil {
		return Task{}, Task{}, err
	}
	return old, added, nil
}

// RetractFinding marks a finding retracted with a reason. It stays in the
// record; agents no longer see it in their board views or in search. The
// error wraps ErrTaskState (the finding's state) when it is already
// retracted, ErrNotFound when there is no such finding.
func (s *DB) RetractFinding(ctx context.Context, sessionID, findingID, reason string, a Actor) (Finding, error) {
	if strings.TrimSpace(reason) == "" {
		return Finding{}, fmt.Errorf("store: retracting a finding needs a reason")
	}
	var f Finding
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		fs, err := queryFindings(ctx, q, `WHERE session_id = ? AND id = ?`, sessionID, findingID)
		if err != nil {
			return err
		}
		if len(fs) == 0 {
			return fmt.Errorf("%w: no finding %q in this session", ErrNotFound, findingID)
		}
		f = fs[0]
		if f.Retracted() {
			return fmt.Errorf("%w: finding %s is already retracted", ErrTaskState, findingID)
		}
		f.RetractedAt, f.RetractReason, f.RetractedBy = time.Now(), reason, a.Agent
		if _, err := q.ExecContext(ctx, `UPDATE findings SET retracted_at = ?, retract_reason = ?, retracted_by = ? WHERE session_id = ? AND id = ?`,
			ts(f.RetractedAt), reason, a.Agent, sessionID, findingID); err != nil {
			return err
		}
		return appendActorEvent(ctx, q, sessionID, a, EventFindingRetracted, map[string]any{"finding_id": findingID, "reason": reason, "task_id": f.TaskID})
	})
	return f, err
}

// SessionEventsOfTypes returns a session's events of the given types with a
// sequence number above afterSeq, oldest first, at most limit of them
// (limit 0 means 1000).
func (s *DB) SessionEventsOfTypes(ctx context.Context, sessionID string, afterSeq int64, limit int, types ...string) ([]Event, error) {
	if len(types) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 1000
	}
	args := []any{sessionID, afterSeq}
	for _, t := range types {
		args = append(args, t)
	}
	args = append(args, limit)
	return queryEvents(ctx, s.db, `WHERE session_id = ? AND seq > ? AND type IN (?`+strings.Repeat(",?", len(types)-1)+`) ORDER BY seq LIMIT ?`, args...)
}
