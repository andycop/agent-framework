package web

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Looking names up. The names are held to the session's sites like the
// addresses of pages, because a query for a name of the asker's choosing
// carries that name to whoever runs the domain. Nothing is connected to but
// the resolver, so a private address in an answer is reported, not refused.

const (
	// MaxNames is how many names one lookup takes.
	MaxNames = 50
	// maxRecords is how many records of a name are kept, maxRecordText how
	// long each may be.
	maxRecords    = 20
	maxRecordText = 300

	namesAtOnce = 10
	queryTime   = 2 * time.Second // one try at one server
	queryTries  = 2               // of every server
	// LookupTime is the longest a lookup takes; names left over by then
	// have failed.
	LookupTime = 60 * time.Second
)

// RecordTypes are the types that can be asked for; the first three are the
// default.
var RecordTypes = []string{"A", "AAAA", "CNAME", "MX", "TXT", "NS"}

var dnsTypes = map[string]dnsmessage.Type{"A": dnsmessage.TypeA, "AAAA": dnsmessage.TypeAAAA, "CNAME": dnsmessage.TypeCNAME,
	"MX": dnsmessage.TypeMX, "TXT": dnsmessage.TypeTXT, "NS": dnsmessage.TypeNS}

// CheckTypes puts asked types in capitals and their usual order, each once;
// none: the default ones.
func CheckTypes(types []string) ([]string, error) {
	want := map[string]bool{}
	for _, t := range types {
		t = strings.ToUpper(strings.TrimSpace(t))
		if _, ok := dnsTypes[t]; !ok {
			return nil, fmt.Errorf("%q is not a record type to ask for; those are %s", clip(t, 20), strings.Join(RecordTypes, ", "))
		}
		want[t] = true
	}
	if len(want) == 0 {
		return RecordTypes[:3], nil
	}
	return slices.DeleteFunc(slices.Clone(RecordTypes), func(t string) bool { return !want[t] }), nil
}

// LookupRequest is what Lookup is asked: names within Sites, and types
// (CheckTypes).
type LookupRequest struct {
	Names []string `json:"names"`
	Types []string `json:"types,omitempty"`
	Sites []string `json:"sites"`
}

// Record is one record of an answer.
type Record struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	// Private: the value is an address that is not on the public internet.
	Private bool `json:"private,omitempty"`
}

// NameAnswer is what came of one name. One of these holds: Refused says which
// rule stopped it, Failed that no answer came (and it is not known whether
// the name exists), Missing that there is no such name, or the name exists
// with Records, which may be none.
type NameAnswer struct {
	Name    string `json:"name"`
	Refused string `json:"refused,omitempty"`
	// Unlisted: refused only for not being within the sites.
	Unlisted bool     `json:"unlisted,omitempty"`
	Failed   string   `json:"failed,omitempty"`
	Missing  bool     `json:"missing,omitempty"`
	Records  []Record `json:"records,omitempty"`
	// NoAnswer are the types that got no answer, when others did.
	NoAnswer []string `json:"no_answer,omitempty"`
	// Dangling: the name is an alias of one that does not exist.
	Dangling bool `json:"dangling,omitempty"`
}

// Text is the answer in one line.
func (a NameAnswer) Text() string { return oneLine(clip(a.Name, 253)+": "+a.what(), maxRow) }

// maxRow is the longest line of an answer or a report: a name with all the
// records that are kept.
const maxRow = 8000

func (a NameAnswer) what() string {
	switch {
	case a.Refused != "":
		return "refused: " + a.Refused
	case a.Failed != "":
		return a.Failed + "; whether it exists is not known"
	case a.Missing:
		return "does not exist"
	}
	var parts []string
	last := ""
	for _, r := range a.Records {
		v := r.Value
		if r.Type == "TXT" {
			v = strconv.Quote(v)
		}
		if r.Private {
			v += " (not a public address)"
		}
		if r.Type != last {
			v = r.Type + " " + v
		}
		last = r.Type
		parts = append(parts, v)
	}
	s := strings.Join(parts, ", ")
	if s == "" {
		s = "no record of the types asked for (it may not exist: some name servers answer this way for any unknown name)"
	}
	if a.Dangling {
		s += "; the name it is an alias of does not exist"
	}
	if len(a.NoAnswer) > 0 {
		s += "; no answer for " + strings.Join(a.NoAnswer, ", ")
	}
	return s
}

// private reports whether any address is not public.
func (a NameAnswer) private() bool {
	return slices.ContainsFunc(a.Records, func(r Record) bool { return r.Private })
}

func (a NameAnswer) addresses() bool {
	return slices.ContainsFunc(a.Records, func(r Record) bool { return r.Type == "A" || r.Type == "AAAA" })
}

// CheckName holds a name to look up to the rules, and returns it as it is
// asked for. Labels may have underscores, as _dmarc.example.org has.
func CheckName(name string, sites []string) (h string, unlisted bool, err error) {
	h = Host(strings.TrimSpace(name))
	if h == "" {
		return "", false, errors.New("the name is empty")
	}
	if isAddress(h) {
		return h, false, fmt.Errorf("%s is a numeric address; only names can be looked up", clip(h, 100))
	}
	if err := CheckSite(strings.ReplaceAll(h, "_", "a")); err != nil {
		return h, false, fmt.Errorf("%q is not a host name", clip(h, 100))
	}
	if !Covered(h, sites) {
		return h, true, fmt.Errorf("%s is not one of this session's sites", h)
	}
	return h, false, nil
}

// Lookup looks names up, each once a type, and returns an answer for every
// name in the order given.
func (f *Fetcher) Lookup(ctx context.Context, r LookupRequest) ([]NameAnswer, error) {
	types, err := CheckTypes(r.Types)
	if err != nil {
		return nil, err
	}
	if len(r.Names) > MaxNames {
		return nil, fmt.Errorf("%d names; at most %d at a time", len(r.Names), MaxNames)
	}
	ctx, cancel := context.WithTimeout(ctx, LookupTime)
	defer cancel()
	out := make([]NameAnswer, len(r.Names))
	eachOf(len(r.Names), namesAtOnce, func(i int) {
		h, unlisted, err := CheckName(r.Names[i], r.Sites)
		if err != nil {
			out[i] = NameAnswer{Name: clip(h, 253), Refused: err.Error(), Unlisted: unlisted}
			return
		}
		out[i] = f.name(ctx, h, types)
	})
	return out, nil
}

// eachOf does n things, so many at a time.
func eachOf(n, atOnce int, do func(int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(n, atOnce) {
		wg.Go(func() {
			for i := range next {
				do(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// name looks one name up.
func (f *Fetcher) name(ctx context.Context, h string, types []string) NameAnswer {
	a := NameAnswer{Name: h}
	answered := false
	for _, t := range types {
		if t == "CNAME" && slices.Contains(types, "A") && answered {
			continue // the answer for an address names the aliases
		}
		got, err := f.query(ctx, h, dnsTypes[t])
		if err != nil {
			if !answered { // the other types would fare no better
				return NameAnswer{Name: h, Failed: err.Error()}
			}
			a.NoAnswer = append(a.NoAnswer, t)
			continue
		}
		answered = true
		if got.missing && len(got.records) == 0 {
			if len(a.Records) == 0 { // there is nothing of any type
				return NameAnswer{Name: h, Missing: true}
			}
			continue
		}
		a.Dangling = a.Dangling || got.missing
		for _, r := range got.records {
			if (r.Type == t || r.Type == "CNAME" && slices.Contains(types, "CNAME")) && !slices.Contains(a.Records, r) && len(a.Records) < maxRecords {
				a.Records = append(a.Records, r)
			}
		}
	}
	order := func(r Record) int { // the aliases first: they are what the rest is of
		if r.Type == "CNAME" {
			return -1
		}
		return slices.Index(RecordTypes, r.Type)
	}
	slices.SortStableFunc(a.Records, func(x, y Record) int { return order(x) - order(y) })
	return a
}

type dnsAnswer struct {
	missing bool // NXDOMAIN
	records []Record
}

var errNoAnswer = errors.New("no answer (timed out)")

// query asks the resolvers in turn until one answers.
func (f *Fetcher) query(ctx context.Context, name string, t dnsmessage.Type) (dnsAnswer, error) {
	servers := f.Servers
	if servers == nil {
		servers = systemServers()
	}
	if len(servers) == 0 {
		return dnsAnswer{}, errors.New("there is no name server to ask")
	}
	var last error
	for range queryTries {
		for _, s := range servers {
			a, err := f.ask(ctx, s, name, t)
			if err == nil {
				return a, nil
			}
			if last = err; ctx.Err() != nil {
				return dnsAnswer{}, errNoAnswer
			}
		}
	}
	return dnsAnswer{}, last
}

// EnvDNS names the name servers to use, in order, in place of the system's:
// addresses, with a port or without, separated by spaces.
//
// ./run sets it for the fetcher. That container is on two networks, and the
// engine lists the internal one's own server in resolv.conf too, first or last
// as it happens. That server says of every outside name that it does not
// exist, and a resolver believes the first answer it gets.
const EnvDNS = "AF_FETCH_DNS"

func givenServers() (out []string) {
	for _, s := range strings.Fields(os.Getenv(EnvDNS)) {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, netip.AddrPortFrom(a, 53).String())
		} else if _, err := netip.ParseAddrPort(s); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// Addresses looks up where to connect to for a host, for pages and for the
// connections of commands. Unlike Lookup it knows the names in /etc/hosts.
func (f *Fetcher) Addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if f.Resolve != nil {
		return f.Resolve(ctx, host)
	}
	given := givenServers()
	if len(given) == 0 {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	r := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		// It goes through the servers of resolv.conf, with its own
		// timeouts. One that was not given is never asked.
		if !slices.Contains(given, address) {
			address = given[0]
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	return r.LookupNetIP(ctx, "ip", host)
}

// systemServers are the resolvers given, or else those of this machine or
// container.
func systemServers() (out []string) {
	if out = givenServers(); len(out) > 0 {
		return out
	}
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	for l := range strings.Lines(string(b)) {
		if w := strings.Fields(l); len(w) > 1 && w[0] == "nameserver" {
			if a, err := netip.ParseAddr(w[1]); err == nil {
				out = append(out, netip.AddrPortFrom(a, 53).String())
			}
		}
	}
	return out
}

// ask sends one question to one server: over UDP, and again over TCP when
// the answer did not fit.
func (f *Fetcher) ask(ctx context.Context, server, name string, t dnsmessage.Type) (dnsAnswer, error) {
	n, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return dnsAnswer{}, errors.New("the name is too long to look up")
	}
	q := dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET}
	msg := dnsmessage.Message{Header: dnsmessage.Header{ID: uint16(rand.Uint32()), RecursionDesired: true}, Questions: []dnsmessage.Question{q}}
	pack, err := msg.Pack()
	if err != nil {
		return dnsAnswer{}, errors.New("the name cannot be looked up")
	}
	for _, network := range []string{"udp", "tcp"} {
		b, err := exchange(ctx, network, server, pack, func(b []byte) bool { return answers(b, msg.ID, q) })
		if err != nil {
			return dnsAnswer{}, errNoAnswer
		}
		a, cut, err := readAnswer(b, q, orPublic(f.Public))
		if err != nil || !cut {
			return a, err
		}
	}
	return dnsAnswer{}, errors.New("the answer was too long")
}

func orPublic(public func(netip.Addr) bool) func(netip.Addr) bool {
	if public == nil {
		return Public
	}
	return public
}

// exchange sends a question and reads until ok takes an answer.
func exchange(ctx context.Context, network, server string, q []byte, ok func([]byte) bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTime)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	if network == "tcp" {
		q = append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...)
	}
	if _, err := c.Write(q); err != nil {
		return nil, err
	}
	for {
		var b []byte
		if network == "tcp" {
			var n [2]byte
			if _, err := io.ReadFull(c, n[:]); err != nil {
				return nil, err
			}
			b = make([]byte, binary.BigEndian.Uint16(n[:]))
			if _, err := io.ReadFull(c, b); err != nil {
				return nil, err
			}
		} else {
			b = make([]byte, 4096)
			n, err := c.Read(b)
			if err != nil {
				return nil, err
			}
			b = b[:n]
		}
		if ok(b) {
			return b, nil
		}
	}
}

// answers reports whether b answers this question, and not another.
func answers(b []byte, id uint16, q dnsmessage.Question) bool {
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil || h.ID != id || !h.Response {
		return false
	}
	got, err := p.Question()
	return err == nil && got.Type == q.Type && got.Class == q.Class && strings.EqualFold(got.Name.String(), q.Name.String())
}

// readAnswer reads the records of the answer: those of the type asked for,
// and the aliases that led to them.
func readAnswer(b []byte, q dnsmessage.Question, public func(netip.Addr) bool) (a dnsAnswer, cut bool, err error) {
	unread := errors.New("the answer could not be read")
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil {
		return a, false, unread
	}
	switch h.RCode {
	case dnsmessage.RCodeSuccess:
	case dnsmessage.RCodeNameError:
		a.missing = true
	default:
		return a, false, fmt.Errorf("no answer: the name server said %s", strings.TrimPrefix(h.RCode.String(), "RCode"))
	}
	if h.Truncated {
		return a, true, nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return a, false, unread
	}
	for {
		r, err := p.Answer()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return a, false, nil
		}
		if err != nil {
			return a, false, unread
		}
		rec := Record{}
		plain := func(n dnsmessage.Name) string { return Host(printable(n.String())) }
		address := func(x netip.Addr) { rec.Value, rec.Private = x.String(), !public(x) }
		switch v := r.Body.(type) {
		case *dnsmessage.AResource:
			rec.Type = "A"
			address(netip.AddrFrom4(v.A))
		case *dnsmessage.AAAAResource:
			rec.Type = "AAAA"
			address(netip.AddrFrom16(v.AAAA))
		case *dnsmessage.CNAMEResource:
			rec.Type, rec.Value = "CNAME", plain(v.CNAME)
		case *dnsmessage.MXResource:
			rec.Type, rec.Value = "MX", fmt.Sprintf("%d %s", v.Pref, plain(v.MX))
		case *dnsmessage.NSResource:
			rec.Type, rec.Value = "NS", plain(v.NS)
		case *dnsmessage.TXTResource:
			rec.Type, rec.Value = "TXT", strings.ToValidUTF8(strings.Join(v.TXT, ""), "?")
		default:
			continue
		}
		if rec.Type == "CNAME" || dnsTypes[rec.Type] == q.Type {
			rec.Value = oneLine(rec.Value, maxRecordText)
			a.records = append(a.records, rec)
		}
	}
}
