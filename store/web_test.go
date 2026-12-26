package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/web"
)

// fakeWeb answers every fetch, and keeps what it was asked.
type fakeWeb struct {
	mu    sync.Mutex
	asked []web.Request
	page  func(web.Request) (web.Page, error)
	hold  chan struct{} // when set, a fetch waits for it
}

func (f *fakeWeb) Fetch(ctx context.Context, r web.Request) (web.Page, error) {
	f.mu.Lock()
	f.asked = append(f.asked, r)
	page := f.page
	f.mu.Unlock()
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-ctx.Done():
			return web.Page{}, errors.New("stopped")
		}
	}
	if page != nil {
		return page(r)
	}
	return web.Page{URL: r.URL, FinalURL: r.URL, Status: 200, Type: "text/plain", Bytes: 5, Text: "hello"}, nil
}

func (f *fakeWeb) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

// webDB is a database with a running session S1 with the web settings given,
// and a task T1 that worker-1 has claimed.
func webDB(t *testing.T, settings string) (*DB, *fakeWeb) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fakeWeb{}
	db.UseWeb(f)
	webSession1(t, db, "S1", settings)
	return db, f
}

func webSession1(t *testing.T, db *DB, id, settings string) {
	t.Helper()
	ctx, a := context.Background(), Actor{Agent: "planner"}
	if err := db.CreateSession(ctx, Session{ID: id, Goal: "g", ConfigJSON: `{"web":` + settings + `}`}, a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, id, nil, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: id, Title: "read the manual"}, 0, a); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ClaimNextTask(ctx, id, "worker-1", worker); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

var worker = Actor{Agent: "worker-1", RunID: "run-1"}

// fetch starts a fetch and waits for what comes of it.
func fetch(t *testing.T, db *DB, id, url string) web.Page {
	t.Helper()
	n, err := db.StartWebFetch(context.Background(), id, "T1", url, worker)
	if err != nil {
		t.Fatal(err)
	}
	for range 500 {
		p, done, err := db.WebFetchResult(context.Background(), id, n)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return p
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("no result")
	return web.Page{}
}

func TestFetchesAreHeldToTheSessionsSites(t *testing.T) {
	ctx := context.Background()
	db, f := webDB(t, `{"sites":["example.org"]}`)
	if p := fetch(t, db, "S1", "https://www.example.org/a"); p.Text != "hello" || p.Refused != "" {
		t.Errorf("%+v", p)
	}
	if got := f.asked[0]; len(got.Sites) != 1 || got.Sites[0] != "example.org" {
		t.Errorf("the fetcher was given %+v", got)
	}
	for _, u := range []string{"https://notexample.org/", "https://example.org.evil.test/", "http://10.0.0.1/", "ftp://example.org/", "nonsense"} {
		if p := fetch(t, db, "S1", u); p.Refused == "" {
			t.Errorf("%s: %+v", u, p)
		}
	}
	if f.n() != 1 {
		t.Errorf("the fetcher was asked %d times", f.n())
	}
	u, err := db.SessionWeb(ctx, "S1")
	if err != nil || u.Fetched != 1 || u.Refused != 5 || u.Sent != 1 || u.Failed != 0 || u.Max != web.DefaultMaxFetches {
		t.Errorf("%+v %v", u, err)
	}
	fs, err := db.WebFetches(ctx, "S1", 0)
	if err != nil || len(fs) != 6 || fs[0].URL != "https://www.example.org/a" || fs[0].Agent != "worker-1" || fs[0].TaskID != "T1" || fs[0].RunID != "run-1" ||
		fs[0].Status != 200 || fs[0].Bytes != 5 || !fs[0].Sent || fs[1].Sent || !strings.Contains(fs[1].Refused, "notexample.org is not one of this session's sites") {
		t.Errorf("%+v %v", fs, err)
	}
	if fs, _ := db.WebFetches(ctx, "S1", 2); len(fs) != 2 || fs[1].URL != "nonsense" {
		t.Errorf("the newest two: %+v", fs)
	}
	rs, err := db.Refusals(ctx, "S1", 10)
	if err != nil || len(rs) != 5 || rs[4].Method != EventWebFetch || rs[4].Agent != "worker-1" || rs[4].Goal != 1 || !strings.Contains(rs[4].Reason, "notexample.org") {
		t.Errorf("refusals %+v %v", rs, err)
	}
}

// What the fetcher itself refuses (a redirect that leaves the sites) is
// recorded as a refusal too, and counts as sent; a failure is not a refusal.
func TestFetcherRefusalsAndFailures(t *testing.T) {
	ctx := context.Background()
	db, f := webDB(t, `{"sites":["example.org"]}`)
	f.page = func(r web.Request) (web.Page, error) {
		if strings.HasSuffix(r.URL, "/moved") {
			return web.Page{URL: r.URL, FinalURL: "https://example.org/moved", Refused: "other.test is not one of this session's sites"}, nil
		}
		return web.Page{}, errors.New("the web fetcher could not be reached")
	}
	if p := fetch(t, db, "S1", "https://example.org/moved"); p.Refused == "" {
		t.Errorf("%+v", p)
	}
	if p := fetch(t, db, "S1", "https://example.org/x"); p.Failed != "the web fetcher could not be reached" {
		t.Errorf("%+v", p)
	}
	if u, _ := db.SessionWeb(ctx, "S1"); u.Refused != 1 || u.Failed != 1 || u.Fetched != 0 || u.Sent != 2 {
		t.Errorf("%+v", u)
	}
	if rs, _ := db.Refusals(ctx, "S1", 10); len(rs) != 1 {
		t.Errorf("%+v", rs)
	}
}

func TestASessionWithoutSitesFetchesNothing(t *testing.T) {
	db, f := webDB(t, `{}`)
	if p := fetch(t, db, "S1", "https://example.org/"); !strings.Contains(p.Refused, "lists no sites") || f.n() != 0 {
		t.Errorf("%+v", p)
	}
	if _, err := db.AskSite(context.Background(), Decision{SessionID: "S1"}, askFor("example.org"), "", worker); err == nil || !strings.Contains(err.Error(), "lists no sites") {
		t.Errorf("%v", err)
	}
	other, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	webSession1(t, other, "S1", `{"sites":["example.org"]}`)
	if _, err := other.StartWebFetch(context.Background(), "S1", "", "https://example.org/", worker); !errors.Is(err, ErrNoWeb) {
		t.Errorf("a database with no fetcher: %v", err)
	}
}

// The session's limit holds also for fetches that are asked for together, and
// for every goal of the session.
func TestFetchLimit(t *testing.T) {
	ctx := context.Background()
	db, f := webDB(t, `{"sites":["example.org"],"max_fetches":3}`)
	f.hold = make(chan struct{})
	refused := 0
	for i := range 5 {
		n, err := db.StartWebFetch(ctx, "S1", "", fmt.Sprintf("https://example.org/%d", i), worker)
		if err != nil {
			t.Fatal(err)
		}
		if p, done, _ := db.WebFetchResult(ctx, "S1", n); done && strings.Contains(p.Refused, "all of its 3 page fetches") {
			refused++
		}
	}
	close(f.hold)
	db.web.wg.Wait()
	if refused != 2 || f.n() != 3 {
		t.Errorf("%d refused, %d sent", refused, f.n())
	}
	if p := fetch(t, db, "S1", "https://example.org/x"); p.Refused == "" {
		t.Errorf("%+v", p)
	}
	// The ceiling holds whatever a stored setting says.
	webSession1(t, db, "S2", `{"sites":["example.org"],"max_fetches":999999}`)
	if u, _ := db.SessionWeb(ctx, "S2"); u.Max != web.MaxFetchesCeiling {
		t.Errorf("%+v", u)
	}
}

func TestOnlySoManyFetchesInHand(t *testing.T) {
	db, f := webDB(t, `{"sites":["example.org"]}`)
	f.hold = make(chan struct{})
	defer close(f.hold)
	var err error
	for range maxInHand {
		if _, err = db.StartWebFetch(context.Background(), "S1", "", "https://example.org/", worker); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.StartWebFetch(context.Background(), "S1", "", "https://example.org/", worker); err == nil {
		t.Error("one more was taken")
	}
}

// Closing the database ends the fetches in hand, and they are recorded.
func TestCloseStopsFetches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.UseWeb(&fakeWeb{hold: make(chan struct{})})
	webSession1(t, db, "S1", `{"sites":["example.org"]}`)
	if _, err := db.StartWebFetch(context.Background(), "S1", "", "https://example.org/", worker); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	db.Close()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("closing took %s", d)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if u, err := db.SessionWeb(context.Background(), "S1"); err != nil || u.Failed != 1 {
		t.Errorf("%+v %v", u, err)
	}
}

func TestAskSiteAllowed(t *testing.T) {
	ctx := context.Background()
	db, f := webDB(t, `{"sites":["example.org"]}`)
	if p := fetch(t, db, "S1", "https://docs.test/a"); p.Refused == "" || p.Host != "docs.test" {
		t.Fatalf("%+v", p)
	}
	got1, err := db.AskSite(ctx, Decision{SessionID: "S1", TaskID: "T1", Question: "ignored", Default: SiteAllow, Options: []string{"x"}},
		SiteAsk{" Docs.test ", "read the\nmanual", " https://example.org/a links  to it "}, "worker-1", worker)
	d := got1.Decision
	if err != nil || got1.State != SiteAsked || !got1.Waits() {
		t.Fatalf("%+v %v", got1, err)
	}
	if d, _ = db.GetDecision(ctx, "S1", d.ID); d.Why != "read the manual" || d.Evidence != "https://example.org/a links to it" || d.SiteReason() != "" {
		t.Errorf("%+v", d)
	}
	if d.Kind != KindSiteRequest || d.Site() != "docs.test" || d.Default != SiteRefuse || !d.Held() ||
		!strings.Contains(d.Question, "Allow the website docs.test, with its subdomains, for the rest of this session?\nWhy: read the manual\nEvidence: https://example.org/a links to it\nAsked by worker-1 for task T1 (read the manual).") {
		t.Errorf("%+v", d)
	}
	if task, _ := db.GetTask(ctx, "S1", "T1"); task.Status != TaskWaiting {
		t.Errorf("the task is %s", task.Status)
	}
	// Asked is not allowed.
	if p := fetch(t, db, "S1", "https://docs.test/a"); p.Refused == "" {
		t.Errorf("%+v", p)
	}
	if _, err := db.AnswerDecision(ctx, "S1", d.ID, SiteAllow, "", "Andy", Actor{Agent: "viewer"}); err != nil {
		t.Fatal(err)
	}
	if task, _ := db.GetTask(ctx, "S1", "T1"); task.Status != TaskOpen {
		t.Errorf("the task is %s", task.Status)
	}
	if p := fetch(t, db, "S1", "https://www.docs.test/a"); p.Text != "hello" {
		t.Errorf("%+v", p)
	}
	if got := f.asked[f.n()-1].Sites; len(got) != 2 || got[1] != "docs.test" {
		t.Errorf("the fetcher was given %v", got)
	}
	u, _ := db.SessionWeb(ctx, "S1")
	if len(u.Approved) != 1 || u.Approved[0].Site != "docs.test" || u.Approved[0].By != "Andy" || u.Approved[0].Decision != "D1" || u.Approved[0].At.IsZero() {
		t.Errorf("%+v", u)
	}
	for h, id := range map[string]string{"www.docs.test": "D1", "docs.test": "D1", "www.example.org": ""} {
		if r, err := db.AskSite(ctx, Decision{SessionID: "S1"}, askFor(h), "", worker); err != nil || r.State != SiteAllowed || r.Decision.ID != id {
			t.Errorf("a site it may read, %s: %+v %v", h, r, err)
		}
	}

	// A follow-on goal keeps it; a copy does not.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.EndSession(ctx, "S1", "goal_met", "", Actor{Agent: "runner"})
	must(err)
	_, err = db.AddGoal(ctx, "S1", "and then", "Andy", "", Actor{Agent: "viewer"})
	must(err)
	_, err = db.StartNextGoal(ctx, "S1", "Andy", Actor{Agent: "viewer"})
	must(err)
	if p := fetch(t, db, "S1", "https://docs.test/b"); p.Refused != "" {
		t.Errorf("in the next goal: %+v", p)
	}
	src, _ := db.GetSession(ctx, "S1")
	_, err = db.CreateSeededSession(ctx, Session{ID: "S2", Goal: "g", ConfigJSON: src.ConfigJSON, Draft: true, CopiedFrom: "S1"}, "S1", []SeedGoal{{N: 1, Text: "g"}}, "Andy", "", Actor{Agent: "viewer"})
	must(err)
	must(db.RunDraft(ctx, "S2", "Andy", Actor{Agent: "viewer"}))
	if u, err := db.SessionWeb(ctx, "S2"); err != nil || len(u.Approved) != 0 || len(u.Sites) != 1 || u.Sent != 0 {
		t.Errorf("the copy: %+v %v", u, err)
	}
	if p := fetch(t, db, "S2", "https://docs.test/b"); p.Refused == "" {
		t.Errorf("in the copy: %+v", p)
	}
}

func TestAskSiteChecks(t *testing.T) {
	ctx := context.Background()
	db, _ := webDB(t, `{"sites":["example.org"]}`)
	for _, h := range []string{"", "https://docs.test/", "10.0.0.1", "localhost", "docs.test\nSite: evil.test", "*.docs.test"} {
		if _, err := db.AskSite(ctx, Decision{SessionID: "S1"}, askFor(h), "", worker); err == nil {
			t.Errorf("%q was asked for", h)
		}
	}
	for want, x := range map[string]SiteAsk{
		"why is required: one short line":              {"docs.test", " \n", "https://example.org/a"},
		"evidence is required: what points to":         {"docs.test", "read the manual", ""},
		"why is 161 characters; the limit is 160":      {"docs.test", strings.Repeat("x", 161), "https://example.org/a"},
		"evidence is 301 characters; the limit is 300": {"docs.test", "read the manual", strings.Repeat("x", 301)},
	} {
		if _, err := db.AskSite(ctx, Decision{SessionID: "S1"}, x, "", worker); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
	if ds, _ := db.SessionDecisions(ctx, "S1"); len(ds) != 0 {
		t.Errorf("%+v", ds)
	}
	// The question is only ever worded here.
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", Kind: KindSiteRequest, Question: "May I?", Options: []string{"allow", "refuse"}, Default: "allow",
		Context: "Site: docs.test"}, "", worker); err == nil {
		t.Error("a site request with words of its own")
	}
	// Another kind of question that is allowed gives no site.
	d := Decision{Kind: "gate_ask", Status: DecisionAnswered, Answer: SiteAllow, Context: "Site: docs.test"}
	if d.SiteApproved() {
		t.Error("another kind of decision gives a site")
	}
}
