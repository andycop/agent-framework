package serve

import (
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestCheckPattern(t *testing.T) {
	for _, p := range []string{"GET /api/x", "POST /api/x/{id}", "PUT /a", "PATCH /a", "DELETE /a/{id}", "GET /{$}"} {
		if err := checkPattern(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	for _, p := range []string{"/api/x", "api/x", "HEAD /api/x", "OPTIONS /x", "get /x", "GET x", "GET", ""} {
		if err := checkPattern(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestAddRoutesRefusesMistakes(t *testing.T) {
	saved := append([]routeEntry(nil), routes...)
	t.Cleanup(func() { routes = saved })
	noop := func(*Server, http.ResponseWriter, *http.Request) {}
	for name, r := range map[string]route{
		"duplicate":  {"GET /api/runs", noop},
		"no method":  {"/api/new", noop},
		"no handler": {"GET /api/new", nil},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: addRoutes did not panic", name)
				}
			}()
			addRoutes(r)
		}()
	}
	if len(routes) != len(saved) {
		t.Errorf("a refused route was added: %d routes, want %d", len(routes), len(saved))
	}
}

// Every GET route in the table is reachable through the handler, with its
// wildcards filled from the seeded run. A route that is registered but not
// wired, or shadowed by another, fails here. Write-only routes are served in
// write mode and absent (404) in read-only mode.
func TestRouteTableIsServed(t *testing.T) {
	_, ro, roPath := newTestServer(t)
	_, rw, rwPath := newWriteServer(t)
	seedForks(t, roPath)
	seedForks(t, rwPath)
	seedBoard(t, roPath)
	seedBoard(t, rwPath)
	fill := strings.NewReplacer("{$}", "", "{id}", "run1", "{row}", "r3", "{file}", "core.js")
	var gets, writeOnly int
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if rt.writeOnly {
			writeOnly++
		}
		if method != http.MethodGet {
			continue
		}
		gets++
		target := fill.Replace(path)
		if strings.HasPrefix(path, "/api/groups/") {
			target = strings.Replace(path, "{id}", "g1", 1)
		}
		if strings.HasPrefix(path, "/api/board/sessions/") {
			target = strings.NewReplacer("{id}", "S1", "{n}", "1").Replace(path)
		}
		if strings.HasPrefix(path, "/api/chat/conversations/") {
			target = strings.Replace(path, "{id}", "chat2", 1)
		}
		if strings.Contains(target, "{") {
			t.Errorf("%s: no test value for a wildcard", rt.pattern)
			continue
		}
		if rec := do(rw, http.MethodGet, target, testHost); rec.Code >= 300 {
			t.Errorf("write mode: %s: GET %s = %d %s", rt.pattern, target, rec.Code, rec.Body.String())
		}
		rec := do(ro, http.MethodGet, target, testHost)
		if rt.writeOnly && rec.Code != http.StatusNotFound {
			t.Errorf("read-only: write-only %s: GET %s = %d, want 404", rt.pattern, target, rec.Code)
		}
		if !rt.writeOnly && rec.Code >= 300 {
			t.Errorf("read-only: %s: GET %s = %d %s", rt.pattern, target, rec.Code, rec.Body.String())
		}
	}
	if gets < 9 || writeOnly < 6 {
		t.Errorf("only %d GET routes and %d write-only routes in the table", gets, writeOnly)
	}
}

// Each module the page imports exists, every module is imported by
// something, and module file names fit what the server will serve.
func TestModuleGraph(t *testing.T) {
	importRe := regexp.MustCompile(`(?m)^\s*import\s+(?:[^'"]*?\s+from\s+)?['"]([^'"]+)['"]`)
	read := func(name string) string {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(b)
	}
	entries, err := fs.ReadDir(staticFS, "static/js")
	if err != nil {
		t.Fatal(err)
	}
	imported := map[string]bool{}
	check := func(from, dir, body string) {
		for _, m := range importRe.FindAllStringSubmatch(body, -1) {
			spec := m[1]
			if !strings.HasPrefix(spec, "./") {
				t.Errorf("%s imports %q: only ./ paths in the same tree are allowed", from, spec)
				continue
			}
			target := dir + strings.TrimPrefix(spec, "./")
			if _, err := staticFS.Open("static/" + target); err != nil {
				t.Errorf("%s imports %q, which does not exist", from, spec)
			}
			imported[target] = true
		}
	}
	check("app.js", "", read("app.js"))
	for _, e := range entries {
		if !moduleName.MatchString(e.Name()) {
			t.Errorf("js/%s: the server would not serve this name", e.Name())
		}
		check("js/"+e.Name(), "js/", read("js/"+e.Name()))
	}
	for _, e := range entries {
		if !imported["js/"+e.Name()] {
			t.Errorf("js/%s is not imported by anything", e.Name())
		}
	}
	if !strings.Contains(read("js/tabs.js"), "import './timeline.js';") || !strings.Contains(read("js/tabs.js"), "import './context.js';") {
		t.Error("tabs.js does not import the tab modules")
	}
}

func TestCSPTightened(t *testing.T) {
	for _, want := range []string{"require-trusted-types-for 'script'", "trusted-types 'none'", "worker-src 'none'", "frame-src 'none'"} {
		if !strings.Contains(CSP, want) {
			t.Errorf("CSP lacks %q", want)
		}
	}
}
