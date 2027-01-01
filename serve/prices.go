package serve

import (
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// What models cost. Prices are model facts (board.ModelFacts), set by the
// person per endpoint in the settings file; none is in the code. Money is
// counted in whole millionths of a dollar, so a price in dollars per million
// tokens is the cost of one token.

// micro is a million: the money units in a dollar.
const micro = 1_000_000

// rate is what a model costs, in dollars per million tokens.
type rate struct{ in, out float64 }

// fallbackRate prices a model when its endpoint has no priced model at all:
// about what an expensive model costs, so that a missing price cannot make a
// start look cheap.
var fallbackRate = rate{in: 10, out: 50}

// cost is what these tokens cost, rounded up.
func (r rate) cost(in, out int) int {
	c := math.Ceil(float64(max(in, 0))*r.in + float64(max(out, 0))*r.out)
	if c >= maxAmount {
		return maxAmount
	}
	return int(c)
}

// dollars writes an amount for a person. Less than a cent is not shown as
// nothing.
func dollars(usd int) string {
	if usd > 0 && usd < micro/100 {
		return "less than $0.01"
	}
	return fmt.Sprintf("$%.2f", float64(usd)/micro)
}

// usd is an amount as JSON gives it, in dollars.
func usd(v int) float64 { return float64(v) / micro }

// prices are the configured prices.
type prices struct {
	table board.FactsTable    // by endpoint name, "" for the default
	hosts map[string][]string // endpoint names by the host a run records
	quiet bool                // for an agent: no price_note
}

func pricesOf(st *settingsStore, f settingsFile) prices {
	p := prices{table: factsTable(st, f), hosts: map[string][]string{}}
	for _, e := range st.endpoints(f) {
		h := adapter.EndpointOf(e.BaseURL)
		p.hosts[h] = append(p.hosts[h], endpointKey(e.Name))
	}
	return p
}

// prices reads them from the settings file; with one that cannot be read
// every model has the fallback rate.
func (s *Server) prices() prices {
	f, err := s.loadSettings()
	if err != nil {
		return prices{}
	}
	return pricesOf(s.settings, f)
}

// pricesFor is prices for what answers r: an agent is not told which models
// have no price (moneyKeys).
func (s *Server) pricesFor(r *http.Request) prices {
	p := s.prices()
	p.quiet = fromAgent(r)
	return p
}

// of is what a model costs on an endpoint. A model with no price costs the
// highest prices set on any model of its endpoint, or fallbackRate when there
// is none, and priced is false.
func (p prices) of(endpoint, model string) (r rate, priced bool) {
	ms := p.table[endpointKey(endpoint)]
	if f := ms[model]; f.Priced() {
		return rate{*f.InputPrice, *f.OutputPrice}, true
	}
	any := false
	for _, f := range ms {
		if f.Priced() {
			any = true
			r.in, r.out = max(r.in, *f.InputPrice), max(r.out, *f.OutputPrice)
		}
	}
	if !any {
		r = fallbackRate
	}
	return r, false
}

// ofHost is of for a run, which records only its endpoint's host.
func (p prices) ofHost(host, model string) (rate, bool) {
	names := p.hosts[host]
	if len(names) == 0 {
		return p.of(host, model) // an endpoint no longer in the settings
	}
	var r rate
	for i, n := range names {
		x, priced := p.of(n, model)
		if priced {
			return x, true
		}
		if i == 0 {
			r = x
		}
	}
	return r, false
}

// priceShares gives every kind of call its model's price, and says which
// models had none.
func (p prices) priceShares(shares []Share) (out []Share, none []string) {
	for _, x := range shares {
		kinds := slices.Clone(x.Kinds)
		for i, k := range kinds {
			r, priced := p.of(k.Endpoint, k.Model)
			kinds[i].rate, kinds[i].unpriced = r, !priced
			if !priced && !slices.Contains(none, k.Model) {
				none = append(none, k.Model)
			}
		}
		out = append(out, Share{Calls: x.Calls, Kinds: kinds, Note: x.Note})
	}
	return out, none
}

// costJSON is what runs cost, estimated from their recorded tokens at the
// prices set now. It is embedded in run and session payloads.
type costJSON struct {
	// EstimatedCost is in US dollars; null when a model used has no price.
	// CostAtFallback is then true, FallbackCost the cost with the fallback
	// rate for those models, and PriceNote names them.
	EstimatedCost  *float64 `json:"estimated_cost_usd"`
	CostAtFallback bool     `json:"cost_at_fallback_rate"`
	FallbackCost   *float64 `json:"cost_usd_at_fallback_rate,omitempty"`
	PriceNote      string   `json:"price_note,omitempty"`
}

// cost prices recorded usage.
func (p prices) cost(us []store.Usage) costJSON {
	total := 0
	var none []string
	for _, u := range us {
		r, priced := p.ofHost(u.Endpoint, u.Model)
		total = addUp(total, r.cost(u.InputTokens, u.OutputTokens))
		if !priced && !slices.Contains(none, u.Model) {
			none = append(none, u.Model)
		}
	}
	v := usd(total)
	if len(none) > 0 {
		c := costJSON{CostAtFallback: true, FallbackCost: &v}
		if !p.quiet {
			c.PriceNote = store.PriceNote(none)
		}
		return c
	}
	return costJSON{EstimatedCost: &v}
}

// SessionCostLine is a session's estimated cost in words, for af board show,
// with the prices of the settings file at path.
func SessionCostLine(path string, getenv func(string) string, us []store.Usage) (string, error) {
	st := &settingsStore{path: path, getenv: getenv}
	f, err := st.load()
	if err != nil {
		return "", err
	}
	c := pricesOf(st, f).cost(us)
	if c.CostAtFallback {
		return fmt.Sprintf("%s (%s)", dollars(int(*c.FallbackCost*micro+0.5)), c.PriceNote), nil
	}
	return dollars(int(*c.EstimatedCost*micro + 0.5)), nil
}

// sameMoney reports whether two settings have the same budget and prices.
func sameMoney(a, b settingsFile) bool {
	return a.budgetBase() == b.budgetBase() && maps.Equal(a.priced(), b.priced())
}

// priced is every price set, by endpoint name ("" for the default) and model.
func (f settingsFile) priced() map[[2]string]rate {
	out := map[[2]string]rate{}
	add := func(ep string, ms map[string]board.ModelFacts) {
		for m, x := range ms {
			if x.Priced() {
				out[[2]string{ep, m}] = rate{*x.InputPrice, *x.OutputPrice}
			}
		}
	}
	add("", f.ModelFacts)
	for _, e := range f.ModelEndpoints {
		add(e.Name, e.ModelFacts)
	}
	return out
}
