package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := db.CreateRun(ctx, Run{ID: "run1", StartedAt: start, Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}

	b := ledger.NewBuilder("run1", nil)
	rows := b.Add(llm.UserText("task"), 0)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: "plan", Signature: "s"},
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`)},
	}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "hit", true)}}, 1)...)
	for i := range rows {
		rows[i].CreatedAt = start
	}
	if err := db.AppendRows(ctx, rows...); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendRows(ctx, rows[0]); err == nil {
		t.Fatal("duplicate row id accepted; rows must be append-only and unique")
	}

	in, out := 120, 30
	calls := []Call{
		{RunID: "run1", Step: 1, StartedAt: start, Latency: 1500 * time.Millisecond, InputTokens: &in, OutputTokens: &out,
			EstViewTokens: 10, EstFullTokens: 10, View: []policy.ViewItem{{RowID: "r0", State: ledger.StateFull, Tokens: 1}}, StopReason: "tool_use"},
		{RunID: "run1", Step: 2, StartedAt: start, Latency: time.Second, EstViewTokens: 8, EstFullTokens: 12,
			View: []policy.ViewItem{{RowID: "r3", State: ledger.StateMasked, Tokens: 4}}, PolicyError: "x"},
	}
	for _, c := range calls {
		if err := db.RecordCall(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	ds := []policy.Decision{{RowID: "r3", State: ledger.StateMasked, Text: "[masked]", Reason: "old"}}
	if err := db.RecordDecisions(ctx, "run1", 2, ds); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishRun(ctx, "run1", start.Add(time.Minute), "completed", "", "answer"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Reopen to prove it is on disk.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	gotRows, err := db.Rows(ctx, "run1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotRows, rows) {
		t.Fatalf("rows differ:\n got %+v\nwant %+v", gotRows, rows)
	}
	gotCalls, err := db.Calls(ctx, "run1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotCalls, calls) {
		t.Fatalf("calls differ:\n got %+v\nwant %+v", gotCalls, calls)
	}
	if gotCalls[1].InputTokens != nil {
		t.Fatal("unreported usage should load as nil")
	}
	gotDs, err := db.Decisions(ctx, "run1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotDs, ds) {
		t.Fatalf("decisions differ: %+v", gotDs)
	}
	r, err := db.GetRun(ctx, "run1")
	if err != nil {
		t.Fatal(err)
	}
	if r.TerminalReason != "completed" || r.FinalText != "answer" || !r.EndedAt.Equal(start.Add(time.Minute)) || r.ConfigJSON != "{}" {
		t.Fatalf("run = %+v", r)
	}
	runs, err := db.Runs(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v", runs, err)
	}
}

func TestFileModeAndPragmas(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateRun(ctx, Run{ID: "run1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	// Windows has no Unix mode bits: Perm reports 0666 for any writable file
	// and the database is protected by its directory's ACL. There the test
	// only checks the files exist and are writable.
	wantMode := os.FileMode(0o600)
	if runtime.GOOS == "windows" {
		wantMode = 0o666
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if mode := st.Mode().Perm(); mode != wantMode {
			t.Errorf("%s mode = %o, want %o", filepath.Base(p), mode, wantMode)
		}
	}

	// An existing, wider file is narrowed on open.
	old := filepath.Join(dir, "old.db")
	if err := os.WriteFile(old, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o644); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(old)
	if err != nil {
		t.Fatal(err)
	}
	db2.Close()
	if st, _ := os.Stat(old); st.Mode().Perm() != wantMode {
		t.Errorf("existing file mode = %o, want %o", st.Mode().Perm(), wantMode)
	}

	// A fresh connection (not the one Open used) still has the pragmas.
	db.db.SetMaxOpenConns(2)
	conns := make([]*sql.Conn, 2)
	for i := range conns {
		if conns[i], err = db.db.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	for i, c := range conns {
		var fk, timeout int
		var journal string
		if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if fk != 1 || timeout != 5000 || journal != "wal" {
			t.Errorf("connection %d: foreign_keys=%d busy_timeout=%d journal_mode=%s", i, fk, timeout, journal)
		}
	}
}

// Paths with spaces, "#" and (where the platform allows it in a name) a
// backslash reach SQLite as plain file names: the database is the very file
// Open created and narrowed, and no stray file appears beside it.
func TestOpenAwkwardPaths(t *testing.T) {
	ctx := context.Background()
	names := []string{"a b#c.db", "x%20y.db"}
	if runtime.GOOS != "windows" {
		names = append(names, `back\slash.db`)
	}
	for _, name := range names {
		dir := filepath.Join(t.TempDir(), "dir with space #1")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		db, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := db.CreateRun(ctx, Run{ID: "run1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), name) {
				t.Errorf("%s: stray file %q beside the database", name, e.Name())
			}
		}
		db, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.GetRun(ctx, "run1"); err != nil {
			t.Errorf("%s: run not found on reopen: %v", name, err)
		}
		db.Close()
	}
}

// A "?" in a file name needs a file: URI; the documented escape works.
func TestOpenURIWithQuestionMark(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(`"?" is not allowed in Windows file names`)
	}
	dir := t.TempDir()
	db, err := Open("file:" + filepath.ToSlash(dir) + "/q%3Fx.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateRun(context.Background(), Run{ID: "run1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := os.Stat(filepath.Join(dir, "q?x.db")); err != nil {
		t.Fatalf("database not at the escaped name: %v", err)
	}
}
