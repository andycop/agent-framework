package selftest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// oddTask is stored and read back, so text encoding problems show up.
const oddTask = "selftest task: ünïcødé, 日本語, emoji \U0001F600, quote \" and #"

// writeRun records one finished run.
func writeRun(ctx context.Context, db *store.DB, id string) error {
	now := time.Now()
	if err := db.CreateRun(ctx, store.Run{ID: id, StartedAt: now, Task: oddTask, Model: "selftest", Policy: "none", TokenCounter: "estimate"}); err != nil {
		return fmt.Errorf("create run %s: %w", id, err)
	}
	if err := db.FinishRun(ctx, id, now.Add(time.Millisecond), "completed", "", "done"); err != nil {
		return fmt.Errorf("finish run %s: %w", id, err)
	}
	return nil
}

// readRun checks that run id is there with the task intact.
func readRun(ctx context.Context, db *store.DB, id string) error {
	r, err := db.FindRun(ctx, id)
	if err != nil {
		return fmt.Errorf("run %s: %w", id, err)
	}
	if r.Task != oddTask || r.TerminalReason != "completed" || r.EndedAt.IsZero() {
		return fmt.Errorf("run %s read back as task %q reason %q ended %v, expected the task as written, completed, ended", id, r.Task, r.TerminalReason, r.EndedAt)
	}
	return nil
}

func checkStoreCreate(ctx context.Context, e *Env) error {
	path := filepath.Join(e.Dir, "af.db")
	db, closeDB, err := e.openStore(path)
	if err != nil {
		return fmt.Errorf("open a new database: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("expected the database file to exist after Open: %w", err)
	}
	if err := writeRun(ctx, db, "r1"); err != nil {
		return err
	}
	if err := closeDB(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	db, closeDB, err = e.openStore(path)
	if err != nil {
		return fmt.Errorf("reopen read-write: %w", err)
	}
	if err := readRun(ctx, db, "r1"); err != nil {
		return fmt.Errorf("after reopening: %w", err)
	}
	if err := writeRun(ctx, db, "r2"); err != nil {
		return fmt.Errorf("after reopening: %w", err)
	}
	if err := closeDB(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	ro, err := store.OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("open read-only after close: %w", err)
	}
	closeRO := e.closer(ro.Close)
	runs, total, err := ro.ListRuns(ctx, 10, 0, 200)
	if err != nil || total != 2 || len(runs) != 2 {
		return fmt.Errorf("read-only list: expected 2 runs, got %d (total %d), err %v", len(runs), total, err)
	}
	if err := readRun(ctx, ro, "r1"); err != nil {
		return fmt.Errorf("read-only: %w", err)
	}
	if err := closeRO(); err != nil {
		return fmt.Errorf("close read-only: %w", err)
	}
	e.notef("created, written, closed, reopened read-write and read-only; two runs read back with non-ASCII text intact")
	return nil
}

// dbFiles returns the database and the -wal and -shm files that exist.
func dbFiles(path string) []string {
	var out []string
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func checkStorePerms(ctx context.Context, e *Env) error {
	path := filepath.Join(e.Dir, "af.db")
	db, closeDB, err := e.openStore(path)
	if err != nil {
		return fmt.Errorf("open a new database: %w", err)
	}
	if err := writeRun(ctx, db, "r1"); err != nil {
		return err
	}
	// While the writer is open, the -wal and -shm files exist too.
	files := dbFiles(path)
	if runtime.GOOS == "windows" {
		var obs []string
		for _, p := range files {
			st, err := os.Stat(p)
			if err != nil {
				continue
			}
			obs = append(obs, fmt.Sprintf("%s %s", filepath.Base(p), st.Mode().Perm()))
		}
		acl := observeACL(path)
		closeDB()
		return skipf("owner-only is not asserted on Windows: file modes there only set the read-only attribute, and the database is protected by the ACL it inherits from its directory; observed modes: %s; ACL: %s",
			strings.Join(obs, ", "), acl)
	}
	var fails []string
	var obs []string
	for _, p := range files {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		perm := st.Mode().Perm()
		obs = append(obs, fmt.Sprintf("%s %04o", filepath.Base(p), perm))
		if perm&0o077 != 0 {
			fails = append(fails, fmt.Sprintf("%s has mode %04o", filepath.Base(p), perm))
		}
	}
	closeDB()
	// An existing file that is readable by others is narrowed on Open.
	wide := filepath.Join(e.Dir, "wide.db")
	if err := os.WriteFile(wide, nil, 0o644); err != nil {
		return err
	}
	if err := os.Chmod(wide, 0o644); err != nil {
		return err
	}
	db2, close2, err := e.openStore(wide)
	if err != nil {
		return fmt.Errorf("open an existing empty file as a database: %w", err)
	}
	_ = db2
	if st, err := os.Stat(wide); err != nil {
		return err
	} else if perm := st.Mode().Perm(); perm&0o077 != 0 {
		fails = append(fails, fmt.Sprintf("an existing 0644 database was left at %04o after Open", perm))
	} else {
		obs = append(obs, fmt.Sprintf("existing 0644 file narrowed to %04o", perm))
	}
	close2()
	if len(fails) > 0 {
		return failList("the database and its -wal and -shm files to be readable by the owner only (no group or other bits)", fails)
	}
	e.notef("observed: %s", strings.Join(obs, ", "))
	return nil
}

func checkStoreConcurrent(ctx context.Context, e *Env) error {
	path := filepath.Join(e.Dir, "af.db")
	w, closeW, err := e.openStore(path)
	if err != nil {
		return fmt.Errorf("open the writer: %w", err)
	}
	if err := writeRun(ctx, w, "r1"); err != nil {
		return err
	}
	ro, err := store.OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("expected a read-only open to work while a writer holds the database, got %w", err)
	}
	closeRO := e.closer(ro.Close)
	if err := readRun(ctx, ro, "r1"); err != nil {
		return fmt.Errorf("reader: %w", err)
	}
	// The writer keeps writing while the reader is open, and the reader sees it.
	if err := writeRun(ctx, w, "r2"); err != nil {
		return fmt.Errorf("writer, with a reader open: %w", err)
	}
	if err := readRun(ctx, ro, "r2"); err != nil {
		return fmt.Errorf("reader, after the writer added a run: %w", err)
	}
	// The reader cannot write.
	err = ro.CreateRun(ctx, store.Run{ID: "from-reader", StartedAt: time.Now(), Task: "x"})
	if err == nil {
		return errors.New("expected a write through the read-only handle to fail, it succeeded")
	}
	if _, err := w.FindRun(ctx, "from-reader"); !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("the reader's refused write is visible to the writer (err %v)", err)
	}
	// And the writer still can afterwards.
	if err := writeRun(ctx, w, "r3"); err != nil {
		return fmt.Errorf("writer, after the reader's refused write: %w", err)
	}
	if err := closeRO(); err != nil {
		return fmt.Errorf("close reader: %w", err)
	}
	if err := closeW(); err != nil {
		return fmt.Errorf("close writer: %w", err)
	}
	e.notef("reader opened beside the writer, saw its new run, and its own write was refused")
	return nil
}

func checkStoreOddPath(ctx context.Context, e *Env) error {
	dir := filepath.Join(e.Dir, "dir with spaces", "ünïcødé 日本 #1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return skipf("this file system refused a directory named with spaces, non-ASCII and #: %v", err)
	}
	name := "af é #2.db"
	path := filepath.Join(dir, name)
	db, closeDB, err := e.openStore(path)
	if err != nil {
		return fmt.Errorf("open %q: %w", path, err)
	}
	if err := writeRun(ctx, db, "r1"); err != nil {
		return err
	}
	if err := closeDB(); err != nil {
		return err
	}
	ro, err := store.OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("open %q read-only: %w", path, err)
	}
	closeRO := e.closer(ro.Close)
	if err := readRun(ctx, ro, "r1"); err != nil {
		return err
	}
	if err := closeRO(); err != nil {
		return err
	}
	// Exactly the named file (and SQLite's companions) was created: nothing
	// cut at the "#" or the space, nothing beside it in the check directory.
	// Names are compared by suffix and count, not byte for byte, because
	// some macOS file systems store non-ASCII names decomposed.
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("expected %q to exist: %w", path, err)
	}
	var got []string
	filepath.WalkDir(e.Dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(e.Dir, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(got)
	for _, g := range got {
		if !strings.HasPrefix(g, "dir with spaces/") || strings.Count(g, "/") != 2 ||
			!(strings.HasSuffix(g, " #2.db") || strings.HasSuffix(g, " #2.db-wal") || strings.HasSuffix(g, " #2.db-shm")) {
			return fmt.Errorf("expected only %q and its -wal and -shm files, found %q", name, got)
		}
	}
	if len(got) == 0 || len(got) > 3 {
		return fmt.Errorf("expected the database and at most its -wal and -shm files, found %q", got)
	}
	e.notef("database at a path with spaces, non-ASCII and # created, reopened read-only, and no stray file made")
	return nil
}
