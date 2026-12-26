package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// The money this server may spend: budget_usd in the settings file (setup
// mode only to change), counted from the start of the process. Every start
// reserves what it can cost at most and is settled like its calls and tokens
// (reserve.go).
//
//	GET  /api/budget                 the budget and the requests to extend it
//	POST /api/budget/requests/{id}   {"approve": true|false}: the person's answer
//
// A start refused for want of money leaves a request to extend the budget.
// Only the person answers one, and only by one step: each step is a fifth of
// the one before, the first a fifth of the budget, so that running out stays
// a reason to spend less. The call and token budgets grow by the same share.
// Nothing here is offered to a job or named to an agent: it is between the
// server and the person.

func init() {
	addWriteRoutes(
		route{"GET /api/budget", (*Server).handleBudget},
		route{"POST /api/budget/requests/{id}", (*Server).handleBudgetAnswer},
	)
}

const (
	defaultBudgetUSD = 100
	maxBudgetUSD     = 1_000_000
	extensionShare   = 5 // each step is one fifth of the last

	codeBudget       = "budget_reached"
	maxBudgetRequest = 50 // requests kept, the oldest answered ones dropped first
)

func checkBudget(v *float64) error {
	if v != nil && !(*v >= 0 && *v <= maxBudgetUSD) {
		return fmt.Errorf("budget_usd must be 0 to %d dollars, got %g", maxBudgetUSD, *v)
	}
	return nil
}

// budgetBase is the budget before extensions.
func (f settingsFile) budgetBase() int {
	if f.BudgetUSD == nil {
		return defaultBudgetUSD * micro
	}
	return int(*f.BudgetUSD*micro + 0.5)
}

// extension is step n (1 is the first) of a budget.
func extension(base, n int) int {
	for ; n > 0; n-- {
		base /= extensionShare
	}
	return base
}

// budgetRequest is a start refused for want of money, and what became of it.
type budgetRequest struct {
	ID        string `json:"id"`
	At        string `json:"at"`
	By        string `json:"by"`      // "person", or "agent NAME"
	Kind      string `json:"kind"`    // run, fork, chat or board
	For       string `json:"for"`     // the task, message or session, clipped
	Session   string `json:"session"` // the session to run, "" for none
	PriceNote string `json:"price_note,omitempty"`
	// Need is what the start may cost at most; Short is how much of that the
	// budget lacks now, Extension the next step, and Covers whether that step
	// is enough.
	Need      float64 `json:"needs_usd"`
	Short     float64 `json:"short_usd"`
	Extension float64 `json:"extension_usd"`
	Covers    bool    `json:"covers"`
	Text      string  `json:"text"` // the same in a sentence
	// State: pending, approved, refused, or lapsed (the budget has room for
	// the start again without it).
	State    string `json:"state"`
	Answered string `json:"answered,omitempty"`

	need amount
}

const (
	requestPending  = "pending"
	requestApproved = "approved"
	requestRefused  = "refused"
	requestLapsed   = "lapsed"
)

// budgetJSON is where the money stands, in US dollars.
type budgetJSON struct {
	Base float64 `json:"budget_usd"`
	// Extended is what the person has added since the server started, in
	// Extensions steps; Next is the next step.
	Extended   float64 `json:"extended_usd"`
	Extensions int     `json:"extensions"`
	Next       float64 `json:"next_extension_usd"`
	Total      float64 `json:"total_usd"`
	Reserved   float64 `json:"reserved_usd"` // held for work that may still spend it
	Spent      float64 `json:"spent_usd"`
	Left       float64 `json:"left_usd"`
	Resets     string  `json:"resets"`
}

// money is budgetJSON's figures.
type money struct {
	base, extended, next, reserved, spent int
	steps                                 int
	unread                                error // why the settings cannot be read: then there is nothing to spend
}

func (m money) total() int { return m.base + m.extended }
func (m money) left() int  { return m.total() - m.reserved - m.spent }

func (m money) json() budgetJSON {
	return budgetJSON{Base: usd(m.base), Extended: usd(m.extended), Extensions: m.steps, Next: usd(m.next), Total: usd(m.total()),
		Reserved: usd(m.reserved), Spent: usd(m.spent), Left: usd(max(m.left(), 0)),
		Resets: "counted from the start of af serve: a restart sets the budget back and forgets the extensions"}
}

// moneyLocked is where the budget stands. l.mu is held; it is taken before
// the settings' lock, never after.
func (s *Server) moneyLocked() money {
	// A file that is not there has the defaults. One that cannot be read may
	// say less than those, so until it can be read there is no budget at all.
	var m money
	if f, err := s.loadSettings(); err != nil {
		m.unread = err
	} else {
		m = money{base: f.budgetBase(), extended: s.limits.extended, steps: s.limits.extensions}
		m.next = extension(m.base, m.steps+1)
	}
	if p := s.limits.pending; p != nil {
		m.reserved += p.usd
	}
	for _, h := range s.limits.held {
		m.reserved += h.usd
	}
	m.spent = max(s.limits.usdTaken-m.reserved, 0)
	return m
}

// budget is where the budget stands, with what has ended settled.
func (s *Server) budget(ctx context.Context) budgetJSON {
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.settleLocked(ctx)
	return s.moneyLocked().json()
}

// budgetRefusal words a start that does not fit.
func budgetRefusal(need amount, m money, note string) string {
	msg := fmt.Sprintf("this start may cost up to %s, and this server's budget has %s left: %s in all, %s reserved by running work, %s spent",
		dollars(need.usd), dollars(max(m.left(), 0)), dollars(m.total()), dollars(m.reserved), dollars(m.spent))
	if note != "" {
		msg += ". It is " + note + "; a price is set in Settings, in setup mode"
	}
	return msg + ". Lower its calls or context windows, or wait for running work to end"
}

// startFor says what a start is for, in one line.
func startFor(spec LaunchSpec) string {
	t := spec.Task
	switch {
	case spec.Session != "":
		t = "session " + spec.Session
	case spec.Subcommand == "fork":
		t = "a fork of run " + argValue(spec.Args, "from")
	}
	return clipRunes(strings.Join(strings.Fields(t), " "), 200)
}

func whoAsks(c startCheck) string {
	if c.actor != actorAgent {
		return "person"
	}
	return "agent " + cmpOr(c.agent, "unnamed")
}

// requestBudgetLocked records that a start was refused for want of money. A
// start asked for again replaces its earlier request. l.mu is held.
func (s *Server) requestBudgetLocked(c startCheck, spec LaunchSpec) *budgetRequest {
	s.limits.requestSeq++
	q := &budgetRequest{ID: "B" + strconv.Itoa(s.limits.requestSeq), At: timeJSON(s.now()), By: whoAsks(c), Kind: spec.Subcommand,
		For: startFor(spec), Session: spec.Session, PriceNote: c.note, State: requestPending, need: c.amount}
	keep := s.limits.requests[:0]
	extra := len(s.limits.requests) + 1 - maxBudgetRequest
	for _, o := range s.limits.requests {
		again := o.State == requestPending && o.By == q.By && o.Kind == q.Kind && o.For == q.For
		if again || extra > 0 {
			extra--
			continue
		}
		keep = append(keep, o)
	}
	s.limits.requests = append(keep, q)
	m := s.moneyLocked()
	q.update(m)
	s.auditBudget(q, "requested", m)
	return q
}

// update brings a pending request's figures up to date.
func (q *budgetRequest) update(m money) {
	if q.State != requestPending {
		return
	}
	short := max(q.need.usd-m.left(), 0)
	if short == 0 {
		q.State = requestLapsed
	}
	q.Need, q.Short, q.Extension, q.Covers = usd(q.need.usd), usd(short), usd(m.next), m.next >= short
	q.Text = fmt.Sprintf("This start may cost up to %s and the budget has %s left. The next extension is %s", dollars(q.need.usd), dollars(max(m.left(), 0)), dollars(m.next))
	if q.Covers {
		q.Text += ", which covers it."
	} else {
		q.Text += fmt.Sprintf(", which does not cover it: %s would still be missing.", dollars(short-m.next))
	}
}

// requestsLocked is the requests with their figures now, oldest first.
func (s *Server) requestsLocked(m money, pendingOnly bool) []budgetRequest {
	out := []budgetRequest{}
	for _, q := range s.limits.requests {
		q.update(m)
		if !pendingOnly || q.State == requestPending {
			out = append(out, *q)
		}
	}
	return out
}

// pendingBudget is the requests that wait for the person.
func (s *Server) pendingBudget(ctx context.Context) []budgetRequest {
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	if len(s.limits.requests) == 0 {
		return []budgetRequest{}
	}
	s.settleLocked(ctx)
	return s.requestsLocked(s.moneyLocked(), true)
}

// budgetOut is the answer of both routes.
type budgetOut struct {
	Budget   budgetJSON      `json:"budget"`
	Requests []budgetRequest `json:"requests"`
}

// moneyKeys are the fields of the start, limits and settings payloads that
// show the budget, what is reserved of it, or that there is more to be had.
var moneyKeys = []string{"budget", "budget_usd", "saved_budget_usd", "budget_requests", "reserve_usd", "reserved_usd", "price_note",
	"request", "next_extension_usd"}

// writeFor answers with v, and to a caller that says it is an agent, with v
// less what is between the server and the person (moneyKeys).
func writeFor(w http.ResponseWriter, r *http.Request, status int, v any) {
	if fromAgent(r) {
		b, err := json.Marshal(v)
		var x any
		if err == nil {
			d := json.NewDecoder(bytes.NewReader(b))
			d.UseNumber()
			err = d.Decode(&x)
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		v = withoutMoney(x)
	}
	writeJSON(w, status, v)
}

// fromAgent reports whether a request says it comes from an agent.
func fromAgent(r *http.Request) bool {
	actor, _ := actorOf(r)
	return actor == actorAgent
}

// configFor is a run's recorded settings for what answers r: for an agent
// without the note that a model had no price. Only that key goes: the rest
// is the run's own, whatever its names.
func configFor(r *http.Request, config json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if !fromAgent(r) || json.Unmarshal(config, &m) != nil || m[store.PriceNoteKey] == nil {
		return config
	}
	delete(m, store.PriceNoteKey)
	b, _ := json.Marshal(m)
	return b
}

// withoutMoney drops moneyKeys from decoded JSON, as keys at any depth and as
// the names in a list of fields.
func withoutMoney(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if slices.Contains(moneyKeys, k) {
				delete(x, k)
				continue
			}
			x[k] = withoutMoney(e)
		}
	case []any:
		x = slices.DeleteFunc(x, func(e any) bool { k, ok := e.(string); return ok && slices.Contains(moneyKeys, k) })
		for i, e := range x {
			x[i] = withoutMoney(e)
		}
		return x
	}
	return v
}

func (s *Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may see this")
		return
	}
	s.limits.mu.Lock()
	s.settleLocked(r.Context())
	m := s.moneyLocked()
	out := budgetOut{Budget: m.json(), Requests: s.requestsLocked(m, false)}
	s.limits.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// handleBudgetAnswer approves or refuses the next extension, on a request.
// It starts nothing: the person runs the start again.
func (s *Server) handleBudgetAnswer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Approve *bool `json:"approve"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if fromAgent(r) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may answer this")
		return
	}
	if body.Approve == nil {
		writeField(w, "approve", "say approve: true or false")
		return
	}
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.settleLocked(r.Context())
	m := s.moneyLocked()
	s.requestsLocked(m, false)
	var q *budgetRequest
	for _, x := range s.limits.requests {
		if x.ID == r.PathValue("id") {
			q = x
		}
	}
	switch {
	case q == nil:
		writeCode(w, http.StatusNotFound, "not_found", "no such request")
		return
	case q.State != requestPending:
		writeCode(w, http.StatusConflict, "answered", "request "+q.ID+" is no longer waiting: "+q.State)
		return
	case *body.Approve && m.next == 0:
		writeCode(w, http.StatusConflict, "no_extension", "the budget cannot be extended further")
		return
	}
	q.State, q.Answered = requestRefused, timeJSON(s.now())
	if *body.Approve {
		q.State = requestApproved
		s.limits.extensions++
		s.limits.extended += m.next
		s.limits.callsLeft += extension(callBudget, s.limits.extensions)
		s.limits.tokensLeft += extension(tokenBudget, s.limits.extensions)
	}
	m = s.moneyLocked()
	s.auditBudget(q, q.State, m)
	writeJSON(w, http.StatusOK, budgetOut{Budget: m.json(), Requests: s.requestsLocked(m, false)})
}

// auditBudget prints one line for each request, approval and refusal, as
// audit does for a start.
func (s *Server) auditBudget(q *budgetRequest, what string, m money) {
	out := s.auditOut
	if out == nil {
		out = os.Stderr
	}
	line := fmt.Sprintf("af serve: %s budget extension %s %s by=%s kind=%s", s.now().UTC().Format(time.RFC3339), q.ID, what, strconv.Quote(q.By), q.Kind)
	if q.Session != "" {
		line += " session=" + strconv.Quote(q.Session)
	}
	fmt.Fprintf(out, "%s needs_usd=%.2f extension_usd=%.2f; budget: %.2f dollars, %.2f left\n", line, q.Need, q.Extension, usd(m.total()), usd(max(m.left(), 0)))
}
