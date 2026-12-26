package store

// Looking names up and checking hosts (web.Prober), for the agents of a
// session that lists sites. As with a page, a job names what it wants to know
// and the rule is kept here: every name is within the session's sites, and
// what is asked counts against its limits. The names that break a rule are
// refused one by one and the others are asked for.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/web"
)

// NameUse counts the names of a session's lookups. Sent counts against Max;
// every name is one of Found, Missing (there is no such name), Refused and
// Failed.
type NameUse struct {
	Max     int `json:"max_lookups"`
	Sent    int `json:"sent"`
	Found   int `json:"found"`
	Missing int `json:"missing"`
	Refused int `json:"refused"`
	Failed  int `json:"failed"`
}

// HostUse counts the hosts of a session's checks: each is one of Answered,
// Refused and Failed. Fetches is what they count as of the session's page
// fetches (WebUse.Sent includes it).
type HostUse struct {
	Answered int `json:"answered"`
	Refused  int `json:"refused"`
	Failed   int `json:"failed"`
	Fetches  int `json:"fetches"`
}

// NameLookup is one call of dns_lookup, as recorded: an EventNameLookup.
type NameLookup struct {
	At     time.Time `json:"at"`
	Agent  string    `json:"agent"`
	RunID  string    `json:"run_id,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	Types  []string  `json:"types"`
	// Rows say what came of each name, a line each.
	Rows    []string `json:"rows"`
	Sent    int      `json:"sent"`
	Found   int      `json:"found"`
	Missing int      `json:"missing"`
	Refused int      `json:"refused"`
	Failed  int      `json:"failed"`
	MS      int64    `json:"ms,omitempty"`
}

// HostCheck is one call of host_check, as recorded: an EventHostCheck.
type HostCheck struct {
	At       time.Time `json:"at"`
	Agent    string    `json:"agent"`
	RunID    string    `json:"run_id,omitempty"`
	TaskID   string    `json:"task_id,omitempty"`
	Rows     []string  `json:"rows"`
	Answered int       `json:"answered"`
	Refused  int       `json:"refused"`
	Failed   int       `json:"failed"`
	Fetches  int       `json:"fetches"`
	MS       int64     `json:"ms,omitempty"`
	// Hosts are those that were asked, with what it showed of each.
	Hosts map[string]web.Outcome `json:"hosts,omitempty"`
}

// The longest line kept of a name and of a host.
const (
	maxNameRow = 400
	maxHostRow = 1200
)

func (u *WebUse) countProbes(ctx context.Context, q execQuerier, id string) error {
	sum := func(k string) string { return "COALESCE(SUM(json_extract(data_json, '$." + k + "')), 0)" }
	n, h := &u.Names, &u.Hosts
	if err := scan(ctx, q.QueryRowContext(ctx, "SELECT "+sum("sent")+", "+sum("found")+", "+sum("missing")+", "+sum("refused")+", "+sum("failed")+
		" FROM events WHERE session_id = ? AND type = ?", id, EventNameLookup), &n.Sent, &n.Found, &n.Missing, &n.Refused, &n.Failed); err != nil {
		return err
	}
	return scan(ctx, q.QueryRowContext(ctx, "SELECT "+sum("answered")+", "+sum("refused")+", "+sum("failed")+", "+sum("fetches")+
		" FROM events WHERE session_id = ? AND type = ?", id, EventHostCheck), &h.Answered, &h.Refused, &h.Failed, &h.Fetches)
}

// NameLookups returns a session's lookups, oldest first, the newest limit of
// them (0: all).
func (s *DB) NameLookups(ctx context.Context, id string, limit int) ([]NameLookup, error) {
	return webEvents(ctx, s, id, EventNameLookup, limit, func(e Event) (l NameLookup) {
		json.Unmarshal([]byte(e.DataJSON), &l)
		l.At, l.Agent, l.RunID = e.At, e.Agent, e.RunID
		return l
	})
}

// HostChecks returns a session's checks of hosts, like NameLookups.
func (s *DB) HostChecks(ctx context.Context, id string, limit int) ([]HostCheck, error) {
	return webEvents(ctx, s, id, EventHostCheck, limit, func(e Event) (c HostCheck) {
		json.Unmarshal([]byte(e.DataJSON), &c)
		c.At, c.Agent, c.RunID = e.At, e.Agent, e.RunID
		return c
	})
}

func webEvents[T any](ctx context.Context, s *DB, id, typ string, limit int, of func(Event) T) ([]T, error) {
	if limit <= 0 {
		limit = -1
	}
	evs, err := queryEvents(ctx, s.db, `WHERE session_id = ? AND type = ? ORDER BY seq DESC LIMIT ?`, id, typ, limit)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(evs))
	for _, e := range slices.Backward(evs) {
		out = append(out, of(e))
	}
	return out, nil
}

// WebAllowance is what is left of a session's limits on the web, over all its
// goals: for its planner to plan with.
type WebAllowance struct {
	Fetches    int `json:"fetches"`
	MaxFetches int `json:"max_fetches"`
	Lookups    int `json:"lookups"`
	MaxLookups int `json:"max_lookups"`
	// Network: commands may reach the sites, and Download bytes are left of
	// MaxDownload MB.
	Network     bool  `json:"network,omitempty"`
	Download    int64 `json:"download,omitempty"`
	MaxDownload int   `json:"max_download_mb,omitempty"`
}

// WebAllowance returns what a session has left.
func (s *DB) WebAllowance(ctx context.Context, id string) (WebAllowance, error) {
	u, err := s.SessionWeb(ctx, id)
	if err != nil {
		return WebAllowance{}, err
	}
	a := WebAllowance{Fetches: max(u.Max-u.Sent, 0), MaxFetches: u.Max, Lookups: max(u.Names.Max-u.Names.Sent, 0), MaxLookups: u.Names.Max}
	if c := u.Commands; c.Network {
		a.Network, a.MaxDownload = true, c.MaxDownload
		a.Download = max(int64(c.MaxDownload)*1_000_000-c.Down, 0)
	}
	return a, nil
}

const noSites = "this session lists no sites, so its team reads no websites"

func (s *DB) prober() (web.Prober, error) {
	if p, ok := s.web.reader.(web.Prober); ok {
		return p, nil
	}
	return nil, ErrNoWeb
}

// StartLookup asks for the records of names (web.CheckTypes), as
// StartWebFetch asks for a page. LookupResult has an answer for each name in
// the same order.
func (s *DB) StartLookup(ctx context.Context, sessionID, taskID string, names, types []string, a Actor) (string, error) {
	types, err := web.CheckTypes(types)
	switch {
	case err != nil:
		return "", err
	case len(names) == 0 || len(names) > web.MaxNames:
		return "", fmt.Errorf("store: %d names; give 1 to %d at a time", len(names), web.MaxNames)
	}
	x, use, done, err := s.askWeb(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer done()
	p, err := s.prober()
	if err != nil {
		return "", err
	}
	out := make([]web.NameAnswer, len(names))
	var send []string
	var place []int
	sites := use.All()
	for i, n := range names {
		h, unlisted, err := web.CheckName(n, sites)
		r := web.NameAnswer{Name: clipStr(strings.ToValidUTF8(h, ""), 253), Unlisted: unlisted}
		switch {
		case len(use.Sites) == 0:
			r.Refused = noSites
		case err != nil:
			r.Refused = err.Error()
		case use.Names.Sent+x.names+len(send) >= use.Names.Max:
			r.Refused = fmt.Sprintf("this session has used all of its %d name lookups", use.Names.Max)
		default:
			send, place = append(send, h), append(place, i)
		}
		out[i] = r
	}
	record := func(ctx context.Context, took time.Duration) error {
		l := NameLookup{TaskID: taskID, Types: types, Sent: len(send), MS: took.Milliseconds()}
		var refused []string
		for _, r := range out {
			switch {
			case r.Refused != "":
				l.Refused++
				refused = append(refused, r.Refused)
			case r.Failed != "":
				l.Failed++
			case r.Missing:
				l.Missing++
			default:
				l.Found++
			}
			l.Rows = append(l.Rows, clipRow(r.Text(), maxNameRow))
		}
		return s.recordWeb(ctx, x, sessionID, EventNameLookup, l, refusedWhy(refused), a)
	}
	id := x.id("L")
	if len(send) == 0 {
		s.web.put(x, id, out)
		return id, record(ctx, 0)
	}
	x.names += len(send)
	s.probe(x, id, web.LookupTime, func(ctx context.Context) {
		got, err := p.Lookup(ctx, web.LookupRequest{Names: send, Types: types, Sites: sites})
		for j, i := range place {
			if err != nil || j >= len(got) {
				out[i].Failed = probeFailed(err)
				continue
			}
			out[i] = got[j]
		}
	}, func(ctx context.Context, took time.Duration) any {
		x.names -= len(send)
		record(ctx, took)
		return out
	})
	return id, nil
}

// LookupResult is WebFetchResult for StartLookup.
func (s *DB) LookupResult(ctx context.Context, sessionID, id string) ([]web.NameAnswer, bool, error) {
	return webResultOf[[]web.NameAnswer](s.web, sessionID, id, "L")
}

// StartHostCheck asks for a first look at hosts, as StartWebFetch asks for a
// page. HostCheckResult has a report of each host in the same order.
func (s *DB) StartHostCheck(ctx context.Context, sessionID, taskID string, hosts []string, a Actor) (string, error) {
	if len(hosts) == 0 || len(hosts) > web.MaxHosts {
		return "", fmt.Errorf("store: %d hosts; give 1 to %d at a time", len(hosts), web.MaxHosts)
	}
	x, use, done, err := s.askWeb(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer done()
	p, err := s.prober()
	if err != nil {
		return "", err
	}
	out := make([]web.HostReport, len(hosts))
	var send []string
	var place []int
	sites, closed := use.All(), use.closedHosts()
	mine := map[string]int{} // of send, by task and site
	for i, n := range hosts {
		h, unlisted, err := web.CheckHost(strings.TrimSpace(n), "", sites)
		r := web.HostReport{Host: clipStr(strings.ToValidUTF8(web.Host(strings.TrimSpace(n)), ""), 253), Unlisted: unlisted != ""}
		switch {
		case len(use.Sites) == 0:
			r.Refused = noSites
		case err != nil:
			r.Refused = err.Error()
		case use.Sent+x.fetches+(len(send)+1)*web.HostFetches > use.Max:
			r.Refused = fmt.Sprintf("this session has too few of its %d page fetches left; a host takes %d", use.Max, web.HostFetches)
		case closed[h] != "":
			r.Refused = closed[h]
		default:
			k := taskID + " " + web.SiteOf(h, sites)
			if r.Refused = use.spent(taskID, h, sites, x.tasks[k]+mine[k]); r.Refused == "" {
				mine[k]++
				send, place = append(send, h), append(place, i)
			}
		}
		out[i] = r
	}
	fetches := len(send) * web.HostFetches
	record := func(ctx context.Context, took time.Duration) error {
		c := HostCheck{TaskID: taskID, Fetches: fetches, MS: took.Milliseconds(), Hosts: map[string]web.Outcome{}}
		var refused, failing []string
		for i, r := range out {
			if slices.Contains(place, i) {
				if c.Hosts[r.Host] = r.Outcome(); r.Outcome().Failure() {
					failing = append(failing, r.Host)
				}
			}
			switch {
			case r.Refused != "":
				c.Refused++
				refused = append(refused, r.Refused)
			case r.HTTP.Status == 0 && r.HTTPS.Status == 0:
				c.Failed++
			default:
				c.Answered++
			}
			c.Rows = append(c.Rows, clipRow(r.Text(), maxHostRow))
		}
		if err := s.recordWeb(ctx, x, sessionID, EventHostCheck, c, refusedWhy(refused), a); err != nil {
			return err
		}
		return s.closeFailing(ctx, sessionID, taskID, failing, a)
	}
	id := x.id("H")
	if len(send) == 0 {
		s.web.put(x, id, out)
		return id, record(ctx, 0)
	}
	x.fetches += fetches
	for k, n := range mine {
		x.tasks[k] += n
	}
	set := use.set
	s.probe(x, id, set.CheckTime(len(send)), func(ctx context.Context) {
		got, err := p.Check(ctx, web.CheckRequest{Hosts: send, Sites: sites, Session: sessionID, Delay: set.Delay, Seconds: set.TimeoutSeconds, Closed: closed})
		for j, i := range place {
			if err != nil || j >= len(got) {
				out[i].Failed = probeFailed(err)
				continue
			}
			out[i] = got[j]
		}
	}, func(ctx context.Context, took time.Duration) any {
		x.fetches -= fetches
		for k, n := range mine {
			x.tasks[k] -= n
		}
		record(ctx, took)
		return out
	})
	return id, nil
}

// HostCheckResult is WebFetchResult for StartHostCheck.
func (s *DB) HostCheckResult(ctx context.Context, sessionID, id string) ([]web.HostReport, bool, error) {
	return webResultOf[[]web.HostReport](s.web, sessionID, id, "H")
}

// probe does ask on its own, and then keeps what end returns as the result.
// w.mu is held, and is held again for end.
func (s *DB) probe(x *webSession, id string, most time.Duration, ask func(context.Context), end func(context.Context, time.Duration) any) {
	w := s.web
	x.results[id] = &webResult{}
	x.hand++
	w.wg.Go(func() {
		start := time.Now()
		ctx, cancel := context.WithTimeout(w.ctx, most+10*time.Second)
		defer cancel()
		ask(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		x.hand--
		// It is part of the session's record also when whoever asked is gone.
		rctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		w.put(x, id, end(rctx, time.Since(start)))
	})
}

func probeFailed(err error) string {
	if err == nil {
		return "no answer: the web fetcher left it out"
	}
	return "no answer: " + strings.TrimPrefix(err.Error(), "store: ")
}

func clipRow(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clipStr(s, n) + "..."
}

// refusedWhy is one reason for all that was refused of a call: the first few.
func refusedWhy(why []string) string {
	const some = 3
	if len(why) <= some {
		return strings.Join(why, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(why[:some], "; "), len(why)-some)
}
