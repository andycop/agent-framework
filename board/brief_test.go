package board

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
)

// runFast runs a session for goal with cfg, checking decisions every 20ms.
// during, if set, runs alongside with the session id (to answer decisions,
// or stop it) and is waited for.
func (e *env) runFast(t *testing.T, f *fake, goal string, cfg Config, during func(id string)) (Result, store.Session) {
	t.Helper()
	ctx := context.Background()
	sess, err := CreateSession(ctx, e.db, goal, cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	if during != nil {
		wg.Add(1)
		go func() { defer wg.Done(); during(sess.ID) }()
	}
	res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f), StopPoll: 20 * time.Millisecond}).Run(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("session hit the 30s test guard: %+v", res)
	}
	wg.Wait()
	return res, sess
}

// whenAsked waits for the session's n-th decision (1-based) and returns
// it, or fails after 10s.
func whenAsked(t *testing.T, db *store.DB, id string, n int) store.Decision {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := db.SessionDecisions(context.Background(), id)
		if len(ds) >= n {
			return ds[n-1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("decision %d never asked", n)
	return store.Decision{}
}

// askingWorker asks the person on its first run and, once resumed, puts
// what it was told in its result.
func askingWorker(seen *atomic.Value) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		id := taskOf(first)
		if !strings.Contains(first, "QUESTIONS PUT TO THE PERSON ABOUT THIS TASK") {
			switch n {
			case 0:
				return tools_(tc{"ask_person", `{"question":"Which log counts?","options":["api.log","db.log"],"default":"api.log"}`})
			}
			return text("paused")
		}
		if seen != nil && n == 0 {
			seen.Store(first)
		}
		if n == 0 {
			return tools_(tc{"complete_task", fmt.Sprintf(`{"status":"done","result":"result of %s"}`, id)})
		}
		return text("done")
	}
}

func escalate(kinds ...string) func(*Config) {
	return func(c *Config) {
		c.Workers = 1
		c.Escalation.Kinds = kinds
		c.Escalation.DecisionWait = Duration(5 * time.Second)
	}
}

func TestBriefRecordedWithTheSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg := e.config(func(c *Config) { c.SuccessCriteria = []string{"names the count", "cites the file"} })
	sess, err := CreateSession(ctx, e.db, "count the errors", cfg, store.Session{BriefSetBy: "chat run R1"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadBrief(ctx, e.db, sess)
	if err != nil || !b.Recorded || b.Goal != "count the errors" || len(b.SuccessCriteria) != 2 || b.Guardrails == nil ||
		b.Guardrails.MaxModelCalls != 300 || b.Escalation == nil || !b.Escalation.Has(EscTaskFailed) ||
		len(b.Scope.Targets) != 1 || b.Scope.Targets[0].Kind != capability.TargetFolder || b.Tools[RolePlanner][0] != "list_dir" {
		t.Fatalf("brief = %+v %v", b, err)
	}
	rec, _ := e.db.SessionBrief(ctx, sess.ID)
	if rec.SetBy != "chat run R1" {
		t.Fatalf("set by %q", rec.SetBy)
	}
	// A session recorded before briefs reads as a brief with only its goal.
	if err := e.db.CreateSession(ctx, store.Session{ID: "Sold", Goal: "old goal"}, store.Actor{}); err != nil {
		t.Fatal(err)
	}
	old, _ := e.db.GetSession(ctx, "Sold")
	b, err = LoadBrief(ctx, e.db, old)
	if err != nil || b.Recorded || b.Goal != "old goal" || b.Guardrails != nil || b.Escalation != nil || len(b.SuccessCriteria) != 0 {
		t.Fatalf("old brief = %+v %v", b, err)
	}
	// An old configuration (no escalation key) gives no one ask_person, so
	// replays of old runs keep their tools.
	oldCfg, err := ParseConfig(`{"root":` + fmt.Sprintf("%q", e.dir) + `}`)
	if err != nil || len(oldCfg.Escalation.Kinds) != 0 {
		t.Fatalf("old config = %+v %v", oldCfg.Escalation, err)
	}
	if got := names((&Board{Config: oldCfg}).PlannerTools(&Agent{Role: RolePlanner})); strings.Contains(got, "ask_person") {
		t.Fatalf("old planner tools %s", got)
	}
}

func TestBriefApplyTightensOnly(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.dir, "sub")
	os.Mkdir(sub, 0o755)
	base, err := e.config(func(c *Config) {
		c.SuccessCriteria = []string{"the person's own"}
		c.Planner.Model, c.Worker.Model = "m1", "m2"
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	ok, err := BriefInput{
		SuccessCriteria: []string{"  cites   the file ", "the person's own"},
		Escalation:      &EscalationInput{Kinds: []string{EscWorkerDecision}, DecisionWait: Duration(time.Minute)},
		Guardrails:      &GuardrailsInput{MaxModelCalls: 50, MaxWallTime: Duration(10 * time.Minute)},
		Tools:           map[string][]string{RoleWorker: {"read_file", "grep"}},
		Models:          map[string]string{RoleReviewer: "m2"},
		Scope:           []capability.Target{{Kind: capability.TargetFolder, Location: sub}},
	}.Apply(base, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ok.SuccessCriteria, "|") != "the person's own|cites the file" || !ok.Escalation.Has(EscTaskFailed) ||
		!ok.Escalation.Has(EscWorkerDecision) || ok.Escalation.DecisionWait != Duration(time.Minute) || ok.Limits.MaxModelCalls != 50 ||
		strings.Join(ok.Worker.Tools, ",") != "read_file,grep" || ok.Reviewer.Model != "m2" || filepath.Base(ok.Root) != "sub" {
		t.Fatalf("applied = %+v", ok)
	}
	outside := t.TempDir()
	for name, in := range map[string]BriefInput{
		"more calls":        {Guardrails: &GuardrailsInput{MaxModelCalls: 301}},
		"longer wall time":  {Guardrails: &GuardrailsInput{MaxWallTime: Duration(2 * time.Hour)}},
		"more attempts":     {Guardrails: &GuardrailsInput{MaxAttempts: 9}},
		"more workers":      {Guardrails: &GuardrailsInput{Workers: 9}},
		"longer wait":       {Escalation: &EscalationInput{DecisionWait: Duration(time.Hour)}},
		"tool not allowed":  {Tools: map[string][]string{RoleWorker: {"count_matches"}}},
		"no such tool":      {Tools: map[string][]string{RoleWorker: {"shell"}}},
		"board tool":        {Tools: map[string][]string{RoleWorker: {"post_goal"}}},
		"unknown role":      {Tools: map[string][]string{"janitor": {"read_file"}}},
		"folder outside":    {Scope: []capability.Target{{Kind: capability.TargetFolder, Location: outside}}},
		"parent folder":     {Scope: []capability.Target{{Kind: capability.TargetFolder, Location: filepath.Join(e.dir, "..")}}},
		"a site":            {Scope: []capability.Target{{Kind: capability.TargetSite, Location: "example.com"}}},
		"two folders":       {Scope: []capability.Target{{Location: e.dir}, {Location: sub}}},
		"other model":       {Models: map[string]string{RolePlanner: "m9"}},
		"model with space":  {Models: map[string]string{RolePlanner: "m1 -x"}},
		"unknown kind":      {Escalation: &EscalationInput{Kinds: []string{"everything"}}},
		"criterion newline": {SuccessCriteria: []string{strings.Repeat("x", MaxCriterionChars+1)}},
		"too many criteria": {SuccessCriteria: strings.Split("a b c d e f g h i j k", " ")},
	} {
		if _, err := in.Apply(base, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A brief can never turn an escalation kind off when tightening.
	still, err := BriefInput{Escalation: &EscalationInput{Kinds: []string{}}}.Apply(base, true)
	if err != nil || !still.Escalation.Has(EscPlannerDecision) {
		t.Fatalf("tightening removed escalation: %+v %v", still.Escalation, err)
	}
	// A person on the command line sets what they like.
	set, err := BriefInput{Escalation: &EscalationInput{Kinds: []string{}}, Guardrails: &GuardrailsInput{MaxModelCalls: 500},
		Scope: []capability.Target{{Location: outside}}}.Apply(base, false)
	if err != nil || len(set.Escalation.Kinds) != 0 || set.Limits.MaxModelCalls != 500 {
		t.Fatalf("set = %+v %v", set, err)
	}
}

// The planner sees the whole brief; a worker its goal, criteria and scope;
// the reviewer its numbered checklist, and its verdicts are recorded per
// criterion as assessments.
func TestBriefInPromptsAndReviewerChecklist(t *testing.T) {
	e := newEnv(t)
	var plannerFirst, workerFirst, reviewerFirst atomic.Value
	f := &fake{worker: func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 {
			workerFirst.Store(first)
		}
		return diligentWorker(first, n, req)
	}}
	base := plannerPlanThenFinish("count")
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 && wakeOf(first) == 1 {
			plannerFirst.Store(first)
		}
		return base(first, n, req)
	}
	f.reviewer = func(first string, n int, _ llm.CompletionRequest) turn {
		switch n {
		case 0:
			reviewerFirst.Store(first)
			return tools_(tc{"check_criterion", `{"criterion":1,"verdict":"met","evidence":"The answer says 7."}`},
				tc{"check_criterion", `{"criterion":2,"verdict":"not met","evidence":"No file is named."}`})
		case 1:
			return tools_(tc{"check_criterion", `{"criterion":2,"verdict":"met","evidence":"again"}`})
		case 2:
			return tools_(tc{"approve_goal", `{"reason":"answers the goal"}`})
		}
		return text("ok")
	}
	res, sess := e.runFast(t, f, "How many ERROR lines?", e.config(func(c *Config) {
		c.GoalDecider = DeciderReviewer
		c.SuccessCriteria = []string{"names the error count", "cites the file"}
	}), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	p, w, r := plannerFirst.Load().(string), workerFirst.Load().(string), reviewerFirst.Load().(string)
	for _, want := range []string{"GOAL:\nHow many ERROR lines?", "WHAT SUCCESS LOOKS LIKE", "1. names the error count", "SCOPE: folder",
		"FILE TOOLS: planner: list_dir", "GUARDRAILS:", "COMES BACK TO THE PERSON: a decision the planner cannot settle"} {
		if !strings.Contains(p, want) {
			t.Errorf("planner message lacks %q:\n%s", want, p)
		}
	}
	if !strings.Contains(w, "2. cites the file") || strings.Contains(w, "GUARDRAILS") {
		t.Errorf("worker message:\n%s", w)
	}
	if !strings.Contains(r, "CHECKLIST") || !strings.Contains(r, "2. cites the file") {
		t.Errorf("reviewer message:\n%s", r)
	}
	as, err := e.db.Assessments(context.Background(), store.AssessmentQuery{SessionID: sess.ID})
	if err != nil || len(as) != 2 {
		t.Fatalf("assessments %+v %v", as, err)
	}
	if as[0].Label != "criterion 1: met" || as[1].Label != "criterion 2: not met" || as[1].Body != "No file is named." ||
		as[0].AuthorKind != store.AuthorReviewer || !strings.HasPrefix(as[0].Author, "reviewer run ") {
		t.Fatalf("assessments %+v", as)
	}
}

// A worker's question pauses its task; the person's answer reopens it and
// is put in front of the worker that resumes it, with who answered.
func TestWorkerQuestionPausesAndTheAnswerResumes(t *testing.T) {
	e := newEnv(t)
	var resumed atomic.Value
	f := &fake{planner: plannerPlanThenFinish("count"), worker: askingWorker(&resumed)}
	res, sess := e.runFast(t, f, "g", e.config(escalate(EscWorkerDecision)), func(id string) {
		d := whenAsked(t, e.db, id, 1)
		// The task waits and no worker can take it.
		if tk, _ := e.db.GetTask(context.Background(), id, d.TaskID); tk.Status != store.TaskWaiting {
			t.Errorf("task while waiting = %+v", tk)
		}
		if _, err := e.db.AnswerDecision(context.Background(), id, d.ID, "db.log", "the database one", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 2 {
		t.Fatalf("result %+v", res)
	}
	first, _ := resumed.Load().(string)
	if !strings.Contains(first, "ANSWER from Andy: db.log") || !strings.Contains(first, "the person said: the database one") ||
		!strings.Contains(first, "INSTRUCTIONS FROM THE PERSON FOR THIS TASK") || !strings.Contains(first, "The person said: the database one") {
		t.Fatalf("resumed worker saw:\n%s", first)
	}
	types := e.eventTypes(t, sess.ID)
	for _, want := range []string{store.EventDecisionNeeded, store.EventTaskWaiting, store.EventDecisionAnswered, store.EventTaskReopened} {
		if count(types, want) != 1 {
			t.Errorf("%s events: %d", want, count(types, want))
		}
	}
	// The question used no attempt: two claims, attempts limit 2, done.
	if tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1"); tk.Status != store.TaskDone {
		t.Fatalf("task %+v", tk)
	}
}

// With every task waiting and nobody answering, the default applies after
// the waiting limit, is recorded as defaulted, and the session goes on:
// the planner is not woken while it waits.
func TestEveryTaskWaitingEndsByDefault(t *testing.T) {
	e := newEnv(t)
	var resumed atomic.Value
	f := &fake{planner: plannerPlanThenFinish("count"), worker: askingWorker(&resumed)}
	start := time.Now()
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) {
		escalate(EscWorkerDecision)(c)
		c.Escalation.DecisionWait = Duration(300 * time.Millisecond)
	}), nil)
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 2 {
		t.Fatalf("result %+v (the planner must not be woken while the task waits)", res)
	}
	if time.Since(start) < 300*time.Millisecond {
		t.Fatal("the default applied before the waiting limit")
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if len(ds) != 1 || ds[0].Status != store.DecisionDefaulted || ds[0].Answer != "api.log" || ds[0].AnsweredBy != "" {
		t.Fatalf("decisions %+v", ds)
	}
	if first, _ := resumed.Load().(string); !strings.Contains(first, "Nobody answered in time; the default applies: api.log") {
		t.Fatalf("resumed worker saw:\n%s", first)
	}
}

// A session waiting on a question ends at its wall-time limit, with one
// recorded outcome, the question cancelled and the task back in the queue.
func TestWaitingSessionEndsAtTheWallTimeLimit(t *testing.T) {
	if raceBuild {
		t.Skip("times a question asked at about 0.5s against a 1s limit; the race detector makes the asking itself take longer")
	}
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("count"), worker: askingWorker(nil), delay: 250 * time.Millisecond}
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) {
		escalate(EscWorkerDecision)(c)
		c.Limits.MaxWallTime = Duration(time.Second)
		c.Escalation.DecisionWait = Duration(900 * time.Millisecond) // asked at about 0.5s: would default after the limit
	}), nil)
	if res.Outcome != OutcomeLimitWallTime {
		t.Fatalf("result %+v", res)
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	if len(ds) != 1 || ds[0].Status != store.DecisionCancelled || tk.Status != store.TaskOpen {
		t.Fatalf("decisions %+v, task %+v", ds, tk)
	}
	if n := count(e.eventTypes(t, sess.ID), store.EventSessionEnded); n != 1 {
		t.Fatalf("%d session_ended events", n)
	}
}

// A stop ends a waiting session cleanly, as cancelled.
func TestStopEndsAWaitingSession(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("count"), worker: askingWorker(nil)}
	res, sess := e.runFast(t, f, "g", e.config(escalate(EscWorkerDecision)), func(id string) {
		whenAsked(t, e.db, id, 1)
		if _, err := StopSession(context.Background(), e.db, id, StopOptions{Reason: "enough", Wait: 10 * time.Second}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeCancelled || !strings.Contains(res.Detail, "enough") {
		t.Fatalf("result %+v", res)
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if len(ds) != 1 || ds[0].Status != store.DecisionCancelled {
		t.Fatalf("decisions %+v", ds)
	}
	if _, err := e.db.AnswerDecision(context.Background(), sess.ID, ds[0].ID, "db.log", "", "Andy", store.Actor{}); !errors.Is(err, store.ErrSessionEnded) {
		t.Fatalf("answer after the stop: %v", err)
	}
}

// The planner's question about the whole plan pauses nothing; with the
// board empty the session waits (it is not "no progress"), and the answer
// wakes the planner with it.
func TestPlannerQuestionWakesThePlannerWithTheAnswer(t *testing.T) {
	e := newEnv(t)
	var wake2 atomic.Value
	f := &fake{worker: diligentWorker}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case wakeOf(first) == 1:
			return tools_(tc{"ask_person", `{"question":"Count api.log only, or every log?","options":["api.log","every log"],"default":"every log"}`})
		case total == 0:
			wake2.Store(first)
			return addTasks("count errors in api.log")
		case open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"7"}`})
		}
		return text("waiting")
	}
	res, _ := e.runFast(t, f, "g", e.config(escalate(EscPlannerDecision)), func(id string) {
		d := whenAsked(t, e.db, id, 1)
		time.Sleep(100 * time.Millisecond) // the session waits meanwhile
		if _, err := e.db.AnswerDecision(context.Background(), id, d.ID, "api.log", "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 3 {
		t.Fatalf("result %+v", res)
	}
	w2, _ := wake2.Load().(string)
	if !strings.Contains(w2, `your question D1 has an answer (Andy answered): "api.log"`) || !strings.Contains(w2, "answer: api.log") {
		t.Fatalf("wake 2 message:\n%s", w2)
	}
}

// A task that fails its attempts waits for the person; "try it once more"
// gives it one more attempt; when nobody answers the second time it is
// left failed (the default) and the planner hears of it.
func TestFailedTaskComesBackToThePerson(t *testing.T) {
	e := newEnv(t)
	var sawFailed atomic.Bool
	f := &fake{worker: func(string, int, llm.CompletionRequest) turn { return nil }}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		total, open, claimed, _, failed := boardCounts(first)
		switch {
		case total == 0:
			return addTasks("doomed")
		case open+claimed == 0:
			sawFailed.Store(failed == 1)
			return tools_(tc{"finish_goal", `{"summary":"it failed"}`})
		}
		return text("waiting")
	}
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) {
		c.Workers, c.Limits.MaxAttempts = 1, 1
		c.Escalation.DecisionWait = Duration(400 * time.Millisecond)
	}), func(id string) {
		d := whenAsked(t, e.db, id, 1)
		if d.Kind != KindTaskFailed || d.Default != OptionLeaveFailed {
			t.Errorf("decision %+v", d)
		}
		if _, err := e.db.AnswerDecision(context.Background(), id, d.ID, OptionTryAgain, "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || !sawFailed.Load() || res.PlannerWakes != 2 {
		t.Fatalf("result %+v, planner saw the failure: %v", res, sawFailed.Load())
	}
	ds, _ := e.db.SessionDecisions(context.Background(), sess.ID)
	if len(ds) != 2 || ds[0].Status != store.DecisionAnswered || ds[1].Status != store.DecisionDefaulted {
		t.Fatalf("decisions %+v", ds)
	}
	tk, _ := e.db.GetTask(context.Background(), sess.ID, "T1")
	claims, _ := e.db.TaskClaims(context.Background(), sess.ID, "T1")
	if tk.Status != store.TaskFailed || claims != 2 || !strings.Contains(tk.Result, "nobody answered decision D2") {
		t.Fatalf("task %+v, %d claims", tk, claims)
	}
}

// testSession is enough of a running session for the approver.
func testSession(t *testing.T, e *env, mod func(*Config)) *session {
	t.Helper()
	cfg, err := e.config(mod).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := CreateSession(context.Background(), e.db, "g", cfg, store.Session{}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	db := e.runningDB(sess.ID)
	return &session{db: db, sess: sess, cfg: cfg, board: &Board{DB: db, SessionID: sess.ID, Config: cfg}, poll: 10 * time.Millisecond}
}

func TestGateApproverCarriesAnAskToThePerson(t *testing.T) {
	ask := capability.Decision{Verdict: capability.Ask}
	req := capability.Request{Tool: capability.Descriptor{Kind: capability.KindTool, Name: "fetch", Class: capability.ClassNetwork,
		Provenance: capability.Builtin}, Registered: true, Target: &capability.Target{Kind: capability.TargetSite, Location: "example.com"},
		Input: []byte(`{"url":"https://example.com"}`)}
	a := &Agent{Role: RoleWorker, Name: "worker-1", RunID: "r1"}
	answer := func(t *testing.T, e *env, s *session, opt string) {
		go func() {
			d := whenAsked(t, e.db, s.sess.ID, 1)
			e.db.AnswerDecision(context.Background(), s.sess.ID, d.ID, opt, "", "Andy", store.Actor{Agent: "person"})
		}()
	}
	t.Run("allowed by the person", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, nil)
		answer(t, e, s, OptionAllow)
		d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, ask)
		if d.Verdict != capability.Allow || !d.Asked {
			t.Fatalf("decision %+v", d)
		}
		ds, _ := e.db.SessionDecisions(context.Background(), s.sess.ID)
		if len(ds) != 1 || ds[0].Kind != KindGateAsk || !strings.Contains(ds[0].Question, `"fetch"`) || !strings.Contains(ds[0].Context, "example.com") {
			t.Fatalf("decisions %+v", ds)
		}
	})
	t.Run("refused by the person", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, nil)
		answer(t, e, s, OptionRefuse)
		if d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, ask); d.Verdict != capability.Refuse || !strings.Contains(d.Reason, "Andy refused") {
			t.Fatalf("decision %+v", d)
		}
	})
	t.Run("nobody answers: refused by default", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, func(c *Config) { c.Escalation.DecisionWait = Duration(100 * time.Millisecond) })
		d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, ask)
		ds, _ := e.db.SessionDecisions(context.Background(), s.sess.ID)
		if d.Verdict != capability.Refuse || !strings.Contains(d.Reason, "nobody answered") || ds[0].Status != store.DecisionDefaulted {
			t.Fatalf("decision %+v, stored %+v", d, ds)
		}
	})
	t.Run("the run ends while it waits", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		d := (&gateApprover{s: s, a: a}).Approve(ctx, req, ask)
		ds, _ := e.db.SessionDecisions(context.Background(), s.sess.ID)
		if d.Verdict != capability.Refuse || ds[0].Status != store.DecisionCancelled {
			t.Fatalf("decision %+v, stored %+v", d, ds)
		}
	})
	t.Run("not sent back to the person: refused as before", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, func(c *Config) { c.Escalation.Kinds = []string{EscPlannerDecision} })
		d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, ask)
		ds, _ := e.db.SessionDecisions(context.Background(), s.sess.ID)
		if d.Verdict != capability.Refuse || d.Reason != capability.ApprovalUnavailable || len(ds) != 0 {
			t.Fatalf("decision %+v, stored %+v", d, ds)
		}
	})
	t.Run("allow and refuse pass through unchanged", func(t *testing.T) {
		e := newEnv(t)
		s := testSession(t, e, nil)
		for _, p := range []capability.Decision{{Verdict: capability.Allow}, {Verdict: capability.Refuse, Reason: "x"}} {
			if d := (&gateApprover{s: s, a: a}).Approve(context.Background(), req, p); d != p {
				t.Fatalf("%+v became %+v", p, d)
			}
		}
	})
}

// recordingApprover notes every proposal it is shown.
type recordingApprover struct {
	mu   sync.Mutex
	seen []capability.Decision
}

func (r *recordingApprover) Approve(_ context.Context, _ capability.Request, p capability.Decision) capability.Decision {
	r.mu.Lock()
	r.seen = append(r.seen, p)
	r.mu.Unlock()
	return p
}

// The board's approver makes no tool newly allowed: every tool the
// registry holds is allowed or refused by the gate before any asking, so
// none of them can reach the person.
func TestNoRegisteredToolReachesThePerson(t *testing.T) {
	e := newEnv(t)
	scope, err := capability.CorpusScope(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range capability.Tools.Entries() {
		req := capability.Request{Tool: capability.Descriptor{Kind: capability.KindTool, Name: en.Name, Class: en.Class, Provenance: en.Provenance},
			Registered: true, Scope: scope}
		if en.Class == capability.ClassReadCorpus {
			req.Target = &scope.Targets[0]
		}
		rec := &recordingApprover{}
		capability.Default{Approver: rec}.Decide(context.Background(), req)
		for _, p := range rec.seen {
			if p.Verdict == capability.Ask {
				t.Errorf("tool %s (%s, %s) would be put to the person", en.Name, en.Class, en.Provenance)
			}
		}
	}
}

// post_goal takes the brief, and the brief can only tighten what the chat
// allows.
func TestPostGoalBriefTightensOnly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sub := filepath.Join(e.dir, "sub")
	os.Mkdir(sub, 0o755)
	cfg, err := e.config(func(c *Config) { c.SuccessCriteria = []string{"from the person"}; c.Planner.Model = "m1" }).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	c := &Chat{DB: e.chatDB(), Config: cfg, Limits: ChatLimits{MaxGoalsPerTurn: 20, MaxRunningSessions: 20, MaxSessions: 20}}
	e.chatRun("chat-run")
	post := func(input string) (string, bool) {
		return call(t, find(c.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "chat-run"}), "post_goal"), input)
	}
	out, isErr := post(`{"goal":"count errors","success_criteria":["names the count"],"escalate":["worker_decision"],
		"decision_wait_minutes":2,"scope_folder":"sub","tools":{"worker":["read_file"]},"models":{"worker":"m1"},
		"guardrails":{"max_model_calls":40,"max_wall_time_minutes":20}}`)
	if isErr || !strings.Contains(out, "success criteria: from the person; names the count") {
		t.Fatalf("post = %s", out)
	}
	ss, _, _ := e.db.ListSessions(ctx, 10, 0)
	got, err := ParseConfig(ss[0].ConfigJSON)
	if err != nil || strings.Join(got.SuccessCriteria, "|") != "from the person|names the count" || !got.Escalation.Has(EscWorkerDecision) ||
		!got.Escalation.Has(EscTaskFailed) || got.Escalation.DecisionWait != Duration(2*time.Minute) || filepath.Base(got.Root) != "sub" ||
		strings.Join(got.Worker.Tools, ",") != "read_file" || got.Worker.Model != "m1" || got.Limits.MaxModelCalls != 40 ||
		got.Limits.MaxWallTime != Duration(20*time.Minute) {
		t.Fatalf("config = %+v %v", got, err)
	}
	b, _ := LoadBrief(ctx, e.db, ss[0].Session)
	if !b.Recorded || len(b.SuccessCriteria) != 2 {
		t.Fatalf("brief %+v", b)
	}
	for _, in := range []string{
		`{"goal":"g","guardrails":{"max_model_calls":301}}`,
		`{"goal":"g","guardrails":{"max_wall_time_minutes":600}}`,
		`{"goal":"g","decision_wait_minutes":30}`,
		`{"goal":"g","tools":{"worker":["count_matches"]}}`,
		`{"goal":"g","scope_folder":"../.."}`,
		`{"goal":"g","scope_folder":"/etc"}`,
		`{"goal":"g","models":{"planner":"m-other"}}`,
		`{"goal":"g","escalate":["nothing"]}`,
	} {
		if out, isErr := post(in); !isErr || !strings.Contains(out, "refused") && !strings.Contains(out, "invalid") && !strings.Contains(out, "must be one of") {
			t.Errorf("%s: %v %s", in, isErr, out)
		}
	}
	if _, n, _ := e.db.ListSessions(ctx, 10, 0); n != 1 {
		t.Fatalf("%d sessions: a refused brief created one", n)
	}
}

// wait_session returns as soon as a new question waits for the person, so
// the chat can relay it.
func TestWaitSessionReturnsOnANewDecision(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg, _ := e.config(nil).Normalize()
	sess, err := CreateSession(ctx, e.db, "g", cfg, store.Session{}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	c := &Chat{DB: e.chatDB(), Config: cfg, Poll: 10 * time.Millisecond, MaxWait: 20 * time.Second}
	go func() {
		time.Sleep(150 * time.Millisecond)
		e.db.AskDecision(ctx, store.Decision{SessionID: sess.ID, Kind: KindPlannerQuestion, Question: "Which log?",
			Options: []string{"a", "b"}, Default: "b", WaitUntil: time.Now().Add(time.Minute)}, "", store.Actor{Agent: "planner"})
	}()
	start := time.Now()
	out, isErr := call(t, find(c.ChatTools(&Agent{Role: RoleChat}), "wait_session"), fmt.Sprintf(`{"session_id":%q,"seconds":15}`, sess.ID))
	if isErr || time.Since(start) > 5*time.Second || !strings.Contains(out, "DECISION NEEDED D1 from planner: Which log?") ||
		!strings.Contains(out, "options: a | b") || !strings.Contains(out, "act on their reply with answer_decision") {
		t.Fatalf("after %s: %s", time.Since(start), out)
	}
}
