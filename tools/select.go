package tools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
)

// entry is one selectable tool. Tools outside the default set must be asked
// for by name.
type entry struct {
	name   string
	build  func(*Root) tool.CoreTool
	inBase bool
}

// registry lists every tool this package can build. Add new tools here.
var registry = []entry{
	{"read_file", (*Root).ReadFile, true},
	{"grep", (*Root).Grep, true},
	{"list_dir", (*Root).ListDir, true},
	{"glob", (*Root).Glob, true},
	{"file_info", (*Root).FileInfo, true},
	{"tail", (*Root).Tail, true},
	// read_file(offset, limit) already covers an exact range, and every
	// default tool costs prompt tokens on every call, so it is opt-in.
	{"read_lines", (*Root).ReadLines, false},
	// A counting shortcut: experiments that need the context to fill up by
	// reading must be able to leave it out, so it is never a default.
	{"count_matches", (*Root).CountMatches, false},
}

// init registers every tool here with the binary's tool registry as a
// built-in tool that reads the corpus. Select resolves through it, so each
// tool it returns carries that descriptor and is bound to its Root's folder.
func init() {
	for _, e := range registry {
		build := e.build
		capability.Tools.Register(capability.Entry{
			Name: e.name, Class: capability.ClassReadCorpus, Provenance: capability.Builtin,
			Build: func(b capability.Binding) (tool.CoreTool, error) {
				r, ok := b.Corpus.(*Root)
				if !ok || r == nil {
					return nil, fmt.Errorf("tools: a file tool needs a *tools.Root, got %T", b.Corpus)
				}
				return build(r), nil
			},
		})
	}
}

// Names returns every selectable tool name, sorted.
func Names() []string {
	out := make([]string, 0, len(registry))
	for _, e := range registry {
		out = append(out, e.name)
	}
	sort.Strings(out)
	return out
}

// DefaultNames returns the names of the default tool set, in registry order.
func DefaultNames() []string {
	var out []string
	for _, e := range registry {
		if e.inBase {
			out = append(out, e.name)
		}
	}
	return out
}

// Select builds the named tools bound to r, in the order given. An empty
// list means the default set. Unknown and repeated names are errors. The
// tools are resolved through capability.Tools, so each carries its
// registry descriptor (built in, reads the corpus) and r's folder as its
// target; their definitions and behaviour are those of the builders above.
func Select(r *Root, names []string) ([]tool.CoreTool, error) {
	if len(names) == 0 {
		names = DefaultNames()
	}
	seen := map[string]bool{}
	clean := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if seen[n] {
			return nil, fmt.Errorf("tools: %q named twice", n)
		}
		seen[n] = true
		var found *entry
		for i := range registry {
			if registry[i].name == n {
				found = &registry[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("tools: unknown tool %q (have: %s)", n, strings.Join(Names(), ", "))
		}
		clean = append(clean, n)
	}
	return capability.Tools.Resolve(clean, capability.Binding{Corpus: r})
}
