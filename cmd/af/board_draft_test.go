package main

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// recordingLauncher stands in for the detached runner: it records the
// sessions it was asked to start and starts nothing.
type recordingLauncher struct {
	mu  sync.Mutex
	ids []string
}

func (l *recordingLauncher) Launch(id string) (int, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, id)
	return 4242, "", nil
}

func TestBoardDraftSettingsCopyRunDelete(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	cmd := func(args ...string) (string, error) {
		var out strings.Builder
		err := run(ctx, append(args, "--db", dbPath), &out)
		return out.String(), err
	}
	session := func(t *testing.T, id string) store.Session {
		t.Helper()
		db, err := store.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s, err := db.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	out, err := cmd("board", "draft", "--goal", "count the errors", "--root", root, "--workers", "2", "--non-streaming")
	if err != nil {
		t.Fatal(err, out)
	}
	draft := sessionLine.FindStringSubmatch(out)[1]
	if s := session(t, draft); !s.Draft || !s.EndedAt.IsZero() {
		t.Fatalf("draft %+v", s)
	}
	// Settings: printed as JSON, changed with --set, refused with the field.
	out, err = cmd("board", "settings", draft, "--set", `{"workers":3,"escalation.unanswered":"hold"}`, "--by", "person (test)")
	if err != nil || !strings.HasPrefix(out, "changed: escalation.unanswered, workers\n") {
		t.Fatalf("settings --set: %v\n%s", err, out)
	}
	var vals map[string]any
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &vals); err != nil || vals["workers"] != float64(3) {
		t.Fatalf("settings JSON: %v %v", err, vals["workers"])
	}
	if out, err = cmd("board", "settings", draft, "--set", `{"workers":99}`); err == nil || !strings.Contains(err.Error(), "workers") {
		t.Fatalf("bad workers: %v\n%s", err, out)
	}
	if _, err = cmd("board", "settings", draft, "--set", `[1]`); err == nil {
		t.Fatal("--set took a non-object")
	}
	// Copy, then delete the copy.
	out, err = cmd("board", "copy", draft)
	if err != nil {
		t.Fatal(err, out)
	}
	cp := sessionLine.FindStringSubmatch(out)[1]
	if s := session(t, cp); !s.Draft || s.CopiedFrom != draft || s.ConfigJSON != session(t, draft).ConfigJSON {
		t.Fatalf("copy %+v", s)
	}
	if out, err = cmd("board", "delete", cp); err != nil || !strings.Contains(out, "deleted draft "+cp) {
		t.Fatalf("delete: %v %s", err, out)
	}
	if _, err = cmd("board", "settings", cp); err == nil {
		t.Fatal("the deleted copy is still there")
	}

	// Run --detach: marks the draft run and starts the runner, then returns.
	l := &recordingLauncher{}
	old := runnerLauncher
	runnerLauncher = func(string) (board.Launcher, error) { return l, nil }
	defer func() { runnerLauncher = old }()
	out, err = cmd("board", "run", draft, "--detach", "--started-by", "viewer")
	if err != nil || !strings.Contains(out, "runner: started in the background (pid 4242)") || !strings.Contains(out, "run by person (viewer)") {
		t.Fatalf("run --detach: %v\n%s", err, out)
	}
	if len(l.ids) != 1 || l.ids[0] != draft {
		t.Fatalf("launched %v", l.ids)
	}
	if s := session(t, draft); s.Draft {
		t.Fatal("still a draft after the run")
	}
	if _, err = cmd("board", "delete", draft); err == nil || !strings.Contains(err.Error(), "not a draft") {
		t.Fatalf("deleted a session that was run: %v", err)
	}
	if _, err = cmd("board", "settings", draft, "--set", `{"workers":1}`); err == nil {
		t.Fatal("changed the settings of a session that was run")
	}
	if _, err = cmd("board", "run", "--detach", "--goal", "g", "--root", root); err == nil {
		t.Fatal("--detach without a session id")
	}

	// Run in the foreground: a second draft runs to the end with its
	// settings.
	out, err = cmd("board", "draft", "--goal", "count the errors", "--root", root, "--workers", "1", "--non-streaming")
	if err != nil {
		t.Fatal(err, out)
	}
	second := sessionLine.FindStringSubmatch(out)[1]
	if out, err = cmd("board", "run", second, "--quiet"); err != nil || !regexp.MustCompile(`outcome:\s+goal_met`).MatchString(out) {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if out, err = cmd("board", "run", second, "--workers", "3"); err == nil {
		t.Fatalf("run with config flags: %s", out)
	}
	if err := run(ctx, []string{"board", "copy"}, io.Discard); err == nil {
		t.Fatal("copy without a session")
	}
}
