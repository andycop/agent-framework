package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// fakeBoardServer is an OpenAI-compatible endpoint (non-streaming) that
// plays the planner, workers, reviewer and chat agent from the system prompt
// of each request. respond decides a reply from the role, the first user
// message and the number of assistant replies so far.
type fakeBoardServer struct {
	mu      sync.Mutex
	bodies  []string
	respond func(role, first string, n int, last string) (text string, calls [][2]string)
}

func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
		return sb.String()
	}
	return ""
}

func (f *fakeBoardServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(raw))
	f.mu.Unlock()
	var body struct {
		Messages []map[string]any `json:"messages"`
	}
	json.Unmarshal(raw, &body)
	role, first, last, n := "", "", "", 0
	for _, m := range body.Messages {
		text := contentText(m["content"])
		switch m["role"] {
		case "system":
			switch {
			case strings.Contains(text, "You are the PLANNER"):
				role = board.RolePlanner
			case strings.Contains(text, "You are a WORKER"):
				role = board.RoleWorker
			case strings.Contains(text, "You are the REVIEWER"):
				role = board.RoleReviewer
			case strings.Contains(text, "You are the CHAT"):
				role = board.RoleChat
			}
		case "user":
			if first == "" {
				first = text
			}
		case "assistant":
			n++
		}
		last = text
	}
	text, calls := f.respond(role, first, n, last)
	msg := map[string]any{"role": "assistant", "content": text}
	finish := "stop"
	if len(calls) > 0 {
		var tcs []map[string]any
		for i, c := range calls {
			tcs = append(tcs, map[string]any{"id": fmt.Sprintf("call_%d_%d", n, i), "type": "function",
				"function": map[string]any{"name": c[0], "arguments": c[1]}})
		}
		msg["tool_calls"], msg["content"], finish = tcs, nil, "tool_calls"
	}
	w.Header().Set("content-type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": finish}}})
}

// simpleTeam plans two tasks, completes each, then finishes.
func simpleTeam(role, first string, n int, _ string) (string, [][2]string) {
	switch role {
	case board.RolePlanner:
		if n > 0 {
			return "ok", nil
		}
		if strings.Contains(first, "TASKS: none yet") {
			return "", [][2]string{{"add_task", `{"title":"count errors","calls":6}`}, {"add_task", `{"title":"list ids","calls":4}`}}
		}
		return "", [][2]string{{"finish_goal", `{"summary":"there are 7 errors"}`}}
	case board.RoleWorker:
		if n > 0 {
			return "done", nil
		}
		return "", [][2]string{{"complete_task", `{"status":"done","result":"worked"}`}}
	}
	return "?", nil
}

func boardEnv(t *testing.T, respond func(string, string, int, string) (string, [][2]string)) (root, dbPath string, srv *fakeBoardServer) {
	t.Helper()
	srv = &fakeBoardServer{respond: respond}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	root = t.TempDir()
	os.WriteFile(filepath.Join(root, "api.log"), []byte("ERROR x\n"), 0o644)
	dbPath = filepath.Join(t.TempDir(), "af.db")
	t.Setenv("AF_BASE_URL", strings.Replace(ts.URL, "http://", "http://user:secret@", 1)+"/v1")
	t.Setenv("AF_MODEL", "m1")
	t.Setenv("AF_API_KEY", "sk-very-secret")
	return root, dbPath, srv
}

var sessionLine = regexp.MustCompile(`session:\s+(S[0-9.-]+)`)

func TestBoardRunShowListAndFork(t *testing.T) {
	ctx := context.Background()
	root, dbPath, srv := boardEnv(t, simpleTeam)
	var out strings.Builder
	err := run(ctx, []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming",
		"--workers", "1", "--decomposition", "fine", "--wake", "every_n", "--wake-every", "2", "--worker-tools", "read_file,grep",
		"--planner-tools", "none", "--max-model-calls", "50", "--temperature", "0.1"}, &out)
	if err != nil {
		t.Fatal(err, out.String())
	}
	m := sessionLine.FindStringSubmatch(out.String())
	if m == nil || !strings.Contains(out.String(), "outcome:  goal_met") || !strings.Contains(out.String(), "there are 7 errors") {
		t.Fatalf("output:\n%s", out.String())
	}
	id := m[1]

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := db.GetSession(ctx, id)
	cfg, err := board.ParseConfig(sess.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Decomposition != "fine" || cfg.Workers != 1 || cfg.WakeRule != "every_n" || cfg.WakeEvery != 2 ||
		strings.Join(cfg.Worker.Tools, ",") != "read_file,grep" || len(cfg.Planner.Tools) != 0 || cfg.Planner.Model != "m1" ||
		cfg.Limits.MaxModelCalls != 50 || cfg.Reviewer.Temperature == nil || *cfg.Reviewer.Temperature != 0.1 {
		t.Fatalf("config %s", sess.ConfigJSON)
	}
	var axes map[string]any
	json.Unmarshal([]byte(sess.AxesJSON), &axes)
	if axes["decomposition"] != "fine" || axes["workers"] != float64(1) || axes["planner.tools"] == nil {
		t.Fatalf("axes %s", sess.AxesJSON)
	}
	runs, _ := db.SessionRuns(ctx, id, 100)
	for _, r := range runs {
		full, _ := db.GetRun(ctx, r.ID)
		if strings.Contains(full.ConfigJSON, "secret") || strings.Contains(full.ConfigJSON, "user:") {
			t.Fatal("secret recorded")
		}
	}
	if strings.Contains(sess.ConfigJSON, "secret") {
		t.Fatal("secret in session config")
	}
	// The planner's request carried the fine hint and no file tools.
	sawPlanner := false
	for _, b := range srv.bodies {
		if strings.Contains(b, "You are the PLANNER") {
			sawPlanner = true
			if !strings.Contains(b, "prefers it FINE") || strings.Contains(b, `"name":"list_dir"`) {
				t.Fatal("planner request lacks the fine hint or has file tools")
			}
		}
	}
	if !sawPlanner {
		t.Fatal("no planner request")
	}
	db.Close()

	out.Reset()
	if err := run(ctx, []string{"board", "show", id, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"goal:     count the errors", "outcome goal_met", "T1", "T2", "worker-1", "result: worked",
		"final answer:", "there are 7 errors", "session_ended", "planner", "decomposition=fine",
		"calls:    work budget (workers and reviewer): 4 of 50 calls spent, 0 reserved by 0 task(s) in flight, 46 free; planner: ", " calls, not counted",
		"used 2 of 6 calls", "used 2 of 4 calls"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := run(ctx, []string{"board", "list", "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "2/2") {
		t.Fatalf("list: %v\n%s", err, out.String())
	}

	// A root fork: same goal, one setting changed, both in one new group.
	out.Reset()
	if err := run(ctx, []string{"board", "run", "--from", id, "--workers", "2", "--label", "workers 1 vs 2", "--db", dbPath, "--quiet"}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	m = sessionLine.FindStringSubmatch(out.String())
	if m == nil || strings.Contains(out.String(), "planner wake 1") {
		t.Fatalf("fork output:\n%s", out.String())
	}
	db, _ = store.Open(dbPath)
	defer db.Close()
	fork, _ := db.GetSession(ctx, m[1])
	parent, _ := db.GetSession(ctx, id)
	if fork.ParentSessionID != id || fork.Goal != "count the errors" || fork.GroupID == "" || parent.GroupID != fork.GroupID ||
		fork.AxesJSON != `{"workers":2}` || fork.Outcome != board.OutcomeGoalMet {
		t.Fatalf("fork %+v parent %+v", fork, parent)
	}
	g, err := db.GetGroup(ctx, fork.GroupID)
	if err != nil || g.Label != "workers 1 vs 2" {
		t.Fatalf("group %+v %v", g, err)
	}
	if gs, _ := db.GroupSessions(ctx, fork.GroupID); len(gs) != 2 {
		t.Fatalf("group sessions %+v", gs)
	}
}

func TestBoardRunExistingSession(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root, cfg.NonStreaming = root, true
	sess, err := board.CreateSession(ctx, db, "a goal", cfg, store.Session{}, store.Actor{Agent: "chat"})
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"board", "run", "--session", sess.ID, "--workers", "3", "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("--session with config flags accepted")
	}
	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--session", sess.ID, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "outcome:  goal_met") {
		t.Fatalf("output:\n%s", out.String())
	}
	if err := run(ctx, []string{"board", "run", "--session", sess.ID, "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("ran a finished session again")
	}
}

func TestBoardRunRejectsBadFlags(t *testing.T) {
	root, dbPath, _ := boardEnv(t, simpleTeam)
	for args, want := range map[string]string{
		"--decomposition tiny": "decomposition must be one of",
		"--wake sometimes":     "wake_rule must be one of",
		"--worker-tools rm":    `unknown tool "rm"`,
		"--workers 0":          "--workers must be at least 1",
		"--workers 40":         "workers must be 1 to 32",
		"--max-wall-time 0s":   "--max-wall-time must be above zero",
		"--decider andy":       "goal_decider",
	} {
		a := append([]string{"board", "run", "--goal", "g", "--root", root, "--db", dbPath}, strings.Fields(args)...)
		if err := run(context.Background(), a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	if err := run(context.Background(), []string{"board", "run", "--root", root, "--db", dbPath}, io.Discard); err == nil {
		t.Error("missing goal accepted")
	}
	if err := run(context.Background(), []string{"board", "nope"}, io.Discard); err == nil {
		t.Error("unknown subcommand accepted")
	}
}

func TestBoardStopListAndDetachedLog(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root, cfg.NonStreaming = root, true
	waiting, _ := board.CreateSession(ctx, db, "never taken on", cfg, store.Session{}, store.Actor{Agent: "chat"})
	orphan, _ := board.CreateSession(ctx, db, "runner died", cfg, store.Session{}, store.Actor{Agent: "chat"})
	db.StartSession(ctx, orphan.ID, map[string]any{"pid": 4242}, store.Actor{Agent: board.RunnerAgent})
	detached, _ := board.CreateSession(ctx, db, "a goal", cfg, store.Session{}, store.Actor{Agent: "chat"})
	db.Close()

	var out strings.Builder
	if err := run(ctx, []string{"board", "list", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "still running (3):") || !strings.Contains(out.String(), "pid 4242") || !strings.Contains(out.String(), "none yet") {
		t.Fatalf("list:\n%s", out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"board", "stop", waiting.ID, "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "had no runner; ended as cancelled") {
		t.Fatalf("stop waiting: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "stop", orphan.ID, "--wait", "0s", "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "--force") {
		t.Fatalf("stop orphan: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "stop", orphan.ID, "--wait", "0s", "--force", "--reason", "runner gone", "--db", dbPath}, &out); err != nil ||
		!strings.Contains(out.String(), "ended by force as cancelled") {
		t.Fatalf("force: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "stop", orphan.ID, "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "had already ended (cancelled)") {
		t.Fatalf("stop again: %v\n%s", err, out.String())
	}
	if err := run(ctx, []string{"board", "stop", "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("stop without a session id")
	}

	// A --detached-log that is not a runner log beside the database is
	// reported at start and never touched: outside the folder, or a link.
	strayDir := t.TempDir()
	stray := filepath.Join(strayDir, "af-board-x.log")
	os.WriteFile(stray, nil, 0o600)
	strayLink := filepath.Join(filepath.Dir(dbPath), "logs", "af-board-link.log")
	os.Mkdir(filepath.Dir(strayLink), 0o700)
	paths := []string{stray}
	if os.Symlink(stray, strayLink) == nil {
		paths = append(paths, strayLink)
	}
	for _, p := range paths {
		out.Reset()
		run(ctx, []string{"board", "run", "--session", "nope", "--db", dbPath, "--detached-log", p}, &out)
		if !strings.Contains(out.String(), "detached log ignored, it will not be touched") {
			t.Errorf("%s: no refusal note:\n%s", p, out.String())
		}
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was touched: %v", p, err)
		}
	}

	// A detached runner leaves the answer out of its log and removes the
	// log when the session ends without error.
	os.Mkdir(filepath.Join(filepath.Dir(dbPath), "logs"), 0o700)
	logPath := filepath.Join(filepath.Dir(dbPath), "logs", "af-board-x.log")
	os.WriteFile(logPath, nil, 0o600)
	out.Reset()
	if err := run(ctx, []string{"board", "run", "--session", detached.ID, "--db", dbPath, "--detached-log", logPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "outcome:  goal_met") || strings.Contains(out.String(), "there are 7 errors") {
		t.Fatalf("detached output:\n%s", out.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("log of a clean session kept: %v", err)
	}
	out.Reset()
	if err := run(ctx, []string{"board", "list", "--db", dbPath}, &out); err != nil || strings.Contains(out.String(), "still running") {
		t.Fatalf("list after: %v\n%s", err, out.String())
	}
}
