package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/store"
)

// The record of what was refused (store.Refusal), for the person only. The
// jobs' requests are recorded where they are refused (package jobstore).
// This is the other half: a request to the viewer that said it came from an
// agent and was answered 403, whatever route refused it.
//
//	GET /api/board/sessions/{id}/refusals   a session's, newest first
//
// A caller that says it is an agent is not shown any of it, nor told that it
// exists.

func init() {
	addRoutes(route{"GET /api/board/sessions/{id}/refusals", (*Server).handleSessionRefusals})
}

const (
	// maxRefusingAgents is how many agent names have a log of their own. A
	// name is whatever the caller says it is, so the rest share one.
	maxRefusingAgents = 50
	refusalWrite      = 5 * time.Second
	refusalListMax    = 500
)

// refusalLogs are the logs of the requests to the viewer, by agent name.
type refusalLogs struct {
	mu   sync.Mutex
	logs map[string]*store.RefusalLog
}

func (l *refusalLogs) of(agent string) *store.RefusalLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logs == nil {
		l.logs = map[string]*store.RefusalLog{}
	}
	if l.logs[agent] == nil {
		if len(l.logs) >= maxRefusingAgents {
			agent = ""
		}
		if l.logs[agent] == nil {
			l.logs[agent] = &store.RefusalLog{}
		}
	}
	return l.logs[agent]
}

// refusalWriter keeps the start of a 403 answer.
type refusalWriter struct {
	http.ResponseWriter
	refused bool
	body    bytes.Buffer
}

func (w *refusalWriter) WriteHeader(status int) {
	w.refused = status == http.StatusForbidden
	w.ResponseWriter.WriteHeader(status)
}

func (w *refusalWriter) Write(b []byte) (int, error) {
	if w.refused && w.body.Len() < 8<<10 {
		w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// recorded serves a request, and records it if it says it comes from an
// agent and is refused.
func (s *Server) recorded(pattern string, w http.ResponseWriter, r *http.Request, serve func(w http.ResponseWriter, r *http.Request)) {
	if !s.write || !fromAgent(r) {
		serve(w, r)
		return
	}
	rw := &refusalWriter{ResponseWriter: w}
	serve(rw, r)
	if !rw.refused {
		return
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	json.Unmarshal(rw.body.Bytes(), &body)
	_, agent := actorOf(r)
	x := store.Refusal{At: time.Now(), Kind: store.RefusalHTTP, Agent: cmpOr(agent, "unnamed"), Method: pattern, Reason: cmpOr(body.Error, body.Code)}
	ctx, cancel := context.WithTimeout(store.Unmetered(context.WithoutCancel(r.Context())), refusalWrite)
	defer cancel()
	if err := s.recordRefusal(ctx, r.PathValue("id"), x); err != nil {
		s.logf("refused agent %s: %s: %s (not recorded: %v)", x.Agent, x.Method, clipRunes(x.Reason, 300), err)
	}
}

func (s *Server) recordRefusal(ctx context.Context, session string, x store.Refusal) error {
	db, err := s.writer()
	if err != nil {
		return err
	}
	if strings.Contains(x.Method, " /api/board/sessions/{id}") {
		if b, err := db.GetSession(ctx, session); err == nil {
			x.SessionID = b.ID
		}
	}
	return s.refusals.of(x.Agent).Add(ctx, db, x)
}

// writer is the server's own read-write handle on the database, once there
// is a database this program can read. It is the jobs' (jobStores).
func (s *Server) writer() (*store.DB, error) {
	if s.launcher == nil {
		return nil, errors.New("no launcher")
	}
	if _, err := s.store(); err != nil {
		return nil, err
	}
	s.launcher.mu.Lock()
	stores := s.launcher.stores
	s.launcher.mu.Unlock()
	if stores == nil {
		return nil, errors.New("the jobs open the database themselves on this platform")
	}
	stores.mu.Lock()
	defer stores.mu.Unlock()
	if err := stores.openLocked(); err != nil {
		return nil, err
	}
	return stores.db, nil
}

// flushRefusals writes the counts not yet written, before the server stops.
func (s *Server) flushRefusals() {
	s.refusals.mu.Lock()
	defer s.refusals.mu.Unlock()
	if len(s.refusals.logs) == 0 {
		return
	}
	db, err := s.writer()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), refusalWrite)
	defer cancel()
	for _, l := range s.refusals.logs {
		l.Flush(ctx, db)
	}
}

// refusalJSON is one refusal as the person sees it. Count is above 1 for the
// row that stands for the ones past the limit.
type refusalJSON struct {
	At      string `json:"at"`
	Kind    string `json:"kind"`
	Job     string `json:"job,omitempty"`
	JobKind string `json:"job_kind,omitempty"`
	Session string `json:"session,omitempty"`
	Goal    int    `json:"goal,omitempty"`
	Run     string `json:"run,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Method  string `json:"method,omitempty"`
	Reason  string `json:"reason"`
	Count   int    `json:"count"`
}

func refusalsJSON(rs []store.Refusal) []refusalJSON {
	out := []refusalJSON{}
	for _, r := range rs {
		out = append(out, refusalJSON{At: timeJSON(r.At), Kind: r.Kind, Job: r.Job, JobKind: r.JobKind, Session: r.SessionID, Goal: r.Goal, Run: r.RunID,
			Agent: r.Agent, Method: r.Method, Reason: r.Reason, Count: r.Count})
	}
	return out
}

// sessionRefusals is each session's count for what answers r: nil for a
// caller that says it is an agent.
func sessionRefusals(r *http.Request, db *store.DB) (func(session string) *int, error) {
	if fromAgent(r) {
		return func(string) *int { return nil }, nil
	}
	n, err := db.SessionRefusals(r.Context())
	return func(id string) *int { v := n[id]; return &v }, err
}

func (s *Server) handleSessionRefusals(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may see this")
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	rs, err := db.Refusals(r.Context(), id, refusalListMax)
	n := map[string]int{}
	if err == nil {
		n, err = db.SessionRefusals(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hide := s.hider()
	for i := range rs {
		rs[i].Reason, rs[i].Method = hide(rs[i].Reason), hide(rs[i].Method)
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": id, "total": n[id], "refusals": refusalsJSON(rs)})
}
