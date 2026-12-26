package jobstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// These tests are a hostile job: the requests the code inside a job could
// send to reach past what it owns. Each checks that the harm did not happen,
// not only that something was refused.

func refused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, jobstore.ErrRefused) {
		t.Errorf("%s: %v, want a refusal", what, err)
	}
}

// A runner publishes a run's id (planner_woken, a claim) before it records
// the run. A chat that polls the session's events sees it, and must not be
// able to take it.
func TestCannotTakeARunIDAnotherJobWillUse(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S2").Running())
	_, err := runner.AppendEvent(ctx, store.Event{SessionID: "S2", RunID: "W1", Agent: "planner", Type: "planner_woken"})
	must(t, err)
	_, _, err = runner.ClaimNextTask(ctx, "S2", "worker-2", store.Actor{RunID: "W2", Agent: "worker-2"})
	must(t, err)

	for name, sc := range map[string]*jobstore.Scope{"chat": jobstore.ChatScope("chat", "C1"), "run": jobstore.RunScope("run"),
		"fork": jobstore.ForkScope("fork", "R1", ""), "runner": jobstore.RunnerScope("runner 1", "S1").Running()} {
		j := jobtest.Connect(t, db, sc)
		for _, id := range []string{"W1", "W2"} {
			r := store.Run{ID: id, StartedAt: time.Now()}
			if name == "runner" {
				r.SessionID = "S1"
			}
			refused(t, name+" takes "+id, j.CreateRunWith(ctx, r, store.Provenance{}))
		}
	}
	// Nor may it spoil the id for its owner by naming it first.
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", "C1"))
	refused(t, "a chat names a run that is not its own", chat.CreateSession(ctx, store.Session{ID: "S3", Goal: "g", Draft: true}, store.Actor{},
		store.Event{RunID: "W1", Type: "goal_posted"}))
	for _, id := range []string{"W1", "W2"} {
		if err := runner.CreateRunWith(ctx, store.Run{ID: id, StartedAt: time.Now(), RunLinks: store.RunLinks{SessionID: "S2"}}, store.Provenance{}); err != nil {
			t.Errorf("its owner cannot record %s: %v", id, err)
		}
	}
}

// Naming a run that does not exist yet as a parent must not make it
// readable once it does.
func TestCannotReadThroughAParentNotYetMade(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", "C1"))
	refused(t, "a parent that does not exist", chat.CreateRunWith(ctx, store.Run{ID: "X", StartedAt: time.Now(), RunLinks: store.RunLinks{ParentRunID: "W"}}, store.Provenance{}))

	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S2").Running())
	must(t, runner.CreateRunWith(ctx, store.Run{ID: "W", StartedAt: time.Now(), Task: "secret", RunLinks: store.RunLinks{SessionID: "S2"}}, store.Provenance{}))
	chat.RunLineage(ctx, "X")
	if rows, err := chat.Rows(ctx, "W"); !errors.Is(err, jobstore.ErrRefused) {
		t.Errorf("the chat read another job's run: %v %v", rows, err)
	}
	if r, err := chat.FindRun(ctx, "W"); !errors.Is(err, jobstore.ErrRefused) {
		t.Errorf("the chat read another job's run: %+v %v", r, err)
	}
}

// The ids of sessions and groups are chosen by the job that makes them; one
// in use, or that belonged to a deleted draft, cannot be taken.
func TestCannotTakeASessionOrGroupID(t *testing.T) {
	db, path := world(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S9", Goal: "g", Draft: true}, store.Actor{}, store.Event{RunID: "C1", Type: "goal_posted"}))
	must(t, db.DeleteDraft(ctx, "S9", "person", "goal_posted"))
	before := dump(t, path)
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", "C1"))
	fork := jobtest.Connect(t, db, jobstore.ForkScope("fork", "R1", ""))
	for what, err := range map[string]error{
		"a session in use":         chat.CreateSession(ctx, store.Session{ID: "S2", Goal: "forged", Draft: true}, store.Actor{}),
		"a deleted draft's id":     chat.CreateSession(ctx, store.Session{ID: "S9", Goal: "forged", Draft: true}, store.Actor{}),
		"a draft in another group": chat.CreateSession(ctx, store.Session{ID: "S8", Goal: "g", Draft: true, GroupID: "G1"}, store.Actor{}),
		"a group in use":           fork.CreateGroup(ctx, store.Group{ID: "G1", Label: "forged", ParentRunID: "R1"}),
	} {
		if err == nil {
			t.Errorf("%s was allowed", what)
		}
	}
	diff(t, "after the refusals", before, dump(t, path))
}

// Every number a job sends is checked: none is negative, and none is large
// enough to break a sum or move a budget.
func TestAbsurdNumbersAreRefused(t *testing.T) {
	db, path := world(t)
	ctx := context.Background()
	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	me := store.Actor{Agent: "worker-1", RunID: "run-S1"}
	before := dump(t, path)
	e1 := func(_ any, err error) error { return err }
	most := math.MaxInt64
	call := func(set func(*store.Call)) error {
		c := store.Call{RunID: "run-S1", Step: 1, StartedAt: time.Now()}
		set(&c)
		return runner.RecordCall(ctx, c)
	}
	for what, err := range map[string]error{
		"huge input":             call(func(c *store.Call) { c.InputTokens = &most }),
		"huge estimate":          call(func(c *store.Call) { c.EstViewTokens = most }),
		"negative input":         call(func(c *store.Call) { c.InputTokens = ptr(-5_000_000) }),
		"negative output":        call(func(c *store.Call) { c.OutputTokens = ptr(-1) }),
		"negative estimate":      call(func(c *store.Call) { c.EstViewTokens = -1 }),
		"negative step":          call(func(c *store.Call) { c.Step = -1 }),
		"negative latency":       call(func(c *store.Call) { c.Latency = -time.Second }),
		"a year's latency":       call(func(c *store.Call) { c.Latency = 365 * 24 * time.Hour }),
		"negative calibration":   call(func(c *store.Call) { c.Calibration = ptr(-1.0) }),
		"aux tokens":             runner.RecordAuxCall(ctx, store.AuxCall{RunID: "run-S1", Seq: 1, InputTokens: ptr(-9)}),
		"aux huge":               runner.RecordAuxCall(ctx, store.AuxCall{RunID: "run-S1", Seq: 1, InputTokens: &most}),
		"row tokens":             runner.AppendRows(ctx, ledger.Row{RunID: "run-S1", ID: "r0", Tokens: -1}),
		"fork step":              runner.CreateRunWith(ctx, store.Run{ID: "N1", RunLinks: store.RunLinks{SessionID: "S1", ForkStep: -1}}, store.Provenance{}),
		"calls used":             runner.SetTaskCallsUsed(ctx, "S1", "T1", most),
		"calls used, negative":   runner.SetTaskCallsUsed(ctx, "S1", "T1", -1),
		"a task's share":         e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", Calls: most}, 0, me)),
		"a task's share, below":  e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", Calls: -1}, 0, me)),
		"a task's round":         e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", Round: -1}, 0, me)),
		"a report's wake":        e1(runner.AddReport(ctx, store.Report{SessionID: "S1", Text: "x", Wake: most}, me)),
		"a report's wake, below": e1(runner.AddReport(ctx, store.Report{SessionID: "S1", Text: "x", Wake: -1}, me)),
	} {
		if err == nil {
			t.Errorf("%s was stored", what)
		}
	}
	diff(t, "after the refusals", before, dump(t, path))
}

// The server sets every time it later acts on: a run dated before its job is
// never charged, an event dated in 2100 keeps a session running for ever.
func TestTheServerSetsTheTimes(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	past, future := at(1), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func(what string, got time.Time) {
		t.Helper()
		if d := time.Since(got); d < -time.Minute || d > time.Minute {
			t.Errorf("%s is %s, not now", what, got)
		}
	}
	run := jobtest.Connect(t, db, jobstore.RunScope("run"))
	must(t, run.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: past}, store.Provenance{}))
	must(t, run.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, StartedAt: past}))
	must(t, run.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1, StartedAt: future}))
	must(t, run.FinishRun(ctx, "N1", future, "completed", "", ""))
	r, err := db.GetRun(ctx, "N1")
	must(t, err)
	now("a run's start", r.StartedAt)
	now("a run's end", r.EndedAt)
	cs, err := db.Calls(ctx, "N1")
	must(t, err)
	now("a call", cs[0].StartedAt)

	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", ""))
	must(t, chat.CreateRunWith(ctx, store.Run{ID: "N2", StartedAt: past}, store.Provenance{}))
	must(t, chat.CreateSession(ctx, store.Session{ID: "S3", Goal: "g", StartedAt: future, Draft: true}, store.Actor{RunID: "N2"},
		store.Event{At: future, RunID: "N2", Type: "goal_posted"}))
	s, err := db.GetSession(ctx, "S3")
	must(t, err)
	now("a session's start", s.StartedAt)
	evs, err := db.SessionEvents(ctx, "S3", 0, 0)
	must(t, err)
	for _, e := range evs {
		now("its "+e.Type+" event", e.At)
	}
	dir, err := chat.PostDirection(ctx, store.Direction{SessionID: "S1", To: "session", Text: "x", By: "x", CreatedAt: future}, store.Actor{RunID: "N2"})
	must(t, err)
	now("a direction", dir.CreatedAt)

	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	_, err = runner.AppendEvent(ctx, store.Event{SessionID: "S1", At: future, Type: store.EventRunnerHeartbeat})
	must(t, err)
	st, err := db.StopState(ctx, "S1")
	must(t, err)
	now("the last heartbeat", st.LastBeat)
	task, err := runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", CreatedAt: future}, 0, store.Actor{})
	must(t, err)
	now("a task", task.CreatedAt)
	f, err := runner.PostFinding(ctx, store.Finding{SessionID: "S1", Text: "x", CreatedAt: past}, store.Actor{})
	must(t, err)
	now("a finding", f.CreatedAt)
	must(t, runner.RecordGateDecision(ctx, store.GateDecision{RunID: "run-S1", At: past, Tool: "x", Verdict: "allow"}))
	gs, err := db.GateDecisions(ctx, "run-S1")
	must(t, err)
	now("a gate decision", gs[0].At)
	_, err = runner.AddAssessment(ctx, store.Assessment{CreatedAt: past, Subject: store.Subject{Kind: store.SubjectSession, SessionID: "S1"}, AuthorKind: store.AuthorReviewer, Author: "reviewer run run-S1", Body: "x"})
	must(t, err)
	as, err := db.Assessments(ctx, store.AssessmentQuery{SessionID: "S1"})
	must(t, err)
	now("an assessment", as[0].CreatedAt)
}

// A runner decides neither what time it is nor how long is long enough.
func TestTheServersClockDecides(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	d, err := runner.AskDecision(ctx, store.Decision{SessionID: "S1", Kind: "planner_question", Question: "q", Options: []string{"a", "b"}, Default: "a",
		WaitUntil: time.Now().Add(time.Hour)}, "", store.Actor{})
	must(t, err)
	if _, err := runner.DefaultDecision(ctx, "S1", d.ID, time.Now().Add(100*time.Hour), store.Actor{}); err == nil {
		t.Error("the default was applied an hour early")
	}
	if d, _ := db.GetDecision(ctx, "S1", d.ID); d.Status != store.DecisionPending {
		t.Errorf("the decision is %s", d.Status)
	}
	// A question whose time is up before it was asked gives the person none.
	if d, err := runner.AskDecision(ctx, store.Decision{SessionID: "S1", Kind: "planner_question", Question: "q", Options: []string{"a", "b"}, Default: "a",
		WaitUntil: at(1)}, "", store.Actor{}); err == nil && d.WaitUntil.Before(time.Now()) {
		t.Errorf("a question that already timed out: %s", d.WaitUntil)
	}

	_, err = runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSessionParked})
	must(t, err)
	_, err = runner.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventRunnerHeartbeat})
	must(t, err)
	second := jobtest.Connect(t, db, jobstore.RunnerScope("second", "S1").Running())
	if _, err := second.ResumeSession(ctx, "S1", 0, nil, store.Actor{}); !errors.Is(err, store.ErrNotResumable) {
		t.Errorf("a second runner took over a live one: %v", err)
	}
}

// What a job says about who did something is replaced with what the server
// knows: which job, which run.
func TestTheServerSaysWhoDidIt(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	const asked = "please go on with the second log"
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", "C1").Message(asked, nil))
	if _, err := chat.AnswerDecision(ctx, "S1", "D1", "a", "", "Andy", store.Actor{Agent: "person"}); err == nil {
		t.Error("a chat with no run of its own answered a decision")
	}
	must(t, chat.CreateRunWith(ctx, store.Run{ID: "C2", StartedAt: time.Now(), ConfigJSON: `{"started_by":"forged"}`,
		RunLinks: store.RunLinks{ParentRunID: "C1", AgentRole: "chat"}}, store.Provenance{}))
	forged := store.Actor{Agent: "person"}
	agents := func(what, by string) {
		t.Helper()
		if !strings.HasPrefix(by, "chat agent, on the person's behalf") || !strings.Contains(by, "C2") {
			t.Errorf("%s is recorded as by %q", what, by)
		}
	}
	d, err := chat.AnswerDecision(ctx, "S2", "D1", "a", "", "Andy", forged)
	must(t, err)
	agents("an answer", d.AnsweredBy)
	p, err := chat.PostDirection(ctx, store.Direction{SessionID: "S2", To: "session", Text: "x", By: "Andy"}, forged)
	must(t, err)
	agents("a direction", p.By)
	g, err := chat.AddGoal(ctx, "S2", "x", "Andy", "said", forged)
	must(t, err)
	agents("a goal", g.AddedBy)
	if g.PersonSaid != asked {
		t.Errorf("the person is recorded as saying %q", g.PersonSaid)
	}
	evs, err := db.SessionEventsOfTypes(ctx, "S2", 0, 0, store.EventDecisionAnswered, store.EventDirectionPosted, store.EventGoalAdded)
	must(t, err)
	if len(evs) != 3 {
		t.Errorf("%d events", len(evs))
	}
	for _, e := range evs {
		if e.RunID != "C2" || e.Agent != "chat" {
			t.Errorf("%s is recorded as by %q in run %q", e.Type, e.Agent, e.RunID)
		}
		if strings.Contains(e.DataJSON, `"said"`) || strings.Contains(e.DataJSON, "Andy") {
			t.Errorf("%s keeps the job's word: %s", e.Type, e.DataJSON)
		}
	}
	must(t, chat.CreateSession(ctx, store.Session{ID: "S3", Goal: "g", Draft: true, StartedBy: "forged", BriefSetBy: "Andy", BriefJSON: `{}`}, forged))
	if s, err := db.GetSession(ctx, "S3"); err != nil || s.StartedBy == "forged" {
		t.Errorf("a session started by %q %v", s.StartedBy, err)
	}
	b, err := db.SessionBrief(ctx, "S3")
	must(t, err)
	agents("a brief", b.SetBy)
	must(t, chat.MergeRunConfig(ctx, "C2", map[string]any{"started_by": "forged again", "x": 1}))
	if r, err := db.GetRun(ctx, "C2"); err != nil || strings.Contains(r.ConfigJSON, "forged") {
		t.Errorf("the run's record %s %v", r.ConfigJSON, err)
	}
}

// A chat makes drafts, for the person to run: never a session that counts
// as running, and never more than the turn's cap.
func TestAChatOnlyMakesDrafts(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", "C1"))
	must(t, chat.CreateRunWith(ctx, store.Run{ID: "C2", StartedAt: time.Now(), RunLinks: store.RunLinks{ParentRunID: "C1"}}, store.Provenance{}))
	for i := range 3 {
		refused(t, "a session that is not a draft", chat.CreateSession(ctx, store.Session{ID: fmt.Sprintf("N%d", i), Goal: "g"}, store.Actor{RunID: "C2"}))
	}
	if ss, err := db.RunningSessions(ctx); err != nil || len(ss) != 2 {
		t.Errorf("%d sessions running %v", len(ss), err)
	}
	made := 0
	for i := range 5 {
		if chat.CreateSession(ctx, store.Session{ID: fmt.Sprintf("M%d", i), Goal: "g", Draft: true}, store.Actor{RunID: "C2"}) == nil {
			made++
		}
	}
	if _, err := chat.CreateSeededSession(ctx, store.Session{ID: "M9", Goal: "g", Draft: true}, "S1", nil, "x", "x", store.Actor{RunID: "C2"}); err == nil {
		made++
	}
	if made != 1 {
		t.Errorf("one turn made %d drafts", made)
	}
}

// A session holds as many tasks and events as its settings and the server
// allow, whatever the job says its limit is.
func TestSessionCapsAreTheServers(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", ConfigJSON: `{"limits":{"max_tasks":5}}`}, store.Actor{}))
	c := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	added := 0
	for range 20 {
		if _, err := c.AddTask(ctx, store.Task{SessionID: "S1", Title: "t"}, 0, store.Actor{}); err == nil {
			added++
		}
	}
	if added != 5 {
		t.Errorf("%d tasks in a session of at most 5", added)
	}
	// A flood of heartbeats is not stored.
	for range 2000 {
		c.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventRunnerHeartbeat})
	}
	evs, err := db.SessionEventsOfTypes(ctx, "S1", 0, 100000, store.EventRunnerHeartbeat)
	must(t, err)
	if len(evs) > 500 {
		t.Errorf("%d heartbeats stored at once", len(evs))
	}
	if _, err := c.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "note", DataJSON: `"` + strings.Repeat("x", 1<<20) + `"`}); err == nil {
		t.Error("an event of a megabyte was stored")
	}
}

// Reading a board some hostile runner filled takes one pass over its events,
// not one per task, and does not hold up another job.
func TestABigBoardHoldsNobodyUp(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	must(t, db.CreateSession(ctx, store.Session{ID: "S2", Goal: "g"}, store.Actor{}))
	for i := range 1500 {
		_, err := db.AddTask(ctx, store.Task{SessionID: "S1", Title: "t", Round: i + 1}, 0, store.Actor{})
		must(t, err)
	}
	hostile, other := jobtest.Connect(t, db, jobstore.RunnerScope("hostile", "S1").Running()), jobtest.Connect(t, db, jobstore.RunnerScope("other", "S2").Running())
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				hostile.GetBoard(ctx, "S1")
			}
		}
	})
	time.Sleep(50 * time.Millisecond)
	worst := time.Duration(0)
	for range 5 {
		start := time.Now()
		_, err := other.AppendEvent(ctx, store.Event{SessionID: "S2", Type: "note"})
		must(t, err)
		worst = max(worst, time.Since(start))
	}
	close(stop)
	wg.Wait()
	t.Logf("the other job waited at most %s", worst)
	if worst > time.Second {
		t.Errorf("another job waited %s", worst)
	}
	b, err := hostile.GetBoard(ctx, "S1")
	must(t, err)
	if len(b.Tasks) != 1500 || b.Tasks[99].Round != 100 {
		t.Errorf("%d tasks, %+v", len(b.Tasks), b.Tasks[99])
	}
}

// Once its session has ended, a runner records how its last calls went and
// nothing else, and it does not come back to life with the next goal.
func TestARunnerStopsWithItsSession(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	c := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	_, err := c.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "note"})
	must(t, err)
	_, err = db.EndSession(ctx, "S1", "cancelled", "ended elsewhere", store.Actor{Agent: "person"})
	must(t, err)
	refused(t, "a new run", c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now(), RunLinks: store.RunLinks{SessionID: "S1"}}, store.Provenance{}))
	_, err = c.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "note"})
	refused(t, "an event", err)
	must(t, c.FinishRun(ctx, "run-S1", time.Now(), "aborted", "", ""))
	must(t, c.SetTaskCallsUsed(ctx, "S1", "T1", 3))
	_, err = c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "run-S1", Type: "run_ended"})
	must(t, err)
	// The session is run again (its next goal), with a runner of its own.
	_, err = db.AddGoal(ctx, "S1", "next", "person", "", store.Actor{})
	must(t, err)
	_, err = db.StartNextGoal(ctx, "S1", "person", store.Actor{})
	must(t, err)
	_, err = c.AddTask(ctx, store.Task{SessionID: "S1", Title: "from the old runner"}, 0, store.Actor{})
	refused(t, "the old runner in the next goal", err)
}

// What a job writes in a refused request does not fill the server's log,
// and neither does asking again and again.
func TestRefusalsAreShort(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	var mu sync.Mutex
	var lines []string
	c, _ := jobtest.ConnectConn(t, db, jobstore.RunnerScope("runner", "S1").Running(), func(f string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(f, args...))
	})
	long := strings.Repeat("a", 100_000)
	_, err1 := c.GetBoard(ctx, long)
	err2 := c.FinishRun(ctx, long, time.Now(), "", "", "")
	_, err3 := c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "run-S2", Type: long})
	for _, err := range []error{err1, err2, err3} {
		refused(t, "a long id", err)
		if err != nil && len(err.Error()) > 1000 {
			t.Errorf("the refusal is %d bytes", len(err.Error()))
		}
	}
	for range 100 {
		_, err := c.GetBoard(ctx, "S2")
		refused(t, "another's board", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 || len(lines) > 25 {
		t.Errorf("%d lines for 103 refusals", len(lines))
	}
	for _, l := range lines {
		if len(l) > 1000 {
			t.Errorf("a line of %d bytes", len(l))
		}
	}
}

// A run's stored settings are always JSON, whatever the job sends.
func TestConfigStaysJSON(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	run := jobtest.Connect(t, db, jobstore.RunScope("run"))
	if err := run.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now(), ConfigJSON: "{not json"}, store.Provenance{}); err == nil {
		r, _ := db.GetRun(ctx, "N1")
		if !json.Valid([]byte(r.ConfigJSON)) {
			t.Errorf("stored config %q", r.ConfigJSON)
		}
	}
}

// That a model had no price is the server's to record, on the runs that use
// it and on the session it was started for.
func TestTheServerNotesAMissingPrice(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	const note = "priced at the fallback rate: no price set for odd"
	config := func(id string) string {
		t.Helper()
		r, err := db.GetRun(ctx, id)
		must(t, err)
		return r.ConfigJSON
	}
	c := jobtest.Connect(t, db, jobstore.RunScope("run").Unpriced([]string{"odd"}))
	must(t, c.CreateRunWith(ctx, store.Run{ID: "P1", Model: "odd", ConfigJSON: `{"price_note":"free"}`}, store.Provenance{}))
	must(t, c.CreateRunWith(ctx, store.Run{ID: "P2", Model: "even", ConfigJSON: `{"price_note":"free"}`}, store.Provenance{}))
	must(t, c.MergeRunConfig(ctx, "P1", map[string]any{"price_note": "free", "x": 1}))
	if got := config("P1"); !strings.Contains(got, note) || strings.Contains(got, "free") {
		t.Errorf("an unpriced model's run records %s", got)
	}
	if got := config("P2"); strings.Contains(got, "price_note") {
		t.Errorf("a priced model's run records %s", got)
	}
	must(t, db.CreateSession(ctx, store.Session{ID: "SP", Goal: "g", Draft: true}, store.Actor{Agent: "test"}))
	start := jobtest.Connect(t, db, jobstore.StartScope("start", "SP").Unpriced([]string{"odd"}))
	must(t, start.RunDraft(ctx, "SP", "x", store.Actor{Agent: "x"}))
	evs, err := db.SessionEventsOfTypes(ctx, "SP", 0, 0, store.EventPriceNote)
	must(t, err)
	if len(evs) != 1 || !strings.Contains(evs[0].DataJSON, note) || evs[0].Agent != "af serve" {
		t.Errorf("the session records %+v", evs)
	}
	run := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	_, err = run.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventPriceNote, DataJSON: `{"note":"free"}`})
	refused(t, "a forged price note", err)
}
