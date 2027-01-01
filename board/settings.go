package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/web"
)

// Session settings: one flat key per setting a person may change on a
// draft (the settings form), with what a form needs to draw it. The keys
// read and write the session's goal and Config; ApplySettings checks what
// the board itself knows (types, ranges, the config's own rules). What only
// the caller knows (allowed folders, named endpoints, a server's ceilings)
// it checks itself, using the fields' Max and Choices.

// Setting kinds.
const (
	KindText     = "text"
	KindTextarea = "textarea"
	KindNumber   = "number"
	KindBool     = "bool"
	KindChoice   = "choice"
	KindList     = "list"  // one item per line; a string array
	KindMulti    = "multi" // several of the choices; a string array
)

// SettingChoice is one choice of a choice or multi setting.
type SettingChoice struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// SettingField is one setting.
type SettingField struct {
	Key     string          `json:"key"`
	Label   string          `json:"label"`
	Kind    string          `json:"kind"`
	Choices []SettingChoice `json:"choices,omitempty"`
	Default any             `json:"default"`
	Help    string          `json:"help"`
	Min     *int            `json:"min,omitempty"`
	Max     *int            `json:"max,omitempty"`
	Unit    string          `json:"unit,omitempty"`
	// Locked is set on a field this session cannot change (the folder of
	// a seeded copy); Help then says why.
	Locked bool `json:"locked,omitempty"`
}

// SettingGroup is a group of settings, in form order. The groups that are not
// advanced are what the person should think about: what the session is about
// (GroupGoal), and what its worst-case cost is worked out from (GroupCost).
// The advanced ones control what the team may do and how it works, and none
// of them changes that cost.
type SettingGroup struct {
	ID       string         `json:"id"`
	Label    string         `json:"label"`
	Note     string         `json:"note,omitempty"` // what the group is for, in one line
	Advanced bool           `json:"advanced"`
	Fields   []SettingField `json:"fields"`
}

// The groups that are not advanced.
const (
	GroupGoal = "goal"
	GroupCost = "cost"
)

// setting binds a field to the goal and config it reads and writes.
type setting struct {
	SettingField
	get func(goal string, c Config) any
	set func(goal *string, c *Config, v any) error
}

func ip(n int) *int { return &n }

func intField(key, label, help, unit string, lo, hi int, get func(c Config) int, set func(c *Config, n int)) setting {
	return setting{SettingField: SettingField{Key: key, Label: label, Kind: KindNumber, Help: help, Unit: unit, Min: ip(lo), Max: ip(hi)},
		get: func(_ string, c Config) any { return get(c) },
		set: func(_ *string, c *Config, v any) error {
			n, err := asInt(v)
			if err != nil {
				return err
			}
			if n < lo || n > hi {
				return fmt.Errorf("must be %d to %d, got %d", lo, hi, n)
			}
			set(c, n)
			return nil
		}}
}

func minutesField(key, label, help string, lo, hi int, get func(c Config) Duration, set func(c *Config, d Duration)) setting {
	return intField(key, label, help, "minutes", lo, hi,
		func(c Config) int { return int(math.Ceil(time.Duration(get(c)).Minutes())) },
		func(c *Config, n int) { set(c, Duration(time.Duration(n)*time.Minute)) })
}

func choiceField(key, label, help string, choices []SettingChoice, get func(c Config) string, set func(c *Config, s string)) setting {
	return setting{SettingField: SettingField{Key: key, Label: label, Kind: KindChoice, Help: help, Choices: choices},
		get: func(_ string, c Config) any { return get(c) },
		set: func(_ *string, c *Config, v any) error {
			s, ok := v.(string)
			if !ok {
				return errors.New("must be a string")
			}
			if len(choices) > 0 && !slices.ContainsFunc(choices, func(ch SettingChoice) bool { return ch.Value == s }) {
				var vals []string
				for _, ch := range choices {
					vals = append(vals, ch.Value)
				}
				return fmt.Errorf("must be one of %s, got %q", strings.Join(vals, ", "), clipText(s, 40))
			}
			set(c, s)
			return nil
		}}
}

func textField(key, label, help string, max int, get func(c Config) string, set func(c *Config, s string)) setting {
	return setting{SettingField: SettingField{Key: key, Label: label, Kind: KindText, Help: help, Max: ip(max)},
		get: func(_ string, c Config) any { return get(c) },
		set: func(_ *string, c *Config, v any) error {
			s, ok := v.(string)
			if !ok {
				return errors.New("must be a string")
			}
			s = strings.TrimSpace(s)
			if len(s) > max || strings.ContainsAny(s, "\x00\n\r") {
				return fmt.Errorf("must be one line of at most %d characters", max)
			}
			set(c, s)
			return nil
		}}
}

func asInt(v any) (int, error) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || math.Abs(n) > 1e12 {
			return 0, fmt.Errorf("must be a whole number, got %v", n)
		}
		return int(n), nil
	case int:
		return n, nil
	case json.Number:
		i, err := n.Int64()
		return int(i), err
	}
	return 0, fmt.Errorf("must be a number, got %T", v)
}

func asStrings(v any) ([]string, error) {
	switch x := v.(type) {
	case []string:
		return x, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, errors.New("must be a list of strings")
			}
			out = append(out, s)
		}
		return out, nil
	case nil:
		return nil, nil
	}
	return nil, errors.New("must be a list of strings")
}

// maxDelayText is room for a delay of its own for every site.
const maxDelayText = 4000

// asDelay takes a delay as a form gives it (web.ParseDelay), or as the stored
// settings have it: a number, or an object of them by site.
func asDelay(v any) (d web.Delay, err error) {
	if s, ok := v.(string); ok {
		if len(s) > maxDelayText {
			return d, fmt.Errorf("must be at most %d characters", maxDelayText)
		}
		return web.ParseDelay(s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, errors.New("must be a number of seconds, or numbers of seconds by site")
	}
	return web.ParseDelay(d.String())
}

func roleCfg(c *Config, role string) *RoleConfig {
	switch role {
	case RolePlanner:
		return &c.Planner
	case RoleReviewer:
		return &c.Reviewer
	}
	return &c.Worker
}

var roleNames = []string{RolePlanner, RoleWorker, RoleReviewer}

func policyChoices() []SettingChoice {
	text := map[string]string{"none": "none: the whole conversation", "mask": "mask: old tool results replaced by a note",
		"window": "window: only the most recent messages", "summarise": "summarise: older messages summarised (extra model calls)",
		"curate": "curate: a curator keeps what matters (extra model calls)"}
	var out []SettingChoice
	for _, n := range policy.Names() {
		out = append(out, SettingChoice{n, cmpOr(text[n], n)})
	}
	return out
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func boolField(key, label, help string, get func(Config) bool, set func(*Config, bool)) setting {
	return setting{SettingField: SettingField{Key: key, Label: label, Kind: KindBool, Help: help},
		get: func(_ string, c Config) any { return get(c) },
		set: func(_ *string, c *Config, v any) error {
			b, ok := v.(bool)
			if !ok {
				return errors.New("must be true or false")
			}
			set(c, b)
			return nil
		}}
}

// settingsTable is every setting, grouped.
func settingsTable() []struct {
	SettingGroup
	settings []setting
} {
	type grp = struct {
		SettingGroup
		settings []setting
	}
	goal := []setting{
		{SettingField: SettingField{Key: "goal", Label: "Goal", Kind: KindTextarea, Max: ip(maxDetailChars),
			Help: "What the team should find out, about which material, in what form."},
			get: func(g string, _ Config) any { return g },
			set: func(g *string, _ *Config, v any) error {
				s, ok := v.(string)
				if !ok {
					return errors.New("must be text")
				}
				s = strings.TrimSpace(s)
				if s == "" {
					return errors.New("is empty")
				}
				if len([]rune(s)) > maxDetailChars || strings.IndexByte(s, 0) >= 0 {
					return fmt.Errorf("must be text of at most %d characters", maxDetailChars)
				}
				*g = s
				return nil
			}},
		{SettingField: SettingField{Key: "success_criteria", Label: "Success criteria", Kind: KindList, Max: ip(MaxCriteria),
			Help: fmt.Sprintf("What success looks like: up to %d short plain statements, one per line. Every agent sees them; a reviewer checks them.", MaxCriteria)},
			get: func(_ string, c Config) any { return append([]string{}, c.SuccessCriteria...) },
			set: func(_ *string, c *Config, v any) error {
				in, err := asStrings(v)
				if err != nil {
					return err
				}
				cs, err := CleanCriteria(in)
				if err != nil {
					return errors.New(strings.TrimPrefix(err.Error(), "board: "))
				}
				c.SuccessCriteria = cs
				return nil
			}},
		choiceField("root", "Folder", "The folder the team may read (read only; nothing outside it).", nil,
			func(c Config) string { return c.Root }, func(c *Config, s string) { c.Root = s }),
	}
	goal = append(goal,
		setting{SettingField: SettingField{Key: "web.sites", Label: "Sites the team may read", Kind: KindList, Max: ip(web.MaxSites),
			Help: "Public websites the team may read pages of, one host name per line, such as example.org (its subdomains are included). " +
				"Empty: no web access. The team can put any text into the addresses it asks these sites for, so list only sites you are content to send requests to. " +
				"An agent that needs another site asks you."},
			get: func(_ string, c Config) any { return append([]string{}, c.Web.Sites...) },
			set: func(_ *string, c *Config, v any) error {
				in, err := asStrings(v)
				if err != nil {
					return err
				}
				sites, err := CleanSites(in)
				if err != nil {
					return err
				}
				c.SetSites(sites)
				return nil
			}})
	// What the worst case of a session is worked out from (the server's
	// sessionShares and prices), and nothing else.
	cost := []setting{
		choiceField("endpoint", "Endpoint", "Where the model calls go. Empty means the default endpoint.", nil,
			func(c Config) string { return c.Endpoint }, func(c *Config, s string) { c.Endpoint = s }),
	}
	for _, r := range roleNames {
		r := r
		cost = append(cost, textField(r+".model", upperFirst(r)+" model", "Empty means the endpoint's default model.", 200,
			func(c Config) string { return c.Role(r).Model }, func(c *Config, s string) { roleCfg(c, r).Model = s }))
	}
	cost = append(cost, boolField("review", "Reviewer checks the answer",
		"A reviewer checks the final answer against the success criteria before the goal counts as met. Its calls count against the work calls. "+
			"With this off no reviewer runs, and its model, context window and output limit count for nothing.",
		func(c Config) bool { return c.GoalDecider == DeciderReviewer },
		func(c *Config, on bool) {
			c.GoalDecider = map[bool]string{true: DeciderReviewer, false: DeciderPlanner}[on]
		}))
	team := []setting{
		intField("workers", "Workers", "How many workers take tasks at once.", "", 1, 8,
			func(c Config) int { return c.Workers }, func(c *Config, n int) { c.Workers = n }),
		intField("max_concurrent_calls", "Model calls at once", "How many model calls may be in flight at once across the session. A local server usually serves one at a time.", "", 1, 16,
			func(c Config) int { return c.MaxConcurrentCalls }, func(c *Config, n int) { c.MaxConcurrentCalls = n }),
	}
	planning := []setting{
		choiceField("decomposition", "Task size", "A preference for how finely the planner splits the goal. The planner still decides each task and what it may spend.",
			[]SettingChoice{{DecomposeCoarse, "coarse: fewer, broader tasks"}, {DecomposeMedium, "medium: no preference"}, {DecomposeFine, "fine: more, narrower tasks"}},
			func(c Config) string { return c.Decomposition }, func(c *Config, s string) { c.Decomposition = s }),
		choiceField("wake_rule", "When the planner is woken", "After the first plan, what wakes the planner again.",
			[]SettingChoice{{WakeOnCompletion, "on_completion: when tasks finish (in rounds)"}, {WakeNewFacts, "new_facts: also on every finding (more planner calls)"},
				{WakeQueueEmpty, "queue_empty: only when no task is left"}, {WakeEveryCompletion, "every_completion: after every finished task"},
				{WakeEveryN, "every_n: after every few finished tasks"}},
			func(c Config) string { return c.WakeRule }, func(c *Config, s string) { c.WakeRule = s }),
		choiceField("worker_visibility", "What a worker sees", "What a worker sees of the board besides its own task.",
			[]SettingChoice{{VisAll, "all: every task and finding"}, {VisOwn, "own: other tasks by title only, every finding"}, {VisTitles, "titles: task titles only, no findings"}},
			func(c Config) string { return c.WorkerVisibility }, func(c *Config, s string) { c.WorkerVisibility = s }),
		intField("limits.max_tasks_per_wake", "New tasks per wake", "The most tasks one planner wake may add (with the round-based wake rules).", "", 1, 50,
			func(c Config) int { return c.Limits.MaxTasksPerWake }, func(c *Config, n int) { c.Limits.MaxTasksPerWake = n }),
	}
	cost = append(cost,
		intField("limits.max_model_calls", "Work calls", "Work calls: workers and reviewer; the planner's own calls are not counted. "+
			"The planner divides them among the tasks it adds. Its own calls have a limit of their own (planner calls).", "", 1, 100_000,
			func(c Config) int { return c.Limits.MaxModelCalls }, func(c *Config, n int) { c.Limits.MaxModelCalls = n }),
		intField("limits.max_planner_calls", "Planner calls", "The planner's own model calls for one goal, over all its wakes. "+
			"When they are used up the goal ends, with a closing turn as at any other limit.", "", 1, 100_000,
			func(c Config) int { return c.Limits.MaxPlannerCalls }, func(c *Config, n int) { c.Limits.MaxPlannerCalls = n }),
		intField("limits.max_planner_wakes", "Planner wakes", "The most planner runs, the first plan included. "+
			"It changes the estimate only when it is so low that the planner cannot make all its planner calls.", "", 1, 500,
			func(c Config) int { return c.Limits.MaxPlannerWakes }, func(c *Config, n int) { c.Limits.MaxPlannerWakes = n }),
		intField("limits.closing_calls", "Closing calls", "Extra model calls kept for the planner when a limit ends the session, on top of the work calls above: "+
			"one short closing turn to bring its report up to date (reasoning, findings, progress, planned next steps). 0 turns it off.", "", 0, 100,
			func(c Config) int { return c.Limits.Closing() }, func(c *Config, n int) { c.Limits.SetClosing(n) }))
	for _, r := range roleNames {
		r := r
		cost = append(cost, intField(r+".context_window", upperFirst(r)+": context window", "The model's context window, in tokens: no call may be larger, and the estimate counts every call as this large. "+
			"0 means unknown (the policy then keeps everything it can).", "tokens", 0, 2_000_000,
			func(c Config) int { return c.Role(r).Window }, func(c *Config, n int) { roleCfg(c, r).Window = n }))
	}
	for _, r := range roleNames {
		r := r
		cost = append(cost, intField(r+".max_tokens", upperFirst(r)+": output limit", "The most tokens one reply may be. A reply cut off here loses its tool call. "+
			"The estimate counts every reply as this long.", "tokens", 1, 200_000,
			func(c Config) int { return c.Role(r).MaxTokens }, func(c *Config, n int) { roleCfg(c, r).MaxTokens = n }))
	}
	var ctxs []setting
	for _, r := range roleNames {
		r := r
		R := upperFirst(r)
		ctxs = append(ctxs,
			choiceField(r+".policy", R+": context policy", "What the "+r+" model is shown of its own conversation as it grows.", policyChoices(),
				func(c Config) string { return c.Role(r).Policy }, func(c *Config, s string) { roleCfg(c, r).Policy = s }),
			intField(r+".target_tokens", R+": target", "What the policy aims to keep the view under, in tokens. 0 means its default.", "tokens", 0, 2_000_000,
				func(c Config) int { return c.Role(r).Target }, func(c *Config, n int) { roleCfg(c, r).Target = n }),
			intField(r+".mask_keep", R+": tool results kept (mask)", "With the mask policy: how many recent tool results stay whole.", "", 0, 100,
				func(c Config) int { return c.Role(r).MaskKeep }, func(c *Config, n int) { roleCfg(c, r).MaskKeep = n }),
		)
	}
	limits := []setting{
		intField("limits.max_tasks", "Tasks", "The most tasks the board may hold.", "", 1, 500,
			func(c Config) int { return c.Limits.MaxTasks }, func(c *Config, n int) { c.Limits.MaxTasks = n }),
		minutesField("limits.max_wall_time_minutes", "Wall time", "The longest the session may run. Time parked waiting for the person is not counted.", 1, 24*60,
			func(c Config) Duration { return c.Limits.MaxWallTime }, func(c *Config, d Duration) { c.Limits.MaxWallTime = d }),
		intField("limits.max_attempts", "Attempts per task", "How many times a task may be taken before it is marked failed.", "", 1, 10,
			func(c Config) int { return c.Limits.MaxAttempts }, func(c *Config, n int) { c.Limits.MaxAttempts = n }),
		intField("limits.max_rejections", "Reviewer rejections", "How many times the reviewer may reject the planner's answer. "+
			"Then the session ends as not approved, or, when questions wait for you (hold), you choose: accept the answer, end it, or allow one more round.", "", 1, 20,
			func(c Config) int { return c.Limits.MaxRejections }, func(c *Config, n int) { c.Limits.MaxRejections = n }),
	}
	limits = append(limits, intField("web.max_fetches", "Page fetches", "The most web pages the session may ask for, over all its goals; a host checked with host_check counts as two. "+
		"Used only when it lists sites the team may read.", "", 1, web.MaxFetchesCeiling,
		func(c Config) int { return c.Web.Most() }, func(c *Config, n int) {
			if c.Web.MaxFetches = n; n == web.DefaultMaxFetches {
				c.Web.MaxFetches = 0
			}
		}))
	limits = append(limits, intField("web.max_lookups", "Name lookups", "The most host names the session may look up, over all its goals. "+
		"Used only when it lists sites the team may read.", "", 1, web.MaxLookupsCeiling,
		func(c Config) int { return c.Web.Lookups() }, func(c *Config, n int) {
			if c.Web.MaxLookups = n; n == web.DefaultMaxLookups {
				c.Web.MaxLookups = 0
			}
		}))
	limits = append(limits, intField("web.site_failures", "Failures before a site is closed", "A host that fails this many times in a row (no connection, no answer in time, or a server error) "+
		"is closed for the session: nothing more is sent to it until you open it again. Failures are counted over the whole team; an answer starts the count again.", "", 1, web.SiteFailuresCeiling,
		func(c Config) int { return c.Web.Failures() }, func(c *Config, n int) {
			if c.Web.SiteFailures = n; n == web.DefaultSiteFailures {
				c.Web.SiteFailures = 0
			}
		}))
	limits = append(limits, intField("web.max_site_requests_per_task", "Requests to one site per task", "The most requests one task may make to one site, with its subdomains: pages, hosts checked and connections of commands alike. "+
		"Raise it for work that has to look at many hosts of one site.", "", 1, web.SiteRequestsCeiling,
		func(c Config) int { return c.Web.PerTask() }, func(c *Config, n int) {
			if c.Web.MaxSiteRequests = n; n == web.DefaultSiteRequests {
				c.Web.MaxSiteRequests = 0
			}
		}))
	limits = append(limits, intField("web.timeout_seconds", "Time per page", "The longest one web page may take. Raise it for a slow site.", "seconds", 1, int(web.MaxTimeout/time.Second),
		func(c Config) int { return int(c.Web.Timeout() / time.Second) }, func(c *Config, n int) {
			if c.Web.TimeoutSeconds = n; n == int(web.FetchTime/time.Second) {
				c.Web.TimeoutSeconds = 0
			}
		}),
		setting{SettingField: SettingField{Key: "web.site_delay_seconds", Label: "Time between requests to a site", Kind: KindText, Max: ip(maxDelayText), Unit: "seconds",
			Help: fmt.Sprintf("The least time between two requests to one site, for all workers together, pages and connections of commands alike. One number for every site (1 to %d), "+
				"or a number for some: example.org=5, go.dev=2, 1. Raise it when a site answers \"too many requests\" (429).", int(web.MaxDelay))},
			get: func(_ string, c Config) any { return c.Web.Delay.String() },
			set: func(_ *string, c *Config, v any) error {
				d, err := asDelay(v)
				if err == nil {
					c.Web.Delay = d
				}
				return err
			}})
	for _, r := range roleNames {
		r := r
		limits = append(limits, minutesField(r+".max_duration_minutes", upperFirst(r)+": run time limit",
			"The longest one "+r+" run may take. Time waiting for a turn to call the model is not counted.", 1, 24*60,
			func(c Config) Duration { return c.Role(r).MaxDuration }, func(c *Config, d Duration) { roleCfg(c, r).MaxDuration = d }))
	}
	commands := []setting{
		boolField("box.enabled", "Let the team run commands", "Workers may run shell commands (tests, builds, scripts they write) in an isolated box: a container with no key, "+
			"no access to this server and, unless the next setting allows it, no network, where each worker works on a private copy of the folder. The originals never change. "+
			"The copies are thrown away when the session ends; what is worth keeping comes back in findings and task results.",
			func(c Config) bool { return c.Box.Enabled }, func(c *Config, on bool) { c.SetBox(on) }),
		boolField("box.network", "Commands may reach the listed sites", "Commands may connect to the sites the team may read (Sites the team may read, and those you allow when asked), and to nothing else: "+
			"through a proxy that checks and records every connection. Any site listed is also somewhere data can be sent: a command can upload to it whatever it has read. Needs the setting above and at least one site.",
			func(c Config) bool { return c.Box.Network }, func(c *Config, on bool) { c.Box.Network = on }),
		intField("box.max_download_mb", "Downloads", "The most the session's commands may download from the sites, over all its goals.", "MB", 1, web.MaxDownloadMBCeiling,
			func(c Config) int { return c.Box.Download() }, func(c *Config, n int) {
				if c.Box.MaxDownloadMB = n; n == web.DefaultMaxDownloadMB {
					c.Box.MaxDownloadMB = 0
				}
			}),
		intField("box.max_connections", "Connections", "The most connections the session's commands may make to the sites, over all its goals.", "", 1, web.MaxConnectionsCeiling,
			func(c Config) int { return c.Box.Connections() }, func(c *Config, n int) {
				if c.Box.MaxConnections = n; n == web.DefaultMaxConnections {
					c.Box.MaxConnections = 0
				}
			}),
		intField("box.max_commands", "Commands", "The most commands the session may run, over all its goals.", "", 1, box.MaxCommandsCeiling,
			func(c Config) int { return c.Box.Most() }, func(c *Config, n int) {
				if c.Box.MaxCommands = n; n == box.DefaultMaxCommands {
					c.Box.MaxCommands = 0
				}
			}),
		intField("box.timeout_seconds", "Time per command", "The longest one command may take. It is then stopped, with all it started.", "seconds", 1, int(box.MaxTimeout/time.Second),
			func(c Config) int { return int(c.Box.Longest() / time.Second) }, func(c *Config, n int) {
				if c.Box.TimeoutSeconds = n; n == int(box.DefaultTimeout/time.Second) {
					c.Box.TimeoutSeconds = 0
				}
			}),
		boolField("box.keep", "Keep the files", "Leave the workers' copies in the box when the session ends, to look at what they did, until the app goes down. They take room that other sessions' copies need.",
			func(c Config) bool { return c.Box.Keep }, func(c *Config, on bool) { c.Box.Keep = on }),
	}
	var kinds []SettingChoice
	for _, k := range EscalationKinds {
		kinds = append(kinds, SettingChoice{k.Kind, k.Text})
	}
	decisions := []setting{
		{SettingField: SettingField{Key: "escalation.kinds", Label: "Comes back to you", Kind: KindMulti, Choices: kinds,
			Help: "What the team brings to you as a question instead of deciding itself."},
			get: func(_ string, c Config) any { return append([]string{}, c.Escalation.Kinds...) },
			set: func(_ *string, c *Config, v any) error {
				in, err := asStrings(v)
				if err != nil {
					return err
				}
				var out []string
				for _, k := range EscalationKinds { // display order, no repeats
					if slices.Contains(in, k.Kind) {
						out = append(out, k.Kind)
					}
				}
				for _, k := range in {
					if !knownEscalation(k) {
						return fmt.Errorf("%q is not one of the kinds that can come back to you", clipText(k, 40))
					}
				}
				c.Escalation.Kinds = out
				return nil
			}},
		choiceField("escalation.unanswered", "When nobody answers", "hold: a question waits for you with no time limit (its task is paused, the rest goes on; when nothing else can go on, the session waits with its time limit paused). default_after: its default applies after the waiting time.",
			[]SettingChoice{{UnansweredHold, "hold: wait for me"}, {UnansweredDefaultAfter, "default_after: its default applies after a while"}},
			func(c Config) string { return cmpOr(c.Escalation.Unanswered, UnansweredDefaultAfter) },
			func(c *Config, s string) { c.Escalation.Unanswered = s }),
		minutesField("escalation.decision_wait_minutes", "Waiting time", "With default_after: how long a question waits for you before its default applies.", 1, 24*60,
			func(c Config) Duration { return c.Escalation.DecisionWait }, func(c *Config, d Duration) { c.Escalation.DecisionWait = d }),
	}
	return []grp{
		{SettingGroup{ID: GroupGoal, Label: "Goal"}, goal},
		{SettingGroup{ID: GroupCost, Label: "Size and cost", Note: "The cost estimate is worked out from these settings: how many calls there may be, how large each may be, and what its model costs."}, cost},
		{SettingGroup{ID: "team", Label: "Team", Advanced: true}, team},
		{SettingGroup{ID: "box", Label: "Running commands", Advanced: true}, commands},
		{SettingGroup{ID: "planning", Label: "Planning", Advanced: true}, planning},
		{SettingGroup{ID: "context", Label: "Context", Advanced: true}, ctxs},
		{SettingGroup{ID: "limits", Label: "Limits", Advanced: true}, limits},
		{SettingGroup{ID: "decisions", Label: "Decisions", Advanced: true}, decisions},
	}
}

// SettingsGroups returns the settings form: every group and field, in
// order, each field's Default taken from base (a session's defaults:
// Defaults() with a root, or what a chat would post with).
func SettingsGroups(base Config) []SettingGroup {
	base = base.withDefaults()
	var out []SettingGroup
	for _, g := range settingsTable() {
		sg := g.SettingGroup
		for _, s := range g.settings {
			f := s.SettingField
			f.Default = s.get("", base)
			if f.Key == "goal" {
				f.Default = ""
			}
			sg.Fields = append(sg.Fields, f)
		}
		out = append(out, sg)
	}
	return out
}

// SettingsOf returns a session's goal and configuration as settings, one
// value per key.
func SettingsOf(goal string, c Config) map[string]any {
	out := map[string]any{}
	for _, g := range settingsTable() {
		for _, s := range g.settings {
			out[s.Key] = s.get(goal, c)
		}
	}
	return out
}

// SettingsError is a refused setting: which key, and why.
type SettingsError struct {
	Field string
	Err   error
}

func (e *SettingsError) Unwrap() error { return e.Err }

func (e *SettingsError) Error() string {
	if e.Field == "" {
		return e.Err.Error()
	}
	return e.Field + ": " + e.Err.Error()
}

// ApplySettings applies changed settings (key to value, JSON-decoded) to a
// goal and configuration, and returns the result normalised and checked,
// with the keys whose values changed. A refusal is a *SettingsError naming
// the field when it is one field's.
func ApplySettings(goal string, c Config, in map[string]any) (string, Config, []string, error) {
	byKey := map[string]setting{}
	for _, g := range settingsTable() {
		for _, s := range g.settings {
			byKey[s.Key] = s
		}
	}
	before := SettingsOf(goal, c)
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		s, ok := byKey[k]
		if !ok {
			return goal, c, nil, &SettingsError{Field: clipText(k, 60), Err: errors.New("is not a setting")}
		}
		if err := s.set(&goal, &c, in[k]); err != nil {
			return goal, c, nil, &SettingsError{Field: k, Err: err}
		}
	}
	if err := c.checkNet(); err != nil {
		return goal, c, nil, &SettingsError{Field: "box.network", Err: err}
	}
	norm, err := c.Normalize()
	if err != nil {
		return goal, c, nil, &SettingsError{Err: err}
	}
	after := SettingsOf(goal, norm)
	var changed []string
	for _, k := range keys {
		b1, _ := json.Marshal(before[k])
		b2, _ := json.Marshal(after[k])
		if string(b1) != string(b2) {
			changed = append(changed, k)
		}
	}
	return goal, norm, changed, nil
}
