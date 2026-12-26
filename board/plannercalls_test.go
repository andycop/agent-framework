package board

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// The planner has a call budget of its own for a goal. When it is used up
// the goal ends as at the wake limit, with the closing turn on its own
// allowance, and nothing goes past it.
func TestPlannerCallBudget(t *testing.T) {
	e := newEnv(t)
	var seen firsts
	plan := explorer(new(firsts), writesReport)
	f := &fake{worker: diligentWorker, planner: func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 {
			seen.add(first)
		}
		return plan(first, n, req)
	}}
	const limit, closing = 5, 3
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.Workers, c.Limits.MaxPlannerCalls = 1, limit
		c.Limits.SetClosing(closing)
	}))
	if res.Outcome != OutcomeLimitPlannerWakes || !strings.Contains(res.Detail, "max_planner_calls 5 reached") {
		t.Fatalf("ended %s: %s", res.Outcome, res.Detail)
	}
	if res.PlannerCalls != limit || res.ClosingCalls == 0 || res.ClosingCalls > closing {
		t.Errorf("%d planner calls and %d closing", res.PlannerCalls, res.ClosingCalls)
	}
	if n := f.roleCalls(RolePlanner); n != res.PlannerCalls+res.ClosingCalls {
		t.Errorf("the model saw %d planner calls, counted %d+%d", n, res.PlannerCalls, res.ClosingCalls)
	}
	if rs, _ := e.db.Reports(context.Background(), sess.ID, 1); len(rs) == 0 || !rs[len(rs)-1].Closing {
		t.Errorf("no closing report: %+v", rs)
	}
	msgs := seen.all()
	wantAll(t, "wake 1", msgs[0], "- Your own model calls, over all your wakes: 0 used of 5, 5 left.")
	if len(msgs) > 1 && !strings.Contains(msgs[1], " used of 5, ") {
		t.Errorf("wake 2:\n%s", msgs[1])
	}
}

func TestPlannerCallLimit(t *testing.T) {
	with := func(calls, wakes, turns int) Config {
		c := Defaults()
		c.Limits.MaxPlannerCalls, c.Limits.MaxPlannerWakes, c.Planner.MaxTurns = calls, wakes, turns
		return c
	}
	for _, x := range []struct {
		c     Config
		want  int
		total int
	}{
		{Defaults(), 60, 366},
		{with(0, 30, 20), 60, 366}, // a session from before the setting
		{with(200, 30, 20), 200, 506},
		{with(200, 3, 4), 12, 318}, // the wakes allow less
	} {
		if got, all := PlannerCallLimit(x.c), SessionCallLimit(x.c); got != x.want || all != x.total {
			t.Errorf("%+v: %d and %d, want %d and %d", x.c.Limits, got, all, x.want, x.total)
		}
	}
	old, err := ParseConfig(`{"root":"/x","limits":{"max_planner_wakes":30}}`)
	if err != nil || old.Limits.MaxPlannerCalls != DefaultPlannerCalls {
		t.Errorf("an old session: %+v %v", old.Limits, err)
	}
	for _, v := range []any{0, -1} {
		if _, _, _, err := ApplySettings("g", Defaults(), map[string]any{"limits.max_planner_calls": v}); err == nil {
			t.Errorf("%v was accepted", v)
		}
	}
}

// A call that would send more than the window is not made: what is set
// aside for a session is its calls times its windows.
func TestNoCallOverTheWindow(t *testing.T) {
	ri := &runInfo{win: windowState{window: 1000, ratio: 2}}
	for _, x := range []struct {
		last callSeen
		sent int
		ok   bool
	}{
		{callSeen{}, 500, true}, {callSeen{}, 501, false},
		{callSeen{sentEst: 400, reported: 700}, 550, true}, {callSeen{sentEst: 400, reported: 700}, 551, false},
	} {
		ri.win.last = x.last
		if err := ri.fits(x.sent); (err == nil) != x.ok || err != nil && !errors.Is(err, errOverWindow) {
			t.Errorf("%+v then %d: %v", x.last, x.sent, err)
		}
	}
	ri.win = windowState{ratio: 1}
	if err := ri.fits(1e9); err != nil {
		t.Errorf("no window: %v", err)
	}
	ri.win.most = 100
	if err := ri.fits(101); err == nil {
		t.Error("over the most for an unknown window")
	}

	// In a session: every request the model got was within the window.
	e := newEnv(t)
	var most atomic.Int64
	f := &fake{planner: plannerPlanThenFinish("read"), worker: func(first string, n int, req llm.CompletionRequest) turn {
		if s := int64(estimateRequest(req)); s > most.Load() {
			most.Store(s)
		}
		return tools_(tc{"post_finding", fmt.Sprintf(`{"headline":"a fact","text":%q}`, strings.Repeat("found it. ", 300))})
	}}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.Workers, c.Worker.Window, c.Escalation.Kinds = 1, 6000, []string{}
	}))
	if m := most.Load(); m == 0 || m > 6000 {
		t.Errorf("a request of about %d tokens with a window of 6000 (%+v)", m, res)
	}
	runs, _ := e.db.SessionRuns(context.Background(), sess.ID, 1)
	said := false
	for _, r := range runs {
		said = said || strings.Contains(r.Error, "no longer fits")
	}
	if !said {
		t.Errorf("no run says why: %+v", runs)
	}
}
