package web

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/html"
)

// A first look at hosts: does the name exist, does it answer, where does it
// send its visitors, what is it. Every request is held to the rules of a
// fetch, and made the same way.

const (
	// MaxHosts is how many hosts one check takes.
	MaxHosts = 20
	// HostFetches is what a host counts against the session's page fetches,
	// whatever comes of it: one for http, and one for https with the
	// redirects followed from it.
	HostFetches = 2
	// MaxCheckTime is the longest a check takes, all hosts and their turns
	// together; hosts left over by then have failed.
	MaxCheckTime = 5 * time.Minute

	hostsAtOnce = 5
	lookBody    = 512 << 10 // of a page, for its title and a password field
	maxCertName = 30
	maxCookies  = 10
)

// CheckRequest is what Check is asked: hosts within Sites, with the session's
// pace and timeout as for a Request.
type CheckRequest struct {
	Hosts   []string `json:"hosts"`
	Sites   []string `json:"sites"`
	Session string   `json:"session,omitempty"`
	Delay   Delay    `json:"delay,omitzero"`
	Seconds int      `json:"seconds,omitempty"`
	// Closed is as for a Request.
	Closed map[string]string `json:"closed,omitempty"`
}

// CheckTime is the longest a check of n hosts takes with these settings.
func (s Settings) CheckTime(n int) time.Duration {
	rounds := time.Duration((max(n, 1) + hostsAtOnce - 1) / hostsAtOnce)
	turns := 2 * time.Duration(HostFetches*n) * max(s.Delay.longest(), HostEvery) // twice, for the redirects
	return min(rounds*s.Timeout()+max(turns, TurnTime), MaxCheckTime)
}

// Answer is what came of one request: Status, or what went wrong.
type Answer struct {
	Status   int    `json:"status,omitempty"`
	Location string `json:"location,omitempty"` // of a redirect
	Failed   string `json:"failed,omitempty"`
	Down     bool   `json:"down,omitempty"` // as in Page
}

// Header is a response header worth knowing.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Cert is the certificate a host showed.
type Cert struct {
	Subject  string    `json:"subject"`
	Issuer   string    `json:"issuer"`
	NotAfter time.Time `json:"not_after"`
	// Names are the first maxCertName names it covers, of NameCount.
	Names     []string `json:"names,omitempty"`
	NameCount int      `json:"name_count"`
	// Bad is why it is not trusted for this host ("": it is). Nothing is
	// then asked over it.
	Bad string `json:"bad,omitempty"`
}

// HostReport is what a check found of one host. With Refused nothing was
// done; Failed is for one that was not asked anything, for the reason given.
type HostReport struct {
	Host     string     `json:"host"`
	Refused  string     `json:"refused,omitempty"`
	Unlisted bool       `json:"unlisted,omitempty"` // refused only for not being within the sites
	Failed   string     `json:"failed,omitempty"`
	DNS      NameAnswer `json:"dns"`

	HTTP  Answer `json:"http,omitzero"`
	HTTPS Answer `json:"https,omitzero"`
	// ToHTTPS: http sends its visitors to https.
	ToHTTPS bool `json:"to_https,omitempty"`
	// Final is the last address asked and FinalStatus its answer, where
	// redirects were followed from https (or from http, when https does not
	// answer). Stopped says why the next one was not followed.
	Final       string `json:"final,omitempty"`
	FinalStatus int    `json:"final_status,omitempty"`
	Stopped     string `json:"stopped,omitempty"`
	Title       string `json:"title,omitempty"` // of the final page
	// Headers and Cookies, the names of the cookies it sets and never their
	// values, are of the host's own first answer over https (or http).
	Headers []Header `json:"headers,omitempty"`
	Cookies []string `json:"cookies,omitempty"`
	// SignIn is why it looks like something to sign in to.
	SignIn string `json:"sign_in,omitempty"`
	Cert   *Cert  `json:"cert,omitempty"`
}

// Text is the report in one line, with what matters least last, since a
// long one is cut.
func (r HostReport) Text() string {
	parts := []string{r.what()}
	add := func(format string, args ...any) { parts = append(parts, fmt.Sprintf(format, args...)) }
	if r.DNS.Name != "" && r.DNS.Failed == "" && !r.DNS.Missing {
		add("dns: %s", r.DNS.what())
	}
	for _, h := range r.Headers {
		add("%s: %s", h.Name, h.Value)
	}
	if len(r.Cookies) > 0 {
		add("sets cookies: %s", strings.Join(r.Cookies, " "))
	}
	if c := r.Cert; c != nil {
		names := strings.Join(c.Names, " ")
		if n := c.NameCount - len(c.Names); n > 0 {
			names += fmt.Sprintf(" and %d more", n)
		}
		add("certificate: %s, issued by %s, until %s, for %s", cmpOr(c.Subject, "no subject"), cmpOr(c.Issuer, "nobody named"), c.NotAfter.Format(time.DateOnly), cmpOr(names, "no names"))
	}
	return oneLine(clip(r.Host, 253)+": "+strings.Join(parts, "; "), maxRow)
}

func (r HostReport) what() string {
	switch {
	case r.Refused != "":
		return "refused: " + r.Refused
	case r.DNS.Failed != "", r.DNS.Missing:
		return r.DNS.what()
	case r.Failed != "":
		return r.Failed
	}
	answer := func(a Answer) string {
		switch {
		case a.Failed != "":
			return "failed: " + a.Failed
		case a.Location != "":
			return fmt.Sprintf("%d to %s", a.Status, a.Location)
		}
		return fmt.Sprint(a.Status)
	}
	out := []string{"https " + answer(r.HTTPS), "http " + answer(r.HTTP)}
	if r.ToHTTPS && r.HTTP.Location == "https://"+r.Host+"/" {
		out[1] = fmt.Sprintf("http %d, redirects to https", r.HTTP.Status)
	}
	if r.Stopped != "" {
		out = append(out, r.Stopped)
	}
	if r.Final != "" && r.Final != "https://"+r.Host+"/" && r.Final != "http://"+r.Host+"/" {
		out = append(out, fmt.Sprintf("ends at %s with %d", r.Final, r.FinalStatus))
	}
	if r.SignIn != "" {
		out = append(out, "looks like a sign-in ("+r.SignIn+")")
	}
	if r.Title != "" {
		out = append(out, "title: "+strconv.Quote(r.Title))
	}
	return strings.Join(out, "; ")
}

// Prober looks names up and checks hosts: a Fetcher, or a Remote one.
type Prober interface {
	Lookup(ctx context.Context, r LookupRequest) ([]NameAnswer, error)
	Check(ctx context.Context, r CheckRequest) ([]HostReport, error)
}

var _ Prober = (*Fetcher)(nil)

// Check looks at hosts, and returns a report of each in the order given.
func (f *Fetcher) Check(ctx context.Context, r CheckRequest) ([]HostReport, error) {
	if len(r.Hosts) > MaxHosts {
		return nil, fmt.Errorf("%d hosts; at most %d at a time", len(r.Hosts), MaxHosts)
	}
	set := Settings{TimeoutSeconds: r.Seconds, Delay: r.Delay}
	end := time.Now().Add(set.CheckTime(len(r.Hosts)))
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	out := make([]HostReport, len(r.Hosts))
	eachOf(len(r.Hosts), hostsAtOnce, func(i int) {
		c := checking{f: f, r: r, left: orElse(f.Time, set.Timeout()), end: end}
		c.host(ctx, r.Hosts[i])
		out[i] = c.HostReport
	})
	return out, nil
}

// checking is the check of one host.
type checking struct {
	HostReport
	f    *Fetcher
	r    CheckRequest
	left time.Duration // for its requests, without the waiting for turns
	end  time.Time
}

func (c *checking) host(ctx context.Context, name string) {
	h, unlisted, err := CheckHost(strings.TrimSpace(name), "", c.r.Sites)
	if err != nil {
		c.Host, c.Refused, c.Unlisted = clip(cmpOr(unlisted, Host(name)), 253), err.Error(), unlisted != ""
		return
	}
	c.Host = h
	c.DNS = c.f.name(ctx, h, RecordTypes[:3])
	switch {
	case c.DNS.Failed != "":
		c.Failed = "not asked: its name could not be looked up"
		return
	case c.DNS.Missing, c.DNS.Dangling, !c.DNS.addresses():
		c.Failed = "not asked: it has no address"
		return
	case c.DNS.private():
		c.Failed = "not asked: it has an address that is not on the public internet"
		return
	}
	plain := &url.URL{Scheme: "http", Host: h, Path: "/"}
	secure := &url.URL{Scheme: "https", Host: h, Path: "/"}
	first := c.ask(ctx, plain, c.left/2) // a silent port 80 leaves time for https
	c.HTTP = first.Answer
	if to := first.to; to != nil {
		c.ToHTTPS = to.Scheme == "https"
	}
	own := c.ask(ctx, secure, c.left)
	c.HTTPS, c.Cert = own.Answer, own.cert
	from := plain
	if own.Status != 0 {
		first, from = own, secure
	}
	if first.Status == 0 {
		return
	}
	c.Headers, c.Cookies = headers(first.header), cookies(first.header)
	c.follow(ctx, from, first)
}

// follow goes where the redirects lead, within the sites.
func (c *checking) follow(ctx context.Context, at *url.URL, a asked) {
	signIn := ""
	for hop := 0; a.to != nil; hop++ {
		if why := gateway(a.to.Hostname()); why != "" {
			signIn = why
		}
		u, unlisted, err := CheckURL(a.to.String(), c.r.Sites)
		switch {
		case unlisted != "":
			c.Stopped = "redirects to " + unlisted + ", not followed"
		case err != nil:
			c.Stopped = "redirects to " + clip(Host(a.to.Hostname()), 100) + ", not followed: " + err.Error()
		case hop == MaxRedirects:
			c.Stopped = fmt.Sprintf("more than %d redirects", MaxRedirects)
		case c.r.Closed[u.Hostname()] != "":
			c.Stopped = "redirects to " + u.Hostname() + ", not followed: " + c.r.Closed[u.Hostname()]
		}
		if c.Stopped != "" {
			break
		}
		next := c.ask(ctx, u, c.left)
		if next.Failed != "" {
			c.Stopped = "redirects to " + clip(u.String(), 200) + ", which failed: " + next.Failed
			break
		}
		at, a = u, next
	}
	c.Final, c.FinalStatus, c.Title = clip(at.String(), 300), a.Status, a.title
	switch {
	case signIn != "":
	case a.Status == http.StatusUnauthorized || a.Status == http.StatusForbidden:
		signIn = fmt.Sprintf("status %d", a.Status)
	case a.password:
		signIn = "a password field"
	}
	c.SignIn = signIn
}

// gateways are services whose redirect means: sign in first.
var gateways = []string{"cloudflareaccess.com", "login.microsoftonline.com", "login.live.com", "login.windows.net", "b2clogin.com", "ciamlogin.com",
	"accounts.google.com", "okta.com", "oktapreview.com", "auth0.com", "onelogin.com", "duosecurity.com", "pingidentity.com", "pingone.com", "pingone.eu",
	"amazoncognito.com", "awsapps.com", "jumpcloud.com"}

func gateway(host string) string {
	for _, g := range gateways {
		if Covered(host, []string{g}) {
			return "redirects to " + g
		}
	}
	return ""
}

// asked is what one request brought.
type asked struct {
	Answer
	to       *url.URL // a redirect's target
	header   http.Header
	cert     *Cert
	title    string
	password bool
}

// ask makes one request, in its turn and in at most the time given, and reads
// the start of a page.
func (c *checking) ask(ctx context.Context, u *url.URL, most time.Duration) (a asked) {
	if err := c.f.turn(ctx, u.Hostname(), c.r.Session, c.r.Sites, c.r.Delay, c.end); err != nil {
		a.Failed = err.Error()
		return a
	}
	leave, err := c.f.place(ctx)
	if err != nil {
		a.Failed = err.Error()
		return a
	}
	defer leave()
	start := time.Now()
	whole := ctx
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	defer func() { c.left -= time.Since(start) }()
	if err := c.request(ctx, u, &a); err != nil {
		var no *refusal
		a.Status = 0
		switch {
		case a.cert != nil && a.cert.Bad != "":
			a.Failed = "the certificate is not trusted: " + a.cert.Bad
		case errors.As(err, &no):
			a.Failed = "not asked: " + no.why
		case ctx.Err() != nil:
			// Out of time for this request, or for the whole check.
			a.Failed, a.Down = "no complete answer in time", whole.Err() == nil
		default:
			a.Failed, a.Down = plainError(err), siteDown(err)
		}
	}
	return a
}

func (c *checking) request(ctx context.Context, u *url.URL, a *asked) error {
	req, err := newGet(ctx, u)
	if err != nil {
		return err
	}
	tr := c.f.transport()
	// The usual check of a certificate, made here so that one that fails it
	// can still be told of.
	var shown atomic.Pointer[Cert] // a handshake may outlive its request
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		cert, err := certOf(cs, c.f.Roots)
		shown.Store(cert)
		return err
	}}
	defer tr.CloseIdleConnections()
	res, err := tr.RoundTrip(req)
	a.cert = shown.Load()
	if err != nil {
		return err
	}
	defer res.Body.Close()
	a.Status, a.header = res.StatusCode, res.Header
	if loc := res.Header.Get("Location"); loc != "" && isRedirect(res.StatusCode) {
		to, err := u.Parse(loc)
		if err != nil {
			return errors.New("the site redirected to something that is not a web address")
		}
		a.to, a.Location = to, clip(oneLine(to.String(), 300), 300)
		return nil
	}
	media, params, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if media != "" && kindOf(media) != kindHTML {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, lookBody)) // what came of it will do
	body := decode(b, params["charset"], true)
	a.title, _, _, _ = readHTML(body, u)
	a.title = oneLine(a.title, 150)
	a.password = hasPassword(body)
	return nil
}

func certOf(cs tls.ConnectionState, roots *x509.CertPool) (*Cert, error) {
	if len(cs.PeerCertificates) == 0 {
		return nil, errors.New("the site showed no certificate")
	}
	x := cs.PeerCertificates[0]
	name := func(n pkix.Name) string {
		org := ""
		if len(n.Organization) > 0 {
			org = n.Organization[0]
		}
		if n.CommonName != "" && org != "" && org != n.CommonName {
			return oneLine(n.CommonName+" ("+org+")", 120)
		}
		return oneLine(cmpOr(n.CommonName, org), 120)
	}
	names := slices.Clone(x.DNSNames)
	for _, ip := range x.IPAddresses {
		names = append(names, ip.String())
	}
	c := &Cert{Subject: name(x.Subject), Issuer: name(x.Issuer), NotAfter: x.NotAfter.UTC(), NameCount: len(names)}
	for _, n := range names[:min(len(names), maxCertName)] {
		c.Names = append(c.Names, oneLine(n, 253))
	}
	o := x509.VerifyOptions{DNSName: cs.ServerName, Roots: roots, Intermediates: x509.NewCertPool()}
	for _, m := range cs.PeerCertificates[1:] {
		o.Intermediates.AddCert(m)
	}
	_, err := x.Verify(o)
	var host x509.HostnameError
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	switch {
	case err == nil:
	case errors.As(err, &host):
		c.Bad = "it is not for this host"
	case errors.As(err, &unknown):
		c.Bad = "it is signed by nobody known"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		c.Bad = "it has expired or is not valid yet"
	default:
		c.Bad = "it did not pass the check"
	}
	return c, err
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// headers are those worth knowing, and which networks in front of the site
// left a mark.
func headers(h http.Header) (out []Header) {
	for _, n := range []string{"Server", "X-Powered-By", "Content-Type", "WWW-Authenticate", "Strict-Transport-Security"} {
		if v := oneLine(strings.ToValidUTF8(h.Get(n), "?"), 120); v != "" {
			out = append(out, Header{strings.ToLower(n), v})
		}
	}
	var marks []string
	for _, n := range []string{"CF-Ray", "X-Amz-Cf-Id", "X-Served-By", "X-Azure-Ref", "X-Vercel-Id", "X-Nf-Request-Id", "Fly-Request-Id", "X-GitHub-Request-Id", "X-Akamai-Transformed", "X-Sucuri-Id"} {
		if h.Get(n) != "" {
			marks = append(marks, strings.ToLower(n))
		}
	}
	if len(marks) > 0 {
		out = append(out, Header{"cdn marks", strings.Join(marks, " ")})
	}
	return out
}

// cookies are the names of the cookies an answer sets. A line that is not a
// cookie is left out: what of it is the value cannot be told.
func cookies(h http.Header) (out []string) {
	for _, l := range h.Values("Set-Cookie") {
		k, err := http.ParseSetCookie(l)
		if err != nil || k.Name == "" {
			continue
		}
		if n := oneLine(k.Name, 60); !slices.Contains(out, n) && len(out) < maxCookies {
			out = append(out, n)
		}
	}
	return out
}

func hasPassword(body string) bool {
	z := html.NewTokenizer(strings.NewReader(body))
	z.SetMaxBuf(MaxBody)
	for {
		switch z.Next() {
		case html.ErrorToken:
			return false
		case html.StartTagToken, html.SelfClosingTagToken:
			if t := z.Token(); t.Data == "input" && strings.EqualFold(strings.TrimSpace(attr(t, "type")), "password") {
				return true
			}
		}
	}
}
