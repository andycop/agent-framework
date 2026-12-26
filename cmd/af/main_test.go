package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/serve"
)

func TestCheckRunFlags(t *testing.T) {
	for _, tc := range []struct {
		turns int
		dur   time.Duration
		want  string // "" means valid
	}{
		{30, 15 * time.Minute, ""},
		{1, time.Second, ""},
		{0, time.Minute, "--max-turns"},
		{-3, time.Minute, "--max-turns"},
		{5, 0, "--max-duration"},
		{5, -time.Second, "--max-duration"},
	} {
		err := checkRunFlags("task", "root", tc.turns, tc.dur)
		if tc.want == "" && err != nil {
			t.Errorf("turns=%d dur=%s: %v", tc.turns, tc.dur, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("turns=%d dur=%s: err=%v, want mention of %s", tc.turns, tc.dur, err, tc.want)
		}
	}
	if err := checkRunFlags("", "root", 30, time.Minute); err == nil {
		t.Error("missing --task accepted")
	}
}

func TestRunRejectsBadLimitsBeforeConnecting(t *testing.T) {
	t.Setenv("AF_BASE_URL", "")
	t.Setenv("AF_MODEL", "")
	for _, args := range [][]string{
		{"run", "--task", "t", "--root", ".", "--max-turns", "0"},
		{"run", "--task", "t", "--root", ".", "--max-duration", "0s"},
	} {
		err := run(context.Background(), args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "must be") {
			t.Errorf("%v: err = %v", args, err)
		}
	}
}

func TestProviderConfigDisablesRetries(t *testing.T) {
	c := providerConfig("http://localhost:1/v1", "k", "m")
	if c.MaxRetries >= 0 || c.EmptyResponseRetries >= 0 {
		t.Fatalf("retries not disabled: MaxRetries=%d EmptyResponseRetries=%d", c.MaxRetries, c.EmptyResponseRetries)
	}
	if c.HTTPClient == nil || c.HTTPClient.Timeout != 0 {
		t.Fatal("want a custom client with no overall timeout")
	}
	rt, _ := c.HTTPClient.Transport.(*redactTransport)
	if rt == nil {
		t.Fatal("want the redacting transport")
	}
	if tr, ok := rt.base.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatal("want a 60s response header timeout")
	}

	// One recorded call is exactly one HTTP request, for a server error and
	// for an empty completion alike.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasPrefix(r.URL.Path, "/fail/") {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10}
	for _, path := range []string{"/fail", "/empty"} {
		hits.Store(0)
		prov, err := llm.NewProvider(providerConfig(srv.URL+path, "k", "m"))
		if err != nil {
			t.Fatal(err)
		}
		prov.Complete(context.Background(), req)
		if n := hits.Load(); n != 1 {
			t.Errorf("%s: %d HTTP requests for one call, want 1", path, n)
		}
	}
}

func TestServeFlags(t *testing.T) {
	var out strings.Builder
	err := run(context.Background(), []string{"serve", "--addr", "0.0.0.0:0", "--no-open"}, &out)
	if err == nil || !strings.Contains(err.Error(), "--allow-remote") {
		t.Fatalf("wildcard address: %v", err)
	}
	// A cancelled context starts and stops the server at once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out.Reset()
	db := filepath.Join(t.TempDir(), "none.db")
	if err := run(ctx, []string{"serve", "--db", db, "--no-open"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "af serve: http://127.0.0.1:") || !strings.Contains(out.String(), "no database there yet") {
		t.Fatalf("output = %q", out.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("serve created the database: %v", err)
	}
}

func TestServeWriteFlag(t *testing.T) {
	defer func(p func(*serve.Server) bool) { peerChecked = p }(peerChecked)
	peerChecked = func(*serve.Server) bool { return true } // as on Linux
	err := run(context.Background(), []string{"serve", "--write", "--allow-remote", "--addr", "0.0.0.0:0", "--no-open"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--write cannot be combined") {
		t.Fatalf("write plus remote: %v", err)
	}
	if err := run(context.Background(), []string{"serve", "--setup", "--no-open"}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "--setup needs --write") {
		t.Fatalf("setup without write: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := filepath.Join(t.TempDir(), "none.db")
	settings := filepath.Join(t.TempDir(), "settings.json")
	for _, mode := range []string{"read", "write", "setup"} {
		args := []string{"serve", "--db", db, "--no-open", "--settings", settings}
		switch mode {
		case "write":
			args = append(args, "--write")
		case "setup":
			args = append(args, "--write", "--setup")
		}
		var out strings.Builder
		if err := run(ctx, args, &out); err != nil {
			t.Fatal(err)
		}
		o := out.String()
		write, setup := mode != "read", mode == "setup"
		if strings.Contains(o, "WRITE MODE: from this page you can start runs") != write ||
			strings.Contains(o, "The address above is a credential for this server while it runs") != write ||
			strings.Contains(o, "SETUP MODE:") != setup ||
			strings.Contains(o, "locked; restart with --setup") != (write && !setup) ||
			// serve's own statement of the start limits and budgets.
			strings.Contains(o, limitsBanner(db, setup, settings)) != write {
			t.Fatalf("%s: output = %q", mode, o)
		}
		if !regexp.MustCompile(`af serve: http://127\.0\.0\.1:\d+/#t=\S{16,}\n`).MatchString(o) {
			t.Fatalf("%s: no URL with a token: %q", mode, o)
		}
	}
}

// syncBuffer is a strings.Builder safe for one writer and one reader.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The token in the printed URL is the one the running server accepts, and
// the API refuses requests without it.
func TestServePrintedURLCarriesTheToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"serve", "--db", filepath.Join(t.TempDir(), "none.db"), "--no-open", "--write", "--single-user",
			"--settings", filepath.Join(t.TempDir(), "s.json")}, out)
	}()
	re := regexp.MustCompile(`af serve: (http://\S+)/#t=(\S+)\n`)
	var m []string
	for deadline := time.Now().Add(5 * time.Second); m == nil && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		m = re.FindStringSubmatch(out.String())
	}
	if m == nil {
		t.Fatalf("no URL printed: %q", out.String())
	}
	get := func(token string) int {
		req, _ := http.NewRequest(http.MethodGet, m[1]+"/api/runs", nil)
		if token != "" {
			req.Header.Set(serve.TokenHeader, token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(m[2]); code != http.StatusOK {
		t.Fatalf("with the printed token: %d", code)
	}
	if code := get(""); code == http.StatusOK {
		t.Fatal("without a token: 200")
	}
	if code := get("wrong" + m[2]); code == http.StatusOK {
		t.Fatal("with a wrong token: 200")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSettingsCommandNeverPrintsTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"base_url":"http://u:pw-SECRET-9@gw.example:4000/v1?k=q","model":"m1","api_key":"sk-file-SECRET-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AF_BASE_URL", "")
	t.Setenv("AF_MODEL", "env-model")
	t.Setenv("AF_API_KEY", "sk-env-SECRET-2")
	var out strings.Builder
	if err := run(context.Background(), []string{"settings", "--settings", path}, &out); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	for _, want := range []string{"settings file: " + path, "base url:      http://gw.example:4000/v1 (settings file)",
		"model:         env-model (environment)", "api key:       set (environment)"} {
		if !strings.Contains(o, want) {
			t.Fatalf("lacks %q:\n%s", want, o)
		}
	}
	for _, secret := range []string{"SECRET", "k=q"} {
		if strings.Contains(o, secret) {
			t.Fatalf("printed %q:\n%s", secret, o)
		}
	}
	t.Setenv("AF_API_KEY", "")
	out.Reset()
	run(context.Background(), []string{"settings", "--settings", filepath.Join(t.TempDir(), "absent.json")}, &out)
	if !strings.Contains(out.String(), "api key:       not set (unset)") {
		t.Fatalf("no key:\n%s", out.String())
	}
}

// The browser is never handed the token. Where the peer is checked, or the
// user vouched with --single-user, it gets a one-shot claim address; where
// it is not, the bare address, so no other account can race the code. Off
// Linux, --write also needs --single-user and says there is no peer check.
func TestServeOpenerAndPeerCheck(t *testing.T) {
	var opened []string
	defer func(o func(string) error, p func(*serve.Server) bool) { openBrowser, peerChecked = o, p }(openBrowser, peerChecked)
	openBrowser = func(u string) error { opened = append(opened, u); return nil }
	peer := true
	peerChecked = func(*serve.Server) bool { return peer }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := filepath.Join(t.TempDir(), "none.db")
	settings := filepath.Join(t.TempDir(), "settings.json")
	serveOut := func(extra ...string) (string, error) {
		var out strings.Builder
		err := run(ctx, append([]string{"serve", "--db", db, "--settings", settings}, extra...), &out)
		return out.String(), err
	}
	token := regexp.MustCompile(`#t=(\S+)\n`)
	bare := regexp.MustCompile(`^http://127\.0\.0\.1:\d+/$`)
	for _, checked := range []bool{true, false} {
		peer = checked
		for _, write := range []bool{false, true} {
			for _, single := range []bool{false, true} {
				var args []string
				if write {
					args = append(args, "--write")
				}
				if single {
					args = append(args, "--single-user")
				}
				name := fmt.Sprintf("checked=%v %v", checked, args)
				opened = nil
				o, err := serveOut(args...)
				if write && !checked && !single {
					if err == nil || !strings.Contains(err.Error(), "needs --single-user") || len(opened) != 0 {
						t.Fatalf("%s: %v, opened %v", name, err, opened)
					}
					continue
				}
				m := token.FindStringSubmatch(o)
				if err != nil || m == nil || len(opened) != 1 {
					t.Fatalf("%s: %v, opened %v\n%s", name, err, opened, o)
				}
				if strings.Contains(opened[0], m[1]) || strings.Contains(opened[0], "#t=") {
					t.Fatalf("%s: the opener got the token: %q", name, opened[0])
				}
				claim := checked || single
				if claim != strings.Contains(opened[0], "#c=") || !claim != bare.MatchString(opened[0]) ||
					!claim != strings.Contains(o, "will ask you to paste the address printed above") {
					t.Fatalf("%s: opened %q\n%s", name, opened[0], o)
				}
				if (write && !checked) != strings.Contains(o, "NO PEER CHECK:") {
					t.Fatalf("%s: peer-check banner wrong:\n%s", name, o)
				}
			}
		}
	}
	peer = true
	opened = nil
	if _, err := serveOut("--write", "--no-open"); err != nil || len(opened) != 0 {
		t.Fatalf("--no-open: %v, opened %v", err, opened)
	}

	// --agent-may-start needs --write and says so in the banner.
	if _, err := serveOut("--agent-may-start", "--no-open"); err == nil || !strings.Contains(err.Error(), "--agent-may-start needs --write") {
		t.Fatalf("--agent-may-start alone: %v", err)
	}
	for _, on := range []bool{false, true} {
		args := []string{"--write", "--no-open"}
		if on {
			args = append(args, "--agent-may-start")
		}
		o, err := serveOut(args...)
		if err != nil || strings.Contains(o, "AGENTS MAY START:") != on {
			t.Fatalf("%v: %v\n%s", args, err, o)
		}
	}
}

// limitsBanner is serve's statement of the write-mode limits, as af serve
// prints it.
func limitsBanner(db string, setup bool, settings string) string {
	srv := serve.NewWithOptions(db, serve.Options{Write: true, Setup: setup, SettingsPath: settings})
	defer srv.Close()
	return strings.TrimSpace(srv.LimitsBanner())
}
