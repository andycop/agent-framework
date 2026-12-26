// Package serve is the read-only web viewer behind "af serve": a small JSON
// API over the store plus an embedded single-page front end (plain HTML, CSS
// and JavaScript, no build step and no external requests).
//
// Safety model: the database is opened read-only; the listener is loopback
// unless the caller explicitly allows otherwise; every request must carry a
// Host header naming a loopback address, localhost or (only with remote access
// allowed) an IP literal, which defeats DNS rebinding; only GET is served
// unless the server was started in write mode, and even then every non-GET
// request must carry the per-process token and come from the page's own
// origin (guard.go); and every response carries a strict
// Content-Security-Policy, because everything the page shows is model output
// or file content and so untrusted.
//
// Layout: routes.go holds the route table that each feature file adds to
// from its init function (static.go, runs_api.go, run_api.go,
// session_api.go); api.go holds the JSON helpers they share. The page is
// static/index.html, static/app.css and static/app.js, which loads the ES
// modules in static/js/.
package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// CSP is the Content-Security-Policy sent with every response. No inline
// script or style is allowed; the page only talks to its own origin. Scripts
// are ES modules from the same origin. Trusted Types are required with no
// policy allowed, so the browser itself refuses any string-to-HTML or
// string-to-script sink (innerHTML, eval and the like) even if one slipped
// into the page. Frames, workers, media and manifests are not used and are
// refused outright.
const CSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
	"font-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; " +
	"frame-src 'none'; worker-src 'none'; media-src 'none'; manifest-src 'none'; " +
	"require-trusted-types-for 'script'; trusted-types 'none'"

// Limits on what one response may carry.
const (
	listDefault    = 200
	listMax        = 1000
	listTaskChars  = 240
	rowPreview     = 200
	maxRows        = 10000
	maxCalls       = 2000
	maxDecisions   = 50000
	rowMaxChars    = 2 << 20
	runTaskChars   = 64 << 10
	runFinalChars  = 256 << 10
	runErrorChars  = 16 << 10
	runConfigBytes = 64 << 10
)

// Server serves one database file. The file is opened lazily, read-only, on
// the first request that needs it, so the viewer can be started before any
// run has created the database.
type Server struct {
	path  string
	write bool
	// upgradeFix, when set, replaces the fix the page shows for a database
	// older than this program (SetUpgradeFix).
	upgradeFix string
	setup      bool   // setup mode: endpoint, key and allow-lists may be changed
	token      string // per-process token, required on every /api/ request

	// peerUID looks up the uid owning the client end of a loopback TCP
	// connection; nil where the platform has no lookup (see peer_*.go).
	peerUID func(local, remote *net.TCPAddr) (int, error)

	// claim is the open address's one-shot code (see claim.go); now is the
	// clock, replaced in tests.
	claim claimState
	now   func() time.Time

	// inContainer (af serve --in-container): the server runs inside the
	// app container and is reached through a port the container engine
	// publishes on the host's loopback (see Options.InContainer).
	inContainer bool
	// claimPeer decides whether a claim socket connection may have an
	// address (defaultClaimPeer, peer_*.go); replaced in tests.
	claimPeer func(net.Conn) error
	// jailJobs: every job starts in the job sandbox.
	jailJobs bool

	// agentMayStart (af serve --write --agent-may-start) allows starts
	// that say they come from an agent; limits holds what every start is
	// checked against (limits.go). auditOut receives the audit lines
	// (default os.Stderr); the record kept with each run is its
	// -started-by label.
	agentMayStart bool
	noWeb         bool // no fetcher (Options.Web)
	noBox         bool // nothing to run commands in (Options.Box)
	noProxy       bool // no way from the box to websites (Options.Proxy)
	limits        limits
	auditOut      io.Writer
	stops         stopGate      // af board stop processes in flight
	bigPages      chan struct{} // places for requests that load a lot (pageload.go)
	refusals      refusalLogs   // refused requests of agents (refusals.go)
	knownDir      string        // the known state to compare with (state.go)

	// Write mode only: launching af subcommands and model settings.
	launcher  *Launcher
	launchErr error // why there is no launcher, if there is none
	settings  *settingsStore
	corpusDir string
	getenv    func(string) string

	mu sync.Mutex
	db *store.DB
}

// Options configures a Server beyond its database path.
type Options struct {
	// Write accepts non-GET requests (af serve --write). Each one still
	// needs the per-process token and a same-origin Origin header; see
	// guardWrite. The database stays open read-only either way.
	Write bool
	// Setup (af serve --write --setup) lets the page change what can send
	// the API key somewhere or widen what a run may read: the endpoint, the
	// key, the allowed root folders and the extra fork endpoints. Without it
	// those are refused by the server whatever the client. Write mode only.
	Setup bool
	// AgentMayStart (af serve --write --agent-may-start) lets starts that
	// say they come from an agent (af.write.* in the page) through; the
	// limits in limits.go hold either way. It is a process flag only:
	// never in the settings file, never settable by any route. Write mode
	// only.
	AgentMayStart bool
	// InContainer (af serve --in-container) is for a server inside the app
	// container (./run app up), reached through a port the container
	// engine publishes on the host's loopback. The engine relays each
	// connection, so the Linux peer check would find no socket owned by
	// the person (the client end is the engine's, in another network
	// namespace): it is off, and access rests on the token and the
	// one-time claim code (Andy's decision, 2026-12-23). The Host header
	// check, the token on every API route and GET-only outside write mode
	// all stay.
	InContainer bool
	// JailJobs (af serve --in-container --jail-jobs) starts every job in
	// the job sandbox (JobJail, docs/job-isolation.md). Write mode only.
	JailJobs bool
	// ViewerPort is the viewer's port inside the container (in-container
	// mode): no job may connect to it, so an endpoint on it is refused.
	ViewerPort int
	// Web fetches pages of public websites for board sessions (package web);
	// nil: this server fetches none. In the app container it is the fetcher
	// ./run started beside it, on FetcherPort, which no job may connect to.
	Web         web.Reader
	FetcherPort int
	// Box runs commands for board sessions (package box); nil: this server
	// runs none. It is the container ./run started beside the app.
	Box box.Box
	// Proxy is the way from the box to the websites of sessions whose
	// commands may reach them (package web); nil: there is none.
	Proxy web.Gate
	// Token, when set (ValidToken), is the token instead of a fresh one:
	// in-container mode with a durable address (./run app keeps it, so the
	// address survives a restart).
	Token string

	// The rest applies only in write mode; zero values mean the defaults.

	// KnownDir (af serve --known) is the folder with the known state the
	// person can compare with (state.go); "" or a missing one: none.
	KnownDir string
	// Executable is the af program launched for new runs. Default: this
	// process's own executable (os.Executable).
	Executable string
	// SettingsPath is the settings file (af serve --settings). Default:
	// DefaultSettingsPath.
	SettingsPath string
	// CorpusDir is offered as a list of root folders when it exists.
	// Default: "corpus", relative to the working directory.
	CorpusDir string
	// Getenv reads the environment. Default: os.Getenv.
	Getenv func(string) string
}

// New returns a read-only Server for the database at path. It does not open
// the file.
func New(path string) *Server { return NewWithOptions(path, Options{}) }

// NewWithOptions returns a Server for the database at path with the given
// options. It does not open the file.
func NewWithOptions(path string, o Options) *Server {
	s := &Server{path: path, write: o.Write, setup: o.Write && o.Setup, token: newToken(), peerUID: defaultPeerUID, now: time.Now,
		agentMayStart: o.Write && o.AgentMayStart, inContainer: o.InContainer, noWeb: o.Web == nil, noBox: o.Box == nil, noProxy: o.Box == nil || o.Proxy == nil, claimPeer: defaultClaimPeer, bigPages: make(chan struct{}, bigPages)}
	if o.InContainer {
		s.peerUID = nil
	}
	if ValidToken(o.Token) {
		s.token = o.Token
	}
	s.limits.callsLeft = callBudget
	s.limits.tokensLeft = tokenBudget
	s.getenv = o.Getenv
	if s.getenv == nil {
		s.getenv = os.Getenv
	}
	sp := o.SettingsPath
	if sp == "" {
		sp, _ = DefaultSettingsPath() // an empty path makes settings report the problem
	}
	s.settings = &settingsStore{path: sp, getenv: s.getenv}
	s.knownDir = o.KnownDir
	s.corpusDir = o.CorpusDir
	if s.corpusDir == "" {
		s.corpusDir = "corpus"
	}
	if !o.Write {
		return s
	}
	exe := o.Executable
	if exe == "" {
		exe, s.launchErr = os.Executable()
	}
	if s.launchErr == nil {
		s.launcher = NewLauncher(exe)
		s.launchErr = s.launcher.UseStore(func() (*store.DB, error) {
			db, err := store.Open(path)
			if err == nil && o.Web != nil {
				db.UseWeb(o.Web)
			}
			if err == nil && o.Box != nil {
				// The settings name folders as absolute paths.
				corpus, aerr := filepath.Abs(s.corpusDir)
				if aerr != nil {
					return db, aerr
				}
				db.UseBox(o.Box, corpus)
				if o.Proxy != nil {
					db.UseProxy(o.Proxy)
				}
			}
			return db, err
		}, s.logf)
		if o.JailJobs {
			if j, err := ContainerJobJail(path, s.corpusDir); err != nil {
				s.launcher, s.launchErr = nil, err // fail closed: no jobs at all
			} else {
				j.ViewerPort, j.FetcherPort = o.ViewerPort, o.FetcherPort
				s.launcher.SetJail(j)
				s.jailJobs = true
			}
		}
	}
	return s
}

// URL returns the address to print for this server: the listener's URL
// with the token in the fragment (#t=...). The fragment is never sent to the
// server; the page reads it once, keeps it for the tab and removes it from
// the address bar. Treat the result as a credential, and open OpenURL in a
// browser instead (a browser's command line is visible to other users).
func (s *Server) URL(a net.Addr) string { return URL(a) + "#t=" + s.token }

// Setup reports whether the server runs in setup mode.
func (s *Server) Setup() bool { return s.setup }

// AgentMayStart reports whether starts by agents are allowed.
func (s *Server) AgentMayStart() bool { return s.agentMayStart }

// InContainer reports whether the server runs in container mode.
func (s *Server) InContainer() bool { return s.inContainer }

// ValidToken reports whether t has the shape of a server token: 64
// lowercase hex digits (32 random bytes), what newToken makes and the page
// accepts.
func ValidToken(t string) bool {
	if len(t) != 64 {
		return false
	}
	for _, c := range t {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// InitDatabase creates the database at path, at the current schema and in
// WAL mode, when the file is missing or empty, and reports whether it did.
// A sandboxed job cannot do that itself: it may not create files beside
// the database, and an empty file is not in WAL mode yet, so SQLite would
// need a rollback journal it cannot make. A database with content is left
// alone, so an older one is never upgraded here (af runs, or any writing
// command, upgrades it, as before). SQLite removes the -wal and -shm files
// when the last connection closes; af jail creates them empty, the state a
// WAL database needs, before each job.
func InitDatabase(path string) (bool, error) {
	if path == "" || strings.HasPrefix(path, "file:") {
		return false, nil
	}
	st, err := os.Stat(path)
	switch {
	case err == nil && st.Size() > 0:
		return false, nil
	case err == nil && !st.Mode().IsRegular():
		return false, fmt.Errorf("database %s is not a regular file", path)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	db, err := store.Open(path)
	if err != nil {
		return false, fmt.Errorf("create database %s: %w", path, err)
	}
	return true, db.Close()
}

// CheckViewerPort refuses settings or an environment whose endpoint uses
// port, the viewer's own port in the container: the job sandbox allows a
// job its endpoints' ports, whatever the host, so that endpoint would open
// the viewer to every job using it. Jobs are also checked one by one when
// they start (JobJail.ViewerPort), for endpoints saved in setup mode later.
func (s *Server) CheckViewerPort(port int) error {
	return s.checkPort(port, "the viewer's port in this container", "the viewer")
}

// CheckFetcherPort is CheckViewerPort for the web fetcher's port.
func (s *Server) CheckFetcherPort(port int) error {
	return s.checkPort(port, "the web fetcher's port", "the web fetcher")
}

func (s *Server) checkPort(port int, whose, what string) error {
	f, err := s.loadSettings()
	if err != nil {
		return err
	}
	urls := []string{os.Getenv("AF_BASE_URL"), f.BaseURL}
	urls = append(urls, f.Endpoints...)
	for _, e := range f.ModelEndpoints {
		urls = append(urls, e.BaseURL)
	}
	for _, u := range urls {
		if u == "" {
			continue
		}
		for _, p := range connectPorts([]string{"AF_BASE_URL=" + u}) {
			if p == port {
				return fmt.Errorf("endpoint %s uses port %d, %s; jobs may connect to their "+
					"endpoints' ports, so that would open %s to them: use another port for the endpoint or %s", u, port, whose, what, what)
			}
		}
	}
	return nil
}

// JailJobs reports whether jobs start in the job sandbox.
func (s *Server) JailJobs() bool { return s.jailJobs }

// Writable reports whether the server accepts write requests.
func (s *Server) Writable() bool { return s.write }

// Close stops a running job, if any, and closes the database if it was
// opened.
func (s *Server) Close() error {
	s.flushRefusals()
	if s.launcher != nil {
		s.launcher.Shutdown()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// logf writes one line to af serve's terminal, beside the audit lines.
func (s *Server) logf(format string, args ...any) {
	out := s.auditOut
	if out == nil {
		out = os.Stderr
	}
	fmt.Fprintln(out, "af serve: "+fmt.Sprintf(format, args...))
}

// errNoDB means the database file does not exist (yet).
var errNoDB = errors.New("no database")

func (s *Server) store() (*store.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, nil
	}
	if !strings.HasPrefix(s.path, "file:") {
		if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
			return nil, errNoDB
		}
	}
	db, err := store.OpenReadOnly(s.path)
	if err != nil {
		return nil, err
	}
	s.db = db
	return db, nil
}

// Handler returns the HTTP handler. bound is the listener's address: its port
// is required in the Host header. allowRemote additionally accepts any IP
// literal as the Host (a DNS-rebinding attack needs a host name).
func (s *Server) Handler(bound net.Addr, allowRemote bool) http.Handler {
	port := ""
	if tcp, ok := bound.(*net.TCPAddr); ok {
		port = strconv.Itoa(tcp.Port)
	} else if _, p, err := net.SplitHostPort(bound.String()); err == nil {
		port = p
	}
	mux := s.mux()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())
		if !HostAllowed(r.Host, port, allowRemote) {
			writeError(w, http.StatusForbidden, "host not allowed: open the viewer at the address af serve printed")
			return
		}
		if isClaim(r) {
			s.handleClaim(w, r)
			return
		}
		if !s.guardAPI(w, r) {
			return
		}
		if !s.guardWrite(w, r) {
			return
		}
		s.metered(mux, w, r)
	})
}

func setSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", CSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
}

// HostAllowed reports whether a request's Host header may be served. The
// header must carry the listener's port, and the host must be localhost or a
// loopback IP; with allowRemote any IP literal is accepted too.
func HostAllowed(hostHeader, port string, allowRemote bool) bool {
	h, p, err := net.SplitHostPort(hostHeader)
	if err != nil || p != port || port == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || allowRemote
}

// CheckAddr validates a listen address. A non-loopback address (including
// the wildcard ":port" or "0.0.0.0") is refused unless allowRemote is set.
func CheckAddr(addr string, allowRemote bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--addr %q: want host:port, for example 127.0.0.1:0 (%v)", addr, err)
	}
	if allowRemote || isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("refusing to listen on %q: it is not a loopback address, so other machines could reach the viewer, "+
		"which shows full prompts and file contents and has no login; use 127.0.0.1:<port> (or localhost:<port>), "+
		"or pass --allow-remote if you really want that", addr)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Listen checks addr and opens a TCP listener on it.
func Listen(addr string, allowRemote bool) (net.Listener, error) {
	if err := CheckAddr(addr, allowRemote); err != nil {
		return nil, err
	}
	return net.Listen("tcp", addr)
}

// URL returns the address a local browser should open for a listener.
// Wildcard binds are shown as 127.0.0.1.
func URL(a net.Addr) string {
	tcp, ok := a.(*net.TCPAddr)
	if !ok {
		return "http://" + a.String() + "/"
	}
	ip := tcp.IP
	if ip == nil || ip.IsUnspecified() {
		ip = net.IPv4(127, 0, 0, 1)
	}
	return "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(tcp.Port)) + "/"
}

// Serve runs the viewer on ln until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener, allowRemote bool) error {
	srv := &http.Server{
		Handler:           s.Handler(ln.Addr(), allowRemote),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			srv.Shutdown(sctx)
		case <-done:
		}
	}()
	err := srv.Serve(ln)
	close(done)
	if s.launcher != nil {
		s.launcher.Shutdown()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
