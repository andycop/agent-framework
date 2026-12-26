package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Kind is what a job is, which decides the requests it may make. The bits
// are for the table below; a Scope has exactly one.
type Kind uint8

const (
	KindRun    Kind = 1 << iota // af run: one run
	KindFork                    // af fork: runs forked from one parent run
	KindChat                    // af chat: one turn of a conversation
	KindStart                   // af board run ID --detach: starts a session's runner
	KindRunner                  // the runner of one session

	anyKind = KindRun | KindFork | KindChat | KindStart | KindRunner
	// kindsWithRuns make model calls, so they record runs.
	kindsWithRuns = KindRun | KindFork | KindChat | KindRunner
)

func (k Kind) String() string {
	switch k {
	case KindRun:
		return "run"
	case KindFork:
		return "fork"
	case KindChat:
		return "chat"
	case KindStart:
		return "session start"
	case KindRunner:
		return "session runner"
	}
	return fmt.Sprintf("kind %d", uint8(k))
}

// Scope is what one job may touch. The server makes it from the job's own
// arguments when it starts the job, and it grows only with what the job
// creates. It belongs to one channel (Serve) and is not safe to share.
//
// It also holds what the server knows of the job, and records in place of
// whatever the job says: who started it, and which run it is.
type Scope struct {
	name string
	kind Kind
	job  string // the number of the job it is, for the record of refusals

	refusals store.RefusalLog

	session string // start and runner: the one session
	parent  string // fork: the run forked; chat: the turn it continues
	group   string // fork: the group it was asked to join

	runs   map[string]bool // runs it created, or (runner) found in its session
	reads  map[string]bool // other runs it may read
	groups map[string]bool // groups it created

	startedBy string         // the start label
	unpriced  []string       // models of the start that have no price
	answer    *Answer        // chat: the person's answer the turn was started with, until it is recorded
	message   string         // chat: the person's message
	config    *string        // start: the settings the draft must still have
	carries   Carries        // chat: what a copy of a session carries
	run       string         // chat: the run it created last, its own
	drafts    int            // chat: drafts it made
	maxDrafts int            // and may make
	directed  map[string]int // chat: directions it gave, by session

	claims  int       // run ids it has announced (guarded by the server's lock)
	events  int       // runner: events in the session, once counted
	written int       // runner: bytes it has put on the board
	total   int       // bytes of everything it has asked to write
	most    int       // and may (maxJobBytes)
	edits   int       // fork: edits recorded
	made    int       // runs it created
	workers int       // runner: how many workers its session has, once read
	beat    time.Time // runner: the last heartbeat stored, and its number
	beatSeq int64
	told    bool // start: it has recorded that the runner was launched

	mu sync.Mutex
	// took is set once the job has the session it was started for: a runner
	// has started or resumed it, the job that starts a runner has run the
	// draft or the goal. Until then it may only read.
	took bool
	goal int       // runner: the goal it works on
	over time.Time // runner: when that goal was seen to have ended
}

// Answer is the person's answer to a session's question, as the server was
// given it, to be recorded by a chat job at the start of its turn.
type Answer struct {
	Session, Decision string
	Answer, Note      string
}

// Carries works out the goals of a session, with their answers, that a copy
// of it with its board carries (board.SeedGoals).
type Carries func(ctx context.Context, db store.JobStore, session string) ([]store.SeedGoal, error)

// Message is the person's message to a chat turn, the one source of the
// words it may record as theirs, and carries what its copies of sessions
// are given.
func (s *Scope) Message(text string, carries Carries) *Scope {
	s.message, s.carries = text, carries
	return s
}

// StartedBy sets the start label recorded with what the job creates.
func (s *Scope) StartedBy(label string) *Scope {
	s.startedBy = label
	return s
}

// Job sets the number the server knows the job by.
func (s *Scope) Job(id string) *Scope {
	s.job = id
	return s
}

// Unpriced names the models the server had no price for, to be recorded with
// the job's runs and the session it starts.
func (s *Scope) Unpriced(models []string) *Scope {
	s.unpriced = models
	return s
}

// Runs fixes the settings, as stored, that the draft is run with: money was
// reserved for those, so a draft changed since is not run.
func (s *Scope) Runs(configJSON string) *Scope {
	s.config = &configJSON
	return s
}

// Drafts sets how many drafts a chat turn may make (1 unless set).
func (s *Scope) Drafts(n int) *Scope {
	s.maxDrafts = n
	return s
}

// Records lets a chat record one answer as the person's: this one.
func (s *Scope) Records(a Answer) *Scope {
	s.answer = &a
	return s
}

// has reports whether the job has taken its session on (Scope.took).
func (s *Scope) has() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.took
}

// take notes that it has: for a runner, to work on the goal in l.
func (s *Scope) take(l store.Life) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.took, s.goal = true, l.Goal
}

// life notes the state of a runner's session. open reports whether the
// runner may go on writing to it; over is when the goal the runner works on
// was first seen to have ended. A runner that has seen its goal end is
// finished, also when the session is run again: that goal has a runner of
// its own.
func (s *Scope) life(l store.Life) (open bool, over time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.over.IsZero():
	case s.goal != 0 && (l.Ended || l.Goal != s.goal):
		s.over = time.Now()
	case l.Ended:
		return false, time.Time{} // not started again yet
	default:
		s.goal = l.Goal
	}
	return s.over.IsZero(), s.over
}

// Goal is the goal a runner works, or worked, on; 0 before it has taken its
// session on.
func (s *Scope) Goal() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal
}

// works reports whether goal is the one the runner works on.
func (s *Scope) works(goal int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal == goal
}

func newScope(k Kind, name string) *Scope {
	return &Scope{kind: k, name: name, runs: map[string]bool{}, reads: map[string]bool{}, groups: map[string]bool{}, maxDrafts: 1,
		directed: map[string]int{}, most: maxJobBytes}
}

// RunScope is an af run job's: the runs it creates. name identifies the job
// in the server's log.
func RunScope(name string) *Scope { return newScope(KindRun, name) }

// ForkScope is an af fork job's: it reads the parent run and that run's
// session, and writes the runs and the group it creates, or the group it was
// asked to join ("" for none).
func ForkScope(name, parent, group string) *Scope {
	s := newScope(KindFork, name)
	s.parent, s.group = parent, group
	if parent != "" {
		s.reads[parent] = true
	}
	return s
}

// ChatScope is an af chat job's: its own run, and to read, the earlier turns
// of the conversation it continues ("" for a new one). The chat agent works
// on sessions for the person by the id it is given, so it may read any
// session, prepare drafts, and give any session a direction, an answer or a
// goal. It is not limited further here.
func ChatScope(name, continues string) *Scope {
	s := newScope(KindChat, name)
	s.parent = continues
	if continues != "" {
		s.reads[continues] = true
	}
	return s
}

// StartScope is the scope of the short job that starts a session's runner.
func StartScope(name, session string) *Scope {
	s := newScope(KindStart, name)
	s.session = session
	return s
}

// RunnerScope is a session runner's: that session and the runs in it.
func RunnerScope(name, session string) *Scope {
	s := newScope(KindRunner, name)
	s.session = session
	return s
}

func (s *Scope) String() string {
	if s.session != "" {
		return fmt.Sprintf("%s (%s of %s)", s.name, s.kind, s.session)
	}
	return fmt.Sprintf("%s (%s)", s.name, s.kind)
}

// refusef is a refusal. It may quote what the job sent, so it is clipped.
func refusef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, clip(fmt.Sprintf(format, args...), maxLogText-100))
}

// call is one request being checked: its decoded arguments, which its check
// may change, and its scope.
type call struct {
	ctx context.Context
	srv *Server
	db  *store.DB // for reading
	s   *Scope
	in  []reflect.Value
	// size is the request's, in bytes.
	size int
	// ended is the refusal for a runner whose session's goal has ended, and
	// life the state it was seen in.
	ended error
	life  *store.Life
	// instead, when set by the check, are the results to send without doing
	// the operation.
	instead []reflect.Value
}

func (c *call) args(i int) any   { return c.in[i].Interface() }
func (c *call) str(i int) string { return c.in[i].String() }
func (c *call) set(i int, x any) { c.in[i].Set(reflect.ValueOf(x)) }

// open checks that a write comes at a time when the job may write. A job
// started for a session has it first (Scope.took); a runner then writes
// while its session's goal is open, and while the session has room. How its
// last calls went (late) may still be recorded for a while after.
func (c *call) open(m method) error {
	if m.read || c.s.kind != KindRunner && c.s.kind != KindStart {
		return nil
	}
	if !c.s.has() {
		if m.takes || m.ends && c.abandoned() {
			return nil
		}
		return refusef("session %q has not been started by this job", c.s.session)
	}
	if c.s.kind != KindRunner {
		return nil
	}
	l, err := c.sessionLife()
	if err != nil {
		return err
	}
	if open, _ := c.s.life(l); !open {
		c.ended = fmt.Errorf("%w: %w (outcome %s)", refusef("session %q has ended", c.s.session), store.ErrSessionEnded, l.Outcome)
	}
	switch {
	case m.late:
		return nil
	case c.ended != nil:
		return c.ended
	case m.ends:
		return nil
	}
	return c.room()
}

// sessionLife is the state of the job's session, read once per request.
func (c *call) sessionLife() (store.Life, error) {
	if c.life == nil {
		l, err := c.db.SessionLife(c.ctx, c.s.session)
		if err != nil {
			return l, err
		}
		c.life = &l
	}
	return *c.life, nil
}

// abandoned reports whether the session's runner has been silent for as long
// as lets another take it over. A new runner ends such a session, without
// taking it over, when the old one died in its closing turn.
func (c *call) abandoned() bool {
	st, err := c.db.StopState(c.ctx, c.s.session)
	return err == nil && c.s.kind == KindRunner && st.Started && time.Since(st.LastBeat) >= time.Duration(c.srv.staleAfter.Load())
}

// quota counts what a write asks the server to keep, of any kind of job and
// at any time, and refuses it once the job has written all it may. Only the
// end of its session is still recorded then. (room is the smaller limit on
// what goes on a session's board.)
func (c *call) quota(m method) error {
	if m.read {
		return nil
	}
	least := 0
	for i, v := range c.in {
		switch x := v.Interface().(type) {
		case []ledger.Row:
			least += len(x) * leastRecord
		case []policy.Decision: // each is kept with the run's id, argument 0
			least += len(x) * (leastRecord + len(c.str(i-2)))
		case store.Call:
			least += len(x.View) * leastView
		case store.Provenance:
			least += (len(x.Components) + len(x.Scope)) * leastRecord
		}
	}
	c.s.total = min(c.s.total, maxNumber) + max(c.size, least)
	if c.s.total > c.s.most && !m.ends {
		return refusef("this job has written %d MiB, the most it may", c.s.most>>20)
	}
	return nil
}

// room counts one more event of the runner's session, and what the request
// puts on the board, if it has room.
func (c *call) room() (err error) {
	if c.s.events == 0 || c.s.events >= maxSessionEvents {
		if c.s.events, err = c.db.CountEvents(c.ctx, c.s.session); err != nil {
			return err
		}
	}
	if c.s.events++; c.s.events > maxSessionEvents {
		return refusef("session %q has %d events, the most it may hold", c.s.session, maxSessionEvents)
	}
	if c.s.written += c.size; c.s.written > maxBoardBytes {
		return refusef("this runner has written %d MiB to its session's board, the most it may", maxBoardBytes>>20)
	}
	return nil
}

// ownRun allows a run the job created, and for a runner one recorded in its
// session since the goal it works on started: the runs of earlier goals are
// finished, and paid for.
func (c *call) ownRun(id string) error {
	own, _, err := c.lookRun(id)
	if err != nil {
		return err
	}
	if !own {
		return refusef("run %q is not this job's", id)
	}
	return nil
}

// lookRun reports whether run id is the job's own and whether it exists.
func (c *call) lookRun(id string) (own, exists bool, err error) {
	if c.s.runs[id] {
		return true, true, nil
	}
	r, err := c.db.FindRun(c.ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if c.s.kind == KindRunner && r.SessionID != "" && r.SessionID == c.s.session {
		l, err := c.sessionLife()
		if err != nil {
			return false, false, err
		}
		if c.s.works(l.Goal) && !r.StartedAt.Before(l.Since) {
			c.s.runs[id] = true
			return true, true, nil
		}
	}
	return false, true, nil
}

// namesRun allows a run id given as who acted: none, the job's own, or for a
// runner one not recorded yet (a worker claims its task before its run
// begins). Such an id is then that runner's: other jobs can see it in the
// session's events, and may not record a run under it.
func (c *call) namesRun(id string) error {
	if id == "" || c.s.runs[id] {
		return nil
	}
	if c.s.kind == KindRunner {
		if err := newID("run", id); err != nil {
			return err
		}
		if err := c.srv.claim(id, c.s); err != nil {
			return err
		}
	}
	own, exists, err := c.lookRun(id)
	if err != nil || own || !exists && c.s.kind == KindRunner {
		return err
	}
	c.srv.unclaim(id, c.s)
	return refusef("run %q is not this job's", id)
}

// actor checks who acted: in which run, and for a runner which of its
// agents. The other jobs' names are the server's to write.
func (c *call) actor(a store.Actor) error {
	if err := c.agent(a.Agent); err != nil {
		return err
	}
	return c.namesRun(a.RunID)
}

// The names a session's agents go by (board.RolePlanner and so on, and
// board.RunnerAgent for the runner itself), and the most workers a session
// may have.
const (
	plannerAgent  = "planner"
	workerRole    = "worker"
	reviewerAgent = "reviewer"
	runnerAgent   = "runner"
	maxWorkers    = 32
)

// agent allows a runner the names its session's settings define: the
// planner, the reviewer, the runner itself, and worker-1 to worker-N. No
// name is recorded as none.
func (c *call) agent(name string) error {
	if c.s.kind != KindRunner {
		return nil
	}
	switch name {
	case "", plannerAgent, reviewerAgent, runnerAgent:
		return nil
	}
	if n, ok := strings.CutPrefix(name, workerRole+"-"); ok {
		i, err := strconv.Atoi(n)
		if err == nil && i >= 1 && i <= maxWorkers && strconv.Itoa(i) == n {
			if c.s.workers == 0 {
				l, err := c.limits()
				if err != nil {
					return err
				}
				if c.s.workers = l.Workers; c.s.workers < 1 || c.s.workers > maxWorkers {
					c.s.workers = maxWorkers
				}
			}
			if i <= c.s.workers {
				return nil
			}
		}
	}
	return refusef("%q is not one of this session's agents", name)
}

// readRun allows the job's own runs and those its scope reads. An id no run
// has is not found, here and not by the store: a run may be made in between.
func (c *call) readRun(id string) error {
	own, exists, err := c.lookRun(id)
	if err != nil {
		return err
	}
	if exists && c.s.reads[id] {
		return nil
	}
	if !exists {
		return store.ErrNotFound
	}
	if !own {
		return refusef("run %q is not one this job may read", id)
	}
	return nil
}

// session allows the job's own session; a chat may act on any.
func (c *call) session(id string) error {
	if c.s.kind == KindChat {
		return nil
	}
	if c.s.session == "" || id != c.s.session {
		return refusef("session %q is not this job's", id)
	}
	return nil
}

func (c *call) groupOf(id string) error {
	if id == "" || (id != c.s.group && !c.s.groups[id]) {
		return refusef("group %q is not this job's", id)
	}
	return nil
}

// events checks the events sent with a new session: about that session, by
// this job.
func (c *call) events(sessionID string, evs []store.Event) error {
	for _, e := range evs {
		if e.SessionID != "" && e.SessionID != sessionID {
			return refusef("an event for session %q with session %q", e.SessionID, sessionID)
		}
		if err := c.event(e); err != nil {
			return err
		}
	}
	return nil
}

// storeEvents are the event types the store writes itself, as part of the
// operation they record. An event sent on its own may not claim to be one: a
// runner cannot append that the person answered a decision, or stopped the
// session. The runner's own records among them are left out (heartbeat,
// parked, resumed).
var storeEvents = map[string]bool{
	store.EventSessionCreated: true, store.EventSessionStarted: true, store.EventSessionEnded: true, store.EventSessionGrouped: true,
	store.EventSessionSeeded: true, store.EventRunnerResumed: true, store.EventStopRequested: true,
	store.EventTaskAdded: true, store.EventTaskClaimed: true, store.EventTaskReleased: true, store.EventTaskCompleted: true,
	store.EventTaskAutoCompleted: true, store.EventTaskDropped: true, store.EventTaskInvalidated: true, store.EventTaskWaiting: true,
	store.EventTaskCallsRenewed: true,
	store.EventTaskReopened:     true, store.EventFindingPosted: true, store.EventFindingRetracted: true, store.EventReportUpdated: true,
	store.EventDecisionNeeded: true, store.EventDecisionAnswered: true, store.EventDecisionDefaulted: true, store.EventDecisionCancelled: true,
	store.EventSiteNeeded: true, store.EventSiteSeen: true, store.EventSiteClosed: true, store.EventSiteReopened: true,
	store.EventDirectionPosted: true, store.EventDirectionDelivered: true, store.EventDraftChanged: true, store.EventDraftRun: true,
	store.EventGoalAdded: true, store.EventGoalDeleted: true, store.EventGoalStarted: true, store.EventGoalEnded: true,
	store.EventPriceNote: true, store.EventWebFetch: true, store.EventNameLookup: true, store.EventHostCheck: true, store.EventCommand: true, store.EventWebConnection: true,
}

func (c *call) event(e store.Event) error {
	if storeEvents[e.Type] {
		return refusef("a %s event is recorded only by the operation itself", e.Type)
	}
	if len(e.DataJSON) > maxEvent {
		return refusef("an event of %d bytes, at most %d", len(e.DataJSON), maxEvent)
	}
	if len(e.Type) > maxID {
		return refusef("an event with a type of %d bytes, at most %d", len(e.Type), maxID)
	}
	return c.actor(store.Actor{RunID: e.RunID, Agent: e.Agent})
}

// chatRun is the run a chat job acts in. A chat has made its run before its
// model can ask for anything.
func (c *call) chatRun() (string, error) {
	if c.s.run == "" {
		return "", refusef("a chat acts in a run of its own, and has none yet")
	}
	return c.s.run, nil
}

// asChat records what a chat does as the chat agent's, for the person, in
// its run: the actor is argument i and, if by is not negative, the name kept
// with it argument by. Whatever the job says there is replaced.
func (c *call) asChat(i, by int) error {
	run, err := c.chatRun()
	if err != nil {
		return err
	}
	c.set(i, store.Actor{RunID: run, Agent: chatAgent})
	if by >= 0 {
		c.set(by, store.ChatBy(run))
	}
	return nil
}

const chatAgent = "chat" // board.RoleChat

// draft checks a session a chat creates (argument 0), with its events
// (argument i): a copy of session source, or of none.
func (c *call) draft(i int, source string) error {
	sess := c.args(0).(store.Session)
	run, err := c.chatRun()
	if err != nil {
		return err
	}
	switch {
	case !sess.Draft:
		return refusef("a chat prepares drafts; the person runs them")
	case sess.GroupID != "" || sess.ParentSessionID != "":
		return refusef("a draft in group %q under session %q", sess.GroupID, sess.ParentSessionID)
	case c.s.drafts >= c.s.maxDrafts:
		return refusef("this message has made %d drafts, the most it may", c.s.drafts)
	}
	if err := newID("session", sess.ID); err != nil {
		return err
	}
	if evs, err := c.db.CountEvents(c.ctx, sess.ID); err != nil {
		return err
	} else if evs > 0 {
		return refusef("session id %q has been used", sess.ID)
	}
	sess.StartedBy, sess.BriefSetBy, sess.CopiedFrom = c.s.startedBy, store.ChatBy(run), source
	c.set(0, sess)
	evs := c.args(i).([]store.Event)
	if len(evs) > 10 {
		return refusef("%d events with a session", len(evs))
	}
	for j := range evs {
		if err := c.namesRun(evs[j].RunID); err != nil {
			return err
		}
		evs[j].RunID, evs[j].Agent = run, chatAgent
	}
	return c.events(sess.ID, evs)
}

// said keeps argument i, words a chat gives as the person's, only if they
// are in the person's message; otherwise the message itself is recorded.
func (c *call) said(i int) {
	plain := func(s string) string {
		s = strings.NewReplacer("\u201c", `"`, "\u201d", `"`, "\u2018", "'", "\u2019", "'").Replace(s)
		return strings.ToLower(strings.Trim(strings.Join(strings.Fields(s), " "), `"'. `))
	}
	if q := plain(c.str(i)); q != "" && strings.Contains(plain(c.s.message), q) {
		return
	}
	c.set(i, clip(strings.TrimSpace(c.s.message), maxSaid))
}

// maxSaid is how much of the person's message is recorded with a goal or a
// copy (bytes; board.maxPersonSaid is as many characters).
const maxSaid = 500

func madeDraft(c *call, _ []reflect.Value) { c.s.drafts++ }

// starter is the actor of the job that starts a session's runner, and who
// it does it for.
func starter(c *call) error {
	if err := c.session(c.str(0)); err != nil {
		return err
	}
	c.set(1, store.StarterBy(c.s.startedBy))
	c.set(2, store.Actor{Agent: starterAgent})
	return nil
}

// starterOfDraft is starter for a draft, which is run only with the settings
// the job was started for (Scope.Runs).
func starterOfDraft(c *call) error {
	if err := starter(c); err != nil {
		return err
	}
	if c.s.config != nil {
		err := reflect.Zero(reflect.TypeFor[error]())
		if e := c.srv.db.RunDraftAs(c.ctx, c.str(0), *c.s.config, c.str(1), c.args(2).(store.Actor)); e != nil {
			err = reflect.ValueOf(e)
		}
		c.instead = []reflect.Value{err}
	}
	return nil
}

// ran notes that the draft or the goal has been run.
func ran(c *call, out []reflect.Value) {
	c.s.take(store.Life{})
	notePrices(c, out)
}

// notePrices records on the session just started that a model has no price.
// The start stands without it.
func notePrices(c *call, _ []reflect.Value) {
	if note := store.PriceNote(c.s.unpriced); note != "" {
		data, _ := json.Marshal(map[string]string{"note": note})
		c.srv.db.AppendEvent(c.ctx, store.Event{SessionID: c.str(0), Agent: "af serve", Type: store.EventPriceNote, DataJSON: string(data)})
	}
}

// eventsLimit checks how many events are asked for, argument i.
func eventsLimit(i int, check func(*call) error) func(*call) error {
	return func(c *call) error {
		if err := upTo("a read of events", c.args(i).(int), maxEventsRead); err != nil {
			return err
		}
		return check(c)
	}
}

// method is one request: the store operation, the kinds of job that may ask
// for it, the check on what it touches, and what the job owns once it is
// done.
type method struct {
	fn    any
	kinds Kind
	read  bool // only reads: it uses the read-only handle
	takes bool // takes the session on, before which a job may write nothing
	late  bool // a runner may still send it once its session has ended
	ends  bool // ends the session: it may be sent however full the session is
	check func(*call) error
	done  func(*call, []reflect.Value)
}

// Checks shared by several requests.
func runArg(c *call) error     { return c.ownRun(c.str(0)) }
func readArg(c *call) error    { return c.readRun(c.str(0)) }
func sessionArg(c *call) error { return c.session(c.str(0)) }

// sessionActor checks a session operation's session (its first argument)
// and its actor (its last).
func sessionActor(c *call) error {
	if err := c.session(c.str(0)); err != nil {
		return err
	}
	return c.actor(c.args(len(c.in) - 1).(store.Actor))
}

// addsTo checks an operation that adds something to a session.
func (c *call) addsTo(sessionID, runID string, a store.Actor) error {
	if err := c.session(sessionID); err != nil {
		return err
	}
	if err := c.namesRun(runID); err != nil {
		return err
	}
	return c.actor(a)
}

const (
	onSession = KindChat | KindRunner // reads of one session
	runner    = KindRunner
)

// methods is every request there is. A name not here, or not for the job's
// kind, is refused.
var methods = map[string]method{
	// One run's record.
	"CreateRunWith": {fn: (*store.DB).CreateRunWith, kinds: kindsWithRuns, check: checkCreateRun, done: func(c *call, _ []reflect.Value) {
		id := c.args(0).(store.Run).ID
		c.srv.unclaim(id, c.s)
		c.s.runs[id], c.s.run = true, id
		c.s.made++
	}},
	"FinishRun": {fn: (*store.DB).FinishRun, late: true, kinds: kindsWithRuns, check: func(c *call) error {
		c.set(1, time.Now())
		return runArg(c)
	}},
	"AppendRows": {fn: (*store.DB).AppendRows, late: true, kinds: kindsWithRuns, check: func(c *call) error {
		for _, r := range c.args(0).([]ledger.Row) {
			if err := c.ownRun(r.RunID); err != nil {
				return err
			}
		}
		return nil
	}},
	"RecordDecisions": {fn: (*store.DB).RecordDecisions, late: true, kinds: kindsWithRuns, check: runArg},
	"RecordCall": {fn: (*store.DB).RecordCall, late: true, kinds: kindsWithRuns, check: func(c *call) (err error) {
		x := c.args(0).(store.Call)
		if err := c.ownRun(x.RunID); err != nil {
			return err
		}
		if err := tokens(x.InputTokens, x.OutputTokens, x.CachedTokens, &x.EstViewTokens, &x.EstFullTokens, &x.EstOverheadTokens); err != nil {
			return err
		}
		x.StartedAt, err = began(x.Latency)
		c.set(0, x)
		return err
	}},
	"RecordAuxCall": {fn: (*store.DB).RecordAuxCall, late: true, kinds: kindsWithRuns, check: func(c *call) (err error) {
		x := c.args(0).(store.AuxCall)
		if err := c.ownRun(x.RunID); err != nil {
			return err
		}
		if err := tokens(x.InputTokens, x.OutputTokens); err != nil {
			return err
		}
		x.StartedAt, err = began(x.Latency)
		c.set(0, x)
		return err
	}},
	"RecordGateDecision": {fn: (*store.DB).RecordGateDecision, late: true, kinds: kindsWithRuns, check: func(c *call) error {
		return c.ownRun(c.args(0).(store.GateDecision).RunID)
	}},
	"MergeRunConfig": {fn: (*store.DB).MergeRunConfig, late: true, kinds: kindsWithRuns, check: func(c *call) error {
		for _, k := range []string{startedByKey, store.PriceNoteKey} { // the server's own
			delete(c.args(1).(map[string]any), k)
		}
		return runArg(c)
	}},
	"SetServedModel": {fn: (*store.DB).SetServedModel, late: true, kinds: kindsWithRuns, check: func(c *call) error {
		if err := upTo("a number of served models", len(c.args(1).([]string)), 50); err != nil {
			return err
		}
		return runArg(c)
	}},

	// Reading a run.
	"GetRun":     {fn: (*store.DB).GetRun, read: true, kinds: KindFork, check: readArg},
	"FindRun":    {fn: (*store.DB).FindRun, read: true, kinds: KindFork | KindChat, check: readArg},
	"Rows":       {fn: (*store.DB).Rows, read: true, kinds: KindFork | KindChat, check: readArg},
	"RowsAtStep": {fn: (*store.DB).RowsAtStep, read: true, kinds: KindFork, check: readArg},
	"Calls":      {fn: (*store.DB).Calls, read: true, kinds: KindFork, check: readArg},
	"CallAt":     {fn: (*store.DB).CallAt, read: true, kinds: KindFork, check: readArg},
	"Decisions":  {fn: (*store.DB).Decisions, read: true, kinds: KindFork, check: readArg},
	// A chat's lineage is its conversation: a run can only be created with
	// the continued turn as its parent, so the chain is the server's own
	// record. The turns become readable.
	"RunLineage": {fn: (*store.DB).RunLineage, read: true, kinds: KindChat, check: readArg, done: func(c *call, out []reflect.Value) {
		for _, r := range out[0].Interface().([]store.Run) {
			// Only a chat records runs in this role, so nothing else can be
			// made to look like a turn of the conversation.
			if r.AgentRole == chatAgent {
				c.s.reads[r.ID] = true
			}
		}
	}},
	"RunEvents": {fn: (*store.DB).RunEvents, read: true, kinds: KindChat, check: eventsLimit(1, readArg)},
	// Ratios of estimated to reported tokens over earlier calls of one
	// model, from any run: numbers only.
	"ModelCalibrations": {fn: (*store.DB).ModelCalibrations, read: true, kinds: kindsWithRuns, check: func(c *call) error {
		return upTo("a number of calibrations", c.args(2).(int), 1000)
	}},

	// Fork groups.
	"CreateGroup": {fn: (*store.DB).CreateGroup, kinds: KindFork, check: func(c *call) error {
		g := c.args(0).(store.Group)
		if err := newID("group", g.ID); err != nil {
			return err
		}
		if len(c.s.groups) >= maxGroups {
			return refusef("this job has made %d groups, the most it may", len(c.s.groups))
		}
		if g.ParentRunID != "" {
			if err := c.readRun(g.ParentRunID); err != nil {
				return err
			}
		}
		js, err := startedBy(g.SpecJSON, c.s.startedBy)
		g.SpecJSON, g.CreatedAt = js, time.Now()
		c.set(0, g)
		return err
	}, done: func(c *call, _ []reflect.Value) {
		c.s.groups[c.args(0).(store.Group).ID] = true
	}},
	"GetGroup": {fn: (*store.DB).GetGroup, read: true, kinds: KindFork, check: func(c *call) error { return c.groupOf(c.str(0)) }},
	"RecordGroupEdit": {fn: (*store.DB).RecordGroupEdit, kinds: KindFork, check: func(c *call) error {
		if c.s.edits++; c.s.edits > maxEdits {
			return refusef("this job has recorded %d edits, the most it may", maxEdits)
		}
		return c.groupOf(c.args(0).(store.GroupEdit).GroupID)
	}},

	// Reading a session.
	"GetSession":        {fn: (*store.DB).GetSession, read: true, kinds: KindFork | KindChat | KindStart | KindRunner, check: checkGetSession},
	"SessionGoals":      {fn: (*store.DB).SessionGoals, read: true, kinds: onSession | KindStart, check: sessionArg},
	"GetBoard":          {fn: (*store.DB).GetBoard, read: true, kinds: onSession, check: sessionArg},
	"Snapshot":          {fn: (*store.DB).Snapshot, read: true, kinds: onSession, check: sessionArg},
	"StopState":         {fn: (*store.DB).StopState, read: true, kinds: onSession, check: sessionArg},
	"SessionPark":       {fn: (*store.DB).SessionPark, read: true, kinds: onSession, check: sessionArg},
	"SessionBrief":      {fn: (*store.DB).SessionBrief, read: true, kinds: onSession, check: sessionArg},
	"CurrentGoal":       {fn: (*store.DB).CurrentGoal, read: true, kinds: onSession, check: sessionArg},
	"LatestReport":      {fn: (*store.DB).LatestReport, read: true, kinds: onSession, check: sessionArg},
	"SessionSeed":       {fn: (*store.DB).SessionSeed, read: true, kinds: onSession, check: sessionArg},
	"SessionTasks":      {fn: (*store.DB).SessionTasks, read: true, kinds: onSession, check: sessionArg},
	"GetTask":           {fn: (*store.DB).GetTask, read: true, kinds: onSession, check: sessionArg},
	"CountTasks":        {fn: (*store.DB).CountTasks, read: true, kinds: onSession, check: sessionArg},
	"TaskClaims":        {fn: (*store.DB).TaskClaims, read: true, kinds: runner, check: sessionArg},
	"TaskResumes":       {fn: (*store.DB).TaskResumes, read: true, kinds: runner, check: sessionArg},
	"GoalCalls":         {fn: (*store.DB).GoalCalls, read: true, kinds: onSession, check: sessionArg},
	"SessionDecisions":  {fn: (*store.DB).SessionDecisions, read: true, kinds: onSession, check: sessionArg},
	"GetDecision":       {fn: (*store.DB).GetDecision, read: true, kinds: onSession, check: sessionArg},
	"SessionDirections": {fn: (*store.DB).SessionDirections, read: true, kinds: onSession, check: sessionArg},
	"SessionEvents":     {fn: (*store.DB).SessionEvents, read: true, kinds: onSession, check: eventsLimit(2, sessionArg)},
	"SessionEventsOfTypes": {fn: (*store.DB).SessionEventsOfTypes, read: true, kinds: onSession, check: eventsLimit(2, func(c *call) error {
		if err := upTo("a number of event types", len(c.args(3).([]string)), 100); err != nil {
			return err
		}
		return sessionArg(c)
	})},
	"DeletedDraft": {fn: (*store.DB).DeletedDraft, read: true, kinds: KindChat, check: sessionArg},

	// What a chat does. It is recorded as the chat agent's doing, in the
	// chat's run, for the person: never as the person's own, except the one
	// answer the turn was started with.
	"CreateSession": {fn: (*store.DB).CreateSession, kinds: KindChat, check: func(c *call) error {
		if err := c.asChat(1, -1); err != nil {
			return err
		}
		return c.draft(2, "")
	}, done: madeDraft},
	"CreateSeededSession": {fn: (*store.DB).CreateSeededSession, kinds: KindChat, check: func(c *call) error {
		if err := c.asChat(5, 3); err != nil {
			return err
		}
		if c.s.carries == nil {
			return refusef("this job copies no session")
		}
		goals, err := c.s.carries(c.ctx, c.db, c.str(1))
		if err != nil {
			return err
		}
		c.set(2, goals)
		c.said(4)
		return c.draft(6, c.str(1))
	}, done: madeDraft},
	"AddGoal": {fn: (*store.DB).AddGoal, kinds: KindChat, check: func(c *call) error {
		c.said(3)
		return c.asChat(4, 2)
	}},
	"PostDirection": {fn: (*store.DB).PostDirection, kinds: KindChat, check: func(c *call) error {
		run, err := c.chatRun()
		if err != nil {
			return err
		}
		d := c.args(0).(store.Direction)
		if n := c.s.directed[d.SessionID]; n >= maxDirections {
			return refusef("this message has given session %q %d directions, the most it may", d.SessionID, n)
		}
		d.By = store.ChatBy(run)
		c.set(0, d)
		return c.asChat(1, -1)
	}, done: func(c *call, _ []reflect.Value) {
		c.s.directed[c.args(0).(store.Direction).SessionID]++
	}},
	"AnswerDecision": {fn: (*store.DB).AnswerDecision, kinds: KindChat, check: func(c *call) error {
		if a := c.s.answer; a != nil && c.str(0) == a.Session && c.str(1) == a.Decision && strings.TrimSpace(c.str(2)) == strings.TrimSpace(a.Answer) {
			c.set(3, a.Note)
			c.set(4, store.ChatStarterBy(c.s.startedBy))
			c.set(5, store.Actor{Agent: "af chat"})
			return nil
		}
		if d, err := c.db.GetDecision(c.ctx, c.str(0), c.str(1)); err != nil {
			return err
		} else if d.Kind == store.KindSiteRequest {
			return refusef("%s asks for a website, which only the person allows or refuses, not an agent for them", d.ID)
		}
		return c.asChat(5, 4)
	}, done: func(c *call, _ []reflect.Value) {
		if c.args(5).(store.Actor).RunID == "" {
			c.s.answer = nil
		}
	}},

	// Starting a session's runner.
	"RunDraft":      {fn: (*store.DB).RunDraft, takes: true, kinds: KindStart, check: starterOfDraft, done: ran},
	"StartNextGoal": {fn: (*store.DB).StartNextGoal, takes: true, kinds: KindStart, check: starter, done: ran},

	// A session's runner.
	"StartSession": {fn: (*store.DB).StartSession, takes: true, kinds: runner, check: sessionActor, done: tookOver},
	"ResumeSession": {fn: (*store.DB).ResumeSession, takes: true, kinds: runner, check: func(c *call) error {
		c.set(1, time.Duration(c.srv.staleAfter.Load()))
		return sessionActor(c)
	}, done: tookOver},
	"FinishSession": {fn: (*store.DB).FinishSession, ends: true, kinds: runner | KindStart, check: func(c *call) error {
		if c.s.kind == KindStart {
			c.set(3, store.Actor{Agent: starterAgent}) // whatever it says
		}
		return sessionActor(c)
	}},
	"EndSession": {fn: (*store.DB).EndSession, ends: true, kinds: runner, check: sessionActor},
	"AppendEvent": {fn: (*store.DB).AppendEvent, late: true, kinds: runner | KindStart, check: func(c *call) error {
		e := c.args(0).(store.Event)
		if err := c.session(e.SessionID); err != nil {
			return err
		}
		if c.s.kind == KindStart {
			// That the runner was launched, once: the rest is the runner's.
			if e.Type != eventLaunched || e.RunID != "" || c.s.told {
				return refusef("a %s event from a %s job", e.Type, c.s.kind)
			}
			e.Agent = starterAgent
			c.set(0, e)
			return c.room()
		}
		if e.Type == eventLaunched || e.Type == eventPosted {
			return refusef("a %s event is not a runner's", e.Type)
		}
		if err := c.event(e); err != nil {
			return err
		}
		if c.ended != nil && (e.Type != eventRunEnded || e.RunID == "" || !c.s.runs[e.RunID]) {
			return c.ended // only how a run went
		}
		if e.Type == store.EventRunnerHeartbeat {
			if time.Since(c.s.beat) < minBeat {
				c.instead = []reflect.Value{reflect.ValueOf(c.s.beatSeq), reflect.Zero(reflect.TypeFor[error]())}
				return nil
			}
		}
		return c.room()
	}, done: func(c *call, out []reflect.Value) {
		switch {
		case c.s.kind == KindStart:
			c.s.told = true
		case c.args(0).(store.Event).Type == store.EventRunnerHeartbeat && c.instead == nil:
			c.s.beat, c.s.beatSeq = time.Now(), out[0].Int()
		}
	}},
	"SetAgentCall": {fn: (*store.DB).SetAgentCall, late: true, kinds: runner, check: func(c *call) error {
		if err := c.session(c.str(0)); err != nil {
			return err
		}
		return c.actor(store.Actor{RunID: c.str(2), Agent: c.str(1)})
	}},
	"AddTask": {fn: (*store.DB).AddTask, kinds: runner, check: func(c *call) error {
		t, a := c.args(0).(store.Task), c.args(2).(store.Actor)
		if err := c.addsTo(t.SessionID, "", a); err != nil {
			return err
		}
		t.CreatedBy = a.Agent
		c.set(0, t)
		if err := newTask(t); err != nil {
			return err
		}
		return c.tasksArg(1)
	}},
	"ClaimNextTask":    {fn: (*store.DB).ClaimNextTask, kinds: runner, check: agentArg(1, sessionActor)},
	"CompleteTask":     {fn: (*store.DB).CompleteTask, kinds: runner, check: agentArg(2, sessionActor)},
	"AutoCompleteTask": {fn: (*store.DB).AutoCompleteTask, kinds: runner, check: agentArg(2, sessionActor)},
	"ReleaseTask":      {fn: (*store.DB).ReleaseTask, kinds: runner, check: agentArg(2, sessionActor)},
	"RenewTaskCalls":   {fn: (*store.DB).RenewTaskCalls, kinds: runner, check: sessionActor},
	// How many calls a worker on one of the session's tasks has made: a
	// number the store never lowers, and no event.
	"SetTaskCallsUsed": {fn: (*store.DB).SetTaskCallsUsed, late: true, kinds: runner, check: func(c *call) error {
		if err := upTo("a number of calls", c.args(2).(int), maxCount); err != nil {
			return err
		}
		return sessionArg(c)
	}},
	"DropTask": {fn: (*store.DB).DropTask, kinds: runner, check: sessionActor},
	// The replacement task is made in the session named, whatever its own
	// SessionID says.
	"InvalidateTask": {fn: (*store.DB).InvalidateTask, kinds: runner, check: func(c *call) error {
		if t := c.args(4).(*store.Task); t != nil {
			if t.SessionID != "" {
				if err := c.session(t.SessionID); err != nil {
					return err
				}
			}
			if err := newTask(*t); err != nil {
				return err
			}
			t.CreatedBy = c.args(6).(store.Actor).Agent
		}
		if err := sessionActor(c); err != nil {
			return err
		}
		// Who says so is the actor, with the wake it was in ("planner wake 3").
		if by, a := c.str(3), c.args(6).(store.Actor).Agent; by != a {
			w, ok := strings.CutPrefix(by, a+" wake ")
			if n, err := strconv.Atoi(w); !ok || a == "" || err != nil || n < 1 {
				return refusef("a task invalidated by %q", by)
			}
		}
		return c.tasksArg(5)
	}},
	"PostFinding": {fn: (*store.DB).PostFinding, kinds: runner, check: func(c *call) error {
		f, a := c.args(0).(store.Finding), c.args(1).(store.Actor)
		f.Author = a.Agent
		c.set(0, f)
		return c.addsTo(f.SessionID, "", a)
	}},
	"RetractFinding": {fn: (*store.DB).RetractFinding, kinds: runner, check: sessionActor},
	"AddReport": {fn: (*store.DB).AddReport, kinds: runner, check: func(c *call) error {
		r := c.args(0).(store.Report)
		if err := upTo("a wake", r.Wake, maxCount); err != nil {
			return err
		}
		return c.addsTo(r.SessionID, "", c.args(1).(store.Actor))
	}},
	"AddAssessment": {fn: (*store.DB).AddAssessment, kinds: runner, check: func(c *call) error {
		// The reviewer's verdicts: on this session, in the reviewer's name.
		a := c.args(0).(store.Assessment)
		if a.AuthorKind != store.AuthorReviewer {
			return refusef("an assessment by %q", a.AuthorKind)
		}
		run, ok := strings.CutPrefix(a.Author, "reviewer run ")
		if !ok || run == "" {
			return refusef("an assessment by %q", a.Author)
		}
		if err := c.namesRun(run); err != nil {
			return err
		}
		return c.addsTo(a.Subject.SessionID, a.Subject.RunID, store.Actor{})
	}},
	"AskDecision": {fn: (*store.DB).AskDecision, kinds: runner, check: func(c *call) error {
		d, a := c.args(0).(store.Decision), c.args(2).(store.Actor)
		if err := c.addsTo(d.SessionID, d.RunID, a); err != nil {
			return err
		}
		if err := c.agent(c.str(1)); err != nil {
			return err
		}
		d.AskedBy = a.Agent
		until, err := c.waitUntil(d.WaitUntil)
		d.WaitUntil = until
		c.set(0, d)
		return err
	}},
	// Reading a website. Which sites the session may read is looked up by the
	// store itself: a job says only which address it wants, or which site it
	// would ask the person for.
	"AskSite": {fn: (*store.DB).AskSite, kinds: runner, check: func(c *call) error {
		d, a := c.args(0).(store.Decision), c.args(3).(store.Actor)
		if err := c.addsTo(d.SessionID, d.RunID, a); err != nil {
			return err
		}
		if err := c.agent(c.str(2)); err != nil {
			return err
		}
		if a.Agent == "" || a.Agent == runnerAgent {
			return refusef("a site asked for by %q", a.Agent)
		}
		until, err := c.waitUntil(d.WaitUntil)
		c.set(0, store.Decision{SessionID: d.SessionID, TaskID: d.TaskID, RunID: d.RunID, AskedBy: a.Agent, WaitUntil: until})
		return err
	}},
	"StartWebFetch": {fn: (*store.DB).StartWebFetch, kinds: runner, check: func(c *call) error {
		if err := sessionActor(c); err != nil {
			return err
		}
		if a := c.args(3).(store.Actor); a.Agent == "" || a.Agent == runnerAgent {
			return refusef("a page asked for by %q", a.Agent)
		}
		if t := c.str(1); t != "" {
			if _, err := c.db.GetTask(c.ctx, c.str(0), t); err != nil {
				return err
			}
		}
		return nil
	}},
	"StartLookup": {fn: (*store.DB).StartLookup, kinds: runner, check: func(c *call) error {
		if err := sessionActor(c); err != nil {
			return err
		}
		if a := c.args(4).(store.Actor); a.Agent == "" || a.Agent == runnerAgent {
			return refusef("names asked for by %q", a.Agent)
		}
		if t := c.str(1); t != "" {
			if _, err := c.db.GetTask(c.ctx, c.str(0), t); err != nil {
				return err
			}
		}
		return nil
	}},
	"StartHostCheck": {fn: (*store.DB).StartHostCheck, kinds: runner, check: func(c *call) error {
		if err := sessionActor(c); err != nil {
			return err
		}
		if a := c.args(3).(store.Actor); a.Agent == "" || a.Agent == runnerAgent {
			return refusef("hosts asked for by %q", a.Agent)
		}
		if t := c.str(1); t != "" {
			if _, err := c.db.GetTask(c.ctx, c.str(0), t); err != nil {
				return err
			}
		}
		return nil
	}},
	"WebFetchResult":  {fn: (*store.DB).WebFetchResult, read: true, kinds: runner, check: sessionArg},
	"LookupResult":    {fn: (*store.DB).LookupResult, read: true, kinds: runner, check: sessionArg},
	"HostCheckResult": {fn: (*store.DB).HostCheckResult, read: true, kinds: runner, check: sessionArg},
	"SessionSites":    {fn: (*store.DB).SessionSites, read: true, kinds: runner, check: sessionArg},
	"WebAllowance":    {fn: (*store.DB).WebAllowance, read: true, kinds: runner, check: sessionArg},
	// The job names a command and an agent of its session; the server says
	// whether it is run, and on which folder (store/box.go).
	"StartCommand": {fn: (*store.DB).StartCommand, kinds: runner, check: func(c *call) error {
		if err := sessionActor(c); err != nil {
			return err
		}
		if a := c.args(4).(store.Actor); a.Agent == "" || a.Agent == runnerAgent {
			return refusef("a command from %q", a.Agent)
		}
		if t := c.str(1); t != "" {
			if _, err := c.db.GetTask(c.ctx, c.str(0), t); err != nil {
				return err
			}
		}
		return nil
	}},
	"CommandResult": {fn: (*store.DB).CommandResult, read: true, kinds: runner, check: sessionArg},
	"EndCommands":   {fn: (*store.DB).EndCommands, late: true, kinds: runner, check: sessionActor},
	"DefaultDecision": {fn: (*store.DB).DefaultDecision, kinds: runner, check: func(c *call) error {
		c.set(2, time.Now())
		return sessionActor(c)
	}},
	"CancelDecision":   {fn: (*store.DB).CancelDecision, kinds: runner, check: sessionActor},
	"DeliverDirection": {fn: (*store.DB).DeliverDirection, kinds: runner, check: agentArg(2, sessionActor)},
}

// Event types of the board package: a run went as it says, the job that
// starts a runner launched it, and a chat posted a goal.
const (
	eventRunEnded = "run_ended"
	eventLaunched = "runner_launched"
	eventPosted   = "goal_posted"
)

const starterAgent = "af board run"

// agentArg checks an agent's name given as argument i.
func agentArg(i int, check func(*call) error) func(*call) error {
	return func(c *call) error {
		if err := c.agent(c.str(i)); err != nil {
			return err
		}
		return check(c)
	}
}

// tookOver: a session has one runner at a time.
func tookOver(c *call, _ []reflect.Value) {
	if l, err := c.srv.db.SessionLife(c.ctx, c.s.session); err == nil {
		c.s.take(l)
	}
	c.srv.takeOver(c.s)
}

func newTask(t store.Task) error {
	if err := upTo("a share of calls", t.Calls, maxCount); err != nil {
		return err
	}
	return upTo("a round", t.Round, maxCount)
}

// checkCreateRun: a run has an id of its own, which no other job has
// announced, and is linked only to what exists and the job may touch: a
// fork's parent and group, the turn a chat continues, a runner's session.
func checkCreateRun(c *call) error {
	r := c.args(0).(store.Run)
	if err := newID("run", r.ID); err != nil {
		return err
	}
	most := maxJobRuns
	if c.s.kind == KindRunner {
		most = maxSessionRuns
	}
	if c.s.made >= most {
		return refusef("this job has made %d runs, the most it may", c.s.made)
	}
	if err := c.srv.claim(r.ID, c.s); err != nil {
		return err
	}
	if err := upTo("a fork step", r.ForkStep, maxCount); err != nil {
		return err
	}
	if c.s.kind == KindChat {
		r.AgentRole = chatAgent
	} else if r.AgentRole == chatAgent {
		return refusef("a %s job's run is not a chat's", c.s.kind)
	}
	if err := c.asAgent(&r); err != nil {
		return err
	}
	if r.ParentRunID != "" {
		if err := c.readRun(r.ParentRunID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return refusef("the parent run %q does not exist", r.ParentRunID)
			}
			return err
		}
	}
	if r.GroupID != "" {
		if err := c.groupOf(r.GroupID); err != nil {
			return err
		}
	}
	if c.s.kind == KindRunner || r.SessionID != "" {
		if c.s.session == "" || r.SessionID != c.s.session {
			return refusef("session %q is not this job's", r.SessionID)
		}
	}
	label := c.s.startedBy
	if c.s.kind == KindRunner && label == "" {
		sess, err := c.db.GetSession(c.ctx, c.s.session)
		if err != nil {
			return err
		}
		label = sess.StartedBy
	}
	js, err := startedBy(r.ConfigJSON, label)
	if err == nil {
		note := ""
		if slices.Contains(c.s.unpriced, r.Model) {
			note = store.PriceNote([]string{r.Model})
		}
		js, err = stamp(js, store.PriceNoteKey, note)
	}
	r.ConfigJSON, r.StartedAt = js, time.Now()
	c.set(0, r)
	return err
}

// asAgent checks whose run it is said to be: a session's runner records the
// runs of its session's agents, each in its own role, and the other jobs
// have no agents.
func (c *call) asAgent(r *store.Run) error {
	switch c.s.kind {
	case KindChat:
		r.AgentName = chatAgent
	case KindRunner:
		role := r.AgentName
		if strings.HasPrefix(role, workerRole+"-") {
			role = workerRole
		}
		if r.AgentName == runnerAgent || r.AgentRole != role {
			return refusef("a run of %q as a %q", r.AgentName, r.AgentRole)
		}
		return c.agent(r.AgentName)
	default:
		r.AgentName, r.AgentRole = "", ""
	}
	return nil
}

// checkGetSession: a fork reads the session its parent run belongs to, for
// the board's settings.
func checkGetSession(c *call) error {
	if c.s.kind != KindFork {
		return c.session(c.str(0))
	}
	if id := c.str(0); id != "" && c.s.parent != "" {
		r, err := c.db.FindRun(c.ctx, c.s.parent)
		if err != nil {
			return err
		}
		if r.SessionID == id {
			return nil
		}
	}
	return refusef("session %q is not the parent run's", c.str(0))
}
