package board

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// dropAt returns a hook that drops the task as the planner would, at the
// point the hook runs, and counts how often it ran.
func (e *env) dropAt(t *testing.T, sessionID *string, n *atomic.Int32) func(string) {
	return func(taskID string) {
		n.Add(1)
		if _, err := e.db.DropTask(context.Background(), *sessionID, taskID, "the planner changed its mind", store.Actor{Agent: RolePlanner}); err != nil {
			t.Errorf("drop in hook: %v", err)
		}
	}
}

// runWithHook runs a one-task session with a hook set for its duration.
func (e *env) runWithHook(t *testing.T, f *fake, hook *func(string)) (Result, store.Session, int32) {
	t.Helper()
	ctx := context.Background()
	sess, err := CreateSession(ctx, e.db, "g", e.config(func(c *Config) { c.Workers = 1 }), store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	id := sess.ID
	*hook = e.dropAt(t, &id, &n)
	defer func() { *hook = nil }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return res, sess, n.Load()
}

// A drop that lands between the worker's reload and its settlement is
// accepted: the session goes on and the task stays dropped.
func TestDropBetweenReloadAndSettle(t *testing.T) {
	for name, worker := range map[string]script{
		// The run ends with a final reply: the runner would auto-complete.
		"complete": func(string, int, llm.CompletionRequest) turn { return text("there are 7") },
		// The run fails: the runner would release the task.
		"release": func(string, int, llm.CompletionRequest) turn { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			f := &fake{planner: plannerPlanThenFinish("a"), worker: worker}
			res, sess, hooked := e.runWithHook(t, f, &testHookBeforeSettle)
			if hooked != 1 {
				t.Fatalf("hook ran %d times", hooked)
			}
			if res.Outcome != OutcomeGoalMet {
				t.Fatalf("the race ended the session: %+v", res)
			}
			task, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
			if task.Status != store.TaskDropped {
				t.Fatalf("task %+v", task)
			}
		})
	}
}

// A drop between the claim and the worker registering its stop function
// is caught by the re-read: no model call is spent on the dead task.
func TestDropBeforeTheWorkerStarts(t *testing.T) {
	e := newEnv(t)
	var workerCalls atomic.Int32
	f := &fake{planner: plannerPlanThenFinish("a"), worker: func(string, int, llm.CompletionRequest) turn {
		workerCalls.Add(1)
		return text("x")
	}}
	res, sess, hooked := e.runWithHook(t, f, &testHookAfterRegister)
	if hooked != 1 || res.Outcome != OutcomeGoalMet || workerCalls.Load() != 0 {
		t.Fatalf("hook %d, result %+v, worker calls %d", hooked, res, workerCalls.Load())
	}
	if runs, _ := e.db.SessionRuns(context.Background(), sess.ID, 50); len(runs) != 2 { // the planner's two wakes only
		t.Fatalf("%d runs", len(runs))
	}
}

func cutOff(s string) turn {
	return turn{{Type: llm.SETextDelta, Text: s}, {Type: llm.SEMessageDelta, StopReason: "max_tokens"}, {Type: llm.SEMessageStop}}
}

// A worker whose reply was cut off, or who never called complete_task
// under strict_completion, does not get its text recorded as a result.
func TestNoAutoCompletionWithoutANaturalStop(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		worker script
		strict bool
		reason string
	}{
		"max_tokens": {func(string, int, llm.CompletionRequest) turn { return cutOff("I counted 7 err") }, false, "was cut off (max_tokens)"},
		"strict":     {func(string, int, llm.CompletionRequest) turn { return text("there are 7") }, true, "ended without calling complete_task"},
		"empty final reply": {func(string, int, llm.CompletionRequest) turn {
			return turn{{Type: llm.SEThinkingDelta, Text: "hmm"}, {Type: llm.SEMessageDelta, StopReason: "end_turn"}, {Type: llm.SEMessageStop}}
		}, false, "ended with an empty final reply (no text, no tool call)"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			f := &fake{planner: plannerPlanThenFinish("a"), worker: c.worker}
			res, sess := e.run(t, ctx, f, "g", e.config(func(cfg *Config) { cfg.StrictCompletion = c.strict; cfg.Escalation.Kinds = []string{} }))
			if res.Outcome != OutcomeGoalMet {
				t.Fatalf("result %+v", res)
			}
			task, _ := e.db.GetTask(ctx, sess.ID, "T1")
			if task.Status != store.TaskFailed || task.AutoCompleted || !strings.Contains(task.Result, c.reason) {
				t.Fatalf("task %+v", task)
			}
			evs := e.eventTypes(t, sess.ID)
			if count(evs, store.EventTaskAutoCompleted) != 0 || count(evs, store.EventTaskReleased) != 1 {
				t.Fatalf("events %v", evs)
			}
		})
	}
}

func TestHeartbeatAndStalledSessions(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f, started := blockedWorker()
	sess, _ := CreateSession(ctx, e.db, "g", e.config(func(c *Config) { c.MaxConcurrentCalls = 2 }), store.Session{}, store.Actor{Agent: "test"})
	ch := make(chan Result, 1)
	go func() {
		res, _ := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f), StopPoll: 10 * time.Millisecond, Heartbeat: 10 * time.Millisecond}).Run(ctx, sess.ID)
		ch <- res
	}()
	<-started
	deadline := time.Now().Add(5 * time.Second)
	for count(e.eventTypes(t, sess.ID), store.EventRunnerHeartbeat) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	st, _ := e.db.StopState(ctx, sess.ID)
	if time.Since(st.LastBeat) > time.Second || Stalled(st, time.Now(), time.Second) {
		t.Fatalf("live runner: %+v", st)
	}
	status, _ := LoadStatus(ctx, e.db, sess.ID, 50)
	for _, ev := range status.Tail {
		if ev.Type == store.EventRunnerHeartbeat {
			t.Fatal("heartbeats in the status tail")
		}
	}
	StopSession(ctx, e.db, sess.ID, StopOptions{Wait: 10 * time.Second, Poll: 10 * time.Millisecond})
	waitResult(t, ch)

	// A runner that died: started, one heartbeat long ago.
	orphan, _ := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{Agent: "test"})
	e.db.StartSession(ctx, orphan.ID, map[string]any{"pid": 31337}, store.Actor{Agent: RunnerAgent})
	e.db.AddTask(ctx, store.Task{SessionID: orphan.ID, Title: "a"}, 0, store.Actor{Agent: RolePlanner})
	e.db.ClaimTask(ctx, orphan.ID, "T1", "worker-1", store.Actor{Agent: "worker-1"})
	time.Sleep(30 * time.Millisecond)
	st, _ = e.db.StopState(ctx, orphan.ID)
	if !Stalled(st, time.Now(), 10*time.Millisecond) || Stalled(st, time.Now(), time.Hour) {
		t.Fatalf("stalled check: %+v", st)
	}
	text := FormatStatus(Status{Session: orphan, Started: true, Stop: st, Stalled: true})
	if !strings.Contains(text, "stalled, runner not responding (pid 31337") {
		t.Fatalf("status:\n%s", text)
	}
	res, err := StopSession(ctx, e.db, orphan.ID, StopOptions{StalledAfter: 10 * time.Millisecond, Wait: time.Minute})
	if err != nil || !res.Stalled || !res.Ended || res.Outcome != OutcomeError || res.Released != 1 {
		t.Fatalf("stop stalled: %+v %v", res, err)
	}
}

func TestRemoveRunnerLogStaysInItsFolder(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "af.db")
	logs := LogDirFor(dbPath)
	f, good, err := OpenRunnerLog(logs, "S1", 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	outside := filepath.Join(base, "af-board-S1.log")
	os.WriteFile(outside, nil, 0o600)
	oddName := filepath.Join(logs, "notes.log")
	os.WriteFile(oddName, nil, 0o600)
	sub := filepath.Join(logs, "af-board-dir.log")
	os.Mkdir(sub, 0o700)
	for _, p := range []string{outside, oddName, sub, filepath.Join(logs, "..", "af-board-S1.log")} {
		if err := RemoveRunnerLog(dbPath, p); err == nil {
			t.Errorf("removed %s", p)
		}
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s is gone: %v", p, err)
		}
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(logs, "af-board-link.log")
		if os.Symlink(outside, link) == nil {
			if err := RemoveRunnerLog(dbPath, link); err == nil {
				t.Error("removed a link")
			}
		}
	}
	if err := RemoveRunnerLog(dbPath, good); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(good); !os.IsNotExist(err) {
		t.Fatalf("log kept: %v", err)
	}

	// A logs folder that is itself a link to somewhere else is refused too.
	if runtime.GOOS != "windows" {
		other := t.TempDir()
		elsewhere := filepath.Join(other, "af-board-S2.log")
		os.WriteFile(elsewhere, nil, 0o600)
		linked := filepath.Join(t.TempDir(), "af.db")
		if os.Symlink(other, LogDirFor(linked)) == nil {
			if _, err := CheckRunnerLog(linked, filepath.Join(LogDirFor(linked), "af-board-S2.log")); err == nil {
				t.Error("accepted a log in a linked logs folder")
			}
			if err := RemoveRunnerLog(linked, filepath.Join(LogDirFor(linked), "af-board-S2.log")); err == nil {
				t.Error("removed a log through a linked logs folder")
			}
			if _, err := os.Lstat(elsewhere); err != nil {
				t.Errorf("file behind the link is gone: %v", err)
			}
		}
	}
}

// A turn that failed before replying leaves nothing to seed from: the next
// message starts afresh, still linked to it, and says so.
func TestChatContinuesAfterATurnWithoutAReply(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := &fake{chat: func(_ string, _ int, req llm.CompletionRequest) turn {
		if msg, _ := lastUserText(req); strings.Contains(msg, "first") {
			return nil // the model fails: the run ends with no reply
		}
		return text("hello again")
	}}
	var freshFrom string
	ct := &ChatTurn{DB: e.chatDB(), Chat: &Chat{DB: e.chatDB(), Config: e.config(nil)}, Spec: AgentSpec{Provider: f, Model: "fake-chat"},
		OnFresh: func(p string) { freshFrom = p }}
	r1, err := ct.RunTurn(ctx, "", "first message")
	if err != nil || r1.Text != "" {
		t.Fatalf("turn 1: %+v %v", r1, err)
	}
	r2, err := ct.RunTurn(ctx, r1.RunID, "second message")
	if err != nil || r2.Text != "hello again" || freshFrom != r1.RunID {
		t.Fatalf("turn 2: %+v %v fresh from %q", r2, err, freshFrom)
	}
	run2, _ := e.db.FindRun(ctx, r2.RunID)
	if run2.ParentRunID != r1.RunID || !strings.Contains(run2.ConfigJSON, `"chat_seed":"none`) {
		t.Fatalf("turn 2 run %+v", run2)
	}
}

// A final reply cut off at max_tokens and resumed by the harness ends with
// end_turn, so it is auto-completed: the result must be the joined reply,
// and the event and task must say it was resumed after a cut-off.
func TestResumedReplyIsJoinedAndMarked(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	worker := func(_ string, n int, _ llm.CompletionRequest) turn {
		if n == 0 {
			return cutOff("I counted ")
		}
		return text("7 files")
	}
	f := &fake{planner: plannerPlanThenFinish("a"), worker: worker}
	res, sess := e.run(t, ctx, f, "g", e.config(nil))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.Status != store.TaskDone || !task.AutoCompleted || !task.ResumedAfterCutOff || task.Result != "I counted 7 files" {
		t.Fatalf("task %+v", task)
	}
	evs, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	marked := false
	for _, ev := range evs {
		if ev.Type == store.EventTaskAutoCompleted {
			marked = strings.Contains(ev.DataJSON, `"note":"resumed after a cut-off"`) && strings.Contains(ev.DataJSON, `"resumed":1`)
		}
	}
	if !marked {
		t.Fatalf("auto-completion not marked as resumed: %+v", evs)
	}
	st, _ := e.db.GetBoard(ctx, sess.ID)
	if view := RenderBoard(st, VisAll, Viewer{Role: RolePlanner}); !strings.Contains(view, "resumed after a cut-off and joined") {
		t.Fatalf("planner view does not say so:\n%s", view)
	}
}

// A cut-off earlier in the run (resumed into a tool call) does not mark a
// clean final reply as resumed: only resumes inside the final answer count.
func TestEarlierCutOffDoesNotMarkTheResult(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	worker := func(_ string, n int, _ llm.CompletionRequest) turn {
		switch n {
		case 0:
			return cutOff("let me look ")
		case 1:
			return tools_(tc{"read_file", `{"path":"api.log","limit":5}`})
		}
		return text("7 files")
	}
	f := &fake{planner: plannerPlanThenFinish("a"), worker: worker}
	res, sess := e.run(t, ctx, f, "g", e.config(nil))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	task, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if task.Status != store.TaskDone || !task.AutoCompleted || task.ResumedAfterCutOff || task.Result != "7 files" {
		t.Fatalf("task %+v", task)
	}
}
