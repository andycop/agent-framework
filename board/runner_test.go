package board

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

var countsRe = regexp.MustCompile(`\((\d+): (\d+) open, (\d+) being worked on, (\d+) done, (\d+) failed, (\d+) dropped\)`)

// boardCounts reads the task counts from a board view in a planner message;
// all zero when the board has no tasks.
func boardCounts(first string) (total, open, claimed, done, failed int) {
	m := countsRe.FindStringSubmatch(first)
	if m == nil {
		return
	}
	v := make([]int, 6)
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v[0], v[1], v[2], v[3], v[4]
}

// plannerPlanThenFinish posts titles on the first wake and finishes when
// nothing is active; otherwise it waits.
func plannerPlanThenFinish(titles ...string) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case total == 0:
			return addTasks(titles...)
		case open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"7 ERROR lines in api.log"}`})
		}
		return text("waiting")
	}
}

func TestSessionEndToEnd(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("count errors", "list ids", "first error time"), worker: diligentWorker}
	// queue_empty, as the counts below assume: with the default rounds
	// rule the number of wakes depends on when the completions land.
	res, sess := e.run(t, ctx, f, "How many ERROR lines are in api.log?", e.config(func(c *Config) { c.WakeRule = WakeQueueEmpty }))
	if res.Outcome != OutcomeGoalMet || res.Answer != "7 ERROR lines in api.log" {
		t.Fatalf("result %+v", res)
	}
	if res.PlannerWakes != 2 || res.WorkerRuns != 3 {
		t.Fatalf("wakes %d, worker runs %d (queue_empty: want 2 and 3)", res.PlannerWakes, res.WorkerRuns)
	}
	got, _ := e.db.GetSession(ctx, sess.ID)
	if got.Outcome != OutcomeGoalMet || got.EndedAt.IsZero() {
		t.Fatalf("stored session %+v", got)
	}
	tasks, _ := e.db.SessionTasks(ctx, sess.ID)
	if len(tasks) != 3 {
		t.Fatalf("tasks %+v", tasks)
	}
	for _, task := range tasks {
		if task.Status != store.TaskDone || task.Result != "result of "+task.ID || !strings.HasPrefix(task.ClaimedBy, "worker-") || task.CreatedBy != RolePlanner {
			t.Fatalf("task %+v", task)
		}
	}
	findings, _ := e.db.SessionFindings(ctx, sess.ID)
	if len(findings) != 3 {
		t.Fatalf("findings %+v", findings)
	}
	for _, fd := range findings {
		if fd.TaskID == "" || !strings.HasPrefix(fd.Author, "worker-") || fd.RefsJSON != `["`+fd.TaskID+`"]` {
			t.Fatalf("finding %+v", fd)
		}
	}
	runs, _ := e.db.SessionRuns(ctx, sess.ID, 8000)
	roles := map[string]int{}
	for _, r := range runs {
		roles[r.AgentRole]++
		if r.SessionID != sess.ID || r.AgentName == "" || r.TerminalReason != "completed" {
			t.Fatalf("run %+v", r)
		}
		if r.AgentRole == RoleWorker && !strings.Contains(r.Task, "YOUR TASK (T") {
			t.Fatalf("worker task message: %q", r.Task)
		}
		if r.Model != "fake-"+r.AgentRole || r.Endpoint != "fake:1" {
			t.Fatalf("run model/endpoint: %+v", r)
		}
	}
	if roles[RolePlanner] != 2 || roles[RoleWorker] != 3 {
		t.Fatalf("runs by role %v", roles)
	}
	// The second wake's board shows the workers' results and findings.
	if !strings.Contains(runs[len(runs)-1].Task, "result of T1") || !strings.Contains(runs[len(runs)-1].Task, "finding for T2") {
		t.Fatalf("last planner wake did not see the board:\n%s", runs[len(runs)-1].Task)
	}
	evs := e.eventTypes(t, sess.ID)
	for typ, want := range map[string]int{store.EventSessionCreated: 1, store.EventSessionStarted: 1, store.EventSessionEnded: 1,
		store.EventTaskAdded: 3, store.EventTaskClaimed: 3, store.EventTaskCompleted: 3, store.EventFindingPosted: 3,
		EventRunStarted: 5, EventRunEnded: 5, EventPlannerWoken: 2, EventGoalFinished: 1} {
		if got := count(evs, typ); got != want {
			t.Errorf("%d %s events, want %d", got, typ, want)
		}
	}
	if evs[len(evs)-1] != store.EventSessionEnded {
		t.Fatalf("last event %s", evs[len(evs)-1])
	}
	// Each agent run's events carry its run id.
	all, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	for _, ev := range all {
		if (ev.Type == EventRunStarted || ev.Type == store.EventTaskCompleted || ev.Type == store.EventFindingPosted) && ev.RunID == "" {
			t.Fatalf("event without run id: %+v", ev)
		}
	}
	// A finished session cannot be run again.
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(ctx, sess.ID); err == nil {
		t.Fatal("ran an ended session")
	}
}

func TestSessionCannotBeRunTwice(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sess, err := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.StartSession(ctx, sess.ID, nil, store.Actor{Agent: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(&fake{})}).Run(ctx, sess.ID); err == nil || !strings.Contains(err.Error(), "already been started") {
		t.Fatalf("second runner: %v", err)
	}
}

func TestWakeRules(t *testing.T) {
	for _, tt := range []struct {
		rule  string
		every int
		wakes int
	}{
		{WakeQueueEmpty, 0, 2},
		// One wake to plan, one per completion; the last completion empties
		// the queue and that wake finishes.
		{WakeEveryCompletion, 0, 5},
		// After every 2 completions, plus when the queue empties: plan,
		// after 2, after 4 (queue empty, finish).
		{WakeEveryN, 2, 3},
	} {
		t.Run(tt.rule, func(t *testing.T) {
			e := newEnv(t)
			f := &fake{planner: plannerPlanThenFinish("a", "b", "c", "d"), worker: diligentWorker}
			res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
				c.WakeRule, c.WakeEvery, c.Workers = tt.rule, tt.every, 1
			}))
			if res.Outcome != OutcomeGoalMet || res.PlannerWakes != tt.wakes {
				t.Fatalf("outcome %s, wakes %d, want %d", res.Outcome, res.PlannerWakes, tt.wakes)
			}
			if got := count(e.eventTypes(t, sess.ID), EventPlannerWoken); got != tt.wakes {
				t.Fatalf("%d planner_woken events", got)
			}
		})
	}
}

func TestDecompositionHintChangesPlannerPrompt(t *testing.T) {
	coarse, medium, fine := PlannerSystem(DecomposeCoarse, false), PlannerSystem(DecomposeMedium, false), PlannerSystem(DecomposeFine, false)
	if coarse == medium || medium == fine || coarse == fine {
		t.Fatal("decomposition hint does not change the planner prompt")
	}
	for prompt, word := range map[string]string{coarse: "prefers it COARSE", fine: "prefers it FINE"} {
		if !strings.Contains(prompt, word) {
			t.Fatalf("prompt lacks %s", word)
		}
	}
	if !strings.Contains(PlannerSystem(DecomposeMedium, true), "reviewer") {
		t.Fatal("reviewer mode not in the planner prompt")
	}
	// It is a preference under both wake rules, and the default says
	// nothing: no number or size of tasks is prescribed.
	for d, word := range map[string]string{DecomposeCoarse: "prefers it COARSE", DecomposeMedium: "", DecomposeFine: "prefers it FINE"} {
		for _, p := range []string{PlannerRoundsSystem(d, false, 4, false), PlannerSystem(d, false)} {
			if !strings.Contains(p, word) || (word == "" && strings.Contains(p, "prefers")) || strings.Contains(p, "roughly") || strings.Contains(p, "orientation") {
				t.Fatalf("prompt for %s:\n%s", d, p)
			}
		}
	}
	// And the hint reaches the model.
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("a"), worker: diligentWorker}
	e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Decomposition = DecomposeFine; c.WakeRule = WakeQueueEmpty }))
	found := false
	for _, s := range f.systems {
		if roleOf([]string{s}) == RolePlanner {
			found = true
			if !strings.Contains(s, "prefers it FINE") {
				t.Fatalf("planner system prompt sent without the fine hint:\n%s", s)
			}
		}
	}
	if !found {
		t.Fatal("no planner request")
	}
}

func TestNoProgress(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: func(string, int, llm.CompletionRequest) turn { return text("nothing to do") }}
	res, sess := e.run(t, context.Background(), f, "g", e.config(nil))
	if res.Outcome != OutcomeNoProgress || res.PlannerWakes != 1 {
		t.Fatalf("result %+v", res)
	}
	got, _ := e.db.GetSession(context.Background(), sess.ID)
	if got.Outcome != OutcomeNoProgress {
		t.Fatalf("stored outcome %q", got.Outcome)
	}
}

// TestFailingWorkerReleasesThenFails: a worker whose model fails releases
// its task; after max_attempts claims the task is marked failed and the
// planner sees it.
func TestFailingWorkerReleasesThenFails(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var sawFailed bool
	var mu sync.Mutex
	f := &fake{
		planner: func(first string, n int, req llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			total, _, _, _, failed := boardCounts(first)
			if total == 0 {
				return addTasks("doomed")
			}
			mu.Lock()
			sawFailed = failed == 1 && strings.Contains(first, "marked failed")
			mu.Unlock()
			return tools_(tc{"finish_goal", `{"summary":"could not be answered: the task failed"}`})
		},
		worker: func(string, int, llm.CompletionRequest) turn { return nil },
	}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) {
		c.Limits.MaxAttempts = 2
		c.Workers = 1
		c.Escalation.Kinds = []string{} // failed tasks marked failed at once, as before briefs (escalation: brief_test.go)
	}))
	if res.Outcome != OutcomeGoalMet || !sawFailed {
		t.Fatalf("result %+v, planner saw failure: %v", res, sawFailed)
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.Status != store.TaskFailed || !strings.Contains(task.Result, "attempt 2 of 2") {
		t.Fatalf("task %+v", task)
	}
	evs := e.eventTypes(t, sess.ID)
	if count(evs, store.EventTaskClaimed) != 2 || count(evs, store.EventTaskReleased) != 1 || count(evs, store.EventTaskCompleted) != 1 {
		t.Fatalf("events %v", evs)
	}
	all, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	for _, ev := range all {
		if ev.Type == store.EventTaskReleased && (ev.Agent != RunnerAgent || ev.RunID == "") {
			t.Fatalf("release not attributed to the runner and the run: %+v", ev)
		}
	}
}

func TestWorkerFinalTextIsRecordedAsResult(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("a"), worker: func(string, int, llm.CompletionRequest) turn { return text("there are 7") }}
	res, sess := e.run(t, ctx, f, "g", e.config(nil))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.Status != store.TaskDone || task.Result != "there are 7" || !task.AutoCompleted {
		t.Fatalf("task %+v", task)
	}
	all, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	auto := 0
	for _, ev := range all {
		if ev.Type == store.EventTaskCompleted {
			t.Fatalf("auto-completion recorded as an ordinary completion: %+v", ev)
		}
		if ev.Type == store.EventTaskAutoCompleted {
			auto++
			if ev.Agent != RunnerAgent {
				t.Fatalf("auto-completion not attributed to the runner: %+v", ev)
			}
		}
	}
	if auto != 1 {
		t.Fatalf("%d task_auto_completed events", auto)
	}
	view := RenderBoard(store.BoardState{Session: sess, Tasks: []store.Task{task}}, VisAll, Viewer{Role: RolePlanner})
	if !strings.Contains(view, "it did not call complete_task") {
		t.Fatalf("view does not mark the result:\n%s", view)
	}
}

func TestModelCallLimit(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{
		planner: func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 || wakeOf(first) > 1 {
				return text("ok")
			}
			return addTasksOf(3, "a", "b")
		},
		// Reads forever.
		worker: func(string, int, llm.CompletionRequest) turn {
			return tools_(tc{"read_file", `{"path":"api.log","limit":1}`})
		},
	}
	// No closing turn: a limit ends the session at once (closing_test.go
	// covers the turn).
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Limits.MaxModelCalls = 6; c.Limits.SetClosing(0) }))
	if res.Outcome != OutcomeLimitModelCalls || res.ModelCalls != 6 {
		t.Fatalf("result %+v", res)
	}
	if work := f.roleCalls(RoleWorker); work != 6 || f.roleCalls(RolePlanner) != res.PlannerCalls {
		t.Fatalf("provider saw %d work calls, want 6, and %d planner calls, counted %d", work, f.roleCalls(RolePlanner), res.PlannerCalls)
	}
	tasks, _ := e.db.SessionTasks(ctx, sess.ID)
	for _, task := range tasks {
		if task.Status == store.TaskClaimed {
			t.Fatalf("task left claimed: %+v", task)
		}
	}
	evs := e.eventTypes(t, sess.ID)
	if res.Detail != "max_model_calls 6 reached: 6 work calls made, and the 0 left are too few for another task" || res.ClosingCalls != 0 || count(evs, EventClosingStarted) != 0 {
		t.Fatalf("a closing turn ran with closing_calls 0: %+v %v", res, evs)
	}
	if count(evs, EventLimitHit) != 1 {
		t.Fatalf("events %v", evs)
	}
}

func TestPlannerWakeLimit(t *testing.T) {
	e := newEnv(t)
	f := &fake{
		// Adds one more task every wake and never finishes.
		planner: func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			return addTasks(fmt.Sprintf("task for wake %d", wakeOf(first)))
		},
		worker: diligentWorker,
	}
	res, _ := e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Limits.MaxPlannerWakes = 3 }))
	if res.Outcome != OutcomeLimitPlannerWakes || res.PlannerWakes != 3 || res.WorkerRuns != 3 {
		t.Fatalf("result %+v", res)
	}
}

func TestTaskLimitIsReportedToThePlanner(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{
		planner: func(first string, n int, req llm.CompletionRequest) turn {
			if n == 0 {
				if total, _, _, _, _ := boardCounts(first); total > 0 {
					return tools_(tc{"finish_goal", `{"summary":"s"}`})
				}
				return addTasks("a", "b", "c")
			}
			return text("ok")
		},
		worker: diligentWorker,
	}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Limits.MaxTasks = 2 }))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	runs, _ := e.db.SessionRuns(ctx, sess.ID, 50)
	rows, _ := e.db.Rows(ctx, runs[0].ID)
	told := false
	for _, r := range rows {
		if r.Kind == "tool_result" && strings.Contains(r.Text(), "task limit is reached") {
			told = true
		}
	}
	if !told {
		t.Fatal("the planner was not told about the task limit")
	}
	if c, _ := e.db.CountTasks(ctx, sess.ID); c.Total() != 2 {
		t.Fatalf("tasks %+v", c)
	}
}

func TestWallTimeLimit(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("a"), worker: func(string, int, llm.CompletionRequest) turn { return blockTurn }}
	start := time.Now()
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Limits.MaxWallTime = Duration(300 * time.Millisecond) }))
	if res.Outcome != OutcomeLimitWallTime {
		t.Fatalf("result %+v", res)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("wall-time limit did not stop the session promptly")
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.Status != store.TaskOpen {
		t.Fatalf("task not released: %+v", task)
	}
}

func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	e := newEnv(t)
	started := make(chan struct{})
	var once sync.Once
	f := &fake{planner: plannerPlanThenFinish("a"), worker: func(string, int, llm.CompletionRequest) turn {
		once.Do(func() { close(started) })
		return blockTurn
	}}
	go func() { <-started; cancel() }()
	res, _ := e.run(t, ctx, f, "g", e.config(nil))
	if res.Outcome != OutcomeCancelled {
		t.Fatalf("result %+v", res)
	}
}

func TestReviewerRejectsThenApproves(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var reviews int
	var rejectionSeen bool
	var mu sync.Mutex
	f := &fake{
		planner: func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			total, open, claimed, _, _ := boardCounts(first)
			switch {
			case total == 0:
				return addTasks("a")
			case strings.Contains(first, "REJECTED") && total == 1:
				mu.Lock()
				rejectionSeen = strings.Contains(first, "missing the ids")
				mu.Unlock()
				return addTasks("list the ids")
			case open+claimed == 0:
				return tools_(tc{"finish_goal", fmt.Sprintf(`{"summary":"answer from %d tasks"}`, total)})
			}
			return text("waiting")
		},
		worker: diligentWorker,
		reviewer: func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			mu.Lock()
			reviews++
			r := reviews
			mu.Unlock()
			if r == 1 {
				return tools_(tc{"reject_goal", `{"reason":"missing the ids"}`})
			}
			if !strings.Contains(first, "answer from 2 tasks") {
				return tools_(tc{"reject_goal", `{"reason":"wrong proposal shown"}`})
			}
			return tools_(tc{"approve_goal", `{"reason":"supported by F1 and F2"}`})
		},
	}
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.GoalDecider = DeciderReviewer }))
	if res.Outcome != OutcomeGoalMet || res.Answer != "answer from 2 tasks" || !rejectionSeen || reviews != 2 {
		t.Fatalf("result %+v, rejection seen %v, reviews %d", res, rejectionSeen, reviews)
	}
	evs := e.eventTypes(t, sess.ID)
	if count(evs, EventGoalProposed) != 2 || count(evs, EventGoalRejected) != 1 || count(evs, EventGoalApproved) != 1 || count(evs, EventGoalFinished) != 0 {
		t.Fatalf("events %v", evs)
	}
	runs, _ := e.db.SessionRuns(ctx, sess.ID, 50)
	n := 0
	for _, r := range runs {
		if r.AgentRole == RoleReviewer {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d reviewer runs", n)
	}
}

func TestReviewerWithoutVerdictCountsAsRejection(t *testing.T) {
	e := newEnv(t)
	f := &fake{
		planner:  plannerPlanThenFinish("a"),
		worker:   diligentWorker,
		reviewer: func(string, int, llm.CompletionRequest) turn { return text("looks fine I guess") },
	}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.GoalDecider = DeciderReviewer
		c.Limits.MaxPlannerWakes = 3
	}))
	// The planner keeps proposing and the reviewer never decides.
	if res.Outcome != OutcomeLimitPlannerWakes {
		t.Fatalf("result %+v", res)
	}
	all, _ := e.db.SessionEvents(context.Background(), sess.ID, 0, 0)
	auto := 0
	for _, ev := range all {
		if ev.Type == EventGoalRejected && strings.Contains(ev.DataJSON, `"auto":true`) {
			auto++
		}
	}
	if auto == 0 {
		t.Fatal("no automatic rejection recorded")
	}
}

// TestConcurrencyCap: with three workers and a slow model, at most
// max_concurrent_calls requests are in flight, and every task is worked
// exactly once.
func TestConcurrencyCap(t *testing.T) {
	for _, conc := range []int{1, 3} {
		t.Run(fmt.Sprint(conc), func(t *testing.T) {
			ctx := context.Background()
			e := newEnv(t)
			f := &fake{planner: plannerPlanThenFinish("a", "b", "c", "d", "e", "f"), worker: diligentWorker, delay: 20 * time.Millisecond}
			res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.Workers = 3; c.MaxConcurrentCalls = conc; c.Limits.MaxTasksPerWake = 6 }))
			if res.Outcome != OutcomeGoalMet {
				t.Fatalf("result %+v", res)
			}
			_, peak := f.stats()
			if peak > conc {
				t.Fatalf("peak %d requests in flight, cap %d", peak, conc)
			}
			if conc == 3 && peak < 2 {
				t.Fatalf("workers never overlapped (peak %d)", peak)
			}
			if conc == 1 {
				// Waiting for the slot is not call latency: with three
				// workers queued behind 20ms calls, a counted wait would
				// show as 40ms or more.
				all, _ := e.db.SessionRuns(ctx, sess.ID, 50)
				for _, r := range all {
					calls, _ := e.db.Calls(ctx, r.ID)
					for _, c := range calls {
						if c.Latency >= 38*time.Millisecond {
							t.Fatalf("run %s call %d latency %s includes the queue wait", r.ID, c.Step, c.Latency)
						}
					}
				}
			}
			runs, _ := e.db.SessionRuns(ctx, sess.ID, 2000)
			perTask := map[string]int{}
			workers := map[string]bool{}
			for _, r := range runs {
				if r.AgentRole == RoleWorker {
					perTask[taskOf(r.Task)]++
					workers[r.AgentName] = true
				}
			}
			if len(perTask) != 6 {
				t.Fatalf("worker runs per task %v", perTask)
			}
			for id, n := range perTask {
				if n != 1 {
					t.Fatalf("task %s worked %d times", id, n)
				}
			}
		})
	}
}

func TestDropStopsTheWorker(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{
		planner: func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			total, _, claimed, _, _ := boardCounts(first)
			switch {
			case total == 0:
				return addTasks("slow", "quick")
			case claimed == 1:
				return tools_(tc{"drop_task", `{"task_id":"t1","reason":"not needed"}`})
			}
			return tools_(tc{"finish_goal", `{"summary":"s"}`})
		},
		worker: func(first string, n int, req llm.CompletionRequest) turn {
			if taskOf(first) == "T1" {
				return blockTurn
			}
			return diligentWorker(first, n, req)
		},
	}
	// Two call slots: the blocked worker holds one for as long as it hangs,
	// and with a single slot the planner could never be called to drop it.
	res, sess := e.run(t, ctx, f, "g", e.config(func(c *Config) { c.WakeRule = WakeEveryCompletion; c.MaxConcurrentCalls = 2 }))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	t1, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if t1.Status != store.TaskDropped || t1.Result != "not needed" {
		t.Fatalf("T1 %+v", t1)
	}
	runs, _ := e.db.SessionRuns(ctx, sess.ID, 2000)
	for _, r := range runs {
		if r.AgentRole == RoleWorker && taskOf(r.Task) == "T1" && r.EndedAt.IsZero() {
			t.Fatalf("worker on the dropped task never ended: %+v", r)
		}
	}
}

func TestConfigRecordedAndValidated(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg := e.config(func(c *Config) {
		c.Decomposition, c.Workers, c.WorkersMayAddTasks = DecomposeCoarse, 4, true
		c.PlannerVisibility, c.WorkerVisibility, c.WakeRule, c.WakeEvery = VisTitles, VisAll, WakeEveryN, 5
		c.Planner.Model, c.Worker.Policy, c.Limits.MaxTasks = "big", "mask", 9
	})
	sess, err := CreateSession(ctx, e.db, "  the goal ", cfg, store.Session{GroupID: "g1", AxesJSON: `{"workers":4}`}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := e.db.GetSession(ctx, sess.ID)
	if got.Goal != "the goal" || got.GroupID != "g1" || got.AxesJSON != `{"workers":4}` {
		t.Fatalf("session %+v", got)
	}
	parsed, err := ParseConfig(got.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"decomposition":"coarse"`, `"workers":4`, `"workers_may_add_tasks":true`, `"planner_visibility":"titles"`,
		`"wake_rule":"every_n"`, `"wake_every":5`, `"goal_decider":"planner"`, `"max_tasks":9`, `"max_wall_time":"1h0m0s"`,
		`"max_concurrent_calls":1`, `"model":"big"`, `"policy":"mask"`} {
		if !strings.Contains(got.ConfigJSON, key) {
			t.Errorf("config_json lacks %s: %s", key, got.ConfigJSON)
		}
	}
	if parsed.Workers != 4 || parsed.Planner.Model != "big" || len(parsed.Worker.Tools) == 0 || len(parsed.Planner.Tools) != 3 {
		t.Fatalf("parsed %+v", parsed)
	}
	if d := Diff(Defaults(), parsed); d["workers"] != float64(4) || d["planner.model"] != "big" || d["wake_rule"] != "every_n" {
		t.Fatalf("diff %v", d)
	}
	for name, mod := range map[string]func(*Config){
		"decomposition": func(c *Config) { c.Decomposition = "tiny" },
		"workers":       func(c *Config) { c.Workers = 100 },
		"visibility":    func(c *Config) { c.WorkerVisibility = "some" },
		"wake":          func(c *Config) { c.WakeRule = "sometimes" },
		"decider":       func(c *Config) { c.GoalDecider = "andy" },
		"policy":        func(c *Config) { c.Worker.Policy = "magic" },
		"tool":          func(c *Config) { c.Worker.Tools = []string{"rm"} },
		"root":          func(c *Config) { c.Root = "" },
	} {
		if _, err := CreateSession(ctx, e.db, "g", e.config(mod), store.Session{}, store.Actor{}); err == nil {
			t.Errorf("%s: invalid config accepted", name)
		}
	}
	if _, err := ParseConfig(`{"workers":2,"surprise":1}`); err == nil {
		t.Fatal("unknown config key accepted")
	}
}
