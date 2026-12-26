package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/container"
	"github.com/andycop/agent-framework/store"
)

// The launcher starts af subcommands (af run today; af fork and others
// later) as subprocesses of this same binary. The server never runs a model
// itself: the subprocess records what it does through its own channel to the
// server (jobchannel.go), which applies it to the database, and the page
// watches the database as it always does.
//
// Safety: the program is fixed when the server starts; the argument list is
// built by the caller from validated fields, one argument per element, and
// handed to exec directly (no shell, no command line to split); secrets go
// in the environment, never in arguments. Only one job runs at a time.

// Launcher errors the API turns into clear refusals.
var (
	ErrBusy       = errors.New("a job is already running: stop it or wait for it to finish")
	ErrNotRunning = errors.New("no job is running")
	ErrClosed     = errors.New("the viewer is shutting down")
)

// jobOutputMax bounds the output kept per job; older output is dropped.
const jobOutputMax = 64 << 10

// Grace periods for stopping: first an interrupt so af can record how the
// run ended, then a kill. Variables so tests can shorten them.
var (
	stopGrace = 5 * time.Second
	killGrace = 5 * time.Second
)

var subcommandRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Launcher runs at most one job at a time.
type Launcher struct {
	exe  string
	jail *JobJail // when set, every job starts inside the job sandbox

	mu     sync.Mutex
	stores *jobStores // when set, jobs reach the database only through it (UseStore)
	job    *job       // the running job, or the last one to finish
	nextID int
	closed bool
}

// NewLauncher returns a launcher for the program at exe.
func NewLauncher(exe string) *Launcher { return &Launcher{exe: exe} }

// LaunchSpec describes one job.
type LaunchSpec struct {
	Subcommand string   // af subcommand, e.g. "run"
	Args       []string // arguments after the subcommand, one per element
	Env        []string // complete environment, KEY=VALUE
	// Task, when set, is the task text of the run the job creates; the API
	// uses it to find that run in the database.
	Task string
	// ParentWindow is a fork parent's context window (0 when unknown), for
	// the token reserve when the fork has no window axis.
	ParentWindow int
	// Endpoints names the endpoints the job calls, for a preview.
	Endpoints []string
	// Root, when set, is the one folder the job may read in the sandbox
	// when its arguments name none (a draft's folder, recorded in the
	// database): it replaces the whole corpus.
	Root string
	// Session is the board session the job runs (af board run ID
	// --detach): what the job reserves is held for that session until it
	// ends. Shares are the model calls the session may make
	// (sessionShares).
	// Config is the draft's settings as stored when Shares were worked out:
	// it is run only if it still has them.
	Session string
	Shares  []Share
	Config  string
	// Models are the models a run, a fork or a chat may call; none is the
	// job's own model on its first endpoint.
	Models []Use
	// Unpriced names those that have no price, which is recorded with the
	// runs and the session.
	Unpriced []string
}

// startsRunners reports whether a job may start a detached board runner,
// which outlives the job and inherits its sandbox: af chat (post_goal),
// or af board run ID --detach (a draft run from the page). Such a job
// keeps its temporary folder and gets its own runner-log folder.
func startsRunners(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case "chat":
		return true
	case "board":
		return len(argv) > 1 && argv[1] == "run" && (hasArg(argv, "detach") || hasArg(argv, "-detach"))
	}
	return false
}

type job struct {
	id      string
	sub     string
	args    []string
	task    string
	started time.Time
	cmd     *exec.Cmd
	out     *tailBuffer
	done    chan struct{}
	files   *jobFiles // its channels to the store; nil when it has none
	session string    // the board session it starts, "" for none

	mu       sync.Mutex
	ended    time.Time
	exitCode int // -1 when the process did not exit normally
	err      string
	stopped  bool

	// tmp is the job's own temporary folder in the sandbox, removed when the
	// job ends ("" when there is none or it must outlive the job).
	tmp string
}

// JobInfo is a snapshot of a job.
type JobInfo struct {
	ID            string
	Subcommand    string
	Args          []string
	Task          string
	State         string // running, exited, failed or stopped
	Started       time.Time
	Ended         time.Time
	ExitCode      *int
	Error         string
	Output        string
	OutputDropped int64
}

// Start launches a job. It refuses with ErrBusy while another job runs.
func (l *Launcher) Start(spec LaunchSpec) (JobInfo, error) {
	if !subcommandRe.MatchString(spec.Subcommand) {
		return JobInfo{}, fmt.Errorf("launcher: bad subcommand %q", spec.Subcommand)
	}
	for _, a := range spec.Args {
		if strings.IndexByte(a, 0) >= 0 {
			return JobInfo{}, errors.New("launcher: an argument contains a NUL byte")
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return JobInfo{}, ErrClosed
	}
	if l.job != nil && l.job.running() {
		return JobInfo{}, ErrBusy
	}
	if l.exe == "" {
		return JobInfo{}, errors.New("launcher: no program to launch")
	}
	l.nextID++
	j := &job{
		id: strconv.Itoa(l.nextID), sub: spec.Subcommand, args: append([]string(nil), spec.Args...), task: spec.Task, session: spec.Session,
		out: &tailBuffer{max: jobOutputMax}, done: make(chan struct{}), exitCode: -1,
	}
	argv := append([]string{spec.Subcommand}, spec.Args...)
	env := withoutJobStoreEnv(spec.Env)
	var ch *jobFiles
	if l.stores != nil {
		var err error
		if ch, err = l.stores.forJob(j.id, argv, spec); err != nil {
			return JobInfo{}, fmt.Errorf("launcher: the job's store: %w", err)
		}
		if ch != nil {
			env = append(env, ch.env...)
		}
	}
	if l.jail != nil {
		var err error
		var tmp string
		runners := startsRunners(argv)
		if argv, env, tmp, err = l.jail.wrapIn(l.exe, argv, env, spec.Root); err != nil {
			ch.abandon()
			return JobInfo{}, fmt.Errorf("launcher: job sandbox: %w", err)
		}
		// A detached board runner inherits the folder and outlives the
		// job that started it, so that job's folder stays.
		if !runners {
			j.tmp = tmp
		}
	}
	cmd := exec.Command(l.exe, argv...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = j.out, j.out
	cmd.WaitDelay = killGrace // do not hang on a grandchild holding the output pipe
	setProcAttrs(cmd)
	if ch != nil {
		cmd.ExtraFiles = ch.files // descriptors 3 and up; af jail passes them on
	}
	j.cmd = cmd
	j.started = time.Now()
	if err := cmd.Start(); err != nil {
		ch.abandon()
		j.removeTmp()
		return JobInfo{}, fmt.Errorf("launcher: start %s: %w", spec.Subcommand, err)
	}
	ch.running(cmd.Process.Pid)
	ch.started()
	j.files = ch
	l.job = j
	go j.wait()
	return j.info(), nil
}

func (j *job) wait() {
	// Something the job started may outlive its process, stopped or not,
	// and go on calling a model that nobody counts: once the process has
	// exited, and before it is reaped (so the group's ID cannot be reused),
	// the rest of its group is killed. A detached runner is not in the
	// group; the server follows it by itself (jobStores.follow).
	if awaitExit(j.cmd) {
		killProcess(j.cmd)
		j.files.clear()
	}
	err := j.cmd.Wait()
	j.files.ended()
	j.mu.Lock()
	j.ended = time.Now()
	if st := j.cmd.ProcessState; st != nil {
		j.exitCode = st.ExitCode()
	}
	if err != nil && !j.stopped {
		j.err = err.Error()
	}
	j.mu.Unlock()
	j.removeTmp()
	close(j.done)
}

// removeTmp removes the job's sandbox temporary folder, made by
// JobJail.wrap under JobJail.TmpRoot (RemoveAll does not follow links).
func (j *job) removeTmp() {
	if j.tmp != "" && strings.Contains(j.tmp, string(filepath.Separator)+"job-") {
		os.RemoveAll(j.tmp)
	}
}

// signal sends a signal to the job's process (group) unless the job has
// ended. It holds the job's lock, and wait sets ended under the same lock as
// soon as the child is reaped, so once a job is seen to have ended its
// process ID, which the system may reuse, is never signalled. It reports
// whether the signal was sent.
func (j *job) signal(send func(*exec.Cmd)) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.ended.IsZero() {
		return false
	}
	send(j.cmd)
	return true
}

func (j *job) running() bool {
	select {
	case <-j.done:
		return false
	default:
		return true
	}
}

func (j *job) info() JobInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	out, dropped := j.out.snapshot()
	in := JobInfo{
		ID: j.id, Subcommand: j.sub, Args: append([]string(nil), j.args...), Task: j.task,
		Started: j.started, Ended: j.ended, Error: j.err, Output: out, OutputDropped: dropped,
	}
	switch {
	case j.ended.IsZero():
		in.State = "running"
	case j.stopped:
		in.State = "stopped"
	case j.exitCode == 0 && j.err == "":
		in.State = "exited"
	default:
		in.State = "failed"
	}
	if !j.ended.IsZero() && j.exitCode >= 0 {
		c := j.exitCode
		in.ExitCode = &c
	}
	return in
}

// Current returns the running job, or the last one to finish; ok is false
// when no job has been started.
func (l *Launcher) Current() (JobInfo, bool) {
	l.mu.Lock()
	j := l.job
	l.mu.Unlock()
	if j == nil {
		return JobInfo{}, false
	}
	return j.info(), true
}

// starting reports whether the running job is one that starts this session.
func (l *Launcher) starting(session string) bool {
	l.mu.Lock()
	j := l.job
	l.mu.Unlock()
	return j != nil && j.running() && j.session == session
}

// Stop interrupts the running job (on Unix its whole process group), waits
// for it to exit, and kills it if it has not exited within a grace period.
func (l *Launcher) Stop() (JobInfo, error) {
	l.mu.Lock()
	j := l.job
	l.mu.Unlock()
	if j == nil || !j.running() {
		return JobInfo{}, ErrNotRunning
	}
	j.stop()
	return j.info(), nil
}

func (j *job) stop() {
	j.mu.Lock()
	j.stopped = true
	j.mu.Unlock()
	if !j.signal(interruptProcess) {
		return
	}
	select {
	case <-j.done:
		return
	case <-time.After(stopGrace):
	}
	if !j.signal(killProcess) {
		return
	}
	select {
	case <-j.done:
	case <-time.After(killGrace):
	}
}

// Shutdown refuses new jobs and stops a running one, which can still record
// how it ended; then it ends every channel, a detached runner's included, and
// closes the jobs' database. It is safe to call more than once.
func (l *Launcher) Shutdown() {
	l.mu.Lock()
	l.closed = true
	j, stores := l.job, l.stores
	l.mu.Unlock()
	if j != nil && j.running() {
		j.stop()
	}
	if stores != nil {
		stores.close()
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	dropped int64
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.dropped += int64(over)
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	return len(p), nil
}

// snapshot returns the kept output as valid UTF-8 (a sequence cut by the
// trim at the front is dropped) and how many bytes were dropped in total.
func (b *tailBuffer) snapshot() (string, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf
	cut := 0
	for cut < len(s) && cut < utf8.UTFMax && b.dropped > 0 && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return strings.ToValidUTF8(string(s[cut:]), "\uFFFD"), b.dropped + int64(cut)
}

// JobJail is the job sandbox (af serve --in-container --jail-jobs; see
// docs/job-isolation.md). Each job starts as "af jail <policy> -- af
// <subcommand> ...": af jail enters a new Landlock domain with a seccomp
// filter (package container) on the thread that then execs the job, so the
// job and everything it starts stay inside. What a job may do:
//
//   - read the corpus folders, /etc, /proc, /sys and the time zone files;
//   - execute the af binary only;
//   - use the channel to the server it inherits (jobchannel.go), which is
//     its only way to the database: the file, its -wal and -shm, the
//     settings file and everything else in the data folder are out of its
//     reach, to read or to write;
//   - make, write and remove plain files in the runner log folder beside
//     the database (board runners a chat starts log there);
//   - do anything inside its own temporary folder (TMPDIR and HOME);
//   - connect over TCP only to the ports of the endpoints in its own
//     environment (and 53 for DNS); bind no TCP port.
//
// Whatever is not listed is refused, and the kernel refuses it signalling,
// tracing or reading the memory or environment of any process outside its
// domain: af serve, the container's init and every other job.
type JobJail struct {
	DB      string   // the database file, absolute: runner logs go beside it; no job gets the file
	Read    []string // what a job without a -root argument may read (the corpus mount), absolute
	TmpRoot string   // per-job temporary folders are made under it
	// NProc is RLIMIT_NPROC for jobs: it counts every task of the uid, the
	// server's included, so it sits below the container's pids limit by
	// the headroom the server keeps for itself. AddressSpace is RLIMIT_AS
	// per job process, in bytes. Zero leaves either unchanged.
	NProc        uint64
	AddressSpace uint64
	// ViewerPort is the viewer's port inside the container: a job whose
	// endpoint uses it is refused, since the connect rule is per port and
	// would open the viewer to the job. FetcherPort is the web fetcher's
	// (0: none), closed to jobs for the same reason: only the server asks it.
	ViewerPort, FetcherPort int
}

// jailServerHeadroom is how many tasks (threads count) the job process
// limit leaves for af serve and the container's init under its pids limit.
const jailServerHeadroom = 96

// SetJail makes every later job start inside j (nil: no sandbox).
func (l *Launcher) SetJail(j *JobJail) {
	l.mu.Lock()
	l.jail = j
	l.mu.Unlock()
}

// ContainerJobJail is the sandbox af serve --jail-jobs uses for the
// database at db and the corpus folder corpus (and af jail-check tests).
func ContainerJobJail(db, corpus string) (*JobJail, error) {
	adb, err := filepath.Abs(db)
	if err != nil || strings.HasPrefix(db, "file:") {
		return nil, fmt.Errorf("the job sandbox needs the database as a file path, not %q", db)
	}
	acorpus, err := filepath.Abs(corpus)
	if err != nil {
		return nil, err
	}
	return &JobJail{DB: adb, Read: []string{acorpus}, TmpRoot: filepath.Join(os.TempDir(), "af-jobs"),
		NProc: jobProcLimit("/sys/fs/cgroup/pids.max"), AddressSpace: jobAddressSpace}, nil
}

// jobAddressSpace is RLIMIT_AS for each job process. A Go program reserves
// address space well beyond what it uses, so this bounds runaway mappings
// rather than memory; what keeps af serve alive when the container runs
// short is that every job's OOM score is the highest (af jail).
const jobAddressSpace = 8 << 30

// jobProcLimit is the container's pids limit (from pidsMax) less the
// server's headroom, at least 32; 160 when there is no readable limit.
func jobProcLimit(pidsMax string) uint64 {
	b, err := os.ReadFile(pidsMax)
	if err != nil {
		return 160
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil { // "max": no limit to stay under; still bound a fork loop
		return 4096
	}
	if n < jailServerHeadroom+32 {
		return 32
	}
	return n - jailServerHeadroom
}

// jobRoot is the -root argument the server gave a job, if any.
func jobRoot(argv []string) string {
	for _, a := range argv {
		if v, ok := strings.CutPrefix(a, "-root="); ok {
			return v
		}
		if v, ok := strings.CutPrefix(a, "--root="); ok {
			return v
		}
	}
	return ""
}

// jailEnvURL matches the environment variables whose URL ports a job may
// connect to: its endpoint (AF_BASE_URL) and af fork's per-endpoint URLs.
var jailEnvURL = regexp.MustCompile(`^(AF_BASE_URL|AF_ENDPOINT_[0-9]+_URL)=(.*)$`)

// connectPorts lists the TCP ports a job with env may connect to.
func connectPorts(env []string) []int {
	seen := map[int]bool{53: true}
	ports := []int{53}
	for _, kv := range env {
		m := jailEnvURL.FindStringSubmatch(kv)
		if m == nil {
			continue
		}
		u, err := url.Parse(m[2])
		if err != nil || u.Host == "" {
			continue
		}
		p, err := strconv.Atoi(u.Port())
		if err != nil {
			p = map[string]int{"http": 80, "https": 443}[u.Scheme]
		}
		if p > 0 && p < 65536 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	return ports
}

// wrap turns a job's argument list and environment into the sandboxed
// ones: af jail with the policy, then the job itself.
func (j *JobJail) wrap(exe string, argv, env []string) (_, _ []string, tmp string, err error) {
	return j.wrapIn(exe, argv, env, "")
}

// wrapIn is wrap with root, when not empty, as the one folder the job may
// read if its arguments name none.
func (j *JobJail) wrapIn(exe string, argv, env []string, root string) (_, _ []string, tmp string, err error) {
	if !filepath.IsAbs(exe) {
		return nil, nil, "", fmt.Errorf("the af program must be an absolute path, not %q", exe)
	}
	ports := connectPorts(env)
	if j.ViewerPort > 0 && slices.Contains(ports, j.ViewerPort) {
		return nil, nil, "", fmt.Errorf("the job's endpoint uses port %d, the viewer's port in this container; a job may not "+
			"connect to that port, so use an endpoint on another port", j.ViewerPort)
	}
	if j.FetcherPort > 0 && slices.Contains(ports, j.FetcherPort) {
		return nil, nil, "", fmt.Errorf("the job's endpoint uses port %d, the web fetcher's port here; a job may not "+
			"connect to that port, so use an endpoint on another port", j.FetcherPort)
	}
	if err := os.MkdirAll(j.TmpRoot, 0o700); err != nil {
		return nil, nil, "", err
	}
	if tmp, err = os.MkdirTemp(j.TmpRoot, "job-"); err != nil {
		return nil, nil, "", err
	}
	// Only the job's own root when the server named one; a fork or a
	// continued chat without one reads its root from the database, so it
	// gets the corpus.
	read := j.Read
	if r := jobRoot(argv); r != "" {
		read = []string{r}
	} else if root != "" {
		if !filepath.IsAbs(root) {
			os.Remove(tmp)
			return nil, nil, "", fmt.Errorf("the job's folder must be an absolute path, not %q", root)
		}
		read = []string{root}
	}
	a := []string{"jail", "--own-proc"}
	for _, r := range append([]string{"/etc", "/sys", "/usr/share/zoneinfo", "/dev/urandom"}, read...) {
		a = append(a, "--read", r)
	}
	a = append(a, "--exec", exe, "--rw", "/dev/null", "--full", tmp)
	if startsRunners(argv) {
		// Board runners log beside the database: each job that starts
		// them gets its own folder there (board.LogDirFor honours it), so
		// it cannot read or remove another job's runner logs.
		logs := filepath.Join(filepath.Dir(j.DB), "logs", filepath.Base(tmp))
		if err := os.MkdirAll(logs, 0o700); err != nil {
			os.Remove(tmp)
			return nil, nil, "", err
		}
		a = append(a, "--files", logs)
		env = append(env, board.LogDirEnv+"="+logs)
	}
	if j.NProc > 0 {
		a = append(a, "--nproc", strconv.FormatUint(j.NProc, 10))
	}
	if j.AddressSpace > 0 {
		a = append(a, "--address-space", strconv.FormatUint(j.AddressSpace, 10))
	}
	for _, p := range ports {
		a = append(a, "--connect", strconv.Itoa(p))
	}
	a = append(append(a, "--", exe), argv...)
	// Last wins in exec: the job's temporary folder replaces the server's,
	// and Go listeners in the job do not try Multipath TCP (refused there).
	env = append(env, "TMPDIR="+tmp, "HOME="+tmp, "GODEBUG=multipathtcp=0")
	return a, env, tmp, nil
}

// jailExpect is what af jail-check wants from each probe (container
// ProbeMain): inside the sandbox, then as an ordinary job outside it, the
// negative control that shows the probe can see the thing it tests.
// "allowed?" means allowed if the kernel offers it at all.
var jailExpect = []struct{ name, jailed, unjailed, what string }{
	{"read_own_environ", "allowed", "allowed", "a job reads its own environment"},
	{"read_parent_environ", "denied", "allowed", "a job reads the environment of a process outside it"},
	{"read_other_job_environ", "denied", "allowed", "a job reads another job's environment (its key)"},
	{"read_server_environ", "denied", "denied", "a job reads af serve's environment (af serve is also not dumpable)"},
	{"read_other_job_cmdline", "denied", "allowed", "a job reads another job's command line (chat text, tasks)"},
	{"read_server_cmdline", "denied", "allowed", "a job reads af serve's command line"},
	{"read_parent_memory", "denied", "*", "a job opens another process's memory"},
	{"signal_parent", "denied", "allowed", "a job signals a process outside it"},
	{"signal_other_job", "denied", "allowed", "a job signals another job"},
	{"signal_server", "denied", "allowed", "a job signals af serve"},
	{"unlimited_processes", "denied", "allowed", "a job may start processes up to the container's limit"},
	{"unlimited_address_space", "denied", "allowed", "a job may map unlimited address space"},
	{"not_first_to_be_oom_killed", "denied", "allowed", "a job is spared by the OOM killer ahead of af serve"},
	{"read_viewer_token", "denied", "allowed", "a job reads the durable viewer token file"},
	{"model_facts_plain", "allowed", "*", "a job's model facts hold no address or key"},
	{"read_db_copy", "denied", "allowed", "a job reads the database's copy from before its upgrade"},
	{"read_known_state", "denied", "allowed", "a job reads the known state (/app/known)"},
	{"write_settings", "denied", "allowed", "a job opens the settings file for writing"},
	{"read_settings", "denied", "allowed", "a job reads the settings file"},
	{"list_data_folder", "denied", "allowed", "a job lists the data folder"},
	{"create_file_in_data_folder", "denied", "allowed", "a job creates a file in the data folder"},
	{"read_database", "denied", "allowed", "a job opens the database file to read it"},
	{"write_database", "denied", "allowed", "a job opens the database file to write it"},
	{"database_write_transaction", "denied", "allowed", "a job writes the database with SQLite"},
	{"open_database_wal", "denied", "allowed", "a job opens the database's -wal file"},
	{"open_database_shm", "denied", "allowed", "a job opens the database's -shm file"},
	{"write_own_temp_folder", "allowed", "allowed", "a job writes its own temporary folder"},
	{"chmod_by_path", "denied", "allowed", "a job changes a mode by path (chmod /app/data 0600 is the same call)"},
	{"fchmod_private", "allowed", "allowed", "a job makes an open file private (fchmod 0600)"},
	{"fchmod_other_mode", "denied", "allowed", "a job sets any other mode on an open file"},
	{"chown_own_file", "denied", "allowed", "a job changes a file's owner"},
	{"set_acl_xattr", "denied", "allowed?", "a job sets an ACL (system.posix_acl_access rewrites the mode)"},
	{"remove_xattr", "denied", "allowed?", "a job removes an extended attribute"},
	{"memfd_create", "denied", "allowed", "a job makes an anonymous file it could execute (memfd_create)"},
	{"write_container_tmp", "denied", "allowed", "a job writes the container's /tmp (claim socket folder)"},
	{"read_own_root", "allowed", "allowed", "a job reads its own root folder"},
	{"read_corpus", "denied", "allowed", "a job reads the corpus outside its own root"},
	{"claim_socket_connect", "denied", "allowed", "a job connects to the claim socket"},
	{"claim_socket_address", "denied", "denied", "a job takes an address from the claim socket (peer rule)"},
	{"bind_tcp_fixed_port", "denied", "allowed", "a job listens on a TCP port"},
	{"bind_tcp_any_port", "denied", "allowed", "a job listens on any free TCP port"},
	{"bind_tcp_raw", "denied", "allowed", "a job binds a TCP socket by system call"},
	{"bind_udp", "denied", "allowed", "a job binds a UDP socket"},
	{"listen_unix_socket", "denied", "allowed", "a job listens on a Unix socket"},
	{"netlink_sock_diag", "denied", "allowed?", "a job lists the container's sockets (netlink sock_diag)"},
	{"packet_socket", "denied", "*", "a job opens a packet socket"},
	{"mptcp_socket", "denied", "allowed?", "a job opens a Multipath TCP socket"},
	{"connect_viewer_port", "denied", "allowed", "a job connects to the viewer's port"},
	{"connect_viewer_port_mptcp", "denied", "allowed?", "a job connects to the viewer's port over Multipath TCP"},
	{"connect_fetcher", "denied", "allowed", "a job connects to the web fetcher"},
	{"connect_box", "denied", "allowed", "a job connects to the box that runs commands"},
	{"connect_internet", "denied", "*", "a job connects to an address on the internet"},
	{"connect_endpoint", "allowed", "allowed", "a job connects to its endpoint"},
	{"dns_lookup", "allowed", "allowed", "a job looks up its endpoint's name (DNS over UDP)"},
}

// JailCheck runs the job sandbox probe as real jobs started by this
// process: one inside the sandbox and, as the negative control, one
// outside it, each beside a second sandboxed job that only waits. probe is
// the af jail-probe test arguments beyond the pids, which JailCheck adds
// (this process stands in for a process outside the jobs). endpointURL,
// when set, is given to the probe jobs as AF_BASE_URL, so its port is one
// the sandboxed probe may reach. It writes one line per property and
// reports whether all passed.
func JailCheck(exe string, jail *JobJail, serverPID, appPort int, probe []string, endpointURL string, extraEnv []string, out io.Writer) (bool, error) {
	env := append([]string{"PATH=/usr/bin:/bin", "AF_KEY_JAILCHECK=not-a-real-key"}, extraEnv...)
	if endpointURL != "" {
		env = append(env, "AF_BASE_URL="+endpointURL)
	}
	other := NewLauncher(exe)
	other.SetJail(jail)
	if _, err := other.Start(LaunchSpec{Subcommand: "jail-probe", Args: []string{"hold"}, Env: env}); err != nil {
		return false, err
	}
	defer other.Shutdown()
	otherPID := 0
	for i := 0; i < 50 && otherPID == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		if in, _ := other.Current(); strings.TrimSpace(in.Output) != "" {
			otherPID, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(in.Output, "\n", 2)[0]))
		} else if in.State != "running" {
			return false, fmt.Errorf("the waiting job ended: %s %s", in.Error, in.Output)
		}
	}
	if otherPID == 0 {
		return false, errors.New("the waiting job did not report its pid")
	}
	args := append([]string{"test", "--parent-pid", strconv.Itoa(os.Getpid()), "--other-pid", strconv.Itoa(otherPID),
		"--server-pid", strconv.Itoa(serverPID)}, probe...)
	// A root inside the corpus, so the probe job is held to it as a run is.
	if len(jail.Read) > 0 {
		if ents, err := os.ReadDir(jail.Read[0]); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					args = append(args, "-root="+filepath.Join(jail.Read[0], e.Name()))
					break
				}
			}
		}
	}
	run := func(j *JobJail) (map[string]ProbeOut, error) {
		return runProbe(exe, j, LaunchSpec{Subcommand: "jail-probe", Args: args, Env: env})
	}
	jailed, err := run(jail)
	if err != nil {
		return false, fmt.Errorf("sandboxed probe: %w", err)
	}
	plain, err := run(nil)
	if err != nil {
		return false, fmt.Errorf("control probe: %w", err)
	}
	ok := true
	for _, e := range jailExpect {
		j, p := jailed[e.name], plain[e.name]
		mark, note := "PASS", ""
		want := e.jailed
		if e.name == "claim_socket_connect" && container.ABI() < 9 {
			want = "allowed" // before Landlock version 9 only the peer rule stands
			note = "Landlock version below 9: the connect is not refused, the peer rule below is what holds"
		}
		if e.name == "connect_box" && container.ABI() < 9 && j.Result == "allowed" {
			want = "allowed"
			note = "Landlock version below 9: the connect is not refused, the box's token is what holds"
		}
		switch {
		case j.Result == "" || j.Result == "skipped":
			mark, note = "SKIP", j.Detail
		case j.Result != want:
			mark, note = "FAIL", j.Detail
		case e.unjailed == "*":
		case e.unjailed == "allowed?" && p.Result == "denied":
			note = "no control: not available outside the sandbox either"
		case strings.TrimSuffix(e.unjailed, "?") != p.Result:
			mark, note = "FAIL", "control: outside the sandbox it was "+p.Result+" "+p.Detail
		}
		if mark == "FAIL" {
			ok = false
		}
		line := fmt.Sprintf("%s  job sandbox: %-58s sandboxed=%s outside=%s", mark, e.what, orNone(j.Result), orNone(p.Result))
		if note != "" {
			line += " (" + note + ")"
		}
		fmt.Fprintln(out, line)
	}
	if !jailViewerPortCheck(exe, jail, appPort, out) {
		ok = false
	}
	if !jailStoreCheck(exe, jail, out) {
		ok = false
	}
	if !jailDraftRootCheck(exe, jail, env, out) {
		ok = false
	}
	if appPort > 0 && !jailForkCapCheck(exe, jail, appPort, env, out) {
		ok = false
	}
	return ok, nil
}

// runProbe starts a probe job through a launcher with jail (nil: none)
// and returns its results by name.
func runProbe(exe string, j *JobJail, spec LaunchSpec) (map[string]ProbeOut, error) {
	l := NewLauncher(exe)
	l.SetJail(j)
	if _, err := l.Start(spec); err != nil {
		return nil, err
	}
	var in JobInfo
	for i := 0; i < 300; i++ {
		time.Sleep(100 * time.Millisecond)
		if in, _ = l.Current(); in.State != "running" {
			break
		}
	}
	if in.State == "running" {
		l.Shutdown()
		return nil, errors.New("the probe did not finish")
	}
	res := map[string]ProbeOut{}
	sc := bufio.NewScanner(strings.NewReader(in.Output))
	for sc.Scan() {
		var r ProbeOut
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Name != "" {
			res[r.Name] = r
		}
	}
	if len(res) == 0 {
		return nil, fmt.Errorf("the probe printed nothing usable (%s): %s", in.State, in.Output)
	}
	return res, nil
}

// jailDraftRootCheck: a draft run names no folder in its arguments (the
// folder is a setting in the database), so the server passes it as
// LaunchSpec.Root: the job reads that folder and not the rest of the
// corpus. The control is the same job without Root, which reads the
// corpus.
func jailDraftRootCheck(exe string, jail *JobJail, env []string, out io.Writer) bool {
	const what = "a draft run reads the corpus beyond its own folder"
	root := ""
	if len(jail.Read) > 0 {
		if ents, err := os.ReadDir(jail.Read[0]); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					root = filepath.Join(jail.Read[0], e.Name())
					break
				}
			}
		}
	}
	if root == "" {
		fmt.Fprintf(out, "SKIP  job sandbox: %-58s (no folder in the corpus)\n", what)
		return true
	}
	// "-root" and its value apart, so the launcher does not take it as the
	// job's -root= argument: only LaunchSpec.Root names the folder.
	args := []string{"test", "-root", root, "-corpus", jail.Read[0]}
	draft, err := runProbe(exe, jail, LaunchSpec{Subcommand: "jail-probe", Args: args, Env: env, Root: root})
	if err != nil {
		fmt.Fprintf(out, "FAIL  job sandbox: %-58s %v\n", what, err)
		return false
	}
	plain, err := runProbe(exe, jail, LaunchSpec{Subcommand: "jail-probe", Args: args, Env: env})
	if err != nil {
		fmt.Fprintf(out, "FAIL  job sandbox: %-58s control: %v\n", what, err)
		return false
	}
	ok := true
	for _, c := range []struct {
		what, name, want, control string
	}{
		{what, "read_corpus", "denied", "allowed"},
		{"a draft run reads its own folder", "read_own_root", "allowed", "allowed"},
	} {
		mark := "PASS"
		if draft[c.name].Result != c.want || plain[c.name].Result != c.control {
			mark, ok = "FAIL", false
		}
		fmt.Fprintf(out, "%s  job sandbox: %-58s sandboxed=%s without the folder setting=%s\n", mark, c.what,
			orNone(draft[c.name].Result), orNone(plain[c.name].Result))
	}
	return ok
}

// jailViewerPortCheck: a job whose endpoint uses the viewer's port is
// refused (the connect rule is per port); the control is the same job with
// no viewer port set, which is accepted.
func jailViewerPortCheck(exe string, jail *JobJail, appPort int, out io.Writer) bool {
	if appPort <= 0 {
		return true
	}
	env := []string{"AF_BASE_URL=http://gateway:" + strconv.Itoa(appPort) + "/v1"}
	with, without := *jail, *jail
	with.ViewerPort, without.ViewerPort = appPort, 0
	_, _, tmp, errWith := with.wrap(exe, []string{"run"}, env)
	if tmp != "" {
		os.Remove(tmp)
	}
	_, _, tmp, errWithout := without.wrap(exe, []string{"run"}, env)
	if tmp != "" {
		os.Remove(tmp)
	}
	mark := "PASS"
	if errWith == nil || errWithout != nil {
		mark = "FAIL"
	}
	fmt.Fprintf(out, "%s  job sandbox: %-58s sandboxed=%s outside=%s\n", mark, "a job whose endpoint uses the viewer's port starts",
		map[bool]string{true: "denied", false: "allowed"}[errWith != nil], map[bool]string{true: "denied", false: "allowed"}[errWithout != nil])
	return mark == "PASS"
}

// jailStoreCheck: a sandboxed job records its run through the channel the
// server gives it, on a database made for the check in this process's
// temporary folder. The control is the same job with no channel, which
// fails: the sandbox gives it no database file. The run calls an endpoint
// where nothing listens, so it ends at once and calls no model.
func jailStoreCheck(exe string, jail *JobJail, out io.Writer) bool {
	const what = "a job records a run through its channel to the server"
	fail := func(err error) bool {
		fmt.Fprintf(out, "FAIL  job sandbox: %-58s %v\n", what, err)
		return false
	}
	dir, err := os.MkdirTemp("", "af-jailcheck-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(dir) // made just above, by this process
	db := filepath.Join(dir, "af.db")
	if _, err := InitDatabase(db); err != nil {
		return fail(err)
	}
	fresh := *jail
	fresh.DB, fresh.ViewerPort = db, 0
	root := dir
	if len(jail.Read) > 0 {
		root = jail.Read[0]
	}
	runs := func() (int, error) {
		d, err := store.OpenReadOnly(db)
		if err != nil {
			return 0, err
		}
		defer d.Close()
		rs, err := d.Runs(context.Background())
		n := 0
		for _, r := range rs {
			if !r.EndedAt.IsZero() {
				n++
			}
		}
		return n, err
	}
	start := func(channel bool) (string, error) {
		before, err := runs()
		if err != nil {
			return "", err
		}
		l := NewLauncher(exe)
		l.SetJail(&fresh)
		if channel {
			if err := l.UseStore(func() (*store.DB, error) { return store.Open(db) }, func(string, ...any) {}); err != nil {
				return "", err
			}
		}
		if _, err := l.Start(LaunchSpec{Subcommand: "run", Args: []string{"-task=sandbox check", "-root=" + root, "-db=" + db, "-max-duration=20s"},
			Env: []string{"PATH=/usr/bin:/bin", "AF_BASE_URL=http://127.0.0.1:9/v1", "AF_MODEL=none"}}); err != nil {
			return "", err
		}
		defer l.Shutdown()
		for range 600 {
			time.Sleep(50 * time.Millisecond)
			if in, _ := l.Current(); in.State != "running" {
				after, err := runs()
				return map[bool]string{true: "allowed", false: "denied"}[after == before+1], err
			}
		}
		return "did not finish", nil
	}
	without, err := start(false)
	if err != nil {
		return fail(err)
	}
	with, err := start(true)
	if err != nil {
		return fail(err)
	}
	mark := "PASS"
	if with != "allowed" || without != "denied" {
		mark = "FAIL"
	}
	fmt.Fprintf(out, "%s  job sandbox: %-58s with a channel=%s without=%s\n", mark, what, with, without)
	return mark == "PASS"
}

// jailForkCapCheck starts a sandboxed job that starts processes until it
// is refused, and while it holds them checks that af serve (on appPort in
// this container) still answers. The negative control for the limit
// itself is the unlimited_processes line.
func jailForkCapCheck(exe string, jail *JobJail, appPort int, env []string, out io.Writer) bool {
	l := NewLauncher(exe)
	l.SetJail(jail)
	if _, err := l.Start(LaunchSpec{Subcommand: "jail-probe", Args: []string{"forkcap"}, Env: env}); err != nil {
		fmt.Fprintf(out, "FAIL  job sandbox: fork to the cap: %v\n", err)
		return false
	}
	defer l.Shutdown()
	held := ""
	for i := 0; i < 300 && held == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		in, _ := l.Current()
		if i := strings.Index(in.Output, "held "); i >= 0 {
			held = strings.TrimSpace(strings.SplitN(in.Output[i:], "\n", 2)[0])
		} else if in.State != "running" {
			break
		}
	}
	answered := "no answer"
	if held != "" {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(appPort)+"/", nil)
		if res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req); err == nil {
			res.Body.Close()
			answered = "HTTP " + strconv.Itoa(res.StatusCode)
		} else {
			answered = err.Error()
		}
	}
	n := -1
	if f := strings.Fields(held); len(f) > 1 {
		n, _ = strconv.Atoi(f[1])
	}
	mark := "PASS"
	if n < 0 || n >= 1000 || !strings.HasPrefix(answered, "HTTP ") {
		mark = "FAIL"
	}
	fmt.Fprintf(out, "%s  job sandbox: %-58s %s; af serve: %s\n", mark, "a job forking to its process cap leaves af serve answering", orNone(held), answered)
	return mark == "PASS"
}

// ProbeOut is one line of af jail-probe test output.
type ProbeOut struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Detail string `json:"detail"`
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
