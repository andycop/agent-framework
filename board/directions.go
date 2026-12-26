package board

import (
	"context"
	"fmt"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// Directions from the person (store/directions.go): text the person gives
// a running session, for the session, the planner or one task. The runner
// puts each one in front of the planner at its next wake (session and
// planner directions) or of the worker that next takes its task (task
// directions), once, and records the delivery. A replan direction wakes the
// planner for it; a cancel stops the worker on the dropped task (from the
// watch goroutine, see stop.go); a reopen wakes the workers. Every wake still counts against the planner wake
// limit, and every model call against the call limit: a direction adds no
// privilege.

// checkDirections acts once on each direction posted since the last check.
// It returns true when the session should stop.
func (s *session) checkDirections(ctx context.Context) bool {
	dirs, err := s.db.SessionDirections(ctx, s.sess.ID)
	if err != nil {
		if ctx.Err() == nil {
			s.fail(fmt.Errorf("read directions: %w", err))
		}
		return true
	}
	for _, d := range dirs {
		s.mu.Lock()
		done := s.dirSeen[d.ID]
		s.dirSeen[d.ID] = true
		s.mu.Unlock()
		if done || d.Status != store.DirectionPosted {
			continue
		}
		s.logf("direction %s from %s: %s", d.ID, d.By, clipText(oneLine(d.Text), 120))
		wasParked := s.parked
		s.unpark(fmt.Sprintf("direction %s from %s", d.ID, d.By))
		switch d.Action {
		case store.DirectionReopen:
			s.notifyWorkers()
		case store.DirectionReplan:
			if s.wakePlanner(ctx, because(CauseDirection, fmt.Sprintf("the person asked for a replan (direction %s, below)", d.ID), d.ID)) {
				return true
			}
		case "":
			// Parked, nothing else would put it in front of an agent: the
			// planner is woken with it.
			if wasParked && s.wakePlanner(ctx, because(CauseDirection, fmt.Sprintf("the person gave direction %s while the session was waiting for them", d.ID), d.ID)) {
				return true
			}
		}
	}
	return false
}

// stopCancelledTasks stops the worker running a task a direction
// cancelled. It runs in the watch goroutine, every stop poll, so a cancel
// takes effect even while the loop is busy with a planner wake.
func (s *session) stopCancelledTasks(ctx context.Context, done map[string]bool) {
	dirs, err := s.db.SessionDirections(ctx, s.sess.ID)
	if err != nil {
		return // a transient read failure; the next tick retries
	}
	for _, d := range dirs {
		if d.Action == store.DirectionCancel && !done[d.ID] {
			done[d.ID] = true
			s.taskDropped(store.Task{ID: d.TaskID})
		}
	}
}

// newDirections returns the posted (not yet delivered) directions for the
// planner (taskID empty: those for the session or the planner, and any
// replan) or for one task.
func (s *session) newDirections(ctx context.Context, taskID string) ([]store.Direction, error) {
	dirs, err := s.db.SessionDirections(ctx, s.sess.ID)
	var out []store.Direction
	for _, d := range dirs {
		if d.Status != store.DirectionPosted {
			continue
		}
		// A replan is for the planner even when it names a task.
		if (taskID == "" && (d.TaskID == "" || d.Action == store.DirectionReplan)) ||
			(taskID != "" && d.TaskID == taskID && d.Action != store.DirectionReplan) {
			out = append(out, d)
		}
	}
	return out, err
}

// deliver records that dirs were put in front of a.
func (s *session) deliver(ctx context.Context, dirs []store.Direction, a *Agent) {
	for _, d := range dirs {
		s.mu.Lock()
		s.dirSeen[d.ID] = true // shown now: a replan asked for meanwhile needs no wake of its own
		s.mu.Unlock()
		if err := s.db.DeliverDirection(context.WithoutCancel(ctx), s.sess.ID, d.ID, a.Name, store.Actor{RunID: a.RunID, Agent: RunnerAgent}); err != nil {
			s.logf("record delivery of %s: %v", d.ID, err)
		}
	}
}

// newDirectionsText is the block appended to an agent's message for the
// directions it has not seen yet.
func newDirectionsText(dirs []store.Direction) string {
	if len(dirs) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nDIRECTIONS FROM THE PERSON (new since you last ran; take them into account first, within the brief):\n")
	for _, d := range dirs {
		fmt.Fprintf(&b, "- %s from %s:\n%s\n", d.ID, d.By, indentBlock(clipText(d.Text, viewDetailChars), "    "))
		if d.Result != "" {
			fmt.Fprintf(&b, "    done already: %s\n", d.Result)
		}
		if d.Action == store.DirectionReplan {
			b.WriteString("    the person asks you to replan: review the open tasks against this and change the plan where it no longer fits\n")
		}
	}
	return b.String()
}

// writeDirections lists the person's directions in a board view. With
// titles visibility only those for the viewer's own task are shown.
func writeDirections(b *strings.Builder, dirs []store.Direction, vis string, v Viewer) {
	var shown []store.Direction
	for _, d := range dirs {
		if vis == VisTitles && (v.TaskID == "" || d.TaskID != v.TaskID) {
			continue
		}
		shown = append(shown, d)
	}
	if len(shown) == 0 {
		return
	}
	fmt.Fprintf(b, "\nDIRECTIONS FROM THE PERSON (%d):\n", len(shown))
	for _, d := range shown {
		fmt.Fprintf(b, "- %s for %s [%s], from %s:\n%s\n", d.ID, DirectionFor(d), DirectionState(d), d.By, indentBlock(clipText(d.Text, viewDetailChars), "    "))
		if d.Result != "" {
			fmt.Fprintf(b, "    done: %s\n", d.Result)
		}
	}
}

// DirectionFor says who a direction is for.
func DirectionFor(d store.Direction) string {
	switch {
	case d.TaskID != "":
		return "task " + d.TaskID
	case d.To == store.DirectedToPlanner:
		return "the planner"
	}
	return "the session"
}

// DirectionState says, in words, where a direction stands.
func DirectionState(d store.Direction) string {
	what := map[string]string{store.DirectionReplan: "replan asked; ", store.DirectionCancel: "cancel; ", store.DirectionReopen: "reopen; "}[d.Action]
	if d.Status == store.DirectionDelivered {
		return what + "seen by " + d.DeliveredTo + " at " + d.DeliveredAt.UTC().Format("15:04:05") + " UTC"
	}
	return what + "not yet seen by an agent"
}
