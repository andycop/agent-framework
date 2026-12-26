package board

// The brief: what a person sets for a goal (build plan track D). Andy,
// 2026-12-23: the chat is about defining the goal and what success looks
// like, and also the tools available, the scope of activity, which models
// are used, guardrails, and "decisions that should come back up or things
// that should be notified back up to the user".
//
// Everything a session runs with is in its Config (config_json), which
// stays the one source the runner reads. The brief is a view of it in the
// person's terms: the goal, the success criteria and the escalation rules
// (fields of Config), and the models, tools, scope and guardrails read from
// the roles, the root and the limits. CreateSession records the brief with
// the session (session_briefs), derived from the normalised config, so the
// two cannot disagree. A session recorded before briefs reads as a brief
// with only its goal.
//
// A brief can come from three places. A person on the command line (af
// board run, af chat: flags or a JSON brief file) sets any field, as the
// flags always could. The viewer's chat form sets the success criteria and
// the escalation rules, under the server's caps. The chat agent's post_goal
// (a model, which reads untrusted board content) can only tighten: add
// criteria and escalation rules, lower limits and the waiting limit, narrow
// tools to a subset and the scope to a folder inside the root, and choose
// among models already configured. Nothing in a brief is ever put on a
// command line: the server builds fixed argument lists.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// Escalation kinds: what must come back to the person.
const (
	// EscPlannerDecision: the planner may put a choice it cannot settle
	// from the brief to the person (its ask_person tool).
	EscPlannerDecision = "planner_decision"
	// EscWorkerDecision: a worker may do the same about its task.
	EscWorkerDecision = "worker_decision"
	// EscTaskFailed: a task that failed its attempts waits for the person
	// to choose between leaving it failed (the default) and one more try.
	EscTaskFailed = "task_failed"
	// EscGateAsk: a tool call the approval gate would ask about is held
	// until the person allows or refuses it (refused by default). Nothing
	// asks today: every tool is allowed or refused before asking.
	EscGateAsk = "gate_ask"
)

// EscalationKinds lists every escalation kind, in display order, with a
// plain description.
var EscalationKinds = []struct{ Kind, Text string }{
	{EscPlannerDecision, "a decision the planner cannot settle from the brief"},
	{EscWorkerDecision, "a question a worker cannot settle from its task"},
	{EscTaskFailed, "a task that failed its attempts"},
	{EscGateAsk, "a tool call the approval gate would ask about"},
}

// Decision kinds, stored as store.Decision.Kind: who asked and why.
const (
	KindPlannerQuestion = "planner_question"
	KindWorkerQuestion  = "worker_question"
	KindTaskFailed      = "task_failed"
	KindGateAsk         = "gate_ask"
	// KindReviewLimit: the reviewer rejected the planner's answer
	// limits.max_rejections times; the person decides what happens.
	KindReviewLimit = "review_limit"
)

// DefaultDecisionWait is how long a decision waits for the person before
// its default applies. Five minutes: long enough to read a question in the
// Chat or Board view and answer it, short enough that an unattended session
// (an hour by default, thirty minutes from the viewer) can absorb a few
// defaults and still finish; and below a role run's ten-minute limit, so a
// held tool call is decided by default before its run times out.
const DefaultDecisionWait = 5 * time.Minute

// Options of the decisions the runner and the gate post.
const (
	OptionLeaveFailed = "leave it failed"
	OptionTryAgain    = "try it once more"
	OptionRefuse      = "refuse"
	OptionAllow       = "allow"
	// A review_limit decision's options; ending it is the default.
	OptionAcceptAnswer   = "accept the planner's answer"
	OptionEndNotApproved = "end it as not approved"
	OptionOneMoreRound   = "let the planner try once more"
)

// What happens to a decision nobody answers (Escalation.Unanswered).
const (
	// UnansweredDefaultAfter: the asker's default applies after
	// DecisionWait. The setting of every session recorded before this
	// choice existed, and of sessions started from the command line.
	UnansweredDefaultAfter = "default_after"
	// UnansweredHold: the decision waits for the person with no time
	// limit. The task it concerns is paused and the rest of the session
	// carries on; when nothing else can proceed the session parks (no
	// model calls, no wake-ups, wall time not counted) until an answer or
	// a direction arrives. The default for sessions started from the chat.
	UnansweredHold = "hold"
)

// Escalation is the escalation rules of a brief.
type Escalation struct {
	// Kinds are the Esc* kinds that come back to the person. Empty means
	// nothing does (every configuration recorded before briefs).
	Kinds []string `json:"kinds"`
	// DecisionWait is how long a decision waits before its default
	// applies, under default_after. It must be shorter than the session's
	// wall-time limit.
	DecisionWait Duration `json:"decision_wait"`
	// Unanswered is what happens when nobody answers: default_after (empty
	// reads as default_after) or hold.
	Unanswered string `json:"unanswered,omitempty"`
}

// DefaultEscalation is the escalation of a new session: the planner's
// decisions, failed tasks and held tool calls come back to the person.
func DefaultEscalation() Escalation {
	return Escalation{Kinds: []string{EscPlannerDecision, EscTaskFailed, EscGateAsk}, DecisionWait: Duration(DefaultDecisionWait)}
}

// Has reports whether kind comes back to the person.
func (e Escalation) Has(kind string) bool { return slices.Contains(e.Kinds, kind) }

// Hold reports whether unanswered decisions are held for the person with
// no time limit.
func (e Escalation) Hold() bool { return e.Unanswered == UnansweredHold }

// UnansweredText says in plain words what happens when nobody answers.
func (e Escalation) UnansweredText() string {
	if e.Hold() {
		return "a question waits for the person's answer with no time limit; the task it concerns is paused and the rest goes on"
	}
	return fmt.Sprintf("a question waits up to %s for an answer; then its default applies", time.Duration(e.DecisionWait))
}

// CheckUnanswered validates an Unanswered value ("" is allowed: unchanged
// or the default).
func CheckUnanswered(v string) error {
	switch v {
	case "", UnansweredDefaultAfter, UnansweredHold:
		return nil
	}
	return fmt.Errorf("escalation.unanswered must be %q or %q, got %q", UnansweredDefaultAfter, UnansweredHold, v)
}

func knownEscalation(k string) bool {
	for _, x := range EscalationKinds {
		if x.Kind == k {
			return true
		}
	}
	return false
}

// validate checks the rules; asks: a question can come back whatever the
// kinds (ask_site).
func (e Escalation) validate(wall time.Duration, asks bool) error {
	seen := map[string]bool{}
	for _, k := range e.Kinds {
		if !knownEscalation(k) {
			return fmt.Errorf("escalation: unknown kind %q (have: %s)", k, strings.Join(escalationNames(), ", "))
		}
		if seen[k] {
			return fmt.Errorf("escalation: %q is given twice", k)
		}
		seen[k] = true
	}
	if err := CheckUnanswered(e.Unanswered); err != nil {
		return err
	}
	if len(e.Kinds) == 0 && !asks || e.Hold() {
		return nil
	}
	if e.DecisionWait <= 0 {
		return errors.New("escalation.decision_wait must be above zero")
	}
	if time.Duration(e.DecisionWait) >= wall {
		return fmt.Errorf("escalation.decision_wait %s must be shorter than limits.max_wall_time %s", time.Duration(e.DecisionWait), wall)
	}
	return nil
}

func escalationNames() []string {
	out := make([]string, len(EscalationKinds))
	for i, x := range EscalationKinds {
		out[i] = x.Kind
	}
	return out
}

// Caps on success criteria.
const (
	MaxCriteria       = 10
	MaxCriterionChars = 300
)

// CleanCriteria trims each criterion and folds its white space to single
// spaces, drops empty ones, and checks the caps. It returns nil for none.
func CleanCriteria(in []string) ([]string, error) {
	var out []string
	for _, c := range in {
		c = strings.Join(strings.Fields(c), " ")
		if c == "" {
			continue
		}
		out = append(out, c)
	}
	return out, checkCriteria(out)
}

func checkCriteria(cs []string) error {
	if len(cs) > MaxCriteria {
		return fmt.Errorf("success_criteria: at most %d criteria, got %d", MaxCriteria, len(cs))
	}
	seen := map[string]bool{}
	for i, c := range cs {
		switch {
		case strings.TrimSpace(c) == "":
			return fmt.Errorf("success_criteria: criterion %d is empty", i+1)
		case !utf8.ValidString(c) || strings.ContainsFunc(c, unicode.IsControl):
			return fmt.Errorf("success_criteria: criterion %d must be one line of plain text", i+1)
		case utf8.RuneCountInString(c) > MaxCriterionChars:
			return fmt.Errorf("success_criteria: criterion %d is %d characters; the limit is %d", i+1, utf8.RuneCountInString(c), MaxCriterionChars)
		case seen[c]:
			return fmt.Errorf("success_criteria: %q is given twice", c)
		}
		seen[c] = true
	}
	return nil
}

// Guardrails are the limits of a session, in the brief's terms.
type Guardrails struct {
	Workers         int      `json:"workers"`
	MaxTasks        int      `json:"max_tasks"`
	MaxPlannerWakes int      `json:"max_planner_wakes"`
	MaxModelCalls   int      `json:"max_model_calls"`
	MaxWallTime     Duration `json:"max_wall_time"`
	MaxAttempts     int      `json:"max_attempts"`
}

// Brief is a session's brief.
type Brief struct {
	Goal            string   `json:"goal"`
	SuccessCriteria []string `json:"success_criteria"`
	// Models and Tools are per role (planner, worker, reviewer). An empty
	// model means the endpoint's default.
	Models map[string]string   `json:"models,omitempty"`
	Tools  map[string][]string `json:"tools,omitempty"`
	// Scope is what the agents may touch: today one folder, the corpus
	// the file tools read.
	Scope capability.Scope `json:"scope"`
	// Sites are the websites the roles with web_fetch may read (web.go).
	Sites []string `json:"sites,omitempty"`
	// Commands: the roles with run_command may run commands (box.go).
	Commands bool `json:"commands,omitempty"`
	// CommandsReach: their commands can reach the Sites (box.network).
	CommandsReach bool `json:"commands_reach_sites,omitempty"`
	// Where tells the agents where their file tools are: the folder they
	// read is "." to them, named from the allowed folder it sits under,
	// with an example path from the goal (where.go).
	Where      string      `json:"where,omitempty"`
	Guardrails *Guardrails `json:"guardrails,omitempty"`
	Escalation *Escalation `json:"escalation,omitempty"`
	// Review: a reviewer checks the final answer against the success
	// criteria (goal_decider reviewer). Read from the session's
	// configuration.
	Review bool `json:"review"`
	// Recorded is false for a session from before briefs: then only Goal
	// is set.
	Recorded bool `json:"recorded"`
}

var briefRoles = []string{RolePlanner, RoleWorker, RoleReviewer}

// BriefOf is the brief of a session with goal and (normalised) cfg.
func BriefOf(goal string, cfg Config) Brief {
	b := Brief{Goal: goal, SuccessCriteria: append([]string{}, cfg.SuccessCriteria...), Recorded: true,
		Models: map[string]string{}, Tools: map[string][]string{}}
	for _, r := range briefRoles {
		rc := cfg.Role(r)
		b.Models[r] = rc.Model
		b.Tools[r] = append([]string{}, rc.Tools...)
	}
	if t, err := capability.FolderTarget("corpus", cfg.Root); err == nil {
		b.Scope.Targets = []capability.Target{t}
	} else if cfg.Root != "" {
		b.Scope.Targets = []capability.Target{{Kind: capability.TargetFolder, Name: "corpus", Location: cfg.Root}}
	}
	b.Where = whereOf(cfg.Root, cfg.RootWithin).text(goal)
	b.Sites = slices.Clone(cfg.Web.Sites)
	b.Commands, b.CommandsReach = cfg.Box.Enabled, cfg.HasNet()
	l := cfg.Limits
	b.Guardrails = &Guardrails{Workers: cfg.Workers, MaxTasks: l.MaxTasks, MaxPlannerWakes: l.MaxPlannerWakes,
		MaxModelCalls: l.MaxModelCalls, MaxWallTime: l.MaxWallTime, MaxAttempts: l.MaxAttempts}
	e := cfg.Escalation
	e.Kinds = append([]string{}, e.Kinds...)
	b.Escalation = &e
	b.Review = cfg.GoalDecider == DeciderReviewer
	return b
}

// JSON is the brief as stored.
func (b Brief) JSON() string {
	out, _ := json.Marshal(b) // plain values only
	return string(out)
}

// LoadBrief reads the brief recorded with a session; a session from before
// briefs reads as a brief with only its goal (Recorded false).
func LoadBrief(ctx context.Context, db store.JobStore, sess store.Session) (Brief, error) {
	review := false
	if cfg, err := ParseConfig(sess.ConfigJSON); err == nil {
		review = cfg.GoalDecider == DeciderReviewer
	}
	rec, err := db.SessionBrief(ctx, sess.ID)
	if errors.Is(err, store.ErrNotFound) {
		return Brief{Goal: sess.Goal, SuccessCriteria: []string{}, Review: review}, nil
	}
	if err != nil {
		return Brief{}, err
	}
	var b Brief
	if err := json.Unmarshal([]byte(rec.JSON), &b); err != nil {
		return Brief{}, fmt.Errorf("board: session %s brief: %w", sess.ID, err)
	}
	if b.SuccessCriteria == nil {
		b.SuccessCriteria = []string{}
	}
	b.Recorded, b.Review = true, review
	return b, nil
}

// BriefInput is a brief as given: a JSON brief file on the command line, or
// post_goal's fields. Every field is optional; what is left out keeps the
// base configuration's value.
type BriefInput struct {
	Goal            string              `json:"goal,omitempty"`
	SuccessCriteria []string            `json:"success_criteria,omitempty"`
	Models          map[string]string   `json:"models,omitempty"`
	Tools           map[string][]string `json:"tools,omitempty"`
	// Scope names folders (kind "folder"); today exactly one, which
	// becomes the folder the file tools read. Other kinds are refused
	// (websites are Sites).
	Scope []capability.Target `json:"scope,omitempty"`
	// Sites are the public websites the team may read (Config.SetSites).
	// When tightening they are added to those already set: nothing is read
	// until the person has reviewed the draft that names them.
	Sites      []string         `json:"sites,omitempty"`
	Guardrails *GuardrailsInput `json:"guardrails,omitempty"`
	Escalation *EscalationInput `json:"escalation,omitempty"`
	// Review says whether a reviewer checks the planner's final answer
	// against the success criteria (goal_decider reviewer). Nil leaves it
	// to the default (DefaultReview: on when there are criteria). When
	// tightening, it can only be turned on.
	Review *bool `json:"review,omitempty"`
}

// GuardrailsInput is the guardrails part of a BriefInput: zero keeps the
// base value.
type GuardrailsInput struct {
	MaxTasks        int      `json:"max_tasks,omitempty"`
	MaxPlannerWakes int      `json:"max_planner_wakes,omitempty"`
	MaxModelCalls   int      `json:"max_model_calls,omitempty"`
	MaxWallTime     Duration `json:"max_wall_time,omitempty"`
	MaxAttempts     int      `json:"max_attempts,omitempty"`
	Workers         int      `json:"workers,omitempty"`
}

// EscalationInput is the escalation part of a BriefInput. Kinds nil keeps
// the base kinds; an empty list (from a person) turns them all off.
type EscalationInput struct {
	Kinds        []string `json:"kinds"`
	DecisionWait Duration `json:"decision_wait,omitempty"`
	// Unanswered: default_after or hold; empty keeps the base setting.
	// Either way is allowed when tightening: it is the person's choice of
	// how they want to be asked, not a limit.
	Unanswered string `json:"unanswered,omitempty"`
}

// ParseBriefInput reads a JSON brief strictly: an unknown field is an error.
func ParseBriefInput(data []byte) (BriefInput, error) {
	var in BriefInput
	if len(data) > store.MaxBriefJSON {
		return in, fmt.Errorf("brief: the file is over %d bytes", store.MaxBriefJSON)
	}
	if err := decode(data, &in); err != nil {
		return in, fmt.Errorf("brief: %w", err)
	}
	return in, nil
}

// Apply overlays in onto cfg and returns the normalised result. With
// tighten false (a person on the command line) every given field is set.
// With tighten true (the chat agent, or anything else that must stay under
// what cfg allows) a field may only tighten cfg: criteria and escalation
// kinds are added to cfg's, never removed; limits and the waiting limit may
// only go down; tools must be a subset of the role's; the scope folder must
// lie inside cfg's root; a model must be one cfg already names. Anything
// else is refused with an error saying why. in.Goal is not applied (the
// goal is the caller's).
func (in BriefInput) Apply(cfg Config, tighten bool) (Config, error) {
	cfg, err := in.overlay(cfg, tighten)
	if err != nil {
		return cfg, err
	}
	return cfg.Normalize()
}

// Overlay sets every field in gives onto cfg, as a person's command-line
// flags do, without normalising: the caller applies its other flags and
// normalises the result.
func (in BriefInput) Overlay(cfg Config) (Config, error) { return in.overlay(cfg, false) }

func (in BriefInput) overlay(cfg Config, tighten bool) (Config, error) {
	var err error
	crit, err := CleanCriteria(in.SuccessCriteria)
	if err != nil {
		return cfg, err
	}
	switch {
	case len(crit) == 0:
	case tighten:
		merged := append([]string{}, cfg.SuccessCriteria...)
		for _, c := range crit {
			if !slices.Contains(merged, c) {
				merged = append(merged, c)
			}
		}
		cfg.SuccessCriteria = merged
	default:
		cfg.SuccessCriteria = crit
	}
	allowed := map[string]bool{}
	for _, r := range briefRoles {
		if m := cfg.Role(r).Model; m != "" {
			allowed[m] = true
		}
	}
	for role, m := range in.Models {
		rc, err := roleConfigOf(&cfg, role)
		if err != nil {
			return cfg, fmt.Errorf("models: %w", err)
		}
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if err := checkModel(m); err != nil {
			return cfg, fmt.Errorf("models.%s: %w", role, err)
		}
		if tighten && !allowed[m] {
			return cfg, fmt.Errorf("models.%s: %q is not a model this chat may use (it may choose among: %s)", role, m, strings.Join(sortedKeys(allowed), ", "))
		}
		rc.Model = m
	}
	if len(in.Sites) > 0 {
		sites := in.Sites
		if tighten {
			sites = append(slices.Clone(cfg.Web.Sites), sites...)
		}
		if sites, err = CleanSites(sites); err != nil {
			return cfg, fmt.Errorf("sites: %w", err)
		}
		cfg.SetSites(sites)
	}
	for role, names := range in.Tools {
		rc, err := roleConfigOf(&cfg, role)
		if err != nil {
			return cfg, fmt.Errorf("tools: %w", err)
		}
		if names == nil {
			continue
		}
		clean := []string{}
		for _, n := range names {
			n = strings.TrimSpace(n)
			if err := checkTool(n); err != nil {
				return cfg, fmt.Errorf("tools.%s: %w", role, err)
			}
			if tighten && !slices.Contains(rc.Tools, n) {
				return cfg, fmt.Errorf("tools.%s: %q is not among the tools this chat allows the %s (%s)", role, n, role, strings.Join(rc.Tools, ", "))
			}
			if !slices.Contains(clean, n) {
				clean = append(clean, n)
			}
		}
		rc.Tools = clean
	}
	if len(in.Scope) > 0 {
		if cfg.Root, err = applyScope(cfg.Root, in.Scope, tighten); err != nil {
			return cfg, err
		}
	}
	if g := in.Guardrails; g != nil {
		l := &cfg.Limits
		for _, x := range []struct {
			name string
			v    int
			dst  *int
		}{{"max_tasks", g.MaxTasks, &l.MaxTasks}, {"max_planner_wakes", g.MaxPlannerWakes, &l.MaxPlannerWakes},
			{"max_model_calls", g.MaxModelCalls, &l.MaxModelCalls}, {"max_attempts", g.MaxAttempts, &l.MaxAttempts},
			{"workers", g.Workers, &cfg.Workers}} {
			if x.v == 0 {
				continue
			}
			if x.v < 0 {
				return cfg, fmt.Errorf("guardrails.%s must be at least 1, got %d", x.name, x.v)
			}
			if tighten && x.v > *x.dst {
				return cfg, fmt.Errorf("guardrails.%s %d is above the %d this chat allows; a brief can only lower it", x.name, x.v, *x.dst)
			}
			*x.dst = x.v
		}
		if g.MaxWallTime < 0 {
			return cfg, errors.New("guardrails.max_wall_time must be above zero")
		}
		if g.MaxWallTime > 0 {
			if tighten && g.MaxWallTime > l.MaxWallTime {
				return cfg, fmt.Errorf("guardrails.max_wall_time %s is above the %s this chat allows; a brief can only lower it",
					time.Duration(g.MaxWallTime), time.Duration(l.MaxWallTime))
			}
			l.MaxWallTime = g.MaxWallTime
		}
	}
	if e := in.Escalation; e != nil {
		if e.Kinds != nil {
			for _, k := range e.Kinds {
				if !knownEscalation(k) {
					return cfg, fmt.Errorf("escalation: unknown kind %q (have: %s)", k, strings.Join(escalationNames(), ", "))
				}
			}
			kinds := append([]string{}, e.Kinds...)
			if tighten {
				kinds = append([]string{}, cfg.Escalation.Kinds...)
				for _, k := range e.Kinds {
					if !slices.Contains(kinds, k) {
						kinds = append(kinds, k)
					}
				}
			}
			cfg.Escalation.Kinds = dedupe(kinds)
		}
		if e.DecisionWait < 0 {
			return cfg, errors.New("escalation.decision_wait must be above zero")
		}
		if e.DecisionWait > 0 {
			cur := cfg.Escalation.DecisionWait
			if cur == 0 {
				cur = Duration(DefaultDecisionWait)
			}
			if tighten && e.DecisionWait > cur {
				return cfg, fmt.Errorf("escalation.decision_wait %s is above the %s this chat allows; a brief can only lower it",
					time.Duration(e.DecisionWait), time.Duration(cur))
			}
			cfg.Escalation.DecisionWait = e.DecisionWait
		}
		if err := CheckUnanswered(e.Unanswered); err != nil {
			return cfg, err
		}
		if e.Unanswered != "" {
			cfg.Escalation.Unanswered = e.Unanswered
		}
	}
	if in.Review != nil {
		switch {
		case *in.Review:
			cfg.GoalDecider = DeciderReviewer
		case tighten && cfg.GoalDecider == DeciderReviewer:
			return cfg, errors.New("review: the person has a reviewer check the criteria; a brief cannot turn that off")
		default:
			cfg.GoalDecider = DeciderPlanner
		}
	}
	return cfg, nil
}

// DefaultReview turns the reviewer on when the configuration has success
// criteria, so criteria are checked unless someone turned the review off.
// Callers apply it only where nobody chose (no --decider, no review
// setting).
func DefaultReview(cfg Config) Config {
	if len(cfg.SuccessCriteria) > 0 && cfg.GoalDecider != DeciderReviewer {
		cfg.GoalDecider = DeciderReviewer
	}
	return cfg
}

// applyScope returns the folder a brief's scope names: one folder target.
// With tighten it must be root or lie inside it.
func applyScope(root string, scope []capability.Target, tighten bool) (string, error) {
	if len(scope) != 1 {
		return "", fmt.Errorf("scope: name exactly one folder (several folders in one session are not supported yet), got %d targets", len(scope))
	}
	t := scope[0]
	if t.Kind == "" {
		t.Kind = capability.TargetFolder
	}
	if t.Kind != capability.TargetFolder {
		_, why := capability.Scope{}.Covers(capability.Target{Kind: t.Kind, Location: t.Location})
		return "", fmt.Errorf("scope: %s", why)
	}
	target, err := capability.FolderTarget("corpus", strings.TrimSpace(t.Location))
	if err != nil {
		return "", fmt.Errorf("scope: folder %q: %w", t.Location, err)
	}
	if tighten {
		within, err := capability.CorpusScope(root)
		if err != nil {
			return "", fmt.Errorf("scope: the allowed folder: %w", err)
		}
		if ok, _ := within.Covers(target); !ok {
			return "", fmt.Errorf("scope: %s is outside the folder this chat may read (%s)", target.Location, within.Targets[0].Location)
		}
	}
	return target.Location, nil
}

func roleConfigOf(c *Config, role string) (*RoleConfig, error) {
	switch role {
	case RolePlanner:
		return &c.Planner, nil
	case RoleWorker:
		return &c.Worker, nil
	case RoleReviewer:
		return &c.Reviewer, nil
	}
	return nil, fmt.Errorf("unknown role %q (planner, worker or reviewer)", role)
}

// checkTool accepts a name only if the tool registry has it as a tool that
// reads the corpus and the file tools can build it: a brief can name no
// other tool. (The approval gate still decides every call.)
func checkTool(name string) error {
	if notFileTool(name) {
		return nil
	}
	e, ok := capability.Tools.Lookup(name)
	if !ok || e.Class != capability.ClassReadCorpus || !slices.Contains(tools.Names(), name) {
		return fmt.Errorf("%q is not a file tool this bench has (have: %s)", name, strings.Join(RoleToolNames(), ", "))
	}
	return nil
}

// checkModel is the shape a model name may have: printable, no spaces.
func checkModel(m string) error {
	if utf8.RuneCountInString(m) > 200 {
		return errors.New("model name is too long")
	}
	for _, r := range m {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return fmt.Errorf("model name %q has a space or control character", m)
		}
	}
	return nil
}

func dedupe(xs []string) []string {
	out := []string{}
	for _, x := range xs {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// briefText renders the brief for one role's prompt: the planner sees all
// of it; a worker the goal, the criteria and the scope; the reviewer the
// goal and the scope (its numbered checklist is in its own message).
func briefText(b Brief, role string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "GOAL:\n%s\n", b.Goal)
	if role != RoleReviewer && len(b.SuccessCriteria) > 0 {
		sb.WriteString("\nWHAT SUCCESS LOOKS LIKE (set by the person):\n")
		for i, c := range b.SuccessCriteria {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, c)
		}
		if role == RolePlanner && b.Review {
			sb.WriteString("A reviewer will check your final answer against each of these before the goal counts as met.\n")
		}
	}
	if len(b.Scope.Targets) > 0 {
		var parts []string
		for _, t := range b.Scope.Targets {
			parts = append(parts, fmt.Sprintf("%s %s", t.Kind, t.Location))
		}
		fmt.Fprintf(&sb, "\nSCOPE: %s (read only; nothing outside it).\n", strings.Join(parts, ", "))
	}
	if b.Where != "" {
		fmt.Fprintf(&sb, "\n%s\n", b.Where)
	}
	if role != RolePlanner {
		return sb.String()
	}
	if len(b.Tools) > 0 {
		var parts []string
		for _, r := range briefRoles {
			ts := slices.DeleteFunc(slices.Clone(b.Tools[r]), notFileTool)
			list := "none"
			if len(ts) > 0 {
				list = strings.Join(ts, ", ")
			}
			parts = append(parts, fmt.Sprintf("%s: %s", r, list))
		}
		fmt.Fprintf(&sb, "FILE TOOLS: %s.\n", strings.Join(parts, "; "))
	}
	if len(b.Sites) > 0 {
		var who []string
		for _, r := range briefRoles {
			if slices.Contains(b.Tools[r], WebFetchTool) {
				who = append(who, r)
			}
		}
		if len(who) > 0 {
			fmt.Fprintf(&sb, "WEBSITES: %s (with their subdomains) can be read with web_fetch by: %s. They can also learn which host names of these sites exist (dns_lookup) and take a first look at many hosts at once (host_check). There is no web search. "+
				"A site that is not listed needs the person's permission, which they can ask for with ask_site.\n",
				strings.Join(b.Sites, ", "), strings.Join(who, ", "))
		}
	}
	if b.Commands {
		var who []string
		for _, r := range briefRoles {
			if slices.Contains(b.Tools[r], CommandTool) {
				who = append(who, r)
			}
		}
		if len(who) > 0 {
			reach := "with no network"
			if b.CommandsReach {
				reach = "that reaches the sites " + strings.Join(b.Sites, ", ") + " and those the person allows, and nothing else"
			}
			fmt.Fprintf(&sb, "COMMANDS: shell commands (tests, builds, scripts) can be run with run_command by: %s. They run in an isolated box %s, "+
				"each agent on a private copy of the folder (of the task's scope, when it has one) that is thrown away at the end; the originals never change and no agent sees another's copy. "+
				"So a task that needs something run should say what to report back.\n", strings.Join(who, ", "), reach)
		}
	}
	if g := b.Guardrails; g != nil {
		fmt.Fprintf(&sb, "GUARDRAILS: %d workers; at most %d tasks, %d planner wakes, %d work calls (model calls of the workers and the reviewer), %s of wall time, %d attempts per task.\n",
			g.Workers, g.MaxTasks, g.MaxPlannerWakes, g.MaxModelCalls, time.Duration(g.MaxWallTime), g.MaxAttempts)
	}
	if e := b.Escalation; e != nil {
		if len(e.Kinds) == 0 {
			sb.WriteString("COMES BACK TO THE PERSON: nothing; decide everything yourself.\n")
		} else {
			var parts []string
			for _, x := range EscalationKinds {
				if e.Has(x.Kind) {
					parts = append(parts, x.Text)
				}
			}
			fmt.Fprintf(&sb, "COMES BACK TO THE PERSON: %s. %s.\n", strings.Join(parts, "; "), upperFirst(e.UnansweredText()))
		}
	}
	return sb.String()
}

// upperFirst capitalises the first letter of s.
func upperFirst(s string) string {
	for i, r := range s {
		return strings.ToUpper(string(r)) + s[i+len(string(r)):]
	}
	return s
}
