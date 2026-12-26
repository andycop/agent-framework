package web

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// proxyBench is a proxy on a pretend internet that h serves, over TLS with
// secure.
type proxyBench struct {
	t   *testing.T
	p   *Proxy
	net *fakeNet
	at  string // the proxy's address
	// The records seen so far.
	last uint64
}

func newProxyBench(t *testing.T, secure bool, h http.HandlerFunc) *proxyBench {
	t.Helper()
	f, n := fetcher(t, h)
	if secure {
		s := httptest.NewTLSServer(h)
		t.Cleanup(s.Close)
		n.addr = s.Listener.Addr().String()
	}
	p := &Proxy{F: f}
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return &proxyBench{t: t, p: p, net: n, at: s.Listener.Addr().String()}
}

// grant makes a key for a session, good for the sites.
func (b *proxyBench) grant(session string, sites ...string) Grant {
	b.t.Helper()
	g := Grant{Key: NewKey(), Session: session, Agent: "worker-1", RunID: "run-1", TaskID: "T1", Sites: sites, MaxBytes: 1 << 30, MaxConnections: 100}
	b.allow(g)
	return g
}

func (b *proxyBench) allow(g Grant) {
	b.t.Helper()
	if err := b.p.Allow(context.Background(), g); err != nil {
		b.t.Fatal(err)
	}
}

// client is a program that honours the proxy variables ("": it has no key).
func (b *proxyBench) client(key string) *http.Client {
	u, err := url.Parse(ProxyURL(b.at, key))
	if err != nil {
		b.t.Fatal(err)
	}
	if key == "" {
		u.User = nil
	}
	tr := &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}
	b.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

// get asks for an address and returns the status, the body and the error.
func (b *proxyBench) get(key, address string) (int, string, error) {
	res, err := b.client(key).Get(address)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return res.StatusCode, string(body), err
}

// raw sends one request line as it is and returns the answer.
func (b *proxyBench) raw(key, line string) (int, string) {
	b.t.Helper()
	c, err := net.Dial("tcp", b.at)
	if err != nil {
		b.t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: x\r\nProxy-Authorization: Basic %s\r\nConnection: close\r\n\r\n", line, base64.StdEncoding.EncodeToString([]byte("af:"+key)))
	res, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodGet})
	if err != nil {
		b.t.Fatal(line, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Status + "\n" + string(body)
}

// records returns the next n records.
func (b *proxyBench) records(n int) []Connection {
	b.t.Helper()
	var out []Connection
	for end := time.Now().Add(10 * time.Second); len(out) < n; time.Sleep(5 * time.Millisecond) {
		cs, err := b.p.Connections(context.Background(), b.last, false)
		if err != nil {
			b.t.Fatal(err)
		}
		for _, c := range cs {
			b.last = c.Seq
			out = append(out, c)
		}
		if time.Now().After(end) {
			b.t.Fatalf("%d records, want %d: %+v", len(out), n, out)
		}
	}
	if len(out) != n {
		b.t.Fatalf("%d records, want %d: %+v", len(out), n, out)
	}
	return out
}

func (b *proxyBench) dialed() int {
	b.net.mu.Lock()
	defer b.net.mu.Unlock()
	return len(b.net.dialed)
}

// Plain http and CONNECT reach a listed site and its subdomains, at the
// address that was checked, and are recorded with who made them.
func TestProxyReachesAListedSite(t *testing.T) {
	for _, secure := range []bool{false, true} {
		scheme, port := "http", "80"
		if secure {
			scheme, port = "https", "443"
		}
		t.Run(scheme, func(t *testing.T) {
			var saw atomic.Value
			b := newProxyBench(t, secure, func(w http.ResponseWriter, r *http.Request) {
				saw.Store(r.Host + " " + r.Method + " " + r.URL.String() + " " + fmt.Sprint(r.Header))
				body, _ := io.ReadAll(r.Body)
				fmt.Fprintf(w, "hello, %d bytes", len(body))
			})
			g := b.grant("S1", "example.org")
			code, body, err := b.get(g.Key, scheme+"://www.example.org/a?b=c")
			if err != nil || code != 200 || body != "hello, 0 bytes" {
				t.Fatal(code, body, err)
			}
			if s := saw.Load().(string); !strings.HasPrefix(s, "www.example.org GET /a?b=c ") || strings.Contains(s, "Proxy") || strings.Contains(s, g.Key) {
				t.Errorf("the site saw %s", s)
			}
			res, err := b.client(g.Key).Post(scheme+"://example.org/up", "text/plain", strings.NewReader(strings.Repeat("x", 5000)))
			if err != nil {
				t.Fatal(err)
			}
			body2, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if string(body2) != "hello, 5000 bytes" {
				t.Errorf("%s", body2)
			}
			cs := b.records(2)
			for i, host := range []string{"www.example.org", "example.org"} {
				if c := cs[i]; c.Host != host || c.Port != port || c.Session != "S1" || c.Agent != "worker-1" || c.RunID != "run-1" || c.TaskID != "T1" || c.Refused+c.Failed != "" || !c.Sent || c.Down < 10 || c.At.IsZero() {
					t.Errorf("%+v", c)
				}
			}
			// What a plain request was answered is seen, and nothing of https.
			if want := map[bool]int{false: 200}[secure]; cs[0].Status != want || cs[1].Status != want {
				t.Errorf("statuses %d and %d, want %d", cs[0].Status, cs[1].Status, want)
			}
			if cs[1].Up < 5000 || cs[1].Up > 20000 {
				t.Errorf("%d bytes up", cs[1].Up)
			}
			b.net.mu.Lock()
			defer b.net.mu.Unlock()
			if want := "93.184.216.34:" + port; b.net.dialed[0] != want {
				t.Errorf("connected to %s, not to the address that was checked", b.net.dialed[0])
			}
		})
	}
}

// What the rules do not allow is refused with the reason, without a
// connection, and recorded.
func TestProxyRefuses(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) { t.Error("a site was reached: " + r.Host) })
	g := b.grant("S1", "example.org")
	for line, why := range map[string]string{
		"CONNECT other.test:443":                 "other.test is not one of this session's sites; ask the person for it with ask_site",
		"CONNECT notexample.org:443":             "not one of this session's sites",
		"CONNECT example.org.evil.test:443":      "not one of this session's sites",
		"CONNECT example.org:22":                 "port 22; only ports 80 and 443",
		"CONNECT example.org:8443":               "port 8443",
		"CONNECT 127.0.0.1:443":                  "numeric address",
		"CONNECT 93.184.216.34:443":              "numeric address",
		"CONNECT [::1]:443":                      "numeric address",
		"CONNECT 0x7f.0.0.1:443":                 "address",
		"CONNECT localhost:443":                  "not a site",
		"CONNECT inside.example.org:443":         "not on the public internet",
		"CONNECT mixed.example.org:443":          "not on the public internet",
		"CONNECT v6.example.org:443":             "not on the public internet",
		"GET http://other.test/":                 "not one of this session's sites",
		"GET http://inside.example.org/":         "not on the public internet",
		"GET http://example.org:8080/":           "port 8080",
		"GET http://10.0.0.1/":                   "numeric address",
		"GET https://example.org/":               "only http requests and CONNECT",
		"GET ftp://example.org/":                 "only http requests and CONNECT",
		"GET http://example.org@other.test/":     "not one of this session's sites",
		"GET /etc/passwd":                        "only http requests and CONNECT",
		"POST http://169.254.169.254/latest":     "numeric address",
		"GET http://www.example.org.other.test/": "not one of this session's sites",
	} {
		code, out := b.raw(g.Key, line)
		if code != http.StatusForbidden || !strings.Contains(out, why) {
			t.Errorf("%s: %d %s, want %q", line, code, out, why)
		}
		if strings.HasPrefix(line, "CONNECT") && !strings.Contains(strings.SplitN(out, "\n", 2)[0], why) {
			t.Errorf("%s: the reason is not in the status line: %s", line, out)
		}
		c := b.records(1)[0]
		if !strings.Contains(c.Refused, why) || c.Failed != "" || c.Down != 0 || c.Session != "S1" {
			t.Errorf("%s: recorded as %+v", line, c)
		}
	}
	if n := b.dialed(); n != 0 {
		t.Errorf("%d connections were made", n)
	}
}

// Without a key, or with one that is not known, nothing is done or recorded.
func TestProxyNeedsAKey(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) { t.Error("a site was reached") })
	g := b.grant("S1", "example.org")
	for name, key := range map[string]string{"none": "", "unknown": NewKey(), "not one": "x", "half": g.Key[:32]} {
		if code, out := b.raw(key, "CONNECT example.org:443"); code != http.StatusProxyAuthRequired || strings.Contains(out, "example.org") {
			t.Errorf("%s: %d %s", name, code, out)
		}
		if code, _, err := b.get(key, "http://example.org/"); err != nil || code != http.StatusProxyAuthRequired {
			t.Errorf("%s: %d %v", name, code, err)
		}
	}
	// curl and git ask again with the key when they are told how.
	res, err := b.client("").Get("http://example.org/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Proxy-Authenticate"), "Basic ") {
		t.Errorf("%v", res.Header)
	}
	if cs, _ := b.p.Connections(context.Background(), 0, false); len(cs) != 0 || b.dialed() != 0 {
		t.Errorf("%+v", cs)
	}
	for _, bad := range []Grant{{Key: "short", Session: "S1", Sites: []string{"example.org"}}, {Key: NewKey(), Sites: []string{"example.org"}}, {Key: NewKey(), Session: "S1"},
		{Key: NewKey(), Session: "S1", Sites: []string{"10.0.0.1"}}, {Key: g.Key, Session: "S2", Sites: []string{"example.org"}}} {
		if b.p.Allow(context.Background(), bad) == nil {
			t.Errorf("taken: %+v", bad)
		}
	}
}

// A key is good for its own session's sites only, and for one more as soon as
// the server says so.
func TestProxyListsAreTheSessions(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") })
	one, two := b.grant("S1", "example.org"), b.grant("S2", "other.test")
	try := func(g Grant, host string, want int) {
		t.Helper()
		if code, body, err := b.get(g.Key, "http://"+host+"/"); err != nil || code != want {
			t.Errorf("%s to %s: %d %s %v, want %d", g.Session, host, code, body, err, want)
		}
	}
	try(one, "example.org", 200)
	try(two, "other.test", 200)
	try(one, "other.test", 403)
	try(two, "example.org", 403)
	one.Sites = append(one.Sites, "other.test")
	b.allow(one)
	try(one, "other.test", 200)
	try(two, "example.org", 403)
	cs := b.records(6)
	for i, s := range []string{"S1", "S2", "S1", "S2", "S1", "S2"} {
		if cs[i].Session != s {
			t.Errorf("%d: %+v", i, cs[i])
		}
	}
}

// A command that closes its half of a tunnel still gets the rest.
func TestTunnelHalfClose(t *testing.T) {
	b := newProxyBench(t, false, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		got, _ := io.ReadAll(c)
		time.Sleep(100 * time.Millisecond)
		c.Write(append([]byte("got "), got...))
	}()
	b.net.addr = ln.Addr().String()
	g := b.grant("S1", "example.org")
	c, err := net.Dial("tcp", b.at)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	// The first bytes come with the request, before the answer.
	fmt.Fprintf(c, "CONNECT example.org:443 HTTP/1.1\r\nHost: x\r\nProxy-Authorization: Basic %s\r\n\r\nearly ", base64.StdEncoding.EncodeToString([]byte("af:"+g.Key)))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	io.WriteString(c, "late")
	c.(*net.TCPConn).CloseWrite()
	if rest, err := io.ReadAll(r); err != nil || string(rest) != "got early late" {
		t.Errorf("%q %v", rest, err)
	}
	if x := b.records(1)[0]; x.Refused+x.Failed != "" || x.Up != 10 || x.Down != 14 {
		t.Errorf("%+v", x)
	}
}

// Once dropped a key is good for nothing, and a connection made with it is
// closed and recorded before Drop returns.
func TestProxyDrop(t *testing.T) {
	begun := make(chan bool, 1)
	b := newProxyBench(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			begun <- true
			<-r.Context().Done()
		}
	})
	g, other := b.grant("S1", "example.org"), b.grant("S2", "example.org")
	done := make(chan error, 1)
	go func() {
		_, _, err := b.get(g.Key, "https://example.org/slow")
		done <- err
	}()
	<-begun
	if err := b.p.Drop(context.Background(), []string{g.Key, NewKey()}); err != nil {
		t.Fatal(err)
	}
	cs, err := b.p.Connections(context.Background(), 0, false)
	if err != nil || len(cs) != 1 || !strings.Contains(cs[0].Failed, "the command or the session ended") || !cs[0].Sent {
		t.Errorf("%+v %v", cs, err)
	}
	b.last = cs[len(cs)-1].Seq
	select {
	case err := <-done:
		if err == nil {
			t.Error("the answer was complete")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the connection is still open")
	}
	if code, _ := b.raw(g.Key, "CONNECT example.org:443"); code != http.StatusProxyAuthRequired {
		t.Errorf("a dropped key: %d", code)
	}
	if code, _, err := b.get(other.Key, "https://example.org/"); err != nil || code != 200 {
		t.Errorf("another session's: %d %v", code, err)
	}
	b.p.mu.Lock()
	defer b.p.mu.Unlock()
	if len(b.p.accounts) != 1 || len(b.p.grants) != 1 {
		t.Errorf("left behind: %d accounts, %d grants", len(b.p.accounts), len(b.p.grants))
	}
}

// A session's limits are those of all its workers together. Its downloads
// end in the middle of one when they are used up.
func TestProxyLimits(t *testing.T) {
	const part = 300_000
	for _, secure := range []bool{false, true} {
		scheme := map[bool]string{false: "http", true: "https"}[secure]
		t.Run(scheme, func(t *testing.T) {
			b := newProxyBench(t, secure, func(w http.ResponseWriter, r *http.Request) { w.Write(make([]byte, part)) })
			g := b.grant("S1", "example.org")
			g.MaxBytes = 2*part + 50_000
			b.allow(g)
			mate := b.grant("S1", "example.org")
			mate.Agent, mate.MaxBytes = "worker-2", g.MaxBytes
			b.allow(mate)
			for i, key := range []string{g.Key, mate.Key} {
				if _, body, err := b.get(key, scheme+"://example.org/"); err != nil || len(body) != part {
					t.Fatalf("%d: %d bytes, %v", i, len(body), err)
				}
			}
			if _, body, err := b.get(g.Key, scheme+"://example.org/"); err == nil && len(body) == part {
				t.Error("more came than the session may download")
			}
			code, body := b.raw(mate.Key, "CONNECT example.org:443")
			if code != http.StatusForbidden || !strings.Contains(body, "has downloaded all of its 0 MB") {
				t.Errorf("%d %s", code, body)
			}
			cs := b.records(4)
			if cs[2].Refused == "" || !cs[2].Sent || cs[2].Down < 50_000 || cs[3].Sent || cs[0].Refused+cs[1].Refused != "" {
				t.Errorf("%+v", cs)
			}
		})
	}
	t.Run("connections", func(t *testing.T) {
		b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {})
		g := b.grant("S1", "example.org")
		// The record knows of 5 from before.
		g.MaxConnections, g.UsedConnections = 7, 5
		b.allow(g)
		mate := g
		mate.Key = NewKey()
		b.allow(mate)
		for i, want := range []int{200, 200, 403, 403} {
			key := []string{g.Key, mate.Key}[i%2]
			if code, body, err := b.get(key, "http://example.org/"); err != nil || code != want || want == 403 && !strings.Contains(body, "used all of its 7 connections") {
				t.Errorf("%d: %d %s %v", i, code, body, err)
			}
		}
		if cs := b.records(4); !cs[1].Sent || cs[2].Sent {
			t.Errorf("%+v", cs)
		}
		if code, _, err := b.get(b.grant("S2", "example.org").Key, "http://example.org/"); err != nil || code != 200 {
			t.Errorf("another session's: %d %v", code, err)
		}
	})
	t.Run("open at a time", func(t *testing.T) {
		b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {})
		g := b.grant("S1", "example.org")
		b.p.mu.Lock()
		b.p.accounts["S1"].open = maxOpen
		b.p.mu.Unlock()
		if code, body, err := b.get(g.Key, "http://example.org/"); err != nil || code != http.StatusBadGateway || !strings.Contains(body, "open already") {
			t.Errorf("%d %s %v", code, body, err)
		}
	})
}

// A loop over a refused host leaves so many records, and one for the rest.
func TestProxyRefusalsAreBounded(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {})
	g := b.grant("S1", "example.org")
	b.p.mu.Lock()
	b.p.accounts["S1"].refused = MaxRefusedKept - 1
	b.p.mu.Unlock()
	for range 4 {
		b.raw(g.Key, "CONNECT other.test:443")
	}
	if err := b.p.Drop(context.Background(), []string{g.Key}); err != nil {
		t.Fatal(err)
	}
	cs := b.records(2)
	if cs[0].More != 0 || cs[1].More != 3 || !strings.HasPrefix(cs[1].Refused, "3 more") || cs[1].Session != "S1" {
		t.Errorf("%+v", cs)
	}
}

func TestProxyClosesWhatIsIdle(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	b.p.Idle = 100 * time.Millisecond
	g := b.grant("S1", "example.org")
	b.get(g.Key, "http://example.org/")
	if c := b.records(1)[0]; !strings.Contains(c.Failed, "nothing moved") || c.MS > 5000 {
		t.Errorf("%+v", c)
	}
}

// The delay holds for the pages a session fetches and the connections of its
// commands together, for all its workers and a site's subdomains, and for no
// other session.
func TestSiteDelayIsShared(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") })
	g, mate, other := b.grant("S1", "example.org", "other.test"), b.grant("S1", "example.org", "other.test"), b.grant("S2", "example.org")
	delay := Delay{Sites: map[string]float64{"example.org": 0.4}}
	g.Delay, mate.Delay, other.Delay = delay, delay, delay
	b.allow(g)
	b.allow(mate)
	b.allow(other)
	took := func(do func()) time.Duration {
		start := time.Now()
		do()
		return time.Since(start)
	}
	page := func(session string, d Delay) func() {
		return func() {
			if p, err := b.p.F.Fetch(context.Background(), Request{URL: "http://www.example.org/", Sites: g.Sites, Session: session, Delay: d}); err != nil || p.Status != 200 {
				t.Errorf("%+v %v", p, err)
			}
		}
	}
	through := func(key, host string) func() {
		return func() {
			if code, body, err := b.get(key, "http://"+host+"/"); err != nil || code != 200 {
				t.Errorf("%s: %d %s %v", host, code, body, err)
			}
		}
	}
	const short, least = 250 * time.Millisecond, 300 * time.Millisecond
	if d := took(page("S1", delay)); d > short {
		t.Errorf("the first waited %s", d)
	}
	for name, do := range map[string]func(){"a command after a page": through(g.Key, "example.org"), "another worker's": through(mate.Key, "www.example.org"), "a page after them": page("S1", delay)} {
		if d := took(do); d < least {
			t.Errorf("%s waited %s", name, d)
		}
	}
	if d := took(through(g.Key, "other.test")); d > short {
		t.Errorf("another site waited %s", d)
	}
	if d := took(through(other.Key, "example.org")); d > short {
		t.Errorf("another session waited %s", d)
	}
}

// A long wait for a turn ends when the command does, and takes no place that
// others need.
func TestWaitingHoldsNobodyUp(t *testing.T) {
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, 20)
	for range 20 {
		go func() {
			b.p.F.Fetch(ctx, Request{URL: "http://example.org/", Sites: []string{"example.org"}, Session: "S1", Delay: Delay{All: 5}})
			done <- true
		}()
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	if p, err := b.p.F.Fetch(context.Background(), Request{URL: "http://example.org/", Sites: []string{"example.org"}, Session: "S2"}); err != nil || p.Status != 200 || time.Since(start) > 2*time.Second {
		t.Errorf("%+v %v after %s", p, err, time.Since(start))
	}
	cancel()
	for range 20 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting")
		}
	}
}

func TestDelay(t *testing.T) {
	for in, want := range map[string]string{"": "1", "1": "1", "2.5": "2.5", " 5 ": "5", "example.org=5": "example.org=5", "2, go.dev=3\nexample.org=5": "2, example.org=5, go.dev=3", "go.dev=3,*=2": "2, go.dev=3"} {
		d, err := ParseDelay(in)
		if err != nil || d.String() != want {
			t.Errorf("%q: %q %v, want %q", in, d.String(), err, want)
		}
		js, err := json.Marshal(Settings{Delay: d})
		var back Settings
		if err == nil {
			err = json.Unmarshal(js, &back)
		}
		if err != nil || back.Delay.String() != want || d.IsZero() && strings.Contains(string(js), "delay") {
			t.Errorf("%q: %s back as %q %v", in, js, back.Delay.String(), err)
		}
	}
	for _, in := range []string{"0", "0.5", "61", "-1", "x", "a=b", "Example.org=2", "10.0.0.1=2", "1,2", "a.org=2,a.org=3", "NaN", "a.org=NaN", "Inf"} {
		if d, err := ParseDelay(in); err == nil {
			t.Errorf("%q was taken as %q", in, d)
		}
	}
	for in, ok := range map[string]bool{`3`: true, `{"example.org":3,"*":2}`: true, `"3"`: false, `[3]`: false, `{"example.org":"3"}`: false} {
		var s Settings
		if err := json.Unmarshal([]byte(`{"site_delay_seconds":`+in+`}`), &s); (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
	}
	d := Delay{All: 2, Sites: map[string]float64{"example.org": 5, "docs.example.org": 9}}
	sites := []string{"example.org", "go.dev"}
	for host, want := range map[string]string{"example.org": "example.org 5s", "www.example.org": "example.org 5s", "a.docs.example.org": "docs.example.org 9s", "go.dev": "go.dev 2s", "pkg.go.dev": "go.dev 2s"} {
		if site, every := d.For(host, sites); fmt.Sprint(site, " ", every) != want {
			t.Errorf("%s: %s %s, want %s", host, site, every, want)
		}
	}
}

// A session may give a slow site longer than the default, within the ceiling.
func TestPageTimeout(t *testing.T) {
	if (Settings{}).Timeout() != FetchTime || (Settings{TimeoutSeconds: 60}).Timeout() != time.Minute || (Settings{TimeoutSeconds: 9999}).Timeout() != MaxTimeout {
		t.Error("Timeout")
	}
	if (Settings{TimeoutSeconds: 121}).Check() == nil || (Settings{TimeoutSeconds: -1}).Check() == nil || (Settings{TimeoutSeconds: 120}).Check() != nil {
		t.Error("Check")
	}
	if got := (Settings{TimeoutSeconds: 60, Delay: Delay{All: 10}}).Longest(); got != 110*time.Second {
		t.Errorf("Longest %s", got)
	}
	f, _ := fetcher(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
		}
	})
	for seconds, want := range map[int]string{1: "no complete answer within 1s", 5: ""} {
		p, err := f.Fetch(context.Background(), Request{URL: "http://example.org/", Sites: []string{"example.org"}, Seconds: seconds})
		if err != nil || p.Failed != want {
			t.Errorf("%d s: %+v %v", seconds, p, err)
		}
	}
}

// The control of the proxy needs the fetcher's token, and works over the wire
// as it does in the process.
func TestProxyControl(t *testing.T) {
	const token = "0123456789abcdef-test"
	b := newProxyBench(t, false, func(w http.ResponseWriter, r *http.Request) {})
	s := httptest.NewServer(Handler(b.p.F, b.p, token))
	defer s.Close()
	none := httptest.NewServer(Handler(b.p.F, nil, token))
	defer none.Close()
	ctx := context.Background()
	remote := func(s *httptest.Server, token string) *Remote {
		r, err := NewRemote(s.Listener.Addr().String(), token)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	g := Grant{Key: NewKey(), Session: "S1", Agent: "w", Sites: []string{"example.org"}, Delay: Delay{All: 2}, MaxBytes: 1000, MaxConnections: 10}
	for name, r := range map[string]*Remote{"wrong token": remote(s, "0123456789abcdef-wrong"), "no proxy": remote(none, token)} {
		_, err := r.Connections(ctx, 0, false)
		if r.Allow(ctx, g) == nil || r.Drop(ctx, []string{g.Key}) == nil || err == nil {
			t.Errorf("%s: answered", name)
		}
	}
	if code, _ := b.raw(g.Key, "CONNECT example.org:443"); code != http.StatusProxyAuthRequired {
		t.Errorf("the key is good already: %d", code)
	}
	r := remote(s, token)
	if err := r.Allow(ctx, g); err != nil {
		t.Fatal(err)
	}
	// The one waiting is told as soon as there is a record.
	got := make(chan []Connection, 1)
	go func() {
		cs, err := r.Connections(ctx, 0, true)
		if err != nil {
			t.Error(err)
		}
		got <- cs
	}()
	if code, _, err := b.get(g.Key, "http://example.org/"); err != nil || code != 200 {
		t.Fatal(code, err)
	}
	select {
	case cs := <-got:
		if len(cs) != 1 || cs[0].Host != "example.org" {
			t.Errorf("%+v", cs)
		}
		// Asked again before they were acknowledged, they are still there.
		if again, err := r.Connections(ctx, 0, false); err != nil || len(again) != 1 {
			t.Errorf("%+v %v", again, err)
		}
		if after, err := r.Connections(ctx, cs[0].Seq, false); err != nil || len(after) != 0 {
			t.Errorf("%+v %v", after, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing came")
	}
	if err := r.Drop(ctx, []string{g.Key}); err != nil {
		t.Fatal(err)
	}
	if code, _ := b.raw(g.Key, "CONNECT example.org:443"); code != http.StatusProxyAuthRequired {
		t.Errorf("a dropped key: %d", code)
	}
}

func TestHideKey(t *testing.T) {
	k := NewKey()
	text := "HTTP_PROXY=" + ProxyURL("127.0.0.1:1", k) + "\nProxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("af:"+k))
	if out := HideKey(text, k); strings.Contains(out, k) || strings.Count(out, "[proxy key]") != 2 {
		t.Error(out)
	}
	if HideKey("abc", "") != "abc" {
		t.Error("no key")
	}
}
