package web

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// What one fetch may cost.
const (
	// MaxURL is the longest address, in bytes.
	MaxURL = 2000
	// MaxBody is how much of a page is read; the rest is cut.
	MaxBody = 2 << 20
	// MaxRedirects is how many redirects are followed.
	MaxRedirects = 5
	// FetchTime is how long the requests of one fetch may take together,
	// where the session sets nothing else (Settings.TimeoutSeconds), without the time they wait for their turn (HostEvery).
	FetchTime = 20 * time.Second
	// HostEvery is the least time between two requests to one host, whichever
	// session makes them. A session may ask for more (Settings.Delay).
	HostEvery = time.Second
	// TurnTime is how long one fetch waits for its turns in all, or longer
	// where the session's delay is long (turnTime).
	TurnTime = 30 * time.Second
	// atOnce is how many pages are read at a time.
	atOnce = 8

	maxHeader = 64 << 10
	// userAgent names no person, project or address.
	userAgent = "Mozilla/5.0 (compatible; web-reader/1.0)"
)

// Request is one page to fetch. Sites are the hosts it may touch, which
// every hop of a redirect is held to.
type Request struct {
	URL   string   `json:"url"`
	Sites []string `json:"sites"`
	// Session is whose turns the request waits for with Delay.
	Session string `json:"session,omitempty"`
	Delay   Delay  `json:"delay,omitzero"`
	// Seconds is how long the page may take; 0: FetchTime.
	Seconds int `json:"seconds,omitempty"`
	// Closed are hosts closed to the session, each with the reason, which a
	// redirect is not followed to either.
	Closed map[string]string `json:"closed,omitempty"`
}

// Page is what came of a fetch. Exactly one of these holds: Refused says
// which rule stopped it, Failed says what went wrong on the way, or Status is
// the site's answer.
type Page struct {
	URL      string `json:"url"`
	FinalURL string `json:"final_url,omitempty"` // the last address asked
	Refused  string `json:"refused,omitempty"`
	Failed   string `json:"failed,omitempty"`
	// Down: it failed for want of a connection, or of an answer in time.
	Down bool `json:"down,omitempty"`
	// RetryAfter is how many seconds the site asks to be left alone, with a
	// status 429 or 503.
	RetryAfter int `json:"retry_after,omitempty"`
	// Host is the host a refusal was for not being one of the sites.
	Host   string `json:"host,omitempty"`
	Status int    `json:"status,omitempty"`
	Type   string `json:"type,omitempty"` // the media type, without parameters
	// Bytes is how much was read, and Size the length the site gave (-1:
	// none). Cut: there was more than was read, or than Text holds.
	Bytes int   `json:"bytes"`
	Size  int64 `json:"size,omitempty"`
	Cut   bool  `json:"cut,omitempty"`
	// Binary: the type is not one that is made text of, so there is none.
	Binary      bool   `json:"binary,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Text        string `json:"text,omitempty"`
	Links       []Link `json:"links,omitempty"`
}

// Link is a link on a page.
type Link struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// Reader is what fetches a page: a Fetcher, or a Remote one. The error is
// for a fetcher that cannot be asked; what came of the fetch is in the Page.
type Reader interface {
	Fetch(ctx context.Context, r Request) (Page, error)
}

// Fetcher fetches pages from this process. Its zero value is ready to use,
// and it is safe for concurrent use. The fields are for tests, which have no
// public site to ask.
type Fetcher struct {
	// Resolve looks a name up (the system's resolver).
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Public reports whether an address may be connected to (Public).
	Public func(netip.Addr) bool
	// Dial connects to an address that was checked.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Servers are the name servers Lookup and Check ask, host:port (the
	// system's).
	Servers []string
	// Roots are who may sign the certificates of hosts that Check looks at
	// (the system's).
	Roots *x509.CertPool
	// Every, Time and Turn replace HostEvery, FetchTime and TurnTime.
	Every, Time, Turn time.Duration

	mu     sync.Mutex
	next   map[string]time.Time // when each host may be asked again
	lanes  map[string]*lane     // by session and site
	places chan struct{}        // atOnce
}

// refusal is a rule of the fetcher that stopped a request.
type refusal struct{ why, host string }

func (r *refusal) Error() string { return r.why }

func refuse(host, format string, args ...any) error {
	return &refusal{why: fmt.Sprintf(format, args...), host: host}
}

// CheckURL parses an address and holds it to the rules that need no
// connection: http or https, port 80 or 443, no user name or password, and a
// host that is one of sites or below one. The error is a plain sentence, and
// host is set when only the list stands in the way.
func CheckURL(raw string, sites []string) (u *url.URL, host string, err error) {
	raw = strings.TrimSpace(raw)
	if len(raw) > MaxURL {
		return nil, "", fmt.Errorf("the address is %d bytes long; at most %d", len(raw), MaxURL)
	}
	u, err = url.Parse(raw)
	if err != nil {
		return nil, "", errors.New("that is not a web address")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, "", errors.New("only addresses that start with http:// or https:// can be read")
	}
	if u.User != nil {
		return nil, "", errors.New("the address holds a user name or password; none is ever sent")
	}
	port := u.Port()
	h, unlisted, err := CheckHost(u.Hostname(), port, sites)
	if err != nil {
		return nil, unlisted, err
	}
	if u.Host = h; port != "" {
		u.Host = net.JoinHostPort(h, port)
	}
	u.Fragment, u.RawFragment = "", ""
	return u, "", nil
}

// CheckHost holds a host name and a port ("": the scheme's own) to the rules
// that need no connection, and returns the name as it is compared. unlisted is
// set when only the list stands in the way.
func CheckHost(host, port string, sites []string) (h, unlisted string, err error) {
	h = Host(host)
	switch {
	case h == "":
		return "", "", errors.New("the address names no host")
	case isAddress(h):
		return "", "", fmt.Errorf("%s is a numeric address; only named sites can be read", h)
	}
	if err := CheckSite(h); err != nil {
		return "", "", err
	}
	if port != "" && port != "80" && port != "443" {
		return "", "", fmt.Errorf("port %s; only ports 80 and 443 can be read", port)
	}
	if !Covered(h, sites) {
		return "", h, fmt.Errorf("%s is not one of this session's sites", h)
	}
	return h, "", nil
}

// Fetch gets one page: GET only, with no cookies and no credentials. Every
// address on the way is checked before it is connected to.
func (f *Fetcher) Fetch(ctx context.Context, r Request) (Page, error) {
	p := Page{URL: clip(r.URL, MaxURL)}
	whole := orElse(f.Time, Settings{TimeoutSeconds: r.Seconds}.Timeout())
	left := whole
	turn := time.Now().Add(orElse(f.Turn, turnTime(r.Delay.longest())))
	next := r.URL
	for hop := 0; ; hop++ {
		u, host, err := CheckURL(next, r.Sites)
		if err != nil {
			p.Refused, p.Host = err.Error(), host
			if hop > 0 {
				p.Refused = "the site sent the request on to " + clip(next, 200) + ", which was not followed: " + p.Refused
			}
			return p, nil
		}
		if why := r.Closed[u.Hostname()]; why != "" {
			if p.Refused = why; hop > 0 {
				p.Refused = "the site sent the request on to " + clip(next, 200) + ", which was not followed: " + why
			}
			return p, nil
		}
		p.FinalURL = u.String()
		if err := f.turn(ctx, u.Hostname(), r.Session, r.Sites, r.Delay, turn); err != nil {
			p.Failed = err.Error()
			return p, nil
		}
		leave, err := f.place(ctx)
		if err != nil {
			p.Failed = err.Error()
			return p, nil
		}
		start := time.Now()
		hctx, cancel := context.WithTimeout(ctx, left)
		to, err := f.get(hctx, u, &p)
		late := hctx.Err() != nil
		cancel()
		leave()
		left -= time.Since(start)
		var no *refusal
		switch {
		case errors.As(err, &no):
			p.Refused, p.Host = no.why, no.host
			return p, nil
		case err != nil && ctx.Err() != nil:
			p.Failed = "the fetch was stopped"
			return p, nil
		case err != nil && late, err == nil && to != "" && left <= 0:
			p.Failed, p.Down = fmt.Sprintf("no complete answer within %s", whole), true
			return p, nil
		case err != nil:
			p.Failed, p.Down = plainError(err), siteDown(err)
			return p, nil
		case to == "":
			return p, nil
		case hop == MaxRedirects:
			p.Refused = fmt.Sprintf("more than %d redirects", MaxRedirects)
			return p, nil
		}
		next = to
	}
}

// newGet is a request as every one is made.
func newGet(ctx context.Context, u *url.URL) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,text/plain;q=0.9,*/*;q=0.5")
	req.Header.Set("Accept-Language", "en;q=0.9,*;q=0.5")
	return req, nil
}

// transport makes one request, over dial.
func (f *Fetcher) transport() *http.Transport {
	return &http.Transport{
		Proxy:                  nil, // whatever the environment says
		DialContext:            f.dial,
		DisableKeepAlives:      true, // every request connects to an address just checked
		MaxResponseHeaderBytes: maxHeader,
	}
}

// get does one request and, when the answer is a redirect, returns where to.
func (f *Fetcher) get(ctx context.Context, u *url.URL, p *Page) (to string, err error) {
	req, err := newGet(ctx, u)
	if err != nil {
		return "", err
	}
	tr := f.transport()
	defer tr.CloseIdleConnections()
	res, err := tr.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if loc := res.Header.Get("Location"); loc != "" && isRedirect(res.StatusCode) {
		to, err := u.Parse(loc)
		if err != nil {
			return "", errors.New("the site redirected to something that is not a web address")
		}
		return to.String(), nil
	}
	p.Status, p.Size = res.StatusCode, res.ContentLength
	if p.Status == http.StatusTooManyRequests || p.Status == http.StatusServiceUnavailable {
		p.RetryAfter = retryAfter(res.Header, time.Now())
	}
	given := res.Header.Get("Content-Type")
	media, params, err := mime.ParseMediaType(given)
	if err != nil {
		media = strings.ToLower(strings.TrimSpace(strings.SplitN(given, ";", 2)[0]))
	}
	p.Type = clip(media, 100)
	body := io.LimitReader(res.Body, MaxBody+1)
	if media == "" { // guess from the start, as a browser does
		head := make([]byte, 512)
		n, err := io.ReadFull(body, head)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return "", err
		}
		media, params, _ = mime.ParseMediaType(http.DetectContentType(head[:n]))
		p.Type = media
		body = io.MultiReader(strings.NewReader(string(head[:n])), body)
	}
	kind := kindOf(media)
	if kind == kindBinary {
		p.Binary = true // its body is not read
		return "", nil
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	if len(b) > MaxBody {
		b, p.Cut = b[:MaxBody], true
	}
	p.Bytes = len(b)
	render(p, u, kind, decode(b, params["charset"], kind == kindHTML))
	return "", nil
}

func isRedirect(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

// dial resolves the host, checks every address the name has, and connects to
// one of those: the name is not looked up again.
func (f *Fetcher) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if port != "80" && port != "443" {
		return nil, refuse("", "port %s; only ports 80 and 443 can be read", port)
	}
	public, dial := orPublic(f.Public), f.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	// The final dot keeps the resolver from trying the name inside a local
	// search domain.
	addrs, err := f.Addresses(ctx, host+".")
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%s has no address", host)
	}
	for _, a := range addrs {
		if !public(a) {
			return nil, refuse("", "%s points to an address that is not on the public internet", host)
		}
	}
	var last error
	for _, a := range addrs {
		c, err := dial(ctx, "tcp", net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// lane is the queue of a session's requests to a site that it asked a delay
// for. Only the first in it takes a turn at the host, so that a long queue
// does not hold up the other sessions.
type lane struct {
	first   chan struct{} // held by the first
	waiting int
	next    time.Time
}

// turn waits until host may be asked again, at the latest until end: HostEvery
// after anybody's last request to it, and the session's own delay after the
// session's last to the site it belongs to.
func (f *Fetcher) turn(ctx context.Context, host, session string, sites []string, delay Delay, end time.Time) error {
	site, every := delay.For(host, sites)
	if every <= orElse(f.Every, HostEvery) {
		return f.hostTurn(ctx, host, end)
	}
	tooMany := tooManyWaiting(host, every)
	f.mu.Lock()
	if f.lanes == nil {
		f.lanes = map[string]*lane{}
	}
	now := time.Now()
	if len(f.lanes) > 1000 {
		for k, l := range f.lanes {
			if l.waiting == 0 && l.next.Before(now) {
				delete(f.lanes, k)
			}
		}
	}
	key := session + " " + site // neither has a space
	l := f.lanes[key]
	if l == nil {
		l = &lane{first: make(chan struct{}, 1)}
		f.lanes[key] = l
	}
	at := now
	if l.next.After(at) {
		at = l.next
	}
	if at.Add(time.Duration(l.waiting) * every).After(end) {
		f.mu.Unlock()
		return tooMany
	}
	l.waiting++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		l.waiting--
		f.mu.Unlock()
	}()
	late := time.NewTimer(time.Until(end))
	defer late.Stop()
	select {
	case l.first <- struct{}{}:
		defer func() { <-l.first }()
	case <-late.C:
		return tooMany
	case <-ctx.Done():
		return errStopped
	}
	f.mu.Lock()
	at = l.next
	f.mu.Unlock()
	if at.After(end) {
		return tooMany
	}
	if err := until(ctx, at); err != nil {
		return err
	}
	if err := f.hostTurn(ctx, host, end); err != nil {
		return err
	}
	f.mu.Lock()
	l.next = time.Now().Add(every)
	f.mu.Unlock()
	return nil
}

var errStopped = errors.New("the fetch was stopped")

func tooManyWaiting(host string, every time.Duration) error {
	return fmt.Errorf("too many requests are waiting for %s (one every %s at most); try again later", host, every)
}

// hostTurn waits for the host's next turn, whichever session has the others.
func (f *Fetcher) hostTurn(ctx context.Context, host string, end time.Time) error {
	every := orElse(f.Every, HostEvery)
	f.mu.Lock()
	now := time.Now()
	if f.next == nil {
		f.next = map[string]time.Time{}
	}
	if len(f.next) > 1000 {
		for h, t := range f.next {
			if t.Before(now) {
				delete(f.next, h)
			}
		}
	}
	at := now
	if t := f.next[host]; t.After(at) {
		at = t
	}
	if at.After(end) {
		f.mu.Unlock()
		return tooManyWaiting(host, every)
	}
	f.next[host] = at.Add(every)
	f.mu.Unlock()
	return until(ctx, at)
}

func until(ctx context.Context, at time.Time) error {
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return errStopped
	}
}

// place waits for one of the places for reading a page. Waiting for a turn
// takes none, so a session with a long delay does not hold up the others.
func (f *Fetcher) place(ctx context.Context) (leave func(), err error) {
	f.mu.Lock()
	if f.places == nil {
		f.places = make(chan struct{}, atOnce)
	}
	places := f.places
	f.mu.Unlock()
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-ctx.Done():
		return nil, errStopped
	}
}

// plainError says what went wrong on the network without the addresses Go's
// errors carry: which address a name has is not the agent's business.
func plainError(err error) string {
	var dns *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		return "there is no site of that name"
	case errors.As(err, &dns):
		return "the site's name could not be looked up"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "the site did not answer in time"
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return "the connection to the site failed"
	}
	s := err.Error()
	if strings.Contains(s, "x509") || strings.Contains(s, "tls:") {
		return "the site's certificate or encryption was not accepted: " + clip(s, 200)
	}
	return clip(s, 200)
}

func orElse(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
