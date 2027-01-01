package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// At a shell AF_MODEL is the default model: a role without a model of its own
// runs on it, never on another role's. A session all of whose roles have one
// needs no AF_MODEL, and one with a role left without is refused by name
// before anything is marked as run.
func TestBoardRunRoleModels(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, func(role, first string, n int, last string) (string, [][2]string) {
		if role == board.RoleReviewer && n == 0 {
			return "", [][2]string{{"approve_goal", `{"reason":"it holds"}`}}
		}
		return simpleTeam(role, first, n, last)
	})
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	draft := func(edit func(*board.Config)) string {
		t.Helper()
		cfg := board.Defaults()
		cfg.Root, cfg.NonStreaming, cfg.GoalDecider = root, true, board.DeciderReviewer
		edit(&cfg)
		s, err := board.CreateDraft(ctx, db, "a goal", cfg, store.Session{}, store.Actor{Agent: "chat"})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	ranOn := func(id string) map[string]string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, []string{"board", "run", id, "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "outcome:  goal_met") {
			t.Fatalf("%v\n%s", err, out.String())
		}
		runs, err := db.SessionRuns(ctx, id, 100)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range runs {
			full, err := db.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if m := got[full.AgentRole]; m != "" && m != full.Model {
				t.Errorf("%s ran on %s and %s", full.AgentRole, m, full.Model)
			}
			got[full.AgentRole] = full.Model
		}
		return got
	}
	same := func(name string, got map[string]string, planner, worker, reviewer string) {
		t.Helper()
		if got[board.RolePlanner] != planner || got[board.RoleWorker] != worker || got[board.RoleReviewer] != reviewer {
			t.Errorf("%s: ran on %v", name, got)
		}
	}
	same("only the worker's set", ranOn(draft(func(c *board.Config) { c.Worker.Model = "w1" })), "m1", "w1", "m1")

	t.Setenv("AF_MODEL", "")
	id := draft(func(c *board.Config) { c.Worker.Model = "w1" })
	for _, args := range [][]string{{"board", "run", id, "--db", dbPath}, {"board", "run", id, "--detach", "--db", dbPath}} {
		if err := run(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "no model is set for the planner and the reviewer of session "+id) {
			t.Errorf("%v: %v", args, err)
		}
	}
	if s, err := db.GetSession(ctx, id); err != nil || !s.Draft {
		t.Errorf("a refused run marked the draft as run: %+v %v", s, err)
	}
	same("no default, none needed", ranOn(draft(func(c *board.Config) {
		c.Planner.Model, c.Worker.Model, c.GoalDecider = "p1", "w1", board.DeciderPlanner
	})), "p1", "w1", "")
	if err := run(ctx, []string{"board", "run", "--goal", "g", "--root", root, "--db", dbPath}, io.Discard); err == nil || !strings.Contains(err.Error(), "set AF_BASE_URL and AF_MODEL") {
		t.Errorf("a new session without AF_MODEL: %v", err)
	}
}
