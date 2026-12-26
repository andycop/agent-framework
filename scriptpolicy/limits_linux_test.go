//go:build linux

package scriptpolicy

import (
	"bytes"
	"encoding/json"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
)

// TestFailedLimitStopsTheWorker runs the worker in this process with a
// setrlimit that fails, so no real limit is touched: the script must not
// run, and the result must carry the error.
func TestFailedLimitStopsTheWorker(t *testing.T) {
	prevMem := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(prevMem)
	defer func(s func(int, *syscall.Rlimit) error) { setrlimit = s }(setrlimit)
	var set []int
	setrlimit = func(resource int, _ *syscall.Rlimit) error {
		set = append(set, resource)
		if resource == syscall.RLIMIT_CPU {
			return syscall.EPERM
		}
		return nil
	}
	in, err := json.Marshal(job{Source: "def decide(req):\n    fail('the script ran')\n", Limits: DefaultLimits})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := worker(bytes.NewReader(in), &out); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	var res result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Error, "cannot set the CPU time limit") || strings.Contains(res.Error, "the script ran") {
		t.Fatalf("result = %+v", res)
	}
	if len(set) != 2 || set[0] != syscall.RLIMIT_DATA {
		t.Fatalf("limits attempted: %v", set)
	}
}
