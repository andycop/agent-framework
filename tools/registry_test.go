package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
)

// Every file tool is registered as a built-in tool that reads the corpus,
// and Select hands out tools bound to that descriptor and to the root's
// folder, with exactly the definition and the output of the raw builder.
func TestSelectResolvesThroughTheRegistry(t *testing.T) {
	r, _ := setup(t)
	for _, n := range Names() {
		e, ok := capability.Tools.Lookup(n)
		if !ok || e.Class != capability.ClassReadCorpus || e.Provenance != capability.Builtin || e.Build == nil {
			t.Fatalf("%s: registry entry %+v, %v", n, e, ok)
		}
	}
	selected := allTools(t, r)
	for i, ct := range selected {
		b, ok := capability.Describe(ct)
		if !ok || b.Registry != capability.Tools || b.Descriptor.Class != capability.ClassReadCorpus ||
			b.Target == nil || b.Target.Location != r.Dir() || len(b.Descriptor.SHA256) != 64 {
			t.Fatalf("%s: bound %+v, %v", ct.Name(), b, ok)
		}
		var raw = registry[0].build(r)
		for _, e := range registry {
			if e.name == ct.Name() {
				raw = e.build(r)
			}
		}
		if raw.Name() != ct.Name() || raw.Description() != ct.Description() || raw.Prompt() != ct.Prompt() ||
			!reflect.DeepEqual(raw.InputSchema(), ct.InputSchema()) {
			t.Fatalf("%s: definition differs from the raw builder's", ct.Name())
		}
		if raw.IsReadOnly(nil) != ct.IsReadOnly(nil) || raw.IsConcurrencySafe(nil) != ct.IsConcurrencySafe(nil) {
			t.Fatalf("%s: flags differ", ct.Name())
		}
		in := json.RawMessage(`{"path":".","pattern":"ERROR"}`)
		if ct.Name() == "read_file" || ct.Name() == "tail" || ct.Name() == "read_lines" || ct.Name() == "file_info" {
			in = json.RawMessage(`{"path":"app.log"}`)
		}
		got, err1 := ct.Call(context.Background(), in, nil)
		want, err2 := raw.Call(context.Background(), in, nil)
		if (err1 == nil) != (err2 == nil) || got.Flatten() != want.Flatten() || got.IsError != want.IsError {
			t.Fatalf("%s (%d): output differs:\n got %q\nwant %q", ct.Name(), i, got.Flatten(), want.Flatten())
		}
	}
	// Root.Tools is resolved the same way.
	for _, ct := range r.Tools() {
		if _, ok := capability.Describe(ct); !ok {
			t.Fatalf("Root.Tools: %s not bound", ct.Name())
		}
	}
}

// A real read_file call, bare and through the approval gate.
func BenchmarkReadFileGuarded(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte(strings.Repeat("line ERROR code\n", 300)), 0o644); err != nil {
		b.Fatal(err)
	}
	r, err := NewRoot(dir, Limits{})
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	ts, err := Select(r, []string{"read_file"})
	if err != nil {
		b.Fatal(err)
	}
	scope, _ := capability.CorpusScope(dir)
	g := capability.Guard(ts[0], capability.Default{}, capability.CallInfo{Scope: scope})
	in := json.RawMessage(`{"path":"app.log","limit":100}`)
	for name, ct := range map[string]interface {
		Call(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error)
	}{"bare": r.ReadFile(), "guarded": g} {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if res, _ := ct.Call(context.Background(), in, &tool.ToolContext{}); res.IsError {
					b.Fatal(res.Flatten())
				}
			}
		})
	}
}
