package board

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// rootWhere tells the agents where their file tools are: the tools read
// one folder, shown to them as ".", while the person (and the goal) name
// that folder from further up, for example "scrapscrap/explorer/tools"
// when the conversation was given scrapscrap and the session was narrowed
// to explorer/tools inside it. Without this, a goal that says
// "explorer/tools/physics.py" sends the agents looking for
// ./explorer/tools/physics.py, which does not exist.
type rootWhere struct {
	root string // the folder the tools read, absolute
	// name is the folder as the person names it: the allowed folder's own
	// name followed by the path below it ("scrapscrap/explorer/tools").
	name string
	// prefixes are name and its trailing parts, longest first
	// ("scrapscrap/explorer/tools", "explorer/tools", "tools"): a path
	// that starts with one of them repeats the folder's own name.
	prefixes []string
}

// whereOf derives the folder's description from the root and the allowed
// folder it sits under (Config.RootWithin). When within is empty or does
// not contain root, the folder is named by its own name only.
func whereOf(root, within string) rootWhere {
	w := rootWhere{root: root}
	if root == "" {
		return w
	}
	name := filepath.Base(root)
	if within != "" {
		if rel, err := filepath.Rel(within, root); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			name = filepath.Base(within)
			if rel != "." {
				name += "/" + filepath.ToSlash(rel)
			}
		}
	}
	w.name = name
	parts := strings.Split(name, "/")
	for i := range parts {
		w.prefixes = append(w.prefixes, strings.Join(parts[i:], "/"))
	}
	return w
}

// strip returns the part of p below the folder when p repeats the
// folder's own name (or is an absolute path inside it): "explorer/tools/physics.py"
// gives "physics.py". ok is false when p does not.
func (w rootWhere) strip(p string) (rest string, ok bool) {
	if w.name == "" || p == "" {
		return "", false
	}
	p = filepath.ToSlash(strings.TrimSpace(p))
	if root := filepath.ToSlash(w.root); strings.HasPrefix(p, root+"/") {
		return strings.TrimPrefix(p, root+"/"), true
	}
	p = strings.TrimPrefix(p, "./")
	for _, pre := range w.prefixes {
		if p == pre {
			return ".", true
		}
		if strings.HasPrefix(p, pre+"/") {
			return strings.TrimPrefix(p, pre+"/"), true
		}
	}
	return "", false
}

// goalPathRe finds path-like words in a goal: two or more parts joined by
// slashes.
var goalPathRe = regexp.MustCompile(`[A-Za-z0-9_.\-]+(?:/[A-Za-z0-9_.\-*]+)+`)

// text is the paragraph every role is shown. goal is searched for a path
// that repeats the folder's name, to give the example in its own terms.
func (w rootWhere) text(goal string) string {
	if w.name == "" {
		return ""
	}
	example, here := "", ""
	for _, m := range goalPathRe.FindAllString(goal, -1) {
		m = strings.TrimRight(m, ".")
		if rest, ok := w.strip(m); ok && rest != "." {
			example, here = m, "./"+rest
			break
		}
	}
	if example == "" && len(w.prefixes) > 0 {
		example, here = w.prefixes[0]+"/NAME", "./NAME"
		if len(w.prefixes) > 1 {
			example = w.prefixes[1] + "/NAME"
		}
	}
	var quoted []string
	for _, p := range w.prefixes {
		quoted = append(quoted, p+"/")
	}
	return fmt.Sprintf("WHERE YOU ARE: your file tools read one folder, shown to you as '.'. On the person's machine it is %s. "+
		"A path in the goal such as %s is %s here. A path that starts with the folder's own name (%s) means the part after that name; "+
		"do not look for a folder of that name inside '.' (unless a listing of '.' shows one).",
		w.name, example, here, strings.Join(quoted, ", "))
}

// hint is added to a file tool's result when the call failed (or found
// nothing) and its path repeats the folder's own name.
func (w rootWhere) hint(name string, in json.RawMessage) string {
	var args map[string]any
	if json.Unmarshal(in, &args) != nil {
		return ""
	}
	var paths []string
	if p, ok := args["path"].(string); ok {
		paths = append(paths, p)
	}
	if p, ok := args["pattern"].(string); ok && name == "glob" {
		paths = append(paths, strings.TrimPrefix(p, "**/"))
	}
	for _, p := range paths {
		if rest, ok := w.strip(p); ok {
			if rest == "." {
				return fmt.Sprintf("Note: '.' is already the folder %s; the path %s names '.' itself. Use '.'.", w.name, p)
			}
			return fmt.Sprintf("Note: '.' is already the folder %s; the path %s repeats that name. Use ./%s.", w.name, p, rest)
		}
	}
	// A glob such as **/explorer/** that names one of the folders the
	// root sits in.
	for _, p := range paths {
		for _, part := range strings.Split(filepath.ToSlash(p), "/") {
			if part == "" || strings.ContainsAny(part, "*?[") {
				continue
			}
			for _, own := range strings.Split(w.name, "/") {
				if part == own && !strings.HasSuffix(w.name, "/"+part) && w.name != part {
					return fmt.Sprintf("Note: '.' is already the folder %s: %s is a folder above '.', not inside it.", w.name, part)
				}
			}
		}
	}
	return ""
}

// whereTool wraps a file tool so a failed call whose path repeats the
// folder's own name says so.
type whereTool struct {
	inner tool.CoreTool
	w     rootWhere
}

// withWhere wraps file tools with the folder's hint; unchanged when the
// folder has no name.
func withWhere(ts []tool.CoreTool, w rootWhere) []tool.CoreTool {
	if w.name == "" {
		return ts
	}
	out := make([]tool.CoreTool, len(ts))
	for i, t := range ts {
		out[i] = &whereTool{inner: t, w: w}
	}
	return out
}

func (t *whereTool) Name() string                              { return t.inner.Name() }
func (t *whereTool) Description() string                       { return t.inner.Description() }
func (t *whereTool) Prompt() string                            { return t.inner.Prompt() }
func (t *whereTool) InputSchema() map[string]any               { return t.inner.InputSchema() }
func (t *whereTool) IsReadOnly(in json.RawMessage) bool        { return t.inner.IsReadOnly(in) }
func (t *whereTool) IsConcurrencySafe(in json.RawMessage) bool { return t.inner.IsConcurrencySafe(in) }
func (t *whereTool) Unwrap() tool.CoreTool                     { return t.inner }
func (t *whereTool) AcceptsRawInput() bool {
	r, ok := t.inner.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}
func (t *whereTool) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return t.inner.CheckPermissions(ctx, in, pc)
}

func (t *whereTool) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	res, err := t.inner.Call(ctx, in, tc)
	if err != nil {
		return res, err
	}
	if !res.IsError && !strings.HasPrefix(strings.TrimSpace(res.Flatten()), "(no matches)") {
		return res, nil
	}
	if h := t.w.hint(t.inner.Name(), in); h != "" {
		res.Content = append(res.Content, tool.Text("\n"+h).Content...)
	}
	return res, nil
}
