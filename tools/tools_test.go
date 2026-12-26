package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"
)

func setup(t *testing.T) (*Root, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside, filepath.Join(root, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, fmt.Sprintf("line %d ERROR code=%d", i, i))
	}
	write(t, filepath.Join(root, "app.log"), strings.Join(lines, "\n")+"\n")
	write(t, filepath.Join(root, "sub", "notes.txt"), "nothing here\nERROR once\n")
	write(t, filepath.Join(outside, "secret.txt"), "ERROR secret\n")
	symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.txt"))
	symlink(t, outside, filepath.Join(root, "linkdir"))
	r, err := NewRoot(root, Limits{ReadMaxLines: 10, GrepMaxResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	// Registered after TempDir, so it runs first: Windows cannot remove a
	// directory while the root still holds a handle on it.
	t.Cleanup(func() { r.Close() })
	return r, outside
}

// symlink creates a link. Creating one on Windows needs a privilege (or
// Developer Mode), so there a failure is logged and the link is left out;
// tests that need links check haveLinks.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("symlinks unavailable: %v", err)
			return
		}
		t.Fatal(err)
	}
}

// haveLinks reports whether setup managed to create its symlinks.
func haveLinks(r *Root) bool {
	_, err := os.Lstat(filepath.Join(r.Dir(), "link.txt"))
	return err == nil
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, ct tool.CoreTool, input any) tool.Result {
	t.Helper()
	raw, _ := json.Marshal(input)
	if err := tool.ValidateInput(ct.InputSchema(), raw); err != nil {
		t.Fatalf("%s: input rejected by schema: %v", ct.Name(), err)
	}
	res, err := ct.Call(context.Background(), raw, &tool.ToolContext{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestResolveRefusesEscapes(t *testing.T) {
	r, outside := setup(t)
	for _, p := range []string{
		"../outside/secret.txt",
		"sub/../../outside/secret.txt",
		filepath.Join(outside, "secret.txt"),
		"/etc/passwd",
		"link.txt",
		"linkdir/secret.txt",
	} {
		if strings.HasPrefix(p, "link") && !haveLinks(r) {
			continue
		}
		if _, err := r.Resolve(p); !errors.Is(err, ErrEscape) {
			t.Errorf("Resolve(%q) = %v, want ErrEscape", p, err)
		}
	}
	for _, p := range []string{"", ".", "app.log", "sub/notes.txt", "sub/../app.log", filepath.Join(r.Dir(), "app.log")} {
		if _, err := r.Resolve(p); err != nil {
			t.Errorf("Resolve(%q) = %v, want ok", p, err)
		}
	}
	for _, ct := range r.Tools() {
		res := call(t, ct, map[string]any{"path": "../outside/secret.txt", "pattern": "ERROR"})
		if !res.IsError || strings.Contains(res.Flatten(), "secret") {
			t.Errorf("%s did not refuse an escaping path: %q", ct.Name(), res.Flatten())
		}
	}
}

func TestReadFilePages(t *testing.T) {
	r, _ := setup(t)
	res := call(t, r.ReadFile(), map[string]any{"path": "app.log", "offset": 5, "limit": 100})
	out := res.Flatten()
	if res.IsError || !strings.HasPrefix(out, "5\tline 5 ") || !strings.Contains(out, "14\tline 14 ") || strings.Contains(out, "15\tline 15") {
		t.Fatalf("paging/cap wrong:\n%s", out)
	}
	if !strings.Contains(out, "continue with offset=15") {
		t.Fatalf("missing continuation hint:\n%s", out)
	}
	tail := call(t, r.ReadFile(), map[string]any{"path": "app.log", "offset": 28}).Flatten()
	if !strings.Contains(tail, "30\tline 30") || !strings.Contains(tail, "end of file") {
		t.Fatalf("tail wrong:\n%s", tail)
	}
	if res := call(t, r.ReadFile(), map[string]any{"path": "sub"}); !res.IsError {
		t.Fatal("reading a directory should fail")
	}
}

func TestGrepCapsResults(t *testing.T) {
	r, _ := setup(t)
	out := call(t, r.Grep(), map[string]any{"pattern": "ERROR"}).Flatten()
	if got := strings.Count(out, ": line ") + strings.Count(out, ": ERROR"); got != 5 {
		t.Fatalf("got %d matches, want 5 (cap):\n%s", got, out)
	}
	if !strings.Contains(out, "stopped at 5 matches") {
		t.Fatalf("cap not reported:\n%s", out)
	}
	if strings.Contains(out, "secret") {
		t.Fatal("grep followed a symlink out of the root")
	}
	sub := call(t, r.Grep(), map[string]any{"pattern": "ERROR", "path": "sub"}).Flatten()
	if !strings.Contains(sub, "sub/notes.txt:2: ERROR once") {
		t.Fatalf("scoped grep wrong:\n%s", sub)
	}
	if res := call(t, r.Grep(), map[string]any{"pattern": "("}); !res.IsError {
		t.Fatal("bad regex accepted")
	}
}

func TestListDir(t *testing.T) {
	r, _ := setup(t)
	out := call(t, r.ListDir(), map[string]any{}).Flatten()
	for _, want := range []string{"./\n", "app.log\tfile", "sub/\tdir", "link.txt\tsymlink"} {
		if want == "link.txt\tsymlink" && !haveLinks(r) {
			continue
		}
		if !strings.Contains(out, want) {
			t.Fatalf("listing lacks %q:\n%s", want, out)
		}
	}
}

func TestToolsAreReadOnly(t *testing.T) {
	r, _ := setup(t)
	for _, ct := range r.Tools() {
		if !ct.IsReadOnly(nil) {
			t.Errorf("%s is not read-only", ct.Name())
		}
	}
}

func TestVeryLongLineDoesNotHideLaterLines(t *testing.T) {
	r, _ := setup(t)
	long := strings.Repeat("x", 2*1024*1024)
	write(t, filepath.Join(r.Dir(), "big.log"), "first\n"+long+"\nafter the long line ERROR found\n")

	out := call(t, r.Grep(), map[string]any{"pattern": "ERROR found", "path": "big.log"}).Flatten()
	if !strings.Contains(out, "big.log:3: after the long line ERROR found") {
		t.Fatalf("grep missed the match after a long line:\n%s", out)
	}
	if !strings.Contains(out, "searched only in their first") {
		t.Fatalf("grep did not report the cut line:\n%s", out)
	}

	res := call(t, r.ReadFile(), map[string]any{"path": "big.log"})
	out = res.Flatten()
	if res.IsError || !strings.Contains(out, "1\tfirst") || !strings.Contains(out, "(line truncated)") {
		t.Fatalf("read_file failed on a long line:\n%.500s", out)
	}
	// The long line is cut to fit the output cap, so line 3 follows it.
	out = call(t, r.ReadFile(), map[string]any{"path": "big.log", "offset": 3}).Flatten()
	if !strings.Contains(out, "3\tafter the long line ERROR found") || !strings.Contains(out, "end of file") {
		t.Fatalf("read_file lost the line after a long line:\n%.500s", out)
	}
}

func TestReadLine(t *testing.T) {
	br := bufio.NewReaderSize(strings.NewReader("abc\r\nabcd\nabcdef\nlast"), 16)
	for _, want := range []struct {
		line string
		cut  bool
	}{{"abc", false}, {"abcd", false}, {"abcd", true}, {"last", false}} {
		got, cut, err := readLine(br, 4)
		if err != nil || got != want.line || cut != want.cut {
			t.Fatalf("readLine = %q %v %v, want %q %v", got, cut, err, want.line, want.cut)
		}
	}
	if _, _, err := readLine(br, 4); err != io.EOF {
		t.Fatalf("want io.EOF at end, got %v", err)
	}
}

func TestResolveReturnsRootRelativeSlashPaths(t *testing.T) {
	r, _ := setup(t)
	for in, want := range map[string]string{
		"":                ".",
		".":               ".",
		"sub/":            "sub",
		"sub/./notes.txt": "sub/notes.txt",
		"sub/../app.log":  "app.log",
		r.Dir():           ".",
		filepath.Join(r.Dir(), "sub", "notes.txt"): "sub/notes.txt",
	} {
		if got, err := r.Resolve(in); err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
}

// Symlinks inside the root are refused even when they point inside it, at the
// final component and at any directory on the way, and grep's walk does not
// follow them.
func TestSymlinksInsideTheRootAreRefused(t *testing.T) {
	r, _ := setup(t)
	if !haveLinks(r) {
		t.Skip("symlinks unavailable on this system")
	}
	symlink(t, "app.log", filepath.Join(r.Dir(), "inlink.log"))
	symlink(t, "sub", filepath.Join(r.Dir(), "insub"))
	for _, p := range []string{"inlink.log", "insub", "insub/notes.txt", "link.txt", "linkdir/secret.txt"} {
		_, err := r.Resolve(p)
		if !errors.Is(err, ErrSymlink) || !errors.Is(err, ErrEscape) {
			t.Errorf("Resolve(%q) = %v, want ErrSymlink", p, err)
		}
	}
	if res := call(t, r.ReadFile(), map[string]any{"path": "inlink.log"}); !res.IsError || !strings.Contains(res.Flatten(), "symbolic link") {
		t.Errorf("read_file through an in-root link = %q", res.Flatten())
	}
	if res := call(t, r.ListDir(), map[string]any{"path": "insub"}); !res.IsError {
		t.Errorf("list_dir through an in-root link = %q", res.Flatten())
	}
	if res := call(t, r.Grep(), map[string]any{"pattern": "ERROR", "path": "insub"}); !res.IsError {
		t.Errorf("grep through an in-root link = %q", res.Flatten())
	}
	out := call(t, r.Grep(), map[string]any{"pattern": "ERROR once", "max_results": 5}).Flatten()
	if strings.Contains(out, "insub/") || strings.Contains(out, "inlink") || !strings.Contains(out, "sub/notes.txt:2:") {
		t.Errorf("grep walk followed an in-root link:\n%s", out)
	}
}

// A symlink naming the root directory itself is resolved and allowed.
func TestSymlinkedRootIsAllowed(t *testing.T) {
	r, _ := setup(t)
	if !haveLinks(r) {
		t.Skip("symlinks unavailable on this system")
	}
	alias := filepath.Join(t.TempDir(), "alias")
	symlink(t, r.Dir(), alias)
	r2, err := NewRoot(alias, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if res := call(t, r2.ReadFile(), map[string]any{"path": "sub/notes.txt"}); res.IsError || !strings.Contains(res.Flatten(), "2\tERROR once") {
		t.Fatalf("read through a symlinked root = %q", res.Flatten())
	}
}

// Error text shown to the model names paths relative to the root, never the
// host location of the root.
func TestErrorsDoNotLeakTheRootPath(t *testing.T) {
	r, _ := setup(t)
	cases := []struct {
		ct    tool.CoreTool
		input map[string]any
	}{
		{r.ReadFile(), map[string]any{"path": "missing.txt"}},
		{r.ReadFile(), map[string]any{"path": "app.log/x"}},
		{r.ReadFile(), map[string]any{"path": "sub"}},
		{r.ListDir(), map[string]any{"path": "app.log"}},
		{r.ListDir(), map[string]any{"path": "sub/missing"}},
		{r.Grep(), map[string]any{"pattern": "x", "path": "app.log/x"}},
	}
	for _, c := range cases {
		res := call(t, c.ct, c.input)
		if !res.IsError {
			t.Errorf("%s %v succeeded: %q", c.ct.Name(), c.input, res.Flatten())
		}
		if out := res.Flatten(); strings.Contains(out, r.Dir()) || strings.Contains(out, filepath.ToSlash(r.Dir())) {
			t.Errorf("%s %v leaks the root path: %q", c.ct.Name(), c.input, out)
		}
	}
	if got := r.errText(&os.PathError{Op: "read", Path: filepath.Join(r.Dir(), "sub", "notes.txt"), Err: errors.New("boom")}); got != "read sub/notes.txt: boom" {
		t.Errorf("errText = %q", got)
	}
}

// Files with Windows line endings are read and searched without the CR.
func TestCRLFFiles(t *testing.T) {
	r, _ := setup(t)
	write(t, filepath.Join(r.Dir(), "crlf.txt"), "first\r\nERROR at end\r\nlast\r\n")
	out := call(t, r.ReadFile(), map[string]any{"path": "crlf.txt"}).Flatten()
	if strings.Contains(out, "\r") || !strings.Contains(out, "2\tERROR at end\n3\tlast\n") {
		t.Fatalf("read_file on CRLF = %q", out)
	}
	out = call(t, r.Grep(), map[string]any{"pattern": "end$", "path": "crlf.txt"}).Flatten()
	if out != "crlf.txt:2: ERROR at end\n" {
		t.Fatalf("grep on CRLF = %q", out)
	}
}

func TestClosedRootRefusesCalls(t *testing.T) {
	r, _ := setup(t)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ct := range r.Tools() {
		if res := call(t, ct, map[string]any{"path": "app.log", "pattern": "ERROR"}); !res.IsError {
			t.Errorf("%s worked after Close: %q", ct.Name(), res.Flatten())
		}
	}
}

// Sub is a Root of its own for a folder inside another: nothing outside
// that folder opens, not even what the outer one could read.
func TestSubRoot(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a", "b", "in.txt"), []byte("in"), 0o644)
	os.WriteFile(filepath.Join(dir, "out.txt"), []byte("out"), 0o644)
	os.Symlink("../../out.txt", filepath.Join(dir, "a", "b", "link"))
	os.Symlink("a", filepath.Join(dir, "alias"))
	r, err := NewRoot(dir, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sub, err := r.Sub("a/b")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if sub.Dir() != filepath.Join(r.Dir(), "a", "b") {
		t.Errorf("dir %s", sub.Dir())
	}
	if got, err := sub.Resolve("in.txt"); err != nil || got != "in.txt" {
		t.Errorf("inside: %q %v", got, err)
	}
	for _, p := range []string{"../../out.txt", "link", filepath.Join(dir, "out.txt")} {
		if got, err := sub.Resolve(p); err == nil {
			t.Errorf("%s resolved to %q", p, got)
		}
	}
	for _, p := range []string{"..", "nope", "out.txt", "alias"} {
		if x, err := r.Sub(p); err == nil {
			t.Errorf("Sub(%q) = %s", p, x.Dir())
			x.Close()
		}
	}
}
