// Package tools provides read-only tools rooted at a directory: a paged file
// reader, tail, a capped grep, glob, file_info, a directory listing and,
// outside the default set, read_lines and count_matches. Every path is
// resolved inside the root through os.Root, and any path that escapes it (by
// "..", an absolute path or a symlink) is refused; symlinks inside the root are
// not followed either. The default set deliberately has no counting or
// aggregate tool: tasks that need totals must be worked out by reading, which
// is what fills the context and makes context policies matter. count_matches
// exists for experiments that want that shortcut and must be asked for by name
// (see select.go).
package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
)

// Limits caps what one tool call can return.
type Limits struct {
	ReadMaxLines   int // lines per read_file, read_lines or tail call (default 200)
	ReadMaxChars   int // characters per read_file, read_lines or tail call (default 20000)
	GrepMaxResults int // matches per grep call (default 50)
	ListMaxEntries int // entries per list_dir call (default 500)
	GlobMaxResults int // paths per glob call (default 200)
	CountMaxFiles  int // files listed per count_matches call (default 200)
}

func (l Limits) withDefaults() Limits {
	if l.ReadMaxLines <= 0 {
		l.ReadMaxLines = 200
	}
	if l.ReadMaxChars <= 0 {
		l.ReadMaxChars = 20000
	}
	if l.GrepMaxResults <= 0 {
		l.GrepMaxResults = 50
	}
	if l.ListMaxEntries <= 0 {
		l.ListMaxEntries = 500
	}
	if l.GlobMaxResults <= 0 {
		l.GlobMaxResults = 200
	}
	if l.CountMaxFiles <= 0 {
		l.CountMaxFiles = 200
	}
	return l
}

// Root is a directory the tools may read. Files are opened through an
// os.Root, so the operating system refuses anything outside the directory.
// Symbolic links inside the tree are refused as well, even when they point
// inside it. Close releases the directory handle.
type Root struct {
	dir    string   // absolute, symlinks resolved; not shown to the model
	fsys   *os.Root // all file access goes through this
	limits Limits
}

// NewRoot returns a Root for dir, which must exist and be a directory. A
// symlink naming the directory itself is resolved and allowed.
//
// The directory is resolved by capability.ResolveFolder, the same function
// that resolves a run's scope folder, so a root and a scope given the same
// path always compare equal.
func NewRoot(dir string, limits Limits) (*Root, error) {
	real, err := capability.ResolveFolder(dir)
	if err != nil {
		if errors.Is(err, capability.ErrNotFolder) {
			return nil, fmt.Errorf("tools: root %s is not a directory", dir)
		}
		return nil, err
	}
	fsys, err := os.OpenRoot(real)
	if err != nil {
		return nil, err
	}
	return &Root{dir: real, fsys: fsys, limits: limits.withDefaults()}, nil
}

// Sub returns a Root for the folder rel inside r, opened through r: it can
// be no wider than r whatever happens to the tree meanwhile. It has its own
// handle to close.
func (r *Root) Sub(rel string) (*Root, error) {
	clean, fi, err := r.resolve(rel)
	if err != nil {
		return nil, fmt.Errorf("tools: folder %q: %w", rel, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("tools: %q is not a folder", rel)
	}
	fsys, err := r.fsys.OpenRoot(filepath.FromSlash(clean))
	if err != nil {
		return nil, fmt.Errorf("tools: folder %q: %s", rel, r.errText(err))
	}
	return &Root{dir: filepath.Join(r.dir, filepath.FromSlash(clean)), fsys: fsys, limits: r.limits}, nil
}

// Dir returns the resolved root directory.
func (r *Root) Dir() string { return r.dir }

// Close releases the root directory. The tools fail after Close.
func (r *Root) Close() error { return r.fsys.Close() }

// ErrEscape is returned for a path outside the root.
var ErrEscape = errors.New("path is outside the allowed root")

// ErrSymlink is returned for a path that goes through a symbolic link (on
// Windows also a junction or other reparse point). errors.Is(err, ErrEscape)
// holds for it too, since a link is refused as a possible way out.
var ErrSymlink error = symlinkError{}

type symlinkError struct{}

func (symlinkError) Error() string        { return "path goes through a symbolic link, which is not followed" }
func (symlinkError) Is(target error) bool { return target == ErrEscape }

var errNotRegular = errors.New("not a regular file")

// errNoSuch and errNotDir are wrapped by resolve for a path that does not
// exist, or that goes through something other than a directory.
var (
	errNoSuch = errors.New("no such file or directory")
	errNotDir = errors.New("not a directory")
)

// Resolve maps a user-supplied path to a clean, slash-separated path relative
// to the root ("." for the root itself). A relative path is taken relative to
// the root, with "/" as the separator on every platform (Windows also accepts
// a backslash); an absolute path is accepted only if it already lies inside the root.
// The path must exist and no component of it may be a symbolic link.
func (r *Root) Resolve(p string) (string, error) {
	rel, _, err := r.resolve(p)
	return rel, err
}

// resolve is Resolve that also returns the Lstat result of the final
// component.
func (r *Root) resolve(p string) (string, fs.FileInfo, error) {
	rel, err := r.local(p)
	if err != nil {
		return "", nil, err
	}
	if rel == "." {
		fi, err := r.fsys.Stat(".")
		return rel, fi, err
	}
	// Check every component with Lstat, so a link anywhere on the way is
	// refused rather than followed. os.Root still confines the open that
	// follows, so a link swapped in after this check cannot reach outside.
	parts := strings.Split(rel, "/")
	var fi fs.FileInfo
	for i := range parts {
		cur := strings.Join(parts[:i+1], "/")
		fi, err = r.fsys.Lstat(filepath.FromSlash(cur))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", nil, fmt.Errorf("%w: %s", errNoSuch, p)
			}
			return "", nil, err
		}
		if fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return "", nil, fmt.Errorf("%w: %s", ErrSymlink, cur)
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return "", nil, fmt.Errorf("%w: %s", errNotDir, cur)
		}
	}
	return rel, fi, nil
}

// local turns p into a clean root-relative path with forward slashes, or
// refuses it. filepath.IsLocal rejects "..", absolute paths and, on Windows,
// drive-relative ("C:x"), rooted (a leading backslash) and UNC forms and reserved device
// names such as NUL; os.Root refuses those names as well.
func (r *Root) local(p string) (string, error) {
	if p == "" {
		p = "."
	}
	native := filepath.FromSlash(p)
	if filepath.IsAbs(native) {
		rel, err := filepath.Rel(r.dir, filepath.Clean(native))
		if err != nil {
			return "", ErrEscape
		}
		native = rel
	}
	if !filepath.IsLocal(native) {
		return "", ErrEscape
	}
	return filepath.ToSlash(filepath.Clean(native)), nil
}

// errText renders err for the model. A path in an operating-system error is
// shown relative to the root, so the host location of the root is not leaked.
func (r *Root) errText(err error) string {
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		return err.Error()
	}
	name := pe.Path
	if filepath.IsAbs(name) {
		if rel, e := filepath.Rel(r.dir, name); e == nil && filepath.IsLocal(rel) {
			name = rel
		} else {
			name = filepath.Base(name)
		}
	}
	return pe.Op + " " + filepath.ToSlash(name) + ": " + pe.Err.Error()
}

// Tools returns the original three tools (read_file, grep, list_dir) bound to
// r, resolved through the registry like Select's. Use Select for any other
// set, including the current default.
func (r *Root) Tools() []tool.CoreTool {
	ts, err := Select(r, []string{"read_file", "grep", "list_dir"})
	if err != nil {
		panic(err) // registered in this package's init; cannot fail
	}
	return ts
}

func readOnly(json.RawMessage) bool { return true }

func allow(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

// ReadFile is a paged reader: offset is a 1-based line number, limit a line
// count, both capped.
func (r *Root) ReadFile() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "read_file",
		Description: fmt.Sprintf("Read part of a text file. Returns numbered lines. offset is the 1-based first line "+
			"(default 1), limit the number of lines (default and maximum %d). Output is also capped at %d characters. "+
			"Paths are relative to the working root.", r.limits.ReadMaxLines, r.limits.ReadMaxChars),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "File path relative to the root"},
				"offset": map[string]any{"type": "integer", "description": "1-based first line"},
				"limit":  map[string]any{"type": "integer", "description": "Number of lines"},
			},
			"required": []string{"path"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			return r.readFile(ctx, in.Path, in.Offset, in.Limit), nil
		},
	})
}

func (r *Root) readFile(ctx context.Context, path string, offset, limit int) tool.Result {
	if offset < 1 {
		offset = 1
	}
	if limit <= 0 || limit > r.limits.ReadMaxLines {
		limit = r.limits.ReadMaxLines
	}
	sp, res := r.readSpan(ctx, "read_file", path, offset, limit)
	if res != nil {
		return *res
	}
	if sp.first == 0 {
		return tool.Text(fmt.Sprintf("(no lines at offset %d; the file has %d lines)", offset, sp.seen))
	}
	if !sp.eof {
		fmt.Fprintf(&sp.text, "(showing lines %d-%d; more lines follow, continue with offset=%d)\n", sp.first, sp.last, sp.last+1)
	} else {
		fmt.Fprintf(&sp.text, "(showing lines %d-%d; end of file)\n", sp.first, sp.last)
	}
	return tool.Text(sp.text.String())
}

// span is a run of numbered lines read by readSpan.
type span struct {
	text        strings.Builder // "N\ttext\n" per line
	first, last int             // line numbers shown; 0 when none
	seen        int             // lines read, which is every line when eof
	eof         bool            // the end of the file was reached
}

// cancelEvery is how many lines a line loop reads between checks of its
// context, so a huge file cannot hold a cancelled call.
const cancelEvery = 1024

// readSpan resolves path and reads up to count lines from line from on,
// numbered, within the character cap. name prefixes error text. A non-nil
// result is an error to return as is.
func (r *Root) readSpan(ctx context.Context, name, path string, from, count int) (*span, *tool.Result) {
	fail := func(s string) (*span, *tool.Result) {
		res := tool.Errorf(name + ": " + s)
		return nil, &res
	}
	rel, st, err := r.resolve(path)
	if err != nil {
		return fail(r.errText(err))
	}
	if st.IsDir() {
		return fail(path + " is a directory; use list_dir")
	}
	f, err := r.openRegular(rel, st)
	if err != nil {
		return fail(path + ": " + r.errText(err))
	}
	defer f.Close()
	// A line longer than half the output cap is cut for display, so even a
	// file of one huge line can be read and later lines keep their numbers.
	maxLine := r.limits.ReadMaxChars / 2
	br := bufio.NewReaderSize(f, 64*1024)
	sp := &span{}
	for {
		if sp.seen%cancelEvery == 0 && ctx.Err() != nil {
			return fail(ctx.Err().Error())
		}
		text, cut, err := readLine(br, maxLine)
		if err == io.EOF {
			sp.eof = true
			break
		}
		if err != nil {
			return fail(r.errText(err))
		}
		sp.seen++
		if sp.seen < from {
			continue
		}
		if sp.seen >= from+count {
			break
		}
		next := fmt.Sprintf("%d\t%s\n", sp.seen, displayLine(text, cut))
		if sp.text.Len()+len(next) > r.limits.ReadMaxChars {
			if sp.first == 0 {
				return fail(fmt.Sprintf("line %d does not fit in the %d-character output cap", sp.seen, r.limits.ReadMaxChars))
			}
			break
		}
		if sp.first == 0 {
			sp.first = sp.seen
		}
		sp.last = sp.seen
		sp.text.WriteString(next)
	}
	return sp, nil
}

// Grep searches files under a path for a regular expression, returning at most
// the configured number of matches.
func (r *Root) Grep() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "grep",
		Description: fmt.Sprintf("Search files for a regular expression (Go RE2 syntax). Returns matching lines as "+
			"path:line: text. path may be a file or a directory (default the root). At most max_results matches are "+
			"returned (default and maximum %d); if the cap is hit, narrow the pattern or path.", r.limits.GrepMaxResults),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "Regular expression"},
				"path":        map[string]any{"type": "string", "description": "File or directory relative to the root"},
				"max_results": map[string]any{"type": "integer", "description": "Maximum matches to return"},
			},
			"required": []string{"pattern"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Pattern    string `json:"pattern"`
				Path       string `json:"path"`
				MaxResults int    `json:"max_results"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			return r.grep(ctx, in.Pattern, in.Path, in.MaxResults), nil
		},
	})
}

const maxLineChars = 300

var errCapped = errors.New("capped")

func (r *Root) grep(ctx context.Context, pattern, path string, max int) tool.Result {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return tool.Errorf("grep: bad pattern: " + err.Error())
	}
	start, st, err := r.resolve(path)
	if err != nil {
		return tool.Errorf("grep: " + r.errText(err))
	}
	if max <= 0 || max > r.limits.GrepMaxResults {
		max = r.limits.GrepMaxResults
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return tool.Errorf("grep: " + path + " is not a regular file or a directory")
	}
	var sb strings.Builder
	n := 0
	var long int
	// The walk goes through the root with slash paths. It descends only into
	// plain directories and visits only regular files; links and special files
	// are skipped, and .git below the start is not entered.
	ws, walkErr := r.walk(ctx, start, st, func(p string, fi fs.FileInfo) error {
		if fi.IsDir() {
			return nil
		}
		sc, err := r.scanFile(ctx, p, fi, func(line int, text string) error {
			if !re.MatchString(text) {
				return nil
			}
			if n >= max {
				return errCapped
			}
			fmt.Fprintf(&sb, "%s:%d: %s\n", p, line, clipText(text, maxLineChars))
			n++
			return nil
		})
		long += sc.long
		return err
	})
	if walkErr != nil && !errors.Is(walkErr, errCapped) {
		return tool.Errorf("grep: " + walkErr.Error())
	}
	if long > 0 {
		fmt.Fprintf(&sb, "(%d lines longer than %d bytes were searched only in their first %d bytes)\n", long, grepMaxLineBytes, grepMaxLineBytes)
	}
	ws.note(&sb)
	if n == 0 {
		return tool.Text(strings.TrimRight("(no matches)\n"+sb.String(), "\n"))
	}
	if errors.Is(walkErr, errCapped) {
		fmt.Fprintf(&sb, "(stopped at %d matches; there may be more, narrow the pattern or path)\n", max)
	}
	return tool.Text(sb.String())
}

// grepMaxLineBytes is how much of one line grep matches against; the rest of
// a longer line is skipped so the following lines are still searched.
const grepMaxLineBytes = 1024 * 1024

// binarySniff is how many leading bytes are checked for a NUL byte to decide
// that a file is binary.
const binarySniff = 8000

// scanResult describes one scanFile call.
type scanResult struct {
	skipped bool // not read: unreadable, not a regular file, or vanished
	binary  bool // not read: a NUL byte in the first binarySniff bytes
	long    int  // lines cut at grepMaxLineBytes
}

// scanFile calls fn for each line of the regular file at the root-relative
// slash path p, given fi, its Lstat result, with at most grepMaxLineBytes of
// each line. Binary and unreadable files are reported, not read. A read
// error part way ends the scan quietly, keeping what was found. The error is
// fn's or the context's.
func (r *Root) scanFile(ctx context.Context, p string, fi fs.FileInfo, fn func(line int, text string) error) (scanResult, error) {
	var sc scanResult
	f, err := r.openRegular(p, fi)
	if err != nil {
		sc.skipped = true
		return sc, nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	if head, _ := br.Peek(binarySniff); bytes.IndexByte(head, 0) >= 0 {
		sc.binary = true
		return sc, nil
	}
	for line := 1; ; line++ {
		if line%cancelEvery == 0 && ctx.Err() != nil {
			return sc, ctx.Err()
		}
		text, cut, err := readLine(br, grepMaxLineBytes)
		if err != nil {
			return sc, nil
		}
		if cut {
			sc.long++
		}
		if err := fn(line, text); err != nil {
			return sc, err
		}
	}
}

// openRegular opens the root-relative slash path rel for reading, given st,
// its Lstat result, only if it is a regular file. The open goes through
// os.Root, so it cannot leave the root. On Unix it is non-blocking (see
// openFlags), so a FIFO swapped in after the check cannot hang the caller.
// The opened file must be the very file that was checked, so a swap to a link
// or anything else between check and open is refused.
func (r *Root) openRegular(rel string, st fs.FileInfo) (*os.File, error) {
	if !st.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := r.fsys.OpenFile(filepath.FromSlash(rel), openFlags, 0)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !got.Mode().IsRegular() {
		f.Close()
		return nil, errNotRegular
	}
	if !os.SameFile(st, got) {
		f.Close()
		return nil, errors.New("file changed while it was being opened")
	}
	return f, nil
}

// readLine reads one line from br without its line ending, keeping at most max
// bytes of it; cut reports that the line was longer. The rest of an over-long
// line is read and dropped, so the reader stays on line boundaries whatever
// the line length. A final line without a newline is returned normally; io.EOF
// is returned only when nothing is left.
func readLine(br *bufio.Reader, max int) (string, bool, error) {
	var buf []byte
	read := 0
	for {
		chunk, err := br.ReadSlice('\n')
		read += len(chunk)
		// Keep up to two bytes past max so the CRLF of a line that fits is
		// not mistaken for content.
		if room := max + 2 - len(buf); room > 0 {
			buf = append(buf, chunk[:min(room, len(chunk))]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && (!errors.Is(err, io.EOF) || read == 0) {
			return "", false, err
		}
		break
	}
	cut := len(buf) < read
	if !cut {
		buf = []byte(strings.TrimSuffix(strings.TrimSuffix(string(buf), "\n"), "\r"))
	}
	if len(buf) > max {
		buf, cut = buf[:max], true
	}
	return string(buf), cut, nil
}

// clipText shortens s to at most n bytes without splitting a UTF-8 sequence,
// marking the cut with "...".
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// displayLine renders a line read by readLine, noting when it was cut.
func displayLine(text string, cut bool) string {
	if !cut {
		return text
	}
	// Drop a UTF-8 sequence split by the cut.
	for i := 0; i < utf8.UTFMax-1 && text != ""; i++ {
		if r, size := utf8.DecodeLastRuneInString(text); r != utf8.RuneError || size > 1 {
			break
		}
		text = text[:len(text)-1]
	}
	return text + "... (line truncated)"
}

// ListDir lists one directory (not recursive).
func (r *Root) ListDir() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "list_dir",
		Description: fmt.Sprintf("List the entries of one directory (not recursive): name, type and size in bytes. "+
			"path defaults to the root. At most %d entries are shown.", r.limits.ListMaxEntries),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Directory relative to the root"},
			},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Path string `json:"path"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &in); err != nil {
					return tool.Errorf("invalid input: " + err.Error()), nil
				}
			}
			return r.listDir(in.Path), nil
		},
	})
}

func (r *Root) listDir(path string) tool.Result {
	rel, st, err := r.resolve(path)
	if err != nil {
		return tool.Errorf("list_dir: " + r.errText(err))
	}
	if !st.IsDir() {
		return tool.Errorf("list_dir: " + path + " is not a directory; use read_file")
	}
	d, err := r.openDir(rel, st)
	if err != nil {
		return tool.Errorf("list_dir: " + r.errText(err))
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return tool.Errorf("list_dir: " + r.errText(err))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s/\n", rel)
	for i, e := range entries {
		if i >= r.limits.ListMaxEntries {
			fmt.Fprintf(&sb, "(listing stopped after %d entries)\n", r.limits.ListMaxEntries)
			break
		}
		switch {
		case e.IsDir():
			fmt.Fprintf(&sb, "  %s/\tdir\n", e.Name())
		case e.Type()&fs.ModeSymlink != 0:
			fmt.Fprintf(&sb, "  %s\tsymlink\n", e.Name())
		default:
			size := int64(-1)
			if info, err := r.fsys.Lstat(filepath.Join(filepath.FromSlash(rel), e.Name())); err == nil {
				size = info.Size()
			}
			fmt.Fprintf(&sb, "  %s\tfile\t%d\n", e.Name(), size)
		}
	}
	if len(entries) == 0 {
		sb.WriteString("  (empty)\n")
	}
	return tool.Text(sb.String())
}
