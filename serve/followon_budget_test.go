package serve

// The server's call and token budget across follow-on goals: each goal's
// run holds the session's own allowance, and settles against that goal's
// runs only.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// addSessionRun records a board run of the session with calls model
// calls of tokens input tokens each.
func addSessionRun(t *testing.T, w *store.DB, sess, id string, calls, tokens int) {
	t.Helper()
	ctx := context.Background()
	at := time.Now()
	if err := w.CreateRun(ctx, store.Run{ID: id, StartedAt: at, Task: "t", Model: "m", Policy: "none", TokenCounter: "est",
		ConfigJSON: "{}", RunLinks: store.RunLinks{SessionID: sess, AgentRole: "worker", AgentName: "w1"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < calls; i++ {
		in := tokens
		if err := w.RecordCall(ctx, store.Call{RunID: id, Step: i + 1, StartedAt: at, InputTokens: &in}); err != nil {
			t.Fatal(err)
		}
	}
}

func budget(s *Server) (calls, tokens, holds int) {
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.settleLocked(context.Background())
	return s.limits.callsLeft, s.limits.tokensLeft, len(s.limits.held)
}

// Two goals on one session: after goal 2 settles, the budget has lost each
// goal's calls and tokens once (goal 1's runs are not charged again).
func TestFollowOnGoalChargedOnce(t *testing.T) {
	s, h, path, audit := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fakeBoardCommands(t, w)
	a := store.Actor{Agent: "test"}
	d := newDraft(t, w, root, func(c *board.Config) {
		c.Limits.MaxModelCalls, c.Limits.MaxPlannerWakes, c.Planner.MaxTurns = 32, 2, 4
		c.Limits.SetClosing(5)
	})
	calls0, tokens0, _ := budget(s)

	// Goal 1: run, its runs, its end.
	if st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run goal 1 = %d %v", st, out)
	}
	waitJob(t, h, ended)
	if _, _, holds := budget(s); holds != 1 {
		t.Fatalf("goal 1: %d holds", holds)
	}
	addSessionRun(t, w, d.ID, "g1-run", 5, 1000)
	if err := w.FinishSession(ctx, d.ID, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	c1, t1, holds := budget(s)
	if holds != 0 || c1 != calls0-5 || t1 != tokens0-5000 {
		t.Fatalf("after goal 1: %d calls %d tokens %d holds, want %d %d 0", c1, t1, holds, calls0-5, tokens0-5000)
	}

	// Goal 2: added, run with a fresh allowance (the session's own 32
	// work calls, 2 wakes of 4 planner calls, and 5 for its closing turn), its runs, its end.
	if st, out := post(t, h, "/api/board/sessions/"+d.ID+"/goals", map[string]string{"text": "then the next thing"}); st != http.StatusCreated {
		t.Fatalf("add goal 2 = %d %v", st, out)
	}
	audit.Reset()
	if st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run goal 2 = %d %v", st, out)
	}
	if j := waitJob(t, h, ended); j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("goal 2 job %+v", j)
	}
	if !strings.Contains(audit.String(), "kind=board") || !strings.Contains(audit.String(), "reserved_calls=45 ") {
		t.Errorf("goal 2 reservation: %s", audit)
	}
	c2, _, holds := budget(s)
	if holds != 1 || c2 != c1-45 {
		t.Fatalf("goal 2 running: %d calls %d holds, want %d 1", c2, holds, c1-45)
	}
	addSessionRun(t, w, d.ID, "g2-run", 3, 2000)
	if err := w.FinishSession(ctx, d.ID, board.OutcomeGoalMet, "done again", a); err != nil {
		t.Fatal(err)
	}
	c3, t3, holds := budget(s)
	if holds != 0 || c3 != calls0-5-3 || t3 != tokens0-5000-6000 {
		t.Fatalf("after goal 2: %d calls %d tokens %d holds, want %d %d 0 (goal 1 charged twice would be %d %d)",
			c3, t3, holds, calls0-8, tokens0-11000, calls0-13, tokens0-16000)
	}
}

// A goal run whose job never started the goal (it is still ready, the
// session still ended with goal 1's end): the job recorded no call, so the
// whole reservation comes back, and goal 1's runs are not charged again.
func TestFollowOnGoalNeverStartedIsRefunded(t *testing.T) {
	s, _, path, _ := limitServer(t)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	a := store.Actor{Agent: "test"}
	cfg := settingsBase()
	cfg.Root = corpusRoot(t, s)
	sess, err := board.CreateSession(ctx, w, "goal one", cfg, store.Session{BriefSetBy: "test"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, sess.ID, nil, a); err != nil {
		t.Fatal(err)
	}
	addSessionRun(t, w, sess.ID, "g1-run", 5, 1000)
	if err := w.FinishSession(ctx, sess.ID, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AddGoal(ctx, sess.ID, "goal two", "test", "", a); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	s.limits.mu.Lock()
	calls0, tokens0 := s.limits.callsLeft, s.limits.tokensLeft
	// As recordStartLocked leaves a goal run's start, its job since ended
	// without starting the goal.
	s.limits.callsLeft -= 40
	s.limits.tokensLeft -= 40 * ceilTokens
	s.limits.pending = &reservation{jobID: "gone", started: time.Now(), amount: amount{calls: 40, tokens: 40 * ceilTokens}, session: sess.ID}
	s.limits.mu.Unlock()
	if gs, _ := w.SessionGoals(ctx, sess.ID); len(gs) != 2 || gs[1].StartedAt.IsZero() == false {
		t.Fatalf("goal 2 should not have started: %+v", gs)
	}
	c, tk, holds := budget(s)
	if holds != 0 || c != calls0 || tk != tokens0 {
		t.Fatalf("left: %d calls %d tokens %d holds, want %d %d 0", c, tk, holds, calls0, tokens0)
	}
}

// A seeded copy carries its source's tasks and findings (no runs): its run
// holds and settles against the copy's own runs only, never the source's.
func TestSeededCopyChargedForItsOwnRunsOnly(t *testing.T) {
	s, h, path, _ := limitServer(t)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	a := store.Actor{Agent: "test"}
	cfg := settingsBase()
	cfg.Root = corpusRoot(t, s)
	cfg.Limits.MaxModelCalls = 28
	cfg.Limits.MaxPlannerWakes, cfg.Planner.MaxTurns = 2, 3
	cfg.Limits.SetClosing(6)
	src, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{BriefSetBy: "test"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, src.ID, nil, a); err != nil {
		t.Fatal(err)
	}
	tk, err := w.AddTask(ctx, store.Task{SessionID: src.ID, Title: "look around"}, 0, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ClaimTask(ctx, src.ID, tk.ID, "w1", a); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CompleteTask(ctx, src.ID, tk.ID, "w1", store.TaskDone, "seen it", nil, a); err != nil {
		t.Fatal(err)
	}
	addSessionRun(t, w, src.ID, "src-run", 7, 1000)
	if err := w.FinishSession(ctx, src.ID, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	cp, _, err := board.CopySeeded(ctx, w, src.ID, "test", board.SeedOptions{}, a)
	if err != nil {
		t.Fatal(err)
	}
	if ts, _ := w.SessionTasks(ctx, cp.ID); len(ts) == 0 {
		t.Fatalf("the copy carries no tasks")
	}
	calls0, tokens0, _ := budget(s)
	if st, out := post(t, h, "/api/board/sessions/"+cp.ID+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run the copy = %d %v", st, out)
	}
	waitJob(t, h, ended)
	if c, _, holds := budget(s); holds != 1 || c != calls0-40 {
		t.Fatalf("copy running: %d calls %d holds", c, holds)
	}
	addSessionRun(t, w, cp.ID, "copy-run", 2, 500)
	if err := w.FinishSession(ctx, cp.ID, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	if c, tkn, holds := budget(s); holds != 0 || c != calls0-2 || tkn != tokens0-1000 {
		t.Fatalf("after the copy: %d calls %d tokens %d holds, want %d %d 0", c, tkn, holds, calls0-2, tokens0-1000)
	}
}

// The session's detail says where its work budget stands, with the
// planner's own calls apart, and what each task was given, used and is
// confined to.
func TestWorkBudgetInTheDetail(t *testing.T) {
	s, h, path, _ := limitServer(t)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	a := store.Actor{Agent: "test"}
	cfg := settingsBase()
	cfg.Root = corpusRoot(t, s)
	cfg.Limits.MaxModelCalls = 60
	sess, err := board.CreateSession(ctx, w, "goal", cfg, store.Session{BriefSetBy: "test"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, sess.ID, nil, a); err != nil {
		t.Fatal(err)
	}
	for _, x := range []store.Task{{Title: "look", Calls: 20, Scope: "logs"}, {Title: "deeper", Calls: 15}} {
		x.SessionID = sess.ID
		if _, err := w.AddTask(ctx, x, 0, a); err != nil {
			t.Fatal(err)
		}
	}
	addSessionRun(t, w, sess.ID, "w-run", 5, 10)
	if err := w.CreateRun(ctx, store.Run{ID: "p-run", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est",
		ConfigJSON: "{}", RunLinks: store.RunLinks{SessionID: sess.ID, AgentRole: board.RolePlanner}}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := w.RecordCall(ctx, store.Call{RunID: "p-run", Step: i + 1, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"w-run", "p-run"} {
		if _, err := w.AppendEvent(ctx, store.Event{SessionID: sess.ID, RunID: id, Type: board.EventRunStarted, DataJSON: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.SetTaskCallsUsed(ctx, sess.ID, "T1", 5); err != nil {
		t.Fatal(err)
	}
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/"+sess.ID, &d)
	if d.WorkBudget == nil || *d.WorkBudget != (boardWorkJSON{Goal: 1, Total: 60, Spent: 5, Reserved: 30, Free: 25, PlannerCalls: 3}) {
		t.Fatalf("work budget %+v", d.WorkBudget)
	}
	if x := d.Tasks[0]; x.CallsAllocated != 20 || x.CallsUsed != 5 || x.Scope != "logs" {
		t.Fatalf("task %+v", x)
	}
	// Once it has ended nothing is set aside any more.
	if err := w.FinishSession(ctx, sess.ID, board.OutcomeCancelled, "", a); err != nil {
		t.Fatal(err)
	}
	getJSON(t, h, "/api/board/sessions/"+sess.ID, &d)
	if d.WorkBudget.Reserved != 0 || d.WorkBudget.Free != 55 {
		t.Fatalf("after the end %+v", d.WorkBudget)
	}
}
