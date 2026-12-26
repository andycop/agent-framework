package board

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// twoGoalPlanner plans and finishes goal 1 as plannerPlanThenFinish does;
// on a follow-on goal it records its first wake message, adds one task and
// finishes with its own answer once nothing is open.
func twoGoalPlanner(firsts *[]string, mu *sync.Mutex) script {
	one := plannerPlanThenFinish("count errors")
	return func(first string, n int, req llm.CompletionRequest) turn {
		if !strings.Contains(first, "FOLLOW-ON GOAL") {
			return one(first, n, req)
		}
		if n > 0 {
			return text("ok")
		}
		if wakeOf(first) == 1 {
			mu.Lock()
			*firsts = append(*firsts, first)
			mu.Unlock()
			return addTasks("list the request ids of the errors")
		}
		if _, open, claimed, _, _ := boardCounts(first); open+claimed == 0 {
			return tools_(tc{"finish_goal", `{"summary":"the error ids are 7, 14, 21, 28, 35, 42 and 49"}`})
		}
		return text("waiting")
	}
}

// startGoal starts the session's next ready goal and runs it.
func (e *env) startGoal(t *testing.T, f *fake, id string) (Result, store.Goal) {
	t.Helper()
	g, err := e.db.StartNextGoal(context.Background(), id, "person (test)", store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return e.runSession(t, f, id), g
}

// A follow-on goal runs on the same board after goal 1: the planner is
// told it is a further goal, with goal 1's answer and what the board holds;
// task ids keep counting; each goal keeps its own outcome and answer, and
// each has a fresh allowance of model calls.
func TestFollowOnGoalRunsOnTheSameBoard(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: twoGoalPlanner(&firsts, &mu), worker: diligentWorker}
	cfg := e.config(func(c *Config) {
		c.Workers = 1
		c.WakeRule = WakeQueueEmpty
		c.SuccessCriteria = []string{"names the count"}
		c.Limits.MaxModelCalls = 12
		c.Limits.MaxTasks = 1 // per goal: goal 2 may add its own task
	})
	res1, sess := e.runFast(t, f, "How many ERROR lines are in api.log?", cfg, nil)
	if res1.Outcome != OutcomeGoalMet || res1.Answer != "7 ERROR lines in api.log" {
		t.Fatalf("goal 1: %+v", res1)
	}
	// Goal 2 is added after goal 1 ended: it is ready, and nothing runs by itself.
	g, err := e.db.AddGoal(ctx, sess.ID, "List the request ids of those errors", "person (test)", "", store.Actor{Agent: "test"})
	if err != nil || g.N != 2 || g.State != store.GoalReady {
		t.Fatalf("add goal: %+v %v", g, err)
	}
	if st, _ := StateOf(ctx, e.db, mustSession(t, e.db, sess.ID)); st != StateReady {
		t.Fatalf("state after adding = %q, want ready", st)
	}
	res2, started := e.startGoal(t, f, sess.ID)
	if res2.Outcome != OutcomeGoalMet || res2.Answer != "the error ids are 7, 14, 21, 28, 35, 42 and 49" || started.N != 2 {
		t.Fatalf("goal 2: %+v (started %+v)", res2, started)
	}
	// Goal 1 spent work calls, so its task's share of 10 would not fit in
	// what it left: goal 2 has a work budget of its own.
	if res1.ModelCalls <= cfg.Limits.MaxModelCalls-10 || res2.ModelCalls == 0 {
		t.Fatalf("the test does not show a fresh allowance: %d + %d calls within %d", res1.ModelCalls, res2.ModelCalls, cfg.Limits.MaxModelCalls)
	}

	if len(firsts) != 1 {
		t.Fatalf("goal 2's first wake seen %d times", len(firsts))
	}
	w := firsts[0]
	for _, want := range []string{
		"FOLLOW-ON GOAL: this is goal 2 of this session",
		"GOAL:\nList the request ids of those errors",
		"- Goal 1 (goal_met): How many ERROR lines are in api.log?",
		"Its answer: 7 ERROR lines in api.log",
		"THE BOARD ALREADY HOLDS 1 findings and 1 tasks from the earlier goals",
		"- T1 (goal 1, done): count errors",
		"Search the board (search_board) before adding a task",
		"- Tasks: 0 issued of at most 1, 1 left.",
		"12 in all, 0 spent, 0 reserved by 0 task(s) in flight, 12 free to allocate.",
		"follow-on goal 2 has just started",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("goal 2's first wake lacks %q:\n%s", want, w)
		}
	}
	if strings.Contains(w, "names the count") {
		t.Errorf("goal 2 was shown goal 1's success criteria:\n%s", w)
	}

	tasks, _ := e.db.SessionTasks(ctx, sess.ID)
	if len(tasks) != 2 || tasks[0].ID != "T1" || tasks[0].Goal != 1 || tasks[1].ID != "T2" || tasks[1].Goal != 2 {
		t.Fatalf("tasks %+v", tasks)
	}
	findings, _ := e.db.SessionFindings(ctx, sess.ID)
	if len(findings) != 2 || findings[1].ID != "F2" {
		t.Fatalf("findings %+v", findings)
	}
	st, err := LoadStatus(ctx, e.db, sess.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Goals) != 2 || st.Goals[0].Outcome != OutcomeGoalMet || st.Goals[0].Answer != res1.Answer ||
		st.Goals[1].Outcome != OutcomeGoalMet || st.Goals[1].Answer != res2.Answer || st.Answer != res2.Answer ||
		st.Goals[0].State != store.GoalDone || st.Goals[1].State != store.GoalDone || st.Goals[1].Tasks != 1 {
		t.Fatalf("goals %+v answer %q", st.Goals, st.Answer)
	}
	out := FormatStatus(st)
	if !strings.Contains(out, "Goals: 2") || !strings.Contains(out, "answer: 7 ERROR lines") {
		t.Fatalf("status:\n%s", out)
	}
	types := strings.Join(e.eventTypes(t, sess.ID), " ")
	for _, want := range []string{"goal_added", "goal_started", "goal_ended session_ended"} {
		if !strings.Contains(types, want) {
			t.Errorf("events lack %q: %s", want, types)
		}
	}
	if strings.Count(types, "session_started") != 2 {
		t.Errorf("want one runner start per goal: %s", types)
	}
}

func mustSession(t *testing.T, db *store.DB, id string) store.Session {
	t.Helper()
	s, err := db.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A goal added while goal 1 runs waits, becomes ready when goal 1 ends,
// and does not start by itself: a runner on the ended session refuses
// until the goal is run.
func TestGoalAddedWhileRunningWaits(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: twoGoalPlanner(&firsts, &mu), worker: diligentWorker}
	var added store.Goal
	_, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) { c.Workers = 1; c.WakeRule = WakeQueueEmpty }), func(id string) {
		var err error
		added, err = e.db.AddGoal(ctx, id, "and the ids", "person (test)", "", store.Actor{Agent: "test"})
		if err != nil {
			t.Error(err)
		}
	})
	if added.State != store.GoalWaiting {
		t.Fatalf("added while running: %+v", added)
	}
	gs, _ := e.db.SessionGoals(ctx, sess.ID)
	if len(gs) != 2 || gs[1].State != store.GoalReady || len(firsts) != 0 {
		t.Fatalf("after goal 1: %+v (follow-on wakes %d)", gs, len(firsts))
	}
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(ctx, sess.ID); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("a runner started the ready goal by itself: %v", err)
	}
}

// Each goal has its own rejections allowance, and the reviewer is shown
// only this goal's earlier verdicts.
func TestFollowOnGoalHasItsOwnRejections(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var reviews, wakes []string
	f := &fake{planner: twoGoalPlanner(&wakes, &mu), worker: diligentWorker, reviewer: rejectingReviewer(&reviews, &mu)}
	_, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers = 1
		c.WakeRule = WakeQueueEmpty
		c.GoalDecider = DeciderReviewer
		c.Limits.MaxRejections = 2
	}), nil)
	if len(reviews) != 2 {
		t.Fatalf("goal 1 reviews %d", len(reviews))
	}
	if _, err := e.db.AddGoal(context.Background(), sess.ID, "and the ids", "person (test)", "", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	res, _ := e.startGoal(t, f, sess.ID)
	if res.Outcome != OutcomeNotApproved || len(reviews) != 4 {
		t.Fatalf("goal 2: %+v after %d reviews in all", res, len(reviews))
	}
	if strings.Contains(reviews[2], "YOUR EARLIER VERDICTS") || !strings.Contains(reviews[3], "1. rejected: reason 3") ||
		strings.Contains(reviews[3], "reason 1") {
		t.Fatalf("goal 2's reviews saw goal 1's verdicts:\n%s\n---\n%s", reviews[2], reviews[3])
	}
	if !strings.Contains(reviews[2], "GOAL:\nand the ids") {
		t.Fatalf("goal 2's reviewer judged another goal:\n%s", reviews[2])
	}
	gs, _ := e.db.SessionGoals(context.Background(), sess.ID)
	if gs[0].Outcome != OutcomeNotApproved || gs[1].Outcome != OutcomeNotApproved {
		t.Fatalf("goals %+v", gs)
	}
	st, _ := LoadStatus(context.Background(), e.db, sess.ID, 0)
	if !strings.HasPrefix(st.Goals[0].LastRejection, "reason 2:") || !strings.HasPrefix(st.Goals[1].LastRejection, "reason 4:") ||
		st.Goals[1].LastProposed == "" || st.Goals[1].Answer != "" {
		t.Fatalf("goal rejections %q / %q, proposed %q", st.Goals[0].LastRejection, st.Goals[1].LastRejection, st.Goals[1].LastProposed)
	}
}

// The chat agent adds a follow-on goal only with the person's words, never
// to a draft, and within the caps.
func TestChatAddGoal(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg := e.config(nil)
	c := &Chat{DB: e.chatDB(), Config: cfg}
	e.chatRun("chat-run")
	add := func(input string) (string, bool) {
		return call(t, find(c.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "chat-run"}), "add_goal"), input)
	}
	draft, err := CreateDraft(ctx, e.db, "map the repo", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := add(`{"session_id":"` + draft.ID + `","goal":"then find X","person_said":"then find X"}`); !isErr || !strings.Contains(out, "is a draft") {
		t.Fatalf("draft: %s", out)
	}
	sess, err := CreateSession(ctx, e.db, "map the repo", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := add(`{"session_id":"` + sess.ID + `","goal":"then find X"}`); !isErr || !strings.Contains(out, "person_said") {
		t.Fatalf("no person_said: %s", out)
	}
	out, isErr := add(`{"session_id":"` + sess.ID + `","goal":"then find X","person_said":"now find where X is handled"}`)
	if isErr || !strings.Contains(out, "Goal 2 added") || !strings.Contains(out, "runs only when the person runs it") {
		t.Fatalf("add: %s", out)
	}
	gs, _ := e.db.SessionGoals(ctx, sess.ID)
	if len(gs) != 2 || gs[1].AddedBy != ChatBy("chat-run") || gs[1].PersonSaid != "now find where X is handled" || gs[1].State != store.GoalWaiting {
		t.Fatalf("goals %+v", gs)
	}
	for i := 0; i < store.MaxUnrunGoals-1; i++ {
		if _, isErr := add(`{"session_id":"` + sess.ID + `","goal":"more","person_said":"more"}`); isErr {
			t.Fatalf("add %d refused", i)
		}
	}
	if out, isErr := add(`{"session_id":"` + sess.ID + `","goal":"one too many","person_said":"more"}`); !isErr || !strings.Contains(out, "refused") {
		t.Fatalf("cap: %s", out)
	}
	if !strings.Contains(ChatSystem(), "prefer add_goal") {
		t.Fatal("the chat prompt does not prefer a follow-on goal")
	}
}
