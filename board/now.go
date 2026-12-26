package board

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// AgentNow is what one agent of a session is doing at this moment, read
// from the session's events: its role, its state in words, the run and
// task it is on, since when, its last action and the model calls its runs
// have made so far. It is a view, computed on read; nothing is stored.
type AgentNow struct {
	Agent string `json:"agent"`
	Role  string `json:"role"`
	// State: working (a run is going), waiting (its task waits for the
	// person), idle (between runs while the session runs) or finished
	// (the session has ended).
	State string `json:"state"`
	// Doing says the state in words ("working on T2", "planning (wake 3)").
	Doing      string    `json:"doing"`
	Run        string    `json:"run"`     // the current run, else the last
	TaskID     string    `json:"task_id"` // the task of that run (workers)
	Title      string    `json:"title"`   // that task's title
	Since      time.Time `json:"since"`   // when the state began
	LastAction string    `json:"last_action"`
	LastAt     time.Time `json:"last_at"`
	Calls      int       `json:"calls"` // model calls so far, over all its runs in the session
	Runs       int       `json:"runs"`
	// InCall: a model call of its current run is in flight. Queued: its
	// run is waiting for a model-call slot (max_concurrent_calls). Both
	// false between calls and when no run is going; see SetCalls.
	InCall bool `json:"in_call"`
	Queued bool `json:"queued"`
	// Stop says, when a limit or a stop ended its last run, what it was
	// ("stopped: the run reached its 10m limit ..."); "" otherwise.
	Stop string `json:"stop"`
}

// SetCalls fills InCall and Queued from the agents' call states, for
// agents whose current run is going and whose state is of that run.
func SetCalls(now []AgentNow, calls map[string]store.AgentCall) {
	for i := range now {
		a := &now[i]
		c, ok := calls[a.Agent]
		if !ok || a.State != NowWorking || c.RunID != a.Run {
			continue
		}
		a.InCall, a.Queued = c.State == store.CallIn, c.State == store.CallQueued
	}
}

// Agent states.
const (
	NowWorking  = "working"
	NowWaiting  = "waiting"
	NowIdle     = "idle"
	NowFinished = "finished"
)

// Now computes every agent's AgentNow from a session's events (oldest
// first), its tasks, and the model calls of each run (by run id; runs not
// in the map count from their run_ended event). ended says the session has
// ended. Agents are ordered planner, workers, reviewer.
func Now(evs []store.Event, tasks []store.Task, callsByRun map[string]int, ended bool) []AgentNow {
	titles := map[string]string{}
	status := map[string]string{}
	for _, t := range tasks {
		titles[t.ID], status[t.ID] = t.Title, t.Status
	}
	type st struct {
		AgentNow
		open      bool
		closing   bool // its latest run is the closing turn
		endCalls  map[string]int
		runs      []string
		wake      int
		waitingOn string
	}
	byName := map[string]*st{}
	var order []string
	for _, e := range evs {
		if e.Agent == "" {
			continue
		}
		var data map[string]any
		json.Unmarshal([]byte(e.DataJSON), &data)
		str := func(k string) string { v, _ := data[k].(string); return v }
		a := byName[e.Agent]
		if a == nil {
			if e.Type != EventRunStarted {
				continue // only agents that ran (not the runner, the chat or the person)
			}
			a = &st{AgentNow: AgentNow{Agent: e.Agent, Role: str("role")}, endCalls: map[string]int{}}
			byName[e.Agent] = a
			order = append(order, e.Agent)
		}
		a.LastAt, a.LastAction = e.At, actionText(e.Type, data)
		switch e.Type {
		case EventRunStarted:
			a.open, a.Run, a.TaskID, a.Since, a.waitingOn, a.Stop = true, e.RunID, str("task_id"), e.At, "", ""
			a.closing, _ = data["closing"].(bool)
			a.Runs++
			a.runs = append(a.runs, e.RunID)
			if w, ok := data["wake"].(float64); ok {
				a.wake = int(w)
			}
		case EventRunEnded:
			if e.RunID == a.Run {
				a.open, a.Since, a.Stop = false, e.At, str("stop")
			}
			if c, ok := data["calls"].(float64); ok {
				a.endCalls[e.RunID] = int(c)
			}
		case store.EventTaskWaiting:
			a.waitingOn = str("task_id") + " (" + str("decision_id") + ")"
		}
	}
	out := make([]AgentNow, 0, len(order))
	for _, name := range order {
		a := byName[name]
		for _, run := range a.runs {
			if c, ok := callsByRun[run]; ok {
				a.Calls += c
			} else {
				a.Calls += a.endCalls[run]
			}
		}
		a.Title = titles[a.TaskID]
		switch {
		case ended:
			a.State, a.Doing = NowFinished, "finished: the session has ended"
		case a.open:
			a.State = NowWorking
			switch a.Role {
			case RolePlanner:
				a.Doing = fmt.Sprintf("planning (wake %d)", a.wake)
				if a.closing {
					a.Doing = "writing the closing report"
				}
			case RoleReviewer:
				a.Doing = "reviewing the proposed answer"
			default:
				a.Doing = "working on " + a.TaskID
			}
		case a.waitingOn != "" && status[strings.Fields(a.waitingOn)[0]] == store.TaskWaiting:
			a.State, a.Doing = NowWaiting, "waiting for the person's decision on "+a.waitingOn
		default:
			a.State, a.Doing = NowIdle, "idle"
		}
		out = append(out, a.AgentNow)
	}
	rank := func(a AgentNow) string {
		r := map[string]string{RolePlanner: "0", RoleWorker: "1", RoleReviewer: "2"}[a.Role]
		if r == "" {
			r = "3"
		}
		return r + fmt.Sprintf("%08s", a.Agent)
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// actionText says what one event did, in a few words.
func actionText(typ string, data map[string]any) string {
	str := func(k string) string { v, _ := data[k].(string); return v }
	switch typ {
	case EventRunStarted:
		if t := str("task_id"); t != "" {
			return "started a run on " + t
		}
		return "started a run"
	case EventRunEnded:
		return "run ended: " + str("reason")
	case store.EventTaskAdded:
		return "added task " + str("task_id")
	case store.EventTaskClaimed:
		return "took task " + str("task_id")
	case store.EventTaskCompleted:
		return "completed " + str("task_id") + " (" + str("status") + ")"
	case store.EventTaskDropped:
		return "dropped task " + str("task_id")
	case store.EventTaskInvalidated:
		if r := str("replaced_by"); r != "" {
			return "invalidated task " + str("task_id") + ", replaced by " + r
		}
		return "invalidated task " + str("task_id")
	case store.EventFindingRetracted:
		return "retracted finding " + str("finding_id")
	case store.EventReportUpdated:
		return fmt.Sprintf("updated the report (version %v)", data["version"])
	case store.EventFindingPosted:
		return "posted finding " + str("finding_id")
	case store.EventDecisionNeeded:
		return "asked the person (" + str("decision_id") + ")"
	case store.EventTaskWaiting:
		return "paused " + str("task_id") + " for a decision"
	}
	return strings.ReplaceAll(typ, "_", " ")
}
