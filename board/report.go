package board

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// Status is a session's state as people and the chat agent see it.
type Status struct {
	Session  store.Session
	Tasks    store.TaskCounts
	Findings int
	Runs     []store.RunSummary
	// Started reports that a runner took the session on.
	Started bool
	// Answer is the final answer, set only when the goal was met.
	Answer string
	// Tail is the last events, oldest first (heartbeats left out).
	Tail []store.Event
	// Stop is the runner and stop-request state; Stalled is true when the
	// runner has stopped responding (see Stalled).
	Stop    store.StopState
	Stalled bool
	// Decisions are the session's decisions needed, oldest first.
	Decisions []store.Decision
	// Park says whether the session is parked waiting for the person
	// (park.go).
	Park store.ParkState
	// Goals are the session's goals, oldest first, with their answers
	// (goals.go); one for a session never given a follow-on goal.
	Goals []store.Goal
	// Seed is where a seeded copy came from (seeds.go); nil otherwise.
	Seed *store.Seed
	// Work is where the current goal's work budget stands; nil when the
	// session's configuration cannot be read.
	Work *WorkBudget
}

// Ready returns the goals ready to run (its latest goal ended).
func (s Status) Ready() []store.Goal {
	var out []store.Goal
	for _, g := range s.Goals {
		if g.State == store.GoalReady {
			out = append(out, g)
		}
	}
	return out
}

// Parked reports whether the session is running and parked, waiting for
// the person.
func (s Status) Parked() bool { return s.Running() && s.Park.Parked }

// Late returns the decisions whose default applied and that the person can
// still answer (a late answer).
func (s Status) Late() []store.Decision {
	var out []store.Decision
	for _, d := range s.Decisions {
		if d.Status == store.DecisionDefaulted {
			out = append(out, d)
		}
	}
	return out
}

// Pending returns the decisions still waiting for the person.
func (s Status) Pending() []store.Decision {
	var out []store.Decision
	for _, d := range s.Decisions {
		if d.Status == store.DecisionPending {
			out = append(out, d)
		}
	}
	return out
}

// Running reports whether the session has not ended.
func (s Status) Running() bool { return s.Session.EndedAt.IsZero() }

// LoadStatus reads a session's status with the last tail events, all in
// one read transaction so the parts agree.
func LoadStatus(ctx context.Context, db store.JobStore, sessionID string, tail int) (Status, error) {
	snap, err := db.Snapshot(ctx, sessionID, 200)
	if err != nil {
		return Status{}, err
	}
	st := Status{Session: snap.Session, Tasks: snap.Tasks, Findings: snap.Findings, Runs: snap.Runs,
		Started: snap.Stop.Started, Stop: snap.Stop, Stalled: Stalled(snap.Stop, time.Now(), 0), Decisions: snap.Decisions}
	st.Answer = FinalAnswer(snap.Events, snap.Session.Outcome)
	if st.Park, err = db.SessionPark(ctx, sessionID); err != nil {
		return Status{}, err
	}
	goals, err := db.SessionGoals(ctx, sessionID)
	if err != nil {
		return Status{}, err
	}
	st.Goals = WithGoalAnswers(goals, snap.Events)
	if sd, ok, err := db.SessionSeed(ctx, sessionID); err != nil {
		return Status{}, err
	} else if ok {
		st.Seed = &sd
	}
	tasks, err := db.SessionTasks(ctx, sessionID)
	if err != nil {
		return Status{}, err
	}
	if w, ok, err := SessionWork(ctx, db, snap.Session, tasks); err != nil {
		return Status{}, err
	} else if ok {
		st.Work = &w
	}
	evs := make([]store.Event, 0, len(snap.Events))
	for _, e := range snap.Events {
		if e.Type != store.EventRunnerHeartbeat {
			evs = append(evs, e)
		}
	}
	if tail > 0 && len(evs) > tail {
		evs = evs[len(evs)-tail:]
	}
	st.Tail = evs
	return st, nil
}

// FinalAnswer returns the answer the session (its latest goal) ended with: the planner's
// finish_goal summary, or under a reviewer the proposal it approved (or the
// person accepted at the review limit). It is empty unless outcome is
// goal_met or no_answer (an answer that says the goal could not be
// answered).
func FinalAnswer(evs []store.Event, outcome string) string {
	if outcome != OutcomeGoalMet && outcome != OutcomeNoAnswer {
		return ""
	}
	var proposed, answer string
	for _, e := range evs {
		var d struct {
			Summary string `json:"summary"`
		}
		switch e.Type {
		case store.EventGoalStarted:
			proposed, answer = "", "" // a follow-on goal: the answer is its own
		case EventGoalFinished:
			json.Unmarshal([]byte(e.DataJSON), &d)
			answer = d.Summary
		case EventGoalProposed:
			json.Unmarshal([]byte(e.DataJSON), &d)
			proposed = d.Summary
		case EventGoalApproved:
			answer = proposed
		}
	}
	return answer
}

// FormatGoals lists a session's goals, one or two lines each.
func FormatGoals(gs []store.Goal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Goals: %d\n", len(gs))
	for _, g := range gs {
		state := g.State
		if g.State == store.GoalDone && g.Outcome != "" {
			state += ", " + g.Outcome
		}
		by := ""
		if g.N > 1 && g.AddedBy != "" {
			by = ", added by " + g.AddedBy
		}
		fmt.Fprintf(&b, "  %d (%s%s): %s\n", g.N, state, by, clipText(oneLine(g.Text), 300))
		if g.Answer != "" {
			fmt.Fprintf(&b, "     answer: %s\n", clipText(oneLine(g.Answer), 300))
		} else if g.Report != "" {
			fmt.Fprintf(&b, "     report (version %d): %s\n", g.ReportVersion, clipText(oneLine(g.Report), 300))
		}
	}
	return b.String()
}

// FormatEvent renders one event as a line: time, agent, type, data.
func FormatEvent(e store.Event) string {
	data := e.DataJSON
	if data == "{}" {
		data = ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(e.DataJSON), &m) == nil && len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
		}
		data = strings.Join(parts, " ")
	}
	agent := e.Agent
	if agent == "" {
		agent = "-"
	}
	return fmt.Sprintf("%s  %-10s %-16s %s", e.At.Local().Format("15:04:05.000"), agent, e.Type, clipText(oneLine(data), 300))
}

// FormatStatus renders a status as a few lines of text (used by the chat
// agent's session_status tool and by af board show).
func FormatStatus(st Status) string {
	var b strings.Builder
	s := st.Session
	fmt.Fprintf(&b, "Session %s\n", s.ID)
	switch {
	case !st.Running():
		fmt.Fprintf(&b, "State: ended, outcome %s, after %s\n", s.Outcome, s.EndedAt.Sub(s.StartedAt).Round(time.Second))
	case st.Parked() && st.Stalled:
		fmt.Fprintf(&b, "State: parked, waiting for the person since %s; its runner is gone (af serve or its container restarted). "+
			"Answers and directions are still recorded. af board run --resume %s carries it on; af board stop %s ends it.\n",
			st.Park.Since.Local().Format("15:04:05"), s.ID, s.ID)
	case st.Parked():
		fmt.Fprintf(&b, "State: parked, waiting for the person since %s: nothing else can proceed, so it makes no model calls "+
			"and its time limit is paused. An answer or a direction resumes it.\n", st.Park.Since.Local().Format("15:04:05"))
	case st.Stalled:
		fmt.Fprintf(&b, "State: stalled, runner not responding (pid %d, no heartbeat for %s). It will not finish by itself; "+
			"af board stop %s ends it.\n", st.Stop.RunnerPID, time.Since(st.Stop.LastBeat).Round(time.Second), s.ID)
	case st.Started:
		fmt.Fprintf(&b, "State: running for %s\n", time.Since(s.StartedAt).Round(time.Second))
	default:
		if s.Draft {
			fmt.Fprintf(&b, "State: DRAFT, prepared %s ago; nothing runs until the person runs it (in the viewer, or af board run %s)\n",
				time.Since(s.StartedAt).Round(time.Second), s.ID)
		} else {
			fmt.Fprintf(&b, "State: created %s ago, not yet picked up by a runner\n", time.Since(s.StartedAt).Round(time.Second))
		}
	}
	b.WriteString(FormatSeed(st.Seed))
	if len(st.Goals) > 1 {
		b.WriteString(FormatGoals(st.Goals))
		if r := st.Ready(); len(r) > 0 && !st.Running() {
			fmt.Fprintf(&b, "Goal %d is ready: nothing runs until the person runs it (in the viewer, or af board run %s).\n", r[0].N, s.ID)
		}
	}
	c := st.Tasks
	fmt.Fprintf(&b, "Tasks: %d (%d open, %d being worked on, %d waiting for a decision, %d done, %d failed, %d dropped); findings: %d; agent runs: %d\n",
		c.Total(), c.Open, c.Claimed, c.Waiting, c.Done, c.Failed, c.Dropped, st.Findings, len(st.Runs))
	if st.Work != nil && (st.Started || !st.Running()) {
		fmt.Fprintf(&b, "Calls: %s\n", st.Work.Line())
	}
	for _, d := range st.Pending() {
		about := ""
		if d.TaskID != "" {
			about = fmt.Sprintf(" (task %s waits for it)", d.TaskID)
		}
		when := fmt.Sprintf("default, if nobody answers by %s UTC: %s", d.WaitUntil.UTC().Format("15:04:05"), d.Default)
		if d.Held() {
			when = "it waits for the person with no time limit; suggested default: " + d.Default
		}
		fmt.Fprintf(&b, "DECISION NEEDED %s from %s%s: %s\n  options: %s\n  %s\n",
			d.ID, d.AskedBy, about, clipText(oneLine(d.Question), 600), strings.Join(d.Options, " | "), when)
	}
	if st.Running() {
		for _, d := range st.Late() {
			about := ""
			if d.TaskID != "" {
				about = " about task " + d.TaskID
			}
			fmt.Fprintf(&b, "DEFAULTED %s%s: nobody answered in time, so %q applied. The person can still answer it (options: %s).\n",
				d.ID, about, d.Answer, strings.Join(d.Options, " | "))
		}
	}
	for _, e := range st.Tail {
		if e.Type == store.EventSessionEnded || e.Type == EventLimitHit {
			fmt.Fprintf(&b, "%s: %s\n", e.Type, clipText(oneLine(e.DataJSON), 500))
		}
	}
	if st.Answer != "" {
		fmt.Fprintf(&b, "Final answer:\n%s\n", st.Answer)
	} else {
		b.WriteString(FormatLivingReport(st.Goals))
	}
	return b.String()
}

// ClosingRuns returns the ids of a session's closing-turn runs (one per
// goal at most), to label them.
func ClosingRuns(ctx context.Context, db store.JobStore, sessionID string) (map[string]bool, error) {
	out := map[string]bool{}
	for after := int64(0); ; {
		evs, err := db.SessionEventsOfTypes(ctx, sessionID, after, 1000, EventRunStarted)
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			after = e.Seq
			var d struct {
				Closing bool `json:"closing"`
			}
			if json.Unmarshal([]byte(e.DataJSON), &d) == nil && d.Closing {
				out[e.RunID] = true
			}
		}
		if len(evs) < 1000 {
			return out, nil
		}
	}
}

// ReportGoal returns the latest goal that has a report: the current one,
// or, while it has written none, the last one that did. ok is false when
// no goal has a report.
func ReportGoal(gs []store.Goal) (g store.Goal, ok bool) {
	for _, x := range gs {
		if x.ReportVersion > 0 {
			g, ok = x, true
		}
	}
	return g, ok
}

// FormatLivingReport renders the planner's current report with its version
// and time; "" when there is none.
func FormatLivingReport(gs []store.Goal) string {
	g, ok := ReportGoal(gs)
	if !ok {
		return ""
	}
	of := ""
	if len(gs) > 1 {
		of = fmt.Sprintf(" on goal %d", g.N)
	}
	return fmt.Sprintf("Planner's report%s (version %d, written %s):\n%s\n", of, g.ReportVersion, g.ReportUpdated.Local().Format("15:04:05"), g.Report)
}
