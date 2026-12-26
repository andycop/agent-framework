package board

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// rejectingReviewer rejects every answer with a numbered reason and
// records the first message of each of its runs.
func rejectingReviewer(firsts *[]string, mu *sync.Mutex) script {
	return func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("done")
		}
		mu.Lock()
		*firsts = append(*firsts, first)
		k := len(*firsts)
		mu.Unlock()
		return tools_(tc{"reject_goal", fmt.Sprintf(`{"reason":"reason %d: the file is not where the answer says"}`, k)})
	}
}

// The reviewer's rejections are bounded (three by default): then the
// session ends as not_approved, and each review after the first is shown
// the reviewer's own earlier verdicts.
func TestReviewRejectionsAreBounded(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker, reviewer: rejectingReviewer(&firsts, &mu)}
	res, _ := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers = 1
		c.GoalDecider = DeciderReviewer
	}), nil)
	if res.Outcome != OutcomeNotApproved || len(firsts) != DefaultMaxRejections || res.Answer != "" {
		t.Fatalf("result %+v after %d reviews", res, len(firsts))
	}
	if !strings.Contains(res.Detail, "rejected the planner's answer 3 times") || !strings.Contains(res.Detail, "reason 3") {
		t.Fatalf("detail %q", res.Detail)
	}
	if strings.Contains(firsts[0], "YOUR EARLIER VERDICTS") {
		t.Fatalf("first review shown earlier verdicts:\n%s", firsts[0])
	}
	last := firsts[2]
	if !strings.Contains(last, "YOUR EARLIER VERDICTS") || !strings.Contains(last, "1. rejected: reason 1") ||
		!strings.Contains(last, "2. rejected: reason 2") {
		t.Fatalf("third review was not shown its earlier verdicts:\n%s", last)
	}
}

// Under hold, the limit puts the choice to the person with the reviewer's
// last reason and the planner's answer: one more round, then accepting
// the answer.
func TestReviewLimitUnderHoldAsksThePerson(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker, reviewer: rejectingReviewer(&firsts, &mu)}
	var d1, d2 store.Decision
	res, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers = 1
		c.GoalDecider = DeciderReviewer
		c.Limits.MaxRejections = 2
		c.Escalation.Unanswered = UnansweredHold
	}), func(id string) {
		ctx := context.Background()
		d1 = whenAsked(t, e.db, id, 1)
		if _, err := e.db.AnswerDecision(ctx, id, d1.ID, OptionOneMoreRound, "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
		d2 = whenAsked(t, e.db, id, 2)
		if _, err := e.db.AnswerDecision(ctx, id, d2.ID, OptionAcceptAnswer, "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if d1.Kind != KindReviewLimit || !d1.Held() || d1.Default != OptionEndNotApproved ||
		!strings.Contains(d1.Question, "rejected the planner's answer 2 times") || !strings.Contains(d1.Question, "reason 2") ||
		!strings.Contains(d1.Context, "7 ERROR lines in api.log") {
		t.Fatalf("first decision %+v", d1)
	}
	if !strings.Contains(d2.Question, "3 times") || !strings.Contains(d2.Question, "reason 3") {
		t.Fatalf("second decision %+v", d2)
	}
	if res.Outcome != OutcomeGoalMet || res.Answer != "7 ERROR lines in api.log" || len(firsts) != 3 ||
		!strings.Contains(res.Detail, "Andy accepted it") {
		evs, _ := e.db.SessionEvents(context.Background(), sess.ID, 0, 0)
		var lines []string
		for _, ev := range evs {
			lines = append(lines, ev.Agent+" "+ev.Type+" "+clipText(ev.DataJSON, 160))
		}
		t.Fatalf("result %+v after %d reviews; events:\n%s", res, len(firsts), strings.Join(lines, "\n"))
	}
	// (Parked or not depends on how fast the answers come.)
	if types := e.eventTypes(t, sess.ID); count(types, store.EventDecisionAnswered) != 2 {
		t.Fatalf("events %v", types)
	}
	if st, err := LoadStatus(context.Background(), e.db, sess.ID, 5); err != nil || st.Answer != "7 ERROR lines in api.log" {
		t.Fatalf("status answer %q (%v)", st.Answer, err)
	}
}

// Under hold, ending it is the person's other choice.
func TestReviewLimitUnderHoldCanEndNotApproved(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker, reviewer: rejectingReviewer(&firsts, &mu)}
	res, _ := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers = 1
		c.GoalDecider = DeciderReviewer
		c.Limits.MaxRejections = 1
		c.Escalation.Unanswered = UnansweredHold
	}), func(id string) {
		d := whenAsked(t, e.db, id, 1)
		if _, err := e.db.AnswerDecision(context.Background(), id, d.ID, OptionEndNotApproved, "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeNotApproved || len(firsts) != 1 || res.Answer != "" {
		t.Fatalf("result %+v after %d reviews", res, len(firsts))
	}
}

// An approved answer that says the goal could not be answered is recorded
// as no_answer, not goal_met: when the reviewer says so, and when the
// planner decides the goal and says so.
func TestAnswerThatCannotAnswerIsNoAnswer(t *testing.T) {
	notFoundPlanner := func(first string, n int, req llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case total == 0:
			return addTasks("look")
		case open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"physics.py was not found","answered":false}`})
		}
		return text("waiting")
	}
	t.Run("reviewer", func(t *testing.T) {
		e := newEnv(t)
		f := &fake{planner: plannerPlanThenFinish("look"), worker: diligentWorker}
		f.reviewer = func(first string, n int, _ llm.CompletionRequest) turn {
			if n == 0 {
				return tools_(tc{"approve_goal", `{"reason":"the file does not exist; the answer says so","answers_goal":false}`})
			}
			return text("done")
		}
		res, sess := e.runFast(t, f, "find physics.py", e.config(func(c *Config) { c.Workers = 1; c.GoalDecider = DeciderReviewer }), nil)
		if res.Outcome != OutcomeNoAnswer || res.Answer == "" {
			t.Fatalf("result %+v", res)
		}
		if st, err := LoadStatus(context.Background(), e.db, sess.ID, 5); err != nil || st.Answer != res.Answer {
			t.Fatalf("status answer %q (%v)", st.Answer, err)
		}
	})
	t.Run("planner says so, reviewer agrees", func(t *testing.T) {
		e := newEnv(t)
		f := &fake{planner: notFoundPlanner, worker: diligentWorker}
		f.reviewer = func(first string, n int, _ llm.CompletionRequest) turn {
			if n == 0 {
				return tools_(tc{"approve_goal", `{"reason":"supported"}`})
			}
			return text("done")
		}
		res, _ := e.runFast(t, f, "find physics.py", e.config(func(c *Config) { c.Workers = 1; c.GoalDecider = DeciderReviewer }), nil)
		if res.Outcome != OutcomeNoAnswer {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("reviewer overrules the planner", func(t *testing.T) {
		e := newEnv(t)
		f := &fake{planner: notFoundPlanner, worker: diligentWorker}
		f.reviewer = func(first string, n int, _ llm.CompletionRequest) turn {
			if n == 0 {
				return tools_(tc{"approve_goal", `{"reason":"the answer does answer it","answers_goal":true}`})
			}
			return text("done")
		}
		res, _ := e.runFast(t, f, "find physics.py", e.config(func(c *Config) { c.Workers = 1; c.GoalDecider = DeciderReviewer }), nil)
		if res.Outcome != OutcomeGoalMet {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("planner decides", func(t *testing.T) {
		e := newEnv(t)
		f := &fake{planner: notFoundPlanner, worker: diligentWorker}
		res, _ := e.runFast(t, f, "find physics.py", e.config(func(c *Config) { c.Workers = 1; c.GoalDecider = DeciderPlanner }), nil)
		if res.Outcome != OutcomeNoAnswer || res.Answer != "physics.py was not found" {
			t.Fatalf("result %+v", res)
		}
	})
}
