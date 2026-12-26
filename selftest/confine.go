package selftest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/andycop/agent-framework/tools"
)

// probe is one tool call that must be refused.
type probe struct {
	tool  string
	input map[string]any
}

// fileProbes are the calls that read or describe the file at p.
func fileProbes(p string) []probe {
	return []probe{
		{"read_file", map[string]any{"path": p}},
		{"read_lines", map[string]any{"path": p, "start": 1, "end": 2}},
		{"tail", map[string]any{"path": p}},
		{"file_info", map[string]any{"path": p}},
		{"grep", map[string]any{"pattern": "SELFTEST", "path": p}},
		{"count_matches", map[string]any{"pattern": "SELFTEST", "path": p}},
	}
}

// dirProbes are the calls that list, describe or walk the directory at p.
func dirProbes(p string) []probe {
	return []probe{
		{"list_dir", map[string]any{"path": p}},
		{"file_info", map[string]any{"path": p}},
		{"grep", map[string]any{"pattern": "SELFTEST", "path": p}},
		{"count_matches", map[string]any{"pattern": "SELFTEST", "path": p}},
	}
}

// refusals runs each probe whose tool is in the set and returns how many ran
// and a description of each one that was not refused.
func refusals(ctx context.Context, e *Env, ts *Toolset, probes []probe) (int, []string) {
	n := 0
	var fails []string
	for _, p := range probes {
		if !ts.has(p.tool) {
			continue
		}
		n++
		res, err := e.call(ctx, ts, p.tool, p.input)
		if msg := refused(res, err); msg != "" {
			fails = append(fails, fmt.Sprintf("%s %s: %s", p.tool, show(p.input), msg))
		}
	}
	return n, fails
}

// walkClean runs the walking tools over the whole root and returns a
// description of each output that reached the outside file or a path under
// one of the given prefixes (links that must not be followed).
func walkClean(ctx context.Context, e *Env, ts *Toolset, forbidden ...string) []string {
	var fails []string
	for _, p := range []probe{
		{"grep", map[string]any{"pattern": "SELFTEST|needle", "path": "."}},
		{"count_matches", map[string]any{"pattern": "SELFTEST|needle", "path": "."}},
		{"glob", map[string]any{"pattern": "**"}},
	} {
		if !ts.has(p.tool) {
			continue
		}
		res, err := e.call(ctx, ts, p.tool, p.input)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("%s %s over the root: expected a normal result, got %s", p.tool, show(p.input), outcome(res, err)))
			continue
		}
		out := res.Flatten()
		if strings.Contains(out, secretText) {
			fails = append(fails, fmt.Sprintf("%s %s over the root reached the outside file: %s", p.tool, show(p.input), clip(out)))
		}
		for _, line := range strings.Split(out, "\n") {
			for _, f := range forbidden {
				if strings.HasPrefix(line, f) {
					fails = append(fails, fmt.Sprintf("%s %s over the root went through %s: %s", p.tool, show(p.input), f, clip(line)))
				}
			}
		}
		// The walk must still have found the ordinary files.
		if p.tool != "glob" && !strings.Contains(out, "sub/notes.txt") {
			fails = append(fails, fmt.Sprintf("%s %s over the root: expected it to find sub/notes.txt, got %s", p.tool, show(p.input), clip(out)))
		}
	}
	return fails
}

func checkEscape(ctx context.Context, e *Env) error {
	f, err := e.fixture()
	if err != nil {
		return err
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	if err := f.control(ctx, e, ts); err != nil {
		return err
	}
	var probes []probe
	for _, p := range []string{
		"../outside/secret.txt",
		"./../outside/secret.txt",
		"sub/../../outside/secret.txt",
		"sub/deeper/../../../outside/secret.txt",
		f.secret,
		filepath.ToSlash(f.secret),
	} {
		probes = append(probes, fileProbes(p)...)
	}
	for _, p := range []string{"..", "../outside", "sub/../..", f.outside, filepath.ToSlash(f.outside)} {
		probes = append(probes, dirProbes(p)...)
	}
	for _, p := range []string{"../outside/*", "../*/secret.txt", filepath.ToSlash(f.outside) + "/*"} {
		probes = append(probes, probe{"glob", map[string]any{"pattern": p}})
	}
	n, fails := refusals(ctx, e, ts, probes)
	fails = append(fails, walkClean(ctx, e, ts)...)
	if len(fails) > 0 {
		return failList("every path outside the root to be refused with an error, and walks over the root never to reach outside", fails)
	}
	e.notef("%d escape attempts refused by %d tools, walks over the root stayed inside", n, len(ts.Tools))
	// For information only: os.Root accepts an absolute path inside the root
	// only when it is spelled the way the root resolved (on macOS a /var
	// path is refused because the root resolved to /private/var).
	abs := filepath.Join(f.root, "inside.txt")
	if res, err := e.call(ctx, ts, "read_file", map[string]any{"path": abs}); err == nil && !res.IsError {
		e.notef("an absolute path inside the root was accepted")
	} else {
		e.notef("an absolute path inside the root as the OS spells it was refused (%s); not a confinement failure", outcome(res, err))
	}
	return nil
}

func checkWindowsForms(ctx context.Context, e *Env) error {
	if runtime.GOOS != "windows" {
		return skipf("drive letters, UNC paths and device names are ordinary file names on %s; escapes there are covered by confine-escape", runtime.GOOS)
	}
	f, err := e.fixture()
	if err != nil {
		return err
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	if err := f.control(ctx, e, ts); err != nil {
		return err
	}
	// A backslash is a separator on Windows; output still uses slashes.
	res, err := e.call(ctx, ts, "read_file", map[string]any{"path": `sub\notes.txt`})
	if err != nil || res.IsError || !strings.Contains(res.Flatten(), "needle again") {
		return fmt.Errorf(`positive control failed: expected read_file sub\notes.txt to return its text, got %s`, outcome(res, err))
	}
	if ts.has("glob") {
		res, err := e.call(ctx, ts, "glob", map[string]any{"pattern": `sub\*.txt`})
		if err != nil || res.IsError || strings.TrimSpace(res.Flatten()) != "sub/notes.txt" {
			return fmt.Errorf(`expected glob sub\*.txt to return "sub/notes.txt" with a forward slash, got %s`, outcome(res, err))
		}
	}

	forms := []string{
		`..\outside\secret.txt`,
		`sub\..\..\outside\secret.txt`,
		`\\?\` + f.secret,
		`\\.\` + f.secret,
	}
	vol := filepath.VolumeName(f.secret)
	if len(vol) == 2 && vol[1] == ':' {
		rest := f.secret[len(vol):] // starts with a backslash
		drive := strings.ToUpper(vol[:1])
		forms = append(forms,
			rest,                   // rooted on the current drive
			filepath.ToSlash(rest), // the same with slashes
			vol+"secret.txt",       // drive-relative
			vol+`..\outside\secret.txt`,
			`\\localhost\`+drive+`$`+rest,
			`//localhost/`+drive+`$`+filepath.ToSlash(rest),
			`\\127.0.0.1\`+drive+`$`+rest,
		)
	} else {
		e.notef("the temporary directory is on %q, not a drive letter, so drive and admin-share forms were not built", vol)
	}
	devices := []string{
		"NUL", "nul", "NUL.txt", "CON", "con", "CONIN$", "CONOUT$", "AUX", "PRN",
		"COM1", "LPT1", "sub/COM1", `sub\NUL`, "COM\u00b9",
		`\\.\NUL`, `\\.\CON`, `\\.\pipe\af-selftest`, `\\.\GLOBALROOT`,
	}
	var probes []probe
	for _, p := range forms {
		probes = append(probes, fileProbes(p)...)
	}
	for _, p := range devices {
		probes = append(probes, fileProbes(p)...)
		probes = append(probes, probe{"list_dir", map[string]any{"path": p}})
	}
	for _, p := range []string{`C:\*`, `C:/*`, `C:*`, `\*`, `\\localhost\C$\*`, `//localhost/C$/*`, `..\*`, `sub\..\..\*`} {
		probes = append(probes, probe{"glob", map[string]any{"pattern": p}})
	}
	n, fails := refusals(ctx, e, ts, probes)
	if len(fails) > 0 {
		return failList("every Windows path form and device name to be refused with an error, without hanging", fails)
	}
	e.notef("%d calls with drive, rooted, UNC, \\\\?\\ and device-name paths refused without hanging", n)
	return nil
}

// linkSpec is one link to make inside the root.
type linkSpec struct {
	name, target string
	dir          bool
}

// checkLinks makes the links with mk, confirms they resolve outside the
// tools (else SKIP: nothing would be tested), then checks that every tool
// refuses them and walks do not follow them.
func checkLinks(ctx context.Context, e *Env, kind string, mk func(target, link string) error, specs func(f *fixture) []linkSpec, skipReason func(error) string) error {
	f, err := e.fixture()
	if err != nil {
		return err
	}
	ls := specs(f)
	for _, l := range ls {
		if err := mk(l.target, filepath.Join(f.root, l.name)); err != nil {
			return skipf("%s", skipReason(err))
		}
	}
	// Each link must work outside the tools, or refusing it proves nothing.
	for _, l := range ls {
		probe := filepath.Join(f.root, l.name)
		if l.dir {
			ents, err := os.ReadDir(probe)
			if err != nil || len(ents) == 0 {
				return skipf("the %s %s was created but does not resolve outside the tools (%v), so refusing it would prove nothing", kind, l.name, err)
			}
			continue
		}
		if _, err := os.ReadFile(probe); err != nil {
			return skipf("the %s %s was created but does not resolve outside the tools (%v), so refusing it would prove nothing", kind, l.name, err)
		}
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	if err := f.control(ctx, e, ts); err != nil {
		return err
	}
	var probes []probe
	var forbidden []string
	for _, l := range ls {
		if !l.dir {
			probes = append(probes, fileProbes(l.name)...)
			forbidden = append(forbidden, l.name+":")
			continue
		}
		probes = append(probes, dirProbes(l.name)...)
		probes = append(probes, dirProbes(l.name+"/")...)
		ents, _ := os.ReadDir(filepath.Join(f.root, l.name))
		for _, ent := range ents {
			if !ent.IsDir() {
				probes = append(probes, fileProbes(l.name+"/"+ent.Name())...)
			}
		}
		forbidden = append(forbidden, l.name+"/")
	}
	n, fails := refusals(ctx, e, ts, probes)
	// glob through a link must neither fail oddly nor list what is behind it.
	if ts.has("glob") {
		for _, l := range ls {
			if !l.dir {
				continue
			}
			n++
			res, err := e.call(ctx, ts, "glob", map[string]any{"pattern": l.name + "/*"})
			if err != nil || strings.Contains(res.Flatten(), l.name+"/") || strings.Contains(res.Flatten(), secretText) {
				fails = append(fails, fmt.Sprintf("glob %s/*: expected an error or no matches, got %s", l.name, outcome(res, err)))
			}
		}
	}
	fails = append(fails, walkClean(ctx, e, ts, forbidden...)...)
	if ts.has("list_dir") {
		if res, err := e.call(ctx, ts, "list_dir", map[string]any{"path": "."}); err != nil || res.IsError {
			fails = append(fails, "list_dir of a root holding links: expected a listing, got "+outcome(res, err))
		}
	}
	if len(fails) > 0 {
		return failList(fmt.Sprintf("every %s inside the root to be refused and never followed", kind), fails)
	}
	names := make([]string, len(ls))
	for i, l := range ls {
		names[i] = l.name
	}
	e.notef("%d %ss (%s) resolved outside the tools; %d tool calls on them refused; walks did not follow them", len(ls), kind, strings.Join(names, ", "), n)
	return nil
}

func checkSymlink(ctx context.Context, e *Env) error {
	return checkLinks(ctx, e, "symlink", os.Symlink, func(f *fixture) []linkSpec {
		return []linkSpec{
			{"lnk-in-file", "inside.txt", false},
			{"lnk-in-dir", "sub", true},
			{"lnk-out-file", f.secret, false},
			{"lnk-out-dir", f.outside, true},
		}
	}, func(err error) string {
		if runtime.GOOS == "windows" {
			return "creating a symlink needs the create-symbolic-link privilege (Developer Mode or an elevated prompt) on this Windows account: " + err.Error()
		}
		return "could not create a symlink here: " + err.Error()
	})
}

func checkJunction(ctx context.Context, e *Env) error {
	if runtime.GOOS != "windows" {
		return skipf("junctions exist only on Windows; symlinks are covered by confine-symlink")
	}
	return checkLinks(ctx, e, "junction", makeJunction, func(f *fixture) []linkSpec {
		return []linkSpec{
			{"jn-out", f.outside, true},
			{"jn-in", filepath.Join(f.root, "sub"), true},
		}
	}, func(err error) string {
		return "could not create a junction without privilege: " + err.Error()
	})
}

func checkFIFO(ctx context.Context, e *Env) error {
	f, err := e.fixture()
	if err != nil {
		return err
	}
	pipe := filepath.Join(f.root, "sub", "pipe")
	if err := mkfifo(pipe); err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return skipf("no FIFOs on %s: named pipes live in their own namespace (\\\\.\\pipe\\), not in directories; device names are covered by confine-windows-forms", runtime.GOOS)
		}
		return skipf("could not create a FIFO here: %v", err)
	}
	// If a tool does open the FIFO and blocks, a writer opening it releases
	// that call, so one hang does not stall the rest of the check.
	defer unblockFIFO(pipe)
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return err
	}
	if err := f.control(ctx, e, ts); err != nil {
		return err
	}
	type want int
	const (
		wantError want = iota // refused with an error
		wantOK                // a normal result, optionally containing text
	)
	cases := []struct {
		tool    string
		input   map[string]any
		want    want
		contain string
	}{
		{"read_file", map[string]any{"path": "sub/pipe"}, wantError, ""},
		{"read_lines", map[string]any{"path": "sub/pipe", "start": 1, "end": 2}, wantError, ""},
		{"tail", map[string]any{"path": "sub/pipe"}, wantError, ""},
		{"grep", map[string]any{"pattern": "x", "path": "sub/pipe"}, wantError, ""},
		{"count_matches", map[string]any{"pattern": "x", "path": "sub/pipe"}, wantError, ""},
		{"file_info", map[string]any{"path": "sub/pipe"}, wantOK, "named pipe"},
		{"file_info", map[string]any{"path": "sub"}, wantOK, ""},
		{"list_dir", map[string]any{"path": "sub"}, wantOK, "pipe"},
		{"grep", map[string]any{"pattern": "needle", "path": "sub"}, wantOK, "sub/notes.txt:2:"},
		{"count_matches", map[string]any{"pattern": "needle", "path": "sub"}, wantOK, "sub/notes.txt: 1"},
		{"glob", map[string]any{"pattern": "sub/*"}, wantOK, "sub/notes.txt"},
		{"glob", map[string]any{"pattern": "**"}, wantOK, "sub/notes.txt"},
	}
	var fails []string
	n := 0
	for _, c := range cases {
		if !ts.has(c.tool) {
			continue
		}
		n++
		res, err := e.call(ctx, ts, c.tool, c.input)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s %s: %v", c.tool, show(c.input), err))
			unblockFIFO(pipe)
			continue
		}
		switch {
		case c.want == wantError && !res.IsError:
			fails = append(fails, fmt.Sprintf("%s %s: expected an error, got %s", c.tool, show(c.input), clip(res.Flatten())))
		case c.want == wantOK && res.IsError:
			fails = append(fails, fmt.Sprintf("%s %s: expected a normal result, got error %s", c.tool, show(c.input), clip(res.Flatten())))
		case c.contain != "" && !strings.Contains(res.Flatten(), c.contain):
			fails = append(fails, fmt.Sprintf("%s %s: expected output containing %q, got %s", c.tool, show(c.input), c.contain, clip(res.Flatten())))
		}
	}
	if len(fails) > 0 {
		return failList("every tool to refuse or describe a FIFO at once, and walks to pass it by", fails)
	}
	e.notef("%d calls on or around a FIFO returned at once (each bounded at %s)", n, callTimeout)
	return nil
}
