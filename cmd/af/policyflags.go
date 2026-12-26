package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/scriptpolicy"
)

// policyHelp lists the policies for --policy help. The script policy is
// named apart from policy.Names(): it is a proof of concept, off unless
// allowed.
func policyHelp() string {
	return strings.Join(policy.Names(), "|") + "; or " + policy.ScriptName +
		" (PROOF OF CONCEPT: runs a Starlark file given with --policy-script, only with --allow-script)"
}

// scriptFlags are the script policy's flags, shared by run, replay and
// fork. --allow-script is consent for one command and is never recorded.
type scriptFlags struct {
	path  *string
	allow *bool
}

func addScriptFlags(fs *flag.FlagSet) *scriptFlags {
	return &scriptFlags{
		path: fs.String("policy-script", "", "PROOF OF CONCEPT: Starlark file for --policy script (see scriptpolicy/README.md)"),
		allow: fs.Bool("allow-script", false, "PROOF OF CONCEPT: allow the script policy, which runs operator-supplied code "+
			"in a limited worker process; needed on every command that builds it"),
	}
}

// source reads --policy-script, "" when it was not given. At most
// scriptpolicy.MaxSourceBytes+1 bytes are read, so an oversized file fails
// fast (scriptpolicy.New refuses it with the size).
func (f *scriptFlags) source() (string, error) {
	if *f.path == "" {
		return "", nil
	}
	file, err := os.Open(*f.path)
	if err != nil {
		return "", fmt.Errorf("--policy-script: %w", err)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, scriptpolicy.MaxSourceBytes+1))
	if err != nil {
		return "", fmt.Errorf("--policy-script: %w", err)
	}
	if len(raw) > scriptpolicy.MaxSourceBytes {
		return "", fmt.Errorf("--policy-script: %s is larger than %d bytes", *f.path, scriptpolicy.MaxSourceBytes)
	}
	if len(raw) == 0 {
		return "", errors.New("--policy-script: the file is empty")
	}
	return string(raw), nil
}

// scriptSHA returns the full sha256 of a script policy's source, which a
// run records as policy_script_sha256 (the source is in policy_options).
func scriptSHA(p policy.ContextPolicy) (string, bool) {
	sp, ok := p.(interface{ SHA256() string })
	if !ok {
		return "", false
	}
	return sp.SHA256(), true
}

// policyFlags are the summarise and curate option flags shared by run,
// replay and fork. 0 means the policy's default. --mask-keep is declared by
// each command, because its default differs (af fork inherits the parent's).
type policyFlags struct {
	sumMaxTokens, sumMinTokens, sumInputChars, sumMaxCalls *int
	curMaxRows, curPreviewChars, curAimPercent             *int
}

func addPolicyFlags(fs *flag.FlagSet) *policyFlags {
	return &policyFlags{
		sumMaxTokens: fs.Int("summarise-max-tokens", 0,
			fmt.Sprintf("summarise: cap on each summary reply in tokens (0 = default %d)", policy.DefaultSummariseMaxTokens)),
		sumMinTokens: fs.Int("summarise-min-tokens", 0,
			fmt.Sprintf("summarise: smallest turn worth a summary call; smaller turns are masked (0 = default %d)", policy.DefaultSummariseMinTokens)),
		sumInputChars: fs.Int("summarise-input-chars", 0,
			fmt.Sprintf("summarise: cap on the turn content quoted in one summary prompt (0 = default %d)", policy.DefaultSummariseInputChars)),
		sumMaxCalls: fs.Int("summarise-max-calls", 0,
			fmt.Sprintf("summarise: cap on summary calls per model request (0 = default %d)", policy.DefaultSummariseMaxCalls)),
		curMaxRows: fs.Int("curate-max-rows", 0,
			fmt.Sprintf("curate: cap on rows listed in the curator's index (0 = default %d)", policy.DefaultCurateMaxRows)),
		curPreviewChars: fs.Int("curate-preview-chars", 0,
			fmt.Sprintf("curate: cap on each index entry's preview (0 = default %d)", policy.DefaultCuratePreviewChars)),
		curAimPercent: fs.Int("curate-aim-percent", 0,
			fmt.Sprintf("curate: share of the target the curator aims for, at most 100 (0 = default %d)", policy.DefaultCurateAimPercent)),
	}
}

// options returns the flags as policy options with MaskKeep set to maskKeep,
// refusing negative values.
func (f *policyFlags) options(maskKeep int) (policy.Options, error) {
	o := policy.Options{
		MaskKeep:           maskKeep,
		SummariseMaxTokens: *f.sumMaxTokens, SummariseMinTokens: *f.sumMinTokens,
		SummariseInputChars: *f.sumInputChars, SummariseMaxCalls: *f.sumMaxCalls,
		CurateMaxRows: *f.curMaxRows, CuratePreviewChars: *f.curPreviewChars, CurateAimPercent: *f.curAimPercent,
	}
	for name, v := range map[string]int{
		"summarise-max-tokens": o.SummariseMaxTokens, "summarise-min-tokens": o.SummariseMinTokens,
		"summarise-input-chars": o.SummariseInputChars, "summarise-max-calls": o.SummariseMaxCalls,
		"curate-max-rows": o.CurateMaxRows, "curate-preview-chars": o.CuratePreviewChars, "curate-aim-percent": o.CurateAimPercent,
	} {
		if v < 0 {
			return policy.Options{}, fmt.Errorf("--%s must be at least 0, got %d", name, v)
		}
	}
	if o.CurateAimPercent > 100 {
		return policy.Options{}, fmt.Errorf("--curate-aim-percent must be at most 100, got %d", o.CurateAimPercent)
	}
	return o, nil
}
