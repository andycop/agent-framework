package board

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// whenTask waits for a task to reach a status, or fails after 10s.
func whenTask(t *testing.T, db *store.DB, id, taskID, status string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if tk, err := db.GetTask(context.Background(), id, taskID); err == nil && tk.Status == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("task %s never became %s", taskID, status)
}

var person = store.Actor{Agent: "person"}

// A replan direction wakes the planner while a worker is busy, and the
// planner sees the direction in its message; it is recorded as delivered.
func TestReplanDirectionWakesThePlanner(t *testing.T) {
	e := newEnv(t)
	var sawDirection atomic.Value
	f := &fake{worker: diligentWorker, delay: 150 * time.Millisecond}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		if strings.Contains(first, "DIRECTIONS FROM THE PERSON (new") {
			sawDirection.Store(first)
			return text("noted")
		}
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case total == 0:
			return addTasks("count errors")
		case open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"7"}`})
		}
		return text("waiting")
	}
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) { c.Workers = 1; c.WakeRule = WakeQueueEmpty }), func(id string) {
		whenTask(t, e.db, id, "T1", store.TaskClaimed)
		if _, err := e.db.PostDirection(context.Background(), store.Direction{SessionID: id, Text: "Only count api.log.",
			By: "Andy", Action: store.DirectionReplan}, person); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 3 {
		t.Fatalf("result %+v", res)
	}
	got, _ := sawDirection.Load().(string)
	if !strings.Contains(got, "P1 from Andy") || !strings.Contains(got, "Only count api.log.") || !strings.Contains(got, "asks you to replan") ||
		!strings.Contains(got, "the person asked for a replan (direction P1") {
		t.Fatalf("planner saw:\n%s", got)
	}
	dirs, _ := e.db.SessionDirections(context.Background(), sess.ID)
	if len(dirs) != 1 || dirs[0].Status != store.DirectionDelivered || dirs[0].DeliveredTo != RolePlanner {
		t.Fatalf("directions %+v", dirs)
	}
}

// A direction for a task reaches the worker that next takes the task, not
// the planner, and is put in front of it once.
func TestTaskDirectionReachesTheResumingWorker(t *testing.T) {
	e := newEnv(t)
	var resumed atomic.Value
	var plannerSaw atomic.Bool
	f := &fake{worker: askingWorker(&resumed)}
	base := plannerPlanThenFinish("count")
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		if strings.Contains(first, "(new since you last ran") {
			plannerSaw.Store(true)
		}
		return base(first, n, req)
	}
	res, sess := e.runFast(t, f, "g", e.config(escalate(EscWorkerDecision)), func(id string) {
		d := whenAsked(t, e.db, id, 1)
		ctx := context.Background()
		if _, err := e.db.PostDirection(ctx, store.Direction{SessionID: id, TaskID: d.TaskID, Text: "Count WARN lines too.", By: "Andy"}, person); err != nil {
			t.Error(err)
		}
		e.db.AnswerDecision(ctx, id, d.ID, "db.log", "", "Andy", person)
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	first, _ := resumed.Load().(string)
	if !strings.Contains(first, "DIRECTIONS FROM THE PERSON (new") || !strings.Contains(first, "Count WARN lines too.") || plannerSaw.Load() {
		t.Fatalf("resumed worker saw:\n%s\n(planner saw it: %v)", first, plannerSaw.Load())
	}
	dirs, _ := e.db.SessionDirections(context.Background(), sess.ID)
	if len(dirs) != 1 || dirs[0].DeliveredTo != "worker-1" {
		t.Fatalf("directions %+v", dirs)
	}
}

// A cancel direction drops the task and stops the worker running it; the
// session goes on.
func TestCancelDirectionStopsTheWorker(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("count"), worker: func(string, int, llm.CompletionRequest) turn { return blockTurn }}
	start := time.Now()
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) { c.Workers = 1 }), func(id string) {
		whenTask(t, e.db, id, "T1", store.TaskClaimed)
		if _, err := e.db.PostDirection(context.Background(), store.Direction{SessionID: id, TaskID: "T1", Text: "Not needed after all.",
			By: "Andy", Action: store.DirectionCancel}, person); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || time.Since(start) > 10*time.Second {
		t.Fatalf("result %+v after %s", res, time.Since(start))
	}
	tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	if tk.Status != store.TaskDropped || !strings.Contains(tk.Result, "dropped by Andy (direction P1)") {
		t.Fatalf("task %+v", tk)
	}
}

// The now view says who is doing what from the event log.
func TestNowView(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ev := func(sec int, run, agent, typ, data string) store.Event {
		return store.Event{At: t0.Add(time.Duration(sec) * time.Second), RunID: run, Agent: agent, Type: typ, DataJSON: data}
	}
	evs := []store.Event{
		ev(0, "", RunnerAgent, store.EventSessionStarted, `{}`),
		ev(1, "p1", "planner", EventRunStarted, `{"role":"planner","wake":1}`),
		ev(2, "p1", "planner", store.EventTaskAdded, `{"task_id":"T1"}`),
		ev(2, "p1", "planner", store.EventTaskAdded, `{"task_id":"T2"}`),
		ev(3, "p1", "planner", EventRunEnded, `{"role":"planner","reason":"completed","calls":2}`),
		ev(4, "w1", "worker-1", EventRunStarted, `{"role":"worker","task_id":"T1"}`),
		ev(5, "w2", "worker-2", EventRunStarted, `{"role":"worker","task_id":"T2"}`),
		ev(6, "w2", "worker-2", store.EventDecisionNeeded, `{"decision_id":"D1","task_id":"T2"}`),
		ev(6, "w2", "worker-2", store.EventTaskWaiting, `{"decision_id":"D1","task_id":"T2"}`),
		ev(7, "w2", "worker-2", EventRunEnded, `{"role":"worker","task_id":"T2","reason":"completed","calls":3}`),
		ev(8, "w1", "worker-1", store.EventFindingPosted, `{"finding_id":"F1","task_id":"T1"}`),
	}
	tasks := []store.Task{{ID: "T1", Title: "count", Status: store.TaskClaimed}, {ID: "T2", Title: "cite", Status: store.TaskWaiting}}
	now := Now(evs, tasks, map[string]int{"w1": 4}, false)
	if len(now) != 3 {
		t.Fatalf("now %+v", now)
	}
	p, w1, w2 := now[0], now[1], now[2]
	if p.Agent != "planner" || p.State != NowIdle || p.Calls != 2 || p.LastAction != "run ended: completed" || !p.Since.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("planner %+v", p)
	}
	if w1.State != NowWorking || w1.Doing != "working on T1" || w1.Title != "count" || w1.Calls != 4 || w1.LastAction != "posted finding F1" ||
		w1.Run != "w1" || !w1.Since.Equal(t0.Add(4*time.Second)) {
		t.Fatalf("worker-1 %+v", w1)
	}
	if w2.State != NowWaiting || !strings.Contains(w2.Doing, "T2 (D1)") || w2.Calls != 3 {
		t.Fatalf("worker-2 %+v", w2)
	}
	if ended := Now(evs, tasks, nil, true); ended[1].State != NowFinished {
		t.Fatalf("ended %+v", ended[1])
	}
}
