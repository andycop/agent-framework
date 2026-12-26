package board

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Event types the runner appends. Together with the store's board events
// they are the session's whole history: lanes per agent on a time axis are
// built from run_started and run_ended.
const (
	EventRunStarted   = "run_started"   // data: role, task_id (workers), wake (planner)
	EventRunEnded     = "run_ended"     // data: role, reason, error, calls, task_id
	EventPlannerWoken = "planner_woken" // data: wake, reason, causes, open, claimed, looked_seq, budget
	EventLimitHit     = "limit_hit"     // data: limit, detail
	EventNote         = "runner_note"   // data: text
)

// RunnerAgent is the agent name the runner uses for changes it makes itself
// (releasing a task after a failed run, auto-completing, ending the session).
const RunnerAgent = "runner"

// Sentinel causes for ending a session.
var (
	errWallTime   = errors.New("board: the session's wall-time limit was reached")
	errModelCalls = errors.New("board: the session's model call limit was reached")
	// errRunTime ends one agent run that reached its role's max_duration
	// (counted in running time, see runAgent).
	errRunTime = errors.New("board: the run's time limit was reached")
)

// AgentSpec is what one agent run needs besides the board: its model client,
// context policy and read-only file tools.
type AgentSpec struct {
	Provider llm.Provider
	Model    string
	// Endpoint is the model server (recorded as host and port only).
	Endpoint string
	Policy   policy.ContextPolicy
	Tools    []tool.CoreTool
	// ToolsIn builds the same file tools rooted at a folder inside the
	// session's (a relative path), for a task with a scope, and returns
	// what releases them. A factory without it cannot run such a task.
	ToolsIn func(folder string) (ts []tool.CoreTool, done func(), err error)
	// Extra is merged into the run's config_json (never put a key here).
	Extra map[string]any
	// Served, when set, returns the models the provider said it served
	// in this run's calls (the response's model field), recorded as the
	// run's served_model next to Model.
	Served func() []string
}

// Factory builds the spec of one agent run of a role from that role's
// settings. It is called once per run, since a policy may keep per-run
// state.
type Factory func(role string, rc RoleConfig) (AgentSpec, error)

// Runner runs board sessions.
type Runner struct {
	DB      store.JobStore
	Factory Factory
	// Log receives one progress line per notable step; nil discards.
	Log io.Writer
	// StopPoll is how often the runner checks for a stop request or for
	// the session having been ended elsewhere (default 1 second).
	StopPoll time.Duration
	// Heartbeat is how often the runner records that it is alive (default
	// DefaultHeartbeat); see Stalled.
	Heartbeat time.Duration
	// StalledAfter is how long a parked session's runner must have shown
	// no sign of life before Resume takes it over (default
	// DefaultStalledAfter).
	StalledAfter time.Duration
	// MaxInput is the most tokens one model call may send when its context
	// window is not known (0: no limit). af serve sets it (MaxInputEnv): it
	// is what it sets aside for such a call.
	MaxInput int
	// Facts are the models' facts the viewer passed (AF_MODEL_FACTS): a
	// role's window when its context_window is 0, and the ratio of actual
	// to estimated tokens. Nil means none.
	Facts FactsTable
	// Ceiling caps a window taken from the facts (AF_CONTEXT_CEILING; 0:
	// none), as a draft's would be.
	Ceiling int
	// StartedBy labels who started this runner (af board run --started-by);
	// empty means the session's own started_by, if any. It is recorded as
	// started_by in every agent run's config_json.
	StartedBy string
	// NoBox: there is no box where this runs, so nobody is offered
	// run_command, whatever the session's settings say.
	NoBox bool
}

// Result is how a session ended.
type Result struct {
	SessionID string
	Outcome   string
	Detail    string
	// Answer is the final answer when the goal was met.
	Answer       string
	PlannerWakes int
	WorkerRuns   int
	// ModelCalls are the work calls, those counted against
	// limits.max_model_calls: the workers' and the reviewer's.
	ModelCalls int
	// PlannerCalls are the calls of the planner's ordinary wakes.
	PlannerCalls int
	// ClosingCalls are the calls of the closing turn (closing.go), on top
	// of both; 0 when there was none.
	ClosingCalls int
}

// CreateSession validates cfg and stores a new session for goal, returning
// its id, with its brief (BriefOf the normalised config) recorded in the
// same transaction; links.BriefSetBy says who set it (default: the actor).
// Nothing runs until Run is called for it.
func CreateSession(ctx context.Context, db store.JobStore, goal string, cfg Config, links store.Session, a store.Actor, extra ...store.Event) (store.Session, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return store.Session{}, errors.New("board: the goal is empty")
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return store.Session{}, fmt.Errorf("board: config: %w", err)
	}
	if links.ID == "" {
		links.ID = NewSessionID()
	}
	links.Goal = goal
	links.ConfigJSON = norm.JSON()
	links.StartedAt = time.Now()
	links.BriefJSON = BriefOf(goal, norm).JSON()
	if links.BriefSetBy == "" {
		links.BriefSetBy = a.Agent
	}
	if err := db.CreateSession(ctx, links, a, extra...); err != nil {
		return store.Session{}, err
	}
	return links, nil
}

// NewSessionID returns a sortable, reasonably unique session id.
func NewSessionID() string {
	return "S" + time.Now().UTC().Format("20060102-150405.000000")
}

func newRunID(agent string) string { return adapter.NewRunID() + "-" + agent }

// Run runs the session to its end and records the outcome. The returned
// error is for failures before the session could start (unknown session,
// bad config, already started); every failure after that is recorded as the
// session's outcome and reported in Result.
func (r *Runner) Run(ctx context.Context, sessionID string) (Result, error) {
	if r.DB == nil || r.Factory == nil {
		return Result{}, errors.New("board: Runner needs DB and Factory")
	}
	sess, err := r.DB.GetSession(ctx, sessionID)
	if err != nil {
		return Result{}, fmt.Errorf("board: session %s: %w", sessionID, err)
	}
	cfg, err := ParseConfig(sess.ConfigJSON)
	if err != nil {
		return Result{}, err
	}
	runner := store.Actor{Agent: RunnerAgent}
	if err := r.DB.StartSession(ctx, sessionID, map[string]any{"pid": os.Getpid()}, runner); err != nil {
		return Result{}, fmt.Errorf("board: session %s: %w", sessionID, err)
	}
	return r.drive(ctx, sess, cfg, nil)
}

// drive runs a started session to its end and records the outcome: from
// its start (resume nil), or from the state a parked session recorded
// (Resume).
func (r *Runner) drive(ctx context.Context, sess store.Session, cfg Config, resume *parkState) (Result, error) {
	runner := store.Actor{Agent: RunnerAgent}
	poll := r.StopPoll
	if poll <= 0 {
		poll = time.Second
	}
	goal, err := loadGoalRun(ctx, r.DB, sess.ID)
	if err != nil {
		// Recorded as the outcome: the session was started.
		r.DB.FinishSession(context.WithoutCancel(ctx), sess.ID, OutcomeError, "could not read the session's goals: "+err.Error(), runner)
		return Result{SessionID: sess.ID, Outcome: OutcomeError}, nil
	}
	cfg = goalConfig(cfg, goal)
	if cfg.Box.Enabled && r.NoBox {
		cfg.SetBox(false)
		if r.Log != nil {
			fmt.Fprintln(r.Log, "there is no box here, so the team runs no commands")
		}
	}
	s := &session{
		r: r, db: r.DB, sess: sess, cfg: cfg, brief: BriefOf(goal.cur.Text, cfg), poll: poll, seen: map[string]bool{}, dirSeen: map[string]bool{},
		goal: goal, lookedSeq: goal.cur.StartSeq, seed: seedOf(ctx, r.DB, sess.ID),
		// Every claim sends at most one workerDone, and a task can be
		// claimed at most max_attempts times; the scheduler stops reading
		// only at the end, when workers also stop on ctx.
		done:    make(chan workerDone, cfg.Workers+cfg.Limits.MaxTasks*cfg.Limits.MaxAttempts),
		wakeCh:  make(chan struct{}),
		factCh:  make(chan struct{}, 1),
		running: map[string]context.CancelFunc{},
		live:    map[*Agent]bool{},
	}
	if resume == nil && goal.followOn() {
		// Directions given to an earlier goal and never delivered are shown
		// to the planner once (newDirections) but not acted on again.
		if dirs, err := r.DB.SessionDirections(ctx, sess.ID); err == nil {
			for _, d := range dirs {
				s.dirSeen[d.ID] = true
			}
		}
	}
	s.board = &Board{DB: r.DB, SessionID: sess.ID, Goal: goal.cur.Text, Config: cfg,
		OnTasksAdded: s.notifyWorkers, OnTaskDropped: s.taskDropped, OnFinding: s.factLanded, Work: s.workNow}

	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.cancel = cancel
	s.gate = newGate(cfg.MaxConcurrentCalls, cfg.Limits.MaxModelCalls, PlannerCallLimit(cfg), func(why error) { cancel(why) })
	// The wall-time limit counts running time only: its clock stops while
	// the session is parked waiting for the person.
	var used time.Duration
	if resume != nil {
		used = time.Duration(resume.WallUsedMS) * time.Millisecond
		s.restore(ctx, resume)
	}
	s.wall = newBudget(time.Duration(cfg.Limits.MaxWallTime), used, func() { cancel(errWallTime) })
	defer s.wall.Stop()
	if resume != nil {
		s.parked, s.parkedAt = true, time.Now() // it carries on parked until something arrives
		s.wall.Pause()
	}

	watchCtx, stopWatch := context.WithCancel(sctx)
	defer stopWatch()
	beat := r.Heartbeat
	if beat <= 0 {
		beat = DefaultHeartbeat
	}
	watched := make(chan struct{})
	go func() { s.watch(watchCtx, poll, beat); close(watched) }()
	s.calls = newCallRecorder(r.DB, sess.ID)
	callsCtx, stopCalls := context.WithCancel(context.WithoutCancel(ctx))
	go s.calls.run(callsCtx)
	defer func() { stopCalls(); <-s.calls.done }()

	switch {
	case resume != nil:
		s.logf("session %s resumed by a new runner (parked)", sess.ID)
	case goal.followOn():
		s.logf("session %s: follow-on goal %d started", sess.ID, goal.cur.N)
	default:
		s.logf("session %s started", sess.ID)
	}
	wctx, stopWorkers := context.WithCancel(sctx)
	for i := 1; i <= cfg.Workers; i++ {
		s.wg.Add(1)
		go s.workerLoop(wctx, fmt.Sprintf("worker-%d", i))
	}
	s.loop(sctx, ctx, resume != nil)
	stopWatch()
	stopWorkers()
	s.wg.Wait()
	<-watched
	s.wall.Stop()

	bctx := context.WithoutCancel(ctx)
	s.releaseLeftovers(bctx)
	s.closingTurn(ctx, beat)
	res := s.result()
	if err := r.DB.FinishSession(bctx, sess.ID, res.Outcome, res.Detail, runner); err != nil && !errors.Is(err, store.ErrSessionEnded) {
		return res, fmt.Errorf("board: record outcome: %w", err)
	}
	s.logf("session %s ended: %s %s", sess.ID, res.Outcome, res.Detail)
	return res, nil
}

// session is the state of one running session.
type session struct {
	trunc truncNotes // suspected silent truncations for the planner (windowrun.go)
	r     *Runner
	calls *callRecorder // the agents' model-call states, for the viewer
	db    store.JobStore
	sess  store.Session
	cfg   Config
	brief Brief       // what the prompts show, BriefOf(goal, cfg)
	goal  goalRun     // the goal worked on and the goals before it (goals.go)
	seed  *store.Seed // where a seeded copy came from (seeds.go); nil otherwise
	board *Board
	gate  *gate
	poll  time.Duration // how often decisions are checked
	wall  *budget       // the session's wall-time limit; paused while parked

	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
	done   chan workerDone

	factCh chan struct{} // a finding was posted (new_facts rule); buffered 1

	mu      sync.Mutex
	wakeCh  chan struct{}                 // closed and replaced to wake idle workers
	running map[string]context.CancelFunc // task id -> stop its worker run
	live    map[*Agent]bool               // the worker runs going now, for the budget
	fatal   error
	held    int // tool calls held for the person's answer (gate asks)

	// Scheduler state, touched only by the loop goroutine.
	wakes           int
	sinceWake       int
	plannerFailures int
	rejection       string
	// reviewAnswer is the planner's answer a review_limit decision asks
	// the person about.
	reviewAnswer    string
	workerRuns      int
	seen            map[string]bool // decision states acted on (seenKey: an answer, a default, a late answer)
	parked          bool            // waiting for the person (park.go)
	parkedAt        time.Time
	lookedSeq       int64           // the board's last event when the planner's latest wake began
	factsAt         time.Time       // when what the planner is to hear of was first noticed since then; zero when none
	due             wakeReason      // what of that is no fact on the board: answers (dueWake)
	dirSeen         map[string]bool // directions acted on or delivered (guarded by mu: workers deliver)
	outcome, detail string
	answer          string
	closingCalls    int // model calls of the closing turn
}

type workerDone struct {
	taskID string
	status string // the task's status after the run
	runID  string
}

func (s *session) logf(format string, args ...any) {
	if s.r.Log != nil {
		fmt.Fprintf(s.r.Log, format+"\n", args...)
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// event appends a runner event; a failure to record is fatal for the
// session, since the record is the point of the bench.
func (s *session) event(runID, agent, typ string, data map[string]any) {
	b, _ := json.Marshal(data)
	if _, err := s.db.AppendEvent(context.Background(), store.Event{SessionID: s.sess.ID, RunID: runID, Agent: agent, Type: typ, DataJSON: string(b)}); err != nil {
		s.fail(fmt.Errorf("record %s event: %w", typ, err))
	}
}

// fail records the first bench failure and stops the session.
func (s *session) fail(err error) {
	if errors.Is(err, store.ErrSessionEnded) { // not a failure of the bench: watch would have noticed next
		s.cancel(errEndedElsewhere)
		return
	}
	s.mu.Lock()
	if s.fatal == nil {
		s.fatal = err
	}
	s.mu.Unlock()
	s.cancel(err)
}

func (s *session) fatalErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fatal
}

// end sets the outcome once; later calls are ignored.
func (s *session) end(outcome, detail string) {
	if s.outcome == "" {
		s.outcome, s.detail = outcome, detail
	}
}

func (s *session) result() Result {
	work, planner := s.gate.counts()
	return Result{SessionID: s.sess.ID, Outcome: s.outcome, Detail: s.detail, Answer: s.answer,
		PlannerWakes: s.wakes, WorkerRuns: s.workerRuns, ModelCalls: work, PlannerCalls: planner, ClosingCalls: s.closingCalls}
}

// endFromContext sets the outcome after the session context ended: parent is
// the caller's context, whose cancellation means the session was cancelled.
func (s *session) endFromContext(sctx, parent context.Context) {
	cause := context.Cause(sctx)
	switch {
	case s.fatalErr() != nil:
		s.end(OutcomeError, s.fatalErr().Error())
	case errors.As(cause, new(*stopRequest)):
		var sr *stopRequest
		errors.As(cause, &sr)
		s.end(OutcomeCancelled, sr.detail())
	case errors.Is(cause, errEndedElsewhere):
		s.end(OutcomeCancelled, "the session was ended elsewhere")
	case parent.Err() != nil:
		s.end(OutcomeCancelled, "the session was cancelled")
	case errors.Is(cause, errWallTime):
		w := time.Duration(s.cfg.Limits.MaxWallTime)
		detail := fmt.Sprintf("stopped: the session reached its %s limit (max_wall_time %s reached)", limitText(w), w)
		if s.cfg.Escalation.Hold() {
			detail += "; time parked waiting for the person is not counted"
		}
		s.limit(OutcomeLimitWallTime, detail)
	case errors.Is(cause, errModelCalls):
		s.limit(OutcomeLimitModelCalls, fmt.Sprintf("max_model_calls %d reached", s.cfg.Limits.MaxModelCalls))
	case errors.Is(cause, errPlannerCalls):
		s.limit(OutcomeLimitPlannerWakes, plannerCallsText(s.cfg))
	default:
		s.end(OutcomeError, fmt.Sprint("the session stopped: ", cause))
	}
}

func (s *session) limit(outcome, detail string) {
	if s.outcome == "" {
		s.event("", RunnerAgent, EventLimitHit, map[string]any{"limit": outcome, "detail": detail})
	}
	s.end(outcome, detail)
}

// loop is the scheduler: the first plan, then planner wakes by the wake rule
// as workers finish tasks, until an outcome is set or the context ends.
//
// Decisions needed: a task waiting for the person is neither active nor
// finished. While anything waits for an answer (a waiting task or a
// question about the whole plan) and nothing is active, the planner is not
// woken: the loop waits for an answer, a default (checkDecisions applies it
// once the waiting limit passes) or the end of the session by a limit or a
// stop. So a session whose every task waits always ends, by default or by
// limit, and never wakes the planner in a loop.
//
// Under the hold setting a decision has no waiting limit, so the loop parks
// the session instead when nothing else can proceed (updatePark, park.go).
// resumed is true for a parked session taken over by a new runner: there is
// no first plan to make.
func (s *session) loop(sctx, parent context.Context, resumed bool) {
	first := because(CauseStarted, "the session has just started and the board is empty")
	if s.goal.followOn() {
		first.text = fmt.Sprintf("follow-on goal %d has just started; the board holds the earlier goals' work", s.goal.cur.N)
	} else if s.seed != nil {
		first.text = fmt.Sprintf("the session has just started with work carried over from session %s", s.seed.Source)
	}
	if !resumed && s.wakePlanner(sctx, first) {
		s.finishLoop(sctx, parent)
		return
	}
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
loop:
	for s.outcome == "" {
		if sctx.Err() != nil {
			break
		}
		stop, pending := s.checkDecisions(sctx)
		if stop || s.outcome != "" {
			break
		}
		if s.checkDirections(sctx) || s.outcome != "" {
			break
		}
		c, err := s.db.CountTasks(sctx, s.sess.ID)
		if err != nil {
			if sctx.Err() == nil {
				s.fail(fmt.Errorf("count tasks: %w", err))
			}
			break
		}
		if c.Active() == 0 && c.Waiting == 0 && len(pending) == 0 {
			if s.wakePlanner(sctx, because(CauseIdle, "no task is open or being worked on").and(s.due)) {
				break
			}
			continue
		}
		var settled <-chan time.Time
		if s.factWakes() {
			if s.factsAt.IsZero() {
				fresh, err := s.db.SessionEventsOfTypes(sctx, s.sess.ID, s.lookedSeq, 1, s.wakeEvents()...)
				if err != nil {
					if sctx.Err() == nil {
						s.fail(fmt.Errorf("read new facts: %w", err))
					}
					break
				}
				if len(fresh) > 0 {
					s.factsAt = time.Now()
				}
			}
			if !s.factsAt.IsZero() {
				wait := time.Until(s.factsAt.Add(time.Duration(s.cfg.WakeSettle)))
				if wait <= 0 {
					why, err := s.dueWake(sctx)
					if err != nil {
						if sctx.Err() == nil {
							s.fail(err)
						}
						break
					}
					if s.wakePlanner(sctx, why) {
						break
					}
					continue
				}
				settled = time.After(wait)
			}
		}
		// Parked only when no wake is due (factsAt is zero then).
		s.updatePark(c, pending)
		select {
		case <-s.factCh:
		case <-settled:
		case d := <-s.done:
			if d.status != store.TaskDone && d.status != store.TaskFailed {
				continue // released, dropped or waiting: not a completion
			}
			if s.completed(sctx, because(CauseTask, fmt.Sprintf("task %s finished (%s)", d.taskID, d.status), d.taskID)) {
				break loop
			}
		case <-tick.C:
		case <-sctx.Done():
			break loop
		}
	}
	s.finishLoop(sctx, parent)
}

// completed counts a finished task towards the wake rule and wakes the
// planner when the rule says so. It returns true when the session should
// stop.
func (s *session) completed(ctx context.Context, reason wakeReason) bool {
	s.sinceWake++
	if s.shouldWake() {
		// Every N, it is about all that ended since the planner looked.
		if all, err := s.finished(ctx); err == nil && len(all.causes) > 0 && reason.causes[0].Kind == CauseTask {
			reason.causes = all.causes
		}
		return s.wakePlanner(ctx, reason)
	}
	return false
}

// checkDecisions applies the default of every pending decision past its
// waiting limit and acts once on each newly resolved one: a reopened task
// wakes the workers; a task left failed counts as a finished task; an
// answer to the planner's question about the whole plan wakes the planner
// with it. A late answer (to a decision whose default already applied) is
// acted on once more: a task it reopened wakes the workers, and the
// planner is woken with it. It returns the decisions still waiting, and
// stop when the session should stop.
func (s *session) checkDecisions(ctx context.Context) (stop bool, pending []store.Decision) {
	ds, err := s.db.SessionDecisions(ctx, s.sess.ID)
	if err != nil {
		if ctx.Err() == nil {
			s.fail(fmt.Errorf("read decisions: %w", err))
		}
		return true, nil
	}
	runner := store.Actor{Agent: RunnerAgent}
	bctx := context.WithoutCancel(ctx)
	wakes := s.wakes
	defer func() {
		// A planner wake here may have put a new question (a review_limit
		// decision, a planner question), which may even be answered
		// already: read the decisions again, so the loop acts on it or
		// waits for it instead of waking the planner again.
		if !stop && s.wakes != wakes && ctx.Err() == nil {
			stop, pending = s.checkDecisions(ctx)
		}
	}()
	for _, d := range ds {
		if s.goal.followOn() && d.CreatedAt.Before(s.goal.cur.StartedAt) && !(d.Site() != "" && d.AnsweredAt.After(s.goal.cur.StartedAt)) {
			continue // asked under an earlier goal, settled when it ended, or changed before this one began
		}
		if d.Status == store.DecisionPending && !d.Held() && !time.Now().Before(d.WaitUntil) {
			nd, err := s.db.DefaultDecision(bctx, s.sess.ID, d.ID, time.Now(), runner)
			switch {
			case err == nil:
				d = nd
				s.logf("decision %s: nobody answered in time; its default applies", d.ID)
			case errors.Is(err, store.ErrDecisionState) || errors.Is(err, store.ErrSessionEnded):
				if cur, gerr := s.db.GetDecision(bctx, s.sess.ID, d.ID); gerr == nil {
					d = cur // answered (or ended) meanwhile
				}
			default:
				s.fail(fmt.Errorf("apply the default of %s: %w", d.ID, err))
				return true, pending
			}
		}
		if d.Status == store.DecisionPending {
			pending = append(pending, d)
			continue
		}
		if !d.Resolved() || s.seen[seenKey(d)] {
			continue
		}
		s.seen[seenKey(d)] = true
		how := d.AnsweredBy + " answered"
		if d.Status == store.DecisionDefaulted {
			how = "nobody answered in time, so its default applies"
		} else {
			s.unpark(fmt.Sprintf("decision %s was answered by %s", d.ID, d.AnsweredBy))
		}
		if d.Late() || d.Changed() {
			// A late answer: its default already applied (and was acted on).
			// So was the answer to a site request that they now change.
			site := ""
			if d.Site() != "" {
				site = " (the website " + d.Site() + ")"
			}
			late := fmt.Sprintf("decision %s%s, whose default had applied, now has a late answer from %s", d.ID, site, d.AnsweredBy)
			if d.Changed() {
				late = fmt.Sprintf("%s changed their answer on %s (decision %s)", d.AnsweredBy, d.Site(), d.ID)
			}
			s.logf("decision %s: answered late by %s: %s", d.ID, d.AnsweredBy, d.Answer)
			if d.TaskID != "" {
				s.notifyWorkers() // a task the default left failed may be open again
			}
			if s.cfg.Rounds() {
				s.hear(answerCause(d), fmt.Sprintf("%s: %q%s", late, clipText(d.Answer, 200), noteText(d.Note)), d.ID)
			}
			if (d.TaskID == "" || d.Site() != "" || d.Kind == KindPlannerQuestion) && (d.Site() == "" || d.WantedBy(RolePlanner)) {
				if s.wakePlanner(ctx, because(answerCause(d), fmt.Sprintf("%s: %q%s",
					late, clipText(d.Answer, 200), noteText(d.Note)), d.ID)) {
					return true, pending
				}
			}
			continue
		}
		switch {
		case d.Kind == KindReviewLimit:
			if s.reviewLimitAnswered(ctx, d, how) {
				return true, pending
			}
		case d.TaskID != "" && d.FailOption != "" && d.Answer == d.FailOption:
			left := fmt.Sprintf("task %s was left failed (decision %s: %s)", d.TaskID, d.ID, how)
			if s.cfg.Rounds() {
				s.hear(answerCause(d), left, d.ID) // a new fact, with no completion event
			}
			if s.completed(ctx, because(answerCause(d), left, d.ID)) {
				return true, pending
			}
		case d.TaskID != "" && d.Site() == "":
			s.notifyWorkers() // the task is open again
		case d.Kind == KindPlannerQuestion, d.Site() != "":
			if d.Site() != "" {
				s.notifyWorkers() // the task that asked is open again
				if !d.WantedBy(RolePlanner) {
					continue
				}
			}
			if s.wakePlanner(ctx, because(answerCause(d), fmt.Sprintf("your question %s has an answer (%s): %q%s", d.ID, how, clipText(d.Answer, 200), noteText(d.Note)), d.ID)) {
				return true, pending
			}
		}
	}
	return false, pending
}

func (s *session) finishLoop(sctx, parent context.Context) {
	if s.outcome == "" {
		s.endFromContext(sctx, parent)
	}
}

// factWakes reports whether a completion (or, under new_facts, a fact) may
// wake the planner now: under the round-based rules, while more than one
// wake is left (the last is kept for when the work settles, so the planner
// gets a last chance to finish).
func (s *session) factWakes() bool {
	return s.cfg.Rounds() && s.wakes < s.cfg.Limits.MaxPlannerWakes-1
}

// completionEvents are the events of a task completing or failing.
var completionEvents = []string{store.EventTaskCompleted, store.EventTaskAutoCompleted}

// wakeEvents are the events that wake the planner under the session's
// round-based rule: completions, plus findings under new_facts.
func (s *session) wakeEvents() []string {
	if s.cfg.WakeRule == WakeNewFacts {
		return factEvents
	}
	return completionEvents
}

// hear has the planner woken, under a round-based rule, with something that is
// no fact on the board: why says what.
func (s *session) hear(kind, why string, ids ...string) {
	s.due = s.due.and(because(kind, why, ids...))
	if s.factsAt.IsZero() {
		s.factsAt = time.Now()
	}
}

// factLanded is the board's OnFinding hook: it nudges the loop to look.
func (s *session) factLanded() {
	select {
	case s.factCh <- struct{}{}:
	default:
	}
}

// newFacts returns the facts (findings posted, tasks finished) recorded
// since the planner's latest wake began, at most limit of them.
func (s *session) newFacts(ctx context.Context, limit int) ([]store.Event, error) {
	return s.db.SessionEventsOfTypes(ctx, s.sess.ID, s.lookedSeq, limit, factEvents...)
}

func (s *session) shouldWake() bool {
	switch s.cfg.WakeRule {
	case WakeEveryCompletion:
		return true
	case WakeEveryN:
		return s.sinceWake >= s.cfg.WakeEvery
	}
	return false // queue_empty: the loop wakes the planner when nothing is active
}

// wakePlanner runs one planner wake and, when it finished the goal, the
// review. It returns true when the session should stop (an outcome is set or
// the context ended).
func (s *session) wakePlanner(ctx context.Context, why wakeReason) bool {
	for {
		if ctx.Err() != nil {
			return true
		}
		reason := why.text
		s.unpark("the planner is woken: " + reason)
		if s.wakes >= s.cfg.Limits.MaxPlannerWakes {
			s.limit(OutcomeLimitPlannerWakes, fmt.Sprintf("max_planner_wakes %d reached", s.cfg.Limits.MaxPlannerWakes))
			return true
		}
		c, err := s.db.CountTasks(ctx, s.sess.ID)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("count tasks: %w", err))
			}
			return true
		}
		pending, err := s.pendingDecisions(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read decisions: %w", err))
			}
			return true
		}
		s.wakes++
		s.sinceWake = 0
		last := s.cfg.Rounds() && s.wakes == s.cfg.Limits.MaxPlannerWakes
		// Quiet: nothing is active and nothing waits for the person, so a
		// wake that changes nothing means no progress.
		quiet := c.Active() == 0 && c.Waiting == 0 && pending == 0
		agent := &Agent{Role: RolePlanner, Name: RolePlanner, RunID: newRunID(RolePlanner), Wake: s.wakes}
		s.logf("planner wake %d: %s", s.wakes, reason)
		live := s.liveRuns()
		st, err := s.db.GetBoard(ctx, s.sess.ID)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read board: %w", err))
			}
			return true
		}
		report, hasReport, err := s.db.LatestReport(ctx, s.sess.ID, s.goal.cur.N)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read report: %w", err))
			}
			return true
		}
		// What every wake carries besides the board: the budget and the
		// report so far (planreport.go).
		now, err := s.budgetNow(ctx, st, live)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("measure the budget: %w", err))
			}
			return true
		}
		// Recorded once the board and the budget are read, so that the record
		// has what this wake was shown.
		s.event(agent.RunID, agent.Name, EventPlannerWoken, map[string]any{"wake": s.wakes, "reason": reason, "causes": why.causes,
			"open": c.Open, "claimed": c.Claimed, "looked_seq": st.LastSeq, "budget": now.record()})
		budget, reportSoFar := now.Text(), reportText(report, hasReport, s.wakes)
		var msg string
		if s.cfg.Rounds() {
			// The lean wake: what is new since the planner last looked, the
			// round status and a compact board, not the whole history.
			fresh, err := s.newFacts(ctx, 200)
			var rounds []Round
			if err == nil {
				rounds, err = goalRounds(ctx, s.db, s.sess.ID, s.goal)
			}
			if err != nil {
				if ctx.Err() == nil {
					s.fail(fmt.Errorf("read new facts: %w", err))
				}
				return true
			}
			msg = PlannerRoundMessage(briefText(s.brief, RolePlanner), s.wakes, s.cfg.Limits.MaxPlannerWakes, reason, s.rejection,
				budget, reportSoFar, RenderPlannerWake(st, rounds, fresh, s.cfg.PlannerVisibility))
		} else {
			view := RenderBoard(st, s.cfg.PlannerVisibility, Viewer{Role: RolePlanner, Name: agent.Name})
			msg = PlannerMessage(briefText(s.brief, RolePlanner), s.wakes, s.cfg.Limits.MaxPlannerWakes, reason, s.rejection, budget, reportSoFar, view)
		}
		msg += followOnText(s.goal, st, s.wakes == 1)
		msg += seedText(s.seed, s.goal, st, s.wakes == 1)
		s.lookedSeq, s.factsAt, s.due = st.LastSeq, time.Time{}, wakeReason{}
		if last {
			msg += "\n" + PlannerLastWake
		}
		dirs, err := s.newDirections(ctx, "")
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read directions: %w", err))
			}
			return true
		}
		msg += newDirectionsText(dirs) + s.truncationText()
		s.rejection = ""
		system := PlannerSystem(s.cfg.Decomposition, s.cfg.GoalDecider == DeciderReviewer)
		if s.cfg.Rounds() {
			system = PlannerRoundsSystem(s.cfg.Decomposition, s.cfg.GoalDecider == DeciderReviewer, s.cfg.Limits.MaxTasksPerWake, s.cfg.WakeRule == WakeNewFacts)
		}
		system += "\n\n" + PlannerReportSystem + "\n\n" + PlannerBudgetSystem(s.cfg.Limits.Closing())
		if s.cfg.Escalation.Has(EscPlannerDecision) {
			system += "\n\n" + PlannerAskSystem
		}
		s.deliver(ctx, dirs, agent)
		res, ok := s.runAgent(ctx, RolePlanner, agent, system, msg,
			s.board.PlannerTools(agent), map[string]any{"wake": s.wakes})
		if !ok || ctx.Err() != nil {
			return true
		}
		if _, proposed := s.board.Proposal(); last && !proposed {
			s.limit(OutcomeLimitPlannerWakes, fmt.Sprintf("max_planner_wakes %d reached: the planner's last wake did not finish the goal", s.cfg.Limits.MaxPlannerWakes))
			return true
		}
		if res.Reason != harness.ReasonCompleted && !agent.Changed() {
			s.plannerFailures++
			if s.plannerFailures >= s.cfg.Limits.MaxPlannerFailures {
				s.end(OutcomeError, fmt.Sprintf("the planner failed %d times in a row (last: %s %v)", s.plannerFailures, res.Reason, res.Err))
				return true
			}
			if quiet {
				why = because(CauseRetry, fmt.Sprintf("your previous wake ended with %s before finishing; the board is unchanged", res.Reason))
				continue
			}
			return false
		}
		s.plannerFailures = 0
		if summary, ok := s.board.Proposal(); ok {
			if s.cfg.GoalDecider == DeciderPlanner {
				s.answer = summary
				if s.board.NoAnswer() {
					s.end(OutcomeNoAnswer, "the planner finished with an answer that says the goal could not be answered")
				} else {
					s.end(OutcomeGoalMet, "the planner declared the goal met")
				}
				return true
			}
			approved, rejection, stop := s.review(ctx, summary)
			if stop {
				return true
			}
			if approved {
				s.answer = summary
				if s.board.NoAnswer() {
					s.end(OutcomeNoAnswer, "the reviewer approved an answer that says the goal could not be answered")
				} else {
					s.end(OutcomeGoalMet, "the reviewer approved the planner's answer")
				}
				return true
			}
			s.board.withdrawProposal()
			s.rejection = rejection
			if done, stop := s.reviewLimit(ctx, summary, rejection); done {
				return stop
			}
			why = because(CauseRejected, "the reviewer rejected your proposed final answer")
			continue
		}
		if quiet && agent.Added() == 0 && !agent.Asked() {
			// With no budget left for a task there was nothing it could
			// add: the goal ends on the limit, not for want of progress.
			if detail, ok := s.spentOut(ctx, agent); ok {
				s.limit(OutcomeLimitModelCalls, detail)
				return true
			}
			s.end(OutcomeNoProgress, "the planner was woken with no task open or being worked on, and neither added a task nor finished the goal")
			return true
		}
		return false
	}
}

// review runs the reviewer on a proposal. stop is true when the session
// should stop.
func (s *session) review(ctx context.Context, summary string) (approved bool, reason string, stop bool) {
	agent := &Agent{Role: RoleReviewer, Name: RoleReviewer, RunID: newRunID(RoleReviewer)}
	view, _, err := s.board.View(ctx, VisAll, Viewer{Role: RoleReviewer, Name: agent.Name})
	if err != nil {
		if ctx.Err() == nil {
			s.fail(fmt.Errorf("read board: %w", err))
		}
		return false, "", true
	}
	s.logf("reviewer checking the proposed answer")
	system := ReviewerSystem()
	if len(s.cfg.SuccessCriteria) > 0 {
		system += "\n\n" + ReviewerCriteriaSystem
	}
	earlier, err := s.earlierVerdicts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.fail(fmt.Errorf("read earlier verdicts: %w", err))
		}
		return false, "", true
	}
	msg := ReviewerMessage(briefText(s.brief, RoleReviewer), s.cfg.SuccessCriteria, summary, view) + earlierVerdictsText(earlier)
	res, ok := s.runAgent(ctx, RoleReviewer, agent, system, msg, s.board.ReviewerTools(agent), nil)
	if !ok || ctx.Err() != nil {
		return false, "", true
	}
	verdict, why := s.board.Verdict()
	switch verdict {
	case "approved":
		return true, why, false
	case "rejected":
		return false, why, false
	}
	why = fmt.Sprintf("the reviewer gave no verdict (its run ended with %s)", res.Reason)
	s.event(agent.RunID, RunnerAgent, EventGoalRejected, map[string]any{"reason": why, "auto": true})
	return false, why, false
}

// runAgent builds and runs one agent run, recording run_started and
// run_ended events. ok is false when the bench itself failed (the session is
// then stopping).
func (s *session) runAgent(ctx context.Context, role string, a *Agent, system, task string, boardTools []tool.CoreTool, extra map[string]any) (adapter.Result, bool) {
	rc := s.cfg.Role(role)
	if a.closing == nil {
		block, err := s.siteBlock(ctx, role, a.TaskID)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read the session's sites: %w", err))
			}
			return adapter.Result{}, false
		}
		task += block
		if block != "" && role == RolePlanner {
			system += "\n\n" + PlannerSitesSystem
		}
	}
	if s.cfg.HasWeb(role) && a.closing == nil {
		sites, err := s.webSites(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("read the session's sites: %w", err))
			}
			return adapter.Result{}, false
		}
		system += "\n\n" + WebSystem(sites)
	}
	if s.cfg.HasBox(role) && a.closing == nil {
		var sites []string
		if s.cfg.HasNet() {
			var err error
			if sites, err = s.webSites(ctx); err != nil {
				if ctx.Err() == nil {
					s.fail(fmt.Errorf("read the session's sites: %w", err))
				}
				return adapter.Result{}, false
			}
		}
		system += "\n\n" + BoxSystem(s.cfg.Box, s.cfg.Web.Delay, sites)
		// What its commands left running ends with the run, and so with the
		// task: the server tells the box.
		defer func() {
			if a.commands.Load() == 0 {
				return
			}
			if err := s.db.EndCommands(context.WithoutCancel(ctx), s.sess.ID, a.TaskID, a.actor()); err != nil {
				s.logf("%s: could not have its commands ended: %v", a.Name, err)
			}
		}()
	}
	spec, err := s.r.Factory(role, rc)
	if err != nil {
		s.fail(fmt.Errorf("build %s: %w", role, err))
		return adapter.Result{}, false
	}
	// The closing turn has a call allowance and limits of its own, and no
	// file tools (closing.go).
	slots, maxTurns, limit := s.gate, rc.MaxTurns, time.Duration(rc.MaxDuration)
	if c := a.closing; c != nil {
		slots, maxTurns, limit = c.gate, c.maxTurns, c.limit
		spec.Tools = nil
	}
	if a.cap > 0 {
		maxTurns = a.cap // the task's share, whatever the role's setting
	}
	// A task with a scope gets its file tools, and its run's recorded
	// scope, rooted there.
	root, where := s.cfg.Root, whereOf(s.cfg.Root, s.cfg.RootWithin)
	if sc := a.scope; sc != nil {
		if spec.ToolsIn == nil {
			s.fail(fmt.Errorf("build %s: this factory cannot confine a task to %s", role, sc.path))
			return adapter.Result{}, false
		}
		ts, done, err := spec.ToolsIn(sc.dir)
		if err != nil {
			s.fail(fmt.Errorf("build %s: scope %s: %w", role, sc.path, err))
			return adapter.Result{}, false
		}
		defer done()
		spec.Tools, root = ts, sc.abs(s.cfg.Root)
		where = whereOf(root, cmp.Or(s.cfg.RootWithin, s.cfg.Root))
	}
	start := map[string]any{"role": role}
	if a.TaskID != "" {
		start["task_id"] = a.TaskID
	}
	for k, v := range extra {
		start[k] = v
	}
	if a.cap > 0 {
		start["allocated"] = a.cap
	}
	if a.scope != nil {
		start["scope"] = a.scope.path
	}
	win := s.runWindow(ctx, rc, spec.Model, a.RunID)
	start["estimate_ratio"], start["ratio_from"] = win.ratio, win.from
	if win.window > 0 {
		start["context_window"] = win.window
	}
	s.event(a.RunID, a.Name, EventRunStarted, start)
	conf := map[string]any{"session_id": s.sess.ID}
	for k, v := range spec.Extra {
		conf[k] = v
	}
	if a.TaskID != "" {
		conf["task_id"] = a.TaskID
	}
	if a.closing != nil {
		conf["closing"] = true
	}
	if a.scope != nil {
		conf["root"], conf["task_scope"] = root, a.scope.path
	}
	if by := cmp.Or(s.r.StartedBy, s.sess.StartedBy); by != "" {
		conf[fork.ConfigStartedBy] = by
	}
	// A failed file-tool call whose path repeats the folder's own name
	// says so (where.go).
	// File reads that would not fit in the context are cut (window.go).
	tools := append(withWhere(withWindow(spec.Tools), where), boardTools...)
	// A run with a share is told before its last call that it is the last.
	var hook capability.ModelHook
	if a.cap > 0 {
		tools, hook = withLastCall(tools, a), lastCallHook{a}
	}
	// The run's time limit counts running time only: time waiting for a
	// model-call slot (max_concurrent_calls) or for the person's answer to
	// a held tool call does not count. The board enforces it here, so the
	// adapter gets no MaxDuration (its hold ceiling still bounds the run).
	rctx, stopRun := context.WithCancelCause(ctx)
	defer stopRun(nil)
	clock := newBudget(limit, 0, func() { stopRun(errRunTime) })
	defer clock.Stop()
	ri := &runInfo{clock: clock, agent: a, win: win}
	ri.win.onTruncated = func(data map[string]any) {
		data["model"] = spec.Model
		s.event(a.RunID, a.Name, EventContextTruncated, data)
		s.noteTruncation(a, data)
		s.logf("  %s: the model server seems to have cut the context (reported %v input tokens after %v)", a.Name, data["reported_input"], data["reported_input_before"])
	}
	ri.win.onShortened = func(data map[string]any) {
		if a.TaskID != "" {
			data["task_id"] = a.TaskID
		}
		s.event(a.RunID, a.Name, EventReadShortened, data)
	}
	rctx = withRun(rctx, ri)
	// The policy's budget is in estimated tokens: the window and target
	// are scaled by the ratio so they mean real tokens.
	budget := policy.Budget{ContextWindow: win.window, Target: rc.Target}
	if win.ratio > 0 && win.ratio != 1 {
		budget.ContextWindow = int(float64(win.window) / win.ratio)
		budget.Target = int(float64(rc.Target) / win.ratio)
	}
	// The agent's call state (queued for a slot, in a call, neither) is
	// kept for the viewer, written off the call path (callstate.go).
	callState := func(state string) { s.calls.set(a.Name, a.RunID, state) }
	gate := func(c context.Context) (func(), error) {
		if a.cap > 0 && a.callsLeft() <= 0 {
			stopRun(errTaskCalls)
			return nil, errTaskCalls
		}
		clock.Pause()
		defer clock.Resume()
		queued := slots.full()
		if queued {
			callState(store.CallQueued)
		}
		release, err := slots.acquire(c, a)
		if err != nil {
			if queued {
				callState(store.CallIdle)
			}
			return nil, err
		}
		if a.Role == RoleWorker {
			s.calls.setUsed(a.TaskID, a.usedBefore+int(a.calls.Load()))
		}
		callState(store.CallIn)
		return func() {
			release()
			callState(store.CallIdle)
		}, nil
	}
	res, err := adapter.Run(rctx, adapter.Config{
		Provider: cutWatch{Provider: spec.Provider, ri: ri}, Gate: gate, ModelHook: hook, Model: spec.Model, Store: s.db, Policy: spec.Policy,
		// Every tool call goes to the default gate, with the board's
		// approver: what the gate would ask about is held as a decision
		// needed (approver.go), or refused when the brief does not send
		// it back to the person. Nothing asks today.
		ToolGate: capability.Default{Approver: &gateApprover{s: s, a: a}},
		Tools:    tools, System: []string{system}, Task: task,
		Budget:   budget,
		MaxTurns: maxTurns, MaxTokens: rc.MaxTokens,
		NonStreaming: s.cfg.NonStreaming, WorkingDir: root, Temperature: rc.Temperature,
		SessionID: s.sess.ID, AgentRole: role, AgentName: a.Name, Endpoint: spec.Endpoint,
		RunID: a.RunID, Extra: conf,
	})
	res = s.explainEnd(ctx, rctx, res, limit, a.cap)
	endData := map[string]any{"role": role, "reason": string(res.Reason), "calls": res.Calls}
	if a.TaskID != "" {
		endData["task_id"] = a.TaskID
	}
	if a.cap > 0 {
		endData["allocated"] = a.cap
	}
	if res.Err != nil {
		endData["error"] = clipText(res.Err.Error(), 500)
		// A limit or a stop that ended the run, in words, for the viewer.
		if msg := res.Err.Error(); strings.HasPrefix(msg, "stopped: ") {
			endData["stop"] = clipText(msg, 500)
		}
	}
	if spec.Served != nil {
		if ms := spec.Served(); len(ms) > 0 {
			if err := s.db.SetServedModel(context.WithoutCancel(ctx), a.RunID, ms); err == nil {
				endData["served_model"] = strings.Join(ms, ", ")
			}
		}
	}
	callState(store.CallIdle)
	s.event(a.RunID, a.Name, EventRunEnded, endData)
	s.logf("  %s %s: %s, %d calls", a.Name, a.RunID, res.Reason, res.Calls)
	if err != nil {
		if ctx.Err() != nil {
			return res, false // its task was dropped, or the session is ending: not a failure
		}
		s.fail(fmt.Errorf("%s run %s: %w", role, a.RunID, err))
		return res, false
	}
	return res, true
}

// wakeChan returns the channel the next notifyWorkers closes.
func (s *session) wakeChan() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wakeCh
}

// notifyWorkers wakes every idle worker to look for an open task.
func (s *session) notifyWorkers() {
	s.mu.Lock()
	close(s.wakeCh)
	s.wakeCh = make(chan struct{})
	s.mu.Unlock()
}

// taskDropped stops the worker run on a dropped task, if any.
func (s *session) taskDropped(t store.Task) {
	s.mu.Lock()
	stop := s.running[t.ID]
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// workerLoop is one worker of the pool: claim the oldest open task, run it,
// report, repeat; wait for new tasks when none is open.
func (s *session) workerLoop(ctx context.Context, name string) {
	defer s.wg.Done()
	for ctx.Err() == nil {
		wake := s.wakeChan() // taken before the claim, so an add between the two is not missed
		runID := newRunID(name)
		task, ok, err := s.db.ClaimNextTask(ctx, s.sess.ID, name, store.Actor{RunID: runID, Agent: name})
		if err != nil {
			if ctx.Err() == nil {
				s.fail(fmt.Errorf("%s claim: %w", name, err))
			}
			return
		}
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			continue
		}
		d := s.runWorker(ctx, name, runID, task)
		select {
		case s.done <- d:
		case <-ctx.Done():
			return
		}
	}
}

// testHookBeforeSettle, when set (tests only), runs after runWorker has
// reloaded its task and seen it still claimed by the worker, just before it
// writes the settlement: a test can change the task there to force the
// interleaving with a concurrent drop.
var testHookBeforeSettle func(taskID string)

// testHookAfterRegister, when set (tests only), runs after runWorker has
// registered the task's stop function and before it re-reads the task.
var testHookAfterRegister func(taskID string)

// naturalStop reports whether a run's last model call ended because the
// model finished (not cut off by max_tokens, not stopped for a tool call).
func naturalStop(reason string) bool { return reason == "end_turn" || reason == "stop_sequence" }

// runWorker runs one worker on one claimed task and settles the task
// afterwards: a run that ends without completing releases the task back to
// the queue (or marks it failed once it has been claimed max_attempts
// times). Unless strict_completion is set, a run whose last model call stopped
// naturally with a final reply but no complete_task call has that reply
// recorded as the result, as a task_auto_completed event.
//
// The planner may drop the task at any moment, so every write here can find
// the task no longer claimed by this worker. That is a normal race, not a
// failure: the task's current state is accepted.
func (s *session) runWorker(ctx context.Context, name, runID string, task store.Task) workerDone {
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	s.running[task.ID] = stop
	s.workerRuns++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, task.ID)
		s.mu.Unlock()
	}()
	bctx := context.WithoutCancel(ctx)
	if testHookAfterRegister != nil {
		testHookAfterRegister(task.ID)
	}
	// A drop between the claim and registering stop above did not reach
	// this worker: check before spending a model loop on a dead task.
	if t, err := s.db.GetTask(bctx, s.sess.ID, task.ID); err != nil {
		s.fail(fmt.Errorf("reload task %s: %w", task.ID, err))
		return workerDone{taskID: task.ID, runID: runID}
	} else if t.Status != store.TaskClaimed || t.ClaimedBy != name {
		return workerDone{taskID: task.ID, status: t.Status, runID: runID}
	}

	runner := store.Actor{RunID: runID, Agent: RunnerAgent}
	// The task's share, and where it is confined to, before anything runs.
	unready := func(why string, err error) workerDone {
		t := task
		if err == nil {
			t, err = s.db.CompleteTask(bctx, s.sess.ID, task.ID, name, store.TaskFailed, why, nil, runner)
		}
		return s.settled(bctx, runID, task.ID, t, err)
	}
	task, why, err := s.fund(bctx, task, runner)
	if err != nil || why != "" {
		return unready(why, err)
	}
	scope, err := resolveScope(s.cfg.Root, s.cfg.RootWithin, task.Scope)
	if err != nil {
		return unready("the task could not be started: "+err.Error(), nil)
	}
	agent := &Agent{Role: RoleWorker, Name: name, RunID: runID, TaskID: task.ID,
		cap: min(task.CallsLeft(), MaxTaskCalls), usedBefore: task.CallsUsed, scope: scope}
	s.mu.Lock()
	s.live[agent] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.live, agent)
		s.mu.Unlock()
	}()
	view, _, err := s.board.View(wctx, s.cfg.WorkerVisibility, Viewer{Role: RoleWorker, Name: name, TaskID: task.ID})
	var res adapter.Result
	ok := false
	var answers, said string
	if err == nil {
		var ds []store.Decision
		ds, err = s.taskDecisions(wctx, task.ID)
		answers, said = answersText(ds), personSaidText(ds)
	}
	var dirs []store.Direction
	if err == nil {
		dirs, err = s.newDirections(wctx, task.ID)
	}
	if err == nil {
		system := WorkerSystem(s.cfg.WorkersMayAddTasks)
		if s.cfg.Escalation.Has(EscWorkerDecision) {
			system += "\n\n" + WorkerAskSystem
		}
		s.deliver(wctx, dirs, agent)
		res, ok = s.runAgent(wctx, RoleWorker, agent, system,
			WorkerMessage(briefText(scopedBrief(s.brief, s.cfg, scope), RoleWorker), task.ID, task.Title, task.Detail, allowanceText(agent.cap, scope), said, answers, view)+newDirectionsText(dirs),
			s.board.WorkerTools(agent), nil)
	} else if wctx.Err() == nil { // not a drop of this task, nor the session ending
		s.fail(fmt.Errorf("read board: %w", err))
	}

	// What the run used, before its task is settled and its share given up.
	if err := s.db.SetTaskCallsUsed(bctx, s.sess.ID, task.ID, agent.usedBefore+int(agent.calls.Load())); err != nil {
		s.fail(fmt.Errorf("record the calls of task %s: %w", task.ID, err))
		return workerDone{taskID: task.ID, runID: runID}
	}
	s.mu.Lock()
	delete(s.live, agent) // the store's figure is complete now
	s.mu.Unlock()
	t, err := s.db.GetTask(bctx, s.sess.ID, task.ID)
	if err != nil {
		s.fail(fmt.Errorf("reload task %s: %w", task.ID, err))
		return workerDone{taskID: task.ID, runID: runID}
	}
	if t.Status != store.TaskClaimed || t.ClaimedBy != name {
		return workerDone{taskID: task.ID, status: t.Status, runID: runID}
	}
	if testHookBeforeSettle != nil {
		testHookBeforeSettle(task.ID)
	}
	text := strings.TrimSpace(res.Text)
	ranClean := ok && ctx.Err() == nil && wctx.Err() == nil && res.Reason == harness.ReasonCompleted
	switch {
	case ranClean && !s.cfg.StrictCompletion && text != "" && !res.EmptyFinalReply && naturalStop(res.LastStopReason):
		if len([]rune(text)) > maxResultChars {
			text = clipText(text, maxResultChars)
		}
		t, err = s.db.AutoCompleteTask(bctx, s.sess.ID, task.ID, name, text, res.FinalResumed, runner)
	default:
		var why string
		capped := agent.cap > 0 && agent.callsLeft() <= 0 && res.Reason == harness.ReasonMaxTurns
		switch {
		case capped:
			why = fmt.Sprintf("worker run %s ended at its allocation of %d calls without calling complete_task", runID, agent.cap)
		case ranClean && res.EmptyFinalReply:
			why = fmt.Sprintf("worker run %s ended with an empty final reply (no text, no tool call) without calling complete_task", runID)
		case ranClean && res.LastStopReason == "max_tokens":
			why = fmt.Sprintf("worker run %s was cut off (max_tokens) without calling complete_task", runID)
		case ranClean:
			why = fmt.Sprintf("worker run %s ended without calling complete_task (last stop: %s)", runID, res.LastStopReason)
		default:
			why = fmt.Sprintf("worker run %s ended with %s without completing the task", runID, res.Reason)
		}
		if res.Err != nil && !capped {
			why += ": " + clipText(res.Err.Error(), 300)
		}
		attempts, cerr := s.db.TaskClaims(bctx, s.sess.ID, task.ID)
		if cerr != nil {
			err = cerr
			break
		}
		// A question to the person does not use up an attempt: each time a
		// decision reopened the task it gets one more claim.
		resumes, cerr := s.db.TaskResumes(bctx, s.sess.ID, task.ID)
		if cerr != nil {
			err = cerr
			break
		}
		allowed := s.cfg.Limits.MaxAttempts + resumes
		if ctx.Err() == nil && attempts >= allowed {
			failed := fmt.Sprintf("%s (attempt %d of %d; marked failed)", why, attempts, allowed)
			if s.cfg.Escalation.Has(EscTaskFailed) {
				if t, err = s.escalateFailed(bctx, name, runID, task, attempts, failed); err == nil {
					break
				}
				if errors.Is(err, store.ErrTaskState) || errors.Is(err, store.ErrSessionEnded) {
					break
				}
				s.logf("task %s: could not ask the person about its failure (%v); marking it failed", task.ID, err)
			}
			t, err = s.db.CompleteTask(bctx, s.sess.ID, task.ID, name, store.TaskFailed, failed, nil, runner)
		} else {
			// The next attempt takes a fresh share of the budget; without
			// one it is not made. A stopping session makes none.
			if ctx.Err() == nil && t.Calls > 0 {
				var short string
				if _, short, err = s.renew(bctx, t, runner); err != nil {
					break
				}
				if short != "" {
					t, err = s.db.CompleteTask(bctx, s.sess.ID, task.ID, name, store.TaskFailed,
						fmt.Sprintf("%s (attempt %d of %d; not tried again: %s)", why, attempts, allowed, short), nil, runner)
					break
				}
			}
			t, err = s.db.ReleaseTask(bctx, s.sess.ID, task.ID, name, why, runner)
		}
	}
	return s.settled(bctx, runID, task.ID, t, err)
}

// settled is what the loop is told about a claimed task after the write that
// settled it: t as written, or, when err says the task was dropped (or the
// session ended) before the write, what the task is now.
func (s *session) settled(ctx context.Context, runID, taskID string, t store.Task, err error) workerDone {
	if errors.Is(err, store.ErrTaskState) || errors.Is(err, store.ErrSessionEnded) {
		if cur, gerr := s.db.GetTask(ctx, s.sess.ID, taskID); gerr == nil {
			return workerDone{taskID: taskID, status: cur.Status, runID: runID}
		} else {
			err = gerr
		}
	}
	if err != nil {
		s.fail(fmt.Errorf("settle task %s: %w", taskID, err))
	}
	return workerDone{taskID: taskID, status: t.Status, runID: runID}
}

// releaseLeftovers returns any task still claimed when the session stops to
// the open queue, so no task is left held by a worker that is gone.
func (s *session) releaseLeftovers(ctx context.Context) {
	tasks, err := s.db.SessionTasks(ctx, s.sess.ID)
	if err != nil {
		return
	}
	for _, t := range tasks {
		if t.Status == store.TaskClaimed {
			s.db.ReleaseTask(ctx, s.sess.ID, t.ID, t.ClaimedBy, "the session stopped", store.Actor{Agent: RunnerAgent})
		}
	}
}

// gate caps the session's model calls: at most limit work calls (workers and
// the reviewer) and plannerLimit planner calls, and at most conc of all in
// flight at once. It is passed to every run as adapter.Config.Gate, so time
// spent waiting for a slot is not counted in a call's latency, and a call
// refused at a limit is still recorded, with the error. With a plannerLimit
// of 0 the planner's calls count as the others (the closing turn's gate).
type gate struct {
	sem          chan struct{}
	mu           sync.Mutex
	calls        int
	limit        int
	planner      int
	plannerLimit int
	onLimit      func(why error)
}

func newGate(conc, limit, plannerLimit int, onLimit func(why error)) *gate {
	return &gate{sem: make(chan struct{}, conc), limit: limit, plannerLimit: plannerLimit, onLimit: onLimit}
}

// full says every call slot is taken: a call asking now would wait.
func (g *gate) full() bool { return len(g.sem) == cap(g.sem) }

// counts are the calls let through: work calls and planner calls.
func (g *gate) counts() (work, planner int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls, g.planner
}

// acquire waits for a slot and counts a call of a, for the session and for
// the run; past the limit it refuses and stops the session.
func (g *gate) acquire(ctx context.Context, a *Agent) (func(), error) {
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	g.mu.Lock()
	n, limit, why := &g.calls, g.limit, errModelCalls
	if a.Role == RolePlanner && g.plannerLimit > 0 {
		n, limit, why = &g.planner, g.plannerLimit, errPlannerCalls
	}
	if *n >= limit {
		g.mu.Unlock()
		<-g.sem
		g.onLimit(why)
		return nil, why
	}
	*n++
	a.calls.Add(1)
	g.mu.Unlock()
	return func() { <-g.sem }, nil
}

// pendingDecisions counts the session's decisions still waiting for the
// person.
func (s *session) pendingDecisions(ctx context.Context) (int, error) {
	ds, err := s.db.SessionDecisions(ctx, s.sess.ID)
	n := 0
	for _, d := range ds {
		if d.Status == store.DecisionPending {
			n++
		}
	}
	return n, err
}

// taskDecisions returns the decisions about one task, oldest first.
func (s *session) taskDecisions(ctx context.Context, taskID string) ([]store.Decision, error) {
	ds, err := s.db.SessionDecisions(ctx, s.sess.ID)
	var out []store.Decision
	for _, d := range ds {
		if d.Concerns(taskID) {
			out = append(out, d)
		}
	}
	return out, err
}

// escalateFailed puts a task that failed its attempts to the person
// instead of marking it failed: it waits, and the default (after the
// waiting limit) is to leave it failed with the reason failed.
func (s *session) escalateFailed(ctx context.Context, worker, runID string, task store.Task, attempts int, failed string) (store.Task, error) {
	q := fmt.Sprintf("Task %s (%q) did not succeed after %d attempt(s). The last one: %s. Leave it failed, or give it one more try? "+
		"(With a retry you can add an instruction for the worker, for example which tool or approach to use.)",
		task.ID, clipText(task.Title, 200), attempts, clipText(failed, 600))
	_, err := s.db.AskDecision(ctx, store.Decision{SessionID: s.sess.ID, TaskID: task.ID, Kind: KindTaskFailed, Question: q,
		Options: []string{OptionLeaveFailed, OptionTryAgain}, Default: OptionLeaveFailed, FailOption: OptionLeaveFailed,
		Context: clipText(failed, store.MaxDecisionContext-100), WaitUntil: s.board.waitUntil()},
		worker, store.Actor{RunID: runID, Agent: RunnerAgent})
	if err != nil {
		return store.Task{}, err
	}
	return s.db.GetTask(ctx, s.sess.ID, task.ID)
}
