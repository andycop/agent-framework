package serve

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// A session's runner outlives the job that starts it, so the server has to
// know when it is gone: these runners (fakeRunner) are real processes that
// do not go by themselves.

// runnerServer is a server with a draft for each of these session ids.
func runnerServer(t *testing.T, ids ...string) (*Server, http.Handler, *store.DB) {
	t.Helper()
	s, h, path, _ := limitServer(t)
	s.now = time.Now
	s.launcher.stores.grace = 400 * time.Millisecond
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	cfg := settingsBase()
	cfg.Root = corpusRoot(t, s)
	for _, id := range ids {
		if _, err := board.CreateDraft(context.Background(), w, "g", cfg, store.Session{ID: id, BriefSetBy: "test"}, store.Actor{Agent: "chat"}); err != nil {
			t.Fatal(err)
		}
	}
	return s, h, w
}

var runnerPID = regexp.MustCompile(`(?m)^runner=(\d+)$`)

// runDraft runs one from the page and returns its runner's process.
func runDraft(t *testing.T, h http.Handler, id string) int {
	t.Helper()
	if st, out := post(t, h, "/api/board/sessions/"+id+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run = %d %v", st, out)
	}
	j := waitJob(t, h, ended)
	m := runnerPID.FindStringSubmatch(j.Output)
	if m == nil {
		t.Fatalf("no runner: %q", j.Output)
	}
	pid, _ := strconv.Atoi(m[1])
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) }) // the runner this test started, and its child
	return pid
}

// inSession counts the live processes of a process session.
func inSession(sid int) int {
	n := 0
	d, _ := os.ReadDir("/proc")
	for _, e := range d {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if s, ok := procSession(pid); ok && s == sid {
			if alive, _ := procState(pid); alive {
				n++
			}
		}
	}
	return n
}

// A runner that ends its session at once and lives on is not paid back while
// it can still call its model; it and its child are ended, and then the
// session is settled.
func TestSettlementWaitsForTheRunnerToGo(t *testing.T) {
	const id = "S-lives-on"
	s, h, w := runnerServer(t, id)
	s.launcher.stores.grace = 1500 * time.Millisecond
	calls0, _, _ := budget(s)
	pid := runDraft(t, h, id)
	soon(t, 5*time.Second, "the session ends", func() bool {
		x, err := w.GetSession(context.Background(), id)
		return err == nil && !x.EndedAt.IsZero()
	})
	calls, _, holds := budget(s)
	if n := inSession(pid); n != 2 {
		t.Fatalf("%d processes of the runner, want it and its child", n)
	}
	if holds != 1 || calls >= calls0-1 {
		t.Errorf("the session has ended and its runner lives on: %d holds, %d of %d calls left", holds, calls, calls0)
	}
	if n, err := s.runningSessions(context.Background()); err != nil || n != 1 {
		t.Errorf("%d sessions count as running %v", n, err)
	}
	soon(t, 10*time.Second, "the runner and its child are gone", func() bool { return inSession(pid) == 0 })
	soon(t, 5*time.Second, "the session is settled", func() bool { _, _, holds := budget(s); return holds == 0 })
	if calls, _, _ := budget(s); calls != calls0-1 {
		t.Errorf("one call was made: %d of %d calls left", calls, calls0)
	}
}

// A start job that never runs its draft: the runner it left is ended after
// the deadline, and what was reserved is held until then. With no call
// recorded, all of it comes back.
func TestAnUnstartedSessionIsRefundedOnceItsRunnerIsGone(t *testing.T) {
	const id = "S-unstarted"
	s, h, w := runnerServer(t, id)
	calls0, _, _ := budget(s)
	pid := runDraft(t, h, id)
	if n := inSession(pid); n != 1 {
		t.Fatalf("%d processes of the runner", n)
	}
	reserved, _, holds := budget(s)
	if holds != 1 || reserved >= calls0 {
		t.Errorf("its runner is there: %d holds, %d of %d calls left", holds, reserved, calls0)
	}
	soon(t, 10*time.Second, "the runner is gone", func() bool { return inSession(pid) == 0 })
	soon(t, 5*time.Second, "it is settled", func() bool { _, _, holds := budget(s); return holds == 0 })
	if calls, _, _ := budget(s); calls != calls0 {
		t.Errorf("%d of %d calls left, %d were reserved", calls, calls0, calls0-reserved)
	}
	if x, err := w.GetSession(context.Background(), id); err != nil || !x.Draft {
		t.Errorf("the draft was run: %+v %v", x, err)
	}
}

// The cap on running sessions counts the runners there are, not only what
// they recorded.
func TestTheRunningCapCountsRunners(t *testing.T) {
	ids := []string{"S-unstarted-1", "S-unstarted-2", "S-unstarted-3"}
	s, h, _ := runnerServer(t, ids...)
	s.launcher.stores.grace = 0
	for _, id := range ids {
		if _, err := s.launcher.Start(LaunchSpec{Subcommand: "board", Args: []string{"run", id, "-db=" + s.path, "-detach"}, Env: os.Environ(), Session: id}); err != nil {
			t.Fatal(err)
		}
		j := waitJob(t, h, ended)
		if m := runnerPID.FindStringSubmatch(j.Output); m != nil {
			pid, _ := strconv.Atoi(m[1])
			t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) })
		} else {
			t.Fatalf("no runner: %q", j.Output)
		}
	}
	st, out := post(t, h, "/api/launch/run", map[string]any{"root": corpusRoot(t, s), "task": "count"})
	if e, _ := out["error"].(string); st != http.StatusTooManyRequests || !strings.Contains(e, "3 board sessions") {
		t.Errorf("a start beside 3 runners = %d %v", st, out)
	}
}

// When the server stops, so do the runners it started.
func TestShutdownEndsTheRunners(t *testing.T) {
	const id = "S-works"
	s, h, w := runnerServer(t, id)
	pid := runDraft(t, h, id)
	soon(t, 5*time.Second, "the runner starts", func() bool { st, err := w.StopState(context.Background(), id); return err == nil && st.Started })
	time.Sleep(time.Second) // a runner that has started keeps its channel
	if n := inSession(pid); n != 1 {
		t.Fatalf("%d processes of a runner at work", n)
	}
	s.launcher.Shutdown()
	if n := inSession(pid); n != 0 {
		t.Errorf("%d processes of the runner after the shutdown", n)
	}
}

// What a job leaves behind ends with it, stopped or not: in its own process
// group, and in a session of its own without the job's channel, once it has
// been seen as the job's.
func TestAJobLeavesNothingBehind(t *testing.T) {
	for name, body := range map[string]string{
		"in its group":        "sleep 15 >/dev/null 2>&1 &\necho left=$!",
		"holding the channel": "setsid sleep 15 >/dev/null 2>&1 &\necho left=$!\nsleep 0.3",
		"in its own session":  "setsid sleep 15 >/dev/null 2>&1 3>&- &\necho left=$!\nsleep 3",
	} {
		t.Run(name, func(t *testing.T) {
			l, _, _ := scriptLauncher(t, body)
			if _, err := l.Start(LaunchSpec{Subcommand: "run"}); err != nil {
				t.Fatal(err)
			}
			soon(t, 8*time.Second, "the job ends", func() bool { in, _ := l.Current(); return in.State != "running" })
			in, _ := l.Current()
			pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(in.Output, "left=")))
			if err != nil {
				t.Fatalf("output %q", in.Output)
			}
			if alive, known := procState(pid); known && alive {
				syscall.Kill(pid, syscall.SIGKILL)
				t.Error("a child outlived its job")
			}
		})
	}
}

// While a draft is being started its settings are those the reservation was
// worked out from: they cannot be changed, nor the draft deleted, and one
// changed some other way is not run.
func TestADraftCannotChangeWhileItStarts(t *testing.T) {
	const id, other = "S-detached", "S-works" // the first job waits, and has not run the draft
	s, h, w := runnerServer(t, id, other)
	ctx := context.Background()
	if st, out := post(t, h, "/api/board/sessions/"+id+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run = %d %v", st, out)
	}
	j := waitJob(t, h, func(j *jobJSON) bool { return runnerPID.MatchString(j.Output) || ended(j) })
	if m := runnerPID.FindStringSubmatch(j.Output); m != nil {
		pid, _ := strconv.Atoi(m[1])
		t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) })
	}
	before, err := w.GetSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for method, x := range map[string][2]string{http.MethodPut: {"/settings", `{"settings":{"limits.max_model_calls":290}}`}, http.MethodDelete: {"", ""}} {
		rec := send(h, method, "/api/board/sessions/"+id+x[0], x[1], withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"busy"`) {
			t.Errorf("%s while it starts = %d %s", method, rec.Code, rec.Body)
		}
	}
	if after, err := w.GetSession(ctx, id); err != nil || after.ConfigJSON != before.ConfigJSON {
		t.Errorf("the settings changed while it starts %v", err)
	}
	s.launcher.Stop()

	info, err := s.launcher.Start(LaunchSpec{Subcommand: "board", Args: []string{"run", other, "-db=" + s.path, "-detach"}, Env: os.Environ(), Session: other,
		Config: `{"what was":"reserved for"}`})
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, h, func(j *jobJSON) bool { return j.ID == info.ID && ended(j) }); !strings.Contains(j.Output, "settings were changed") {
		t.Errorf("the start of a draft changed since: %q", j.Output)
	}
	if x, err := w.GetSession(ctx, other); err != nil || !x.Draft {
		t.Errorf("a draft changed since was run %v", err)
	}
}
