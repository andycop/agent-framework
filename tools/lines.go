package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Autumn-27/norma/tool"
)

// tailDefaultLines is how many lines tail shows when not told, if the line
// cap allows that many.
const tailDefaultLines = 50

// ReadLines reads an exact inclusive line range. It shares read_file's reader
// and caps; it differs in taking both ends of the range, the form grep output
// and log references use, and in saying whether the range was complete. Since
// read_file(offset, limit) covers it, it is outside the default set.
func (r *Root) ReadLines() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "read_lines",
		Description: fmt.Sprintf("Read lines start to end (inclusive, 1-based) of a text file, numbered. At most %d lines and "+
			"%d characters per call; a longer range is cut and the output says where to continue.", r.limits.ReadMaxLines, r.limits.ReadMaxChars),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string", "description": "File path relative to the root"},
				"start": map[string]any{"type": "integer", "description": "First line, 1-based"},
				"end":   map[string]any{"type": "integer", "description": "Last line, inclusive"},
			},
			"required": []string{"path", "start", "end"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Path  string `json:"path"`
				Start int    `json:"start"`
				End   int    `json:"end"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			return r.readLines(ctx, in.Path, in.Start, in.End), nil
		},
	})
}

func (r *Root) readLines(ctx context.Context, path string, start, end int) tool.Result {
	if start < 1 || end < start {
		return tool.Errorf(fmt.Sprintf("read_lines: need 1 <= start <= end, got start=%d end=%d", start, end))
	}
	count := min(end-start+1, r.limits.ReadMaxLines)
	sp, res := r.readSpan(ctx, "read_lines", path, start, count)
	if res != nil {
		return *res
	}
	if sp.first == 0 {
		return tool.Text(fmt.Sprintf("(no lines at line %d; the file has %d lines)", start, sp.seen))
	}
	switch {
	case sp.last == end && sp.eof:
		fmt.Fprintf(&sp.text, "(showing lines %d-%d; end of file)\n", sp.first, sp.last)
	case sp.last == end:
		fmt.Fprintf(&sp.text, "(showing lines %d-%d)\n", sp.first, sp.last)
	case sp.eof:
		fmt.Fprintf(&sp.text, "(showing lines %d-%d; the file ends at line %d)\n", sp.first, sp.last, sp.last)
	default:
		fmt.Fprintf(&sp.text, "(showing lines %d-%d of the requested %d-%d; output is capped at %d lines and %d characters, "+
			"continue with start=%d)\n", sp.first, sp.last, start, end, r.limits.ReadMaxLines, r.limits.ReadMaxChars, sp.last+1)
	}
	return tool.Text(sp.text.String())
}

// Tail reads the last lines of a file, numbered.
func (r *Root) Tail() tool.CoreTool {
	def := min(tailDefaultLines, r.limits.ReadMaxLines)
	return tool.Build(tool.Spec{
		Name: "tail",
		Description: fmt.Sprintf("Read the last lines of a text file, numbered. lines is how many (default %d, maximum %d). "+
			"Output is also capped at %d characters, keeping the last lines.", def, r.limits.ReadMaxLines, r.limits.ReadMaxChars),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string", "description": "File path relative to the root"},
				"lines": map[string]any{"type": "integer", "description": "Number of lines from the end"},
			},
			"required": []string{"path"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Path  string `json:"path"`
				Lines int    `json:"lines"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			if in.Lines <= 0 {
				in.Lines = def
			}
			return r.tail(ctx, in.Path, min(in.Lines, r.limits.ReadMaxLines)), nil
		},
	})
}

func (r *Root) tail(ctx context.Context, path string, n int) tool.Result {
	rel, st, err := r.resolve(path)
	if err != nil {
		return tool.Errorf("tail: " + r.errText(err))
	}
	if st.IsDir() {
		return tool.Errorf("tail: " + path + " is a directory; use list_dir")
	}
	f, err := r.openRegular(rel, st)
	if err != nil {
		return tool.Errorf("tail: " + path + ": " + r.errText(err))
	}
	defer f.Close()
	// First pass: count the lines and remember where each of the last n+1
	// newlines ends. Only the size seen at open is read, so a file that grows
	// meanwhile gives a consistent answer.
	ring := make([]int64, n+1)
	newlines := 0
	total, size, err := countLines(ctx, f, st.Size(), func(off int64) {
		ring[newlines%len(ring)] = off
		newlines++
	})
	if err != nil {
		return tool.Errorf("tail: " + r.errText(err))
	}
	if total == 0 {
		return tool.Text("(empty file)")
	}
	first := max(1, total-n+1)
	var from int64
	if first > 1 {
		from = ring[(first-2)%len(ring)] // just past newline number first-1
	}
	// Second pass: read those lines, cutting long ones as read_file does,
	// then drop lines from the front until the rest fit the character cap.
	br := bufio.NewReaderSize(io.NewSectionReader(f, from, size-from), 64*1024)
	maxLine := r.limits.ReadMaxChars / 2
	var lines []string
	chars := 0
	for num := first; num <= total; num++ {
		text, cut, err := readLine(br, maxLine)
		if err == io.EOF {
			break
		}
		if err != nil {
			return tool.Errorf("tail: " + r.errText(err))
		}
		s := fmt.Sprintf("%d\t%s\n", num, displayLine(text, cut))
		lines = append(lines, s)
		chars += len(s)
	}
	dropped := 0
	for chars > r.limits.ReadMaxChars && len(lines) > 1 {
		chars -= len(lines[0])
		lines = lines[1:]
		dropped++
	}
	shownFirst := first + dropped
	shownLast := shownFirst + len(lines) - 1
	var sb strings.Builder
	for _, s := range lines {
		sb.WriteString(s)
	}
	// The pointer to earlier lines names read_file, the original reader,
	// never read_lines, which is outside the default set.
	earlier := max(1, shownFirst-r.limits.ReadMaxLines)
	switch {
	case dropped > 0:
		fmt.Fprintf(&sb, "(showing lines %d-%d of %d, end of file; the last %d lines did not fit in %d characters, "+
			"read earlier lines with read_file offset=%d limit=%d)\n", shownFirst, shownLast, total, n, r.limits.ReadMaxChars,
			earlier, shownFirst-earlier)
	case shownFirst > 1:
		fmt.Fprintf(&sb, "(showing lines %d-%d of %d, end of file; read earlier lines with read_file offset=%d limit=%d)\n",
			shownFirst, shownLast, total, earlier, shownFirst-earlier)
	default:
		fmt.Fprintf(&sb, "(showing lines %d-%d of %d, the whole file)\n", shownFirst, shownLast, total)
	}
	return tool.Text(sb.String())
}

// countLines counts the lines in the first size bytes of f the way readLine
// splits them: a final line without a newline counts too. onNewline, if not
// nil, gets the offset just past each newline. It reads in chunks, checking
// ctx between them, and returns the line count and the bytes actually read
// (less than size if the file shrank).
func countLines(ctx context.Context, f io.ReaderAt, size int64, onNewline func(off int64)) (int, int64, error) {
	buf := make([]byte, 64*1024)
	var off int64
	n := 0
	var last byte
	for off < size {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		k, err := f.ReadAt(buf[:min(int64(len(buf)), size-off)], off)
		chunk := buf[:k]
		if onNewline == nil {
			n += bytes.Count(chunk, []byte{'\n'})
		} else {
			for i := 0; ; {
				j := bytes.IndexByte(chunk[i:], '\n')
				if j < 0 {
					break
				}
				i += j + 1
				n++
				onNewline(off + int64(i))
			}
		}
		if k > 0 {
			last = chunk[k-1]
		}
		off += int64(k)
		if err == io.EOF || (err == nil && k == 0) {
			break
		}
		if err != nil {
			return 0, 0, err
		}
	}
	if off > 0 && last != '\n' {
		n++
	}
	return n, off, nil
}
