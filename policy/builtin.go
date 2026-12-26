package policy

import (
	"context"
	"fmt"

	"github.com/andycop/agent-framework/ledger"
)

// None sends every row full. It is the baseline.
type None struct{}

func (None) Name() string { return "none" }

func (None) Decide(context.Context, Request) ([]Decision, error) { return nil, nil }

// Mask keeps the most recent Keep tool results full and replaces older ones
// with a one-line placeholder naming the tool and its arguments, so the model
// can re-run the call if it needs the content again. A result is only masked
// when the placeholder is actually smaller than the original.
type Mask struct {
	Keep int
}

func (m Mask) Name() string { return fmt.Sprintf("mask(keep=%d)", m.keep()) }

func (m Mask) keep() int {
	if m.Keep < 0 {
		return 0
	}
	return m.Keep
}

// maxArgChars bounds how much of the original arguments a placeholder quotes.
const maxArgChars = 200

func (m Mask) Decide(_ context.Context, req Request) ([]Decision, error) {
	args := map[string]string{}
	var results []ledger.Row
	for _, r := range req.Rows {
		switch r.Kind {
		case ledger.KindToolUse:
			args[r.CallID] = string(r.Block.Input)
		case ledger.KindToolResult:
			results = append(results, r)
		}
	}
	cut := len(results) - m.keep()
	var out []Decision
	counter := ledger.EstimateCounter{}
	for i := 0; i < cut; i++ {
		r := results[i]
		a := args[r.CallID]
		if len(a) > maxArgChars {
			a = a[:maxArgChars] + "..."
		}
		text := fmt.Sprintf("[masked: result of %s %s, about %d tokens. Call the tool again if you need it.]", r.ToolName, a, r.Tokens)
		if counter.Count(replacement(r, Decision{State: ledger.StateMasked, Text: text})) >= r.Tokens {
			continue
		}
		out = append(out, Decision{
			RowID:  r.ID,
			State:  ledger.StateMasked,
			Text:   text,
			Reason: fmt.Sprintf("tool result older than the last %d", m.keep()),
		})
	}
	return out, nil
}
