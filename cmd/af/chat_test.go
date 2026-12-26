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

var postedRe = regexp.MustCompile(`[Ss]ession (S[0-9.-]+)`)

// runDraft does what the person does with a draft the chat made: af board
// run SESSION, here to the end.
func runDraft(t *testing.T, dbPath, id string) string {
	t.Helper()
	var out strings.Builder
	if err := run(context.Background(), []string{"board", "run", id, "--db", dbPath, "--quiet"}, &out); err != nil {
		t.Fatalf("board run %s: %v\n%s", id, err, out.String())
	}
	return out.String()
}

func TestChatOneShotContinueAndREPL(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var session string
	respond := func(role, first string, n int, last string) (string, [][2]string) {
		if role != board.RoleChat {
			return simpleTeam(role, first, n, last)
		}
		mu.Lock()
		defer mu.Unlock()
		if m := postedRe.FindStringSubmatch(last); m != nil && session == "" {
			session = m[1]
			return "The draft is ready: review and run it.", nil
		}
		switch {
		case strings.Contains(last, "count the errors"):
			return "", [][2]string{{"post_goal", `{"goal":"Count the ERROR lines"}`}}
		case strings.Contains(last, "how did it go"):
			return "", [][2]string{{"wait_session", `{"session_id":"` + session + `","seconds":30}`}}
		case strings.Contains(last, "Final answer"):
			return "The team says: there are 7 errors.", nil
		case strings.Contains(last, "thanks"):
			if !strings.Contains(first, "count the errors") {
				return "lost the conversation", nil
			}
			return "You are welcome.", nil
		}
		return "Hello. What should the team look into?", nil
	}
	root, dbPath, _ := boardEnv(t, respond)

	if err := run(ctx, []string{"chat", "--message", "hi", "--db", dbPath}, io.Discard); err == nil || !strings.Contains(err.Error(), "root is required") {
		t.Fatalf("chat without a root: %v", err)
	}
	var out strings.Builder
	err := run(ctx, []string{"chat", "--message", "please count the errors", "--root", root, "--workers", "1", "--non-streaming",
		"--endpoint-name", "lab", "--db", dbPath}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "The draft is ready") || session == "" {
		t.Fatalf("output:\n%s", out.String())
	}
	m := regexp.MustCompile(`run: (\S+)`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("no run id:\n%s", out.String())
	}
	first := m[1]
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := db.GetSession(ctx, session)
	db.Close()
	cfg, _ := board.ParseConfig(sess.ConfigJSON)
	// Role models the person did not choose stay empty: the endpoint's
	// default when run, not the chat's own model.
	if !sess.Draft || !sess.EndedAt.IsZero() || cfg.Workers != 1 || cfg.Root == "" || cfg.Endpoint != "lab" ||
		cfg.Planner.Model != "" || cfg.Worker.Model != "" || cfg.Reviewer.Model != "" {
		t.Fatalf("draft %+v", sess)
	}
	// The person runs it, then asks.
	runDraft(t, dbPath, session)
	out.Reset()
	if err := run(ctx, []string{"chat", "--continue", first, "--message", "how did it go?", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "The team says: there are 7 errors.") {
		t.Fatalf("output after the run:\n%s", out.String())
	}
	db, _ = store.Open(dbPath)
	sess, _ = db.GetSession(ctx, session)
	db.Close()
	if sess.Draft || sess.Outcome != board.OutcomeGoalMet {
		t.Fatalf("session %+v", sess)
	}

	// --continue reuses the recorded board settings: no --root needed.
	out.Reset()
	if err := run(ctx, []string{"chat", "--continue", first, "--message", "thanks", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "You are welcome.") {
		t.Fatalf("continue output:\n%s", out.String())
	}

	// The REPL chains turns: the second line continues the first.
	chatStdin = strings.NewReader("hello\nthanks\n/quit\nnever sent\n")
	defer func() { chatStdin = nil }()
	out.Reset()
	if err := run(ctx, []string{"chat", "--root", root, "--non-streaming", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Count(got, "run: ") != 2 || !strings.Contains(got, "What should the team look into?") || strings.Contains(got, "never sent") {
		t.Fatalf("repl output:\n%s", got)
	}
	ids := regexp.MustCompile(`run: (\S+)`).FindAllStringSubmatch(got, -1)
	db, _ = store.Open(dbPath)
	defer db.Close()
	second, _ := db.FindRun(ctx, ids[1][1])
	if second.ParentRunID != ids[0][1] || second.AgentRole != board.RoleChat {
		t.Fatalf("repl chain: %+v", second)
	}
	// "thanks" in the REPL is answered without the first conversation, since
	// this REPL started a new one.
	if !strings.Contains(got, "lost the conversation") {
		t.Fatalf("repl second turn:\n%s", got)
	}
}

func TestChatLimitFlagsAreValidated(t *testing.T) {
	for _, f := range []string{"--max-goals-per-turn", "--max-running-sessions", "--max-sessions-per-conversation"} {
		err := run(context.Background(), []string{"chat", "--message", "hi", f, "0"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "must be at least 1") {
			t.Errorf("%s 0: %v", f, err)
		}
	}
}
