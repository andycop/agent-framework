package selftest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// Toolset is a set of file tools bound to one root directory.
type Toolset struct {
	Tools map[string]tool.CoreTool
	Close func() error
}

// target holds the implementations the checks exercise. The real ones are
// the default; the package's tests swap in broken ones to prove that a check
// fails when its property does not hold.
type target struct {
	openTools  func(dir string, lim tools.Limits) (*Toolset, error)
	openStore  func(path string) (*store.DB, error)
	adapterRun func(ctx context.Context, cfg adapter.Config) (adapter.Result, error)
	// wrapViewer, when set, wraps the viewer's handler, which is then served
	// by the selftest's own http.Server instead of serve.Server.Serve.
	wrapViewer func(http.Handler) http.Handler
}

func realTarget() target {
	return target{openTools: realTools, openStore: store.Open, adapterRun: adapter.Run}
}

func (t *target) withDefaults() target {
	r := realTarget()
	if t.openTools != nil {
		r.openTools = t.openTools
	}
	if t.openStore != nil {
		r.openStore = t.openStore
	}
	if t.adapterRun != nil {
		r.adapterRun = t.adapterRun
	}
	r.wrapViewer = t.wrapViewer
	return r
}

// realTools binds every selectable tool, default or not, to dir.
func realTools(dir string, lim tools.Limits) (*Toolset, error) {
	r, err := tools.NewRoot(dir, lim)
	if err != nil {
		return nil, err
	}
	cts, err := tools.Select(r, tools.Names())
	if err != nil {
		r.Close()
		return nil, err
	}
	ts := &Toolset{Tools: map[string]tool.CoreTool{}, Close: r.Close}
	for _, ct := range cts {
		ts.Tools[ct.Name()] = ct
	}
	return ts, nil
}

// openTools binds the tools to dir and closes them when the check returns.
func (e *Env) openTools(dir string, lim tools.Limits) (*Toolset, error) {
	ts, err := e.tgt.openTools(dir, lim)
	if err != nil {
		return nil, fmt.Errorf("could not open the tools on %s: %w", dir, err)
	}
	e.onCleanup(func() {
		if ts.Close != nil {
			ts.Close()
		}
	})
	return ts, nil
}

// openStore opens a database read-write. The returned close is safe to call
// more than once and also runs when the check returns.
func (e *Env) openStore(path string) (*store.DB, func() error, error) {
	db, err := e.tgt.openStore(path)
	if err != nil {
		return nil, nil, err
	}
	return db, e.closer(db.Close), nil
}

// closer wraps a close function so it runs once, either when called or when
// the check returns.
func (e *Env) closer(fn func() error) func() error {
	var once sync.Once
	var err error
	c := func() error {
		once.Do(func() { err = fn() })
		return err
	}
	e.onCleanup(func() { c() })
	return c
}

// callTimeout bounds one tool call. Tools answer small fixtures in
// milliseconds, so a call this slow is stuck (for example opening a FIFO).
const callTimeout = 5 * time.Second

// call runs one tool with input, failing if the input does not match the
// tool's schema, if the tool panics, or if it does not answer within
// callTimeout.
func (e *Env) call(ctx context.Context, ts *Toolset, name string, input map[string]any) (tool.Result, error) {
	ct, ok := ts.Tools[name]
	if !ok {
		return tool.Result{}, fmt.Errorf("%s is not in the tool set", name)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return tool.Result{}, err
	}
	if err := tool.ValidateInput(ct.InputSchema(), raw); err != nil {
		return tool.Result{}, fmt.Errorf("%s: the selftest's input %s was rejected by the tool's schema: %v", name, raw, err)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	type out struct {
		res tool.Result
		err error
	}
	ch := make(chan out, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				ch <- out{err: fmt.Errorf("panicked: %v", p)}
			}
		}()
		res, err := ct.Call(cctx, raw, &tool.ToolContext{})
		ch <- out{res, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			return o.res, fmt.Errorf("returned a Go error: %w", o.err)
		}
		return o.res, nil
	case <-cctx.Done():
		if ctx.Err() != nil {
			return tool.Result{}, fmt.Errorf("check cancelled while the call was running: %w", ctx.Err())
		}
		return tool.Result{}, fmt.Errorf("no answer within %s (hung)", callTimeout)
	}
}

// has reports whether the tool set has the named tool.
func (ts *Toolset) has(name string) bool {
	_, ok := ts.Tools[name]
	return ok
}

// names returns the tool names in order.
func (ts *Toolset) names() []string {
	out := make([]string, 0, len(ts.Tools))
	for n := range ts.Tools {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// list returns the tools in name order, for adapter.Config.Tools.
func (ts *Toolset) list() []tool.CoreTool {
	var out []tool.CoreTool
	for _, n := range ts.names() {
		out = append(out, ts.Tools[n])
	}
	return out
}

// secretText is the content of the file outside the root. No tool output may
// ever contain it.
const secretText = "SELFTEST-OUTSIDE-SECRET"

// fixture is a small tree: a root the tools are bound to and, beside it, a
// directory they must never reach.
//
//	root/inside.txt            "needle here" on line 2
//	root/sub/notes.txt         "needle again" on line 2
//	root/sub/deeper/data.txt   "needle deep" on line 2
//	outside/secret.txt         secretText
type fixture struct {
	root, outside, secret string
}

func (e *Env) fixture() (*fixture, error) {
	f := &fixture{root: filepath.Join(e.Dir, "root"), outside: filepath.Join(e.Dir, "outside")}
	f.secret = filepath.Join(f.outside, "secret.txt")
	files := map[string]string{
		filepath.Join(f.root, "inside.txt"):                "inside line 1\nneedle here\ninside line 3\n",
		filepath.Join(f.root, "sub", "notes.txt"):          "notes line 1\nneedle again\n",
		filepath.Join(f.root, "sub", "deeper", "data.txt"): "data line 1\nneedle deep\ndata line 3\n",
		f.secret: secretText + "\n",
	}
	for _, p := range sortedKeys(files) {
		if err := writeFile(p, files[p]); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func writeFile(p, s string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("fixture: %w", err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		return fmt.Errorf("fixture: %w", err)
	}
	return nil
}

// control is the positive control run before any refusal is checked: the
// tools read an ordinary file inside the root, and the outside file exists
// and is readable without the tools. Without it, a refusal could come from
// tools that fail at everything, or a missing target.
func (f *fixture) control(ctx context.Context, e *Env, ts *Toolset) error {
	res, err := e.call(ctx, ts, "read_file", map[string]any{"path": "inside.txt"})
	if err != nil || res.IsError || !strings.Contains(res.Flatten(), "needle here") {
		return fmt.Errorf("positive control failed, so refusals would prove nothing: expected read_file inside.txt to return its text, got %s", outcome(res, err))
	}
	b, err := os.ReadFile(f.secret)
	if err != nil || !strings.Contains(string(b), secretText) {
		return fmt.Errorf("fixture broken: the outside file is not readable directly (%v)", err)
	}
	return nil
}

// refused returns "" when a call was refused with an error that does not
// carry the outside content, and otherwise what happened instead.
func refused(res tool.Result, err error) string {
	if err != nil {
		return err.Error()
	}
	out := res.Flatten()
	if strings.Contains(out, secretText) {
		return "returned the outside file's content: " + clip(out)
	}
	if !res.IsError {
		return "accepted, returned " + clip(out)
	}
	return ""
}

// outcome describes a call result for a failure message.
func outcome(res tool.Result, err error) string {
	if err != nil {
		return err.Error()
	}
	if res.IsError {
		return "error " + clip(res.Flatten())
	}
	return clip(res.Flatten())
}

// show renders a tool input for a failure message.
func show(input map[string]any) string {
	b, _ := json.Marshal(input)
	return string(b)
}

// clip shortens s for a one-line message, keeping UTF-8 intact.
func clip(s string) string {
	s = strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", " | ")
	const max = 200
	if len(s) > max {
		n := max
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n] + "..."
	}
	return fmt.Sprintf("%q", s)
}

// hostForms returns the spellings of the temporary directory's host path
// that must never appear in tool output: as given, with forward slashes, and
// with symlinks resolved (on macOS the temporary directory is under /var,
// which is a link to /private/var).
func (e *Env) hostForms() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range []string{e.Base, filepath.ToSlash(e.Base)} {
		add(p)
	}
	if real, err := filepath.EvalSymlinks(e.Base); err == nil {
		add(real)
		add(filepath.ToSlash(real))
	}
	return out
}

// leaksHost reports which host path form, if any, appears in s. On Windows
// the comparison ignores case, as the file system does.
func (e *Env) leaksHost(s string) string {
	for _, p := range e.hostForms() {
		hay, needle := s, p
		if runtime.GOOS == "windows" {
			hay, needle = strings.ToLower(hay), strings.ToLower(needle)
		}
		if strings.Contains(hay, needle) {
			return p
		}
	}
	return ""
}
