package capability

import (
	"context"

	"github.com/Autumn-27/norma/llm"
)

// The two hook points below are where a future clocked mode would hold a
// run, like single-stepping a processor: the agent cannot take its next
// action until a person releases it. That mode is not built. Today the
// tool hook is the Approver (NoApprover returns at once) and the model hook
// is unset, so neither changes or delays anything. See docs/foundations.md.

// ModelCall is one model request a run is about to send.
type ModelCall struct {
	RunID string
	// Step is the model call's step. For an aux call (a request a context
	// policy makes), it is the step of the call the policy is serving.
	Step    int
	Aux     bool
	Purpose string // an aux call's purpose, as the policy named it
	// Request is exactly what will be sent. It shares memory with the
	// run's own state: a hook must read it and never change it.
	Request llm.CompletionRequest
}

// ModelHook is called just before each model request a run sends (its
// turns, a step fork's one call, and policy aux calls), after the context
// policy has projected the view and before the request is paced or timed.
// It may inspect the request and may block until an outside decision
// arrives; under adapter.Run, ctx is cancelled when the run is stopped and
// has a deadline (MaxDuration, or adapter.HoldCeiling when that is zero),
// and a waiting hook must then return promptly. An error fails
// that request without sending it; the request is recorded with the error,
// as any failed model call is. Calls may be concurrent (aux calls), so a
// hook must be safe for concurrent use.
type ModelHook interface {
	BeforeModelCall(ctx context.Context, c ModelCall) error
}
