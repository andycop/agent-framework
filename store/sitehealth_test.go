package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/web"
)

// answers makes the fake fetcher answer with these statuses in turn: 0 for no
// connection, -1 for a failure that says nothing of the site.
func answers(f *fakeWeb, statuses ...int) {
	f.page = func(r web.Request) (web.Page, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := statuses[0]
		if len(statuses) > 1 {
			statuses = statuses[1:]
		}
		p := web.Page{URL: r.URL, FinalURL: r.URL, Status: n}
		switch n {
		case 0:
			p.Failed, p.Down = "the connection to the site failed", true
		case -1:
			p.Status, p.Failed = 0, "there is no site of that name"
		}
		return p, nil
	}
}

func closed(t *testing.T, db *DB, id string) []SiteClosure {
	t.Helper()
	u, err := db.SessionWeb(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u.Closed
}

// A host that fails five times in a row is closed to the session: nothing
// more is sent to it, by any way, and whoever asks is told why.
func TestAFailingSiteIsClosed(t *testing.T) {
	ctx := context.Background()
	db, f := webDB(t, `{"sites":["example.org"]}`)
	answers(f, 502, 503, 0, 500, 504)
	for i := range 5 {
		if len(closed(t, db, "S1")) != 0 {
			t.Fatalf("closed after %d failures", i)
		}
		if p := fetch(t, db, "S1", "https://example.org/a"); p.Refused != "" {
			t.Fatalf("%d: %+v", i, p)
		}
	}
	c := closed(t, db, "S1")
	if len(c) != 1 || c[0].Host != "example.org" || c[0].Failures != 5 || c[0].TaskID != "T1" || c[0].Since.IsZero() || c[0].At.Before(c[0].Since) {
		t.Fatalf("%+v", c)
	}
	p := fetch(t, db, "S1", "https://example.org/b")
	if want := "example.org has failed 5 times in a row since " + web.Clock(c[0].Since) + " and is closed for this session"; !strings.HasPrefix(p.Refused, want) {
		t.Errorf("%q", p.Refused)
	}
	if f.n() != 5 {
		t.Errorf("%d requests were sent", f.n())
	}
	// The other names of the site go on, and a redirect does not lead back.
	answers(f, 200)
	if p := fetch(t, db, "S1", "https://www.example.org/b"); p.Status != 200 {
		t.Errorf("%+v", p)
	}
	if got := f.asked[f.n()-1].Closed; !strings.Contains(got["example.org"], "closed for this session") {
		t.Errorf("the fetcher was told %v", got)
	}
	// It is the session's: another one is not concerned.
	webSession1(t, db, "S2", `{"sites":["example.org"]}`)
	if p := fetch(t, db, "S2", "https://example.org/b"); p.Status != 200 {
		t.Errorf("%+v", p)
	}
	// Recorded once, and open again for the person alone.
	evs, _ := db.SessionEvents(ctx, "S1", 0, 0)
	n := 0
	for _, e := range evs {
		if e.Type == EventSiteClosed {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d events", n)
	}
	if err := db.ReopenSite(ctx, "S1", "www.example.org", "Andy", Actor{Agent: "viewer"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a host that is open: %v", err)
	}
	if err := db.ReopenSite(ctx, "S1", "example.org", "Andy", Actor{Agent: "viewer"}); err != nil {
		t.Fatal(err)
	}
	answers(f, 502)
	for range 4 {
		if p := fetch(t, db, "S1", "https://example.org/a"); p.Refused != "" {
			t.Errorf("after it was opened: %+v", p)
		}
	}
	if c := closed(t, db, "S1"); len(c) != 0 {
		t.Errorf("counted from nought: %+v", c)
	}
	fetch(t, db, "S1", "https://example.org/a")
	if c := closed(t, db, "S1"); len(c) != 1 || c[0].Failures != 5 {
		t.Errorf("%+v", c)
	}
}

// What is not a failure of the site does not close it, and an answer starts
// the count again.
func TestWhatClosesNoSite(t *testing.T) {
	db, f := webDB(t, `{"sites":["example.org"],"site_failures":3}`)
	for what, st := range map[string][]int{
		"an answer between":      {502, 502, 200, 502, 502, 404, 502, 502},
		"too many requests":      {429, 429, 429, 429},
		"a name that is not":     {-1, -1, -1, -1},
		"client errors, and one": {403, 404, 401, 502},
	} {
		host := strings.ReplaceAll(strings.ReplaceAll(what, " ", "-"), ",", "") + ".example.org"
		answers(f, st...)
		for range st {
			if p := fetch(t, db, "S1", "https://"+host+"/"); p.Refused != "" {
				t.Errorf("%s: %+v", what, p)
			}
		}
	}
	if c := closed(t, db, "S1"); len(c) != 0 {
		t.Errorf("%+v", c)
	}
	// Three it is, also with a 429 in between, which says neither.
	answers(f, 502, 429, 502, 502)
	for range 4 {
		fetch(t, db, "S1", "https://down.example.org/")
	}
	if c := closed(t, db, "S1"); len(c) != 1 || c[0].Host != "down.example.org" || c[0].Failures != 3 {
		t.Errorf("%+v", c)
	}
}

// The three ways to a site count together, and hold after a restart. A
// connection of a command shows only that it was made: that does not make up
// for a server error.
func TestFailuresOfEveryWayCount(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeProbes{}
	db.UseWeb(f)
	webSession1(t, db, "S1", `{"sites":["example.org"],"site_failures":4}`)
	conn := func(o web.Outcome) {
		t.Helper()
		if err := db.recordConnection(web.Connection{Session: "S1", Agent: "worker-1", TaskID: "T1", Host: "example.org", Port: "443", Outcome: o, Sent: true}); err != nil {
			t.Fatal(err)
		}
	}
	answers(&f.fakeWeb, 502)
	conn(web.OutcomeDown)
	conn(web.OutcomeConnected) // makes up for the one before
	conn(web.OutcomeDown)
	fetch(t, db, "S1", "https://example.org/")
	conn(web.OutcomeConnected) // but not for a server error
	f.check = func(r web.CheckRequest) ([]web.HostReport, error) {
		return []web.HostReport{{Host: r.Hosts[0], HTTP: web.Answer{Status: 301}, ToHTTPS: true, HTTPS: web.Answer{Status: 502}}}, nil
	}
	checkHosts(t, db, "example.org")
	if c := closed(t, db, "S1"); len(c) != 0 {
		t.Fatalf("%+v", c)
	}
	db.Close()
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn(web.OutcomeDown)
	if c := closed(t, db, "S1"); len(c) != 1 || c[0].Failures != 4 {
		t.Fatalf("%+v", c)
	}
	db.UseWeb(f)
	if h := checkHosts(t, db, "example.org", "www.example.org"); !strings.Contains(h[0].Refused, "closed for this session") || h[1].Refused != "" {
		t.Errorf("%+v", h)
	}
	s, err := db.SessionSites(ctx, "S1")
	if err != nil || len(s.Closed) != 1 || len(s.Tasks) != 1 || s.Tasks[0].Site != "example.org" || s.Tasks[0].Requests != 8 || s.Tasks[0].Failed != 6 || s.Tasks[0].Unseen != 2 {
		t.Errorf("%+v %v", s, err)
	}
}

// A task may make so many requests to one site, whatever comes of them and by
// whatever way; another task, and another site, are not concerned.
func TestRequestsOfATaskToASite(t *testing.T) {
	ctx := context.Background()
	f := &fakeProbes{}
	db, _ := webDB(t, `{"sites":["example.org","other.test"],"max_site_requests_per_task":5}`)
	db.UseWeb(f)
	if err := db.recordConnection(web.Connection{Session: "S1", Agent: "worker-1", TaskID: "T1", Host: "a.example.org", Port: "443", Outcome: web.OutcomeConnected, Sent: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.recordConnection(web.Connection{Session: "S1", Agent: "worker-1", TaskID: "T1", Host: "evil.test", Refused: "no"}); err != nil {
		t.Fatal(err)
	}
	fetch(t, db, "S1", "https://example.org/")
	h := checkHosts(t, db, "1.example.org", "2.example.org", "3.example.org", "4.example.org", "1.other.test")
	const spent = "this task has made all of its 5 requests to example.org"
	if h[0].Refused+h[1].Refused+h[2].Refused+h[4].Refused != "" || !strings.HasPrefix(h[3].Refused, spent) {
		t.Errorf("%+v", h)
	}
	if p := fetch(t, db, "S1", "https://example.org/"); !strings.HasPrefix(p.Refused, spent) {
		t.Errorf("%+v", p)
	}
	if p := fetch(t, db, "S1", "https://other.test/"); p.Refused != "" {
		t.Errorf("another site: %+v", p)
	}
	for _, task := range []string{"T9", ""} { // the last: a run with no task
		if _, err := db.StartWebFetch(ctx, "S1", task, "https://example.org/", worker); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if u, _ := db.SessionWeb(ctx, "S1"); u.Refused != 1 || u.PerTask != 5 {
		t.Errorf("%+v", u)
	}
	// Those in hand count.
	db, g := webDB(t, `{"sites":["example.org"],"max_site_requests_per_task":2}`)
	g.hold = make(chan struct{})
	var ids []string
	for range 3 {
		id, err := db.StartWebFetch(ctx, "S1", "T1", "https://example.org/", worker)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if p, done, err := db.WebFetchResult(ctx, "S1", ids[2]); !done || err != nil || !strings.Contains(p.Refused, "all of its 2 requests") {
		t.Errorf("%+v %v %v", p, done, err)
	}
	close(g.hold)
}
