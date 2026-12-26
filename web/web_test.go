package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSiteNames(t *testing.T) {
	for _, h := range []string{"example.org", "www.example.org", "a-b.co.uk", "xn--bcher-kva.example", "3com.com"} {
		if err := CheckSite(h); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	for h, why := range map[string]string{
		"": "empty", "https://example.org": "scheme", "example.org/docs": "path", "example.org:443": "port", "*.example.org": "wildcards",
		"Example.org": "lower case", "10.0.0.1": "address", "[::1]": "address", "::1": "address", "127.1": "address", "0x7f.1": "address",
		"2130706433": "no dot", "localhost": "no dot", "example.org.": "not a host name", "-a.org": "not a host name", "a..org": "not a host name",
		"b\u00fccher.example": "xn--", "exa mple.org": "letters", "user@example.org": "letters", strings.Repeat("a.", 130) + "org": "too long",
	} {
		if err := CheckSite(h); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: %v, want %q", h, err, why)
		}
	}
	if err := (Settings{Sites: []string{"a.org", "a.org"}}).Check(); err == nil {
		t.Error("a site listed twice")
	}
	if err := (Settings{MaxFetches: MaxFetchesCeiling + 1}).Check(); err == nil {
		t.Error("a limit above the ceiling")
	}
	if (Settings{}).Most() != DefaultMaxFetches || (Settings{MaxFetches: 3}).Most() != 3 {
		t.Error("Most")
	}
}

func TestCovered(t *testing.T) {
	sites := []string{"example.org", "docs.example.com"}
	for h, want := range map[string]bool{
		"example.org": true, "www.example.org": true, "a.b.example.org": true, "EXAMPLE.org": true, "example.org.": true, "docs.example.com": true,
		"notexample.org": false, "example.org.evil.test": false, "example.com": false, "example.orgs": false, "org": false, "": false, "xdocs.example.com": false,
	} {
		if Covered(h, sites) != want {
			t.Errorf("%q: want %v", h, want)
		}
	}
	if Covered("example.org", nil) || Covered("", []string{""}) {
		t.Error("an empty list covers something")
	}
}

func TestCheckURL(t *testing.T) {
	sites := []string{"example.org"}
	for raw, why := range map[string]string{
		"ftp://example.org/": "http://", "file:///etc/passwd": "http://", "example.org": "http://", "javascript:alert(1)": "http://",
		"http://me:pw@example.org/": "password", "http://example.org@evil.test/": "password", "http://example.org:8080/": "port 8080", "http://example.org:22/": "port 22",
		"http://127.0.0.1/": "numeric", "http://[::1]/": "numeric", "http://[::ffff:10.0.0.1]/": "numeric", "http://2130706433/": "not a site",
		"http://0x7f.0.0.1/": "address", "http://127.1/": "address", "http://localhost/": "not a site",
		"http://notexample.org/": "not one of this session's sites", "http://example.org.evil.test/": "not one of this session's sites",
		"http:///x": "no host", "http://example.org/" + strings.Repeat("x", MaxURL): "bytes long",
	} {
		if _, _, err := CheckURL(raw, sites); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", clip(raw, 60), err, why)
		}
	}
	u, _, err := CheckURL(" https://WWW.Example.org:443/a?b=c#frag ", sites)
	if err != nil || u.String() != "https://www.example.org:443/a?b=c" {
		t.Errorf("%v %v", u, err)
	}
	if _, host, _ := CheckURL("http://other.test/", sites); host != "other.test" {
		t.Errorf("host %q", host)
	}
}

func TestPublic(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "169.254.169.254", "100.64.0.1", "100.127.0.1", "0.0.0.0",
		"224.0.0.1", "255.255.255.255", "192.0.2.1", "198.18.0.1", "203.0.113.9", "::", "::1", "fe80::1", "fc00::1", "fd12::1", "ff02::1",
		"::ffff:10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "2002:a00:1::1", "2001:db8::1", "2001::1", "fe80::1%eth0", "::10.0.0.1"} {
		if Public(netip.MustParseAddr(a)) {
			t.Errorf("%s counts as public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "172.32.0.1", "100.128.0.1", "11.0.0.1", "2606:4700::1111", "::ffff:8.8.8.8"} {
		if !Public(netip.MustParseAddr(a)) {
			t.Errorf("%s does not count as public", a)
		}
	}
	if Public(netip.Addr{}) {
		t.Error("no address counts as public")
	}
}

// net_ is a pretend internet: names with addresses, and one local server
// behind all of them.
type fakeNet struct {
	mu     sync.Mutex
	names  map[string][]string
	dialed []string
	looked []string
	addr   string
}

func (n *fakeNet) resolve(_ context.Context, host string) ([]netip.Addr, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.looked = append(n.looked, host)
	as, ok := n.names[strings.TrimSuffix(host, ".")]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var out []netip.Addr
	for _, a := range as {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}

func (n *fakeNet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	n.mu.Lock()
	n.dialed = append(n.dialed, address)
	n.mu.Unlock()
	return (&net.Dialer{}).DialContext(ctx, network, n.addr)
}

// fetcher is a Fetcher on a pretend internet that h serves.
func fetcher(t *testing.T, h http.HandlerFunc) (*Fetcher, *fakeNet) {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	n := &fakeNet{addr: s.Listener.Addr().String(), names: map[string][]string{
		"example.org": {"93.184.216.34"}, "www.example.org": {"93.184.216.34"}, "other.test": {"93.184.216.35"},
		"inside.example.org": {"192.168.1.10"}, "mixed.example.org": {"93.184.216.34", "10.0.0.5"}, "v6.example.org": {"fd00::1"},
	}}
	return &Fetcher{Resolve: n.resolve, Dial: n.dial, Every: time.Nanosecond}, n
}

func get(t *testing.T, f *Fetcher, u string, sites ...string) Page {
	t.Helper()
	if len(sites) == 0 {
		sites = []string{"example.org"}
	}
	p, err := f.Fetch(context.Background(), Request{URL: u, Sites: sites})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFetchIsAPlainGet(t *testing.T) {
	var got *http.Request
	var body []byte
	f, n := fetcher(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		body, _ = io.ReadAll(r.Body)
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "b"})
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "hello\n")
	})
	for range 2 {
		p := get(t, f, "http://example.org/x?q=1")
		if p.Status != 200 || p.Text != "hello" || p.Type != "text/plain" || p.FinalURL != "http://example.org/x?q=1" || p.Bytes != 6 || p.Refused+p.Failed != "" {
			t.Fatalf("%+v", p)
		}
	}
	if got.Method != "GET" || len(body) > 0 || got.Host != "example.org" || got.Header.Get("Cookie")+got.Header.Get("Authorization")+got.Header.Get("Referer") != "" {
		t.Errorf("%s %q %v", got.Method, body, got.Header)
	}
	if got.Header.Get("User-Agent") != userAgent {
		t.Errorf("user agent %q", got.Header.Get("User-Agent"))
	}
	// It connects to the address that was checked: looked up once a request.
	if len(n.looked) != 2 || n.dialed[0] != "93.184.216.34:80" {
		t.Errorf("looked up %v, connected to %v", n.looked, n.dialed)
	}
}

func TestAddressesInsideAreRefused(t *testing.T) {
	f, n := fetcher(t, func(w http.ResponseWriter, r *http.Request) { t.Error("a request was sent") })
	for _, h := range []string{"inside.example.org", "mixed.example.org", "v6.example.org"} {
		if p := get(t, f, "http://"+h+"/"); !strings.Contains(p.Refused, "not on the public internet") || strings.Contains(p.Refused, "192.168") {
			t.Errorf("%s: %+v", h, p)
		}
	}
	if len(n.dialed) > 0 {
		t.Errorf("connected to %v", n.dialed)
	}
	if p := get(t, f, "http://nowhere.example.org/"); p.Failed != "there is no site of that name" {
		t.Errorf("%+v", p)
	}
}

func TestRedirects(t *testing.T) {
	var asked []string
	f, n := fetcher(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host+r.URL.Path)
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		if r.URL.Path == "/loop" {
			http.Redirect(w, r, "/loop", http.StatusMovedPermanently)
			return
		}
		fmt.Fprint(w, "arrived")
	})
	if p := get(t, f, "http://example.org/a?to=http%3A%2F%2Fwww.example.org%2Fb"); p.Text != "arrived" || p.FinalURL != "http://www.example.org/b" || p.Status != 200 {
		t.Errorf("%+v", p)
	}
	n.dialed = nil
	for to, why := range map[string]string{
		"http://other.test/":            "other.test is not one of this session's sites",
		"http://example.org.evil.test/": "not one of this session's sites",
		"http://inside.example.org/":    "not on the public internet",
		"http://127.0.0.1/":             "numeric address",
		"http://169.254.169.254/latest": "numeric address",
		"http://example.org:6379/":      "port 6379",
		"file:///etc/passwd":            "http://",
	} {
		asked = nil
		p := get(t, f, "http://example.org/a?to="+strings.NewReplacer(":", "%3A", "/", "%2F").Replace(to))
		if !strings.Contains(p.Refused, why) || p.Status != 0 || p.Text != "" {
			t.Errorf("%s: %+v", to, p)
		}
		if len(asked) != 1 {
			t.Errorf("%s: asked %v", to, asked)
		}
	}
	asked = nil
	if p := get(t, f, "http://example.org/loop"); !strings.Contains(p.Refused, "more than 5 redirects") || len(asked) != 6 {
		t.Errorf("%+v after %d requests", p, len(asked))
	}
}

func TestLimits(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	f, _ := fetcher(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			w.Header().Set("Content-Type", "text/plain")
			for range 300 {
				if _, err := w.Write([]byte(strings.Repeat("0123456 ", 2000))); err != nil {
					return
				}
			}
		case "/slow":
			w.(http.Flusher).Flush()
			select {
			case <-stop:
			case <-r.Context().Done():
			}
		case "/pic":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "123456")
			w.Write(make([]byte, 100))
		case "/header":
			w.Header().Set("X", strings.Repeat("x", 2*maxHeader))
		}
	})
	if p := get(t, f, "http://example.org/big"); p.Bytes != MaxBody || !p.Cut || len(p.Text) > MaxText || p.Text == "" {
		t.Errorf("%d bytes, cut %v, text %d", p.Bytes, p.Cut, len(p.Text))
	}
	if p := get(t, f, "http://example.org/pic"); !p.Binary || p.Text != "" || p.Size != 123456 || p.Type != "image/png" {
		t.Errorf("%+v", p)
	}
	if p := get(t, f, "http://example.org/header"); p.Failed == "" {
		t.Errorf("%+v", p)
	}
	f.Time = 100 * time.Millisecond
	if p := get(t, f, "http://example.org/slow"); !strings.Contains(p.Failed, "no complete answer within") {
		t.Errorf("%+v", p)
	}
}

// One host is asked at most once in Every, whoever asks; another is not held
// up by it.
func TestOneRequestAtATimeForAHost(t *testing.T) {
	f, _ := fetcher(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	f.Every = 150 * time.Millisecond
	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { get(t, f, "http://example.org/") })
	}
	get(t, f, "http://other.test/", "other.test")
	if d := time.Since(start); d > 140*time.Millisecond {
		t.Errorf("another host waited %s", d)
	}
	wg.Wait()
	if d := time.Since(start); d < 450*time.Millisecond {
		t.Errorf("four requests in %s", d)
	}
	f.Every, f.Turn = time.Hour, time.Millisecond
	get(t, f, "http://example.org/")
	if p := get(t, f, "http://example.org/"); !strings.Contains(p.Failed, "too many requests are waiting") {
		t.Errorf("%+v", p)
	}
}

type readerFunc func(context.Context, Request) (Page, error)

func (f readerFunc) Fetch(ctx context.Context, r Request) (Page, error) { return f(ctx, r) }

func TestRemote(t *testing.T) {
	const token = "0123456789abcdef0123"
	var calls atomic.Int32
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go Serve(l, readerFunc(func(_ context.Context, r Request) (Page, error) {
		calls.Add(1)
		return Page{URL: r.URL, Status: 200, Text: strings.Join(r.Sites, ",")}, nil
	}), nil, token)
	r, err := NewRemote(l.Addr().String(), token)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Fetch(context.Background(), Request{URL: "http://a.org/", Sites: []string{"a.org", "b.org"}})
	if err != nil || p.Text != "a.org,b.org" || p.URL != "http://a.org/" {
		t.Fatalf("%+v %v", p, err)
	}
	wrong, _ := NewRemote(l.Addr().String(), token+"x")
	if _, err := wrong.Fetch(context.Background(), Request{URL: "http://a.org/"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a wrong token: %v", err)
	}
	for _, h := range []string{"", "Bearer ", "Bearer x"} {
		req, _ := http.NewRequest("POST", "http://"+l.Addr().String()+"/fetch", strings.NewReader(`{"url":"http://a.org/"}`))
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 403 {
			t.Errorf("%q: %v %v", h, res, err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d fetches", calls.Load())
	}
	if Serve(l, nil, nil, "short") == nil {
		t.Error("a short token was taken")
	}
	gone, _ := net.Listen("tcp", "127.0.0.1:0")
	gone.Close()
	r, _ = NewRemote(gone.Addr().String(), token)
	if _, err := r.Fetch(context.Background(), Request{}); err == nil {
		t.Error("no error from a fetcher that is gone")
	}
	if _, err := NewRemote("nowhere", token); err == nil {
		t.Error("an address without a port")
	}
}

func TestPlainErrorsNameNoAddress(t *testing.T) {
	op := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 1), Port: 80}, Err: errors.New("refused")}
	if s := plainError(fmt.Errorf("x: %w", op)); strings.Contains(s, "192") {
		t.Error(s)
	}
}
