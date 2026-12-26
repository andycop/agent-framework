package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/store"
)

// What serving the jobs may cost the server, whatever they send.
const (
	// maxLogLines bounds what one channel can write to the server's log.
	maxLogLines = 20
	// maxLogText and maxErrorText bound one line and one error sent back:
	// both may quote what the job sent.
	maxLogText   = 500
	maxErrorText = 4000

	// smallFrame is a request read without asking; a larger one waits for one
	// of bigFrames places, so that at most that many are in memory. There are
	// more places than jobs that run at once, and none is held for longer
	// than bodyTime, so nobody can keep the others out.
	smallFrame = 64 << 10
	bigFrames  = 8
	bodyTime   = 10 * time.Second

	// maxRead is the most one request may load from the database: well above
	// the ledger of a long run (300 calls each with a full tool result are
	// 6 MB). A read past smallRead waits for one of bigReads places.
	maxRead   = 16 << 20
	smallRead = 1 << 20
	bigReads  = 2

	// answerTime is how long a job may take to read an answer. A large one
	// keeps its place until then, so it is given less: a job that does not
	// read loses its channel before anyone waiting for the place gives up.
	answerTime    = 30 * time.Second
	bigAnswerTime = 3 * time.Second
	// minBeat is the shortest time between two heartbeats that are stored.
	minBeat = 200 * time.Millisecond
)

// Readers is how many reads the read-only handle should serve at once: more
// than there are channels, so that one waiting its turn keeps nobody out.
const Readers = 16

// Server applies jobs' requests to one database. All channels of a database
// share one, since what one job may do can depend on another: a run id a
// runner has announced is that runner's, and a session has one runner.
type Server struct {
	db, reads *store.DB

	// RequestTime is how long one request may take.
	RequestTime time.Duration
	// A runner whose session has ended has Grace to record how its last
	// calls went; then its channel is closed. Watch is how often a channel
	// that asks for nothing is looked at.
	Grace, Watch time.Duration
	// StartTime is how long a job started for a session has to take it on
	// (Scope.took) before its channel is closed.
	StartTime time.Duration

	frames, big chan struct{}
	staleAfter  atomic.Int64

	mu      sync.Mutex
	claims  map[string]*Scope                        // run ids announced but not recorded, and whose they are
	runners map[string]map[*Scope]context.CancelFunc // the open runner channels of each session
}

// NewServer returns a server for db. Reads use reads, a read-only handle on
// the same database, so that a long one does not hold up the only writer;
// nil uses db for both.
func NewServer(db, reads *store.DB) *Server {
	if reads == nil {
		reads = db
	}
	reads.ShareWeb(db)
	reads.ShareBox(db)
	s := &Server{db: db, reads: reads, RequestTime: 30 * time.Second,
		Grace: 30 * time.Second, Watch: 2 * time.Second, StartTime: time.Minute,
		frames: make(chan struct{}, bigFrames), big: make(chan struct{}, bigReads),
		claims: map[string]*Scope{}, runners: map[string]map[*Scope]context.CancelFunc{}}
	s.SetStaleAfter(90 * time.Second)
	return s
}

// SetStaleAfter sets how long a parked session's runner must have been
// silent before another may take the session over (90s unless set).
func (s *Server) SetStaleAfter(d time.Duration) { s.staleAfter.Store(int64(d)) }

// lines writes one channel's lines to the log, clipped and counted.
type lines struct {
	logf  func(format string, args ...any)
	scope *Scope
	n     int
}

func (l *lines) add(format string, args ...any) {
	if l.n++; l.n <= maxLogLines {
		l.logf("job store: %s: %s", l.scope, clip(fmt.Sprintf(format, args...), maxLogText))
	}
	if l.n == maxLogLines {
		l.logf("job store: %s: further lines are not logged", l.scope)
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// Serve answers one job's requests until the job closes its end (or ends) or
// ctx is done, checking each against scope, and closes conn. Requests are
// applied one at a time in the order they arrive, each as the one store
// operation it names; nothing is held between them. The end of ctx ends a
// request in hand. logf receives refusals and faults.
//
// A bad request never stops the server: a refusal or a store error goes back
// to the job, and a message that is not the protocol ends the channel.
func (s *Server) Serve(ctx context.Context, conn io.ReadWriteCloser, scope *Scope, logf func(format string, args ...any)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	defer s.release(scope)
	if scope.kind == KindRunner {
		s.join(scope, cancel)
	}
	defer s.settle(ctx, scope)
	log := &lines{logf: logf, scope: scope}
	if scope.kind == KindRunner || scope.kind == KindStart {
		go s.watch(ctx, cancel, scope)
	}
	for {
		q, size, err := s.receive(ctx, conn)
		if err != nil {
			// The job ending, however it ended, is not worth a line; a message
			// that is not the protocol is.
			var netErr *net.OpError
			if ctx.Err() == nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.ErrClosedPipe) && !errors.As(err, &netErr) {
				log.add("channel closed: %v", err)
				s.refused(ctx, scope, request{}, "not a request, so the channel was closed: "+err.Error(), log)
			}
			return
		}
		if err := s.respond(ctx, conn, scope, q, size, log); err != nil {
			return // the job is gone, or does not read
		}
	}
}

// respond applies one request and sends its answer. A large answer is in
// memory until it is sent, so its place among them is kept until then.
func (s *Server) respond(ctx context.Context, conn io.Writer, scope *Scope, q request, size int, log *lines) error {
	placed := false
	defer func() {
		if placed {
			<-s.big
		}
	}()
	r := s.answer(ctx, scope, q, size, &placed, log)
	if r.Error != nil && errors.Is(r.Error.err(), ErrRefused) {
		log.add("%s", r.Error.Text)
		s.refused(ctx, scope, q, r.Error.Text, log)
	}
	b, err := frame(r, maxResponse)
	if errors.Is(err, errTooLarge) {
		b, err = frame(response{ID: r.ID, Error: toWireError(fmt.Errorf("%s: %w", q.Method, err))}, maxResponse)
	}
	if err != nil {
		return err
	}
	if c, ok := conn.(net.Conn); ok {
		d := answerTime
		if placed {
			d = bigAnswerTime
		}
		c.SetWriteDeadline(time.Now().Add(d))
	}
	_, err = conn.Write(b)
	return err
}

// receive reads one request and its size, holding a place for a large one
// while it arrives and is decoded.
func (s *Server) receive(ctx context.Context, conn io.Reader) (request, int, error) {
	n, err := readHead(conn, maxRequest)
	if err != nil {
		return request{}, 0, err
	}
	if n > smallFrame {
		select {
		case s.frames <- struct{}{}:
			defer func() { <-s.frames }()
		case <-ctx.Done():
			return request{}, 0, ctx.Err()
		}
	}
	if c, ok := conn.(net.Conn); ok {
		c.SetReadDeadline(time.Now().Add(bodyTime))
		defer c.SetReadDeadline(time.Time{})
	}
	b, err := readBody(conn, n)
	if err != nil {
		return request{}, 0, err
	}
	q, err := parseRequest(b)
	return q, n, err
}

var errReadTooLarge = fmt.Errorf("job store: the answer is over %d MiB, more than one request may read", maxRead>>20)

// answer checks one request of size bytes and applies it. placed is set once
// it has taken one of the places for a large read, which the caller gives
// back.
func (s *Server) answer(ctx context.Context, scope *Scope, q request, size int, placed *bool, log *lines) (r response) {
	r.ID = q.ID
	defer func() {
		if p := recover(); p != nil {
			log.add("%q panicked: %v\n%s", q.Method, p, debug.Stack())
			r = response{ID: q.ID, Error: toWireError(errors.New("job store: the server could not handle the request"))}
		}
	}()
	fail := func(err error) response {
		if errors.Is(err, ErrRefused) {
			err = fmt.Errorf("%s: %w", clip(q.Method, 60), err)
		}
		return response{ID: q.ID, Error: toWireError(err)}
	}

	m, ok := methods[q.Method]
	if !ok {
		return fail(refusef("no request %q", q.Method))
	}
	if m.kinds&scope.kind == 0 {
		return fail(refusef("%s is not for a %s job", q.Method, scope.kind))
	}
	ctx, cancel := context.WithTimeout(ctx, s.RequestTime)
	defer cancel()
	// What a read loads is counted as it loads, and a large one waits its
	// turn until its answer is sent.
	loaded := 0
	ctx = store.WithReadMeter(ctx, func(n int) error {
		if loaded += n; loaded > maxRead {
			return errReadTooLarge
		}
		if loaded > smallRead && !*placed && m.read {
			select {
			case s.big <- struct{}{}:
				*placed = true
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})

	c := &call{ctx: ctx, srv: s, db: s.reads, s: scope, size: size}
	if err := c.open(m); err != nil {
		return fail(err)
	}
	fn := reflect.ValueOf(m.fn) // (*store.DB, context.Context, args...)
	t := fn.Type()
	var err error
	if c.in, err = decodeArgs(q, t); err != nil {
		if errors.Is(err, ErrRefused) {
			return fail(err)
		}
		return fail(fmt.Errorf("%s: %w", q.Method, err))
	}
	for i, v := range c.in {
		if err := sane(v, argSize(q.Method, i)); err != nil {
			return fail(err)
		}
	}
	if err := c.quota(m); err != nil {
		return fail(err)
	}
	if err := m.check(c); err != nil {
		return fail(err)
	}
	var out []reflect.Value
	if c.instead != nil {
		out = c.instead
	} else {
		db := s.db
		if m.read {
			db = s.reads
		}
		argv := append([]reflect.Value{reflect.ValueOf(db), reflect.ValueOf(ctx)}, c.in...)
		if t.IsVariadic() {
			out = fn.CallSlice(argv)
		} else {
			out = fn.Call(argv)
		}
	}
	last := len(out) - 1
	err, _ = out[last].Interface().(error)
	if err == nil && m.done != nil {
		m.done(c, out[:last])
	}
	raw, fixes, eerr := encodeValues(out[:last])
	if eerr != nil {
		return fail(eerr)
	}
	return response{ID: q.ID, Results: raw, Fix: fixes, Error: toWireError(err)}
}

// decodeArgs decodes a request's arguments for the store operation of type t.
func decodeArgs(q request, t reflect.Type) ([]reflect.Value, error) {
	types := make([]reflect.Type, t.NumIn()-2)
	for i := range types {
		types[i] = t.In(i + 2)
	}
	for i, raw := range q.Args {
		if i < len(types) && types[i].Kind() == reflect.Slice && types[i].Elem().Size() > bigRecord {
			if n := countElements(raw); n > maxRecords {
				return nil, refusef("a list of %d records, at most %d", n, maxRecords)
			}
		}
	}
	return decodeValues(q.Args, q.Fix, types)
}

// maxClaims bounds the run ids one channel may announce and not yet have
// recorded.
const maxClaims = 10_000

// claim keeps a run id for the channel that announced it first, until the
// run is recorded or the channel ends. It fails when another has it.
func (s *Server) claim(id string, scope *Scope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch have := s.claims[id]; {
	case have == scope:
		return nil
	case have != nil:
		return refusef("run %q is another job's", id)
	case scope.claims >= maxClaims:
		return refusef("this job has named %d runs it has not recorded", scope.claims)
	}
	s.claims[id] = scope
	scope.claims++
	return nil
}

func (s *Server) unclaim(id string, scope *Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claims[id] == scope {
		delete(s.claims, id)
		scope.claims--
	}
}

// join records a runner's channel, and release forgets a channel.
func (s *Server) join(scope *Scope, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runners[scope.session] == nil {
		s.runners[scope.session] = map[*Scope]context.CancelFunc{}
	}
	s.runners[scope.session][scope] = cancel
}

func (s *Server) release(scope *Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, have := range s.claims {
		if have == scope {
			delete(s.claims, id)
		}
	}
	if rs := s.runners[scope.session]; rs != nil {
		delete(rs, scope)
		if len(rs) == 0 {
			delete(s.runners, scope.session)
		}
	}
}

// takeOver closes the other runner channels of a session, once scope's
// runner has started or resumed it.
func (s *Server) takeOver(scope *Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, cancel := range s.runners[scope.session] {
		if other != scope {
			cancel()
		}
	}
}

// watch closes the channel of a job that does not take its session on in
// time, and a runner's some time after its session has ended, whether or not
// the job says anything more.
func (s *Server) watch(ctx context.Context, cancel context.CancelFunc, scope *Scope) {
	t := time.NewTicker(s.Watch)
	defer t.Stop()
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !scope.has() {
			if time.Since(start) >= s.StartTime {
				cancel()
				return
			}
			continue
		}
		if scope.kind != KindRunner {
			return // the job ends when it has started the runner
		}
		l, err := s.reads.SessionLife(ctx, scope.session)
		if err != nil {
			continue
		}
		if _, over := scope.life(l); !over.IsZero() && time.Since(over) >= s.Grace {
			cancel()
			return
		}
	}
}

// startedBy sets the start label in a run's or group's recorded settings to
// the one the server started the job with ("" for none).
func startedBy(js, label string) (string, error) { return stamp(js, startedByKey, label) }

// stamp sets one of the server's own keys in recorded settings, whatever the
// job put there; "" removes it.
func stamp(js, key, label string) (string, error) {
	if js == "" {
		js = "{}"
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &m); err != nil || m == nil {
		return "", refusef("the recorded settings are not a JSON object")
	}
	var have string
	raw, set := m[key]
	json.Unmarshal(raw, &have)
	if set == (label != "") && have == label {
		return js, nil
	}
	if delete(m, key); label != "" {
		m[key], _ = json.Marshal(label)
	}
	b, err := json.Marshal(m)
	return string(b), err
}

const startedByKey = "started_by" // fork.ConfigStartedBy
