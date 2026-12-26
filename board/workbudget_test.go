package board

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// readsForever never reports.
func readsForever(string, int, llm.CompletionRequest) turn {
	return tools_(tc{"read_file", `{"path":"api.log","limit":1}`})
}

// quietPlanner adds what add gives on its first wake, then nothing.
func quietPlanner(seen *firsts, add turn) script {
	return func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 {
			seen.add(first)
		}
		switch {
		case isClosing(first):
			return writesReport(first, n, req)
		case n > 0:
			return text("ok")
		case wakeOf(first) == 1:
			return add
		}
		return text("nothing to add")
	}
}

func lastText(req llm.CompletionRequest) string { return fmt.Sprint(req.Messages[len(req.Messages)-1]) }

// add_task and a replacement are refused on arithmetic, with the figures;
// shares are reserved while a task is in flight and come back when it ends.
func TestTaskShareRefusalsAndReturns(t *testing.T) {
	ctx := context.Background()
	e, b := boardFor(t, func(c *Config) { c.Limits.MaxModelCalls = 50; c.WorkersMayAddTasks = true })
	if err := os.MkdirAll(filepath.Join(e.dir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &Agent{Role: RolePlanner, Name: "planner", RunID: "run-p"}
	ts := b.PlannerTools(p)
	add, drop, inval := find(ts, "add_task"), find(ts, "drop_task"), find(ts, "invalidate_task")
	try := func(tool interface{ Name() string }, in, want string, refused bool) {
		t.Helper()
		out, isErr := call(t, find(ts, tool.Name()), in)
		if isErr != refused || !strings.Contains(out, want) {
			t.Errorf("%s %s: refused %v %q, want %q", tool.Name(), in, isErr, out, want)
		}
	}
	try(add, `{"title":"a"}`, "calls is required: the most model calls the worker may spend on this task, 2 or more; work budget left to allocate: 50", true)
	try(add, `{"title":"a","calls":1}`, "calls is 1; a task needs at least 2 (one to look, one to report); work budget left to allocate: 50", true)
	try(add, `{"title":"a","calls":51}`, "work budget left to allocate: 50; this task asks for 51. Of the 50 work calls, 0 are spent and 0 are reserved by 0 task(s) in flight", true)
	try(add, `{"title":"a","calls":5,"scope":"../elsewhere"}`, `scope "../elsewhere"`, true)
	try(add, `{"title":"a","calls":5,"scope":"nope"}`, `scope "nope"`, true)
	try(add, `{"title":"a","calls":20}`, "Added task T1: a (20 calls). Work budget left to allocate: 30.", false)
	try(add, `{"title":"b","calls":30,"scope":"logs/"}`, "Added task T2: b (30 calls). Work budget left to allocate: 0.", false)
	try(add, `{"title":"c","calls":2}`, "work budget left to allocate: 0; this task asks for 2. Of the 50 work calls, 0 are spent and 50 are reserved by 2 task(s) in flight", true)
	if t2, _ := e.db.GetTask(ctx, b.SessionID, "T2"); t2.Scope != "logs" || t2.Calls != 30 || t2.CallsAllocated != 30 {
		t.Errorf("T2 %+v", t2)
	}

	// A replacement needs its own calls, and has the old task's unused ones.
	try(inval, `{"task_id":"T2","reason":"wrong","replacement":{"title":"b2"}}`, "replacement.calls is required", true)
	try(inval, `{"task_id":"T2","reason":"wrong","replacement":{"title":"b2","calls":31}}`, "work budget left to allocate: 30; this task asks for 31", true)
	try(inval, `{"task_id":"T2","reason":"wrong","replacement":{"title":"b2","calls":12,"scope":"api.log"}}`, "b2 (12 calls). Work budget left to allocate: 18.", false)
	if t3, _ := e.db.GetTask(ctx, b.SessionID, "T3"); t3.Calls != 12 || t3.Scope != "api.log" || t3.Replaces != "T2" {
		t.Errorf("T3 %+v", t3)
	}
	try(drop, `{"task_id":"T1","reason":"not needed"}`, "", false)
	if w, err := b.workNow(ctx, ""); err != nil || w.Reserved != 12 || w.InFlight != 1 || w.Free() != 38 {
		t.Errorf("after the drop: %+v %v", w, err)
	}

	// A worker's add_task draws on the same pool, and takes no scope.
	wk := find(b.WorkerTools(&Agent{Role: RoleWorker, Name: "worker-1", RunID: "run-w", TaskID: "T3"}), "add_task")
	if out, isErr := call(t, wk, `{"title":"w","calls":39}`); !isErr || !strings.Contains(out, "work budget left to allocate: 38; this task asks for 39") {
		t.Errorf("worker over the budget: %s", out)
	}
	if out, isErr := call(t, wk, `{"title":"w"}`); !isErr || !strings.Contains(out, "calls is required") {
		t.Errorf("worker without calls: %s", out)
	}
	if out, isErr := call(t, wk, `{"title":"w","calls":8}`); isErr || !strings.Contains(out, "left to allocate: 30") {
		t.Errorf("worker: %s", out)
	}

	// No task is given more than the hard maximum, whatever is left.
	_, big := boardFor(t, nil)
	if out, isErr := call(t, find(big.PlannerTools(p), "add_task"), `{"title":"a","calls":101}`); !isErr || !strings.Contains(out, "calls is 101; one task may be given at most 100; work budget left to allocate: 300") {
		t.Errorf("over the maximum: %s", out)
	}
}

// Only workers and the reviewer spend the budget: a planner that calls far
// more often than the limit does not end the session, and the session still
// ends at the limit, on a closing turn, with a report that names it.
func TestPlannerCallsAreNotCounted(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen firsts
	quiet := quietPlanner(&seen, addTasksOf(4, "a", "b"))
	f := &fake{worker: readsForever, planner: func(first string, n int, req llm.CompletionRequest) turn {
		if !isClosing(first) && wakeOf(first) == 1 && n < 12 {
			return tools_(tc{"read_board", `{}`})
		}
		if !isClosing(first) && wakeOf(first) == 1 {
			return quiet(first, n-12, req)
		}
		return quiet(first, n, req)
	}}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) {
		c.Workers = 1
		c.Limits.MaxModelCalls = 8
		c.Limits.MaxAttempts, c.Escalation.Kinds = 1, []string{}
	}))
	if res.Outcome != OutcomeLimitModelCalls || res.ModelCalls != 8 || res.PlannerCalls < 13 || res.ClosingCalls != 2 ||
		!strings.HasSuffix(res.Detail, "; a closing report was written (version 1)") {
		t.Fatalf("result %+v", res)
	}
	if w, p := f.roleCalls(RoleWorker), f.roleCalls(RolePlanner); w != 8 || p != res.PlannerCalls+res.ClosingCalls {
		t.Fatalf("provider saw %d worker and %d planner calls; result %+v", w, p, res)
	}
	st := must(LoadStatus(ctx, e.db, sess.ID, 5))
	if st.Work == nil || *st.Work != (WorkBudget{Goal: 1, Total: 8, Spent: 8, Planner: res.PlannerCalls, Closing: 2}) {
		t.Fatalf("stored budget %+v", st.Work)
	}
	wantAll(t, "status", FormatStatus(st), "8 of 8 calls spent, 0 reserved by 0 task(s) in flight, 0 free; planner: ", "calls, not counted; closing turn: 2")
}

// The planner's calls have a bound of their own: its own budget, or
// its wakes times its turns when that is less.
func TestPlannerCallsAreBounded(t *testing.T) {
	c := Defaults()
	if PlannerCallLimit(c) != 60 || SessionCallLimit(c) != 300+60+6 {
		t.Fatalf("limits %d %d", PlannerCallLimit(c), SessionCallLimit(c))
	}
	var why error
	g := newGate(1, 1, 2, func(err error) { why = err })
	p, w := &Agent{Role: RolePlanner}, &Agent{Role: RoleWorker}
	for _, a := range []*Agent{p, w, p} {
		done, err := g.acquire(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		done()
	}
	if _, err := g.acquire(context.Background(), w); err != errModelCalls || why != errModelCalls {
		t.Fatalf("worker over the limit: %v %v", err, why)
	}
	if _, err := g.acquire(context.Background(), p); err != errPlannerCalls || why != errPlannerCalls {
		t.Fatalf("planner over its bound: %v %v", err, why)
	}
	if work, planner := g.counts(); work != 1 || planner != 2 || p.calls.Load() != 2 || w.calls.Load() != 1 {
		t.Fatalf("counted %d %d", work, planner)
	}
}

// A worker is stopped at its task's share, whatever the role's max_turns;
// it is told its allowance and, before the last call, that it is the last.
// What it posted stays, and the result and the planner's next wake name the
// cause and the figures.
func TestWorkerIsHeldToItsShare(t *testing.T) {
	ctx := context.Background()
	for _, maxTurns := range []int{2, 30} {
		e := newEnv(t)
		var seen firsts
		var first, beforeLast, early atomic.Value
		f := &fake{planner: quietPlanner(&seen, addTasksOf(5, "a")), worker: func(m string, n int, req llm.CompletionRequest) turn {
			switch n {
			case 0:
				first.Store(m)
				return tools_(tc{"post_finding", `{"headline":"a fact","text":"seen so far"}`})
			case 3:
				early.Store(lastText(req))
			case 4:
				beforeLast.Store(lastText(req))
			}
			return readsForever(m, n, req)
		}}
		res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) {
			c.Workers = 1
			c.Limits.MaxAttempts, c.Escalation.Kinds = 1, []string{}
			c.Worker.MaxTurns = maxTurns
		}))
		if n := f.roleCalls(RoleWorker); n != 5 || res.ModelCalls != 5 {
			t.Fatalf("max_turns %d: the worker made %d calls, counted %d, want 5", maxTurns, n, res.ModelCalls)
		}
		wantAll(t, "worker message", first.Load().(string), "You have at most 5 model calls for this task", "Post findings as you go", "keep your last call for complete_task")
		if s := beforeLast.Load().(string); !strings.Contains(s, "you have ONE model call left of the 5 for this task") {
			t.Fatalf("not told before the last call: %s", s)
		}
		if s := early.Load().(string); strings.Contains(s, "ONE model call left") {
			t.Fatalf("told too early: %s", s)
		}
		task, _ := e.db.GetTask(ctx, sess.ID, "T1")
		if task.Status != store.TaskFailed || !strings.Contains(task.Result, "ended at its allocation of 5 calls") || task.CallsUsed != 5 || task.CallsAllocated != 5 {
			t.Fatalf("task %+v", task)
		}
		if fs, _ := e.db.SessionFindings(ctx, sess.ID); len(fs) != 1 {
			t.Fatalf("findings %+v", fs)
		}
		wantAll(t, "next wake", seen.all()[1], "T1 failed: 5, 5; 1", "300 in all, 5 spent, 0 reserved by 0 task(s) in flight, 295 free", "ended at its allocation of 5 calls")
	}
}

// A worker that keeps its last call for complete_task has its task done.
func TestWorkerReportsWithItsLastCall(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("a"), worker: func(m string, n int, req llm.CompletionRequest) turn {
		if strings.Contains(lastText(req), "ONE model call left") {
			return tools_(tc{"complete_task", `{"status":"done","result":"what I have"}`})
		}
		return readsForever(m, n, req)
	}}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Workers = 1 }))
	task, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	if res.Outcome != OutcomeGoalMet || task.Status != store.TaskDone || task.Result != "what I have" || task.CallsUsed != 10 || f.roleCalls(RoleWorker) != 10 {
		t.Fatalf("result %+v task %+v", res, task)
	}
}

// A task with a scope: the worker's file tools are rooted there, it is told
// so, and nothing outside opens.
func TestScopeConfinesTheWorker(t *testing.T) {
	ctx := context.Background()
	for scope, want := range map[string]string{
		"logs":       "confined to the folder logs/",
		"logs/a.txt": "the file is ./a.txt here",
	} {
		e := newEnv(t)
		os.MkdirAll(filepath.Join(e.dir, "logs"), 0o755)
		os.WriteFile(filepath.Join(e.dir, "logs", "a.txt"), []byte("INSIDE\n"), 0o644)
		os.WriteFile(filepath.Join(e.dir, "secret.txt"), []byte("OUTSIDE\n"), 0o644)
		os.Symlink("../secret.txt", filepath.Join(e.dir, "logs", "link.txt"))
		var seen firsts
		var mu sync.Mutex
		var first string
		var got []string
		quiet := quietPlanner(&seen, tools_(tc{"add_task", `{"title":"a","calls":9,"scope":"` + scope + `"}`}))
		closing := make(chan struct{})
		f := &fake{planner: func(m string, n int, req llm.CompletionRequest) turn {
			if n > 0 && wakeOf(m) == 1 {
				await(t, closing, "the worker's closing line") // wake 2 counts it
			}
			return quiet(m, n, req)
		},
			worker: func(m string, n int, req llm.CompletionRequest) turn {
				mu.Lock()
				defer mu.Unlock()
				first = m
				got = append(got, lastText(req))
				paths := []string{"a.txt", "../secret.txt", "secret.txt", filepath.Join(e.dir, "secret.txt"), "link.txt"}
				if n < len(paths) {
					return tools_(tc{"read_file", fmt.Sprintf(`{"path":%q}`, paths[n])})
				}
				if n == len(paths) {
					return tools_(tc{"complete_task", `{"status":"done","result":"r"}`})
				}
				close(closing)
				return text("done")
			}}
		_, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Workers, c.MaxConcurrentCalls = 1, 2 }))
		mu.Lock()
		defer mu.Unlock()
		wantAll(t, scope, first, want)
		if !strings.Contains(got[1], "INSIDE") {
			t.Fatalf("%s: a read inside the scope: %s", scope, got[1])
		}
		for _, s := range got[2:6] {
			if strings.Contains(s, "OUTSIDE") {
				t.Fatalf("%s: a read outside the scope went through: %s", scope, s)
			}
		}
		runs, err := e.db.SessionRuns(ctx, sess.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs {
			x, _ := e.db.GetRun(ctx, r.ID)
			if x.AgentRole == RoleWorker && !strings.Contains(x.ConfigJSON, `"task_scope":"`+scope+`"`) {
				t.Errorf("run config %s", x.ConfigJSON)
			}
		}
		wantAll(t, "planner's view", seen.all()[1], "used 7 of 9 calls; scope "+scope)
	}
}

// A retry takes a fresh share of the same size; without one in the budget it
// is not made, and the planner is told why.
func TestRetryTakesAFreshShare(t *testing.T) {
	ctx := context.Background()
	for total, want := range map[int]struct {
		used, allocated int
		result          string
	}{
		12: {8, 8, "ended at its allocation of 4 calls without calling complete_task"},
		7:  {4, 4, "(attempt 1 of 2; not tried again: another attempt needs 4 work calls and the work budget left to allocate is 3)"},
	} {
		e := newEnv(t)
		var seen firsts
		f := &fake{planner: quietPlanner(&seen, addTasksOf(4, "a")), worker: readsForever}
		res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) {
			c.Workers = 1
			c.Limits.MaxModelCalls = total
			c.Limits.MaxAttempts, c.Escalation.Kinds = 2, []string{}
		}))
		task, _ := e.db.GetTask(ctx, sess.ID, "T1")
		if task.Status != store.TaskFailed || task.CallsUsed != want.used || task.CallsAllocated != want.allocated || !strings.Contains(task.Result, want.result) || res.ModelCalls != want.used {
			t.Fatalf("budget %d: task %+v result %+v", total, task, res)
		}
		if n := count(e.eventTypes(t, sess.ID), store.EventTaskCallsRenewed); n != want.used/4-1 {
			t.Fatalf("budget %d: %d renewals", total, n)
		}
		wantAll(t, "next wake", seen.all()[1], fmt.Sprintf("T1 failed: %d, %d; 0", want.allocated, want.used), want.result[:40])
	}
}

// The reviewer spends the same budget; the planner is told what a review can
// take. A review that runs out ends the session at the limit, as before.
func TestReviewerSpendsTheWorkBudget(t *testing.T) {
	ctx := context.Background()
	var runs atomic.Int32
	e := newEnv(t)
	var firstWake atomic.Value
	plan := plannerPlanThenFinish("count")
	planner := func(first string, n int, req llm.CompletionRequest) turn {
		if isClosing(first) {
			return writesReport(first, n, req)
		}
		if wakeOf(first) == 1 && n == 0 {
			firstWake.Store(first)
		}
		return plan(first, n, req)
	}
	reviewed := func(total int, reviewer script) (Result, *fake, store.Session) {
		f := &fake{planner: planner, worker: diligentWorker, reviewer: reviewer}
		res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) {
			c.Workers, c.GoalDecider, c.Reviewer.MaxTurns, c.SuccessCriteria, c.Limits.MaxModelCalls = 1, DeciderReviewer, 9, []string{"a count"}, total
		}))
		return res, f, sess
	}
	res, f, _ := reviewed(40, checkingReviewer(1, 0, &runs))
	if res.Outcome != OutcomeGoalMet || f.roleCalls(RoleReviewer) == 0 || res.ModelCalls != f.roleCalls(RoleWorker)+f.roleCalls(RoleReviewer) {
		t.Fatalf("result %+v, worker %d reviewer %d", res, f.roleCalls(RoleWorker), f.roleCalls(RoleReviewer))
	}
	wantAll(t, "wake", firstWake.Load().(string), "of the workers and the reviewer (your own are not counted): 40 in all", "A review of your final answer takes at most 9 calls out of what is free: leave room for it.")
	res, f, _ = reviewed(10, readsForever)
	if res.Outcome != OutcomeLimitModelCalls || res.ModelCalls != 10 || res.ClosingCalls == 0 || f.roleCalls(RoleReviewer) != 6 {
		t.Fatalf("a review that ran out: %+v, reviewer %d", res, f.roleCalls(RoleReviewer))
	}
}

// A task with no share recorded (a session from before shares) runs with the
// worker's own max_turns, reserves nothing, and the session's old
// max_model_calls reads as its work calls.
func TestTaskFromBeforeShares(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var msg atomic.Value
	var seen firsts
	f := &fake{planner: quietPlanner(&seen, addTasksOf(2, "new")), worker: func(m string, n int, req llm.CompletionRequest) turn {
		if taskOf(m) == "T1" {
			msg.Store(m)
		}
		return readsForever(m, n, req)
	}}
	sess, err := CreateSession(ctx, e.db, "g", e.config(func(c *Config) {
		c.Workers, c.Worker.MaxTurns, c.Limits.MaxAttempts, c.Limits.MaxModelCalls = 1, 3, 1, 40
		c.Escalation.Kinds = []string{}
	}), store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "old"}, 0, store.Actor{Agent: RolePlanner}); err != nil {
		t.Fatal(err)
	}
	gctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(gctx, sess.ID)
	if err != nil || gctx.Err() != nil || f.roleCalls(RoleWorker) != 3+2 || strings.Contains(msg.Load().(string), "YOUR ALLOWANCE") {
		t.Fatalf("result %+v %v, worker calls %d", res, err, f.roleCalls(RoleWorker))
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.CallsUsed != 3 || task.CallsAllocated != 0 || strings.Contains(task.Result, "allocation") {
		t.Fatalf("task %+v", task)
	}
	w, err := LoadWorkBudget(ctx, e.db, sess.ID, 1, must(ParseConfig(mustSession(t, e.db, sess.ID).ConfigJSON)), []store.Task{task}, true)
	if err != nil || w.Total != 40 || w.Spent != 5 || w.Reserved != 0 || w.Free() != 35 || w.Planner != res.PlannerCalls {
		t.Fatalf("budget %+v %v", w, err)
	}
}

// The state of a session parked before the planner's calls were told apart
// counts them all: they are taken out again on resume.
func TestRestoreOldParkState(t *testing.T) {
	ctx := context.Background()
	e, b := boardFor(t, nil)
	if err := e.db.CreateRun(ctx, store.Run{ID: "p1", Task: "t", Model: "m", Policy: "none", TokenCounter: "est", ConfigJSON: "{}",
		RunLinks: store.RunLinks{SessionID: b.SessionID, AgentRole: RolePlanner}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AppendEvent(ctx, store.Event{SessionID: b.SessionID, RunID: "p1", Agent: RolePlanner, Type: "run_started", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if err := e.db.RecordCall(ctx, store.Call{RunID: "p1", Step: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	for in, want := range map[string][2]int{
		`{"model_calls":10}`:                   {6, 4},
		`{"model_calls":10,"planner_calls":3}`: {10, 3},
	} {
		var st parkState
		if err := json.Unmarshal([]byte(in), &st); err != nil {
			t.Fatal(err)
		}
		s := &session{db: e.db, sess: store.Session{ID: b.SessionID}, gate: newGate(1, 50, 50, nil)}
		s.goal.cur.N = 1
		s.restore(ctx, &st)
		if work, planner := s.gate.counts(); work != want[0] || planner != want[1] {
			t.Errorf("%s: %d work, %d planner; want %v", in, work, planner, want)
		}
	}
}

// A report written in the closing turn is numbered as the wake after the
// last one, so it is told from the last wake's own.
func TestClosingReportHasItsOwnWake(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: explorer(&seen, writesReport)}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Workers = 1; c.Limits.MaxPlannerWakes = 3 }))
	rs, err := e.db.Reports(ctx, sess.ID, 1)
	if err != nil || res.PlannerWakes != 3 || len(rs) != 1 || !rs[0].Closing || rs[0].Wake != 4 {
		t.Fatalf("%+v reports %+v %v", res, rs, err)
	}
	if ev := eventData(t, e, sess.ID, store.EventReportUpdated); len(ev) != 1 || ev[0]["wake"] != 4.0 || ev[0]["closing"] != true {
		t.Fatalf("event %v", ev)
	}
}
