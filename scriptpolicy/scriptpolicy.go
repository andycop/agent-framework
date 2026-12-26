// Package scriptpolicy is a proof of concept: a context policy written as a
// Starlark script, so an idea can be tried without recompiling. The script
// is a pure function from the request (plain, frozen data) to decisions. It
// cannot load files, reach the network, the clock, randomness, the
// environment or processes, and it has no model access. Every evaluation
// runs in a separate worker process with step, time, memory and output
// limits (see isolate.go), and its decisions are checked by policy.Validate
// exactly like a compiled policy's.
//
// The policy is registered with policy.ByName under policy.ScriptName and is
// refused unless policy.Options.AllowScript is set. See README.md for the
// script API.
package scriptpolicy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"go.starlark.net/starlark"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

const (
	// MaxSourceBytes caps a script's size.
	MaxSourceBytes = 64 << 10
	// MaxRowTextBytes caps each row's text as the script sees it.
	MaxRowTextBytes = 32 << 10
	// MaxTotalTextBytes caps the text of all rows together; rows past it
	// get their text cut further, down to empty.
	MaxTotalTextBytes = 4 << 20
)

func init() {
	policy.RegisterScript(func(o policy.Options) (policy.ContextPolicy, error) {
		return New(o.ScriptSource)
	})
}

// Policy runs a script's decide(req) for each request.
type Policy struct {
	source string
	sum    string
	limits Limits
}

// New checks src (size, syntax, names) without running it and returns the
// policy.
func New(src string) (*Policy, error) {
	if src == "" {
		return nil, errors.New("script policy: no script given (the CLI flag is --policy-script FILE)")
	}
	if len(src) > MaxSourceBytes {
		return nil, fmt.Errorf("script policy: script of %d bytes exceeds %d", len(src), MaxSourceBytes)
	}
	names := (&helpers{}).predeclared()
	if _, _, err := starlark.SourceProgramOptions(fileOptions, "policy.star", src, func(n string) bool {
		_, ok := names[n]
		return ok
	}); err != nil {
		return nil, fmt.Errorf("script policy: %v", err)
	}
	h := sha256.Sum256([]byte(src))
	return &Policy{source: src, sum: hex.EncodeToString(h[:]), limits: DefaultLimits}, nil
}

// Name includes the first 12 hex digits of the script's sha256.
func (p *Policy) Name() string { return "script(sha256=" + p.sum[:12] + ")" }

// SHA256 is the script's full sha256, in hex.
func (p *Policy) SHA256() string { return p.sum }

// Descriptor describes the policy for the run record the way tools are
// described: a script, identified by the sha256 of its source (the same hash
// config_json's policy_script_sha256 holds).
func (p *Policy) Descriptor() capability.Descriptor {
	return capability.Descriptor{Kind: capability.KindPolicy, Name: policy.ScriptName, Provenance: capability.Script, SHA256: p.sum}
}

// Source is the script's text.
func (p *Policy) Source() string { return p.source }

// Decide runs the script in a worker process. Any failure (syntax, runtime
// error, limit, malformed result) is returned as an error, which the bench
// records as a policy error before sending the view unprojected.
func (p *Policy) Decide(ctx context.Context, req policy.Request) ([]policy.Decision, error) {
	ds, err := runIsolated(ctx, job{Source: p.source, Request: toRequest(req), Limits: p.limits})
	if err != nil {
		return nil, err
	}
	if err := checkDecisions(ds, p.limits); err != nil {
		return nil, fmt.Errorf("script worker result: %w", err)
	}
	out := make([]policy.Decision, len(ds))
	for i, d := range ds {
		out[i] = policy.Decision{RowID: d.Row, State: ledger.State(d.State), Text: d.Text, Reason: d.Reason}
	}
	return out, nil
}

// toRequest converts a policy request to the script's plain data, cutting
// row text to the input limits.
func toRequest(req policy.Request) Request {
	r := Request{
		Step:       req.Step,
		Budget:     Budget{Target: req.Budget.Target, ContextWindow: req.Budget.ContextWindow, Overhead: req.Budget.Overhead},
		FullTokens: req.FullTokens,
		Rows:       make([]Row, len(req.Rows)),
	}
	left := MaxTotalTextBytes
	for i, row := range req.Rows {
		if row.Step > r.LastStep {
			r.LastStep = row.Step
		}
		text := row.Text()
		limit := min(MaxRowTextBytes, left)
		truncated := false
		if len(text) > limit {
			text = clipText(text, limit)
			if len(text) > limit {
				text = text[:runeStart(text, limit)]
			}
			truncated = true
		}
		left -= len(text)
		input := ""
		if row.Kind == ledger.KindToolUse {
			input = string(row.Block.Input)
		}
		r.Rows[i] = Row{
			ID: row.ID, Seq: row.Seq, Msg: row.Msg, Step: row.Step, Role: string(row.Role), Kind: string(row.Kind),
			ToolName: row.ToolName, CallID: row.CallID, Tokens: row.Tokens, Text: text, Input: input,
			Origin: row.Origin, Truncated: truncated,
		}
	}
	return r
}
