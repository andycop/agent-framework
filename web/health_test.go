package web

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOutcomes(t *testing.T) {
	for want, ps := range map[Outcome][]Page{
		OutcomeOK:    {{Status: 200}, {Status: 301}, {Status: 404}, {Status: 403}},
		OutcomeError: {{Status: 500}, {Status: 502}, {Status: 503}, {Status: 599}},
		OutcomeDown:  {{Down: true, Failed: "x"}},
		"":           {{Status: 429}, {Failed: "there is no site of that name"}, {Refused: "x"}},
	} {
		for _, p := range ps {
			if got := p.Outcome(); got != want {
				t.Errorf("%+v: %q, want %q", p, got, want)
			}
		}
	}
	for want, rs := range map[Outcome][]HostReport{
		OutcomeOK:    {{HTTPS: Answer{Status: 200}, HTTP: Answer{Down: true}}, {HTTPS: Answer{Down: true}, HTTP: Answer{Status: 200}}},
		OutcomeError: {{HTTPS: Answer{Status: 502}, HTTP: Answer{Status: 200}}, {HTTPS: Answer{Status: 502}, HTTP: Answer{Status: 301}, ToHTTPS: true}},
		OutcomeDown:  {{HTTPS: Answer{Down: true}, HTTP: Answer{Down: true}}, {HTTPS: Answer{Down: true}, HTTP: Answer{Status: 301}, ToHTTPS: true}},
		"":           {{HTTPS: Answer{Status: 429}, HTTP: Answer{Status: 429}}, {}},
	} {
		for _, r := range rs {
			if got := r.Outcome(); got != want {
				t.Errorf("%+v: %q, want %q", r, got, want)
			}
		}
	}
}

func TestSiteOf(t *testing.T) {
	sites := []string{"example.org", "docs.example.org", "crt.sh"}
	for host, want := range map[string]string{"example.org": "example.org", "a.b.example.org": "example.org", "x.docs.example.org": "docs.example.org", "other.test": "other.test"} {
		if got := SiteOf(host, sites); got != want {
			t.Errorf("%s: %s, want %s", host, got, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	for v, want := range map[string]int{"": 0, "30": 30, " 7 ": 7, "-5": 0, "99999": 600, "soon": 0,
		now.Add(90 * time.Second).Format(http.TimeFormat): 90, now.Add(-time.Hour).Format(http.TimeFormat): 0, now.Add(48 * time.Hour).Format(http.TimeFormat): 600} {
		if got := retryAfter(http.Header{"Retry-After": {v}}, now); got != want {
			t.Errorf("%q: %d, want %d", v, got, want)
		}
	}
}

// A closed host is not asked, neither at the start nor where a redirect
// leads.
func TestClosedHostIsNotAsked(t *testing.T) {
	const why = "down.example.org has failed"
	ctx, closed := context.Background(), map[string]string{"down.example.org": why}
	hits := map[string]int{}
	var mu sync.Mutex
	h := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.Host]++
		mu.Unlock()
		switch r.URL.Path {
		case "/busy":
			w.Header().Set("Retry-After", "40")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/ok":
		default:
			http.Redirect(w, r, "http://down.example.org/", http.StatusFound)
		}
	}
	pub := []string{"A 93.184.216.34"}
	f, _ := hostNet(t, map[string][]string{"example.org": pub, "down.example.org": pub}, h, nil, tls.Certificate{}, nil)
	for _, u := range []string{"http://down.example.org/ok", "http://example.org/to-down"} {
		p, err := f.Fetch(ctx, Request{URL: u, Sites: []string{"example.org"}, Closed: closed})
		if err != nil || !strings.HasSuffix(p.Refused, why) {
			t.Errorf("%s: %+v %v", u, p, err)
		}
	}
	rs, err := f.Check(ctx, CheckRequest{Hosts: []string{"example.org"}, Sites: []string{"example.org"}, Closed: closed})
	if err != nil || len(rs) != 1 || !strings.Contains(rs[0].Stopped, "redirects to down.example.org, not followed: "+why) {
		t.Errorf("%+v %v", rs, err)
	}
	if mu.Lock(); hits["down.example.org"] != 0 || hits["example.org"] != 2 {
		t.Errorf("%v", hits)
	}
	mu.Unlock()
	if p := get(t, f, "http://example.org/busy"); p.Status != 429 || p.RetryAfter != 40 || p.Outcome() != "" {
		t.Errorf("%+v", p)
	}
}

// No connection counts against the host, and a name that does not exist or a
// connection the command gave up does not.
func TestWhatIsTheSitesFailure(t *testing.T) {
	f, n := fetcher(t, func(http.ResponseWriter, *http.Request) {})
	n.addr = "127.0.0.1:1"
	if p := get(t, f, "http://example.org/"); p.Outcome() != OutcomeDown {
		t.Errorf("nobody there: %+v", p)
	}
	if p := get(t, f, "http://no.example.org/"); p.Outcome() != "" || p.Failed == "" {
		t.Errorf("no such name: %+v", p)
	}
	if p := get(t, f, "http://inside.example.org/"); p.Outcome() != "" || p.Refused == "" {
		t.Errorf("a private address: %+v", p)
	}
	for want, err := range map[bool]error{true: context.DeadlineExceeded, false: context.Canceled} {
		if siteDown(err) != want {
			t.Errorf("%v", err)
		}
	}
	slow, _ := fetcher(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	p, err := slow.Fetch(context.Background(), Request{URL: "http://example.org/", Sites: []string{"example.org"}, Seconds: 1})
	if err != nil || p.Outcome() != OutcomeDown {
		t.Errorf("no answer in time: %+v %v", p, err)
	}
}

// The proxy refuses a closed host and what a task asks past its number, and
// says what each connection showed.
func TestProxyClosedAndSpent(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hi") })
	g := b.grant("S1", "example.org", "other.test")
	g.Closed = map[string]string{"www.example.org": "www.example.org is closed for this session"}
	g.MaxPerSite, g.Asked, g.Connected = 4, map[string]int{"example.org": 1}, map[string]int{"example.org": 1}
	b.allow(g)
	if code, body, _ := b.get(g.Key, "http://www.example.org/"); code != 403 || !strings.Contains(body, "closed for this session") {
		t.Errorf("%d %s", code, body)
	}
	if _, body := b.raw(g.Key, "CONNECT www.example.org:443"); !strings.HasPrefix(body, "403 refused: www.example.org is closed for this session") {
		t.Errorf("%s", body)
	}
	for i, want := range []int{200, 200, 403} { // two of the four were made before
		if code, body, _ := b.get(g.Key, "http://example.org/"); code != want || want == 403 && !strings.Contains(body, "all of its 4 requests to example.org") {
			t.Errorf("%d: %d %s", i, code, body)
		}
	}
	if code, _, _ := b.get(g.Key, "http://other.test/"); code != 200 {
		t.Errorf("another site: %d", code)
	}
	// What the server says later does not give back what it has not heard of.
	b.allow(g)
	if code, _, _ := b.get(g.Key, "http://example.org/"); code != 403 {
		t.Errorf("after a new grant: %d", code)
	}
	g.TaskID, g.Asked, g.Connected = "T2", nil, nil
	b.allow(g)
	if code, _, _ := b.get(g.Key, "http://example.org/"); code != 200 {
		t.Errorf("another task: %d", code)
	}
	b.net.mu.Lock()
	b.net.addr = "127.0.0.1:1"
	b.net.mu.Unlock()
	if code, _, _ := b.get(g.Key, "http://example.org/"); code != 502 {
		t.Errorf("nobody there: %d", code)
	}
	var got []Outcome
	for _, c := range b.records(9) {
		got = append(got, c.Outcome)
	}
	if want := []Outcome{"", "", OutcomeConnected, OutcomeConnected, "", OutcomeConnected, "", OutcomeConnected, OutcomeDown}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
