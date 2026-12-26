package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/web"
)

// fakeProbes is a fakeWeb that also looks names up and checks hosts: "gone"
// names do not exist, "slow" ones have no answer.
type fakeProbes struct {
	fakeWeb
	mu     sync.Mutex
	looked []web.LookupRequest
	hosts  []web.CheckRequest
	fail   error
	check  func(web.CheckRequest) ([]web.HostReport, error)
}

func (f *fakeProbes) Lookup(ctx context.Context, r web.LookupRequest) ([]web.NameAnswer, error) {
	f.mu.Lock()
	f.looked = append(f.looked, r)
	f.mu.Unlock()
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-ctx.Done():
		}
	}
	if f.fail != nil {
		return nil, f.fail
	}
	var out []web.NameAnswer
	for _, n := range r.Names {
		a := web.NameAnswer{Name: n}
		switch {
		case strings.HasPrefix(n, "gone"):
			a.Missing = true
		case strings.HasPrefix(n, "slow"):
			a.Failed = "no answer (timed out)"
		default:
			a.Records = []web.Record{{Type: "A", Value: "10.0.0.7", Private: true}}
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeProbes) Check(_ context.Context, r web.CheckRequest) ([]web.HostReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = append(f.hosts, r)
	if f.fail != nil {
		return nil, f.fail
	}
	if f.check != nil {
		return f.check(r)
	}
	var out []web.HostReport
	for _, h := range r.Hosts {
		c := web.HostReport{Host: h, DNS: web.NameAnswer{Name: h}, HTTPS: web.Answer{Status: 200}, Title: "T"}
		if strings.HasPrefix(h, "gone") {
			c = web.HostReport{Host: h, DNS: web.NameAnswer{Name: h, Missing: true}, Failed: "not asked: it has no address"}
		}
		out = append(out, c)
	}
	return out, nil
}

func probeDB(t *testing.T, settings string) (*DB, *fakeProbes) {
	db, _ := webDB(t, settings)
	f := &fakeProbes{}
	db.UseWeb(f)
	return db, f
}

func result[T any](t *testing.T, ask func() (T, bool, error)) T {
	t.Helper()
	for range 1000 {
		got, done, err := ask()
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("no result")
	panic("")
}

func lookup(t *testing.T, db *DB, names ...string) []web.NameAnswer {
	t.Helper()
	id, err := db.StartLookup(context.Background(), "S1", "T1", names, nil, worker)
	if err != nil {
		t.Fatal(err)
	}
	return result(t, func() ([]web.NameAnswer, bool, error) { return db.LookupResult(context.Background(), "S1", id) })
}

func checkHosts(t *testing.T, db *DB, hosts ...string) []web.HostReport {
	t.Helper()
	id, err := db.StartHostCheck(context.Background(), "S1", "T1", hosts, worker)
	if err != nil {
		t.Fatal(err)
	}
	return result(t, func() ([]web.HostReport, bool, error) { return db.HostCheckResult(context.Background(), "S1", id) })
}

func TestLookupsAreHeldToTheSitesAndCounted(t *testing.T) {
	ctx := context.Background()
	db, f := probeDB(t, `{"sites":["example.org"],"max_lookups":5}`)
	as := lookup(t, db, "www.example.org", "notexample.org", "gone.example.org", "data.evil.test", "slow.example.org", "example.org.evil.test")
	if as[0].Records[0].Value != "10.0.0.7" || !as[1].Unlisted || !as[2].Missing || as[3].Refused == "" || as[4].Failed == "" || as[5].Refused == "" || as[3].Name != "data.evil.test" {
		t.Errorf("%+v", as)
	}
	if r := f.looked[0]; !slices.Equal(r.Names, []string{"www.example.org", "gone.example.org", "slow.example.org"}) || !slices.Equal(r.Sites, []string{"example.org"}) ||
		!slices.Equal(r.Types, []string{"A", "AAAA", "CNAME"}) {
		t.Errorf("the fetcher was asked %+v", r)
	}
	u, err := db.SessionWeb(ctx, "S1")
	if want := (NameUse{Max: 5, Sent: 3, Found: 1, Missing: 1, Refused: 3, Failed: 1}); err != nil || u.Names != want || u.Sent != 0 {
		t.Errorf("%+v %v", u.Names, err)
	}
	// Two are left: the third is refused, and nothing after that is sent.
	as = lookup(t, db, "a.example.org", "b.example.org", "c.example.org")
	if as[1].Refused != "" || !strings.Contains(as[2].Refused, "all of its 5 name lookups") {
		t.Errorf("%+v", as)
	}
	if as = lookup(t, db, "d.example.org"); as[0].Refused == "" || len(f.looked) != 2 {
		t.Errorf("%+v after %d", as, len(f.looked))
	}
	ls, err := db.NameLookups(ctx, "S1", 0)
	if err != nil || len(ls) != 3 || ls[0].Agent != "worker-1" || ls[0].TaskID != "T1" || ls[0].RunID != "run-1" || len(ls[0].Rows) != 6 ||
		ls[0].Rows[0] != "www.example.org: A 10.0.0.7 (not a public address)" || ls[0].Rows[2] != "gone.example.org: does not exist" || ls[0].Refused != 3 {
		t.Errorf("%+v %v", ls, err)
	}
	rs, err := db.Refusals(ctx, "S1", 10)
	if err != nil || len(rs) != 3 || rs[2].Method != EventNameLookup || rs[2].Agent != "worker-1" || !strings.Contains(rs[2].Reason, "notexample.org is not one") || !strings.Contains(rs[2].Reason, "data.evil.test") {
		t.Errorf("refusals %+v %v", rs, err)
	}
	if a, err := db.WebAllowance(ctx, "S1"); err != nil || a != (WebAllowance{Fetches: 200, MaxFetches: 200, Lookups: 0, MaxLookups: 5}) {
		t.Errorf("%+v %v", a, err)
	}
	for _, names := range [][]string{nil, make([]string, web.MaxNames+1)} {
		if _, err := db.StartLookup(ctx, "S1", "T1", names, nil, worker); err == nil {
			t.Errorf("%d names were taken", len(names))
		}
	}
	if _, err := db.StartLookup(ctx, "S1", "T1", []string{"example.org"}, []string{"ANY"}, worker); err == nil {
		t.Error("the type ANY was taken")
	}
}

// What is in hand counts against the limit at once.
func TestLookupsInHandCount(t *testing.T) {
	db, f := probeDB(t, `{"sites":["example.org"],"max_lookups":2}`)
	f.hold = make(chan struct{})
	first, err := db.StartLookup(context.Background(), "S1", "T1", []string{"a.example.org", "b.example.org"}, nil, worker)
	if err != nil {
		t.Fatal(err)
	}
	if as := lookup(t, db, "c.example.org"); as[0].Refused == "" {
		t.Errorf("%+v", as)
	}
	close(f.hold)
	result(t, func() ([]web.NameAnswer, bool, error) { return db.LookupResult(context.Background(), "S1", first) })
}

func TestHostChecksCountAsFetches(t *testing.T) {
	ctx := context.Background()
	db, f := probeDB(t, `{"sites":["example.org"],"max_fetches":7,"timeout_seconds":30,"site_delay_seconds":3}`)
	hs := checkHosts(t, db, "www.example.org", "evil.test", "gone.example.org", "10.0.0.1")
	if hs[0].Title != "T" || !hs[1].Unlisted || hs[1].Refused == "" || !hs[2].DNS.Missing || hs[3].Refused == "" || hs[3].Unlisted {
		t.Errorf("%+v", hs)
	}
	if r := f.hosts[0]; !slices.Equal(r.Hosts, []string{"www.example.org", "gone.example.org"}) || r.Session != "S1" || r.Seconds != 30 || r.Delay.All != 3 || !slices.Equal(r.Sites, []string{"example.org"}) {
		t.Errorf("the fetcher was asked %+v", r)
	}
	u, err := db.SessionWeb(ctx, "S1")
	if want := (HostUse{Answered: 1, Refused: 2, Failed: 1, Fetches: 4}); err != nil || u.Hosts != want || u.Sent != 4 || u.Fetched != 0 {
		t.Errorf("%+v %v", u, err)
	}
	// Three fetches are left: room for one host, and then for one page.
	hs = checkHosts(t, db, "a.example.org", "b.example.org")
	if hs[0].Refused != "" || !strings.Contains(hs[1].Refused, "too few of its 7 page fetches left; a host takes 2") {
		t.Errorf("%+v", hs)
	}
	if p := fetch(t, db, "S1", "https://example.org/"); p.Refused != "" {
		t.Errorf("%+v", p)
	}
	if p := fetch(t, db, "S1", "https://example.org/"); !strings.Contains(p.Refused, "all of its 7 page fetches") {
		t.Errorf("%+v", p)
	}
	cs, err := db.HostChecks(ctx, "S1", 0)
	if err != nil || len(cs) != 2 || cs[0].Fetches != 4 || len(cs[0].Rows) != 4 || !strings.HasPrefix(cs[0].Rows[0], "www.example.org: https 200") || cs[0].Agent != "worker-1" {
		t.Errorf("%+v %v", cs, err)
	}
	if rs, err := db.Refusals(ctx, "S1", 10); err != nil || len(rs) != 3 || rs[2].Method != EventHostCheck {
		t.Errorf("refusals %+v %v", rs, err)
	}
	if a, _ := db.WebAllowance(ctx, "S1"); a.Fetches != 0 || a.MaxFetches != 7 {
		t.Errorf("%+v", a)
	}
	if _, err := db.StartHostCheck(ctx, "S1", "T1", make([]string, web.MaxHosts+1), worker); err == nil {
		t.Error("too many hosts were taken")
	}
}

func TestProbesWithoutSitesOrAFetcher(t *testing.T) {
	ctx := context.Background()
	db, f := probeDB(t, `{}`)
	if as := lookup(t, db, "example.org"); !strings.Contains(as[0].Refused, "lists no sites") {
		t.Errorf("%+v", as)
	}
	if hs := checkHosts(t, db, "example.org"); !strings.Contains(hs[0].Refused, "lists no sites") {
		t.Errorf("%+v", hs)
	}
	if len(f.looked)+len(f.hosts) != 0 {
		t.Error("the fetcher was asked")
	}
	db, f = probeDB(t, `{"sites":["example.org"]}`)
	f.fail = errors.New("the web fetcher could not be reached")
	if as := lookup(t, db, "example.org"); as[0].Failed != "no answer: the web fetcher could not be reached" || as[0].Missing {
		t.Errorf("%+v", as)
	}
	if hs := checkHosts(t, db, "example.org"); !strings.Contains(hs[0].Text(), "could not be reached") {
		t.Errorf("%+v", hs)
	}
	if u, _ := db.SessionWeb(ctx, "S1"); u.Names.Failed != 1 || u.Hosts.Failed != 1 {
		t.Errorf("%+v", u)
	}
	id, _ := db.StartLookup(ctx, "S1", "T1", []string{"example.org"}, nil, worker)
	if _, _, err := db.HostCheckResult(ctx, "S1", id); !errors.Is(err, ErrNotFound) {
		t.Errorf("a lookup was given out as a check: %v", err)
	}
	db.UseWeb(&fakeWeb{}) // one that fetches pages only
	if _, err := db.StartLookup(ctx, "S1", "T1", []string{"example.org"}, nil, worker); !errors.Is(err, ErrNoWeb) {
		t.Error(err)
	}
}

// An approved site counts as listed, and a full call fits its event.
func TestProbesOfApprovedSitesAndFullCalls(t *testing.T) {
	ctx := context.Background()
	db, _ := probeDB(t, `{"sites":["example.org"]}`)
	r, err := db.AskSite(ctx, Decision{SessionID: "S1"}, askFor("other.test"), "", Actor{Agent: "planner"})
	d := r.Decision
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AnswerDecision(ctx, "S1", d.ID, SiteAllow, "", "Andy", Actor{Agent: "person"}); err != nil {
		t.Fatal(err)
	}
	if as := lookup(t, db, "www.other.test"); as[0].Refused != "" {
		t.Errorf("%+v", as)
	}
	var names []string
	for i := range web.MaxNames {
		names = append(names, fmt.Sprintf("n%d.%s.example.org", i, strings.Repeat("x", 60)))
	}
	lookup(t, db, names...)
	if ls, err := db.NameLookups(ctx, "S1", 1); err != nil || len(ls) != 1 || len(ls[0].Rows) != web.MaxNames || ls[0].Found != web.MaxNames {
		t.Errorf("%d %v", len(ls), err)
	}
}
