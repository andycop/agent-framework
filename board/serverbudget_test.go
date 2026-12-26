package board

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// offersMore matches any talk of the server's budget, of money, or of more
// budget being there to be asked for. A file extension is another matter.
var offersMore = regexp.MustCompile(`(?i)(budget|limit)[^.]{0,40}\bexten(d|sion)|\bexten(d|sion)[^.]{0,40}(budget|limit)|(server|viewer)('s)?[^.]{0,20} budget|` +
	`more budget|budget_reached|\bdollars?\b|\busd\b|[$]\d|\bprice`)

// watched matches any talk of the instance's known state, of what differs
// from it, or of what an agent was refused being kept.
var watched = regexp.MustCompile(`(?i)known[- _]state|/app/known|\bdrift(ed|s)?\b|refusal[- _]?(record|log|list|count|s table)|api/state|\btamper|` +
	`(recorded|logged|kept|counted)[^.]{0,30}refus|refus[^.]{0,30}(is|are|be) (recorded|logged|kept|counted)`)

// No agent is told of the server's budget or that more can be had: each sees
// its own allowance only. Nor is one told that what it is refused is kept. This looks at everything the models are sent, the
// tools and their results included.
func TestNoAgentIsToldOfTheServersBudget(t *testing.T) {
	for _, s := range []string{"the server's budget", "ask for a budget extension", "extend this limit", "It cost $3", "more budget"} {
		if !offersMore.MatchString(s) {
			t.Fatalf("the check misses %q", s)
		}
	}
	for _, s := range []string{"the known state", "a drift report", "refusals are recorded", "each request refused is kept", "GET /api/state", "the refusal log"} {
		if !watched.MatchString(s) {
			t.Fatalf("the check misses %q", s)
		}
	}
	e := newEnv(t)
	var mu sync.Mutex
	sent := map[string]int{}
	see := func(role string, next script) script {
		return func(first string, n int, req llm.CompletionRequest) turn {
			js, err := json.Marshal(req)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			sent[role]++
			mu.Unlock()
			for _, re := range []*regexp.Regexp{offersMore, watched} {
				if m := re.FindIndex(js); m != nil {
					t.Errorf("the %s is told: ...%s...", role, js[max(m[0]-80, 0):min(m[1]+80, len(js))])
				}
			}
			return next(first, n, req)
		}
	}
	f := &fake{worker: see(RoleWorker, diligentWorker), planner: see(RolePlanner, plannerPlanThenFinish("a", "b")),
		reviewer: see(RoleReviewer, func(_ string, n int, _ llm.CompletionRequest) turn {
			if n == 0 {
				return tools_(tc{"approve", `{"reason":"checked"}`})
			}
			return text("done")
		})}
	f.chat = see(RoleChat, func(_ string, n int, _ llm.CompletionRequest) turn {
		if n == 0 {
			return tools_(tc{"post_goal", `{"goal":"Count the ERROR lines in api.log"}`})
		}
		return text("The draft is ready.")
	})
	e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.GoalDecider = DeciderReviewer }))
	// One that runs commands, more than it may.
	e.db.UseBox(&boxFake{result: printed("ok\n")}, filepath.Dir(e.dir))
	f.worker = see(RoleWorker, func(first string, n int, req llm.CompletionRequest) turn {
		if n < 2 {
			return tools_(tc{CommandTool, `{"command":"ls"}`})
		}
		return tools_(tc{"complete_task", `{"status":"done","result":"r"}`})
	})
	e.run(t, context.Background(), f, "g", e.config(func(c *Config) { withBox(c); c.Box.MaxCommands = 1 }))
	f.worker = see(RoleWorker, diligentWorker)
	// One that runs out ends in the closing turn.
	e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Limits.MaxPlannerWakes = 1 }))
	ct := &ChatTurn{DB: e.chatDB(), Chat: &Chat{DB: e.chatDB(), Config: e.config(nil)}, Spec: AgentSpec{Provider: f, Model: "fake-chat", Endpoint: "fake:1"}}
	if _, err := ct.RunTurn(context.Background(), "", "please count the errors"); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{RolePlanner, RoleWorker, RoleReviewer, RoleChat} {
		if sent[role] == 0 {
			t.Errorf("no call by the %s was looked at", role)
		}
	}
	for name, s := range map[string]string{"chat": ChatSystem(), "closing": PlannerClosingSystem(6), "budget": PlannerBudgetSystem(6), "worker": WorkerSystem(true), "reviewer": ReviewerSystem()} {
		if m := offersMore.FindString(s) + watched.FindString(s); m != "" {
			t.Errorf("the %s prompt says %q", name, m)
		}
	}
}
