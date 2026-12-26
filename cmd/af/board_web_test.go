package main

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// --site and --max-fetches go into the session's settings, give the workers
// and the reviewer the tool, and board show prints them; a name that is not
// a plain host name is refused.
func TestBoardSiteFlags(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	base := []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming"}
	for _, bad := range []string{"https://example.org", "example.org/docs", "*.example.org", "10.0.0.1", "example.org:8080"} {
		if err := run(ctx, append(slices.Clone(base), "--site", bad), &strings.Builder{}); err == nil {
			t.Errorf("--site %s was taken", bad)
		}
	}
	var out strings.Builder
	if err := run(ctx, append(slices.Clone(base), "--site", "example.org,docs.example.net", "--site", "example.com", "--max-fetches", "7", "--max-lookups", "90", "--site-failures", "2", "--max-site-requests", "40"), &out); err != nil {
		t.Fatal(err, out.String())
	}
	m := regexp.MustCompile(`S\d[\w.-]*`).FindString(out.String())
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := db.GetSession(ctx, m)
	if err != nil {
		t.Fatal(m, err)
	}
	cfg, err := board.ParseConfig(s.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Web.Sites, []string{"example.org", "docs.example.net", "example.com"}) || cfg.Web.MaxFetches != 7 || cfg.Web.MaxLookups != 90 || cfg.Web.SiteFailures != 2 || cfg.Web.MaxSiteRequests != 40 ||
		!slices.Contains(cfg.Worker.Tools, board.WebFetchTool) || !slices.Contains(cfg.Reviewer.Tools, board.WebFetchTool) || slices.Contains(cfg.Planner.Tools, board.WebFetchTool) {
		t.Errorf("%+v %q %q %q", cfg.Web, cfg.Worker.Tools, cfg.Reviewer.Tools, cfg.Planner.Tools)
	}
	js := `{"sent":3,"found":1,"missing":2,"refused":0,"failed":0,"rows":["a","b","c"]}`
	if _, err := db.AppendEvent(ctx, store.Event{SessionID: m, Agent: "worker-1", Type: store.EventNameLookup, DataJSON: js}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendEvent(ctx, store.Event{SessionID: m, Agent: "worker-1", Type: store.EventHostCheck, DataJSON: `{"answered":2,"failed":1,"fetches":6}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendEvent(ctx, store.Event{SessionID: m, Agent: "worker-1", Type: store.EventSiteClosed, DataJSON: `{"host":"example.net","failures":2,"since":"2026-12-26T10:00:00Z"}`}); err != nil {
		t.Fatal(err)
	}
	ask := store.SiteAsk{Site: "other.test", Why: "read the dates", Evidence: "https://example.org/a"}
	if _, err := db.AskSite(ctx, store.Decision{SessionID: m}, ask, "", store.Actor{Agent: "worker-1"}); err == nil {
		t.Error("an ended session asked for a site")
	}
	out.Reset()
	if err := run(ctx, []string{"board", "show", m, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"6 of at most 7 used", "names:    1 found, 2 do not exist, 0 refused, 0 failed; 3 of at most 90 looked up", "hosts:    2 answered, 0 refused, 1 failed; 6 page fetches",
		"closed:   example.net, after 2 failures in a row since "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in show:\n%s", want, out.String())
		}
	}
	if !strings.Contains(out.String(), "websites: example.org, docs.example.net, example.com\n") {
		t.Errorf("show:\n%s", out.String())
	}
}

// The person's side of a request for a website and of a site closed for
// failing, from the command line.
func TestBoardSiteCommands(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := store.Actor{Agent: "worker-1"}
	if err := db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", ConfigJSON: `{"web":{"sites":["example.org"]}}`}, a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "S1", nil, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AskSite(ctx, store.Decision{SessionID: "S1"}, store.SiteAsk{Site: "other.test", Why: "read the dates", Evidence: "https://example.org/a"}, "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendEvent(ctx, store.Event{SessionID: "S1", Type: store.EventSiteClosed, DataJSON: `{"host":"example.org","failures":5,"since":"2026-12-26T10:00:00Z"}`}); err != nil {
		t.Fatal(err)
	}
	af := func(want string, args ...string) {
		t.Helper()
		var out strings.Builder
		err := run(ctx, append(append([]string{"board"}, args...), "--db", dbPath), &out)
		if s := out.String() + errText(err); !strings.Contains(s, want) {
			t.Errorf("%q: %s", args, s)
		}
	}
	af("site: other.test\n     why: read the dates\n     evidence: https://example.org/a\n", "show", "S1")
	af("answered: refuse", "decide", "S1", "D1", "--answer", "refuse", "--note", "not ours")
	af("no longer waiting", "decide", "S1", "D1", "--answer", "refuse")
	af("D1 has no entries", "seen", "S1", "D1")
	if _, err := db.AskSite(ctx, store.Decision{SessionID: "S1"}, store.SiteAsk{Site: "other.test", Why: "count them", Evidence: "a lookup"}, "", store.Actor{Agent: "planner"}); err != nil {
		t.Fatal(err)
	}
	af("also needed by planner (new since the answer): count them; evidence: a lookup", "show", "S1")
	af("give a session id and a decision id", "seen", "S1")
	af("D1 has 1 further needs, not 2", "seen", "S1", "D1", "--entries", "2")
	af("D1 of session S1: 0 of its 1 entries are new since the answer", "seen", "S1", "D1")
	af("give a session id and a host", "reopen-site", "S1")
	af("other.test is not closed in this session", "reopen-site", "S1", "other.test")
	af("example.org is open again in session S1", "reopen-site", "S1", "example.org", "--by", "Andy")
	af("example.org is not closed in this session", "reopen-site", "S1", "example.org")
	// The answer can change once the session has ended.
	if _, err := db.EndSession(ctx, "S1", "goal_met", "", store.Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	af("answered: allow (by person (af board decide))\ntheir answer before was refuse", "decide", "S1", "D1", "--answer", "allow")
	af("answered before: refuse, by person (af board decide) at ", "show", "S1")
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
