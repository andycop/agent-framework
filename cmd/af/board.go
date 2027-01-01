package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
	"github.com/andycop/agent-framework/web"
)

func init() {
	register("board", cmdBoard, "blackboard sessions: board run|draft|copy|settings|delete|show|export|list|stop|decide|seen|reopen-site|direct (a planner and workers on one goal)")
}

const boardUsage = `usage:
  af board run --goal "..." --root DIR [config flags]   create a session and run it
  af board run SESSION [--detach]                       run a draft (or a session created earlier, or the next follow-on goal of
                                                        an ended session); --detach starts its runner in the background and returns
  af board goal SESSION "GOAL" [--by NAME] [--person-said TEXT]  add a follow-on goal to a session that was run: worked on the
                                                        same board after the current goal ends, when af board run SESSION runs it
  af board goal SESSION --delete N [--by NAME]          delete follow-on goal N, if it has not run
  af board run --session ID                             the same as af board run ID
  af board draft --goal "..." --root DIR [config flags] create a draft session: nothing runs until af board run SESSION
  af board copy SESSION [--by NAME]                     a new draft with the same goal, criteria and settings
  af board settings SESSION [--set JSON] [--by NAME]    print a session's settings as JSON, or change a draft's
  af board delete SESSION [--by NAME]                   delete a draft that was never run
  af board run --resume ID                              carry on a session parked waiting for the person whose runner is gone
                                                        (for example after af serve's container restarted)
  af board run --from SESSION [--goal ...] [config flags]  fork a session at the root with changed settings
  af board show SESSION [--events N]                    tasks, findings, runs and the event log tail
  af board export SESSION|--all --out DIR              write sessions to files: report, board, runs with their cost, refused requests, settings
  af board list [--limit N]                             sessions, newest first, then every one still running
  af board stop SESSION [--wait 15s] [--force] [--reason TEXT]  stop a session (ends as cancelled)
  af board decide SESSION DECISION --answer OPTION [--note TEXT] [--by NAME]  answer a decision the team put to the person
  af board seen SESSION D1 [--entries N] [--by NAME]  mark what was added to a website request since you answered it as seen
  af board reopen-site SESSION HOST [--by NAME]  let the team ask a website again that was closed for failing
  af board direct SESSION --text TEXT [--task T1] [--to planner] [--action replan|cancel|reopen] [--by NAME]
                                       give a running session a direction (shown to the planner, or to the task's worker)
"af board run -h" lists the config flags. The model endpoint comes from AF_BASE_URL, AF_MODEL, AF_API_KEY.`

func cmdBoard(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(out, boardUsage)
		return errors.New("board: missing subcommand")
	}
	switch args[0] {
	case "run":
		return cmdBoardRun(ctx, args[1:], out)
	case "draft":
		return cmdBoardDraft(ctx, args[1:], out)
	case "copy":
		return cmdBoardCopy(ctx, args[1:], out)
	case "settings":
		return cmdBoardSettings(ctx, args[1:], out)
	case "delete":
		return cmdBoardDelete(ctx, args[1:], out)
	case "show":
		return cmdBoardShow(ctx, args[1:], out)
	case "export":
		return cmdBoardExport(ctx, args[1:], out)
	case "goal":
		return cmdBoardGoal(ctx, args[1:], out)
	case "list":
		return cmdBoardList(ctx, args[1:], out)
	case "stop":
		return cmdBoardStop(ctx, args[1:], out)
	case "decide":
		return cmdBoardDecide(ctx, args[1:], out)
	case "reopen-site":
		return cmdBoardReopenSite(ctx, args[1:], out)
	case "seen":
		return cmdBoardSeen(ctx, args[1:], out)
	case "direct":
		return cmdBoardDirect(ctx, args[1:], out)
	case "help", "-h", "--help":
		fmt.Fprintln(out, boardUsage)
		return nil
	}
	fmt.Fprintln(out, boardUsage)
	return fmt.Errorf("board: unknown subcommand %q", args[0])
}

// boardFlags are the session configuration flags shared by "af board run"
// and "af chat" (whose posted goals run with them). Each flag maps to one
// config key; only flags given on the command line are applied, so a fork
// changes exactly what was asked.
type boardFlags struct {
	fs   *flag.FlagSet
	sets []func(*board.Config) error
	// briefGoal is the goal a --brief file named, if any, and briefReview
	// its review setting (set by apply).
	briefGoal   string
	briefReview *bool
	// briefUnanswered is the --brief file's escalation.unanswered, if any.
	briefUnanswered string
	// keepEmptyModels leaves role models not given empty instead of
	// filling them from AF_MODEL (af chat: its drafts resolve them to the
	// endpoint's default model when run).
	keepEmptyModels bool
	// flagKey maps a flag name to the config key it sets, for axes.
	flagKey map[string]string
}

func addBoardFlags(fs *flag.FlagSet) *boardFlags {
	bf := &boardFlags{fs: fs, flagKey: map[string]string{}}
	d := board.Defaults()
	str := func(name, key, def, usage string, set func(*board.Config, string)) {
		v := fs.String(name, def, usage)
		bf.flagKey[name] = key
		bf.sets = append(bf.sets, func(c *board.Config) error {
			if bf.isSet(name) {
				set(c, *v)
			}
			return nil
		})
	}
	// num flags must be at least 1 (zero in a config means "default", so a
	// zero given on the command line would be silently replaced), except
	// those listed in zeroOK.
	zeroOK := map[string]bool{"window": true, "target": true, "mask-keep": true, "closing-calls": true}
	num := func(name, key string, def int, usage string, set func(*board.Config, int)) {
		v := fs.Int(name, def, usage)
		bf.flagKey[name] = key
		bf.sets = append(bf.sets, func(c *board.Config) error {
			if !bf.isSet(name) {
				return nil
			}
			if *v < 0 || (*v == 0 && !zeroOK[name]) {
				return fmt.Errorf("--%s must be at least 1, got %d", name, *v)
			}
			set(c, *v)
			return nil
		})
	}
	dur := func(name, key string, def time.Duration, usage string, set func(*board.Config, board.Duration)) {
		v := fs.Duration(name, def, usage)
		bf.flagKey[name] = key
		bf.sets = append(bf.sets, func(c *board.Config) error {
			if !bf.isSet(name) {
				return nil
			}
			if *v <= 0 {
				return fmt.Errorf("--%s must be above zero, got %s", name, *v)
			}
			set(c, board.Duration(*v))
			return nil
		})
	}
	toolList := func(name, key string, def []string, set func(*board.Config, []string)) {
		str(name, key, strings.Join(def, ","), "comma-separated tools, or \"none\" (have: "+strings.Join(board.RoleToolNames(), ",")+"; web_fetch only counts with --site, run_command with --box)",
			func(c *board.Config, s string) {
				names := splitList(s)
				if len(names) == 1 && names[0] == "none" {
					names = []string{}
				}
				if names == nil {
					names = []string{}
				}
				set(c, names)
			})
	}
	// The brief file comes first: the flags below override what it sets.
	briefPath := fs.String("brief", "", "a JSON brief file (goal, success_criteria, models, tools, scope, sites, guardrails, escalation); the other flags override it")
	bf.flagKey["brief"] = "brief"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if *briefPath == "" {
			return nil
		}
		in, err := readBriefFile(*briefPath)
		if err != nil {
			return err
		}
		bf.briefGoal, bf.briefReview = in.Goal, in.Review
		if in.Escalation != nil {
			bf.briefUnanswered = in.Escalation.Unanswered
		}
		nc, err := in.Overlay(*c)
		if err != nil {
			return fmt.Errorf("--brief %s: %w", *briefPath, err)
		}
		*c = nc
		return nil
	})
	var criteria []string
	fs.Func("criterion", "a success criterion: one plain statement of what success looks like (repeat the flag for more; replaces the brief file's)", func(s string) error {
		criteria = append(criteria, s)
		return nil
	})
	bf.flagKey["criterion"] = "success_criteria"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if !bf.isSet("criterion") {
			return nil
		}
		cs, err := board.CleanCriteria(criteria)
		if err != nil {
			return fmt.Errorf("--criterion: %w", err)
		}
		c.SuccessCriteria = cs
		return nil
	})
	// Before the roles' tools, which may leave web_fetch out again.
	var sites []string
	fs.Func("site", "a public website the team may read, by its host name alone, such as example.org, with its subdomains (repeat the flag, or separate with commas; replaces the brief file's; \"none\": no web access). "+
		"Workers and the reviewer then have web_fetch", func(s string) error {
		sites = append(sites, strings.Split(s, ",")...)
		return nil
	})
	bf.flagKey["site"] = "web.sites"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if !bf.isSet("site") {
			return nil
		}
		if len(sites) == 1 && strings.TrimSpace(sites[0]) == "none" {
			c.SetSites(nil)
			return nil
		}
		hs, err := board.CleanSites(sites)
		if err != nil {
			return fmt.Errorf("--site: %w", err)
		}
		c.SetSites(hs)
		return nil
	})
	num("max-fetches", "web.max_fetches", web.DefaultMaxFetches, "limit: web pages the session may ask for, over all its goals", func(c *board.Config, n int) { c.Web.MaxFetches = n })
	num("max-lookups", "web.max_lookups", web.DefaultMaxLookups, "limit: host names the session may look up, over all its goals", func(c *board.Config, n int) { c.Web.MaxLookups = n })
	num("site-failures", "web.site_failures", web.DefaultSiteFailures, "limit: failures in a row after which a host is closed for the session, until you open it again", func(c *board.Config, n int) { c.Web.SiteFailures = n })
	num("max-site-requests", "web.max_site_requests_per_task", web.DefaultSiteRequests, "limit: requests one task may make to one site: pages, hosts checked and connections of commands", func(c *board.Config, n int) { c.Web.MaxSiteRequests = n })
	num("fetch-timeout", "web.timeout_seconds", int(web.FetchTime/time.Second), "limit: seconds one web page may take", func(c *board.Config, n int) { c.Web.TimeoutSeconds = n })
	delay := fs.String("site-delay", "", "least seconds between two requests to one site, for the whole team, pages and commands together: a number for every site, or for some, such as example.org=5,go.dev=2 (default 1)")
	bf.flagKey["site-delay"] = "web.site_delay_seconds"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if !bf.isSet("site-delay") {
			return nil
		}
		d, err := web.ParseDelay(*delay)
		if err != nil {
			return fmt.Errorf("--site-delay: %w", err)
		}
		c.Web.Delay = d
		return nil
	})
	// Also before the roles' tools.
	flagOn := func(name, key, usage string, set func(*board.Config, bool)) {
		v := fs.Bool(name, false, usage)
		bf.flagKey[name] = key
		bf.sets = append(bf.sets, func(c *board.Config) error {
			if bf.isSet(name) {
				set(c, *v)
			}
			return nil
		})
	}
	flagOn("box", "box.enabled", "let the workers run shell commands (run_command) in the isolated box, each on a private copy of the root. "+
		"Only sessions run by the app container (./run app up) have a box: one run from a shell goes on without the tool",
		func(c *board.Config, on bool) { c.SetBox(on) })
	num("max-commands", "box.max_commands", box.DefaultMaxCommands, "limit: commands the session may run, over all its goals", func(c *board.Config, n int) { c.Box.MaxCommands = n })
	num("command-timeout", "box.timeout_seconds", int(box.DefaultTimeout/time.Second), "limit: seconds one command may take", func(c *board.Config, n int) { c.Box.TimeoutSeconds = n })
	flagOn("box-network", "box.network", "with --box and --site: the workers' commands may reach the listed sites (and those the person allows), and nothing else, through a proxy that records every connection. "+
		"Any listed site is also somewhere data can be sent", func(c *board.Config, on bool) { c.Box.Network = on })
	num("max-download-mb", "box.max_download_mb", web.DefaultMaxDownloadMB, "limit: MB the session's commands may download, over all its goals", func(c *board.Config, n int) { c.Box.MaxDownloadMB = n })
	num("max-connections", "box.max_connections", web.DefaultMaxConnections, "limit: connections the session's commands may make, over all its goals", func(c *board.Config, n int) { c.Box.MaxConnections = n })
	flagOn("keep-box", "box.keep", "leave the workers' copies in the box when the session ends, until the app goes down", func(c *board.Config, on bool) { c.Box.Keep = on })
	escNames := make([]string, len(board.EscalationKinds))
	for i, k := range board.EscalationKinds {
		escNames[i] = k.Kind
	}
	str("escalate", "escalation.kinds", strings.Join(d.Escalation.Kinds, ","), "what comes back to the person, comma-separated, or \"none\" (have: "+strings.Join(escNames, ",")+")",
		func(c *board.Config, s string) {
			kinds := splitList(s)
			if len(kinds) == 1 && kinds[0] == "none" || kinds == nil {
				kinds = []string{}
			}
			c.Escalation.Kinds = kinds
		})
	dur("decision-wait", "escalation.decision_wait", time.Duration(d.Escalation.DecisionWait), "how long a question waits for the person before its default applies",
		func(c *board.Config, v board.Duration) { c.Escalation.DecisionWait = v })
	str("unanswered", "escalation.unanswered", "", "what happens to a question nobody answers: default_after (its default applies after --decision-wait; "+
		"the default here) or hold (it waits for the person with no time limit: the task is paused, the rest goes on, and when nothing else "+
		"can proceed the session parks, its wall time paused, until an answer or direction arrives; af chat's default)",
		func(c *board.Config, s string) { c.Escalation.Unanswered = strings.TrimSpace(s) })
	str("root", "root", "", "directory the read-only file tools may read", func(c *board.Config, s string) { c.Root = s })
	str("decomposition", "decomposition", d.Decomposition, "planner decomposition hint: coarse|medium|fine", func(c *board.Config, s string) { c.Decomposition = s })
	num("workers", "workers", d.Workers, "worker pool size", func(c *board.Config, n int) { c.Workers = n })
	b := fs.Bool("workers-add-tasks", false, "let workers post tasks")
	bf.flagKey["workers-add-tasks"] = "workers_may_add_tasks"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if bf.isSet("workers-add-tasks") {
			c.WorkersMayAddTasks = *b
		}
		return nil
	})
	strict := fs.Bool("strict-completion", false, "only a worker's complete_task completes its task; never take its final reply as the result")
	bf.flagKey["strict-completion"] = "strict_completion"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if bf.isSet("strict-completion") {
			c.StrictCompletion = *strict
		}
		return nil
	})
	vis := "board visibility: all|own|titles"
	str("planner-visibility", "planner_visibility", d.PlannerVisibility, "planner "+vis, func(c *board.Config, s string) { c.PlannerVisibility = s })
	str("worker-visibility", "worker_visibility", d.WorkerVisibility, "worker "+vis, func(c *board.Config, s string) { c.WorkerVisibility = s })
	str("wake", "wake_rule", d.WakeRule, "planner wake rule: on_completion (plans in rounds)|new_facts|queue_empty|every_completion|every_n", func(c *board.Config, s string) { c.WakeRule = s })
	num("wake-every", "wake_every", d.WakeEvery, "N for --wake every_n", func(c *board.Config, n int) { c.WakeEvery = n })
	dur("wake-settle", "wake_settle", time.Duration(d.WakeSettle), "for --wake on_completion or new_facts: how long after the first completion the planner is woken (completions meanwhile give one wake)",
		func(c *board.Config, v board.Duration) { c.WakeSettle = v })
	str("decider", "goal_decider", d.GoalDecider, "who declares the goal met: planner|reviewer", func(c *board.Config, s string) { c.GoalDecider = s })
	for _, role := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
		role := role
		rc := func(c *board.Config) *board.RoleConfig {
			switch role {
			case board.RolePlanner:
				return &c.Planner
			case board.RoleReviewer:
				return &c.Reviewer
			}
			return &c.Worker
		}
		def := d.Role(role)
		str(role+"-model", role+".model", "", role+" model (default: AF_MODEL)", func(c *board.Config, s string) { rc(c).Model = s })
		str(role+"-policy", role+".policy", def.Policy, role+" context policy: "+strings.Join(policy.Names(), "|"), func(c *board.Config, s string) { rc(c).Policy = s })
		toolList(role+"-tools", role+".tools", def.Tools, func(c *board.Config, ns []string) { rc(c).Tools = ns })
		num(role+"-max-turns", role+".max_turns", def.MaxTurns, role+" maximum tool turns per run", func(c *board.Config, n int) { rc(c).MaxTurns = n })
		dur(role+"-timeout", role+".max_duration", time.Duration(def.MaxDuration), role+" wall-clock limit per run", func(c *board.Config, v board.Duration) { rc(c).MaxDuration = v })
	}
	allRoles := func(c *board.Config, f func(*board.RoleConfig)) {
		f(&c.Planner)
		f(&c.Worker)
		f(&c.Reviewer)
	}
	num("mask-keep", "*.mask_keep", d.Worker.MaskKeep, "mask policy: tool results kept full (all roles)", func(c *board.Config, n int) {
		allRoles(c, func(r *board.RoleConfig) { r.MaskKeep = n })
	})
	num("max-tokens", "*.max_tokens", d.Worker.MaxTokens, "output token cap per model call (all roles)", func(c *board.Config, n int) {
		allRoles(c, func(r *board.RoleConfig) { r.MaxTokens = n })
	})
	num("window", "*.context_window", 0, "model context window in tokens, passed to the policies (all roles)", func(c *board.Config, n int) {
		allRoles(c, func(r *board.RoleConfig) { r.Window = n })
	})
	num("target", "*.target_tokens", 0, "target view size in tokens, passed to the policies (all roles)", func(c *board.Config, n int) {
		allRoles(c, func(r *board.RoleConfig) { r.Target = n })
	})
	var temp *float64
	fs.Func("temperature", "sampling temperature for every call (default: the server's)", func(s string) error {
		t, err := parseTemperature(s)
		temp = &t
		return err
	})
	bf.flagKey["temperature"] = "*.temperature"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if temp != nil {
			allRoles(c, func(r *board.RoleConfig) { t := *temp; r.Temperature = &t })
		}
		return nil
	})
	num("max-tasks", "limits.max_tasks", d.Limits.MaxTasks, "limit: tasks the board may hold", func(c *board.Config, n int) { c.Limits.MaxTasks = n })
	num("max-planner-wakes", "limits.max_planner_wakes", d.Limits.MaxPlannerWakes, "limit: planner runs", func(c *board.Config, n int) { c.Limits.MaxPlannerWakes = n })
	num("max-planner-calls", "limits.max_planner_calls", d.Limits.MaxPlannerCalls, "limit: the planner's own model calls for one goal, over all its wakes", func(c *board.Config, n int) { c.Limits.MaxPlannerCalls = n })
	num("max-tasks-per-wake", "limits.max_tasks_per_wake", d.Limits.MaxTasksPerWake, "soft cap under on_completion/new_facts: tasks one planner wake may add (0: max(4, workers))",
		func(c *board.Config, n int) { c.Limits.MaxTasksPerWake = n })
	num("max-model-calls", "limits.max_model_calls", d.Limits.MaxModelCalls, "limit: work calls, the model calls of the workers and the reviewer; the planner's own calls are not counted", func(c *board.Config, n int) { c.Limits.MaxModelCalls = n })
	num("closing-calls", "limits.closing_calls", d.Limits.Closing(), "model calls kept for the planner's closing turn when a limit ends the session, on top of --max-model-calls: it brings its report up to date (0: no closing turn)",
		func(c *board.Config, n int) { c.Limits.SetClosing(n) })
	dur("max-wall-time", "limits.max_wall_time", time.Duration(d.Limits.MaxWallTime), "limit: wall-clock time of the session", func(c *board.Config, v board.Duration) { c.Limits.MaxWallTime = v })
	num("max-attempts", "limits.max_attempts", d.Limits.MaxAttempts, "claims of one task before it is marked failed", func(c *board.Config, n int) { c.Limits.MaxAttempts = n })
	num("max-planner-failures", "limits.max_planner_failures", d.Limits.MaxPlannerFailures, "planner runs failing in a row before the session ends with error", func(c *board.Config, n int) { c.Limits.MaxPlannerFailures = n })
	num("max-concurrent-calls", "max_concurrent_calls", d.MaxConcurrentCalls, "model calls in flight at once (local servers: 1)", func(c *board.Config, n int) { c.MaxConcurrentCalls = n })
	nonStream := fs.Bool("non-streaming", false, "use non-streaming requests")
	bf.flagKey["non-streaming"] = "non_streaming"
	bf.sets = append(bf.sets, func(c *board.Config) error {
		if bf.isSet("non-streaming") {
			c.NonStreaming = *nonStream
		}
		return nil
	})
	return bf
}

func (bf *boardFlags) isSet(name string) bool {
	set := false
	bf.fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// configChanged reports whether any config flag was given.
func (bf *boardFlags) configChanged() bool {
	changed := false
	bf.fs.Visit(func(f *flag.Flag) {
		if _, ok := bf.flagKey[f.Name]; ok {
			changed = true
		}
	})
	return changed
}

// apply overlays the flags given on the command line onto base, makes the
// root absolute and fills empty role models from AF_MODEL, so the session
// records the models it ran with.
func (bf *boardFlags) apply(base board.Config) (board.Config, error) {
	c := base
	for _, set := range bf.sets {
		if err := set(&c); err != nil {
			return c, err
		}
	}
	if c.Root != "" {
		abs, err := filepath.Abs(c.Root)
		if err != nil {
			return c, err
		}
		c.Root = abs
	}
	if !bf.keepEmptyModels {
		c = c.WithModels(os.Getenv("AF_MODEL"))
	}
	return c.Normalize()
}

func cmdBoardRun(ctx context.Context, args []string, out io.Writer) error {
	positional, args := splitPositional(args)
	fs := flag.NewFlagSet("board run", flag.ContinueOnError)
	detach := fs.Bool("detach", false, "with a session id: start its runner in the background (a detached process, as a chat does) and return at once")
	goal := fs.String("goal", "", "the goal for the planner")
	sessionID := fs.String("session", "", "run a session created earlier instead of creating one")
	resume := fs.String("resume", "", "carry on this session: it must be parked waiting for the person, with its runner gone (no heartbeat for 90s)")
	from := fs.String("from", "", "fork this session at the root: same goal (unless --goal), its config with the given flags changed")
	group := fs.String("group", "", "put the session in this group (created if missing; \"new\" makes a new id)")
	label := fs.String("label", "", "label for a group created by --group or --from")
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	quiet := fs.Bool("quiet", false, "print only the final summary")
	detachedLog := fs.String("detached-log", "", "set by af chat's launcher: this process's output goes to this file; the final answer is left out "+
		"(it is in the database) and the file is removed when the session ends without error")
	startedBy := addStartedByFlag(fs)
	bf := addBoardFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("board run: unexpected argument %q", fs.Arg(0))
	}
	if positional != "" {
		if *sessionID != "" && *sessionID != positional {
			return errors.New("board run: give the session once (SESSION or --session)")
		}
		*sessionID = positional
	}
	if err := checkStartedBy(*startedBy); err != nil {
		return fmt.Errorf("board run: %w", err)
	}
	if *detach && (*sessionID == "" || *resume != "" || *detachedLog != "") {
		return errors.New("board run: --detach needs a session id (af board run SESSION --detach), without --resume")
	}
	// This process never opens --detached-log itself (its output was
	// redirected there by the launcher); the path is only ever used to
	// remove the file at the end. Anything that is not a runner log beside
	// this database is left alone, and we say so now.
	removeLog := false
	if *detachedLog != "" {
		if _, err := board.CheckRunnerLog(*dbPath, *detachedLog); err != nil {
			fmt.Fprintf(out, "detached log ignored, it will not be touched: %v\n", err)
		} else {
			removeLog = true
		}
	}
	baseURL, key := os.Getenv("AF_BASE_URL"), os.Getenv("AF_API_KEY")
	// A session that exists says itself which of its roles need AF_MODEL
	// (checkModels).
	if baseURL == "" || os.Getenv("AF_MODEL") == "" && *sessionID == "" && *resume == "" {
		return errors.New("board run: set AF_BASE_URL and AF_MODEL (and AF_API_KEY if the endpoint needs one)")
	}
	if key == "" {
		key = "none" // see cmdRun: never let Norma fall back to OPENAI_API_KEY
	}
	db, ctx, err := openStore(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	id := *sessionID
	resuming := *resume != ""
	switch {
	case resuming:
		if id != "" || *goal != "" || *from != "" || *group != "" || bf.configChanged() {
			return errors.New("board run: --resume carries a session on as it was; give no --session, --goal, --from, --group or config flags with it")
		}
		id = *resume
		sess, err := db.GetSession(ctx, id)
		if err != nil {
			return fmt.Errorf("board run: session %s: %w", id, err)
		}
		if err := checkModels(sess); err != nil {
			return err
		}
	case id != "":
		if *goal != "" || *from != "" || *group != "" || bf.configChanged() {
			return errors.New("board run: a session id runs a session as it was created; give no --goal, --from, --group or config flags with it " +
				"(change a draft with af board settings)")
		}
		sess, err := db.GetSession(ctx, id)
		if err != nil {
			return fmt.Errorf("board run: session %s: %w", id, err)
		}
		if err := checkModels(sess); err != nil {
			return err
		}
		if sess.Draft {
			by := "person (af board run)"
			if *startedBy != "" {
				by = runBy(*startedBy)
			}
			if err := board.RunDraft(ctx, db, id, by, store.Actor{Agent: "af board run"}); err != nil {
				return fmt.Errorf("board run: %w", err)
			}
			fmt.Fprintf(out, "draft %s run by %s\n", id, by)
		}
		if !sess.EndedAt.IsZero() {
			// An ended session runs its next follow-on goal (af board goal);
			// the runner starts it.
			goals, err := db.SessionGoals(ctx, id)
			if err != nil {
				return fmt.Errorf("board run: session %s: %w", id, err)
			}
			next := 0
			for _, g := range goals {
				if g.State == store.GoalReady {
					next = g.N
					break
				}
			}
			if next == 0 {
				return fmt.Errorf("board run: session %s has ended (outcome %s) and has no goal ready to run; add one with af board goal %s \"...\"",
					id, sess.Outcome, id)
			}
			by := "person (af board run)"
			if *startedBy != "" {
				by = runBy(*startedBy)
			}
			g, err := db.StartNextGoal(ctx, id, by, store.Actor{Agent: "af board run"})
			if err != nil {
				return fmt.Errorf("board run: %w", err)
			}
			fmt.Fprintf(out, "goal %d of session %s run by %s\n", g.N, id, by)
		}
	default:
		// Creating a session from flags is for a person at a shell: a job af
		// serve starts runs a session that exists, by its id.
		direct, ok := db.(*store.DB)
		if !ok {
			return errors.New("board run: a job started by af serve runs a session by its id")
		}
		sess, err := createBoardSession(ctx, direct, *goal, *from, *group, *label, *startedBy, false, bf)
		if err != nil {
			return err
		}
		id = sess.ID
		fmt.Fprintf(out, "session: %s\n", id)
	}
	if *detach {
		var pid int
		var logPath string
		l, err := runnerLauncher(*dbPath)
		if err == nil {
			pid, logPath, err = l.Launch(id)
		}
		if err != nil {
			db.FinishSession(context.WithoutCancel(ctx), id, board.OutcomeError, "could not start the runner: "+err.Error(), store.Actor{Agent: "af board run"})
			return fmt.Errorf("board run: start the runner of %s: %w", id, err)
		}
		launched, _ := json.Marshal(map[string]any{"pid": pid, "log": logPath})
		db.AppendEvent(ctx, store.Event{SessionID: id, Agent: "af board run", Type: board.EventRunnerLaunched, DataJSON: string(launched)})
		fmt.Fprintf(out, "session: %s\nrunner: started in the background (pid %d)\n", id, pid)
		return nil
	}
	if *detachedLog == "" {
		return runBoardSession(ctx, db, id, baseURL, key, *startedBy, resuming, *quiet, out)
	}
	res, err := runBoard(ctx, db, id, baseURL, key, *startedBy, resuming, out)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "session:  %s\noutcome:  %s\n", res.SessionID, res.Outcome)
	if removeLog && res.Outcome != board.OutcomeError {
		// Nothing in it the database does not hold. Only a runner log in the
		// database's logs folder is ever removed.
		if err := board.RemoveRunnerLog(*dbPath, *detachedLog); err != nil {
			fmt.Fprintf(out, "log kept: %v\n", err)
		}
	}
	return nil
}

// createBoardSession creates the session for "af board run": a new one, or
// a root fork of --from with the changed flags as its axes.
func createBoardSession(ctx context.Context, db *store.DB, goal, from, group, label, startedBy string, draft bool, bf *boardFlags) (store.Session, error) {
	actor := store.Actor{Agent: "cli"}
	links := store.Session{StartedBy: startedBy, Draft: draft}
	base := board.Defaults()
	var parent store.Session
	if from != "" {
		var err error
		if parent, err = db.GetSession(ctx, from); err != nil {
			return store.Session{}, fmt.Errorf("board run: --from %s: %w", from, err)
		}
		if base, err = board.ParseConfig(parent.ConfigJSON); err != nil {
			return store.Session{}, fmt.Errorf("board run: --from %s: %w", from, err)
		}
		if goal == "" {
			goal = parent.Goal
		}
		links.ParentSessionID = parent.ID
	}
	cfg, err := bf.apply(base)
	if err != nil {
		return store.Session{}, fmt.Errorf("board run: %w", err)
	}
	// Success criteria are checked by a reviewer unless someone chose
	// (--decider, or review in the brief file); a fork keeps its parent's.
	if from == "" && !bf.isSet("decider") && bf.briefReview == nil {
		cfg = board.DefaultReview(cfg)
	}
	if strings.TrimSpace(goal) == "" || (from != "" && goal == parent.Goal && bf.briefGoal != "") {
		if bf.briefGoal != "" {
			goal = bf.briefGoal
		}
	}
	if strings.TrimSpace(goal) == "" {
		return store.Session{}, errors.New("board run: --goal is required (or a goal in --brief, or --session, or --from)")
	}
	axes := board.Diff(base, cfg)
	if from != "" && goal != parent.Goal {
		axes["goal"] = goal
	}
	if from == "" {
		// A new session's axes are what it set away from the defaults.
		defaults, _ := bf.defaultsFor(cfg)
		axes = board.Diff(defaults, cfg)
	}
	if len(axes) > 0 {
		b, _ := json.Marshal(axes)
		links.AxesJSON = string(b)
	}
	links.BriefSetBy = "af board run"
	if startedBy != "" {
		links.BriefSetBy += " (" + startedBy + ")"
	}
	// Group: as given; for a fork without one, the parent's group, or a new
	// group holding both.
	switch {
	case group == "new":
		group = ""
		links.GroupID = newGroupID()
	case group != "":
		links.GroupID = group
	case from != "" && parent.GroupID != "":
		links.GroupID = parent.GroupID
	case from != "":
		links.GroupID = newGroupID()
	}
	if links.GroupID != "" {
		if _, err := db.GetGroup(ctx, links.GroupID); errors.Is(err, store.ErrNotFound) {
			spec, _ := json.Marshal(map[string]any{"kind": "board", "goal": goal, "from_session": from})
			if err := db.CreateGroup(ctx, store.Group{ID: links.GroupID, CreatedAt: time.Now(), Label: label, SpecJSON: string(spec)}); err != nil {
				return store.Session{}, fmt.Errorf("board run: create group: %w", err)
			}
		} else if err != nil {
			return store.Session{}, err
		}
		if from != "" && parent.GroupID == "" {
			if err := db.SetSessionGroup(ctx, parent.ID, links.GroupID, actor); err != nil {
				return store.Session{}, fmt.Errorf("board run: put %s in group: %w", parent.ID, err)
			}
		}
	}
	return board.CreateSession(ctx, db, goal, cfg, links, actor)
}

// defaultsFor is the default configuration with cfg's root and the
// environment's model, the baseline a new session's axes are measured from.
func (bf *boardFlags) defaultsFor(cfg board.Config) (board.Config, error) {
	d := board.Defaults()
	d.Root = cfg.Root
	return d.WithModels(os.Getenv("AF_MODEL")).Normalize()
}

func newGroupID() string { return "G" + time.Now().UTC().Format("20060102-150405.000000") }

// checkModels refuses a session with a role that would call a model and has
// none: neither its own nor AF_MODEL, the endpoint's default. A configuration
// that cannot be read is left to what reads it next.
func checkModels(sess store.Session) error {
	cfg, err := board.ParseConfig(sess.ConfigJSON)
	if err != nil {
		return nil
	}
	if none := cfg.NoModel(os.Getenv("AF_MODEL")); len(none) > 0 {
		return fmt.Errorf("board run: no model is set for %s of session %s, and there is no default model: set AF_MODEL", board.RolesText(none), sess.ID)
	}
	return nil
}

// boardFactory builds agent runs against the endpoint in the environment. A
// role without a model of its own runs on AF_MODEL, the endpoint's default.
func boardFactory(root *tools.Root, baseURL, key string) board.Factory {
	return func(role string, rc board.RoleConfig) (board.AgentSpec, error) {
		model := rc.ModelOr(os.Getenv("AF_MODEL"))
		if model == "" {
			return board.AgentSpec{}, fmt.Errorf("no model is set for the %s, and there is no default model: set AF_MODEL", role)
		}
		pc := providerConfig(baseURL, key, model)
		served := watchServed(&pc)
		prov, err := llm.NewProvider(pc)
		if err != nil {
			return board.AgentSpec{}, err
		}
		pol, err := policy.ByName(rc.Policy, policy.Options{MaskKeep: rc.MaskKeep})
		if err != nil {
			return board.AgentSpec{}, err
		}
		ts, err := board.FileTools(root, rc.Tools)
		if err != nil {
			return board.AgentSpec{}, err
		}
		return board.AgentSpec{Provider: prov, Model: model, Endpoint: baseURL, Policy: pol, Tools: ts, Served: served.Served,
			ToolsIn: func(folder string) ([]tool.CoreTool, func(), error) {
				sub, err := root.Sub(folder)
				if err != nil {
					return nil, nil, err
				}
				ts, err := board.FileTools(sub, rc.Tools)
				if err != nil {
					sub.Close()
					return nil, nil, err
				}
				return ts, func() { sub.Close() }, nil
			},
			Extra: map[string]any{"root": root.Dir(), "base_url": redactURL(baseURL)}}, nil
	}
}

// runBoardSession runs one stored session against the environment's
// endpoint and prints the outcome.
func runBoardSession(ctx context.Context, db store.JobStore, id, baseURL, key, startedBy string, resume, quiet bool, out io.Writer) error {
	var log io.Writer
	if !quiet {
		log = out
	}
	res, err := runBoard(ctx, db, id, baseURL, key, startedBy, resume, log)
	if err != nil {
		return err
	}
	if res.Answer != "" {
		fmt.Fprintf(out, "\n%s\n\n", strings.TrimSpace(res.Answer))
	} else if g, err := db.CurrentGoal(ctx, id); err == nil && g.ReportVersion > 0 {
		fmt.Fprintf(out, "\nno final answer; the planner's report (version %d):\n\n%s\n\n", g.ReportVersion, g.Report)
	}
	fmt.Fprintf(out, "session:  %s\n", res.SessionID)
	fmt.Fprintf(out, "outcome:  %s (%s)\n", res.Outcome, res.Detail)
	fmt.Fprintf(out, "planner wakes: %d   worker runs: %d   work calls (workers and reviewer): %d   planner calls: %d", res.PlannerWakes, res.WorkerRuns, res.ModelCalls, res.PlannerCalls)
	if res.ClosingCalls > 0 {
		fmt.Fprintf(out, "   closing turn: %d more", res.ClosingCalls)
	}
	fmt.Fprintln(out)
	return nil
}

// runBoard runs a session with progress lines going to log (nil discards).
// startedBy ("" for the session's own) is recorded on every agent run.
// With resume it takes over a parked session whose runner is gone.
func runBoard(ctx context.Context, db store.JobStore, id, baseURL, key, startedBy string, resume bool, log io.Writer) (board.Result, error) {
	sess, err := db.GetSession(ctx, id)
	if err != nil {
		return board.Result{}, fmt.Errorf("board run: session %s: %w", id, err)
	}
	cfg, err := board.ParseConfig(sess.ConfigJSON)
	if err != nil {
		return board.Result{}, err
	}
	root, err := tools.NewRoot(cfg.Root, tools.Limits{})
	if err != nil {
		return board.Result{}, fmt.Errorf("board run: root: %w", err)
	}
	defer root.Close()
	r := &board.Runner{DB: db, Factory: boardFactory(root, baseURL, key), Log: log, StartedBy: startedBy, Facts: board.FactsFromEnv(), Ceiling: board.CeilingFromEnv(), MaxInput: board.MaxInputFromEnv(), NoBox: noBox(db)}
	if resume {
		return r.Resume(ctx, id)
	}
	return r.Run(ctx, id)
}

func cmdBoardStop(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board stop", flag.ContinueOnError)
	wait := fs.Duration("wait", 15*time.Second, "how long to wait for the runner to end the session")
	force := fs.Bool("force", false, "if the runner has not ended it after --wait, end it here (for a runner that is gone); claimed tasks are released")
	reason := fs.String("reason", "", "why, recorded with the request")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("board stop: give a session id")
	}
	if *wait < 0 {
		return errors.New("board stop: --wait must not be negative")
	}
	w := *wait
	if w == 0 {
		w = -1 // StopSession reads 0 as its default; 0 here means do not wait
	}
	res, err := board.StopSession(ctx, db, id, board.StopOptions{Reason: clip(strings.TrimSpace(*reason), 500),
		Actor: store.Actor{Agent: "af board stop"}, Wait: w, Force: *force})
	if err != nil {
		return fmt.Errorf("board stop: %s: %w", id, err)
	}
	switch {
	case res.Already:
		fmt.Fprintf(out, "session %s had already ended (%s)\n", id, res.Outcome)
	case res.Stalled:
		fmt.Fprintf(out, "session %s had a runner that stopped responding; ended as %s; %d claimed task(s) released\n", id, res.Outcome, res.Released)
	case res.Forced:
		fmt.Fprintf(out, "session %s ended by force as %s; %d claimed task(s) released\n", id, res.Outcome, res.Released)
	case res.Ended && !res.Requested:
		fmt.Fprintf(out, "session %s had no runner; ended as %s\n", id, res.Outcome)
	case res.Ended:
		fmt.Fprintf(out, "session %s stopped (%s)\n", id, res.Outcome)
	default:
		fmt.Fprintf(out, "stop requested for session %s; its runner has not ended it yet. If the runner is gone, run: af board stop %s --force\n", id, id)
	}
	return nil
}

// settingsFor is the settings file to read prices from: the one named, the
// one beside the database (as the container has it), or the user's.
func settingsFor(ctx context.Context, db *store.DB, named string) string {
	if named != "" {
		return named
	}
	if p, err := db.Path(ctx); err == nil {
		p = filepath.Join(filepath.Dir(p), "settings.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	p, _ := serve.DefaultSettingsPath()
	return p
}

func cmdBoardShow(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board show", flag.ContinueOnError)
	events := fs.Int("events", 30, "event log lines to show (the tail)")
	settings := fs.String("settings", "", "the viewer's settings file, for the models' prices (default: settings.json beside the database, else the user's)")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("board show: give a session id")
	}
	st, err := board.LoadStatus(ctx, db, id, *events)
	if err != nil {
		return fmt.Errorf("board show: %s: %w", id, err)
	}
	b, err := db.GetBoard(ctx, id)
	if err != nil {
		return err
	}
	s := st.Session
	fmt.Fprintf(out, "session:  %s\n", s.ID)
	fmt.Fprintf(out, "goal:     %s\n", clip(s.Goal, 300))
	state := "running"
	switch {
	case !st.Running():
		state = fmt.Sprintf("ended %s, outcome %s", s.EndedAt.Local().Format(time.DateTime), s.Outcome)
	case !st.Started:
		state = "created, not yet picked up by a runner"
	}
	fmt.Fprintf(out, "state:    %s (started %s)\n", state, s.StartedAt.Local().Format(time.DateTime))
	if sd := st.Seed; sd != nil {
		fmt.Fprintf(out, "seeded from %s at event %d: %d findings, %d tasks carried\n", sd.Source, sd.SourceSeq, sd.Findings, sd.Tasks)
	}
	if len(st.Goals) > 1 {
		fmt.Fprint(out, board.FormatGoals(st.Goals))
		if r := st.Ready(); len(r) > 0 && !st.Running() {
			fmt.Fprintf(out, "goal %d is ready: af board run %s runs it\n", r[0].N, s.ID)
		}
	}
	if s.StartedBy != "" {
		fmt.Fprintf(out, "started by: %s\n", s.StartedBy)
	}
	if cfg, err := board.ParseConfig(s.ConfigJSON); err == nil {
		fmt.Fprintf(out, "config:   decomposition=%s workers=%d workers-add-tasks=%v wake=%s", cfg.Decomposition, cfg.Workers, cfg.WorkersMayAddTasks, cfg.WakeRule)
		if cfg.WakeRule == board.WakeEveryN {
			fmt.Fprintf(out, "(%d)", cfg.WakeEvery)
		}
		fmt.Fprintf(out, " decider=%s visibility planner=%s worker=%s\n", cfg.GoalDecider, cfg.PlannerVisibility, cfg.WorkerVisibility)
		fmt.Fprintf(out, "models:   planner=%s/%s worker=%s/%s reviewer=%s/%s\n", cfg.Planner.Model, cfg.Planner.Policy,
			cfg.Worker.Model, cfg.Worker.Policy, cfg.Reviewer.Model, cfg.Reviewer.Policy)
	}
	if st.Work != nil {
		goal := ""
		if len(st.Goals) > 1 {
			goal = fmt.Sprintf("goal %d, ", st.Work.Goal)
		}
		fmt.Fprintf(out, "calls:    %s%s\n", goal, st.Work.Line())
	}
	if used, err := db.SessionsUsage(ctx, []string{id}); err == nil && len(used[id]) > 0 {
		line, err := serve.SessionCostLine(settingsFor(ctx, db, *settings), os.Getenv, used[id])
		if err != nil {
			line = "unknown: " + err.Error()
		}
		if strings.HasPrefix(line, "$") {
			line = "about " + line
		}
		fmt.Fprintf(out, "cost:     %s\n", line)
	}
	if n, err := db.SessionRefusals(ctx); err == nil {
		fmt.Fprintf(out, "refused:  %d\n", n[id])
	}
	pages, err := db.WebFetches(ctx, id, *events)
	if err != nil {
		return err
	}
	if u, err := db.SessionWeb(ctx, id); err != nil {
		return err
	} else if u.Any() {
		fmt.Fprintf(out, "websites: %s\n", cmp.Or(strings.Join(u.Sites, ", "), "none listed"))
		for _, a := range u.Approved {
			fmt.Fprintf(out, "allowed:  %s (%s, answered by %s)\n", a.Site, a.Decision, a.By)
		}
		for _, c := range u.Closed {
			fmt.Fprintf(out, "closed:   %s, after %d failures in a row since %s; open it again with af board reopen-site %s %s\n", c.Host, c.Failures, c.Since.Local().Format(time.DateTime), id, c.Host)
		}
		fmt.Fprintf(out, "pages:    %d fetched, %d refused, %d failed; %d of at most %d used\n", u.Fetched, u.Refused, u.Failed, u.Sent, u.Max)
		if n := u.Names; n.Sent+n.Refused > 0 {
			fmt.Fprintf(out, "names:    %d found, %d do not exist, %d refused, %d failed; %d of at most %d looked up\n", n.Found, n.Missing, n.Refused, n.Failed, n.Sent, n.Max)
		}
		if n := u.Hosts; n.Answered+n.Refused+n.Failed > 0 {
			fmt.Fprintf(out, "hosts:    %d answered, %d refused, %d failed; %d page fetches of those above\n", n.Answered, n.Refused, n.Failed, n.Fetches)
		}
		if n := u.Commands; n.Any() {
			fmt.Fprintf(out, "connects: commands made %d connections, %d refused, %d failed; %d of at most %d used; %.1f of at most %d MB down, %.1f MB up\n",
				n.Made, n.Refused, n.Failed, n.Sent, n.Max, float64(n.Down)/1e6, n.MaxDownload, float64(n.Up)/1e6)
		}
	}
	conns, err := db.WebConnections(ctx, id, *events)
	if err != nil {
		return err
	}
	cmds, err := db.Commands(ctx, id, *events)
	if err != nil {
		return err
	}
	if u, err := db.SessionCommands(ctx, id); err != nil {
		return err
	} else if u.Any() {
		fmt.Fprintf(out, "commands: %d ended with 0, %d with another code, %d timed out, %d refused, %d failed; %d of at most %d used\n",
			u.OK, u.Nonzero, u.TimedOut, u.Refused, u.Failed, u.Sent, u.Max)
	}
	if s.GroupID != "" || s.ParentSessionID != "" || s.AxesJSON != "{}" {
		fmt.Fprintf(out, "fork:     group=%s parent=%s axes=%s\n", s.GroupID, s.ParentSessionID, s.AxesJSON)
	}
	if br, err := board.LoadBrief(ctx, db, s); err == nil {
		if !br.Recorded {
			fmt.Fprintln(out, "brief:    none recorded (this session is from before briefs; its goal is above)")
		} else {
			if len(br.SuccessCriteria) == 0 {
				fmt.Fprintln(out, "success:  no criteria given")
			}
			for i, c := range br.SuccessCriteria {
				fmt.Fprintf(out, "success %d: %s\n", i+1, clip(c, 200))
			}
			if e := br.Escalation; e != nil {
				if len(e.Kinds) == 0 {
					fmt.Fprintln(out, "comes back to the person: nothing")
				} else {
					fmt.Fprintf(out, "comes back to the person: %s (a question waits %s)\n", strings.Join(e.Kinds, ", "), time.Duration(e.DecisionWait))
				}
			}
		}
	}

	c := st.Tasks
	fmt.Fprintf(out, "\ntasks (%d: %d open, %d claimed, %d done, %d failed, %d dropped):\n", c.Total(), c.Open, c.Claimed, c.Done, c.Failed, c.Dropped)
	children := map[string][]store.Task{}
	known := map[string]bool{}
	for _, t := range b.Tasks {
		known[t.ID] = true
	}
	var roots []store.Task
	for _, t := range b.Tasks {
		if t.ParentTaskID != "" && known[t.ParentTaskID] {
			children[t.ParentTaskID] = append(children[t.ParentTaskID], t)
		} else {
			roots = append(roots, t)
		}
	}
	findingsOf := map[string][]store.Finding{}
	var loose []store.Finding
	for _, f := range b.Findings {
		if f.TaskID != "" && known[f.TaskID] {
			findingsOf[f.TaskID] = append(findingsOf[f.TaskID], f)
		} else {
			loose = append(loose, f)
		}
	}
	seen := map[string]bool{}
	var walk func(t store.Task, depth int)
	walk = func(t store.Task, depth int) {
		if seen[t.ID] {
			return
		}
		seen[t.ID] = true
		pad := "  " + strings.Repeat("    ", depth)
		owner := t.ClaimedBy
		if owner == "" {
			owner = "-"
		}
		fmt.Fprintf(out, "%s%-4s %-8s %-9s %s\n", pad, t.ID, t.Status, owner, clip(t.Title, 100))
		var share []string
		if t.CallsAllocated > 0 {
			share = append(share, fmt.Sprintf("used %d of %d calls", t.CallsUsed, t.CallsAllocated))
		}
		if t.Scope != "" {
			share = append(share, "scope "+clip(t.Scope, 200))
		}
		if len(share) > 0 {
			fmt.Fprintf(out, "%s     %s\n", pad, strings.Join(share, ", "))
		}
		if t.Result != "" {
			fmt.Fprintf(out, "%s     result: %s\n", pad, clip(t.Result, 200))
		}
		for _, f := range findingsOf[t.ID] {
			fmt.Fprintf(out, "%s     %s %s: %s\n", pad, f.ID, f.Author, clip(f.Text, 200))
		}
		for _, ch := range children[t.ID] {
			walk(ch, depth+1)
		}
	}
	for _, t := range roots {
		walk(t, 0)
	}
	if len(loose) > 0 {
		fmt.Fprintln(out, "\nfindings not attached to a task:")
		for _, f := range loose {
			fmt.Fprintf(out, "  %s %s: %s\n", f.ID, f.Author, clip(f.Text, 200))
		}
	}

	if len(st.Decisions) > 0 {
		fmt.Fprintf(out, "\ndecisions put to the person (%d):\n", len(st.Decisions))
		for _, d := range st.Decisions {
			about := ""
			if d.TaskID != "" {
				about = " about " + d.TaskID
			}
			if d.Site() == "" {
				fmt.Fprintf(out, "  %s %s, asked by %s%s: %s\n", d.ID, board.DecisionState(d), d.AskedBy, about, clip(d.Question, 200))
			} else {
				fmt.Fprintf(out, "  %s %s, asked by %s%s\n     site: %s\n", d.ID, board.DecisionState(d), d.AskedBy, about, d.Site())
				for _, x := range [][2]string{{"why", d.Why}, {"evidence", d.Evidence}, {"reason", d.SiteReason()}} {
					if x[1] != "" {
						fmt.Fprintf(out, "     %s: %s\n", x[0], clip(x[1], store.MaxSiteEvidence))
					}
				}
				for i, n := range d.Needs {
					mark := ""
					if i >= len(d.Needs)-d.NewNeeds() {
						mark = " (new since the answer)"
					}
					fmt.Fprintf(out, "     also needed by %s%s: %s; evidence: %s\n", cmp.Or(n.TaskID, n.Agent), mark, n.Why, n.Evidence)
				}
				for _, a := range d.Answers[:max(len(d.Answers)-1, 0)] {
					fmt.Fprintf(out, "     answered before: %s, by %s at %s%s\n", a.Answer, a.By, a.At.Local().Format(time.DateTime), map[bool]string{false: ", saying: " + a.Note}[a.Note == ""])
				}
			}
			fmt.Fprintf(out, "     options: %s (default %s)\n", strings.Join(d.Options, " | "), d.Default)
			if d.Resolved() {
				fmt.Fprintf(out, "     answer: %s%s\n", d.Answer, map[bool]string{true: "", false: " (the default)"}[d.Status == store.DecisionAnswered])
				if d.Note != "" {
					fmt.Fprintf(out, "     the person said: %s\n", clip(d.Note, 200))
				}
			}
			if d.Status == store.DecisionPending {
				fmt.Fprintf(out, "     answer it: af board decide %s %s --answer %q\n", s.ID, d.ID, d.Default)
			}
		}
	}
	if dirs, err := db.SessionDirections(ctx, s.ID); err == nil && len(dirs) > 0 {
		fmt.Fprintf(out, "\ndirections from the person (%d):\n", len(dirs))
		for _, d := range dirs {
			fmt.Fprintf(out, "  %s for %s, from %s [%s]: %s\n", d.ID, board.DirectionFor(d), d.By, board.DirectionState(d), clip(d.Text, 200))
			if d.Result != "" {
				fmt.Fprintf(out, "     done: %s\n", d.Result)
			}
		}
	}
	if as, err := db.Assessments(ctx, store.AssessmentQuery{SessionID: s.ID}); err == nil && len(as) > 0 {
		fmt.Fprintln(out, "\nreviewer's checks of the success criteria (a check, not a score):")
		for _, a := range as {
			if a.AuthorKind == store.AuthorReviewer {
				fmt.Fprintf(out, "  %s: %s (%s)\n", a.Label, clip(a.Body, 200), a.Author)
			}
		}
	}
	if len(pages) > 0 {
		fmt.Fprintf(out, "\nweb pages asked for (last %d):\n", len(pages))
		for _, f := range pages {
			what := fmt.Sprintf("%d %s, %d bytes", f.Status, f.Type, f.Bytes)
			switch {
			case f.Refused != "":
				what = "refused: " + clip(f.Refused, 200)
			case f.Failed != "":
				what = "failed: " + clip(f.Failed, 200)
			}
			fmt.Fprintf(out, "  %s %s %s %s [%s]\n", f.At.Local().Format(time.TimeOnly), f.Agent, cmp.Or(f.TaskID, "-"), clip(cmp.Or(f.FinalURL, f.URL), 200), what)
		}
	}
	if len(conns) > 0 {
		fmt.Fprintf(out, "\nconnections made by commands (last %d):\n", len(conns))
		for _, c := range conns {
			what := "made"
			switch {
			case c.Refused != "":
				what = "refused: " + clip(c.Refused, 200)
			case c.Failed != "":
				what = "failed: " + clip(c.Failed, 200)
			}
			fmt.Fprintf(out, "  %s %s %s %s:%s [%s; %d bytes up, %d down, %.1f s]\n", c.At.Local().Format(time.TimeOnly), c.Agent, cmp.Or(c.TaskID, "-"),
				clip(cmp.Or(c.Host, "-"), 200), cmp.Or(c.Port, "-"), what, c.Up, c.Down, float64(c.MS)/1000)
		}
	}
	if len(cmds) > 0 {
		fmt.Fprintf(out, "\ncommands run in the box (last %d):\n", len(cmds))
		for _, c := range cmds {
			what := fmt.Sprintf("exit %d, %.1f s, %d bytes of output", c.ExitCode, float64(c.MS)/1000, c.Bytes)
			switch {
			case c.Refused != "":
				what = "refused: " + clip(c.Refused, 200)
			case c.Failed != "":
				what = "failed: " + clip(c.Failed, 200)
			case c.TimedOut:
				what = "timed out, " + what
			}
			fmt.Fprintf(out, "  %s %s %s %s %s [%s]\n", c.At.Local().Format(time.TimeOnly), c.ID, c.Agent, cmp.Or(c.TaskID, "-"), clip(c.Command, 200), what)
		}
	}
	fmt.Fprintf(out, "\nruns (%d):\n", len(st.Runs))
	closing, err := board.ClosingRuns(ctx, db, s.ID)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, r := range st.Runs {
		reason := r.TerminalReason
		if r.EndedAt.IsZero() {
			reason = "(running)"
		}
		role := r.AgentRole
		if closing[r.ID] {
			role += " (closing)"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\tcalls %d\n", r.ID, role, r.AgentName, reason, r.Calls)
	}
	tw.Flush()
	fmt.Fprintf(out, "\nevents (last %d):\n", len(st.Tail))
	for _, e := range st.Tail {
		fmt.Fprintf(out, "  %s\n", board.FormatEvent(e))
	}
	if st.Answer != "" {
		fmt.Fprintf(out, "\nfinal answer:\n%s\n", st.Answer)
	}
	if rep := board.FormatLivingReport(st.Goals); rep != "" {
		fmt.Fprintf(out, "\n%s", rep)
	}
	return nil
}

func cmdBoardList(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("board list", flag.ContinueOnError)
	limit := fs.Int("limit", 50, "sessions to list")
	db, err := openDB(fs, args)
	if err != nil {
		return err
	}
	defer db.Close()
	list, total, err := db.ListSessions(ctx, *limit, 0)
	if err != nil {
		return err
	}
	if total == 0 {
		fmt.Fprintln(out, "no sessions")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tSTARTED\tOUTCOME\tTASKS done/all\tFINDINGS\tRUNS\tGROUP\tGOAL")
	for _, s := range list {
		outcome := s.Outcome
		if outcome == "" {
			outcome = "(running)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%d\t%d\t%s\t%s\n", s.ID, s.StartedAt.Local().Format(time.DateTime), outcome,
			s.Tasks.Done, s.Tasks.Total(), s.Findings, s.Runs, s.GroupID, clip(s.Goal, 60))
	}
	tw.Flush()
	if total > len(list) {
		fmt.Fprintf(out, "(%d of %d sessions shown)\n", len(list), total)
	}
	running, err := db.RunningSessions(ctx)
	if err != nil {
		return err
	}
	if len(running) == 0 {
		return nil
	}
	fmt.Fprintf(out, "\nstill running (%d):\n", len(running))
	tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tSTARTED\tRUNNER\tLAST EVENT\tSTOP\tGOAL")
	for _, s := range running {
		runner := "none yet"
		if s.Started {
			runner = fmt.Sprintf("pid %d", s.RunnerPID)
		}
		if board.Stalled(s.StopState, time.Now(), 0) {
			runner += ", STALLED: runner not responding"
		}
		last := "-"
		if !s.LastEventAt.IsZero() {
			last = time.Since(s.LastEventAt).Round(time.Second).String() + " ago"
		}
		stop := "-"
		if s.Requested {
			stop = "requested"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.StartedAt.Local().Format(time.DateTime), runner, last, stop, clip(s.Goal, 50))
	}
	tw.Flush()
	fmt.Fprintln(out, "stop one with: af board stop SESSION (a stalled one is ended at once, as error; add --force if a runner never answers)")
	return nil
}

// readBriefFile reads a JSON brief (board.BriefInput) from path.
func readBriefFile(path string) (board.BriefInput, error) {
	f, err := os.Open(path)
	if err != nil {
		return board.BriefInput{}, fmt.Errorf("--brief: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, store.MaxBriefJSON+1))
	if err != nil {
		return board.BriefInput{}, fmt.Errorf("--brief: %w", err)
	}
	in, err := board.ParseBriefInput(data)
	if err != nil {
		return in, fmt.Errorf("--brief %s: %w", path, err)
	}
	return in, nil
}

// cmdBoardDecide answers a decision the team put to the person. The answer
// must be one of the decision's options; the task it paused is resumed (or,
// for a failed task left failed, marked failed) at once, and the session's
// runner acts on it at its next check.
func cmdBoardDecide(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	did, rest := splitPositional(rest)
	fs := flag.NewFlagSet("board decide", flag.ContinueOnError)
	answer := fs.String("answer", "", "the chosen option, exactly as listed")
	note := fs.String("note", "", "optional words to go with the answer, shown to the agent that resumes")
	by := fs.String("by", "person (af board decide)", "who is answering, recorded with the answer")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || did == "" {
		return errors.New("board decide: give a session id and a decision id, e.g. af board decide S20261223-101500.123456 D1 --answer \"api.log\"")
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("board decide: unexpected argument %q", fs.Arg(0))
	}
	if strings.TrimSpace(*answer) == "" {
		d, err := db.GetDecision(ctx, id, did)
		if err != nil {
			return fmt.Errorf("board decide: %w", err)
		}
		return fmt.Errorf("board decide: give --answer, one of: %s", strings.Join(d.Options, " | "))
	}
	d, err := db.AnswerDecision(ctx, id, did, *answer, *note, *by, store.Actor{Agent: "af board decide"})
	if err != nil {
		return fmt.Errorf("board decide: %s %s: %w", id, did, err)
	}
	fmt.Fprintf(out, "decision %s of session %s answered: %s (by %s)\n", d.ID, id, d.Answer, d.AnsweredBy)
	if d.Changed() {
		fmt.Fprintf(out, "their answer before was %s\n", d.Answers[len(d.Answers)-2].Answer)
	} else if d.Late() {
		fmt.Fprintf(out, "a late answer: nobody answered in time, so its default %q had applied first\n", d.Default)
	}
	if d.TaskID != "" {
		if t, err := db.GetTask(ctx, id, d.TaskID); err == nil {
			fmt.Fprintf(out, "task %s is now %s\n", t.ID, t.Status)
		}
	}
	return nil
}

// cmdBoardSeen records that the person has seen the entries of a request for a
// website that came after their answer: all of them, or the first so many.
func cmdBoardSeen(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	did, rest := splitPositional(rest)
	fs := flag.NewFlagSet("board seen", flag.ContinueOnError)
	n := fs.Int("entries", 0, "how many of its entries, from the first (0: all it has)")
	by := fs.String("by", "person (af board seen)", "who has seen them, recorded with the event")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || did == "" || fs.NArg() > 0 {
		return errors.New("board seen: give a session id and a decision id, e.g. af board seen S20261223-101500.123456 D1")
	}
	d, err := db.GetDecision(ctx, id, did)
	if err != nil {
		return fmt.Errorf("board seen: %w", err)
	}
	if len(d.Needs) == 0 {
		return fmt.Errorf("board seen: %s has no entries: no other task has asked for the same", did)
	}
	if *n == 0 {
		*n = len(d.Needs)
	}
	if d, err = db.SeeSiteNeeds(ctx, id, did, *n, *by, store.Actor{Agent: "af board seen"}); err != nil {
		return fmt.Errorf("board seen: %s %s: %w", id, did, err)
	}
	fmt.Fprintf(out, "%s of session %s: %d of its %d entries are new since the answer\n", did, id, d.NewNeeds(), len(d.Needs))
	return nil
}

// cmdBoardReopenSite opens a host that was closed to a session for failing.
func cmdBoardReopenSite(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	host, rest := splitPositional(rest)
	fs := flag.NewFlagSet("board reopen-site", flag.ContinueOnError)
	by := fs.String("by", "person (af board reopen-site)", "who opens it, recorded with the event")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || host == "" || fs.NArg() > 0 {
		return errors.New("board reopen-site: give a session id and a host, e.g. af board reopen-site S20261223-101500.123456 example.org")
	}
	if err := db.ReopenSite(ctx, id, host, *by, store.Actor{Agent: "af board reopen-site"}); err != nil {
		return fmt.Errorf("board reopen-site: %s %s: %w", id, host, err)
	}
	fmt.Fprintf(out, "%s is open again in session %s\n", host, id)
	return nil
}

// cmdBoardDirect records a direction from the person to a running session:
// text for the session, the planner or one task, with at most one action
// (replan, cancel, reopen) applied through the board's own rules.
func cmdBoardDirect(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board direct", flag.ContinueOnError)
	text := fs.String("text", "", "the direction, in plain words")
	task := fs.String("task", "", "the task it is for (its worker sees it when it next takes the task)")
	to := fs.String("to", "", "who it is for when no task is named: session (default) or planner")
	action := fs.String("action", "", "optional: replan (wake the planner for it), cancel (drop --task), reopen (reopen the failed --task)")
	by := fs.String("by", "person (af board direct)", "who is giving it, recorded with it")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		return errors.New("board direct: give a session id, e.g. af board direct S20261223-101500.123456 --text \"focus on api.log\" --action replan")
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("board direct: unexpected argument %q", fs.Arg(0))
	}
	d, err := db.PostDirection(ctx, store.Direction{SessionID: id, TaskID: *task, To: *to, Text: *text, Action: *action, By: *by},
		store.Actor{Agent: "af board direct"})
	if err != nil {
		return fmt.Errorf("board direct: %w", err)
	}
	fmt.Fprintf(out, "direction %s for %s recorded (by %s)\n", d.ID, board.DirectionFor(d), d.By)
	if d.Result != "" {
		fmt.Fprintf(out, "done: %s\n", d.Result)
	}
	if d.Action == store.DirectionReplan {
		fmt.Fprintln(out, "the planner will be woken for it")
	}
	return nil
}
