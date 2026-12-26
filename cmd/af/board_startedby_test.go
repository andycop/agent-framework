package main

import (
	"context"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// --started-by on af board run and af chat: refused outside the label
// rules, recorded on the session (session_created) and on every agent run,
// inherited by a runner started without it, and shown by af board show.
func TestBoardAndChatStartedBy(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var posted string
	respond := func(role, first string, n int, last string) (string, [][2]string) {
		if role != board.RoleChat {
			return simpleTeam(role, first, n, last)
		}
		mu.Lock()
		defer mu.Unlock()
		if m := postedRe.FindStringSubmatch(last); m != nil && posted == "" {
			posted = m[1]
			return "", [][2]string{{"wait_session", `{"session_id":"` + posted + `","seconds":30}`}}
		}
		if strings.Contains(last, "count the errors") {
			return "", [][2]string{{"post_goal", `{"goal":"Count the ERROR lines"}`}}
		}
		return "done", nil
	}
	root, dbPath, _ := boardEnv(t, respond)
	for _, bad := range []string{"viewer;rm", "naïve", strings.Repeat("x", 81)} {
		if err := run(ctx, []string{"board", "run", "--goal", "g", "--root", root, "--db", dbPath, "--started-by", bad}, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "board run: --started-by") {
			t.Fatalf("board run %q: %v", bad, err)
		}
		if err := run(ctx, []string{"chat", "--message", "hi", "--root", root, "--db", dbPath, "--started-by", bad}, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "chat: --started-by") {
			t.Fatalf("chat %q: %v", bad, err)
		}
	}

	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming",
		"--workers", "1", "--started-by", "viewer:agent:Ann B_1"}, &out); err != nil {
		t.Fatal(err)
	}
	m := sessionLine.FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("output:\n%s", out.String())
	}
	direct := m[1]
	out.Reset()
	if err := run(ctx, []string{"board", "show", direct, "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "started by: viewer:agent:Ann B_1\n") {
		t.Fatalf("board show: %v\n%s", err, out.String())
	}

	out.Reset()
	err := run(ctx, []string{"chat", "--message", "please count the errors", "--root", root, "--workers", "1", "--non-streaming",
		"--started-by", "viewer", "--db", dbPath}, &out)
	if err != nil || posted == "" {
		t.Fatalf("chat: %v %q\n%s", err, posted, out.String())
	}
	runDraft(t, dbPath, posted) // af board run without --started-by: the runs take the session's
	chatRun := regexp.MustCompile(`run: (\S+)`).FindStringSubmatch(out.String())
	if chatRun == nil {
		t.Fatalf("chat output:\n%s", out.String())
	}

	db, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for id, want := range map[string]string{direct: "viewer:agent:Ann B_1", posted: "viewer"} {
		sess, err := db.GetSession(ctx, id)
		if err != nil || sess.StartedBy != want {
			t.Fatalf("session %s: StartedBy %q, want %q (%v)", id, sess.StartedBy, want, err)
		}
		runs, err := db.SessionRuns(ctx, id, 0)
		if err != nil || len(runs) == 0 {
			t.Fatalf("session %s runs: %d %v", id, len(runs), err)
		}
		for _, r := range runs {
			if r.StartedBy != want {
				t.Fatalf("session %s run %s: StartedBy %q, want %q", id, r.ID, r.StartedBy, want)
			}
		}
	}
	if r, err := db.FindRun(ctx, chatRun[1]); err != nil || !strings.Contains(r.ConfigJSON, `"started_by":"viewer"`) {
		t.Fatalf("chat run: %v %s", err, r.ConfigJSON)
	}

	// Without the flag nothing is recorded.
	out.Reset()
	if err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming", "--workers", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	plain := sessionLine.FindStringSubmatch(out.String())[1]
	if sess, _ := db.GetSession(ctx, plain); sess.StartedBy != "" {
		t.Fatalf("plain session StartedBy %q", sess.StartedBy)
	}
	out.Reset()
	run(ctx, []string{"board", "show", plain, "--db", dbPath}, &out)
	if strings.Contains(out.String(), "started by") {
		t.Fatalf("board show of a plain session:\n%s", out.String())
	}
}
