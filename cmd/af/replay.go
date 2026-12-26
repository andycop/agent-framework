package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/replay"
	"github.com/andycop/agent-framework/store"
)

func init() {
	register("replay", cmdReplay, "re-project a recorded run through another policy, without model calls")
}

func cmdReplay(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	name := fs.String("policy", "", "context policy: "+policyHelp()+
		"; a script replay without --policy-script reuses the recorded run's script")
	keep := fs.Int("mask-keep", 3, "mask policy: tool results kept full")
	pflags := addPolicyFlags(fs)
	sflags := addScriptFlags(fs)
	target := fs.Int("target-tokens", -1, "target view size in tokens passed to the policy (default: the recorded run's)")
	targetAlias := fs.Int("target", -1, "deprecated alias of --target-tokens")
	window := fs.Int("context-window", -1, "context window in tokens passed to the policy (default: the recorded run's)")
	windowAlias := fs.Int("window", -1, "the same as --context-window (the name af run uses)")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("replay: run id required")
	}
	if *name == "" {
		return errors.New("replay: --policy required")
	}
	opts, err := pflags.options(*keep)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	for _, pair := range [][2]*int{{target, targetAlias}, {window, windowAlias}} {
		if *pair[0] >= 0 && *pair[1] >= 0 && *pair[0] != *pair[1] {
			return errors.New("replay: a flag and its alias disagree (--target-tokens/--target or --context-window/--window); give one")
		}
		if *pair[0] < 0 {
			*pair[0] = *pair[1]
		}
	}
	if opts.ScriptSource, err = sflags.source(); err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	if opts.ScriptSource != "" && *name != policy.ScriptName {
		return fmt.Errorf("replay: --policy-script is for --policy %s", policy.ScriptName)
	}
	opts.AllowScript = *sflags.allow
	r, err := db.GetRun(ctx, id)
	if err != nil {
		return err
	}
	rc, err := fork.ParseParentConfig(r.ConfigJSON)
	if err != nil {
		return err
	}
	if *name == policy.ScriptName && opts.ScriptSource == "" {
		// Reuse the recorded run's script, when it ran one.
		if rc.PolicyName == policy.ScriptName && rc.PolicyOptions != nil {
			opts.ScriptSource = rc.PolicyOptions.ScriptSource
		}
		if opts.ScriptSource == "" {
			return fmt.Errorf("replay: run %s did not use a script; give --policy-script FILE", id)
		}
	}
	p, err := policy.ByName(*name, opts)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	budget := policy.Budget{ContextWindow: rc.ContextWindow, Target: rc.TargetTokens}
	if *target >= 0 {
		budget.Target = *target
	}
	if *window >= 0 {
		budget.ContextWindow = *window
	}
	rows, err := db.Rows(ctx, id)
	if err != nil {
		return err
	}
	calls, err := db.Calls(ctx, id)
	if err != nil {
		return err
	}
	// The overhead (system prompt and tool definitions) is the same for
	// every call of a run; take it from the first call that recorded it.
	for _, c := range calls {
		if c.EstOverheadTokens > 0 {
			budget.Overhead = c.EstOverheadTokens
			break
		}
	}
	// A fork's calls start at its fork step, so the last call's number, not
	// the count of calls, is how far to replay.
	lastStep := 0
	if len(calls) > 0 {
		lastStep = calls[len(calls)-1].Step
	}
	steps, err := replay.Run(ctx, rows, p, budget, ledger.EstimateCounter{}, lastStep)
	if err != nil {
		return err
	}
	return PrintReplay(out, r, p.Name(), replay.ModelNote(p), budget, steps, calls)
}

// PrintReplay renders replay steps next to what the run actually sent, then
// each step's notes (the policy's reasons, including its fallbacks).
func PrintReplay(out io.Writer, r store.Run, policyName, modelNote string, budget policy.Budget, steps []replay.Step, calls []store.Call) error {
	fmt.Fprintf(out, "replay of run %s (recorded with %s) through %s; no model calls\n", r.ID, r.Policy, policyName)
	if modelNote != "" {
		fmt.Fprintln(out, modelNote)
	}
	fmt.Fprintf(out, "budget: target %d, context window %d, overhead %d estimated tokens\n\n", budget.Target, budget.ContextWindow, budget.Overhead)
	recorded := map[int]int{}
	for _, c := range calls {
		recorded[c.Step] = c.EstViewTokens
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STEP\tROWS\tFULL\tVIEW\tRECORDED_VIEW\tCHANGES")
	totalFull, totalView := 0, 0
	for _, s := range steps {
		var ch []string
		for _, c := range s.Changes {
			from := string(c.From)
			if from == "" {
				from = "new"
			}
			ch = append(ch, fmt.Sprintf("%s %s->%s", c.RowID, from, c.To))
		}
		changes := strings.Join(ch, ", ")
		if s.PolicyError != "" {
			changes = "policy error: " + s.PolicyError
		}
		if changes == "" {
			changes = "-"
		}
		rec := "-"
		if v, ok := recorded[s.Step]; ok {
			rec = fmt.Sprint(v)
		}
		fmt.Fprintf(tw, "%d\t%d\t%d\t%d\t%s\t%s\n", s.Step, s.Rows, s.FullTokens, s.ViewTokens, rec, changes)
		totalFull += s.FullTokens
		totalView += s.ViewTokens
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\ntotal over %d steps: full %d, view %d estimated tokens\n", len(steps), totalFull, totalView)
	header := false
	for _, s := range steps {
		if len(s.Notes) == 0 {
			continue
		}
		if !header {
			fmt.Fprintln(out, "\nnotes:")
			header = true
		}
		fmt.Fprintf(out, "  step %d: %s\n", s.Step, strings.Join(s.Notes, "; "))
	}
	return nil
}
