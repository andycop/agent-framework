package store

// The connections a session's commands make to websites, through the proxy of
// package web.
//
// The list is the one web_fetch is held to: the session's settings and what the
// person allowed since. The server mints a key for each worker of a goal,
// tells the proxy what it is good for, keeps that up to date while the goal
// runs, and takes it back when the goal's work in the box is over. What the
// proxy recorded meanwhile becomes events of the session.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

// EventWebConnection records one connection of a command to a website, once
// it has ended (WebConnection).
const EventWebConnection = "web_connection"

const (
	// sitesEvery is how often an answer to a site request is looked for while
	// commands may be running.
	sitesEvery = time.Second
	proxyTime  = 10 * time.Second
)

// WebConnection is one connection as recorded: an EventWebConnection.
type WebConnection struct {
	At     time.Time `json:"at"`
	Agent  string    `json:"agent"`
	RunID  string    `json:"run_id,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	Host   string    `json:"host"`
	Port   string    `json:"port,omitempty"`
	// Up went to the site, Down came from it, in bytes.
	Up   int64 `json:"bytes_up"`
	Down int64 `json:"bytes_down"`
	MS   int64 `json:"ms"`
	// Refused is the rule that stopped it, Failed what went wrong; neither: it
	// was made, and what went through it the proxy does not know.
	Refused string `json:"refused,omitempty"`
	Failed  string `json:"failed,omitempty"`
	// Outcome is what it showed of the host: down or connected.
	Outcome web.Outcome `json:"outcome,omitempty"`
	// Status is what the site answered a plain http request; 0 when that is
	// not known, as it never is of https.
	Status int `json:"status,omitempty"`
	// Sent: it counts against the session's limit.
	Sent bool `json:"sent"`
	// More: it stands for so many refused ones, past web.MaxRefusedKept.
	More int `json:"more,omitempty"`
}

// ConnectionUse is what a session's commands may reach and have reached.
type ConnectionUse struct {
	// Network: commands may reach the session's sites.
	Network     bool `json:"network"`
	Max         int  `json:"max_connections"`
	MaxDownload int  `json:"max_download_mb"`
	// Sent counts against Max. Every connection is one of Made, Refused and
	// Failed.
	Sent    int   `json:"sent"`
	Made    int   `json:"made"`
	Refused int   `json:"refused"`
	Failed  int   `json:"failed"`
	Up      int64 `json:"bytes_up"`
	Down    int64 `json:"bytes_down"`
}

// All is how many connections were asked for.
func (u ConnectionUse) All() int { return u.Made + u.Refused + u.Failed }

// Any reports whether the session's commands may reach websites, or did.
func (u ConnectionUse) Any() bool { return u.Network || u.All() > 0 }

// connectionUse is part of SessionWeb.
func connectionUse(ctx context.Context, q querier, id string, set box.Settings, sites bool) (ConnectionUse, error) {
	u := ConnectionUse{Network: set.Enabled && set.Network && sites, Max: set.Connections(), MaxDownload: set.Download()}
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(SUM(sent), 0), COALESCE(SUM(NOT refused AND NOT failed), 0),
		COALESCE(SUM(refused * n), 0), COALESCE(SUM(failed), 0), COALESCE(SUM(up), 0), COALESCE(SUM(down), 0)
		FROM (SELECT json_extract(data_json, '$.sent') AS sent, COALESCE(json_extract(data_json, '$.more'), 1) AS n,
			json_extract(data_json, '$.refused') IS NOT NULL AS refused, json_extract(data_json, '$.failed') IS NOT NULL AS failed,
			json_extract(data_json, '$.bytes_up') AS up, json_extract(data_json, '$.bytes_down') AS down
			FROM events WHERE session_id = ? AND type = ?)`, id, EventWebConnection), &u.Sent, &u.Made, &u.Refused, &u.Failed, &u.Up, &u.Down)
	return u, err
}

// WebConnections returns the connections of a session's commands, oldest
// first, the newest limit of them (0: all).
func (s *DB) WebConnections(ctx context.Context, id string, limit int) ([]WebConnection, error) {
	if limit <= 0 {
		limit = -1
	}
	evs, err := queryEvents(ctx, s.db, `WHERE session_id = ? AND type = ? ORDER BY seq DESC LIMIT ?`, id, EventWebConnection, limit)
	if err != nil {
		return nil, err
	}
	out := make([]WebConnection, 0, len(evs))
	for _, e := range slices.Backward(evs) {
		var c WebConnection
		json.Unmarshal([]byte(e.DataJSON), &c)
		c.At, c.Agent, c.RunID = e.At, e.Agent, e.RunID
		out = append(out, c)
	}
	return out, nil
}

// boxGate is the desk's side of the proxy.
type boxGate struct {
	gate web.Gate

	// mu is held while records are written; after is the last one that was.
	mu    sync.Mutex
	after uint64

	running bool          // collect and watch; the desk's mu
	changed chan struct{} // for watch to look at once
}

// look has watch look now for what the proxy has to be told.
func (d *boxDesk) look() {
	select {
	case d.net.changed <- struct{}{}:
	default:
	}
}

// UseProxy sets the proxy through which the commands of sessions that may
// reach websites do so. Without it the commands of such a session are not run.
func (s *DB) UseProxy(g web.Gate) {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	s.box.net.gate = g
}

// errNoProxy is why a command that may reach websites is not run.
var errNoProxy = errors.New("there is no proxy here for the websites they may reach")

// grant makes the grant for a worker's next command, with a key of its own
// for the goal. d.mu is held.
func (d *boxDesk) grant(s *DB, g *boxGoal, sessionID, taskID string, use WebUse, a Actor) web.Grant {
	old, ok := g.grants[a.Agent]
	if !ok {
		old.Key = web.NewKey()
	}
	c := use.Commands
	x := web.Grant{Key: old.Key, Session: sessionID, Agent: a.Agent, RunID: a.RunID, TaskID: taskID, Sites: use.All(), Delay: use.set.Delay,
		MaxBytes: int64(c.MaxDownload) * 1_000_000, UsedBytes: c.Down, MaxConnections: c.Max, UsedConnections: c.Sent}
	x.MaxPerSite = use.PerTask
	x.Closed, x.Asked, x.Connected = grantSites(use, taskID)
	g.grants[a.Agent] = x
	if !d.net.running {
		d.net.running = true
		d.wg.Go(func() { d.collect(s) })
		d.wg.Go(func() { d.watch(s) })
	}
	return x
}

// grantSites are the parts of a grant that change while a command runs: the
// hosts that are closed, and the task's requests to each site.
func grantSites(use WebUse, taskID string) (closed map[string]string, asked, connected map[string]int) {
	asked, connected = map[string]int{}, map[string]int{}
	for _, t := range use.record.tasks {
		if t.TaskID == taskID && taskID != "" {
			asked[t.Site], connected[t.Site] = t.Requests-t.connected, t.connected
		}
	}
	return use.closedHosts(), asked, connected
}

// allow tells the proxy of a grant, unless the goal is over: a key that was
// taken back stays so.
func (d *boxDesk) allow(ctx context.Context, g *boxGoal, x web.Grant) error {
	g.allow.Lock()
	defer g.allow.Unlock()
	if g.dropped {
		return ErrSessionEnded
	}
	ctx, cancel := context.WithTimeout(ctx, proxyTime)
	defer cancel()
	return d.net.gate.Allow(ctx, x)
}

// watch tells the proxy of sites the person allows while commands run,
// whoever recorded the answer, of hosts that are closed or opened again, and
// of what the task of a command asks for by other ways.
func (d *boxDesk) watch(s *DB) {
	t := time.NewTicker(sitesEvery)
	defer t.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		case <-d.net.changed:
		}
		d.mu.Lock()
		live := map[string][]*boxGoal{}
		for id, x := range d.sessions {
			for _, g := range x.goals {
				if !g.over && len(g.grants) > 0 {
					live[id] = append(live[id], g)
				}
			}
		}
		d.mu.Unlock()
		for id, gs := range live {
			use, err := s.SessionWeb(d.ctx, id)
			if err != nil {
				continue // the next look, or the next command, will do
			}
			sites := use.All()
			for _, g := range gs {
				d.mu.Lock()
				grants := slices.Collect(maps.Values(g.grants))
				d.mu.Unlock()
				for _, x := range grants {
					closed, asked, connected := grantSites(use, x.TaskID)
					// What it connected to the proxy counts itself.
					if slices.Equal(x.Sites, sites) && maps.Equal(x.Closed, closed) && maps.Equal(x.Asked, asked) {
						continue
					}
					d.mu.Lock()
					now := g.grants[x.Agent]
					if now.TaskID != x.TaskID || now.RunID != x.RunID {
						d.mu.Unlock() // another command has set it meanwhile
						continue
					}
					x = now
					x.Sites, x.Closed, x.Asked, x.Connected = sites, closed, asked, connected
					d.mu.Unlock()
					if d.allow(d.ctx, g, x) != nil {
						continue
					}
					d.mu.Lock()
					if now := g.grants[x.Agent]; now.TaskID == x.TaskID && now.RunID == x.RunID {
						g.grants[x.Agent] = x
					}
					d.mu.Unlock()
				}
			}
		}
	}
}

// collect records the connections as they end.
func (d *boxDesk) collect(s *DB) {
	for d.ctx.Err() == nil {
		if err := d.take(d.ctx, s, true); err != nil {
			select {
			case <-d.ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

// take records what the proxy has, waiting a while for something with wait.
func (d *boxDesk) take(ctx context.Context, s *DB, wait bool) error {
	n := &d.net
	for {
		n.mu.Lock()
		after := n.after
		n.mu.Unlock()
		cs, err := n.gate.Connections(ctx, after, wait)
		if err != nil || len(cs) == 0 {
			return err
		}
		n.mu.Lock()
		for _, c := range cs {
			if c.Seq > n.after { // or somebody else has
				s.recordConnection(c)
				n.after = c.Seq
			}
		}
		n.mu.Unlock()
		if wait {
			return nil
		}
	}
}

// recordConnection writes the event of a connection, and with a refused one a
// Refusal.
func (s *DB) recordConnection(c web.Connection) error {
	ctx, cancel := context.WithTimeout(context.Background(), proxyTime)
	defer cancel()
	data := map[string]any{"host": c.Host, "bytes_up": c.Up, "bytes_down": c.Down, "ms": c.MS, "sent": c.Sent}
	for k, v := range map[string]string{"task_id": c.TaskID, "port": c.Port, "refused": c.Refused, "failed": c.Failed, "outcome": string(c.Outcome)} {
		if v != "" {
			data[k] = v
		}
	}
	if c.Status > 0 {
		data["status"] = c.Status
	}
	if c.More > 0 {
		data["more"] = c.More
	}
	js, err := eventData(data)
	if err != nil {
		return err
	}
	if _, err := s.AppendEvent(ctx, Event{SessionID: c.Session, RunID: c.RunID, Agent: c.Agent, Type: EventWebConnection, DataJSON: js}); err != nil {
		return err
	}
	if c.Outcome.Failure() {
		if err := s.closeFailing(ctx, c.Session, c.TaskID, []string{c.Host}, Actor{RunID: c.RunID, Agent: c.Agent}); err != nil {
			return err
		}
	}
	if c.Refused == "" {
		return nil
	}
	goal := 0
	if l, err := s.SessionLife(ctx, c.Session); err == nil {
		goal = l.Goal
	}
	d := s.box
	d.mu.Lock()
	x := d.sessions[c.Session]
	if x != nil {
		if b := x.blocked[c.Agent]; len(b) < maxBlocked && !slices.Contains(b, c.Refused) {
			x.blocked[c.Agent] = append(b, c.Refused)
		}
	}
	d.mu.Unlock()
	if x == nil {
		return nil
	}
	where := ""
	if c.Host != "" {
		where = " (" + strings.TrimSuffix(c.Host+":"+c.Port, ":") + ")"
	}
	return x.refusals.Add(ctx, s, Refusal{At: c.At, Kind: RefusalJob, JobKind: "session runner", SessionID: c.Session, Goal: goal, RunID: c.RunID,
		Agent: c.Agent, Method: EventWebConnection, Reason: c.Refused + where})
}

// drop takes a goal's keys back, which ends the connections made with them,
// and records those.
func (d *boxDesk) drop(ctx context.Context, s *DB, g *boxGoal) error {
	d.mu.Lock()
	var keys []string
	for _, x := range g.grants {
		keys = append(keys, x.Key)
	}
	d.mu.Unlock()
	if len(keys) == 0 {
		return nil
	}
	g.allow.Lock()
	g.dropped = true
	g.allow.Unlock()
	ctx, cancel := context.WithTimeout(ctx, proxyTime)
	defer cancel()
	if err := errors.Join(d.net.gate.Drop(ctx, keys), d.take(ctx, s, false)); err != nil {
		return fmt.Errorf("the proxy for the websites of its commands: %w", err)
	}
	return nil
}

// netRefusal is why a command that may reach websites was not run.
func netRefusal(err error) string {
	return "commands cannot be run now: " + cmp.Or(errText(err), errNoProxy.Error())
}
