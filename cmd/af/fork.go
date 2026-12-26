package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

func init() {
	register("fork", cmdFork, "fork a recorded run at one call and vary policy, model, endpoint or sampling (a group)")
}

func cmdFork(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	from := fs.String("from", "", "run to fork (required)")
	at := fs.Int("at", 0, "the parent's call number to replace; 1 forks at the root (required)")
	policies := fs.String("policy", "", "comma list of policies to try: "+policyHelp()+" (default: the parent's)")
	models := fs.String("model", "", "comma list of models to try (default: the parent's)")
	baseURLs := fs.String("base-url", "", "comma list of endpoints to try (default: AF_BASE_URL); each is sent only its own key (AF_API_KEY to AF_BASE_URL's endpoint, AF_ENDPOINT_<n>_KEY to AF_ENDPOINT_<n>_URL)")
	pairs := fs.String("pairs", "", "comma list of endpoint=model pairs to try, in place of --model and --base-url, so only these combinations run; "+
		"endpoint is default (AF_BASE_URL), a name from AF_ENDPOINT_<n>_NAME, or a base URL")
	temps := fs.String("temperature", "", "comma list of temperatures to try (default: the parent's)")
	targets := fs.String("target-tokens", "", "comma list of policy target view sizes in tokens (default: the parent's)")
	windows := fs.String("context-window", "", "comma list of context windows passed to the policy (default: the parent's)")
	windowAlias := fs.String("window", "", "the same as --context-window (the name af run uses)")
	var maskKeep *int
	fs.Func("mask-keep", "mask policy: tool results kept full (default: the parent's when it used mask, else 3)", func(s string) error {
		n, err := strconv.Atoi(s)
		maskKeep = &n
		return err
	})
	var edits []fork.Edit
	fs.Func("edit", "PROOF OF CONCEPT: a context edit file (JSON) applied to the copied history before the first call; "+
		"repeat for more, each one value of the edit axis; the control is never edited", func(path string) error {
		raw, err := readEditFile(path)
		if err != nil {
			return err
		}
		e, err := fork.ParseEdit(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		edits = append(edits, e)
		return nil
	})
	sflags := addScriptFlags(fs)
	startedBy := addStartedByFlag(fs)
	cold := fs.Bool("cold", false, "do not prime any run's policy from the parent's recorded state, to show what priming changes")
	pflags := addPolicyFlags(fs) // single values applied to every non-control run's policy, not axes
	auxModel := fs.String("aux-model", "", "model for policies' own calls, on each run's endpoint (default: the parent's aux model, else the run's model)")
	mode := fs.String("mode", adapter.ModeStep, "step (one model call, no tools run) or forward (run on, executing tools against --root)")
	repeats := fs.Int("repeats", 1, "runs per combination")
	control := fs.Bool("control", false, "also run the parent's settings unchanged, --repeats times")
	group := fs.String("group", "", "join this existing group instead of creating one")
	label := fs.String("label", "", "label for a new group")
	maxRuns := fs.Int("max-runs", 12, "refuse a plan with more runs than this")
	parallel := fs.Int("parallel", 1, "runs at once (local servers usually serve one request at a time)")
	dryRun := fs.Bool("dry-run", false, "print the planned runs and their axes; call nothing, write nothing")
	root := fs.String("root", "", "corpus directory for the tools; required in forward mode and must hold the parent's corpus")
	maxTurns := fs.Int("max-turns", 0, "forward mode: maximum turns (default: the parent's limit minus the calls it made before --at, at least 1)")
	maxDuration := fs.Duration("max-duration", 0, "wall-clock limit per run (default: the parent's, else 15m)")
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("fork: unexpected argument %q", fs.Arg(0))
	}
	if *from == "" || *at == 0 {
		return errors.New("fork: --from and --at are required")
	}
	if *mode == adapter.ModeForward && *root == "" {
		return errors.New("fork: forward mode executes tools, so it needs --root (the parent's corpus)")
	}
	if err := checkStartedBy(*startedBy); err != nil {
		return fmt.Errorf("fork: %w", err)
	}
	overrides, err := pflags.options(0)
	if err != nil {
		return fmt.Errorf("fork: %w", err)
	}
	// A script given here is for the runs whose policy is script; the
	// control keeps the parent's. Without one, a script run reuses the
	// parent's recorded script.
	if overrides.ScriptSource, err = sflags.source(); err != nil {
		return fmt.Errorf("fork: %w", err)
	}
	if *windows != "" && *windowAlias != "" && *windows != *windowAlias {
		return errors.New("fork: --context-window and --window disagree; give one")
	}
	if *windows == "" {
		*windows = *windowAlias
	}
	endpoints := endpointsFromEnv(os.Getenv)
	pairList, err := parsePairs(*pairs, endpoints)
	if err != nil {
		return fmt.Errorf("fork: --pairs: %w", err)
	}
	spec := fork.Spec{From: *from, At: *at, Policies: splitList(*policies), Models: splitList(*models),
		BaseURLs: splitList(*baseURLs), Pairs: pairList, MaskKeep: maskKeep, PolicyOverrides: overrides, AuxModel: *auxModel, MaxTurns: *maxTurns,
		Mode: *mode, Repeats: *repeats, Control: *control, GroupID: *group, Label: *label, MaxRuns: *maxRuns, Edits: edits,
		AllowScript: *sflags.allow, StartedBy: *startedBy}
	if spec.Temperatures, err = parseList(*temps, parseTemperature); err != nil {
		return fmt.Errorf("fork: --temperature: %w", err)
	}
	if spec.TargetTokens, err = parseList(*targets, parseCount); err != nil {
		return fmt.Errorf("fork: --target-tokens: %w", err)
	}
	if spec.ContextWindows, err = parseList(*windows, parseCount); err != nil {
		return fmt.Errorf("fork: --context-window: %w", err)
	}
	db, ctx, err := openForkStore(ctx, *dbPath, *dryRun)
	if err != nil {
		return err
	}
	defer db.Close()

	parent, err := db.FindRun(ctx, *from)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("fork: no run %q", *from)
	}
	if err != nil {
		return err
	}
	rows, err := db.Rows(ctx, parent.ID)
	if err != nil {
		return err
	}
	envURL := os.Getenv("AF_BASE_URL")
	plan, err := fork.NewPlan(spec, parent, rows, envURL)
	if err != nil {
		return err
	}
	if overrides.ScriptSource != "" && !slices.ContainsFunc(plan.Runs, func(p fork.Planned) bool {
		return !p.Control && p.Settings.PolicyName == policy.ScriptName
	}) {
		return fmt.Errorf("fork: --policy-script is for runs with --policy %s, and no run here uses it", policy.ScriptName)
	}
	if err := boardForkable(plan); err != nil {
		return err
	}
	varied := plannedVaried(plan)
	sched := "sequential"
	if *parallel > 1 {
		sched = fmt.Sprintf("up to %d at once", *parallel)
	}
	fmt.Fprintf(out, "fork of %s at call %d: %d runs planned, mode %s, %s\n", parent.ID, *at, len(plan.Runs), *mode, sched)
	printEditEffects(out, plan)
	if *dryRun {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		for _, p := range plan.Runs {
			note := ""
			if p.Settings.BaseURL == "" {
				note = "  (no endpoint: set AF_BASE_URL or pass --base-url)"
			} else if keyFor(endpoints, p.Settings.BaseURL) == "" {
				note = "  (no key: no endpoint in the environment with a key has this address)"
			}
			fmt.Fprintf(tw, "#%d\t%s%s\n", p.Index+1, axesLine(p.Axes, fork.AxisKeys), note)
		}
		tw.Flush()
		fmt.Fprintln(out, "dry run: nothing was called or written")
		return nil
	}

	toolRoot, cleanup, err := forkRoot(*root, *mode)
	if err != nil {
		return err
	}
	defer cleanup()
	selected, err := forkTools(ctx, db, plan, toolRoot)
	if err != nil {
		return err
	}
	if d := toolDrift(selected, plan.Config.ToolSchemas); d != "" {
		fmt.Fprintf(out, "WARNING: %s, so the forks' requests are not the parent's and differences may come from the tools\n", d)
	}
	recordedRoot := ""
	if *root != "" {
		recordedRoot = toolRoot.Dir()
		if plan.Config.Root != "" && filepath.Clean(plan.Config.Root) != recordedRoot {
			fmt.Fprintf(out, "note: the parent recorded root %s; tools here use %s, which must hold the same corpus\n", plan.Config.Root, recordedRoot)
		}
	}

	grp, outcomes, err := fork.Execute(ctx, plan, fork.Options{
		Store: db,
		NewProvider: func(baseURL, model string) (llm.Provider, error) {
			// Each endpoint gets its own key and no other (keyFor); every
			// key is redacted from every endpoint's responses.
			key := keyFor(endpoints, baseURL)
			if key == "" {
				key = "none"
			}
			return llm.NewProvider(providerConfigRedacting(baseURL, key, model, endpointKeys(endpoints)))
		},
		Tools: selected, Root: recordedRoot, WorkingDir: toolRoot.Dir(), Parallel: *parallel,
		MaxDuration: *maxDuration, Cold: *cold,
		OnGroup: func(g store.Group) { fmt.Fprintf(out, "group: %s\n", g.ID) },
		OnDone:  func(o fork.Outcome) { printOutcome(out, o, varied) },
	})
	if grp.ID != "" && len(outcomes) < len(plan.Runs) {
		fmt.Fprintf(out, "stopped: %d of %d planned runs were started\n", len(outcomes), len(plan.Runs))
	}
	for _, o := range outcomes {
		if o.Planned.Control {
			controlWarning(out, o.RunID, o.View)
		}
	}
	return err
}

// controlWarning says plainly when a control run did not see the parent's
// view at the fork step.
func controlWarning(out io.Writer, runID string, v *fork.ViewCheck) {
	switch {
	case v == nil:
	case v.Same == nil:
		fmt.Fprintf(out, "note: could not check whether control run %s saw the parent's view (%s)\n", runID, v.Difference)
	case !*v.Same:
		fmt.Fprintf(out, "WARNING: control run %s did not see the parent's view at the fork step, so the fork point itself was not "+
			"reproduced and differences between these runs cannot be put down to the axes alone (%s)\n", runID, v.Difference)
	}
}

// readEditFile reads an edit file, refusing one too large to be an edit.
func readEditFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("%s: an edit file is at most 1 MiB", path)
	}
	return raw, nil
}

// printEditEffects says what each edit does to the seed, once per edit.
func printEditEffects(out io.Writer, plan fork.Plan) {
	seen := map[string]bool{}
	for _, p := range plan.Runs {
		if p.Edit == nil || seen[p.Edit.Name] {
			continue
		}
		seen[p.Edit.Name] = true
		fmt.Fprintf(out, "edit %s (sha256 %s): %s\n", p.Edit.Name, p.Edit.SHA256[:12], p.Effect.Summary())
	}
}

// forkRoot opens the tools' root: the given corpus, or in step mode with no
// --root an empty temporary directory (step mode never executes a tool; the
// tools are needed only for their definitions).
func forkRoot(dir, mode string) (*tools.Root, func(), error) {
	if dir != "" {
		r, err := tools.NewRoot(dir, tools.Limits{})
		if err != nil {
			return nil, nil, err
		}
		return r, func() { r.Close() }, nil
	}
	if mode != adapter.ModeStep {
		return nil, nil, errors.New("fork: --root is required")
	}
	tmp, err := os.MkdirTemp("", "af-fork-")
	if err != nil {
		return nil, nil, err
	}
	r, err := tools.NewRoot(tmp, tools.Limits{})
	if err != nil {
		os.RemoveAll(tmp)
		return nil, nil, err
	}
	return r, func() { r.Close(); os.RemoveAll(tmp) }, nil
}

// sameEndpoint reports whether two URLs name the same scheme, host and port.
func sameEndpoint(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || ua.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// plannedVaried returns the axis keys whose values differ across a plan,
// always including repeat when there are repeats and control when set.
func plannedVaried(plan fork.Plan) []string {
	var out []string
	for _, k := range fork.AxisKeys {
		seen := map[string]bool{}
		for _, p := range plan.Runs {
			seen[fork.FormatAxis(p.Axes[k])] = true
		}
		if len(seen) > 1 {
			out = append(out, k)
		}
	}
	return out
}

func axesLine(axes map[string]any, keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fork.FormatAxis(axes[k]))
	}
	return strings.Join(parts, "  ")
}

func printOutcome(out io.Writer, o fork.Outcome, varied []string) {
	reason := string(o.Result.Reason)
	if reason == "" {
		reason = string(adapter.ReasonBenchError)
	}
	line := fmt.Sprintf("%s  %s  reason=%s  prime=%s  view=%s  same=%s  next: %s", o.RunID, axesLine(o.Planned.Axes, varied), reason,
		orDash(fork.PrimeKind(o.Prime)), o.View.Text(), sameText(o.SameAsParent), o.Action.Summary(100))
	if o.Err != nil {
		line += "  bench error: " + o.Err.Error()
	} else if o.Result.Err != nil {
		line += "  error: " + clip(o.Result.Err.Error(), 200)
	}
	fmt.Fprintln(out, line)
	if fork.PrimeKind(o.Prime) == "cold-failed" {
		fmt.Fprintf(out, "    prime: %s\n", o.Prime)
	}
	if o.View != nil && o.View.Difference != "" {
		fmt.Fprintf(out, "    view: %s\n", o.View.Difference)
	}
}

func sameText(p *bool) string {
	switch {
	case p == nil:
		return "-"
	case *p:
		return "yes"
	}
	return "no"
}

func parseList[T any](s string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, item := range splitList(s) {
		v, err := parse(item)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// parseCount reads a token count: a whole number, at least 0.
func parseCount(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("want a whole number of at least 0, got %q", s)
	}
	return n, nil
}
