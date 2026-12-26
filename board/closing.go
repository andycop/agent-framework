package board

// The closing turn. When a goal ends because a limit was reached (model
// calls, wall time, planner wakes, or a used-up task allowance), the
// planner gets one last run, on an allowance of its own
// (limits.closing_calls), to bring its report up to date: reasoning,
// findings, progress and planned next steps. The workers have stopped by
// then, so it sees the final board. It can read the board and write the
// report and nothing else, so the outcome stays the limit that ended the
// goal; the report is what the turn is for.
//
// Its calls are recorded like any run's but, like the planner's other
// calls, not counted against limits.max_model_calls, and its time not against max_wall_time. There is
// no closing turn when the goal was answered, when the reviewer did not
// approve it, when the person stopped the session, or after an error. A
// stop that arrives during the turn ends it at once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/store"
)

// Closing-turn events.
const (
	// EventClosingStarted: the closing turn started; data: goal, limit (the
	// outcome the goal ends with), detail, calls (its allowance).
	EventClosingStarted = "closing_started"
	// EventClosingEnded: it ended; data: goal, limit, calls (used),
	// report_version (the version it wrote, 0 when none) and note.
	EventClosingEnded = "closing_ended"
)

// closingMaxTime bounds the closing turn, below the planner's max_duration.
const closingMaxTime = 5 * time.Minute

// errClosingCalls ends the closing turn at its own call allowance.
var errClosingCalls = errors.New("board: the closing turn's model call limit was reached")

// closingRun is what makes a planner run the closing turn: a call gate of
// its own and tighter limits (runAgent). Such a run gets no file tools.
type closingRun struct {
	gate     *gate
	maxTurns int
	limit    time.Duration
}

// ClosingTools returns the board tools of the planner's closing turn.
func (b *Board) ClosingTools(a *Agent) []tool.CoreTool {
	return []tool.CoreTool{b.updateReportTool(a), b.readBoardTool(a, b.Config.PlannerVisibility), b.searchBoardTool(a)}
}

// closingDue reports whether the way the goal ended calls for a closing
// turn: a limit, or no progress with the task allowance used up (the one
// way the task limit ends a goal).
func (s *session) closingDue(ctx context.Context) bool {
	if s.cfg.Limits.Closing() == 0 || s.fatalErr() != nil {
		return false
	}
	switch s.outcome {
	case OutcomeLimitModelCalls, OutcomeLimitWallTime, OutcomeLimitPlannerWakes:
		return true
	case OutcomeNoProgress:
		st, err := s.db.GetBoard(ctx, s.sess.ID)
		return err == nil && s.tasksUsed(st) >= s.cfg.Limits.MaxTasks
	}
	return false
}

// closingTurn runs the closing turn if one is due and adds what came of it
// to the outcome's detail; the outcome itself never changes. It is called
// once the loop has ended, the workers have stopped and their tasks are
// released. parent is the caller's context: the session's own is over.
func (s *session) closingTurn(parent context.Context, beat time.Duration) {
	bctx := context.WithoutCancel(parent)
	if !s.closingDue(bctx) {
		return
	}
	note := func(text string) { s.detail += "; " + text }
	if parent.Err() != nil {
		note("no closing report: the session was cancelled before the closing turn")
		return
	}
	switch st, err := s.db.StopState(bctx, s.sess.ID); {
	case err != nil:
		note("no closing report: could not read the session's state: " + err.Error())
		return
	case st.Ended:
		return
	case st.Requested:
		note("no closing report: a stop was requested")
		return
	}

	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	s.cancel = cancel // a stop during the turn, or a bench failure, ends it
	watchCtx, stopWatch := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { s.watch(watchCtx, s.poll, beat); close(watched) }()
	defer func() { stopWatch(); <-watched }()

	calls := s.cfg.Limits.Closing()
	s.event("", RunnerAgent, EventClosingStarted, map[string]any{"goal": s.goal.cur.N, "limit": s.outcome, "detail": s.detail, "calls": calls})
	s.logf("closing turn: the planner writes its report (at most %d model calls)", calls)
	version, used, why := s.runClosing(ctx, calls, cancel)
	s.closingCalls = used
	text := ""
	switch {
	case version > 0 && why == "":
		text = fmt.Sprintf("a closing report was written (version %d)", version)
	case version > 0:
		text = fmt.Sprintf("a closing report was written (version %d), and then the closing turn ended early: %s", version, why)
	case why == "":
		text = "the closing turn wrote no report"
	default:
		text = "the closing turn wrote no report: " + why
	}
	note(text)
	s.event("", RunnerAgent, EventClosingEnded, map[string]any{"goal": s.goal.cur.N, "limit": s.outcome, "calls": used, "report_version": version, "note": text})
}

// runClosing runs the planner's closing turn and returns the version of the
// report it wrote (0: none), the model calls it made, and why it ended
// early or failed ("" when it did not).
func (s *session) runClosing(ctx context.Context, calls int, cancel context.CancelCauseFunc) (version, used int, why string) {
	rc := s.cfg.Role(RolePlanner)
	limit := closingMaxTime
	if d := time.Duration(rc.MaxDuration); d > 0 {
		limit = min(limit, d)
	}
	turns := calls
	if rc.MaxTurns > 0 {
		turns = min(turns, rc.MaxTurns)
	}
	g := newGate(1, calls, 0, func(error) { cancel(errClosingCalls) })
	// It is numbered as the wake after the last one, so the report it writes
	// can be told from the last wake's.
	agent := &Agent{Role: RolePlanner, Name: RolePlanner, RunID: newRunID(RolePlanner), Wake: s.wakes + 1,
		closing: &closingRun{gate: g, maxTurns: turns, limit: limit}}

	st, err := s.db.GetBoard(ctx, s.sess.ID)
	if err != nil {
		return 0, 0, "could not read the board: " + err.Error()
	}
	report, ok, err := s.db.LatestReport(ctx, s.sess.ID, s.goal.cur.N)
	if err != nil {
		return 0, 0, "could not read the report: " + err.Error()
	}
	fresh, err := s.newFacts(ctx, 500)
	if err != nil {
		return 0, 0, "could not read the new facts: " + err.Error()
	}
	reached := s.detail
	if s.outcome == OutcomeNoProgress {
		reached = fmt.Sprintf("all %d tasks the goal may have were used (max_tasks) and none is open", s.cfg.Limits.MaxTasks)
	}
	msg := PlannerClosingMessage(briefText(s.brief, RolePlanner), reached, calls, reportText(report, ok, 1),
		renderClosingBoard(st, s.goal, fresh, s.cfg.PlannerVisibility))
	res, _ := s.runAgent(ctx, RolePlanner, agent, PlannerClosingSystem(calls), msg, s.board.ClosingTools(agent), map[string]any{"closing": true})
	used, _ = g.counts()
	if agent.reports.Load() > 0 {
		if r, ok, err := s.db.LatestReport(context.WithoutCancel(ctx), s.sess.ID, s.goal.cur.N); err == nil && ok {
			version = r.Version
		}
	}
	switch {
	case s.fatalErr() != nil:
		why = clipText(s.fatalErr().Error(), 300)
	case res.Err != nil:
		why = clipText(res.Err.Error(), 300)
	case version == 0:
		why = fmt.Sprintf("its run ended with %s", res.Reason)
	}
	return version, used, why
}

// closingLeft returns the closing turn a runner started for the session's
// current goal and did not live to end the session after: the outcome and
// detail to end it with. ok is false when none was started.
func closingLeft(ctx context.Context, db store.JobStore, id string) (outcome, detail string, ok bool, err error) {
	g, err := db.CurrentGoal(ctx, id)
	if err != nil {
		return "", "", false, err
	}
	evs, err := db.SessionEventsOfTypes(ctx, id, g.StartSeq, 1, EventClosingStarted)
	if err != nil || len(evs) == 0 {
		return "", "", false, err
	}
	var d struct {
		Limit  string `json:"limit"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(evs[0].DataJSON), &d); err != nil || d.Limit == "" {
		return "", "", false, err
	}
	detail = d.Detail + "; the runner stopped during the closing turn"
	if r, has, err := db.LatestReport(ctx, id, g.N); err == nil && has && r.Closing {
		detail += fmt.Sprintf(", after it had written its report (version %d)", r.Version)
	}
	return d.Limit, detail, true, nil
}

// finishClosing ends a session whose runner died during the closing turn,
// with the limit that had ended the goal. It never runs a second closing
// turn. ok is false when there is no such turn to finish.
func (r *Runner) finishClosing(ctx context.Context, sess store.Session, stale time.Duration) (res Result, ok bool, err error) {
	st, err := r.DB.StopState(ctx, sess.ID)
	if err != nil || st.Ended {
		return Result{}, false, err // Resume says why an ended session cannot be resumed
	}
	outcome, detail, ok, err := closingLeft(ctx, r.DB, sess.ID)
	if err != nil || !ok {
		return Result{}, false, err
	}
	if age := time.Since(st.LastBeat); !st.LastBeat.IsZero() && age < stale {
		return Result{}, true, fmt.Errorf("%w: its runner (pid %d) showed signs of life %s ago; it is in its closing turn", store.ErrNotResumable,
			st.RunnerPID, age.Round(time.Second))
	}
	if _, err := r.DB.EndSession(ctx, sess.ID, outcome, detail, store.Actor{Agent: RunnerAgent}); err != nil {
		return Result{}, true, err
	}
	return Result{SessionID: sess.ID, Outcome: outcome, Detail: detail}, true, nil
}

// Caps of the closing turn's board: every finding is shown, the more there
// are the shorter each.
const (
	closingTaskChars       = 400
	closingFindingMinChars = 150
)

// renderClosingBoard renders the final board for the closing turn: one or
// two lines per task and every finding, those the planner has not seen yet
// (fresh, facts since its last wake) marked NEW. Findings share what room
// the view has, so that none is left out.
func renderClosingBoard(st store.BoardState, g goalRun, fresh []store.Event, vis string) string {
	isNew := map[string]bool{}
	for _, e := range fresh {
		var d struct {
			FindingID string `json:"finding_id"`
			TaskID    string `json:"task_id"`
		}
		json.Unmarshal([]byte(e.DataJSON), &d)
		if e.Type == store.EventFindingPosted {
			isNew[d.FindingID] = true
		} else {
			isNew[d.TaskID] = true
		}
	}
	mark := func(id string) string {
		if isNew[id] {
			return "NEW "
		}
		return ""
	}
	var b strings.Builder
	b.WriteString("\nTHE FINAL BOARD (task states are the board's own record; results and findings are what agents claim, in their own words). " +
		"NEW marks what came in since your last wake.\n")
	fmt.Fprintf(&b, "TASKS (%d; one still open was never done):\n", len(st.Tasks))
	for _, t := range st.Tasks {
		from := ""
		switch {
		case t.Carried():
			from = " [carried over from session " + t.Origin + "]"
		case t.Goal > 0 && t.Goal < g.cur.N:
			from = fmt.Sprintf(" [added for goal %d]", t.Goal)
		}
		fmt.Fprintf(&b, "- %s%s [%s] %s%s\n", mark(t.ID), t.ID, statusWord(t.Status), clipText(oneLine(t.Title), 160), from)
		if vis == VisAll && strings.TrimSpace(t.Result) != "" {
			fmt.Fprintf(&b, "    result: %s\n", clipText(oneLine(t.Result), closingTaskChars))
		}
	}
	writeDecisions(&b, st.Decisions, vis, Viewer{Role: RolePlanner})
	writeDirections(&b, st.Directions, vis, Viewer{Role: RolePlanner})
	if vis == VisTitles {
		return b.String()
	}
	var shown []store.Finding
	var retracted []string
	for _, f := range st.Findings {
		if f.Retracted() {
			retracted = append(retracted, f.ID)
		} else {
			shown = append(shown, f)
		}
	}
	each := viewFindingChars
	if len(shown) > 0 {
		each = min(each, max(closingFindingMinChars, (viewMaxChars-b.Len())/len(shown)))
	}
	fmt.Fprintf(&b, "\nFINDINGS (%d", len(shown))
	if len(retracted) > 0 {
		fmt.Fprintf(&b, "; retracted, do not rely on them: %s", strings.Join(retracted, ", "))
	}
	b.WriteString("; long ones are cut here: read_board and search_board reach more):\n")
	for _, f := range shown {
		on := ""
		if f.TaskID != "" {
			on = " on " + f.TaskID
		}
		fmt.Fprintf(&b, "- %s%s by %s%s: %s\n", mark(f.ID), f.ID, f.Author, on, clipText(oneLine(f.Text), each))
	}
	return b.String()
}
