package board

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// Follow-on goals (store/goals.go): a session that was run can be given a
// further goal, worked on the same board after the current goal ends. The
// runner treats each goal as a fresh run of the session: fresh limits (its
// own model calls, wall time, planner wakes, rejections and task
// allowance), the same settings, and the earlier goals' tasks and findings
// still on the board. Only the success criteria stay with goal 1: they were
// written for it.

// goalRun is what a runner needs to know about the goal it works on.
type goalRun struct {
	cur   store.Goal   // the goal being worked on (goal 1 for a session's own goal)
	prior []store.Goal // the goals before it, oldest first, with their answers
}

// followOn reports whether the run works on a follow-on goal.
func (g goalRun) followOn() bool { return g.cur.N > 1 }

// loadGoalRun reads the session's current goal and the goals before it.
func loadGoalRun(ctx context.Context, db store.JobStore, sessionID string) (goalRun, error) {
	gs, err := db.SessionGoals(ctx, sessionID)
	if err != nil {
		return goalRun{}, err
	}
	var g goalRun
	g.cur = gs[0]
	for _, x := range gs {
		if x.Started() {
			g.cur = x
		}
	}
	if !g.followOn() {
		return g, nil
	}
	evs, err := db.SessionEventsOfTypes(ctx, sessionID, 0, 0, goalAnswerEvents...)
	if err != nil {
		return goalRun{}, err
	}
	answers := GoalAnswers(evs)
	for _, x := range gs {
		if x.N < g.cur.N {
			x.Answer = goalAnswer(answers, x)
			g.prior = append(g.prior, x)
		}
	}
	return g, nil
}

// goalAnswerEvents are the events GoalAnswers reads.
var goalAnswerEvents = []string{EventGoalFinished, EventGoalProposed, EventGoalApproved, EventGoalRejected, store.EventGoalStarted}

// GoalAnswers returns, by goal number, the answer each goal's planner
// finished with (finish_goal, or under a reviewer the proposal approved),
// from the session's events oldest first. A goal's answer counts only when
// its outcome is goal_met or no_answer: see goalAnswer.
func GoalAnswers(evs []store.Event) map[int]string {
	out := map[int]string{}
	for n, a := range goalAnswers(evs) {
		out[n] = a.Summary
	}
	return out
}

// givenAnswer is an answer with the findings it rests on (nil: not said).
type givenAnswer struct {
	Summary string   `json:"summary"`
	Uses    []string `json:"uses"`
}

func goalAnswers(evs []store.Event) map[int]givenAnswer {
	out := map[int]givenAnswer{}
	n := 1
	var proposed givenAnswer
	for _, e := range evs {
		var d struct {
			givenAnswer
			Goal int `json:"goal"`
		}
		switch e.Type {
		case store.EventGoalStarted:
			json.Unmarshal([]byte(e.DataJSON), &d)
			if d.Goal > 0 {
				n = d.Goal
			}
			proposed = givenAnswer{}
		case EventGoalFinished:
			json.Unmarshal([]byte(e.DataJSON), &d)
			out[n] = d.givenAnswer
		case EventGoalProposed:
			json.Unmarshal([]byte(e.DataJSON), &d)
			proposed = d.givenAnswer
		case EventGoalApproved:
			out[n] = proposed
		}
	}
	return out
}

// goalAnswer is a goal's answer from GoalAnswers, or "" unless the goal
// ended with an answer (goal_met or no_answer).
func goalAnswer(answers map[int]string, g store.Goal) string {
	if g.Outcome != OutcomeGoalMet && g.Outcome != OutcomeNoAnswer {
		return ""
	}
	return answers[g.N]
}

// GoalRejections returns, by goal number, the reviewer's last reason for
// rejecting each goal's answer (goal_rejected), whatever the goal's
// outcome.
func GoalRejections(evs []store.Event) map[int]string {
	out := map[int]string{}
	n := 1
	for _, e := range evs {
		var d struct {
			Reason string `json:"reason"`
			Goal   int    `json:"goal"`
		}
		switch e.Type {
		case store.EventGoalStarted:
			json.Unmarshal([]byte(e.DataJSON), &d)
			if d.Goal > 0 {
				n = d.Goal
			}
		case EventGoalRejected:
			json.Unmarshal([]byte(e.DataJSON), &d)
			out[n] = d.Reason
		}
	}
	return out
}

// GoalProposals returns, by goal number, the planner's last finish_goal
// summary of each goal (proposed to a reviewer or not), whatever the
// goal's outcome: for a goal not approved, the answer the reviewer last
// rejected.
func GoalProposals(evs []store.Event) map[int]string {
	out := map[int]string{}
	n := 1
	for _, e := range evs {
		var d struct {
			Summary string `json:"summary"`
			Goal    int    `json:"goal"`
		}
		switch e.Type {
		case store.EventGoalStarted:
			json.Unmarshal([]byte(e.DataJSON), &d)
			if d.Goal > 0 {
				n = d.Goal
			}
		case EventGoalFinished, EventGoalProposed:
			json.Unmarshal([]byte(e.DataJSON), &d)
			out[n] = d.Summary
		}
	}
	return out
}

// WithGoalAnswers fills each goal's Answer, LastProposed and
// LastRejection from the session's events (all of them, or at least those
// of goalAnswerEvents).
func WithGoalAnswers(gs []store.Goal, evs []store.Event) []store.Goal {
	given, answers, proposals, rejections := goalAnswers(evs), GoalAnswers(evs), GoalProposals(evs), GoalRejections(evs)
	out := make([]store.Goal, len(gs))
	for i, g := range gs {
		if g.Answer = goalAnswer(answers, g); g.Answer != "" {
			g.AnswerUses = given[g.N].Uses
		}
		g.LastProposed = proposals[g.N]
		g.LastRejection = rejections[g.N]
		out[i] = g
	}
	return out
}

// goalConfig is the configuration a goal runs with: the session's, without
// the success criteria for a follow-on goal (they were written for goal 1).
func goalConfig(cfg Config, g goalRun) Config {
	if g.followOn() {
		cfg.SuccessCriteria = nil
	}
	return cfg
}

// Clips for the follow-on block of the planner's first wake.
const (
	followGoalChars   = 300
	followAnswerChars = 600
	// earlierReportChars caps the report shown of an earlier goal that has
	// no answer (here and in a seeded copy).
	earlierReportChars = 4000
	followTasks        = 40
)

// earlierReport shows the last report of an earlier goal that has no
// answer, indented under it; "" when there was none.
func earlierReport(text string) string {
	if text == "" {
		return ""
	}
	return "  Its last report:\n" + indentBlock(clipText(text, earlierReportChars), "    ") + "\n"
}

// followOnText is what the planner is told about a follow-on goal: on its
// first wake, the earlier goals with short answers and what the board
// already holds; on later wakes, one line.
func followOnText(g goalRun, st store.BoardState, first bool) string {
	if !g.followOn() {
		return ""
	}
	var b strings.Builder
	if !first {
		fmt.Fprintf(&b, "\nFOLLOW-ON GOAL %d of this session: the earlier goals' tasks and findings are on the board; search it (search_board) before adding a task to find something out.\n", g.cur.N)
		return b.String()
	}
	fmt.Fprintf(&b, "\nFOLLOW-ON GOAL: this is goal %d of this session, a further goal worked on the same board. "+
		"The goal now is the GOAL in the brief above; answer that one.\n", g.cur.N)
	b.WriteString("\nEARLIER GOALS of this session (their work is still on the board):\n")
	for _, p := range g.prior {
		fmt.Fprintf(&b, "- Goal %d (%s): %s\n", p.N, cmpOr(p.Outcome, "ended"), clipText(oneLine(p.Text), followGoalChars))
		if p.Answer != "" {
			fmt.Fprintf(&b, "  Its answer: %s\n", clipText(oneLine(p.Answer), followAnswerChars))
		} else {
			b.WriteString("  It ended with no answer.\n")
			b.WriteString(earlierReport(p.Report))
		}
	}
	findings := 0
	for _, f := range st.Findings {
		if !f.Retracted() {
			findings++
		}
	}
	var earlier []store.Task
	for _, t := range st.Tasks {
		if t.Goal < g.cur.N {
			earlier = append(earlier, t)
		}
	}
	fmt.Fprintf(&b, "\nTHE BOARD ALREADY HOLDS %d findings and %d tasks from the earlier goals:\n", findings, len(earlier))
	for i, t := range earlier {
		if i == followTasks {
			fmt.Fprintf(&b, "- and %d more\n", len(earlier)-followTasks)
			break
		}
		fmt.Fprintf(&b, "- %s (goal %d, %s): %s\n", t.ID, t.Goal, t.Status, clipText(oneLine(t.Title), 160))
	}
	b.WriteString("\nSearch the board (search_board) before adding a task to find something out: what the earlier goals found may already answer part of this goal. " +
		"Add only the tasks this goal still needs; do not redo work the board already holds.\n")
	return b.String()
}

// goalRounds is the rounds of the current goal: its tasks and round notes.
// Round numbers restart with each goal, since they are its planner's wakes.
func goalRounds(ctx context.Context, db store.JobStore, sessionID string, g goalRun) ([]Round, error) {
	tasks, err := db.SessionTasks(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	notes, err := db.SessionEventsOfTypes(ctx, sessionID, g.cur.StartSeq, 500, EventRoundNoted)
	if err != nil {
		return nil, err
	}
	var own []store.Task
	for _, t := range tasks {
		if !t.Carried() && (t.Goal == g.cur.N || (t.Goal == 0 && g.cur.N == 1)) {
			own = append(own, t)
		}
	}
	return Rounds(own, notes), nil
}

// goalTasks counts the board's tasks added under the current goal.
func goalTasks(st store.BoardState, g goalRun) int {
	n := 0
	for _, t := range st.Tasks {
		if t.Goal == g.cur.N {
			n++
		}
	}
	return n
}

// GoalRounds is one goal's rounds.
type GoalRounds struct {
	Goal   int
	Rounds []Round
}

// RoundsByGoal splits a session's rounds by goal, oldest goal first: each
// goal's tasks, and the round notes recorded while it was current (after
// its start, before the next goal's). Round numbers restart with each
// goal.
func RoundsByGoal(tasks []store.Task, notes []store.Event, goals []store.Goal) []GoalRounds {
	var started []store.Goal
	for _, g := range goals {
		if g.Started() {
			started = append(started, g)
		}
	}
	if len(started) == 0 {
		started = []store.Goal{{N: 1}}
	}
	goalOfSeq := func(seq int64) int {
		n := started[0].N
		for _, g := range started {
			if g.StartSeq < seq {
				n = g.N
			}
		}
		return n
	}
	out := make([]GoalRounds, 0, len(started))
	for _, g := range started {
		var ts []store.Task
		for _, t := range tasks {
			if !t.Carried() && (t.Goal == g.N || (t.Goal == 0 && g.N == 1)) {
				ts = append(ts, t)
			}
		}
		var ns []store.Event
		for _, e := range notes {
			if goalOfSeq(e.Seq) == g.N {
				ns = append(ns, e)
			}
		}
		out = append(out, GoalRounds{Goal: g.N, Rounds: Rounds(ts, ns)})
	}
	return out
}
