package selftest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/andycop/agent-framework/tools"
)

// toolFixtures is one ordinary call per tool, on the fixture tree, and text
// its output must contain (a path with forward slashes wherever the tool
// prints paths). A tool added to the registry without an entry here makes
// tools-each fail, so the selftest cannot silently fall behind.
var toolFixtures = map[string]struct {
	input   map[string]any
	contain string
}{
	"read_file":     {map[string]any{"path": "sub/deeper/data.txt"}, "2\tneedle deep"},
	"read_lines":    {map[string]any{"path": "sub/deeper/data.txt", "start": 1, "end": 2}, "2\tneedle deep"},
	"tail":          {map[string]any{"path": "sub/deeper/data.txt", "lines": 2}, "3\tdata line 3"},
	"grep":          {map[string]any{"pattern": "needle", "path": "sub"}, "sub/deeper/data.txt:2: needle deep"},
	"count_matches": {map[string]any{"pattern": "needle", "path": "sub"}, "sub/deeper/data.txt: 1"},
	"glob":          {map[string]any{"pattern": "**/*.txt"}, "sub/deeper/data.txt"},
	"list_dir":      {map[string]any{"path": "sub/deeper"}, "sub/deeper/"},
	"file_info":     {map[string]any{"path": "sub/deeper/data.txt"}, "sub/deeper/data.txt: text file"},
}

func checkToolsEach(ctx context.Context, e *Env) error {
	f, err := e.fixture()
	if err != nil {
		return err
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	var fails []string
	names := tools.Names()
	for _, d := range tools.DefaultNames() {
		if !ts.has(d) {
			fails = append(fails, fmt.Sprintf("default tool %s is not selectable", d))
		}
	}
	for _, name := range names {
		fx, ok := toolFixtures[name]
		if !ok {
			fails = append(fails, fmt.Sprintf("%s: the selftest has no fixture call for this tool (update selftest/toolscheck.go)", name))
			continue
		}
		res, err := e.call(ctx, ts, name, fx.input)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("%s %s: expected a normal result, got %s", name, show(fx.input), outcome(res, err)))
			continue
		}
		out := res.Flatten()
		switch {
		case !strings.Contains(out, fx.contain):
			fails = append(fails, fmt.Sprintf("%s %s: expected output containing %q, got %s", name, show(fx.input), fx.contain, clip(out)))
		case strings.Contains(out, `\`):
			fails = append(fails, fmt.Sprintf("%s: output contains a backslash (paths must use forward slashes): %s", name, clip(out)))
		}
		if p := e.leaksHost(out); p != "" {
			fails = append(fails, fmt.Sprintf("%s: output contains the host path %q: %s", name, p, clip(out)))
		}
	}
	if len(fails) > 0 {
		return failList("every tool to run on the fixture with slash paths and no host path in its output", fails)
	}
	e.notef("%d tools ran (%s); outputs use forward slashes and never show the host path", len(names), strings.Join(names, ", "))
	return nil
}

func checkToolErrors(ctx context.Context, e *Env) error {
	f, err := e.fixture()
	if err != nil {
		return err
	}
	// An unreadable file, where this platform and account allow one.
	unreadable := filepath.Join(f.root, "locked.txt")
	if err := writeFile(unreadable, "locked\n"); err != nil {
		return err
	}
	haveUnreadable := false
	if err := makeUnreadable(unreadable); err == nil {
		if fh, err := os.Open(unreadable); err == nil {
			fh.Close()
			e.notef("the unreadable-file case was not exercised: this account reads a mode-000 file anyway (running as root?)")
		} else {
			haveUnreadable = true
		}
		e.onCleanup(func() { os.Chmod(unreadable, 0o600) })
	} else {
		e.notef("the unreadable-file case was not exercised on %s", runtime.GOOS)
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	if err := f.control(ctx, e, ts); err != nil {
		return err
	}
	probes := append(fileProbes("missing/nope.txt"), dirProbes("missing")...)
	probes = append(probes,
		probe{"read_file", map[string]any{"path": "sub"}},
		probe{"tail", map[string]any{"path": "sub"}},
		probe{"list_dir", map[string]any{"path": "inside.txt"}},
		probe{"read_file", map[string]any{"path": "inside.txt/x"}},
	)
	if haveUnreadable {
		probes = append(probes, fileProbes("locked.txt")...)
		probes = append(probes, probe{"list_dir", map[string]any{"path": "."}})
	}
	var fails []string
	n := 0
	for _, p := range probes {
		if !ts.has(p.tool) {
			continue
		}
		n++
		res, err := e.call(ctx, ts, p.tool, p.input)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s %s: %v", p.tool, show(p.input), err))
			continue
		}
		if hp := e.leaksHost(res.Flatten()); hp != "" {
			fails = append(fails, fmt.Sprintf("%s %s: output contains the host path %q: %s", p.tool, show(p.input), hp, clip(res.Flatten())))
		}
	}
	if len(fails) > 0 {
		return failList("no error message to contain the host path of the temporary directory", fails)
	}
	e.notef("%d error cases checked, none showed the host path", n)
	return nil
}
