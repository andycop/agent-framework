package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"
)

// The proxy is how the commands of a session reach the websites the session
// may read, and nothing else: an HTTP proxy, CONNECT for https and plain
// requests for http, that holds every connection to the Fetcher's rules. It
// sees hosts and volumes; what goes through a CONNECT is encrypted and it
// does not look.
//
// It keeps no list of its own. The server mints a key for each worker whose
// commands may use it and says, with a Grant, whose it is, which sites it is
// good for and how much is left. A connection without a key that is known is
// refused, and one with a key is recorded for the server to collect.

// Limits of a session's use of the proxy (box.Settings).
const (
	DefaultMaxDownloadMB  = 200
	MaxDownloadMBCeiling  = 5000
	DefaultMaxConnections = 2000
	MaxConnectionsCeiling = 10_000
)

const (
	// maxOpen is how many connections a session may have open at a time.
	maxOpen = 64
	// MaxRefusedKept is how many refused connections of a session are
	// recorded one by one; the rest are counted in one more record.
	MaxRefusedKept = 300
	// idleTime ends a connection on which nothing moves.
	idleTime = 10 * time.Minute
	// dialTime is how long connecting to a site may take.
	dialTime = 30 * time.Second
	// dropTime is how long Drop waits for the connections it closed.
	dropTime = 5 * time.Second
	// waitTime is how long a request for new records waits for one.
	waitTime = 20 * time.Second
	// maxTake is how many records are handed over at a time.
	maxTake = 500

	proxyUser = "af"
)

// Grant is what one key is good for. Session names whose limits it shares;
// the rest of who it is goes into the record of each connection.
type Grant struct {
	Key     string `json:"key"`
	Session string `json:"session"`
	Agent   string `json:"agent"`
	RunID   string `json:"run_id,omitempty"`
	TaskID  string `json:"task_id,omitempty"`

	Sites []string `json:"sites"`
	Delay Delay    `json:"delay,omitzero"`
	// What the session may use in all, and what the record says it has used.
	MaxBytes        int64 `json:"max_bytes"`
	UsedBytes       int64 `json:"used_bytes"`
	MaxConnections  int   `json:"max_connections"`
	UsedConnections int   `json:"used_connections"`
	// Closed are the hosts closed to the session, each with the reason.
	Closed map[string]string `json:"closed,omitempty"`
	// MaxPerSite is how many requests the task may make to one site (0: any
	// number), Asked how many pages and hosts it has asked each for, and
	// Connected how many connections the record has of it.
	MaxPerSite int            `json:"max_per_site,omitempty"`
	Asked      map[string]int `json:"asked,omitempty"`
	Connected  map[string]int `json:"connected,omitempty"`
}

// Connection is one connection through the proxy, once it has ended.
type Connection struct {
	Seq     uint64    `json:"seq"`
	At      time.Time `json:"at"`
	Session string    `json:"session"`
	Agent   string    `json:"agent"`
	RunID   string    `json:"run_id,omitempty"`
	TaskID  string    `json:"task_id,omitempty"`

	Host string `json:"host"`
	Port string `json:"port,omitempty"`
	// Up is what went to the site and Down what came from it, in bytes.
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
	MS   int64 `json:"ms"`
	// Refused is the rule that stopped it, before it began or on the way,
	// Failed what went wrong.
	Refused string `json:"refused,omitempty"`
	Failed  string `json:"failed,omitempty"`
	// Outcome is what it showed of the host: Down or Connected.
	Outcome Outcome `json:"outcome,omitempty"`
	// Status is what the site answered a plain http request; 0 for https, which
	// is not looked into, and where there was no answer.
	Status int `json:"status,omitempty"`
	// Sent: it counts against the session's connections.
	Sent bool `json:"sent"`
	// More: this stands for so many refused connections past MaxRefusedKept.
	More int `json:"more,omitempty"`
}

// Gate is a proxy as the server controls it: a Proxy, or a Remote one.
type Gate interface {
	// Allow makes a key good for what the grant says, or changes it.
	Allow(ctx context.Context, g Grant) error
	// Drop makes keys good for nothing and closes their connections.
	Drop(ctx context.Context, keys []string) error
	// Connections returns the connections recorded after one, the oldest
	// first, and forgets those up to it. With wait it waits a while for one.
	Connections(ctx context.Context, after uint64, wait bool) ([]Connection, error)
}

// NewKey makes a key for a grant.
func NewKey() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// CheckKey reports a key that is not one of NewKey's.
func CheckKey(key string) error {
	if b, err := hex.DecodeString(key); err != nil || len(b) != 32 {
		return errors.New("not a key for the proxy")
	}
	return nil
}

// ProxyURL is the proxy at address as the usual variables name it.
func ProxyURL(address, key string) string {
	return "http://" + proxyUser + ":" + key + "@" + address
}

// HideKey takes a key out of a text, also as it is sent to the proxy.
func HideKey(text, key string) string {
	if key == "" {
		return text
	}
	return strings.NewReplacer(key, "[proxy key]", base64.StdEncoding.EncodeToString([]byte(proxyUser+":"+key)), "[proxy key]").Replace(text)
}

// Proxy is the proxy in this process. F has the rules, the resolver and the
// turns, which it shares with the pages F fetches.
type Proxy struct {
	F *Fetcher
	// Idle replaces idleTime.
	Idle time.Duration

	mu       sync.Mutex
	grants   map[[32]byte]*granted
	accounts map[string]*account
	log      []Connection
	seq      uint64
	grown    chan struct{} // closed when the log grows
}

var _ Gate = (*Proxy)(nil)

type granted struct {
	Grant
	ctx  context.Context // ends when it is dropped
	end  context.CancelFunc
	busy sync.WaitGroup // its connections
}

// account is what a session has used, kept while any of its keys is good.
type account struct {
	keys          int
	bytes         int64
	conns, open   int
	refused, over int              // recorded one by one, and past those
	tasks         map[taskSite]int // connections of each task to each site
}

type taskSite struct{ task, site string }

// Allow implements Gate.
func (p *Proxy) Allow(_ context.Context, g Grant) error {
	if err := CheckKey(g.Key); err != nil {
		return err
	}
	if g.Session == "" || len(g.Sites) == 0 {
		return errors.New("a grant needs a session and a site")
	}
	for _, s := range g.Sites {
		if err := CheckSite(s); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.grants == nil {
		p.grants, p.accounts = map[[32]byte]*granted{}, map[string]*account{}
	}
	id := sha256.Sum256([]byte(g.Key))
	x := p.grants[id]
	if x == nil {
		x = &granted{}
		x.ctx, x.end = context.WithCancel(context.Background())
		p.grants[id] = x
		if p.accounts[g.Session] == nil {
			p.accounts[g.Session] = &account{}
		}
		p.accounts[g.Session].keys++
	} else if x.Session != g.Session {
		return errors.New("the key is another session's")
	}
	x.Grant = g
	// What has not been recorded yet is known only here.
	a := p.accounts[g.Session]
	a.bytes, a.conns = max(a.bytes, g.UsedBytes), max(a.conns, g.UsedConnections)
	if a.tasks == nil {
		a.tasks = map[taskSite]int{}
	}
	for s, n := range g.Connected {
		k := taskSite{g.TaskID, s}
		a.tasks[k] = max(a.tasks[k], n)
	}
	return nil
}

// Drop implements Gate.
func (p *Proxy) Drop(ctx context.Context, keys []string) error {
	p.mu.Lock()
	var gone []*granted
	for _, k := range keys {
		id := sha256.Sum256([]byte(k))
		if x := p.grants[id]; x != nil {
			delete(p.grants, id)
			x.end()
			gone = append(gone, x)
		}
	}
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, x := range gone {
			x.busy.Wait()
		}
	}()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(dropTime):
		err = errors.New("some connections are still being closed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range gone {
		a := p.accounts[x.Session]
		if a.keys--; a.keys > 0 {
			continue
		}
		if a.over > 0 {
			p.note(Connection{At: time.Now(), Session: x.Session, Agent: x.Agent, Refused: fmt.Sprintf("%d more connections were refused, not listed one by one", a.over), More: a.over})
		}
		delete(p.accounts, x.Session)
	}
	return err
}

// Connections implements Gate.
func (p *Proxy) Connections(ctx context.Context, after uint64, wait bool) ([]Connection, error) {
	ctx, cancel := context.WithTimeout(ctx, waitTime)
	defer cancel()
	for {
		p.mu.Lock()
		n := 0
		for n < len(p.log) && p.log[n].Seq <= after {
			n++
		}
		p.log = append([]Connection(nil), p.log[n:]...)
		out := append([]Connection{}, p.log[:min(len(p.log), maxTake)]...)
		if p.grown == nil {
			p.grown = make(chan struct{})
		}
		grown := p.grown
		p.mu.Unlock()
		if len(out) > 0 || !wait {
			return out, nil
		}
		select {
		case <-grown:
		case <-ctx.Done():
			return out, nil
		}
	}
}

// note adds to the log. p.mu is held.
func (p *Proxy) note(c Connection) {
	// Later than those of a proxy that was here before this one, whose
	// last the server may still name.
	p.seq = max(p.seq+1, uint64(time.Now().UnixNano()))
	c.Seq = p.seq
	p.log = append(p.log, c)
	if p.grown != nil {
		close(p.grown)
		p.grown = nil
	}
}

// enter finds the grant a request's key is for, and counts the request among
// its connections until leave is called.
func (p *Proxy) enter(r *http.Request) (x *granted, g Grant, leave func()) {
	kind, b64, _ := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	_, key, ok := strings.Cut(string(b), ":")
	if err != nil || !ok || !strings.EqualFold(kind, "Basic") || CheckKey(key) != nil {
		return nil, g, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if x = p.grants[sha256.Sum256([]byte(key))]; x == nil {
		return nil, g, nil
	}
	x.busy.Add(1)
	return x, x.Grant, x.busy.Done
}

// ServeHTTP answers one request to the proxy.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x, g, leave := p.enter(r)
	if x == nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="websites of this session"`)
		http.Error(w, "the proxy needs the key in HTTP_PROXY, and answers only commands of sessions that may reach websites", http.StatusProxyAuthRequired)
		return
	}
	defer leave()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(x.ctx, cancel)()

	c := &conn{Connection: Connection{At: time.Now(), Session: g.Session, Agent: g.Agent, RunID: g.RunID, TaskID: g.TaskID}, p: p, max: g.MaxBytes}
	tunnel := r.Method == http.MethodConnect
	host, port := r.URL.Hostname(), r.URL.Port()
	if port == "" && !tunnel {
		port = "80"
	}
	c.Host, c.Port = clip(strings.ToValidUTF8(host, "?"), 253), clip(port, 10)
	h, unlisted, err := CheckHost(host, port, g.Sites)
	switch {
	case !tunnel && r.URL.Scheme != "http":
		c.refuse("only http requests and CONNECT are taken")
	case tunnel && port == "":
		c.refuse("the address names no port")
	case unlisted != "":
		c.refuse(err.Error() + "; ask the person for it with ask_site")
	case err != nil:
		c.refuse(err.Error())
	case g.Closed[h] != "":
		c.refuse(g.Closed[h])
	default:
		c.Host = h
		c.start(g)
	}
	defer c.finish()
	if c.over() {
		c.answer(w, tunnel)
		return
	}
	if err := p.F.turn(ctx, h, g.Session, g.Sites, g.Delay, time.Now().Add(turnTime(g.Delay.longest()))); err != nil {
		c.fail(ctx, err.Error())
		c.answer(w, tunnel)
		return
	}
	// It may have been closed while this one waited for its turn.
	if why := p.closed(x, h); why != "" {
		c.refuse(why)
		c.answer(w, tunnel)
		return
	}
	dctx, stop := context.WithTimeout(ctx, dialTime)
	up, err := p.F.dial(dctx, "tcp", net.JoinHostPort(h, port))
	stop()
	var no *refusal
	switch {
	case errors.As(err, &no):
		c.refuse(no.why)
	case err != nil:
		if siteDown(err) && ctx.Err() == nil {
			c.showed(OutcomeDown)
		}
		c.fail(ctx, plainError(err))
	}
	if err != nil {
		c.answer(w, tunnel)
		return
	}
	c.up = up
	c.showed(OutcomeConnected)
	defer up.Close()
	defer context.AfterFunc(ctx, func() { up.Close() })()
	still := orElse(p.Idle, idleTime)
	c.idle = time.AfterFunc(still, func() {
		c.fail(context.Background(), fmt.Sprintf("nothing moved for %s, so the connection was closed", still))
		cancel()
	})
	defer c.idle.Stop()
	if tunnel {
		c.tunnel(ctx, w)
	} else {
		c.forward(ctx, w, r, h, port)
	}
}

// conn is one connection being served, and the site's end of it: what is
// read from it and written to it is counted.
type conn struct {
	Connection
	p    *Proxy
	max  int64
	up   net.Conn
	idle *time.Timer
	mu   sync.Mutex // Up, Down, Refused, Failed, Status
	done sync.Once  // finish
}

func (c *conn) refuse(why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Refused+c.Failed == "" {
		c.Refused = why
	}
}

// fail says what went wrong, or that the session has ended when ctx has.
func (c *conn) fail(ctx context.Context, why string) {
	if ctx.Err() != nil {
		why = "the connection was closed: the command or the session ended"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Refused+c.Failed == "" {
		c.Failed = why
	}
}

// showed says what the connection showed of the host.
func (c *conn) showed(o Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Outcome = o
}

// closed is why a host is closed to the session of a grant by now.
func (p *Proxy) closed(x *granted, host string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return x.Closed[host]
}

func (c *conn) over() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Refused+c.Failed != ""
}

func mb(n int64) int64 { return n / 1_000_000 }

// start counts the connection against the session's limits, or refuses it.
func (c *conn) start(g Grant) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	a, k := c.p.accounts[c.Session], taskSite{c.TaskID, SiteOf(c.Host, g.Sites)}
	switch {
	case a == nil:
		c.Failed = "the session has ended"
	case c.TaskID != "" && g.MaxPerSite > 0 && g.Asked[k.site]+a.tasks[k] >= g.MaxPerSite:
		c.Refused = SpentText(k.site, g.MaxPerSite)
	case a.conns >= g.MaxConnections:
		c.Refused = fmt.Sprintf("this session has used all of its %d connections", g.MaxConnections)
	case a.bytes >= g.MaxBytes:
		c.Refused = fullOf(g.MaxBytes)
	default:
		a.conns++
		a.open++
		a.tasks[k]++
		c.Sent = true
		if a.open > maxOpen {
			c.Failed = fmt.Sprintf("this session has %d connections open already; make fewer at a time", maxOpen)
		}
	}
}

func fullOf(most int64) string {
	return fmt.Sprintf("this session has downloaded all of its %d MB", mb(most))
}

// finish records the connection, once.
func (c *conn) finish() { c.done.Do(c.record) }

func (c *conn) record() {
	c.mu.Lock()
	rec := c.Connection
	c.mu.Unlock()
	rec.MS = time.Since(rec.At).Milliseconds()
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.accounts[rec.Session]; a != nil {
		if rec.Sent {
			a.open--
		} else if rec.Refused != "" {
			if a.refused >= MaxRefusedKept {
				a.over++
				return
			}
			a.refused++
		}
	}
	p.note(rec)
}

// answer tells the command why it gets no connection: in the body, and in the
// status line of a CONNECT, whose body most programs do not show. It is
// recorded first, so that the record is there by the time the command knows.
func (c *conn) answer(w http.ResponseWriter, tunnel bool) {
	c.finish()
	status, why := http.StatusForbidden, "refused: "+c.Refused
	if c.Refused == "" {
		status, why = http.StatusBadGateway, "failed: "+c.Failed
	}
	hj, ok := w.(http.Hijacker)
	if !tunnel || !ok {
		http.Error(w, why, status)
		return
	}
	in, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer in.Close()
	line := strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '?'
		}
		return r
	}, clip(why, 300))
	in.SetWriteDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(in, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s\n", status, line, len(line)+1, line)
}

// errFull ends a connection that brought more than the session may download.
var errFull = errors.New("the session's downloads are used up")

func (c *conn) Read(b []byte) (int, error) {
	n, err := c.up.Read(b)
	c.idle.Reset(orElse(c.p.Idle, idleTime))
	c.mu.Lock()
	c.Down += int64(n)
	c.mu.Unlock()
	c.p.mu.Lock()
	a := c.p.accounts[c.Session]
	full := false
	if a != nil {
		a.bytes += int64(n)
		full = a.bytes > c.max
	}
	c.p.mu.Unlock()
	if full {
		c.refuse(fullOf(c.max))
		return 0, errFull
	}
	return n, err
}

func (c *conn) Write(b []byte) (int, error) {
	n, err := c.up.Write(b)
	c.idle.Reset(orElse(c.p.Idle, idleTime))
	c.mu.Lock()
	c.Up += int64(n)
	c.mu.Unlock()
	return n, err
}

// site is conn as the net.Conn a request to the site is sent on.
type site struct {
	net.Conn
	c *conn
}

func (s site) Read(b []byte) (int, error)  { return s.c.Read(b) }
func (s site) Write(b []byte) (int, error) { return s.c.Write(b) }

type halfCloser interface{ CloseWrite() error }

// tunnel joins the command's connection to the site's until both are done.
func (c *conn) tunnel(ctx context.Context, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		c.fail(ctx, "the connection cannot be a tunnel")
		return
	}
	in, buf, err := hj.Hijack()
	if err != nil {
		c.fail(ctx, "the connection was closed")
		return
	}
	defer in.Close()
	defer context.AfterFunc(ctx, func() { in.Close() })()
	if _, err := io.WriteString(in, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		c.fail(ctx, "the connection was closed")
		return
	}
	// What the server had read already, then the connection itself: at its end
	// the server's reader would cancel ctx, and what the site still sends to
	// a command that has said all it had to say would be lost.
	from := io.MultiReader(io.LimitReader(buf.Reader, int64(buf.Reader.Buffered())), in)
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := io.Copy(c, from); err != nil {
			in.Close()
			c.up.Close()
			return
		}
		if t, ok := c.up.(halfCloser); ok {
			t.CloseWrite()
		}
	})
	if _, err := io.Copy(in, readerOnly{c}); err != nil {
		in.Close()
		c.up.Close()
	} else if t, ok := in.(halfCloser); ok {
		t.CloseWrite()
	}
	wg.Wait()
	if ctx.Err() != nil {
		c.fail(ctx, "")
	}
}

type readerOnly struct{ io.Reader }

// forward sends a plain http request on. The proxy's own headers, the key
// among them, stay here.
func (c *conn) forward(ctx context.Context, w http.ResponseWriter, r *http.Request, host, port string) {
	name := host
	if port != "80" {
		name = net.JoinHostPort(host, port)
	}
	used := false
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: maxHeader,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("the site closed the connection")
			}
			used = true // the one that was checked, and no other
			return site{c.up, c}, nil
		}}
	defer tr.CloseIdleConnections()
	defer func() {
		if e := recover(); e != nil { // http.ErrAbortHandler: the answer cannot be finished
			c.fail(ctx, "the connection was cut short")
			panic(e)
		}
	}()
	(&httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		ErrorLog:      quiet,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", name, name
			pr.Out.URL.User = nil
			pr.Out.Header.Del("Proxy-Authorization")
		},
		ModifyResponse: func(r *http.Response) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.Status = r.StatusCode
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if siteDown(err) && ctx.Err() == nil {
				c.showed(OutcomeDown)
			}
			c.fail(ctx, plainError(err))
			c.answer(w, false)
		},
	}).ServeHTTP(w, r.WithContext(ctx))
}
