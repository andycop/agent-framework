// Package policy decides, for each model request, how every ledger row is
// presented: full, masked (short placeholder) or summarised. A policy never
// changes the ledger; it returns decisions, and Project turns rows plus
// decisions into the message array actually sent.
package policy

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

// Budget describes the token room a request has. Zero values mean unknown.
type Budget struct {
	// ContextWindow is the model's total context window in tokens.
	ContextWindow int
	// Target is the view size the policy should aim for, in tokens.
	Target int
	// Overhead is the estimated tokens of the system prompt and tool
	// definitions sent with every request. Zero means unknown. Policies
	// aim the row view at Target minus Overhead.
	Overhead int
}

// Request is everything a policy sees when deciding one model request.
type Request struct {
	RunID string
	// Step is the 1-based model request number within the run.
	Step int
	// Rows are the rows visible to this request, in Seq order. Read-only.
	Rows []ledger.Row
	// FullTokens is the size of Rows if every row were sent full.
	FullTokens int
	Budget     Budget
	// Aux makes model calls on the policy's behalf. Nil when the caller
	// offers none (for example a replay), so a policy that needs it must
	// fall back and say so in its decision reasons.
	Aux Aux
}

// Aux lets a policy make its own model call. The adapter implements it
// and records every call in aux_calls.
type Aux interface {
	// Complete sends one request with the given system prompt and a single
	// user message, and returns the reply's text. purpose is a short label
	// stored with the call (for example "summarise"). maxTokens caps the
	// reply; 0 or less means the implementation's default.
	Complete(ctx context.Context, purpose, system, prompt string, maxTokens int) (string, error)
}

// Decision is a policy's verdict on one row. Rows without a decision are sent
// full.
type Decision struct {
	RowID string
	State ledger.State
	// Text replaces the row's content when State is masked or summary. Empty
	// with StateMasked means a generic placeholder.
	Text string
	// Reason is a short human-readable justification, stored for analysis.
	Reason string
}

// ContextPolicy is the swappable strategy under test.
type ContextPolicy interface {
	Name() string
	Decide(ctx context.Context, req Request) ([]Decision, error)
}

// Decide asks p for decisions on req, guarding the caller against the policy.
// The policy is handed a deep copy of req.Rows, so writing into a row cannot
// change the caller's rows (or the ledger they mirror), and a panic inside the
// policy is returned as an error instead of crashing the run.
func Decide(ctx context.Context, p ContextPolicy, req Request) (ds []Decision, err error) {
	defer func() {
		if v := recover(); v != nil {
			ds, err = nil, fmt.Errorf("policy %s panicked: %v", p.Name(), v)
		}
	}()
	req.Rows = ledger.CloneRows(req.Rows)
	return p.Decide(ctx, req)
}

// ViewItem records how one row was sent.
type ViewItem struct {
	RowID  string       `json:"row"`
	State  ledger.State `json:"state"`
	Tokens int          `json:"tokens"`
}

// View is the projection of rows through a set of decisions.
type View struct {
	Messages []llm.Message
	Items    []ViewItem
	Tokens   int
}

// DefaultMaskText is used when a masked decision carries no text.
const DefaultMaskText = "[content masked by context policy]"

// Validate checks decisions against the invariants every policy must keep so
// the projected history stays valid for any provider:
//   - every decision names a visible row and a known state;
//   - the first user message is always sent full;
//   - tool_use rows are always sent full (their id and arguments anchor the
//     matching tool_result, and providers reject an orphaned result);
//   - only text, thinking and tool_result rows may be masked or summarised;
//   - a summary decision carries text;
//   - at most one decision per row.
//
// Because no state drops a row, and Project keeps every tool_result's
// tool_use_id, a tool call is never separated from its result.
func Validate(rows []ledger.Row, decisions []Decision) error {
	byID := make(map[string]ledger.Row, len(rows))
	firstUserMsg := -1
	for _, r := range rows {
		byID[r.ID] = r
		if firstUserMsg < 0 && r.Role == llm.RoleUser {
			firstUserMsg = r.Msg
		}
	}
	seen := map[string]bool{}
	for _, d := range decisions {
		r, ok := byID[d.RowID]
		if !ok {
			return fmt.Errorf("decision for unknown row %q", d.RowID)
		}
		if seen[d.RowID] {
			return fmt.Errorf("more than one decision for row %s", d.RowID)
		}
		seen[d.RowID] = true
		if !d.State.Valid() {
			return fmt.Errorf("row %s: unknown state %q", d.RowID, d.State)
		}
		if d.State == ledger.StateFull {
			continue
		}
		if r.Msg == firstUserMsg {
			return fmt.Errorf("row %s: the first user message must be sent full", d.RowID)
		}
		switch r.Kind {
		case ledger.KindText, ledger.KindThinking, ledger.KindToolResult:
		default:
			return fmt.Errorf("row %s: %s rows must be sent full", d.RowID, r.Kind)
		}
		if d.State == ledger.StateSummary && strings.TrimSpace(d.Text) == "" {
			return fmt.Errorf("row %s: summary decision has no text", d.RowID)
		}
	}
	return nil
}

// Project renders rows through decisions. It assumes Validate passed.
func Project(rows []ledger.Row, decisions []Decision, counter ledger.TokenCounter) View {
	if counter == nil {
		counter = ledger.EstimateCounter{}
	}
	byRow := make(map[string]Decision, len(decisions))
	for _, d := range decisions {
		byRow[d.RowID] = d
	}
	var v View
	last := -1
	for _, r := range rows {
		blk, state := r.Block, ledger.StateFull
		tokens := r.Tokens
		if d, ok := byRow[r.ID]; ok && d.State != ledger.StateFull {
			state = d.State
			blk = replacement(r, d)
			tokens = counter.Count(blk)
		}
		if r.Msg != last {
			v.Messages = append(v.Messages, llm.Message{Role: r.Role})
			last = r.Msg
		}
		m := &v.Messages[len(v.Messages)-1]
		m.Content = append(m.Content, blk)
		v.Items = append(v.Items, ViewItem{RowID: r.ID, State: state, Tokens: tokens})
		v.Tokens += tokens
	}
	return v
}

func replacement(r ledger.Row, d Decision) llm.ContentBlock {
	text := d.Text
	if text == "" {
		text = DefaultMaskText
	}
	if d.State == ledger.StateSummary {
		text = "[summary] " + text
	}
	if r.Kind == ledger.KindToolResult {
		return llm.ContentBlock{
			Type:      llm.BlockToolResult,
			ToolUseID: r.Block.ToolUseID,
			Content:   []llm.ContentBlock{llm.TextBlock(text)},
			IsError:   r.Block.IsError,
		}
	}
	return llm.TextBlock(text)
}

// CheckPairs reports an error if any tool_use in msgs lacks a tool_result in a
// later message, or any tool_result lacks an earlier tool_use.
func CheckPairs(msgs []llm.Message) error {
	used := map[string]int{}
	answered := map[string]bool{}
	for i, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				used[b.ID] = i
			case llm.BlockToolResult:
				at, ok := used[b.ToolUseID]
				if !ok || at >= i {
					return fmt.Errorf("tool_result %s has no earlier tool_use", b.ToolUseID)
				}
				answered[b.ToolUseID] = true
			}
		}
	}
	var missing []string
	for id := range used {
		if !answered[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("tool_use without result: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Options configures the built-in policies. Every field's zero value means
// its default, so Options{} gives usable policies.
type Options struct {
	// MaskKeep is how many of the most recent tool results the mask policy
	// leaves full. Values below 0 are treated as 0.
	MaskKeep int

	// SummariseMaxTokens caps each summary reply (default
	// DefaultSummariseMaxTokens).
	SummariseMaxTokens int
	// SummariseMinTokens is the smallest turn worth a summary call; smaller
	// turns are masked (default DefaultSummariseMinTokens).
	SummariseMinTokens int
	// SummariseInputChars caps the turn content quoted in one summary
	// prompt (default DefaultSummariseInputChars).
	SummariseInputChars int
	// SummariseMaxCalls caps summary calls per model request (default
	// DefaultSummariseMaxCalls).
	SummariseMaxCalls int

	// CurateMaxRows caps the rows listed in the curator's index (default
	// DefaultCurateMaxRows).
	CurateMaxRows int
	// CuratePreviewChars caps each index entry's preview (default
	// DefaultCuratePreviewChars).
	CuratePreviewChars int
	// CurateAimPercent is the share of the target the curator aims for,
	// leaving room to grow before the next curation (default
	// DefaultCurateAimPercent, at most 100).
	CurateAimPercent int

	// ScriptSource is the full text of the script for the "script" policy
	// (package scriptpolicy). It is recorded with the run's options, so a
	// fork can rebuild the same policy from the record.
	ScriptSource string
	// AllowScript must be true for ByName to build the "script" policy.
	// It is consent for one command and is deliberately not recorded
	// (json:"-"): a fork of a script run must be allowed again.
	AllowScript bool `json:"-"`
}

// ScriptName is the name ByName accepts for the script policy. It is not in
// Names(): scripts are a proof of concept, off by default, and should not
// be offered by lists of ordinary policies.
const ScriptName = "script"

// scriptFactory builds the script policy. Package scriptpolicy registers it
// from its init; nil means the package is not linked into this binary.
var scriptFactory func(Options) (ContextPolicy, error)

// RegisterScript installs the script policy's constructor. It is called by
// package scriptpolicy.
func RegisterScript(f func(Options) (ContextPolicy, error)) { scriptFactory = f }

// Names lists the built-in policy names.
func Names() []string { return []string{"none", "mask", "window", "summarise", "curate"} }

// ByName returns a built-in policy. Policies may keep state for one run (the
// summary cache, the curator's verdicts), so call ByName once per run.
func ByName(name string, opts Options) (ContextPolicy, error) {
	switch name {
	case "none", "":
		return None{}, nil
	case "mask":
		return Mask{Keep: opts.MaskKeep}, nil
	case "window":
		return Window{}, nil
	case "summarise":
		return NewSummarise(opts), nil
	case "curate":
		return NewCurate(opts), nil
	case ScriptName:
		if !opts.AllowScript {
			return nil, fmt.Errorf("the script policy is a proof of concept and runs code supplied by the operator; it is off unless allowed with --allow-script")
		}
		if scriptFactory == nil {
			return nil, fmt.Errorf("the script policy is not linked into this binary (import package scriptpolicy)")
		}
		return scriptFactory(opts)
	}
	return nil, fmt.Errorf("unknown policy %q (known: %s)", name, strings.Join(Names(), ", "))
}

// AuxUser is implemented by policies that make model calls through
// Request.Aux. Without one they fall back to a model-free behaviour and say
// so in their decision reasons.
type AuxUser interface {
	NeedsAux() bool
}

// NeedsAux reports whether p makes model calls through Request.Aux.
func NeedsAux(p ContextPolicy) bool {
	a, ok := p.(AuxUser)
	return ok && a.NeedsAux()
}
