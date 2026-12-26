package store

// A session's reading of public websites (package web): which sites its team
// may read, the requests to the person for one more, and the fetches.
//
// The rule is kept here, by whoever holds the database: af serve for the jobs
// it starts, which only name an address. The sites are those in the
// session's stored settings and those the person allowed since (an answered
// decision of kind KindSiteRequest). Nothing a job sends adds to either.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/web"
)

// EventWebFetch records one request for a page, whatever came of it (WebFetch).
const EventWebFetch = "web_fetch"

// EventNameLookup records one lookup of names (NameLookup), EventHostCheck
// one check of hosts (HostCheck).
const (
	EventNameLookup = "dns_lookup"
	EventHostCheck  = "host_check"
)

// KindSiteRequest is the kind of a decision that asks the person for a site.
const KindSiteRequest = "site_request"

// The options of a site request. The default is always SiteRefuse: silence is
// never approval.
const (
	SiteRefuse = "refuse"
	SiteAllow  = "allow"
)

const (
	sitePrefix = "Site: "

	// How many fetches one session may have in hand, and how many results
	// are kept for a caller to collect, and for how long.
	maxInHand  = 40
	resultTime = 5 * time.Minute
)

// ErrNoWeb is returned where nothing here can fetch a page.
var ErrNoWeb = errors.New("store: web pages cannot be fetched here")

// webSettings are the web settings in a session's stored configuration.
func webSettings(configJSON string) (web.Settings, error) {
	var c struct {
		Web web.Settings `json:"web"`
	}
	if err := json.Unmarshal([]byte(cmp.Or(configJSON, "{}")), &c); err != nil {
		return web.Settings{}, fmt.Errorf("store: the session's settings: %w", err)
	}
	// They were checked when they were set; a name that is not one covers
	// nothing it should not.
	c.Web.Sites = slices.DeleteFunc(c.Web.Sites, func(h string) bool { return web.CheckSite(h) != nil })
	return c.Web, nil
}

// WebFetch is one request for a page, as recorded: an EventWebFetch.
type WebFetch struct {
	At     time.Time `json:"at"`
	Agent  string    `json:"agent"`
	RunID  string    `json:"run_id,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	URL    string    `json:"url"`
	// FinalURL is the last address asked, where redirects led.
	FinalURL string `json:"final_url,omitempty"`
	Status   int    `json:"status,omitempty"`
	Type     string `json:"type,omitempty"`
	Bytes    int    `json:"bytes"`
	Cut      bool   `json:"cut,omitempty"`
	// Refused is the rule that stopped it, Failed what went wrong; neither:
	// the site answered with Status.
	Refused string `json:"refused,omitempty"`
	Failed  string `json:"failed,omitempty"`
	// Outcome is what it showed of the host it ended at.
	Outcome web.Outcome `json:"outcome,omitempty"`
	// Sent: it went to the fetcher, so it counts against the session's limit.
	Sent bool  `json:"sent"`
	MS   int64 `json:"ms,omitempty"`
}

// SiteApproval is a site the person allowed during a session.
type SiteApproval struct {
	Site     string    `json:"site"`
	Decision string    `json:"decision"`
	By       string    `json:"by"`
	At       time.Time `json:"at"`
}

// WebUse is what a session may read of the web and has read.
type WebUse struct {
	Sites    []string       `json:"sites"`
	Approved []SiteApproval `json:"approved"`
	Max      int            `json:"max_fetches"`
	// Sent counts against Max: pages, and web.HostFetches for each host
	// checked. Every request for a page is one of Fetched (the site
	// answered), Refused and Failed.
	Sent    int `json:"sent"`
	Fetched int `json:"fetched"`
	Refused int `json:"refused"`
	Failed  int `json:"failed"`
	// Names is what was looked up, and Hosts what was checked.
	Names NameUse `json:"names"`
	Hosts HostUse `json:"hosts"`
	// Commands is what the team's commands may reach of the sites (proxy.go).
	Commands ConnectionUse `json:"commands"`
	// Closed are the hosts closed for failing (sitehealth.go), after
	// SiteFailures failures in a row; PerTask is how many requests a task may
	// make to one site.
	Closed       []SiteClosure `json:"closed"`
	SiteFailures int           `json:"site_failures"`
	PerTask      int           `json:"max_site_requests_per_task"`

	set    web.Settings
	record siteRecord
}

// All are the sites the team may read.
func (u WebUse) All() []string {
	out := slices.Clone(u.Sites)
	for _, a := range u.Approved {
		if !slices.Contains(out, a.Site) {
			out = append(out, a.Site)
		}
	}
	return out
}

// Any reports whether the session has web fetch, or had.
func (u WebUse) Any() bool {
	return len(u.Sites) > 0 || u.Sent+u.Refused+u.Names.Sent+u.Names.Refused+u.Hosts.Refused > 0 || u.Commands.Any()
}

// SessionWeb returns a session's sites and the counts of its fetches.
func (s *DB) SessionWeb(ctx context.Context, id string) (WebUse, error) {
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return WebUse{}, err
	}
	set, err := webSettings(sess.ConfigJSON)
	if err != nil {
		return WebUse{}, err
	}
	u := WebUse{Sites: set.Sites, Max: set.Most(), Names: NameUse{Max: set.Lookups()}, SiteFailures: set.Failures(), PerTask: set.PerTask(), set: set}
	bs, _, err := boxSettings(sess.ConfigJSON)
	if err != nil {
		return u, err
	}
	if u.Commands, err = connectionUse(ctx, s.db, id, bs, len(set.Sites) > 0); err != nil {
		return u, err
	}
	ds, err := queryDecisions(ctx, s.db, `WHERE session_id = ? AND kind = ? ORDER BY rowid`, id, KindSiteRequest)
	if err != nil {
		return u, err
	}
	for _, d := range approvals(ds) {
		u.Approved = append(u.Approved, SiteApproval{Site: d.Site(), Decision: d.ID, By: d.AnsweredBy, At: d.AnsweredAt})
	}
	if u.record, err = readSites(ctx, s.db, id, u.All()); err != nil {
		return u, err
	}
	u.Closed = u.record.closures()
	err = scan(ctx, s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(json_extract(data_json, '$.sent')), 0),
		COALESCE(SUM(json_extract(data_json, '$.refused') IS NOT NULL), 0), COALESCE(SUM(json_extract(data_json, '$.failed') IS NOT NULL), 0),
		COALESCE(SUM(json_extract(data_json, '$.refused') IS NULL AND json_extract(data_json, '$.failed') IS NULL), 0)
		FROM events WHERE session_id = ? AND type = ?`, id, EventWebFetch), &u.Sent, &u.Refused, &u.Failed, &u.Fetched)
	if err != nil {
		return u, err
	}
	if err := u.countProbes(ctx, s.db, id); err != nil {
		return u, err
	}
	u.Sent += u.Hosts.Fetches
	return u, nil
}

// WebFetches returns a session's fetches, oldest first, the newest limit of
// them (0: all).
func (s *DB) WebFetches(ctx context.Context, id string, limit int) ([]WebFetch, error) {
	return webEvents(ctx, s, id, EventWebFetch, limit, WebFetchOf)
}

// WebFetchOf reads an EventWebFetch.
func WebFetchOf(e Event) WebFetch {
	var f WebFetch
	json.Unmarshal([]byte(e.DataJSON), &f)
	f.At, f.Agent, f.RunID = e.At, e.Agent, e.RunID
	return f
}

// webDesk holds the fetches in hand. A fetch takes seconds and the caller
// may be a job whose requests are answered one at a time, so a fetch is
// started, and its result asked for until it is there.
type webDesk struct {
	owner  *DB // whose Close stops it
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	reader   web.Reader
	sessions map[string]*webSession

	closing sync.Mutex // held while hosts are closed (sitehealth.go)
}

type webSession struct {
	n        int            // the last fetch's number
	hand     int            // asked of the reader, not yet recorded
	fetches  int            // that those count as
	names    int            // that those look up
	tasks    map[string]int // in hand, by task and site
	results  map[string]*webResult
	refusals RefusalLog
}

type webResult struct {
	done bool
	got  any // a web.Page, []web.NameAnswer or []web.HostReport
}

// put keeps a result until it is collected, or for resultTime. w.mu is held.
func (w *webDesk) put(x *webSession, id string, got any) {
	r := &webResult{done: true, got: got}
	x.results[id] = r
	time.AfterFunc(resultTime, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if x.results[id] == r {
			delete(x.results, id)
		}
	})
}

func newWebDesk() *webDesk {
	ctx, cancel := context.WithCancel(context.Background())
	return &webDesk{ctx: ctx, cancel: cancel, sessions: map[string]*webSession{}}
}

func (w *webDesk) close() {
	w.cancel()
	w.wg.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, x := range w.sessions {
		x.refusals.Flush(ctx, w.owner)
	}
}

// UseWeb sets what fetches pages for StartWebFetch. Without it there is no
// web fetch.
func (s *DB) UseWeb(r web.Reader) {
	s.web.mu.Lock()
	defer s.web.mu.Unlock()
	s.web.reader, s.web.owner = r, s
}

// ShareWeb lets s, a read-only handle, return the results of the fetches
// started on db.
func (s *DB) ShareWeb(db *DB) { s.web = db.web }

// askWeb finds a session that may ask something of the web, with what it has
// used, and keeps others from asking until done is called.
func (s *DB) askWeb(ctx context.Context, sessionID string) (x *webSession, use WebUse, done func(), err error) {
	w := s.web
	if w.owner != s {
		return nil, use, nil, ErrNoWeb
	}
	sess, err := sessionOpen(ctx, s.db, sessionID)
	if err != nil {
		return nil, use, nil, err
	}
	w.mu.Lock()
	defer func() {
		if err != nil {
			w.mu.Unlock()
		}
	}()
	if w.reader == nil {
		return nil, use, nil, ErrNoWeb
	}
	if use, err = s.SessionWeb(ctx, sess.ID); err != nil {
		return nil, use, nil, err
	}
	x = w.sessions[sessionID]
	if x == nil {
		x = &webSession{results: map[string]*webResult{}, tasks: map[string]int{}}
		w.sessions[sessionID] = x
	}
	if x.hand >= maxInHand || len(x.results) >= 2*maxInHand {
		return nil, use, nil, fmt.Errorf("store: %d fetches of this session are in hand; wait for one to finish", x.hand)
	}
	return x, use, w.mu.Unlock, nil
}

func (x *webSession) id(kind string) string {
	x.n++
	return fmt.Sprintf("%s%d", kind, x.n)
}

// StartWebFetch asks for a page for an agent of a session (on a task, or
// ""), and returns the number to ask for the result with (WebFetchResult). A
// request that breaks a rule is not sent: its result says why. Either way it
// is recorded.
func (s *DB) StartWebFetch(ctx context.Context, sessionID, taskID, url string, a Actor) (string, error) {
	w := s.web
	x, use, done, err := s.askWeb(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer done()
	id := x.id("W")
	page := web.Page{URL: clipStr(strings.ToValidUTF8(url, ""), web.MaxURL)}
	sites, closed := use.All(), use.closedHosts()
	to, host, err := web.CheckURL(url, sites)
	site, spent := "", ""
	if err == nil {
		site = web.SiteOf(to.Hostname(), sites)
		spent = use.spent(taskID, to.Hostname(), sites, x.tasks[taskID+" "+site])
	}
	switch {
	case len(use.Sites) == 0:
		page.Refused = noSites
	case err != nil:
		page.Refused, page.Host = err.Error(), host
	case use.Sent+x.fetches >= use.Max:
		page.Refused = fmt.Sprintf("this session has used all of its %d page fetches", use.Max)
	case closed[to.Hostname()] != "":
		page.Refused = closed[to.Hostname()]
	case spent != "":
		page.Refused = spent
	}
	if page.Refused != "" {
		w.put(x, id, page)
		return id, s.recordFetch(ctx, x, sessionID, taskID, page, false, 0, a)
	}
	x.results[id] = &webResult{}
	x.hand++
	x.fetches++
	x.tasks[taskID+" "+site]++
	reader := w.reader
	w.wg.Go(func() {
		start := time.Now()
		fctx, cancel := context.WithTimeout(w.ctx, use.set.Longest()+10*time.Second)
		defer cancel()
		page, err := reader.Fetch(fctx, web.Request{URL: url, Sites: sites, Session: sessionID, Delay: use.set.Delay, Seconds: use.set.TimeoutSeconds, Closed: closed})
		if err != nil {
			page = web.Page{URL: url, Failed: strings.TrimPrefix(err.Error(), "store: ")}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		x.hand--
		x.fetches--
		x.tasks[taskID+" "+site]--
		// It is part of the session's record also when whoever asked is gone.
		rctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		s.recordFetch(rctx, x, sessionID, taskID, page, true, time.Since(start), a)
		w.put(x, id, page)
	})
	return id, nil
}

// recordFetch writes the event of a fetch, and with a refused one a Refusal.
func (s *DB) recordFetch(ctx context.Context, x *webSession, sessionID, taskID string, p web.Page, sent bool, took time.Duration, a Actor) error {
	f := WebFetch{TaskID: taskID, URL: p.URL, FinalURL: p.FinalURL, Status: p.Status, Type: p.Type, Bytes: p.Bytes, Cut: p.Cut,
		Refused: p.Refused, Failed: p.Failed, Outcome: p.Outcome(), Sent: sent, MS: took.Milliseconds()}
	if f.FinalURL == f.URL {
		f.FinalURL = ""
	}
	why := ""
	if p.Refused != "" {
		why = p.Refused + " (" + clipStr(p.URL, 200) + ")"
	}
	if err := s.recordWeb(ctx, x, sessionID, EventWebFetch, f, why, a); err != nil || !f.Outcome.Failure() {
		return err
	}
	return s.closeFailing(ctx, sessionID, taskID, []string{p.FinalHost()}, a)
}

// recordWeb writes the event typ of what was asked of the web, and, with why
// not "", a Refusal.
func (s *DB) recordWeb(ctx context.Context, x *webSession, sessionID, typ string, what any, why string, a Actor) error {
	b, err := json.Marshal(what)
	if err != nil {
		return err
	}
	var data map[string]any
	json.Unmarshal(b, &data)
	for _, k := range []string{"at", "agent", "run_id"} { // the event's own
		delete(data, k)
	}
	js, err := eventData(data)
	if err != nil {
		return err
	}
	if _, err := s.AppendEvent(ctx, Event{SessionID: sessionID, RunID: a.RunID, Agent: a.Agent, Type: typ, DataJSON: js}); err != nil {
		return err
	}
	if why == "" {
		return nil
	}
	goal := 0
	if l, err := s.SessionLife(ctx, sessionID); err == nil {
		goal = l.Goal
	}
	return x.refusals.Add(ctx, s, Refusal{At: time.Now(), Kind: RefusalJob, JobKind: "session runner", SessionID: sessionID, Goal: goal, RunID: a.RunID,
		Agent: a.Agent, Method: typ, Reason: why})
}

// WebFetchResult returns what came of a fetch, once done is true, and then
// forgets it. The error wraps ErrNotFound for one that is not known, or was
// left for too long.
func (s *DB) WebFetchResult(ctx context.Context, sessionID, id string) (p web.Page, done bool, err error) {
	return webResultOf[web.Page](s.web, sessionID, id, "W")
}

// webResultOf is the result of the kind given, once it is there.
func webResultOf[T any](w *webDesk, sessionID, id, kind string) (got T, done bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if x := w.sessions[sessionID]; x != nil && strings.HasPrefix(id, kind) {
		if r := x.results[id]; r != nil {
			if r.done {
				delete(x.results, id)
				got, _ = r.got.(T)
			}
			return got, r.done, nil
		}
	}
	return got, false, fmt.Errorf("%w: no fetch %q in this session", ErrNotFound, id)
}
