package board

// The work budget: limits.max_model_calls, the model calls the workers and
// the reviewer may make for one goal. The planner's own calls are not
// counted against it (they have a limit of their own, max_planner_calls,
// and the closing allowance). The planner decides where it is spent: every task it
// adds is given a share (add_task's calls), the most calls the worker may
// make on it. The shares of tasks in flight are reserved; what a task does
// not use comes back when it ends, and a retry takes a fresh share.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

const (
	// MinTaskCalls is the least a task can be given: one call to look, one
	// to report.
	MinTaskCalls = 2
	// MaxTaskCalls is the most one task can be given, whatever is left in
	// the budget.
	MaxTaskCalls = 100
)

// WorkBudget is where a goal's work budget stands.
type WorkBudget struct {
	Goal     int
	Total    int // limits.max_model_calls
	Spent    int // calls made by workers and the reviewer
	Reserved int // set aside for tasks in flight and not used yet
	InFlight int // the tasks it is set aside for
	// Planner and Closing are the planner's calls, on ordinary wakes and in
	// the closing turn. They are not part of Total.
	Planner int
	Closing int
}

// Free is what can still be given to a task.
func (w WorkBudget) Free() int { return max(w.Total-w.Spent-w.Reserved, 0) }

// reserve adds what is set aside for the tasks in flight, leaving out the
// task except.
func (w *WorkBudget) reserve(tasks []store.Task, except string) {
	for _, t := range tasks {
		if t.InFlight() && !t.Carried() && t.ID != except {
			w.Reserved += t.CallsLeft()
			w.InFlight++
		}
	}
}

// Line is the budget in one line, for people.
func (w WorkBudget) Line() string {
	s := fmt.Sprintf("work budget (workers and reviewer): %d of %d calls spent, %d reserved by %d task(s) in flight, %d free; planner: %d calls, not counted",
		w.Spent, w.Total, w.Reserved, w.InFlight, w.Free(), w.Planner)
	if w.Closing > 0 {
		s += fmt.Sprintf("; closing turn: %d", w.Closing)
	}
	return s
}

// LoadWorkBudget reads where the budget of a session's goal n stands from
// the store's records. cfg is the session's configuration. A session from
// before the work budget reads the same way: its limits.max_model_calls is
// now the limit of work calls, and its planner's calls are told apart by
// their runs.
func LoadWorkBudget(ctx context.Context, db store.JobStore, sessionID string, n int, cfg Config, tasks []store.Task, running bool) (WorkBudget, error) {
	use, err := db.GoalCalls(ctx, sessionID, n)
	if err != nil {
		return WorkBudget{}, err
	}
	w := WorkBudget{Goal: n, Total: cfg.Limits.MaxModelCalls, Spent: use.Work, Planner: use.Planner, Closing: use.Closing}
	if running {
		w.reserve(tasks, "")
	}
	return w, nil
}

// SessionWork is LoadWorkBudget for a session's current goal, from what is
// stored; false when the session's configuration cannot be read.
func SessionWork(ctx context.Context, db store.JobStore, s store.Session, tasks []store.Task) (WorkBudget, bool, error) {
	cfg, err := ParseConfig(s.ConfigJSON)
	if err != nil {
		return WorkBudget{}, false, nil
	}
	g, err := db.CurrentGoal(ctx, s.ID)
	if err != nil {
		return WorkBudget{}, false, err
	}
	w, err := LoadWorkBudget(ctx, db, s.ID, g.N, cfg, tasks, s.EndedAt.IsZero())
	return w, err == nil, err
}

// workNow is where the budget stands, leaving out what is set aside for the
// task except ("" for none): measured by the runner when there is one, else
// read from the store.
func (b *Board) workNow(ctx context.Context, except string) (WorkBudget, error) {
	if b.Work != nil {
		return b.Work(ctx, except)
	}
	g, err := b.DB.CurrentGoal(ctx, b.SessionID)
	if err != nil {
		return WorkBudget{}, err
	}
	w, err := LoadWorkBudget(ctx, b.DB, b.SessionID, g.N, b.Config, nil, false)
	if err != nil {
		return w, err
	}
	tasks, err := b.DB.SessionTasks(ctx, b.SessionID)
	w.reserve(tasks, except)
	return w, err
}

// checkShare refuses a share the budget cannot give, with the figures. The
// caller holds workMu until the task that takes the share is stored.
// replaces is the task a replacement stands in for, whose unused calls come
// back first.
func (b *Board) checkShare(ctx context.Context, a *Agent, name string, calls *int, replaces string) error {
	w, err := b.workNow(ctx, replaces)
	if err != nil {
		return err
	}
	left := fmt.Sprintf("work budget left to allocate: %d", w.Free())
	switch {
	case calls == nil:
		return fmt.Errorf("%s is required: the most model calls the worker may spend on this task, %d or more; %s", name, MinTaskCalls, left)
	case *calls < MinTaskCalls:
		return fmt.Errorf("%s is %d; a task needs at least %d (one to look, one to report); %s", name, *calls, MinTaskCalls, left)
	case *calls > w.Free():
		a.short.Store(true)
		return fmt.Errorf("%s; this task asks for %d. Of the %d work calls, %d are spent and %d are reserved by %d task(s) in flight",
			left, *calls, w.Total, w.Spent, w.Reserved, w.InFlight)
	case *calls > MaxTaskCalls:
		return fmt.Errorf("%s is %d; one task may be given at most %d; %s", name, *calls, MaxTaskCalls, left)
	}
	return nil
}

// leftText says what is left to allocate, after a task was added ("" when it
// cannot be read). The caller holds workMu.
func (b *Board) leftText(ctx context.Context) string {
	w, err := b.workNow(ctx, "")
	if err != nil {
		return ""
	}
	return fmt.Sprintf(" Work budget left to allocate: %d.", w.Free())
}

// workNow measures the goal's budget while it runs: the calls are the
// gate's own count, and a worker's run in progress is counted to its latest
// call.
func (s *session) workNow(ctx context.Context, except string) (WorkBudget, error) {
	live := s.liveRuns()
	tasks, err := s.db.SessionTasks(ctx, s.sess.ID)
	if err != nil {
		return WorkBudget{}, err
	}
	return s.measure(tasks, live, except), nil
}

// liveRuns is the worker runs going now, by task. It is taken before the
// tasks it is measured with are read: a run that ends in between is then
// still counted, and one that ended before has its final figure in the store.
func (s *session) liveRuns() map[string]*Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := map[string]*Agent{}
	for a := range s.live {
		live[a.TaskID] = a
	}
	return live
}

// measure is where the budget stands with these tasks. It brings the
// CallsUsed of those with a live run up to date in tasks itself: the store's
// figure is written off the call path and can be behind what is spent.
func (s *session) measure(tasks []store.Task, live map[string]*Agent, except string) WorkBudget {
	w := WorkBudget{Goal: s.goal.cur.N, Total: s.cfg.Limits.MaxModelCalls}
	s.gate.mu.Lock() // calls are counted under it, for the run and for the session
	defer s.gate.mu.Unlock()
	w.Spent, w.Planner = s.gate.calls, s.gate.planner
	for i := range tasks {
		t := &tasks[i]
		a := live[t.ID]
		if a == nil || a.cap == 0 {
			continue
		}
		t.CallsUsed = a.usedBefore + int(a.calls.Load())
		// A worker that has reported still has its closing line to say:
		// one call stays set aside until it has.
		if at := a.reportedAt.Load(); at > 0 && !t.InFlight() && t.ID != except && a.calls.Load() < at && t.CallsLeft() > 0 {
			w.Reserved++
		}
	}
	w.reserve(tasks, except)
	return w
}

// renew gives a task's next attempt a fresh share, if the budget has it.
// When it does not, why says so with the figures.
func (s *session) renew(ctx context.Context, t store.Task, a store.Actor) (nt store.Task, why string, err error) {
	s.board.workMu.Lock()
	defer s.board.workMu.Unlock()
	w, err := s.workNow(ctx, t.ID)
	if err != nil {
		return t, "", err
	}
	if w.Free() < t.Calls {
		return t, fmt.Sprintf("another attempt needs %d work calls and the work budget left to allocate is %d", t.Calls, w.Free()), nil
	}
	nt, err = s.db.RenewTaskCalls(ctx, s.sess.ID, t.ID, a)
	return nt, "", err
}

// fund readies a claimed task's share for a worker run. A first attempt, and
// a retry the runner already renewed, has its share. One that took up its
// task again after a question, or that the person reopened, gets a fresh
// one, or carries on with what it has left when the budget has no more. why
// is set when neither is enough for a run.
func (s *session) fund(ctx context.Context, t store.Task, a store.Actor) (store.Task, string, error) {
	if t.Calls == 0 || t.CallsLeft() >= t.Calls {
		return t, "", nil
	}
	nt, why, err := s.renew(ctx, t, a)
	if err != nil || why == "" || t.CallsLeft() >= MinTaskCalls {
		return nt, "", err
	}
	return t, fmt.Sprintf("not started again: %s (%d left from its earlier attempt)", why, t.CallsLeft()), nil
}

// spentOut reports whether a planner that did nothing had no choice: what
// is left of the budget is too little for any task, or for the one it asked
// for.
func (s *session) spentOut(ctx context.Context, a *Agent) (detail string, ok bool) {
	w, err := s.workNow(ctx, "")
	if err != nil {
		return "", false
	}
	d := fmt.Sprintf("max_model_calls %d reached: %d work calls made, and the %d left are too few for ", w.Total, w.Spent, w.Free())
	switch {
	case w.Free() < MinTaskCalls:
		return d + "another task", true
	case a.short.Load():
		return d + "the task the planner asked for", true
	}
	return "", false
}

// errTaskCalls ends a worker run at its task's share.
var errTaskCalls = errors.New("board: the run used all the model calls its task was given")

// errPlannerCalls ends a session whose planner used all its own calls,
// however they were made.
var errPlannerCalls = errors.New("board: the planner used all its model calls for this goal")

// PlannerCallLimit is the most model calls the planner's ordinary wakes may
// make for one goal: max_planner_calls, or what its wakes can take
// (max_planner_wakes times planner.max_turns) when that is less. It is held
// by the runner's gate, so it also counts the calls that are not turns
// (replies resumed after a cut-off, a context policy's own calls).
func PlannerCallLimit(c Config) int {
	return min(cmp.Or(c.Limits.MaxPlannerCalls, DefaultPlannerCalls), c.Limits.MaxPlannerWakes*c.Planner.MaxTurns)
}

// plannerCallsText says which limit PlannerCallLimit is.
func plannerCallsText(c Config) string {
	n := PlannerCallLimit(c)
	if n < c.Limits.MaxPlannerCalls {
		return fmt.Sprintf("the planner used all %d model calls its wakes allow (max_planner_wakes %d, each of at most %d turns)",
			n, c.Limits.MaxPlannerWakes, c.Planner.MaxTurns)
	}
	return fmt.Sprintf("max_planner_calls %d reached: the planner used all its own model calls for this goal", n)
}

// SessionCallLimit is an upper bound on the model calls of one goal of a
// session, every agent included: the work budget, the planner's calls and
// the closing turn, each a hard limit in the runner.
func SessionCallLimit(c Config) int {
	return c.Limits.MaxModelCalls + PlannerCallLimit(c) + c.Limits.Closing()
}

// callsLeft is how many calls a run with a share has left.
func (a *Agent) callsLeft() int { return a.cap - int(a.calls.Load()) }

// lastCallHook keeps a run's last call for the model: a context policy's own
// call that would take it is refused, and the policy falls back to what it
// does without one.
type lastCallHook struct{ a *Agent }

func (h lastCallHook) BeforeModelCall(_ context.Context, c capability.ModelCall) error {
	if c.Aux && h.a.callsLeft() <= 1 {
		return errors.New("the run's last model call is kept for the worker")
	}
	return nil
}

// lastCallTool wraps the tools of a run with a share, so that the result
// that comes before the run's last call says it is the last.
type lastCallTool struct {
	tool.CoreTool
	a    *Agent
	told *atomic.Bool
}

func withLastCall(ts []tool.CoreTool, a *Agent) []tool.CoreTool {
	told := new(atomic.Bool)
	out := make([]tool.CoreTool, len(ts))
	for i, t := range ts {
		out[i] = &lastCallTool{CoreTool: t, a: a, told: told}
	}
	return out
}

// lastCallNote is what a worker is told before its last call.
func lastCallNote(calls int) string {
	return fmt.Sprintf("NOTE FROM THE BOARD: you have ONE model call left of the %d for this task. Use it to call complete_task with what you have "+
		"established (you can post findings in the same reply). Your run ends after it.", calls)
}

func (t *lastCallTool) Unwrap() tool.CoreTool { return t.CoreTool }
func (t *lastCallTool) AcceptsRawInput() bool {
	r, ok := t.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}

func (t *lastCallTool) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	res, err := t.CoreTool.Call(ctx, in, tc)
	if err == nil && t.a.callsLeft() == 1 && !t.a.completed.Load() && t.told.CompareAndSwap(false, true) {
		res.Content = append(res.Content, llm.TextBlock("\n"+lastCallNote(t.a.cap)))
	}
	return res, err
}

// taskScope is the part of the session's folder a task is confined to.
type taskScope struct {
	path string // as stored on the task, relative to the session's folder
	dir  string // the folder the file tools are rooted at, relative to the session's; "." for the folder itself
	file string // the one file, by its name in dir; "" when the scope is a folder
}

// resolveScope checks that scope names a file or folder inside root and
// returns where a run confined to it works. "" and the folder itself mean
// no scope (nil). It accepts the names the planner's tools accept, and a
// path that repeats the folder's own name (where.go).
func resolveScope(root, within, scope string) (*taskScope, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return nil, nil
	}
	if root == "" {
		return nil, errors.New("this session has no folder to take a scope from")
	}
	r, err := tools.NewRoot(root, tools.Limits{})
	if err != nil {
		return nil, fmt.Errorf("the session's folder cannot be read")
	}
	defer r.Close()
	rel, err := r.Resolve(scope)
	if err != nil {
		if rest, ok := whereOf(root, within).strip(scope); ok {
			if rel2, err2 := r.Resolve(rest); err2 == nil {
				rel, err = rel2, nil
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("scope %q: %w. Give a file or folder inside the folder the team reads, as your file tools name it, or leave scope out", scope, err)
	}
	if rel == "." {
		return nil, nil
	}
	fi, err := os.Stat(filepath.Join(r.Dir(), filepath.FromSlash(rel)))
	if err != nil {
		return nil, fmt.Errorf("scope %q cannot be read", scope)
	}
	if fi.IsDir() {
		return &taskScope{path: rel, dir: rel}, nil
	}
	dir, file := ".", rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		dir, file = rel[:i], rel[i+1:]
	}
	return &taskScope{path: rel, dir: dir, file: file}, nil
}

// stored is the scope as it is kept on the task ("" for nil).
func (t *taskScope) stored() string {
	if t == nil {
		return ""
	}
	return t.path
}

// abs is the folder a run confined to the scope works in.
func (t *taskScope) abs(root string) string { return filepath.Join(root, filepath.FromSlash(t.dir)) }

// scopedBrief is the brief as a worker confined to sc sees it: the folder
// and how its paths are named are the scope's.
func scopedBrief(b Brief, cfg Config, sc *taskScope) Brief {
	if sc == nil {
		return b
	}
	dir := sc.abs(cfg.Root)
	b.Where = whereOf(dir, cmpOr(cfg.RootWithin, cfg.Root)).text(b.Goal)
	if t, err := capability.FolderTarget("corpus", dir); err == nil {
		b.Scope.Targets = []capability.Target{t}
	}
	return b
}

// allowanceText is the part of a worker's message that says what its task
// may spend (calls 0: no share, so nothing is said) and read.
func allowanceText(calls int, sc *taskScope) string {
	var b strings.Builder
	if calls > 0 {
		fmt.Fprintf(&b, "\nYOUR ALLOWANCE: You have at most %d model calls for this task; each of your replies is one. Post findings as you go, "+
			"and keep your last call for complete_task: your run ends when the calls are used, and only what is on the board stays.\n", calls)
	}
	switch {
	case sc == nil:
	case sc.file != "":
		fmt.Fprintf(&b, "\nYOUR SCOPE: this task is confined to the file %s of the team's folder. Your file tools read the folder it is in: "+
			"the file is ./%s here. Read that file only; nothing outside its folder can be opened.\n", sc.path, sc.file)
	default:
		fmt.Fprintf(&b, "\nYOUR SCOPE: this task is confined to the folder %s/ of the team's folder. Your file tools read only that folder: "+
			"it is '.' here, so %s/NAME is ./NAME. Nothing outside it can be opened.\n", sc.path, sc.path)
	}
	return b.String()
}

// shareNote is a task's share and scope in a few words, for the planner's
// view of the board; "" when it has neither.
func shareNote(t store.Task) string {
	var parts []string
	if t.CallsAllocated > 0 {
		parts = append(parts, fmt.Sprintf("used %d of %d calls", t.CallsUsed, t.CallsAllocated))
	}
	if t.Scope != "" {
		parts = append(parts, "scope "+t.Scope)
	}
	if len(parts) == 0 {
		return ""
	}
	return " {" + strings.Join(parts, "; ") + "}"
}

// taskCost is one line of the budget's table: what an ended task was given,
// used and found.
type taskCost struct {
	ID, Status                string
	Allocated, Used, Findings int
}

// maxCostRows caps the budget's table of ended tasks.
const maxCostRows = 12

// taskCosts lists the ended tasks of the goal, most recent first: every one
// done or failed, and a dropped or invalidated one that used calls.
func taskCosts(st store.BoardState, goal int) []taskCost {
	found := map[string]int{}
	for _, f := range st.Findings {
		if !f.Retracted() {
			found[f.TaskID]++
		}
	}
	var ended []store.Task
	for _, t := range st.Tasks {
		if t.Carried() || (t.Goal != goal && t.Goal != 0) || t.InFlight() {
			continue
		}
		if t.Status == store.TaskDone || t.Status == store.TaskFailed || t.CallsUsed > 0 {
			ended = append(ended, t)
		}
	}
	sort.SliceStable(ended, func(i, j int) bool { return ended[i].DoneAt.After(ended[j].DoneAt) })
	out := make([]taskCost, len(ended))
	for i, t := range ended {
		out[i] = taskCost{ID: t.ID, Status: t.Status, Allocated: t.CallsAllocated, Used: t.CallsUsed, Findings: found[t.ID]}
	}
	return out
}
