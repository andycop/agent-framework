package board

// The planner's runs as records, worked out from a session's events: why each
// began, what had changed, what it was shown and what it decided. Nothing here
// is read by the runner; it is for people.

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/andycop/agent-framework/store"
)

// WakeEvents are the events WakesOf reads.
var WakeEvents = []string{EventPlannerWoken, EventRunStarted, EventRunEnded,
	EventGoalFinished, EventGoalProposed, EventGoalApproved, EventGoalRejected, store.EventGoalStarted, store.EventReportUpdated,
	store.EventTaskAdded, store.EventTaskDropped, store.EventTaskInvalidated, store.EventFindingRetracted, store.EventFindingPosted,
	store.EventTaskCompleted, store.EventTaskAutoCompleted, store.EventTaskReopened, store.EventTaskCallsRenewed,
	store.EventDecisionNeeded, store.EventSiteNeeded, store.EventDecisionAnswered, store.EventDecisionDefaulted, store.EventDirectionPosted}

// Wake is one run of the planner.
type Wake struct {
	Goal int `json:"goal"`
	// Wake is its number, which starts again with each goal; Run is its key.
	Wake      int       `json:"wake"`
	Run       string    `json:"run"`
	Started   time.Time `json:"-"`
	Ended     time.Time `json:"-"`
	EndReason string    `json:"end_reason"`
	Calls     int       `json:"calls"`
	// Closing: the closing turn, which nothing woke.
	Closing bool        `json:"closing"`
	Reason  string      `json:"reason"`
	Causes  []WakeCause `json:"causes"`
	// ReasonHolds is false where the reason says that tasks finished and none
	// had (until schema version 15, a late answer was recorded so).
	ReasonHolds bool `json:"reason_holds"`
	Open        int  `json:"open"`
	Claimed     int  `json:"claimed"`
	// Round is the 1st, 2nd, ... round of the goal that it planned; 0: none.
	Round     int         `json:"round"`
	RoundNote string      `json:"round_note"`
	Changed   WakeChanged `json:"changed"`
	Decided   WakeDecided `json:"decided"`
	Budget    *WakeBudget `json:"budget"`

	looked int64 // what it was shown goes up to this event
}

// WakeChanged is what happened between the start of the wake before and this.
type WakeChanged struct {
	Since       time.Time       `json:"-"` // zero for the first wake: the session's start
	TasksDone   []string        `json:"tasks_done"`
	TasksFailed []string        `json:"tasks_failed"`
	Findings    []string        `json:"findings"`
	Decisions   []DecisionMoved `json:"decisions"`
	Directions  []string        `json:"directions"`
	Reopened    []string        `json:"reopened"`
	Renewed     []TaskRenewed   `json:"renewed"`
}

// DecisionMoved is a decision that was answered, or whose time ran out.
type DecisionMoved struct {
	ID     string `json:"id"`
	Task   string `json:"task"`
	How    string `json:"how"` // answered, answered_late, changed, timed_out
	Answer string `json:"answer"`
	By     string `json:"by"`
}

// TaskRenewed is a fresh share of calls for another attempt at a task.
type TaskRenewed struct {
	Task  string `json:"task"`
	Calls int    `json:"calls"`
}

// WakeDecided is what the planner did in a wake.
type WakeDecided struct {
	TasksAdded  []TaskPlanned `json:"tasks_added"`
	Dropped     []string      `json:"tasks_dropped"`
	Invalidated []string      `json:"tasks_invalidated"`
	Retracted   []string      `json:"findings_retracted"`
	Asked       []string      `json:"asked"`
	Reports     []int         `json:"reports"`
	Goal        string        `json:"goal"`    // "", met, no_answer, proposed
	Verdict     string        `json:"verdict"` // the reviewer's: "", approved, rejected
}

// TaskPlanned is a task a wake added.
type TaskPlanned struct {
	ID       string   `json:"id"`
	Calls    int      `json:"calls"`
	Uses     []string `json:"uses"`
	Replaces string   `json:"replaces"`
}

// eventFields is what WakesOf and TaskActivity read of an event.
type eventFields struct {
	Task      string      `json:"task_id"`
	Finding   string      `json:"finding_id"`
	Decision  string      `json:"decision_id"`
	Direction string      `json:"direction_id"`
	Worker    string      `json:"worker"`
	Role      string      `json:"role"`
	Status    any         `json:"status"`
	Answer    string      `json:"answer"`
	By        string      `json:"by"`
	Reason    string      `json:"reason"`
	Replaces  string      `json:"replaces"`
	Late      bool        `json:"late"`
	Changed   string      `json:"changed_from"`
	Goal      int         `json:"goal"`
	Wake      int         `json:"wake"`
	Open      int         `json:"open"`
	Claimed   int         `json:"claimed"`
	Calls     int         `json:"calls"`
	Version   int         `json:"version"`
	Closing   bool        `json:"closing"`
	Answered  any         `json:"answered"`
	Uses      []string    `json:"uses"`
	Causes    []WakeCause `json:"causes"`
	Looked    int64       `json:"looked_seq"`
	Budget    *WakeBudget `json:"budget"`
}

func dataOf(e store.Event) (d eventFields) {
	json.Unmarshal([]byte(e.DataJSON), &d)
	return d
}

// WakesOf returns the planner's runs, oldest first, from a session's events
// (those of WakeEvents, oldest first). rounds are the rounds of each goal
// (RoundsByGoal). cut says that the oldest events are missing.
func WakesOf(evs []store.Event, rounds []GoalRounds, cut bool) []Wake {
	wakes := []Wake{}
	at := map[string]int{} // run -> its place in wakes
	goal, proposed := 1, -1
	for _, e := range evs {
		d := dataOf(e)
		i, known := at[e.RunID]
		known = known && e.RunID != ""
		var w *Wake
		if known {
			w = &wakes[i]
		}
		switch e.Type {
		case store.EventGoalStarted:
			goal, proposed = max(d.Goal, 1), -1
		case EventPlannerWoken:
			at[e.RunID] = len(wakes)
			wakes = append(wakes, Wake{Goal: goal, Wake: d.Wake, Run: e.RunID, Started: e.At, Reason: d.Reason, Causes: d.Causes,
				ReasonHolds: true, Open: d.Open, Claimed: d.Claimed, Budget: d.Budget, looked: cmpSeq(d.Looked, e.Seq)})
		case EventRunStarted:
			if d.Role == RolePlanner && !known {
				at[e.RunID] = len(wakes)
				wakes = append(wakes, Wake{Goal: goal, Wake: d.Wake, Run: e.RunID, Started: e.At, Closing: d.Closing, ReasonHolds: true, looked: e.Seq})
			}
		case EventRunEnded:
			if known {
				w.Ended, w.EndReason, w.Calls = e.At, d.Reason, d.Calls
			}
		case store.EventTaskAdded:
			if known {
				w.Decided.TasksAdded = append(w.Decided.TasksAdded, TaskPlanned{d.Task, d.Calls, d.Uses, d.Replaces})
			}
		case store.EventTaskDropped:
			if known {
				w.Decided.Dropped = append(w.Decided.Dropped, d.Task)
			}
		case store.EventTaskInvalidated:
			if known {
				w.Decided.Invalidated = append(w.Decided.Invalidated, d.Task)
			}
		case store.EventFindingRetracted:
			if known {
				w.Decided.Retracted = append(w.Decided.Retracted, d.Finding)
			}
		case store.EventDecisionNeeded, store.EventSiteNeeded:
			if known && !slices.Contains(w.Decided.Asked, d.Decision) {
				w.Decided.Asked = append(w.Decided.Asked, d.Decision)
			}
		case store.EventReportUpdated:
			if known {
				w.Decided.Reports = append(w.Decided.Reports, d.Version)
			}
		case EventGoalFinished:
			if known {
				if w.Decided.Goal = "met"; d.Answered == false {
					w.Decided.Goal = "no_answer"
				}
			}
		case EventGoalProposed:
			if known {
				w.Decided.Goal, proposed = "proposed", i
			}
		case EventGoalApproved, EventGoalRejected:
			if proposed >= 0 {
				if wakes[proposed].Decided.Verdict = "rejected"; e.Type == EventGoalApproved {
					wakes[proposed].Decided.Verdict = "approved"
				}
			}
		}
	}
	since, first := int64(0), 0 // the events before wake i begin at first
	for i := range wakes {
		w := &wakes[i]
		w.Changed = changedIn(evs, &first, since, w.looked)
		if since = w.looked; i > 0 {
			w.Changed.Since = wakes[i-1].Started
		}
		if w.Reason == reasonTasks && len(w.Changed.TasksDone)+len(w.Changed.TasksFailed) == 0 && !(cut && i == 0) {
			w.ReasonHolds = false
		}
		for _, g := range rounds {
			for n, r := range g.Rounds {
				if g.Goal == w.Goal && r.Wake == w.Wake && !w.Closing {
					w.Round, w.RoundNote = n+1, r.Note
				}
			}
		}
		w.Decided.fill()
	}
	return wakes
}

func cmpSeq(a, b int64) int64 {
	if a > 0 {
		return a
	}
	return b
}

// changedIn gathers what happened after event since and up to event last;
// evs[*first:] holds it, and *first is moved past it.
func changedIn(evs []store.Event, first *int, since, last int64) WakeChanged {
	c := WakeChanged{TasksDone: []string{}, TasksFailed: []string{}, Findings: []string{}, Decisions: []DecisionMoved{},
		Directions: []string{}, Reopened: []string{}, Renewed: []TaskRenewed{}}
	add := func(to *[]string, id string) {
		if id != "" && !slices.Contains(*to, id) {
			*to = append(*to, id)
		}
	}
	for ; *first < len(evs) && evs[*first].Seq <= last; *first++ {
		e := evs[*first]
		if e.Seq <= since {
			continue
		}
		d := dataOf(e)
		switch e.Type {
		case store.EventTaskCompleted, store.EventTaskAutoCompleted:
			if d.Status == store.TaskFailed {
				add(&c.TasksFailed, d.Task)
			} else {
				add(&c.TasksDone, d.Task)
			}
		case store.EventFindingPosted:
			add(&c.Findings, d.Finding)
		case store.EventDirectionPosted:
			add(&c.Directions, d.Direction)
		case store.EventTaskReopened:
			add(&c.Reopened, d.Task)
		case store.EventTaskCallsRenewed:
			c.Renewed = append(c.Renewed, TaskRenewed{d.Task, d.Calls})
		case store.EventDecisionDefaulted:
			c.Decisions = append(c.Decisions, DecisionMoved{d.Decision, d.Task, "timed_out", d.Answer, d.By})
		case store.EventDecisionAnswered:
			how := "answered"
			if d.Late {
				how = "answered_late"
			} else if d.Changed != "" {
				how = "changed"
			}
			c.Decisions = append(c.Decisions, DecisionMoved{d.Decision, d.Task, how, d.Answer, d.By})
		}
	}
	return c
}

// fill has every list there, if empty.
func (d *WakeDecided) fill() {
	for _, l := range []*[]string{&d.Dropped, &d.Invalidated, &d.Retracted, &d.Asked} {
		if *l == nil {
			*l = []string{}
		}
	}
	if d.TasksAdded == nil {
		d.TasksAdded = []TaskPlanned{}
	}
	if d.Reports == nil {
		d.Reports = []int{}
	}
}
