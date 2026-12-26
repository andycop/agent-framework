//go:build linux

package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andycop/agent-framework/web"
)

// The tests run with whatever the process may do: as root with the box's
// capabilities each worker is a user of its own (docs/job-isolation.md says
// how to run them so), otherwise all are one.
func testAgent(t *testing.T) (a *Agent, corpus, work string) {
	t.Helper()
	top, err := os.MkdirTemp("", "box-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(top, 0o711); err != nil {
		t.Fatal(err)
	}
	corpus, work = filepath.Join(top, "corpus"), filepath.Join(top, "work")
	for name, text := range map[string]string{"proj/a.txt": "one\n", "proj/sub/b.txt": "two\n", "proj/run.sh": "#!/bin/sh\necho ran\n", "other/secret.txt": "not yours\n"} {
		p := filepath.Join(corpus, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(text), 0o444)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Chmod(filepath.Join(corpus, "proj/run.sh"), 0o555), os.Symlink("a.txt", filepath.Join(corpus, "proj/link")),
		os.Symlink("../other", filepath.Join(corpus, "proj/out")), os.Chmod(corpus, 0o700), os.Mkdir(work, 0o711)); err != nil {
		t.Fatal(err)
	}
	// Users of its own: a worker's processes are killed by user, and the tests
	// of cmd/affwd, which use the usual ones, may be running beside these.
	a, err = NewAgent(AgentOptions{Corpus: corpus, Work: work, Shared: []string{"/tmp"}, OneUser: !hasCaps(), FirstUID: 30000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st, _ := a.Status(context.Background())
		for _, s := range st.Sessions {
			a.Flush(context.Background(), s)
		}
		a.remove(a.corpus, "proj")
		a.remove(a.corpus, "other")
		os.Remove(corpus)
		if err := os.Remove(work); err != nil {
			t.Errorf("the work area after every flush: %v", err)
		}
		os.Remove(top)
	})
	return a, corpus, work
}

// hasCaps reports whether this process is root and may be other users.
func hasCaps() bool {
	if os.Geteuid() != 0 {
		return false
	}
	c := exec.Command("/bin/true")
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 19999, Gid: 19999}}
	return c.Run() == nil
}

func at(session, worker, folder string) Place { return Place{session, worker, folder} }

func sh(t *testing.T, a Box, p Place, job, shell string, timeout time.Duration) Result {
	t.Helper()
	ctx := context.Background()
	if err := a.Prepare(ctx, p); err != nil {
		t.Fatalf("prepare %v: %v", p, err)
	}
	r, err := a.Exec(ctx, Command{Place: p, Job: job, Shell: shell, Timeout: timeout})
	if err != nil {
		t.Fatalf("%s: %v", shell, err)
	}
	return r
}

func TestExec(t *testing.T) {
	a, corpus, _ := testAgent(t)
	p := at("S1", "worker-1", "proj")
	t.Setenv("AF_API_KEY", "a-secret-value")
	r := sh(t, a, p, "T1", "cat a.txt link; ./run.sh; echo err >&2; echo x >> a.txt && cat a.txt; exit 3", time.Minute)
	if want := "one\none\nran\nerr\none\nx\n"; r.Output != want || r.ExitCode != 3 || r.TimedOut || r.Bytes != int64(len(want)) || r.Cut != 0 {
		t.Errorf("%+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(corpus, "proj/a.txt")); string(b) != "one\n" {
		t.Errorf("the original was changed: %q", b)
	}
	// The next command sees what the last one did, also in another task.
	if r := sh(t, a, p, "T2", "cat a.txt", time.Minute); r.Output != "one\nx\n" {
		t.Errorf("%+v", r)
	}
	env := sh(t, a, p, "T2", "env; pwd; echo t > $TMPDIR/x && cat $TMPDIR/x; echo $HOME", time.Minute)
	if strings.Contains(env.Output, "secret") || strings.Contains(env.Output, "AF_") || !strings.Contains(env.Output, "\nt\n") ||
		!strings.Contains(env.Output, "/work/S1/worker-1/files\n") || !strings.Contains(env.Output, "/work/S1/worker-1/home\n") {
		t.Errorf("the environment:\n%s", env.Output)
	}
	if r := sh(t, a, p, "T2", "kill -9 $$", time.Minute); r.ExitCode != 137 {
		t.Errorf("a command that was killed: %+v", r)
	}
}

func TestCopiesAreApart(t *testing.T) {
	a, _, _ := testAgent(t)
	one, two := at("S1", "worker-1", "proj"), at("S1", "worker-2", "proj")
	sh(t, a, one, "T1", "echo mine > new.txt; rm a.txt", time.Minute)
	if r := sh(t, a, two, "T2", "ls; cat a.txt", time.Minute); strings.Contains(r.Output, "new.txt") || !strings.Contains(r.Output, "one\n") {
		t.Errorf("worker-2 sees worker-1's changes: %+v", r)
	}
	if r := sh(t, a, at("S2", "worker-1", "proj"), "T1", "ls", time.Minute); strings.Contains(r.Output, "new.txt") {
		t.Errorf("another session's worker-1 sees them: %+v", r)
	}
	// A task with a scope has a copy of that folder alone; so has one with a
	// file as its scope, of the folder it is in.
	if r := sh(t, a, at("S1", "worker-1", "proj/sub"), "T3", "ls", time.Minute); r.Output != "b.txt\n" {
		t.Errorf("scope: %+v", r)
	}
	if r := sh(t, a, at("S1", "worker-1", "proj/sub/b.txt"), "T3", "ls; pwd", time.Minute); !strings.HasPrefix(r.Output, "b.txt\n") || !strings.HasSuffix(r.Output, "/files-2\n") {
		t.Errorf("a file as scope: %+v", r)
	}
	if r := sh(t, a, one, "T4", "cat new.txt", time.Minute); r.Output != "mine\n" {
		t.Errorf("back in the first folder: %+v", r)
	}
}

func TestNamesCannotEscape(t *testing.T) {
	a, corpus, work := testAgent(t)
	ctx := context.Background()
	keep := filepath.Join(filepath.Dir(work), "keep")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(keep)
	for _, name := range []string{"", ".", "..", "../keep", "../corpus", "/etc", "a/b", "a/../..", ".hidden", "S1/..", "a\x00b", "-rf x", strings.Repeat("a", 200)} {
		for what, err := range map[string]error{
			"prepare session": a.Prepare(ctx, at(name, "worker-1", "proj")),
			"prepare worker":  a.Prepare(ctx, at("S9", name, "proj")),
			"flush":           a.Flush(ctx, name),
			"end session":     a.End(ctx, name, "worker-1", "T1"),
		} {
			var e Error
			if !errors.As(err, &e) {
				t.Errorf("%s %q: %v", what, name, err)
			}
		}
		if _, err := a.Exec(ctx, Command{Place: at(name, name, "proj"), Shell: "true", Timeout: time.Second}); err == nil {
			t.Errorf("exec in %q", name)
		}
	}
	for _, folder := range []string{"", "..", "../work", "/", "/etc", corpus, "proj/../other", "proj/..", "./proj", "proj/", "proj/out", "proj/out/secret.txt", "proj/link", "none"} {
		if err := a.Prepare(ctx, at("S1", "worker-1", folder)); err == nil {
			t.Errorf("folder %q was copied", folder)
		}
	}
	// remove itself, whatever its callers check.
	for _, name := range []string{"", ".", "..", "../keep", "/"} {
		if err := a.remove(a.work, name); err == nil {
			t.Errorf("remove %q", name)
		}
	}
	for _, p := range []string{keep, filepath.Join(corpus, "proj/a.txt")} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
}

// alive reports whether the process a command wrote the number of is there.
func alive(t *testing.T, out string) bool {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("no process number in %q", out)
	}
	for range 100 {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil || strings.Contains(string(b), ") Z ") {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func TestTimeoutKillsTheGroup(t *testing.T) {
	a, _, _ := testAgent(t)
	p := at("S1", "worker-1", "proj")
	start := time.Now()
	r := sh(t, a, p, "T1", "sleep 100 & echo $!; sleep 100", 500*time.Millisecond)
	if !r.TimedOut || r.ExitCode != 137 || time.Since(start) > 10*time.Second || r.Took < 500*time.Millisecond {
		t.Errorf("%+v after %s", r, time.Since(start))
	}
	if alive(t, r.Output) {
		t.Error("the child in the background outlived the time limit")
	}
}

// started runs a command that goes on for a minute, and returns once it runs;
// ended has its result.
func started(t *testing.T, a *Agent, p Place, job, shell string) (ended chan error) {
	t.Helper()
	ctx := context.Background()
	if err := a.Prepare(ctx, p); err != nil {
		t.Fatal(err)
	}
	ended = make(chan error, 1)
	go func() {
		r, err := a.Exec(ctx, Command{Place: p, Job: job, Shell: shell + "\nexec sleep 60", Timeout: 2 * time.Minute})
		if err == nil && r.ExitCode != 137 {
			err = fmt.Errorf("%+v", r)
		}
		ended <- err
	}()
	s, _ := a.enter(p.Session, false)
	defer s.busy.Done()
	w, _ := a.worker(s, p.Worker, false)
	for range 1000 {
		w.mu.Lock()
		n := len(w.running)
		w.mu.Unlock()
		if n > 0 {
			time.Sleep(200 * time.Millisecond) // for what comes before the sleep
			return ended
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the command did not start")
	return nil
}

// left are ways to have something go on after the command: each has a
// process write a file named after it a second later.
var left = map[string]string{
	"nohup":       `nohup sh -c "sleep 1; echo x >nohup" >/dev/null 2>&1 &`,
	"setsid":      `setsid sh -c "sleep 1; echo x >setsid" >/dev/null 2>&1 &`,
	"double fork": `sh -c '(setsid sh -c "sleep 1; echo x >\"double fork\"" >/dev/null 2>&1 &) &'`,
	"disown":      `bash -c 'sh -c "sleep 1; echo x >disown" >/dev/null 2>&1 & disown -h; disown -a'`,
	"output kept": `(while sleep 0.05; do echo tick; done) & (sleep 1; echo x >"output kept") &`,
}

// Nothing outlives its command, whichever way it was put in the background,
// when the command ends by itself and when it is stopped. Within the command
// it does its work.
func TestNothingOutlivesItsCommand(t *testing.T) {
	a, _, _ := testAgent(t)
	p := at("S1", "worker-1", "proj")
	other := started(t, a, at("S1", "worker-2", "proj"), "T9", "true") // another worker's goes on
	for how, shell := range left {
		if how == "disown" {
			if _, err := exec.LookPath("bash"); err != nil {
				t.Error("no bash to try disown with")
				continue
			}
		}
		file := `ls "` + how + `"`
		if r := sh(t, a, p, "T1", shell+"\nsleep 1.3; "+file, time.Minute); r.ExitCode != 0 {
			t.Errorf("%s: it does not run at all: %+v", how, r)
		}
		sh(t, a, p, "T1", `rm "`+how+`"`, time.Minute)
		start := time.Now()
		if r := sh(t, a, p, "T1", shell+"\nsleep 0.2; echo done", time.Minute); r.ExitCode != 0 || !strings.HasSuffix(r.Output, "done\n") || time.Since(start) > 10*time.Second {
			t.Errorf("%s: %+v", how, r)
		}
		if r := sh(t, a, p, "T1", "sleep 1.3; "+file, time.Minute); r.ExitCode == 0 {
			t.Errorf("%s: a process outlived its command", how)
		}
		if r := sh(t, a, p, "T1", shell+"\nsleep 30", 300*time.Millisecond); !r.TimedOut || r.ExitCode != 137 {
			t.Errorf("%s: %+v", how, r)
		}
		if r := sh(t, a, p, "T1", "sleep 1.3; "+file, time.Minute); r.ExitCode == 0 {
			t.Errorf("%s: a process outlived a command that took too long", how)
		}
	}
	select {
	case err := <-other:
		t.Errorf("another worker's command ended: %v", err)
	default:
	}
}

// A command of a worker waits for the one before it, unless that is of
// another job: then it is not wanted any more.
func TestOneCommandAtATime(t *testing.T) {
	a, _, _ := testAgent(t)
	ctx := context.Background()
	p := at("S1", "worker-1", "proj")
	ended := started(t, a, p, "T1", "true")
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := a.Exec(short, Command{Place: p, Job: "T1", Shell: "true", Timeout: time.Minute}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("beside another of its job: %v", err)
	}
	if err := a.End(ctx, "S1", "worker-1", "T0"); err != nil {
		t.Error(err)
	}
	select {
	case err := <-ended:
		t.Errorf("the end of another task killed it: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := a.End(ctx, "S1", "worker-1", "T1"); err != nil {
		t.Error(err)
	}
	if err := <-ended; err != nil {
		t.Errorf("at the end of its task: %v", err)
	}
	ended = started(t, a, p, "T1", "true")
	if r := sh(t, a, p, "T2", "echo next", time.Minute); r.Output != "next\n" {
		t.Errorf("%+v", r)
	}
	if err := <-ended; err != nil {
		t.Errorf("at the start of the next task: %v", err)
	}
}

func TestFlush(t *testing.T) {
	a, _, work := testAgent(t)
	ctx := context.Background()
	one, two := at("S1", "worker-1", "proj"), at("S2", "worker-1", "proj")
	// Folders the worker closed to everyone go too, and links are not followed.
	sh(t, a, one, "T1", "mkdir -p d/e && touch d/e/f && chmod 000 d/e d; ln -s ../../../../S2 l; ln -s / root; touch $HOME/h", time.Minute)
	sh(t, a, two, "T1", "echo stays > s", time.Minute)
	if err := a.Flush(ctx, "S1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(work, "S1")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("S1 is still there: %v", err)
	}
	if r := sh(t, a, two, "T1", "cat s", time.Minute); r.Output != "stays\n" {
		t.Errorf("S2 after S1's flush: %+v", r)
	}
	if err := a.Flush(ctx, "S1"); err != nil {
		t.Errorf("again: %v", err)
	}
	if _, err := a.Exec(ctx, Command{Place: one, Job: "T1", Shell: "true", Timeout: time.Second}); err == nil {
		t.Error("a command ran with no copy")
	}
	if r := sh(t, a, one, "T1", "ls", time.Minute); strings.Contains(r.Output, "root") {
		t.Errorf("a new copy is not fresh: %+v", r)
	}
	// One in the middle of a command stops it.
	done := started(t, a, one, "T1", "true")
	if err := a.Flush(ctx, "S1"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "ended") {
		t.Errorf("the command: %v", err)
	}
}

func TestWorkersAreUsers(t *testing.T) {
	if !hasCaps() {
		t.Skip("needs root with CAP_SETUID, CAP_SETGID, CAP_CHOWN and CAP_KILL")
	}
	a, corpus, _ := testAgent(t)
	one, two := at("S1", "worker-1", "proj"), at("S1", "worker-2", "proj")
	r1 := sh(t, a, one, "T1", "id -u; pwd; touch /tmp/box-test-left; chmod -R 777 .", time.Minute)
	ended := started(t, a, one, "T1", "setsid sleep 100 >/dev/null 2>&1 &")
	r2 := sh(t, a, two, "T2", "id -u", time.Minute)
	u1 := strings.Fields(r1.Output)
	if len(u1) != 2 || u1[0] == strings.TrimSpace(r2.Output) || u1[0] == "0" {
		t.Fatalf("users %q and %q", r1.Output, r2.Output)
	}
	uid, _ := strconv.Atoi(u1[0])
	if len(processesOf(uid)) == 0 {
		t.Fatal("no process in a session of its own to be killed")
	}
	for _, c := range []string{"cat " + u1[1] + "/a.txt", "echo x > " + u1[1] + "/y", "cat " + corpus + "/other/secret.txt", "ls " + corpus, "ls " + filepath.Join(u1[1], "../.."),
		"cat /proc/" + strconv.Itoa(os.Getpid()) + "/environ", "kill -9 " + strconv.Itoa(processesOf(uid)[0])} {
		if r := sh(t, a, two, "T2", c, time.Minute); r.ExitCode == 0 {
			t.Errorf("worker-2 may %s: %s", c, r.Output)
		}
	}
	if err := a.End(context.Background(), "S1", "worker-1", "T1"); err != nil || len(processesOf(uid)) != 0 {
		t.Errorf("a process that left its group lives on: %v", err)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat("/tmp/box-test-left"); err != nil {
		t.Error(err)
	}
	// Processes that start another and end, so that each is gone by the time
	// it is looked for. Where process 1 does not collect the ended ones, as in
	// ./dev, they would fill the container.
	relay := true
	if b, _ := os.ReadFile("/proc/1/comm"); strings.TrimSpace(string(b)) == "go" {
		relay = false
	}
	if !relay {
		if err := a.Flush(context.Background(), "S1"); err != nil {
			t.Error(err)
		}
		if _, err := os.Lstat("/tmp/box-test-left"); err == nil {
			t.Error("the file in /tmp is still there")
		}
		return
	}
	seen := func() (n int) {
		for range 300 {
			n += len(processesOf(uid))
			time.Sleep(time.Millisecond)
		}
		return n
	}
	if r := sh(t, a, one, "T1", `echo 'sh ./b & exit' > b; (sh ./b & sh ./b &) >/dev/null 2>&1; sleep 0.1; ls /proc | grep -c '^[0-9]'`, time.Minute); r.ExitCode != 0 {
		t.Errorf("%+v", r)
	}
	if n := seen(); n != 0 {
		t.Errorf("processes seen %d times after their command", n)
	}
	if err := a.Flush(context.Background(), "S1"); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat("/tmp/box-test-left"); err == nil {
		t.Error("the file in /tmp is still there")
	}
}

func TestOutputCap(t *testing.T) {
	a, _, _ := testAgent(t)
	p := at("S1", "worker-1", "proj")
	if err := a.Prepare(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	r, err := a.Exec(context.Background(), Command{Place: p, Shell: "echo start; head -c 3000000 /dev/zero | tr '\\0' x; echo; echo end", Timeout: time.Minute, Keep: 1000})
	if err != nil || r.Bytes != 3000011 || r.Cut != 3000011-1000 || len(r.Output) > 1100 || !strings.HasPrefix(r.Output, "start\nx") || !strings.HasSuffix(r.Output, "x\nend\n") ||
		!strings.Contains(r.Output, "[2999011 bytes of output left out here]") {
		t.Errorf("%v: %d bytes, cut %d, kept %d", err, r.Bytes, r.Cut, len(r.Output))
	}
	if r := sh(t, a, p, "", "head -c 2000000 /dev/zero", time.Minute); len(r.Output) > 4*MaxOutput || r.Cut != 2000000-MaxOutput || strings.Contains(r.Output, "\x00") {
		t.Errorf("without a limit of its own: kept %d, cut %d", len(r.Output), r.Cut)
	}
	// In pieces of every size, against the plain way of doing it.
	for step := 1; step < 40; step++ {
		o, all := newOutput(20), ""
		for i := 0; len(all) < 137; i++ {
			s := strings.Repeat(string(rune('a'+i%26)), step)
			all += s
			o.Write([]byte(s))
		}
		text, n, cut := o.take()
		if want := all[:10] + fmt.Sprintf("\n[%d bytes of output left out here]\n", len(all)-20) + all[len(all)-10:]; text != want || n != int64(len(all)) || cut != int64(len(all)-20) {
			t.Fatalf("step %d: %q, want %q", step, text, want)
		}
	}
}

func TestTooLargeToCopy(t *testing.T) {
	a, corpus, work := testAgent(t)
	st, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(corpus, "proj/huge")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(f, st.FreeBytes); err != nil { // sparse
		t.Skip(err)
	}
	if err := a.Prepare(context.Background(), at("S1", "worker-1", "proj")); err == nil || !strings.Contains(err.Error(), "MiB free") {
		t.Errorf("%v", err)
	}
	if es, _ := os.ReadDir(work); len(es) != 0 {
		t.Errorf("something was copied: %v", es)
	}
}

func TestToken(t *testing.T) {
	a, _, _ := testAgent(t)
	h := Handler(a, "0123456789abcdef")
	for _, auth := range []string{"", "Bearer", "Bearer 0123456789abcdeX", "0123456789abcdef"} {
		for _, path := range []string{"/exec", "/prepare", "/end", "/flush", "/status", "/none"} {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`"S1"`))
			if auth != "" {
				r.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			if h.ServeHTTP(w, r); w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != "forbidden" {
				t.Errorf("%s with %q: %d %s", path, auth, w.Code, w.Body)
			}
		}
	}
	w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/status", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer ")
	if Handler(a, "").ServeHTTP(w, r); w.Code != http.StatusForbidden {
		t.Errorf("a box without a token answers %d", w.Code)
	}
	if err := Serve(nil, a, "short"); err == nil {
		t.Error("a short token")
	}
}

func TestRemote(t *testing.T) {
	a, _, _ := testAgent(t)
	sock := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	go Serve(l, a, "0123456789abcdef")
	b, err := NewRemote(sock, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	ctx, p := context.Background(), at("S1", "worker-1", "proj")
	if r := sh(t, b, p, "T1", "cat a.txt; exit 2", time.Minute); r.Output != "one\n" || r.ExitCode != 2 || r.Took <= 0 {
		t.Errorf("%+v", r)
	}
	if st, err := b.Status(ctx); err != nil || len(st.Sessions) != 1 || st.SizeBytes == 0 {
		t.Errorf("%+v %v", st, err)
	}
	var e Error
	if err := b.Prepare(ctx, at("..", "w", "proj")); !errors.As(err, &e) || !strings.Contains(string(e), "cannot use") {
		t.Errorf("a refusal: %v", err)
	}
	// Who gives up on a command stops it.
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := b.Exec(short, Command{Place: p, Job: "T1", Shell: "echo $$ > pid; exec sleep 100", Timeout: time.Minute}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("given up: %v", err)
	}
	if alive(t, sh(t, b, p, "T1", "cat pid", time.Minute).Output) {
		t.Error("the command goes on with nobody waiting for it")
	}
	if err := errors.Join(b.End(ctx, "S1", "worker-1", "T1"), b.Flush(ctx, "S1")); err != nil {
		t.Error(err)
	}
	wrong, _ := NewRemote(sock, "0123456789abcdeX")
	if _, err := wrong.Status(ctx); err == nil || errors.Is(err, ErrUnreachable) {
		t.Errorf("a wrong token: %v", err)
	}
	l.Close()
	b.client.CloseIdleConnections()
	if _, err := b.Status(ctx); !errors.Is(err, ErrUnreachable) {
		t.Errorf("a box that is gone: %v", err)
	}
	if _, err := NewRemote("box:1234", "0123456789abcdef"); err == nil {
		t.Error("an address that is no socket")
	}
}

func TestSettings(t *testing.T) {
	if s := (Settings{}); s.Most() != 200 || s.Longest() != time.Minute || s.Check() != nil {
		t.Errorf("%d %s %v", s.Most(), s.Longest(), s.Check())
	}
	if s := (Settings{MaxCommands: 99999, TimeoutSeconds: 99999}); s.Most() != MaxCommandsCeiling || s.Longest() != MaxTimeout || s.Check() == nil {
		t.Errorf("%d %s", s.Most(), s.Longest())
	}
	for _, c := range []string{"", " \n", "a\x00b", "\xff", strings.Repeat("x", MaxCommand+1)} {
		if CheckCommand(c) == nil {
			t.Errorf("command %.20q", c)
		}
	}
}

// Only a command that comes with a key is told of the proxy, in every way
// programs look for one; servers of its own it reaches without.
func TestProxyVariables(t *testing.T) {
	a, _, _ := testAgent(t)
	p := at("S1", "w1", "proj")
	if err := a.Prepare(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	key := web.NewKey()
	with := Command{Place: p, Job: "T1", Shell: "env | grep -i proxy | sort", Timeout: 10 * time.Second, Proxy: key}
	if _, err := a.Exec(context.Background(), with); err == nil || !strings.Contains(err.Error(), "no way to the session's websites") {
		t.Errorf("a box without a proxy: %v", err)
	}
	a.proxy = "127.0.0.1:4711"
	res, err := a.Exec(context.Background(), with)
	u := "=http://af:" + key + "@127.0.0.1:4711\n"
	no := "=localhost,127.0.0.1,::1\n"
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HTTP_PROXY" + u, "HTTPS_PROXY" + u, "http_proxy" + u, "https_proxy" + u, "NO_PROXY" + no, "no_proxy" + no} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("no %q in\n%s", want, res.Output)
		}
	}
	with.Proxy = ""
	if res, err := a.Exec(context.Background(), with); err != nil || res.Output != "" {
		t.Errorf("without a key: %q %v", res.Output, err)
	}
	with.Proxy = "x@evil"
	if _, err := a.Exec(context.Background(), with); err == nil {
		t.Error("a key that is none was taken")
	}
	for _, s := range []Settings{{Network: true}, {MaxDownloadMB: web.MaxDownloadMBCeiling + 1}, {MaxConnections: -1}, {MaxConnections: web.MaxConnectionsCeiling + 1}} {
		if s.Check() == nil {
			t.Errorf("taken: %+v", s)
		}
	}
}
