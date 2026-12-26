package serve

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// maxPageFetches is how many of a session's fetches its page lists, the
// newest; the counts are of all of them, and an export lists all.
const maxPageFetches = 200

// sessionWebJSON is what a session's team may read of the web and has read
// (the key "web" of a session's payload): null for a session that lists no
// sites and never asked for a page.
type sessionWebJSON struct {
	store.WebUse
	// Fetches are the newest maxPageFetches, oldest first.
	Fetches []store.WebFetch `json:"fetches"`
	// Truncated: there are older ones.
	Truncated bool `json:"truncated"`
	// Lookups and Checks are the calls of dns_lookup and host_check, listed
	// the same way.
	Lookups          []store.NameLookup `json:"lookups"`
	LookupsTruncated bool               `json:"lookups_truncated"`
	Checks           []store.HostCheck  `json:"checks"`
	ChecksTruncated  bool               `json:"checks_truncated"`
	// Connections are those the team's commands made, listed the same way.
	Connections          []store.WebConnection `json:"connections"`
	ConnectionsTruncated bool                  `json:"connections_truncated"`
}

func sessionWeb(ctx context.Context, db *store.DB, id string, limit int) (*sessionWebJSON, error) {
	u, err := db.SessionWeb(ctx, id)
	if err != nil || !u.Any() {
		return nil, err
	}
	if u.Sites == nil {
		u.Sites = []string{}
	}
	if u.Approved == nil {
		u.Approved = []store.SiteApproval{}
	}
	if u.Closed == nil {
		u.Closed = []store.SiteClosure{}
	}
	fs, err := db.WebFetches(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	ls, err := db.NameLookups(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	hs, err := db.HostChecks(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	names, hosts := 0, 0 // in those listed
	for _, l := range ls {
		names += len(l.Rows)
	}
	for _, c := range hs {
		hosts += len(c.Rows)
	}
	cs, err := db.WebConnections(ctx, id, limit)
	listed := 0
	for _, c := range cs {
		listed += max(c.More, 1)
	}
	return &sessionWebJSON{WebUse: u, Fetches: fs, Truncated: len(fs) < u.Fetched+u.Refused+u.Failed,
		Lookups: ls, LookupsTruncated: names < u.Names.Found+u.Names.Missing+u.Names.Refused+u.Names.Failed,
		Checks: hs, ChecksTruncated: hosts < u.Hosts.Answered+u.Hosts.Refused+u.Hosts.Failed,
		Connections: cs, ConnectionsTruncated: listed < u.Commands.All()}, err
}

// webEnv tells a chat that this server can fetch nothing (web.EnvOff).
func (s *Server) webEnv(spec LaunchSpec) LaunchSpec {
	if spec.Subcommand == "chat" && s.noWeb {
		spec.Env = append(slices.Clone(spec.Env), web.EnvOff+"=1")
	}
	return spec
}

// personsAnswer refuses an answer to a site request from a caller that says
// it is an agent: which websites a team may read is the person's to decide.
// Like every use of that header it is no control over a script that leaves
// it out (limits.go).
func personsAnswer(r *http.Request, d store.Decision) error {
	if d.Site() != "" && fromAgent(r) {
		return fmt.Errorf("whether the team may read %s is for the person to answer, not an agent", d.Site())
	}
	return nil
}

// handleSiteSeen records that the person has seen the first so many entries of
// a request for a website that they had answered, by running af board seen. An
// agent cannot say so for them.
func (s *Server) handleSiteSeen(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Entries int `json:"entries"`
	}
	if !decodeBody(w, r, &q) {
		return
	}
	id, did := r.PathValue("id"), r.PathValue("did")
	if !boardSessionID.MatchString(id) || !boardDecisionID.MatchString(did) {
		writeError(w, http.StatusBadRequest, "not a session id and a decision id")
		return
	}
	if fromAgent(r) {
		writeError(w, http.StatusForbidden, "what the person has seen is for them to say, not an agent")
		return
	}
	db, err := s.store()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot read the database: "+err.Error())
		return
	}
	d, err := db.GetDecision(r.Context(), id, did)
	switch {
	case err != nil:
		writeError(w, http.StatusNotFound, "no decision "+did+" in session "+id)
		return
	case q.Entries < 1 || q.Entries > len(d.Needs):
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%s has %d entries", did, len(d.Needs)))
		return
	}
	s.siteCommand(w, r, id, "seen", id, did, "--entries="+strconv.Itoa(q.Entries))
}

// handleSiteReopen opens a host that was closed to a session for failing, by
// running af board reopen-site (the viewer's handle is read-only). As with
// the answer to a site request, it is the person's to decide.
func (s *Server) handleSiteReopen(w http.ResponseWriter, r *http.Request) {
	var q struct{}
	if !decodeBody(w, r, &q) {
		return
	}
	id, host := r.PathValue("id"), r.PathValue("host")
	db, err := s.store()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot read the database: "+err.Error())
		return
	}
	if !boardSessionID.MatchString(id) || web.CheckSite(host) != nil {
		writeError(w, http.StatusBadRequest, "not a session id and the name of a host")
		return
	}
	if fromAgent(r) {
		writeError(w, http.StatusForbidden, "whether "+host+" is opened again is for the person to decide, not an agent")
		return
	}
	u, err := db.SessionWeb(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	}
	if !slices.ContainsFunc(u.Closed, func(c store.SiteClosure) bool { return c.Host == host }) {
		writeError(w, http.StatusConflict, host+" is not closed in this session")
		return
	}
	s.siteCommand(w, r, id, "reopen-site", id, host)
}

// siteCommand runs one af board command that writes what the person decided
// about a session's websites, and answers with what came of it.
func (s *Server) siteCommand(w http.ResponseWriter, r *http.Request, session, cmd string, args ...string) {
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board "+cmd)
		return
	}
	release, refusal := decideGate.acquire(session)
	if release == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": strings.ReplaceAll(refusal, "stop", "answer"), "code": "busy"})
		return
	}
	defer release()
	args = append(append([]string{"board", cmd}, args...), "--db="+s.path, "--by="+byOf(r))
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, args, scrubbedEnv())
	resp := map[string]any{"output": clipRunes(strings.TrimSpace(out), 4000)}
	if runErr != nil {
		code, why := commandFailure(out, runErr)
		resp["error"] = "af board " + cmd + " refused: " + why
		writeJSON(w, code, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
