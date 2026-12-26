//go:build unix

package tools

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/norma/tool"
)

// withTimeout runs f and fails the test if it does not return in time, so a
// tool that blocks on a FIFO fails instead of hanging the test binary.
func withTimeout(t *testing.T, name string, f func() tool.Result) tool.Result {
	t.Helper()
	done := make(chan tool.Result, 1)
	go func() { done <- f() }()
	select {
	case res := <-done:
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("%s blocked on a FIFO", name)
		return tool.Result{}
	}
}

func TestNonRegularFilesAreRefused(t *testing.T) {
	r, _ := setup(t)
	if err := syscall.Mkfifo(filepath.Join(r.Dir(), "sub", "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := withTimeout(t, "read_file", func() tool.Result {
		return call(t, r.ReadFile(), map[string]any{"path": "sub/pipe"})
	})
	if !res.IsError || !strings.Contains(res.Flatten(), "not a regular file") {
		t.Fatalf("read_file on a FIFO = %q", res.Flatten())
	}
	res = withTimeout(t, "grep on the FIFO", func() tool.Result {
		return call(t, r.Grep(), map[string]any{"pattern": "x", "path": "sub/pipe"})
	})
	if !res.IsError || !strings.Contains(res.Flatten(), "not a regular file") {
		t.Fatalf("grep on a FIFO = %q", res.Flatten())
	}
	res = withTimeout(t, "grep over a directory with a FIFO", func() tool.Result {
		return call(t, r.Grep(), map[string]any{"pattern": "ERROR", "path": "sub"})
	})
	if res.IsError || !strings.Contains(res.Flatten(), "sub/notes.txt:2: ERROR once") {
		t.Fatalf("grep walk with a FIFO = %q", res.Flatten())
	}
}

// The new tools never block on or read a FIFO: file_info describes it from
// its metadata, tail and read_lines refuse it, and walks skip it.
func TestNewToolsAndFIFOs(t *testing.T) {
	r, _ := setup(t)
	if err := syscall.Mkfifo(filepath.Join(r.Dir(), "sub", "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := withTimeout(t, "file_info", func() tool.Result {
		return call(t, r.FileInfo(), map[string]any{"path": "sub/pipe"})
	})
	if res.IsError || res.Flatten() != "sub/pipe: named pipe (FIFO), not readable by these tools" {
		t.Errorf("file_info on a FIFO = %q", res.Flatten())
	}
	res = withTimeout(t, "file_info on its directory", func() tool.Result {
		return call(t, r.FileInfo(), map[string]any{"path": "sub"})
	})
	if res.Flatten() != "sub/: directory, 2 entries (1 file, 0 directories, 1 other (a link or special file))" {
		t.Errorf("file_info on a directory with a FIFO = %q", res.Flatten())
	}
	for _, c := range []struct {
		ct    tool.CoreTool
		input map[string]any
	}{
		{r.Tail(), map[string]any{"path": "sub/pipe"}},
		{r.ReadLines(), map[string]any{"path": "sub/pipe", "start": 1, "end": 2}},
		{r.CountMatches(), map[string]any{"pattern": "x", "path": "sub/pipe"}},
	} {
		res := withTimeout(t, c.ct.Name(), func() tool.Result { return call(t, c.ct, c.input) })
		if !res.IsError || !strings.Contains(res.Flatten(), "not a regular file") {
			t.Errorf("%s on a FIFO = %q", c.ct.Name(), res.Flatten())
		}
	}
	res = withTimeout(t, "glob over a directory with a FIFO", func() tool.Result {
		return call(t, r.Glob(), map[string]any{"pattern": "sub/*"})
	})
	if res.IsError || res.Flatten() != "sub/notes.txt" {
		t.Errorf("glob with a FIFO = %q", res.Flatten())
	}
	res = withTimeout(t, "count_matches over a directory with a FIFO", func() tool.Result {
		return call(t, r.CountMatches(), map[string]any{"pattern": "ERROR", "path": "sub"})
	})
	if res.IsError || !strings.HasPrefix(res.Flatten(), "sub/notes.txt: 1\n") {
		t.Errorf("count_matches with a FIFO = %q", res.Flatten())
	}
}

// A directory swapped for a FIFO between the check and the open is refused
// at once, not opened (a blocking open would wait for a writer forever).
func TestOpenDirRefusesASwappedInFIFO(t *testing.T) {
	r, _ := setup(t)
	dir := filepath.Join(r.Dir(), "swap")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(dir, 0o644); err != nil {
		t.Fatal(err)
	}
	res := withTimeout(t, "openDir", func() tool.Result {
		f, err := r.openDir("swap", st)
		if err == nil {
			f.Close()
			return tool.Text("opened")
		}
		return tool.Errorf(err.Error())
	})
	if !res.IsError {
		t.Fatalf("openDir opened a FIFO swapped in for a directory")
	}
}
