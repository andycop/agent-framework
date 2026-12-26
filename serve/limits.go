package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Limits on what the viewer may start, held by the server whatever the page
// (or a script in it) asks. A click in the page is not a control: a script
// in the page can click, or call the same routes, so every limit here is
// enforced on the server, on every start (the page's own New run and fork
// forms, af.write.* and chat alike):
//
//   - one job at a time (the launcher);
//   - at most maxRunningSessions board sessions running in the database;
//   - at most maxStartsPerHour and maxStartsTotal starts per process, reset
//     only by restarting af serve;
//   - a per-process budget of model calls: each start reserves an upper
//     bound of the calls it may make (reserve.go), and when the job has
//     ended the reservation is settled against the calls the database
//     recorded, never more than was reserved. A chat reserves only for its
//     own turn: the sessions it prepares are drafts, and a draft reserves
//     for itself when it is run, until it has ended;
//   - a per-process budget of input tokens, kept the same way: each call is
//     reserved at the context window of the model that makes it, as the
//     person set it, else at ceilTokens. The window a start asks for counts
//     only for a session, whose runner refuses a larger call;
//   - a per-process budget in dollars, kept the same way: each call is
//     reserved at its model's price for the most it can send and ask for
//     (budget.go, prices.go);
//   - outside --setup, turns, duration, fork run counts, target and
//     window tokens and the policy tuning options are clamped down to
//     ceilings, never up;
//   - an audit record of every start, printed to af serve's terminal.
//
// Starts that say they come from an agent (af.write.*) are refused unless
// af serve was started with --agent-may-start. That header is
// self-reported: a script that omits it is treated as the person, and is
// held by the same limits. Stopping is never limited.
const (
	maxRunningSessions = 3
	maxStartsPerHour   = 20
	maxStartsTotal     = 60
	callBudget         = 3000
	tokenBudget        = 200_000_000 // input tokens per process

	// Ceilings outside --setup.
	ceilTurns    = 60
	ceilDuration = 30 * time.Minute
	ceilForkRuns = 24
	ceilTokens   = 200_000 // target and window, as run fields and fork axes

	// Caps passed to every af chat job as fixed arguments (chatCaps), in
	// setup mode too: the chat agent's turns for the message, which are what
	// it reserves for, and bounds on the drafts it may prepare. The other
	// session ceilings are checked when a draft is changed or run
	// (settingCeilings), so that what a session reserves is bounded.
	ceilChatTurns    = 20   // -chat-max-turns
	ceilSessionCalls = 300  // -max-model-calls, per board session
	ceilPlannerCalls = 200  // limits.max_planner_calls, on top of ceilSessionCalls
	ceilPlannerWakes = 30   // limits.max_planner_wakes
	ceilClosingCalls = 20   // limits.closing_calls, on top of both
	chatGoals        = 1    // -max-goals-per-turn
	ceilWebFetches   = 1000 // web.max_fetches, per board session
	// Time caps, never above af's own defaults (15m per message, and a
	// session's 1h lowered to ceilDuration).
	ceilChatTimeout = 15 * time.Minute // -chat-timeout
	ceilSessionWall = ceilDuration     // -max-wall-time
	// sessionStale: a session without an event for this long is not
	// counted as running (its runner is most likely gone).
	sessionStale = time.Hour

	// ActorHeader and AgentHeader say who asked for a start (self-reported).
	ActorHeader = "X-AF-Actor"
	AgentHeader = "X-AF-Agent"
	actorAgent  = "agent"
	actorPage   = "page"

	// AgentMayStartFlag is the af serve flag that allows starts by agents.
	AgentMayStartFlag = "--agent-may-start"

	codeLimit = "limit"
	maxAudit  = 100
)

// limits is the per-process state behind the rules above.
type limits struct {
	mu         sync.Mutex
	starts     []time.Time // starts within the last hour
	total      int
	callsLeft  int
	tokensLeft int
	pending    *reservation
	held       []sessionHold
	audit      []auditEntry // the latest maxAudit starts, oldest first

	// Money (budget.go): what is reserved or spent, what the person has
	// added in how many steps, and the requests to add more.
	usdTaken   int
	extended   int
	extensions int
	requests   []*budgetRequest
	requestSeq int
}

// reservation is what is held for the current job until it is settled.
type reservation struct {
	jobID   string
	started time.Time
	amount
	at terms // the prices it was reserved at
	// session, when set, is the one session the job runs (a draft, or a
	// follow-on goal): all of it is then held until that session has ended.
	session string
}

// sessionHold keeps a session's reservation spent until it has ended.
type sessionHold struct {
	session string
	amount
	at terms
	// since is when the job that holds it started: only the session's
	// runs started from then on are charged against it. A follow-on goal
	// runs in a session that already has runs (its earlier goals), which
	// were charged when those goals settled.
	since time.Time
	// never is set when the session was never run: only its runner, if one
	// was started, is waited for.
	never bool
}

// auditEntry records one start. StartedBy is the label passed to the job
// (startedByOf): attribution only, since the page says which it is.
type auditEntry struct {
	Time      time.Time  `json:"time"`
	Job       string     `json:"job"`
	StartedBy string     `json:"started_by"`
	Left      limitsJSON `json:"-"`
	Command   string     `json:"command"`
	Root      string     `json:"root,omitempty"`
	Endpoint  string     `json:"endpoint,omitempty"`
	Policy    string     `json:"policy,omitempty"`
	Reserved  int        `json:"reserved_calls"`
	Tokens    int        `json:"reserved_tokens"`
	USD       float64    `json:"reserved_usd"`
	DryRun    bool       `json:"dry_run,omitempty"`

	// EndpointNames names every endpoint the start uses (never a key).
	EndpointNames string `json:"endpoint_names,omitempty"`
}

// limitsJSON is what is left, for the page, af.write and a 429 body.
type limitsJSON struct {
	StartsThisHourLeft int `json:"starts_this_hour_left"`
	StartsLeft         int `json:"starts_left"`
	CallsLeft          int `json:"calls_left"`
	CallsHeld          int `json:"calls_held"`
	TokensLeft         int `json:"input_tokens_left"`
	TokensHeld         int `json:"input_tokens_held"`
	// HeldFor lists the board sessions a hold waits on: af board stop (or
	// the page's Stop) ends one and releases what is held for it.
	HeldFor            []string `json:"held_for,omitempty"`
	RunningSessions    int      `json:"running_sessions"`
	MaxRunningSessions int      `json:"max_running_sessions"`
	CeilTurns          int      `json:"ceiling_turns,omitempty"`
	CeilDuration       string   `json:"ceiling_duration,omitempty"`
	CeilForkRuns       int      `json:"ceiling_fork_runs,omitempty"`
	CeilTokens         int      `json:"ceiling_tokens,omitempty"`
	Resets             string   `json:"resets"`
	// Budget is where the money stands.
	Budget *budgetJSON `json:"budget,omitempty"`
}

// forAgent is l as an agent is shown it: its allowance, not the budget.
func (l limitsJSON) forAgent() limitsJSON {
	l.Budget, l.Resets = nil, "the hourly count rolls over each hour; the rest only when af serve restarts"
	return l
}

// maxAgentName caps the agent's name in the started-by label.
const maxAgentName = 40

// actorOf reads who a request says it comes from, and the agent's name
// reduced to ASCII letters, digits, dot, underscore and hyphen, at most
// maxAgentName characters (safe to print, and inside af's --started-by
// rules).
func actorOf(r *http.Request) (actor, agent string) {
	actor = actorPage
	if strings.EqualFold(strings.TrimSpace(r.Header.Get(ActorHeader)), actorAgent) {
		actor = actorAgent
	}
	var b strings.Builder
	for _, c := range r.Header.Get(AgentHeader) {
		if b.Len() >= maxAgentName {
			break
		}
		if c < 128 && (unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune("._-", c)) {
			b.WriteRune(c)
		}
	}
	return actor, b.String()
}

// startedByOf is the -started-by label of a start: "viewer" for the
// person's forms (and chat), "viewer:agent:NAME" for af.write.*. The page
// says which it is, so this is attribution, not a control.
func startedByOf(actor, agent string) string {
	if actor != actorAgent {
		return "viewer"
	}
	if agent == "" {
		agent = "unnamed"
	}
	return "viewer:agent:" + agent
}

// withStartedBy replaces any -started-by argument with the server's own,
// as one fixed argument at the end.
func withStartedBy(args []string, label string) []string {
	return append(withoutFlag(args, "started-by"), "-started-by="+label)
}

// argValue returns the value of -name= in args, or "".
func argValue(args []string, name string) string {
	v := ""
	for _, a := range args {
		if x, ok := strings.CutPrefix(a, "-"+name+"="); ok {
			v = x
		}
	}
	return v
}

func hasArg(args []string, flag string) bool {
	for _, a := range args {
		if a == "-"+flag {
			return true
		}
	}
	return false
}

// chatCapFlags are the af chat flags chatCaps fixes, with their ceilings.
var chatCapFlags = []struct {
	name string
	ceil int
}{{"chat-max-turns", ceilChatTurns}, {"max-model-calls", ceilSessionCalls}, {"max-goals-per-turn", chatGoals}}

// chatTimeFlags are the af chat time limits chatCaps fixes.
var chatTimeFlags = []struct {
	name string
	ceil time.Duration
}{{"chat-timeout", ceilChatTimeout}, {"max-wall-time", ceilSessionWall}}

// chatCaps replaces any chat cap arguments with one fixed -name=V each, V
// the value asked for when it is above zero and below the ceiling, else
// the ceiling (lowered, never raised), and reports what it set.
func chatCaps(args []string) ([]string, map[string]string) {
	set := map[string]string{}
	out := args
	for _, f := range chatCapFlags {
		n := f.ceil
		if v, err := strconv.Atoi(argValue(args, f.name)); err == nil && v >= 1 && v < n {
			n = v
		}
		out = append(withoutFlag(out, f.name), "-"+f.name+"="+strconv.Itoa(n))
		set[f.name] = strconv.Itoa(n)
	}
	for _, f := range chatTimeFlags {
		d := f.ceil
		if v, err := time.ParseDuration(argValue(args, f.name)); err == nil && v > 0 && v < d {
			d = v
		}
		out = append(withoutFlag(out, f.name), "-"+f.name+"="+d.String())
		set[f.name] = d.String()
	}
	return out, set
}

// withoutFlag drops every -name / --name argument, with or without =value.
func withoutFlag(args []string, name string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		bare := strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		if k, _, _ := strings.Cut(bare, "="); strings.HasPrefix(a, "-") && k == name {
			continue
		}
		out = append(out, a)
	}
	return out
}

// chatCap reads one of chatCaps' values back, or its ceiling.
func chatCap(args []string, name string, ceil int) int {
	if v, err := strconv.Atoi(argValue(args, name)); err == nil && v >= 1 && v <= ceil {
		return v
	}
	return ceil
}

// endpointOf names the addresses a job will call, without credentials,
// path or query: the -base-url= values, or AF_BASE_URL from its
// environment, plus each named endpoint passed to a fork as
// AF_ENDPOINT_<n>_URL (a fork given only -pairs has no other address).
func endpointOf(spec LaunchSpec) string {
	raw := strings.Split(argValue(spec.Args, "base-url"), ",")
	for _, kv := range spec.Env {
		k, v, _ := strings.Cut(kv, "=")
		if (k == envBaseURL && raw[0] == "") || (strings.HasPrefix(k, childEndpointPrefix) && strings.HasSuffix(k, "_URL")) {
			raw = append(raw, v)
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, u := range raw {
		if p, err := url.Parse(strings.TrimSpace(u)); err == nil && p.Host != "" && !seen[p.Scheme+"://"+p.Host] {
			seen[p.Scheme+"://"+p.Host] = true
			out = append(out, p.Scheme+"://"+p.Host)
		}
	}
	return strings.Join(out, ",")
}

// runningSessions counts the board sessions that have not ended and have
// shown life within sessionStale, and those whose runner has not gone.
func (s *Server) runningSessions(ctx context.Context) (int, error) {
	db, err := s.store()
	if err == errNoDB {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	ss, err := db.LiveSessions(ctx)
	if err != nil {
		return 0, err
	}
	// A session also counts for as long as its runner is there, whatever
	// the runner has recorded of it.
	in := s.launcher.runners()
	if in == nil {
		in = map[string]bool{}
	}
	now := s.now()
	for _, x := range ss {
		if now.Sub(x.Last) < sessionStale {
			in[x.ID] = true
		}
	}
	return len(in), nil
}

// snapshotLocked reports what is left. l.mu is held.
func (s *Server) snapshotLocked(running int) limitsJSON {
	now := s.now()
	recent := s.limits.starts[:0]
	for _, t := range s.limits.starts {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	s.limits.starts = recent
	held, heldTokens := 0, 0
	var heldFor []string
	for _, h := range s.limits.held {
		held, heldTokens = held+h.calls, heldTokens+h.tokens
		heldFor = append(heldFor, h.session)
	}
	out := limitsJSON{
		StartsThisHourLeft: max(maxStartsPerHour-len(recent), 0), StartsLeft: max(maxStartsTotal-s.limits.total, 0),
		CallsLeft: s.limits.callsLeft, CallsHeld: held, TokensLeft: max(s.limits.tokensLeft, 0), TokensHeld: heldTokens, HeldFor: heldFor,
		RunningSessions: running, MaxRunningSessions: maxRunningSessions,
		Resets: "the hourly count rolls over each hour; the total and the call and token budgets reset only when af serve restarts",
	}
	b := s.moneyLocked().json()
	out.Budget = &b
	if !s.setup {
		out.CeilTurns, out.CeilDuration, out.CeilForkRuns, out.CeilTokens = ceilTurns, ceilDuration.String(), ceilForkRuns, ceilTokens
	}
	return out
}

// startCheck is the outcome of checking a start against the limits.
type startCheck struct {
	actor, agent string
	amount                // what it reserves
	at           terms    // at these prices
	unpriced     []string // models with no price, and that in words
	note         string
	extension    int // the next extension of the budget, when it is refused for money
	dry          bool
	status       int    // 0 when the start may go ahead
	code, msg    string // the refusal
	said         string // the refusal as an agent is told it, when that differs
	left         limitsJSON
	request      string // the request to extend the budget this start left
}

// checkStartLocked applies every rule but the single-job one (the
// launcher's) to a start. l.mu is held.
func (s *Server) checkStartLocked(r *http.Request, spec LaunchSpec) startCheck {
	f, ferr := s.loadSettings() // read once: prices and windows of one file
	shares, none := pricesOf(s.settings, f).priceShares(sharesOf(spec, factsTable(s.settings, f)))
	c := startCheck{amount: amountOf(shares), at: termsOf(shares), unpriced: none, note: store.PriceNote(none), dry: spec.Subcommand == "fork" && hasArg(spec.Args, "dry-run")}
	c.actor, c.agent = actorOf(r)
	if c.dry {
		c.note, c.unpriced = "", nil
	}
	s.settleLocked(r.Context())
	m := s.moneyLocked()
	if ferr == nil {
		ferr = m.unread
	}
	running, err := s.runningSessions(r.Context())
	c.left = s.snapshotLocked(running)
	switch {
	case c.actor == actorAgent && !s.agentMayStart:
		c.status, c.code = http.StatusForbidden, "locked"
		c.msg = "starts by an agent are off: the person must restart the viewer with af serve --write " + AgentMayStartFlag
	case c.dry:
		// A dry run plans and calls no model: only the single-job rule.
	case ferr != nil:
		c.status, c.code = http.StatusServiceUnavailable, "settings"
		c.msg = "the settings file cannot be read, so what this server may spend is not known and nothing is started: " + ferr.Error()
		c.said = "this server's settings cannot be read, so nothing is started: the person must repair them"
	case err != nil:
		c.status, c.code, c.msg = http.StatusInternalServerError, "", "cannot count running sessions: "+err.Error()
	case running >= maxRunningSessions:
		c.status, c.code = http.StatusTooManyRequests, codeLimit
		c.msg = fmt.Sprintf("%d board sessions are already running (at most %d): stop one, or wait for it to end", running, maxRunningSessions)
	case c.left.StartsThisHourLeft == 0:
		c.status, c.code = http.StatusTooManyRequests, codeLimit
		c.msg = fmt.Sprintf("this viewer has started %d jobs in the last hour, the most it may", maxStartsPerHour)
	case c.left.StartsLeft == 0:
		c.status, c.code = http.StatusTooManyRequests, codeLimit
		c.msg = fmt.Sprintf("this viewer has started %d jobs, the most it may until af serve is restarted", maxStartsTotal)
	case c.usd > m.left() && c.usd > 0:
		c.status, c.code, c.extension = http.StatusTooManyRequests, codeBudget, m.next
		c.msg = budgetRefusal(c.amount, m, c.note)
		c.said = "this start may use more than this server can start now: lower its calls or context windows, or wait for running work to end"
	case c.tokens > s.limits.tokensLeft:
		c.status, c.code = http.StatusTooManyRequests, codeLimit
		c.msg = fmt.Sprintf("this start may send up to %d input tokens (%s) and the viewer's budget "+
			"has %d left until af serve is restarted: lower the turns, the runs or a session's context windows", c.tokens, sharesText(shares), max(s.limits.tokensLeft, 0))
		c.said = fmt.Sprintf("this start may send up to %d input tokens and %d are left: lower the turns, the runs or a session's context windows",
			c.tokens, max(s.limits.tokensLeft, 0))
	case c.calls > c.left.CallsLeft:
		c.status, c.code = http.StatusTooManyRequests, codeLimit
		c.msg = fmt.Sprintf("this start may make up to %d model calls and the viewer's budget has %d left until af serve is restarted", c.calls, max(c.left.CallsLeft, 0))
		c.said = fmt.Sprintf("this start may make up to %d model calls and %d are left", c.calls, max(c.left.CallsLeft, 0))
	}
	if c.actor == actorAgent {
		c.left = c.left.forAgent()
	}
	return c
}

func writeLimitRefusal(w http.ResponseWriter, c startCheck) {
	if c.actor == actorAgent {
		// That the start was refused, and why, but not where the money
		// stands nor that there is more to be had: that is for the person.
		c.msg, c.request = cmpOr(c.said, c.msg), ""
		if c.code == codeBudget {
			c.code = codeLimit
		}
	}
	body := map[string]any{"error": c.msg, "limits": c.left}
	if c.code != "" {
		body["code"] = c.code
	}
	if c.code == "locked" {
		body["flag"] = AgentMayStartFlag
	}
	if c.request != "" {
		body["request"], body["next_extension_usd"] = c.request, usd(c.extension)
	}
	writeJSON(w, c.status, body)
}

// recordStartLocked counts a start that went ahead and audits it. l.mu is
// held.
func (s *Server) recordStartLocked(c startCheck, spec LaunchSpec, info JobInfo) {
	e := auditEntry{
		Time: s.now().UTC(), Job: info.ID, StartedBy: startedByOf(c.actor, c.agent), Command: spec.Subcommand,
		Root: cmpOr(argValue(spec.Args, "root"), spec.Root), Endpoint: endpointOf(spec), EndpointNames: strings.Join(spec.Endpoints, ","), Policy: argValue(spec.Args, "policy"),
		Reserved: c.calls, Tokens: c.tokens, USD: usd(c.usd), DryRun: c.dry,
	}
	if !c.dry {
		s.limits.starts = append(s.limits.starts, s.now())
		s.limits.total++
		s.limits.callsLeft -= c.calls
		s.limits.tokensLeft -= c.tokens
		s.limits.usdTaken += c.usd
		s.limits.pending = &reservation{jobID: info.ID, started: info.Started, amount: c.amount, at: c.at, session: spec.Session}
		if info.Started.IsZero() {
			s.limits.pending.started = s.now()
		}
	}
	e.Left = s.snapshotLocked(c.left.RunningSessions)
	s.limits.audit = append(s.limits.audit, e)
	if len(s.limits.audit) > maxAudit {
		s.limits.audit = s.limits.audit[len(s.limits.audit)-maxAudit:]
	}
	s.audit(e)
}

// audit prints one line per start to af serve's terminal: time,
// started_by, kind, root, endpoint, policy and the allowance left. The
// record kept with the runs is the -started-by label (config_json
// started_by). Only cleaned values are printed: the agent name is filtered
// by actorOf, the rest come from validated arguments.
func (s *Server) audit(e auditEntry) {
	line := fmt.Sprintf("af serve: %s started job %s started_by=%s kind=%s", e.Time.Format(time.RFC3339), e.Job, strconv.Quote(e.StartedBy), e.Command)
	for _, kv := range [][2]string{{"root", e.Root}, {"endpoint", e.Endpoint}, {"endpoints", e.EndpointNames}, {"policy", e.Policy}} {
		if kv[1] != "" {
			line += " " + kv[0] + "=" + strconv.Quote(kv[1])
		}
	}
	if e.DryRun {
		line += " (dry run)"
	} else {
		line += fmt.Sprintf(" reserved_calls=%d", e.Reserved)
	}
	if !e.DryRun {
		line += fmt.Sprintf(" reserved_tokens=%d reserved_usd=%.2f", e.Tokens, e.USD)
	}
	line += fmt.Sprintf("; left: %d starts this hour, %d in all, %d model calls, %d input tokens, %.2f dollars",
		e.Left.StartsThisHourLeft, e.Left.StartsLeft, e.Left.CallsLeft, e.Left.TokensLeft, e.Left.Budget.Left)
	out := s.auditOut
	if out == nil {
		out = os.Stderr
	}
	fmt.Fprintln(out, line)
}

// clampRun lowers a run request's turns, duration, target, window and
// policy options to the ceilings outside setup mode, and reports what it
// changed.
func (s *Server) clampRun(q *runRequest) map[string]string {
	if s.setup {
		return nil
	}
	out := map[string]string{}
	turns := defaultMaxTurns
	if q.MaxTurns != nil {
		turns = *q.MaxTurns
	}
	if turns > ceilTurns {
		n := ceilTurns
		q.MaxTurns = &n
		out["max_turns"] = strconv.Itoa(ceilTurns)
	}
	if d, err := time.ParseDuration(strings.TrimSpace(q.MaxDuration)); err == nil && d > ceilDuration {
		q.MaxDuration = ceilDuration.String()
		out["max_duration"] = ceilDuration.String()
	}
	if q.Target > ceilTokens {
		q.Target = ceilTokens
		out["target"] = strconv.Itoa(ceilTokens)
	}
	if q.Window > ceilTokens {
		q.Window = ceilTokens
		out["window"] = strconv.Itoa(ceilTokens)
	}
	clampOptions(&q.advancedRequest, nil, out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// optionPtr is the request field of a policy option, by its key.
func optionPtr(a *advancedRequest, key string) *int {
	switch key {
	case "summarise_max_tokens":
		return &a.SummariseMaxTokens
	case "summarise_min_tokens":
		return &a.SummariseMinTokens
	case "summarise_input_chars":
		return &a.SummariseInputChars
	case "summarise_max_calls":
		return &a.SummariseMaxCalls
	case "curate_max_rows":
		return &a.CurateMaxRows
	case "curate_preview_chars":
		return &a.CuratePreviewChars
	case "curate_aim_percent":
		return &a.CurateAimPercent
	}
	return nil
}

// parentOption is a fork parent's value of a policy option, 0 when unset.
func parentOption(o *policy.Options, key string) int {
	if o == nil {
		return 0
	}
	switch key {
	case "summarise_max_tokens":
		return o.SummariseMaxTokens
	case "summarise_min_tokens":
		return o.SummariseMinTokens
	case "summarise_input_chars":
		return o.SummariseInputChars
	case "summarise_max_calls":
		return o.SummariseMaxCalls
	case "curate_max_rows":
		return o.CurateMaxRows
	case "curate_preview_chars":
		return o.CuratePreviewChars
	case "curate_aim_percent":
		return o.CurateAimPercent
	}
	return 0
}

// clampOptions lowers each policy tuning option to at most its default
// (lower is kept). For a fork, an option left at 0 takes the parent's
// value: when that is above the default, the default is passed instead.
// It reports which parent values were above (the control run repeats them).
func clampOptions(a *advancedRequest, parent *policy.Options, out map[string]string) (parentAbove []string) {
	for _, o := range policyOptions {
		p := optionPtr(a, o.Key)
		if p == nil {
			continue
		}
		if *p > o.Default || (*p == 0 && parentOption(parent, o.Key) > o.Default) {
			if *p == 0 {
				parentAbove = append(parentAbove, o.Key)
			}
			*p = o.Default
			out[o.Key] = strconv.Itoa(o.Default)
		}
	}
	return parentAbove
}

// clampTokens lowers a fork's target or window axis to ceilTokens; an
// empty axis means the parent's value, which is passed lowered when above.
func clampTokens(vals []int, parent int, key string, out map[string]string) (_ []int, parentAbove bool) {
	if len(vals) == 0 {
		if parent > ceilTokens {
			out[key] = strconv.Itoa(ceilTokens)
			return []int{ceilTokens}, true
		}
		return vals, false
	}
	var res []int
	for _, v := range vals {
		if v > ceilTokens {
			v = ceilTokens
			out[key] = strconv.Itoa(ceilTokens)
		}
		if !slices.Contains(res, v) {
			res = append(res, v)
		}
	}
	return res, false
}

// clampFork lowers a fork request's run count, and in forward mode its
// turns, and its duration, to the ceilings outside setup mode. A zero turn
// count means the parent's: it is replaced by the ceiling when the parent's
// is unknown (af fork would use the adapter's default) or above it. An
// empty duration means the parent's, else 15m: it is replaced only when the
// parent's is above the ceiling.
func (s *Server) clampFork(ctx context.Context, q *forkRequest) (map[string]string, error) {
	if s.setup {
		return nil, nil
	}
	out := map[string]string{}
	runs := q.MaxRuns
	if runs == 0 {
		runs = defaultForkMaxRuns
	}
	if runs > ceilForkRuns {
		q.MaxRuns = ceilForkRuns
		out["max_runs"] = strconv.Itoa(ceilForkRuns)
	}
	var pc fork.ParentConfig
	if db, err := s.store(); err == nil {
		if run, err := db.FindRun(ctx, strings.TrimSpace(q.From)); err == nil {
			_ = json.Unmarshal([]byte(run.ConfigJSON), &pc)
		}
	}
	if q.Mode == "forward" && (q.MaxTurns > ceilTurns || (q.MaxTurns == 0 && (pc.MaxTurns <= 0 || pc.MaxTurns > ceilTurns))) {
		q.MaxTurns = ceilTurns
		out["max_turns"] = strconv.Itoa(ceilTurns)
	}
	if strings.TrimSpace(q.MaxDuration) == "" {
		// Unknown means af fork's default (15m), under the ceiling.
		if d, err := time.ParseDuration(pc.MaxDuration); err == nil && d > ceilDuration {
			q.MaxDuration = ceilDuration.String()
			out["max_duration"] = ceilDuration.String()
		}
	} else if d, err := time.ParseDuration(strings.TrimSpace(q.MaxDuration)); err == nil && d > ceilDuration {
		q.MaxDuration = ceilDuration.String()
		out["max_duration"] = ceilDuration.String()
	}
	var tAbove, wAbove bool
	q.TargetTokens, tAbove = clampTokens(q.TargetTokens, pc.TargetTokens, "target_tokens", out)
	q.ContextWindows, wAbove = clampTokens(q.ContextWindows, pc.ContextWindow, "context_windows", out)
	above := clampOptions(&q.advancedRequest, pc.PolicyOptions, out)
	// The control run repeats the parent exactly, so it cannot be lowered.
	if q.Control && (tAbove || wAbove || len(above) > 0) {
		return nil, errors.New("the parent ran with a target, window or policy option above the viewer's ceilings, and a control run " +
			"would repeat them: fork it without a control run, or restart the viewer with af serve --write --setup")
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// changesJSON is what this viewer has started: the audit records of this
// process (newest last), the current job's state and what is left.
type changesJSON struct {
	Starts []auditEntry `json:"starts"`
	// Recorded lists the newest runs and board sessions whose started_by
	// is set, read back from the database (config_json started_by): the
	// record of who started what, kept with the runs, across restarts.
	Recorded      []recordedJSON `json:"recorded"`
	Job           *jobJSON       `json:"job"`
	Limits        limitsJSON     `json:"limits"`
	AgentMayStart bool           `json:"agent_may_start"`
}

// recordedJSON is one run or session with its started_by label.
type recordedJSON struct {
	Kind      string `json:"kind"` // "run" or "session"
	ID        string `json:"id"`
	Started   string `json:"started"`
	StartedBy string `json:"started_by"`
}

const (
	maxRecorded     = 30  // entries in changes.recorded
	recordedScan    = 500 // newest runs looked at
	recordedScanSes = 100 // newest sessions looked at
	startedByChars  = 80  // af's own limit on a label
)

// recordedStarts reads the started_by labels back from the database:
// runs (store.RunSummary.StartedBy) and board sessions
// (store.Session.StartedBy), newest first.
func (s *Server) recordedStarts(ctx context.Context) []recordedJSON {
	out := []recordedJSON{}
	db, err := s.store()
	if err != nil {
		return out
	}
	type item struct {
		at time.Time
		r  recordedJSON
	}
	var items []item
	if runs, _, err := db.ListRuns(ctx, recordedScan, 0, 1); err == nil {
		for _, r := range runs {
			if r.StartedBy != "" {
				by, _ := clip(r.StartedBy, startedByChars)
				items = append(items, item{r.StartedAt, recordedJSON{"run", r.ID, timeJSON(r.StartedAt), by}})
			}
		}
	}
	if ss, _, err := db.ListSessions(ctx, recordedScanSes, 0); err == nil {
		for _, x := range ss {
			if x.StartedBy != "" {
				by, _ := clip(x.StartedBy, startedByChars)
				items = append(items, item{x.StartedAt, recordedJSON{"session", x.ID, timeJSON(x.StartedAt), by}})
			}
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at.After(items[j].at) })
	for i := 0; i < len(items) && i < maxRecorded; i++ {
		out = append(out, items[i].r)
	}
	return out
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	s.limits.mu.Lock()
	s.settleLocked(r.Context())
	running, _ := s.runningSessions(r.Context())
	out := changesJSON{Starts: append([]auditEntry{}, s.limits.audit...), Limits: s.snapshotLocked(running), AgentMayStart: s.agentMayStart}
	s.limits.mu.Unlock()
	out.Recorded = s.recordedStarts(r.Context())
	if s.launcher != nil {
		if info, ok := s.launcher.Current(); ok {
			out.Job = s.jobJSONOf(r, info)
		}
	}
	if actor, _ := actorOf(r); actor == actorAgent {
		out.Limits = out.Limits.forAgent()
	}
	writeFor(w, r, http.StatusOK, out)
}

// maxStopsInFlight caps the af board stop processes running at once.
const maxStopsInFlight = 4

// stopGate allows one af board stop in flight per session and at most
// maxStopsInFlight in all, so repeated stop requests cannot start
// processes without bound. A session with no stop in flight can always be
// stopped while fewer than the cap are running.
type stopGate struct {
	mu       sync.Mutex
	inFlight map[string]bool
}

// acquire reserves a stop of session id, or says why not.
func (g *stopGate) acquire(id string) (release func(), refusal string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.inFlight[id]:
		return nil, "a stop of this session is already running: wait for it to finish"
	case len(g.inFlight) >= maxStopsInFlight:
		return nil, fmt.Sprintf("%d stops are already running: wait for one to finish", maxStopsInFlight)
	}
	if g.inFlight == nil {
		g.inFlight = map[string]bool{}
	}
	g.inFlight[id] = true
	return func() {
		g.mu.Lock()
		delete(g.inFlight, id)
		g.mu.Unlock()
	}, ""
}

// LimitsBanner is the line af serve prints in write mode: the limits every
// start from the viewer is held to.
func (s *Server) LimitsBanner() string {
	s.limits.mu.Lock()
	base := s.moneyLocked().base
	s.limits.mu.Unlock()
	line := fmt.Sprintf("LIMITS: starts from this page are held to %d per hour and %d in all, %d running board sessions, and budgets of "+
		"%d model calls, %d input tokens and %s by the prices in the settings for this af serve process; each start reserves its worst case (calls, and calls times "+
		"the model's context window or %d tokens) and gets back what it did not use; what a board session reserves is held until it "+
		"ends.", maxStartsPerHour, maxStartsTotal, maxRunningSessions, callBudget, tokenBudget, dollars(base), ceilTokens)
	if !s.setup {
		line += fmt.Sprintf(" Ceilings: %d turns, %s, %d fork runs, target and window %d tokens, policy options at their defaults.",
			ceilTurns, ceilDuration, ceilForkRuns, ceilTokens)
	}
	return line
}
