// Package replay re-projects a recorded run's ledger through a context policy,
// step by step, without calling any model. Because the ledger is lossless and
// every row records the step it was born at, the rows visible to request k are
// exactly the rows with Step < k, so any policy can be evaluated against the
// same history offline.
//
// Replay holds the conversation fixed: it shows what a different policy WOULD
// have sent, not how the model would have reacted to it.
//
// Replay offers no model, so policies that make model calls (summarise,
// curate; see policy.NeedsAux) run without Request.Aux and show their
// fallback. NeedsModel and ModelNote let a caller say so, and each Step's
// Notes carry the policy's own account of what it did instead.
package replay

import (
	"context"
	"fmt"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

// Change is a row whose state differs from the previous step.
type Change struct {
	RowID string
	From  ledger.State // "" when the row is new at this step
	To    ledger.State
	// Reason is the policy's reason for the row's state at this step, if it
	// gave one.
	Reason string
}

// Step is the projection for one model request.
type Step struct {
	Step        int
	Rows        int // rows visible
	FullTokens  int // size if everything were sent full
	ViewTokens  int // size of the projected view
	Changes     []Change
	PolicyError string
	// Notes are the distinct decision reasons of this step, in row order.
	// For a model-backed policy they include its fallback reasons.
	Notes []string
}

// NeedsModel reports whether p normally makes model calls, which a replay
// cannot offer.
func NeedsModel(p policy.ContextPolicy) bool { return policy.NeedsAux(p) }

// ModelNote is a one-line warning for a replay through p, or "" when p needs
// no model.
func ModelNote(p policy.ContextPolicy) string {
	if !NeedsModel(p) {
		return ""
	}
	return fmt.Sprintf("note: %s needs a model and a replay has none; this shows its fallback without a model, not what it would do in a live run", p.Name())
}

// Run replays steps 1..steps. If steps <= 0 it is derived from the rows: one
// step per assistant reply (the highest row Step).
func Run(ctx context.Context, rows []ledger.Row, p policy.ContextPolicy, budget policy.Budget, counter ledger.TokenCounter, steps int) ([]Step, error) {
	if steps <= 0 {
		for _, r := range rows {
			if r.Step > steps {
				steps = r.Step
			}
		}
	}
	prev := map[string]ledger.State{}
	var out []Step
	for k := 1; k <= steps; k++ {
		visible := ledger.VisibleAt(rows, k)
		s := Step{Step: k, Rows: len(visible), FullTokens: ledger.TotalTokens(visible)}
		decisions, err := policy.Decide(ctx, p, policy.Request{
			RunID: firstRunID(rows), Step: k, Rows: visible, FullTokens: s.FullTokens, Budget: budget,
		})
		if err == nil {
			err = policy.Validate(visible, decisions)
		}
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			s.PolicyError = err.Error()
			decisions = nil
		}
		v := policy.Project(visible, decisions, counter)
		s.ViewTokens = v.Tokens
		reasons := make(map[string]string, len(decisions))
		seen := map[string]bool{}
		for _, d := range decisions {
			reasons[d.RowID] = d.Reason
		}
		cur := make(map[string]ledger.State, len(v.Items))
		for _, it := range v.Items {
			cur[it.RowID] = it.State
			if r := reasons[it.RowID]; r != "" && !seen[r] {
				seen[r] = true
				s.Notes = append(s.Notes, r)
			}
			if before, ok := prev[it.RowID]; !ok || before != it.State {
				if !ok && it.State == ledger.StateFull {
					continue // a new row arriving full is not a change of state
				}
				s.Changes = append(s.Changes, Change{RowID: it.RowID, From: before, To: it.State, Reason: reasons[it.RowID]})
			}
		}
		prev = cur
		out = append(out, s)
	}
	return out, nil
}

func firstRunID(rows []ledger.Row) string {
	if len(rows) > 0 {
		return rows[0].RunID
	}
	return ""
}
