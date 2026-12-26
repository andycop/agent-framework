// Package selftest checks that this build of af behaves on the machine it
// runs on: confinement of the file tools, their caps, the store, a scripted
// run and a fork of it, and the viewer. It needs no model and no network
// beyond loopback, and it writes only inside a temporary directory that it
// creates and removes. "af selftest" is a thin wrapper around Run; the same
// checks run under "go test ./selftest/...".
//
// What the statuses mean:
//   - PASS: the property was exercised on this machine and held. Wherever a
//     refusal is checked there is a positive control first (the same tool
//     reads an ordinary file, a symlink resolves outside the tools), so a
//     PASS cannot come from a tool that simply fails at everything.
//   - FAIL: the property was exercised and did not hold, or a step panicked,
//     or a step did not return in time (several properties are "does not
//     hang", so a hang is a failure, never a wait).
//   - SKIP: the property was not exercised, with the reason (for example no
//     FIFOs on Windows, or no privilege to create a symlink). A SKIP is not
//     evidence either way.
package selftest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status is the outcome of one check.
type Status string

// Check outcomes.
const (
	Pass Status = "PASS"
	Fail Status = "FAIL"
	Skip Status = "SKIP"
)

// Check is one named property test.
type Check struct {
	Name string
	// Doc says what a PASS of this check shows.
	Doc string
	// Run returns nil for PASS, an error made by skipf for SKIP, and any
	// other error for FAIL. It must honour ctx where it can.
	Run func(ctx context.Context, e *Env) error
}

// Result is the outcome of one check.
type Result struct {
	Name    string  `json:"name"`
	Status  Status  `json:"status"`
	Detail  string  `json:"detail,omitempty"`
	Seconds float64 `json:"seconds"`
	// Stack is set when the check panicked.
	Stack string `json:"stack,omitempty"`
}

// Report is the outcome of a whole selftest.
type Report struct {
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	GoVersion string   `json:"go_version"`
	Build     string   `json:"build,omitempty"`
	TempDir   string   `json:"temp_dir"`
	Kept      bool     `json:"kept"`
	Results   []Result `json:"results"`
	Passed    int      `json:"passed"`
	Failed    int      `json:"failed"`
	Skipped   int      `json:"skipped"`
}

// Options configures Run.
type Options struct {
	// Only restricts the run to these checks. Each entry is a check name or
	// a group prefix ("confine" selects every "confine-..." check). Empty
	// means every check.
	Only []string
	// Timeout bounds each check; 0 means DefaultTimeout. A check still
	// running after it (plus a short grace) is abandoned and fails.
	Timeout time.Duration
	// Keep leaves the temporary directory in place.
	Keep bool
	// TempParent is where the temporary directory is made; "" means the
	// system default.
	TempParent string
	// Progress, if set, is called with each result as soon as it is known.
	Progress func(Result)

	// target replaces the implementations under test. Only the package's
	// own tests set it, to prove that checks fail when a property is broken.
	target *target
}

// DefaultTimeout bounds one check.
const DefaultTimeout = 60 * time.Second

// hangGrace is how long a check gets, after its context is done, to return
// before it is abandoned as hung.
const hangGrace = 3 * time.Second

// Checks returns every check in the order they run.
func Checks() []Check {
	return []Check{
		{"confine-escape", "relative (..) and absolute paths to a file outside the root are refused by every file tool, and walks never reach it", checkEscape},
		{"confine-windows-forms", "drive letters, rooted, UNC and \\\\?\\ paths and reserved device names (NUL, CON, COM1, CONIN$...) are refused without hanging (Windows only)", checkWindowsForms},
		{"confine-symlink", "symlinks inside the root, pointing inside or outside it, to files or directories, are refused by every tool and never followed by walks", checkSymlink},
		{"confine-junction", "a directory junction inside the root, pointing outside or inside it, is refused and never followed (Windows only)", checkJunction},
		{"confine-fifo", "a FIFO inside the root is refused or described without blocking by read_file, read_lines, tail, grep, count_matches, file_info, list_dir and glob (Unix only)", checkFIFO},
		{"cap-read-file", "read_file, read_lines and tail stop at the line and character caps and say so, and do not claim truncation when there is none", checkCapReadFile},
		{"cap-long-line", "a line longer than the output cap is cut and marked, later lines keep their numbers, and grep reports lines too long to search in full", checkCapLongLine},
		{"cap-grep-results", "grep stops at its result cap (and at max_results) and says so; fewer matches are not reported as truncated", checkCapGrep},
		{"cap-listing", "list_dir, glob and count_matches stop at their caps and say so", checkCapListing},
		{"tools-each", "every tool from tools.Names() runs once on a small fixture without error; output paths use forward slashes and never contain the host path of the temporary directory", checkToolsEach},
		{"tools-error-paths", "error messages (missing file, wrong kind, unreadable file) never contain the host path of the temporary directory", checkToolErrors},
		{"store-create-reopen", "a new database is created, written, closed, reopened read-write and read-only, and still holds what was written", checkStoreCreate},
		{"store-permissions", "the database and its -wal and -shm files are owner-only, and an existing wider file is narrowed (Unix; on Windows the observed mode and ACL are reported and nothing is asserted)", checkStorePerms},
		{"store-readonly-while-writing", "a read-only open works while a writer holds the database, sees the writer's new rows, and cannot write", checkStoreConcurrent},
		{"store-odd-path", "a database path with spaces, non-ASCII characters and # works and creates exactly that file", checkStoreOddPath},
		{"run-end-to-end", "a scripted run through adapter.Run calls a file tool, answers, and is recorded with the expected rows and calls and reason completed", checkRunEndToEnd},
		{"run-fork-step", "a seeded fork in step mode makes exactly one model call, executes no tool, and sends the parent's request at that step", checkRunForkStep},
		{"run-max-duration", "a run against a stalled model is cut off by MaxDuration promptly and recorded with its error", checkRunMaxDuration},
		{"viewer-page", "the viewer starts on 127.0.0.1 port 0 and serves the page with its Content-Security-Policy", checkViewerPage},
		{"viewer-api-runs", "the viewer serves /api/runs listing a run from the database", checkViewerAPIRuns},
		{"viewer-token", "every /api/ request, GET included, needs the per-process token from the printed URL (401 without it or with a wrong one); the page stays open and no response carries the token", checkViewerToken},
		{"viewer-foreign-host", "the viewer refuses a request whose Host header is not a loopback address on its port", checkViewerForeignHost},
		{"viewer-readonly", "the viewer in read-only mode refuses POST, PUT, PATCH and DELETE with 405, even with the real token and a same-origin Origin", checkViewerReadOnly},
		{"viewer-shutdown", "the viewer shuts down cleanly when cancelled, stops accepting connections, and releases the database file", checkViewerShutdown},
		{"viewer-loopback-only", "a non-loopback listen address is refused unless remote access is asked for", checkViewerLoopback},
	}
}

// Select returns the checks named by only (see Options.Only), in run order.
func Select(only []string) ([]Check, error) {
	all := Checks()
	if len(only) == 0 {
		return all, nil
	}
	want := map[int]bool{}
	for _, o := range only {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		found := false
		for i, c := range all {
			if c.Name == o || strings.HasPrefix(c.Name, o+"-") {
				want[i], found = true, true
			}
		}
		if !found {
			names := make([]string, len(all))
			for i, c := range all {
				names[i] = c.Name
			}
			return nil, fmt.Errorf("selftest: no check named %q (have: %s)", o, strings.Join(names, ", "))
		}
	}
	var out []Check
	for i, c := range all {
		if want[i] {
			out = append(out, c)
		}
	}
	return out, nil
}

// Run runs the selected checks, each in its own subdirectory of a new
// temporary directory, and removes the directory at the end unless Keep is
// set. The returned error is for failures to start (an unknown check name,
// no temporary directory); failed checks are in the report.
func Run(ctx context.Context, o Options) (Report, error) {
	checks, err := Select(o.Only)
	if err != nil {
		return Report{}, err
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	tgt := realTarget()
	if o.target != nil {
		tgt = o.target.withDefaults()
	}
	base, err := os.MkdirTemp(o.TempParent, "af-selftest-")
	if err != nil {
		return Report{}, fmt.Errorf("selftest: temporary directory: %w", err)
	}
	if abs, err := filepath.Abs(base); err == nil {
		base = abs
	}
	rep := Report{OS: runtime.GOOS, Arch: runtime.GOARCH, GoVersion: runtime.Version(), Build: buildInfo(), TempDir: base, Kept: o.Keep}
	add := func(r Result) {
		rep.Results = append(rep.Results, r)
		switch r.Status {
		case Pass:
			rep.Passed++
		case Fail:
			rep.Failed++
		case Skip:
			rep.Skipped++
		}
		if o.Progress != nil {
			o.Progress(r)
		}
	}
	abandoned := false
	for _, c := range checks {
		if ctx.Err() != nil {
			add(Result{Name: c.Name, Status: Fail, Detail: "not run: interrupted"})
			continue
		}
		dir := filepath.Join(base, c.Name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			add(Result{Name: c.Name, Status: Fail, Detail: "could not make its directory: " + err.Error()})
			continue
		}
		e := &Env{Dir: dir, Base: base, tgt: tgt}
		r, hung := runOne(ctx, c, e, timeout)
		abandoned = abandoned || hung
		add(r)
	}
	add(cleanup(base, o.Keep, abandoned))
	return rep, nil
}

// cleanup removes the temporary directory and reports how that went. On
// Windows a file still open (a leaked handle) makes the removal fail, so a
// FAIL here with no hung check points at a handle leak.
func cleanup(base string, keep, abandoned bool) Result {
	r := Result{Name: "cleanup"}
	if keep {
		r.Status, r.Detail = Skip, "kept the temporary directory (--keep): "+base
		return r
	}
	err := os.RemoveAll(base)
	if err != nil && runtime.GOOS == "windows" {
		// Virus scanners and the indexer briefly hold new files on Windows.
		for i := 0; i < 10 && err != nil; i++ {
			time.Sleep(300 * time.Millisecond)
			err = os.RemoveAll(base)
		}
	}
	if err != nil {
		r.Status = Fail
		r.Detail = "could not remove the temporary directory " + base + ": " + err.Error()
		if abandoned {
			r.Detail += " (a hung check may still hold files in it)"
		} else {
			r.Detail += " (expected every file to be closed by now; on Windows this usually means a handle was leaked)"
		}
		return r
	}
	r.Status, r.Detail = Pass, "removed the temporary directory"
	return r
}

// runOne runs one check with a timeout, turning a panic into a FAIL and a
// hang into a FAIL after the timeout plus hangGrace. hung reports that the
// check was abandoned while still running.
func runOne(ctx context.Context, c Check, e *Env, timeout time.Duration) (res Result, hung bool) {
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		err      error
		panicked any
		stack    []byte
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		defer func() { done <- o }()
		defer func() {
			if p := recover(); p != nil {
				o = outcome{panicked: p, stack: debug.Stack()}
			}
		}()
		defer e.runCleanups()
		o.err = c.Run(cctx, e)
	}()
	res = Result{Name: c.Name}
	var o outcome
	select {
	case o = <-done:
	case <-cctx.Done():
		select {
		case o = <-done:
		case <-time.After(hangGrace):
			res.Status = Fail
			res.Seconds = time.Since(start).Seconds()
			if ctx.Err() != nil {
				res.Detail = "interrupted while running, abandoned"
			} else {
				res.Detail = fmt.Sprintf("did not finish within %s and was abandoned (hung); expected every step to return", timeout)
			}
			if n := e.notesText(); n != "" {
				res.Detail += "; progress before the hang: " + n
			}
			return res, true
		}
	}
	res.Seconds = time.Since(start).Seconds()
	notes := e.notesText()
	var sk skipError
	switch {
	case o.panicked != nil:
		res.Status = Fail
		res.Detail = fmt.Sprintf("panicked: %v", o.panicked)
		res.Stack = string(o.stack)
	case o.err == nil:
		res.Status, res.Detail = Pass, notes
	case errors.As(o.err, &sk):
		res.Status, res.Detail = Skip, joinDetail(sk.msg, notes)
	default:
		res.Status = Fail
		msg := o.err.Error()
		if cctx.Err() != nil && ctx.Err() == nil {
			msg = fmt.Sprintf("timed out after %s: %s", timeout, msg)
		}
		res.Detail = joinDetail(msg, notes)
	}
	return res, false
}

func joinDetail(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// skipError marks a check as skipped.
type skipError struct{ msg string }

func (s skipError) Error() string { return "skipped: " + s.msg }

// skipf returns an error that makes the check SKIP with the given reason.
func skipf(format string, a ...any) error { return skipError{fmt.Sprintf(format, a...)} }

// failList builds a FAIL error from the expectation and the cases that
// broke it, showing the first few.
func failList(expected string, fails []string) error {
	const show = 6
	var sb strings.Builder
	fmt.Fprintf(&sb, "expected %s; %d case(s) did not: ", expected, len(fails))
	for i, f := range fails {
		if i == show {
			fmt.Fprintf(&sb, "; and %d more", len(fails)-show)
			break
		}
		if i > 0 {
			sb.WriteString("; ")
		}
		sb.WriteString(f)
	}
	return errors.New(sb.String())
}

// buildInfo describes the binary: module version and VCS revision when the
// build recorded them.
func buildInfo() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	parts := []string{}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		parts = append(parts, v)
	}
	settings := map[string]string{}
	for _, s := range bi.Settings {
		settings[s.Key] = s.Value
	}
	if rev := settings["vcs.revision"]; rev != "" {
		if len(rev) > 12 {
			rev = rev[:12]
		}
		if settings["vcs.modified"] == "true" {
			rev += " (modified)"
		}
		parts = append(parts, "rev "+rev)
	}
	if t := settings["vcs.time"]; t != "" {
		parts = append(parts, t)
	}
	return strings.Join(parts, ", ")
}

// Env is what a check gets: its own directory and the implementations under
// test.
type Env struct {
	// Dir is this check's own directory inside the temporary directory.
	Dir string
	// Base is the temporary directory itself. No tool output may contain it.
	Base string

	tgt target

	mu       sync.Mutex
	notes    []string
	cleanups []func()
}

// notef records a fact for the result line (shown on PASS, and after the
// reason on SKIP and FAIL).
func (e *Env) notef(format string, a ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notes = append(e.notes, fmt.Sprintf(format, a...))
}

func (e *Env) notesText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.notes, "; ")
}

// defer registers fn to run when the check returns, last registered first.
func (e *Env) onCleanup(fn func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cleanups = append(e.cleanups, fn)
}

func (e *Env) runCleanups() {
	e.mu.Lock()
	fns := e.cleanups
	e.cleanups = nil
	e.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

// sortedKeys returns the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
