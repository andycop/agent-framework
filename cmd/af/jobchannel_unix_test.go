//go:build unix

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// holderCheckWorks: /proc shows other processes' descriptors.
const holderCheckWorks = runtime.GOOS == "linux"

// running reports whether pid is a live process (a zombie is not).
func running(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		s := string(b)
		if i := strings.LastIndexByte(s, ')'); i >= 0 && strings.HasPrefix(s[i+1:], " Z") {
			return false
		}
	}
	return true
}

// beAF runs this test binary as af, expecting it to fail, and returns its
// output.
func beAF(t *testing.T, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(env, beAFEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Errorf("af %v worked: %s", args, out)
	}
	return string(out)
}
