// Package adapter runs one agent on Norma's harness loop with a context ledger
// and a swappable context policy plugged in.
//
// Seams used (all from github.com/Autumn-27/norma/harness):
//   - harness.Recorder: every message the loop appends is turned into ledger
//     rows and written to the store. The loop does not record the initial
//     messages it is given, so Run records the task message itself.
//   - harness.Compactor + harness.ContextView: Pre is a no-op (history is never
//     rewritten); View asks the policy for decisions and returns the projected
//     message array for that one request. Norma documents View as pure and
//     never writes its result back to the loop's history.
//   - llm.Provider: wrapped to time each request and capture reported usage,
//     producing one calls row per model request.
//   - tool.CoreTool: every tool is wrapped by capability.Guard, so each call
//     is put to the approval gate just before it executes (after Norma's
//     schema check). Decisions that are not a plain allow are recorded in
//     gate_decisions. The run's tools and policy, with their provenance,
//     and its scope are recorded with the run (run_components, run_scope).
//
// The adapter calls harness.Query directly rather than agentcore.Session,
// because agentcore.Options has no way to pass a custom Recorder (it only
// wires one through a transcript.Store).
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// DefaultSystemPrompt is used when Config.System is empty.
const DefaultSystemPrompt = "You are a careful analyst working in a read-only directory. " +
	"Use the tools to read the material you need, then answer the task. " +
	"Base the answer only on what you have read. When you are done, reply with the final answer and no tool calls."

// Store is the persistence a run writes to. *store.DB implements it.
type Store interface {
	CreateRunWith(ctx context.Context, r store.Run, p store.Provenance) error
	FinishRun(ctx context.Context, id string, ended time.Time, reason, errText, finalText string) error
	AppendRows(ctx context.Context, rows ...ledger.Row) error
	RecordDecisions(ctx context.Context, runID string, step int, ds []policy.Decision) error
	RecordCall(ctx context.Context, c store.Call) error
	RecordAuxCall(ctx context.Context, a store.AuxCall) error
	MergeRunConfig(ctx context.Context, runID string, kv map[string]any) error
	RecordGateDecision(ctx context.Context, d store.GateDecision) error
}

// ConfigFinalReply is the config_json key recording an empty final reply
// (FinalReplyEmpty); absent when the reply had text or a tool call.
const (
	ConfigFinalReply = "final_reply"
	FinalReplyEmpty  = "empty"
)

// ReasonBenchError is the terminal reason recorded when the bench itself
// failed (for example a store write) and the run was stopped because of it.
const ReasonBenchError harness.TerminalReason = "bench_error"

// ReasonStepComplete is the terminal reason of a run in step mode that made
// its one model call.
const ReasonStepComplete harness.TerminalReason = "step_complete"

// Run modes, as stored in runs.mode.
const (
	ModeForward = store.ModeForward
	ModeStep    = store.ModeStep
)

// DefaultAuxMaxTokens caps an aux reply when the policy passes no cap.
const DefaultAuxMaxTokens = 2048

// harnessDefaultMaxTokens is the output cap Norma's loop uses when MaxTokens
// is 0 (harness loop.maxTokens). Step mode builds its one request itself and
// must send what the loop would; TestStepRequestMatchesForwardRequest
// catches drift.
const harnessDefaultMaxTokens = 32768

// Config configures one run.
type Config struct {
	Provider llm.Provider
	Model    string // recorded only; the provider already knows its model
	Store    Store
	Policy   policy.ContextPolicy
	Counter  ledger.TokenCounter // nil means ledger.EstimateCounter
	Tools    []tool.CoreTool
	System   []string
	Task     string
	// Prime, for a fork, is the parent's recorded policy state. When set and
	// Policy implements policy.Primer, the policy is primed with the seed
	// rows (as this run records them) before the first request, so a
	// stateful policy continues where the parent's was instead of starting
	// cold. config_json policy_prime records the outcome: "primed",
	// "stateless" (the policy keeps no state, so needs none) or "cold: why"
	// (Prime refused; the run goes on with a cold policy).
	Prime *policy.Recorded
	// Budget is passed to the policy. A zero Overhead is filled with the
	// run's estimate of the system prompt and tool definitions (the
	// est_overhead_tokens recorded on every call); a negative one means the
	// policy sees 0 (a fork of a run recorded before policies saw overhead).
	// The value used is recorded as config_json policy_overhead.
	Budget policy.Budget

	MaxTurns  int
	MaxTokens int
	// MaxDuration bounds the run's wall-clock time (0 = unlimited). It is
	// passed to Norma, which checks it at turn boundaries, and also set as a
	// deadline on the run's context, which is what interrupts a model call
	// that has stalled.
	MaxDuration  time.Duration
	NonStreaming bool
	WorkingDir   string

	// Temperature is sent with every model call when set.
	Temperature *float64

	// Seed, when set, holds rows from another run's ledger, normally a
	// parent's rows with Step < ForkStep, copied in order before the first
	// model call (see ledger.Builder.Seed for how they are renumbered). The
	// run then starts from the messages the seed rebuilds instead of from
	// Task. Set Task to the parent's task so it is recorded; when Task is
	// empty the first seed row's text is recorded. The seed must start and
	// end with a user message, keep each tool call paired with its result,
	// and have non-decreasing steps.
	Seed []ledger.Row
	// AppendTask, with a Seed, adds Task as a new user message after the
	// seeded messages, recorded as a row born in this run, and records Task
	// as the run's task. This is how a chat continues turn by turn: the seed
	// is the conversation so far and must end with a completed assistant turn
	// (an assistant message with no tool calls). The appended row's step is
	// the first call's step minus 1, so that call sees it. Task must not be
	// empty. Without a Seed it changes nothing (Task is the first
	// message anyway).
	AppendTask bool
	// ParentRunID and ForkStep record where a fork came from. With a seed,
	// the run's first model call is numbered ForkStep (every seed row must be
	// of an earlier step), so its calls line up with the parent's; without
	// ForkStep it is numbered one past the last seed row's step. ForkStep
	// needs a Seed.
	ParentRunID string
	ForkStep    int
	GroupID     string
	// Axes are the settings this run varies, stored as runs.axes_json.
	Axes map[string]any
	// Mode is ModeForward (the default) or ModeStep: exactly one model call,
	// no tool executed, terminal reason step_complete.
	Mode      string
	SessionID string
	AgentRole string
	AgentName string
	// Endpoint is the model server, recorded as host and port only: a
	// scheme, credentials, path or query in it are dropped (see EndpointOf).
	Endpoint string

	// Gate, when set, is called before every model request the run makes
	// (turns and aux calls) and the returned release is called once the
	// reply has been read or the request failed. Time spent waiting in Gate
	// is not part of the call's recorded latency (the clock starts after
	// Gate returns). An error from Gate fails that request with the error,
	// without calling the provider; the request is still recorded, as a call
	// or aux call carrying that error. A nil release is allowed.
	Gate func(ctx context.Context) (release func(), err error)

	// ToolGate decides every tool call before it executes; nil means
	// capability.Default with no approver: registered built-in tools that
	// read the corpus inside the scope, and board tools, are allowed, and
	// everything else is refused. Not to be confused with Gate above, which
	// paces model requests.
	ToolGate capability.Gate
	// ToolRegistry is the registry the run's tools must have been resolved
	// from; nil means capability.Tools. A tool from anywhere else is
	// refused when called.
	ToolRegistry *capability.Registry
	// Scope is what the run may touch. When it names nothing, it is the
	// corpus folder: WorkingDir if set, otherwise the folders the run's
	// read-corpus tools are bound to. It is recorded with the run.
	Scope capability.Scope

	// ModelHook, when set, is called just before every model request the
	// run sends (turns and aux calls), with the request, and may hold it
	// (capability.ModelHook). Nil, today's setting everywhere, skips it.
	// Time spent in it is not part of the call's recorded latency. When it
	// or ToolGate is set and MaxDuration is zero, the run gets a deadline
	// of HoldCeiling, so a hold never waits forever.
	ModelHook capability.ModelHook

	// AuxProvider serves the model calls policies make through
	// policy.Request.Aux; nil means Provider. AuxModel is recorded on those
	// calls; empty means Model.
	AuxProvider llm.Provider
	AuxModel    string

	// Extra is merged into the run's config_json for later analysis.
	Extra map[string]any
	// RunID overrides the generated run id (tests).
	RunID string
}

// Result summarises a finished run.
type Result struct {
	RunID  string
	Text   string
	Reason harness.TerminalReason
	Err    error
	// Usage is the provider-reported total (zero if never reported).
	Usage llm.Usage
	Turns int
	Calls int
	// EstViewTokens sums the estimated view size over all calls.
	EstViewTokens int
	// LastStopReason is the stop reason the provider gave for the last model
	// call, as recorded in calls.stop_reason (for example "end_turn",
	// "tool_use" or "max_tokens"; the exact words are the provider's). It
	// tells a natural stop from a reply cut off by the output token limit.
	// Empty when no call completed or the provider gave none.
	LastStopReason string
	// Resumed counts the replies Norma resumed in forward mode after they
	// were cut off at the output token limit (each adds a user message
	// starting with "Output token limit hit."). When the final answer was
	// resumed, Text joins its parts.
	Resumed int
	// FinalResumed counts the resumptions within the final answer alone
	// (the ones Text joined), so a run cut off before a tool call and later
	// ending cleanly has Resumed 1 but FinalResumed 0.
	FinalResumed int
	// EmptyFinalReply is true when the run ended normally (completed, or
	// step_complete in step mode) but the final reply had no text and no
	// tool call, for example only a thinking block. Norma's reason is
	// kept; config_json records final_reply "empty".
	EmptyFinalReply bool
}

// lastReplyCalls reports whether the last assistant message (the rows
// after the last user row) holds a tool call.
func lastReplyCalls(rows []ledger.Row) bool {
	for i := len(rows) - 1; i >= 0 && rows[i].Role == llm.RoleAssistant; i-- {
		if rows[i].Kind == ledger.KindToolUse {
			return true
		}
	}
	return false
}

// resumeNudge starts the user message Norma adds to resume a reply cut off
// at the output token limit.
const resumeNudge = "Output token limit hit."

// finalText joins the trailing assistant text of rows across resumption
// nudges, so a final answer cut off and resumed reads whole ("I counted " +
// "7 files"). trailing counts the nudges inside that answer and resumed
// those in the whole run (rows this run added; copied fork rows carry an
// origin and are not counted).
func finalText(rows []ledger.Row) (text string, trailing, resumed int) {
	isNudge := func(r ledger.Row) bool {
		return r.Role == llm.RoleUser && r.Kind == ledger.KindText && strings.HasPrefix(r.Block.Text, resumeNudge)
	}
	for _, r := range rows {
		if r.Origin == "" && isNudge(r) {
			resumed++
		}
	}
	var parts []string
scan:
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		switch {
		case r.Role == llm.RoleAssistant && r.Kind == ledger.KindText:
			parts = append(parts, r.Block.Text)
		case r.Role == llm.RoleAssistant && r.Kind == ledger.KindToolUse:
			break scan
		case r.Role == llm.RoleAssistant:
			// thinking and other blocks carry no answer text
		case isNudge(r):
			trailing++
		default:
			break scan
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, ""), trailing, resumed
}

// NewRunID returns a sortable, reasonably unique run id.
func NewRunID() string {
	return time.Now().UTC().Format("20060102-150405.000000")
}

// Run executes the task to completion and records everything in the store.
// The returned error is for failures of the bench itself (store writes,
// configuration); a model or tool failure ends the run with a terminal reason
// and is reported in Result.Err.
func Run(ctx context.Context, cfg Config) (Result, error) {
	if cfg.Provider == nil || cfg.Store == nil {
		return Result{}, errors.New("adapter: Provider and Store are required")
	}
	if cfg.Policy == nil {
		cfg.Policy = policy.None{}
	}
	if cfg.Counter == nil {
		cfg.Counter = ledger.EstimateCounter{}
	}
	if len(cfg.System) == 0 {
		cfg.System = []string{DefaultSystemPrompt}
	}
	runID := cfg.RunID
	if runID == "" {
		runID = NewRunID()
	}
	switch cfg.Mode {
	case "":
		cfg.Mode = ModeForward
	case ModeForward, ModeStep:
	default:
		return Result{}, fmt.Errorf("adapter: unknown mode %q (want %s or %s)", cfg.Mode, ModeForward, ModeStep)
	}
	firstStep, err := checkSeed(cfg.Seed, cfg.ForkStep, cfg.AppendTask)
	if err != nil {
		return Result{}, err
	}
	if cfg.AppendTask && len(cfg.Seed) > 0 && strings.TrimSpace(cfg.Task) == "" {
		return Result{}, errors.New("adapter: AppendTask needs a Task to append")
	}
	if cfg.Task == "" && len(cfg.Seed) > 0 {
		cfg.Task = cfg.Seed[0].Text()
	}
	axes := []byte("{}")
	if len(cfg.Axes) > 0 {
		if axes, err = json.Marshal(cfg.Axes); err != nil {
			return Result{}, fmt.Errorf("adapter: axes: %w", err)
		}
	}

	reg := cfg.ToolRegistry
	if reg == nil {
		reg = capability.Tools
	}
	scope, err := runScope(cfg, reg)
	if err != nil {
		return Result{}, err
	}
	toolGate := cfg.ToolGate
	if toolGate == nil {
		toolGate = capability.Default{}
	}
	// recordGate is set to the bench's once it exists; no tool runs before.
	var recordGate func(ctx context.Context, req capability.Request, d capability.Decision)
	guarded := make([]tool.CoreTool, len(cfg.Tools))
	for i, t := range cfg.Tools {
		guarded[i] = capability.Guard(t, toolGate, capability.CallInfo{RunID: runID, Scope: scope, Registry: reg,
			Record: func(ctx context.Context, req capability.Request, d capability.Decision) { recordGate(ctx, req, d) }})
	}
	prov := provenanceOf(cfg.Policy, cfg.Tools, scope, reg)

	registry := tool.NewRegistry(guarded...)
	overhead := EstimateOverhead(cfg.Counter, cfg.System, registry.Schemas())
	policyOverhead := cfg.Budget.Overhead
	switch {
	case policyOverhead == 0:
		policyOverhead = overhead
	case policyOverhead < 0:
		policyOverhead = 0
	}

	// The seed is renumbered now, so a fork's policy can be primed with the
	// rows exactly as they will be recorded.
	builder := ledger.NewBuilder(runID, cfg.Counter)
	var seeded []ledger.Row
	if len(cfg.Seed) > 0 {
		seeded = builder.Seed(cfg.Seed)
	}
	primeNote := ""
	if cfg.Prime != nil {
		primeNote = "stateless"
		if p, ok := cfg.Policy.(policy.Primer); ok {
			primeNote = "primed"
			if err := p.Prime(ledger.CloneRows(seeded), *cfg.Prime); err != nil {
				primeNote = "cold: " + err.Error()
			}
		}
	}

	conf := map[string]any{
		"max_turns":      cfg.MaxTurns,
		"max_tokens":     cfg.MaxTokens,
		"max_duration":   cfg.MaxDuration.String(),
		"non_streaming":  cfg.NonStreaming,
		"context_window": cfg.Budget.ContextWindow,
		"target_tokens":  cfg.Budget.Target,
		// policy_overhead is the Budget.Overhead the policy saw at every
		// call, so a fork can show its policy the same.
		"policy_overhead": policyOverhead,
		"system":          cfg.System,
	}
	var toolNames []string
	for _, t := range cfg.Tools {
		toolNames = append(toolNames, t.Name())
	}
	conf["tools"] = toolNames
	// tool_schemas are the definitions every request sent, so a fork can
	// send the same ones or show where its tools differ.
	conf["tool_schemas"] = registry.Schemas()
	if cfg.Temperature != nil {
		conf["temperature"] = *cfg.Temperature
	}
	if len(cfg.Seed) > 0 {
		conf["seed_rows"] = len(cfg.Seed)
		if cfg.AppendTask {
			conf["append_task"] = true
		}
	}
	if cfg.AuxModel != "" {
		conf["aux_model"] = cfg.AuxModel
	}
	if primeNote != "" {
		conf["policy_prime"] = primeNote
	}
	if cfg.MaxDuration <= 0 && runLimit(cfg) > 0 {
		// The deadline a holding gate or hook added (see runLimit).
		conf["hold_ceiling"] = runLimit(cfg).String()
	}
	for k, v := range cfg.Extra {
		conf[k] = v
	}
	confJSON, _ := json.Marshal(conf)

	start := time.Now()
	if err := cfg.Store.CreateRunWith(ctx, store.Run{
		ID: runID, StartedAt: start, Task: cfg.Task, Model: cfg.Model,
		Policy: cfg.Policy.Name(), TokenCounter: cfg.Counter.Name(), ConfigJSON: string(confJSON),
		RunLinks: store.RunLinks{
			ParentRunID: cfg.ParentRunID, ForkStep: cfg.ForkStep, GroupID: cfg.GroupID, AxesJSON: string(axes),
			Mode: cfg.Mode, SessionID: cfg.SessionID, AgentRole: cfg.AgentRole, AgentName: cfg.AgentName,
			Endpoint: EndpointOf(cfg.Endpoint),
		},
	}, prov); err != nil {
		return Result{}, fmt.Errorf("adapter: create run: %w", err)
	}

	// The first bench failure cancels runCtx so the loop stops instead of
	// making more model calls against an incomplete ledger.
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if limit := runLimit(cfg); limit > 0 {
		var stop context.CancelFunc
		runCtx, stop = context.WithTimeout(runCtx, limit)
		defer stop()
	}

	b := &bench{
		ctx: runCtx, cancel: cancel, cfg: cfg, runID: runID,
		builder:     builder,
		step:        firstStep - 1,
		auxProvider: cfg.AuxProvider,
		auxModel:    cfg.AuxModel,
	}
	if b.auxProvider == nil {
		b.auxProvider = cfg.Provider
	}
	recordGate = b.recordGate
	if b.auxModel == "" {
		b.auxModel = cfg.Model
	}
	var initial []llm.Message
	if len(cfg.Seed) > 0 {
		initial = b.recordSeed(seeded)
		if cfg.AppendTask {
			task := llm.UserText(cfg.Task)
			b.RecordMessage(task, llm.Usage{})
			initial = append(initial, task)
		}
	} else {
		first := llm.UserText(cfg.Task)
		b.RecordMessage(first, llm.Usage{})
		initial = []llm.Message{first}
	}
	if b.err != nil {
		finishErr := cfg.Store.FinishRun(context.WithoutCancel(ctx), runID, time.Now(), string(ReasonBenchError), b.err.Error(), "")
		return Result{RunID: runID, Reason: ReasonBenchError, Err: b.err}, errors.Join(b.err, finishErr)
	}
	b.overhead, b.policyOverhead = overhead, policyOverhead

	var term *harness.Terminal
	var streamErr error
	if cfg.Mode == ModeStep {
		term = b.stepOnce(runCtx, initial, registry)
	} else {
		in := harness.QueryInput{
			Provider:       &meteredProvider{inner: cfg.Provider, b: b},
			System:         cfg.System,
			Messages:       initial,
			Tools:          registry,
			MaxTokens:      cfg.MaxTokens,
			Temperature:    cfg.Temperature,
			MaxTurns:       cfg.MaxTurns,
			MaxDuration:    cfg.MaxDuration,
			NonStreaming:   cfg.NonStreaming,
			WorkingDir:     cfg.WorkingDir,
			PermissionMode: permission.ModeDontAsk, // read-only tools are allowed; nothing ever prompts
			Compactor:      b,
			Recorder:       b,
		}
		for ev, err := range harness.Query(runCtx, in, harness.QueryDeps{}) {
			if err != nil {
				streamErr = err
				break
			}
			if ev.Kind == harness.KindResult {
				term = ev.Terminal
			}
		}
	}

	res := Result{RunID: runID}
	b.mu.Lock()
	res.Calls, res.EstViewTokens, res.Usage, res.LastStopReason = b.calls, b.estViewTotal, b.usage, b.lastStop
	benchErr := b.err
	joined, trailing, resumed := finalText(b.rows)
	calls := lastReplyCalls(b.rows)
	b.mu.Unlock()
	res.Resumed, res.FinalResumed = resumed, trailing

	reason, errText := "", ""
	switch {
	case term != nil:
		res.Text, res.Reason, res.Err, res.Turns = term.Text, term.Reason, term.Err, term.Turns
		if trailing > 0 && joined != "" {
			// Norma's Text is only the last assistant message, the tail
			// of a resumed answer.
			res.Text = joined
		}
		reason = string(term.Reason)
		res.EmptyFinalReply = term.Err == nil && (term.Reason == harness.ReasonCompleted || term.Reason == ReasonStepComplete) &&
			strings.TrimSpace(res.Text) == "" && !calls
	case streamErr != nil:
		res.Err, reason = streamErr, "stream_error"
	default:
		reason = "no_terminal"
	}
	if benchErr != nil {
		// The loop was stopped by the bench, so its own reason (usually an
		// abort) would hide the cause.
		res.Reason, reason = ReasonBenchError, string(ReasonBenchError)
		if res.Err == nil || errors.Is(res.Err, context.Canceled) {
			res.Err = benchErr
		}
	}
	if res.Err != nil {
		errText = res.Err.Error()
	}
	if res.EmptyFinalReply && benchErr == nil {
		if err := cfg.Store.MergeRunConfig(context.WithoutCancel(ctx), runID, map[string]any{ConfigFinalReply: FinalReplyEmpty}); err != nil {
			benchErr = err
		}
	}
	// Record the outcome even if ctx was cancelled.
	if err := cfg.Store.FinishRun(context.WithoutCancel(ctx), runID, time.Now(), reason, errText, res.Text); err != nil && benchErr == nil {
		benchErr = err
	}
	return res, benchErr
}

// bench is the per-run state shared by the Recorder, the ContextView and the
// metered provider. Norma calls all three from the loop goroutine; the mutex
// guards against tools or future concurrency regardless.
type bench struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	cfg    Config
	runID  string

	// auxProvider and auxModel serve and label policy aux calls; auxSeq
	// numbers them. Aux calls happen inside View, which holds mu, so the aux
	// path never takes mu.
	auxProvider llm.Provider
	auxModel    string
	auxSeq      atomic.Int64

	mu      sync.Mutex
	builder *ledger.Builder
	rows    []ledger.Row // in-memory mirror of the stored ledger
	step    int          // model requests started so far
	pending *pendingCall // view built for the request about to be sent
	calls   int
	usage   llm.Usage
	// estViewTotal sums estimated view tokens over calls.
	estViewTotal int
	// overhead estimates the tokens every request carries outside the
	// ledger rows: the system prompt and the tool definitions.
	overhead int
	// policyOverhead is the Budget.Overhead given to the policy.
	policyOverhead int
	lastStop       string // stop reason of the last completed call
	err            error  // first bench failure (store write etc.)
}

type pendingCall struct {
	step        int
	view        []policy.ViewItem
	estView     int
	estFull     int
	policyError string
}

// recordGate stores a gate decision that was not a plain allow. A failure
// to store it stops the run, like any other store failure: the record of
// what the gate refused must not silently go missing.
func (b *bench) recordGate(ctx context.Context, req capability.Request, d capability.Decision) {
	gd := store.GateDecision{RunID: b.runID, At: time.Now(), CallID: req.CallID, Tool: req.Tool.Name,
		Class: string(req.Tool.Class), Provenance: string(req.Tool.Provenance), Verdict: string(d.Verdict),
		Asked: d.Asked, Reason: d.Reason}
	if !req.Registered && req.Tool.Provenance != capability.Recorded {
		gd.Provenance = UnregisteredTool
	}
	if req.Target != nil {
		gd.Target = req.Target.String()
	}
	err := b.cfg.Store.RecordGateDecision(context.WithoutCancel(ctx), gd)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail(err)
}

// UnregisteredTool is the provenance recorded for a tool that no registry
// bound (the gate refuses every call to it). A recorded definition keeps
// its own provenance, capability.Recorded.
const UnregisteredTool = "unregistered"

// holdCeiling bounds a run that has no MaxDuration but has a tool gate or
// model hook that may hold it (see runLimit). A variable so tests can
// shorten it.
var holdCeiling = HoldCeiling

// HoldCeiling is the longest a run with no MaxDuration may last when it has
// a non-default ToolGate or a ModelHook, either of which may block waiting
// for an outside decision. Without it such a run, if never released and
// never stopped, would wait forever.
const HoldCeiling = 6 * time.Hour

// runLimit is the deadline set on the run's context: MaxDuration, or
// holdCeiling when MaxDuration is zero and something may hold the run.
func runLimit(cfg Config) time.Duration {
	if cfg.MaxDuration > 0 {
		return cfg.MaxDuration
	}
	if cfg.ToolGate != nil || cfg.ModelHook != nil {
		return holdCeiling
	}
	return 0
}

// runScope is the run's scope: cfg.Scope, or else the corpus folder (see
// Config.Scope).
func runScope(cfg Config, reg *capability.Registry) (capability.Scope, error) {
	if !cfg.Scope.IsZero() {
		return cfg.Scope, nil
	}
	if cfg.WorkingDir != "" {
		s, err := capability.CorpusScope(cfg.WorkingDir)
		if err != nil {
			return capability.Scope{}, fmt.Errorf("adapter: scope: %w", err)
		}
		return s, nil
	}
	var s capability.Scope
	seen := map[string]bool{}
	for _, t := range cfg.Tools {
		b, ok := capability.Identify(t, reg)
		if !ok || b.Target == nil || b.Target.Kind != capability.TargetFolder || seen[b.Target.Location] {
			continue
		}
		seen[b.Target.Location] = true
		s.Targets = append(s.Targets, *b.Target)
	}
	return s, nil
}

// provenanceOf describes the run's policy and tools, in that order, and its
// scope, for the run record. A tool that does not count as registered in
// reg (capability.Identify) is recorded as unregistered, as the gate will
// treat it.
func provenanceOf(p policy.ContextPolicy, ts []tool.CoreTool, scope capability.Scope, reg *capability.Registry) store.Provenance {
	comp := func(d capability.Descriptor) store.Component {
		return store.Component{Kind: string(d.Kind), Name: d.Name, Class: string(d.Class), Provenance: string(d.Provenance),
			Version: d.Version, SHA256: d.SHA256}
	}
	out := store.Provenance{Components: []store.Component{comp(capability.DescribePolicy(p, p.Name()))}}
	for _, t := range ts {
		if b, ok := capability.Identify(t, reg); ok {
			out.Components = append(out.Components, comp(b.Descriptor))
			continue
		}
		if b, ok := capability.Describe(t); ok && b.Descriptor.Provenance == capability.Recorded {
			out.Components = append(out.Components, comp(b.Descriptor))
			continue
		}
		out.Components = append(out.Components, store.Component{Kind: string(capability.KindTool), Name: t.Name(), Provenance: UnregisteredTool})
	}
	for _, t := range scope.Targets {
		out.Scope = append(out.Scope, store.ScopeTarget{Kind: string(t.Kind), Name: t.Name, Location: t.Location})
	}
	return out
}

func (b *bench) fail(err error) {
	if err != nil && b.err == nil {
		b.err = err
		b.cancel(fmt.Errorf("adapter: store write failed: %w", err))
	}
}

// RecordMessage implements harness.Recorder.
func (b *bench) RecordMessage(m llm.Message, _ llm.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.builder.Add(m, b.step)
	b.rows = append(b.rows, rows...)
	b.fail(b.cfg.Store.AppendRows(context.WithoutCancel(b.ctx), rows...))
}

// RecordBoundary implements harness.Recorder. This adapter never compacts, so
// no boundary is expected.
func (b *bench) RecordBoundary(llm.BoundaryMeta) {}

// Pre implements harness.Compactor: the history is never rewritten.
func (b *bench) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message { return msgs }

// Reactive implements harness.Compactor: no overflow recovery in this increment.
func (b *bench) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	return msgs, false
}

// IsOverflow implements harness.Compactor.
func (b *bench) IsOverflow(error) bool { return false }

// View implements harness.ContextView. It projects the ledger through the
// policy for one request. On any policy failure it falls back to sending
// everything full and records the reason on the call.
func (b *bench) View(ctx context.Context, msgs []llm.Message) []llm.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.step++
	rows := append([]ledger.Row(nil), b.rows...) // policy.Decide hands the policy a deep copy
	pc := &pendingCall{step: b.step, estFull: ledger.TotalTokens(rows)}
	b.pending = pc

	// The ledger mirrors the loop's history one message at a time. If it does
	// not (a Norma feature this adapter does not handle appended a message
	// without recording it), send Norma's own view and flag the call.
	if b.builder.Messages() != len(msgs) {
		pc.policyError = fmt.Sprintf("ledger out of sync: %d messages recorded, loop has %d; sent unprojected", b.builder.Messages(), len(msgs))
		v := policy.Project(rows, nil, b.cfg.Counter)
		pc.view, pc.estView = v.Items, v.Tokens
		return llm.MessagesForAPI(msgs)
	}

	aux := &auxCaller{b: b, step: b.step}
	budget := b.cfg.Budget
	budget.Overhead = b.policyOverhead
	decisions, err := policy.Decide(ctx, b.cfg.Policy, policy.Request{
		RunID: b.runID, Step: b.step, Rows: rows, FullTokens: pc.estFull, Budget: budget, Aux: aux,
	})
	b.fail(aux.storeError())
	if err == nil {
		err = policy.Validate(rows, decisions)
	}
	if err != nil {
		pc.policyError = err.Error()
		decisions = nil
	}
	b.fail(b.cfg.Store.RecordDecisions(context.WithoutCancel(ctx), b.runID, b.step, decisions))
	v := policy.Project(rows, decisions, b.cfg.Counter)
	pc.view, pc.estView = v.Items, v.Tokens
	// MessagesForAPI is Norma's default request sanitiser (boundary slicing and
	// tool-pair repair). The projection keeps pairs intact, so this is a
	// backstop that should be a no-op.
	return llm.MessagesForAPI(v.Messages)
}

// finishCall writes the calls row for the request that just completed.
func (b *bench) finishCall(started time.Time, usage llm.Usage, stop string, callErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pc := b.pending
	b.pending = nil
	if pc == nil {
		// A request was sent without View being consulted; record it anyway.
		b.step++
		pc = &pendingCall{step: b.step, policyError: "no view was built for this request"}
	}
	c := store.Call{
		RunID: b.runID, Step: pc.step, StartedAt: started, Latency: time.Since(started),
		EstViewTokens: pc.estView, EstFullTokens: pc.estFull, View: pc.view,
		StopReason: stop, PolicyError: pc.policyError,
	}
	// Local servers often omit usage; zero across the board is stored as NULL.
	if usage != (llm.Usage{}) {
		in, out, cached := usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens
		c.InputTokens, c.OutputTokens, c.CachedTokens = &in, &out, &cached
	}
	c.EstOverheadTokens = b.overhead
	c.Calibration = Calibration(c.InputTokens, c.EstViewTokens, c.EstOverheadTokens)
	if callErr != nil {
		c.Error = callErr.Error()
	}
	b.calls++
	b.lastStop = stop
	b.estViewTotal += pc.estView
	b.usage.Add(usage)
	b.fail(b.cfg.Store.RecordCall(context.WithoutCancel(b.ctx), c))
}

// turnCall describes a turn's request for the model hook: the step is the
// one View prepared it for.
func (b *bench) turnCall(req llm.CompletionRequest) func() capability.ModelCall {
	return func() capability.ModelCall {
		b.mu.Lock()
		step := b.step
		if b.pending != nil {
			step = b.pending.step
		}
		b.mu.Unlock()
		return capability.ModelCall{RunID: b.runID, Step: step, Request: req}
	}
}

// meteredProvider wraps a Provider to time each request and capture usage.
type meteredProvider struct {
	inner llm.Provider
	b     *bench
}

func (p *meteredProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		release, err := p.b.gate(ctx, p.b.turnCall(req))
		if err != nil {
			p.b.finishCall(time.Now(), llm.Usage{}, "", err)
			yield(llm.StreamEvent{}, err)
			return
		}
		defer release()
		started := time.Now()
		acc := llm.NewAccumulator()
		var callErr error
		defer func() { p.b.finishCall(started, acc.Usage, acc.StopReason, callErr) }()
		for ev, err := range p.inner.Stream(ctx, req) {
			if err != nil {
				callErr = err
				yield(ev, err)
				return
			}
			acc.Add(ev)
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *meteredProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	release, err := p.b.gate(ctx, p.b.turnCall(req))
	if err != nil {
		p.b.finishCall(time.Now(), llm.Usage{}, "", err)
		return llm.Message{}, "", llm.Usage{}, err
	}
	defer release()
	started := time.Now()
	msg, stop, usage, err := p.inner.Complete(ctx, req)
	p.b.finishCall(started, usage, stop, err)
	return msg, stop, usage, err
}

// gate calls Config.ModelHook, if any, with the request about to be sent,
// then waits for Config.Gate, if any, and returns the release to call when
// the request is over (never nil). call builds the hook's argument; it is
// only called when there is a hook.
func (b *bench) gate(ctx context.Context, call func() capability.ModelCall) (func(), error) {
	if b.cfg.ModelHook != nil {
		if err := b.cfg.ModelHook.BeforeModelCall(ctx, call()); err != nil {
			return nil, fmt.Errorf("adapter: held before the model call: %w", err)
		}
	}
	if b.cfg.Gate == nil {
		return func() {}, nil
	}
	release, err := b.cfg.Gate(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: gate: %w", err)
	}
	if release == nil {
		release = func() {}
	}
	return release, nil
}

// CheckSeed reports whether Run would accept seed with the given ForkStep and
// AppendTask, so a caller can check a whole batch of runs before starting
// any of them.
func CheckSeed(seed []ledger.Row, forkStep int, appendTask bool) error {
	_, err := checkSeed(seed, forkStep, appendTask)
	return err
}

// checkSeed validates a seed and returns the number of the run's first model
// call. With appendTask the seed must instead end with a completed assistant
// turn (no tool calls), since the task is appended after it.
func checkSeed(seed []ledger.Row, forkStep int, appendTask bool) (int, error) {
	if len(seed) == 0 {
		if forkStep != 0 {
			return 0, errors.New("adapter: ForkStep needs a Seed")
		}
		return 1, nil
	}
	if seed[0].Role != llm.RoleUser {
		return 0, fmt.Errorf("adapter: seed must start with a user message, starts with %s row %s", seed[0].Role, seed[0].ID)
	}
	last := seed[len(seed)-1]
	switch {
	case appendTask && last.Role != llm.RoleAssistant:
		return 0, fmt.Errorf("adapter: with AppendTask the seed must end with a completed assistant turn, ends with %s row %s", last.Role, last.ID)
	case appendTask:
		for i := len(seed) - 1; i >= 0 && seed[i].Msg == last.Msg; i-- {
			if seed[i].Kind == ledger.KindToolUse {
				return 0, fmt.Errorf("adapter: with AppendTask the seed must end with a completed assistant turn, its last turn calls a tool (row %s)", seed[i].ID)
			}
		}
	case last.Role != llm.RoleUser:
		return 0, fmt.Errorf("adapter: seed must end with a user message (the task or tool results) unless AppendTask is set, ends with %s row %s", last.Role, last.ID)
	}
	for i, r := range seed {
		if r.Step < 0 {
			return 0, fmt.Errorf("adapter: seed row %s has negative step %d", r.ID, r.Step)
		}
		if i > 0 {
			prev := seed[i-1]
			if r.Step < prev.Step {
				return 0, fmt.Errorf("adapter: seed steps go backwards at row %s (step %d after %d)", r.ID, r.Step, prev.Step)
			}
			if r.Msg == prev.Msg && r.Role != prev.Role {
				return 0, fmt.Errorf("adapter: seed rows %s and %s share a message but not a role", prev.ID, r.ID)
			}
		}
	}
	if err := policy.CheckPairs(ledger.Messages(seed)); err != nil {
		return 0, fmt.Errorf("adapter: seed: %w", err)
	}
	if forkStep == 0 {
		return last.Step + 1, nil
	}
	if forkStep <= last.Step {
		return 0, fmt.Errorf("adapter: seed row %s is of step %d, not before ForkStep %d", last.ID, last.Step, forkStep)
	}
	return forkStep, nil
}

// recordSeed stores the renumbered seed rows (ledger.Builder.Seed) and
// returns the messages they rebuild, which start the conversation.
func (b *bench) recordSeed(rows []ledger.Row) []llm.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rows = append(b.rows, rows...)
	b.fail(b.cfg.Store.AppendRows(context.WithoutCancel(b.ctx), rows...))
	return ledger.Messages(ledger.CloneRows(rows))
}

// stepOnce is step mode: it builds the request Norma's loop would send for
// the next turn (same projection, system prompt, tool schemas, output cap and
// temperature), makes that one call through the metered provider, and
// records the reply. Tools named in the reply are not executed. Norma's loop
// cannot be used for this: it starts each tool as soon as its call has
// streamed, before any turn limit is checked, so MaxTurns 1 still runs tools.
func (b *bench) stepOnce(ctx context.Context, msgs []llm.Message, reg *tool.Registry) *harness.Terminal {
	maxTokens := b.cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = harnessDefaultMaxTokens
	}
	req := llm.CompletionRequest{
		System:      b.cfg.System,
		Messages:    b.View(ctx, msgs),
		Tools:       reg.Schemas(),
		MaxTokens:   maxTokens,
		Temperature: b.cfg.Temperature,
	}
	msg, usage, err := callOnce(ctx, &meteredProvider{inner: b.cfg.Provider, b: b}, req, b.cfg.NonStreaming)
	if err != nil {
		reason := harness.ReasonModelError
		if ctx.Err() != nil {
			reason = harness.ReasonAbortedStreaming
		}
		return &harness.Terminal{Reason: reason, Err: err, Usage: usage, Turns: 1}
	}
	b.RecordMessage(msg, usage)
	return &harness.Terminal{Reason: ReasonStepComplete, Text: msg.Text(), Usage: usage, Turns: 1}
}

// callOnce makes one request, streamed unless nonStreaming, and returns the
// assembled reply.
func callOnce(ctx context.Context, p llm.Provider, req llm.CompletionRequest, nonStreaming bool) (llm.Message, llm.Usage, error) {
	if nonStreaming {
		msg, _, usage, err := p.Complete(ctx, req)
		return msg, usage, err
	}
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, acc.Usage, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.Usage, nil
}

// auxCaller implements policy.Aux for one model request: every call is
// recorded in aux_calls against that request's step. It is built per View, so
// a store failure can be handed back to the bench after the policy returns.
type auxCaller struct {
	b    *bench
	step int

	mu       sync.Mutex
	storeErr error
}

var _ policy.Aux = (*auxCaller)(nil)

// Complete implements policy.Aux.
func (a *auxCaller) Complete(ctx context.Context, purpose, system, prompt string, maxTokens int) (string, error) {
	if maxTokens <= 0 {
		maxTokens = DefaultAuxMaxTokens
	}
	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText(prompt)}, MaxTokens: maxTokens}
	if system != "" {
		req.System = []string{system}
	}
	var msg llm.Message
	var usage llm.Usage
	release, err := a.b.gate(ctx, func() capability.ModelCall {
		return capability.ModelCall{RunID: a.b.runID, Step: a.step, Aux: true, Purpose: purpose, Request: req}
	})
	started := time.Now()
	if err == nil {
		msg, usage, err = callOnce(ctx, a.b.auxProvider, req, a.b.cfg.NonStreaming)
		release()
	}
	rec := store.AuxCall{
		RunID: a.b.runID, Seq: int(a.b.auxSeq.Add(1)), Step: a.step, Purpose: purpose, Model: a.b.auxModel,
		StartedAt: started, Latency: time.Since(started),
	}
	if usage != (llm.Usage{}) {
		in, out := usage.InputTokens, usage.OutputTokens
		rec.InputTokens, rec.OutputTokens = &in, &out
	}
	if err != nil {
		rec.Error = err.Error()
	}
	if serr := a.b.cfg.Store.RecordAuxCall(context.WithoutCancel(ctx), rec); serr != nil {
		a.mu.Lock()
		if a.storeErr == nil {
			a.storeErr = serr
		}
		a.mu.Unlock()
		return "", fmt.Errorf("adapter: record aux call: %w", serr)
	}
	if err != nil {
		return "", err
	}
	return msg.Text(), nil
}

func (a *auxCaller) storeError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.storeErr
}

// EndpointOf returns the host and port of a model endpoint URL, dropping the
// scheme, credentials, path and query. A value without a scheme is read as
// host[:port][/path]. It returns "" when no host can be found.
func EndpointOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// EstimateOverhead estimates, with counter, the tokens a request carries
// besides the conversation: each system prompt part and the tool definitions
// as the JSON they are sent as. It is an estimate in the same unit as the
// row sizes, which Calibration then relates to what the provider reported.
func EstimateOverhead(counter ledger.TokenCounter, system []string, tools []llm.ToolSchema) int {
	if counter == nil {
		counter = ledger.EstimateCounter{}
	}
	n := 0
	for _, s := range system {
		n += counter.Count(llm.TextBlock(s))
	}
	if len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			n += counter.Count(llm.TextBlock(string(raw)))
		}
	}
	return n
}

// Calibration is the reported input tokens of a call divided by its
// estimated size (view plus overhead): multiply an estimate by it to get a
// figure in the provider's tokens. Nil when usage was not reported, the
// report is zero, or there is no estimate to divide by. Norma reports input
// tokens including cached ones for every format, so caching does not skew it.
func Calibration(reportedInput *int, estView, estOverhead int) *float64 {
	if reportedInput == nil || *reportedInput <= 0 || estView+estOverhead <= 0 {
		return nil
	}
	f := float64(*reportedInput) / float64(estView+estOverhead)
	return &f
}
