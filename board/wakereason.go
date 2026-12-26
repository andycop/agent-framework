package board

// Why the planner is woken: the words it reads, and the same as data for the
// record (the planner_woken event's causes).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/andycop/agent-framework/store"
)

// What sets the planner off. Nothing does on a timer: a question nobody
// answers in time does (CauseTimedOut).
const (
	CauseStarted      = "started"                // the goal has just started
	CauseIdle         = "idle"                   // no task is open or being worked on
	CauseTask         = "task_finished"          // tasks done or failed
	CauseFact         = "fact_posted"            // findings, under the new_facts rule
	CauseAnswered     = "decision_answered"      // the person answered in time
	CauseAnsweredLate = "decision_answered_late" // after the default had applied
	CauseTimedOut     = "decision_timed_out"     // nobody answered in time
	CauseSiteChanged  = "site_answer_changed"    // another answer to a request for a website
	CauseDirection    = "direction"              // the person wrote to the team
	CauseRejected     = "answer_rejected"        // the reviewer sent the answer back
	CauseRetry        = "retry"                  // the wake before failed
)

// reasonTasks is the reason of a wake after a round's tasks. Until schema
// version 15 it was also recorded when only an answer had come (WakesOf).
const reasonTasks = "tasks finished"

// WakeCause is one thing that set the planner off, with the ids of the
// tasks, findings, decisions or directions it is about.
type WakeCause struct {
	Kind string   `json:"kind"`
	IDs  []string `json:"ids"`
}

// wakeReason is why the planner is woken, in words and as data.
type wakeReason struct {
	text   string
	causes []WakeCause
}

func because(kind, text string, ids ...string) wakeReason {
	return wakeReason{text, []WakeCause{{kind, append([]string{}, ids...)}}}
}

// and joins what came of two things.
func (r wakeReason) and(o wakeReason) wakeReason {
	if r.text == "" {
		return o
	}
	if o.text == "" {
		return r
	}
	return wakeReason{r.text + "; " + o.text, slices.Concat(r.causes, o.causes)}
}

// dueWake is why the wake that is due under a round-based rule is: the facts
// since the planner last looked, and what the person's answers changed
// (s.due). A late answer alone does not finish a task, and is not said to.
func (s *session) dueWake(ctx context.Context) (wakeReason, error) {
	r, err := s.finished(ctx)
	if err == nil && len(r.causes) > 0 {
		r.text = reasonTasks
		if s.cfg.WakeRule == WakeNewFacts {
			r.text = "new facts landed on the board"
		}
	}
	r = r.and(s.due)
	if r.text == "" { // it was set by something since undone
		r = because(CauseTask, "the board changed")
		r.causes = []WakeCause{}
	}
	return r, err
}

// finished is what the wake rule waits for that has happened since the
// planner last looked, without words.
func (s *session) finished(ctx context.Context) (wakeReason, error) {
	evs, err := s.db.SessionEventsOfTypes(ctx, s.sess.ID, s.lookedSeq, 500, s.wakeEvents()...)
	if err != nil {
		return wakeReason{}, fmt.Errorf("read new facts: %w", err)
	}
	var tasks, facts []string
	for _, e := range evs {
		var d struct {
			Task    string `json:"task_id"`
			Finding string `json:"finding_id"`
		}
		json.Unmarshal([]byte(e.DataJSON), &d)
		if e.Type == store.EventFindingPosted {
			facts = append(facts, d.Finding)
		} else if !slices.Contains(tasks, d.Task) {
			tasks = append(tasks, d.Task)
		}
	}
	var r wakeReason
	if len(tasks) > 0 {
		r.causes = append(r.causes, WakeCause{CauseTask, tasks})
	}
	if len(facts) > 0 {
		r.causes = append(r.causes, WakeCause{CauseFact, facts})
	}
	return r, nil
}

// answerCause is the kind of cause a decision that is no longer open is.
func answerCause(d store.Decision) string {
	switch {
	case d.Changed():
		return CauseSiteChanged
	case d.Late():
		return CauseAnsweredLate
	case d.Status == store.DecisionDefaulted:
		return CauseTimedOut
	}
	return CauseAnswered
}
