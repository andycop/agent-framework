package main

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
)

// seededTeam is simpleTeam, except that the planner of a seeded copy
// finishes at once with its own answer (the carried board holds the work).
func seededTeam(role, first string, n int, last string) (string, [][2]string) {
	if role == board.RolePlanner && strings.Contains(first, "CARRIED OVER") {
		if n > 0 {
			return "ok", nil
		}
		return "", [][2]string{{"finish_goal", `{"summary":"the carried findings answer it"}`}}
	}
	return simpleTeam(role, first, n, last)
}

// af board copy --with-board makes a seeded draft; af board run runs it;
// af board show says where it came from; a plain copy is as before.
func TestBoardCopyWithBoard(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, seededTeam)
	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming",
		"--workers", "1", "--wake", "queue_empty"}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	src := sessionLine.FindStringSubmatch(out.String())[1]

	out.Reset()
	if err := run(ctx, []string{"board", "copy", src, "--goal", "x", "--db", dbPath}, &out); err == nil || !strings.Contains(err.Error(), "--with-board") {
		t.Fatalf("--goal without --with-board: %v", err)
	}
	out.Reset()
	if err := run(ctx, []string{"board", "copy", src, "--with-board", "--goal", "count them again", "--db", dbPath}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	m := regexp.MustCompile(`(?m)^seeded from: (\S+) at event (\d+): (\d+) findings, (\d+) tasks carried$`).FindStringSubmatch(out.String())
	if m == nil || m[1] != src || m[4] == "0" {
		t.Fatalf("copy output:\n%s", out.String())
	}
	cp := sessionLine.FindStringSubmatch(out.String())[1]

	// A draft never run has no board to carry.
	out.Reset()
	if err := run(ctx, []string{"board", "copy", cp, "--with-board", "--db", dbPath}, &out); err == nil ||
		!strings.Contains(err.Error(), "has no board to carry") || !strings.Contains(out.String(), "refused: draft") {
		t.Fatalf("seeded copy of a draft: %v %q", err, out.String())
	}
	// The folder is locked.
	out.Reset()
	if err := run(ctx, []string{"board", "settings", cp, "--set", `{"root":"` + t.TempDir() + `"}`, "--db", dbPath}, &out); err == nil ||
		!strings.Contains(err.Error(), "the folder cannot change") {
		t.Fatalf("root change: %v", err)
	}

	out.Reset()
	if err := run(ctx, []string{"board", "run", cp, "--db", dbPath}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "the carried findings answer it") {
		t.Fatalf("run the copy:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "show", cp, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "seeded from "+src+" at event "+m[2]) {
		t.Fatalf("show:\n%s", out.String())
	}
	// A plain copy is as before.
	out.Reset()
	if err := run(ctx, []string{"board", "copy", src, "--db", dbPath}, &out); err != nil || strings.Contains(out.String(), "seeded from") {
		t.Fatalf("plain copy: %v\n%s", err, out.String())
	}
}
