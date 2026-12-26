package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/tools"
)

func init() {
	register("run", cmdRun, "run one agent on a task against a read-only directory (needs AF_BASE_URL, AF_MODEL)")
}

func cmdRun(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	task := fs.String("task", "", "task text for the agent")
	root := fs.String("root", "", "directory the read-only tools may access")
	pol := fs.String("policy", "none", "context policy: "+policyHelp())
	maskKeep := fs.Int("mask-keep", 3, "mask policy: tool results kept full")
	maxTurns := fs.Int("max-turns", 30, "maximum tool turns (at least 1)")
	maxDuration := fs.Duration("max-duration", 15*time.Minute, "wall-clock limit for the whole run, e.g. 90s or 15m (must be above zero)")
	maxTokens := fs.Int("max-tokens", 4096, "output token cap per model call")
	window := fs.Int("window", 0, "model context window in tokens, passed to the policy (0 = unknown)")
	windowAlias := fs.Int("context-window", 0, "the same as --window (the name af fork and af replay use)")
	targetTokens := fs.Int("target-tokens", 0, "target view size in tokens, passed to the policy (0 = none)")
	targetAlias := fs.Int("target", 0, "deprecated alias of --target-tokens")
	pflags := addPolicyFlags(fs)
	sflags := addScriptFlags(fs)
	startedBy := addStartedByFlag(fs)
	auxModel := fs.String("aux-model", "", "model for the calls a policy makes (summarise, curate), on the same endpoint (default: the run's model)")
	nonStream := fs.Bool("non-streaming", false, "use non-streaming requests")
	toolList := fs.String("tools", "", "comma-separated tools to offer (default: "+strings.Join(tools.DefaultNames(), ",")+
		"; all: "+strings.Join(tools.Names(), ",")+")")
	var temperature *float64
	fs.Func("temperature", "sampling temperature sent with every call (default: the server's)", func(s string) error {
		t, err := parseTemperature(s)
		temperature = &t
		return err
	})
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := checkRunFlags(*task, *root, *maxTurns, *maxDuration); err != nil {
		return err
	}
	if err := checkStartedBy(*startedBy); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	baseURL, model, key := os.Getenv("AF_BASE_URL"), os.Getenv("AF_MODEL"), os.Getenv("AF_API_KEY")
	if baseURL == "" || model == "" {
		return errors.New("run: set AF_BASE_URL and AF_MODEL (and AF_API_KEY if the endpoint needs one)")
	}
	if key == "" {
		// Norma falls back to OPENAI_API_KEY when the key is empty; a local
		// server needs no key, so send a placeholder rather than leak one.
		key = "none"
	}
	target := *targetTokens
	if target == 0 {
		target = *targetAlias
	}
	if target < 0 || *targetAlias < 0 {
		return fmt.Errorf("run: --target-tokens must be at least 0, got %d", target)
	}
	if *window != 0 && *windowAlias != 0 && *window != *windowAlias {
		return fmt.Errorf("run: --window %d and --context-window %d disagree; give one", *window, *windowAlias)
	}
	if *window == 0 {
		*window = *windowAlias
	}
	if *window < 0 {
		return fmt.Errorf("run: --window must be at least 0, got %d", *window)
	}
	popts, err := pflags.options(*maskKeep)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if popts.ScriptSource, err = sflags.source(); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	switch {
	case popts.ScriptSource != "" && *pol != policy.ScriptName:
		return fmt.Errorf("run: --policy-script is for --policy %s", policy.ScriptName)
	case *pol == policy.ScriptName && popts.ScriptSource == "":
		return fmt.Errorf("run: --policy %s needs --policy-script FILE", policy.ScriptName)
	}
	popts.AllowScript = *sflags.allow
	p, err := policy.ByName(*pol, popts)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	extra := map[string]any{"root": "", "base_url": redactURL(baseURL), "policy_name": *pol, "policy_options": popts}
	if sum, ok := scriptSHA(p); ok {
		extra[fork.ConfigPolicyScriptSHA256] = sum
	}
	if *startedBy != "" {
		extra[fork.ConfigStartedBy] = *startedBy
	}
	r, err := tools.NewRoot(*root, tools.Limits{})
	if err != nil {
		return err
	}
	defer r.Close()
	extra["root"] = r.Dir()
	selected, err := tools.Select(r, splitList(*toolList))
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	prov, err := llm.NewProvider(providerConfig(baseURL, key, model))
	if err != nil {
		return err
	}
	var auxProv llm.Provider // nil: the adapter uses prov
	if *auxModel != "" && *auxModel != model {
		if auxProv, err = llm.NewProvider(providerConfig(baseURL, key, *auxModel)); err != nil {
			return err
		}
	}
	db, ctx, err := openStore(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	res, err := adapter.Run(ctx, adapter.Config{
		Provider: prov, Model: model, Store: db, Policy: p, Tools: selected, Task: *task,
		Budget:   policy.Budget{ContextWindow: *window, Target: target},
		MaxTurns: *maxTurns, MaxTokens: *maxTokens, MaxDuration: *maxDuration, NonStreaming: *nonStream, WorkingDir: r.Dir(),
		Temperature: temperature, Endpoint: baseURL, AuxProvider: auxProv, AuxModel: *auxModel,
		// policy_name and policy_options let af fork rebuild this policy.
		Extra: extra,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s\n\n", strings.TrimSpace(res.Text))
	fmt.Fprintf(out, "run:      %s\n", res.RunID)
	fmt.Fprintf(out, "reason:   %s\n", res.Reason)
	if res.EmptyFinalReply {
		fmt.Fprintln(out, emptyReplyNote)
	}
	if res.Err != nil {
		fmt.Fprintf(out, "error:    %v\n", res.Err)
	}
	fmt.Fprintf(out, "turns:    %d   calls: %d\n", res.Turns, res.Calls)
	if res.Usage != (llm.Usage{}) {
		fmt.Fprintf(out, "reported: input %d, output %d, cached %d\n", res.Usage.InputTokens, res.Usage.OutputTokens, res.Usage.CacheReadTokens)
	} else {
		fmt.Fprintln(out, "reported: (provider reported no usage)")
	}
	fmt.Fprintf(out, "estimate: %d view tokens summed over calls (chars/4)\n", res.EstViewTokens)
	return nil
}

// checkRunFlags validates the flags of "af run".
func checkRunFlags(task, root string, maxTurns int, maxDuration time.Duration) error {
	switch {
	case task == "" || root == "":
		return errors.New("run: --task and --root are required")
	case maxTurns < 1:
		return fmt.Errorf("run: --max-turns must be at least 1, got %d", maxTurns)
	case maxDuration <= 0:
		return fmt.Errorf("run: --max-duration must be above zero, got %s", maxDuration)
	}
	return nil
}

// parseTemperature reads a --temperature value: a finite number, at least 0.
func parseTemperature(s string) (float64, error) {
	t, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(t) || math.IsInf(t, 0) || t < 0 {
		return 0, fmt.Errorf("want a number of at least 0, got %q", s)
	}
	return t, nil
}

// splitList splits a comma-separated flag value, dropping empty items.
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// redactURL drops credentials, query and fragment from a URL before it is
// stored, since a base URL may carry a key.
func redactURL(raw string) string { return fork.RedactURL(raw) }
