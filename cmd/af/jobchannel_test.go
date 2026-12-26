//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/container"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// jobBench starts real af jobs (this test binary as af) through the
// launcher, as af serve does, against a fake model.
type jobBench struct {
	t      *testing.T
	l      *serve.Launcher
	root   string
	dbPath string
	db     *store.DB // read-only, as the page's
	box    box.Box   // set before the first job: what runs the sessions' commands
	proxy  web.Gate  // the same: the way of those to websites

	mu  sync.Mutex
	log []string // what the server logged: refusals
}

func newJobBench(t *testing.T, jailed bool, respond func(role, first string, n int, last string) (string, [][2]string)) *jobBench {
	t.Helper()
	if !jobstore.Supported {
		t.Skip("no job channel here")
	}
	b := &jobBench{t: t}
	b.root, b.dbPath, _ = boardEnv(t, respond)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b.l = serve.NewLauncher(exe)
	if jailed {
		if container.ABI() < container.MinABI {
			t.Skipf("Landlock version %d here", container.ABI())
		}
		if raceBuild {
			t.Skip("a -race build is dynamically linked: see TestFreshDataFolderUnderJail")
		}
		j, err := serve.ContainerJobJail(b.dbPath, b.root)
		if err != nil {
			t.Fatal(err)
		}
		j.TmpRoot = filepath.Join(t.TempDir(), "jobs")
		b.l.SetJail(j)
	}
	open := func() (*store.DB, error) {
		db, err := store.Open(b.dbPath)
		if err == nil && b.box != nil {
			db.UseBox(b.box, b.root)
			if b.proxy != nil {
				db.UseProxy(b.proxy)
			}
		}
		return db, err
	}
	if err := b.l.UseStore(open, func(f string, args ...any) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.log = append(b.log, fmt.Sprintf(f, args...))
	}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(b.dbPath) // creates it, for the read-only handle
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if b.db, err = store.OpenReadOnly(b.dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.l.Shutdown(); b.db.Close() })
	return b
}

func (b *jobBench) env() []string {
	return append(os.Environ(), beAFEnv+"=1")
}

// job runs one job to its end and returns its output.
func (b *jobBench) job(spec serve.LaunchSpec) string {
	b.t.Helper()
	spec.Env = b.env()
	if _, err := b.l.Start(spec); err != nil {
		b.t.Fatal(err)
	}
	in := b.wait()
	if in.State != "exited" {
		b.t.Fatalf("%s %q: %s %s\n%s", spec.Subcommand, spec.Args, in.State, in.Error, in.Output)
	}
	return in.Output
}

func (b *jobBench) wait() serve.JobInfo {
	b.t.Helper()
	for range 600 {
		if in, _ := b.l.Current(); in.State != "running" {
			return in
		}
		time.Sleep(50 * time.Millisecond)
	}
	in, _ := b.l.Current()
	b.t.Fatalf("the job did not end:\n%s", in.Output)
	return in
}

func (b *jobBench) quiet() {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.log) > 0 {
		b.t.Errorf("the server refused or failed something: %q", b.log)
	}
}

// holders lists the processes other than this one that have the database, or
// its -wal or -shm, open. ok is false where /proc does not say.
func holders(dbPath string) (pids []int, ok bool) {
	links, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	self := false
	for _, l := range links {
		to, err := os.Readlink(l)
		if err != nil || !strings.HasPrefix(to, dbPath) {
			continue
		}
		pid, _ := strconv.Atoi(strings.Split(l, "/")[2])
		if pid == os.Getpid() {
			self = true
			continue
		}
		pids = append(pids, pid)
	}
	return pids, self
}

// checkHolders looks for a job holding the database, at a model call, when
// the job is certainly running.
func (b *jobBench) checkHolders(seen *int) {
	pids, ok := holders(b.dbPath)
	if !ok {
		return
	}
	*seen++
	if len(pids) > 0 {
		b.t.Errorf("a job has the database open: pids %v", pids)
	}
}

// Every kind of job af serve starts, plain and in the sandbox: recorded as
// before, with the database open in no process but the server.
func TestLaunchedJobsUseTheServersStore(t *testing.T) {
	t.Run("plain", func(t *testing.T) { testLaunchedJobs(t, false) })
	t.Run("sandboxed", func(t *testing.T) { testLaunchedJobs(t, true) })
}

func testLaunchedJobs(t *testing.T, jailed bool) {
	ctx := context.Background()
	var b *jobBench
	var mu sync.Mutex
	looks, session := 0, ""
	roles := map[string]int{}
	b = newJobBench(t, jailed, func(role, first string, n int, last string) (string, [][2]string) {
		mu.Lock()
		defer mu.Unlock()
		roles[role]++
		b.checkHolders(&looks)
		switch role {
		case "":
			if n == 0 {
				return "", [][2]string{{"grep", `{"pattern":"ERROR"}`}}
			}
			return "One error <b>&</b>.", nil
		case board.RoleChat:
			if m := postedRe.FindStringSubmatch(last); m != nil {
				session = m[1]
				return "The draft is ready.", nil
			}
			if strings.Contains(last, "count them") {
				return "", [][2]string{{"post_goal", `{"goal":"Count the ERROR lines"}`}}
			}
			if strings.Contains(last, "how is it") {
				return "", [][2]string{{"read_board", `{"session_id":"` + session + `"}`}}
			}
			return "Done.", nil
		}
		return simpleTeam(role, first, n, last)
	})
	common := []string{"-db=" + b.dbPath, "-root=" + b.root}

	// A run.
	out := b.job(serve.LaunchSpec{Subcommand: "run", Args: append([]string{"-task=Count <the> errors", "-non-streaming", "-started-by=viewer"}, common...)})
	runs, err := b.db.Runs(ctx)
	if err != nil || len(runs) != 1 || runs[0].TerminalReason != "completed" {
		t.Fatalf("runs %+v %v\n%s", runs, err, out)
	}
	parent := runs[0].ID
	rows, _ := b.db.Rows(ctx, parent)
	calls, _ := b.db.Calls(ctx, parent)
	if len(rows) != 4 || rows[1].ToolName != "grep" || string(rows[1].Block.Input) != `{"pattern":"ERROR"}` || len(calls) != 2 {
		t.Fatalf("%d rows, %d calls: %+v", len(rows), len(calls), rows)
	}

	// A dry run of a fork, then the fork.
	fork := []string{"-from=" + parent, "-at=2", "-mode=step", "-model=m1,m2", "-db=" + b.dbPath, "-root=" + b.root}
	if out := b.job(serve.LaunchSpec{Subcommand: "fork", Args: append([]string{"-dry-run"}, fork...)}); !strings.Contains(out, "dry run") {
		t.Errorf("dry run:\n%s", out)
	}
	out = b.job(serve.LaunchSpec{Subcommand: "fork", Args: fork})
	m := regexp.MustCompile(`(?m)^group: (\S+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("fork:\n%s", out)
	}
	if rs, err := b.db.GroupRuns(ctx, m[1], 50); err != nil || len(rs) != 2 || rs[0].ParentRunID != parent {
		t.Errorf("group runs %+v %v", rs, err)
	}

	// A chat that prepares a draft, and its next turn.
	b.job(serve.LaunchSpec{Subcommand: "chat", Args: append([]string{"-message=count them", "-non-streaming", "-workers=2"}, common...)})
	if session == "" {
		t.Fatal("the chat posted nothing")
	}
	chatRun := ""
	runs, _ = b.db.Runs(ctx)
	for _, r := range runs {
		if r.AgentRole == board.RoleChat {
			chatRun = r.ID
		}
	}

	// The draft is run: a short job starts the runner, which has its own
	// channel, outlives the job and works to the end.
	out = b.job(serve.LaunchSpec{Subcommand: "board", Args: []string{"run", session, "-db=" + b.dbPath, "-detach"}, Session: session, Root: b.root})
	if !strings.Contains(out, "runner: started in the background") {
		t.Fatalf("detach:\n%s", out)
	}
	s := b.ended(session)
	if s.Outcome != board.OutcomeGoalMet {
		t.Errorf("session %+v", s)
	}
	bs, err := b.db.GetBoard(ctx, session)
	if err != nil || len(bs.Tasks) != 2 || bs.Tasks[0].Status != store.TaskDone || bs.Tasks[1].Status != store.TaskDone {
		t.Errorf("board %+v %v", bs, err)
	}
	if evs, _ := b.db.SessionEventsOfTypes(ctx, session, 0, 0, board.EventRunnerLaunched, store.EventSessionStarted); len(evs) != 2 {
		t.Errorf("start events %+v", evs)
	}

	b.job(serve.LaunchSpec{Subcommand: "chat", Args: append([]string{"-message=how is it", "-continue=" + chatRun, "-non-streaming"}, common...)})
	mu.Lock()
	defer mu.Unlock()
	if roles[board.RoleChat] != 4 || roles[board.RoleWorker] == 0 || roles[board.RolePlanner] == 0 {
		t.Errorf("model calls by role %v", roles)
	}
	if looks == 0 && holderCheckWorks {
		t.Error("never looked at the jobs' descriptors")
	}
	b.quiet()
}

func (b *jobBench) ended(session string) store.Session {
	b.t.Helper()
	for range 600 {
		if s, err := b.db.GetSession(context.Background(), session); err == nil && !s.EndedAt.IsZero() {
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.t.Fatalf("session %s did not end", session)
	return store.Session{}
}

// The server stops while a detached runner waits on the model: the runner
// ends by itself, soon, and does not hang or go to the database.
func TestTheRunnerStopsWithTheServer(t *testing.T) {
	ctx := context.Background()
	hold, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := newJobBench(t, false, func(role, first string, n int, last string) (string, [][2]string) {
		if role == board.RoleWorker {
			once.Do(func() { close(entered) })
			<-hold
		}
		return simpleTeam(role, first, n, last)
	})
	defer close(hold)
	w, err := store.Open(b.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root, cfg.NonStreaming = b.root, true
	d, err := board.CreateDraft(ctx, w, "count", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "test"})
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	b.job(serve.LaunchSpec{Subcommand: "board", Args: []string{"run", d.ID, "-db=" + b.dbPath, "-detach"}, Session: d.ID, Root: b.root})
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("no worker reached the model")
	}
	evs, err := b.db.SessionEventsOfTypes(ctx, d.ID, 0, 1, board.EventRunnerLaunched)
	if err != nil || len(evs) != 1 {
		t.Fatalf("%+v %v", evs, err)
	}
	var launched struct{ PID int }
	json.Unmarshal([]byte(evs[0].DataJSON), &launched)
	if launched.PID == 0 || !running(launched.PID) {
		t.Fatalf("the runner is not running: %s", evs[0].DataJSON)
	}
	b.l.Shutdown()
	for range 200 {
		if !running(launched.PID) {
			// Its last state is what the server had recorded: the session
			// has not ended, and its heartbeat has stopped.
			if s, err := b.db.GetSession(ctx, d.ID); err != nil || !s.EndedAt.IsZero() {
				t.Errorf("session %+v %v", s, err)
			}
			b.quiet()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	p, _ := os.FindProcess(launched.PID)
	p.Kill() // the runner this test started
	t.Fatal("the runner outlived its server by 10 seconds")
}

// A process told it is a job whose channel does not work stops: it never
// opens the database instead.
func TestAJobNeverFallsBackToTheFile(t *testing.T) {
	root, dbPath, _ := boardEnv(t, simpleTeam)
	for _, env := range []string{jobstore.EnvFD + "=9", jobstore.EnvFD + "=x", jobstore.EnvFD + "=0"} {
		out := beAF(t, append(os.Environ(), env), "run", "--task", "x", "--root", root, "--db", dbPath)
		if !strings.Contains(out, "job store: ") {
			t.Errorf("%s: %s", env, out)
		}
	}
	if _, err := os.Stat(dbPath); err == nil {
		t.Error("it made the database")
	}
}
