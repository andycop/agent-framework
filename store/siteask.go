package store

// Asking the person for one more website (KindSiteRequest). A request has
// three parts: the site, why it is wanted and what points to it. Within a
// session a site is asked for once: whoever asks for it again, or for a name
// below it, is told at once how the request stands, and adds the need of its
// task to it. The person can change their answer whenever they like, and sees
// what was added since they gave it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/web"
)

// SiteAsk is what an agent gives to ask for a website.
type SiteAsk struct {
	Site string
	// Why is what it would do there, Evidence what points to the site (the
	// address of a page, or a lookup); each is one line.
	Why, Evidence string
}

const (
	// MaxSiteWhy and MaxSiteEvidence are their longest, in characters.
	MaxSiteWhy      = 160
	MaxSiteEvidence = 300
)

// MaxSiteNeeds is how many tasks may add their need to one request.
const MaxSiteNeeds = 20

// What came of asking for a site (SiteReply.State).
const (
	SiteAsked = "asked" // the person is asked now, and only then does the task wait
	SiteOpen  = "open"  // they were asked before, and can still answer in time
	// SiteUnanswered: they were asked, and did not answer in time. They
	// still can.
	SiteUnanswered = "unanswered"
	SiteRefused    = "refused" // they refused it
	SiteAllowed    = "allowed" // the team may read it already
)

// What became of the need of who asked for a site again (SiteReply.Need).
const (
	NeedAdded = "added" // it is with the request now
	NeedHeld  = "held"  // that task's need was there before
	NeedFull  = "full"  // the request has all it can take
)

// SiteReply is what came of asking for a site. Decision is the request it is
// about, its own or the earlier one; none for a site in the settings.
type SiteReply struct {
	State    string
	Need     string // of a request that was there before, not one allowed
	Decision Decision
}

// Waits reports whether the task of who asked waits for the person.
func (r SiteReply) Waits() bool { return r.State == SiteAsked }

// SiteNeed is one more task that needs the site of a request: at most one for
// each task, ever, whichever worker has it. The task that asked first has its
// own in the request itself.
type SiteNeed struct {
	Agent    string    `json:"agent"`
	TaskID   string    `json:"task_id,omitempty"` // none for the planner
	RunID    string    `json:"run_id,omitempty"`
	At       time.Time `json:"at"`
	Why      string    `json:"why"`
	Evidence string    `json:"evidence"`
}

// SiteAnswer is one answer of the person's to a request for a website.
type SiteAnswer struct {
	Answer string    `json:"answer"`
	By     string    `json:"by"`
	Note   string    `json:"note,omitempty"`
	At     time.Time `json:"at"`
}

// Site is the site a decision of kind KindSiteRequest asks for, "" for any
// other. AskSite wrote it; AskDecision does not take the kind.
func (d Decision) Site() string {
	if d.Kind != KindSiteRequest {
		return ""
	}
	first, _, _ := strings.Cut(d.Context, "\n")
	site, _ := strings.CutPrefix(first, sitePrefix)
	return site
}

// SiteReason is the one reason a request made before schema version 14 gave
// in place of Why and Evidence; "" for a later one.
func (d Decision) SiteReason() string {
	if d.Site() == "" || d.Why != "" {
		return ""
	}
	_, rest, _ := strings.Cut(d.Context, "\n")
	return strings.TrimPrefix(rest, "Reason: ")
}

// SiteApproved reports whether the decision gives the session a site: the
// person answered it so, and has not taken that back. A default never does.
func (d Decision) SiteApproved() bool {
	return d.Site() != "" && d.Status == DecisionAnswered && d.Answer == SiteAllow
}

// SiteRefused reports whether the person refused the site it asks for.
func (d Decision) SiteRefused() bool {
	return d.Site() != "" && d.Status == DecisionAnswered && d.Answer == SiteRefuse
}

// Changeable reports whether the person can give a request for a website
// another answer than the one it has, or one now that nobody waits for it.
// They always can, also once the session has ended: it holds for the goals
// that run after it.
func (d Decision) Changeable() bool { return d.Site() != "" && d.Status != DecisionPending }

// Changed reports whether the person has given another answer since their first.
func (d Decision) Changed() bool { return len(d.Answers) > 1 }

// NewNeeds is how many of the needs came after the person's last answer and
// have not been seen by them since. A request without an answer has none: it
// is put to them as it is.
func (d Decision) NewNeeds() int {
	if d.Site() == "" || d.Status != DecisionAnswered {
		return 0
	}
	return max(len(d.Needs)-d.NeedsSeen, 0)
}

// NeededBy are the tasks that need the site, the one that asked first.
func (d Decision) NeededBy() (tasks []string) {
	if d.TaskID != "" {
		tasks = append(tasks, d.TaskID)
	}
	for _, n := range d.Needs {
		if n.TaskID != "" {
			tasks = append(tasks, n.TaskID)
		}
	}
	return tasks
}

// Concerns reports whether the decision is about a task: asked for it, or
// needed by it.
func (d Decision) Concerns(taskID string) bool {
	return taskID != "" && (d.TaskID == taskID || slices.ContainsFunc(d.Needs, func(n SiteNeed) bool { return n.TaskID == taskID }))
}

// WantedBy reports whether an agent asked for it, or added its need.
func (d Decision) WantedBy(agent string) bool {
	return d.AskedBy == agent || slices.ContainsFunc(d.Needs, func(n SiteNeed) bool { return n.Agent == agent })
}

// newestFor is the request that speaks for a site itself: of several (from
// before a site was asked for once), the one last asked or answered.
func newestFor(site string, ds []Decision) (best Decision, ok bool) {
	last := func(d Decision) time.Time {
		if d.AnsweredAt.After(d.CreatedAt) {
			return d.AnsweredAt
		}
		return d.CreatedAt
	}
	for _, d := range ds {
		if d.Site() == site && d.Status != DecisionCancelled && !(ok && last(d).Before(last(best))) {
			best, ok = d, true
		}
	}
	return best, ok
}

// approvals are the requests that give a session their site, as the person's
// answers stand.
func approvals(ds []Decision) (out []Decision) {
	for _, d := range ds {
		if now, ok := newestFor(d.Site(), ds); ok && now.ID == d.ID && d.SiteApproved() {
			out = append(out, d)
		}
	}
	return out
}

// ApprovedSites are the sites allowed by the decisions of a session.
func ApprovedSites(ds []Decision) (out []string) {
	for _, d := range approvals(ds) {
		out = append(out, d.Site())
	}
	return out
}

// requestFor is the request that already speaks for a site: of those for it
// or for a site above it the nearest.
func requestFor(site string, ds []Decision) (best Decision, ok bool) {
	for _, d := range ds {
		s := d.Site()
		if s == "" || !web.Covered(site, []string{s}) || len(s) <= len(best.Site()) {
			continue
		}
		if now, found := newestFor(s, ds); found {
			best, ok = now, true
		}
	}
	return best, ok
}

func (r SiteAsk) clean() (SiteAsk, error) {
	r.Site = web.Host(strings.TrimSpace(r.Site))
	if err := web.CheckSite(r.Site); err != nil {
		return r, err
	}
	part := func(name, what, text string, most int) (string, error) {
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			return "", fmt.Errorf("store: %s is required: %s", name, what)
		}
		return cleanText(name, text, true, most)
	}
	var err error
	if r.Why, err = part("why", "one short line, what you will do with the site", r.Why, MaxSiteWhy); err != nil {
		return r, err
	}
	r.Evidence, err = part("evidence", "what points to this site, such as the address of a page or a lookup that names it", r.Evidence, MaxSiteEvidence)
	return r, err
}

// AskSite asks the person for a website the session does not list. Of d it
// uses the session, the task, the run and WaitUntil, as AskDecision does with
// worker; the question, the options and the default are set here, so that the
// site the person reads is the one their answer allows.
//
// Only the first request for a site, in a session with web fetch, is put to
// the person. A later one adds the need of its task to that request, once, and
// waits for nothing: the reply says how the request stands (SiteReply).
func (s *DB) AskSite(ctx context.Context, d Decision, ask SiteAsk, worker string, a Actor) (SiteReply, error) {
	ask, err := ask.clean()
	if err != nil {
		return SiteReply{}, err
	}
	who, of := cmp.Or(a.Agent, "an agent"), ""
	if d.TaskID != "" {
		t, err := s.GetTask(ctx, d.SessionID, d.TaskID)
		if err != nil {
			return SiteReply{}, err
		}
		of = fmt.Sprintf(" for task %s (%s)", t.ID, clipStr(strings.Join(strings.Fields(t.Title), " "), 200))
	}
	d.Kind, d.FailOption = KindSiteRequest, ""
	d.Options, d.Default = []string{SiteRefuse, SiteAllow}, SiteRefuse
	d.Why, d.Evidence = ask.Why, ask.Evidence
	d.Question = fmt.Sprintf("Allow the website %s, with its subdomains, for the rest of this session?\nWhy: %s\nEvidence: %s\nAsked by %s%s.", ask.Site, ask.Why, ask.Evidence, who, of)
	d.Context = sitePrefix + ask.Site
	reply := SiteReply{State: SiteAsked}
	asked, err := s.askDecision(ctx, d, worker, a, func(q execQuerier, sess Session) (bool, error) {
		set, err := webSettings(sess.ConfigJSON)
		if err != nil {
			return false, err
		}
		if len(set.Sites) == 0 {
			return false, errors.New("store: this session lists no sites, so its team reads no websites")
		}
		if web.Covered(ask.Site, set.Sites) {
			reply.State = SiteAllowed
			return true, nil
		}
		ds, err := queryDecisions(ctx, q, `WHERE session_id = ? AND kind = ? ORDER BY rowid`, d.SessionID, KindSiteRequest)
		if err != nil {
			return false, err
		}
		for _, x := range approvals(ds) {
			if web.Covered(ask.Site, []string{x.Site()}) {
				reply.State, reply.Decision = SiteAllowed, x
				return true, nil
			}
		}
		x, ok := requestFor(ask.Site, ds)
		if !ok {
			return false, nil
		}
		reply.Decision = x
		reply.State = map[string]string{DecisionPending: SiteOpen, DecisionDefaulted: SiteUnanswered, DecisionAnswered: SiteRefused}[x.Status]
		reply.Need, err = addNeed(ctx, q, x, d.TaskID, ask, a)
		return true, err
	})
	switch {
	case err != nil:
		return SiteReply{}, err
	case reply.State == SiteAsked:
		reply.Decision = asked
	case reply.Need != "":
		reply.Decision, err = s.GetDecision(ctx, d.SessionID, reply.Decision.ID)
	}
	return reply, err
}

// addNeed records that one more task needs the site of a request, unless it
// has said so already. Of agents without a task each counts as one.
func addNeed(ctx context.Context, q execQuerier, d Decision, taskID string, ask SiteAsk, a Actor) (string, error) {
	if taskID != "" && d.Concerns(taskID) || taskID == "" && (d.TaskID == "" && d.AskedBy == a.Agent ||
		slices.ContainsFunc(d.Needs, func(n SiteNeed) bool { return n.TaskID == "" && n.Agent == a.Agent })) {
		return NeedHeld, nil
	}
	if len(d.Needs) >= MaxSiteNeeds {
		return NeedFull, nil
	}
	data := map[string]any{"decision_id": d.ID, "site": d.Site(), "agent": a.Agent, "why": ask.Why, "evidence": ask.Evidence}
	if taskID != "" {
		data["task_id"] = taskID
	}
	return NeedAdded, appendActorEvent(ctx, q, d.SessionID, a, EventSiteNeeded, data)
}

// SeeSiteNeeds records that by, a person, has seen the first n needs of a
// request they had answered (NewNeeds), also once the session has ended.
func (s *DB) SeeSiteNeeds(ctx context.Context, sessionID, id string, n int, by string, a Actor) (Decision, error) {
	by, err := cleanText("who has seen it", by, true, MaxDecisionBy)
	if err != nil {
		return Decision{}, err
	}
	err = s.writeTx(ctx, func(q execQuerier) error {
		d, err := getDecision(ctx, q, sessionID, id)
		if err != nil {
			return err
		}
		if n < 1 || n > len(d.Needs) {
			return fmt.Errorf("store: %s has %d further needs, not %d", d.ID, len(d.Needs), n)
		}
		if d.NewNeeds() == 0 || n <= d.NeedsSeen {
			return nil
		}
		return appendActorEvent(ctx, q, sessionID, a, EventSiteSeen, map[string]any{"decision_id": d.ID, "site": d.Site(), "needs": n, "by": by})
	})
	if err != nil {
		return Decision{}, err
	}
	return s.GetDecision(ctx, sessionID, id)
}

// SiteUpdate is a request the person has answered, and which more tasks have
// needed since.
type SiteUpdate struct {
	Decision string `json:"decision"`
	Site     string `json:"site"`
	Tasks    int    `json:"tasks"` // that need it, in all
	New      int    `json:"new"`   // needs they have not seen
}

// SiteUpdatesOf are those among the decisions of a session.
func SiteUpdatesOf(ds []Decision) []SiteUpdate {
	out := []SiteUpdate{}
	for _, d := range ds {
		if n := d.NewNeeds(); n > 0 {
			out = append(out, SiteUpdate{Decision: d.ID, Site: d.Site(), Tasks: len(d.NeededBy()), New: n})
		}
	}
	return out
}

// SiteUpdates returns them for every session that has any, whether it runs or
// has ended. Nobody waits for the person there.
func (s *DB) SiteUpdates(ctx context.Context) (map[string][]SiteUpdate, error) {
	ds, err := queryDecisions(ctx, s.db, `WHERE kind = ?1 AND status = ?2 AND EXISTS (SELECT 1 FROM events e WHERE e.session_id = board_decisions.session_id
		AND e.type = ?3 AND json_extract(e.data_json, '$.decision_id') = board_decisions.id) ORDER BY session_id, rowid`, KindSiteRequest, DecisionAnswered, EventSiteNeeded)
	if err != nil {
		return nil, err
	}
	out := map[string][]SiteUpdate{}
	for _, d := range ds {
		if u := SiteUpdatesOf([]Decision{d}); len(u) > 0 {
			out[d.SessionID] = append(out[d.SessionID], u...)
		}
	}
	return out, nil
}

// siteEvents adds to the site requests among ds what only the events say: the
// needs added to them, the person's answers, and which needs they have seen.
func siteEvents(ctx context.Context, q querier, ds []Decision) error {
	at := map[string]*Decision{}
	for i := range ds {
		if ds[i].Site() != "" {
			at[ds[i].SessionID+" "+ds[i].ID] = &ds[i]
		}
	}
	done := map[string]bool{}
	for i := range ds {
		id := ds[i].SessionID
		if ds[i].Site() == "" || done[id] {
			continue
		}
		done[id] = true
		evs, err := queryEvents(ctx, q, `WHERE session_id = ? AND type IN (?, ?, ?) ORDER BY seq`, id, EventSiteNeeded, EventSiteSeen, EventDecisionAnswered)
		if err != nil {
			return err
		}
		for _, e := range evs {
			var x struct {
				SiteNeed
				Decision string `json:"decision_id"`
				Answer   string `json:"answer"`
				By       string `json:"by"`
				Note     string `json:"note"`
				Before   string `json:"note_before"`
				Seen     int    `json:"needs"`
			}
			json.Unmarshal([]byte(e.DataJSON), &x)
			d := at[id+" "+x.Decision]
			switch {
			case d == nil:
			case e.Type == EventSiteNeeded:
				x.At, x.RunID = e.At, e.RunID
				x.Agent = cmp.Or(x.Agent, e.Agent)
				d.Needs = append(d.Needs, x.SiteNeed)
			case e.Type == EventSiteSeen:
				d.NeedsSeen = max(d.NeedsSeen, min(x.Seen, len(d.Needs)))
			default:
				if n := len(d.Answers); n > 0 && x.Before != "" {
					d.Answers[n-1].Note = x.Before
				}
				d.Answers = append(d.Answers, SiteAnswer{Answer: x.Answer, By: x.By, Note: x.Note, At: e.At})
				d.NeedsSeen = len(d.Needs) // they had them before them when they answered
			}
		}
	}
	return nil
}
