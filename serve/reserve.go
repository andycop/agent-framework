package serve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// What a start reserves of the per-process budgets (limits.go), and how the
// reservation is settled against what the job used.

// Use is one kind of model call at its largest: the most input tokens it can
// send and the most output tokens it can ask for.
type Use struct {
	Role     string // the agent that makes it, in a session; "" for any
	Endpoint string // by name; "" is the default endpoint
	Model    string // "" is the job's own (AF_MODEL)
	Input    int
	Output   int
	rate     rate // what the model costs, once looked up
	unpriced bool // it has no price: rate is the dearest that could apply
}

// cost is the most one such call can cost.
func (u Use) cost() int { return u.rate.cost(u.Input, u.Output) }

// Share is a number of model calls, each of any one of some kinds.
type Share struct {
	Calls int
	Kinds []Use
	Note  string // what the calls are made up of, for the person
}

// input is the most one call of the share can send.
func (x Share) input() int {
	n := 0
	for _, k := range x.Kinds {
		n = max(n, k.Input)
	}
	return n
}

// dearest is the kind whose calls cost the most, which every call of the share
// is counted as: the first of them when several cost the same.
func (x Share) dearest() Use {
	var most Use
	for i, k := range x.Kinds {
		if i == 0 || k.cost() > most.cost() {
			most = k
		}
	}
	return most
}

// cost is what the share's calls take at most, in millionths of a dollar.
func (x Share) cost() int { return times(x.Calls, x.dearest().cost()) }

// amount is how much of the budgets something takes: model calls, input
// tokens, and money in millionths of a dollar.
type amount struct {
	calls, tokens, usd int
}

// maxAmount is where sums stop: far above any budget, and low enough that all
// the starts a process may make (maxStartsTotal), each of this much, do not
// overflow the counts they are taken from.
const maxAmount = 1 << 56

func addUp(a, b int) int { return min(max(a, 0)+min(max(b, 0), maxAmount), maxAmount) }

// times is a product that stops at maxAmount: what is too much to count is
// reserved as too much, never as little.
func times(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > maxAmount/b {
		return maxAmount
	}
	return a * b
}

func (a amount) plus(b amount) amount {
	return amount{calls: addUp(a.calls, b.calls), tokens: addUp(a.tokens, b.tokens), usd: addUp(a.usd, b.usd)}
}

// left is what remains of a reservation once used is charged against it:
// never less than nothing, never more than was reserved, whatever the
// records say. The records are the job's own, and a job can write anything.
func (a amount) left(used amount) amount {
	rest := func(reserved, used int) int { return reserved - min(max(used, 0), reserved) }
	return amount{calls: rest(a.calls, used.calls), tokens: rest(a.tokens, used.tokens), usd: rest(a.usd, used.usd)}
}

// amountOf is what shares take at most.
func amountOf(shares []Share) amount {
	var a amount
	for _, x := range shares {
		a = a.plus(amount{calls: x.Calls, tokens: times(x.Calls, x.input()), usd: x.cost()})
	}
	return a
}

// sharesOf is the model calls a start may make at most, with what is known of
// the models it uses. A session's come
// from its settings; a board job without them is reserved at the server's
// ceilings.
func sharesOf(spec LaunchSpec, facts board.FactsTable) []Share {
	shares := spec.Shares
	if spec.Subcommand != "board" {
		shares = []Share{{Calls: reserveFor(spec), Kinds: spec.Models}}
	} else if shares == nil {
		shares = []Share{{Calls: ceilSessionCalls + ceilPlannerCalls + ceilClosingCalls}}
	}
	own := envValue(spec.Env, envModel)
	out := make([]Share, 0, len(shares))
	for _, x := range shares {
		kinds := slices.Clone(x.Kinds)
		if len(kinds) == 0 {
			kinds = []Use{{}}
			if len(spec.Endpoints) > 0 {
				kinds[0].Endpoint = spec.Endpoints[0]
			}
		}
		for i := range kinds {
			k := &kinds[i]
			k.Model = cmpOr(k.Model, own)
			if k.Input <= 0 {
				k.Input = reqTokens(spec, facts[endpointKey(k.Endpoint)][k.Model].ContextWindow)
			}
			k.Output = max(k.Output, defaultMaxTokens, atoiOr(argValue(spec.Args, "summarise-max-tokens"), 0))
			if spec.Subcommand == "board" && x.Kinds != nil {
				k.Output = x.Kinds[i].Output
			}
		}
		out = append(out, Share{Calls: x.Calls, Kinds: kinds, Note: x.Note})
	}
	return out
}

// defaultMaxTokens is the output cap of one call of a run or a chat (af
// run's -max-tokens, which the viewer does not change).
const defaultMaxTokens = 4096

// envValue is a variable's value in an environment, "" when unset.
func envValue(env []string, name string) string {
	v := ""
	for _, kv := range env {
		if x, ok := strings.CutPrefix(kv, name+"="); ok {
			v = x
		}
	}
	return v
}

func sharesText(shares []Share) string {
	var out []string
	for _, x := range shares {
		out = append(out, fmt.Sprintf("%d model calls of up to %d tokens each", x.Calls, x.input()))
	}
	return strings.Join(out, ", ")
}

// sessionShares is the most one goal of a session can spend, from its
// settings: the work calls, each by a worker or the reviewer, if it has one, and the
// planner's own calls with those of its closing turn. All of them are hard
// limits in the runner's gate, which also refuses a call larger than the
// role's window (board/window.go). The settings it and the prices are read
// from are the form's group board.GroupCost: a setting that comes to count
// here belongs there.
//
// c names the model each role runs on (board.Config.WithModels). Without a
// review no reviewer runs, so it is no part of the work.
func sessionShares(c board.Config, facts board.FactsTable, ceiling int) []Share {
	use := func(role string) Use {
		w := c.Role(role).Window
		if w <= 0 {
			f, _ := facts.RoleFacts(c, role)
			w = board.ClampWindow(f.ContextWindow, ceiling)
		}
		if w <= 0 {
			w = ceilTokens
		}
		// A policy's own calls may ask for a little more than the role's.
		return Use{Role: role, Endpoint: c.Endpoint, Model: c.Role(role).Model, Input: w, Output: max(c.Role(role).MaxTokens, policy.DefaultSummariseMaxTokens)}
	}
	calls, closing := board.PlannerCallLimit(c), c.Limits.Closing()
	planner := fmt.Sprintf("%s planner calls", grouped(calls))
	if calls < c.Limits.MaxPlannerCalls {
		planner += fmt.Sprintf(" (all that %d planner wakes of at most %d turns allow)", c.Limits.MaxPlannerWakes, c.Planner.MaxTurns)
	}
	if closing > 0 {
		planner += fmt.Sprintf(" and %s closing calls", grouped(closing))
	}
	work, note := []Use{use(board.RoleWorker)}, "workers only: no reviewer checks the answer"
	if slices.Contains(c.CallingRoles(), board.RoleReviewer) {
		work, note = append(work, use(board.RoleReviewer)), "each counted at the dearer of the worker's and the reviewer's model"
	}
	return []Share{
		{Calls: calls + closing, Kinds: []Use{use(board.RolePlanner)}, Note: planner},
		{Calls: c.Limits.MaxModelCalls, Kinds: work, Note: note},
	}
}

// normaResumes is the most extra calls one run can make beyond its turn
// limit: Norma resumes a reply cut off at max_tokens up to 3 times per run
// (harness maxOutputTokensRecoveryLimit), outside the turn count. The
// adapter reports no overflow, so there are no reactive-compact retries.
const normaResumes = 3

// atoiOr parses a positive count, or returns def.
func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}

// perRequest is the most model calls one request of a run can make under
// any of the comma-separated policies: the request itself, plus summarise's
// summary calls (-summarise-max-calls, else its default) or curate's one
// curator call. An empty list means a fork's parent's policy, unknown here:
// assume the costliest.
func perRequest(policies string, args []string) int {
	summarise := addUp(1, atoiOr(argValue(args, "summarise-max-calls"), policy.DefaultSummariseMaxCalls))
	const curate = 2
	if strings.TrimSpace(policies) == "" {
		return max(summarise, curate)
	}
	n := 1
	for _, p := range strings.Split(policies, ",") {
		switch p {
		case "summarise":
			n = max(n, summarise)
		case "curate":
			n = max(n, curate)
		}
	}
	return n
}

// reserveFor is an upper bound of the model calls a job may make: per run,
// (turn limit + normaResumes) requests times perRequest; for a session, the
// calls its settings allow (LaunchSpec.Shares).
func reserveFor(spec LaunchSpec) int {
	switch spec.Subcommand {
	case "run":
		return times(addUp(atoiOr(argValue(spec.Args, "max-turns"), defaultMaxTurns), normaResumes), perRequest(argValue(spec.Args, "policy"), spec.Args))
	case "fork":
		if hasArg(spec.Args, "dry-run") {
			return 0
		}
		turns := 1 // step mode: one request per run
		if argValue(spec.Args, "mode") == "forward" {
			turns = atoiOr(argValue(spec.Args, "max-turns"), ceilTurns)
		}
		// The control run repeats the parent's policy, whatever the axis.
		pols := argValue(spec.Args, "policy")
		if hasArg(spec.Args, "control") {
			pols = ""
		}
		return times(times(atoiOr(argValue(spec.Args, "max-runs"), defaultForkMaxRuns), addUp(turns, normaResumes)), perRequest(pols, spec.Args))
	case "chat":
		// The chat agent's turns: its reply is itself a turn, and it runs
		// policy.None, so it makes no calls besides. The drafts it prepares
		// call no model.
		return chatCap(spec.Args, "chat-max-turns", ceilChatTurns) + normaResumes
	}
	n := 0
	for _, x := range sharesOf(spec, nil) {
		n += x.Calls
	}
	return n
}

// reqTokens is the most input tokens one request of a run, a fork or a chat
// may send. The window such a start asks for (-window, -context-window, a
// fork parent's) is what its policies aim for and what it tells the model
// client; nothing refuses a larger request. So it does not lower this: what
// ends a request that grows is the model's own window, where the person has
// set it (known; 0 when not), else it is taken to be ceilTokens.
func reqTokens(spec LaunchSpec, known int) int {
	if known > 0 {
		return known
	}
	w := max(ceilTokens, spec.ParentWindow)
	for _, name := range []string{"window", "context-window"} {
		for _, v := range strings.Split(argValue(spec.Args, name), ",") {
			if n, err := strconv.Atoi(v); err == nil && n > w {
				w = n
			}
		}
	}
	return w
}

// terms are the prices a start was reserved at, which it is also charged at,
// whatever the settings say when it ends.
type terms []Use

func termsOf(shares []Share) terms {
	var t terms
	for _, x := range shares {
		t = append(t, x.Kinds...)
	}
	return t
}

// of is the most a call by an agent in this role can be: the most input and
// output of the kinds reserved for the role, each token at the dearest price
// among them. Which of the models a call used is the job's word, so it is not
// asked. For a role nothing was reserved for, it is the most of all.
func (t terms) of(role string) Use {
	var own, most Use
	raise := func(u *Use, k Use) {
		u.Input, u.Output = max(u.Input, k.Input), max(u.Output, k.Output)
		u.rate.in, u.rate.out = max(u.rate.in, k.rate.in), max(u.rate.out, k.rate.out)
	}
	found := false
	for _, k := range t {
		raise(&most, k)
		if k.Role == role {
			raise(&own, k)
			found = true
		}
	}
	if !found {
		return most
	}
	return own
}

// worst is what n calls of this kind take at most.
func (u Use) worst(n int) amount {
	in, out := times(n, u.Input), times(n, u.Output)
	return amount{calls: max(n, 0), tokens: in, usd: u.rate.cost(in, out)}
}

// used is what a job used by its own records, charged as dearly as they
// allow: a call that reported no usage is charged the most it could send and
// ask for, and so is a call the runner counted against a task but did not
// record, and, beside runs that made calls, a run with none.
//
// A job that recorded no model call at all used nothing: it is taken at its
// word, since most such jobs are honest ones that failed before their first
// call. The budget is an estimate of what honest jobs spend; the firm limit
// on money is the cap on the gateway's key.
func used(runs []store.Spend, at terms) (sum amount) {
	work, tasks, called := 0, 0, false
	for _, x := range runs {
		k := at.of(x.Role)
		tasks = x.TaskCalls
		if x.Calls+x.Aux == 0 {
			sum = sum.plus(k.worst(1))
			continue
		}
		called = true
		one := amount{calls: x.Calls + x.Aux,
			tokens: addUp(addUp(max(x.Input, x.Estimated), x.AuxInput), times(x.Blank+x.AuxBlank, k.Input))}
		out := addUp(addUp(x.Output, x.AuxOutput), times(x.NoOutput+x.AuxNoOutput, k.Output))
		one.usd = k.rate.cost(one.tokens, out)
		sum = sum.plus(one)
		if x.Role == board.RoleWorker {
			work += x.Calls + x.Aux // both count against a task
		}
	}
	if tasks > work {
		called = true
		sum = sum.plus(at.of(board.RoleWorker).worst(tasks - work))
	}
	if !called {
		return amount{}
	}
	return sum
}

// settleLocked settles what can be settled. l.mu is held.
//
// A job that has ended: the calls and input tokens the database recorded
// for runs started while it ran (its runs, and any others started outside
// a board session at the same time, so it errs on the side of charging)
// replace what was reserved (used). A job that runs a session is held for
// until the session has ended and its runner is gone, which until then can
// call its model; then it is settled against the calls and tokens of its
// runs. A session that never ends (its runner gone, not stopped) keeps its
// hold: af board stop ends it. A job that recorded no call gets back all it
// had reserved.
func (s *Server) settleLocked(ctx context.Context) {
	ctx = store.Unmetered(ctx) // its reads are bounded, and must not fail for the size of the page asked for
	s.settlePendingLocked(ctx)
	s.settleHeldLocked(ctx)
}

func (s *Server) refundLocked(a amount) {
	s.limits.callsLeft += a.calls
	s.limits.tokensLeft += a.tokens
	s.limits.usdTaken -= a.usd
}

func (s *Server) settlePendingLocked(ctx context.Context) {
	p := s.limits.pending
	if p == nil || s.launcher == nil {
		return
	}
	info, ok := s.launcher.Current()
	if ok && info.ID == p.jobID && info.State == "running" {
		return
	}
	end := s.now()
	if ok && info.ID == p.jobID && !info.Ended.IsZero() {
		end = info.Ended
	}
	// Any read that fails leaves the reservation pending, all of it spent,
	// and the next limits check tries again.
	db, err := s.store()
	if err != nil {
		return
	}
	if p.session != "" {
		// Held for that session, once it is no longer a draft (the job
		// marked it run). If the job never did, the runner it may have
		// started is still waited for, and its records are looked for.
		x, err := sessionForSettle(ctx, db, p.session)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return
		}
		s.limits.pending = nil
		s.limits.held = append(s.limits.held, sessionHold{session: p.session, amount: p.amount, at: p.at, since: p.started,
			never: err != nil || x.Draft})
		return
	}
	runs, err := db.Spending(ctx, "", p.started.Add(-runMatchSlack), end.Add(runMatchSlack))
	if err != nil {
		return
	}
	s.limits.pending = nil
	s.chargeLocked(p.amount, runs, p.at)
}

// chargeLocked gives back what a job reserved and did not use. l.mu is held.
func (s *Server) chargeLocked(a amount, runs []store.Spend, at terms) {
	s.refundLocked(a.left(used(runs, at)))
}

// sessionForSettle reads the session a job ran; a variable so a test can
// make the read fail.
var sessionForSettle = func(ctx context.Context, db *store.DB, id string) (store.Session, error) {
	return db.GetSession(ctx, id)
}

func (s *Server) settleHeldLocked(ctx context.Context) {
	if len(s.limits.held) == 0 {
		return
	}
	db, err := s.store()
	if err != nil {
		return
	}
	alive := s.launcher.runners()
	s.limits.held = slices.DeleteFunc(s.limits.held, func(h sessionHold) bool {
		if alive[h.session] {
			return false
		}
		if !h.never {
			x, err := db.GetSession(ctx, h.session)
			if err != nil && !errors.Is(err, store.ErrNotFound) || err == nil && x.EndedAt.IsZero() {
				return false
			}
		}
		// No slack here (unlike the pending match): a run of this hold is
		// started by the job's own child, so never before the job; an
		// earlier goal's last run may start just before.
		runs, err := db.Spending(ctx, h.session, h.since, time.Time{})
		if err != nil {
			return false
		}
		s.chargeLocked(h.amount, runs, h.at)
		return true
	})
}
