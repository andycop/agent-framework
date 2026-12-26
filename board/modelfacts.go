package board

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
)

// ModelFacts are what is known about one model on one endpoint, kept with
// the endpoint in the viewer's settings file. Every field is optional;
// zero means unknown.
type ModelFacts struct {
	// ContextWindow is the model's context window, in tokens.
	ContextWindow int `json:"context_window,omitempty"`
	// MaxConcurrentCalls is how many calls the server takes at once.
	MaxConcurrentCalls int `json:"max_concurrent_calls,omitempty"`
	// EstimateRatio is actual tokens per estimated token (the bench
	// estimates four characters to a token): about 1.7 for Claude models
	// and 1.3 for qwen, measured.
	EstimateRatio float64 `json:"estimate_ratio,omitempty"`
	// InputPrice and OutputPrice are what the model costs, in US dollars
	// per million tokens: both or neither. Nil is unknown, 0 is free. They
	// are the viewer's own, for its budget: jobs are not given them.
	InputPrice  *float64 `json:"input_price_per_mtok,omitempty"`
	OutputPrice *float64 `json:"output_price_per_mtok,omitempty"`
}

// Priced reports whether the model's price is known.
func (f ModelFacts) Priced() bool { return f.InputPrice != nil && f.OutputPrice != nil }

// FactsTable holds model facts by endpoint ("" for the default endpoint,
// otherwise its name) and model. Under an endpoint the model "" stands
// for the endpoint's default model.
type FactsTable map[string]map[string]ModelFacts

// ModelFactsEnv carries a FactsTable, as JSON, to the af jobs the viewer
// starts. It holds no secrets.
const ModelFactsEnv = "AF_MODEL_FACTS"

// Bounds of the facts, as the settings file is validated.
const (
	MinFactsWindow = 1024
	MaxFactsWindow = 4_000_000
	MinFactsRatio  = 0.5
	MaxFactsRatio  = 4.0
	MaxFactsCalls  = 16
	MaxFactsPrice  = 10_000.0
)

// Check validates one model's facts.
func (f ModelFacts) Check() error {
	if f.ContextWindow != 0 && (f.ContextWindow < MinFactsWindow || f.ContextWindow > MaxFactsWindow) {
		return fmt.Errorf("context_window must be %d to %d tokens, got %d", MinFactsWindow, MaxFactsWindow, f.ContextWindow)
	}
	if f.MaxConcurrentCalls != 0 && (f.MaxConcurrentCalls < 1 || f.MaxConcurrentCalls > MaxFactsCalls) {
		return fmt.Errorf("max_concurrent_calls must be 1 to %d, got %d", MaxFactsCalls, f.MaxConcurrentCalls)
	}
	if f.EstimateRatio != 0 && (f.EstimateRatio < MinFactsRatio || f.EstimateRatio > MaxFactsRatio) {
		return fmt.Errorf("estimate_ratio must be %.1f to %.1f, got %g", MinFactsRatio, MaxFactsRatio, f.EstimateRatio)
	}
	for _, p := range []struct {
		name string
		v    *float64
	}{{"input_price_per_mtok", f.InputPrice}, {"output_price_per_mtok", f.OutputPrice}} {
		if p.v != nil && !(*p.v >= 0 && *p.v <= MaxFactsPrice) {
			return fmt.Errorf("%s must be 0 (free) to %g dollars per million tokens, got %g", p.name, MaxFactsPrice, *p.v)
		}
	}
	if (f.InputPrice == nil) != (f.OutputPrice == nil) {
		return fmt.Errorf("give input_price_per_mtok and output_price_per_mtok together, or neither")
	}
	return nil
}

// Lookup returns the facts of model on endpoint; model "" is the
// endpoint's default model.
func (t FactsTable) Lookup(endpoint, model string) (ModelFacts, bool) {
	ms, ok := t[endpoint]
	if !ok {
		return ModelFacts{}, false
	}
	f, ok := ms[model]
	return f, ok
}

// ContextCeilingEnv carries the viewer's ceiling on a context window to
// the af jobs it starts (absent in setup mode, which has none).
const ContextCeilingEnv = "AF_CONTEXT_CEILING"

// MaxInputEnv carries Runner.MaxInput to the af jobs the viewer starts.
const MaxInputEnv = "AF_MAX_INPUT"

// MaxInputFromEnv reads AF_MAX_INPUT; 0 when unset.
func MaxInputFromEnv() int {
	n, _ := strconv.Atoi(os.Getenv(MaxInputEnv))
	return max(n, 0)
}

// CeilingFromEnv reads AF_CONTEXT_CEILING; 0 (no ceiling) when unset or
// not a positive number.
func CeilingFromEnv() int {
	n, err := strconv.Atoi(os.Getenv(ContextCeilingEnv))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ClampWindow is a model's window as a setting may hold it: at most the
// ceiling, when there is one (0: none). The facts keep the true window.
func ClampWindow(window, ceiling int) int {
	if ceiling > 0 && window > ceiling {
		return ceiling
	}
	return window
}

// FactsFromEnv reads the facts the viewer passed in AF_MODEL_FACTS; an
// empty table when unset or invalid (facts are hints, never required).
func FactsFromEnv() FactsTable {
	raw := os.Getenv(ModelFactsEnv)
	if raw == "" {
		return FactsTable{}
	}
	var t FactsTable
	if json.Unmarshal([]byte(raw), &t) != nil {
		return FactsTable{}
	}
	for ep, ms := range t {
		for m, f := range ms {
			if f.Check() != nil {
				delete(ms, m)
			}
		}
		if len(ms) == 0 {
			delete(t, ep)
		}
	}
	return t
}

// RoleFacts are the facts of a role's model in cfg (model "" is the
// endpoint's default); ok is false when none are known.
func (t FactsTable) RoleFacts(cfg Config, role string) (ModelFacts, bool) {
	return t.Lookup(cfg.Endpoint, cfg.Role(role).Model)
}

// SessionCalls is the lowest max_concurrent_calls among the roles'
// models; 0 when none says.
func (t FactsTable) SessionCalls(cfg Config) int {
	n := 0
	for _, r := range roleNames {
		if f, ok := t.RoleFacts(cfg, r); ok && f.MaxConcurrentCalls > 0 && (n == 0 || f.MaxConcurrentCalls < n) {
			n = f.MaxConcurrentCalls
		}
	}
	return n
}

// ApplyModelFacts fills a new draft's settings from its models' facts:
// each role's context window when unknown (0), clamped to the ceiling
// (0: none), and the session's calls at once from the lowest any of its
// models takes. The person can change either afterwards.
func ApplyModelFacts(cfg Config, t FactsTable, ceiling int) Config {
	for _, r := range roleNames {
		rc := cfg.roleRef(r)
		if f, ok := t.RoleFacts(cfg, r); ok && rc.Window == 0 && f.ContextWindow > 0 {
			rc.Window = ClampWindow(f.ContextWindow, ceiling)
		}
	}
	if n := t.SessionCalls(cfg); n > 0 {
		cfg.MaxConcurrentCalls = n
	}
	return cfg
}

// RefillModelFacts is ApplyModelFacts after a change of models (or
// endpoint) from before to cfg: a role's window that was unknown or equal
// to its old model's (clamped) window follows the new model (unknown when
// the new model has no window), unless keep names it; likewise the
// session's calls at once.
func RefillModelFacts(before, cfg Config, t FactsTable, keep map[string]bool, ceiling int) Config {
	for _, r := range roleNames {
		if keep[r+".context_window"] {
			continue
		}
		oldF, _ := t.RoleFacts(before, r)
		newF, _ := t.RoleFacts(cfg, r)
		if before.Role(r).Model == cfg.Role(r).Model && before.Endpoint == cfg.Endpoint {
			continue
		}
		rc := cfg.roleRef(r)
		if rc.Window == 0 || rc.Window == ClampWindow(oldF.ContextWindow, ceiling) {
			rc.Window = ClampWindow(newF.ContextWindow, ceiling)
		}
	}
	if !keep["max_concurrent_calls"] {
		old, cur := t.SessionCalls(before), t.SessionCalls(cfg)
		if cur > 0 && (old == 0 && cfg.MaxConcurrentCalls == Defaults().MaxConcurrentCalls || cfg.MaxConcurrentCalls == old) {
			cfg.MaxConcurrentCalls = cur
		}
	}
	return cfg
}

// roleRef returns a pointer to a role's settings in c.
func (c *Config) roleRef(role string) *RoleConfig {
	switch role {
	case RolePlanner:
		return &c.Planner
	case RoleReviewer:
		return &c.Reviewer
	}
	return &c.Worker
}
