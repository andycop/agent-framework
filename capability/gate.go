package capability

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// Verdict is the gate's answer to one tool call.
type Verdict string

const (
	Allow  Verdict = "allow"
	Refuse Verdict = "refuse"
	// Ask means a person must decide. A Gate hands it to its Approver; a
	// verdict of Ask that reaches Guard is treated as Refuse.
	Ask Verdict = "ask"
)

// Decision is a verdict and, unless it is a plain allow, the reason, which
// the model is shown.
type Decision struct {
	Verdict Verdict
	Reason  string
	// Asked is true when the gate put the call to its Approver; the
	// verdict is then the approver's.
	Asked bool
}

// Request is one tool call put to the gate, just before it would execute
// (after Norma has checked the input against the tool's schema).
type Request struct {
	// Tool describes the tool. For a tool no registry bound, only Name is
	// set and Registered is false.
	Tool       Descriptor
	Registered bool
	// Target is what this call reaches: the folder a read-corpus tool is
	// bound to, or what the tool names for this call (CallTargeter). Nil
	// when the tool reaches no target (board tools).
	Target *Target
	Input  json.RawMessage
	RunID  string
	// CallID is the model's tool call id, which the ledger's rows carry.
	CallID string
	Scope  Scope
}

// Gate decides every tool call. Implementations must be safe for
// concurrent use: Norma runs read-only tools in parallel.
type Gate interface {
	Decide(ctx context.Context, req Request) Decision
}

// Approver sees every tool call the Default gate decides, of every class,
// together with the gate's own proposal, and gives the final word. It may
// block until an outside decision arrives (a person answering an
// escalation, or releasing the next step in a future clocked mode), so it
// takes the call's context. Under adapter.Run that context is cancelled
// when the run is stopped and has a deadline: the run's MaxDuration, or,
// when that is zero and a non-default gate or a model hook is set,
// adapter.HoldCeiling. An approver that is waiting must return promptly
// (a refusal) once the context is done. Norma runs read-only tools in
// parallel, so Approve must be safe for concurrent use.
//
// The approver cannot lift a refusal: when the proposal is Refuse (an
// unregistered tool, a target outside the scope), the call is refused
// whatever it answers. For an Allow proposal it may allow or refuse; for an
// Ask proposal it decides. Its answer must be Allow or Refuse.
type Approver interface {
	Approve(ctx context.Context, req Request, proposed Decision) Decision
}

// ApprovalUnavailable is the reason given for every call that would need a
// person's approval, until escalation exists.
const ApprovalUnavailable = "approval is not available yet: this tool call would need a person to approve it, and nothing can ask one yet"

// NoApprover is today's approver. It returns at once: the gate's proposal
// stands, and an Ask is refused with ApprovalUnavailable.
type NoApprover struct{}

func (NoApprover) Approve(_ context.Context, _ Request, proposed Decision) Decision {
	if proposed.Verdict == Ask {
		return Decision{Verdict: Refuse, Reason: ApprovalUnavailable}
	}
	return proposed
}

// Default is today's gate. Its proposal: a registered, built-in read-corpus
// tool bound to a folder inside the run's scope is allowed, and so is a
// built-in board tool; a network or acting tool, or any tool that is not
// built in, inside its scope, needs asking; everything else is refused.
// Every call, with that proposal, then goes to the Approver (nil means
// NoApprover), which gives the final word within the limits Approver
// describes.
type Default struct {
	Approver Approver
}

func (g Default) Decide(ctx context.Context, req Request) Decision {
	p := propose(req)
	a := g.Approver
	if a == nil {
		a = NoApprover{}
	}
	return settle(p, a.Approve(ctx, req, p))
}

// propose is the Default gate's own verdict on a call.
func propose(req Request) Decision {
	if req.Tool.Provenance == Recorded {
		return refuse("this is a recorded tool definition only; it cannot be run")
	}
	if !req.Registered {
		return refuse("this tool is not in the tool registry")
	}
	if req.Target != nil {
		if ok, why := req.Scope.Covers(*req.Target); !ok {
			return refuse(why)
		}
	}
	switch req.Tool.Class {
	case ClassReadCorpus:
		if req.Target == nil {
			return refuse("a tool that reads the corpus must be bound to a folder")
		}
		if req.Tool.Provenance == Builtin {
			return Decision{Verdict: Allow}
		}
	case ClassBoard, ClassLaunch:
		if req.Tool.Provenance == Builtin {
			return Decision{Verdict: Allow}
		}
	case ClassNetwork, ClassAct:
		if req.Target == nil {
			return refuse(fmt.Sprintf("a tool of class %q must name the target it reaches", req.Tool.Class))
		}
	default:
		return refuse(fmt.Sprintf("unknown tool class %q", req.Tool.Class))
	}
	return Decision{Verdict: Ask}
}

// settle combines the proposal and the approver's answer.
func settle(p, d Decision) Decision {
	switch p.Verdict {
	case Refuse:
		return p // the approver cannot lift a refusal
	case Ask:
		d.Asked = true
	}
	if d.Verdict == Allow {
		if p.Verdict == Allow {
			return Decision{Verdict: Allow, Asked: d.Asked} // a plain allow unless the approver says it asked
		}
		return d
	}
	d.Verdict = Refuse
	if d.Reason == "" {
		d.Reason = "the approver refused this call"
	}
	return d
}

func refuse(why string) Decision { return Decision{Verdict: Refuse, Reason: why} }

// CallTargeter is implemented by a tool whose target depends on the call
// (a future web fetch would name the site it is about to reach). The gate
// then checks that target, not the bound one, against the scope.
type CallTargeter interface {
	CallTarget(input json.RawMessage) (Target, error)
}

// CallInfo is what Guard knows about the run.
type CallInfo struct {
	RunID string
	Scope Scope
	// Registry is the registry the run's tools must come from; nil means
	// Tools. A tool bound by any other registry counts as unregistered.
	Registry *Registry
	// Record is called with every decision that is not a plain allow
	// (refusals, and anything that was put to the approver). Nil records
	// nothing.
	Record func(ctx context.Context, req Request, d Decision)
}

// RefusedPrefix starts the tool result the model sees for a refused call.
const RefusedPrefix = "Refused by the approval gate: "

// Guard wraps t so that every call is first put to g. The wrapper sends
// exactly t's definition; only Call differs, and only when g does not allow
// the call, in which case t never runs and the model gets an error result
// starting with RefusedPrefix.
func Guard(t tool.CoreTool, g Gate, info CallInfo) tool.CoreTool {
	if info.Registry == nil {
		info.Registry = Tools
	}
	return &guarded{inner: t, gate: g, info: info,
		hash: definitionHash(t.Name(), t.Description(), t.Prompt(), t.InputSchema())}
}

type guarded struct {
	inner tool.CoreTool
	gate  Gate
	info  CallInfo
	hash  string // of inner's definition, for Identify's check
}

func (g *guarded) Name() string                              { return g.inner.Name() }
func (g *guarded) Description() string                       { return g.inner.Description() }
func (g *guarded) Prompt() string                            { return g.inner.Prompt() }
func (g *guarded) InputSchema() map[string]any               { return g.inner.InputSchema() }
func (g *guarded) IsReadOnly(in json.RawMessage) bool        { return g.inner.IsReadOnly(in) }
func (g *guarded) IsConcurrencySafe(in json.RawMessage) bool { return g.inner.IsConcurrencySafe(in) }
func (g *guarded) AcceptsRawInput() bool                     { return acceptsRaw(g.inner) }
func (g *guarded) Unwrap() tool.CoreTool                     { return g.inner }
func (g *guarded) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return g.inner.CheckPermissions(ctx, in, pc)
}

func (g *guarded) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	req := g.request(in, tc)
	d := g.decide(ctx, req)
	if d.Verdict != Allow || d.Asked {
		if g.info.Record != nil {
			g.info.Record(ctx, req, d)
		}
	}
	if d.Verdict != Allow {
		return tool.Errorf(RefusedPrefix + d.Reason), nil
	}
	return g.inner.Call(ctx, in, tc)
}

// decide asks the gate, refusing if it fails to answer sensibly.
func (g *guarded) decide(ctx context.Context, req Request) (d Decision) {
	defer func() {
		if r := recover(); r != nil {
			d = refuse("the approval gate failed")
		}
	}()
	if g.gate == nil {
		return refuse("no approval gate is configured")
	}
	d = g.gate.Decide(ctx, req)
	if d.Verdict != Allow && d.Verdict != Refuse {
		// An unresolved ask, or anything unexpected, is a refusal.
		reason := d.Reason
		if reason == "" {
			reason = ApprovalUnavailable
		}
		d = Decision{Verdict: Refuse, Reason: reason, Asked: d.Verdict == Ask || d.Asked}
	}
	if d.Verdict == Refuse && d.Reason == "" {
		d.Reason = "refused"
	}
	return d
}

func (g *guarded) request(in json.RawMessage, tc *tool.ToolContext) Request {
	req := Request{Input: in, RunID: g.info.RunID, Scope: g.info.Scope, Tool: Descriptor{Kind: KindTool, Name: g.inner.Name()}}
	if tc != nil {
		req.CallID = tc.ToolUseID
	}
	// The binding only identifies the tool. The decision is then made on
	// that binding's class, provenance and target, for this call.
	if b, ok := Describe(g.inner); ok {
		req.Tool, req.Target = b.Descriptor, b.Target
		req.Registered = b.Registry == g.info.Registry && sameTool(g.inner, b, g.info.Registry, g.hash)
	}
	if ct := findCallTargeter(g.inner, req.Tool.Class); ct != nil {
		t, err := ct.CallTarget(in)
		if err != nil {
			// No usable target: an empty site never lies in any scope.
			t = Target{Kind: TargetSite}
		}
		req.Target = &t
	}
	return req
}

// perCallTarget reports whether a class names its target per call. A
// read-corpus tool's target is always the folder it is bound to.
func perCallTarget(c Class) bool { return c == ClassNetwork || c == ClassAct }

// findCallTargeter finds the CallTargeter of a tool of class c: on a
// wrapper outside the binding, or on the bound tool itself, never deeper,
// and only for a class that names its target per call. So nothing can
// replace a read-corpus tool's bound folder.
func findCallTargeter(t tool.CoreTool, c Class) CallTargeter {
	if !perCallTarget(c) {
		return nil
	}
	for t != nil {
		if b, ok := t.(*bound); ok {
			ct, _ := b.inner.(CallTargeter)
			return ct
		}
		if ct, ok := t.(CallTargeter); ok {
			return ct
		}
		u, ok := t.(Unwrapper)
		if !ok {
			return nil
		}
		t = u.Unwrap()
	}
	return nil
}
