// Package board is the blackboard layer: a planner and a pool of workers that
// coordinate only through a shared board (tasks, findings and an event log
// in the store), with a chat agent in front that the human talks to.
//
// Every agent turn is an ordinary adapter.Run with SessionID, AgentRole and
// AgentName set, so each planner wake, worker task, reviewer check and chat
// turn has its own ledger and shows in the viewer like any run. The
// orchestration between those runs (who is woken when, which task goes to
// which worker, when the session ends) is the code in runner.go. Nothing
// here scores or ranks outputs: everything is recorded and nothing judged.
//
// The prompts every role sees are in prompts.go, kept in one file so they
// can be read and changed in one place.
package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/tools"
	"github.com/andycop/agent-framework/web"
)

// Roles. A run's agent_role is one of these.
const (
	RolePlanner  = "planner"
	RoleWorker   = "worker"
	RoleReviewer = "reviewer"
	RoleChat     = "chat"
)

// Decomposition hints for the planner.
const (
	DecomposeCoarse = "coarse"
	DecomposeMedium = "medium"
	DecomposeFine   = "fine"
)

// Board visibility: what read_board (and the board view in a prompt) shows.
const (
	// VisAll shows every task with detail, owner and result, and every
	// finding.
	VisAll = "all"
	// VisOwn shows the agent's own task in full, every other task as title,
	// status and owner only, and every finding. The planner has no task of
	// its own, so for it this is every task's title and status plus every
	// finding (no task details or results).
	VisOwn = "own"
	// VisTitles shows task titles, statuses and owners only: no details,
	// results or findings (a worker still sees its own task in full).
	VisTitles = "titles"
)

// Planner wake rules: when, after the first plan, the planner is woken.
const (
	// WakeEveryCompletion wakes the planner after every finished task.
	WakeEveryCompletion = "every_completion"
	// WakeQueueEmpty wakes the planner only when no task is open or claimed.
	WakeQueueEmpty = "queue_empty"
	// WakeEveryN wakes the planner after every WakeEvery finished tasks, and
	// also when the queue is empty (otherwise the session would stall).
	WakeEveryN = "every_n"
	// WakeOnCompletion (the default) wakes the planner when a task
	// completes or fails, and also when the queue is empty. Completions that
	// land while the planner is awake, or within WakeSettle of the first,
	// give one next wake. Each wake shows the planner every fact new since
	// it last looked, findings of tasks still running included, so it can
	// invalidate a running task; the planner plans in rounds (at most
	// Limits.MaxTasksPerWake new tasks per wake) and gets a compact board.
	// Its last allowed wake is kept for when the work settles, and tells it
	// to finish.
	WakeOnCompletion = "on_completion"
	// WakeNewFacts is WakeOnCompletion that also wakes on every posted
	// finding: more wakes of the planner, the costliest model. Not the
	// default.
	WakeNewFacts = "new_facts"
)

// DefaultWakeSettle is how long the on_completion and new_facts rules wait
// after the first completion (or fact) before they wake the planner, so
// tasks finishing together give one wake rather than one each.
const DefaultWakeSettle = 5 * time.Second

// DefaultMinTasksPerWake is the floor of the default per-wake cap on new
// tasks under rounds: max(DefaultMinTasksPerWake, workers), so a round can
// keep every worker busy.
const DefaultMinTasksPerWake = 4

// Rounds reports whether the wake rule is one of the round-based rules
// (on_completion, new_facts): the planner plans in rounds, with a per-wake
// cap on new tasks, a compact wake message and a last-chance wake.
func (c Config) Rounds() bool { return c.WakeRule == WakeOnCompletion || c.WakeRule == WakeNewFacts }

// Who declares the goal met.
const (
	// DeciderPlanner: the planner's finish_goal ends the session.
	DeciderPlanner = "planner"
	// DeciderReviewer: the planner's finish_goal is a proposal; a separate
	// reviewer run approves it (the session ends) or rejects it (the planner
	// is woken again with the reason).
	DeciderReviewer = "reviewer"
)

// Session outcomes, stored in sessions.outcome.
const (
	OutcomeGoalMet           = "goal_met"
	OutcomeLimitModelCalls   = "limit_model_calls"
	OutcomeLimitPlannerWakes = "limit_planner_wakes"
	OutcomeLimitWallTime     = "limit_wall_time"
	OutcomeNoProgress        = "no_progress"
	OutcomeError             = "error"
	OutcomeCancelled         = "cancelled"
	// OutcomeNoAnswer: the goal was decided (approved by the reviewer, or
	// finished by the planner) with an answer that says the goal could not
	// be answered, for example the file or fact was not found. Not goal_met.
	OutcomeNoAnswer = "no_answer"
	// OutcomeNotApproved: the reviewer rejected the planner's answer
	// limits.max_rejections times, and the session ended without one (or
	// the person chose to end it so).
	OutcomeNotApproved = "not_approved"
)

// Duration is a time.Duration stored in JSON as a Go duration string ("15m").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// UnmarshalJSON implements json.Unmarshaler. It accepts a duration string or
// a number of nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		*d = Duration(v)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("duration must be a string like \"15m\": %s", b)
	}
	*d = Duration(n)
	return nil
}

// RoleConfig is the model and context settings of one role. Model empty
// means the endpoint's default model (AF_MODEL).
type RoleConfig struct {
	Model       string   `json:"model"`
	Policy      string   `json:"policy"`
	MaskKeep    int      `json:"mask_keep"`
	Tools       []string `json:"tools"` // read-only file tools by name, WebFetchTool and CommandTool; an empty list means none
	MaxTurns    int      `json:"max_turns"`
	MaxTokens   int      `json:"max_tokens"`
	MaxDuration Duration `json:"max_duration"` // one run of this role
	Temperature *float64 `json:"temperature,omitempty"`
	Window      int      `json:"context_window"`
	Target      int      `json:"target_tokens"`
}

// Limits stop a session from running away. Zero means the default; there is
// no "unlimited".
type Limits struct {
	MaxTasks        int `json:"max_tasks"`         // tasks the board may hold, any status
	MaxPlannerWakes int `json:"max_planner_wakes"` // planner runs, the first plan included
	// MaxPlannerCalls is the planner's own call budget for one goal, all its
	// ordinary wakes together (the closing turn has ClosingCalls on top). At
	// the limit the goal ends as it does at MaxPlannerWakes. Zero means
	// DefaultPlannerCalls.
	MaxPlannerCalls int      `json:"max_planner_calls"`
	MaxModelCalls   int      `json:"max_model_calls"` // work calls: model calls of the workers and the reviewer (workbudget.go)
	MaxWallTime     Duration `json:"max_wall_time"`   // the whole session
	MaxAttempts     int      `json:"max_attempts"`    // claims of one task before it is marked failed
	// MaxPlannerFailures ends the session with outcome error after this many
	// planner runs in a row ended without completing (model errors and the
	// like).
	MaxPlannerFailures int `json:"max_planner_failures"`
	// MaxTasksPerWake caps the tasks one planner wake may add under the
	// round-based wake rules (a soft cap: the planner is told why and to
	// wait for results). Zero means max(4, workers).
	MaxTasksPerWake int `json:"max_tasks_per_wake"`
	// MaxRejections caps the reviewer's rejections of the planner's
	// answer. At the limit the session ends as not_approved, or, when
	// unanswered questions hold for the person, the person is asked to
	// accept the answer, end it, or allow one more round. Zero means 3.
	MaxRejections int `json:"max_rejections,omitempty"`
	// ClosingCalls is a separate allowance of model calls for the
	// planner's closing turn (closing.go): when a goal ends on a limit, the
	// planner gets one last run of at most this many calls to bring its
	// report up to date. Like the planner's other calls they are not
	// counted against MaxModelCalls. Not
	// set (nil) means DefaultClosingCalls; 0 turns the closing turn off.
	// Read it with Closing.
	ClosingCalls *int `json:"closing_calls,omitempty"`
}

// DefaultPlannerCalls is Limits.MaxPlannerCalls when not set.
const DefaultPlannerCalls = 60

// DefaultClosingCalls is Limits.ClosingCalls when not set.
const DefaultClosingCalls = 6

// Closing is the model-call allowance of the closing turn; 0 means none.
func (l Limits) Closing() int {
	if l.ClosingCalls == nil {
		return DefaultClosingCalls
	}
	return *l.ClosingCalls
}

// SetClosing sets the closing turn's allowance (0 turns it off).
func (l *Limits) SetClosing(n int) { l.ClosingCalls = &n }

// DefaultMaxRejections is Limits.MaxRejections when not set.
const DefaultMaxRejections = 3

// Config is everything a session varies. It is stored whole as the
// session's config_json, and any key can be an axis of a group.
type Config struct {
	// Root is the directory the read-only file tools may read.
	Root string `json:"root"`
	// RootWithin is the allowed folder Root sits under (the folder the
	// chat that drafted the session was given); used only to tell the
	// agents how the person names Root (where.go). Empty: Root's own name.
	RootWithin string `json:"root_within,omitempty"`
	// Decomposition is the planner's hint: coarse, medium or fine.
	Decomposition string `json:"decomposition"`
	// Workers is the size of the worker pool.
	Workers int `json:"workers"`
	// WorkersMayAddTasks gives workers the add_task tool.
	WorkersMayAddTasks bool `json:"workers_may_add_tasks"`
	// StrictCompletion: only a worker's complete_task call completes its
	// task. When false (the default), a worker run that stopped naturally
	// with a final reply but never called complete_task has that reply
	// recorded as the result by the runner, marked as a task_auto_completed
	// event (store.Task.AutoCompleted) so it can be told apart.
	StrictCompletion bool `json:"strict_completion"`
	// PlannerVisibility and WorkerVisibility are all, own or titles.
	PlannerVisibility string `json:"planner_visibility"`
	WorkerVisibility  string `json:"worker_visibility"`
	// WakeRule is on_completion, new_facts, queue_empty, every_completion or every_n; WakeEvery is the
	// N of every_n.
	WakeRule  string `json:"wake_rule"`
	WakeEvery int    `json:"wake_every"`
	// WakeSettle is the on_completion and new_facts rules' settle window
	// (DefaultWakeSettle when zero).
	WakeSettle Duration `json:"wake_settle"`
	// GoalDecider is planner or reviewer.
	GoalDecider string `json:"goal_decider"`
	// Planner, Worker and Reviewer are the per-role model settings.
	Planner  RoleConfig `json:"planner"`
	Worker   RoleConfig `json:"worker"`
	Reviewer RoleConfig `json:"reviewer"`
	Limits   Limits     `json:"limits"`
	// MaxConcurrentCalls caps model calls in flight at once across the whole
	// session (local servers usually serve one request at a time).
	MaxConcurrentCalls int  `json:"max_concurrent_calls"`
	NonStreaming       bool `json:"non_streaming"`
	// Endpoint names the endpoint (af serve's settings) a draft runs on:
	// a name, never an address or a key. The runner ignores it; whoever
	// runs the draft uses it to choose the endpoint. Empty means the
	// default.
	Endpoint string `json:"endpoint,omitempty"`
	// SuccessCriteria is what success looks like, as a short list of plain
	// statements from the brief: shown to every agent, and to the reviewer
	// as its checklist. Empty means none were given.
	SuccessCriteria []string `json:"success_criteria,omitempty"`
	// Escalation is what must come back to the person (brief.go). A
	// configuration recorded before briefs has none: nothing comes back,
	// as it was then.
	Escalation Escalation `json:"escalation"`
	// Web is which public websites the team may read (web.go). The key is
	// read by the store too, which holds every request to it.
	Web web.Settings `json:"web,omitzero"`
	// Box is whether the team may run commands, and how many (box.go). The
	// store reads it too.
	Box box.Settings `json:"box,omitzero"`
}

// DefaultPlannerTools are the file tools the planner gets when none are
// configured: enough to see what material exists, not to read it.
var DefaultPlannerTools = []string{"list_dir", "glob", "file_info"}

// Defaults returns the default configuration (without a Root).
func Defaults() Config {
	return Config{
		Decomposition:     DecomposeMedium,
		Workers:           2,
		PlannerVisibility: VisAll,
		WorkerVisibility:  VisAll,
		WakeRule:          WakeOnCompletion,
		WakeEvery:         3,
		WakeSettle:        Duration(DefaultWakeSettle),
		GoalDecider:       DeciderPlanner,
		Planner: RoleConfig{Policy: "none", MaskKeep: 3, Tools: DefaultPlannerTools, MaxTurns: 20, MaxTokens: 4096,
			MaxDuration: Duration(10 * time.Minute)},
		Worker: RoleConfig{Policy: "none", MaskKeep: 3, Tools: tools.DefaultNames(), MaxTurns: 30, MaxTokens: 4096,
			MaxDuration: Duration(10 * time.Minute)},
		Reviewer: RoleConfig{Policy: "none", MaskKeep: 3, Tools: tools.DefaultNames(), MaxTurns: 20, MaxTokens: 4096,
			MaxDuration: Duration(10 * time.Minute)},
		Limits: Limits{MaxTasks: 30, MaxPlannerWakes: 30, MaxPlannerCalls: DefaultPlannerCalls, MaxModelCalls: 300, MaxWallTime: Duration(time.Hour),
			MaxAttempts: 2, MaxPlannerFailures: 3, ClosingCalls: new(DefaultClosingCalls)},
		MaxConcurrentCalls: 1,
		Escalation:         DefaultEscalation(),
	}
}

// withDefaults fills zero values from Defaults.
func (c Config) withDefaults() Config {
	d := Defaults()
	if c.Decomposition == "" {
		c.Decomposition = d.Decomposition
	}
	if c.Workers == 0 {
		c.Workers = d.Workers
	}
	if c.PlannerVisibility == "" {
		c.PlannerVisibility = d.PlannerVisibility
	}
	if c.WorkerVisibility == "" {
		c.WorkerVisibility = d.WorkerVisibility
	}
	if c.WakeRule == "" {
		c.WakeRule = d.WakeRule
	}
	if c.WakeEvery == 0 {
		c.WakeEvery = d.WakeEvery
	}
	if c.WakeSettle == 0 {
		c.WakeSettle = d.WakeSettle
	}
	if c.GoalDecider == "" {
		c.GoalDecider = d.GoalDecider
	}
	if len(c.Web.Sites) > 0 {
		for _, r := range []*RoleConfig{&d.Worker, &d.Reviewer} {
			r.Tools = append(slices.Clone(r.Tools), WebFetchTool)
		}
	}
	if c.Box.Enabled {
		d.Worker.Tools = append(slices.Clone(d.Worker.Tools), CommandTool)
	}
	c.Planner = c.Planner.withDefaults(d.Planner)
	c.Worker = c.Worker.withDefaults(d.Worker)
	c.Reviewer = c.Reviewer.withDefaults(d.Reviewer)
	l, dl := &c.Limits, d.Limits
	if l.MaxTasks == 0 {
		l.MaxTasks = dl.MaxTasks
	}
	if l.MaxPlannerWakes == 0 {
		l.MaxPlannerWakes = dl.MaxPlannerWakes
	}
	if l.MaxPlannerCalls == 0 {
		l.MaxPlannerCalls = dl.MaxPlannerCalls
	}
	if l.MaxTasksPerWake == 0 {
		l.MaxTasksPerWake = max(DefaultMinTasksPerWake, c.Workers)
	}
	if l.MaxModelCalls == 0 {
		l.MaxModelCalls = dl.MaxModelCalls
	}
	if l.MaxWallTime == 0 {
		l.MaxWallTime = dl.MaxWallTime
	}
	if l.MaxAttempts == 0 {
		l.MaxAttempts = dl.MaxAttempts
	}
	if l.MaxPlannerFailures == 0 {
		l.MaxPlannerFailures = dl.MaxPlannerFailures
	}
	if l.MaxRejections == 0 {
		l.MaxRejections = DefaultMaxRejections
	}
	if l.ClosingCalls == nil {
		l.SetClosing(DefaultClosingCalls)
	}
	if c.MaxConcurrentCalls == 0 {
		c.MaxConcurrentCalls = d.MaxConcurrentCalls
	}
	// No escalation stays none (a configuration from before briefs); the
	// waiting limit defaults only when something can come back.
	asks := len(c.Escalation.Kinds) > 0 || len(c.Web.Sites) > 0 // ask_site
	if asks && c.Escalation.DecisionWait == 0 {
		c.Escalation.DecisionWait = Duration(DefaultDecisionWait)
	}
	// The default waiting limit must stay below a short wall-time limit
	// (a waiting limit given explicitly is checked, not changed).
	if c.Escalation.DecisionWait == Duration(DefaultDecisionWait) && c.Limits.MaxWallTime > 0 && c.Limits.MaxWallTime <= c.Escalation.DecisionWait {
		c.Escalation.DecisionWait = c.Limits.MaxWallTime / 2
	}
	if asks && c.Escalation.Unanswered == "" {
		c.Escalation.Unanswered = UnansweredDefaultAfter
	}
	return c
}

func (r RoleConfig) withDefaults(d RoleConfig) RoleConfig {
	if r.Policy == "" {
		r.Policy = d.Policy
	}
	if r.Tools == nil {
		r.Tools = d.Tools
	}
	if r.MaxTurns == 0 {
		r.MaxTurns = d.MaxTurns
	}
	if r.MaxTokens == 0 {
		r.MaxTokens = d.MaxTokens
	}
	if r.MaxDuration == 0 {
		r.MaxDuration = d.MaxDuration
	}
	return r
}

// Normalize fills defaults and validates. The result is what a session
// records and runs with.
func (c Config) Normalize() (Config, error) {
	c = c.withDefaults()
	return c, c.validate()
}

func oneOf(name, v string, allowed ...string) error {
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s, got %q", name, strings.Join(allowed, ", "), v)
}

func (c Config) validate() error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if strings.TrimSpace(c.Root) == "" {
		add(errors.New("root is required (the directory the file tools may read)"))
	}
	add(oneOf("decomposition", c.Decomposition, DecomposeCoarse, DecomposeMedium, DecomposeFine))
	add(oneOf("planner_visibility", c.PlannerVisibility, VisAll, VisOwn, VisTitles))
	add(oneOf("worker_visibility", c.WorkerVisibility, VisAll, VisOwn, VisTitles))
	add(oneOf("wake_rule", c.WakeRule, WakeOnCompletion, WakeNewFacts, WakeQueueEmpty, WakeEveryCompletion, WakeEveryN))
	if c.Limits.MaxTasksPerWake < 1 {
		add(fmt.Errorf("limits.max_tasks_per_wake must be at least 1, got %d", c.Limits.MaxTasksPerWake))
	}
	if c.WakeSettle < 0 || time.Duration(c.WakeSettle) > time.Minute {
		add(fmt.Errorf("wake_settle must be above zero and at most 1m, got %s", time.Duration(c.WakeSettle)))
	}
	add(oneOf("goal_decider", c.GoalDecider, DeciderPlanner, DeciderReviewer))
	if c.Workers < 1 || c.Workers > 32 {
		add(fmt.Errorf("workers must be 1 to 32, got %d", c.Workers))
	}
	if c.WakeEvery < 1 {
		add(fmt.Errorf("wake_every must be at least 1, got %d", c.WakeEvery))
	}
	if c.MaxConcurrentCalls < 1 {
		add(fmt.Errorf("max_concurrent_calls must be at least 1, got %d", c.MaxConcurrentCalls))
	}
	l := c.Limits
	for name, v := range map[string]int{"max_tasks": l.MaxTasks, "max_planner_wakes": l.MaxPlannerWakes, "max_planner_calls": l.MaxPlannerCalls,
		"max_model_calls": l.MaxModelCalls, "max_attempts": l.MaxAttempts, "max_planner_failures": l.MaxPlannerFailures,
		"max_rejections": l.MaxRejections} {
		if v < 1 {
			add(fmt.Errorf("limits.%s must be at least 1, got %d", name, v))
		}
	}
	if n := l.Closing(); n < 0 {
		add(fmt.Errorf("limits.closing_calls must be 0 (no closing turn) or more, got %d", n))
	}
	if l.MaxWallTime <= 0 {
		add(fmt.Errorf("limits.max_wall_time must be above zero"))
	}
	add(checkCriteria(c.SuccessCriteria))
	add(c.Escalation.validate(time.Duration(l.MaxWallTime), len(c.Web.Sites) > 0))
	if err := c.Web.Check(); err != nil {
		add(fmt.Errorf("web: %w", err))
	}
	if err := c.Box.Check(); err != nil {
		add(fmt.Errorf("box: %w", err))
	} else {
		add(c.checkNet())
	}
	for role, rc := range map[string]RoleConfig{RolePlanner: c.Planner, RoleWorker: c.Worker, RoleReviewer: c.Reviewer} {
		if err := rc.validate(); err != nil {
			add(fmt.Errorf("%s: %w", role, err))
		}
	}
	return errors.Join(errs...)
}

func (r RoleConfig) validate() error {
	ok := false
	for _, n := range policy.Names() {
		if r.Policy == n {
			ok = true
		}
	}
	switch {
	case !ok:
		return fmt.Errorf("policy must be one of %s, got %q", strings.Join(policy.Names(), ", "), r.Policy)
	case r.MaxTurns < 1:
		return fmt.Errorf("max_turns must be at least 1, got %d", r.MaxTurns)
	case r.MaxTokens < 1:
		return fmt.Errorf("max_tokens must be at least 1, got %d", r.MaxTokens)
	case r.MaxDuration <= 0:
		return errors.New("max_duration must be above zero")
	case r.Temperature != nil && *r.Temperature < 0:
		return errors.New("temperature must be at least 0")
	}
	known := RoleToolNames()
	for _, n := range r.Tools {
		if !slices.Contains(known, n) {
			return fmt.Errorf("unknown tool %q (have: %s)", n, strings.Join(known, ", "))
		}
	}
	return nil
}

// RoleToolNames are the names a role's Tools may hold: the file tools,
// WebFetchTool and CommandTool.
func RoleToolNames() []string { return append(tools.Names(), WebFetchTool, CommandTool) }

// FileTools builds a role's read-only file tools bound to root. Unlike
// tools.Select, an empty list means no file tools at all. WebFetchTool and
// CommandTool, which are no file tools, are passed over (Board.webTools and
// Board.boxTools build them).
func FileTools(root *tools.Root, names []string) ([]tool.CoreTool, error) {
	names = slices.DeleteFunc(slices.Clone(names), notFileTool)
	if len(names) == 0 {
		return nil, nil
	}
	return tools.Select(root, names)
}

// Role returns the settings of a board role.
func (c Config) Role(role string) RoleConfig {
	switch role {
	case RolePlanner:
		return c.Planner
	case RoleReviewer:
		return c.Reviewer
	}
	return c.Worker
}

// ModelOr is the model the role runs on: its own, else def, its endpoint's
// default model. It is never another role's. "" when neither is set.
func (r RoleConfig) ModelOr(def string) string {
	if r.Model != "" {
		return r.Model
	}
	return def
}

// WithModels is c with every role's model as it would run (ModelOr), where def
// is the default model of c's endpoint.
func (c Config) WithModels(def string) Config {
	for _, r := range roleNames {
		rc := c.roleRef(r)
		rc.Model = rc.ModelOr(def)
	}
	return c
}

// CallingRoles are the roles that make model calls in a session with this
// configuration: the reviewer's only run is the check of a proposed answer
// (session.review), which there is none of when the planner decides.
func (c Config) CallingRoles() []string {
	if c.GoalDecider == DeciderReviewer {
		return slices.Clone(roleNames)
	}
	return []string{RolePlanner, RoleWorker}
}

// NoModel are the roles that would call a model and have none, where def is
// the default model of c's endpoint.
func (c Config) NoModel(def string) []string {
	return slices.DeleteFunc(c.CallingRoles(), func(r string) bool { return c.Role(r).ModelOr(def) != "" })
}

// RolesText names roles in a sentence: "the planner and the reviewer".
func RolesText(roles []string) string {
	s := ""
	for i, r := range roles {
		switch {
		case i == 0:
		case i == len(roles)-1:
			s += " and "
		default:
			s += ", "
		}
		s += "the " + r
	}
	return s
}

// JSON returns the configuration as the JSON stored in config_json.
func (c Config) JSON() string {
	b, _ := json.Marshal(c) // plain values only; cannot fail
	return string(b)
}

// ParseConfig reads a session's config_json, filling defaults and
// validating.
func ParseConfig(s string) (Config, error) {
	var c Config
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("board: session config: %w", err)
	}
	return c.Normalize()
}

// Diff returns the top-level and per-role keys whose values differ between a
// and b, as flat keys ("workers", "planner.model") mapped to b's value. It is
// what a fork of a session varied, stored as the session's axes.
func Diff(a, b Config) map[string]any {
	am, bm := flatten(a), flatten(b)
	out := map[string]any{}
	for k, bv := range bm {
		av, ok := am[k]
		if !ok || string(av) != string(bv) {
			var v any
			json.Unmarshal(bv, &v)
			out[k] = v
		}
	}
	return out
}

func flatten(c Config) map[string]json.RawMessage {
	var top map[string]json.RawMessage
	json.Unmarshal([]byte(c.JSON()), &top)
	out := map[string]json.RawMessage{}
	for k, v := range top {
		var sub map[string]json.RawMessage
		if len(v) > 0 && v[0] == '{' && json.Unmarshal(v, &sub) == nil {
			for sk, sv := range sub {
				out[k+"."+sk] = sv
			}
			continue
		}
		out[k] = v
	}
	return out
}
