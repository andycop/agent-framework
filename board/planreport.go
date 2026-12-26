package board

// The planner's living report and its budget: what every planner wake
// carries besides the board. The report is the planner's standing answer to
// the goal, rewritten with update_report as the work goes on (every version
// is kept, store/reports.go), so a goal that ends on a limit still leaves
// something to read. The budget says what is used and left of each limit,
// and what each ended task was given, used and found.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// updateReportTool replaces the current goal's report. It does not count as
// a change to the plan (Agent.Changed): writing it is not progress on the
// board.
func (b *Board) updateReportTool(a *Agent) tool.CoreTool {
	return boardTool("update_report", "Replace your report on this goal with a new version: the whole text, in markdown, under the headings Reasoning, Findings, "+
		"Progress and Planned next steps. It is the session's standing answer, what the person reads if the session ends without a final answer. "+
		"Earlier versions are kept in the record.",
		object(map[string]any{
			"report": str(fmt.Sprintf("The whole report, in markdown (at most %d characters); it replaces the previous version", store.MaxReportChars)),
			"uses":   usesProp("The ids of the findings this version rests on, e.g. [\"F3\", \"F8\"]"),
		}, "report"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Report string   `json:"report"`
				Uses   []string `json:"uses"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			text, err := field("report", in.Report, true, store.MaxReportChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			uses, unknown, err := b.findingIDs(ctx, in.Uses, "")
			if err != nil {
				return modelError(err)
			}
			r, err := b.DB.AddReport(ctx, store.Report{SessionID: b.SessionID, Text: text, Wake: a.Wake, Closing: a.closing != nil, Uses: uses}, a.actor())
			if err != nil {
				return modelError(err)
			}
			a.reports.Add(1)
			return tool.Text(fmt.Sprintf("Report saved as version %d.%s", r.Version, notFindings("uses", unknown)))
		})
}

// reportText is the part of a planner message that shows the current
// report (ok false: none yet) and says when the previous wake left it as it
// was.
func reportText(r store.Report, ok bool, wake int) string {
	if !ok {
		if wake > 1 {
			return "\nYOUR REPORT: none yet, and your previous wake did not write one. Write it in this wake with update_report.\n"
		}
		return "\nYOUR REPORT: none yet. Write the first version now with update_report.\n"
	}
	stale := ""
	if r.Wake < wake-1 {
		stale = "You did not update the report in your previous wake.\n"
	}
	return fmt.Sprintf("\nYOUR REPORT SO FAR (version %d, written in wake %d; update_report replaces all of it):\n%s\n(end of your report)\n"+
		"The report is your own earlier notes, not board state. Where it disagrees with the tasks and findings on the board, the board is right: correct the report.\n%s",
		r.Version, r.Wake, r.Text, stale)
}

// wakeBudget is what is used of the current goal's limits when a planner
// wake begins.
type wakeBudget struct {
	Work            WorkBudget
	Review          int        // the most calls a review of the answer takes; 0 when there is no reviewer
	Costs           []taskCost // the ended tasks, most recent first
	Wall, MaxWall   time.Duration
	Wakes, MaxWakes int // this wake included
	Tasks, MaxTasks int
	Calls, MaxCalls int // the planner's own, before this wake
	// Web is what the session has left of the web; nil when it lists no
	// sites.
	Web *store.WebAllowance
}

// WakeBudget is what a planner wake was shown of the budget, as recorded with
// it (planner_woken). The web's are nil when the session lists no sites.
type WakeBudget struct {
	WorkTotal      int  `json:"work_total"`
	WorkSpent      int  `json:"work_spent"`
	WorkReserved   int  `json:"work_reserved"`
	WorkFree       int  `json:"work_free"`
	InFlight       int  `json:"in_flight"`
	PlannerCalls   int  `json:"planner_calls"`
	MaxPlanner     int  `json:"max_planner_calls"`
	Wakes          int  `json:"wakes"`
	MaxWakes       int  `json:"max_wakes"`
	Tasks          int  `json:"tasks"`
	MaxTasks       int  `json:"max_tasks"`
	WallSeconds    int  `json:"wall_seconds"`
	MaxWallSeconds int  `json:"max_wall_seconds"`
	FetchesLeft    *int `json:"fetches_left"`
	MaxFetches     *int `json:"max_fetches"`
	LookupsLeft    *int `json:"lookups_left"`
	MaxLookups     *int `json:"max_lookups"`
}

func (w wakeBudget) record() WakeBudget {
	b := WakeBudget{WorkTotal: w.Work.Total, WorkSpent: w.Work.Spent, WorkReserved: w.Work.Reserved, WorkFree: w.Work.Free(), InFlight: w.Work.InFlight,
		PlannerCalls: w.Calls, MaxPlanner: w.MaxCalls, Wakes: w.Wakes, MaxWakes: w.MaxWakes, Tasks: w.Tasks, MaxTasks: w.MaxTasks,
		WallSeconds: int(w.Wall.Seconds()), MaxWallSeconds: int(w.MaxWall.Seconds())}
	if a := w.Web; a != nil {
		b.FetchesLeft, b.MaxFetches, b.LookupsLeft, b.MaxLookups = &a.Fetches, &a.MaxFetches, &a.Lookups, &a.MaxLookups
	}
	return b
}

// Text renders the budget for the planner's message.
func (w wakeBudget) Text() string {
	left := func(used, limit int) int { return max(limit-used, 0) }
	var b strings.Builder
	b.WriteString("\nYOUR BUDGET for this goal:\n")
	fmt.Fprintf(&b, "- Work budget, the model calls of the workers%s (your own are not counted): %d in all, %d spent, %d reserved by %d task(s) in flight, %d free to allocate.\n",
		map[bool]string{true: " and the reviewer"}[w.Review > 0], w.Work.Total, w.Work.Spent, w.Work.Reserved, w.Work.InFlight, w.Work.Free())
	if w.Review > 0 {
		fmt.Fprintf(&b, "- A review of your final answer takes at most %d calls out of what is free: leave room for it.\n", w.Review)
	}
	fmt.Fprintf(&b, "- Wall time: %s used of %s, %s left.\n", spanText(w.Wall), spanText(w.MaxWall), spanText(max(w.MaxWall-w.Wall, 0)))
	fmt.Fprintf(&b, "- Planner wakes: %d used of %d, this one included, %d left.\n", w.Wakes, w.MaxWakes, left(w.Wakes, w.MaxWakes))
	fmt.Fprintf(&b, "- Your own model calls, over all your wakes: %d used of %d, %d left.\n", w.Calls, w.MaxCalls, left(w.Calls, w.MaxCalls))
	fmt.Fprintf(&b, "- Tasks: %d issued of at most %d, %d left.\n", w.Tasks, w.MaxTasks, left(w.Tasks, w.MaxTasks))
	if a := w.Web; a != nil {
		fmt.Fprintf(&b, "- Websites, for the whole session and all its goals: %d page fetches left of %d (a host checked with host_check takes %d), %d names left to look up of %d",
			a.Fetches, a.MaxFetches, web.HostFetches, a.Lookups, a.MaxLookups)
		if a.Network {
			fmt.Fprintf(&b, ", %.1f MB left of %d MB that commands may download", float64(a.Download)/1e6, a.MaxDownload)
		}
		b.WriteString(". When they are used up no more is read: have what matters most read first.\n")
	}
	finished, used := 0, 0
	for _, c := range w.Costs {
		if c.Status == store.TaskDone || c.Status == store.TaskFailed {
			finished++
			used += c.Used
		}
	}
	if len(w.Costs) > 0 {
		b.WriteString("- What ended tasks cost, most recent first (task: calls allocated, used; findings posted):\n")
		for _, c := range w.Costs[:min(len(w.Costs), maxCostRows)] {
			fmt.Fprintf(&b, "    %s %s: %d, %d; %d\n", c.ID, c.Status, c.Allocated, c.Used, c.Findings)
		}
		if n := len(w.Costs) - maxCostRows; n > 0 {
			fmt.Fprintf(&b, "    (%d earlier ones not shown)\n", n)
		}
	}
	if finished > 0 {
		fmt.Fprintf(&b, "- Average used per finished task: %.1f calls (%d for %d).\n", float64(used)/float64(finished), used, finished)
	}
	return b.String()
}

// spanText is a duration as people read it: "1h 5m", "48m", "30s". Above
// ten minutes seconds are left out.
func spanText(d time.Duration) string {
	if d >= 10*time.Minute {
		d = d.Round(time.Minute)
	} else {
		d = d.Round(time.Second)
	}
	var parts []string
	if h := d / time.Hour; h > 0 {
		parts = append(parts, fmt.Sprintf("%dh", h))
	}
	if m := d % time.Hour / time.Minute; m > 0 {
		parts = append(parts, fmt.Sprintf("%dm", m))
	}
	if sec := d % time.Minute / time.Second; sec > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", sec))
	}
	return strings.Join(parts, " ")
}

// budgetNow measures the goal's budget for a planner wake (s.wakes already
// counts it) from the board as it stands, and brings the calls used in st's
// tasks up to date with it, so that the wake shows one set of figures. live
// is the worker runs that were going when st was read (liveRuns).
func (s *session) budgetNow(ctx context.Context, st store.BoardState, live map[string]*Agent) (wakeBudget, error) {
	l := s.cfg.Limits
	work := s.measure(st.Tasks, live, "")
	w := wakeBudget{Work: work, Costs: taskCosts(st, s.goal.cur.N), Wall: s.wall.Used(), MaxWall: time.Duration(l.MaxWallTime),
		Wakes: s.wakes, MaxWakes: l.MaxPlannerWakes, Tasks: s.tasksUsed(st), MaxTasks: l.MaxTasks,
		Calls: work.Planner, MaxCalls: PlannerCallLimit(s.cfg)}
	if s.cfg.GoalDecider == DeciderReviewer {
		w.Review = s.cfg.Reviewer.MaxTurns
	}
	if len(s.cfg.Web.Sites) > 0 {
		left, err := s.db.WebAllowance(ctx, s.sess.ID)
		if err != nil {
			return wakeBudget{}, err
		}
		w.Web = &left
	}
	return w, nil
}

// tasksUsed counts the tasks that count against the current goal's
// allowance. Each goal has its own; tasks carried into a seeded copy count
// against none.
func (s *session) tasksUsed(st store.BoardState) int {
	if s.goal.followOn() || s.seed != nil {
		return goalTasks(st, s.goal)
	}
	return len(st.Tasks)
}
