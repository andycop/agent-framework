package board

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// postFromChat posts goal through the chat agent's post_goal (no runner
// configured) and returns the session it created.
func postFromChat(t *testing.T, e *env, c *Chat, input string) (store.Session, string) {
	t.Helper()
	if _, err := e.db.FindRun(context.Background(), "chat-run"); err != nil {
		e.chatRun("chat-run")
	}
	out, isErr := call(t, find(c.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "chat-run"}), "post_goal"), input)
	if isErr {
		return store.Session{}, out
	}
	ss, _, _ := e.db.ListSessions(context.Background(), 1, 0)
	return ss[0].Session, out
}

// runSession runs an existing session with f, under the 30s guard; a
// draft is run first, as the person would.
func (e *env) runSession(t *testing.T, f *fake, id string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if sess, err := e.db.GetSession(ctx, id); err == nil && sess.Draft {
		if err := RunDraft(ctx, e.db, id, "person (test)", store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := (&Runner{DB: e.runnerDB(id), Factory: e.factory(f), StopPoll: 20 * time.Millisecond}).Run(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("session hit the 30s test guard: %+v", res)
	}
	return res
}

// checkingReviewer gives a verdict on every criterion of its checklist,
// then approves (or, for the first reject runs, rejects).
func checkingReviewer(criteria int, reject int, runs *atomic.Int32) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		if n == 0 {
			runs.Add(1)
			var calls []tc
			for i := 1; i <= criteria; i++ {
				calls = append(calls, tc{"check_criterion", `{"criterion":` + string(rune('0'+i)) + `,"verdict":"met","evidence":"seen on the board"}`})
			}
			return tools_(calls...)
		}
		if n == 1 {
			if int(runs.Load()) <= reject {
				return tools_(tc{"reject_goal", `{"reason":"the count is not cited"}`})
			}
			return tools_(tc{"approve_goal", `{"reason":"meets the criteria"}`})
		}
		return text("done")
	}
}

func chatFor(t *testing.T, e *env, mod func(*Config), fixed bool) *Chat {
	cfg, err := e.config(mod).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return &Chat{DB: e.chatDB(), Config: cfg, ReviewFixed: fixed, Limits: ChatLimits{MaxGoalsPerTurn: 20, MaxRunningSessions: 20, MaxSessions: 20}}
}

// Success criteria set in the chat are checked by a reviewer by default:
// one verdict per criterion, recorded as assessments.
func TestChatCriteriaAreCheckedByDefault(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	c := chatFor(t, e, func(c *Config) { c.Workers = 1 }, false)
	sess, out := postFromChat(t, e, c, `{"goal":"count errors","success_criteria":["names the count","cites the file"]}`)
	if !strings.Contains(out, "a reviewer checks the final answer against them") {
		t.Fatalf("post = %s", out)
	}
	cfg, _ := ParseConfig(sess.ConfigJSON)
	b, _ := LoadBrief(ctx, e.db, sess)
	if cfg.GoalDecider != DeciderReviewer || !b.Review {
		t.Fatalf("decider %s, brief review %v", cfg.GoalDecider, b.Review)
	}
	var runs atomic.Int32
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker, reviewer: checkingReviewer(2, 0, &runs)}
	res := e.runSession(t, f, sess.ID)
	if res.Outcome != OutcomeGoalMet || runs.Load() != 1 {
		t.Fatalf("result %+v, reviewer runs %d", res, runs.Load())
	}
	as, _ := e.db.Assessments(ctx, store.AssessmentQuery{SessionID: sess.ID})
	if len(as) != 2 || as[0].Label != "criterion 1: met" || as[1].Label != "criterion 2: met" {
		t.Fatalf("assessments %+v", as)
	}
	// Without criteria the default leaves the planner to decide.
	sess2, _ := postFromChat(t, e, c, `{"goal":"list the files"}`)
	if cfg2, _ := ParseConfig(sess2.ConfigJSON); cfg2.GoalDecider != DeciderPlanner {
		t.Fatalf("no criteria: decider %s", cfg2.GoalDecider)
	}
	// The chat agent may turn the review on, never off.
	sess3, _ := postFromChat(t, e, c, `{"goal":"list the files","review":true}`)
	if cfg3, _ := ParseConfig(sess3.ConfigJSON); cfg3.GoalDecider != DeciderReviewer {
		t.Fatalf("review on: decider %s", cfg3.GoalDecider)
	}
	if _, out := postFromChat(t, e, c, `{"goal":"g","success_criteria":["x"],"review":false}`); !strings.Contains(out, "only the person can turn the review off") {
		t.Fatalf("review off from the chat agent: %s", out)
	}
}

// With the review turned off by the person, no reviewer runs and the brief
// says the criteria are not checked; the chat agent cannot turn it back on.
func TestReviewOffLeavesCriteriaUnchecked(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	c := chatFor(t, e, func(c *Config) { c.Workers = 1; c.GoalDecider = DeciderPlanner }, true)
	sess, out := postFromChat(t, e, c, `{"goal":"count errors","success_criteria":["names the count"]}`)
	if !strings.Contains(out, "not checked by a reviewer") {
		t.Fatalf("post = %s", out)
	}
	b, _ := LoadBrief(ctx, e.db, sess)
	if b.Review || len(b.SuccessCriteria) != 1 {
		t.Fatalf("brief %+v", b)
	}
	var runs atomic.Int32
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker, reviewer: checkingReviewer(1, 0, &runs)}
	if res := e.runSession(t, f, sess.ID); res.Outcome != OutcomeGoalMet || runs.Load() != 0 {
		t.Fatalf("result %+v, reviewer runs %d", res, runs.Load())
	}
	if as, _ := e.db.Assessments(ctx, store.AssessmentQuery{SessionID: sess.ID}); len(as) != 0 {
		t.Fatalf("assessments %+v", as)
	}
	if _, out := postFromChat(t, e, c, `{"goal":"g","success_criteria":["x"],"review":true}`); !strings.Contains(out, "the person chose") {
		t.Fatalf("review on against the person's choice: %s", out)
	}
}

// A rejected proposal wakes the planner as before; the next review's
// verdicts are the ones shown (the latest reviewer run).
func TestRejectedProposalWakesThePlannerWithCriteria(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var sawRejection atomic.Bool
	base := plannerPlanThenFinish("count")
	f := &fake{worker: diligentWorker}
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		if strings.Contains(first, "the count is not cited") {
			sawRejection.Store(true)
		}
		return base(first, n, req)
	}
	var runs atomic.Int32
	f.reviewer = checkingReviewer(1, 1, &runs)
	res, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers = 1
		c.SuccessCriteria = []string{"names the count"}
		c.GoalDecider = DeciderReviewer
	}), nil)
	if res.Outcome != OutcomeGoalMet || runs.Load() != 2 || !sawRejection.Load() || res.PlannerWakes != 3 {
		t.Fatalf("result %+v, reviewer runs %d, planner saw the rejection %v", res, runs.Load(), sawRejection.Load())
	}
	as, _ := e.db.Assessments(ctx, store.AssessmentQuery{SessionID: sess.ID})
	if len(as) != 2 || as[0].Author == as[1].Author {
		t.Fatalf("assessments %+v", as)
	}
}
