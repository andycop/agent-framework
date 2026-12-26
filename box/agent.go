//go:build linux

package box

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/andycop/agent-framework/web"
)

// Agent is the box itself: it runs the commands in this container (affwd
// -box). Its work area holds a folder per session, in that one per worker,
// and in that the worker's copies ("files", "files-2" for the folder of a
// task with another scope) and its home. When it may switch users, each
// worker is one, so that neither another worker's files nor its processes
// are within reach, and what a worker left behind is known by its owner.
//
// It is root without the right to look into others' files (no
// CAP_DAC_OVERRIDE): it makes a copy while the folder is its own and hands it
// over last, and to remove one it first takes the folders back.
type Agent struct {
	corpus, work *os.Root
	workDir      string
	users        bool
	shared       []string
	path         string
	proxy        string // host:port here, "" for none
	procs        uint64

	uid atomic.Int64 // the last one given out

	mu       sync.Mutex // taken before a session's
	sessions map[string]*session
}

var _ Box = (*Agent)(nil)

// AgentOptions say what an Agent works on.
type AgentOptions struct {
	Corpus string // what is copied; only read
	Work   string // the work area, the Agent's own
	// Shared are folders every user may write to, such as /tmp, from which a
	// session's files are removed too. Only used with users.
	Shared []string
	// OneUser runs every command as the Agent's own user, as it does anyway
	// when it is not root.
	OneUser bool
	// FirstUID is the first user of a worker (0: 20000).
	FirstUID int
	// Proxy is the address in here, host:port, on which commands with a key
	// find the proxy ("": there is none).
	Proxy string
	// Procs is the most processes the user of a command may have (0: no
	// limit of its own).
	Procs uint64
}

const (
	firstUID = 20000
	lastUID  = 65000
	// spare is what a copy must leave free in the work area.
	spare = 16 << 20
	// drainTime is how long the output of a command that has ended is waited
	// for, should something still hold it open.
	drainTime = 300 * time.Millisecond
	killTime  = 10 * time.Second
)

type session struct {
	name   string
	ctx    context.Context // ends when it is flushed
	cancel context.CancelFunc
	busy   sync.WaitGroup // requests in hand

	mu      sync.Mutex
	over    bool
	workers map[string]*worker
}

type worker struct {
	name string
	uid  int // 0: the Agent's own user

	// turn is held while a command runs: what is killed at its end is
	// everything the worker has.
	turn chan struct{}

	mu     sync.Mutex        // held while a copy is made
	home   bool              // its home is there
	copies map[string]string // by Place.Folder: the copy's folder
	job    string
	// running are, where there is but one user, the process groups of the
	// commands and the mark in their environment (markName).
	running map[int]string
}

// markName is the variable by which the processes of a command are known
// where all workers are one user.
const markName = "BOX_COMMAND"

// NewAgent opens the folders.
func NewAgent(o AgentOptions) (*Agent, error) {
	corpus, err := os.OpenRoot(o.Corpus)
	if err != nil {
		return nil, fmt.Errorf("the box's corpus: %w", err)
	}
	work, err := os.OpenRoot(o.Work)
	if err != nil {
		corpus.Close()
		return nil, fmt.Errorf("the box's work area: %w", err)
	}
	dir, err := filepath.Abs(o.Work)
	if err != nil {
		return nil, err
	}
	a := &Agent{corpus: corpus, work: work, workDir: dir, users: !o.OneUser && os.Geteuid() == 0, shared: o.Shared, sessions: map[string]*session{},
		path: os.Getenv("PATH"), proxy: o.Proxy, procs: o.Procs}
	a.uid.Store(int64(cmp.Or(o.FirstUID, firstUID) - 1))
	if a.path == "" {
		a.path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	return a, nil
}

// enter finds a session, or makes one, for a request; leave ends it.
func (a *Agent) enter(name string, create bool) (*session, error) {
	if err := CheckName("session", name); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[name]
	if s == nil {
		if !create {
			return nil, nil
		}
		s = &session{name: name, workers: map[string]*worker{}}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		a.sessions[name] = s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return nil, Error("the session has ended")
	}
	s.busy.Add(1)
	return s, nil
}

func (a *Agent) worker(s *session, name string, create bool) (*worker, error) {
	if err := CheckName("worker", name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[name]
	if w == nil && create {
		w = &worker{name: name, copies: map[string]string{}, running: map[int]string{}, turn: make(chan struct{}, 1)}
		if a.users {
			if w.uid = int(a.uid.Add(1)); w.uid > lastUID {
				return nil, Error("the box has had more workers than it has users for; it has to be started again")
			}
		}
		s.workers[name] = w
	}
	return w, nil
}

// folder checks a Place's folder and returns the one to copy. Links are not
// followed, as the file tools do not follow them.
func (a *Agent) folder(name string) (string, error) {
	bad := Error(fmt.Sprintf("the box cannot copy %q", clip(name, 100)))
	if name == "" || !filepath.IsLocal(name) || path.Clean(name) != name {
		return "", bad
	}
	if name == "." {
		return name, nil
	}
	at, last := "", fs.FileInfo(nil)
	for _, part := range strings.Split(name, "/") {
		at = path.Join(at, part)
		fi, err := a.corpus.Lstat(at)
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			return "", bad
		}
		last = fi
	}
	switch {
	case last.IsDir():
		return name, nil
	case last.Mode().IsRegular():
		return path.Dir(name), nil
	}
	return "", bad
}

// Prepare implements Box.
func (a *Agent) Prepare(ctx context.Context, p Place) error {
	if err := errors.Join(CheckName("session", p.Session), CheckName("worker", p.Worker)); err != nil {
		return err
	}
	from, err := a.folder(p.Folder)
	if err != nil {
		return err
	}
	s, err := a.enter(p.Session, true)
	if err != nil {
		return err
	}
	defer s.busy.Done()
	w, err := a.worker(s, p.Worker, true)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.copies[p.Folder] != "" {
		return nil
	}
	for f, dir := range w.copies { // a file's folder may have one already
		if same, err := a.folder(f); err == nil && same == from {
			w.copies[p.Folder] = dir
			return nil
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()

	need, err := a.size(ctx, from)
	if err != nil {
		return err
	}
	st, err := a.Status(ctx)
	if err != nil {
		return err
	}
	if need+spare > st.FreeBytes {
		return Error(fmt.Sprintf("the folder needs %d MiB for a copy of its own and the box has %d of its %d MiB free; a task confined to a smaller folder needs less",
			mib(need), mib(st.FreeBytes), mib(st.SizeBytes)))
	}
	base := path.Join(s.name, w.name)
	if !w.home {
		for _, x := range []struct {
			dir  string
			mode fs.FileMode
		}{{s.name, 0o711}, {base, 0o750}} {
			if err := a.work.Mkdir(x.dir, x.mode); err != nil && !errors.Is(err, fs.ErrExist) {
				return a.spoilt(err)
			}
		}
		// Whatever the worker allows on its own files, only it gets there.
		if w.uid != 0 {
			if err := a.work.Lchown(base, 0, w.uid); err != nil {
				return a.spoilt(err)
			}
		}
		for _, d := range []string{path.Join(base, "home", "tmp"), path.Join(base, "home")} {
			if err := a.work.MkdirAll(d, 0o700); err != nil {
				return a.spoilt(err)
			}
			if err := a.give(d, w.uid); err != nil {
				return a.spoilt(err)
			}
		}
		w.home = true
	}
	name := "files"
	if n := a.copiesOf(w); n > 0 {
		name = fmt.Sprintf("files-%d", n+1)
	}
	to := path.Join(base, name)
	err = a.copyTree(ctx, from, to, w.uid)
	if err == nil {
		w.copies[p.Folder] = filepath.Join(a.workDir, filepath.FromSlash(to))
		return nil
	}
	a.remove(a.work, to)
	if s.ctx.Err() != nil {
		return Error("the session has ended")
	}
	return a.spoilt(err)
}

func mib(n int64) int64 { return (n + 1<<20 - 1) >> 20 }

// copiesOf counts a worker's copies; two names may share one.
func (a *Agent) copiesOf(w *worker) int {
	dirs := slices.Collect(maps.Values(w.copies))
	slices.Sort(dirs)
	return len(slices.Compact(dirs))
}

// spoilt puts an error of making a copy in words.
func (a *Agent) spoilt(err error) error {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return Error("the box's work area is full, so the folder could not be copied")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Error("the folder was not copied in time")
	}
	return Error("the folder could not be copied: " + err.Error())
}

// give hands a file over to a worker's user.
func (a *Agent) give(name string, uid int) error {
	if uid == 0 {
		return nil
	}
	return a.work.Lchown(name, uid, uid)
}

// size is what a copy of a folder takes in the work area.
func (a *Agent) size(ctx context.Context, from string) (n int64, err error) {
	err = fs.WalkDir(a.corpus.FS(), from, func(_ string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil // copyTree leaves it out too
		}
		n += 1 << 10 // the entry itself, about
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += (fi.Size() + 4095) &^ 4095
			}
		}
		return nil
	})
	return n, err
}

// copyTree copies a folder. What cannot be read, and what is neither a
// file, a folder nor a link, is left out. The copy can be written to, also
// where the original cannot.
func (a *Agent) copyTree(ctx context.Context, from, to string, uid int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.work.Mkdir(to, 0o700); err != nil {
		return err
	}
	es, err := fs.ReadDir(a.corpus.FS(), from)
	if err != nil && !errors.Is(err, fs.ErrPermission) {
		return err
	}
	for _, e := range es {
		src, dst := path.Join(from, e.Name()), path.Join(to, e.Name())
		switch {
		case e.IsDir():
			err = a.copyTree(ctx, src, dst, uid)
		case e.Type().IsRegular():
			err = a.copyFile(ctx, src, dst, uid)
		case e.Type()&fs.ModeSymlink != 0:
			var target string
			if target, err = a.corpus.Readlink(src); err == nil {
				if err = a.work.Symlink(target, dst); err == nil {
					err = a.give(dst, uid)
				}
			}
		default:
			err = nil
		}
		if err != nil {
			return err
		}
	}
	fi, err := a.corpus.Lstat(from)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()&0o755 | 0o700
	if strings.Count(to, "/") == 2 { // the copy itself: closed to the other workers
		mode = 0o700
	}
	if err := a.work.Chmod(to, mode); err != nil {
		return err
	}
	return a.give(to, uid)
}

func (a *Agent) copyFile(ctx context.Context, src, dst string, uid int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := a.corpus.Open(src)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := a.work.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(fi.Mode().Perm()&0o755 | 0o600)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil { // build tools go by it
		err = a.work.Chtimes(dst, fi.ModTime(), fi.ModTime())
	}
	if err != nil {
		return err
	}
	return a.give(dst, uid)
}

// first is what sh runs before the command itself, given as $1: should the
// box run out of memory, a command is killed and not the Agent; and no more
// than $2 processes (0: any number), so that one worker that starts them
// without end leaves room for the others and for the Agent to kill them.
//
// The limit is set here and never on the Agent. The kernel counts for it
// all that a user runs in the user namespace and those within, and the
// Agent's root shares both with every other rootless container and with
// podman itself: a busy container elsewhere would keep the Agent from
// starting a thread, which ends it. The letter is u in bash and p in dash.
const first = `{ echo 1000 >/proc/self/oom_score_adj; } 2>/dev/null
[ "$2" = 0 ] || ulimit -u "$2" 2>/dev/null || ulimit -p "$2" || exit 126
exec sh -c "$1"`

// noProxy is what commands reach without the proxy: servers they start
// themselves, which end with the command.
const noProxy = "localhost,127.0.0.1,::1"

// Exec implements Box.
func (a *Agent) Exec(ctx context.Context, c Command) (Result, error) {
	if err := errors.Join(CheckName("session", c.Session), CheckName("worker", c.Worker), CheckCommand(c.Shell)); err != nil {
		return Result{}, err
	}
	if c.Timeout <= 0 || c.Timeout > MaxTimeout {
		return Result{}, Error(fmt.Sprintf("a command may take up to %s", MaxTimeout))
	}
	if c.Keep <= 0 || c.Keep > MaxOutput {
		c.Keep = MaxOutput
	}
	if c.Proxy != "" && (a.proxy == "" || web.CheckKey(c.Proxy) != nil) {
		return Result{}, Error("this box has no way to the session's websites")
	}
	none := Error("nothing has been copied for this command")
	s, err := a.enter(c.Session, false)
	if err != nil || s == nil {
		return Result{}, cmpErr(err, none)
	}
	defer s.busy.Done()
	w, err := a.worker(s, c.Worker, false)
	if err != nil || w == nil {
		return Result{}, cmpErr(err, none)
	}
	w.mu.Lock()
	if w.job != c.Job { // a command of the job before may still be running
		a.kill(w)
		w.job = c.Job
	}
	w.mu.Unlock()
	over := Error("the session has ended")
	select {
	case w.turn <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-s.ctx.Done():
		return Result{}, over
	}
	defer func() { <-w.turn }()
	r, out, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer out.Close()

	w.mu.Lock()
	dir := w.copies[c.Folder]
	if dir == "" {
		w.mu.Unlock()
		r.Close()
		return Result{}, none
	}
	home := filepath.Join(a.workDir, s.name, w.name, "home")
	cmd := exec.Command("/bin/sh", "-c", first, "sh", c.Shell, strconv.FormatUint(a.procs, 10))
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + a.path, "HOME=" + home, "TMPDIR=" + filepath.Join(home, "tmp"), "USER=worker", "LOGNAME=worker", "LANG=C.UTF-8", "TERM=dumb"}
	if c.Proxy != "" {
		u := web.ProxyURL(a.proxy, c.Proxy)
		for _, n := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			cmd.Env = append(cmd.Env, n+"="+u)
		}
		cmd.Env = append(cmd.Env, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mark := ""
	if w.uid != 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(w.uid), Gid: uint32(w.uid)}
	} else {
		mark = markName + "=" + web.NewKey()
		cmd.Env = append(cmd.Env, mark)
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		w.mu.Unlock()
		r.Close()
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ENOMEM) {
			return Result{}, Error("the command could not be started: the box has no room for another process")
		}
		return Result{}, Error("the command could not be started: " + err.Error())
	}
	group := cmd.Process.Pid
	w.running[group] = mark
	w.mu.Unlock()
	out.Close()

	keep, drained := newOutput(c.Keep), make(chan struct{})
	go func() {
		defer close(drained)
		defer r.Close()
		io.Copy(keep, r)
	}()
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	limit := time.NewTimer(c.Timeout)
	defer limit.Stop()
	var res Result
	select {
	case <-ended:
	case <-limit.C:
		res.TimedOut = true
	case <-ctx.Done(): // nobody waits for it any more
	case <-s.ctx.Done():
	}
	stopped := res.TimedOut || ctx.Err() != nil || s.ctx.Err() != nil
	if stopped {
		syscall.Kill(-group, syscall.SIGKILL)
		<-ended
	}
	res.Took = time.Since(start)
	// Nothing outlives its command, however it was started: in the
	// background, in a session of its own, or by a process that has ended.
	w.mu.Lock()
	a.kill(w)
	w.mu.Unlock()
	select {
	case <-drained:
	case <-time.After(drainTime):
	}
	switch {
	case s.ctx.Err() != nil:
		return Result{}, over
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	}
	res.ExitCode = cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		res.ExitCode = 128 + int(ws.Signal()) // as a shell says it
	}
	res.Output, res.Bytes, res.Cut = keep.take()
	return res, nil
}

func cmpErr(err error, or Error) error {
	if err != nil {
		return err
	}
	return or
}

// End implements Box.
func (a *Agent) End(_ context.Context, name, who, job string) error {
	s, err := a.enter(name, false)
	if err != nil || s == nil {
		return err
	}
	defer s.busy.Done()
	w, err := a.worker(s, who, false)
	if err != nil || w == nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.job == job {
		a.kill(w)
	}
	return nil
}

// kill kills all that a worker has running. w.mu is held.
func (a *Agent) kill(w *worker) {
	defer clear(w.running)
	if w.uid == 0 {
		// By their mark, and by the group for one that has cleared its
		// environment: one that did that and left the group as well is
		// missed, which takes a user for each worker.
		for g, mark := range w.running {
			syscall.Kill(-g, syscall.SIGKILL)
			for end := time.Now().Add(killTime); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				pids := processes(func(pid, _ string) bool {
					b, err := os.ReadFile("/proc/" + pid + "/environ")
					return err == nil && slices.Contains(strings.Split(string(b), "\x00"), mark)
				})
				if len(pids) == 0 {
					break
				}
				for _, p := range pids {
					syscall.Kill(p, syscall.SIGKILL)
				}
			}
		}
		return
	}
	// As that user, everything it has at once: listing its processes and
	// killing each misses one that has started another and ended by then. The
	// list is for when there is no room to start this, and to see it done.
	for end := time.Now().Add(killTime); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		all := exec.Command("/bin/sh", "-c", "kill -9 -1")
		all.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(w.uid), Gid: uint32(w.uid)}}
		err := all.Run()
		var none *exec.ExitError // it ran; there may have been nothing to kill
		ran := err == nil || errors.As(err, &none)
		pids := processesOf(w.uid)
		if ran && len(pids) == 0 {
			break
		}
		for _, p := range pids {
			syscall.Kill(p, syscall.SIGKILL)
		}
	}
}

// processesOf lists a user's processes, but for those only waiting to be
// collected.
func processesOf(uid int) []int {
	return processes(func(_, of string) bool { return of == strconv.Itoa(uid) })
}

// processes lists those that are mine, told by their number and user, but
// for those only waiting to be collected.
func processes(mine func(pid, uid string) bool) (out []int) {
	es, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/status")
		if err != nil {
			continue
		}
		uid, dead := "", false
		for l := range strings.Lines(string(b)) {
			switch f := strings.Fields(l); {
			case len(f) > 1 && f[0] == "Uid:":
				uid = f[1]
			case len(f) > 1 && f[0] == "State:":
				dead = f[1] == "Z" || f[1] == "X"
			}
		}
		if !dead && mine(e.Name(), uid) {
			out = append(out, pid)
		}
	}
	return out
}

// Flush implements Box.
func (a *Agent) Flush(_ context.Context, name string) error {
	// The name is checked before anything is removed, and the work area is
	// an os.Root: nothing outside it can be named.
	if err := CheckName("session", name); err != nil {
		return err
	}
	a.mu.Lock()
	s := a.sessions[name]
	a.mu.Unlock()
	if s == nil {
		return a.remove(a.work, name)
	}
	s.mu.Lock()
	first := !s.over
	s.over = true
	s.mu.Unlock()
	s.cancel()
	s.busy.Wait()
	if !first {
		return nil // whoever came first is removing it
	}
	// It is over, so nothing adds a worker any more.
	for _, w := range s.workers {
		w.mu.Lock()
		a.kill(w)
		w.mu.Unlock()
		a.sweep(w.uid)
	}
	err := a.remove(a.work, name)
	a.mu.Lock()
	delete(a.sessions, name)
	a.mu.Unlock()
	return err
}

// sweep removes a user's files from the folders all users share.
func (a *Agent) sweep(uid int) {
	if uid == 0 {
		return
	}
	for _, dir := range a.shared {
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		es, _ := fs.ReadDir(root.FS(), ".")
		for _, e := range es {
			fi, err := root.Lstat(e.Name())
			if err != nil {
				continue
			}
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
				a.remove(root, e.Name())
			}
		}
		root.Close()
	}
}

// remove removes a file, or a folder with all in it, below root.
func (a *Agent) remove(root *os.Root, name string) error {
	if name == "" || name == "." || !filepath.IsLocal(name) {
		return Error("not a name of something in the box's work area")
	}
	if err := a.takeBack(root, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return root.RemoveAll(name)
}

// takeBack makes the folders below name the Agent's own again, so that it
// can remove what is in them.
func (a *Agent) takeBack(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if err != nil || !fi.IsDir() {
		return err
	}
	if a.users {
		if err := root.Lchown(name, 0, 0); err != nil {
			return err
		}
	}
	if err := root.Chmod(name, 0o700); err != nil {
		return err
	}
	es, err := fs.ReadDir(root.FS(), name)
	if err != nil {
		return err
	}
	for _, e := range es {
		if e.IsDir() {
			if err := a.takeBack(root, path.Join(name, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Status implements Box.
func (a *Agent) Status(context.Context) (Status, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(a.workDir, &st); err != nil {
		return Status{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return Status{Sessions: slices.Sorted(maps.Keys(a.sessions)), Users: a.users,
		FreeBytes: int64(st.Bavail) * int64(st.Bsize), SizeBytes: int64(st.Blocks) * int64(st.Bsize)}, nil
}
