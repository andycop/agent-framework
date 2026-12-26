package board

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// firsts records the first message of every planner run, in order.
type firsts struct {
	mu   sync.Mutex
	msgs []string
}

func (f *firsts) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, s)
}

func (f *firsts) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

func wantAll(t *testing.T, name, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", name, w, text)
		}
	}
}

// The planner's report: every version is stored with the wake and run that
// wrote it, the next wake shows the current one in full, and a wake says
// when the one before left it as it was.
func TestReportInTheNextWake(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		seen.add(first)
		switch wakeOf(first) {
		case 1:
			return tools_(tc{"update_report", `{"report":"## Reasoning\nstart with the log\n\n## Findings\nnone yet"}`},
				tc{"add_task", `{"title":"a","calls":5}`})
		case 2:
			return addTasks("b")
		case 3:
			return tools_(tc{"update_report", `{"report":"## Findings\nF1 confirmed"}`}, tc{"add_task", `{"title":"c","calls":5}`})
		}
		return tools_(tc{"finish_goal", `{"summary":"done"}`})
	}}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Workers = 1; c.WakeRule = WakeQueueEmpty }))
	msgs := seen.all()
	if res.Outcome != OutcomeGoalMet || res.ClosingCalls != 0 || len(msgs) != 4 {
		t.Fatalf("result %+v, %d wakes", res, len(msgs))
	}
	wantAll(t, "wake 1", msgs[0], "YOUR REPORT: none yet.")
	wantAll(t, "wake 2", msgs[1], "YOUR REPORT SO FAR (version 1, written in wake 1;", "## Reasoning\nstart with the log\n\n## Findings\nnone yet\n(end of your report)")
	wantAll(t, "wake 3", msgs[2], "(version 1, written in wake 1;", "You did not update the report in your previous wake.")
	wantAll(t, "wake 4", msgs[3], "(version 2, written in wake 3;", "F1 confirmed")
	for _, i := range []int{0, 1, 3} {
		if strings.Contains(msgs[i], "You did not update") {
			t.Errorf("wake %d says the report is stale", i+1)
		}
	}
	rs, err := e.db.Reports(ctx, sess.ID, 1)
	if err != nil || len(rs) != 2 || rs[0].Wake != 1 || rs[1].Wake != 3 || rs[0].Closing || !strings.HasSuffix(rs[0].RunID, "-planner") {
		t.Fatalf("reports %+v %v", rs, err)
	}
	types := e.eventTypes(t, sess.ID)
	if count(types, store.EventReportUpdated) != 2 || count(types, EventClosingStarted) != 0 {
		t.Fatalf("events %v", types)
	}
}

// A report that is empty or too long is refused with the limit named, and
// an oversized one leaves the previous version in place.
func TestUpdateReportCaps(t *testing.T) {
	e, b := boardFor(t, nil)
	p := &Agent{Role: RolePlanner, Name: "planner", RunID: "r", Wake: 1}
	up := find(b.PlannerTools(p), "update_report")
	if out, isErr := call(t, up, `{"report":"first"}`); isErr || out != "Report saved as version 1." {
		t.Fatalf("%q %v", out, isErr)
	}
	if out, isErr := call(t, up, `{"report":"`+strings.Repeat("x", store.MaxReportChars+1)+`"}`); !isErr || !strings.Contains(out, "20001 characters; the limit is 20000") {
		t.Fatalf("%q %v", out, isErr)
	}
	if out, isErr := call(t, up, `{"report":" "}`); !isErr || !strings.Contains(out, "report is required") {
		t.Fatalf("%q %v", out, isErr)
	}
	if r, ok, err := e.db.LatestReport(context.Background(), b.SessionID, 1); !ok || err != nil || r.Text != "first" {
		t.Fatalf("latest %+v %v %v", r, ok, err)
	}
	if p.Changed() {
		t.Fatal("writing the report counts as a change to the plan")
	}
	if got := names(b.ClosingTools(p)); got != "update_report,read_board,search_board" {
		t.Fatalf("closing tools %s", got)
	}
}

// await waits for ch in a scripted reply, for a while: a scheduling bug fails
// the test instead of hanging it.
func await(t *testing.T, ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Errorf("gave up waiting for %s", what)
	}
}

// lateCalls is a store the calls made on a task have not reached yet: they
// are written off the call path (callstate.go).
type lateCalls struct{ store.JobStore }

func (lateCalls) SetTaskCallsUsed(context.Context, string, string, int) error { return nil }

// Every wake states the budget: what is used and left of each limit, and
// once a task has ended what it was given, used and found. The task's figure
// is as current as the budget's, though its worker is still at its closing
// line and the store is behind.
func TestBudgetInTheWake(t *testing.T) {
	e := newEnv(t)
	for _, rule := range []string{WakeOnCompletion, WakeQueueEmpty} {
		var seen firsts
		closing, woken := make(chan struct{}), make(chan struct{})
		f := &fake{worker: func(first string, n int, req llm.CompletionRequest) turn {
			if n == 3 {
				close(closing)
				await(t, woken, "wake 2")
			}
			return diligentWorker(first, n, req)
		}, planner: func(first string, n int, req llm.CompletionRequest) turn {
			switch {
			case n == 0:
				seen.add(first)
				if wakeOf(first) == 2 {
					close(woken)
				}
			case wakeOf(first) == 1:
				await(t, closing, "the worker's closing line")
			}
			return plannerPlanThenFinish("count")(first, n, req)
		}}
		sess, err := CreateSession(context.Background(), e.db, "g", e.config(func(c *Config) {
			c.Workers, c.WakeRule, c.MaxConcurrentCalls = 1, rule, 2
			c.Limits.MaxModelCalls, c.Limits.MaxTasks, c.Limits.MaxPlannerWakes = 21, 5, 9
			c.Limits.MaxWallTime = Duration(20 * time.Minute)
		}), store.Session{}, store.Actor{Agent: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := (&Runner{DB: lateCalls{e.runnerDB(sess.ID)}, Factory: e.factory(f)}).Run(ctx, sess.ID)
		msgs := seen.all()
		if err != nil || res.Outcome != OutcomeGoalMet || len(msgs) != 2 {
			t.Fatalf("%s: %+v %v, %d wakes", rule, res, err, len(msgs))
		}
		wantAll(t, rule+" wake 1", msgs[0], "- Work budget, the model calls of the workers (your own are not counted): 21 in all, 0 spent, 0 reserved by 0 task(s) in flight, 21 free to allocate.",
			"- Wall time: 0s used of 20m, 20m left.", "- Planner wakes: 1 used of 9, this one included, 8 left.", "- Tasks: 0 issued of at most 5, 5 left.")
		if strings.Contains(msgs[0], "ended tasks cost") || strings.Contains(msgs[0], "Average used") || strings.Contains(msgs[0], "review of your final answer") {
			t.Errorf("a cost before any task ended, or a review with no reviewer:\n%s", msgs[0])
		}
		// The worker reads, posts, reports and says its closing line: 4 of
		// its 10 calls. Its unused 6 are back.
		wantAll(t, rule+" wake 2", msgs[1], "- Planner wakes: 2 used of 9", "- Tasks: 1 issued of at most 5, 4 left.", "- What ended tasks cost, most recent first",
			"(task: calls allocated, used; findings posted):\n    T1 done: 10, 4; 1\n", "- Average used per finished task: 4.0 calls (4 for 1).",
			"21 in all, 4 spent, 0 reserved by 0 task(s) in flight, 17 free to allocate.", "{used 4 of 10 calls}")
	}
}

func TestBudgetText(t *testing.T) {
	w := wakeBudget{Work: WorkBudget{Total: 60, Spent: 41, Reserved: 9, InFlight: 2}, Review: 20, Wall: 72 * time.Minute, MaxWall: time.Hour,
		Wakes: 3, MaxWakes: 3, Tasks: 9, MaxTasks: 8, Costs: []taskCost{{"T4", "dropped", 5, 1, 0}, {"T3", "done", 10, 8, 2}, {"T1", "failed", 20, 20, 1}}}
	wantAll(t, "budget", w.Text(), "the workers and the reviewer (your own are not counted): 60 in all, 41 spent, 9 reserved by 2 task(s) in flight, 10 free",
		"A review of your final answer takes at most 20 calls", "1h 12m used of 1h, 0s left", "3 used of 3, this one included, 0 left", "9 issued of at most 8, 0 left",
		"    T4 dropped: 5, 1; 0\n    T3 done: 10, 8; 2\n    T1 failed: 20, 20; 1\n", "Average used per finished task: 14.0 calls (28 for 2).")
	for i := range 20 { // the table is capped
		w.Costs = append(w.Costs, taskCost{ID: fmt.Sprintf("T%d", 50+i), Status: "done", Allocated: 5, Used: 2})
	}
	if out := w.Text(); strings.Count(out, "\n    T") != maxCostRows || !strings.Contains(out, "    (11 earlier ones not shown)\n") {
		t.Errorf("table of %d:\n%s", len(w.Costs), out)
	}
	for d, want := range map[time.Duration]string{0: "0s", 90 * time.Second: "1m 30s", 10*time.Minute + 20*time.Second: "10m", 61 * time.Minute: "1h 1m"} {
		if got := spanText(d); got != want {
			t.Errorf("spanText(%s) = %q, want %q", d, got, want)
		}
	}
}

// The prompts of both wake rules ask for the report and for planning
// within the budget; the closing turn is promised only when there is one.
func TestPlannerIsToldAboutReportAndBudget(t *testing.T) {
	for _, closing := range []int{0, 4} {
		for _, rule := range []string{WakeOnCompletion, WakeQueueEmpty} {
			e := newEnv(t)
			f := &fake{worker: diligentWorker, planner: plannerPlanThenFinish("a")}
			e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.WakeRule = rule; c.Limits.SetClosing(closing) }))
			sys := f.systems[0]
			wantAll(t, rule, sys, "Keep a REPORT with update_report", "- Reasoning:", "- Findings:", "- Progress:", "- Planned next steps:", "You own the WORK BUDGET")
			if got := strings.Contains(sys, "one short closing turn (at most 4 model calls)"); got != (closing == 4) {
				t.Errorf("closing_calls %d: closing turn mentioned %v", closing, got)
			}
		}
	}
}
