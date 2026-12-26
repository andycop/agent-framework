package store

// Limits on how long a team keeps trying a website, enforced by the server
// whatever its agents do.
//
// A host that fails several times in a row is closed to the session: neither
// the fetcher nor the proxy sends it anything more, and whoever asks is told
// so at once. The person can open it again. And a task may make only so many
// requests to one site. Both are read from the events of the session's
// requests, so they hold across a restart and for every way there is to reach
// a site: web_fetch, host_check, and the connections of commands.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/web"
)

const (
	// EventSiteClosed records that a host was closed to the session
	// (SiteClosure), EventSiteReopened that the person opened it again.
	EventSiteClosed   = "site_closed"
	EventSiteReopened = "site_reopened"
)

// SiteClosure is a host closed to a session for failing.
type SiteClosure struct {
	Host     string `json:"host"`
	Failures int    `json:"failures"` // in a row
	// Since is when the first of them was, At when the host was closed.
	Since time.Time `json:"since"`
	At    time.Time `json:"at"`
	// TaskID is the task whose request was the last.
	TaskID string `json:"task_id,omitempty"`
}

// Text is the fact as agents are told it.
func (c SiteClosure) Text() string { return web.ClosedText(c.Host, c.Failures, c.Since) }

// TaskSite counts a task's requests to one site.
type TaskSite struct {
	TaskID string `json:"task_id"`
	Site   string `json:"site"`
	// Requests are the pages fetched, hosts checked and connections made;
	// Failed those that show the site failing. Unseen are the connections of
	// commands over https, of which only a missing connection shows.
	Requests int `json:"requests"`
	Failed   int `json:"failed"`
	Unseen   int `json:"unseen,omitempty"`

	connected int // the connections among Requests
}

// siteRecord is what a session's events say of the sites it asked.
type siteRecord struct {
	hosts map[string]*hostRecord
	tasks map[string]*TaskSite // by task and site, with a space between
}

type hostRecord struct {
	fails  int // in a row
	since  time.Time
	server bool // one of them was a server error, which a connection does not make up for
	closed *SiteClosure
}

func (h *hostRecord) add(o web.Outcome, at time.Time) {
	switch {
	case o.Failure():
		if h.fails == 0 {
			h.since, h.server = at, false
		}
		h.fails++
		h.server = h.server || o == web.OutcomeError
	case o == web.OutcomeOK, o == web.OutcomeConnected && !h.server:
		h.fails = 0
	}
}

func (r siteRecord) task(id, host string, sites []string) *TaskSite {
	site := web.SiteOf(host, sites)
	k := id + " " + site
	if r.tasks[k] == nil {
		r.tasks[k] = &TaskSite{TaskID: id, Site: site}
	}
	return r.tasks[k]
}

// used is how many requests a task has made to the site of a host.
func (r siteRecord) used(taskID, host string, sites []string) int {
	if t := r.tasks[taskID+" "+web.SiteOf(host, sites)]; t != nil {
		return t.Requests
	}
	return 0
}

func (r siteRecord) closures() (out []SiteClosure) {
	for _, h := range slices.Sorted(maps.Keys(r.hosts)) {
		if c := r.hosts[h].closed; c != nil {
			out = append(out, *c)
		}
	}
	return out
}

// readSites reads a session's requests in the order they ended.
func readSites(ctx context.Context, q querier, id string, sites []string) (siteRecord, error) {
	r := siteRecord{hosts: map[string]*hostRecord{}, tasks: map[string]*TaskSite{}}
	get := func(k string) string { return "COALESCE(json_extract(data_json, '$." + k + "'), '')" }
	rows, err := q.QueryContext(ctx, "SELECT type, at, "+get("task_id")+", "+get("host")+", "+get("url")+", "+get("final_url")+", "+get("port")+", "+get("outcome")+", "+get("hosts")+
		", COALESCE(json_extract(data_json, '$.sent'), 0), COALESCE(json_extract(data_json, '$.failures'), 0), "+get("since")+
		" FROM events WHERE session_id = ? AND type IN (?, ?, ?, ?, ?) ORDER BY seq", id, EventWebFetch, EventHostCheck, EventWebConnection, EventSiteClosed, EventSiteReopened)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	host := func(h string) *hostRecord {
		if r.hosts[h] == nil {
			r.hosts[h] = &hostRecord{}
		}
		return r.hosts[h]
	}
	for rows.Next() {
		var typ, at, task, h, url, final, port, outcome, hosts, since string
		var sent, failures int
		if err := scan(ctx, rows, &typ, &at, &task, &h, &url, &final, &port, &outcome, &hosts, &sent, &failures, &since); err != nil {
			return r, err
		}
		when, o := parseTS(at), web.Outcome(outcome)
		count := func(name string, o web.Outcome) *TaskSite {
			t := r.task(task, name, sites)
			t.Requests++
			if o.Failure() {
				t.Failed++
			}
			return t
		}
		switch typ {
		case EventWebFetch:
			if sent == 0 {
				continue
			}
			count(web.HostOf(url), o)
			if o != "" {
				host(web.Page{URL: url, FinalURL: final}.FinalHost()).add(o, when)
			}
		case EventHostCheck:
			var all map[string]web.Outcome
			json.Unmarshal([]byte(hosts), &all)
			for name, o := range all {
				count(name, o)
				if o != "" {
					host(name).add(o, when)
				}
			}
		case EventWebConnection:
			if sent == 0 {
				continue
			}
			t := count(h, o)
			t.connected++
			if o == web.OutcomeConnected && port != "80" {
				t.Unseen++
			}
			if o != "" {
				host(h).add(o, when)
			}
		case EventSiteClosed:
			host(h).closed = &SiteClosure{Host: h, Failures: failures, Since: parseTS(since), At: when, TaskID: task}
		case EventSiteReopened:
			*host(h) = hostRecord{}
		}
	}
	return r, rows.Err()
}

// closeFailing closes the hosts among those just asked that have failed as
// often in a row as the session allows, and tells the proxy.
func (s *DB) closeFailing(ctx context.Context, sessionID, taskID string, hosts []string, a Actor) error {
	if len(hosts) == 0 {
		return nil
	}
	s.web.closing.Lock()
	defer s.web.closing.Unlock()
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	set, err := webSettings(sess.ConfigJSON)
	if err != nil {
		return err
	}
	r, err := readSites(ctx, s.db, sessionID, set.Sites)
	if err != nil {
		return err
	}
	closed := false
	for _, h := range hosts {
		x := r.hosts[h]
		if x == nil || x.closed != nil || x.fails < set.Failures() {
			continue
		}
		data := map[string]any{"host": h, "failures": x.fails, "since": ts(x.since)}
		if taskID != "" {
			data["task_id"] = taskID
		}
		js, err := eventData(data)
		if err != nil {
			return err
		}
		if _, err := s.AppendEvent(ctx, Event{SessionID: sessionID, RunID: a.RunID, Agent: a.Agent, Type: EventSiteClosed, DataJSON: js}); err != nil {
			return err
		}
		closed = true
	}
	if closed {
		s.box.look()
	}
	return nil
}

// ReopenSite opens a host that was closed for failing, for by, a person: its
// failures are counted from nought again. The error wraps ErrNotFound for one
// that is not closed.
func (s *DB) ReopenSite(ctx context.Context, sessionID, host, by string, a Actor) error {
	host = web.Host(strings.TrimSpace(host))
	by, err := cleanText("who opens it", by, true, MaxDecisionBy)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, sessionID); err != nil {
			return err
		}
		r, err := readSites(ctx, q, sessionID, nil)
		if err != nil {
			return err
		}
		if x := r.hosts[host]; x == nil || x.closed == nil {
			return fmt.Errorf("%w: %s is not closed in this session", ErrNotFound, clipStr(host, 253))
		}
		return appendActorEvent(ctx, q, sessionID, a, EventSiteReopened, map[string]any{"host": host, "by": by})
	})
}

// SiteNote is a site the person was asked for.
type SiteNote struct {
	Site     string    `json:"site"`
	Decision string    `json:"decision"`
	At       time.Time `json:"at"` // asked, or refused
	// Note is what the person said when they refused it.
	Note string `json:"note,omitempty"`
	// Tasks is how many tasks need it.
	Tasks int `json:"tasks,omitempty"`
}

// SessionSites is where the sites of a session stand, for its agents.
type SessionSites struct {
	Allowed    []string      `json:"allowed"` // listed, and allowed since
	Refused    []SiteNote    `json:"refused,omitempty"`
	Unanswered []SiteNote    `json:"unanswered,omitempty"`
	Closed     []SiteClosure `json:"closed,omitempty"`
	// Tasks are the requests of tasks that have not ended, and PerTask how
	// many each may make to one site.
	Tasks   []TaskSite `json:"tasks,omitempty"`
	PerTask int        `json:"per_task,omitempty"`
}

// SessionSites returns where a session's sites stand.
func (s *DB) SessionSites(ctx context.Context, id string) (SessionSites, error) {
	var out SessionSites
	u, err := s.SessionWeb(ctx, id)
	if err != nil {
		return out, err
	}
	out.Allowed, out.Closed, out.PerTask = u.All(), u.Closed, u.PerTask
	ds, err := queryDecisions(ctx, s.db, `WHERE session_id = ? AND kind = ? ORDER BY rowid`, id, KindSiteRequest)
	if err != nil {
		return out, err
	}
	for _, d := range ds {
		if now, ok := requestFor(d.Site(), ds); !ok || now.ID != d.ID || web.Covered(d.Site(), out.Allowed) {
			continue // a later request, or a wider one, speaks for it
		}
		switch {
		case d.SiteRefused():
			out.Refused = append(out.Refused, SiteNote{Site: d.Site(), Decision: d.ID, At: d.AnsweredAt, Note: d.Note, Tasks: len(d.NeededBy())})
		case d.Answerable():
			out.Unanswered = append(out.Unanswered, SiteNote{Site: d.Site(), Decision: d.ID, At: d.CreatedAt, Tasks: len(d.NeededBy())})
		}
	}
	tasks, err := queryTasks(ctx, s.db, `WHERE session_id = ? AND status IN (?, ?, ?) ORDER BY rowid`, id, TaskOpen, TaskClaimed, TaskWaiting)
	if err != nil {
		return out, err
	}
	for _, t := range tasks {
		for _, k := range slices.Sorted(maps.Keys(u.record.tasks)) {
			if x := u.record.tasks[k]; x.TaskID == t.ID {
				out.Tasks = append(out.Tasks, *x)
			}
		}
	}
	return out, nil
}

// closedHosts are the hosts closed to the session, with what is said of each.
func (u WebUse) closedHosts() map[string]string {
	if len(u.Closed) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, c := range u.Closed {
		out[c.Host] = c.Text()
	}
	return out
}

// spent is why a task may not ask a host for anything more ("": it may);
// more is what it has in hand.
func (u WebUse) spent(taskID, host string, sites []string, more int) string {
	if taskID == "" || u.record.used(taskID, host, sites)+more < u.PerTask {
		return ""
	}
	return web.SpentText(web.SiteOf(host, sites), u.PerTask)
}
