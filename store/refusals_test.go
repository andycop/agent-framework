package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A version 12 database is refused read-only and upgraded in place: its
// sessions have no refusals, and new ones can be kept.
func TestMigrateVersion12InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v12.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateSession(ctx, Session{ID: "S1", Goal: "old goal"}, Actor{}))
	db.Close()
	raw, err := sql.Open("sqlite", path)
	must(err)
	for _, s := range []string{`DROP TABLE refusals`, `DROP TABLE settings_changes`, `ALTER TABLE board_decisions DROP COLUMN why`, `ALTER TABLE board_decisions DROP COLUMN evidence`, `ALTER TABLE findings DROP COLUMN headline`, `ALTER TABLE tasks DROP COLUMN uses_json`, `ALTER TABLE tasks DROP COLUMN used_json`, `ALTER TABLE session_reports DROP COLUMN uses_json`,
		`PRAGMA user_version = 12`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 12") {
		t.Fatalf("read-only open of v12: %v", err)
	}
	db, err = Open(path)
	must(err)
	defer db.Close()
	if s, err := db.GetSession(ctx, "S1"); err != nil || s.Goal != "old goal" {
		t.Fatalf("%+v %v", s, err)
	}
	if n, err := db.SessionRefusals(ctx); err != nil || len(n) != 0 {
		t.Fatalf("%v %v", n, err)
	}
	var l RefusalLog
	must(l.Add(ctx, db, Refusal{At: time.Now(), Kind: RefusalJob, SessionID: "S1", Method: "AddTask", Reason: strings.Repeat("x", 600)}))
	rs, err := db.Refusals(ctx, "S1", 10)
	if err != nil || len(rs) != 1 || len(rs[0].Reason) != maxRefusalText || rs[0].Count != 1 || rs[0].At.IsZero() {
		t.Fatalf("%+v %v", rs, err)
	}
	must(db.AddSettingsChange(ctx, SettingsChange{At: time.Now(), By: "person", ChangesJSON: "[]"}))
	if cs, err := db.SettingsChanges(ctx, 10); err != nil || len(cs) != 1 || cs[0].By != "person" {
		t.Fatalf("%+v %v", cs, err)
	}
}

// Past its limit a source's refusals are one row that counts them.
func TestRefusalsOfOneSourceAreCapped(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var l RefusalLog
	for range MaxRefusals + 250 {
		if err := l.Add(ctx, db, Refusal{At: time.Now(), Kind: RefusalJob, Job: "1", SessionID: "S1", Agent: "worker-1", Method: "AddTask", Reason: "no"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Flush(ctx, db); err != nil {
		t.Fatal(err)
	}
	rs, err := db.Refusals(ctx, "", 1000)
	if err != nil || len(rs) != MaxRefusals+1 || rs[0].Count != 250 || rs[0].Method != "" || rs[0].SessionID != "S1" {
		t.Fatalf("%d rows, newest %+v, %v", len(rs), rs[0], err)
	}
	if n, err := db.SessionRefusals(ctx); err != nil || n["S1"] != MaxRefusals+250 {
		t.Errorf("counted %v %v", n, err)
	}
}
