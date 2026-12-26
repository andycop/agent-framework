package serve

// The database at af serve's start in the app container: made when
// missing (InitDatabase), upgraded when older than this program reads (a
// copy of the old file kept beside it first), refused when newer.

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// DatabaseStart is what PrepareDatabase did.
type DatabaseStart struct {
	Created bool
	// From and To are the versions of an upgrade (From 0: none was done
	// or needed); Copy is the old file's copy.
	From, To int
	Copy     string
	// Problem, when set, says that the database is older than this
	// program and was not upgraded, why, and what to run: the server
	// starts, and says so at start and on the page.
	Problem string
}

// DatabaseCopyPath is where PrepareDatabase keeps the old file before an
// upgrade: beside it, named for the version it is upgraded to.
func DatabaseCopyPath(path string) string {
	return fmt.Sprintf("%s.before-v%d", path, store.SchemaVersion)
}

// PrepareDatabase readies the database for af serve. With write, a
// missing or empty file is created (InitDatabase) and an older one is
// upgraded as any writing command does, after copying it to
// DatabaseCopyPath (never over an existing file). Without write, or if
// the copy or the upgrade fails, an older one is left as it is and
// Problem says what to run. A newer one, or a file that is not an af
// database, is an error, and the file is not touched. upgradeHint is the
// command that starts a writing server (af serve --write, ./run app up).
func PrepareDatabase(path string, write bool, upgradeHint string) (DatabaseStart, error) {
	var r DatabaseStart
	if path == "" || strings.HasPrefix(path, "file:") {
		return r, nil
	}
	if write {
		created, err := InitDatabase(path)
		if err != nil {
			return r, err
		}
		if r.Created = created; created {
			return r, nil
		}
	}
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return r, nil // read-only, nothing written yet
	case err != nil:
		return r, err
	case !st.Mode().IsRegular():
		return r, fmt.Errorf("database %s is not a regular file", path)
	case st.Size() == 0:
		return r, nil
	}
	v, runs, err := fileVersion(path)
	if err != nil {
		return r, fmt.Errorf("database %s: %w", path, err)
	}
	switch {
	case v == store.SchemaVersion:
		return r, nil
	case v > store.SchemaVersion:
		return r, fmt.Errorf("database %s is version %d, newer than this af reads (version %d): use the af that wrote it, "+
			"or a newer one; the file was not touched", path, v, store.SchemaVersion)
	case !runs:
		return r, fmt.Errorf("database %s holds no runs table: not an af database; the file was not touched", path)
	}
	v = max(v, 1)
	if !write {
		r.Problem = fmt.Sprintf("the database is version %d and this af reads version %d, and a read-only viewer does not "+
			"upgrade it, so the page shows no data: %s (it upgrades the database at start, after copying it)", v, store.SchemaVersion, upgradeHint)
		return r, nil
	}
	cp := DatabaseCopyPath(path)
	if _, err := os.Lstat(cp); err == nil {
		r.Problem = fmt.Sprintf("the database is version %d and this af reads version %d, and it was not upgraded because %s "+
			"already exists (from an earlier attempt?) and is never overwritten: move that file elsewhere, then %s", v, store.SchemaVersion, cp, upgradeHint)
		return r, nil
	}
	if err := copyDatabase(path, cp); err != nil {
		r.Problem = fmt.Sprintf("the database is version %d and this af reads version %d, and it was not upgraded because "+
			"its copy could not be made (%v); the file is as it was: fix that, then %s", v, store.SchemaVersion, err, upgradeHint)
		return r, nil
	}
	db, err := store.Open(path)
	if err != nil {
		r.Problem = fmt.Sprintf("the database is version %d and this af reads version %d, and its upgrade failed (%v); "+
			"the upgrade is one transaction, so the file is as it was, and a copy is at %s: fix that, then %s", v, store.SchemaVersion, err, cp, upgradeHint)
		return r, nil
	}
	if err := db.Close(); err != nil {
		return r, err
	}
	r.From, r.To, r.Copy = v, store.SchemaVersion, cp
	return r, nil
}

// roDSN opens path read-only, as a file: URI.
func roDSN(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}).String(), nil
}

// fileVersion reads a database's schema version, and whether it has a
// runs table, without writing it.
func fileVersion(path string) (v int, runs bool, err error) {
	dsn, err := roDSN(path)
	if err != nil {
		return 0, false, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return 0, false, err
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'runs'`).Scan(&n); err != nil {
		return 0, false, err
	}
	return v, n > 0, nil
}

// copyDatabase writes a consistent copy of the database at path (the
// write-ahead log included) to the new file cp, readable only by its
// owner. It reads path without writing it.
func copyDatabase(path, cp string) error {
	// Made first, empty and private, so the copy is never readable by
	// others even for a moment, and an existing file is never replaced.
	f, err := os.OpenFile(cp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	dsn, err := roDSN(path)
	if err == nil {
		var db *sql.DB
		if db, err = sql.Open("sqlite", dsn); err == nil {
			// VACUUM INTO wants a new or empty file: an empty one is fine.
			_, err = db.Exec("VACUUM INTO ?", cp)
			db.Close()
		}
	}
	if err != nil {
		os.Remove(cp) // made just above
		return err
	}
	return os.Chmod(cp, 0o600)
}

// DatabaseCheck is af jail-check's line on the database: PASS when it is
// the version this af reads (or not made yet), FAIL with the reason
// otherwise, since every data route would then answer 503.
func DatabaseCheck(path string) (string, bool) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && st.Size() == 0 {
		return "database: none yet; the first job creates it", true
	}
	db, err := store.OpenReadOnly(path)
	if err != nil {
		return "database: the page cannot read it: " + err.Error(), false
	}
	db.Close()
	return fmt.Sprintf("database: version %d, the version this af reads", store.SchemaVersion), true
}

// SetUpgradeFix sets the fix the page shows for a database older than
// this program (in the app container, the command to run on the host).
func (s *Server) SetUpgradeFix(fix string) { s.upgradeFix = fix }

func (s *Server) upgradeFixText() string {
	if s.upgradeFix != "" {
		return s.upgradeFix
	}
	return upgradeCommand(s.path)
}
