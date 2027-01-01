package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// The money this server expects to spend: budget_usd in the settings file
// (setup mode only to change), counted from the start of the process. Every
// start reserves what it can cost at most and is settled like its calls and
// tokens (reserve.go).
//
//	GET /api/budget   where the budget stands
//
// The budget advises and stops nothing: a start that may cost more than is
// left goes ahead, and the person is told by how much (advisoryJSON). The
// firm limit on money is the cap on the gateway's key, outside this program.
// Nothing here is offered to a job or named to an agent: it is between the
// server and the person.

func init() {
	addWriteRoutes(route{"GET /api/budget", (*Server).handleBudget})
}

const (
	defaultBudgetUSD = 100
	maxBudgetUSD     = 1_000_000
)

func checkBudget(v *float64) error {
	if v != nil && !(*v >= 0 && *v <= maxBudgetUSD) {
		return fmt.Errorf("budget_usd must be 0 to %d dollars, got %g", maxBudgetUSD, *v)
	}
	return nil
}

// budgetBase is the budget in millionths of a dollar.
func (f settingsFile) budgetBase() int {
	if f.BudgetUSD == nil {
		return defaultBudgetUSD * micro
	}
	return int(*f.BudgetUSD*micro + 0.5)
}

// budgetJSON is where the money stands, in US dollars. Left is never below 0:
// Over is how far what is reserved and spent goes past the budget.
type budgetJSON struct {
	Base     float64 `json:"budget_usd"`
	Reserved float64 `json:"reserved_usd"` // held for work that may still spend it
	Spent    float64 `json:"spent_usd"`
	Left     float64 `json:"left_usd"`
	Over     float64 `json:"over_usd"`
	Resets   string  `json:"resets"`
}

// money is budgetJSON's figures.
type money struct {
	base, reserved, spent int
	unread                error // why the settings cannot be read: then no budget is known
}

// left is what remains, below 0 when more is reserved and spent than the budget.
func (m money) left() int { return m.base - m.reserved - m.spent }

func (m money) json() budgetJSON {
	return budgetJSON{Base: usd(m.base), Reserved: usd(m.reserved), Spent: usd(m.spent), Left: usd(max(m.left(), 0)), Over: usd(max(-m.left(), 0)),
		Resets: "counted from the start of af serve: a restart starts the count again"}
}

// moneyLocked is where the budget stands. l.mu is held; it is taken before
// the settings' lock, never after.
func (s *Server) moneyLocked() money {
	var m money
	if f, err := s.loadSettings(); err != nil {
		m.unread = err
	} else {
		m.base = f.budgetBase()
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

// advisoryJSON is what the person is told of a start's worst case, before it
// (a session's settings, a preview) and in its answer. It never stops one.
type advisoryJSON struct {
	// Over: the start may take more than is left of the money, the model
	// calls or the input tokens this server counts.
	Over bool   `json:"over"`
	Text string `json:"text"` // all of this in plain words
	// Left is before this start and never below 0; OverUSD is how far past
	// the budget this start's worst case would take it.
	Estimate float64 `json:"estimate_usd"`
	Budget   float64 `json:"budget_usd"`
	Left     float64 `json:"left_usd"`
	OverUSD  float64 `json:"over_usd"`
	// The same for the counts of model calls and input tokens.
	Calls      int `json:"estimate_calls"`
	CallsLeft  int `json:"calls_left"`
	CallsOver  int `json:"calls_over"`
	Tokens     int `json:"estimate_input_tokens"`
	TokensLeft int `json:"input_tokens_left"`
	TokensOver int `json:"input_tokens_over"`
	// Unpriced are the models with no price, which make the estimate high.
	Unpriced []unpricedJSON `json:"unpriced"`
	// Parts are what the estimate is made of: they add up to it.
	Parts []partJSON `json:"parts"`
}

// partJSON is one part of an estimate: Calls calls, each counted as the
// dearest that may be made there.
type partJSON struct {
	Part  string `json:"part"` // planner or work, of a session; calls for a run, a fork or a chat
	Label string `json:"label"`
	Note  string `json:"note"` // what the calls are made up of; "" when there is nothing to say
	Calls int    `json:"calls"`
	// PricedRoles are the roles that run on the model that sets the price
	// (Model), of those that make these calls (Roles); both empty but for a
	// session.
	Roles       []string `json:"roles"`
	PricedRoles []string `json:"priced_roles"`
	Model       string   `json:"model"`
	Endpoint    string   `json:"endpoint"` // "" is the default endpoint
	Unpriced    bool     `json:"unpriced"` // it has no price: these are the dearest that could apply
	InputPrice  float64  `json:"input_price_per_mtok"`
	OutputPrice float64  `json:"output_price_per_mtok"`
	Input       int      `json:"input_tokens_per_call"`
	Output      int      `json:"output_tokens_per_call"`
	PerCall     float64  `json:"per_call_usd"`
	Estimate    float64  `json:"estimate_usd"`
}

// partsOf is what amountOf adds up, in dollars.
func partsOf(shares []Share) []partJSON {
	out := []partJSON{}
	for _, x := range shares {
		k := x.dearest()
		p := partJSON{Part: "calls", Label: "Model calls", Note: x.Note, Calls: x.Calls, Roles: []string{}, PricedRoles: []string{},
			Model: k.Model, Endpoint: endpointKey(k.Endpoint), Unpriced: k.unpriced, InputPrice: k.rate.in, OutputPrice: k.rate.out,
			Input: k.Input, Output: k.Output, PerCall: usd(k.cost()), Estimate: usd(x.cost())}
		switch k.Role {
		case board.RolePlanner:
			p.Part, p.Label = "planner", "Planner"
		case board.RoleWorker, board.RoleReviewer:
			p.Part, p.Label = "work", "Work"
		}
		for _, o := range x.Kinds {
			if o.Role == "" {
				continue
			}
			p.Roles = append(p.Roles, o.Role)
			if o.Model == k.Model && o.cost() == k.cost() {
				p.PricedRoles = append(p.PricedRoles, o.Role)
			}
		}
		out = append(out, p)
	}
	return out
}

// unpricedJSON is a model with no price and what it is counted at.
type unpricedJSON struct {
	Model    string   `json:"model"`
	Endpoint string   `json:"endpoint"` // "" is the default endpoint
	Roles    []string `json:"roles"`    // of a session; empty for a run, a fork or a chat
	Input    float64  `json:"input_price_per_mtok"`
	Output   float64  `json:"output_price_per_mtok"`
	Tokens   int      `json:"input_tokens_per_call"` // the most one call is counted to send
}

// unpricedOf lists the models of priced shares that had no price.
func unpricedOf(shares []Share) []unpricedJSON {
	out := []unpricedJSON{}
	for _, x := range shares {
		for _, k := range x.Kinds {
			if !k.unpriced {
				continue
			}
			i := slices.IndexFunc(out, func(u unpricedJSON) bool { return u.Model == k.Model && u.Endpoint == endpointKey(k.Endpoint) })
			if i < 0 {
				i = len(out)
				out = append(out, unpricedJSON{Model: k.Model, Endpoint: endpointKey(k.Endpoint), Roles: []string{}, Input: k.rate.in, Output: k.rate.out})
			}
			out[i].Tokens = max(out[i].Tokens, k.Input)
			if k.Role != "" && !slices.Contains(out[i].Roles, k.Role) {
				out[i].Roles = append(out[i].Roles, k.Role)
			}
		}
	}
	return out
}

// advisoryLocked is the advice on a start that takes these priced shares,
// given what is left without it; nil when the budget is not known. l.mu is
// held, and what has ended is settled.
func (s *Server) advisoryLocked(shares []Share, m money) *advisoryJSON {
	if m.unread != nil {
		return nil
	}
	need, calls, tokens := amountOf(shares), s.limits.callsLeft, s.limits.tokensLeft
	over := func(need, left int) int {
		if need == 0 {
			return 0
		}
		return max(need-left, 0)
	}
	usdOver := over(need.usd, m.left())
	a := &advisoryJSON{Estimate: usd(need.usd), Budget: usd(m.base), Left: usd(max(m.left(), 0)), OverUSD: usd(usdOver),
		Calls: need.calls, CallsLeft: max(calls, 0), CallsOver: over(need.calls, calls),
		Tokens: need.tokens, TokensLeft: max(tokens, 0), TokensOver: over(need.tokens, tokens), Unpriced: unpricedOf(shares), Parts: partsOf(shares)}
	a.Over = usdOver > 0 || a.CallsOver > 0 || a.TokensOver > 0
	said := []string{fmt.Sprintf("Worst case about %s; %s left of the %s budget set for this server", dollars(need.usd), dollars(max(m.left(), 0)), dollars(m.base))}
	if usdOver > 0 {
		said[0] += fmt.Sprintf(", so up to %s over", dollars(usdOver))
	}
	if a.TokensOver > 0 {
		said = append(said, fmt.Sprintf("It may send up to %s input tokens, %s more than are left of this server's count", grouped(a.Tokens), grouped(a.TokensOver)))
	}
	if a.CallsOver > 0 {
		said = append(said, fmt.Sprintf("It may make up to %s model calls, %s more than are left of this server's count", grouped(a.Calls), grouped(a.CallsOver)))
	}
	for _, u := range a.Unpriced {
		said = append(said, u.text())
	}
	a.Text = strings.Join(append(said, "This is advice and stops nothing: your API key's own cap is the real limit"), ". ") + "."
	return a
}

// text says which model has no price, for which role, and what that does.
func (u unpricedJSON) text() string {
	name := strconv.Quote(u.Model)
	if u.Model == "" {
		name = "the default model"
	}
	if len(u.Roles) > 0 {
		name += " (" + strings.Join(u.Roles, ", ") + ")"
	}
	return fmt.Sprintf("No price is set for %s, so it is counted at the dearest rate here, $%g in and $%g out per million tokens, with up to %s input tokens in each call: "+
		"check the name, or set its price in Server settings (setup mode)", name, u.Input, u.Output, grouped(u.Tokens))
}

// grouped writes a count with its thousands apart.
func grouped(n int) string {
	d := strconv.Itoa(n)
	for i := len(d) - 3; i > 0 && d[i-1] != '-'; i -= 3 {
		d = d[:i] + "," + d[i:]
	}
	return d
}

// moneyKeys are the fields of the start, limits and settings payloads that
// show the budget, what is reserved of it, or what a start may take of it.
var moneyKeys = []string{"budget", "budget_usd", "saved_budget_usd", "reserve_usd", "reserved_usd", "price_note", "advisory"}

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

// budgetOut is the answer of GET /api/budget.
type budgetOut struct {
	Budget budgetJSON `json:"budget"`
}

func (s *Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may see this")
		return
	}
	writeJSON(w, http.StatusOK, budgetOut{Budget: s.budget(r.Context())})
}
