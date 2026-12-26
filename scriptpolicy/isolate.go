package scriptpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Starlark bounds steps but not memory: one operation (a sequence repeat, a
// str.replace, list(range(...))) can allocate gigabytes, and a busy built-in
// does not notice cancellation. So every evaluation runs in a child process
// of this same binary, under OS limits where the platform has them, killed
// on a wall-clock deadline. If it runs out of memory or time, only the
// child dies and the policy reports an error.

// workerArg, as the only argument, makes this binary act as a script worker
// (see the init in worker.go).
const workerArg = "__af_script_policy_worker"

const (
	// maxInputBytes caps the job sent to the worker.
	maxInputBytes = 16 << 20
	// maxOutputBytes caps what is read back from it.
	maxOutputBytes = 4 << 20
	// maxStderrBytes caps the worker's error output kept for the message.
	maxStderrBytes = 4 << 10
	// killGrace is added to the script timeout for process start and exit.
	killGrace = 3 * time.Second
	// workerMemory is the soft Go memory limit in the worker, and
	// workerDataLimit its hard data-size limit where supported (Linux).
	workerMemory    = 512 << 20
	workerDataLimit = 1 << 30
)

type job struct {
	Source  string  `json:"source"`
	Request Request `json:"request"`
	Limits  Limits  `json:"limits"`
}

type result struct {
	Decisions []Decision `json:"decisions"`
	Error     string     `json:"error"`
}

// cappedBuffer keeps at most max bytes and fails writes beyond that, so a
// worker that floods its output is cut off.
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.max {
		c.overflow = true
		c.buf.Write(p[:c.max-c.buf.Len()])
		return 0, errors.New("output limit reached")
	}
	return c.buf.Write(p)
}

// runIsolated evaluates j in a worker process.
func runIsolated(ctx context.Context, j job) ([]Decision, error) {
	in, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	if len(in) > maxInputBytes {
		return nil, fmt.Errorf("script input of %d bytes exceeds %d", len(in), maxInputBytes)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("script worker: %w", err)
	}
	deadline := j.Limits.Timeout + killGrace
	cctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	cmd := exec.CommandContext(cctx, exe, workerArg)
	// A clean environment: no keys, no endpoint, nothing inherited.
	cmd.Env = []string{fmt.Sprintf("GOMEMLIMIT=%d", workerMemory), "GOMAXPROCS=2", "GOTRACEBACK=none"}
	cmd.Dir = os.TempDir()
	cmd.Stdin = bytes.NewReader(in)
	out := &cappedBuffer{max: maxOutputBytes}
	errOut := &cappedBuffer{max: maxStderrBytes}
	cmd.Stdout, cmd.Stderr = out, errOut
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if cctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("script worker killed after %s (timeout)", deadline)
	}
	if out.overflow {
		return nil, fmt.Errorf("script worker output exceeded %d bytes", maxOutputBytes)
	}
	if runErr != nil {
		// The first line names the failure ("fatal error: runtime: out of
		// memory"); the rest is a Go stack trace of no use to the reader.
		msg, _, _ := strings.Cut(strings.TrimSpace(errOut.buf.String()), "\n")
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("script worker failed (%v): %s", runErr, msg)
	}
	var res result
	dec := json.NewDecoder(io.LimitReader(&out.buf, maxOutputBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return nil, fmt.Errorf("script worker output unreadable: %v", err)
	}
	if res.Error != "" {
		return nil, errors.New(res.Error)
	}
	return res.Decisions, nil
}
