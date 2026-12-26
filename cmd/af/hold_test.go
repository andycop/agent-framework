package main

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// A session the chat starts waits for the person (hold) unless told
// otherwise; af board run keeps default_after unless --unanswered says
// hold; --resume refuses a session that is not parked.
func TestUnansweredDefaultsAndResume(t *testing.T) {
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
	unanswered := func(id string) string {
		t.Helper()
		db, err := store.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		sess, _ := db.GetSession(ctx, id)
		b, err := board.LoadBrief(ctx, db, sess)
		if err != nil || b.Escalation == nil {
			t.Fatalf("brief %+v %v", b, err)
		}
		return b.Escalation.Unanswered
	}
	var out strings.Builder
	for flag, want := range map[string]string{"": board.UnansweredDefaultAfter, "hold": board.UnansweredHold} {
		args := []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming", "--workers", "1"}
		if flag != "" {
			args = append(args, "--unanswered", flag)
		}
		out.Reset()
		if err := run(ctx, args, &out); err != nil {
			t.Fatal(err)
		}
		id := sessionLine.FindStringSubmatch(out.String())[1]
		if got := unanswered(id); got != want {
			t.Fatalf("board run --unanswered %q: %q, want %q", flag, got, want)
		}
		// Ended, not parked: nothing to resume.
		if err := run(ctx, []string{"board", "run", "--resume", id, "--db", dbPath}, io.Discard); err == nil || !strings.Contains(err.Error(), "has ended") {
			t.Fatalf("resume of an ended session: %v", err)
		}
	}
	if err := run(ctx, []string{"board", "run", "--goal", "g", "--root", root, "--db", dbPath, "--unanswered", "sometimes"}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("--unanswered sometimes: %v", err)
	}

	out.Reset()
	err := run(ctx, []string{"chat", "--message", "please count the errors", "--root", root, "--workers", "1", "--non-streaming", "--db", dbPath}, &out)
	if err != nil || posted == "" {
		t.Fatalf("chat: %v %q\n%s", err, posted, out.String())
	}
	if got := unanswered(posted); got != board.UnansweredHold {
		t.Fatalf("a session the chat started: %q, want hold", got)
	}
}
