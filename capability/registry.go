package capability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// Corpus is what a read-corpus tool is built against: a folder the tool is
// confined to. Package tools registers builders that take its *tools.Root.
type Corpus interface {
	// Dir is the folder, absolute, with symbolic links resolved.
	Dir() string
}

// Binding is what tools are built against for one run.
type Binding struct {
	// Corpus is the folder read-corpus tools read. Its concrete type
	// belongs to the package that registered the tools.
	Corpus Corpus
}

// Entry is one registered tool.
type Entry struct {
	Name       string
	Class      Class
	Provenance Provenance
	// Version overrides the binary's build version for this entry; for a
	// built-in tool leave it empty.
	Version string
	// Build makes the tool for one run. Nil for a tool its own package
	// builds with state the registry does not have (the board tools, which
	// need a live session); such a package calls Bind on what it builds.
	Build func(Binding) (tool.CoreTool, error)
}

// Registry is the list of tools a run can be given. Every tool a run has
// must come out of a registry (Resolve or Bind); the approval gate refuses
// any other.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]Entry
	frozen  bool
}

// NewRegistry returns an empty registry (tests use their own).
func NewRegistry() *Registry { return &Registry{entries: map[string]Entry{}} }

// Tools is the registry of this binary's tools. Package tools registers
// the file tools and package board the board tools, each from an init.
var Tools = NewRegistry()

// Register adds an entry. It panics on a programming error (an empty or
// repeated name, a missing class or provenance), as a bad registration
// must never reach a run.
func (r *Registry) Register(e Entry) {
	if e.Name == "" || e.Class == "" || e.Provenance == "" {
		panic(fmt.Sprintf("capability: incomplete registration %+v", e))
	}
	if e.Provenance == Recorded {
		panic("capability: a recorded definition cannot be registered: " + e.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		panic("capability: the registry is frozen; tool " + e.Name + " registered too late")
	}
	if _, dup := r.entries[e.Name]; dup {
		panic("capability: tool " + e.Name + " registered twice")
	}
	r.entries[e.Name] = e
}

// Freeze ends registration: Register panics from then on. Each command
// freezes Tools at start-up, once every package's init has registered its
// built-in tools, so nothing can add a tool while runs are being set up.
func (r *Registry) Freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
}

// Frozen reports whether Freeze has been called.
func (r *Registry) Frozen() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.frozen
}

// Lookup returns the entry for name.
func (r *Registry) Lookup(name string) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[name]
	return e, ok
}

// Entries returns every entry, sorted by name.
func (r *Registry) Entries() []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Resolve builds the named tools against b, in the order given, each bound
// to its registry descriptor. Unknown, repeated and not separately buildable
// names are errors. The caller decides what an empty list means.
func (r *Registry) Resolve(names []string, b Binding) ([]tool.CoreTool, error) {
	seen := map[string]bool{}
	out := make([]tool.CoreTool, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if seen[n] {
			return nil, fmt.Errorf("capability: %q named twice", n)
		}
		seen[n] = true
		e, ok := r.Lookup(n)
		if !ok {
			return nil, fmt.Errorf("capability: unknown tool %q", n)
		}
		if e.Build == nil {
			return nil, fmt.Errorf("capability: tool %q is built by its own package for each agent, not resolved by name", n)
		}
		t, err := e.Build(b)
		if err != nil {
			return nil, fmt.Errorf("capability: build %s: %w", n, err)
		}
		if t.Name() != n {
			return nil, fmt.Errorf("capability: builder for %q made a tool named %q", n, t.Name())
		}
		bt, err := r.Bind(t, b)
		if err != nil {
			return nil, err
		}
		out = append(out, bt)
	}
	return out, nil
}

// Bind attaches the registry's descriptor for t's name to t. A read-corpus
// tool is also bound to b's corpus folder, which the gate checks against
// the run's scope; it is an error to bind one without a corpus. The
// returned tool sends exactly the same definition as t.
func (r *Registry) Bind(t tool.CoreTool, b Binding) (tool.CoreTool, error) {
	if t == nil {
		return nil, errors.New("capability: nil tool")
	}
	e, ok := r.Lookup(t.Name())
	if !ok {
		return nil, fmt.Errorf("capability: tool %q is not registered", t.Name())
	}
	d := Descriptor{Kind: KindTool, Name: e.Name, Class: e.Class, Provenance: e.Provenance, Version: e.Version,
		SHA256: definitionHash(t.Name(), t.Description(), t.Prompt(), t.InputSchema())}
	if d.Version == "" && d.Provenance == Builtin {
		d.Version = BuildVersion()
	}
	bt := &bound{inner: t, desc: d, reg: r}
	if e.Class == ClassReadCorpus {
		if b.Corpus == nil || b.Corpus.Dir() == "" {
			return nil, fmt.Errorf("capability: read-corpus tool %q bound without a corpus folder", t.Name())
		}
		bt.target = &Target{Kind: TargetFolder, Name: "corpus", Location: b.Corpus.Dir()}
	}
	return bt, nil
}

// BindRecorded describes a tool whose definition was copied from a recorded
// run (a step fork's schema-only tools): provenance Recorded, the class of
// the registered tool of that name when there is one, and the hash of the
// stored definition. No registry binds it, so the gate refuses it.
func (r *Registry) BindRecorded(t tool.CoreTool) tool.CoreTool {
	d := Descriptor{Kind: KindTool, Name: t.Name(), Provenance: Recorded,
		SHA256: definitionHash(t.Name(), t.Description(), t.Prompt(), t.InputSchema())}
	if e, ok := r.Lookup(t.Name()); ok {
		d.Class = e.Class
	}
	return &bound{inner: t, desc: d}
}

// MustBind is Bind for a package's own built-in tools, where failure is a
// programming error.
func (r *Registry) MustBind(t tool.CoreTool, b Binding) tool.CoreTool {
	bt, err := r.Bind(t, b)
	if err != nil {
		panic(err)
	}
	return bt
}

// Bound is what Describe reports about a tool.
type Bound struct {
	Descriptor Descriptor
	// Registry is the registry that bound it.
	Registry *Registry
	// Target is the folder a read-corpus tool is confined to; nil for
	// tools bound to no target.
	Target *Target
}

// Unwrapper is implemented by a tool wrapper so Describe can see through it
// to the bound tool inside.
//
// Trust assumption: Unwrap identifies a tool; it does not vouch for what
// the wrapper does. A wrapper's Call runs in this process with the bench's
// rights, so only Go code compiled into this binary (test and counting
// wrappers, this package's own) may implement Unwrap. Script and module
// tools are never Go types in this process: the bench builds a proxy for
// each and binds that proxy directly, under its own script or module
// entry. Identify adds a second line of defence: a binding found by
// unwrapping counts only for a wrapper that is the same tool (same name,
// same definition) and whose name is still registered with that class and
// provenance, so no tool registered as a script or module can borrow a
// built-in tool's binding.
type Unwrapper interface {
	Unwrap() tool.CoreTool
}

// Identify reports how t is bound and whether it counts as registered in
// reg: bound by reg, presenting exactly the bound tool's name and
// definition (a wrapper that renames a tool or changes what the model is
// told is a different tool), and with reg's entry for that name still
// carrying the bound class and provenance. The outermost binding wins, so
// a proxy bound as a module is a module tool whatever it wraps.
func Identify(t tool.CoreTool, reg *Registry) (Bound, bool) {
	b, ok := Describe(t)
	if !ok || reg == nil || b.Registry != reg {
		return b, false
	}
	return b, sameTool(t, b, reg, definitionHash(t.Name(), t.Description(), t.Prompt(), t.InputSchema()))
}

// sameTool is Identify's check, given the hash of t's definition.
func sameTool(t tool.CoreTool, b Bound, reg *Registry, hash string) bool {
	if t.Name() != b.Descriptor.Name || hash != b.Descriptor.SHA256 {
		return false
	}
	e, ok := reg.Lookup(b.Descriptor.Name)
	return ok && e.Class == b.Descriptor.Class && e.Provenance == b.Descriptor.Provenance
}

// Describe reports how t was bound, looking through this package's
// wrappers. ok is false for a tool that no registry bound.
func Describe(t tool.CoreTool) (Bound, bool) {
	for t != nil {
		if b, ok := t.(*bound); ok {
			return Bound{Descriptor: b.desc, Registry: b.reg, Target: b.target}, true
		}
		u, ok := t.(Unwrapper)
		if !ok {
			break
		}
		t = u.Unwrap()
	}
	return Bound{}, false
}

// rawInput is Norma's optional opt-out from schema validation (see
// harness/tools.go). Wrappers must pass it through, or a tool that parses
// its own input would start having it validated.
type rawInput interface{ AcceptsRawInput() bool }

func acceptsRaw(t tool.CoreTool) bool {
	r, ok := t.(rawInput)
	return ok && r.AcceptsRawInput()
}

// bound is a tool with its descriptor attached. Every method passes
// through, so the definition sent and the behaviour are the inner tool's.
type bound struct {
	inner  tool.CoreTool
	desc   Descriptor
	reg    *Registry
	target *Target
}

func (b *bound) Name() string                              { return b.inner.Name() }
func (b *bound) Description() string                       { return b.inner.Description() }
func (b *bound) Prompt() string                            { return b.inner.Prompt() }
func (b *bound) InputSchema() map[string]any               { return b.inner.InputSchema() }
func (b *bound) IsReadOnly(in json.RawMessage) bool        { return b.inner.IsReadOnly(in) }
func (b *bound) IsConcurrencySafe(in json.RawMessage) bool { return b.inner.IsConcurrencySafe(in) }
func (b *bound) AcceptsRawInput() bool                     { return acceptsRaw(b.inner) }
func (b *bound) Unwrap() tool.CoreTool                     { return b.inner }
func (b *bound) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return b.inner.CheckPermissions(ctx, in, pc)
}
func (b *bound) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	return b.inner.Call(ctx, in, tc)
}
