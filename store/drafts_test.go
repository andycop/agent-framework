package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func writeV6(t *testing.T, path string) {
	t.Helper()
	writeV5(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{migrateV5toV6, `PRAGMA user_version = 6`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// v7Parts counts the version 7 additions: the two session columns and the
// agent_calls table.
func v7Parts(t *testing.T, path string) (version, parts int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.QueryRow(`PRAGMA user_version`).Scan(&version)
	raw.QueryRow(`SELECT (SELECT count(*) FROM pragma_table_info('sessions') WHERE name IN ('draft','copied_from'))
		+ (SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'agent_calls')`).Scan(&parts)
	return version, parts
}

// A version 6 database is refused read-only and upgraded in place by a
// writing open; its sessions read as never drafts and never copied.
func TestMigrateVersion6InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v6.db")
	writeV6(t, path)
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 6") {
		t.Fatalf("read-only open of v6: %v", err)
	}
	if v, n := v7Parts(t, path); v != 6 || n != 0 {
		t.Fatalf("read-only open changed the file: version %d, %d parts", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v, n := v7Parts(t, path); v != SchemaVersion || n != 3 {
		t.Fatalf("after upgrade: version %d, %d parts", v, n)
	}
	s, err := db.GetSession(ctx, "Sold")
	if err != nil || s.Draft || s.CopiedFrom != "" || s.Goal != "old goal" {
		t.Fatalf("old session %+v %v", s, err)
	}
	if err := db.SetAgentCall(ctx, "Sold", "worker-1", "r1", CallIn); err != nil {
		t.Fatal(err)
	}
	if cs, err := db.AgentCalls(ctx, "Sold"); err != nil || cs["worker-1"].State != CallIn {
		t.Fatalf("call state %+v %v", cs, err)
	}
}

// An upgrade that fails after its last statement leaves version 6 with
// nothing added, and a later open upgrades it cleanly.
func TestInterruptedMigrationV6toV7LeavesVersion6(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.db")
	writeV6(t, path)
	saved := migrations[6]
	migrations[6] = migrateV6toV7 + "\nINSERT INTO no_such_table VALUES (1);\n"
	_, err := Open(path)
	migrations[6] = saved
	if err == nil || !strings.Contains(err.Error(), "upgrade from version 6") {
		t.Fatalf("the broken upgrade: %v", err)
	}
	if v, n := v7Parts(t, path); v != 6 || n != 0 {
		t.Fatalf("partial upgrade left behind: version %d, %d parts", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if v, n := v7Parts(t, path); v != SchemaVersion || n != 3 {
		t.Fatalf("retry: version %d, %d parts", v, n)
	}
}
