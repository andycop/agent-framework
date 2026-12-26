package serve

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/store"
)

// jobStores is the server's side of its jobs' stores: the one read-write
// handle on the database, and a channel per job (package jobstore). A job
// reads and writes the database only through its channel, which carries what
// that job may touch; it is never given the file.
type jobStores struct {
	open func() (*store.DB, error)
	logf func(format string, args ...any)
	// grace, when set, replaces how long an ended session's runner keeps its
	// channel, then its process, and how long a runner has to start its
	// session, for tests.
	grace time.Duration

	mu     sync.Mutex
	db     *store.DB
	reads  *store.DB        // read-only, on the same file
	server *jobstore.Server // one for all channels
	conns  map[*jobConn]bool
	live   map[*jobConn]bool // runners' channels, until the runner's process is gone too
	closed bool
}

// jobConn is one channel. Its end cancels the request in hand.
type jobConn struct {
	conn   io.ReadWriteCloser
	scope  *jobstore.Scope
	cancel context.CancelFunc
	done   chan struct{} // closed when the channel is no longer served
	// session is the session a runner's channel is for, "" for another
	// job's; procs are who uses the channel, and gone is closed once a
	// runner's have ended.
	session string
	procs   *procs
	gone    chan struct{}
}

// channelGrace is how long the end of a channel waits for the request in
// hand to stop.
const channelGrace = 2 * time.Second

// How long a runner has to end once its channel has closed, before it is
// killed: it has nowhere to record anything any more, so it only spends. And
// how often its processes are looked for.
const (
	runnerGrace   = 5 * time.Second
	shutdownGrace = 3 * time.Second
	procsEvery    = 2 * time.Second
	killWait      = 2 * time.Second
)

// jobFiles is what one job gets: the descriptors to inherit (3 and up, in
// order) and the variables that name them.
type jobFiles struct {
	stores *jobStores
	files  []*os.File
	env    []string
	conns  []*jobConn    // the job's own first
	over   chan struct{} // closed when the job has ended; nil when it is not followed
}

// jobScopes says what a job may touch, from its own arguments: its own
// channel's scope, and for a job that starts a session's runner, the
// runner's. A command that uses no store has none.
//
// The detached runner outlives the job that starts it, so it cannot share
// that job's channel. The server makes the runner's channel at the same
// time, for that session only; the job passes it on (af board run --detach)
// and the server answers it until the runner ends.
//
// Who started the job, and the person's answer a chat is to record, are the
// server's own arguments: the channel records those, whatever the job says.
func jobScopes(id string, argv []string, spec LaunchSpec) (own, runner *jobstore.Scope) {
	name, by := "job "+id, argValue(argv, "started-by")
	defer func() {
		for _, s := range []*jobstore.Scope{own, runner} {
			if s != nil {
				s.Job(id).StartedBy(by).Unpriced(spec.Unpriced)
			}
		}
	}()
	switch {
	case len(argv) == 0:
	case argv[0] == "run":
		own = jobstore.RunScope(name)
	case argv[0] == "fork":
		own = jobstore.ForkScope(name, argValue(argv, "from"), argValue(argv, "group"))
	case argv[0] == "chat":
		own = jobstore.ChatScope(name, argValue(argv, "continue")).Drafts(chatCap(argv, "max-goals-per-turn", chatGoals)).
			Message(argValue(argv, "message"), board.SeedGoals)
		if sess, id, ok := strings.Cut(strings.TrimSpace(argValue(argv, "decision")), "/"); ok {
			own.Records(jobstore.Answer{Session: sess, Decision: id, Answer: argValue(argv, "decision-answer"), Note: argValue(argv, "decision-note")})
		}
	case argv[0] == "board" && len(argv) > 1 && argv[1] == "run" && spec.Session != "":
		if startsRunners(argv) {
			start := jobstore.StartScope(name, spec.Session)
			if spec.Config != "" {
				start.Runs(spec.Config)
			}
			return start, jobstore.RunnerScope(name+"'s runner", spec.Session)
		}
		own = jobstore.RunnerScope(name, spec.Session)
	}
	return own, nil
}

// openLocked opens the read-write handle, at its first use. s.mu is held.
func (s *jobStores) openLocked() error {
	if s.closed {
		return ErrClosed
	}
	if s.db != nil {
		return nil
	}
	// Created or upgraded as needed, as the first job did when jobs opened
	// it themselves.
	db, err := s.open()
	if err != nil {
		return err
	}
	path, err := db.Path(context.Background())
	if err == nil {
		s.reads, err = store.OpenReadOnly(path)
	}
	if err != nil {
		db.Close()
		return err
	}
	s.reads.SetReaders(jobstore.Readers)
	s.db, s.server = db, jobstore.NewServer(db, s.reads)
	if s.grace > 0 {
		s.server.Grace, s.server.Watch, s.server.StartTime = s.grace, s.grace, 5*s.grace
	}
	return nil
}

// forJob makes a job's channels, or returns nil when the job uses no store.
func (s *jobStores) forJob(id string, argv []string, spec LaunchSpec) (*jobFiles, error) {
	own, runner := jobScopes(id, argv, spec)
	if own == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.openLocked(); err != nil {
		return nil, err
	}
	j := &jobFiles{stores: s}
	for _, c := range []struct {
		scope *jobstore.Scope
		env   string
	}{{own, jobstore.EnvFD + "=3"}, {runner, jobstore.EnvRunnerFD + "=4"}} {
		if c.scope == nil {
			continue
		}
		conn, f, err := jobstore.Pair()
		if err != nil {
			j.abandon()
			return nil, err
		}
		j.files, j.env = append(j.files, f), append(j.env, c.env)
		jc := &jobConn{conn: conn, scope: c.scope, done: make(chan struct{}), procs: followProcs(f), gone: make(chan struct{})}
		if c.scope == runner {
			jc.session = spec.Session
		}
		j.conns = append(j.conns, jc)
	}
	return j, nil
}

// serve begins answering on a channel.
func (s *jobStores) serve(c *jobConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		c.conn.Close()
		close(c.done)
		close(c.gone)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	s.conns[c] = true
	if c.session != "" {
		s.live[c] = true
		go s.follow(c)
	}
	server := s.server
	go func() {
		defer close(c.done)
		server.Serve(ctx, c.conn, c.scope, s.logf)
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
}

// follow keeps track of a runner's processes while its channel is open. Once
// it has closed, whoever closed it, they have a little time to end and are
// then killed. The session's reservation is settled after that
// (settleHeldLocked): until then the runner can still call its model.
func (s *jobStores) follow(c *jobConn) {
	t := time.NewTicker(procsEvery)
	defer t.Stop()
	for open := true; open; {
		select {
		case <-c.done:
			open = false
		case <-t.C:
			c.procs.look()
		}
	}
	s.mu.Lock()
	grace := runnerGrace
	if s.closed {
		grace = shutdownGrace
	}
	if s.grace > 0 {
		grace = s.grace
	}
	s.mu.Unlock()
	c.procs.end(grace, 0, func(n int) {
		s.logf("the runner of session %s was still running %s after its channel closed: %d processes killed", c.session, grace, n)
	})
	s.mu.Lock()
	delete(s.live, c)
	db := s.db
	s.mu.Unlock()
	close(c.gone)
	if db == nil {
		return // this server has ended, and the box ends with the app
	}
	// Whatever the outcome, nobody works on the goal any more.
	if err := db.FlushBox(context.Background(), c.session, c.scope.Goal()); err != nil {
		s.logf("the files of session %s are still in the box, until the app goes down: %v", c.session, err)
	}
}

// end waits for the processes to end by themselves for grace, then kills
// them until none is left, for at most most (0: however long it takes).
// killed is told, once, how many there were.
func (p *procs) end(grace, most time.Duration, killed func(int)) {
	start := time.Now()
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, procsEvery) {
		xs := p.look()
		if len(xs) == 0 || most > 0 && time.Since(start) > most {
			return
		}
		if time.Since(start) >= grace {
			if killed != nil {
				killed(len(xs))
				killed = nil
			}
			p.kill(xs)
			wait = min(wait, 100*time.Millisecond)
		}
		time.Sleep(min(wait, max(grace-time.Since(start), 10*time.Millisecond)))
	}
}

// running are the sessions that have a runner now, whatever the database
// says of them: its channel is open, or its process has not gone.
func (s *jobStores) running() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for c := range s.live {
		out[c.session] = true
	}
	return out
}

// runners are the sessions with a runner this server started that has not
// gone (jobStores.running).
func (l *Launcher) runners() map[string]bool {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	stores := l.stores
	l.mu.Unlock()
	if stores == nil {
		return nil
	}
	return stores.running()
}

// end closes the channel and waits, a little, for the request in hand.
func (c *jobConn) end() {
	if c.cancel != nil {
		c.cancel()
	}
	select {
	case <-c.done:
	case <-time.After(channelGrace):
	}
}

// started closes the server's copies of the job's ends, so that a channel
// ends when the job does, and begins answering.
func (j *jobFiles) started() {
	if j == nil {
		return
	}
	for _, f := range j.files {
		f.Close()
	}
	for _, c := range j.conns {
		j.stores.serve(c)
	}
}

// ended closes the job's own channel once its process has gone: something
// it left behind may still hold the other end. A detached runner's channel
// goes on, until its session ends (jobstore.Server).
func (j *jobFiles) ended() {
	if j == nil {
		return
	}
	if j.over != nil {
		close(j.over)
	}
	j.conns[0].end()
	for _, c := range j.conns[1:] {
		if len(c.procs.look()) == 0 && c.procs.sees() {
			select {
			case <-c.done:
			case <-time.After(channelGrace):
				j.stores.logf("session %s: its runner's process was not found; the session counts as running until the runner's channel closes", c.session)
			}
		}
	}
}

// running follows the job's process, whose group and children are its own,
// until ended.
func (j *jobFiles) running(pid int) {
	if j == nil || len(j.conns) != 1 {
		return
	}
	p := j.conns[0].procs
	p.job(pid)
	j.over = make(chan struct{})
	go func() {
		t := time.NewTicker(procsEvery)
		defer t.Stop()
		for {
			select {
			case <-j.over:
				return
			case <-t.C:
				p.look()
			}
		}
	}()
}

// clear ends what a job left behind when its process ended: what it started
// is a runner's, which has a channel of its own, or has no business to stay.
func (j *jobFiles) clear() {
	if j != nil && len(j.conns) == 1 {
		j.conns[0].procs.end(0, killWait, nil)
	}
}

// abandon drops the channels of a job that did not start.
func (j *jobFiles) abandon() {
	if j == nil {
		return
	}
	for _, f := range j.files {
		f.Close()
	}
	for _, c := range j.conns {
		c.conn.Close()
	}
}

// close ends every channel and the requests in hand, and closes the
// database. A runner still attached loses its store and stops, or is killed
// if it does not. It does not wait for a request that does not stop: that
// one's connection to the database closes when it does.
func (s *jobStores) close() error {
	s.mu.Lock()
	s.closed = true
	conns, live := slices.Collect(maps.Keys(s.conns)), slices.Collect(maps.Keys(s.live))
	db, reads := s.db, s.reads
	s.db, s.reads = nil, nil
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(c.end)
	}
	for _, c := range live {
		wg.Go(func() {
			select {
			case <-c.gone:
			case <-time.After(shutdownGrace + killWait):
			}
		})
	}
	wg.Wait()
	if db == nil {
		return nil
	}
	reads.Close()
	return db.Close()
}

// UseStore gives every later job a channel to the database open returns
// (called at the first job, and closed by Shutdown) in place of the file.
// logf receives refused requests. Where a child process cannot be handed a
// channel (jobstore.Supported) jobs open the database themselves.
func (l *Launcher) UseStore(open func() (*store.DB, error), logf func(format string, args ...any)) error {
	if !jobstore.Supported {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stores != nil {
		return errors.New("launcher: it has a store already")
	}
	l.stores = &jobStores{open: open, logf: logf, conns: map[*jobConn]bool{}, live: map[*jobConn]bool{}}
	return nil
}

// withoutJobStoreEnv is env without any variable naming a job channel: only
// the launcher sets those.
func withoutJobStoreEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != jobstore.EnvFD && k != jobstore.EnvRunnerFD {
			out = append(out, kv)
		}
	}
	return out
}
