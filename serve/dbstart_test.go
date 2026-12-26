package serve

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/store"
)

// makeV6 writes a version 6 database at path: a current one with the
// version 7 additions taken out again, holding one board session.
func makeV6(t *testing.T, path string) {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{
		`DROP TABLE agent_calls`,
		`ALTER TABLE sessions DROP COLUMN copied_from`,
		`ALTER TABLE sessions DROP COLUMN draft`,
		`INSERT INTO sessions (id, goal, started_at, config_json) VALUES ('S-old', 'kept across the upgrade', '2026-12-01T10:00:00Z', '{}')`,
		`PRAGMA user_version = 6`,
	} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func setVersion(t *testing.T, path string, v int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("PRAGMA user_version = " + strconv.Itoa(v)); err != nil {
		t.Fatal(err)
	}
}

func versionOf(t *testing.T, path string) int {
	t.Helper()
	v, _, err := fileVersion(path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

const hint = "run the writing viewer"

func TestPrepareDatabaseUpgrades(t *testing.T) {
	if store.SchemaVersion != 7 {
		t.Skipf("makeV6 builds version 6 from version 7; the schema is now %d", store.SchemaVersion)
	}
	path := filepath.Join(t.TempDir(), "af.db")
	makeV6(t, path)
	if line, ok := DatabaseCheck(path); ok || !strings.Contains(line, "version 6") {
		t.Errorf("DatabaseCheck on version 6 = %q %v", line, ok)
	}
	// Read-only: left as it is, and the problem says what to run.
	r, err := PrepareDatabase(path, false, hint)
	if err != nil || r.From != 0 || !strings.Contains(r.Problem, "version 6") || !strings.Contains(r.Problem, hint) {
		t.Fatalf("read-only: %+v %v", r, err)
	}
	if versionOf(t, path) != 6 {
		t.Fatal("a read-only start upgraded the file")
	}
	if _, err := os.Lstat(DatabaseCopyPath(path)); err == nil {
		t.Fatal("a read-only start made a copy")
	}
	// Write: copied, then upgraded; the copy is the old file, private.
	r, err = PrepareDatabase(path, true, hint)
	if err != nil || r.Problem != "" || r.From != 6 || r.To != store.SchemaVersion || r.Copy != path+".before-v7" {
		t.Fatalf("write: %+v %v", r, err)
	}
	if versionOf(t, path) != store.SchemaVersion || versionOf(t, r.Copy) != 6 {
		t.Fatalf("versions: file %d, copy %d", versionOf(t, path), versionOf(t, r.Copy))
	}
	if st, err := os.Stat(r.Copy); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode: %v %v", st.Mode(), err)
	}
	db, err := store.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := db.GetSession(t.Context(), "S-old"); err != nil || s.Goal != "kept across the upgrade" {
		t.Errorf("session after the upgrade: %+v %v", s, err)
	}
	db.Close()
	if line, ok := DatabaseCheck(path); !ok {
		t.Errorf("DatabaseCheck after the upgrade = %q", line)
	}
	// Again: nothing to do, the copy untouched.
	before, _ := os.ReadFile(r.Copy)
	if r, err := PrepareDatabase(path, true, hint); err != nil || r.From != 0 || r.Problem != "" || r.Created {
		t.Fatalf("second start: %+v %v", r, err)
	}
	if after, _ := os.ReadFile(r.Copy); string(after) != string(before) {
		t.Fatal("the second start changed the copy")
	}
}

func TestPrepareDatabaseRefusals(t *testing.T) {
	if store.SchemaVersion != 7 {
		t.Skipf("makeV6 builds version 6 from version 7; the schema is now %d", store.SchemaVersion)
	}
	dir := t.TempDir()

	// A copy already there is never overwritten: no upgrade, and why.
	path := filepath.Join(dir, "a", "af.db")
	os.Mkdir(filepath.Dir(path), 0o700)
	makeV6(t, path)
	os.WriteFile(DatabaseCopyPath(path), []byte("earlier"), 0o600)
	r, err := PrepareDatabase(path, true, hint)
	if err != nil || r.From != 0 || !strings.Contains(r.Problem, "never overwritten") || !strings.Contains(r.Problem, hint) {
		t.Fatalf("existing copy: %+v %v", r, err)
	}
	if b, _ := os.ReadFile(DatabaseCopyPath(path)); string(b) != "earlier" || versionOf(t, path) != 6 {
		t.Fatal("the existing copy or the file was changed")
	}

	// An upgrade that fails leaves the file as it was (one transaction),
	// with the copy, and says so.
	bad := filepath.Join(dir, "b", "af.db")
	os.Mkdir(filepath.Dir(bad), 0o700)
	if db, err := store.Open(bad); err != nil {
		t.Fatal(err)
	} else {
		db.Close()
	}
	setVersion(t, bad, 6) // claims 6 but has the version 7 columns: the upgrade fails
	r, err = PrepareDatabase(bad, true, hint)
	if err != nil || r.From != 0 || !strings.Contains(r.Problem, "upgrade failed") || !strings.Contains(r.Problem, DatabaseCopyPath(bad)) {
		t.Fatalf("failed upgrade: %+v %v", r, err)
	}
	if versionOf(t, bad) != 6 {
		t.Fatal("a failed upgrade changed the version")
	}

	// Newer than this af: refused, untouched.
	newer := filepath.Join(dir, "c", "af.db")
	os.Mkdir(filepath.Dir(newer), 0o700)
	if db, err := store.Open(newer); err != nil {
		t.Fatal(err)
	} else {
		db.Close()
	}
	setVersion(t, newer, 8)
	stBefore, _ := os.Stat(newer)
	for _, write := range []bool{true, false} {
		if _, err := PrepareDatabase(newer, write, hint); err == nil || !strings.Contains(err.Error(), "newer than this af reads") {
			t.Errorf("newer (write %v): %v", write, err)
		}
	}
	if stAfter, _ := os.Stat(newer); versionOf(t, newer) != 8 || !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Error("the newer file was touched")
	}
	if _, err := os.Lstat(DatabaseCopyPath(newer)); err == nil {
		t.Error("a copy of the newer file was made")
	}

	// Not an af database: refused, untouched.
	other := filepath.Join(dir, "d", "af.db")
	os.Mkdir(filepath.Dir(other), 0o700)
	raw, err := sql.Open("sqlite", other)
	if err != nil {
		t.Fatal(err)
	}
	raw.Exec(`CREATE TABLE notes (x TEXT)`)
	raw.Close()
	if _, err := PrepareDatabase(other, true, hint); err == nil || !strings.Contains(err.Error(), "not an af database") {
		t.Errorf("not an af database: %v", err)
	}

	// Missing: made with write, left alone without.
	none := filepath.Join(dir, "e", "af.db")
	os.Mkdir(filepath.Dir(none), 0o700)
	if r, err := PrepareDatabase(none, false, hint); err != nil || r.Created {
		t.Errorf("missing, read-only: %+v %v", r, err)
	}
	if line, ok := DatabaseCheck(none); !ok {
		t.Errorf("DatabaseCheck on a missing file = %q", line)
	}
	if r, err := PrepareDatabase(none, true, hint); err != nil || !r.Created {
		t.Errorf("missing, write: %+v %v", r, err)
	}
}

// The page's fix for an older database is the one the server was given.
func TestUpgradeFixOnThePage(t *testing.T) {
	if store.SchemaVersion != 7 {
		t.Skipf("makeV6 builds version 6 from version 7; the schema is now %d", store.SchemaVersion)
	}
	path := filepath.Join(t.TempDir(), "af.db")
	makeV6(t, path)
	s := New(path)
	t.Cleanup(func() { s.Close() })
	h := testHandler(s, false)
	var out runsJSON
	getJSON(t, h, "/api/runs", &out)
	if out.OldDatabase == "" || !strings.HasPrefix(out.Fix, "af runs --db ") {
		t.Fatalf("default fix: %+v", out)
	}
	s.SetUpgradeFix("the database is version 6 ...: " + hint)
	getJSON(t, h, "/api/runs", &out)
	if !strings.HasSuffix(out.Fix, hint) {
		t.Fatalf("fix after SetUpgradeFix: %+v", out)
	}
	rec := send(h, http.MethodGet, "/api/board/sessions", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"schema_too_old"`) ||
		!strings.Contains(rec.Body.String(), hint) {
		t.Fatalf("a data route: %d %s", rec.Code, rec.Body)
	}
}
