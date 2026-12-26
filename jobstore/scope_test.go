package jobstore_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

func openDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// world is a database with two unrelated sessions, each with a runner's run
// and a claimed task, a run in a group, and a chat.
func world(t *testing.T) (*store.DB, string) {
	t.Helper()
	ctx := context.Background()
	db, path := openDB(t)
	a := store.Actor{Agent: "test"}
	must(t, db.CreateRun(ctx, store.Run{ID: "R1", StartedAt: at(1), Task: "secret of R1"}))
	must(t, db.CreateGroup(ctx, store.Group{ID: "G1", CreatedAt: at(1), ParentRunID: "R1", ForkStep: 1}))
	must(t, db.CreateRun(ctx, store.Run{ID: "C1", StartedAt: at(1), RunLinks: store.RunLinks{AgentRole: "chat"}}))
	for _, id := range []string{"S1", "S2"} {
		must(t, db.CreateSession(ctx, store.Session{ID: id, Goal: "goal of " + id, StartedAt: at(1), ConfigJSON: `{"root":"/c/p","web":{"sites":["example.org"]},"box":{"enabled":true}}`}, a))
		must(t, db.StartSession(ctx, id, nil, a))
		must(t, db.CreateRun(ctx, store.Run{ID: "run-" + id, StartedAt: time.Now(), RunLinks: store.RunLinks{SessionID: id, AgentRole: "worker", AgentName: "worker-1"}}))
		for range 2 {
			_, err := db.AddTask(ctx, store.Task{SessionID: id, Title: "t"}, 0, a)
			must(t, err)
		}
		_, _, err := db.ClaimNextTask(ctx, id, "worker-1", store.Actor{RunID: "run-" + id, Agent: "worker-1"})
		must(t, err)
		_, err = db.AskDecision(ctx, store.Decision{SessionID: id, Kind: "planner_question", Question: "q", Options: []string{"a", "b"}, Default: "a"}, "", a)
		must(t, err)
		_, err = db.AskSite(ctx, store.Decision{SessionID: id}, store.SiteAsk{Site: "docs.test", Why: "for the manual", Evidence: "https://example.org/"}, "", a)
		must(t, err)
	}
	return db, path
}

// Every request a job may not make is refused, says so, is logged, and
// changes nothing.
func TestRefusals(t *testing.T) {
	db, path := world(t)
	ctx := context.Background()
	var mu sync.Mutex
	var logged []string
	open := func(sc *jobstore.Scope) store.JobStore {
		c, _ := jobtest.ConnectConn(t, db, sc, func(f string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(f, args...))
		})
		return c
	}
	run := open(jobstore.RunScope("job run"))
	fork := open(jobstore.ForkScope("job fork", "R1", ""))
	chat := open(jobstore.ChatScope("job chat", "C1"))
	start := open(jobstore.StartScope("job start", "S1"))
	runner := open(jobstore.RunnerScope("job runner", "S1").Running())
	me, other := store.Actor{Agent: "worker-1", RunID: "run-S1"}, store.Actor{Agent: "worker-1", RunID: "run-S2"}
	must(t, chat.CreateRunWith(ctx, store.Run{ID: "C2", RunLinks: store.RunLinks{ParentRunID: "C1"}}, store.Provenance{}))
	before := dump(t, path)

	e1 := func(_ any, err error) error { return err }
	e2 := func(_ web.Page, _ bool, err error) error { return err }
	n := 0
	for name, err := range map[string]error{
		// Another job's run.
		"finish another's run":        run.FinishRun(ctx, "R1", time.Now(), "completed", "", "forged"),
		"rows in another's run":       run.AppendRows(ctx, ledger.Row{RunID: "R1", ID: "r0"}),
		"call in another's run":       run.RecordCall(ctx, store.Call{RunID: "R1", Step: 1}),
		"decisions in another's run":  run.RecordDecisions(ctx, "R1", 1, []policy.Decision{{RowID: "r0"}}),
		"aux call in another's run":   run.RecordAuxCall(ctx, store.AuxCall{RunID: "R1"}),
		"gate line in another's run":  run.RecordGateDecision(ctx, store.GateDecision{RunID: "R1"}),
		"config of another's run":     run.MergeRunConfig(ctx, "R1", map[string]any{"x": 1}),
		"served model of another's":   run.SetServedModel(ctx, "R1", []string{"x"}),
		"fork writes its parent":      fork.MergeRunConfig(ctx, "R1", map[string]any{"x": 1}),
		"chat writes an earlier turn": chat.FinishRun(ctx, "C1", time.Now(), "completed", "", "forged"),
		"runner writes another's run": runner.FinishRun(ctx, "run-S2", time.Now(), "completed", "", "forged"),
		"run posing as a board run":   run.CreateRunWith(ctx, store.Run{ID: "X1", RunLinks: store.RunLinks{SessionID: "S1"}}, store.Provenance{}),
		"run in another's group":      run.CreateRunWith(ctx, store.Run{ID: "X2", RunLinks: store.RunLinks{GroupID: "G1"}}, store.Provenance{}),
		"run under another's run":     run.CreateRunWith(ctx, store.Run{ID: "X3", RunLinks: store.RunLinks{ParentRunID: "R1"}}, store.Provenance{}),
		"run under one that is not":   run.CreateRunWith(ctx, store.Run{ID: "X6", RunLinks: store.RunLinks{ParentRunID: "nope"}}, store.Provenance{}),
		"run posing as a chat":        run.CreateRunWith(ctx, store.Run{ID: "X7", RunLinks: store.RunLinks{AgentRole: "chat"}}, store.Provenance{}),
		"a run with a long id":        run.CreateRunWith(ctx, store.Run{ID: strings.Repeat("x", 300)}, store.Provenance{}),
		"a session, not a draft":      chat.CreateSession(ctx, store.Session{ID: "S3", Goal: "g"}, store.Actor{}),
		"a draft in a group":          chat.CreateSession(ctx, store.Session{ID: "S3", Goal: "g", Draft: true, GroupID: "G1"}, store.Actor{}),
		"runner's run elsewhere":      runner.CreateRunWith(ctx, store.Run{ID: "X4", RunLinks: store.RunLinks{SessionID: "S2"}}, store.Provenance{}),
		"runner's run in no session":  runner.CreateRunWith(ctx, store.Run{ID: "X5"}, store.Provenance{}),
		"edit in another's group":     fork.RecordGroupEdit(ctx, store.GroupEdit{GroupID: "G1", SHA256: "a"}),
		"group under another's run":   fork.CreateGroup(ctx, store.Group{ID: "G2", ParentRunID: "C1"}),
		// Another session's board.
		"complete another's task":         e1(runner.CompleteTask(ctx, "S2", "T1", "worker-1", store.TaskDone, "x", nil, me)),
		"release another's task":          e1(runner.ReleaseTask(ctx, "S2", "T1", "worker-1", "x", me)),
		"drop another's task":             e1(runner.DropTask(ctx, "S2", "T1", "x", me)),
		"renew a task's calls elsewhere":  e1(runner.RenewTaskCalls(ctx, "S2", "T1", me)),
		"renew as another's run":          e1(runner.RenewTaskCalls(ctx, "S1", "T1", other)),
		"chat renews a task's calls":      e1(chat.RenewTaskCalls(ctx, "S1", "T1", store.Actor{})),
		"a task's calls elsewhere":        runner.SetTaskCallsUsed(ctx, "S2", "T1", 5),
		"chat sets a task's calls":        chat.SetTaskCallsUsed(ctx, "S1", "T1", 5),
		"start sets a task's calls":       start.SetTaskCallsUsed(ctx, "S1", "T1", 5),
		"count another session's calls":   e1(runner.GoalCalls(ctx, "S2", 0)),
		"run counts a session's calls":    e1(run.GoalCalls(ctx, "S1", 0)),
		"event of a fresh share of calls": e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventTaskCallsRenewed})),
		"add a task elsewhere":            e1(runner.AddTask(ctx, store.Task{SessionID: "S2", Title: "x"}, 0, me)),
		"post a finding elsewhere":        e1(runner.PostFinding(ctx, store.Finding{SessionID: "S2", Text: "x"}, me)),
		"report elsewhere":                e1(runner.AddReport(ctx, store.Report{SessionID: "S2", Text: "x"}, me)),
		"assess elsewhere":                e1(runner.AddAssessment(ctx, store.Assessment{Subject: store.Subject{Kind: store.SubjectSession, SessionID: "S2"}, AuthorKind: store.AuthorReviewer, Body: "x"})),
		"assess as the person":            e1(runner.AddAssessment(ctx, store.Assessment{Subject: store.Subject{Kind: store.SubjectSession, SessionID: "S1"}, AuthorKind: store.AuthorPerson, Body: "x"})),
		"end another session":             e1(runner.EndSession(ctx, "S2", "goal_met", "", me)),
		"finish another session":          start.FinishSession(ctx, "S2", "error", "", store.Actor{Agent: "x"}),
		"run another draft":               start.RunDraft(ctx, "S2", "x", store.Actor{Agent: "x"}),
		"agent state elsewhere":           runner.SetAgentCall(ctx, "S2", "worker-1", "", "x"),
		"replacement task elsewhere": func() error {
			_, _, err := runner.InvalidateTask(ctx, "S1", "T1", "r", "b", &store.Task{SessionID: "S2", Title: "x"}, 0, me)
			return err
		}(),
		// Forged events and names.
		"event in another session":      e1(runner.AppendEvent(ctx, store.Event{SessionID: "S2", Type: "runner_note"})),
		"event in no session":           e1(runner.AppendEvent(ctx, store.Event{Type: "runner_note"})),
		"event as another's run":        e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "run-S2", Type: "runner_note"})),
		"event of an answer":            e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventDecisionAnswered})),
		"event of a stop":               e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventStopRequested})),
		"task as another's run":         e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x"}, 0, other)),
		"new session, others' event":    chat.CreateSession(ctx, store.Session{ID: "S3", Draft: true}, store.Actor{}, store.Event{SessionID: "S1", Type: "goal_posted"}),
		"new session, others' run":      chat.CreateSession(ctx, store.Session{ID: "S3", Draft: true}, store.Actor{}, store.Event{RunID: "R1", Type: "goal_posted"}),
		"runner answers for the person": e1(runner.AnswerDecision(ctx, "S1", "D1", "a", "", "Andy", me)),
		"runner directs itself":         e1(runner.PostDirection(ctx, store.Direction{SessionID: "S1", To: "session", Text: "x", By: "Andy"}, me)),
		"runner adds a goal":            e1(runner.AddGoal(ctx, "S1", "x", "Andy", "", me)),
		"run touches a board":           e1(run.AddTask(ctx, store.Task{SessionID: "S1", Title: "x"}, 0, store.Actor{})),
		"chat completes a task":         e1(chat.CompleteTask(ctx, "S1", "T1", "worker-1", store.TaskDone, "x", nil, store.Actor{})),
		// Websites: only for its own session, in its agents' names, and never
		// with an answer or a record of its own making.
		"fetch for another session":       e1(runner.StartWebFetch(ctx, "S2", "", "https://example.org/", me)),
		"fetch as another's run":          e1(runner.StartWebFetch(ctx, "S1", "", "https://example.org/", other)),
		"fetch in nobody's name":          e1(runner.StartWebFetch(ctx, "S1", "", "https://example.org/", store.Actor{})),
		"fetch in the runner's name":      e1(runner.StartWebFetch(ctx, "S1", "", "https://example.org/", store.Actor{Agent: "runner"})),
		"run fetches":                     e1(run.StartWebFetch(ctx, "S1", "", "https://example.org/", store.Actor{})),
		"chat fetches":                    e1(chat.StartWebFetch(ctx, "S1", "", "https://example.org/", store.Actor{})),
		"fork fetches":                    e1(fork.StartWebFetch(ctx, "S1", "", "https://example.org/", store.Actor{})),
		"lookup for another session":      e1(runner.StartLookup(ctx, "S2", "", []string{"example.org"}, nil, me)),
		"lookup as another's run":         e1(runner.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, other)),
		"lookup in nobody's name":         e1(runner.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, store.Actor{})),
		"lookup in the runner's name":     e1(runner.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, store.Actor{Agent: "runner"})),
		"run lookups":                     e1(run.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, store.Actor{})),
		"chat lookups":                    e1(chat.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, store.Actor{})),
		"fork lookups":                    e1(fork.StartLookup(ctx, "S1", "", []string{"example.org"}, nil, store.Actor{})),
		"host check for another session":  e1(runner.StartHostCheck(ctx, "S2", "", []string{"example.org"}, me)),
		"host check as another's run":     e1(runner.StartHostCheck(ctx, "S1", "", []string{"example.org"}, other)),
		"host check in nobody's name":     e1(runner.StartHostCheck(ctx, "S1", "", []string{"example.org"}, store.Actor{})),
		"host check in the runner's name": e1(runner.StartHostCheck(ctx, "S1", "", []string{"example.org"}, store.Actor{Agent: "runner"})),
		"run host checks":                 e1(run.StartHostCheck(ctx, "S1", "", []string{"example.org"}, store.Actor{})),
		"chat host checks":                e1(chat.StartHostCheck(ctx, "S1", "", []string{"example.org"}, store.Actor{})),
		"fork host checks":                e1(fork.StartHostCheck(ctx, "S1", "", []string{"example.org"}, store.Actor{})),
		"another session's lookup":        func() error { _, _, err := runner.LookupResult(ctx, "S2", "L1"); return err }(),
		"another session's check":         func() error { _, _, err := runner.HostCheckResult(ctx, "S2", "H1"); return err }(),
		"another session's allowance":     e1(runner.WebAllowance(ctx, "S2")),
		"another session's sites":         e1(runner.SessionSites(ctx, "S2")),
		"event of a site closed":          e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSiteClosed})),
		"event of a site opened again":    e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSiteReopened})),
		"event of a site needed":          e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSiteNeeded})),
		"event of a needs seen":           e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSiteSeen})),
		"event of a lookup":               e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventNameLookup})),
		"event of a host check":           e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventHostCheck})),
		"another session's page":          e2(runner.WebFetchResult(ctx, "S2", "W1")),
		"ask for a site elsewhere":        e1(runner.AskSite(ctx, store.Decision{SessionID: "S2"}, store.SiteAsk{Site: "example.org", Why: "x", Evidence: "y"}, "", me)),
		"chat asks for a site":            e1(chat.AskSite(ctx, store.Decision{SessionID: "S1"}, store.SiteAsk{Site: "example.org", Why: "x", Evidence: "y"}, "", store.Actor{})),
		// Commands: the same.
		"command in another session":        e1(runner.StartCommand(ctx, "S2", "", "ls", 0, me)),
		"command as another's run":          e1(runner.StartCommand(ctx, "S1", "", "ls", 0, other)),
		"command in nobody's name":          e1(runner.StartCommand(ctx, "S1", "", "ls", 0, store.Actor{})),
		"command in the runner's name":      e1(runner.StartCommand(ctx, "S1", "", "ls", 0, store.Actor{Agent: "runner"})),
		"run runs a command":                e1(run.StartCommand(ctx, "S1", "", "ls", 0, store.Actor{})),
		"chat runs a command":               e1(chat.StartCommand(ctx, "S1", "", "ls", 0, store.Actor{})),
		"fork runs a command":               e1(fork.StartCommand(ctx, "S1", "", "ls", 0, store.Actor{})),
		"too long a command":                e1(runner.StartCommand(ctx, "S1", "", strings.Repeat("x", 17<<10), 0, me)),
		"another session's command":         func() error { _, _, err := runner.CommandResult(ctx, "S2", "C1"); return err }(),
		"end another session's commands":    runner.EndCommands(ctx, "S2", "", me),
		"event of a command":                e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventCommand})),
		"event of a fetch":                  e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventWebFetch})),
		"event of a connection":             e1(runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventWebConnection})),
		"chat allows a site for the person": e1(chat.AnswerDecision(ctx, "S1", "D2", store.SiteAllow, "", "Andy", store.Actor{})),
		// Reading outside its reach.
		"read another's run":        e1(fork.Rows(ctx, "C1")),
		"run reads a run":           e1(run.GetRun(ctx, "R1")),
		"chat reads a run":          e1(chat.Rows(ctx, "R1")),
		"chat reads a board run":    e1(chat.FindRun(ctx, "run-S1")),
		"chat lists others' events": e1(chat.RunEvents(ctx, "run-S1", 0)),
		"runner reads a run":        e1(runner.Rows(ctx, "run-S1")),
		"runner reads another":      e1(runner.GetBoard(ctx, "S2")),
		"runner reads events":       e1(runner.SessionEvents(ctx, "S2", 0, 0)),
		"start reads another":       e1(start.GetSession(ctx, "S2")),
		"start reads a board":       e1(start.GetBoard(ctx, "S1")),
		"fork reads a session":      e1(fork.GetSession(ctx, "S1")),
		"fork reads a group":        e1(fork.GetGroup(ctx, "G1")),
		"run reads a session":       e1(run.GetSession(ctx, "S1")),
	} {
		n++
		if !errors.Is(err, jobstore.ErrRefused) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
	diff(t, "after the refusals", before, dump(t, path))
	mu.Lock()
	lines := slices.Clone(logged)
	mu.Unlock()
	if all := strings.Join(lines, "\n"); !strings.Contains(all, `job runner (session runner of S1): CompleteTask: refused by the server: session "S2" is not this job's`) {
		t.Errorf("log:\n%s", all)
	}
	// Each channel logs each of them, up to 20, and then one line more.
	per := map[string]int{}
	for _, l := range lines {
		per[strings.Fields(l)[3]]++
	}
	if per["runner"] != 21 || per["start"] == 0 || per["start"] > 20 || per["chat"] == 0 || len(lines) >= n {
		t.Errorf("%d refusals, lines by job: %v", n, per)
	}
	// The same channels still work.
	if _, err := runner.CompleteTask(ctx, "S1", "T1", "worker-1", store.TaskDone, "ok", nil, me); err != nil {
		t.Errorf("after the refusals: %v", err)
	}
	// A refusal of the person's stands, whatever a chat says.
	_, err := db.AnswerDecision(ctx, "S1", "D2", store.SiteRefuse, "", "Andy", store.Actor{Agent: "person"})
	must(t, err)
	if _, err := chat.AnswerDecision(ctx, "S1", "D2", store.SiteAllow, "", "Andy", store.Actor{}); !errors.Is(err, jobstore.ErrRefused) {
		t.Errorf("a chat takes back a refusal: %v", err)
	}
	// A fork of a board run reads that run's session, and only that one.
	fb := open(jobstore.ForkScope("job fork", "run-S1", ""))
	if s, err := fb.GetSession(ctx, "S1"); err != nil || s.Goal != "goal of S1" {
		t.Errorf("the parent's session: %+v %v", s, err)
	}
	if _, err := fb.GetSession(ctx, "S2"); !errors.Is(err, jobstore.ErrRefused) {
		t.Errorf("another session: %v", err)
	}
	// Joining a group is for the one it was asked to join.
	fj := open(jobstore.ForkScope("job fork", "R1", "G1"))
	must(t, fj.CreateRunWith(ctx, store.Run{ID: "F1", RunLinks: store.RunLinks{ParentRunID: "R1", ForkStep: 1, GroupID: "G1"}}, store.Provenance{}))
}

// Many callers at once on one channel each get their own answer, and no two
// workers claim the same task.
func TestConcurrentRequests(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	a := store.Actor{Agent: "runner"}
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, a))
	c := jobtest.Connect(t, db, jobstore.RunnerScope("job", "S1").Running())
	const tasks, workers = 60, 12
	var wg sync.WaitGroup
	for i := range tasks {
		wg.Go(func() {
			title := fmt.Sprintf("task %d %s", i, strings.Repeat("x", i*997))
			got, err := c.AddTask(ctx, store.Task{SessionID: "S1", Title: "t", Detail: title}, 0, a)
			if err != nil || got.Detail != title {
				t.Errorf("task %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	var mu sync.Mutex
	seen := map[string]string{}
	for i := range workers {
		wg.Go(func() {
			name := fmt.Sprintf("worker-%d", i+1)
			for {
				task, ok, err := c.ClaimNextTask(ctx, "S1", name, store.Actor{Agent: name})
				if err != nil {
					t.Error(err)
					return
				}
				if !ok {
					return
				}
				mu.Lock()
				if who := seen[task.ID]; who != "" {
					t.Errorf("%s claimed by %s and %s", task.ID, who, name)
				}
				seen[task.ID] = name
				mu.Unlock()
				if _, err := c.AppendEvent(ctx, store.Event{SessionID: "S1", Agent: name, Type: store.EventRunnerHeartbeat}); err != nil {
					t.Error(err)
				}
				if _, err := c.CompleteTask(ctx, "S1", task.ID, name, store.TaskDone, name, nil, store.Actor{Agent: name}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if len(seen) != tasks {
		t.Errorf("%d tasks claimed, want %d", len(seen), tasks)
	}
}

// Two runners of one session on two channels cannot claim one task twice:
// the claim is one operation on the server.
func TestClaimsAcrossChannels(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	for range 40 {
		_, err := db.AddTask(ctx, store.Task{SessionID: "S1", Title: "t"}, 0, store.Actor{})
		must(t, err)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for i := range 4 {
		c := jobtest.Connect(t, db, jobstore.RunnerScope("job", "S1").Running())
		wg.Go(func() {
			for {
				task, ok, err := c.ClaimNextTask(ctx, "S1", fmt.Sprintf("worker-%d", i+1), store.Actor{})
				if err != nil || !ok {
					if err != nil {
						t.Error(err)
					}
					return
				}
				mu.Lock()
				if seen[task.ID] {
					t.Errorf("%s claimed twice", task.ID)
				}
				seen[task.ID] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != 40 {
		t.Errorf("%d claimed", len(seen))
	}
}

// When the server goes, calls fail at once with one clear error, and the
// client says so to whoever waits; when the job closes, it does not.
func TestServerGone(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	c, server := jobtest.ConnectConn(t, db, jobstore.RunScope("job"), t.Logf)
	must(t, c.CreateRunWith(ctx, store.Run{ID: "R1", StartedAt: at(1)}, store.Provenance{}))
	server.Close()
	select {
	case <-c.Gone():
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not notice")
	}
	for range 3 {
		if err := c.FinishRun(ctx, "R1", time.Now(), "completed", "", ""); !errors.Is(err, jobstore.ErrServerGone) {
			t.Fatalf("after the server went: %v", err)
		}
	}
	c2 := jobtest.Connect(t, db, jobstore.RunScope("job"))
	must(t, c2.Close())
	if err := c2.FinishRun(ctx, "R1", time.Now(), "completed", "", ""); err == nil {
		t.Error("a call after Close worked")
	}
	select {
	case <-c2.Gone():
		t.Error("closing the channel looks like a lost server")
	default:
	}
	// A context already done sends nothing.
	c3 := jobtest.Connect(t, db, jobstore.RunScope("job"))
	done, cancel := context.WithCancel(ctx)
	cancel()
	if err := c3.CreateRunWith(done, store.Run{ID: "R9"}, store.Provenance{}); !errors.Is(err, context.Canceled) {
		t.Errorf("done context: %v", err)
	}
	if _, err := db.FindRun(ctx, "R9"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("it was sent: %v", err)
	}
}

// The request table is exactly the interface (that each entry is the store
// method of its name, with its arguments, is TestEachRequestIsItsMethod).
func TestEveryMethodHasARequest(t *testing.T) {
	want := map[string]bool{}
	for m := range reflect.TypeFor[store.JobStore]().Methods() {
		if m.Name != "Close" {
			want[m.Name] = true
		}
	}
	for _, name := range jobstore.MethodNames() {
		if !want[name] {
			t.Errorf("%s is a request but not a method", name)
		}
		delete(want, name)
	}
	for name := range want {
		t.Errorf("%s has no request", name)
	}
}
