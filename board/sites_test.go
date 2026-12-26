package board

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

func clock(h, m int) time.Time { return time.Date(2026, 12, 26, h, m, 0, 0, time.UTC) }

func TestSiteLines(t *testing.T) {
	s := store.SessionSites{Allowed: []string{"example.org", "crt.sh"}, PerTask: 25,
		Refused:    []store.SiteNote{{Site: "ripe.net", At: clock(10, 20), Note: "not one of ours,\nit is a 3rd party", Tasks: 4}, {Site: "x.test", At: clock(10, 21)}},
		Unanswered: []store.SiteNote{{Site: "login.test", At: clock(10, 10), Tasks: 1}},
		Closed:     []store.SiteClosure{{Host: "crt.sh", Failures: 5, Since: clock(10, 14), At: clock(10, 20)}},
		Tasks: []store.TaskSite{{TaskID: "T8", Site: "crt.sh", Requests: 25, Failed: 6, Unseen: 12}, {TaskID: "T9", Site: "example.org", Requests: 9},
			{TaskID: "T9", Site: "crt.sh", Requests: 2, Failed: 1}}}
	const head = `
WEBSITES (as they stand now):
- allowed, each with its subdomains: example.org, crt.sh
- refused by the person: ripe.net (10:20 UTC, they said: "not one of ours, it is a 3rd party", needed by 4 tasks); x.test (10:21 UTC)
- asked for, no answer yet: login.test (since 10:10 UTC, needed by 1 task)
MAYBE- closed for this session, nothing more is sent there: crt.sh (failing since 10:14 UTC)
`
	const t8 = "- task T8 and crt.sh: 6 of its 25 requests failed (12 were made by commands over https, whose answers are not seen here); it may make no more than 25; crt.sh is closed since 10:20 UTC\n"
	const t9 = "- task T9 and crt.sh: 1 of its 2 requests failed; crt.sh is closed since 10:20 UTC\n"
	const may = "- if your task needs one of those, you may add its need to the request once, with ask_site; do not expect an answer, and carry on without the site\n"
	for _, c := range []struct{ role, task, may, want string }{{RolePlanner, "", "", head + t8 + t9}, {RoleWorker, "T9", may, head + t9}, {RoleReviewer, "", may, head}} {
		if got := siteLines(s, c.role, c.task); got != strings.Replace(c.want, "MAYBE", c.may, 1) {
			t.Errorf("%s:\n%s\nwant\n%s", c.role, got, c.want)
		}
	}
	if got := siteLines(store.SessionSites{}, RolePlanner, ""); got != "" {
		t.Errorf("%q", got)
	}
	// However many there are, it stays short.
	for i := range 200 {
		n := store.SiteNote{Site: fmt.Sprintf("%d.test", i), At: clock(9, 0), Note: strings.Repeat("no ", 500)}
		s.Refused, s.Unanswered = append(s.Refused, n), append(s.Unanswered, n)
		s.Tasks = append(s.Tasks, store.TaskSite{TaskID: fmt.Sprint("T", i), Site: "crt.sh", Requests: 3, Failed: 3})
	}
	if got := siteLines(s, RolePlanner, ""); len(got) > 6000 || !strings.Contains(got, "and 187 more") {
		t.Errorf("%d characters:\n%s", len(got), got)
	}
}

// ask_site takes three fields, and says at once what came of a site that was
// asked for before.
func TestAskSiteTool(t *testing.T) {
	ctx, person := context.Background(), store.Actor{Agent: "viewer"}
	e, b, a, _ := webBoard(t, withSites("example.org"))
	ask := func(who *Agent, in string) (string, bool) { return call(t, find(b.WorkerTools(who), "ask_site"), in) }
	for in, want := range map[string]string{
		`{"site":"docs.test","evidence":"https://example.org/a"}`:                                     "why is required: one short line, what you will do with the site",
		`{"site":"docs.test","why":"read it"}`:                                                        "evidence is required: what points to this site",
		`{"site":"https://docs.test","why":"read it","evidence":"x"}`:                                 "scheme",
		`{"site":"docs.test","why":"` + strings.Repeat("x", store.MaxSiteWhy+1) + `","evidence":"x"}`: "the limit is",
	} {
		if out, isErr := ask(a, in); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: %s", in, out)
		}
	}
	const docs = `{"site":"docs.test","why":"read it","evidence":"https://example.org/a"}`
	// Allowed already: nothing is asked, and the run may still ask.
	if out, isErr := ask(a, strings.Replace(docs, "docs.test", "www.example.org", 1)); isErr || out != "www.example.org is already allowed: use it." {
		t.Errorf("%s", out)
	}
	if out, isErr := ask(a, docs); isErr || !strings.HasPrefix(out, "Recorded as decision D1: the person is asked to allow docs.test. Your task T1 is paused") {
		t.Errorf("%s", out)
	}
	if _, err := e.db.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: "more"}, 0, store.Actor{Agent: RolePlanner}); err != nil {
		t.Fatal(err)
	}
	w2 := &Agent{Role: RoleWorker, Name: "worker-2", RunID: "run-w2", TaskID: "T2"}
	if _, ok, err := b.DB.ClaimNextTask(ctx, b.SessionID, w2.Name, w2.actor()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	d, err := e.db.GetDecision(ctx, b.SessionID, "D1")
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := ask(w2, docs); isErr || !strings.HasPrefix(out, "The person was already asked for docs.test at "+web.Clock(d.CreatedAt)+" (decision D1), with no answer yet; the site is usable once they allow it. Your need has been added to the request. Do not wait for an answer: carry on without the site") {
		t.Errorf("%s", out)
	}
	if _, err := e.db.DefaultDecision(ctx, b.SessionID, "D1", time.Now().Add(time.Hour), person); err != nil {
		t.Fatal(err)
	}
	if tk, _ := e.db.GetTask(ctx, b.SessionID, "T2"); tk.Status != store.TaskClaimed {
		t.Errorf("the task of a second need is %s", tk.Status)
	}
	// Another run of the same task: it has had its say.
	w3 := &Agent{Role: RoleWorker, Name: "worker-2", RunID: "run-w3", TaskID: "T2"}
	if out, isErr := ask(w3, docs); isErr || !strings.HasPrefix(out, "The person was already asked for docs.test at ") || !strings.Contains(out, "The request has your need already, so nothing was added; do not ask for it again. Do not wait") {
		t.Errorf("%s", out)
	}
	if _, err := e.db.AnswerDecision(ctx, b.SessionID, "D1", store.SiteRefuse, "not one of ours", "Andy", person); err != nil {
		t.Fatal(err)
	}
	if out, isErr := ask(w3, docs); isErr || !strings.HasPrefix(out, "The person refused docs.test at ") || !strings.Contains(out, `They said: "not one of ours". The request has your need already`) {
		t.Errorf("%s", out)
	}
	if ds, _ := e.db.SessionDecisions(ctx, b.SessionID); len(ds) != 1 {
		t.Errorf("%d decisions", len(ds))
	}
}

// What a site that fails or is asked too much means is said with the page.
func TestFailingPages(t *testing.T) {
	_, b, a, f := webBoard(t, func(c *Config) { withSites("example.org")(c); c.Web.SiteFailures = 3 })
	fetch := find(b.WorkerTools(a), WebFetchTool)
	const page = `{"url":"https://example.org/a"}`
	f.page = web.Page{Status: 429, RetryAfter: 90}
	out, _ := call(t, fetch, page)
	wantAll(t, "429", out, "too many requests: slow down", "left alone for 90 seconds", "status 429")
	f.page = web.Page{Status: 502, Type: "text/html", Text: "Bad gateway"}
	for range 3 {
		out, _ = call(t, fetch, page)
		wantAll(t, "502", out, "A server error: the site is not working. Try once more after a long wait, then report it as down and move on.", "Bad gateway")
	}
	out, isErr := call(t, fetch, page)
	if !isErr || !strings.Contains(out, "example.org has failed 3 times in a row since ") || !strings.Contains(out, "is closed for this session") || strings.Contains(out, "ask_site") {
		t.Errorf("%s", out)
	}
	// Reading on asks for no page that was not there.
	if out, isErr = call(t, fetch, `{"url":"https://example.org/a","offset":2}`); !isErr {
		t.Errorf("%s", out)
	}
	if f.n() != 4 {
		t.Errorf("%d requests", f.n())
	}
}

// The agent reads what the proxy refused its command, whose programs do not
// show it, and that nothing runs on.
func TestCommandIsToldWhatWasRefused(t *testing.T) {
	out := showOutput(context.Background(), store.CommandOutcome{ID: "C1", Result: box.Result{ExitCode: 56, Output: "curl: (56) CONNECT tunnel failed, response 403\n", Bytes: 46},
		Blocked: []string{"crt.sh has failed 5 times in a row"}}, 0).Flatten()
	wantAll(t, "result", out, "C1: exit code 56", "\nA website was refused to it: crt.sh has failed 5 times in a row.\n", "response 403")
	_, b, a, _ := boxBoard(t, func(c *Config) { withSites("example.org")(c); c.Box.Network = true })
	wantAll(t, "tool", find(b.WorkerTools(a), CommandTool).Description(), "Background processes are stopped when the command ends")
	sys := BoxSystem(b.Config.Box, b.Config.Web.Delay, []string{"example.org"})
	wantAll(t, "system", sys, "Everything a command starts is stopped when the command ends", "try it once more after a long wait, then report it as down and move on", "slow down")
	wantAll(t, "web", WebSystem([]string{"example.org"}), "try it once more after a long wait", "slow down")
}

// Two workers need the same site: the person is asked once. The task that
// asked waits; the other adds its need and goes on without the site.
func TestTwoWorkersNeedOneSite(t *testing.T) {
	e := newEnv(t)
	e.db.UseWeb(&siteFake{page: web.Page{Status: 200, Type: "text/plain", Text: "the page"}})
	var mu sync.Mutex
	resumed := ""
	var wakes []string
	worker := func(msg string, n int, _ llm.CompletionRequest) turn {
		switch {
		case strings.Contains(msg, "QUESTIONS PUT TO THE PERSON"):
			if n == 0 {
				mu.Lock()
				resumed += msg
				mu.Unlock()
				return tools_(tc{"complete_task", `{"status":"done","result":"with it"}`})
			}
		case n == 0:
			return tools_(tc{"ask_site", `{"site":"other.test","why":"read it","evidence":"https://example.org/"}`})
		}
		return text("without it") // the final reply is the result of a task that goes on
	}
	planner := plannerPlanThenFinish("one", "two")
	f := &fake{worker: worker, planner: func(msg string, n int, req llm.CompletionRequest) turn {
		if n == 0 {
			mu.Lock()
			wakes = append(wakes, msg+"\n"+strings.Join(req.System, "\n"))
			mu.Unlock()
		}
		return planner(msg, n, req)
	}}
	cfg := e.config(func(c *Config) {
		c.SetSites([]string{"example.org"})
		c.Workers, c.Escalation.Unanswered = 2, UnansweredHold
	})
	res, sess := e.runFast(t, f, "g", cfg, func(id string) {
		for range 1000 {
			d, _ := e.db.GetDecision(context.Background(), id, "D1")
			if c, err := e.db.CountTasks(context.Background(), id); err == nil && len(d.Needs) == 1 && c.Done == 1 {
				e.db.AnswerDecision(context.Background(), id, "D1", store.SiteAllow, "only the manual", "Andy", store.Actor{Agent: "person"})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("the second task did not go on by itself")
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("%+v", res)
	}
	if ds, _ := e.db.SessionDecisions(context.Background(), sess.ID); len(ds) != 1 {
		t.Errorf("%d decisions", len(ds))
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Count(resumed, "YOUR TASK (") != 1 {
		t.Fatalf("resumed: %s", resumed)
	}
	wantAll(t, "message", resumed, "you may read other.test with web_fetch now", "the person said: only the manual", "WEBSITES (as they stand now):\n- allowed, each with its subdomains: example.org, other.test\n")
	wantAll(t, "first wake", wakes[0], "- allowed, each with its subdomains: example.org\n", "Do not give a worker a task that needs an unanswered site as its only work")
	wantAll(t, "last wake", wakes[len(wakes)-1], "example.org, other.test", "needed by 2 tasks: T")
}

// The person refuses a site, another task adds its need, and the goal ends.
// They then allow it after all and set a follow-on goal: its team reads the
// site, and the refusal is still on record.
func TestAllowedAfterTheGoalEnded(t *testing.T) {
	ctx, person := context.Background(), store.Actor{Agent: "person"}
	e := newEnv(t)
	site := &siteFake{page: web.Page{Status: 200, Type: "text/plain", Text: "the register"}}
	e.db.UseWeb(site)
	const ask = `{"site":"ripe.test","why":"look up the network","evidence":"https://example.org/ names it"}`
	var mu sync.Mutex
	var id, second, read string
	var firsts []string
	f := &fake{worker: func(msg string, n int, req llm.CompletionRequest) turn {
		done := tools_(tc{"complete_task", `{"status":"done","result":"r"}`})
		switch {
		case strings.Contains(msg, "list the request ids"): // the follow-on goal's task
			if n == 0 {
				return tools_(tc{"web_fetch", `{"url":"https://ripe.test/net"}`})
			}
			if n == 1 {
				mu.Lock()
				read = lastToolResult(req)
				mu.Unlock()
				return done
			}
			return text("ok")
		case strings.Contains(msg, "QUESTIONS PUT TO THE PERSON"):
			return done
		case n == 0 && strings.Contains(msg, "YOUR TASK (T2)"):
			for range 1000 {
				if d, err := e.db.GetDecision(ctx, id, "D1"); err == nil && d.Resolved() {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			return tools_(tc{"ask_site", ask})
		case n == 0:
			return tools_(tc{"ask_site", ask})
		case n == 1 && strings.Contains(msg, "YOUR TASK (T2)"):
			mu.Lock()
			second = lastToolResult(req)
			mu.Unlock()
			return done
		}
		return text("ok")
	}}
	follow := twoGoalPlanner(&firsts, &mu)
	plan := plannerPlanThenFinish("one", "two")
	f.planner = func(msg string, n int, req llm.CompletionRequest) turn {
		if strings.Contains(msg, "FOLLOW-ON GOAL") {
			return follow(msg, n, req)
		}
		return plan(msg, n, req)
	}
	cfg := e.config(func(c *Config) {
		c.SetSites([]string{"example.org"})
		c.Workers, c.Escalation.Unanswered = 1, UnansweredHold
	})
	res, sess := e.runFast(t, f, "g", cfg, func(sid string) {
		id = sid
		whenAsked(t, e.db, sid, 1)
		if _, err := e.db.AnswerDecision(ctx, sid, "D1", store.SiteRefuse, "it is a 3rd party", "Andy", person); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeGoalMet || site.n() != 0 {
		t.Fatalf("%+v, %d pages", res, site.n())
	}
	wantAll(t, "the second task", second, "The person refused ripe.test at ", `They said: "it is a 3rd party". Your need has been added to the request.`)
	d, err := e.db.GetDecision(ctx, sess.ID, "D1")
	if err != nil || len(d.Needs) != 1 || d.Needs[0].TaskID != "T2" || d.NewNeeds() != 1 {
		t.Fatalf("%+v %v", d, err)
	}

	if _, err := e.db.AnswerDecision(ctx, sess.ID, "D1", store.SiteAllow, "I want to see it", "Andy", person); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AddGoal(ctx, sess.ID, "use the register", "Andy", "", person); err != nil {
		t.Fatal(err)
	}
	if res, _ := e.startGoal(t, f, sess.ID); res.Outcome != OutcomeGoalMet {
		t.Fatalf("%+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	wantAll(t, "the page", read, "status 200", "the register")
	wantAll(t, "the first wake", firsts[0], "- allowed, each with its subdomains: example.org, ripe.test\n", "answered by Andy, who had answered refuse before", "needed by 2 tasks: T1, T2", "I want to see it")
	d, _ = e.db.GetDecision(ctx, sess.ID, "D1")
	if len(d.Answers) != 2 || d.Answers[0].Answer != store.SiteRefuse || d.Answers[0].Note != "it is a 3rd party" || d.Answers[1].Answer != store.SiteAllow || site.n() != 1 {
		t.Errorf("%+v, %d pages", d.Answers, site.n())
	}
}

// While a follow-on goal runs, the answer to a request of an earlier goal can
// change as well, and its planner hears of it.
func TestAnswerOfAnEarlierGoalChanges(t *testing.T) {
	ctx, person := context.Background(), store.Actor{Agent: "person"}
	e := newEnv(t)
	e.db.UseWeb(&siteFake{})
	var mu sync.Mutex
	var id string
	var wakes []string
	planner := func(msg string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		if !strings.Contains(msg, "FOLLOW-ON GOAL") {
			if wakeOf(msg) == 1 {
				return tools_(tc{"ask_site", `{"site":"ripe.test","why":"to plan","evidence":"https://example.org/"}`})
			}
			return tools_(tc{"finish_goal", `{"summary":"done"}`})
		}
		mu.Lock()
		wakes = append(wakes, msg)
		mu.Unlock()
		if wakeOf(msg) == 1 {
			if _, err := e.db.AnswerDecision(ctx, id, "D1", store.SiteAllow, "", "Andy", person); err != nil {
				t.Error(err)
			}
			return addTasks("what can be done without it")
		}
		return tools_(tc{"finish_goal", `{"summary":"done"}`})
	}
	cfg := e.config(func(c *Config) {
		c.SetSites([]string{"example.org"})
		c.Planner.Tools = append(c.Planner.Tools, WebFetchTool)
		c.Escalation.Unanswered = UnansweredHold
	})
	f := &fake{planner: planner, worker: diligentWorker}
	_, sess := e.runFast(t, f, "g", cfg, func(sid string) {
		id = sid
		whenAsked(t, e.db, sid, 1)
		e.db.AnswerDecision(ctx, sid, "D1", store.SiteRefuse, "", "Andy", person)
	})
	if _, err := e.db.AddGoal(ctx, sess.ID, "more", "Andy", "", person); err != nil {
		t.Fatal(err)
	}
	e.startGoal(t, f, sess.ID)
	mu.Lock()
	defer mu.Unlock()
	if len(wakes) < 2 {
		t.Fatalf("%d wakes", len(wakes))
	}
	wantAll(t, "before", wakes[0], "refused by the person: ripe.test")
	wantAll(t, "after", wakes[1], `Andy changed their answer on ripe.test (decision D1): "allow"`, "example.org, ripe.test\n")
}

// The person refuses a site the planner asked for, and then allows it after
// all: the planner is woken with both.
func TestPlannerHearsOfAReversal(t *testing.T) {
	e := newEnv(t)
	e.db.UseWeb(&siteFake{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	person := store.Actor{Agent: "person"}
	var id string
	var mu sync.Mutex
	var wakes []string
	planner := func(msg string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		mu.Lock()
		wakes = append(wakes, msg)
		mu.Unlock()
		switch wakeOf(msg) {
		case 1:
			return tools_(tc{"ask_site", `{"site":"other.test","why":"to plan","evidence":"https://example.org/"}`})
		case 2:
			if _, err := e.db.AnswerDecision(ctx, id, "D1", store.SiteAllow, "", "Andy", person); err != nil {
				t.Error(err)
			}
			return addTasks("what can be done without it")
		}
		return tools_(tc{"finish_goal", `{"summary":"done"}`})
	}
	cfg := e.config(func(c *Config) {
		c.SetSites([]string{"example.org"})
		c.Planner.Tools = append(c.Planner.Tools, WebFetchTool)
		c.Escalation.Unanswered = UnansweredHold
	})
	sess, err := CreateSession(ctx, e.db, "g", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	id = sess.ID
	go func() {
		whenAsked(t, e.db, id, 1)
		e.db.AnswerDecision(ctx, id, "D1", store.SiteRefuse, "not ours", "Andy", person)
	}()
	res, err := (&Runner{DB: e.runnerDB(id), Factory: e.factory(&fake{planner: planner, worker: diligentWorker})}).Run(ctx, id)
	if err != nil || res.Outcome != OutcomeGoalMet || len(wakes) < 3 {
		t.Fatalf("%+v %v, %d wakes", res, err, len(wakes))
	}
	wantAll(t, "the refusal", wakes[1], `"refuse". The person said: "not ours"`, "refused by the person: other.test")
	wantAll(t, "the reversal", wakes[2], `Andy changed their answer on other.test (decision D1): "allow"`, "- allowed, each with its subdomains: example.org, other.test\n")
}
