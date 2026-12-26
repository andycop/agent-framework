package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// nameServer is a local DNS server. Records are written "A 1.2.3.4"; a name
// it does not have does not exist, and one of "silent" gets no answer.
type nameServer struct {
	mu    sync.Mutex
	names map[string][]string
	asked []string
	addr  string
}

func dnsName(s string) dnsmessage.Name { return dnsmessage.MustNewName(s + ".") }

func (s *nameServer) answer(b []byte, tcp bool) []byte {
	var m dnsmessage.Message
	if m.Unpack(b) != nil || len(m.Questions) != 1 {
		return nil
	}
	q := m.Questions[0]
	name := strings.TrimSuffix(q.Name.String(), ".")
	kind := strings.TrimPrefix(q.Type.String(), "Type")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, name+" "+kind)
	m.Response = true
	for hops := 0; ; hops++ {
		rs, ok := s.names[name]
		if slices.Contains(rs, "silent") || slices.Contains(rs, "silent "+kind) {
			return nil
		}
		if slices.Contains(rs, "servfail") {
			m.RCode = dnsmessage.RCodeServerFailure
			break
		}
		if slices.Contains(rs, "long") && !tcp {
			m.Truncated = true
			break
		}
		if !ok {
			m.RCode = dnsmessage.RCodeNameError
			break
		}
		alias := ""
		for _, r := range rs {
			typ, val, _ := strings.Cut(r, " ")
			h := dnsmessage.ResourceHeader{Name: dnsName(name), Class: dnsmessage.ClassINET, TTL: 60}
			var body dnsmessage.ResourceBody
			switch {
			case typ == "CNAME":
				body, alias = &dnsmessage.CNAMEResource{CNAME: dnsName(val)}, val
			case typ != kind:
				continue
			case typ == "A":
				body = &dnsmessage.AResource{A: netip.MustParseAddr(val).As4()}
			case typ == "AAAA":
				body = &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(val).As16()}
			case typ == "MX":
				body = &dnsmessage.MXResource{Pref: 10, MX: dnsName(val)}
			case typ == "NS":
				body = &dnsmessage.NSResource{NS: dnsName(val)}
			case typ == "TXT":
				body = &dnsmessage.TXTResource{TXT: []string{val}}
			}
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: h, Body: body})
		}
		if alias == "" || kind == "CNAME" || hops > 5 {
			break
		}
		name = alias
	}
	out, err := m.Pack()
	if err != nil {
		panic(err)
	}
	return out
}

func startNames(t *testing.T, names map[string][]string) *nameServer {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &nameServer{names: names, addr: pc.LocalAddr().String()}
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close(); l.Close() })
	go func() {
		b := make([]byte, 2000)
		for {
			n, from, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			if a := s.answer(b[:n], false); a != nil {
				// First what somebody else might send, saying that there is
				// no such name: with another id, and to another question.
				var m dnsmessage.Message
				m.Unpack(b[:n])
				m.Response, m.RCode, m.ID = true, dnsmessage.RCodeNameError, m.ID^0xff
				bad, _ := m.Pack()
				pc.WriteTo(bad, from)
				m.ID, m.Questions[0].Name = m.ID^0xff, dnsName("x.test")
				bad, _ = m.Pack()
				pc.WriteTo(bad, from)
				pc.WriteTo(a, from)
			}
		}
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var n [2]byte
			io.ReadFull(c, n[:])
			b := make([]byte, binary.BigEndian.Uint16(n[:]))
			io.ReadFull(c, b)
			if a := s.answer(b, true); a != nil {
				c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(a))), a...))
			}
			c.Close()
		}
	}()
	return s
}

func lookup(t *testing.T, f *Fetcher, types []string, names ...string) map[string]NameAnswer {
	t.Helper()
	as, err := f.Lookup(context.Background(), LookupRequest{Names: names, Types: types, Sites: []string{"example.org"}})
	if err != nil || len(as) != len(names) {
		t.Fatalf("%+v %v", as, err)
	}
	out := map[string]NameAnswer{}
	for i, a := range as {
		out[names[i]] = a
	}
	return out
}

func TestLookup(t *testing.T) {
	s := startNames(t, map[string][]string{
		"example.org": {"A 93.184.216.34", "AAAA 2606:4700::1111", "MX mail.example.org", "TXT say \"hi\"", "NS ns1.example.net"}, "www.example.org": {"CNAME example.org"},
		"inside.example.org": {"A 192.168.1.10", "A 93.184.216.34"}, "empty.example.org": {"TXT x"}, "_dmarc.example.org": {"TXT v=DMARC1"},
		"slow.example.org": {"silent"}, "broken.example.org": {"servfail"}, "long.example.org": {"long", "A 93.184.216.40"},
		"dangling.example.org": {"CNAME gone.example.net"}, "half.example.org": {"A 93.184.216.41", "silent AAAA"},
		"notexample.org": {"A 93.184.216.50"}, "example.org.evil.test": {"A 93.184.216.51"},
	})
	f := &Fetcher{Servers: []string{s.addr}, Dial: func(context.Context, string, string) (net.Conn, error) {
		t.Error("something was connected to")
		return nil, io.EOF
	}}
	got := lookup(t, f, nil, "example.org", "WWW.example.org.", "inside.example.org", "empty.example.org", "none.example.org", "slow.example.org", "broken.example.org",
		"long.example.org", "dangling.example.org", "half.example.org", "notexample.org", "example.org.evil.test", "secret-data.evil.test", "10.0.0.1", "a b.example.org", "")
	for n, want := range map[string]string{
		"example.org":          "example.org: A 93.184.216.34, AAAA 2606:4700::1111",
		"WWW.example.org.":     "www.example.org: CNAME example.org, A 93.184.216.34, AAAA 2606:4700::1111",
		"inside.example.org":   "inside.example.org: A 192.168.1.10 (not a public address), 93.184.216.34",
		"empty.example.org":    "empty.example.org: no record of the types asked for (it may not exist: some name servers answer this way for any unknown name)",
		"none.example.org":     "none.example.org: does not exist",
		"slow.example.org":     "slow.example.org: no answer (timed out); whether it exists is not known",
		"broken.example.org":   "broken.example.org: no answer: the name server said ServerFailure; whether it exists is not known",
		"long.example.org":     "long.example.org: A 93.184.216.40",
		"dangling.example.org": "dangling.example.org: CNAME gone.example.net; the name it is an alias of does not exist",
		"half.example.org":     "half.example.org: A 93.184.216.41; no answer for AAAA",
	} {
		if g := got[n].Text(); g != want {
			t.Errorf("%s:\n got %s\nwant %s", n, g, want)
		}
	}
	for n, why := range map[string]string{"notexample.org": "is not one of this session's sites", "example.org.evil.test": "is not one of this session's sites",
		"secret-data.evil.test": "is not one of this session's sites", "10.0.0.1": "numeric address", "a b.example.org": "not a host name", "": "empty"} {
		if a := got[n]; !strings.Contains(a.Refused, why) || a.Unlisted != strings.Contains(why, "sites") || len(a.Records) > 0 {
			t.Errorf("%q: %+v", n, a)
		}
	}
	if !got["none.example.org"].Missing || got["slow.example.org"].Missing || got["slow.example.org"].Failed == "" || got["empty.example.org"].Missing {
		t.Error("no such name, no record and no answer are not told apart")
	}
	s.mu.Lock()
	for _, q := range s.asked { // a refused name must not reach any resolver
		if n, _, _ := strings.Cut(q, " "); !Covered(n, []string{"example.org"}) {
			t.Errorf("the name server was asked for %s", q)
		}
	}
	s.mu.Unlock()
	got = lookup(t, f, []string{"txt", "MX", "NS"}, "example.org", "_dmarc.example.org")
	if g := got["example.org"].Text(); g != `example.org: MX 10 mail.example.org, TXT "say \"hi\"", NS ns1.example.net` {
		t.Error(g)
	}
	if g := got["_dmarc.example.org"].Text(); g != `_dmarc.example.org: TXT "v=DMARC1"` {
		t.Error(g)
	}
	if _, err := f.Lookup(context.Background(), LookupRequest{Names: []string{"example.org"}, Types: []string{"ANY"}, Sites: []string{"example.org"}}); err == nil {
		t.Error("the type ANY was taken")
	}
	if _, err := f.Lookup(context.Background(), LookupRequest{Names: make([]string, MaxNames+1)}); err == nil {
		t.Error("too many names were taken")
	}
}

// The servers given are the only ones asked, whatever resolv.conf lists: for
// lookups, and for pages and commands.
func TestGivenNameServers(t *testing.T) {
	up := startNames(t, map[string][]string{"www.site.test": {"A 93.184.216.34"}})
	t.Setenv(EnvDNS, "nonsense "+up.addr)
	f := &Fetcher{}
	as, err := f.Lookup(context.Background(), LookupRequest{Names: []string{"www.site.test", "no.site.test"}, Sites: []string{"site.test"}})
	if err != nil || len(as[0].Records) != 1 || !as[1].Missing {
		t.Errorf("%+v %v", as, err)
	}
	if got, err := f.Addresses(context.Background(), "www.site.test."); err != nil || len(got) != 1 || got[0].String() != "93.184.216.34" {
		t.Errorf("%v %v", got, err)
	}
	if _, err := f.Addresses(context.Background(), "no.site.test."); err == nil || plainError(err) != "there is no site of that name" {
		t.Errorf("%v", err)
	}
	t.Setenv(EnvDNS, "9.9.9.9 2620:fe::fe")
	if got := systemServers(); !slices.Equal(got, []string{"9.9.9.9:53", "[2620:fe::fe]:53"}) {
		t.Errorf("%q", got)
	}
}

// aCert is a certificate for names, and who may sign it.
func aCert(t *testing.T, names []string, until time.Time) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA", Organization: []string{"Testers"}}, NotBefore: time.Now().Add(-48 * time.Hour),
		NotAfter: time.Now().Add(48 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: until,
		DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	cb, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := x509.ParseCertificate(cb)
	lb, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return tls.Certificate{Certificate: [][]byte{lb}, PrivateKey: key}, pool
}

// hostNet is a Fetcher whose internet is one local site, with its own
// name server; http is served by plain and https by secure (nil: nobody).
func hostNet(t *testing.T, names map[string][]string, plain, secure http.HandlerFunc, cert tls.Certificate, roots *x509.CertPool) (*Fetcher, *fakeNet) {
	t.Helper()
	ns := startNames(t, names)
	n := &fakeNet{names: map[string][]string{}}
	for h, rs := range names {
		for _, r := range rs {
			if typ, v, _ := strings.Cut(r, " "); typ == "A" || typ == "AAAA" {
				n.names[h] = append(n.names[h], v)
			}
		}
	}
	ports := map[string]string{}
	if plain != nil {
		s := httptest.NewServer(plain)
		t.Cleanup(s.Close)
		ports["80"] = s.Listener.Addr().String()
	}
	if secure != nil {
		s := httptest.NewUnstartedServer(secure)
		s.Config.ErrorLog = quiet
		s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		s.StartTLS()
		t.Cleanup(s.Close)
		ports["443"] = s.Listener.Addr().String()
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		n.mu.Lock()
		n.dialed = append(n.dialed, address)
		n.mu.Unlock()
		_, port, _ := net.SplitHostPort(address)
		if ports[port] == "" {
			return nil, &net.OpError{Op: "dial", Err: io.EOF}
		}
		return (&net.Dialer{}).DialContext(ctx, network, ports[port])
	}
	return &Fetcher{Resolve: n.resolve, Dial: dial, Servers: []string{ns.addr}, Roots: roots, Every: time.Nanosecond}, n
}

func check(t *testing.T, f *Fetcher, hosts ...string) []HostReport {
	t.Helper()
	rs, err := f.Check(context.Background(), CheckRequest{Hosts: hosts, Sites: []string{"example.org"}})
	if err != nil || len(rs) != len(hosts) {
		t.Fatalf("%+v %v", rs, err)
	}
	return rs
}

func TestCheck(t *testing.T) {
	pub := []string{"A 93.184.216.34"}
	names := map[string][]string{"inside.example.org": {"A 192.168.1.10"}, "mixed.example.org": {"A 93.184.216.34", "A 10.0.0.5"}, "empty.example.org": {"TXT x"},
		"other.test": pub, "login.okta.com": pub}
	var covers []string
	for _, h := range []string{"www", "moved", "away", "login", "form", "denied", "loop", "gate"} {
		names[h+".example.org"] = pub
		covers = append(covers, h+".example.org")
	}
	names["wrong.example.org"] = pub
	for i := range 40 {
		covers = append(covers, fmt.Sprintf("n%d.example.org", i))
	}
	cert, roots := aCert(t, covers, time.Now().Add(24*time.Hour))
	var mu sync.Mutex
	asked := map[string]int{}
	f, n := hostNet(t, names, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+"/", http.StatusMovedPermanently)
	}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.Host]++
		mu.Unlock()
		w.Header().Set("Server", "nginx")
		w.Header().Set("Set-Cookie", "sid=topsecretvalue; Path=/")
		w.Header().Add("Set-Cookie", "novaluesecrettoo")
		w.Header().Set("CF-Ray", "8a1-LHR")
		w.Header().Set("Content-Type", "text/html")
		to := map[string]string{"moved.example.org": "https://www.example.org/start", "away.example.org": "https://other.test/x", "gate.example.org": "https://team.okta.com/login",
			"loop.example.org": "https://loop.example.org/again"}[r.Host]
		switch {
		case to != "":
			http.Redirect(w, r, to, http.StatusFound)
		case r.Host == "denied.example.org":
			w.Header().Set("WWW-Authenticate", `Basic realm="staff"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Host == "form.example.org":
			io.WriteString(w, `<title>Members</title><form><input name=p type="PassWord"></form>`)
		default:
			io.WriteString(w, "<title>Welcome\n here</title><p>hello")
		}
	}, cert, roots)

	rs := check(t, f, "www.example.org", "moved.example.org", "away.example.org", "gate.example.org", "loop.example.org", "denied.example.org", "form.example.org",
		"inside.example.org", "mixed.example.org", "empty.example.org", "none.example.org", "notexample.org", "wrong.example.org")
	by := map[string]HostReport{}
	for _, r := range rs {
		by[r.Host] = r
		if s := fmt.Sprintf("%+v %s", r, r.Text()); strings.Contains(s, "secret") {
			t.Errorf("a cookie's value was told: %s", s)
		}
	}
	www := by["www.example.org"]
	if !www.ToHTTPS || www.HTTP.Status != 301 || www.HTTPS.Status != 200 || www.Title != "Welcome here" || www.SignIn != "" || www.Stopped != "" ||
		!slices.Equal(www.Cookies, []string{"sid"}) || !slices.Contains(www.Headers, Header{"server", "nginx"}) || !slices.Contains(www.Headers, Header{"cdn marks", "cf-ray"}) {
		t.Errorf("%+v", www)
	}
	c := www.Cert
	if c == nil || c.Subject != "www.example.org" || c.Issuer != "Test CA (Testers)" || c.Bad != "" || c.NameCount != 48 || len(c.Names) != maxCertName || c.Names[1] != "moved.example.org" ||
		time.Until(c.NotAfter) > 25*time.Hour || time.Until(c.NotAfter) < 23*time.Hour {
		t.Errorf("certificate %+v", c)
	}
	for _, want := range []string{"www.example.org: https 200; http 301, redirects to https; title: \"Welcome here\"; dns: A 93.184.216.34", "sets cookies: sid", "issued by Test CA (Testers)", "and 18 more"} {
		if !strings.Contains(www.Text(), want) {
			t.Errorf("no %q in %s", want, www.Text())
		}
	}
	if r := by["moved.example.org"]; r.HTTPS.Status != 302 || r.Final != "https://www.example.org/start" || r.FinalStatus != 200 || r.Title != "Welcome here" {
		t.Errorf("%+v", r)
	}
	if r := by["away.example.org"]; r.Stopped != "redirects to other.test, not followed" || r.HTTPS.Status != 302 || r.SignIn != "" || r.HTTPS.Location != "https://other.test/x" {
		t.Errorf("%+v", r)
	}
	if r := by["gate.example.org"]; r.Stopped != "redirects to team.okta.com, not followed" || r.SignIn != "redirects to okta.com" {
		t.Errorf("%+v", r)
	}
	if r := by["loop.example.org"]; r.Stopped != fmt.Sprintf("more than %d redirects", MaxRedirects) {
		t.Errorf("%+v", r)
	}
	if r := by["denied.example.org"]; r.SignIn != "status 401" || !slices.Contains(r.Headers, Header{"www-authenticate", `Basic realm="staff"`}) {
		t.Errorf("%+v", r)
	}
	if r := by["form.example.org"]; r.SignIn != "a password field" || r.Title != "Members" {
		t.Errorf("%+v", r)
	}
	if r := by["inside.example.org"]; !strings.Contains(r.Text(), "not on the public internet") || !strings.Contains(r.Text(), "192.168.1.10 (not a public address)") {
		t.Errorf("%s", r.Text())
	}
	if r := by["mixed.example.org"]; !strings.Contains(r.Failed, "not on the public internet") {
		t.Errorf("%+v", r)
	}
	if r := by["empty.example.org"]; !strings.Contains(r.Failed, "no address") {
		t.Errorf("%+v", r)
	}
	if g := by["none.example.org"].Text(); g != "none.example.org: does not exist" {
		t.Error(g)
	}
	if r := by["notexample.org"]; !r.Unlisted || !strings.Contains(r.Refused, "not one of this session's sites") {
		t.Errorf("%+v", r)
	}
	if r := by["wrong.example.org"]; r.HTTPS.Status != 0 || r.HTTPS.Failed != "the certificate is not trusted: it is not for this host" || r.Cert == nil || r.HTTP.Status != 301 {
		t.Errorf("%+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked["other.test"]+asked["team.okta.com"]+asked["wrong.example.org"] != 0 {
		t.Errorf("hosts that must not be asked were: %v", asked)
	}
	for _, d := range n.dialed {
		if h, _, _ := net.SplitHostPort(d); !Public(netip.MustParseAddr(h)) {
			t.Errorf("connected to %s", d)
		}
	}
	if _, err := f.Check(context.Background(), CheckRequest{Hosts: make([]string, MaxHosts+1)}); err == nil {
		t.Error("too many hosts were taken")
	}
}

// A certificate that nobody known signed, or that has expired, is told of,
// and nothing is asked over it; a host with http only is looked at there.
func TestCheckCertificatesAndHTTPOnly(t *testing.T) {
	names := map[string][]string{"www.example.org": {"A 93.184.216.34"}}
	page := func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<title>plain</title>") }
	secure := func(w http.ResponseWriter, r *http.Request) { t.Error("asked over a bad certificate") }
	good, roots := aCert(t, []string{"www.example.org"}, time.Now().Add(time.Hour))
	old, oldRoots := aCert(t, []string{"www.example.org"}, time.Now().Add(-time.Hour))
	for _, c := range []struct {
		cert  tls.Certificate
		roots *x509.CertPool
		why   string
	}{{good, oldRoots, "signed by nobody known"}, {old, oldRoots, "expired"}} {
		f, _ := hostNet(t, names, page, secure, c.cert, c.roots)
		r := check(t, f, "www.example.org")[0]
		if !strings.Contains(r.HTTPS.Failed, c.why) || r.Cert == nil || r.Cert.Subject != "www.example.org" || r.Title != "plain" || r.ToHTTPS || r.Final != "http://www.example.org/" {
			t.Errorf("%s: %+v", c.why, r)
		}
	}
	f, _ := hostNet(t, names, page, nil, good, roots)
	if r := check(t, f, "www.example.org")[0]; r.HTTPS.Failed != "the connection to the site failed" || r.HTTP.Status != 200 || r.Cert != nil {
		t.Errorf("%+v", r)
	}
}

// The requests of a check wait for the session's delay like any other, and a
// host that does not answer is given up at the session's timeout.
func TestCheckKeepsThePace(t *testing.T) {
	names := map[string][]string{"www.example.org": {"A 93.184.216.34"}, "b.example.org": {"A 93.184.216.34"}}
	cert, roots := aCert(t, []string{"www.example.org", "b.example.org"}, time.Now().Add(time.Hour))
	page := func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }
	f, _ := hostNet(t, names, page, page, cert, roots)
	start := time.Now()
	rs, err := f.Check(context.Background(), CheckRequest{Hosts: []string{"www.example.org", "b.example.org"}, Sites: []string{"example.org"}, Session: "S", Delay: Delay{All: 0.2}})
	if took := time.Since(start); err != nil || rs[0].HTTPS.Status != 200 || rs[1].HTTPS.Status != 200 || took < 550*time.Millisecond {
		t.Errorf("4 requests in %s: %+v %v", took, rs, err)
	}
	hold := make(chan struct{})
	defer close(hold)
	f, _ = hostNet(t, names, func(w http.ResponseWriter, r *http.Request) { <-hold }, page, cert, roots)
	f.Time = 600 * time.Millisecond
	r := check(t, f, "www.example.org")[0]
	if !strings.Contains(r.HTTP.Failed, "in time") || r.HTTPS.Status != 200 {
		t.Errorf("a silent port 80 left no time for https: %+v", r)
	}
}

func TestProbesOverTheRemote(t *testing.T) {
	const token = "0123456789abcdef0123"
	s := startNames(t, map[string][]string{"www.example.org": {"A 10.0.0.9"}})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go Serve(l, &Fetcher{Servers: []string{s.addr}}, nil, token)
	r, err := NewRemote(l.Addr().String(), token)
	if err != nil {
		t.Fatal(err)
	}
	as, err := r.Lookup(context.Background(), LookupRequest{Names: []string{"www.example.org", "evil.test"}, Sites: []string{"example.org"}})
	if err != nil || len(as) != 2 || !as[0].private() || !as[1].Unlisted {
		t.Errorf("%+v %v", as, err)
	}
	hs, err := r.Check(context.Background(), CheckRequest{Hosts: []string{"www.example.org"}, Sites: []string{"example.org"}})
	if err != nil || len(hs) != 1 || !strings.Contains(hs[0].Failed, "not on the public internet") {
		t.Errorf("%+v %v", hs, err)
	}
	bad, _ := NewRemote(l.Addr().String(), token+"x")
	if _, err := bad.Lookup(context.Background(), LookupRequest{}); err == nil {
		t.Error("a wrong token was taken")
	}
}
