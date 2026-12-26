package main

import (
	"context"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// followOnTeam is simpleTeam, except that the planner of a follow-on goal
// finishes at once with its own answer (the board already holds the work).
func followOnTeam(role, first string, n int, last string) (string, [][2]string) {
	if role == board.RolePlanner && strings.Contains(first, "FOLLOW-ON GOAL") {
		if n > 0 {
			return "ok", nil
		}
		return "", [][2]string{{"finish_goal", `{"summary":"the ids are on the board already"}`}}
	}
	return simpleTeam(role, first, n, last)
}

// af board goal adds and deletes follow-on goals; af board run SESSION runs
// the next ready one; af board show lists the goals with their answers.
func TestBoardGoalAddRunShow(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, followOnTeam)
	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming",
		"--workers", "1", "--wake", "queue_empty"}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	id := sessionLine.FindStringSubmatch(out.String())[1]

	// Nothing ready yet: run refuses.
	out.Reset()
	if err := run(ctx, []string{"board", "run", id, "--db", dbPath}, &out); err == nil || !strings.Contains(err.Error(), "no goal ready to run") {
		t.Fatalf("run with no goal ready: %v", err)
	}
	out.Reset()
	if err := run(ctx, []string{"board", "goal", id, "now list the ids", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "goal: 2") || !strings.Contains(out.String(), "state: ready") {
		t.Fatalf("goal output:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "goal", id, "--text", "and a third", "--by", "Andy", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(ctx, []string{"board", "goal", id, "--delete", "1", "--db", dbPath}, &out); err == nil ||
		err.Error() != "board goal: Goal 1 is the session's own goal; it cannot be deleted." || !strings.Contains(out.String(), "refused: goal_started") {
		t.Fatalf("delete goal 1: %v (output %q)", err, out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "goal", id, "--delete", "3", "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "deleted goal 3") {
		t.Fatalf("delete goal 3: %v %s", err, out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"board", "run", id, "--db", dbPath, "--started-by", "viewer"}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "goal 2 of session "+id+" run by person (viewer)") || !strings.Contains(out.String(), "the ids are on the board already") {
		t.Fatalf("run goal 2:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "show", id, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Goals: 2", "1 (done, goal_met): count the errors", "answer: there are 7 errors",
		"2 (done, goal_met, added by person (af board goal)): now list the ids", "answer: the ids are on the board already"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	evs, _ := db.SessionEventsOfTypes(ctx, id, 0, 0, store.EventGoalStarted)
	if len(evs) != 1 || !strings.Contains(evs[0].DataJSON, `"by":"person (viewer)"`) {
		t.Fatalf("goal_started %+v", evs)
	}
	if err := run(ctx, []string{"board", "goal", id, "x", "--db", dbPath, "--delete", "2"}, &out); err == nil {
		t.Fatal("--delete with text accepted")
	}
}
