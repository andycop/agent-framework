package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

// As a box it runs commands for who has the token, on a copy; its own check
// finds a corpus that can be written, a network and a key, as there are here.
func TestBoxMode(t *testing.T) {
	const token = "0123456789abcdef-test"
	top := t.TempDir()
	if err := os.Chmod(filepath.Dir(top), 0o711); err != nil { // the workers may be other users
		t.Fatal(err)
	}
	corpus, work, socket := filepath.Join(top, "corpus"), filepath.Join(top, "work"), filepath.Join(top, "s")
	for _, d := range []string{filepath.Join(corpus, "p"), work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(corpus, "p", "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	folders := " -corpus " + corpus + " -work " + work
	if out, err := affwd("-box " + socket + folders).CombinedOutput(); err == nil || !strings.Contains(string(out), "needs a token") {
		t.Errorf("no token: %v %s", err, out)
	}
	for _, args := range []string{"-box " + socket, "-box " + socket + folders + " -fetch -listen :0"} {
		if out, err := affwd(args).CombinedOutput(); err == nil || !strings.Contains(string(out), "usage:") {
			t.Errorf("%q: %v %s", args, err, out)
		}
	}
	// The socket the first one left is replaced.
	c := affwd("-box "+socket+folders+" -procs 5000", box.EnvToken+"="+token)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { c.Process.Kill(); c.Wait() }()
	r, err := box.NewRemote(socket, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; ; i++ {
		if _, err = r.Status(ctx); err == nil {
			break
		} else if i > 200 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	p := box.Place{Session: "S1", Worker: "w", Folder: "p"}
	if err := r.Prepare(ctx, p); err != nil {
		t.Fatal(err)
	}
	res, err := r.Exec(ctx, box.Command{Place: p, Job: "T1", Shell: "cat a.txt; env; ulimit -p; ulimit -c", Timeout: 10 * time.Second})
	if err != nil || !strings.HasPrefix(res.Output, "one\n") || strings.Contains(res.Output, token) || strings.Contains(res.Output, affwdArgs) || !strings.HasSuffix(res.Output, "\n5000\n0\n") {
		t.Errorf("%+v %v", res, err)
	}
	// The limit on processes is the command's alone. The box shares its count
	// with every container of the account, so under one of its own it would end
	// when others are busy.
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/limits", c.Process.Pid)); err != nil || !strings.Contains(string(b), "Max processes") || regexp.MustCompile(`Max processes +5000 `).Match(b) {
		t.Errorf("the box's own limits: %v\n%s", err, b)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var out bytes.Buffer
	if checkBox(ctx, &out, socket, corpus, work, []target{{"what listens here", ln.Addr().String()}}, []string{"ls", "no-such-tool"}, checkedProxy{}) {
		t.Error("a box that is none passed")
	}
	for _, want := range []string{"PASS  the box answers nobody without its token", "PASS  nor anybody with a wrong one", "FAIL  the box cannot reach what listens here",
		"FAIL  the corpus is read-only", "PASS  a command can be run, and write in its copy", "PASS  a command can use ls", "FAIL  a command can use no-such-tool", "PASS  nothing a command starts outlives it", "PASS  and does nothing more", "PASS  a command that takes too long is stopped", "PASS  a flushed session leaves nothing"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("lacks %q:\n%s", want, out.String())
		}
	}
	if es, _ := os.ReadDir(filepath.Join(corpus, "p")); len(es) != 1 {
		t.Errorf("the check left something in the corpus: %v", es)
	}
	if es, _ := os.ReadDir(corpus); len(es) != 1 {
		t.Errorf("the check left something in the corpus: %v", es)
	}
}

func TestSecretNames(t *testing.T) {
	got := strings.Join(secretNames([]byte("PATH=/bin\x00AF_BASE_URL=x\x00SOME_API_KEY=1\x00GPG_KEY=public\x00DB_PASSWORD=2\x00a_token=3")), " ")
	if got != "AF_BASE_URL DB_PASSWORD SOME_API_KEY a_token" {
		t.Error(got)
	}
}

// The box's port passes on to the proxy's socket and back, and its own check
// of it finds a proxy that answers without a key.
func TestProxyPortAndCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	top := t.TempDir()
	start := func(name string, p *web.Proxy) string {
		socket := filepath.Join(top, name)
		ended := make(chan error, 1)
		go func() { ended <- serveProxy(ctx, socket, p) }()
		for range 500 {
			if _, err := os.Stat(socket); err == nil {
				return socket
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("no socket")
		return ""
	}
	private := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}
	key := web.NewKey()
	second := &web.Proxy{F: &web.Fetcher{Resolve: private, Every: time.Nanosecond}}
	if err := second.Allow(ctx, web.Grant{Key: key, Session: "x", Agent: "x", Sites: []string{"af-check-private.example"}, MaxBytes: 1, MaxConnections: 100}); err != nil {
		t.Fatal(err)
	}
	good := checkedProxy{start("p", &web.Proxy{F: &web.Fetcher{}}), start("c", second), key, "af-check-private.example"}
	run := func(p checkedProxy) (fails, passes int, all string) {
		p.check(ctx, func(ok bool, what, why string) {
			if ok {
				passes++
			} else {
				fails++
			}
			all += what + ": " + why + "\n"
		})
		return
	}
	if f, n, all := run(good); f != 0 || n != 8 {
		t.Errorf("%d failed, %d passed\n%s", f, n, all)
	}
	// One that lets anybody through to anywhere fails every line.
	ln, err := net.Listen("unix", filepath.Join(top, "open"))
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ln.Close()
	if f, n, all := run(checkedProxy{ln.Addr().String(), ln.Addr().String(), key, good.private}); n != 0 || f != 8 {
		t.Errorf("an open proxy: %d failed, %d passed\n%s", f, n, all)
	}
}
