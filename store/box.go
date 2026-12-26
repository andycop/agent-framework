package store

// The commands a session's team runs in the box (package box).
//
// Whether one is run is decided here, by whoever holds the database: af serve
// for the jobs it starts, which only name a command. The box is told by the
// server which folder to copy, from the session's stored settings and the
// task's stored scope: nothing a job sends chooses it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

// EventCommand records one command, whatever came of it (CommandRun).
const EventCommand = "run_command"

const (
	// How much of a command and of its output the record keeps.
	commandText = 2000
	commandKept = 4000
	// How many commands one session may have in hand.
	maxCommandsInHand = 20
	// boxCallTime is for a request to the box that runs nothing.
	boxCallTime = 2 * time.Minute
)

// ErrNoBox is returned where nothing here can run a command.
var ErrNoBox = errors.New("store: commands cannot be run here: there is no box")

// CommandOutcome is what came of a command, for who asked for it.
type CommandOutcome struct {
	ID string
	box.Result
	// Refused is the rule that stopped it, Failed why it did not run or did
	// not end; neither: it ran, and Result says how it ended.
	Refused, Failed string
	// Blocked is why connections of the command to websites were refused,
	// each reason once.
	Blocked []string
}

// maxBlocked is how many of those one command is told.
const maxBlocked = 5

// CommandRun is one command as recorded: an EventCommand.
type CommandRun struct {
	At     time.Time `json:"at"`
	Agent  string    `json:"agent"`
	RunID  string    `json:"run_id,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	ID     string    `json:"id"`
	// Command and Output are clipped; Bytes is all the output there was.
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out,omitempty"`
	MS       int64  `json:"ms,omitempty"`
	Bytes    int64  `json:"output_bytes"`
	Output   string `json:"output,omitempty"`
	Refused  string `json:"refused,omitempty"`
	Failed   string `json:"failed,omitempty"`
	// Sent: it went to the box, so it counts against the session's limit.
	Sent bool `json:"sent"`
}

// CommandUse is what a session may run and has run.
type CommandUse struct {
	Enabled bool `json:"enabled"`
	Max     int  `json:"max_commands"`
	Timeout int  `json:"timeout_seconds"`
	Keep    bool `json:"keep"`
	// Sent counts against Max. Every command is one of OK (it ended with
	// 0), Nonzero, TimedOut, Refused and Failed.
	Sent     int `json:"sent"`
	OK       int `json:"ok"`
	Nonzero  int `json:"nonzero"`
	TimedOut int `json:"timed_out"`
	Refused  int `json:"refused"`
	Failed   int `json:"failed"`
}

// All is how many commands were asked for.
func (u CommandUse) All() int { return u.OK + u.Nonzero + u.TimedOut + u.Refused + u.Failed }

// Any reports whether the session may run commands, or did.
func (u CommandUse) Any() bool { return u.Enabled || u.All() > 0 }

// boxSettings are what a session's stored configuration says of the box, and
// the folder it works on.
func boxSettings(configJSON string) (s box.Settings, root string, err error) {
	var c struct {
		Root string       `json:"root"`
		Box  box.Settings `json:"box"`
	}
	if err := json.Unmarshal([]byte(cmp.Or(configJSON, "{}")), &c); err != nil {
		return s, "", fmt.Errorf("store: the session's settings: %w", err)
	}
	return c.Box, c.Root, nil
}

// SessionCommands returns what a session may run and the counts of what it
// has run.
func (s *DB) SessionCommands(ctx context.Context, id string) (CommandUse, error) {
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return CommandUse{}, err
	}
	set, _, err := boxSettings(sess.ConfigJSON)
	if err != nil {
		return CommandUse{}, err
	}
	u := CommandUse{Enabled: set.Enabled, Max: set.Most(), Timeout: int(set.Longest() / time.Second), Keep: set.Keep}
	err = scan(ctx, s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(sent), 0), COALESCE(SUM(ran AND NOT late AND code = 0), 0),
		COALESCE(SUM(ran AND NOT late AND code <> 0), 0), COALESCE(SUM(ran AND late), 0), COALESCE(SUM(refused), 0), COALESCE(SUM(failed), 0)
		FROM (SELECT json_extract(data_json, '$.sent') AS sent, COALESCE(json_extract(data_json, '$.timed_out'), 0) AS late,
			COALESCE(json_extract(data_json, '$.exit_code'), 0) AS code,
			json_extract(data_json, '$.refused') IS NOT NULL AS refused, json_extract(data_json, '$.failed') IS NOT NULL AS failed,
			json_extract(data_json, '$.refused') IS NULL AND json_extract(data_json, '$.failed') IS NULL AS ran
			FROM events WHERE session_id = ? AND type = ?)`, id, EventCommand), &u.Sent, &u.OK, &u.Nonzero, &u.TimedOut, &u.Refused, &u.Failed)
	return u, err
}

// Commands returns a session's commands, oldest first, the newest limit of
// them (0: all).
func (s *DB) Commands(ctx context.Context, id string, limit int) ([]CommandRun, error) {
	if limit <= 0 {
		limit = -1
	}
	evs, err := queryEvents(ctx, s.db, `WHERE session_id = ? AND type = ? ORDER BY seq DESC LIMIT ?`, id, EventCommand, limit)
	if err != nil {
		return nil, err
	}
	out := make([]CommandRun, 0, len(evs))
	for _, e := range slices.Backward(evs) {
		var c CommandRun
		json.Unmarshal([]byte(e.DataJSON), &c)
		c.At, c.Agent, c.RunID = e.At, e.Agent, e.RunID
		out = append(out, c)
	}
	return out, nil
}

// boxDesk holds the commands in hand. As with web pages (webDesk), one is
// started, and its result asked for until it is there.
type boxDesk struct {
	owner  *DB // whose Close stops it
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	box      box.Box
	corpus   string // the folder the box can copy from, as the settings name it
	net      boxGate
	sessions map[string]*boxSession
}

type boxSession struct {
	n        int // the last command's number
	hand     int
	results  map[string]*boxResult
	refusals RefusalLog
	goals    map[int]*boxGoal
	// blocked is, by worker, why connections of its running command were
	// refused (CommandOutcome.Blocked).
	blocked map[string][]string
}

// boxGoal is the work of one goal of a session. Each goal has its own files
// in the box, so that a follow-on goal starts from fresh copies and the end
// of one cannot take away what belongs to the next.
type boxGoal struct {
	name    string // the session's name in the box
	ctx     context.Context
	cancel  context.CancelFunc
	busy    sync.WaitGroup
	over    bool
	keep    bool
	workers map[string]string // the last job of each

	grants  map[string]web.Grant // by worker, where commands may reach websites
	allow   sync.Mutex           // held while the proxy is told of a grant
	dropped bool                 // the keys were taken back (allow)
}

type boxResult struct {
	done bool
	out  CommandOutcome
}

func newBoxDesk() *boxDesk {
	ctx, cancel := context.WithCancel(context.Background())
	return &boxDesk{ctx: ctx, cancel: cancel, sessions: map[string]*boxSession{}, net: boxGate{changed: make(chan struct{}, 1)}}
}

func (d *boxDesk) close() {
	d.cancel()
	d.wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if d.net.running {
		d.take(ctx, d.owner, false) // what ended since the last look
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, x := range d.sessions {
		x.refusals.Flush(ctx, d.owner)
	}
}

// put keeps a result until it is collected, or for resultTime. d.mu is held.
func (d *boxDesk) put(x *boxSession, out CommandOutcome) {
	r := &boxResult{done: true, out: out}
	x.results[out.ID] = r
	time.AfterFunc(resultTime, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if x.results[out.ID] == r {
			delete(x.results, out.ID)
		}
	})
}

// UseBox sets what runs commands for StartCommand, and the folder it can
// copy from, as the sessions' settings name it. Without it nothing is run.
func (s *DB) UseBox(b box.Box, corpus string) {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	s.box.box, s.box.corpus, s.box.owner = b, corpus, s
}

// ShareBox lets s, a read-only handle, return the results of the commands
// started on db.
func (s *DB) ShareBox(db *DB) { s.box = db.box }

// BoxName is what a session's work on one of its goals is called in the box.
func BoxName(sessionID string, goal int) string {
	if goal <= 1 {
		return sessionID
	}
	return fmt.Sprintf("%s.goal%d", sessionID, goal)
}

// boxFolder is the folder to copy, below corpus: the session's, or the part
// of it a task is confined to.
func boxFolder(corpus, root, scope string) (string, error) {
	rel, err := filepath.Rel(corpus, root)
	if err != nil || corpus == "" || root == "" || !filepath.IsLocal(rel) {
		return "", errors.New("the box cannot see this session's folder")
	}
	if scope != "" && !filepath.IsLocal(filepath.FromSlash(scope)) {
		return "", errors.New("the box cannot see this task's folder")
	}
	return path.Join(filepath.ToSlash(rel), scope), nil
}

// StartCommand asks for a command to be run in the box for an agent of a
// session (on a task, or ""), for at most seconds (0, or more than the
// session allows: what it allows). It returns the number to ask for the
// result with (CommandResult). A command that breaks a rule is not sent: its
// result says why. Either way it is recorded.
func (s *DB) StartCommand(ctx context.Context, sessionID, taskID, command string, seconds int, a Actor) (string, error) {
	d := s.box
	if d.owner != s {
		return "", ErrNoBox
	}
	sess, err := sessionOpen(ctx, s.db, sessionID)
	if err != nil {
		return "", err
	}
	life, err := s.SessionLife(ctx, sessionID)
	if err != nil {
		return "", err
	}
	set, root, err := boxSettings(sess.ConfigJSON)
	if err != nil {
		return "", err
	}
	scope := ""
	if taskID != "" {
		t, err := s.GetTask(ctx, sessionID, taskID)
		if err != nil {
			return "", err
		}
		scope = t.Scope
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.box == nil {
		return "", ErrNoBox
	}
	use, err := s.SessionCommands(ctx, sess.ID)
	if err != nil {
		return "", err
	}
	sites, err := s.SessionWeb(ctx, sess.ID)
	if err != nil {
		return "", err
	}
	x := d.sessions[sessionID]
	if x == nil {
		x = &boxSession{n: use.All(), results: map[string]*boxResult{}, goals: map[int]*boxGoal{}, blocked: map[string][]string{}}
		d.sessions[sessionID] = x
	}
	if x.hand >= maxCommandsInHand || len(x.results) >= 2*maxCommandsInHand {
		return "", fmt.Errorf("store: %d commands of this session are in hand; wait for one to finish", x.hand)
	}
	x.n++
	out := CommandOutcome{ID: fmt.Sprintf("C%d", x.n)}
	folder, ferr := boxFolder(d.corpus, root, scope)
	bad := cmp.Or(errText(box.CheckCommand(command)), errText(ferr))
	switch {
	case !set.Enabled:
		out.Refused = "this session's team may not run commands"
	case bad != "":
		out.Refused = bad
	case use.Sent+x.hand >= use.Max:
		out.Refused = fmt.Sprintf("this session has used all of its %d commands", use.Max)
	case sites.Commands.Network && d.net.gate == nil:
		out.Refused = netRefusal(errNoProxy)
	}
	if out.Refused != "" {
		d.put(x, out)
		return out.ID, s.recordCommand(ctx, x, sessionID, taskID, command, out, false, a)
	}
	g := x.goals[life.Goal]
	if g == nil {
		g = &boxGoal{name: BoxName(sessionID, life.Goal), keep: set.Keep, workers: map[string]string{}, grants: map[string]web.Grant{}}
		g.ctx, g.cancel = context.WithCancel(d.ctx)
		x.goals[life.Goal] = g
	}
	if g.over {
		return "", fmt.Errorf("%w (its work in the box is over)", ErrSessionEnded)
	}
	limit := set.Longest()
	if t := time.Duration(seconds) * time.Second; seconds > 0 && t < limit {
		limit = t
	}
	c := box.Command{Place: box.Place{Session: g.name, Worker: a.Agent, Folder: folder}, Job: cmp.Or(taskID, a.RunID), Shell: command, Timeout: limit}
	var may *web.Grant // the websites it may reach, if any
	if sites.Commands.Network {
		w := d.grant(s, g, sessionID, taskID, sites, a)
		may, c.Proxy = &w, w.Key
	}
	g.workers[c.Worker] = c.Job
	x.results[out.ID] = &boxResult{}
	delete(x.blocked, a.Agent)
	x.hand++
	g.busy.Add(1)
	b := d.box
	d.wg.Go(func() {
		defer g.busy.Done()
		out, sent, err := out, false, error(nil) // the caller still reads its own
		if may != nil {
			err = d.allow(g.ctx, g, *may)
		}
		if err != nil && g.ctx.Err() == nil {
			out.Refused = netRefusal(err)
		} else {
			out, sent = runInBox(g.ctx, b, c, out)
		}
		out.Output = web.HideKey(out.Output, c.Proxy)
		if may != nil {
			// Most programs do not print why the proxy refused them.
			tctx, stop := context.WithTimeout(g.ctx, proxyTime)
			d.take(tctx, s, false)
			stop()
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		out.Blocked = x.blocked[a.Agent]
		x.hand--
		// It is part of the session's record also when whoever asked is gone.
		rctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		s.recordCommand(rctx, x, sessionID, taskID, command, out, sent, a)
		d.put(x, out)
	})
	return out.ID, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// runInBox has the box run a command. sent is false when the box was not
// there to run it.
func runInBox(ctx context.Context, b box.Box, c box.Command, out CommandOutcome) (_ CommandOutcome, sent bool) {
	err := func() (err error) {
		pctx, cancel := context.WithTimeout(ctx, box.PrepareTime)
		defer cancel()
		if err := b.Prepare(pctx, c.Place); err != nil {
			return err
		}
		ectx, cancel2 := context.WithTimeout(ctx, c.Timeout+30*time.Second)
		defer cancel2()
		out.Result, err = b.Exec(ectx, c)
		return err
	}()
	var said box.Error
	switch {
	case err == nil:
	case ctx.Err() != nil:
		out.Failed = "the session ended before the command did"
	case errors.As(err, &said):
		out.Failed = string(said)
	case errors.Is(err, context.DeadlineExceeded):
		out.Failed = "the box did not answer in time"
	default:
		out.Refused = "commands cannot be run now: " + err.Error()
		return out, false
	}
	return out, true
}

// recordCommand writes the event of a command, and with a refused one a
// Refusal.
func (s *DB) recordCommand(ctx context.Context, x *boxSession, sessionID, taskID, command string, out CommandOutcome, sent bool, a Actor) error {
	command = strings.ReplaceAll(strings.ToValidUTF8(command, "\uFFFD"), "\x00", "\uFFFD")
	short := clipStr(command, commandText)
	if len(short) < len(command) {
		short += "..."
	}
	data := map[string]any{"id": out.ID, "command": short, "sent": sent}
	if taskID != "" {
		data["task_id"] = taskID
	}
	switch {
	case out.Refused != "":
		data["refused"] = out.Refused
	case out.Failed != "":
		data["failed"] = out.Failed
	default:
		data["exit_code"], data["ms"], data["output_bytes"] = out.ExitCode, out.Took.Milliseconds(), out.Bytes
		if out.TimedOut {
			data["timed_out"] = true
		}
		if out.Output != "" {
			data["output"] = clipMiddle(out.Output, commandKept)
		}
	}
	js, err := eventData(data)
	if err != nil {
		return err
	}
	if _, err := s.AppendEvent(ctx, Event{SessionID: sessionID, RunID: a.RunID, Agent: a.Agent, Type: EventCommand, DataJSON: js}); err != nil {
		return err
	}
	if out.Refused == "" {
		return nil
	}
	goal := 0
	if l, err := s.SessionLife(ctx, sessionID); err == nil {
		goal = l.Goal
	}
	return x.refusals.Add(ctx, s, Refusal{At: time.Now(), Kind: RefusalJob, JobKind: "session runner", SessionID: sessionID, Goal: goal, RunID: a.RunID,
		Agent: a.Agent, Method: EventCommand, Reason: out.Refused + " (" + clipStr(command, 200) + ")"})
}

// clipMiddle keeps the start and the end of a text of more than n bytes.
func clipMiddle(s string, n int) string {
	if len(s) <= n {
		return s
	}
	head := clipStr(s, n/2)
	tail := strings.ToValidUTF8(s[len(s)-n/2:], "")
	return fmt.Sprintf("%s\n[... %d bytes not kept here ...]\n%s", head, len(s)-len(head)-len(tail), tail)
}

// CommandResult returns what came of a command, once done is true, and then
// forgets it. The error wraps ErrNotFound for one that is not known, or was
// left for too long.
func (s *DB) CommandResult(ctx context.Context, sessionID, id string) (out CommandOutcome, done bool, err error) {
	d := s.box
	d.mu.Lock()
	defer d.mu.Unlock()
	if x := d.sessions[sessionID]; x != nil {
		if r := x.results[id]; r != nil {
			if r.done {
				delete(x.results, id)
			}
			return r.out, r.done, nil
		}
	}
	return CommandOutcome{}, false, fmt.Errorf("%w: no command %q in this session", ErrNotFound, id)
}

// EndCommands has the box kill what an agent's commands for a task (or, with
// none, for its run) left running. It does not wait for that.
func (s *DB) EndCommands(ctx context.Context, sessionID, taskID string, a Actor) error {
	d := s.box
	if d.owner != s {
		return ErrNoBox
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	x, job := d.sessions[sessionID], cmp.Or(taskID, a.RunID)
	if x == nil {
		return nil // it has run nothing
	}
	for _, g := range x.goals {
		if g.over || g.workers[a.Agent] != job {
			continue
		}
		b := d.box
		g.busy.Add(1)
		d.wg.Go(func() {
			defer g.busy.Done()
			ctx, cancel := context.WithTimeout(g.ctx, boxCallTime)
			defer cancel()
			b.End(ctx, g.name, a.Agent, job)
		})
	}
	return nil
}

// FlushBox ends a session's work on a goal in the box: what runs is stopped
// and its files are removed, unless its settings keep them. It does nothing
// for a goal that ran no command, and the second time.
func (s *DB) FlushBox(ctx context.Context, sessionID string, goal int) error {
	d := s.box
	if d.owner != s {
		return nil
	}
	d.mu.Lock()
	b := d.box
	var g *boxGoal
	if x := d.sessions[sessionID]; x != nil {
		g = x.goals[goal]
	}
	if g == nil || g.over {
		d.mu.Unlock()
		return nil
	}
	g.over = true
	workers := maps.Clone(g.workers)
	d.mu.Unlock()
	defer func() {
		// A goal whose runner died can be taken up again (af board run
		// --resume): its next command then starts from a fresh copy.
		if l, err := s.SessionLife(ctx, sessionID); err == nil && l.Goal == goal && !l.Ended {
			d.mu.Lock()
			defer d.mu.Unlock()
			delete(d.sessions[sessionID].goals, goal)
		}
	}()
	g.cancel()
	g.busy.Wait()
	derr := d.drop(ctx, s, g)
	bctx, cancel := context.WithTimeout(ctx, boxCallTime)
	defer cancel()
	if !g.keep {
		return errors.Join(derr, b.Flush(bctx, g.name))
	}
	errs := []error{derr}
	for w, job := range workers {
		errs = append(errs, b.End(bctx, g.name, w, job))
	}
	return errors.Join(errs...)
}
