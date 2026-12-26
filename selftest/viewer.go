package selftest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/serve"
)

// viewer is a running viewer on a loopback port over a database holding one
// run.
type viewer struct {
	url   string // http://127.0.0.1:port
	port  string
	runID string
	token string // from srv.URL, the part after "#t="
	db    string
	srv   *serve.Server
	// stop cancels the server and waits for it, returning what Serve
	// returned. It is safe to call more than once.
	stop func() error
}

// startViewer writes a database with one run and serves it read-only on
// 127.0.0.1 port 0. The viewer is stopped and closed when the check returns.
func (e *Env) startViewer(ctx context.Context) (*viewer, error) {
	path := filepath.Join(e.Dir, "af.db")
	db, closeDB, err := e.openStore(path)
	if err != nil {
		return nil, err
	}
	const runID = "selftest-run"
	if err := writeRun(ctx, db, runID); err != nil {
		return nil, err
	}
	if err := closeDB(); err != nil {
		return nil, err
	}
	ln, err := serve.Listen("127.0.0.1:0", false)
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1:0: %w", err)
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcp.IP.IsLoopback() || tcp.Port == 0 {
		ln.Close()
		return nil, fmt.Errorf("expected a loopback address with a real port, listening on %s", ln.Addr())
	}
	srv := serve.New(path)
	sctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	if e.tgt.wrapViewer != nil {
		hs := &http.Server{Handler: e.tgt.wrapViewer(srv.Handler(ln.Addr(), false)), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			err := hs.Serve(ln)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			done <- err
		}()
		go func() {
			<-sctx.Done()
			c, cl := context.WithTimeout(context.Background(), 3*time.Second)
			defer cl()
			hs.Shutdown(c)
		}()
	} else {
		go func() { done <- srv.Serve(sctx, ln, false) }()
	}
	var stopped bool
	var serveErr error
	stop := func() error {
		if stopped {
			return serveErr
		}
		stopped = true
		cancel()
		select {
		case serveErr = <-done:
		case <-time.After(10 * time.Second):
			serveErr = errors.New("Serve did not return within 10s of being cancelled")
		}
		return serveErr
	}
	closeSrv := e.closer(srv.Close)
	e.onCleanup(func() { stop(); closeSrv() })
	// The token reaches the page only in the URL fragment af serve prints.
	_, token, ok := strings.Cut(srv.URL(ln.Addr()), "#t=")
	if !ok || len(token) < 32 {
		return nil, fmt.Errorf("expected the viewer's URL to carry a token after #t=, got %q", srv.URL(ln.Addr()))
	}
	v := &viewer{url: "http://" + ln.Addr().String(), port: strconv.Itoa(tcp.Port), runID: runID, token: token, db: path, srv: srv, stop: stop}
	return v, nil
}

// client is an HTTP client that never uses a proxy and keeps no idle
// connections, so a shutdown is not held up by it.
var client = &http.Client{
	Timeout:   10 * time.Second,
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
}

// do sends one request with the given Host header ("" for the real one)
// and returns the status, headers and up to 1 MiB of body. Requests under
// /api/ carry the viewer's token unless hdr names serve.TokenHeader itself;
// an empty value there sends no token at all.
func (v *viewer) do(ctx context.Context, method, path, host string, hdr map[string]string) (int, http.Header, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, v.url+path, nil)
	if err != nil {
		return 0, nil, "", err
	}
	if host != "" {
		req.Host = host
	}
	if strings.HasPrefix(path, "/api/") {
		req.Header.Set(serve.TokenHeader, v.token)
	}
	for k, val := range hdr {
		if val == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, val)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, resp.Header, string(b), err
}

func checkViewerPage(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	code, h, body, err := v.do(ctx, http.MethodGet, "/", "", nil)
	if err != nil {
		return fmt.Errorf("GET /: %w", err)
	}
	if code != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "text/html") || !strings.Contains(strings.ToLower(body), "<html") {
		return fmt.Errorf("GET /: expected 200 with an HTML page, got %d %q %s", code, h.Get("Content-Type"), clip(body))
	}
	if h.Get("Content-Security-Policy") != serve.CSP || h.Get("X-Content-Type-Options") != "nosniff" {
		return fmt.Errorf("GET /: expected the viewer's Content-Security-Policy and nosniff headers, got CSP %q, nosniff %q", h.Get("Content-Security-Policy"), h.Get("X-Content-Type-Options"))
	}
	// The page's own script must be served too.
	if code, _, _, err := v.do(ctx, http.MethodGet, "/app.js", "", nil); err != nil || code != http.StatusOK {
		return fmt.Errorf("GET /app.js: expected 200, got %d (%v)", code, err)
	}
	if err := v.stop(); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	e.notef("listened on %s, served the page (%d bytes) and app.js with the CSP", v.url, len(body))
	return nil
}

func checkViewerAPIRuns(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	code, h, body, err := v.do(ctx, http.MethodGet, "/api/runs", "", nil)
	if err != nil {
		return fmt.Errorf("GET /api/runs: %w", err)
	}
	if code != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		return fmt.Errorf("GET /api/runs: expected 200 JSON, got %d %q %s", code, h.Get("Content-Type"), clip(body))
	}
	var got struct {
		NoDatabase string `json:"no_database"`
		Total      int    `json:"total"`
		Runs       []struct {
			ID   string `json:"id"`
			Task string `json:"task"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		return fmt.Errorf("GET /api/runs: expected JSON, got %s (%v)", clip(body), err)
	}
	if got.NoDatabase != "" || got.Total != 1 || len(got.Runs) != 1 || got.Runs[0].ID != v.runID || got.Runs[0].Task != oddTask {
		return fmt.Errorf("GET /api/runs: expected the one run %s with its task intact, got %s", v.runID, clip(body))
	}
	if err := v.stop(); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	e.notef("/api/runs listed the run from the database with its non-ASCII task intact")
	return nil
}

func checkViewerForeignHost(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	other := "1"
	if v.port == "1" {
		other = "2"
	}
	var fails []string
	for _, c := range []struct {
		host string
		want int
	}{
		{"127.0.0.1:" + v.port, http.StatusOK},
		{"localhost:" + v.port, http.StatusOK},
		{"evil.example:" + v.port, http.StatusForbidden},
		{"evil.example", http.StatusForbidden},
		{"127.0.0.1.nip.io:" + v.port, http.StatusForbidden},
		{"localhost.evil.example:" + v.port, http.StatusForbidden},
		{"127.0.0.1:" + other, http.StatusForbidden},
		{"192.0.2.1:" + v.port, http.StatusForbidden},
	} {
		for _, path := range []string{"/", "/api/runs"} {
			code, _, body, err := v.do(ctx, http.MethodGet, path, c.host, nil)
			if err != nil {
				fails = append(fails, fmt.Sprintf("GET %s Host %s: %v", path, c.host, err))
				continue
			}
			if code != c.want {
				fails = append(fails, fmt.Sprintf("GET %s Host %s: expected %d, got %d %s", path, c.host, c.want, code, clip(body)))
			}
		}
	}
	if len(fails) > 0 {
		return failList("loopback Host headers on the viewer's port served and every other Host refused with 403", fails)
	}
	e.notef("loopback Hosts served; foreign names, a wrong port and a non-loopback IP refused with 403")
	return nil
}

func checkViewerReadOnly(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	var fails []string
	if code, _, body, err := v.do(ctx, http.MethodGet, "/api/runs", "", nil); err != nil || code != http.StatusOK {
		return fmt.Errorf("positive control: expected GET /api/runs to be served, got %d %s (%v)", code, clip(body), err)
	}
	// With the right token and the page's own Origin, read-only mode alone
	// must refuse with 405; without the token any refusal will do.
	page := map[string]string{"Origin": v.url, "Sec-Fetch-Site": "same-origin"}
	noTok := map[string]string{serve.TokenHeader: ""}
	for _, c := range []struct {
		method, path string
		hdr          map[string]string
		only405      bool
	}{
		{http.MethodPost, "/api/runs", nil, true},
		{http.MethodPut, "/api/runs", nil, true},
		{http.MethodDelete, "/api/runs", nil, true},
		{http.MethodPost, "/api/runs", page, true},
		{http.MethodPut, "/api/settings", page, true},
		{http.MethodPatch, "/", nil, true},
		{http.MethodPost, "/", page, true},
		{http.MethodPost, "/api/runs", noTok, false},
	} {
		code, _, body, err := v.do(ctx, c.method, c.path, "", c.hdr)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s %s: %v", c.method, c.path, err))
			continue
		}
		if (c.only405 && code != http.StatusMethodNotAllowed) || (!c.only405 && (code < 400 || code >= 500)) {
			want := "405"
			if !c.only405 {
				want = "a 4xx refusal"
			}
			fails = append(fails, fmt.Sprintf("%s %s (%s): expected %s, got %d %s", c.method, c.path, show(map[string]any{"origin": c.hdr["Origin"] != "", "token": sendsToken(c.path, c.hdr)}), want, code, clip(body)))
		}
	}
	if len(fails) > 0 {
		return failList("every non-GET request refused with 405 in read-only mode", fails)
	}
	e.notef("POST, PUT, PATCH and DELETE refused with 405 even with the real token and a same-origin Origin; without the token also refused")
	return nil
}

func checkViewerShutdown(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	if code, _, _, err := v.do(ctx, http.MethodGet, "/api/runs", "", nil); err != nil || code != http.StatusOK {
		return fmt.Errorf("positive control: expected GET /api/runs to be served before shutdown, got %d (%v)", code, err)
	}
	start := time.Now()
	if err := v.stop(); err != nil {
		return fmt.Errorf("expected Serve to return nil when cancelled, got %w", err)
	}
	took := time.Since(start)
	addr := strings.TrimPrefix(v.url, "http://")
	if c, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		c.Close()
		return fmt.Errorf("expected %s to refuse connections after shutdown, a connection was accepted", addr)
	}
	if err := v.srv.Close(); err != nil {
		return fmt.Errorf("close the viewer's database: %w", err)
	}
	// With every handle closed, the files can be removed (on Windows an open
	// handle prevents that).
	var stuck []string
	for _, p := range dbFiles(v.db) {
		if err := os.Remove(p); err != nil {
			stuck = append(stuck, fmt.Sprintf("%s: %v", filepath.Base(p), err))
		}
	}
	if len(stuck) > 0 {
		return fmt.Errorf("expected the database files to be removable after the viewer closed, could not remove: %s", strings.Join(stuck, "; "))
	}
	e.notef("Serve returned nil %s after cancel, the port refused new connections, and the database files were released", took.Round(100*time.Microsecond))
	return nil
}

func checkViewerLoopback(ctx context.Context, e *Env) error {
	// Only CheckAddr is called for the refused forms, so nothing ever binds
	// beyond loopback even if the check fails.
	var fails []string
	for _, a := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.0.2.1:0", "example.com:0"} {
		if err := serve.CheckAddr(a, false); err == nil {
			fails = append(fails, fmt.Sprintf("%s was accepted", a))
		}
	}
	for _, a := range []string{"127.0.0.1:0", "localhost:0", "[::1]:0"} {
		if err := serve.CheckAddr(a, false); err != nil {
			fails = append(fails, fmt.Sprintf("loopback %s was refused: %v", a, err))
		}
	}
	if err := serve.CheckAddr("0.0.0.0:0", true); err != nil {
		fails = append(fails, fmt.Sprintf("0.0.0.0:0 with remote access asked for was refused: %v", err))
	}
	if len(fails) > 0 {
		return failList("non-loopback listen addresses refused without --allow-remote, loopback ones accepted", fails)
	}
	e.notef("wildcard, non-loopback and named addresses refused; 127.0.0.1, localhost and ::1 accepted")
	return nil
}

func checkViewerToken(ctx context.Context, e *Env) error {
	v, err := e.startViewer(ctx)
	if err != nil {
		return err
	}
	wrong := strings.Repeat("0", len(v.token))
	if wrong == v.token {
		wrong = strings.Repeat("1", len(v.token))
	}
	var fails []string
	for _, c := range []struct {
		path, token string // token "" sends none
		want        int
	}{
		{"/api/runs", v.token, http.StatusOK},
		{"/api/runs", "", http.StatusUnauthorized},
		{"/api/runs", wrong, http.StatusUnauthorized},
		{"/api/runs", v.token[:len(v.token)-1], http.StatusUnauthorized},
		{"/api/session", "", http.StatusUnauthorized},
		{"/api/run/" + v.runID, "", http.StatusUnauthorized},
		{"/", "", http.StatusOK},
		{"/app.js", "", http.StatusOK},
	} {
		code, _, body, err := v.do(ctx, http.MethodGet, c.path, "", map[string]string{serve.TokenHeader: c.token})
		if err != nil {
			fails = append(fails, fmt.Sprintf("GET %s: %v", c.path, err))
			continue
		}
		which := "no token"
		switch c.token {
		case v.token:
			which = "the token"
		case "":
		default:
			which = "a wrong token"
		}
		if code != c.want {
			fails = append(fails, fmt.Sprintf("GET %s with %s: expected %d, got %d %s", c.path, which, c.want, code, clip(body)))
		}
		if strings.Contains(body, v.token) {
			fails = append(fails, fmt.Sprintf("GET %s with %s: the response contains the token", c.path, which))
		}
	}
	// No endpoint hands out the token, not even to a request that has it.
	if code, _, body, err := v.do(ctx, http.MethodGet, "/api/session", "", nil); err != nil || code != http.StatusOK {
		fails = append(fails, fmt.Sprintf("GET /api/session with the token: expected 200, got %d (%v)", code, err))
	} else if strings.Contains(body, v.token) {
		fails = append(fails, "GET /api/session returned the token")
	}
	if len(fails) > 0 {
		return failList("every /api/ request without the exact token refused with 401, static files open, and the token never sent back", fails)
	}
	e.notef("/api/ refused with 401 without the token or with a wrong one; the page and app.js open; no response carried the token")
	return nil
}

// sendsToken reports whether do sends the token for path with hdr.
func sendsToken(path string, hdr map[string]string) bool {
	t, named := hdr[serve.TokenHeader]
	if named {
		return t != ""
	}
	return strings.HasPrefix(path, "/api/")
}
