package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/store"
)

// Parking (escalation unanswered "hold"). A decision held for the person
// has no time limit: the task it concerns waits and the rest of the session
// carries on. When nothing else can proceed (no task open or being worked
// on, other than calls held for the person; no planner wake due) and every
// open decision is held, the session parks: the runner records
// session_parked, stops the wall-time clock, makes no model call and wakes
// nobody. It keeps its heartbeat and its stop poll, so a parked session is
// shown as alive and can be stopped. An answer (on time or late) or a
// direction resumes it: session_resumed, and the clock runs again.
//
// The runner process is detached from whoever started it, so closing the
// page or restarting af serve alone does not touch it. If the runner itself
// is gone (its container restarted), the session stays parked with no
// heartbeat: Runner.Resume (af board run --resume) takes it over from the state
// recorded with session_parked, and StopSession ends it at once, saying so.

// budget is a time limit whose clock can be paused: it calls fire once the
// running time (wall time minus paused stretches) reaches total. Pauses
// nest: the clock runs only when every Pause has been matched by a Resume.
type budget struct {
	mu      sync.Mutex
	total   time.Duration
	used    time.Duration // running time before the current stretch
	since   time.Time     // start of the current running stretch; zero while paused
	pauses  int
	timer   *time.Timer
	fire    func()
	stopped bool
}

// newBudget starts a running clock with used already spent.
func newBudget(total, used time.Duration, fire func()) *budget {
	b := &budget{total: total, used: used, fire: fire}
	b.start()
	return b
}

func (b *budget) start() {
	b.since = time.Now()
	b.timer = time.AfterFunc(max(b.total-b.used, 0), b.fire)
}

// Used is the running time so far.
func (b *budget) Used() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.since.IsZero() {
		return b.used
	}
	return b.used + time.Since(b.since)
}

// Pause stops the clock (nested).
func (b *budget) Pause() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pauses++
	if b.pauses == 1 && !b.since.IsZero() {
		b.used += time.Since(b.since)
		b.since = time.Time{}
		b.timer.Stop()
	}
}

// Resume undoes one Pause; the clock runs again when none is left.
func (b *budget) Resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pauses == 0 {
		return
	}
	b.pauses--
	if b.pauses == 0 && !b.stopped {
		b.start()
	}
}

// Stop stops the clock for good.
func (b *budget) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	if b.timer != nil {
		b.timer.Stop()
	}
}

// parkState is the runner's state recorded with session_parked: what a new
// runner needs to carry the session on (Runner.Resume). While a session is
// parked nothing changes it but an answer or a direction, which unpark it.
type parkState struct {
	WallUsedMS      int64  `json:"wall_used_ms"`
	Wakes           int    `json:"wakes"`
	SinceWake       int    `json:"since_wake"`
	PlannerFailures int    `json:"planner_failures"`
	Rejection       string `json:"rejection,omitempty"`
	WorkerRuns      int    `json:"worker_runs"`
	ModelCalls      int    `json:"model_calls"` // work calls: workers and reviewer
	// PlannerCalls are the planner's own. Nil in the state of a session
	// parked before they were told apart: ModelCalls then counts both.
	PlannerCalls *int     `json:"planner_calls,omitempty"`
	LookedSeq    int64    `json:"looked_seq"`
	Seen         []string `json:"seen"`
	DirSeen      []string `json:"dir_seen"`
	// Waiting are the decisions waiting for the person when it parked.
	Waiting []string `json:"waiting"`
}

// seenKey is the key under which the runner records that it acted on a
// decision in a given state: once when it is answered or defaulted, and
// once more when a defaulted decision is answered late, or the person changes
// their answer to a request for a website.
func seenKey(d store.Decision) string {
	k := d.ID + "/" + d.Status
	if d.Changed() {
		k += fmt.Sprintf("/%d", len(d.Answers))
	}
	return k
}

// updatePark parks or unparks the session from the loop's latest counts.
func (s *session) updatePark(c store.TaskCounts, pending []store.Decision) {
	held := s.heldCalls()
	timed := 0
	for _, d := range pending {
		if !d.Held() {
			timed++
		}
	}
	parkable := s.cfg.Escalation.Hold() && c.Active()-held <= 0 && (c.Waiting > 0 || len(pending) > 0 || held > 0) &&
		timed == 0 && s.factsAt.IsZero()
	if parkable {
		s.park(pending)
		return
	}
	switch {
	case c.Active()-held > 0:
		s.unpark("work can go on again (a task is open or being worked on)")
	case timed > 0:
		s.unpark("a decision with a waiting limit is open")
	default:
		s.unpark("the board changed")
	}
}

// park records that the session waits for the person and stops its
// wall-time clock. Parking again while parked does nothing.
func (s *session) park(pending []store.Decision) {
	if s.parked {
		return
	}
	s.parked, s.parkedAt = true, time.Now()
	s.wall.Pause()
	var ids []string
	for _, d := range pending {
		ids = append(ids, d.ID)
	}
	work, planner := s.gate.counts()
	st := parkState{WallUsedMS: s.wall.Used().Milliseconds(), Wakes: s.wakes, SinceWake: s.sinceWake, PlannerFailures: s.plannerFailures,
		Rejection: s.rejection, WorkerRuns: s.workerRuns, ModelCalls: work, PlannerCalls: &planner, LookedSeq: s.lookedSeq, Waiting: ids}
	for k := range s.seen {
		st.Seen = append(st.Seen, k)
	}
	s.mu.Lock()
	for k := range s.dirSeen {
		st.DirSeen = append(st.DirSeen, k)
	}
	s.mu.Unlock()
	data := map[string]any{}
	b, _ := json.Marshal(st)
	json.Unmarshal(b, &data)
	s.event("", RunnerAgent, store.EventSessionParked, data)
	s.logf("session parked: waiting for the person (%s)", strings.Join(ids, ", "))
}

// unpark records that the session carries on and restarts its wall-time
// clock. It does nothing when the session is not parked.
func (s *session) unpark(because string) {
	if !s.parked {
		return
	}
	parkedFor := time.Since(s.parkedAt)
	s.parked = false
	s.wall.Resume()
	s.event("", RunnerAgent, store.EventSessionResumed, map[string]any{"because": because, "parked_ms": parkedFor.Milliseconds()})
	s.logf("session resumed after %s parked: %s", parkedFor.Round(time.Second), because)
}

// holdStarted and holdEnded count tool calls held for the person (gate
// asks), which do not keep the session from parking.
func (s *session) holdStarted() {
	s.mu.Lock()
	s.held++
	s.mu.Unlock()
}

func (s *session) holdEnded() {
	s.mu.Lock()
	s.held--
	s.mu.Unlock()
}

func (s *session) heldCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

// restore sets the scheduler state a parked session recorded.
func (s *session) restore(ctx context.Context, st *parkState) {
	s.wakes, s.sinceWake, s.plannerFailures, s.rejection = st.Wakes, st.SinceWake, st.PlannerFailures, st.Rejection
	s.workerRuns, s.lookedSeq = st.WorkerRuns, st.LookedSeq
	for _, k := range st.Seen {
		s.seen[k] = true
	}
	for _, k := range st.DirSeen {
		s.dirSeen[k] = true
	}
	s.gate.calls = st.ModelCalls
	if st.PlannerCalls != nil {
		s.gate.planner = *st.PlannerCalls
	} else if use, err := s.db.GoalCalls(ctx, s.sess.ID, s.goal.cur.N); err == nil {
		s.gate.planner = use.Planner
		s.gate.calls = max(st.ModelCalls-use.Planner, 0)
	}
}

// Resume takes over a parked session whose runner is gone (for example
// after the container running af serve restarted) and carries it on from
// the state recorded when it parked: still parked, until an answer or a
// direction arrives. It refuses a session that is not parked, or whose
// runner shows signs of life within StalledAfter (default
// DefaultStalledAfter). A session whose runner died during its closing turn
// (closing.go) is not carried on: Resume ends it with the limit that had
// ended the goal. Like Run, the returned error is for failures before
// the session could carry on; every later failure is its outcome.
func (r *Runner) Resume(ctx context.Context, sessionID string) (Result, error) {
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
	stale := r.StalledAfter
	if stale <= 0 {
		stale = DefaultStalledAfter
	}
	if res, ok, err := r.finishClosing(ctx, sess, stale); err != nil {
		return Result{}, fmt.Errorf("board: session %s: %w", sessionID, err)
	} else if ok {
		return res, nil
	}
	ps, err := r.DB.ResumeSession(ctx, sessionID, stale, map[string]any{"pid": os.Getpid()}, store.Actor{Agent: RunnerAgent})
	if err != nil {
		return Result{}, fmt.Errorf("board: session %s: %w", sessionID, err)
	}
	var st parkState
	if err := store.ParkData(ps, &st); err != nil {
		return Result{}, fmt.Errorf("board: session %s: its park record: %w", sessionID, err)
	}
	return r.drive(ctx, sess, cfg, &st)
}
