// Package fork plans and runs forks of a recorded run, and summarises a fork
// group for display.
//
// A fork holds everything before one model call of a parent run fixed (the
// parent's rows with Step below the fork step become the seed) and varies one
// or more axes: context policy, model, endpoint, temperature, target view
// size and context window, plus a repeat number. A set of forks from one
// point is a group, shown as a grid. Nothing here scores or ranks runs: the
// group summary only shows what each run did next and whether that equals
// what the parent did.
package fork

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Axis keys. Every run in a group carries every one of these keys in its
// axes_json, with the parent's value where the axis was not varied, so a grid
// can pivot on any of them.
const (
	AxisPolicy        = "policy"         // policy display name, e.g. "mask(keep=3)"
	AxisModel         = "model"          // model name sent to the endpoint
	AxisBaseURL       = "base_url"       // endpoint URL without credentials or query
	AxisTemperature   = "temperature"    // number, or null for the server's default
	AxisTargetTokens  = "target_tokens"  // policy target view size, 0 = none
	AxisContextWindow = "context_window" // context window passed to the policy, 0 = unknown
	AxisMode          = "mode"           // "step" or "forward"
	AxisRepeat        = "repeat"         // 1-based repeat number
	AxisControl       = "control"        // true for an unchanged copy of the parent's settings
	// AxisDroppedThinking counts thinking and redacted-thinking rows left out
	// of the seed because the run's model differs from the parent's.
	AxisDroppedThinking = "dropped_thinking_rows"
	// AxisMaxTurns is the run's turn limit and AxisMaxTurnsFrom where it
	// came from: MaxTurnsParentRemaining, MaxTurnsFlag or MaxTurnsDefault.
	AxisMaxTurns     = "max_turns"
	AxisMaxTurnsFrom = "max_turns_from"
	// AxisEdit is the name of the context edit applied to the seed, or
	// NoEdit (proof of concept; see Edit).
	AxisEdit = "edit"
)

// Where a fork's turn limit comes from.
const (
	// MaxTurnsParentRemaining is the parent's limit minus the calls it made
	// before the fork step (at least 1), so a forward fork has the budget
	// the parent had left at that point.
	MaxTurnsParentRemaining = "parent_remaining"
	// MaxTurnsFlag is a limit given explicitly (af fork --max-turns).
	MaxTurnsFlag = "flag"
	// MaxTurnsDefault is the adapter's default, used when the parent
	// recorded no limit.
	MaxTurnsDefault = "default"
)

// AxisKeys lists every axis key in display order.
var AxisKeys = []string{AxisPolicy, AxisModel, AxisBaseURL, AxisTemperature, AxisTargetTokens, AxisContextWindow,
	AxisMode, AxisRepeat, AxisControl, AxisDroppedThinking, AxisMaxTurns, AxisMaxTurnsFrom, AxisEdit}

// Spec is one fork request. Each axis list holds the values to try; an
// empty list means the parent's value only.
type Spec struct {
	From string // parent run id
	At   int    // the parent's call number that the forks replace (1 = the root)

	Policies []string // policy names as accepted by policy.ByName
	Models   []string
	BaseURLs []string
	// Pairs, when set, replaces Models and BaseURLs: each pair is one
	// endpoint-and-model value, and only these combinations are planned, so
	// a model is never tried on an endpoint that does not offer it.
	Pairs          []EndpointModel
	Temperatures   []float64
	TargetTokens   []int
	ContextWindows []int
	// MaskKeep is the mask policy's option for policies named here; nil
	// means the parent's value when the parent used mask, otherwise 3 (the
	// default of af run).
	MaskKeep *int
	// PolicyOverrides holds the other policy options to apply (summarise,
	// curate, and any added later). A non-zero field overrides; zero leaves
	// the option as it would otherwise be (the parent's, or the policy's
	// default). MaskKeep here is ignored: use the MaskKeep field above.
	PolicyOverrides policy.Options
	// AuxModel is the model for policies' own calls, on each run's endpoint;
	// empty means the parent's recorded aux model, or else the run's model.
	AuxModel string

	// AllowScript is consent to build the script policy (proof of concept)
	// for this fork. It is never recorded: a fork of a script run must be
	// allowed again. The script itself comes from the parent's recorded
	// options, or PolicyOverrides.ScriptSource for runs that vary the
	// policy.
	AllowScript bool

	// StartedBy labels who started the fork (af fork --started-by); it is
	// recorded as started_by on the group's spec_json and every run's
	// config_json. Empty means not given.
	StartedBy string

	// Edits are context edits, each one value of the edit axis (proof of
	// concept). None means every run's seed is the parent's history as
	// recorded. The control is never edited.
	Edits []Edit

	// MaxTurns is the forks' turn limit; 0 means what the parent had left at
	// the fork step (see MaxTurnsParentRemaining).
	MaxTurns int

	Mode    string // adapter.ModeStep or adapter.ModeForward
	Repeats int    // at least 1
	// Control adds Repeats runs with the parent's settings unchanged.
	Control bool
	GroupID string // join this existing group; empty creates one
	Label   string
	MaxRuns int // refuse a plan with more runs than this
}

// EndpointModel is one value of the endpoint-and-model axis (Spec.Pairs).
type EndpointModel struct {
	BaseURL string // as used to connect; may carry credentials, never recorded as is
	Model   string
}

// Settings are the varied settings of one run.
type Settings struct {
	PolicyName    string // policy.ByName key
	PolicyOptions policy.Options
	Model         string
	BaseURL       string // as used to connect; may carry credentials, never recorded as is
	Temperature   *float64
	TargetTokens  int
	ContextWindow int
	// AuxModel is the model for the policy's own calls; empty means the
	// run's model through the run's provider.
	AuxModel string
}

// PolicyLabel builds the settings' policy and returns its display name.
func (s Settings) PolicyLabel() (string, error) {
	p, err := policy.ByName(s.PolicyName, s.PolicyOptions)
	if err != nil {
		return "", err
	}
	return p.Name(), nil
}

// ParentConfig is what a run recorded in its config_json that a fork reuses.
type ParentConfig struct {
	System []string `json:"system"`
	Tools  []string `json:"tools"`
	// ToolSchemas are the tool definitions the parent sent (absent in runs
	// recorded before they were kept).
	ToolSchemas   []llm.ToolSchema `json:"tool_schemas"`
	MaxTurns      int              `json:"max_turns"`
	MaxTokens     int              `json:"max_tokens"`
	MaxDuration   string           `json:"max_duration"`
	NonStreaming  bool             `json:"non_streaming"`
	Root          string           `json:"root"`
	BaseURL       string           `json:"base_url"`
	Temperature   *float64         `json:"temperature"`
	ContextWindow int              `json:"context_window"`
	TargetTokens  int              `json:"target_tokens"`
	// PolicyName and PolicyOptions are recorded by af run and af fork from
	// schema version 2 on; older runs have only the display name in
	// runs.policy.
	PolicyName    string          `json:"policy_name"`
	PolicyOptions *policy.Options `json:"policy_options"`
	AuxModel      string          `json:"aux_model"`
	// PolicyOverhead is the Budget.Overhead the parent's policy saw; nil
	// for a run recorded before policies were given one (they saw 0).
	PolicyOverhead *int `json:"policy_overhead"`
}

// ForkOverhead is the Budget.Overhead to give a fork's policy so it sees what
// the parent's saw: adapter.Config treats a negative value as 0.
func (pc ParentConfig) ForkOverhead() int {
	if pc.PolicyOverhead == nil || *pc.PolicyOverhead <= 0 {
		return -1
	}
	return *pc.PolicyOverhead
}

// ParseParentConfig reads a run's config_json.
func ParseParentConfig(configJSON string) (ParentConfig, error) {
	var pc ParentConfig
	if err := json.Unmarshal([]byte(configJSON), &pc); err != nil {
		return ParentConfig{}, fmt.Errorf("fork: parent config: %w", err)
	}
	return pc, nil
}

// Duration returns the parent's MaxDuration, or def when it is not recorded.
func (pc ParentConfig) Duration(def time.Duration) time.Duration {
	if d, err := time.ParseDuration(pc.MaxDuration); err == nil && d > 0 {
		return d
	}
	return def
}

var maskName = regexp.MustCompile(`^mask\(keep=(-?\d+)\)$`)

// ParentPolicy recovers the policy name and options a run used: from
// config_json when recorded, otherwise from its display name for the built-in
// policies ("none", "mask(keep=N)", or any policy whose default options give
// that display name).
func ParentPolicy(run store.Run, pc ParentConfig) (string, policy.Options, error) {
	if pc.PolicyName != "" {
		var opts policy.Options
		if pc.PolicyOptions != nil {
			opts = *pc.PolicyOptions
		}
		return pc.PolicyName, opts, nil
	}
	if m := maskName.FindStringSubmatch(run.Policy); m != nil {
		keep, _ := strconv.Atoi(m[1])
		return "mask", policy.Options{MaskKeep: keep}, nil
	}
	for _, n := range policy.Names() {
		if p, err := policy.ByName(n, policy.Options{}); err == nil && p.Name() == run.Policy {
			return n, policy.Options{}, nil
		}
	}
	return "", policy.Options{}, fmt.Errorf("fork: cannot rebuild the parent's policy %q; pass --policy", run.Policy)
}

// Planned is one run of a plan.
type Planned struct {
	Index    int // 0-based position in the plan
	Settings Settings
	Repeat   int // 1-based
	Control  bool
	// Axes is the run's axes_json content: every key in AxisKeys.
	Axes map[string]any
	// Seed is the parent's rows with Step below the fork step, changed by
	// Edit when there is one, minus thinking rows when the model differs
	// from the parent's.
	Seed []ledger.Row
	// Edit is the context edit applied to the seed (nil for none) and
	// Effect what it did.
	Edit   *Edit
	Effect EditEffect
}

// Plan is the cross product of a Spec's axes, ready to run.
type Plan struct {
	Spec   Spec
	Parent store.Run
	Config ParentConfig
	// ParentSettings are the parent's settings with this environment's
	// endpoint (see NewPlan).
	ParentSettings Settings
	// MaxTurns is every run's turn limit (0 = the adapter's default) and
	// MaxTurnsFrom where it came from (see AxisMaxTurnsFrom).
	MaxTurns     int
	MaxTurnsFrom string
	Runs         []Planned
}

// ErrTooManyRuns is returned by NewPlan when the plan exceeds Spec.MaxRuns.
var ErrTooManyRuns = errors.New("fork: too many runs planned")

// NewPlan expands spec against the parent run and its rows. baseURL is the
// endpoint this environment uses (AF_BASE_URL): it stands in for the parent's
// endpoint wherever base_url is not varied, because the endpoint the parent
// recorded may not be reachable from here (a sandbox address, say). The plan
// is checked completely, including each run's seed, so that nothing about
// the request itself can fail once runs start.
func NewPlan(spec Spec, parent store.Run, rows []ledger.Row, baseURL string) (Plan, error) {
	if spec.At < 1 {
		return Plan{}, fmt.Errorf("fork: --at must be at least 1, got %d", spec.At)
	}
	switch spec.Mode {
	case adapter.ModeStep, adapter.ModeForward:
	default:
		return Plan{}, fmt.Errorf("fork: --mode must be %s or %s, got %q", adapter.ModeStep, adapter.ModeForward, spec.Mode)
	}
	if spec.Repeats < 1 {
		return Plan{}, fmt.Errorf("fork: --repeats must be at least 1, got %d", spec.Repeats)
	}
	if spec.MaxTurns < 0 {
		return Plan{}, fmt.Errorf("fork: --max-turns must be at least 0, got %d", spec.MaxTurns)
	}
	if spec.MaxRuns < 1 {
		return Plan{}, fmt.Errorf("fork: --max-runs must be at least 1, got %d", spec.MaxRuns)
	}
	pc, err := ParseParentConfig(parent.ConfigJSON)
	if err != nil {
		return Plan{}, err
	}
	ps := Settings{Model: parent.Model, BaseURL: baseURL, Temperature: pc.Temperature,
		TargetTokens: pc.TargetTokens, ContextWindow: pc.ContextWindow, AuxModel: pc.AuxModel}
	auxModel := spec.AuxModel
	if auxModel == "" {
		auxModel = pc.AuxModel
	}
	needParentPolicy := len(spec.Policies) == 0 || spec.Control
	pname, popts, perr := ParentPolicy(parent, pc)
	if perr != nil && needParentPolicy {
		return Plan{}, perr
	}
	ps.PolicyName, ps.PolicyOptions = pname, popts
	ps.PolicyOptions.AllowScript = spec.AllowScript

	seed := seedRows(rows, spec.At)
	if err := adapter.CheckSeed(seed, spec.At, false); err != nil {
		return Plan{}, fmt.Errorf("fork: cannot fork run %s at call %d: %w", parent.ID, spec.At, err)
	}

	policies := orParent(spec.Policies, ps.PolicyName)
	combos, err := endpointModels(spec, ps)
	if err != nil {
		return Plan{}, err
	}
	temps := []*float64{ps.Temperature}
	if len(spec.Temperatures) > 0 {
		temps = nil
		for _, t := range spec.Temperatures {
			temps = append(temps, &t)
		}
	}
	targets := orParent(spec.TargetTokens, ps.TargetTokens)
	windows := orParent(spec.ContextWindows, ps.ContextWindow)

	// Every edit is applied and checked now, so a bad one stops the plan
	// before any run is created.
	type editedSeed struct {
		edit   *Edit
		seed   []ledger.Row
		effect EditEffect
	}
	edits := []editedSeed{{seed: seed}}
	if len(spec.Edits) > 0 {
		edits = nil
		names := map[string]bool{}
		for i := range spec.Edits {
			e := &spec.Edits[i]
			if names[e.Name] {
				return Plan{}, fmt.Errorf("fork: two edits are named %q; each is one value of the edit axis", e.Name)
			}
			names[e.Name] = true
			edited, eff, err := ApplyEdit(seed, *e, nil)
			if err != nil {
				return Plan{}, fmt.Errorf("fork: %w", err)
			}
			if err := adapter.CheckSeed(edited, spec.At, false); err != nil {
				return Plan{}, fmt.Errorf("fork: edit %s: %w", e.Name, err)
			}
			edits = append(edits, editedSeed{edit: e, seed: edited, effect: eff})
		}
	}

	n := len(policies) * len(combos) * len(temps) * len(targets) * len(windows) * len(edits) * spec.Repeats
	if spec.Control {
		n += spec.Repeats
	}
	if n > spec.MaxRuns {
		return Plan{}, fmt.Errorf("%w: %d planned, --max-runs is %d", ErrTooManyRuns, n, spec.MaxRuns)
	}

	plan := Plan{Spec: spec, Parent: parent, Config: pc, ParentSettings: ps}
	plan.MaxTurns, plan.MaxTurnsFrom = forkTurns(spec, parent, pc)
	add := func(s Settings, ed editedSeed, repeat int, control bool) error {
		label, err := s.PolicyLabel()
		if err != nil {
			return fmt.Errorf("fork: %w", err)
		}
		runSeed, dropped := ed.seed, 0
		if s.Model != parent.Model {
			runSeed, dropped = dropThinking(ed.seed)
			if err := adapter.CheckSeed(runSeed, spec.At, false); err != nil {
				return fmt.Errorf("fork: seed without thinking rows for model %s: %w", s.Model, err)
			}
		}
		var temp any
		if s.Temperature != nil {
			temp = *s.Temperature
		}
		editName := NoEdit
		if ed.edit != nil {
			editName = ed.edit.Name
		}
		plan.Runs = append(plan.Runs, Planned{
			Index: len(plan.Runs), Settings: s, Repeat: repeat, Control: control, Seed: runSeed, Edit: ed.edit, Effect: ed.effect,
			Axes: map[string]any{
				AxisPolicy: label, AxisModel: s.Model, AxisBaseURL: RedactURL(s.BaseURL), AxisTemperature: temp,
				AxisTargetTokens: s.TargetTokens, AxisContextWindow: s.ContextWindow, AxisMode: spec.Mode,
				AxisRepeat: repeat, AxisControl: control, AxisDroppedThinking: dropped,
				AxisMaxTurns: plan.MaxTurns, AxisMaxTurnsFrom: plan.MaxTurnsFrom, AxisEdit: editName,
			},
		})
		return nil
	}
	for _, pol := range policies {
		opts := policyOptions(pol, ps, spec.MaskKeep, spec.PolicyOverrides)
		opts.AllowScript = spec.AllowScript
		for _, c := range combos {
			for _, t := range temps {
				for _, tg := range targets {
					for _, w := range windows {
						for _, ed := range edits {
							for r := 1; r <= spec.Repeats; r++ {
								s := Settings{PolicyName: pol, PolicyOptions: opts, Model: c.Model, BaseURL: c.BaseURL, Temperature: t,
									TargetTokens: tg, ContextWindow: w, AuxModel: auxModel}
								if err := add(s, ed, r, false); err != nil {
									return Plan{}, err
								}
							}
						}
					}
				}
			}
		}
	}
	if spec.Control {
		for r := 1; r <= spec.Repeats; r++ {
			if err := add(ps, editedSeed{seed: seed}, r, true); err != nil {
				return Plan{}, err
			}
		}
	}
	return plan, nil
}

// endpointModels returns the endpoint-and-model combinations to plan: the
// pairs when given, otherwise every model with every endpoint (each list
// defaulting to the parent's value), models outermost.
func endpointModels(spec Spec, ps Settings) ([]EndpointModel, error) {
	if len(spec.Pairs) > 0 {
		if len(spec.Models) > 0 || len(spec.BaseURLs) > 0 {
			return nil, errors.New("fork: give endpoint-and-model pairs, or models and endpoints, not both")
		}
		seen := map[EndpointModel]bool{}
		for _, p := range spec.Pairs {
			if p.BaseURL == "" || p.Model == "" {
				return nil, errors.New("fork: an endpoint-and-model pair needs both an endpoint and a model")
			}
			if seen[p] {
				return nil, fmt.Errorf("fork: the pair %s with model %s is listed twice", RedactURL(p.BaseURL), p.Model)
			}
			seen[p] = true
		}
		return append([]EndpointModel(nil), spec.Pairs...), nil
	}
	var out []EndpointModel
	for _, m := range orParent(spec.Models, ps.Model) {
		for _, u := range orParent(spec.BaseURLs, ps.BaseURL) {
			out = append(out, EndpointModel{BaseURL: u, Model: m})
		}
	}
	return out, nil
}

// forkTurns is a fork's turn limit: the flag when given, otherwise what the
// parent had left at the fork step. The parent's limit covers the calls of
// its own run, which start at its own fork step when it is itself a fork.
func forkTurns(spec Spec, parent store.Run, pc ParentConfig) (int, string) {
	if spec.MaxTurns > 0 {
		return spec.MaxTurns, MaxTurnsFlag
	}
	if pc.MaxTurns <= 0 {
		return 0, MaxTurnsDefault
	}
	first := max(parent.ForkStep, 1)
	return max(pc.MaxTurns-(spec.At-first), 1), MaxTurnsParentRemaining
}

// policyOptions returns the options for a policy of a non-control run: the
// parent's options when it is the parent's policy, otherwise defaults with
// MaskKeep 3 (af run's default); then the request's overrides.
func policyOptions(name string, parent Settings, maskKeep *int, overrides policy.Options) policy.Options {
	opts := policy.Options{MaskKeep: 3}
	if name == parent.PolicyName {
		opts = parent.PolicyOptions
	}
	if maskKeep != nil {
		opts.MaskKeep = *maskKeep
	}
	// Every other option is an int where 0 means the policy default, so a
	// non-zero override is one that was asked for. Reflection keeps options
	// the policies track adds later working without a change here.
	dst, src := reflect.ValueOf(&opts).Elem(), reflect.ValueOf(overrides)
	for i := range src.NumField() {
		if src.Type().Field(i).Name == "MaskKeep" || src.Field(i).Kind() != reflect.Int {
			continue
		}
		if v := src.Field(i).Int(); v != 0 {
			dst.Field(i).SetInt(v)
		}
	}
	// A script given for the fork replaces the parent's, for the script
	// policy only; other policies have no use for it.
	if name == policy.ScriptName && overrides.ScriptSource != "" {
		opts.ScriptSource = overrides.ScriptSource
	}
	return opts
}

func orParent[T any](vals []T, parent T) []T {
	if len(vals) == 0 {
		return []T{parent}
	}
	return vals
}

// seedRows returns the rows a fork at call step starts from: Step < step.
func seedRows(rows []ledger.Row, step int) []ledger.Row {
	var out []ledger.Row
	for _, r := range rows {
		if r.Step < step {
			out = append(out, r)
		}
	}
	return out
}

// dropThinking removes thinking and redacted-thinking rows: their
// signatures belong to the model that wrote them, and another model or
// provider may reject or misread them. Tool-call ids are kept as recorded.
func dropThinking(rows []ledger.Row) ([]ledger.Row, int) {
	out := make([]ledger.Row, 0, len(rows))
	for _, r := range rows {
		if r.Kind == ledger.KindThinking || r.Block.Type == llm.BlockThinking || r.Block.Type == llm.BlockRedactedThinking {
			continue
		}
		out = append(out, r)
	}
	return out, len(rows) - len(out)
}

// RedactURL drops credentials, query and fragment from a URL so it can be
// recorded or printed. A value that does not parse is reduced to its host
// and port.
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return adapter.EndpointOf(raw)
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return strings.TrimSpace(u.String())
}
