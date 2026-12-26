package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/container"
	"github.com/andycop/agent-framework/web"
)

func TestServeJailJobs(t *testing.T) {
	defer func(m []string, u func() error) { containerMarkers, makeUndumpable = m, u }(containerMarkers, makeUndumpable)
	makeUndumpable = func() error { return nil }
	dir := t.TempDir()
	marker := filepath.Join(dir, ".containerenv")
	os.WriteFile(marker, nil, 0o600)
	containerMarkers = []string{marker}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	port := freePort(t)
	n := 0
	serveOut := func(extra ...string) (string, error) {
		n++
		var out strings.Builder
		sock := filepath.Join(dir, "s"+string(rune('a'+n)), "claim.sock")
		err := run(ctx, append([]string{"serve", "--db", filepath.Join(dir, "af.db"), "--settings", filepath.Join(dir, "settings.json"),
			"--addr", "127.0.0.1:" + port, "--claim-socket", sock}, extra...), &out)
		return out.String(), err
	}
	var out strings.Builder
	if err := run(ctx, []string{"serve", "--jail-jobs", "--write", "--single-user"}, &out); err == nil ||
		!strings.Contains(err.Error(), "--jail-jobs needs --in-container") {
		t.Fatalf("without --in-container: %v", err)
	}
	if _, err := serveOut("--in-container", "--jail-jobs"); err == nil || !strings.Contains(err.Error(), "needs --write") {
		t.Fatalf("without --write: %v", err)
	}
	o, err := serveOut("--in-container", "--write")
	if err != nil || !strings.Contains(o, "NO JOB SANDBOX:") {
		t.Fatalf("without --jail-jobs: %v\n%s", err, o)
	}
	if strings.Contains(o, "DURABLE ADDRESS") {
		t.Fatalf("durable banner without a token:\n%s", o)
	}
	// A durable token: used, said so honestly, and gone from the
	// environment before any job could inherit it; a malformed one refuses.
	t.Setenv(viewerTokenEnv, strings.Repeat("0f", 32))
	o, err = serveOut("--in-container", "--write")
	if err != nil || !strings.Contains(o, "DURABLE ADDRESS") || !strings.Contains(o, "AF_APP_ADDRESS=once") ||
		strings.Contains(o, strings.Repeat("0f", 32)) {
		t.Fatalf("durable token: %v\n%s", err, o)
	}
	if _, set := os.LookupEnv(viewerTokenEnv); set {
		t.Fatal("the viewer token was left in the environment")
	}
	t.Setenv(viewerTokenEnv, "not-a-token")
	if _, err := serveOut("--in-container", "--write"); err == nil || !strings.Contains(err.Error(), "64 lowercase hex") {
		t.Fatalf("malformed token: %v", err)
	}
	os.Unsetenv(viewerTokenEnv)
	o, err = serveOut("--in-container", "--write", "--jail-jobs")
	if container.ABI() < container.MinABI {
		if err == nil || !strings.Contains(err.Error(), "Landlock version") {
			t.Fatalf("no Landlock, started anyway: %v\n%s", err, o)
		}
		return
	}
	if err != nil || !strings.Contains(o, "JOB SANDBOX: every job starts sandboxed") {
		t.Fatalf("with --jail-jobs: %v\n%s", err, o)
	}
	// An endpoint on the viewer's own port would open the viewer to jobs.
	t.Setenv("AF_BASE_URL", "http://gateway:"+port+"/v1")
	if _, err := serveOut("--in-container", "--write", "--jail-jobs"); err == nil || !strings.Contains(err.Error(), "the viewer's port") {
		t.Fatalf("endpoint on the viewer port: %v", err)
	}
	// So would one on the web fetcher's open that.
	t.Setenv("AF_BASE_URL", "http://gateway:47799/v1")
	t.Setenv(web.EnvAddress, "af-x-fetcher:47799")
	t.Setenv(web.EnvToken, strings.Repeat("ab", 32))
	if _, err := serveOut("--in-container", "--write", "--jail-jobs"); err == nil || !strings.Contains(err.Error(), "the web fetcher's port") {
		t.Fatalf("endpoint on the fetcher's port: %v", err)
	}
}
