package serve

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A test-only write route: it exists only in the test binary, so the real
// server has no write endpoint yet. It reports the size of the body it read,
// or 413 when the guard's body cap cut it off.
const echoPath = "/api/test/echo"

func init() {
	addRoutes(route{"POST " + echoPath, func(_ *Server, w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"read": len(b)})
	}})
}

const testOrigin = "http://" + testHost

// newWriteServer returns a write-mode server over a seeded database. It
// never touches the real settings file, environment or af binary: settings
// go to a temporary file, the environment is empty unless env says
// otherwise, and launches run the fake af in fakeaf_test.go.
func newWriteServer(t *testing.T, opts ...func(*Options)) (*Server, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "af.db")
	seed(t, path)
	o := Options{
		Write: true, Executable: fakeAF(t), SettingsPath: filepath.Join(dir, "config", "agent-framework", "settings.json"),
		CorpusDir: filepath.Join(dir, "corpus"), Getenv: func(string) string { return "" },
	}
	for _, f := range opts {
		f(&o)
	}
	s := NewWithOptions(path, o)
	s.auditOut = io.Discard // tests that read it set their own
	t.Cleanup(func() { s.Close() })
	return s, testHandler(s, false), path
}

// noTokenHeader, set on a test request, stops testHandler adding the token.
const noTokenHeader = "X-Test-No-Token"

// tokenHandler is a server's handler as the page reaches it: every request
// carries the token (unless it sets noTokenHeader, or its own token) and
// the connection's local address, and the peer lookup reports this user.
// Tests of the token and peer checks themselves use rawHandler or replace
// s.peerUID.
type tokenHandler struct {
	s   *Server
	raw http.Handler
}

func (th tokenHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(noTokenHeader) != "" {
		r.Header.Del(noTokenHeader)
	} else if r.Header.Get(TokenHeader) == "" {
		r.Header.Set(TokenHeader, th.s.token)
	}
	if r.Context().Value(http.LocalAddrContextKey) == nil {
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(testAddr)))
	}
	th.raw.ServeHTTP(w, r)
}

// testHandler wraps s's handler in tokenHandler, with a peer lookup that
// always reports this process's user.
func testHandler(s *Server, allowRemote bool) http.Handler {
	if s.peerUID != nil {
		s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return os.Getuid(), nil }
	}
	return tokenHandler{s: s, raw: s.Handler(testAddr, allowRemote)}
}

// rawHandler is s's handler with nothing added.
func rawHandler(s *Server) http.Handler { return s.Handler(testAddr, false) }

// tokenOf returns the token of the server behind a testHandler.
func tokenOf(h http.Handler) string { return h.(tokenHandler).s.token }

// serverOf returns the server behind a testHandler.
func serverOf(h http.Handler) *Server { return h.(tokenHandler).s }

var noToken reqOpt = withHeader(noTokenHeader, "1")

type reqOpt func(*http.Request)

func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }
func withHost(h string) reqOpt      { return func(r *http.Request) { r.Host = h } }

func send(h http.Handler, method, target, body string, opts ...reqOpt) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = testHost
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionOf(t *testing.T, h http.Handler) sessionJSON {
	t.Helper()
	var s sessionJSON
	getJSON(t, h, "/api/session", &s)
	return s
}

// Without --write, a non-GET request is refused before routing, even when it
// carries an Origin and the token and names a real write route.
func TestReadOnlyRefusesWriteRoute(t *testing.T) {
	_, h, path := newTestServer(t)
	before := sum(t, path)
	s := sessionOf(t, h)
	if s.Write || s.Setup || s.TokenHeader != TokenHeader {
		t.Fatalf("read-only session = %+v", s)
	}
	rec := send(h, http.MethodPost, echoPath, "{}", withHeader("Origin", testOrigin))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" || rec.Header().Get("Content-Security-Policy") != CSP {
		t.Fatalf("POST without --write = %d %v", rec.Code, rec.Header())
	}
	if sum(t, path) != before {
		t.Error("database changed")
	}
}

func TestSessionAndToken(t *testing.T) {
	srv, h, _ := newWriteServer(t)
	s := sessionOf(t, h)
	if !s.Write || s.Setup || s.TokenHeader != TokenHeader {
		t.Fatalf("write session = %+v", s)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(srv.token) {
		t.Fatalf("token %q", srv.token)
	}
	_, h2, _ := newWriteServer(t)
	if tokenOf(h2) == srv.token {
		t.Error("two servers share a token")
	}
	ro, _, _ := newTestServer(t)
	if ro.token == "" || ro.token == srv.token {
		t.Error("a read-only server needs its own token too")
	}
	setup, _, _ := newWriteServer(t, func(o *Options) { o.Setup = true })
	if !setup.Setup() {
		t.Error("setup option ignored")
	}
	if NewWithOptions("x.db", Options{Setup: true}).Setup() {
		t.Error("setup without write")
	}
}

// Server.URL carries the token in the fragment, never in the path or query
// (which reach the server and its logs).
func TestServerURL(t *testing.T) {
	s, _, _ := newTestServer(t)
	got := s.URL(testAddr)
	if got != "http://127.0.0.1:8123/#t="+s.token {
		t.Fatalf("URL = %q", got)
	}
	wild := &net.TCPAddr{IP: net.IPv4zero, Port: 47821}
	if got := s.URL(wild); got != "http://127.0.0.1:47821/#t="+s.token {
		t.Fatalf("wildcard URL = %q", got)
	}
}

// Every /api/ route refuses a request without the right token, in both
// modes and for every method; static files stay open. The route table is
// walked, so a new route cannot forget it.
func TestAPINeedsToken(t *testing.T) {
	_, ro, roPath := newTestServer(t)
	_, rw, rwPath := newWriteServer(t)
	seedForks(t, roPath)
	seedForks(t, rwPath)
	seedBoard(t, roPath)
	seedBoard(t, rwPath)
	fill := strings.NewReplacer("{$}", "", "{id}", "run1", "{row}", "r3", "{file}", "core.js")
	bad := map[string]reqOpt{
		"no token":    noToken,
		"wrong token": withHeader(TokenHeader, strings.Repeat("0", 64)),
		"lower case":  withHeader(TokenHeader, strings.ToUpper(tokenOf(rw))),
		"query token": func(r *http.Request) {
			r.Header.Set(noTokenHeader, "1")
			q := r.URL.Query()
			q.Set("t", tokenOf(rw))
			r.URL.RawQuery = q.Encode()
		},
	}
	api := 0
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		target := fill.Replace(path)
		if !strings.HasPrefix(target, "/api/") {
			continue
		}
		api++
		for mode, h := range map[string]http.Handler{"read-only": ro, "write": rw} {
			for name, opt := range bad {
				rec := send(h, method, target, "{}", opt, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
				if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"no_token"`) {
					t.Errorf("%s: %s %s with %s = %d %s", mode, method, target, name, rec.Code, rec.Body.String())
				}
			}
		}
	}
	if api < 15 {
		t.Errorf("only %d /api/ routes in the table", api)
	}
	// Unknown /api/ paths and odd spellings are refused the same way, not
	// with a 404 that would tell a prober what exists.
	for _, target := range []string{"/api/nothing", "/api", "/api/", "//api/runs", "/x/../api/runs", "/API/runs"} {
		rec := send(ro, http.MethodGet, target, "", noToken)
		if target == "/API/runs" {
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d", target, rec.Code)
			}
			continue
		}
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusMovedPermanently {
			t.Errorf("GET %s without token = %d %s", target, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "run1") {
			t.Errorf("GET %s without token leaks data", target)
		}
	}
	// The page itself loads without the token.
	for _, target := range []string{"/", "/app.js", "/app.css", "/js/core.js", "/favicon.ico", "/llms.txt"} {
		if rec := send(ro, http.MethodGet, target, "", noToken); rec.Code >= 300 {
			t.Errorf("GET %s without token = %d", target, rec.Code)
		}
	}
}

// The token is in no response body or header, from any GET route, in
// either mode, and the page's own files do not contain it.
func TestTokenNeverReturned(t *testing.T) {
	sro, ro, roPath := newTestServer(t)
	srw, rw, rwPath := newWriteServer(t, func(o *Options) { o.Setup = true })
	seedForks(t, roPath)
	seedForks(t, rwPath)
	seedBoard(t, roPath)
	seedBoard(t, rwPath)
	configure(t, rw)
	fill := strings.NewReplacer("{$}", "", "{id}", "run1", "{row}", "r3", "{file}", "core.js")
	targets := []string{"/api/nothing", "/js/agent.js", "/js/write.js"}
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if method != http.MethodGet {
			continue
		}
		target := fill.Replace(path)
		target = strings.Replace(target, "/api/groups/run1", "/api/groups/g1", 1)
		target = strings.Replace(target, "/api/board/sessions/run1", "/api/board/sessions/S1", 1)
		target = strings.Replace(target, "/api/chat/conversations/run1", "/api/chat/conversations/chat2", 1)
		targets = append(targets, target)
	}
	for _, c := range []struct {
		h   http.Handler
		tok string
	}{{ro, sro.token}, {rw, srw.token}} {
		for _, target := range targets {
			for _, opt := range []reqOpt{func(*http.Request) {}, noToken} {
				rec := send(c.h, http.MethodGet, target, "", opt)
				if strings.Contains(rec.Body.String(), c.tok) {
					t.Errorf("GET %s: body leaks the token", target)
				}
				for k, vs := range rec.Header() {
					for _, v := range vs {
						if strings.Contains(v, c.tok) {
							t.Errorf("GET %s: header %s leaks the token", target, k)
						}
					}
				}
			}
		}
	}
	// A write's response does not carry it either.
	rec := writeReq(t, rw, http.MethodPut, "/api/settings", map[string]any{"model": "m"})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), srw.token) {
		t.Errorf("PUT settings = %d, leaks token: %v", rec.Code, strings.Contains(rec.Body.String(), srw.token))
	}
}

func TestWriteGuard(t *testing.T) {
	_, h, path := newWriteServer(t)
	before := sum(t, path)
	token := tokenOf(h)
	good := []reqOpt{withHeader("Origin", testOrigin), withHeader(TokenHeader, token)}
	opts := func(extra ...reqOpt) []reqOpt { return append(append([]reqOpt{}, good...), extra...) }

	rec := send(h, http.MethodPost, echoPath, `{"a":1}`, good...)
	var got map[string]int
	json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got["read"] != 7 {
		t.Fatalf("good POST = %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(h, http.MethodPost, echoPath, "{}", opts(withHeader("Sec-Fetch-Site", "same-origin"))...); rec.Code != http.StatusOK {
		t.Errorf("same-origin fetch metadata = %d", rec.Code)
	}
	// The origin may be spelled in another case: hosts are case-insensitive.
	if rec := send(h, http.MethodPost, echoPath, "{}", withHost("localhost:8123"), withHeader("Origin", "http://LOCALHOST:8123"), withHeader(TokenHeader, token)); rec.Code != http.StatusOK {
		t.Errorf("localhost origin = %d", rec.Code)
	}

	refused := []struct {
		name string
		opts []reqOpt
		code int
	}{
		{"no token", []reqOpt{withHeader("Origin", testOrigin), noToken}, http.StatusUnauthorized},
		{"wrong token", opts(withHeader(TokenHeader, strings.Repeat("0", 64))), http.StatusUnauthorized},
		{"short token", opts(withHeader(TokenHeader, token[:63])), http.StatusUnauthorized},
		{"token plus junk", opts(withHeader(TokenHeader, token+"0")), http.StatusUnauthorized},
		{"no origin", []reqOpt{withHeader(TokenHeader, token)}, http.StatusForbidden},
		{"null origin", opts(withHeader("Origin", "null")), http.StatusForbidden},
		{"other site", opts(withHeader("Origin", "http://evil.example:8123")), http.StatusForbidden},
		{"other port", opts(withHeader("Origin", "http://127.0.0.1:9999")), http.StatusForbidden},
		{"https origin", opts(withHeader("Origin", "https://127.0.0.1:8123")), http.StatusForbidden},
		{"origin with path", opts(withHeader("Origin", testOrigin+"/")), http.StatusForbidden},
		{"localhost origin to IP host", opts(withHeader("Origin", "http://localhost:8123")), http.StatusForbidden},
		{"cross-site fetch metadata", opts(withHeader("Sec-Fetch-Site", "cross-site")), http.StatusForbidden},
		{"same-site fetch metadata", opts(withHeader("Sec-Fetch-Site", "same-site")), http.StatusForbidden},
		{"rebinding host", opts(withHost("evil.example:8123"), withHeader("Origin", "http://evil.example:8123")), http.StatusForbidden},
	}
	for _, c := range refused {
		rec := send(h, http.MethodPost, echoPath, "{}", c.opts...)
		if rec.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body.String(), c.code)
		}
		if rec.Header().Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: refusal without CSP", c.name)
		}
	}

	// Every non-GET method goes through the same guard.
	for _, m := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		if rec := send(h, m, echoPath, "", noToken); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without token = %d", m, rec.Code)
		}
		if rec := send(h, m, echoPath, ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s with the token but no origin = %d", m, rec.Code)
		}
	}
	// GET needs only the token in write mode.
	if rec := do(h, http.MethodGet, "/api/runs", testHost); rec.Code != http.StatusOK {
		t.Errorf("GET in write mode = %d", rec.Code)
	}
	// A guarded request to a read route is not routed to it.
	if rec := send(h, http.MethodPost, "/api/runs", "{}", good...); rec.Code != http.StatusNotFound {
		t.Errorf("POST /api/runs = %d", rec.Code)
	}
	// The body cap applies before the handler sees the body.
	big := strings.Repeat("x", maxWriteBody+1)
	if rec := send(h, http.MethodPost, echoPath, big, good...); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body = %d", rec.Code)
	}
	if sum(t, path) != before {
		t.Error("database changed")
	}
}
