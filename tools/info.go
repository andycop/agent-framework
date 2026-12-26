package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"github.com/Autumn-27/norma/tool"
)

// FileInfo describes one path without returning its contents.
func (r *Root) FileInfo() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "file_info",
		Description: "Describe one path without returning its contents: its type and size in bytes, and the line count " +
			"of a text file; for a directory, how many entries it holds. path defaults to the root.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Path relative to the root"},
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
			return r.fileInfo(ctx, in.Path), nil
		},
	})
}

func (r *Root) fileInfo(ctx context.Context, path string) tool.Result {
	rel, st, err := r.resolve(path)
	if err != nil {
		return tool.Errorf("file_info: " + r.errText(err))
	}
	m := st.Mode()
	switch {
	case m.IsDir():
		return r.dirInfo(ctx, rel, st)
	case m.IsRegular():
		return r.regularInfo(ctx, rel, st)
	}
	// Special files are described from the Lstat result alone and never
	// opened, so a FIFO or device cannot block or be read.
	kind := "special file"
	switch {
	case m&fs.ModeNamedPipe != 0:
		kind = "named pipe (FIFO)"
	case m&fs.ModeSocket != 0:
		kind = "socket"
	case m&fs.ModeCharDevice != 0:
		kind = "character device"
	case m&fs.ModeDevice != 0:
		kind = "device"
	}
	return tool.Text(fmt.Sprintf("%s: %s, not readable by these tools", rel, kind))
}

func (r *Root) regularInfo(ctx context.Context, rel string, st fs.FileInfo) tool.Result {
	f, err := r.openRegular(rel, st)
	if err != nil {
		return tool.Errorf("file_info: " + rel + ": " + r.errText(err))
	}
	defer f.Close()
	size := st.Size()
	head := make([]byte, min(size, binarySniff))
	k, err := f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return tool.Errorf("file_info: " + r.errText(err))
	}
	if bytes.IndexByte(head[:k], 0) >= 0 {
		return tool.Text(fmt.Sprintf("%s: file, %d bytes, binary (a NUL byte in the first %d bytes), lines not counted", rel, size, binarySniff))
	}
	lines, read, err := countLines(ctx, f, size, nil)
	if err != nil {
		return tool.Errorf("file_info: " + r.errText(err))
	}
	if read < size {
		return tool.Text(fmt.Sprintf("%s: text file, %d bytes, %d lines in the %d bytes still present (it shrank while being read)", rel, size, lines, read))
	}
	return tool.Text(fmt.Sprintf("%s: text file, %d bytes, %d lines", rel, size, lines))
}

func (r *Root) dirInfo(ctx context.Context, rel string, st fs.FileInfo) tool.Result {
	d, err := r.openDir(rel, st)
	if err != nil {
		return tool.Errorf("file_info: " + r.errText(err))
	}
	defer d.Close()
	// Read in batches without sorting, so a huge directory costs no more
	// memory than one batch and a cancelled call stops between batches.
	var files, dirs, other int
	for {
		if err := ctx.Err(); err != nil {
			return tool.Errorf("file_info: " + err.Error())
		}
		batch, err := d.ReadDir(1024)
		for _, e := range batch {
			switch {
			case e.IsDir():
				dirs++
			case e.Type().IsRegular():
				files++
			default:
				other++
			}
		}
		if err == io.EOF || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return tool.Errorf("file_info: " + r.errText(err))
		}
	}
	parts := []string{plural(files, "file", "files"), plural(dirs, "directory", "directories")}
	if other > 0 {
		parts = append(parts, plural(other, "other (a link or special file)", "others (links or special files)"))
	}
	return tool.Text(fmt.Sprintf("%s/: directory, %s (%s)", rel, plural(files+dirs+other, "entry", "entries"), strings.Join(parts, ", ")))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// CountMatches counts matching lines per file without returning them. It is
// a counting shortcut, so it is not in the default set.
func (r *Root) CountMatches() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "count_matches",
		Description: fmt.Sprintf("Count the lines matching a regular expression (Go RE2 syntax) in each file, without "+
			"returning the lines. path may be a file or a directory (default the root); .git and binary files are skipped. "+
			"Lists each file with at least one matching line (at most %d files), then the total over every file searched.", r.limits.CountMaxFiles),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Regular expression"},
				"path":    map[string]any{"type": "string", "description": "File or directory relative to the root"},
			},
			"required": []string{"pattern"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			return r.countMatches(ctx, in.Pattern, in.Path), nil
		},
	})
}

func (r *Root) countMatches(ctx context.Context, pattern, path string) tool.Result {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return tool.Errorf("count_matches: bad pattern: " + err.Error())
	}
	start, st, err := r.resolve(path)
	if err != nil {
		return tool.Errorf("count_matches: " + r.errText(err))
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return tool.Errorf("count_matches: " + path + " is not a regular file or a directory")
	}
	var sb strings.Builder
	var searched, withMatches, total, binary, skipped, long int
	ws, walkErr := r.walk(ctx, start, st, func(p string, fi fs.FileInfo) error {
		if fi.IsDir() {
			return nil
		}
		hits := 0
		sc, err := r.scanFile(ctx, p, fi, func(_ int, text string) error {
			if re.MatchString(text) {
				hits++
			}
			return nil
		})
		if err != nil {
			return err
		}
		switch {
		case sc.skipped:
			skipped++
			return nil
		case sc.binary:
			binary++
			return nil
		}
		searched++
		long += sc.long
		if hits > 0 {
			withMatches++
			total += hits
			if withMatches <= r.limits.CountMaxFiles {
				fmt.Fprintf(&sb, "%s: %d\n", p, hits)
			}
		}
		return nil
	})
	if walkErr != nil {
		return tool.Errorf("count_matches: " + walkErr.Error())
	}
	if withMatches > r.limits.CountMaxFiles {
		fmt.Fprintf(&sb, "(listed the first %d of %d files with matches; the total below covers all of them)\n", r.limits.CountMaxFiles, withMatches)
	}
	fmt.Fprintf(&sb, "total: %d matching lines in %d files (%d text files searched)\n", total, withMatches, searched)
	if binary > 0 {
		fmt.Fprintf(&sb, "(%d binary files skipped)\n", binary)
	}
	if skipped > 0 {
		fmt.Fprintf(&sb, "(%d files could not be read and were skipped)\n", skipped)
	}
	if long > 0 {
		fmt.Fprintf(&sb, "(%d lines longer than %d bytes were searched only in their first %d bytes)\n", long, grepMaxLineBytes, grepMaxLineBytes)
	}
	ws.note(&sb)
	return tool.Text(sb.String())
}
