package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

// netBench is a session whose commands go through a real proxy to a pretend
// internet of one server: a "command" is a host that is asked for.
type netBench struct {
	t     *testing.T
	db    *DB
	box   *fakeBox
	proxy *web.Proxy
	at    string // the proxy's address
	hits  atomic.Int64
	down  atomic.Bool // no connection to the site can be made
}

func newNetBench(t *testing.T, config string) *netBench {
	t.Helper()
	b := &netBench{t: t}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.hits.Add(1)
		w.Write(make([]byte, 400_000))
	}))
	t.Cleanup(site.Close)
	b.proxy = &web.Proxy{F: &web.Fetcher{Every: time.Nanosecond,
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if b.down.Load() {
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
			return (&net.Dialer{}).DialContext(ctx, network, site.Listener.Addr().String())
		}}}
	front := httptest.NewServer(b.proxy)
	t.Cleanup(front.Close)
	b.at = front.Listener.Addr().String()
	b.db, b.box = boxDB(t, `{"enabled":true}`)
	b.box.exec = func(ctx context.Context, c box.Command) (box.Result, error) {
		var out strings.Builder
		for host := range strings.FieldsSeq(strings.TrimPrefix(c.Shell, "true")) {
			fmt.Fprintf(&out, "%s=%d ", host, b.ask(ctx, c.Proxy, host))
		}
		return box.Result{Output: out.String() + c.Proxy}, nil
	}
	b.session("S1", config)
	return b
}

func (b *netBench) session(id, config string) {
	b.t.Helper()
	ctx, a := context.Background(), Actor{Agent: "planner"}
	if id != "S1" {
		if err := b.db.CreateSession(ctx, Session{ID: id, Goal: "g", ConfigJSON: config}, a); err != nil {
			b.t.Fatal(err)
		}
		if err := b.db.StartSession(ctx, id, nil, a); err != nil {
			b.t.Fatal(err)
		}
		if _, err := b.db.AddTask(ctx, Task{SessionID: id, Title: "all"}, 0, a); err != nil {
			b.t.Fatal(err)
		}
		return
	}
	if _, err := b.db.db.Exec(`UPDATE sessions SET config_json = ? WHERE id = ?`, config, id); err != nil {
		b.t.Fatal(err)
	}
}

// ask asks for a page of host through the proxy and returns the status.
func (b *netBench) ask(ctx context.Context, key, host string) int {
	u, err := url.Parse(web.ProxyURL(b.at, key))
	if err != nil {
		b.t.Error(err)
		return 0
	}
	if key == "" {
		u.User = nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/", nil)
	if err != nil {
		b.t.Error(err)
		return 0
	}
	res, err := (&http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true}).RoundTrip(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return -res.StatusCode
	}
	return res.StatusCode
}

func (b *netBench) run(id, shell string, a Actor) CommandOutcome {
	b.t.Helper()
	n, err := b.db.StartCommand(context.Background(), id, "T1", shell, 0, a)
	if err != nil {
		b.t.Fatal(err)
	}
	for range 5000 {
		out, done, err := b.db.CommandResult(context.Background(), id, n)
		if err != nil {
			b.t.Fatal(err)
		}
		if done {
			return out
		}
		time.Sleep(2 * time.Millisecond)
	}
	b.t.Fatal("no result")
	return CommandOutcome{}
}

// recorded waits until a session has n connections.
func (b *netBench) recorded(id string, n int) []WebConnection {
	b.t.Helper()
	var cs []WebConnection
	for range 2500 {
		var err error
		if cs, err = b.db.WebConnections(context.Background(), id, 0); err != nil {
			b.t.Fatal(err)
		}
		if len(cs) >= n {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(cs) != n {
		b.t.Fatalf("%d connections, want %d: %+v", len(cs), n, cs)
	}
	return cs
}

const netConfig = `{"root":"/corpus/proj","web":{"sites":["example.org"]},"box":{"enabled":true,"network":true}}`

// The connections of a session's commands are recorded with who made them,
// and refused ones also as refusals. The key reaches the box and nobody else.
func TestCommandConnections(t *testing.T) {
	ctx := context.Background()
	b := newNetBench(t, netConfig)
	b.db.UseProxy(b.proxy)
	out := b.run("S1", "www.example.org other.test", worker)
	key := b.box.cmds[0].Proxy
	if web.CheckKey(key) != nil || out.Output != "www.example.org=200 other.test=403 [proxy key]" {
		t.Errorf("%q with key %q", out.Output, key)
	}
	cs := b.recorded("S1", 2)
	if c := cs[0]; c.Host != "www.example.org" || c.Port != "80" || c.Agent != "worker-1" || c.RunID != "run-1" || c.TaskID != "T1" || c.Down < 400_000 || c.Up == 0 || !c.Sent || c.Refused+c.Failed != "" || c.At.IsZero() || c.Status != 200 {
		t.Errorf("%+v", c)
	}
	if c := cs[1]; c.Host != "other.test" || c.Sent || c.Status != 0 || !strings.Contains(c.Refused, "not one of this session's sites") {
		t.Errorf("%+v", c)
	}
	u, err := b.db.SessionWeb(ctx, "S1")
	if c := u.Commands; err != nil || !c.Network || !u.Any() || c.Made != 1 || c.Refused != 1 || c.Failed != 0 || c.Sent != 1 || c.Down != cs[0].Down || c.Up != cs[0].Up || c.Max != web.DefaultMaxConnections || c.MaxDownload != web.DefaultMaxDownloadMB {
		t.Errorf("%+v %v", c, err)
	}
	for range 500 { // written just after the event
		rs, err := b.db.Refusals(ctx, "S1", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) == 1 {
			if r := rs[0]; r.Method != EventWebConnection || r.SessionID != "S1" || r.Agent != "worker-1" || !strings.Contains(r.Reason, "(other.test:80)") {
				t.Errorf("%+v", r)
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if n, _ := b.db.SessionRefusals(ctx); n["S1"] != 1 {
		t.Errorf("refusals: %v", n)
	}
	var kept int
	if err := b.db.db.QueryRow(`SELECT COUNT(*) FROM events WHERE instr(data_json, ?)`, key).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("the key is in %d events, %v", kept, err)
	}
}

// Every worker of every session has a key of its own, good for its own
// session's list, and for nothing once the session's work is over.
func TestCommandKeys(t *testing.T) {
	ctx := context.Background()
	b := newNetBench(t, netConfig)
	b.db.UseProxy(b.proxy)
	b.session("S2", strings.Replace(netConfig, "example.org", "other.test", 1))
	mate := Actor{Agent: "worker-2", RunID: "run-2"}
	for _, x := range []struct {
		id string
		a  Actor
	}{{"S1", worker}, {"S1", mate}, {"S2", worker}, {"S1", worker}} {
		b.run(x.id, "true", x.a)
	}
	keys := []string{b.box.cmds[0].Proxy, b.box.cmds[1].Proxy, b.box.cmds[2].Proxy}
	if keys[0] == keys[1] || keys[0] == keys[2] || keys[1] == keys[2] || b.box.cmds[3].Proxy != keys[0] {
		t.Errorf("%q", keys)
	}
	if got := fmt.Sprint(b.ask(ctx, keys[0], "example.org"), b.ask(ctx, keys[0], "other.test"), b.ask(ctx, keys[2], "example.org"), b.ask(ctx, keys[2], "other.test")); got != "200 403 403 200" {
		t.Error(got)
	}
	if _, err := b.db.EndSession(ctx, "S1", "stopped", "", Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	if err := b.db.FlushBox(ctx, "S1", 1); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(b.ask(ctx, keys[0], "example.org"), b.ask(ctx, keys[1], "example.org"), b.ask(ctx, keys[2], "other.test")); got != "407 407 200" {
		t.Errorf("after the end of S1: %s", got)
	}
	// What was made before is on the record by the time the box is flushed.
	if cs, err := b.db.WebConnections(ctx, "S1", 0); err != nil || len(cs) != 2 {
		t.Errorf("%+v %v", cs, err)
	}
}

// A site the person allows can be reached by a command that is running, and no
// longer once they withdraw it.
func TestAllowedSiteReachesARunningCommand(t *testing.T) {
	ctx := context.Background()
	b := newNetBench(t, netConfig)
	b.db.UseProxy(b.proxy)
	r, err := b.db.AskSite(ctx, Decision{SessionID: "S1"}, askFor("docs.test"), "", worker)
	d := r.Decision
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	b.box.exec = func(ctx context.Context, c box.Command) (box.Result, error) {
		first := b.ask(ctx, c.Proxy, "docs.test")
		once.Do(func() {
			if _, err := b.db.AnswerDecision(ctx, "S1", d.ID, SiteAllow, "", "Andy", Actor{Agent: "viewer"}); err != nil {
				t.Error(err)
			}
		})
		got := 0
		for end := time.Now().Add(10 * time.Second); got != 200 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			got = b.ask(ctx, c.Proxy, "docs.test")
		}
		if _, err := b.db.AnswerDecision(ctx, "S1", d.ID, SiteRefuse, "", "Andy", Actor{Agent: "viewer"}); err != nil {
			t.Error(err)
		}
		last := 200
		for end := time.Now().Add(10 * time.Second); last == 200 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			last = b.ask(ctx, c.Proxy, "docs.test")
		}
		return box.Result{Output: fmt.Sprint(first, " ", got, " ", last)}, nil
	}
	if out := b.run("S1", "x", worker); out.Output != "403 200 403" {
		t.Errorf("%+v", out)
	}
}

// The limits count what the record has, over all workers and goals, and hold
// in the middle of a download.
func TestConnectionLimits(t *testing.T) {
	b := newNetBench(t, strings.Replace(netConfig, `"network":true`, `"network":true,"max_download_mb":1,"max_connections":4`, 1))
	b.db.UseProxy(b.proxy)
	if out := b.run("S1", "example.org example.org", worker); !strings.HasPrefix(out.Output, "example.org=200 example.org=200 ") {
		t.Fatal(out.Output)
	}
	if out := b.run("S1", "example.org example.org", Actor{Agent: "worker-2"}); strings.Contains(out.Output, "=200") || !strings.Contains(out.Output, "example.org=403") {
		t.Errorf("past 1 MB: %s", out.Output)
	}
	cs := b.recorded("S1", 4)
	if !strings.Contains(cs[2].Refused, "all of its 1 MB") || !cs[2].Sent || cs[3].Sent {
		t.Errorf("%+v", cs)
	}

	// A new server process, which knows only the record.
	b = newNetBench(t, strings.Replace(netConfig, `"network":true`, `"network":true,"max_connections":3`, 1))
	for range 2 {
		if err := b.db.recordConnection(web.Connection{Session: "S1", Agent: "worker-1", Host: "example.org", Sent: true}); err != nil {
			t.Fatal(err)
		}
	}
	b.db.UseProxy(b.proxy)
	if out := b.run("S1", "example.org example.org", worker); !strings.HasPrefix(out.Output, "example.org=200 example.org=403 ") {
		t.Errorf("past 3 connections: %s", out.Output)
	}
}

// brokenGate is a proxy that cannot be told anything.
type brokenGate struct{ web.Gate }

func (brokenGate) Allow(context.Context, web.Grant) error { return errors.New("not there") }
func (brokenGate) Drop(context.Context, []string) error   { return errors.New("not there") }
func (brokenGate) Connections(context.Context, uint64, bool) ([]web.Connection, error) {
	return nil, errors.New("not there")
}

// Commands of a session without box.network, or without a site, have no key;
// those of one with it are not run when there is no proxy.
func TestCommandsWithoutNetwork(t *testing.T) {
	for name, config := range map[string]string{
		"off":     strings.Replace(netConfig, `,"network":true`, "", 1),
		"no site": strings.Replace(netConfig, `"example.org"`, "", 1),
	} {
		b := newNetBench(t, config)
		b.db.UseProxy(b.proxy)
		if out := b.run("S1", "example.org", worker); out.Refused != "" || !strings.HasPrefix(out.Output, "example.org=407 ") || b.box.cmds[0].Proxy != "" {
			t.Errorf("%s: %+v", name, out)
		}
		if u, err := b.db.SessionWeb(context.Background(), "S1"); err != nil || u.Commands.Any() {
			t.Errorf("%s: %+v %v", name, u, err)
		}
	}
	for name, gate := range map[string]web.Gate{"none": nil, "broken": brokenGate{}} {
		b := newNetBench(t, netConfig)
		if gate != nil {
			b.db.UseProxy(gate)
		}
		out := b.run("S1", "example.org", worker)
		if !strings.Contains(out.Refused, "commands cannot be run now") || len(b.box.seen()) != 0 {
			t.Errorf("%s: %+v, %q", name, out, b.box.seen())
		}
	}
}

// The session's delay and timeout go with every fetch.
func TestFetchPaceAndTimeout(t *testing.T) {
	db, f := webDB(t, `{"sites":["example.org"],"site_delay_seconds":{"example.org":3},"timeout_seconds":60}`)
	fetch(t, db, "S1", "https://example.org/a")
	if r := f.asked[0]; r.Session != "S1" || r.Seconds != 60 || r.Delay.String() != "example.org=3" {
		t.Errorf("%+v", r)
	}
}

// eachUntil asks for a host again and again, until it gets one of want.
func (b *netBench) eachUntil(ctx context.Context, key, host string, want int) (n int) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b.ask(ctx, key, host) == want {
			return n
		}
		n++
	}
	return -1
}

// A site that a running command cannot connect to is closed to it, and is
// open to it again once the person has said so.
func TestAFailingSiteIsClosedToARunningCommand(t *testing.T) {
	ctx := context.Background()
	b := newNetBench(t, strings.Replace(netConfig, `"sites":[`, `"site_failures":3,"sites":[`, 1))
	b.db.UseProxy(b.proxy)
	b.down.Store(true)
	b.box.exec = func(ctx context.Context, c box.Command) (box.Result, error) {
		n := b.eachUntil(ctx, c.Proxy, "example.org", http.StatusForbidden)
		if n < 3 || n > 6 { // one or two may be on their way when it is closed
			t.Errorf("closed after %d failures", n)
		}
		b.down.Store(false)
		if got := b.ask(ctx, c.Proxy, "example.org"); got != http.StatusForbidden {
			t.Errorf("it is up, and closed: %d", got)
		}
		if got := b.ask(ctx, c.Proxy, "www.example.org"); got != http.StatusOK {
			t.Errorf("another name of the site: %d", got)
		}
		if err := b.db.ReopenSite(ctx, "S1", "example.org", "Andy", Actor{Agent: "viewer"}); err != nil {
			t.Error(err)
		}
		if b.eachUntil(ctx, c.Proxy, "example.org", http.StatusOK) < 0 {
			t.Error("it stays closed")
		}
		return box.Result{}, nil
	}
	b.run("S1", "x", worker)
	if u, err := b.db.SessionWeb(ctx, "S1"); err != nil || len(u.Closed) != 0 || u.Commands.Failed < 3 {
		t.Errorf("%+v %v", u, err)
	}
	cs, _ := b.db.WebConnections(ctx, "S1", 0)
	if cs[0].Outcome != web.OutcomeDown || cs[len(cs)-1].Outcome != web.OutcomeConnected || !strings.Contains(cs[len(cs)-3].Refused+cs[len(cs)-4].Refused, "closed for this session") {
		t.Errorf("%+v", cs)
	}
}

// The connections of a task's commands count with its pages, within a command
// and over several.
func TestConnectionsOfATaskToASite(t *testing.T) {
	b := newNetBench(t, strings.Replace(netConfig, `"sites":[`, `"max_site_requests_per_task":3,"sites":[`, 1))
	b.db.UseProxy(b.proxy)
	f := &fakeWeb{}
	b.db.UseWeb(f)
	if out := b.run("S1", "example.org", worker); !strings.HasPrefix(out.Output, "example.org=200 ") {
		t.Fatal(out.Output)
	}
	fetch(t, b.db, "S1", "https://www.example.org/")
	if out := b.run("S1", "www.example.org example.org www.example.org", worker); !strings.HasPrefix(out.Output, "www.example.org=200 example.org=403 www.example.org=403 ") {
		t.Errorf("%s", out.Output)
	} else if len(out.Blocked) != 1 || !strings.Contains(out.Blocked[0], "all of its 3 requests to example.org") {
		t.Errorf("the command is told %q", out.Blocked)
	}
	if out := b.run("S1", "true", worker); len(out.Blocked) != 0 {
		t.Errorf("a command that asked nothing is told %q", out.Blocked)
	}
	if p := fetch(t, b.db, "S1", "https://example.org/"); !strings.Contains(p.Refused, "all of its 3 requests to example.org") {
		t.Errorf("%+v", p)
	}
}
