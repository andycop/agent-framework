package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeV5(t *testing.T, path string) {
	t.Helper()
	writeV4(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{migrateV4toV5, `PRAGMA user_version = 5`,
		`INSERT INTO tasks (session_id, id, title, status, created_at, result) VALUES ('Sold', 'T1', 'look', 'done', '2026-12-01T10:00:00Z', 'seven')`,
		`INSERT INTO findings (session_id, id, task_id, author, text, created_at) VALUES ('Sold', 'F1', 'T1', 'worker-1', 'seven errors', '2026-12-01T10:00:01Z')`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func v6Columns(t *testing.T, path string) (version, columns int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.QueryRow(`PRAGMA user_version`).Scan(&version)
	raw.QueryRow(`SELECT (SELECT count(*) FROM pragma_table_info('tasks') WHERE name IN ('replaces','replaced_by','invalid_reason','invalid_by'))
		+ (SELECT count(*) FROM pragma_table_info('findings') WHERE name IN ('retracted_at','retract_reason','retracted_by'))`).Scan(&columns)
	return version, columns
}

// A version 5 database is refused read-only and upgraded in place by a
// writing open; its tasks and findings read as never invalidated or
// retracted.
func TestMigrateVersion5InPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5.db")
	writeV5(t, path)
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("read-only open of v5: %v", err)
	}
	if v, n := v6Columns(t, path); v != 5 || n != 0 {
		t.Fatalf("read-only open changed the file: version %d, %d columns", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v, n := v6Columns(t, path); v != SchemaVersion || n != 7 {
		t.Fatalf("after upgrade: version %d, %d columns", v, n)
	}
	st, err := db.GetBoard(t.Context(), "Sold")
	if err != nil || len(st.Tasks) != 1 || st.Tasks[0].Result != "seven" || st.Tasks[0].ReplacedBy != "" || st.Tasks[0].InvalidReason != "" ||
		len(st.Findings) != 1 || st.Findings[0].Retracted() {
		t.Fatalf("old board %+v %v", st, err)
	}
}

// An upgrade that fails after its last statement leaves the database at
// version 5 with no new column, and a later open upgrades it cleanly.
func TestInterruptedMigrationV5toV6LeavesVersion5(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.db")
	writeV5(t, path)
	saved := migrations[5]
	migrations[5] = migrateV5toV6 + "\nINSERT INTO no_such_table VALUES (1);\n"
	_, err := Open(path)
	migrations[5] = saved
	if err == nil || !strings.Contains(err.Error(), "upgrade from version 5") {
		t.Fatalf("the broken upgrade: %v", err)
	}
	if v, n := v6Columns(t, path); v != 5 || n != 0 {
		t.Fatalf("partial upgrade left behind: version %d, %d columns", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if v, n := v6Columns(t, path); v != SchemaVersion || n != 7 {
		t.Fatalf("retry: version %d, %d columns", v, n)
	}
}

func TestInvalidateTaskAndRetractFinding(t *testing.T) {
	db, ctx := decisionDB(t)
	planner := Actor{Agent: "planner", RunID: "run-p"}
	t1, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "count all logs"}, 3, planner)
	t2, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "count api.log"}, 3, planner)
	if _, err := db.ClaimTask(ctx, "S1", t1.ID, "worker-1", Actor{Agent: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	f1, _ := db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: t1.ID, Text: "db.log has 3 errors"}, Actor{Agent: "worker-1"})

	old, repl, err := db.InvalidateTask(ctx, "S1", t1.ID, "only api.log counts", "planner wake 2", &Task{Title: "count api.log errors", Detail: "api.log only"}, 3, planner)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != TaskInvalidated || old.ClaimedBy != "worker-1" || old.ReplacedBy != repl.ID || repl.Replaces != t1.ID || repl.Status != TaskOpen {
		t.Fatalf("old %+v repl %+v", old, repl)
	}
	got, _ := db.GetTask(ctx, "S1", t1.ID)
	if got.Status != TaskInvalidated || got.InvalidReason != "only api.log counts" || got.InvalidBy != "planner wake 2" || got.ReplacedBy != "T3" || got.Result != "" {
		t.Fatalf("stored %+v", got)
	}
	if r, _ := db.GetTask(ctx, "S1", "T3"); r.Replaces != t1.ID {
		t.Fatalf("replacement %+v", r)
	}
	// The worker's late completion is refused: its result is not the answer.
	if _, err := db.CompleteTask(ctx, "S1", t1.ID, "worker-1", TaskDone, "4", nil, Actor{Agent: "worker-1"}); !errors.Is(err, ErrTaskState) {
		t.Fatalf("late completion: %v", err)
	}
	// Twice is refused; so is a replacement over max_tasks (the task is
	// then left as it was).
	if _, _, err := db.InvalidateTask(ctx, "S1", t1.ID, "again", "p", nil, 3, planner); !errors.Is(err, ErrTaskState) {
		t.Fatalf("second invalidation: %v", err)
	}
	if _, _, err := db.InvalidateTask(ctx, "S1", t2.ID, "x", "p", &Task{Title: "y"}, 3, planner); !errors.Is(err, ErrTaskLimit) {
		t.Fatalf("over the cap: %v", err)
	}
	if tk, _ := db.GetTask(ctx, "S1", t2.ID); tk.Status != TaskOpen {
		t.Fatalf("a refused invalidation changed the task: %+v", tk)
	}
	c, _ := db.CountTasks(ctx, "S1")
	if c.Invalidated != 1 || c.Total() != 3 || c.Active() != 2 {
		t.Fatalf("counts %+v", c)
	}
	// A waiting task's pending question is cancelled.
	db.ClaimTask(ctx, "S1", t2.ID, "worker-2", Actor{Agent: "worker-2"})
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: t2.ID, Kind: "worker_question", Question: "which?", Options: []string{"a", "b"},
		Default: "a", WaitUntil: time.Now().Add(time.Minute)}, "worker-2", Actor{Agent: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.InvalidateTask(ctx, "S1", t2.ID, "not needed", "p", nil, 3, planner); err != nil {
		t.Fatal(err)
	}
	if ds, _ := db.SessionDecisions(ctx, "S1"); len(ds) != 1 || ds[0].Status != DecisionCancelled {
		t.Fatalf("decisions %+v", ds)
	}

	rf, err := db.RetractFinding(ctx, "S1", f1.ID, "F2 shows db.log is out of scope", planner)
	if err != nil || !rf.Retracted() || rf.RetractedBy != "planner" {
		t.Fatalf("retract %+v %v", rf, err)
	}
	if _, err := db.RetractFinding(ctx, "S1", f1.ID, "again", planner); !errors.Is(err, ErrTaskState) {
		t.Fatalf("second retraction: %v", err)
	}
	if _, err := db.RetractFinding(ctx, "S1", "F9", "x", planner); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown finding: %v", err)
	}
	fs, _ := db.SessionFindings(ctx, "S1")
	if len(fs) != 1 || !fs[0].Retracted() || fs[0].Text != "db.log has 3 errors" || fs[0].RetractReason == "" {
		t.Fatalf("findings %+v", fs)
	}
	evs, _ := db.SessionEventsOfTypes(ctx, "S1", 0, 0, EventTaskInvalidated, EventFindingRetracted)
	if len(evs) != 3 || !strings.Contains(evs[0].DataJSON, `"replaced_by":"T3"`) || evs[0].RunID != "run-p" {
		t.Fatalf("events %+v", evs)
	}
}
