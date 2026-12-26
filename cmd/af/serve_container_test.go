package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/web"
)

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

// --in-container refuses to start outside a container, needs a fixed port,
// never opens a browser, never prints the token address, and needs no
// --single-user where there is no peer check.
func TestServeInContainer(t *testing.T) {
	var opened []string
	defer func(o func(string) error, p func(*serve.Server) bool, m []string, u func() error) {
		openBrowser, peerChecked, containerMarkers, makeUndumpable = o, p, m, u
	}(openBrowser, peerChecked, containerMarkers, makeUndumpable)
	undumpable := 0
	makeUndumpable = func() error { undumpable++; return nil }
	openBrowser = func(u string) error { opened = append(opened, u); return nil }
	peerChecked = func(*serve.Server) bool { return false } // as off Linux: must not matter
	dir := t.TempDir()
	containerMarkers = []string{filepath.Join(dir, "absent")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := filepath.Join(dir, "none.db")
	settings := filepath.Join(dir, "settings.json")
	port := freePort(t)
	serveOut := func(extra ...string) (string, error) {
		var out strings.Builder
		err := run(ctx, append([]string{"serve", "--db", db, "--settings", settings, "--in-container"}, extra...), &out)
		return out.String(), err
	}
	if _, err := serveOut("--write", "--addr", "127.0.0.1:"+port); err == nil || !strings.Contains(err.Error(), "only inside a container") {
		t.Fatalf("outside a container: %v", err)
	}
	marker := filepath.Join(dir, ".containerenv")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	containerMarkers = []string{filepath.Join(dir, "absent"), marker}
	for _, bad := range [][]string{
		{"--write"}, // default --addr has port 0
		{"--write", "--addr", "127.0.0.1:0"},
		{"--write", "--addr", "127.0.0.1:" + port, "--allow-remote"},
		{"--setup", "--addr", "127.0.0.1:" + port},
		{"--agent-may-start", "--addr", "127.0.0.1:" + port},
	} {
		if _, err := serveOut(bad...); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
	sock := filepath.Join(dir, "s", "claim.sock")
	if _, err := serveOut("--write", "--addr", "127.0.0.1:"+port); err == nil || !strings.Contains(err.Error(), "needs --claim-socket") {
		t.Fatalf("no claim socket: %v", err)
	}
	o, err := serveOut("--write", "--addr", "127.0.0.1:"+port, "--claim-socket", sock)
	if err != nil {
		t.Fatal(err)
	}
	if len(opened) != 0 {
		t.Fatalf("a browser was opened: %v", opened)
	}
	if undumpable == 0 {
		t.Fatal("container mode did not make the process undumpable")
	}
	if strings.Contains(o, "SETUP MODE") || !strings.Contains(o, "./run app up --setup") {
		t.Fatalf("locked banner:\n%s", o)
	}
	// Setup mode is offered, and says when endpoint changes take effect.
	so, err := serveOut("--write", "--setup", "--addr", "127.0.0.1:"+port, "--claim-socket", sock)
	if err != nil || !strings.Contains(so, "SETUP MODE:") || !strings.Contains(so, "only after ./run app down and ./run app up") {
		t.Fatalf("setup in a container: %v\n%s", err, so)
	}
	if strings.Contains(o, "#t=") {
		t.Fatalf("the token address was printed:\n%s", o)
	}
	// Nothing that opens the viewer is printed: no token, no claim code.
	if regexp.MustCompile(`#[ct]=|[0-9a-f]{32}`).MatchString(o) || !strings.Contains(o, "published on the host at http://127.0.0.1:"+port+"/\n") ||
		!strings.Contains(o, "NO PEER CHECK:") || !strings.Contains(o, "WRITE MODE:") || !strings.Contains(o, "./run app url") {
		t.Fatalf("output:\n%s", o)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Errorf("claim socket left behind after stop: %v", err)
	}

	// A settings file with a root folder outside the corpus mount stops the
	// start with the reason, before any address is printed; --check-settings
	// reports the same, and passes a good file.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"roots":["/etc"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var bo strings.Builder
	err = run(ctx, []string{"serve", "--db", db, "--settings", bad, "--in-container", "--write", "--addr", "127.0.0.1:" + port,
		"--claim-socket", sock}, &bo)
	if err == nil || !strings.Contains(err.Error(), "refusing to start") || !strings.Contains(err.Error(), "root folder") ||
		strings.Contains(bo.String(), "#c=") {
		t.Fatalf("bad roots in a container: %v\n%s", err, bo.String())
	}
	if err := run(ctx, []string{"serve", "--settings", bad, "--in-container", "--check-settings"}, &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "root folder") {
		t.Errorf("--check-settings on bad roots: %v", err)
	}
	var co strings.Builder
	if err := run(ctx, []string{"serve", "--settings", settings, "--in-container", "--check-settings"}, &co); err != nil ||
		!strings.Contains(co.String(), "passes the start check") {
		t.Errorf("--check-settings on a good file: %v %q", err, co.String())
	}
	// On the host the same roots are allowed (no corpus mount rule); an
	// unreadable file stops a write-mode start but not a read-only viewer.
	broken := filepath.Join(dir, "broken.json")
	if err := os.WriteFile(broken, []byte(`{"model_endpoints":[{"name":"Bad Name","base_url":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"serve", "--db", db, "--settings", bad, "--write", "--single-user", "--no-open"}, &strings.Builder{}); err != nil {
		t.Errorf("host write with roots /etc: %v", err)
	}
	if err := run(ctx, []string{"serve", "--db", db, "--settings", broken, "--write", "--single-user", "--no-open"}, &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "refusing to start") {
		t.Errorf("host write with a broken file: %v", err)
	}
	if err := run(ctx, []string{"serve", "--db", db, "--settings", broken, "--no-open"}, &strings.Builder{}); err != nil {
		t.Errorf("read-only viewer with a broken file: %v", err)
	}

	// --claim-socket alone is refused; --new-address fails cleanly with no
	// server behind it.
	if err := run(ctx, []string{"serve", "--claim-socket", sock, "--no-open"}, &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "needs --in-container") {
		t.Errorf("--claim-socket without --in-container: %v", err)
	}
	if err := run(ctx, []string{"serve", "--new-address", sock}, &strings.Builder{}); err == nil {
		t.Error("--new-address with no server succeeded")
	}
}

// The fetcher ./run started is used, and neither its address nor its token
// stays in the environment, where a job would inherit them. An endpoint on
// its port would open it to the jobs, so that does not start.
func TestContainerFetcher(t *testing.T) {
	t.Setenv(web.EnvAddress, "af-x-fetcher:47799")
	t.Setenv(web.EnvToken, strings.Repeat("ab", 32))
	r, gate, port, err := containerFetcher()
	if err != nil || r == nil || port != 47799 {
		t.Errorf("%v %d %v", r, port, err)
	}
	if gate != nil {
		t.Error("a proxy was assumed that ./run did not say there is")
	}
	for _, n := range []string{web.EnvAddress, web.EnvToken} {
		if _, set := os.LookupEnv(n); set {
			t.Errorf("%s was left in the environment", n)
		}
	}
	if r, gate, port, err := containerFetcher(); r != nil || gate != nil || port != 0 || err != nil {
		t.Errorf("none given: %v %v %d %v", r, gate, port, err)
	}
	t.Setenv(web.EnvAddress, "af-x-fetcher:47799")
	t.Setenv(web.EnvToken, strings.Repeat("ab", 32))
	t.Setenv(web.EnvProxy, "on")
	if _, gate, _, err := containerFetcher(); gate == nil || err != nil {
		t.Errorf("the proxy: %v %v", gate, err)
	}
	if _, set := os.LookupEnv(web.EnvProxy); set {
		t.Error("the proxy's mark was left in the environment")
	}
	t.Setenv(web.EnvAddress, "af-x-fetcher:47799")
	if _, _, _, err := containerFetcher(); err == nil {
		t.Error("taken without a token")
	}
}

// The same of the box.
func TestContainerBox(t *testing.T) {
	t.Setenv(box.EnvAddress, "/app/box/box.sock")
	t.Setenv(box.EnvToken, strings.Repeat("ab", 32))
	if b, err := containerBox(); err != nil || b == nil {
		t.Errorf("%v %v", b, err)
	}
	for _, n := range []string{box.EnvAddress, box.EnvToken} {
		if _, set := os.LookupEnv(n); set {
			t.Errorf("%s was left in the environment", n)
		}
	}
	if b, err := containerBox(); b != nil || err != nil {
		t.Errorf("none given: %v %v", b, err)
	}
	t.Setenv(box.EnvAddress, "/app/box/box.sock")
	if b, err := containerBox(); err == nil || b != nil {
		t.Error("taken without a token")
	}
}
