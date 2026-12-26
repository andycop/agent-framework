package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/policy"
)

func newRun(t *testing.T) (*DB, string) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateRun(context.Background(), Run{ID: "r", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p",
		TokenCounter: "e", ConfigJSON: `{"max_turns":3,"system":["s"]}`}); err != nil {
		t.Fatal(err)
	}
	return db, "r"
}

// With the store's single connection, a context cancelled in the middle of
// a write transaction rolls the transaction back and frees the connection:
// nothing of it is kept and the next write goes through at once.
func TestCancelledTransactionRollsBackAndFreesConnection(t *testing.T) {
	db, run := newRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO decisions (run_id, step, row_id, state) VALUES (?, 1, 'half', 'full')`, run); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := tx.ExecContext(ctx, `INSERT INTO decisions (run_id, step, row_id, state) VALUES (?, 1, 'other', 'full')`, run); err == nil {
		t.Fatal("write after cancel succeeded")
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("commit after cancel succeeded")
	}

	// The next write and read are not blocked by the dead transaction.
	done := make(chan error, 1)
	go func() {
		wctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		done <- db.RecordDecisions(wctx, run, 2, []policy.Decision{{RowID: "next", State: "full"}})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the next write is blocked")
	}
	if ds, err := db.Decisions(context.Background(), run, 1); err != nil || len(ds) != 0 {
		t.Fatalf("cancelled transaction kept %+v (%v)", ds, err)
	}
	if ds, _ := db.Decisions(context.Background(), run, 2); len(ds) != 1 {
		t.Fatalf("next write: %+v", ds)
	}

	// The same through a store method: an already-cancelled write fails and
	// leaves nothing behind.
	dead, stop := context.WithCancel(context.Background())
	stop()
	if err := db.RecordDecisions(dead, run, 3, []policy.Decision{{RowID: "x", State: "full"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write: %v", err)
	}
	if ds, _ := db.Decisions(context.Background(), run, 3); len(ds) != 0 {
		t.Fatalf("cancelled write kept %+v", ds)
	}
}

func TestCallAtAndMergeRunConfig(t *testing.T) {
	ctx := context.Background()
	db, run := newRun(t)
	for _, step := range []int{1, 2} {
		if err := db.RecordCall(ctx, Call{RunID: run, Step: step, StartedAt: time.Now(), EstViewTokens: step * 10,
			View: []policy.ViewItem{{RowID: "r0", State: "full", Tokens: step}}}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := db.CallAt(ctx, run, 2)
	if err != nil || c.Step != 2 || c.EstViewTokens != 20 || len(c.View) != 1 || c.View[0].Tokens != 2 {
		t.Fatalf("CallAt = %+v, %v", c, err)
	}
	if _, err := db.CallAt(ctx, run, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing call: %v", err)
	}
	same := false
	if err := db.MergeRunConfig(ctx, run, map[string]any{"view_same_as_parent": &same, "view_difference": "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.MergeRunConfig(ctx, run, map[string]any{"view_difference": "y"}); err != nil {
		t.Fatal(err)
	}
	r, _ := db.GetRun(ctx, run)
	for _, want := range []string{`"max_turns":3`, `"system":["s"]`, `"view_same_as_parent":false`, `"view_difference":"y"`} {
		if !strings.Contains(r.ConfigJSON, want) {
			t.Fatalf("config lacks %s: %s", want, r.ConfigJSON)
		}
	}
	if err := db.MergeRunConfig(ctx, "nope", map[string]any{"a": 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown run: %v", err)
	}
}
