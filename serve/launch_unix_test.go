//go:build unix

package serve

import (
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Stop reaches the whole process group: a child the job started is gone
// too, both when the job's own process ignores the stop (the group is
// killed after the grace) and when it ends at once while its child ignores
// the stop ("orphan": the launcher kills the rest of the group before it
// reaps the job's process).
func TestStopKillsProcessGroup(t *testing.T) {
	saved := stopGrace
	stopGrace = 300 * time.Millisecond
	t.Cleanup(func() { stopGrace = saved })
	for _, task := range []string{"grandchild", "orphan"} {
		t.Run(task, func(t *testing.T) {
			if task == "orphan" && runtime.GOOS != "linux" {
				t.Skip("the group is killed after its leader exits only on Linux (waitid WNOWAIT)")
			}
			stopKillsGroup(t, task)
		})
	}
}

// pidLine is the fake job's report that its child runs: its pid, then
// "started" on a line of its own (the arguments line also contains
// "started", in -started-by=, so a bare match is not enough).
var pidLine = regexp.MustCompile(`(?m)^grandchild=(\d+)\nstarted$`)

func stopKillsGroup(t *testing.T, task string) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": corpusRoot(t, s), "task": task})
	j := waitJob(t, h, func(j *jobJSON) bool { return pidLine.MatchString(j.Output) || j.State != "running" })
	m := pidLine.FindStringSubmatch(j.Output)
	if m == nil {
		t.Fatalf("no grandchild pid (%s): %q", j.State, j.Output)
	}
	pid, _ := strconv.Atoi(m[1])
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("grandchild not running before stop: %v", err)
	}
	writeReq(t, h, http.MethodPost, "/api/launch/stop", nil)
	for deadline := time.Now().Add(5 * time.Second); ; {
		// Gone, or a zombie waiting to be reaped.
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		if alive, _ := procState(pid); !alive {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("grandchild survived stop")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// procState reports whether pid is a live (not zombie) process, where
// /proc says so; elsewhere it assumes alive.
func procState(pid int) (alive bool, known bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return true, false
	}
	return s[i+2] != 'Z', true
}

// A detached session runner (a chat's post_goal, a draft run) is meant to
// outlive the job that started it: board.ExecLauncher starts it in its own
// session (board/detach_unix.go, Setsid), so a stop of the job, including
// the kill of the rest of its group, does not reach it.
func TestStopSparesTheDetachedRunner(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	if _, err := s.launcher.Start(LaunchSpec{Subcommand: "board", Args: []string{"run", "S-detached", "-db=" + s.path, "-detach"}, Env: os.Environ(), Session: "S-detached"}); err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^runner=(\d+)\nstarted$`)
	j := waitJob(t, h, func(j *jobJSON) bool { return line.MatchString(j.Output) || j.State != "running" })
	m := line.FindStringSubmatch(j.Output)
	if m == nil {
		t.Fatalf("no runner pid (%s): %q", j.State, j.Output)
	}
	pid, _ := strconv.Atoi(m[1])
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) }) // the runner this test started
	if sid, ok := procSession(pid); ok && sid != pid {
		t.Fatalf("the runner is not in a session of its own: session %d", sid)
	}
	writeReq(t, h, http.MethodPost, "/api/launch/stop", nil)
	waitJob(t, h, ended)
	time.Sleep(200 * time.Millisecond) // past the group kill, which happens before the job is reaped
	if alive, known := procState(pid); syscall.Kill(pid, 0) != nil || (known && !alive) {
		t.Fatal("the stop of the job ended its detached runner")
	}
}

// procSession reads pid's session id from /proc (ok false where there is
// none).
func procSession(pid int) (int, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:]) // state ppid pgrp session ...
	if len(f) < 4 {
		return 0, false
	}
	n, err := strconv.Atoi(f[3])
	return n, err == nil
}
