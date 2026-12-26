package board

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// runAsync starts a runner on sess and returns a channel with its result.
func (e *env) runAsync(t *testing.T, f *fake, sess store.Session) <-chan Result {
	t.Helper()
	ch := make(chan Result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f), StopPoll: 20 * time.Millisecond}).Run(ctx, sess.ID)
		if err != nil {
			t.Error(err)
		}
		ch <- res
	}()
	return ch
}

// blockedWorker returns a fake whose planner adds two tasks and whose
// workers block, and a channel closed when the first worker is running.
func blockedWorker() (*fake, chan struct{}) {
	started := make(chan struct{})
	var once sync.Once
	return &fake{planner: plannerPlanThenFinish("a", "b"), worker: func(string, int, llm.CompletionRequest) turn {
		once.Do(func() { close(started) })
		return blockTurn
	}}, started
}

func waitResult(t *testing.T, ch <-chan Result) Result {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(20 * time.Second):
		t.Fatal("the runner did not stop")
	}
	return Result{}
}

func TestStopRequestEndsARunningSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f, started := blockedWorker()
	sess, err := CreateSession(ctx, e.db, "g", e.config(func(c *Config) { c.MaxConcurrentCalls = 2 }), store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ch := e.runAsync(t, f, sess)
	<-started
	res, err := StopSession(ctx, e.db, sess.ID, StopOptions{Reason: "the person asked", Actor: store.Actor{Agent: "af board stop"}, Wait: 10 * time.Second, Poll: 10 * time.Millisecond})
	if err != nil || !res.Requested || !res.Ended || res.Forced || res.Outcome != OutcomeCancelled {
		t.Fatalf("stop: %+v %v", res, err)
	}
	r := waitResult(t, ch)
	if r.Outcome != OutcomeCancelled || !strings.Contains(r.Detail, "stopped on request by af board stop: the person asked") {
		t.Fatalf("runner result %+v", r)
	}
	tasks, _ := e.db.SessionTasks(ctx, sess.ID)
	for _, task := range tasks {
		if task.Status == store.TaskClaimed {
			t.Fatalf("task left claimed: %+v", task)
		}
	}
	got, _ := e.db.GetSession(ctx, sess.ID)
	evs := e.eventTypes(t, sess.ID)
	if got.Outcome != OutcomeCancelled || count(evs, store.EventStopRequested) != 1 || count(evs, store.EventTaskReleased) == 0 || count(evs, store.EventSessionEnded) != 1 {
		t.Fatalf("session %+v events %v", got, evs)
	}
	// Stopping again reports that it had already ended.
	if res, err := StopSession(ctx, e.db, sess.ID, StopOptions{}); err != nil || !res.Already || res.Outcome != OutcomeCancelled {
		t.Fatalf("second stop: %+v %v", res, err)
	}
}

func TestStopBeforeARunnerStarts(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sess, _ := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{Agent: "chat"})
	res, err := StopSession(ctx, e.db, sess.ID, StopOptions{Wait: -1})
	if err != nil || res.Requested || !res.Ended || res.Outcome != OutcomeCancelled {
		t.Fatalf("stop: %+v %v", res, err)
	}
	// A runner launched late refuses the ended session instead of running it.
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(&fake{})}).Run(ctx, sess.ID); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("runner on a stopped session: %v", err)
	}
}

func TestStopForceEndsAnOrphan(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sess, _ := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{Agent: "chat"})
	// A runner that started, claimed a task, then died.
	e.db.StartSession(ctx, sess.ID, map[string]any{"pid": 999999}, store.Actor{Agent: RunnerAgent})
	e.db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "a"}, 0, store.Actor{Agent: "planner"})
	e.db.ClaimTask(ctx, sess.ID, "T1", "worker-1", store.Actor{Agent: "worker-1"})

	res, err := StopSession(ctx, e.db, sess.ID, StopOptions{Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	if err != nil || !res.Requested || res.Ended {
		t.Fatalf("stop without force: %+v %v", res, err)
	}
	res, err = StopSession(ctx, e.db, sess.ID, StopOptions{Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond, Force: true})
	if err != nil || !res.Forced || !res.Ended || res.Released != 1 || res.Outcome != OutcomeCancelled {
		t.Fatalf("forced stop: %+v %v", res, err)
	}
	if task, _ := e.db.GetTask(ctx, sess.ID, "T1"); task.Status != store.TaskOpen {
		t.Fatalf("task %+v", task)
	}
}

func TestRunnerExitsWhenTheSessionIsEndedElsewhere(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f, started := blockedWorker()
	sess, _ := CreateSession(ctx, e.db, "g", e.config(func(c *Config) { c.MaxConcurrentCalls = 2 }), store.Session{}, store.Actor{Agent: "test"})
	ch := e.runAsync(t, f, sess)
	<-started
	if _, err := e.db.EndSession(ctx, sess.ID, OutcomeCancelled, "ended by someone else", store.Actor{Agent: "other"}); err != nil {
		t.Fatal(err)
	}
	r := waitResult(t, ch)
	if r.Outcome != OutcomeCancelled || !strings.Contains(r.Detail, "ended elsewhere") {
		t.Fatalf("runner result %+v", r)
	}
	evs, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	ended := 0
	for _, ev := range evs {
		if ev.Type == store.EventSessionEnded {
			ended++
			if !strings.Contains(ev.DataJSON, "ended by someone else") {
				t.Fatalf("outcome overwritten: %s", ev.DataJSON)
			}
		}
	}
	if ended != 1 {
		t.Fatalf("%d session_ended events", ended)
	}
}
