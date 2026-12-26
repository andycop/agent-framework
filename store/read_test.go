package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

// seedRun writes a small finished run: task, an assistant turn with thinking,
// text and a tool call, an error tool result, then a second call that masked
// the result.
func seedRun(t *testing.T, db *DB, id string, start time.Time) []ledger.Row {
	t.Helper()
	ctx := context.Background()
	if err := db.CreateRun(ctx, Run{ID: id, StartedAt: start, Task: strings.Repeat("task ", 100), Model: "m", Policy: "mask", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	b := ledger.NewBuilder(id, nil)
	rows := b.Add(llm.UserText("task"), 0)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: "plan"},
		llm.TextBlock("I will grep."),
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"x","path":"logs"}`)},
	}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText("c1", strings.Repeat("hit\n", 500), true)}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, 2)...)
	if err := db.AppendRows(ctx, rows...); err != nil {
		t.Fatal(err)
	}
	in1, out1, in2, out2 := 500, 20, 900, 10
	full := func(r ledger.Row) policy.ViewItem {
		return policy.ViewItem{RowID: r.ID, State: ledger.StateFull, Tokens: r.Tokens}
	}
	calls := []Call{
		{RunID: id, Step: 1, StartedAt: start, Latency: time.Second, InputTokens: &in1, OutputTokens: &out1,
			EstViewTokens: rows[0].Tokens, EstFullTokens: rows[0].Tokens, View: []policy.ViewItem{full(rows[0])}, StopReason: "tool_use"},
		{RunID: id, Step: 2, StartedAt: start.Add(time.Second), Latency: 2 * time.Second, InputTokens: &in2, OutputTokens: &out2,
			EstViewTokens: 30, EstFullTokens: 600, View: []policy.ViewItem{full(rows[0]), full(rows[1]), full(rows[2]), full(rows[3]),
				{RowID: rows[4].ID, State: ledger.StateMasked, Tokens: 8}}, StopReason: "end_turn", PolicyError: ""},
	}
	for _, c := range calls {
		if err := db.RecordCall(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordDecisions(ctx, id, 2, []policy.Decision{{RowID: rows[4].ID, State: ledger.StateMasked, Text: "[grep x masked]", Reason: "old result"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishRun(ctx, id, start.Add(5*time.Second), "completed", "", "done"); err != nil {
		t.Fatal(err)
	}
	return rows
}

func newSeeded(t *testing.T) (string, []ledger.Row) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rows := seedRun(t, w, "run1", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	if err := w.CreateRun(context.Background(), Run{ID: "run2", StartedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), Task: "empty", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path, rows
}

func TestReadHelpers(t *testing.T) {
	ctx := context.Background()
	path, rows := newSeeded(t)
	db, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	list, total, err := db.ListRuns(ctx, 10, 0, 12)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(list) != 2 || list[0].ID != "run2" || list[1].ID != "run1" {
		t.Fatalf("list = %+v total %d", list, total)
	}
	r1 := list[1]
	if r1.Task != "task task ta" || r1.TaskChars != 500 || r1.Calls != 2 || r1.Turns != 2 ||
		r1.InputTokens != 1400 || r1.OutputTokens != 30 || r1.ReportedCalls != 2 || r1.EstViewTokens != rows[0].Tokens+30 ||
		r1.TerminalReason != "completed" || r1.EndedAt.IsZero() {
		t.Fatalf("summary = %+v", r1)
	}
	if list[0].Calls != 0 || !list[0].EndedAt.IsZero() {
		t.Fatalf("empty run summary = %+v", list[0])
	}
	page, total, err := db.ListRuns(ctx, 1, 1, 0)
	if err != nil || total != 2 || len(page) != 1 || page[0].ID != "run1" {
		t.Fatalf("page = %+v, %d, %v", page, total, err)
	}

	infos, truncated, err := db.RunRows(ctx, "run1", 10, 0)
	if err != nil || truncated || len(infos) != len(rows) {
		t.Fatalf("rows = %d, %v, %v", len(infos), truncated, err)
	}
	res := infos[4]
	if res.Kind != "tool_result" || !res.IsError || res.ToolName != "grep" || res.Chars != 2000 || res.Preview != "hit\nhit\nhi" {
		t.Fatalf("result row = %+v", res)
	}
	if infos[3].Args != `{"pattern":"x","path":"logs"}` || infos[3].IsError {
		t.Fatalf("tool_use row = %+v", infos[3])
	}
	if few, truncated, _ := db.RunRows(ctx, "run1", 10, 2); len(few) != 2 || !truncated {
		t.Fatalf("row limit: %d %v", len(few), truncated)
	}

	calls, truncated, err := db.RunCalls(ctx, "run1", 0)
	if err != nil || truncated || len(calls) != 2 || len(calls[1].View) != 5 || calls[1].View[4].State != ledger.StateMasked {
		t.Fatalf("calls = %+v, %v, %v", calls, truncated, err)
	}
	ds, _, err := db.RunDecisions(ctx, "run1", 0, 0)
	if err != nil || len(ds) != 1 || ds[0].Step != 2 || ds[0].Text != "" || ds[0].Reason != "old result" {
		t.Fatalf("decisions = %+v, %v", ds, err)
	}

	rc, err := db.GetRowContent(ctx, "run1", "r4", 0)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Text != strings.Repeat("hit\n", 500) || rc.Truncated || rc.Block == "" || len(rc.Decisions) != 1 || rc.Decisions[0].Text != "[grep x masked]" {
		t.Fatalf("row content = %+v", rc)
	}
	rc, err = db.GetRowContent(ctx, "run1", "r4", 100)
	if err != nil || !rc.Truncated || len(rc.Text) != 100 || rc.Block != "" {
		t.Fatalf("clipped row content: truncated=%v len=%d block=%q err=%v", rc.Truncated, len(rc.Text), rc.Block, err)
	}
	if _, err := db.GetRowContent(ctx, "run1", "r99", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if _, err := db.FindRun(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	detail, err := db.GetRunDetail(ctx, "run1", DetailLimits{PreviewChars: 5})
	if err != nil || detail.Run.ID != "run1" || len(detail.Rows) != len(rows) || detail.Rows[0].Preview != "task" ||
		len(detail.Calls) != 2 || len(detail.Decisions) != 1 || !detail.Ended || detail.Version == "" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	if _, err := db.GetRunDetail(ctx, "nope", DetailLimits{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run detail: %v", err)
	}
	v, ended, err := db.RunVersion(ctx, "run1")
	if err != nil || !ended || v == "" {
		t.Fatalf("version %q %v %v", v, ended, err)
	}
	if _, _, err := db.RunVersion(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run version: %v", err)
	}
}

func fileSum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func TestOpenReadOnlyRefusesWrites(t *testing.T) {
	ctx := context.Background()
	path, _ := newSeeded(t)
	before := fileSum(t, path)
	st, _ := os.Stat(path)
	db, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`INSERT INTO runs (id, started_at, task, model, policy, token_counter) VALUES ('x','t','t','m','p','c')`,
		`DELETE FROM rows`,
		`PRAGMA query_only = 0; DELETE FROM rows`,
		`CREATE TABLE x (a)`,
	} {
		if _, err := db.db.ExecContext(ctx, q); err == nil {
			t.Errorf("write accepted on read-only store: %s", q)
		}
	}
	if err := db.CreateRun(ctx, Run{ID: "x", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "c"}); err == nil {
		t.Error("CreateRun accepted on read-only store")
	}
	if _, _, err := db.ListRuns(ctx, 10, 0, 0); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if fileSum(t, path) != before {
		t.Error("database file changed")
	}
	if st2, _ := os.Stat(path); st2.Mode() != st.Mode() {
		t.Errorf("mode changed: %v -> %v", st.Mode(), st2.Mode())
	}
}

func TestOpenReadOnlyNeverCreates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.db")
	if _, err := OpenReadOnly(path); err == nil {
		t.Fatal("opened a missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing database was created: %v", err)
	}
	if _, err := OpenReadOnly(dir); err == nil {
		t.Fatal("opened a directory")
	}
}

func TestReadOnlyDSNAwkwardPaths(t *testing.T) {
	ctx := context.Background()
	names := []string{"a b#c.db", "x%20y.db"}
	if runtime.GOOS != "windows" {
		names = append(names, "q?x.db")
	}
	for _, name := range names {
		dir := filepath.Join(t.TempDir(), "dir with space #1")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		w, err := Open("file:" + strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(filepath.ToSlash(path), "%", "%25"), "?", "%3F"), "#", "%23"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := w.CreateRun(ctx, Run{ID: "run1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
			t.Fatal(err)
		}
		w.Close()
		db, err := OpenReadOnly(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := db.FindRun(ctx, "run1"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		db.Close()
	}
	dsn, err := readOnlyDSN(filepath.Join(t.TempDir()))
	if err == nil {
		t.Fatalf("directory accepted: %s", dsn)
	}
}

// A reader opened read-only keeps working while another connection writes in
// WAL mode: it sees each commit, it is not blocked by an open write
// transaction, and it never sees uncommitted rows.
func TestReadDuringConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CreateRun(ctx, Run{ID: "live", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// An open, uncommitted write transaction does not block the reader.
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rows (run_id, id, seq, msg, step, role, kind, tokens, text, block_json, created_at)
		VALUES ('live','r0',0,0,0,'user','text',1,'x','{}','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rows, _, err := r.RunRows(ctx, "live", 0, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("read during open write tx: %d rows, %v", len(rows), err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("reader waited %s for the writer", d)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rows, _, err := r.RunRows(ctx, "live", 0, 0); err != nil || len(rows) != 1 {
		t.Fatalf("after commit: %d rows, %v", len(rows), err)
	}

	// A writer appending in a loop while readers poll.
	const n = 60
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= n; i++ {
			row := ledger.Row{RunID: "live", ID: ledger.RowID(i), Seq: i, Msg: i, Step: i, Role: llm.RoleAssistant,
				Kind: ledger.KindText, Tokens: 1, Block: llm.TextBlock(fmt.Sprint(i)), CreatedAt: time.Now()}
			if err := w.AppendRows(ctx, row); err != nil {
				t.Error(err)
				return
			}
			if err := w.RecordCall(ctx, Call{RunID: "live", Step: i, StartedAt: time.Now(), View: []policy.ViewItem{{RowID: "r0", State: ledger.StateFull, Tokens: 1}}}); err != nil {
				t.Error(err)
				return
			}
		}
		if err := w.FinishRun(ctx, "live", time.Now(), "completed", "", ""); err != nil {
			t.Error(err)
		}
	}()
	last := 0
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		rows, _, err := r.RunRows(ctx, "live", 0, 0)
		if err != nil {
			t.Fatalf("read during write: %v", err)
		}
		if len(rows) < last {
			t.Fatalf("row count went backwards: %d after %d", len(rows), last)
		}
		last = len(rows)
		if _, _, err := r.ListRuns(ctx, 10, 0, 0); err != nil {
			t.Fatalf("list during write: %v", err)
		}
		if _, ended, err := r.RunVersion(ctx, "live"); err != nil {
			t.Fatal(err)
		} else if ended {
			break
		}
	}
	wg.Wait()
	rows, _, err = r.RunRows(ctx, "live", 0, 0)
	if err != nil || len(rows) != n+1 {
		t.Fatalf("final rows = %d, %v", len(rows), err)
	}
	calls, _, err := r.RunCalls(ctx, "live", 0)
	if err != nil || len(calls) != n {
		t.Fatalf("final calls = %d, %v", len(calls), err)
	}

	// The writer goes away (its close checkpoints the WAL) and a new writer
	// process starts a run later: the long-lived reader still sees it.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ListRuns(ctx, 10, 0, 0); err != nil {
		t.Fatalf("read after writer closed: %v", err)
	}
	w2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	if err := w2.CreateRun(ctx, Run{ID: "later", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FindRun(ctx, "later"); err != nil {
		t.Fatalf("reader missed a run written by a new writer: %v", err)
	}
}

// A reader opened on a WAL database that no writer has open (no -wal or -shm
// beside it) works, and a writer that starts afterwards is seen.
func TestReadOnlyBeforeWriter(t *testing.T) {
	ctx := context.Background()
	path, _ := newSeeded(t)
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("%s still present after the writer closed: %v", suffix, err)
		}
	}
	r, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.FindRun(ctx, "run1"); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CreateRun(ctx, Run{ID: "run3", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FindRun(ctx, "run3"); err != nil {
		t.Fatalf("reader missed a commit from a writer that started later: %v", err)
	}
}
