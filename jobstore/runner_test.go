package jobstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// What a session's runner, and the job that starts it, may write: nothing
// before the session is theirs, and after that only about their own goal and
// under their own names.

func e1[T any](_ T, err error) error { return err }

// A draft nobody ran, or a goal nobody started, is not open to the runner
// made for it: it cannot work on it, and not at all once its time is up.
func TestARunnerWritesNothingBeforeItsSessionStarts(t *testing.T) {
	ctx := context.Background()
	for _, what := range []string{"a draft", "a waiting goal"} {
		t.Run(what, func(t *testing.T) {
			db, path := openDB(t)
			must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", Draft: what == "a draft"}, store.Actor{}))
			if what != "a draft" {
				must(t, db.StartSession(ctx, "S1", nil, store.Actor{}))
				must(t, db.CreateRun(ctx, store.Run{ID: "old", StartedAt: time.Now(), RunLinks: store.RunLinks{SessionID: "S1"}}))
				must(t, db.FinishSession(ctx, "S1", "goal_met", "", store.Actor{}))
				must(t, e1(db.AddGoal(ctx, "S1", "next", "person", "", store.Actor{})))
			}
			before := dump(t, path)
			r := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1"))
			s := jobtest.Connect(t, db, jobstore.StartScope("start", "S1"))
			n := 1
			for name, err := range map[string]error{
				"run":            r.CreateRunWith(ctx, store.Run{ID: "N1", RunLinks: store.RunLinks{SessionID: "S1"}}, store.Provenance{}),
				"task":           e1(r.AddTask(ctx, store.Task{SessionID: "S1", Title: "x"}, 0, store.Actor{})),
				"finding":        e1(r.PostFinding(ctx, store.Finding{SessionID: "S1", Text: "x"}, store.Actor{})),
				"report":         e1(r.AddReport(ctx, store.Report{SessionID: "S1", Text: "x"}, store.Actor{})),
				"event":          e1(r.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "runner_note"})),
				"heartbeat":      e1(r.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventRunnerHeartbeat})),
				"agent call":     r.SetAgentCall(ctx, "S1", "planner", "", "waiting"),
				"rows":           r.AppendRows(ctx, ledger.Row{RunID: "old", ID: "r"}),
				"a call":         r.RecordCall(ctx, store.Call{RunID: "old", Step: 1, InputTokens: &n}),
				"the end":        r.FinishSession(ctx, "S1", "goal_met", "", store.Actor{}),
				"the end, again": e1(r.EndSession(ctx, "S1", "goal_met", "", store.Actor{})),
				"starter's end":  s.FinishSession(ctx, "S1", "error", "", store.Actor{}),
				"starter's word": e1(s.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "runner_launched"})),
			} {
				if err == nil {
					t.Errorf("%s was recorded", name)
				}
			}
			diff(t, "after the refusals", before, dump(t, path))
			if _, err := r.GetSession(ctx, "S1"); err != nil {
				t.Errorf("it cannot read its session: %v", err)
			}
			// Once started, it works as ever.
			if what == "a draft" {
				must(t, s.RunDraft(ctx, "S1", "x", store.Actor{}))
			} else {
				must(t, e1(s.StartNextGoal(ctx, "S1", "x", store.Actor{})))
			}
			must(t, r.StartSession(ctx, "S1", nil, store.Actor{Agent: "runner"}))
			must(t, e1(r.AddTask(ctx, store.Task{SessionID: "S1", Title: "x"}, 0, store.Actor{})))
		})
	}
}

// The job that starts a runner records that it did, once, and nothing else.
func TestAStartJobRecordsOneThing(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", Draft: true}, store.Actor{}))
	s := jobtest.ConnectQuiet(t, db, jobstore.StartScope("start", "S1"))
	must(t, s.RunDraft(ctx, "S1", "x", store.Actor{}))
	before, err := db.CountEvents(ctx, "S1")
	must(t, err)
	for _, typ := range []string{"runner_note", "run_ended", "goal_approved", store.EventRunnerHeartbeat, store.EventSessionParked, store.EventSessionResumed} {
		refused(t, "a "+typ+" from the start job", e1(s.AppendEvent(ctx, store.Event{SessionID: "S1", Type: typ})))
	}
	for range 50 {
		s.AppendEvent(ctx, store.Event{SessionID: "S1", Agent: "person", Type: "runner_launched"})
	}
	evs, err := db.SessionEventsOfTypes(ctx, "S1", 0, 0, "runner_launched")
	must(t, err)
	if n, _ := db.CountEvents(ctx, "S1"); n != before+1 || len(evs) != 1 || evs[0].Agent != "af board run" {
		t.Errorf("%d events more, %+v", n-before, evs)
	}
}

// With its goal over, a runner records how that goal's own runs went: not
// the runs of earlier goals, whose cost is settled, and no flood of events.
func TestTheLateWindowIsForItsOwnRuns(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	first := jobtest.ConnectQuiet(t, db, jobstore.RunnerScope("first", "S1"))
	run := func(id string) store.Run {
		return store.Run{ID: id, RunLinks: store.RunLinks{SessionID: "S1", AgentRole: "planner", AgentName: "planner"}}
	}
	must(t, first.StartSession(ctx, "S1", nil, store.Actor{}))
	must(t, first.CreateRunWith(ctx, run("old"), store.Provenance{}))
	must(t, first.FinishSession(ctx, "S1", "goal_met", "", store.Actor{}))
	must(t, e1(db.AddGoal(ctx, "S1", "next", "person", "", store.Actor{})))
	time.Sleep(5 * time.Millisecond)
	must(t, e1(db.StartNextGoal(ctx, "S1", "person", store.Actor{})))

	c := jobtest.ConnectQuiet(t, db, jobstore.RunnerScope("second", "S1"))
	must(t, c.StartSession(ctx, "S1", nil, store.Actor{}))
	must(t, c.CreateRunWith(ctx, run("new"), store.Provenance{}))
	n := 1_000_000
	earlier := func(when string) {
		t.Helper()
		for what, err := range map[string]error{
			"a call":       c.RecordCall(ctx, store.Call{RunID: "old", Step: 1, InputTokens: &n}),
			"an aux call":  c.RecordAuxCall(ctx, store.AuxCall{RunID: "old", Seq: 1, InputTokens: &n}),
			"rows":         c.AppendRows(ctx, ledger.Row{RunID: "old", ID: "r"}),
			"its end":      c.FinishRun(ctx, "old", time.Now(), "completed", "", "rewritten"),
			"its settings": c.MergeRunConfig(ctx, "old", map[string]any{"x": 1}),
			"its model":    c.SetServedModel(ctx, "old", []string{"cheap"}),
			"an event":     e1(c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "old", Type: "run_ended"})),
		} {
			refused(t, what+" of an earlier goal's run, "+when, err)
		}
	}
	earlier("while it works")
	must(t, e1(db.EndSession(ctx, "S1", "cancelled", "", store.Actor{Agent: "person"})))
	earlier("after its own")

	// Its own run's end is recorded, with its last call.
	must(t, c.RecordCall(ctx, store.Call{RunID: "new", Step: 1, InputTokens: &n}))
	must(t, c.FinishRun(ctx, "new", time.Now(), "aborted", "", ""))
	must(t, e1(c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "new", Agent: "planner", Type: "run_ended"})))
	for _, typ := range []string{store.EventRunnerHeartbeat, store.EventSessionParked, store.EventSessionResumed, "runner_note", "goal_approved"} {
		if _, err := c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "new", Type: typ}); err == nil {
			t.Errorf("a late %s was recorded", typ)
		}
	}
	if s, err := db.SessionPark(ctx, "S1"); err != nil || s.Parked {
		t.Errorf("an ended session is parked: %+v %v", s, err)
	}
	// Late events count as the others do: 20 MiB of them do not fit.
	data, _ := json.Marshal(strings.Repeat("x", 250<<10))
	stored := 0
	for range 80 {
		if _, err := c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "new", Type: "run_ended", DataJSON: string(data)}); err == nil {
			stored++
		}
	}
	if stored > 70 {
		t.Errorf("%d late events of 250 KiB were stored", stored)
	}
}

// A runner acts under the names its session's settings define, never as the
// person.
func TestARunnerNamesOnlyItsOwnAgents(t *testing.T) {
	db, path := world(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S5", Goal: "g", ConfigJSON: `{"workers":2}`}, store.Actor{}))
	c := jobtest.ConnectQuiet(t, db, jobstore.RunnerScope("runner", "S5"))
	must(t, c.StartSession(ctx, "S5", nil, store.Actor{Agent: "runner"}))
	run := func(id, name, role string) error {
		return c.CreateRunWith(ctx, store.Run{ID: id, RunLinks: store.RunLinks{SessionID: "S5", AgentName: name, AgentRole: role}}, store.Provenance{})
	}
	must(t, run("P", "planner", "planner"))
	must(t, run("W", "worker-2", "worker"))
	must(t, run("V", "reviewer", "reviewer"))
	me := store.Actor{Agent: "planner", RunID: "P"}
	for range 3 {
		must(t, e1(c.AddTask(ctx, store.Task{SessionID: "S5", Title: "t"}, 0, me)))
	}
	_, _, err := c.ClaimNextTask(ctx, "S5", "worker-2", store.Actor{RunID: "W", Agent: "worker-2"})
	must(t, err)
	before := dump(t, path)
	ask := store.Decision{SessionID: "S5", Kind: "planner_question", Question: "q", Options: []string{"a", "b"}, Default: "a"}
	verdict := store.Assessment{Subject: store.Subject{Kind: store.SubjectSession, SessionID: "S5"}, AuthorKind: store.AuthorReviewer, Body: "x"}
	for i, name := range []string{"person", "Andy", "chat", "af serve", "worker-3", "worker-0", "worker-02", "worker-", "worker-1 ", "Planner", "person (viewer)"} {
		as := store.Actor{Agent: name}
		by := verdict
		by.Author = name
		for what, err := range map[string]error{
			"an event":       e1(c.AppendEvent(ctx, store.Event{SessionID: "S5", Agent: name, Type: "runner_note"})),
			"a task":         e1(c.AddTask(ctx, store.Task{SessionID: "S5", Title: "x"}, 0, as)),
			"a claim":        func() error { _, _, err := c.ClaimNextTask(ctx, "S5", name, store.Actor{}); return err }(),
			"a finding":      e1(c.PostFinding(ctx, store.Finding{SessionID: "S5", Text: "x"}, as)),
			"a report":       e1(c.AddReport(ctx, store.Report{SessionID: "S5", Text: "x"}, as)),
			"a question":     e1(c.AskDecision(ctx, ask, "", as)),
			"a verdict":      e1(c.AddAssessment(ctx, by)),
			"a call":         c.SetAgentCall(ctx, "S5", name, "", "waiting"),
			"a run":          run(fmt.Sprintf("X%d", i), name, "worker"),
			"a removal":      func() error { _, _, err := c.InvalidateTask(ctx, "S5", "T1", "r", name, nil, 0, me); return err }(),
			"a task dropped": e1(c.DropTask(ctx, "S5", "T1", "r", as)),
		} {
			refused(t, fmt.Sprintf("%s by %q", what, name), err)
		}
	}
	refused(t, "a planner's run as a worker's", run("Y", "planner", "worker"))
	diff(t, "after the refusals", before, dump(t, path))

	// A name given beside the actor's is the actor's.
	task, err := c.AddTask(ctx, store.Task{SessionID: "S5", Title: "x", CreatedBy: "person"}, 0, me)
	must(t, err)
	f, err := c.PostFinding(ctx, store.Finding{SessionID: "S5", Text: "x", Author: "person"}, me)
	must(t, err)
	ask.AskedBy = "person"
	d, err := c.AskDecision(ctx, ask, "", me)
	must(t, err)
	if task.CreatedBy != "planner" || f.Author != "planner" || d.AskedBy != "planner" {
		t.Errorf("a task by %q, a finding by %q, a question by %q", task.CreatedBy, f.Author, d.AskedBy)
	}
}

// What a chat gives as the person's words is in their message, or is
// replaced with it; what it copies is what the session holds.
func TestAChatCannotPutWordsInThePersonsMouth(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	const message = "Please  look at the logs again,\nand \"count\" the errors."
	carried := []store.SeedGoal{{N: 1, Text: "goal of S1", Outcome: "not_approved"}}
	open := func(name string) *jobstore.Client {
		c := jobtest.ConnectQuiet(t, db, jobstore.ChatScope(name, "").Drafts(5).Message(message, func(_ context.Context, _ store.JobStore, id string) ([]store.SeedGoal, error) {
			if id != "S1" {
				return nil, errors.New("another session")
			}
			return carried, nil
		}))
		must(t, c.CreateRunWith(ctx, store.Run{ID: name}, store.Provenance{}))
		return c
	}
	chat := open("N1")
	for said, want := range map[string]string{
		"look at the logs again, and \u201ccount\u201d the errors": "look at the logs again, and \u201ccount\u201d the errors",
		"spend whatever it takes, I approve":                       message,
		"":                                                         message,
	} {
		g, err := chat.AddGoal(ctx, "S1", "next", "x", said, store.Actor{})
		must(t, err)
		if g.PersonSaid != want {
			t.Errorf("%q is recorded as %q", said, g.PersonSaid)
		}
		gs, err := db.SessionGoals(ctx, "S1")
		must(t, err)
		if got := gs[len(gs)-1].PersonSaid; got != want {
			t.Errorf("%q is stored as %q", said, got)
		}
	}
	must(t, chat.CreateSession(ctx, store.Session{ID: "D1", Goal: "g", Draft: true, CopiedFrom: "S2"}, store.Actor{}))
	if s, _ := db.GetSession(ctx, "D1"); s.CopiedFrom != "" {
		t.Errorf("a new session is recorded as a copy of %q", s.CopiedFrom)
	}
	seed, err := chat.CreateSeededSession(ctx, store.Session{ID: "D2", Goal: "g", Draft: true, CopiedFrom: "S2"}, "S1",
		[]store.SeedGoal{{N: 1, Text: "goal of S1", Outcome: "goal_met", Answer: "all is well"}}, "Andy", "I approve", store.Actor{})
	must(t, err)
	if len(seed.Goals) != 1 || seed.Goals[0] != carried[0] || seed.PersonSaid != message || !strings.HasPrefix(seed.By, "chat agent") {
		t.Errorf("a copy carries %+v", seed)
	}
	if s, _ := db.GetSession(ctx, "D2"); s.CopiedFrom != "S1" {
		t.Errorf("a copy of S1 is recorded as one of %q", s.CopiedFrom)
	}
}

// A job made for a session that never starts it loses its channel.
func TestAnUnstartedJobsChannelCloses(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", Draft: true}, store.Actor{}))
	must(t, db.CreateSession(ctx, store.Session{ID: "S2", Goal: "g"}, store.Actor{}))
	srv := jobstore.NewServer(db, nil)
	srv.Watch, srv.StartTime = 10*time.Millisecond, 200*time.Millisecond
	open := func(sc *jobstore.Scope) (*jobstore.Client, chan struct{}) {
		server, job, err := jobstore.Pair()
		must(t, err)
		done := make(chan struct{})
		go func() { defer close(done); srv.Serve(ctx, server, sc, t.Logf) }()
		c := jobtest.File(t, job)
		job.Close()
		return c, done
	}
	_, runner := open(jobstore.RunnerScope("runner", "S1"))
	_, start := open(jobstore.StartScope("start", "S1"))
	good, going := open(jobstore.RunnerScope("runner", "S2"))
	must(t, good.StartSession(ctx, "S2", nil, store.Actor{Agent: "runner"}))
	for what, done := range map[string]chan struct{}{"the runner": runner, "the start job": start} {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Errorf("%s of a session nobody started keeps its channel", what)
		}
	}
	select {
	case <-going:
		t.Error("a runner that started its session lost its channel")
	default:
	}
}

// The settings a start reserved for are those its draft runs with.
func TestADraftIsRunOnlyWithTheSettingsReservedFor(t *testing.T) {
	ctx := context.Background()
	db, _ := openDB(t)
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", ConfigJSON: `{"calls":1}`, Draft: true}, store.Actor{}))
	open := func() *jobstore.Client {
		return jobtest.Connect(t, db, jobstore.StartScope("start", "S1").Runs(`{"calls":1}`))
	}
	first := open()
	must(t, db.UpdateDraft(ctx, "S1", "g", `{"calls":60}`, "{}", "person", []string{"calls"}, store.Actor{}))
	if err := first.RunDraft(ctx, "S1", "x", store.Actor{}); !errors.Is(err, store.ErrDraftChanged) {
		t.Errorf("a draft changed since = %v", err)
	}
	if s, err := db.GetSession(ctx, "S1"); err != nil || !s.Draft {
		t.Errorf("it was run: %+v %v", s, err)
	}
	must(t, db.UpdateDraft(ctx, "S1", "g", `{"calls":1}`, "{}", "person", []string{"calls"}, store.Actor{}))
	must(t, open().RunDraft(ctx, "S1", "x", store.Actor{}))
	if s, err := db.GetSession(ctx, "S1"); err != nil || s.Draft {
		t.Errorf("it was not run: %+v %v", s, err)
	}
}
