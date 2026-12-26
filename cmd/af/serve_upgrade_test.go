package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/store"
)

// af serve --in-container --write on a version 6 database upgrades it
// before serving and says so; without --write it says what to run; a
// newer one stops the start.
func TestServeInContainerUpgradesAnOlderDatabase(t *testing.T) {
	if store.SchemaVersion != 7 {
		t.Skipf("the version 6 file is built from version 7; the schema is now %d", store.SchemaVersion)
	}
	defer func(m []string, u func() error) { containerMarkers, makeUndumpable = m, u }(containerMarkers, makeUndumpable)
	makeUndumpable = func() error { return nil }
	dir := t.TempDir()
	marker := filepath.Join(dir, ".containerenv")
	os.WriteFile(marker, nil, 0o600)
	containerMarkers = []string{marker}
	db := filepath.Join(dir, "af.db")
	if d, err := store.Open(db); err != nil {
		t.Fatal(err)
	} else {
		d.Close()
	}
	exec := func(stmts ...string) {
		raw, err := sql.Open("sqlite", db)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		for _, s := range stmts {
			if _, err := raw.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	exec(`DROP TABLE agent_calls`, `ALTER TABLE sessions DROP COLUMN copied_from`, `ALTER TABLE sessions DROP COLUMN draft`, `PRAGMA user_version = 6`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	serveOnce := func(n string, write bool) (string, error) {
		args := []string{"serve", "--in-container", "--db", db, "--settings", filepath.Join(dir, "settings.json"),
			"--addr", "127.0.0.1:" + freePort(t), "--claim-socket", filepath.Join(dir, n, "claim.sock")}
		if write {
			args = append(args, "--write")
		}
		var out strings.Builder
		err := run(ctx, args, &out)
		return out.String(), err
	}
	out, err := serveOnce("s1", false)
	if err != nil || !strings.Contains(out, "DATABASE NOT UPGRADED: the database is version 6") || !strings.Contains(out, "./run app up") {
		t.Fatalf("read-only start: %v\n%s", err, out)
	}
	out, err = serveOnce("s2", true)
	want := "database upgraded from version 6 to 7; a copy of the old file is at " + db + ".before-v7"
	if err != nil || !strings.Contains(out, want) || strings.Contains(out, "NOT UPGRADED") {
		t.Fatalf("write start: %v\n%s", err, out)
	}
	if _, err := os.Stat(db + ".before-v7"); err != nil {
		t.Fatal(err)
	}
	if d, err := store.OpenReadOnly(db); err != nil {
		t.Fatalf("after the start the page cannot read it: %v", err)
	} else {
		d.Close()
	}
	exec(`PRAGMA user_version = 8`)
	if out, err := serveOnce("s3", true); err == nil || !strings.Contains(err.Error(), "newer than this af reads") {
		t.Fatalf("newer: %v\n%s", err, out)
	}
}
