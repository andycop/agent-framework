package board

// What each task did, counted from a session's events, so that every reader of
// the record counts alike.

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// ProgressEvents are the events TaskProgressOf reads.
var ProgressEvents = []string{store.EventWebFetch, store.EventNameLookup, store.EventHostCheck, store.EventCommand, store.EventWebConnection,
	store.EventTaskClaimed, store.EventTaskWaiting, store.EventTaskReopened, store.EventTaskCompleted, store.EventTaskAutoCompleted,
	store.EventTaskDropped, store.EventTaskInvalidated}

// TaskProgress is what the workers did on one task.
type TaskProgress struct {
	Pages       PageCounts       `json:"pages"`
	Names       NameCounts       `json:"names"`
	Hosts       HostCounts       `json:"hosts"`
	Commands    CommandCounts    `json:"commands"`
	Connections ConnectionCounts `json:"connections"`
	Sites       []SiteCounts     `json:"sites"`
	Findings    int              `json:"findings"`
	Decisions   []TaskDecision   `json:"decisions"`
	// Claims is how often a worker took it, Handovers how often another one
	// than before.
	Claims    int      `json:"claims"`
	Handovers int      `json:"handovers"`
	Workers   []string `json:"workers"`
	// WaitedMS is how long it was paused for an answer, since WaitingSince if
	// it still is.
	WaitedMS     int64     `json:"waited_ms"`
	WaitingSince time.Time `json:"-"`

	last  string // the worker who took it last
	sites map[string]*SiteCounts
	conns map[string]*HostConnections
}

// PageCounts are the pages asked for; Read is any answer of the site.
type PageCounts struct {
	Asked   int   `json:"asked"`
	Read    int   `json:"read"`
	Refused int   `json:"refused"`
	Failed  int   `json:"failed"`
	Bytes   int64 `json:"bytes"`
}

// NameCounts are the names looked up.
type NameCounts struct {
	LookedUp int `json:"looked_up"`
	Found    int `json:"found"`
	Missing  int `json:"missing"`
	Refused  int `json:"refused"`
	Failed   int `json:"failed"`
}

// HostCounts are the hosts checked.
type HostCounts struct {
	Checked  int `json:"checked"`
	Answered int `json:"answered"`
	Refused  int `json:"refused"`
	Failed   int `json:"failed"`
}

// CommandCounts are the commands; each is one of OK, Nonzero, TimedOut,
// Refused and Failed (which the box could not run).
type CommandCounts struct {
	Run      int   `json:"run"`
	OK       int   `json:"ok"`
	Nonzero  int   `json:"nonzero"`
	TimedOut int   `json:"timed_out"`
	Refused  int   `json:"refused"`
	Failed   int   `json:"failed"`
	MS       int64 `json:"ms"`
}

// ConnectionCounts are the connections made from inside commands.
type ConnectionCounts struct {
	Made    int                `json:"made"`
	Refused int                `json:"refused"`
	Failed  int                `json:"failed"`
	Up      int64              `json:"bytes_up"`
	Down    int64              `json:"bytes_down"`
	Hosts   []*HostConnections `json:"hosts"`
}

// HostConnections are those to one host. What a site answered is known of
// plain http only: the rest are in StatusUnknown.
type HostConnections struct {
	Host          string         `json:"host"`
	Made          int            `json:"made"`
	Refused       int            `json:"refused"`
	Failed        int            `json:"failed"`
	Up            int64          `json:"bytes_up"`
	Down          int64          `json:"bytes_down"`
	MS            int64          `json:"ms"`
	Statuses      map[string]int `json:"statuses"`
	StatusUnknown int            `json:"status_unknown"`
}

// SiteCounts is what was asked of one website.
type SiteCounts struct {
	Site        string `json:"site"`
	Pages       int    `json:"pages"`
	Names       int    `json:"names"`
	Hosts       int    `json:"hosts"`
	Connections int    `json:"connections"`
	Refused     int    `json:"refused"`
	Failed      int    `json:"failed"`
}

// TaskDecision is a decision that concerns a task.
type TaskDecision struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Answer string `json:"answer"`
	// Raised: the task raised it, and did not add its need to another's.
	Raised bool `json:"raised"`
}

func (p *TaskProgress) site(name string) *SiteCounts {
	if p.sites[name] == nil {
		p.sites[name] = &SiteCounts{Site: name}
	}
	return p.sites[name]
}

func (p *TaskProgress) conn(host string) *HostConnections {
	if p.conns[host] == nil {
		p.conns[host] = &HostConnections{Host: host, Statuses: map[string]int{}}
	}
	return p.conns[host]
}

// TaskProgressOf counts what was done on each task of a board but the carried
// ones, whose events are in another session. evs are the session's events of
// ProgressEvents, oldest first; sites the websites it lists or was allowed.
func TaskProgressOf(st store.BoardState, evs []store.Event, sites []string, now time.Time) map[string]*TaskProgress {
	all := map[string]*TaskProgress{}
	for _, t := range st.Tasks {
		if !t.Carried() {
			all[t.ID] = &TaskProgress{Decisions: []TaskDecision{}, Workers: []string{}, sites: map[string]*SiteCounts{}, conns: map[string]*HostConnections{}}
		}
	}
	for _, f := range st.Findings {
		if p := all[f.TaskID]; p != nil && !f.Carried() {
			p.Findings++
		}
	}
	for _, d := range st.Decisions {
		if p := all[d.TaskID]; p != nil {
			p.Decisions = append(p.Decisions, TaskDecision{d.ID, d.Status, d.Answer, true})
		}
		for _, n := range d.Needs {
			if p := all[n.TaskID]; p != nil && n.TaskID != d.TaskID {
				p.Decisions = append(p.Decisions, TaskDecision{d.ID, d.Status, d.Answer, false})
			}
		}
	}
	runs := map[string]string{} // run -> the task it took
	for _, e := range evs {
		var d struct {
			Task   string `json:"task_id"`
			Worker string `json:"worker"`
		}
		json.Unmarshal([]byte(e.DataJSON), &d)
		if e.Type == store.EventTaskClaimed && e.RunID != "" {
			runs[e.RunID] = d.Task
		}
		p := all[cmp.Or(d.Task, runs[e.RunID])]
		if p == nil {
			continue
		}
		switch e.Type {
		case store.EventTaskClaimed:
			who := cmp.Or(d.Worker, e.Agent)
			if p.Claims++; p.last != "" && p.last != who {
				p.Handovers++
			}
			if p.last = who; !slices.Contains(p.Workers, who) {
				p.Workers = append(p.Workers, who)
			}
		case store.EventTaskWaiting:
			p.WaitingSince = e.At
		case store.EventTaskReopened, store.EventTaskCompleted, store.EventTaskAutoCompleted, store.EventTaskDropped, store.EventTaskInvalidated:
			if !p.WaitingSince.IsZero() {
				p.WaitedMS += e.At.Sub(p.WaitingSince).Milliseconds()
				p.WaitingSince = time.Time{}
			}
		default:
			p.count(e, sites)
		}
	}
	for _, p := range all {
		if !p.WaitingSince.IsZero() {
			p.WaitedMS += now.Sub(p.WaitingSince).Milliseconds()
		}
		p.Connections.Hosts = []*HostConnections{}
		for _, h := range p.conns {
			p.Connections.Hosts = append(p.Connections.Hosts, h)
		}
		slices.SortFunc(p.Connections.Hosts, func(a, b *HostConnections) int { return cmp.Or(b.Made-a.Made, cmp.Compare(a.Host, b.Host)) })
		p.Sites = []SiteCounts{}
		for _, s := range p.sites {
			p.Sites = append(p.Sites, *s)
		}
		slices.SortFunc(p.Sites, func(a, b SiteCounts) int {
			return cmp.Or(b.Pages+b.Names+b.Hosts+b.Connections-a.Pages-a.Names-a.Hosts-a.Connections, cmp.Compare(a.Site, b.Site))
		})
	}
	return all
}

// count adds one thing asked of the web or of the box.
func (p *TaskProgress) count(e store.Event, sites []string) {
	data := []byte(e.DataJSON)
	switch e.Type {
	case store.EventWebFetch:
		f := store.WebFetchOf(e)
		p.Pages.Asked++
		p.Pages.Bytes += int64(f.Bytes)
		s := p.site(web.SiteOf(web.HostOf(f.URL), sites))
		s.Pages++
		switch {
		case f.Refused != "":
			p.Pages.Refused++
			s.Refused++
		case f.Failed != "":
			p.Pages.Failed++
			s.Failed++
		default:
			p.Pages.Read++
		}
	case store.EventNameLookup:
		var l store.NameLookup
		json.Unmarshal(data, &l)
		p.Names.LookedUp += l.Found + l.Missing + l.Refused + l.Failed
		p.Names.Found += l.Found
		p.Names.Missing += l.Missing
		p.Names.Refused += l.Refused
		p.Names.Failed += l.Failed
		for _, row := range l.Rows {
			if name, _, ok := strings.Cut(row, ": "); ok && web.Covered(name, sites) {
				p.site(web.SiteOf(name, sites)).Names++
			}
		}
	case store.EventHostCheck:
		var c store.HostCheck
		json.Unmarshal(data, &c)
		p.Hosts.Checked += c.Answered + c.Refused + c.Failed
		p.Hosts.Answered += c.Answered
		p.Hosts.Refused += c.Refused
		p.Hosts.Failed += c.Failed
		for _, row := range c.Rows {
			if name, _, ok := strings.Cut(row, ": "); ok {
				s := p.site(web.SiteOf(name, sites))
				if s.Hosts++; c.Hosts[web.Host(name)] == web.OutcomeDown {
					s.Failed++
				}
			}
		}
	case store.EventCommand:
		var c struct {
			Exit     int    `json:"exit_code"`
			MS       int64  `json:"ms"`
			TimedOut bool   `json:"timed_out"`
			Refused  string `json:"refused"`
			Failed   string `json:"failed"`
		}
		json.Unmarshal(data, &c)
		n := &p.Commands
		n.Run++
		n.MS += c.MS
		switch {
		case c.Refused != "":
			n.Refused++
		case c.Failed != "":
			n.Failed++
		case c.TimedOut:
			n.TimedOut++
		case c.Exit != 0:
			n.Nonzero++
		default:
			n.OK++
		}
	case store.EventWebConnection:
		var c store.WebConnection
		json.Unmarshal(data, &c)
		all, h, s := &p.Connections, p.conn(cmp.Or(web.Host(c.Host), c.Host)), p.site(web.SiteOf(c.Host, sites))
		many := max(c.More, 1)
		s.Connections += many
		h.MS += c.MS
		h.Up, h.Down = h.Up+c.Up, h.Down+c.Down
		all.Up, all.Down = all.Up+c.Up, all.Down+c.Down
		switch {
		case c.Refused != "" || c.More > 0:
			all.Refused += many
			h.Refused += many
			s.Refused += many
		case c.Failed != "":
			all.Failed++
			h.Failed++
			s.Failed++
		default:
			all.Made++
			if h.Made++; c.Status > 0 {
				h.Statuses[strconv.Itoa(c.Status)]++
			} else {
				h.StatusUnknown++
			}
		}
	}
}
