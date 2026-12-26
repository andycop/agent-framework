package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

var testAddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8123}

const testHost = "127.0.0.1:8123"

// seed writes a finished run with a masked tool result, plus an empty run
// that has not ended.
func seed(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := w.CreateRun(ctx, store.Run{ID: "run1", StartedAt: start, Task: "Count the errors", Model: "m", Policy: "mask", TokenCounter: "est",
		ConfigJSON: `{"max_turns":3}`}); err != nil {
		t.Fatal(err)
	}
	b := ledger.NewBuilder("run1", nil)
	rows := b.Add(llm.UserText("Count the errors"), 0)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: "plan"},
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"ERROR"}`)},
	}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText("c1", strings.Repeat("ERROR <script>alert(1)</script>\n", 100), false)}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("100 errors")}}, 2)...)
	if err := w.AppendRows(ctx, rows...); err != nil {
		t.Fatal(err)
	}
	in1, in2, out := 400, 700, 9
	v1 := []policy.ViewItem{{RowID: "r0", State: ledger.StateFull, Tokens: rows[0].Tokens}}
	v2 := append(append([]policy.ViewItem{}, v1...),
		policy.ViewItem{RowID: "r1", State: ledger.StateFull, Tokens: rows[1].Tokens},
		policy.ViewItem{RowID: "r2", State: ledger.StateFull, Tokens: rows[2].Tokens},
		policy.ViewItem{RowID: "r3", State: ledger.StateMasked, Tokens: 6})
	for _, c := range []store.Call{
		{RunID: "run1", Step: 1, StartedAt: start, Latency: 1200 * time.Millisecond, InputTokens: &in1, OutputTokens: &out, EstViewTokens: 4, EstFullTokens: 4, View: v1, StopReason: "tool_use"},
		{RunID: "run1", Step: 2, StartedAt: start.Add(2 * time.Second), Latency: 800 * time.Millisecond, InputTokens: &in2, OutputTokens: &out, EstViewTokens: 20, EstFullTokens: 900, View: v2, StopReason: "end_turn", PolicyError: ""},
	} {
		if err := w.RecordCall(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.RecordDecisions(ctx, "run1", 2, []policy.Decision{{RowID: "r3", State: ledger.StateMasked, Text: "[grep ERROR: 100 lines]", Reason: "older than 0"}}); err != nil {
		t.Fatal(err)
	}
	if err := w.FinishRun(ctx, "run1", start.Add(5*time.Second), "completed", "", "100 errors"); err != nil {
		t.Fatal(err)
	}
	if err := w.CreateRun(ctx, store.Run{ID: "run2", StartedAt: start.Add(time.Hour), Task: "pending", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
}

func newTestServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	s := New(path)
	t.Cleanup(func() { s.Close() })
	return s, testHandler(s, false), path
}

func do(h http.Handler, method, target, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func getJSON(t *testing.T, h http.Handler, target string, v any) {
	t.Helper()
	rec := do(h, http.MethodGet, target, testHost)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", target, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET %s: content type %q", target, ct)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
}

func TestAPIShapes(t *testing.T) {
	_, h, _ := newTestServer(t)

	var list runsJSON
	getJSON(t, h, "/api/runs", &list)
	if list.Total != 2 || len(list.Runs) != 2 || list.Runs[0].ID != "run2" || list.Limit != listDefault {
		t.Fatalf("runs = %+v", list)
	}
	r1 := list.Runs[1]
	if r1.Task != "Count the errors" || r1.Calls != 2 || r1.Turns != 2 || r1.InputTokens != 1100 || r1.OutputTokens != 18 ||
		r1.EstTokens != 24 || r1.ReportedCalls != 2 || r1.Ended == "" || r1.TerminalReason != "completed" {
		t.Fatalf("run1 summary = %+v", r1)
	}
	if list.Runs[0].Ended != "" || list.Runs[0].Calls != 0 {
		t.Fatalf("pending run = %+v", list.Runs[0])
	}
	getJSON(t, h, "/api/runs?limit=1&offset=1", &list)
	if len(list.Runs) != 1 || list.Runs[0].ID != "run1" || list.Limit != 1 || list.Offset != 1 {
		t.Fatalf("paged runs = %+v", list)
	}
	getJSON(t, h, "/api/runs?limit=999999", &list)
	if list.Limit != listMax {
		t.Fatalf("limit not capped: %d", list.Limit)
	}

	// Raw keys, so a renamed field is caught.
	var raw map[string]json.RawMessage
	getJSON(t, h, "/api/runs/run1", &raw)
	for _, k := range []string{"run", "version", "ended", "rows", "rows_truncated", "calls", "calls_truncated", "decisions", "decisions_truncated"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("run payload lacks %q", k)
		}
	}
	var d runDetailJSON
	getJSON(t, h, "/api/runs/run1", &d)
	if d.Run.ID != "run1" || d.Run.FinalText != "100 errors" || string(d.Run.Config) != `{"max_turns":3}` || !d.Ended || d.Version == "" {
		t.Fatalf("run = %+v", d.Run)
	}
	if len(d.Rows) != 5 {
		t.Fatalf("rows = %d", len(d.Rows))
	}
	res := d.Rows[3]
	if res.Kind != "tool_result" || res.Tool != "grep" || res.CallID != "c1" || len([]rune(res.Preview)) != rowPreview || res.Chars <= rowPreview {
		t.Fatalf("result row = %+v", res)
	}
	if d.Rows[2].Args != `{"pattern":"ERROR"}` {
		t.Fatalf("tool_use args = %q", d.Rows[2].Args)
	}
	if len(d.Calls) != 2 || d.Calls[1].Counts != (countsJSON{Full: 3, Masked: 1}) || len(d.Calls[1].View) != 4 ||
		d.Calls[1].View[3] != (viewItemJSON{Row: "r3", State: "masked", Tokens: 6}) || d.Calls[0].DurationMS != 1200 ||
		d.Calls[0].InputTokens == nil || *d.Calls[0].InputTokens != 400 {
		t.Fatalf("calls = %+v", d.Calls)
	}
	if len(d.Decisions) != 1 || d.Decisions[0] != (decisionJSON{Step: 2, Row: "r3", State: "masked", Reason: "older than 0"}) {
		t.Fatalf("decisions = %+v", d.Decisions)
	}

	var rc rowContentJSON
	getJSON(t, h, "/api/runs/run1/rows/r3", &rc)
	if rc.Text != strings.Repeat("ERROR <script>alert(1)</script>\n", 100) || rc.Truncated || rc.Block == "" ||
		len(rc.Decisions) != 1 || rc.Decisions[0].Text != "[grep ERROR: 100 lines]" {
		t.Fatalf("row content = %+v", rc)
	}

	var v versionJSON
	getJSON(t, h, "/api/runs/run1/version", &v)
	if v.Version != d.Version || !v.Ended {
		t.Fatalf("version = %+v", v)
	}
	var empty runDetailJSON
	getJSON(t, h, "/api/runs/run2", &empty)
	if empty.Ended || len(empty.Calls) != 0 || empty.Calls == nil || empty.Rows == nil {
		t.Fatalf("empty run = %+v", empty)
	}

	for _, target := range []string{"/api/runs/nope", "/api/runs/nope/version", "/api/runs/run1/rows/r99", "/api/nothing", "/etc/passwd", "/static/app.js",
		"/js/nope.js", "/js/Core.js", "/js/core.js.map", "/js/core", "/js/sub%2Fcore.js", "/js/", "/static/js/core.js"} {
		if rec := do(h, http.MethodGet, target, testHost); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, rec.Code)
		}
	}
}

func TestHostCheck(t *testing.T) {
	_, h, _ := newTestServer(t)
	remote := testHandler(New(filepath.Join(t.TempDir(), "none.db")), true)
	cases := []struct {
		host          string
		local, remote bool
	}{
		{"127.0.0.1:8123", true, true},
		{"localhost:8123", true, true},
		{"LOCALHOST:8123", true, true},
		{"[::1]:8123", true, true},
		{"127.0.0.2:8123", true, true},
		{"192.168.1.20:8123", false, true},
		{"[2001:db8::1]:8123", false, true},
		{"evil.example:8123", false, false},
		{"localhost.evil.example:8123", false, false},
		{"127.0.0.1.nip.io:8123", false, false},
		{"127.0.0.1:9999", false, false},
		{"localhost", false, false},
		{"127.0.0.1", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		rec := do(h, http.MethodGet, "/api/runs", c.host)
		if got := rec.Code != http.StatusForbidden; got != c.local {
			t.Errorf("local: Host %q -> %d", c.host, rec.Code)
		}
		if rec.Code == http.StatusForbidden && rec.Header().Get("Content-Security-Policy") != CSP {
			t.Errorf("403 without CSP for %q", c.host)
		}
		rec = do(remote, http.MethodGet, "/app.js", c.host)
		if got := rec.Code != http.StatusForbidden; got != c.remote {
			t.Errorf("remote: Host %q -> %d", c.host, rec.Code)
		}
	}
}

func TestMethodCheck(t *testing.T) {
	_, h, path := newTestServer(t)
	before := sum(t, path)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions, "TRACE"} {
		for _, target := range []string{"/", "/api/runs", "/api/runs/run1"} {
			rec := do(h, m, target, testHost)
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
				t.Errorf("%s %s = %d (Allow %q)", m, target, rec.Code, rec.Header().Get("Allow"))
			}
		}
	}
	if sum(t, path) != before {
		t.Error("database changed")
	}
}

func TestSecurityHeaders(t *testing.T) {
	_, h, _ := newTestServer(t)
	for _, c := range []struct{ target, ctype string }{
		{"/", "text/html; charset=utf-8"},
		{"/app.js", "text/javascript; charset=utf-8"},
		{"/app.css", "text/css; charset=utf-8"},
		{"/js/core.js", "text/javascript; charset=utf-8"},
		{"/js/tabs.js", "text/javascript; charset=utf-8"},
		{"/api/session", "application/json; charset=utf-8"},
		{"/api/runs", "application/json; charset=utf-8"},
		{"/api/runs/run1/rows/r3", "application/json; charset=utf-8"},
		{"/missing", "application/json; charset=utf-8"},
	} {
		rec := do(h, http.MethodGet, c.target, testHost)
		hd := rec.Header()
		if hd.Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: CSP = %q", c.target, hd.Get("Content-Security-Policy"))
		}
		if hd.Get("Content-Type") != c.ctype || hd.Get("X-Content-Type-Options") != "nosniff" ||
			hd.Get("X-Frame-Options") != "DENY" || hd.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers %v", c.target, hd)
		}
	}
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "object-src 'none'", "base-uri 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(CSP, want) {
			t.Errorf("CSP lacks %q", want)
		}
	}
	if strings.Contains(CSP, "unsafe-inline") || strings.Contains(CSP, "unsafe-eval") {
		t.Error("CSP allows inline script or eval")
	}
}

// The embedded page must work under the CSP and offline: no inline script or
// style, no event-handler attributes, no external URLs, and the script never
// parses strings as HTML.
func TestStaticFilesAreSelfContained(t *testing.T) {
	read := func(name string) string {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	html, css := read("index.html"), read("app.css")
	scripts := map[string]string{"app.js": read("app.js")}
	modules, err := fs.ReadDir(staticFS, "static/js")
	if err != nil || len(modules) == 0 {
		t.Fatalf("no modules in static/js: %v", err)
	}
	for _, m := range modules {
		scripts["js/"+m.Name()] = read("js/" + m.Name())
	}
	if !strings.Contains(html, `<script type="module" src="app.js"></script>`) {
		t.Error("index.html does not load app.js as a module")
	}
	if m := regexp.MustCompile(`(?is)<script(?:\s[^>]*)?>\s*[^<\s]`).FindString(html); m != "" {
		t.Errorf("inline script in index.html: %q", m)
	}
	for _, bad := range []*regexp.Regexp{
		regexp.MustCompile(`(?i)<style`), regexp.MustCompile(`(?i)\sstyle=`), regexp.MustCompile(`(?i)\son[a-z]+=`),
	} {
		if m := bad.FindString(html); m != "" {
			t.Errorf("index.html: %q", m)
		}
	}
	external := regexp.MustCompile(`(?i)(https?:)?//[a-z0-9.-]+\.[a-z]{2,}|@import|url\(\s*['"]?(https?:|//)`)
	files := map[string]string{"index.html": html, "app.css": css}
	for name, body := range scripts {
		files[name] = body
	}
	for name, body := range files {
		// The name of the SVG namespace is a name: nothing is loaded from it.
		if m := external.FindString(strings.ReplaceAll(body, "'http://www.w3.org/2000/svg'", "")); m != "" {
			t.Errorf("%s references something external: %q", name, m)
		}
		if strings.ContainsAny(body, "\u2014\u2013") || strings.Contains(body, "&"+"mdash;") || strings.Contains(body, "&"+"ndash;") {
			t.Errorf("%s contains an em or en dash", name)
		}
	}
	for name, js := range scripts {
		for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "DOMParser", "createContextualFragment"} {
			if strings.Contains(js, bad) {
				t.Errorf("%s uses %s", name, bad)
			}
		}
	}
}

func sum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// Serving every endpoint leaves the database file byte for byte unchanged,
// and the connection the server holds refuses writes.
func TestReadOnly(t *testing.T) {
	s, h, path := newTestServer(t)
	before := sum(t, path)
	st, _ := os.Stat(path)
	for _, target := range []string{"/", "/api/runs", "/api/runs/run1", "/api/runs/run1/version", "/api/runs/run1/rows/r3", "/api/runs/run2"} {
		if rec := do(h, http.MethodGet, target, testHost); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", target, rec.Code)
		}
	}
	db, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateRun(context.Background(), store.Run{ID: "x", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "c"}); err == nil {
		t.Fatal("the server's database accepted a write")
	}
	s.Close()
	if sum(t, path) != before {
		t.Error("database file changed")
	}
	if st2, _ := os.Stat(path); st2.Mode() != st.Mode() {
		t.Errorf("mode changed %v -> %v", st.Mode(), st2.Mode())
	}
}

func TestNoDatabaseYet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "later.db")
	s := New(path)
	defer s.Close()
	h := testHandler(s, false)
	var empty runsJSON
	getJSON(t, h, "/api/runs", &empty)
	if empty.NoDatabase != path || empty.Runs == nil || len(empty.Runs) != 0 {
		t.Fatalf("no database list: %+v", empty)
	}
	rec := do(h, http.MethodGet, "/api/runs/run1", testHost)
	var body map[string]string
	json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusServiceUnavailable || body["code"] != "no_database" {
		t.Fatalf("no database: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the viewer created the database: %v", err)
	}
	if rec := do(h, http.MethodGet, "/", testHost); rec.Code != http.StatusOK {
		t.Fatalf("page without database = %d", rec.Code)
	}
	seed(t, path)
	var list runsJSON
	getJSON(t, h, "/api/runs", &list)
	if list.Total != 2 {
		t.Fatalf("after the database appeared: %+v", list)
	}
}

// The viewer reads a run while another connection (standing in for af run in
// another process) is still writing it.
func TestReadDuringConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CreateRun(ctx, store.Run{ID: "live", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	s := New(path)
	defer s.Close()
	h := testHandler(s, false)

	const n = 40
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var view []policy.ViewItem
		for i := 0; i < n; i++ {
			row := ledger.Row{RunID: "live", ID: ledger.RowID(i), Seq: i, Msg: i, Step: i, Role: llm.RoleAssistant,
				Kind: ledger.KindText, Tokens: 3, Block: llm.TextBlock(fmt.Sprintf("row %d", i)), CreatedAt: time.Now()}
			if i == 0 {
				row.Role = llm.RoleUser
			}
			if err := w.AppendRows(ctx, row); err != nil {
				t.Error(err)
				return
			}
			view = append(view, policy.ViewItem{RowID: row.ID, State: ledger.StateFull, Tokens: 3})
			if err := w.RecordCall(ctx, store.Call{RunID: "live", Step: i + 1, StartedAt: time.Now(), View: view, EstViewTokens: 3 * (i + 1)}); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(time.Millisecond)
		}
		if err := w.FinishRun(ctx, "live", time.Now(), "completed", "", "done"); err != nil {
			t.Error(err)
		}
	}()
	lastRows, lastVersion := 0, ""
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		var d runDetailJSON
		getJSON(t, h, "/api/runs/live", &d)
		if len(d.Rows) < lastRows {
			t.Fatalf("rows went backwards: %d after %d", len(d.Rows), lastRows)
		}
		// The payload is one snapshot: rows are written before the call that
		// sends them, so every call names only rows that are present.
		have := map[string]bool{}
		for _, r := range d.Rows {
			have[r.ID] = true
		}
		for _, c := range d.Calls {
			for _, it := range c.View {
				if !have[it.Row] {
					t.Fatalf("call %d names row %s missing from the same payload", c.Step, it.Row)
				}
			}
		}
		lastRows = len(d.Rows)
		var v versionJSON
		getJSON(t, h, "/api/runs/live/version", &v)
		lastVersion = v.Version
		if v.Ended {
			break
		}
	}
	wg.Wait()
	var d runDetailJSON
	getJSON(t, h, "/api/runs/live", &d)
	if !d.Ended || len(d.Rows) != n || len(d.Calls) != n || d.Version == "" || lastVersion == "" {
		t.Fatalf("final: ended=%v rows=%d calls=%d", d.Ended, len(d.Rows), len(d.Calls))
	}
}

func TestCheckAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1:0", "localhost:8080", "[::1]:0", "127.0.0.5:1"} {
		if err := CheckAddr(a, false); err != nil {
			t.Errorf("%s refused: %v", a, err)
		}
	}
	for _, a := range []string{":8080", "0.0.0.0:0", "[::]:0", "192.168.1.4:80", "example.com:80"} {
		err := CheckAddr(a, false)
		if err == nil || !strings.Contains(err.Error(), "--allow-remote") {
			t.Errorf("%s: %v", a, err)
		}
		if err := CheckAddr(a, true); err != nil {
			t.Errorf("%s with --allow-remote: %v", a, err)
		}
	}
	if err := CheckAddr("127.0.0.1", false); err == nil {
		t.Error("address without port accepted")
	}
	if _, err := Listen("0.0.0.0:0", false); err == nil {
		t.Error("Listen bound a wildcard address")
	}
}

func TestURL(t *testing.T) {
	cases := map[string]net.Addr{
		"http://127.0.0.1:80/": &net.TCPAddr{IP: net.IPv4zero, Port: 80},
		"http://[::1]:9/":      &net.TCPAddr{IP: net.IPv6loopback, Port: 9},
		"http://127.0.0.1:5/":  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5},
	}
	for want, a := range cases {
		if got := URL(a); got != want {
			t.Errorf("URL(%v) = %s, want %s", a, got, want)
		}
	}
}

// End to end over a real loopback listener: the printed URL works, a request
// naming another host is refused, and cancelling the context stops the server.
func TestServeLoopback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	ln, err := Listen("127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	s := New(path)
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln, false) }()

	// The printed URL carries the token in the fragment, which a client
	// never sends; the page sends it back in the header.
	printed := s.URL(ln.Addr())
	base, frag, _ := strings.Cut(printed, "#")
	if base != URL(ln.Addr()) || frag != "t="+s.token {
		t.Fatalf("printed URL %q", printed)
	}
	res, err := http.Get(printed)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET page = %d", res.StatusCode)
	}
	res, err = http.Get(base + "api/runs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || strings.Contains(string(body), "run1") {
		t.Fatalf("GET without token = %d %s", res.StatusCode, body)
	}
	req0, _ := http.NewRequest(http.MethodGet, base+"api/runs", nil)
	req0.Header.Set(TokenHeader, s.token)
	res, err = http.DefaultClient.Do(req0)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"run1"`) {
		t.Fatalf("GET = %d %s", res.StatusCode, body)
	}
	req, _ := http.NewRequest(http.MethodGet, URL(ln.Addr()), nil)
	req.Host = "attacker.example:" + fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("rebinding host = %d", res.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func TestBrowserCommand(t *testing.T) {
	const u = "http://127.0.0.1:5/"
	for goos, want := range map[string]string{
		"linux": "xdg-open " + u, "freebsd": "xdg-open " + u, "darwin": "open " + u,
		"windows": "rundll32 url.dll,FileProtocolHandler " + u,
	} {
		name, args := browserCommand(goos, u)
		if got := strings.Join(append([]string{name}, args...), " "); got != want {
			t.Errorf("%s: %q, want %q", goos, got, want)
		}
	}
	if err := OpenBrowser("file:///etc/passwd"); err == nil {
		t.Error("opened a non-http URL")
	}
}
