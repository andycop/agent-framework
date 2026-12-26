package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"
)

// tree adds files used by the glob and count tests to a setup root.
func tree(t *testing.T, r *Root) {
	t.Helper()
	for _, d := range []string{"logs/2024", ".git"} {
		if err := os.MkdirAll(filepath.Join(r.Dir(), filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(r.Dir(), "logs", "a.log"), "ok\nERROR a\n")
	write(t, filepath.Join(r.Dir(), "logs", "2024", "b.log"), "ERROR b\nERROR b2\n")
	write(t, filepath.Join(r.Dir(), "logs", "2024", "c.txt"), "plain\n")
	write(t, filepath.Join(r.Dir(), ".git", "config"), "ERROR in git\n")
	write(t, filepath.Join(r.Dir(), "blob.bin"), "ERROR\x00binary\n")
}

func lines(out string) []string {
	var got []string
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "(") {
			got = append(got, l)
		}
	}
	return got
}

func TestGlob(t *testing.T) {
	r, _ := setup(t)
	tree(t, r)
	for pattern, want := range map[string]string{
		"**/*.log":           "app.log logs/2024/b.log logs/a.log",
		"logs/*":             "logs/2024/ logs/a.log",
		"logs/**":            "logs/ logs/2024/ logs/2024/b.log logs/2024/c.txt logs/a.log",
		"logs/*/*.txt":       "logs/2024/c.txt",
		"./sub//notes.txt":   "sub/notes.txt",
		"sub":                "sub/",
		"*/notes.[st]xt":     "sub/notes.txt",
		".git/*":             ".git/config",
		"**/config":          "",
		"missing/*":          "",
		"app.log/*":          "",
		"logs/2024/none.log": "",
	} {
		res := call(t, r.Glob(), map[string]any{"pattern": pattern})
		if res.IsError {
			t.Errorf("glob %q failed: %s", pattern, res.Flatten())
			continue
		}
		out := res.Flatten()
		if got := strings.Join(lines(out), " "); got != want {
			t.Errorf("glob %q = %q, want %q\n%s", pattern, got, want, out)
		}
		if want == "" && out != "(no matches)" {
			t.Errorf("glob %q with no result = %q", pattern, out)
		}
	}
	out := call(t, r.Glob(), map[string]any{"pattern": "**/*.log", "max_results": 2}).Flatten()
	if len(lines(out)) != 2 || !strings.Contains(out, "stopped at 2 results") {
		t.Errorf("glob max_results:\n%s", out)
	}
	for _, bad := range []string{"", ".", "[", "sub/[x"} {
		if res := call(t, r.Glob(), map[string]any{"pattern": bad}); !res.IsError {
			t.Errorf("glob %q accepted: %s", bad, res.Flatten())
		}
	}
}

func TestGlobCapsResults(t *testing.T) {
	r, _ := setup(t)
	many := filepath.Join(r.Dir(), "many")
	if err := os.Mkdir(many, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		write(t, filepath.Join(many, fmt.Sprintf("f%03d.txt", i)), "ERROR\n")
	}
	out := call(t, r.Glob(), map[string]any{"pattern": "many/*", "max_results": 1000}).Flatten()
	if got := len(lines(out)); got != 200 || !strings.Contains(out, "stopped at 200 results; there may be more") {
		t.Fatalf("glob cap: %d lines\n%.300s", got, out)
	}
}

func TestGlobRefusesEscapesAndLinks(t *testing.T) {
	r, outside := setup(t)
	for _, p := range []string{
		"../outside/*", "sub/../../outside/*", "/etc/*", filepath.ToSlash(filepath.Join(outside, "*")), "**/../*",
	} {
		res := call(t, r.Glob(), map[string]any{"pattern": p})
		if !res.IsError || strings.Contains(res.Flatten(), "secret.txt") {
			t.Errorf("glob %q = %q, want a refusal", p, res.Flatten())
		}
	}
	if !haveLinks(r) {
		return
	}
	symlink(t, "sub", filepath.Join(r.Dir(), "insub"))
	out := call(t, r.Glob(), map[string]any{"pattern": "**"}).Flatten()
	for _, bad := range []string{"link.txt", "linkdir", "secret", "insub"} {
		if strings.Contains(out, bad) {
			t.Errorf("glob ** listed or followed a link (%s):\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "sub/notes.txt") {
		t.Errorf("glob ** lost a real file:\n%s", out)
	}
	for _, p := range []string{"linkdir/*", "insub/*"} {
		res := call(t, r.Glob(), map[string]any{"pattern": p})
		if !res.IsError || !strings.Contains(res.Flatten(), "symbolic link") {
			t.Errorf("glob %q through a link = %q", p, res.Flatten())
		}
	}
}

func TestGlobStates(t *testing.T) {
	for _, c := range []struct {
		pat, path string
		match     bool
	}{
		{"**", "a/b/c", true},
		{"**/c", "c", true},
		{"**/c", "a/b/c", true},
		{"a/**/c", "a/c", true},
		{"a/**/c", "a/x/y/c", true},
		{"a/**/c", "a/x/y/d", false},
		{"a/**/**/c", "a/c", true},
		{"*.log", "a/b.log", false},
		{"a*", "abc", true},
	} {
		pat, _ := globSegments(c.pat)
		st := globStates(pat, strings.Split(c.path, "/"))
		if st[len(pat)] != c.match {
			t.Errorf("%q on %q = %v, want %v", c.pat, c.path, st[len(pat)], c.match)
		}
	}
	pat, _ := globSegments("logs/*.txt")
	if globCanGrow(pat, globStates(pat, []string{"other"})) {
		t.Error("a directory that cannot match was not pruned")
	}
	if !globCanGrow(pat, globStates(pat, []string{"logs"})) {
		t.Error("a directory on the way to a match was pruned")
	}
}

func TestFileInfo(t *testing.T) {
	r, _ := setup(t)
	tree(t, r)
	write(t, filepath.Join(r.Dir(), "empty.txt"), "")
	write(t, filepath.Join(r.Dir(), "nofinal.txt"), "a\nb")
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+strings.Repeat("x", 2*1024*1024)+"\nlast")
	size := func(name string) int64 {
		st, err := os.Stat(filepath.Join(r.Dir(), name))
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	for path, want := range map[string]string{
		"app.log":     fmt.Sprintf("app.log: text file, %d bytes, 30 lines", size("app.log")),
		"empty.txt":   "empty.txt: text file, 0 bytes, 0 lines",
		"nofinal.txt": "nofinal.txt: text file, 3 bytes, 2 lines",
		"big.log":     fmt.Sprintf("big.log: text file, %d bytes, 3 lines", size("big.log")),
		"blob.bin":    fmt.Sprintf("blob.bin: file, %d bytes, binary (a NUL byte in the first 8000 bytes), lines not counted", size("blob.bin")),
		"sub":         "sub/: directory, 1 entry (1 file, 0 directories)",
		"logs":        "logs/: directory, 2 entries (1 file, 1 directory)",
	} {
		res := call(t, r.FileInfo(), map[string]any{"path": path})
		if res.IsError || res.Flatten() != want {
			t.Errorf("file_info %q = %q, want %q", path, res.Flatten(), want)
		}
	}
	out := call(t, r.FileInfo(), map[string]any{}).Flatten()
	if !strings.HasPrefix(out, "./: directory, ") {
		t.Errorf("file_info on the root = %q", out)
	}
	if haveLinks(r) {
		if !strings.Contains(out, "others (links or special files)") {
			t.Errorf("file_info on the root did not count links apart: %q", out)
		}
		res := call(t, r.FileInfo(), map[string]any{"path": "link.txt"})
		if !res.IsError || !strings.Contains(res.Flatten(), "symbolic link") {
			t.Errorf("file_info on a link = %q", res.Flatten())
		}
	}
}

func TestTail(t *testing.T) {
	r, _ := setup(t) // ReadMaxLines 10
	out := call(t, r.Tail(), map[string]any{"path": "app.log", "lines": 3}).Flatten()
	if out != "28\tline 28 ERROR code=28\n29\tline 29 ERROR code=29\n30\tline 30 ERROR code=30\n(showing lines 28-30 of 30, end of file; read earlier lines with read_file offset=18 limit=10)\n" {
		t.Errorf("tail 3 = %q", out)
	}
	for _, in := range []map[string]any{{"path": "app.log"}, {"path": "app.log", "lines": 1000}} {
		out = call(t, r.Tail(), in).Flatten()
		if !strings.HasPrefix(out, "21\t") || !strings.Contains(out, "showing lines 21-30 of 30") {
			t.Errorf("tail %v not capped at 10 lines:\n%s", in, out)
		}
	}
	out = call(t, r.Tail(), map[string]any{"path": "sub/notes.txt", "lines": 5}).Flatten()
	if out != "1\tnothing here\n2\tERROR once\n(showing lines 1-2 of 2, the whole file)\n" {
		t.Errorf("tail of a short file = %q", out)
	}
	write(t, filepath.Join(r.Dir(), "empty.txt"), "")
	if out := call(t, r.Tail(), map[string]any{"path": "empty.txt"}).Flatten(); out != "(empty file)" {
		t.Errorf("tail of an empty file = %q", out)
	}
	write(t, filepath.Join(r.Dir(), "crlf.txt"), "a\r\nb\r\nc\r\n")
	if out := call(t, r.Tail(), map[string]any{"path": "crlf.txt", "lines": 2}).Flatten(); !strings.HasPrefix(out, "2\tb\n3\tc\n") {
		t.Errorf("tail of CRLF = %q", out)
	}
	for _, p := range []string{"sub", "missing"} {
		if res := call(t, r.Tail(), map[string]any{"path": p}); !res.IsError {
			t.Errorf("tail %q succeeded: %q", p, res.Flatten())
		}
	}
	if haveLinks(r) {
		if res := call(t, r.Tail(), map[string]any{"path": "link.txt"}); !res.IsError || !strings.Contains(res.Flatten(), "symbolic link") {
			t.Errorf("tail on a link = %q", res.Flatten())
		}
	}
}

// tail agrees with a plain split for every kind of line ending.
func TestTailMatchesSplit(t *testing.T) {
	r, _ := setup(t)
	for i, content := range []string{"a", "a\n", "a\nb", "a\nb\n", "\n", "\n\n", "a\n\nb\n", "a\nb\nc\nd\ne"} {
		name := fmt.Sprintf("t%d.txt", i)
		write(t, filepath.Join(r.Dir(), name), content)
		all := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		for n := 1; n <= 6; n++ {
			first := max(1, len(all)-n+1)
			var want strings.Builder
			for k := first; k <= len(all); k++ {
				fmt.Fprintf(&want, "%d\t%s\n", k, all[k-1])
			}
			out := call(t, r.Tail(), map[string]any{"path": name, "lines": n}).Flatten()
			if !strings.HasPrefix(out, want.String()+"(showing lines ") || !strings.Contains(out, fmt.Sprintf(" of %d", len(all))) {
				t.Errorf("tail %d of %q = %q, want %q", n, content, out, want.String())
			}
		}
	}
}

func TestTailLongLinesAndCharCap(t *testing.T) {
	r, _ := setup(t)
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+strings.Repeat("x", 2*1024*1024)+"\nlast\n")
	out := call(t, r.Tail(), map[string]any{"path": "big.log", "lines": 2}).Flatten()
	if !strings.HasPrefix(out, "2\txxx") || !strings.Contains(out, "(line truncated)\n3\tlast\n") || len(out) > 20000+200 {
		t.Errorf("tail over a long line:\n%.200s ... %s", out, out[max(0, len(out)-200):])
	}

	r2, err := NewRoot(r.Dir(), Limits{ReadMaxChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&b, "row %02d %s\n", i, strings.Repeat("y", 20))
	}
	write(t, filepath.Join(r.Dir(), "rows.txt"), b.String())
	out = call(t, r2.Tail(), map[string]any{"path": "rows.txt", "lines": 10}).Flatten()
	body := out[:strings.Index(out, "(showing")]
	if len(body) > 100 || !strings.HasSuffix(body, "10\trow 10 "+strings.Repeat("y", 20)+"\n") ||
		!strings.Contains(out, "the last 10 lines did not fit in 100 characters, read earlier lines with read_file offset=1 limit=7)") {
		t.Errorf("tail char cap:\n%s", out)
	}
}

func TestReadLines(t *testing.T) {
	r, _ := setup(t) // ReadMaxLines 10
	for _, c := range []struct {
		start, end  int
		first, last string
		footer      string
	}{
		{5, 8, "5\tline 5 ", "8\tline 8 ", "(showing lines 5-8)\n"},
		{28, 30, "28\t", "30\t", "(showing lines 28-30; end of file)\n"},
		{28, 40, "28\t", "30\t", "(showing lines 28-30; the file ends at line 30)\n"},
		{7, 7, "7\t", "7\t", "(showing lines 7-7)\n"},
		{1, 30, "1\t", "10\t", "(showing lines 1-10 of the requested 1-30; output is capped at 10 lines and 20000 characters, continue with start=11)\n"},
	} {
		res := call(t, r.ReadLines(), map[string]any{"path": "app.log", "start": c.start, "end": c.end})
		out := res.Flatten()
		ls := strings.Split(strings.TrimSuffix(out, c.footer), "\n")
		if res.IsError || !strings.HasSuffix(out, c.footer) || !strings.HasPrefix(out, c.first) || !strings.HasPrefix(ls[len(ls)-2], c.last) {
			t.Errorf("read_lines %d-%d =\n%s", c.start, c.end, out)
		}
	}
	if out := call(t, r.ReadLines(), map[string]any{"path": "app.log", "start": 40, "end": 45}).Flatten(); out != "(no lines at line 40; the file has 30 lines)" {
		t.Errorf("read_lines past the end = %q", out)
	}
	for _, in := range []map[string]any{
		{"path": "app.log", "start": 0, "end": 3},
		{"path": "app.log", "start": 5, "end": 4},
		{"path": "sub", "start": 1, "end": 2},
		{"path": "missing", "start": 1, "end": 2},
	} {
		if res := call(t, r.ReadLines(), in); !res.IsError {
			t.Errorf("read_lines %v succeeded: %q", in, res.Flatten())
		}
	}
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+strings.Repeat("x", 2*1024*1024)+"\nlast\n")
	out := call(t, r.ReadLines(), map[string]any{"path": "big.log", "start": 2, "end": 3}).Flatten()
	if !strings.Contains(out, "(line truncated)\n3\tlast\n") || !strings.HasSuffix(out, "end of file)\n") {
		t.Errorf("read_lines over a long line:\n%.200s", out)
	}
	if haveLinks(r) {
		if res := call(t, r.ReadLines(), map[string]any{"path": "link.txt", "start": 1, "end": 1}); !res.IsError || !strings.Contains(res.Flatten(), "symbolic link") {
			t.Errorf("read_lines on a link = %q", res.Flatten())
		}
	}
}

func TestCountMatches(t *testing.T) {
	r, _ := setup(t)
	tree(t, r)
	out := call(t, r.CountMatches(), map[string]any{"pattern": "ERROR"}).Flatten()
	want := "app.log: 30\nlogs/2024/b.log: 2\nlogs/a.log: 1\nsub/notes.txt: 1\n" +
		"total: 34 matching lines in 4 files (5 text files searched)\n(1 binary files skipped)\n"
	if out != want {
		t.Errorf("count_matches =\n%s\nwant\n%s", out, want)
	}
	out = call(t, r.CountMatches(), map[string]any{"pattern": "b2$", "path": "logs/2024/b.log"}).Flatten()
	if out != "logs/2024/b.log: 1\ntotal: 1 matching lines in 1 files (1 text files searched)\n" {
		t.Errorf("count_matches on one file = %q", out)
	}
	out = call(t, r.CountMatches(), map[string]any{"pattern": "nomatch"}).Flatten()
	if !strings.HasPrefix(out, "total: 0 matching lines in 0 files") {
		t.Errorf("count_matches with no match = %q", out)
	}
	if res := call(t, r.CountMatches(), map[string]any{"pattern": "("}); !res.IsError {
		t.Error("bad regex accepted")
	}
	if haveLinks(r) {
		symlink(t, "sub", filepath.Join(r.Dir(), "insub"))
		out = call(t, r.CountMatches(), map[string]any{"pattern": "ERROR"}).Flatten()
		if strings.Contains(out, "insub") || strings.Contains(out, "secret") || !strings.Contains(out, "total: 34 ") {
			t.Errorf("count_matches followed a link:\n%s", out)
		}
		if res := call(t, r.CountMatches(), map[string]any{"pattern": "ERROR", "path": "linkdir"}); !res.IsError {
			t.Errorf("count_matches through a link = %q", res.Flatten())
		}
	}
}

func TestCountMatchesCapsListAndLongLines(t *testing.T) {
	r, _ := setup(t)
	many := filepath.Join(r.Dir(), "many")
	if err := os.Mkdir(many, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		write(t, filepath.Join(many, fmt.Sprintf("f%03d.txt", i)), "ERROR\nERROR\n")
	}
	out := call(t, r.CountMatches(), map[string]any{"pattern": "ERROR", "path": "many"}).Flatten()
	if got := strings.Count(out, ".txt: 2\n"); got != 200 ||
		!strings.Contains(out, "(listed the first 200 of 250 files with matches; the total below covers all of them)") ||
		!strings.Contains(out, "total: 500 matching lines in 250 files") {
		t.Errorf("count_matches cap: %d listed\n%s", got, out[max(0, len(out)-400):])
	}
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+strings.Repeat("x", 2*1024*1024)+"\nafter ERROR\n")
	out = call(t, r.CountMatches(), map[string]any{"pattern": "ERROR", "path": "big.log"}).Flatten()
	if !strings.HasPrefix(out, "big.log: 1\n") || !strings.Contains(out, "searched only in their first") {
		t.Errorf("count_matches over a long line:\n%s", out)
	}
}

// New tools refuse paths outside the root and do not reveal outside content.
func TestNewToolsRefuseEscapes(t *testing.T) {
	r, outside := setup(t)
	for _, p := range []string{
		"../outside/secret.txt", "sub/../../outside/secret.txt", filepath.Join(outside, "secret.txt"), "/etc/passwd", "../outside",
	} {
		for _, ct := range []tool.CoreTool{r.FileInfo(), r.Tail(), r.ReadLines(), r.CountMatches()} {
			res := call(t, ct, map[string]any{"path": p, "pattern": "ERROR", "start": 1, "end": 5})
			if out := res.Flatten(); !res.IsError || strings.Contains(out, "ERROR secret") || strings.Contains(out, "bytes") {
				t.Errorf("%s(%q) = %q, want a refusal", ct.Name(), p, out)
			}
		}
	}
}

// Error text from the new tools names paths relative to the root, never the
// host location of the root.
func TestNewToolErrorsDoNotLeakTheRootPath(t *testing.T) {
	r, _ := setup(t)
	for _, c := range []struct {
		ct    tool.CoreTool
		input map[string]any
	}{
		{r.FileInfo(), map[string]any{"path": "missing.txt"}},
		{r.FileInfo(), map[string]any{"path": "app.log/x"}},
		{r.Tail(), map[string]any{"path": "missing.txt"}},
		{r.Tail(), map[string]any{"path": "sub"}},
		{r.ReadLines(), map[string]any{"path": "app.log/x", "start": 1, "end": 2}},
		{r.CountMatches(), map[string]any{"pattern": "x", "path": "sub/missing"}},
		{r.Glob(), map[string]any{"pattern": filepath.ToSlash(filepath.Join(r.Dir(), "*"))}},
	} {
		res := call(t, c.ct, c.input)
		if !res.IsError {
			t.Errorf("%s %v succeeded: %q", c.ct.Name(), c.input, res.Flatten())
		}
		if out := res.Flatten(); strings.Contains(out, r.Dir()) || strings.Contains(out, filepath.ToSlash(r.Dir())) {
			t.Errorf("%s %v leaks the root path: %q", c.ct.Name(), c.input, out)
		}
	}
}

// countdownCtx reports itself cancelled after a set number of Err calls, so a
// test can cancel part way through a walk or a file deterministically. It is
// passed to the tools' inner functions, which only call Err.
type countdownCtx struct {
	context.Context
	left int
}

func (c *countdownCtx) Err() error {
	if c.left <= 0 {
		return context.Canceled
	}
	c.left--
	return nil
}

func cancelAfter(n int) context.Context {
	return &countdownCtx{Context: context.Background(), left: n}
}

func TestCancellationPartWay(t *testing.T) {
	r, _ := setup(t)
	tree(t, r)
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	write(t, filepath.Join(r.Dir(), "long.txt"), b.String())
	write(t, filepath.Join(r.Dir(), "huge.txt"), strings.Repeat("z\n", 512*1024)) // 1 MiB, 16 chunks

	for _, c := range []struct {
		name string
		run  func(context.Context) tool.Result
	}{
		{"glob walk", func(ctx context.Context) tool.Result { return r.glob(ctx, "**", 0) }},
		{"grep walk", func(ctx context.Context) tool.Result { return r.grep(ctx, "nomatch", "", 0) }},
		{"grep in one file", func(ctx context.Context) tool.Result { return r.grep(ctx, "nomatch", "long.txt", 0) }},
		{"count_matches walk", func(ctx context.Context) tool.Result { return r.countMatches(ctx, "nomatch", "") }},
		{"count_matches in one file", func(ctx context.Context) tool.Result { return r.countMatches(ctx, "nomatch", "long.txt") }},
		{"read_file", func(ctx context.Context) tool.Result { return r.readFile(ctx, "long.txt", 4000, 5) }},
		{"read_lines", func(ctx context.Context) tool.Result { return r.readLines(ctx, "long.txt", 4000, 4005) }},
		{"tail", func(ctx context.Context) tool.Result { return r.tail(ctx, "huge.txt", 5) }},
		{"file_info", func(ctx context.Context) tool.Result { return r.fileInfo(ctx, "huge.txt") }},
	} {
		// One check is allowed through, so the cancellation lands inside
		// the walk or the file rather than before it starts.
		res := c.run(cancelAfter(1))
		if !res.IsError || !strings.Contains(res.Flatten(), "canceled") {
			t.Errorf("%s ignored cancellation: %.200q", c.name, res.Flatten())
		}
	}
}

// A context cancelled before the call stops every tool that loops.
func TestCancelledContext(t *testing.T) {
	r, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input := map[string]any{"path": "app.log", "pattern": "ERROR", "start": 1, "end": 3}
	for _, ct := range allTools(t, r) {
		if ct.Name() == "list_dir" {
			continue // one capped directory read, no loop to cancel
		}
		in := input
		if ct.Name() == "glob" {
			in = map[string]any{"pattern": "**"}
		}
		raw, _ := json.Marshal(in)
		res, err := ct.Call(ctx, raw, &tool.ToolContext{})
		if err == nil && !res.IsError {
			t.Errorf("%s ran with a cancelled context: %.200q", ct.Name(), res.Flatten())
		}
	}
}

// Output and descriptions of the default tools never point the model at a
// tool outside the default set, which may be absent.
func TestDefaultToolsDoNotMentionOptionalTools(t *testing.T) {
	r, _ := setup(t)
	tree(t, r)
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+strings.Repeat("x", 2*1024*1024)+"\nlast\n")
	defaults, err := Select(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	var optional []string
	for _, n := range Names() {
		if !slices.Contains(DefaultNames(), n) {
			optional = append(optional, n)
		}
	}
	inputs := []map[string]any{
		{"path": "app.log", "pattern": "ERROR"}, {"path": "app.log", "lines": 3}, {"path": "app.log", "offset": 5},
		{"path": "big.log", "lines": 3}, {"path": "sub"}, {"path": "missing"}, {"path": "../x"},
		{"pattern": "**"}, {"pattern": "."}, {"pattern": "["}, {"pattern": "("}, {"path": "sub", "pattern": "ERROR"},
	}
	for _, ct := range defaults {
		texts := []string{ct.Description()}
		for _, in := range inputs {
			raw, _ := json.Marshal(in)
			res, err := ct.Call(context.Background(), raw, &tool.ToolContext{})
			if err == nil {
				texts = append(texts, res.Flatten())
			}
		}
		for _, s := range texts {
			for _, opt := range optional {
				if strings.Contains(s, opt) {
					t.Errorf("%s mentions %s, which may be absent: %.300q", ct.Name(), opt, s)
				}
			}
		}
	}
}
