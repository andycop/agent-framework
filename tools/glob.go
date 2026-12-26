package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/norma/tool"
)

// Glob finds files and directories whose root-relative path matches a
// pattern, with ** standing for any number of directories.
func (r *Root) Glob() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: "glob",
		Description: fmt.Sprintf("Find files and directories by path pattern, relative to the root, with / as the separator. "+
			"* and ? match within one path segment, [abc] is a character class, and a segment that is exactly ** matches "+
			"any number of directories (e.g. **/*.log, logs/2024-*/*.txt). Directories are shown with a trailing /. "+
			".git is skipped unless the pattern starts with it. At most max_results paths (default and maximum %d).", r.limits.GlobMaxResults),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "Path pattern relative to the root"},
				"max_results": map[string]any{"type": "integer", "description": "Maximum paths to return"},
			},
			"required": []string{"pattern"},
		},
		ReadOnly:    readOnly,
		Concurrent:  readOnly,
		Permissions: allow,
		Run: func(ctx context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct {
				Pattern    string `json:"pattern"`
				MaxResults int    `json:"max_results"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Errorf("invalid input: " + err.Error()), nil
			}
			return r.glob(ctx, in.Pattern, in.MaxResults), nil
		},
	})
}

func (r *Root) glob(ctx context.Context, pattern string, max int) tool.Result {
	pat, err := globSegments(pattern)
	if err != nil {
		return tool.Errorf("glob: " + err.Error())
	}
	if max <= 0 || max > r.limits.GlobMaxResults {
		max = r.limits.GlobMaxResults
	}
	// Start the walk at the longest leading run of literal segments, so a
	// pattern such as logs/2024/*.txt reads only that directory. The start
	// goes through resolve like any other path.
	lit := 0
	for lit < len(pat) && !hasGlobMeta(pat[lit]) {
		lit++
	}
	start := "."
	if lit > 0 {
		start = strings.Join(pat[:lit], "/")
	}
	rel, st, err := r.resolve(start)
	if err != nil {
		if errors.Is(err, errNoSuch) || errors.Is(err, errNotDir) {
			return tool.Text("(no matches)")
		}
		return tool.Errorf("glob: " + r.errText(err))
	}
	var sb strings.Builder
	n := 0
	ws, walkErr := r.walk(ctx, rel, st, func(p string, fi fs.FileInfo) error {
		var segs []string
		if p != "." {
			segs = strings.Split(p, "/")
		}
		states := globStates(pat, segs)
		if p != "." && states[len(pat)] {
			if n >= max {
				return errCapped
			}
			if fi.IsDir() {
				sb.WriteString(p + "/\n")
			} else {
				sb.WriteString(p + "\n")
			}
			n++
		}
		if fi.IsDir() && !globCanGrow(pat, states) {
			return fs.SkipDir
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errCapped) {
		return tool.Errorf("glob: " + walkErr.Error())
	}
	if n == 0 {
		sb.WriteString("(no matches)\n")
	}
	if errors.Is(walkErr, errCapped) {
		fmt.Fprintf(&sb, "(stopped at %d results; there may be more, narrow the pattern)\n", max)
	}
	ws.note(&sb)
	return tool.Text(strings.TrimRight(sb.String(), "\n"))
}

// globSegments splits a pattern into its path segments, dropping empty and
// "." segments. It refuses absolute patterns, "..", and malformed segments.
// The refusal is for clear errors only: the walk itself cannot leave the root.
// On Windows a backslash is a separator, as it is for paths, so there it
// cannot escape a wildcard.
func globSegments(pattern string) ([]string, error) {
	if pattern == "" {
		return nil, errors.New("empty pattern")
	}
	pattern = filepath.ToSlash(pattern)
	native := filepath.FromSlash(pattern)
	if strings.HasPrefix(pattern, "/") || filepath.IsAbs(native) || filepath.VolumeName(native) != "" {
		return nil, errors.New("the pattern must be relative to the root")
	}
	var out []string
	for _, s := range strings.Split(pattern, "/") {
		switch s {
		case "", ".":
			continue
		case "..":
			return nil, errors.New(`the pattern may not contain ".."`)
		}
		if _, err := path.Match(s, ""); err != nil {
			return nil, fmt.Errorf("bad pattern segment %q", s)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, errors.New("the pattern names only the root itself; give a pattern for what is inside it")
	}
	return out, nil
}

// hasGlobMeta reports whether a segment has any character path.Match treats
// specially. A backslash counts, since it escapes the next character.
func hasGlobMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

// globStates runs the pattern as a small automaton over the path segments.
// States are pattern positions; position len(pat) means the whole pattern has
// been matched. A "**" segment may match zero or more path segments.
func globStates(pat, segs []string) []bool {
	cur := make([]bool, len(pat)+1)
	cur[0] = true
	globClose(pat, cur)
	for _, s := range segs {
		next := make([]bool, len(pat)+1)
		for i, on := range cur[:len(pat)] {
			if !on {
				continue
			}
			if pat[i] == "**" {
				next[i] = true
			} else if ok, _ := path.Match(pat[i], s); ok {
				next[i+1] = true
			}
		}
		globClose(pat, next)
		cur = next
	}
	return cur
}

// globClose adds the positions reachable by letting "**" match nothing.
func globClose(pat []string, st []bool) {
	for i := range pat {
		if st[i] && pat[i] == "**" {
			st[i+1] = true
		}
	}
}

// globCanGrow reports whether a longer path could still match, that is
// whether any position short of the end is live.
func globCanGrow(pat []string, st []bool) bool {
	for _, on := range st[:len(pat)] {
		if on {
			return true
		}
	}
	return false
}
