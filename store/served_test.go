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

// A version 7 database is refused read-only and upgraded in place: its
// runs read as served model unknown, and a served model can be recorded.
func TestMigrateVersion7InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v7.db")
	writeV6(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{migrateV6toV7, `PRAGMA user_version = 7`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 7") {
		t.Fatalf("read-only open of v7: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateRun(ctx, Run{ID: "r1", StartedAt: time.Now(), Model: "opus-latest", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if m, err := db.ServedModel(ctx, "r1"); err != nil || m != "" {
		t.Fatalf("served before: %q %v", m, err)
	}
	if err := db.SetServedModel(ctx, "r1", []string{"claude-opus-5-6", "", "claude-opus-5-6", "claude-opus-5-7"}); err != nil {
		t.Fatal(err)
	}
	if m, err := db.ServedModel(ctx, "r1"); err != nil || m != "claude-opus-5-6, claude-opus-5-7" {
		t.Fatalf("served after: %q %v", m, err)
	}
}
