package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

// writeV1 creates a version 1 database (the original schema, user_version 0)
// at path with one finished run, two rows, a call and a decision, using the
// driver directly so nothing of this package's migration runs.
func writeV1(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	stmts := []string{
		schemaV1,
		`INSERT INTO runs (id, started_at, ended_at, task, model, policy, token_counter, terminal_reason, final_text, config_json)
			VALUES ('old1', '2026-12-21T10:00:00Z', '2026-12-21T10:01:00Z', 'count errors', 'm', 'none', 'est', 'completed', 'done', '{"x":1}')`,
		`INSERT INTO rows (run_id, id, seq, msg, step, role, kind, tokens, text, block_json, created_at)
			VALUES ('old1', 'r0', 0, 0, 0, 'user', 'text', 3, 'count errors', '{"type":"text","text":"count errors"}', '2026-12-21T10:00:00Z')`,
		`INSERT INTO rows (run_id, id, seq, msg, step, role, kind, tokens, text, block_json, created_at)
			VALUES ('old1', 'r1', 1, 1, 1, 'assistant', 'text', 1, 'done', '{"type":"text","text":"done"}', '2026-12-21T10:00:30Z')`,
		`INSERT INTO calls (run_id, step, started_at, latency_ms, input_tokens, est_view_tokens, est_full_tokens, view_json)
			VALUES ('old1', 1, '2026-12-21T10:00:01Z', 900, 50, 3, 3, '[{"row":"r0","state":"full","tokens":3}]')`,
		`INSERT INTO decisions (run_id, step, row_id, state) VALUES ('old1', 1, 'r0', 'full')`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func tableInfo(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	tables, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		tables.Scan(&n)
		names = append(names, n)
	}
	tables.Close()
	out := map[string][]string{}
	for _, n := range names {
		cols, err := db.Query(`SELECT name, type, "notnull", COALESCE(dflt_value,''), pk FROM pragma_table_info(?)`, n)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var name, typ, dflt string
			var notnull, pk int
			cols.Scan(&name, &typ, &notnull, &dflt, &pk)
			out[n] = append(out[n], strings.Join([]string{name, typ, dflt}, " ")+map[int]string{0: "", 1: " NOT NULL"}[notnull]+map[bool]string{true: " PK"}[pk > 0])
		}
		cols.Close()
	}
	return out
}

func TestMigrateVersion1InPlace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "v1.db")
	writeV1(t, path)

	// Read-only cannot upgrade, so it refuses clearly instead of failing on a
	// missing column later.
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "af runs --db") {
		t.Fatalf("read-only open of a version 1 file: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := userVersion(ctx, db.db); v != SchemaVersion {
		t.Fatalf("user_version = %d", v)
	}
	r, err := db.GetRun(ctx, "old1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Task != "count errors" || r.FinalText != "done" || r.ConfigJSON != `{"x":1}` || r.EndedAt.IsZero() {
		t.Fatalf("run lost data: %+v", r)
	}
	if r.RunLinks != (RunLinks{AxesJSON: "{}", Mode: ModeForward}) {
		t.Fatalf("new run columns not defaulted: %+v", r.RunLinks)
	}
	rows, err := db.Rows(ctx, "old1")
	if err != nil || len(rows) != 2 || rows[0].Origin != "" || rows[1].Text() != "done" {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	calls, err := db.Calls(ctx, "old1")
	if err != nil || len(calls) != 1 || *calls[0].InputTokens != 50 || calls[0].EstOverheadTokens != 0 || calls[0].Calibration != nil {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
	sums, total, err := db.ListRuns(ctx, 10, 0, 100)
	if err != nil || total != 1 || sums[0].Mode != ModeForward || sums[0].Calls != 1 {
		t.Fatalf("ListRuns = %+v %d %v", sums, total, err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("mode after upgrade: %v %v", st.Mode(), err)
		}
	}
	migrated := tableInfo(t, db.db)
	db.Close()

	// A migrated database has exactly the tables and columns of a new one.
	fresh, err := Open(filepath.Join(dir, "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	if want := tableInfo(t, fresh.db); !reflect.DeepEqual(migrated, want) {
		t.Fatalf("migrated schema differs from fresh:\nmigrated %v\nfresh    %v", migrated, want)
	}
	for _, table := range []string{"aux_calls", "groups", "sessions", "tasks", "findings", "events"} {
		if _, ok := migrated[table]; !ok {
			t.Errorf("table %s missing", table)
		}
	}
	fresh.Close()

	// Opening again is a no-op, and the read-only path now works.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.FindRun(ctx, "old1"); err != nil {
		t.Fatal(err)
	}
}

func TestFailedMigrationLeavesDatabaseUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "odd.db")
	writeV1(t, path)
	// A version 1 file that already has one of the new columns makes the
	// upgrade fail part way through.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`ALTER TABLE calls ADD COLUMN calibration REAL`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "upgrade from version 1") {
		t.Fatalf("Open = %v", err)
	}
	raw, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var v, aux, cols int
	raw.QueryRow(`PRAGMA user_version`).Scan(&v)
	raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'aux_calls'`).Scan(&aux)
	raw.QueryRow(`SELECT count(*) FROM pragma_table_info('runs') WHERE name = 'parent_run_id'`).Scan(&cols)
	if v != 0 || aux != 0 || cols != 0 {
		t.Fatalf("partial upgrade left behind: user_version=%d aux_calls=%d parent_run_id=%d", v, aux, cols)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("Open = %v", err)
	}
	if _, err := OpenReadOnly(path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("OpenReadOnly = %v", err)
	}
}

func TestReadOnlyRefusesNonAfFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(path); err == nil || !strings.Contains(err.Error(), "no runs table") {
		t.Fatalf("OpenReadOnly = %v", err)
	}
}

// A version 2 database (the step before context edits) upgrades in place:
// its rows read with no edit marker and group edits can be stored.
func TestMigrateVersion2InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v2.db")
	writeV1(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{migrateV1toV2, `PRAGMA user_version = 2`,
		`INSERT INTO rows (run_id, id, seq, msg, step, role, kind, tokens, text, block_json, created_at, origin)
			VALUES ('old1', 'r2', 2, 2, 1, 'user', 'text', 1, 'more', '{"type":"text","text":"more"}', '2026-12-21T10:00:40Z', 'p9')`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("read-only open of v2: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	db.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != SchemaVersion {
		t.Fatalf("user_version = %d", v)
	}
	rows, err := db.Rows(ctx, "old1")
	if err != nil || len(rows) != 3 || rows[2].Origin != "p9" || rows[2].Edit != "" {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	e := GroupEdit{GroupID: "g1", SHA256: "abc", Name: "drop", Note: "n", JSON: `{"name":"drop"}`}
	if err := db.RecordGroupEdit(ctx, e); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordGroupEdit(ctx, e); err != nil {
		t.Fatalf("again: %v", err)
	}
	got, err := db.GroupEdits(ctx, "g1")
	if err != nil || len(got) != 1 || got[0] != e {
		t.Fatalf("group edits = %+v, %v", got, err)
	}
	// A marked row round-trips.
	if err := db.AppendRows(ctx, ledger.Row{RunID: "old1", ID: "r3", Seq: 3, Msg: 3, Step: 1, Role: "user", Kind: ledger.KindText,
		Block: llm.TextBlock("x"), Edit: ledger.EditInserted}); err != nil {
		t.Fatal(err)
	}
	rows, _ = db.Rows(ctx, "old1")
	if rows[3].Edit != ledger.EditInserted {
		t.Fatalf("edit marker lost: %+v", rows[3])
	}
}
