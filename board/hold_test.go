package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
)

// hold is the hold setting with failed tasks coming back to the person.
func hold(c *Config) {
	c.Workers, c.Limits.MaxAttempts = 2, 1
	c.Escalation.Kinds = []string{EscTaskFailed, EscPlannerDecision}
	c.Escalation.Unanswered = UnansweredHold
}

// waitEvent waits for the session's n-th event of type typ and returns it,
// or fails after 10s.
func waitEvent(t *testing.T, db *store.DB, id, typ string, n int) store.Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		evs, _ := db.SessionEventsOfTypes(context.Background(), id, 0, 100, typ)
		if len(evs) >= n {
			return evs[n-1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("no %d %s event", n, typ)
	return store.Event{}
}

// retryWorker fails T1 (a model failure) until the person's note reaches
// it, and records the message it got then; every other task it does.
func retryWorker(seen *atomic.Value, release <-chan struct{}) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		id := taskOf(first)
		if id == "T1" && !strings.Contains(first, "INSTRUCTIONS FROM THE PERSON FOR THIS TASK") {
			return nil
		}
		if id == "T1" && n == 0 && seen != nil {
			seen.Store(first)
		}
		if id == "T2" && n == 0 && release != nil {
			<-release
		}
		if n == 0 {
			return tools_(tc{"complete_task", fmt.Sprintf(`{"status":"done","result":"result of %s"}`, id)})
		}
		return text("done")
	}
}

// bothDonePlanner adds T1 and T2, and finishes once both are done; it
// records every wake message.
func bothDonePlanner(wakes *[]string, mu *sync.Mutex) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		mu.Lock()
		*wakes = append(*wakes, first)
		mu.Unlock()
		switch {
		case wakeOf(first) == 1:
			return addTasks("doomed", "fine")
		case strings.Contains(first, "T1 [done]") && strings.Contains(first, "T2 [done]"):
			return tools_(tc{"finish_goal", `{"summary":"both done"}`})
		}
		return text("waiting")
	}
}

// Under hold a failed task's question waits with no time limit: the rest
// of the session goes on, then it parks (no model calls, wall time not
// counted) until the person answers; the answer's note reaches the worker
// that retries the task, visibly, and the planner's next wake.
func TestHoldParksAndAnAnswerWithANoteResumes(t *testing.T) {
	e := newEnv(t)
	var seen atomic.Value
	var mu sync.Mutex
	var wakes []string
	f := &fake{worker: retryWorker(&seen, nil)}
	f.planner = bothDonePlanner(&wakes, &mu)
	var parkedCalls, laterCalls int
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) {
		hold(c)
		c.Limits.MaxWallTime = Duration(4 * time.Second) // parked longer than this: the clock is paused
	}), func(id string) {
		waitEvent(t, e.db, id, store.EventSessionParked, 1)
		parkedCalls, _ = f.stats()
		time.Sleep(4200 * time.Millisecond)
		laterCalls, _ = f.stats()
		st, err := LoadStatus(context.Background(), e.db, id, 5)
		if err != nil || !st.Parked() || !strings.Contains(FormatStatus(st), "State: parked, waiting for the person") ||
			!strings.Contains(FormatStatus(st), "no time limit") {
			t.Errorf("status while parked (%v):\n%s", err, FormatStatus(st))
		}
		d := whenAsked(t, e.db, id, 1)
		if !d.Held() || d.Status != store.DecisionPending {
			t.Errorf("decision %+v", d)
		}
		if _, err := e.db.AnswerDecision(context.Background(), id, d.ID, OptionTryAgain, "use grep to search", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	if parkedCalls != laterCalls {
		t.Fatalf("model calls while parked: %d then %d", parkedCalls, laterCalls)
	}
	first, _ := seen.Load().(string)
	if !strings.Contains(first, "The person said: use grep to search") {
		t.Fatalf("the retrying worker saw:\n%s", first)
	}
	mu.Lock()
	last := wakes[len(wakes)-1]
	mu.Unlock()
	if !strings.Contains(last, "use grep to search") || !strings.Contains(last, "answer: "+OptionTryAgain) {
		t.Fatalf("the planner's last wake:\n%s", last)
	}
	types := e.eventTypes(t, sess.ID)
	if count(types, store.EventSessionParked) < 1 || count(types, store.EventSessionResumed) < 1 {
		t.Fatalf("events %v", types)
	}
	resumed := waitEvent(t, e.db, sess.ID, store.EventSessionResumed, 1)
	// The loop may see the reopened task before the answer itself.
	if !strings.Contains(resumed.DataJSON, "decision D1 was answered by Andy") && !strings.Contains(resumed.DataJSON, "work can go on again") {
		t.Fatalf("resumed %s", resumed.DataJSON)
	}
	// The note is on the task, for the viewer.
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if said := PersonSaid(ds); len(said) != 1 || !strings.Contains(said[0], "The person said: use grep to search") {
		t.Fatalf("person said %v", said)
	}
}

// A direction resumes a parked session too: the planner is woken with it,
// and finishing with a task still waiting needs abandon_remaining.
func TestHoldParkedSessionResumesOnADirection(t *testing.T) {
	e := newEnv(t)
	var refused atomic.Value
	f := &fake{worker: func(string, int, llm.CompletionRequest) turn { return nil }}
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		switch {
		case n == 0 && wakeOf(first) == 1:
			return addTasks("doomed")
		case n == 0 && strings.Contains(first, "DIRECTIONS FROM THE PERSON"):
			return tools_(tc{"finish_goal", `{"summary":"stopped as asked"}`})
		case n == 1 && strings.Contains(first, "DIRECTIONS FROM THE PERSON"):
			refused.Store(lastToolResult(req))
			return tools_(tc{"finish_goal", `{"summary":"stopped as asked","abandon_remaining":true}`})
		}
		return text("waiting")
	}
	res, sess := e.runFast(t, f, "g", e.config(hold), func(id string) {
		waitEvent(t, e.db, id, store.EventSessionParked, 1)
		if _, err := e.db.PostDirection(context.Background(), store.Direction{SessionID: id, To: store.DirectedToPlanner,
			Text: "Stop there; T1 does not matter.", By: "Andy"}, store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	if got, _ := refused.Load().(string); !strings.Contains(got, `T1 "doomed" (waiting for the person)`) {
		t.Fatalf("first finish_goal: %q", got)
	}
	resumed := waitEvent(t, e.db, sess.ID, store.EventSessionResumed, 1)
	if !strings.Contains(resumed.DataJSON, "direction P1 from Andy") {
		t.Fatalf("resumed %s", resumed.DataJSON)
	}
	tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if tk.Status != store.TaskDropped || !strings.Contains(tk.Result, "abandoned") || ds[0].Status != store.DecisionCancelled {
		t.Fatalf("task %+v, decision %+v", tk, ds[0])
	}
}

// A parked session survives without anyone watching and can be stopped:
// it ends as cancelled and its open question is cancelled.
func TestHoldParkedSessionCanBeStopped(t *testing.T) {
	e := newEnv(t)
	f := &fake{worker: func(string, int, llm.CompletionRequest) turn { return nil }}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n == 0 && wakeOf(first) == 1 {
			return addTasks("doomed")
		}
		return text("waiting")
	}
	res, sess := e.runFast(t, f, "g", e.config(hold), func(id string) {
		waitEvent(t, e.db, id, store.EventSessionParked, 1)
		if _, err := StopSession(context.Background(), e.db, id, StopOptions{Reason: "done for today", Wait: -1}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeCancelled || !strings.Contains(res.Detail, "done for today") {
		t.Fatalf("result %+v", res)
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if len(ds) != 1 || ds[0].Status != store.DecisionCancelled {
		t.Fatalf("decisions %+v", ds)
	}
}

// Under default_after a question defaults, and can still be answered
// later: a late "try it once more" reopens the task the default left
// failed, with the note, and the record shows both.
func TestLateAnswerReopensADefaultedTask(t *testing.T) {
	e := newEnv(t)
	var seen atomic.Value
	var mu sync.Mutex
	var wakes []string
	release := make(chan struct{})
	f := &fake{worker: retryWorker(&seen, release)}
	f.planner = bothDonePlanner(&wakes, &mu)
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) {
		hold(c)
		c.Escalation.Unanswered = UnansweredDefaultAfter
		c.Escalation.DecisionWait = Duration(200 * time.Millisecond)
		c.MaxConcurrentCalls = 4 // T2's worker holds a call open until the late answer is in
	}), func(id string) {
		defer close(release)
		waitEvent(t, e.db, id, store.EventDecisionDefaulted, 1)
		d, err := e.db.AnswerDecision(context.Background(), id, "D1", OptionTryAgain, "use grep to search", "Andy", store.Actor{Agent: "person"})
		if err != nil || !d.Late() || d.DefaultedAt.IsZero() || d.Status != store.DecisionAnswered {
			t.Errorf("late answer %+v, %v", d, err)
		}
		// Reopened: a worker may have claimed (or finished) it already.
		if tk, _ := e.db.GetTask(context.Background(), id, "T1"); tk.Status == store.TaskFailed {
			t.Errorf("T1 after the late answer: %+v", tk)
		}
		// Answered now: it cannot be answered again.
		if _, err := e.db.AnswerDecision(context.Background(), id, "D1", OptionLeaveFailed, "", "Andy", store.Actor{}); !errors.Is(err, store.ErrDecisionState) {
			t.Errorf("second answer: %v", err)
		}
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	first, _ := seen.Load().(string)
	if !strings.Contains(first, "The person said: use grep to search") || !strings.Contains(first, "given late") {
		t.Fatalf("the retrying worker saw:\n%s", first)
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if len(ds) != 1 || !ds[0].Late() || !strings.Contains(DecisionState(ds[0]), "answered late by Andy") {
		t.Fatalf("decisions %+v", ds)
	}
	if types := e.eventTypes(t, sess.ID); count(types, store.EventSessionParked) != 0 {
		t.Fatalf("parked under default_after: %v", types)
	}
}

// A parked session whose runner is gone is taken over by Resume, from the
// state it recorded when it parked; an answer given meanwhile carries it
// on. Resume refuses a session that is not parked or whose runner is alive.
func TestResumeTakesOverAParkedSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg, err := e.config(hold).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := CreateSession(ctx, e.db, "g", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var seen atomic.Value
	f := &fake{worker: retryWorker(&seen, nil)}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n == 0 && strings.Contains(first, "T1 [done]") {
			return tools_(tc{"finish_goal", `{"summary":"T1 done"}`})
		}
		return text("ok")
	}
	r := &Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f), StopPoll: 20 * time.Millisecond, StalledAfter: 50 * time.Millisecond}
	e.staleAfter(time.Hour)

	if _, err := r.Resume(ctx, sess.ID); !errors.Is(err, store.ErrNotResumable) {
		t.Fatalf("resume before a start: %v", err)
	}
	// The state a runner leaves when it dies parked: one task waiting on a
	// held question, and its park record.
	runner := store.Actor{Agent: RunnerAgent}
	if err := e.db.StartSession(ctx, sess.ID, map[string]any{"pid": 1}, runner); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resume(ctx, sess.ID); !errors.Is(err, store.ErrNotResumable) || !strings.Contains(err.Error(), "not parked") {
		t.Fatalf("resume of a session not parked: %v", err)
	}
	if _, err := e.db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "doomed", Detail: "look at api.log"}, 30, store.Actor{Agent: RolePlanner}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AskDecision(ctx, store.Decision{SessionID: sess.ID, TaskID: "T1", Kind: KindTaskFailed, Question: "Task T1 failed. Leave it failed, or give it one more try?",
		Options: []string{OptionLeaveFailed, OptionTryAgain}, Default: OptionLeaveFailed, FailOption: OptionLeaveFailed}, "", runner); err != nil {
		t.Fatal(err)
	}
	ps, _ := json.Marshal(parkState{WallUsedMS: 500, Wakes: 1, WorkerRuns: 1, ModelCalls: 3, Waiting: []string{"D1"}})
	if _, err := e.db.AppendEvent(ctx, store.Event{SessionID: sess.ID, Agent: RunnerAgent, Type: store.EventSessionParked, DataJSON: string(ps)}); err != nil {
		t.Fatal(err)
	}
	// A runner that beat within StalledAfter is alive (an hour here, so a
	// slow machine cannot make it look gone).
	alive := &Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f), StalledAfter: time.Hour}
	actx, acancel := context.WithTimeout(ctx, 30*time.Second) // were it taken over, the guard ends it
	defer acancel()
	if _, err := alive.Resume(actx, sess.ID); !errors.Is(err, store.ErrNotResumable) || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("resume while the runner is alive: %v", err)
	}
	time.Sleep(80 * time.Millisecond) // the runner shows no sign of life
	st, _ := LoadStatus(ctx, e.db, sess.ID, 5)
	st.Stalled = Stalled(st.Stop, time.Now(), 50*time.Millisecond)
	if !st.Stalled || !strings.Contains(FormatStatus(st), "its runner is gone") || !strings.Contains(FormatStatus(st), "--resume") {
		t.Fatalf("status:\n%s", FormatStatus(st))
	}
	// The person answers while no runner is there: recorded, the task reopens.
	if _, err := e.db.AnswerDecision(ctx, sess.ID, "D1", OptionTryAgain, "use grep to search", "Andy", store.Actor{Agent: "person"}); err != nil {
		t.Fatal(err)
	}
	gctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	e.staleAfter(r.StalledAfter)
	res, err := r.Resume(gctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 2 || res.ModelCalls < 4 {
		t.Fatalf("result %+v", res) // wakes and calls carry on from the park record
	}
	if first, _ := seen.Load().(string); !strings.Contains(first, "The person said: use grep to search") {
		t.Fatalf("the worker saw:\n%s", first)
	}
	types := e.eventTypes(t, sess.ID)
	if count(types, store.EventRunnerResumed) != 1 || count(types, store.EventSessionResumed) != 1 {
		t.Fatalf("events %v", types)
	}
	if stop, _ := e.db.StopState(ctx, sess.ID); stop.RunnerPID == 1 {
		t.Fatalf("the runner pid is still the old one: %+v", stop)
	}
}

// A stalled parked session is ended at once by a stop, saying why.
func TestStopEndsAParkedSessionWhoseRunnerIsGone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg, _ := e.config(hold).Normalize()
	sess, err := CreateSession(ctx, e.db, "g", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	e.db.StartSession(ctx, sess.ID, map[string]any{"pid": 1}, store.Actor{Agent: RunnerAgent})
	e.db.AppendEvent(ctx, store.Event{SessionID: sess.ID, Agent: RunnerAgent, Type: store.EventSessionParked, DataJSON: `{}`})
	time.Sleep(30 * time.Millisecond)
	res, err := StopSession(ctx, e.db, sess.ID, StopOptions{StalledAfter: 10 * time.Millisecond, Wait: -1})
	if err != nil || !res.Stalled {
		t.Fatalf("stop %+v %v", res, err)
	}
	ended := waitEvent(t, e.db, sess.ID, store.EventSessionEnded, 1)
	if !strings.Contains(ended.DataJSON, "parked waiting for the person, and its runner was gone") {
		t.Fatalf("session_ended %s", ended.DataJSON)
	}
}

// The chat agent redirects a running session and answers its decisions,
// on the person's say-so: recorded as the chat agent on the person's
// behalf, with the chat run, and counted in the direction limit.
func TestChatDirectsAndAnswers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg, _ := e.config(hold).Normalize()
	sess, err := CreateSession(ctx, e.db, "g", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	e.db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "count"}, 30, store.Actor{Agent: RolePlanner})
	if _, err := e.db.AskDecision(ctx, store.Decision{SessionID: sess.ID, TaskID: "T1", Kind: KindTaskFailed, Question: "T1 failed: retry?",
		Options: []string{OptionLeaveFailed, OptionTryAgain}, Default: OptionLeaveFailed, FailOption: OptionLeaveFailed}, "", store.Actor{Agent: RunnerAgent}); err != nil {
		t.Fatal(err)
	}
	c := &Chat{DB: e.chatDB(), Config: cfg}
	e.chatRun("R1-chat")
	a := &Agent{Role: RoleChat, Name: "chat", RunID: "R1-chat"}
	ts := c.ChatTools(a)
	answer, direct := find(ts, "answer_decision"), find(ts, "direct_session")

	if out, isErr := call(t, answer, fmt.Sprintf(`{"session_id":%q,"decision_id":"D1","answer":"try it once more"}`, sess.ID)); !isErr || !strings.Contains(out, "person_said") {
		t.Fatalf("no person_said: %q", out)
	}
	if out, isErr := call(t, answer, fmt.Sprintf(`{"session_id":%q,"decision_id":"D1","answer":"maybe","person_said":"maybe"}`, sess.ID)); !isErr ||
		!strings.Contains(out, "not one of the options") || !strings.Contains(out, OptionTryAgain) {
		t.Fatalf("wrong option: %q", out)
	}
	out, isErr := call(t, answer, fmt.Sprintf(`{"session_id":%q,"decision_id":"d1","answer":"Try it once more","note":"use grep to search","person_said":"retry but use grep/ripgrep for searching"}`, sess.ID))
	if isErr || !strings.Contains(out, `answered "try it once more", with the note "use grep to search"`) {
		t.Fatalf("answer: %q", out)
	}
	d, _ := e.db.GetDecision(ctx, sess.ID, "D1")
	if d.AnsweredBy != "chat agent, on the person's behalf (chat run R1-chat)" || d.Note != "use grep to search" {
		t.Fatalf("decision %+v", d)
	}
	if tk, _ := e.db.GetTask(ctx, sess.ID, "T1"); tk.Status != store.TaskOpen {
		t.Fatalf("task %+v", tk)
	}
	out, isErr = call(t, direct, fmt.Sprintf(`{"session_id":%q,"text":"Search with grep from now on.","to":"planner","action":"replan","person_said":"tell them to use grep"}`, sess.ID))
	if isErr || !strings.Contains(out, "Direction P1") || !strings.Contains(out, "planner is woken") {
		t.Fatalf("direct: %q", out)
	}
	dirs, _ := e.db.SessionDirections(ctx, sess.ID)
	if len(dirs) != 1 || dirs[0].By != ChatBy("R1-chat") || !strings.Contains(dirs[0].Text, `(the person asked: "tell them to use grep")`) || dirs[0].Action != store.DirectionReplan {
		t.Fatalf("directions %+v", dirs)
	}
	evs, _ := e.db.SessionEventsOfTypes(ctx, sess.ID, 0, 10, store.EventDirectionPosted)
	if len(evs) != 1 || evs[0].RunID != "R1-chat" {
		t.Fatalf("direction event %+v", evs)
	}
	// The limit counts the chat's answers and every direction.
	for i := 2; i < store.MaxDirectionsPerSession; i++ {
		if _, err := e.db.PostDirection(ctx, store.Direction{SessionID: sess.ID, Text: "note", By: "Andy"}, store.Actor{}); err != nil {
			t.Fatal(err)
		}
	}
	if out, isErr := call(t, direct, fmt.Sprintf(`{"session_id":%q,"text":"more","person_said":"more"}`, sess.ID)); !isErr || !strings.Contains(out, "the most allowed") {
		t.Fatalf("over the limit: %q", out)
	}
	// The chat's prompt says it can redirect and answer.
	if sys := ChatSystem(); !strings.Contains(sys, "direct_session") || !strings.Contains(sys, "answer_decision") || strings.Contains(sys, "you cannot do that for them") {
		t.Fatalf("chat system:\n%s", sys)
	}
}

// cutOffCall is a reply that hit the output limit in the middle of a tool call.
func cutOffCall(name, partial string) turn {
	return turn{{Type: llm.SEMessageStart},
		{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: name, ToolIndex: 0},
		{Type: llm.SEToolInputJSON, Text: partial},
		{Type: llm.SEMessageDelta, StopReason: "max_tokens"}, {Type: llm.SEMessageStop}}
}

// lastToolResult is the text of the last tool result in a request.
func lastToolResult(req llm.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		for _, b := range req.Messages[i].Content {
			if b.Type == llm.BlockToolResult {
				var sb strings.Builder
				for _, c := range b.Content {
					sb.WriteString(c.Text)
				}
				return sb.String()
			}
		}
	}
	return ""
}

// A tool call cut off at the output limit is answered with what happened
// and what to do, not a JSON error.
func TestCutOffToolCallIsExplained(t *testing.T) {
	e := newEnv(t)
	var told atomic.Value
	f := &fake{planner: plannerPlanThenFinish("count")}
	f.worker = func(first string, n int, req llm.CompletionRequest) turn {
		switch n {
		case 0:
			return cutOffCall("complete_task", `{"status":"done","result":"a very long result that goes on and`)
		case 1:
			told.Store(lastToolResult(req))
			return tools_(tc{"complete_task", `{"status":"done","result":"short"}`})
		}
		return text("done")
	}
	res, _ := e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Workers = 1; c.WakeRule = WakeQueueEmpty }))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	got, _ := told.Load().(string)
	if !strings.Contains(got, "Your reply was cut off at the output limit") || !strings.Contains(got, "put detail in findings") || strings.Contains(got, "invalid") {
		t.Fatalf("the worker was told: %q", got)
	}
}

// Time a run waits for its turn to call the model (max_concurrent_calls)
// does not count against its max_duration.
func TestQueueWaitDoesNotCountAgainstMaxDuration(t *testing.T) {
	if raceBuild {
		t.Skip("times 100ms calls against a 350ms limit; the race detector makes the running time itself exceed it")
	}
	e := newEnv(t)
	f := &fake{delay: 100 * time.Millisecond, worker: diligentWorkerShort}
	f.planner = plannerPlanThenFinish("a", "b")
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.Workers, c.MaxConcurrentCalls, c.WakeRule = 2, 1, WakeQueueEmpty
		c.Worker.MaxDuration = Duration(350 * time.Millisecond) // two calls each: 200ms running, 400ms or more with the waits
	}))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	tasks, _ := e.db.SessionTasks(context.Background(), sess.ID)
	for _, tk := range tasks {
		if tk.Status != store.TaskDone || tk.AutoCompleted {
			t.Fatalf("task %+v", tk)
		}
	}
	evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 50, EventRunEnded)
	for _, ev := range evs {
		if strings.Contains(ev.DataJSON, "timeout") || strings.Contains(ev.DataJSON, "limit") {
			t.Fatalf("a run hit its limit: %s", ev.DataJSON)
		}
	}
}

// callCtx is call with a context.
func callCtx(t *testing.T, ctx context.Context, tl tool.CoreTool, input string) (string, bool) {
	t.Helper()
	res, err := tl.Call(ctx, json.RawMessage(input), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Flatten(), res.IsError
}

// diligentWorkerShort completes its task in one call.
func diligentWorkerShort(first string, n int, _ llm.CompletionRequest) turn {
	if n == 0 {
		return tools_(tc{"complete_task", fmt.Sprintf(`{"status":"done","result":"result of %s"}`, taskOf(first))})
	}
	return text("done")
}

// A run stopped by its time limit says so in words people read.
func TestRunLimitSaysWhatStoppedIt(t *testing.T) {
	e := newEnv(t)
	f := &fake{worker: func(string, int, llm.CompletionRequest) turn { return blockTurn }}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case n > 0:
			return text("ok")
		case total == 0:
			return addTasks("slow")
		case open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"gave up"}`})
		}
		return text("waiting")
	}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.Workers, c.Limits.MaxAttempts, c.WakeRule = 1, 1, WakeQueueEmpty
		c.Escalation.Kinds = []string{}
		c.Worker.MaxDuration = Duration(100 * time.Millisecond)
	}))
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	want := "stopped: the run reached its 100ms limit"
	if tk.Status != store.TaskFailed || !strings.Contains(tk.Result, want) || strings.Contains(tk.Result, "context") {
		t.Fatalf("task %+v", tk)
	}
	evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 50, EventRunEnded)
	found := false
	for _, ev := range evs {
		if strings.Contains(ev.DataJSON, `"role":"worker"`) {
			found = true
			if !strings.Contains(ev.DataJSON, want) || !strings.Contains(ev.DataJSON, `"reason":"timeout"`) {
				t.Fatalf("run_ended %s", ev.DataJSON)
			}
		}
	}
	if !found {
		t.Fatal("no worker run_ended")
	}
	if limitText(10*time.Minute) != "10-minute" || limitText(90*time.Second) != "1m30s" {
		t.Fatal("limitText")
	}
}

// Under hold a held tool call waits for the person past the waiting
// limit, and an allow's note reaches the agent with its next board tool
// result.
func TestGateAskUnderHold(t *testing.T) {
	e := newEnv(t)
	s := testSession(t, e, func(c *Config) {
		c.Escalation.Unanswered = UnansweredHold
		c.Escalation.DecisionWait = Duration(50 * time.Millisecond)
	})
	a := &Agent{Role: RoleWorker, Name: "worker-1", RunID: "r1"}
	req := capability.Request{Tool: capability.Descriptor{Kind: capability.KindTool, Name: "fetch", Class: capability.ClassNetwork,
		Provenance: capability.Builtin}, Registered: true, Input: []byte(`{}`)}
	go func() {
		d := whenAsked(t, e.db, s.sess.ID, 1)
		time.Sleep(200 * time.Millisecond) // well past the waiting limit
		if s.heldCalls() != 1 {
			t.Errorf("held calls %d", s.heldCalls())
		}
		e.db.AnswerDecision(context.Background(), s.sess.ID, d.ID, OptionAllow, "only this once", "Andy", store.Actor{Agent: "person"})
	}()
	d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, capability.Decision{Verdict: capability.Ask})
	if d.Verdict != capability.Allow {
		t.Fatalf("decision %+v", d)
	}
	ri := &runInfo{agent: a, clock: newBudget(time.Hour, 0, func() {})}
	b := &Board{DB: s.db, SessionID: s.sess.ID, Config: s.cfg}
	out, _ := callCtx(t, withRun(context.Background(), ri), find(b.WorkerTools(a), "read_board"), `{}`)
	if !strings.Contains(out, "NOTE FROM THE PERSON: Andy allowed your call to fetch (decision D1). The person said: \"only this once\"") {
		t.Fatalf("read_board: %q", out)
	}
}
