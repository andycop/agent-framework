package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Options configure Execute.
type Options struct {
	Store store.JobStore
	// NewProvider returns the client for one endpoint and model. The caller
	// decides here which key, if any, each endpoint gets; Execute never sees
	// a key.
	NewProvider func(baseURL, model string) (llm.Provider, error)
	// Tools are offered to every run. In forward mode they execute against
	// the corpus root, so they must be bound to the same corpus as the
	// parent's; in step mode they are never executed.
	Tools      []tool.CoreTool
	Root       string // recorded in each run's config_json
	WorkingDir string
	// Parallel is how many runs go at once; below 1 means 1. Local model
	// servers usually serve one request at a time.
	Parallel int
	// Cold leaves every run's policy unprimed, even the parent's own, to
	// show what priming changes (af fork --cold).
	Cold bool
	// MaxTurns and MaxDuration override the plan's limits when above 0
	// (prefer Spec.MaxTurns, which the plan and its axes show from the start).
	MaxTurns    int
	MaxDuration time.Duration
	// OnGroup is called once the group row exists, before any run starts.
	OnGroup func(store.Group)
	// OnDone is called after each run, one call at a time, in the order runs
	// finish.
	OnDone func(Outcome)
	// RunIDBase prefixes the run ids ("<base>-01", ...); empty means
	// adapter.NewRunID(). GroupID names a new group; empty means "g" plus a
	// fresh run id. Both are for tests.
	RunIDBase string
	GroupID   string
}

// Outcome is one finished run of a plan.
type Outcome struct {
	Planned Planned
	RunID   string
	Result  adapter.Result
	// Action is what the run did at the fork step, and SameAsParent whether
	// that equals the parent's recorded action (nil when either is missing).
	Action       Action
	SameAsParent *bool
	// View says whether the run's first request showed the model the same
	// context as the parent's at the fork step (see ViewCheck). Also
	// recorded in the run's config_json. Nil only when the check could not
	// be made at all (a store failure, joined into Err).
	View *ViewCheck
	// Prime is how the run's policy started (config_json policy_prime):
	// PrimePrimed, PrimeStateless, PrimeColdPolicy, PrimeColdOff, or
	// PrimeColdPrefix plus why priming failed. See PrimeKind.
	Prime string
	// Err is a failure of the bench itself (a store write, say). The run is
	// recorded with it either way.
	Err error
}

// DefaultMaxDuration bounds a forked run whose parent recorded no limit.
const DefaultMaxDuration = 15 * time.Minute

// Execute runs a plan. It first builds a client for every endpoint and model
// in the plan, then creates the group (or checks the one being joined), so
// the group row exists before any run starts and a launcher can watch it. A
// run that fails is recorded with its error and the others carry on. The
// returned error joins every bench failure; model and tool errors are run
// outcomes, not errors. When ctx is cancelled, runs already going end as
// aborted (and are recorded so) and runs not yet started are skipped; the
// outcomes, in plan order, cover only the runs that started.
func Execute(ctx context.Context, plan Plan, opts Options) (store.Group, []Outcome, error) {
	if opts.Store == nil || opts.NewProvider == nil {
		return store.Group{}, nil, errors.New("fork: Store and NewProvider are required")
	}
	type key struct{ url, model string }
	providers := map[key]llm.Provider{}
	for _, p := range plan.Runs {
		if p.Settings.BaseURL == "" {
			return store.Group{}, nil, errors.New("fork: no endpoint: set AF_BASE_URL or pass --base-url")
		}
		for _, model := range []string{p.Settings.Model, p.Settings.AuxModel} {
			k := key{p.Settings.BaseURL, model}
			if _, ok := providers[k]; ok || model == "" {
				continue
			}
			prov, err := opts.NewProvider(k.url, k.model)
			if err != nil {
				return store.Group{}, nil, fmt.Errorf("fork: client for %s: %w", RedactURL(k.url), err)
			}
			providers[k] = prov
		}
	}
	group, err := ensureGroup(ctx, opts, plan)
	if err != nil {
		return store.Group{}, nil, err
	}
	for _, e := range plan.Spec.Edits {
		if err := opts.Store.RecordGroupEdit(ctx, store.GroupEdit{GroupID: group.ID, SHA256: e.SHA256, Name: e.Name,
			Note: e.Note, JSON: string(e.Raw)}); err != nil {
			return group, nil, fmt.Errorf("fork: record edit %s: %w", e.Name, err)
		}
	}
	if opts.OnGroup != nil {
		opts.OnGroup(group)
	}

	prime, err := parentRecord(ctx, opts.Store, plan)
	if err != nil {
		return group, nil, err
	}
	parentRows, err := opts.Store.RowsAtStep(ctx, plan.Parent.ID, plan.Spec.At)
	if err != nil {
		return group, nil, err
	}
	parentAction := ActionAt(parentRows, plan.Spec.At)

	base := opts.RunIDBase
	if base == "" {
		base = adapter.NewRunID()
	}
	maxTurns := plan.MaxTurns
	if opts.MaxTurns > 0 && opts.MaxTurns != maxTurns {
		// An override given here rather than in the Spec: record it as such.
		maxTurns = opts.MaxTurns
		plan.Runs = append([]Planned(nil), plan.Runs...) // the caller's plan is left as it was
		for i := range plan.Runs {
			axes := make(map[string]any, len(plan.Runs[i].Axes))
			for k, v := range plan.Runs[i].Axes {
				axes[k] = v
			}
			axes[AxisMaxTurns], axes[AxisMaxTurnsFrom] = maxTurns, MaxTurnsFlag
			plan.Runs[i].Axes = axes
		}
	}
	maxDuration := plan.Config.Duration(DefaultMaxDuration)
	if opts.MaxDuration > 0 {
		maxDuration = opts.MaxDuration
	}
	parallel := max(opts.Parallel, 1)

	outcomes := make([]Outcome, len(plan.Runs))
	var mu sync.Mutex
	var errs []error
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(parallel, len(plan.Runs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					continue // cancelled: runs not yet started are skipped
				}
				p := plan.Runs[i]
				var aux llm.Provider // nil: the adapter uses the run's provider
				if p.Settings.AuxModel != "" {
					aux = providers[key{p.Settings.BaseURL, p.Settings.AuxModel}]
				}
				o := runOne(ctx, plan, p, fmt.Sprintf("%s-%02d", base, i+1), group.ID,
					providers[key{p.Settings.BaseURL, p.Settings.Model}], aux, prime, opts, maxTurns, maxDuration)
				if err := checkView(context.WithoutCancel(ctx), opts.Store, plan, &o); err != nil {
					o.Err = errors.Join(o.Err, err)
				}
				if rows, err := opts.Store.RowsAtStep(context.WithoutCancel(ctx), o.RunID, plan.Spec.At); err == nil {
					o.Action = ActionAt(rows, plan.Spec.At)
					if !o.Action.Missing && !parentAction.Missing {
						same := o.Action.Equal(parentAction)
						o.SameAsParent = &same
					}
				}
				mu.Lock()
				outcomes[i] = o
				if o.Err != nil {
					errs = append(errs, fmt.Errorf("run %s: %w", o.RunID, o.Err))
				}
				if opts.OnDone != nil {
					opts.OnDone(o)
				}
				mu.Unlock()
			}
		}()
	}
	for i := range plan.Runs {
		if ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	done := make([]Outcome, 0, len(outcomes))
	for _, o := range outcomes {
		if o.RunID != "" {
			done = append(done, o)
		}
	}
	return group, done, errors.Join(errs...)
}

// ensureGroup creates the plan's group, or checks that the group being
// joined forked from the same parent call.
func ensureGroup(ctx context.Context, opts Options, plan Plan) (store.Group, error) {
	if id := plan.Spec.GroupID; id != "" {
		g, err := opts.Store.GetGroup(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return store.Group{}, fmt.Errorf("fork: no group %q to join", id)
		}
		if err != nil {
			return store.Group{}, err
		}
		if g.ParentRunID != "" && (g.ParentRunID != plan.Parent.ID || g.ForkStep != plan.Spec.At) {
			return store.Group{}, fmt.Errorf("fork: group %s forks run %s at call %d, not run %s at call %d",
				id, g.ParentRunID, g.ForkStep, plan.Parent.ID, plan.Spec.At)
		}
		return g, nil
	}
	id := opts.GroupID
	if id == "" {
		id = "g" + adapter.NewRunID()
	}
	g := store.Group{ID: id, CreatedAt: time.Now(), Label: plan.Spec.Label, ParentRunID: plan.Parent.ID,
		ForkStep: plan.Spec.At, SpecJSON: specJSON(plan)}
	if err := opts.Store.CreateGroup(ctx, g); err != nil {
		return store.Group{}, fmt.Errorf("fork: create group: %w", err)
	}
	return g, nil
}

// specJSON records the request that made a group. Endpoints are redacted.
func specJSON(plan Plan) string {
	s := plan.Spec
	urls := make([]string, len(s.BaseURLs))
	for i, u := range s.BaseURLs {
		urls[i] = RedactURL(u)
	}
	var pairs []map[string]string
	for _, p := range s.Pairs {
		pairs = append(pairs, map[string]string{"base_url": RedactURL(p.BaseURL), "model": p.Model})
	}
	raw, _ := json.Marshal(map[string]any{
		"pairs": pairs, "from": s.From, "at": s.At, "mode": s.Mode, "repeats": s.Repeats, "control": s.Control,
		"policies": s.Policies, "models": s.Models, "base_urls": urls, "temperatures": s.Temperatures,
		"target_tokens": s.TargetTokens, "context_windows": s.ContextWindows, "mask_keep": s.MaskKeep,
		"policy_overrides": s.PolicyOverrides, "aux_model": s.AuxModel, "edits": editRefs(s.Edits),
		"max_runs": s.MaxRuns, "planned_runs": len(plan.Runs),
		ConfigStartedBy: omitEmpty(s.StartedBy),
	})
	return string(raw)
}

// recordPinUse refines a primed run's policy_prime with whether the first
// request used the parent's pinned decisions, for policies that say.
func recordPinUse(ctx context.Context, db store.JobStore, runID string, pol policy.ContextPolicy) error {
	pr, ok := pol.(policy.PinReporter)
	if !ok || runID == "" {
		return nil
	}
	run, err := db.GetRun(ctx, runID)
	if err != nil || ParsePrimeNote(run.ConfigJSON) != PrimePrimed {
		return err
	}
	note := PrimePrimedUsed
	if used, why := pr.PinReport(); !used {
		note = PrimePrimedUnusedPrefix + why
	}
	return db.MergeRunConfig(context.WithoutCancel(ctx), runID, map[string]any{ConfigPolicyPrime: note})
}

func isPrimer(p policy.ContextPolicy) bool {
	_, ok := p.(policy.Primer)
	return ok
}

// omitEmpty is nil for "" so JSON records null rather than an empty label.
func omitEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// editRefs names a spec's edits for the group's spec_json.
func editRefs(edits []Edit) []map[string]string {
	out := []map[string]string{}
	for _, e := range edits {
		out = append(out, map[string]string{"name": e.Name, "sha256": e.SHA256})
	}
	return out
}

// checkView compares the run's first view with the parent's and records the
// result in the run's config_json.
func checkView(ctx context.Context, db store.JobStore, plan Plan, o *Outcome) error {
	if _, err := db.GetRun(ctx, o.RunID); err != nil {
		return nil // the run was never created; there is nothing to check
	}
	c, err := CheckView(ctx, db, plan.Parent.ID, o.RunID, plan.Spec.At)
	if err != nil {
		return fmt.Errorf("view check: %w", err)
	}
	o.View = &c
	if r, err := db.GetRun(ctx, o.RunID); err == nil {
		o.Prime = ParsePrimeNote(r.ConfigJSON)
	}
	kv := map[string]any{ConfigViewSame: c.Same, ConfigViewDifference: c.Difference}
	if c.Where != "" {
		kv[ConfigViewWhere] = c.Where
	}
	return db.MergeRunConfig(ctx, o.RunID, kv)
}

// parentRecord is the parent's policy state for priming a fork's policy:
// its recorded decisions at each of its calls up to the fork step, and the
// budget its policy saw.
func parentRecord(ctx context.Context, db store.JobStore, plan Plan) (policy.Recorded, error) {
	pc := plan.Config
	rec := policy.Recorded{Policy: plan.Parent.Policy, ForkStep: plan.Spec.At,
		Budget: policy.Budget{ContextWindow: pc.ContextWindow, Target: pc.TargetTokens}}
	if pc.PolicyOverhead != nil && *pc.PolicyOverhead > 0 {
		rec.Budget.Overhead = *pc.PolicyOverhead
	}
	calls, err := db.Calls(ctx, plan.Parent.ID)
	if err != nil {
		return rec, err
	}
	for _, c := range calls {
		if c.Step > plan.Spec.At {
			break
		}
		ds, err := db.Decisions(ctx, plan.Parent.ID, c.Step)
		if err != nil {
			return rec, err
		}
		rec.Steps = append(rec.Steps, policy.RecordedStep{Step: c.Step, Decisions: ds})
	}
	return rec, nil
}

func runOne(ctx context.Context, plan Plan, p Planned, runID, groupID string, prov, aux llm.Provider, prime policy.Recorded, opts Options,
	maxTurns int, maxDuration time.Duration) Outcome {
	o := Outcome{Planned: p, RunID: runID}
	s := p.Settings
	pol, err := policy.ByName(s.PolicyName, s.PolicyOptions) // a fresh policy per run: policies may cache
	var rec *policy.Recorded
	extra := map[string]any{
		"root": opts.Root, "base_url": RedactURL(s.BaseURL),
		"policy_name": s.PolicyName, "policy_options": s.PolicyOptions,
	}
	if plan.Spec.StartedBy != "" {
		extra[ConfigStartedBy] = plan.Spec.StartedBy
	}
	if sp, ok := pol.(interface{ SHA256() string }); ok && err == nil {
		extra[ConfigPolicyScriptSHA256] = sp.SHA256()
	}
	switch {
	case err != nil:
	case pol.Name() != plan.Parent.Policy:
		// A different policy (or options) starts cold, which is the point.
		extra[ConfigPolicyPrime] = PrimeColdPolicy
	case p.Edit != nil && isPrimer(pol):
		// A stateful policy on an edited seed decides afresh (see
		// PrimeColdEdit); a stateless one has nothing to prime and the
		// adapter records "stateless" as usual.
		extra[ConfigPolicyPrime] = PrimeColdEdit
	case opts.Cold:
		extra[ConfigPolicyPrime] = PrimeColdOff
	default:
		// The parent's own policy: prime it to continue where the parent's
		// was; the adapter records the outcome.
		rec = &prime
	}
	if p.Edit != nil {
		extra[ConfigEdit], extra[ConfigEditSHA256] = p.Edit.Name, p.Edit.SHA256
		extra[ConfigEditSummary], extra[ConfigEditDropped] = p.Effect.Summary(), p.Effect.Dropped
	}
	if err == nil {
		o.Result, err = adapter.Run(ctx, adapter.Config{
			Provider: prov, Model: s.Model, Store: opts.Store, Policy: pol, Tools: opts.Tools,
			System: plan.Config.System, Task: plan.Parent.Task,
			Budget:   policy.Budget{ContextWindow: s.ContextWindow, Target: s.TargetTokens, Overhead: plan.Config.ForkOverhead()},
			MaxTurns: maxTurns, MaxTokens: plan.Config.MaxTokens, MaxDuration: maxDuration,
			NonStreaming: plan.Config.NonStreaming, WorkingDir: opts.WorkingDir, Temperature: s.Temperature,
			Seed: p.Seed, Prime: rec, ParentRunID: plan.Parent.ID, ForkStep: plan.Spec.At, GroupID: groupID,
			Axes: p.Axes, Mode: plan.Spec.Mode, Endpoint: s.BaseURL, AuxProvider: aux, AuxModel: s.AuxModel,
			Extra: extra,
			RunID: runID,
		})
	}
	// Everything that could stop adapter.Run before it records the run
	// (mode, seed, axes, policy) was checked by NewPlan, so a failure here
	// is a model or tool error recorded on the run, or a store failure.
	o.Err = err
	if err == nil && rec != nil {
		o.Err = recordPinUse(ctx, opts.Store, o.Result.RunID, pol)
	}
	return o
}
