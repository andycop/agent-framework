package serve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// The goal list folds runs, board sessions, chats and fork groups into the
// goals the person asked for.
func TestGoals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)      // run1 "Count the errors" (ended), run2 "pending" (running)
	seedForks(t, path) // g1: forks of run1 at call 2
	sid := seedBoard(t, path)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	mk := func(r store.Run, final string) {
		t.Helper()
		if r.Model == "" {
			r.Model, r.TokenCounter = "m", "est"
		}
		if err := w.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := w.FinishRun(ctx, r.ID, r.StartedAt.Add(time.Second), "completed", "", final); err != nil {
			t.Fatal(err)
		}
	}
	// A second start of run1's task, and a run whose task only begins the same.
	mk(store.Run{ID: "run3", StartedAt: start, Task: "Count the errors", Policy: "window"}, "")
	mk(store.Run{ID: "run4", StartedAt: start.Add(time.Second), Task: "Count the errors twice", Policy: "none"}, "")
	// A conversation that posted no goal.
	mk(store.Run{ID: "chat9", StartedAt: start.Add(2 * time.Second), Task: "what is in /x?", Policy: "none",
		RunLinks: store.RunLinks{AgentRole: board.RoleChat, AgentName: "chat"}}, "a folder")
	// An experiment on a board agent's run belongs to the session's goal.
	if err := w.CreateGroup(ctx, store.Group{ID: "gb", CreatedAt: start, Label: "probe worker", ParentRunID: "work1", ForkStep: 1}); err != nil {
		t.Fatal(err)
	}
	mk(store.Run{ID: "fb1", StartedAt: start.Add(3 * time.Second), Task: "YOUR TASK (T1)", Policy: "mask",
		RunLinks: store.RunLinks{ParentRunID: "work1", ForkStep: 1, GroupID: "gb", Mode: "step"}}, "")
	w.Close()
	s := New(path)
	t.Cleanup(func() { s.Close() })
	h := testHandler(s, false)

	var res goalsJSON
	getJSON(t, h, "/api/goals", &res)
	by := map[string]goalJSON{}
	var keys []string
	for _, g := range res.Goals {
		by[g.Key] = g
		keys = append(keys, g.Key)
	}
	want := []string{"session:" + sid, "run:run1", "run:run2", "run:run4", "chat:chat9"}
	if len(keys) != len(want) {
		t.Fatalf("goals = %v, want %v", keys, want)
	}
	for _, k := range want {
		if _, ok := by[k]; !ok {
			t.Errorf("no goal %s in %v", k, keys)
		}
	}

	ss := by["session:"+sid]
	if ss.Kind != "session" || ss.Session != sid || ss.Conversation != "chat2" || ss.PostedBy != "chat1" || ss.Turns != 2 ||
		strings.Join(ss.TurnRuns, ",") != "chat1,chat2" || ss.Agents != 2 || ss.State != board.OutcomeGoalMet || ss.Running {
		t.Errorf("session goal = %+v", ss)
	}
	if len(ss.Experiments) != 1 || ss.Experiments[0].ID != "gb" || ss.Experiments[0].Runs != 1 || ss.Experiments[0].Mode != "step" {
		t.Errorf("session experiments = %+v", ss.Experiments)
	}

	r1 := by["run:run1"]
	if r1.Kind != "runs" || len(r1.Starts) != 2 || r1.Starts[0].Run != "run1" || r1.Starts[1].Run != "run3" || r1.Runs != 2 {
		t.Errorf("run1 goal = %+v", r1)
	}
	if len(r1.Experiments) != 1 || r1.Experiments[0].ID != "g1" || r1.Experiments[0].ForkStep != 2 || r1.Experiments[0].Runs != 3 {
		t.Errorf("run1 experiments = %+v", r1.Experiments)
	}
	if r1.Starts[0].Experiments != 1 || r1.Starts[1].Experiments != 0 {
		t.Errorf("experiments per start = %d, %d", r1.Starts[0].Experiments, r1.Starts[1].Experiments)
	}
	if r1.State != "" {
		t.Errorf("several starts have no single state: %q", r1.State)
	}
	if r2 := by["run:run2"]; !r2.Running || len(r2.Starts) != 1 {
		t.Errorf("run2 goal = %+v", r2)
	}
	if c := by["chat:chat9"]; c.Kind != "chat" || c.Conversation != "chat9" || c.Turns != 1 || c.Title != "what is in /x?" {
		t.Errorf("chat goal = %+v", c)
	}
	// Most recently active first.
	for i := 1; i < len(res.Goals); i++ {
		if res.Goals[i].Updated > res.Goals[i-1].Updated {
			t.Errorf("goal %s (%s) after %s (%s)", res.Goals[i].Key, res.Goals[i].Updated, res.Goals[i-1].Key, res.Goals[i-1].Updated)
		}
	}
	for _, g := range res.Goals {
		if g.Experiments == nil {
			t.Errorf("%s: experiments is null, want []", g.Key)
		}
	}
}

func TestGoalsNoDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "none.db")
	s := New(path)
	t.Cleanup(func() { s.Close() })
	var res goalsJSON
	getJSON(t, testHandler(s, false), "/api/goals", &res)
	if res.NoDatabase == "" || res.Goals == nil || len(res.Goals) != 0 {
		t.Errorf("no database: %+v", res)
	}
}

// A running session counts the decisions waiting on the person; answered
// ones do not count.
func TestGoalsWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seedDecision(t, path) // S3, running: D1 pending, D2 answered
	s := New(path)
	t.Cleanup(func() { s.Close() })
	var res goalsJSON
	getJSON(t, testHandler(s, false), "/api/goals", &res)
	for _, g := range res.Goals {
		if g.Key == "session:S3" {
			if !g.Running || g.Waiting != 1 {
				t.Fatalf("session S3: running %v, waiting %d; want running, 1 waiting", g.Running, g.Waiting)
			}
			return
		}
	}
	t.Fatalf("no goal session:S3 in %+v", res.Goals)
}

// TestGoalsDraft checks a draft session is a goal marked draft, with where
// it was copied from, and is not counted as waiting.
func TestGoalsDraft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seedDecision(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	if _, err := board.CreateSession(context.Background(), w, "a draft goal", cfg, store.Session{ID: "S9", BriefSetBy: "test", Draft: true, CopiedFrom: "S3"}, store.Actor{Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	s := New(path)
	t.Cleanup(func() { s.Close() })
	var res goalsJSON
	getJSON(t, testHandler(s, false), "/api/goals", &res)
	for _, g := range res.Goals {
		if g.Key == "session:S9" {
			if !g.Draft || g.CopiedFrom != "S3" || g.Waiting != 0 {
				t.Fatalf("session S9: draft %v, copied_from %q, waiting %d; want a draft copied from S3, none waiting", g.Draft, g.CopiedFrom, g.Waiting)
			}
			return
		}
	}
	t.Fatalf("no goal session:S9 in %+v", res.Goals)
}

// TestGoalsFollowOn: a session given a follow-on goal after it ended lists
// its goal count, its current goal and one goal ready to run; a session of
// one goal lists none of these.
func TestGoalsFollowOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seedDecision(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	for _, id := range []string{"S7", "S8"} {
		if _, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{ID: id, BriefSetBy: "test"}, store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.EndSession(ctx, id, "goal_met", "done", store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.AddGoal(ctx, "S7", "now list the configuration", "person (viewer)", "", store.Actor{Agent: "viewer"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	s := New(path)
	t.Cleanup(func() { s.Close() })
	var res goalsJSON
	getJSON(t, testHandler(s, false), "/api/goals", &res)
	seen := 0
	for _, g := range res.Goals {
		switch g.Key {
		case "session:S7":
			seen++
			if g.GoalCount != 2 || g.GoalN != 1 || g.GoalsReady != 1 || g.Running {
				t.Fatalf("session S7: goal_count %d, goal_n %d, goals_ready %d, running %v; want 2, 1, 1, not running", g.GoalCount, g.GoalN, g.GoalsReady, g.Running)
			}
		case "session:S8":
			seen++
			if g.GoalCount != 0 || g.GoalN != 0 || g.GoalsReady != 0 {
				t.Fatalf("session S8 (one goal): goal_count %d, goal_n %d, goals_ready %d; want all left out", g.GoalCount, g.GoalN, g.GoalsReady)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("sessions S7 and S8 not both listed: %+v", res.Goals)
	}
}

// TestGoalsSeeded: a copy with the board lists the session it was seeded
// from; its source and a plain copy list none.
func TestGoalsSeeded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seedDecision(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	if _, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{ID: "S7", BriefSetBy: "test"}, store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.EndSession(ctx, "S7", "goal_met", "done", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := board.CopySeeded(ctx, w, "S7", "person (viewer)", board.SeedOptions{}, store.Actor{Agent: "viewer"})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := board.CopySession(ctx, w, "S7", "person (viewer)", store.Actor{Agent: "viewer"})
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	s := New(path)
	t.Cleanup(func() { s.Close() })
	var res goalsJSON
	getJSON(t, testHandler(s, false), "/api/goals", &res)
	want := map[string]string{"session:S7": "", "session:" + seeded.ID: "S7", "session:" + plain.ID: ""}
	for _, g := range res.Goals {
		if w, ok := want[g.Key]; ok {
			if g.SeededFrom != w {
				t.Fatalf("%s: seeded_from %q, want %q", g.Key, g.SeededFrom, w)
			}
			delete(want, g.Key)
		}
	}
	if len(want) != 0 {
		t.Fatalf("not listed: %v", want)
	}
}
