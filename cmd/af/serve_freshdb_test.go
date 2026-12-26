package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/container"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
)

// beAFEnv makes this test binary act as af (for jobs the launcher starts).
const beAFEnv = "AF_CMD_TEST_BE_AF"

func TestMain(m *testing.M) {
	if os.Getenv(beAFEnv) == "1" {
		if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "af:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestFreshDataFolderUnderJail: af serve --in-container --write on an empty
// data folder creates the database, and a sandboxed run started through the
// launcher is recorded there over its channel. The control is the same job
// with no channel, which fails: the sandbox gives it no database file.
func TestFreshDataFolderUnderJail(t *testing.T) {
	if container.ABI() < container.MinABI {
		t.Skipf("Landlock version %d here", container.ABI())
	}
	if raceBuild {
		t.Skip("a -race build links libc dynamically, and the sandbox executes only the one program it names, not the dynamic loader; the real af binary is static")
	}
	defer func(m []string, u func() error) { containerMarkers, makeUndumpable = m, u }(containerMarkers, makeUndumpable)
	makeUndumpable = func() error { return nil }
	dir := t.TempDir()
	marker := filepath.Join(dir, ".containerenv")
	os.WriteFile(marker, nil, 0o600)
	containerMarkers = []string{marker}
	corpus := filepath.Join(dir, "corpus")
	os.Mkdir(corpus, 0o700)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	job := func(db string, channel bool) (serve.JobInfo, error) {
		j, err := serve.ContainerJobJail(db, corpus)
		if err != nil {
			return serve.JobInfo{}, err
		}
		j.TmpRoot = filepath.Join(dir, "jobs")
		l := serve.NewLauncher(exe)
		l.SetJail(j)
		defer l.Shutdown()
		if channel {
			if err := l.UseStore(func() (*store.DB, error) { return store.Open(db) }, t.Logf); err != nil {
				return serve.JobInfo{}, err
			}
		}
		// Nothing listens there: the run ends at once, recorded.
		if _, err := l.Start(serve.LaunchSpec{Subcommand: "run", Args: []string{"-task=x", "-db=" + db, "-root=" + corpus},
			Env: []string{beAFEnv + "=1", "AF_BASE_URL=http://127.0.0.1:9/v1", "AF_MODEL=m"}}); err != nil {
			return serve.JobInfo{}, err
		}
		for i := 0; i < 200; i++ {
			time.Sleep(50 * time.Millisecond)
			if in, _ := l.Current(); in.State != "running" {
				return in, nil
			}
		}
		return serve.JobInfo{}, fmt.Errorf("the job did not finish")
	}
	recorded := func(db string) int {
		d, err := store.OpenReadOnly(db)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		rs, err := d.Runs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return len(rs)
	}
	fresh := func(name string) string {
		d := filepath.Join(dir, name)
		os.Mkdir(d, 0o700)
		return filepath.Join(d, "af.db")
	}

	db := fresh("data")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out strings.Builder
	err = run(ctx, []string{"serve", "--in-container", "--write", "--jail-jobs", "--db", db, "--settings", filepath.Join(dir, "settings.json"),
		"--addr", "127.0.0.1:" + freePort(t), "--claim-socket", filepath.Join(dir, "s", "claim.sock")}, &out)
	if err != nil || !strings.Contains(out.String(), "created an empty database there") {
		t.Fatalf("serve on an empty folder: %v\n%s", err, out.String())
	}
	in, err := job(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := recorded(db); n != 0 || !strings.Contains(in.Output, "permission denied") {
		t.Fatalf("control: a sandboxed job with no channel recorded %d runs (%s): %s", n, in.State, in.Output)
	}
	if in, err = job(db, true); err != nil {
		t.Fatal(err)
	}
	if n := recorded(db); n != 1 {
		t.Fatalf("a sandboxed job with a channel recorded %d runs (%s): %s", n, in.State, in.Output)
	}
	// Starting again leaves it alone.
	out.Reset()
	if err := run(ctx, []string{"serve", "--in-container", "--write", "--db", db, "--settings", filepath.Join(dir, "settings.json"),
		"--addr", "127.0.0.1:" + freePort(t), "--claim-socket", filepath.Join(dir, "s2", "claim.sock")}, &out); err != nil ||
		strings.Contains(out.String(), "created an empty database") {
		t.Fatalf("second start: %v\n%s", err, out.String())
	}
}
