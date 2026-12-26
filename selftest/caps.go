package selftest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/andycop/agent-framework/tools"
)

// The cap checks bind the tools with small explicit limits, so they can
// assert exact numbers; the code paths are the ones the default limits use.

// numbered returns the lines of a tool output that start with a line number
// and a tab, as read_file, read_lines and tail print them.
func numbered(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		num, _, ok := strings.Cut(l, "\t")
		if ok && num != "" && strings.Trim(num, "0123456789") == "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func checkCapReadFile(ctx context.Context, e *Env) error {
	root := filepath.Join(e.Dir, "root")
	var hundred, wide strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&hundred, "line %03d\n", i)
	}
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&wide, "%02d %s\n", i, strings.Repeat("w", 97))
	}
	if err := writeFile(filepath.Join(root, "hundred.txt"), hundred.String()); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(root, "wide.txt"), wide.String()); err != nil {
		return err
	}
	const maxLines, maxChars = 20, 1000
	ts, err := e.openTools(root, tools.Limits{ReadMaxLines: maxLines, ReadMaxChars: maxChars})
	if err != nil {
		return err
	}
	var fails []string
	expect := func(tool string, in map[string]any, check func(out string) string) {
		if !ts.has(tool) {
			return
		}
		res, err := e.call(ctx, ts, tool, in)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("%s %s: expected a capped result, got %s", tool, show(in), outcome(res, err)))
			return
		}
		if msg := check(res.Flatten()); msg != "" {
			fails = append(fails, fmt.Sprintf("%s %s: %s", tool, show(in), msg))
		}
	}
	// Line cap: exactly lines 1-20, each the file's own line, and a note.
	expect("read_file", map[string]any{"path": "hundred.txt"}, func(out string) string {
		got := numbered(out)
		if len(got) != maxLines {
			return fmt.Sprintf("expected %d lines under a %d-line cap, got %d: %s", maxLines, maxLines, len(got), clip(out))
		}
		for i, l := range got {
			if want := fmt.Sprintf("%d\tline %03d", i+1, i+1); l != want {
				return fmt.Sprintf("line %d is %q, expected %q", i+1, l, want)
			}
		}
		if !strings.Contains(out, "more lines follow") || !strings.Contains(out, "offset=21") {
			return "expected the output to say more lines follow from offset=21, got " + clip(out)
		}
		return ""
	})
	// The end of the same file is not reported as truncated.
	expect("read_file", map[string]any{"path": "hundred.txt", "offset": 95}, func(out string) string {
		if len(numbered(out)) != 6 || !strings.Contains(out, "end of file") || strings.Contains(out, "more lines follow") {
			return "expected lines 95-100 and \"end of file\", got " + clip(out)
		}
		return ""
	})
	// Character cap: fewer lines than the line cap, but too many characters.
	expect("read_file", map[string]any{"path": "wide.txt"}, func(out string) string {
		got := numbered(out)
		body := 0
		for _, l := range got {
			body += len(l) + 1
		}
		if len(got) == 0 || len(got) >= 15 || body > maxChars {
			return fmt.Sprintf("expected fewer than 15 lines totalling at most %d characters, got %d lines, %d characters", maxChars, len(got), body)
		}
		if !strings.Contains(out, "more lines follow") {
			return "expected the output to say more lines follow, got " + clip(out)
		}
		return ""
	})
	expect("read_lines", map[string]any{"path": "hundred.txt", "start": 1, "end": 100}, func(out string) string {
		if len(numbered(out)) != maxLines || !strings.Contains(out, "capped") || !strings.Contains(out, "start=21") {
			return fmt.Sprintf("expected %d lines and a note to continue with start=21, got %s", maxLines, clip(out))
		}
		return ""
	})
	expect("tail", map[string]any{"path": "hundred.txt", "lines": 50}, func(out string) string {
		got := numbered(out)
		if len(got) != maxLines || got[0] != "81\tline 081" || got[len(got)-1] != "100\tline 100" {
			return fmt.Sprintf("expected lines 81-100 under a %d-line cap, got %s", maxLines, clip(out))
		}
		if !strings.Contains(out, "earlier lines") {
			return "expected a note on reading earlier lines, got " + clip(out)
		}
		return ""
	})
	if len(fails) > 0 {
		return failList("reads beyond the line or character cap to stop there and say so", fails)
	}
	e.notef("line cap %d and character cap %d enforced and reported by read_file, read_lines and tail", maxLines, maxChars)
	return nil
}

func checkCapLongLine(ctx context.Context, e *Env) error {
	root := filepath.Join(e.Dir, "root")
	const maxChars = 1000
	long := "first line\n" + strings.Repeat("x", 5000) + "END\n" + "third line\n"
	// A line longer than grep's 1 MiB matching window, with the match past
	// it, then a short matching line.
	huge := strings.Repeat("y", 3<<19) + "needle\n" + "needle short\n"
	mid := strings.Repeat("z", 5000) + "needle\n"
	for name, s := range map[string]string{"long.txt": long, "huge.txt": huge, "mid.txt": mid} {
		if err := writeFile(filepath.Join(root, name), s); err != nil {
			return err
		}
	}
	ts, err := e.openTools(root, tools.Limits{ReadMaxChars: maxChars})
	if err != nil {
		return err
	}
	var fails []string
	for _, c := range []struct {
		tool string
		in   map[string]any
	}{
		{"read_file", map[string]any{"path": "long.txt"}},
		{"tail", map[string]any{"path": "long.txt", "lines": 3}},
		{"read_lines", map[string]any{"path": "long.txt", "start": 1, "end": 3}},
	} {
		if !ts.has(c.tool) {
			continue
		}
		res, err := e.call(ctx, ts, c.tool, c.in)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("%s %s: expected the long line cut, got %s", c.tool, show(c.in), outcome(res, err)))
			continue
		}
		out := res.Flatten()
		got := numbered(out)
		body := 0
		for _, l := range got {
			body += len(l) + 1
		}
		switch {
		case !strings.Contains(out, "(line truncated)"):
			fails = append(fails, fmt.Sprintf("%s: expected the 5003-character line marked \"(line truncated)\", got %s", c.tool, clip(out)))
		case strings.Contains(out, "END"):
			fails = append(fails, fmt.Sprintf("%s: the end of the long line was shown, so it was not cut", c.tool))
		case body > maxChars:
			fails = append(fails, fmt.Sprintf("%s: %d characters of lines under a %d-character cap", c.tool, body, maxChars))
		case !strings.Contains(out, "3\tthird line"):
			fails = append(fails, fmt.Sprintf("%s: expected the line after the long one still numbered 3, got %s", c.tool, clip(out)))
		}
	}
	if ts.has("grep") {
		res, err := e.call(ctx, ts, "grep", map[string]any{"pattern": "needle", "path": "huge.txt"})
		out := res.Flatten()
		switch {
		case err != nil || res.IsError:
			fails = append(fails, "grep on a 1.5 MiB line: expected a result, got "+outcome(res, err))
		case !strings.Contains(out, "searched only in their first"):
			fails = append(fails, "grep on a 1.5 MiB line: expected a note that the line was searched only in part, got "+clip(out))
		case strings.Contains(out, "huge.txt:1:"):
			fails = append(fails, "grep on a 1.5 MiB line: reported a match beyond the part it says it searched")
		case !strings.Contains(out, "huge.txt:2: needle short"):
			fails = append(fails, "grep on a 1.5 MiB line: expected the next line still found, got "+clip(out))
		}
		res, err = e.call(ctx, ts, "grep", map[string]any{"pattern": "needle", "path": "mid.txt"})
		out = strings.TrimSpace(res.Flatten())
		if err != nil || res.IsError || !strings.HasPrefix(out, "mid.txt:1: zzz") || len(out) > 400 || !strings.HasSuffix(out, "...") {
			fails = append(fails, "grep matching a 5006-character line: expected the shown text clipped and marked with ..., got "+outcome(res, err))
		}
	}
	if len(fails) > 0 {
		return failList("over-long lines to be cut, marked, and not to shift later line numbers", fails)
	}
	e.notef("long lines cut and marked by the readers; grep reported a line too long to search in full")
	return nil
}

func checkCapGrep(ctx context.Context, e *Env) error {
	root := filepath.Join(e.Dir, "root")
	var many strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&many, "needle %d\n", i)
	}
	if err := writeFile(filepath.Join(root, "many.txt"), many.String()); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(root, "few.txt"), "needle a\nhay\nneedle b\nneedle c\nneedle d\n"); err != nil {
		return err
	}
	const capN = 5
	ts, err := e.openTools(root, tools.Limits{GrepMaxResults: capN})
	if err != nil {
		return err
	}
	if !ts.has("grep") {
		return fmt.Errorf("grep is not in the tool set")
	}
	matches := func(out string) int {
		n := 0
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, ".txt:") {
				n++
			}
		}
		return n
	}
	var fails []string
	for _, c := range []struct {
		in        map[string]any
		want      int
		truncated bool
	}{
		{map[string]any{"pattern": "needle", "path": "many.txt"}, capN, true},
		{map[string]any{"pattern": "needle", "path": "many.txt", "max_results": 3}, 3, true},
		{map[string]any{"pattern": "needle", "path": "many.txt", "max_results": 50}, capN, true},
		{map[string]any{"pattern": "needle", "path": "few.txt"}, 4, false},
	} {
		res, err := e.call(ctx, ts, "grep", c.in)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("grep %s: expected matches, got %s", show(c.in), outcome(res, err)))
			continue
		}
		out := res.Flatten()
		said := strings.Contains(out, "stopped at")
		if got := matches(out); got != c.want || said != c.truncated {
			fails = append(fails, fmt.Sprintf("grep %s: expected %d matches (truncation noted: %v), got %d (noted: %v): %s", show(c.in), c.want, c.truncated, got, said, clip(out)))
		}
	}
	if len(fails) > 0 {
		return failList("grep to stop at its result cap and say so, and not to claim truncation otherwise", fails)
	}
	e.notef("grep stopped at the %d-result cap and at max_results, and said so; 4 matches were not called truncated", capN)
	return nil
}

func checkCapListing(ctx context.Context, e *Env) error {
	root := filepath.Join(e.Dir, "root")
	for i := 1; i <= 25; i++ {
		if err := writeFile(filepath.Join(root, "many", fmt.Sprintf("f%02d.txt", i)), "needle\n"); err != nil {
			return err
		}
	}
	const capN = 10
	ts, err := e.openTools(root, tools.Limits{ListMaxEntries: capN, GlobMaxResults: capN, CountMaxFiles: capN})
	if err != nil {
		return err
	}
	var fails []string
	for _, c := range []struct {
		tool, prefix, note string
		in                 map[string]any
	}{
		{"list_dir", "  f", "listing stopped after 10", map[string]any{"path": "many"}},
		{"glob", "many/f", "stopped at 10 results", map[string]any{"pattern": "many/*.txt"}},
		{"count_matches", "many/f", "first 10 of 25 files", map[string]any{"pattern": "needle", "path": "many"}},
	} {
		if !ts.has(c.tool) {
			continue
		}
		res, err := e.call(ctx, ts, c.tool, c.in)
		if err != nil || res.IsError {
			fails = append(fails, fmt.Sprintf("%s %s: expected a capped result, got %s", c.tool, show(c.in), outcome(res, err)))
			continue
		}
		out := res.Flatten()
		n := 0
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, c.prefix) {
				n++
			}
		}
		if n != capN || !strings.Contains(out, c.note) {
			fails = append(fails, fmt.Sprintf("%s %s: expected %d entries and %q, got %d: %s", c.tool, show(c.in), capN, c.note, n, clip(out)))
		}
	}
	if ts.has("count_matches") {
		res, err := e.call(ctx, ts, "count_matches", map[string]any{"pattern": "needle", "path": "many"})
		if err == nil && !strings.Contains(res.Flatten(), "total: 25 matching lines") {
			fails = append(fails, "count_matches: expected the total to cover all 25 files past the listing cap, got "+clip(res.Flatten()))
		}
	}
	if len(fails) > 0 {
		return failList("list_dir, glob and count_matches to stop at their caps and say so", fails)
	}
	e.notef("list_dir, glob and count_matches stopped at %d of 25 and said so", capN)
	return nil
}
