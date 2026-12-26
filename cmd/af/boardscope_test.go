package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// A board agent's scope comes from the session's root (the runner's
// WorkingDir) and its file tools from the factory's tools.Root of the same
// root; both are resolved by capability.ResolveFolder. These tests run a
// worker's read_file end to end, with the root given relative, through a
// symlink and with a trailing slash, on every way a board session starts:
// af board run, af chat (the viewer's chat start runs af chat), and a step
// fork of a board run.

// readingTeam: the planner adds one task and then finishes; the worker
// reads api.log, then completes with what it read.
func readingTeam(role, first string, n int, last string) (string, [][2]string) {
	switch role {
	case board.RolePlanner:
		if n > 0 {
			return "ok", nil
		}
		if strings.Contains(first, "TASKS: none yet") {
			return "", [][2]string{{"add_task", `{"title":"read the log","calls":5}`}}
		}
		return "", [][2]string{{"finish_goal", `{"summary":"read it"}`}}
	case board.RoleWorker:
		switch n {
		case 0:
			return "", [][2]string{{"read_file", `{"path":"api.log"}`}}
		case 1:
			return "", [][2]string{{"complete_task", `{"status":"done","result":"read"}`}}
		}
		return "done", nil
	}
	return "?", nil
}

// rootForms makes the corpus reachable as a relative path and through a
// symlink, and returns the resolved folder. The test's working directory
// is changed to the corpus's parent.
func rootForms(t *testing.T, root string) (relative, symlinked, real string) {
	t.Helper()
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(real)
	link := filepath.Join(base, "corpus-link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("cannot make a symlink here: %v", err)
	}
	t.Chdir(base)
	return filepath.Base(real), "corpus-link" + string(filepath.Separator), real
}

// checkWorkerRead checks every run of the session: no gate refusal, the
// scope recorded as the resolved root, and a worker whose read_file
// returned the file.
func checkWorkerRead(t *testing.T, dbPath, sessionID, real string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runs, err := db.SessionRuns(ctx, sessionID, 100)
	if err != nil || len(runs) == 0 {
		t.Fatalf("session %s runs: %d, %v", sessionID, len(runs), err)
	}
	read := false
	for _, r := range runs {
		if gd, _ := db.GateDecisions(ctx, r.ID); len(gd) != 0 {
			t.Fatalf("run %s (%s): gate decisions %+v", r.ID, r.AgentRole, gd)
		}
		p, _ := db.RunProvenance(ctx, r.ID)
		if len(p.Scope) != 1 || p.Scope[0].Location != real {
			t.Fatalf("run %s (%s): scope %+v, want %s", r.ID, r.AgentRole, p.Scope, real)
		}
		if r.AgentRole != board.RoleWorker {
			continue
		}
		rows, _ := db.Rows(ctx, r.ID)
		for _, row := range rows {
			if row.Kind == ledger.KindToolResult && row.ToolName == "read_file" {
				if row.Block.IsError || !strings.Contains(row.Text(), "ERROR x") {
					t.Fatalf("worker read_file: %q (error %v)", row.Text(), row.Block.IsError)
				}
				read = true
			}
		}
	}
	if !read {
		t.Fatal("no worker read_file result")
	}
}

func TestBoardRunRootFormsShareOneScope(t *testing.T) {
	root, dbPath, _ := boardEnv(t, readingTeam)
	relative, symlinked, real := rootForms(t, root)
	for _, form := range []string{relative, symlinked, real + string(filepath.Separator)} {
		var out strings.Builder
		err := run(context.Background(), []string{"board", "run", "--goal", "read the log", "--root", form, "--db", dbPath,
			"--non-streaming", "--workers", "1", "--worker-tools", "read_file", "--planner-tools", "none", "--max-model-calls", "30"}, &out)
		if err != nil {
			t.Fatalf("root %q: %v\n%s", form, err, out.String())
		}
		m := sessionLine.FindStringSubmatch(out.String())
		if m == nil {
			t.Fatalf("root %q: no session\n%s", form, out.String())
		}
		checkWorkerRead(t, dbPath, m[1], real)
	}
}

func TestChatStartedBoardSharesOneScope(t *testing.T) {
	var mu sync.Mutex
	var session string
	respond := func(role, first string, n int, last string) (string, [][2]string) {
		if role != board.RoleChat {
			return readingTeam(role, first, n, last)
		}
		mu.Lock()
		defer mu.Unlock()
		if m := postedRe.FindStringSubmatch(last); m != nil && session == "" {
			session = m[1]
			return "", [][2]string{{"wait_session", `{"session_id":"` + session + `","seconds":30}`}}
		}
		if strings.Contains(last, "read the log") {
			return "", [][2]string{{"post_goal", `{"goal":"Read the log"}`}}
		}
		return "Done.", nil
	}
	root, dbPath, _ := boardEnv(t, respond)
	_, symlinked, real := rootForms(t, root)
	err := run(context.Background(), []string{"chat", "--message", "please read the log", "--root", symlinked, "--workers", "1",
		"--worker-tools", "read_file", "--planner-tools", "none", "--non-streaming", "--db", dbPath}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if session == "" {
		t.Fatal("the chat posted no session")
	}
	runDraft(t, dbPath, session)
	checkWorkerRead(t, dbPath, session, real)
}

func TestStepForkOfABoardWorkerSharesOneScope(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, readingTeam)
	relative, symlinked, real := rootForms(t, root)
	var out strings.Builder
	if err := run(ctx, []string{"board", "run", "--goal", "read the log", "--root", relative, "--db", dbPath, "--non-streaming",
		"--workers", "1", "--worker-tools", "read_file", "--planner-tools", "none", "--max-model-calls", "30"}, &out); err != nil {
		t.Fatal(err, out.String())
	}
	sessionID := sessionLine.FindStringSubmatch(out.String())[1]
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	runs, _ := db.SessionRuns(ctx, sessionID, 100)
	db.Close()
	worker := ""
	for _, r := range runs {
		if r.AgentRole == board.RoleWorker {
			worker = r.ID
		}
	}
	if worker == "" {
		t.Fatal("no worker run")
	}
	out.Reset()
	if err := run(ctx, []string{"fork", "--from", worker, "--at", "2", "--root", symlinked, "--db", dbPath}, &out); err != nil {
		t.Fatalf("step fork: %v\n%s", err, out.String())
	}
	db, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	forkID := ""
	all, _ := db.Runs(ctx)
	for _, r := range all {
		if r.ParentRunID == worker {
			forkID = r.ID
		}
	}
	if forkID == "" {
		t.Fatalf("no fork run found:\n%s", out.String())
	}
	p, _ := db.RunProvenance(ctx, forkID)
	if len(p.Scope) != 1 || p.Scope[0].Location != real {
		t.Fatalf("fork scope %+v, want %s", p.Scope, real)
	}
}
