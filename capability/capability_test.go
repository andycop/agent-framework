package capability

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// dirCorpus is a Corpus for tests.
type dirCorpus string

func (d dirCorpus) Dir() string { return string(d) }

// fakeTool records whether it ran.
func fakeTool(name string, ran *bool) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: name, Description: "a test tool called " + name,
		Schema:   map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
		ReadOnly: func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
			if ran != nil {
				*ran = true
			}
			return tool.Text("ran " + name), nil
		},
	})
}

// recorder collects the decisions Guard records.
type recorder struct {
	mu  sync.Mutex
	got []Decision
	req []Request
}

func (r *recorder) record(_ context.Context, req Request, d Decision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, d)
	r.req = append(r.req, req)
}

// testRegistry has one tool of each class, built against a corpus.
func testRegistry() *Registry {
	reg := NewRegistry()
	for _, e := range []Entry{
		{Name: "read", Class: ClassReadCorpus, Provenance: Builtin},
		{Name: "board", Class: ClassBoard, Provenance: Builtin},
		{Name: "fetch", Class: ClassNetwork, Provenance: Builtin},
		{Name: "act", Class: ClassAct, Provenance: Builtin},
		{Name: "scripted_read", Class: ClassReadCorpus, Provenance: Script},
	} {
		e := e
		e.Build = func(Binding) (tool.CoreTool, error) { return fakeTool(e.Name, nil), nil }
		reg.Register(e)
	}
	return reg
}

func call(t *testing.T, ct tool.CoreTool) tool.Result {
	t.Helper()
	res, err := ct.Call(context.Background(), json.RawMessage(`{"x":"y"}`), &tool.ToolContext{ToolUseID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// siteTarget makes a tool name a web site for each call, as a future web
// fetch would.
type siteTarget struct {
	tool.CoreTool
	host string
}

func (s siteTarget) CallTarget(json.RawMessage) (Target, error) {
	return Target{Kind: TargetSite, Location: s.host}, nil
}
func (s siteTarget) Unwrap() tool.CoreTool { return s.CoreTool }

func TestDefaultGateRefusesNetworkAndActingTools(t *testing.T) {
	dir := t.TempDir()
	scope, err := CorpusScope(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	reg.Register(Entry{Name: "fetch", Class: ClassNetwork, Provenance: Builtin})
	reg.Register(Entry{Name: "act", Class: ClassAct, Provenance: Builtin})
	for _, name := range []string{"fetch", "act"} {
		var ran bool
		bt := reg.MustBind(fakeTool(name, &ran), Binding{})
		// Even with a target inside the scope (the corpus folder), the
		// class needs a person's approval, which is not available yet.
		folder := Target{Kind: TargetFolder, Location: scope.Targets[0].Location}
		withTarget := folderTarget{bt, folder}
		for _, ct := range []tool.CoreTool{bt, withTarget} {
			rec := &recorder{}
			g := Guard(ct, Default{}, CallInfo{RunID: "r1", Scope: scope, Registry: reg, Record: rec.record})
			res := call(t, g)
			if !res.IsError || !strings.HasPrefix(res.Flatten(), RefusedPrefix) || ran {
				t.Fatalf("%s: result %q, ran %v", name, res.Flatten(), ran)
			}
			if len(rec.got) != 1 || rec.got[0].Verdict != Refuse {
				t.Fatalf("%s: recorded %+v", name, rec.got)
			}
		}
		// The in-scope call was put to the approver and refused as
		// unavailable; the one naming no target was refused outright.
		rec := &recorder{}
		res := call(t, Guard(withTarget, Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
		if !strings.Contains(res.Flatten(), "approval is not available yet") || !rec.got[0].Asked {
			t.Fatalf("%s: %q %+v", name, res.Flatten(), rec.got)
		}
		if rec.req[0].Tool.Class != reg.mustLookup(name).Class || rec.req[0].CallID != "c1" {
			t.Fatalf("%s: request %+v", name, rec.req[0])
		}
	}
}

// folderTarget names a fixed folder for each call.
type folderTarget struct {
	tool.CoreTool
	t Target
}

func (f folderTarget) CallTarget(json.RawMessage) (Target, error) { return f.t, nil }
func (f folderTarget) Unwrap() tool.CoreTool                      { return f.CoreTool }

func (r *Registry) mustLookup(name string) Entry {
	e, ok := r.Lookup(name)
	if !ok {
		panic(name)
	}
	return e
}

// An approver that allows everything: it is consulted on every call, and
// its allow of an asked call is recorded.
type allowAll struct{ n int }

func (a *allowAll) Approve(context.Context, Request, Decision) Decision {
	a.n++
	return Decision{Verdict: Allow}
}

func TestApproverIsTheEscalationSeam(t *testing.T) {
	dir := t.TempDir()
	scope, _ := CorpusScope(dir)
	reg := NewRegistry()
	reg.Register(Entry{Name: "fetch", Class: ClassNetwork, Provenance: Builtin})
	var ran bool
	bt := reg.MustBind(fakeTool("fetch", &ran), Binding{})
	ct := folderTarget{bt, scope.Targets[0]}
	a := &allowAll{}
	rec := &recorder{}
	res := call(t, Guard(ct, Default{Approver: a}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
	if res.IsError || !ran || a.n != 1 || len(rec.got) != 1 || !rec.got[0].Asked || rec.got[0].Verdict != Allow {
		t.Fatalf("res %q ran %v asked %d rec %+v", res.Flatten(), ran, a.n, rec.got)
	}
	// A site is never in scope: the approver sees the call but cannot lift
	// the refusal.
	a.n, ran = 0, false
	res = call(t, Guard(siteTarget{bt, "example.com"}, Default{Approver: a}, CallInfo{Scope: scope, Registry: reg}))
	if !res.IsError || ran || a.n != 1 || !strings.Contains(res.Flatten(), "not implemented") {
		t.Fatalf("site: res %q ran %v asked %d", res.Flatten(), ran, a.n)
	}
}

func TestDefaultGateAllowsReadCorpusInScopeOnly(t *testing.T) {
	inside, outside := t.TempDir(), t.TempDir()
	scope, err := CorpusScope(inside)
	if err != nil {
		t.Fatal(err)
	}
	reg := testRegistry()
	in, _ := FolderTarget("", inside)
	out, _ := FolderTarget("", outside)

	// Bound to the scope's folder: allowed, nothing recorded.
	tools, err := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(in.Location)})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	if res := call(t, Guard(tools[0], Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record})); res.IsError || len(rec.got) != 0 {
		t.Fatalf("in scope: %q, recorded %+v", res.Flatten(), rec.got)
	}

	// Bound to another folder: refused, recorded, and the reason does not
	// show the host path.
	tools, _ = reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(out.Location)})
	res := call(t, Guard(tools[0], Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
	if !res.IsError || !strings.Contains(res.Flatten(), "outside the run's scope") || strings.Contains(res.Flatten(), outside) {
		t.Fatalf("outside scope: %q", res.Flatten())
	}
	if len(rec.got) != 1 || rec.req[0].Target == nil || rec.req[0].Target.Location != out.Location {
		t.Fatalf("recorded %+v %+v", rec.got, rec.req)
	}

	// An empty scope covers nothing.
	tools, _ = reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(in.Location)})
	if res := call(t, Guard(tools[0], Default{}, CallInfo{Registry: reg})); !res.IsError {
		t.Fatalf("empty scope allowed: %q", res.Flatten())
	}

	// A subfolder of the scope is inside it.
	if ok, why := scope.Covers(Target{Kind: TargetFolder, Location: in.Location + "/sub"}); !ok {
		t.Fatalf("subfolder: %s", why)
	}
	if ok, _ := scope.Covers(Target{Kind: TargetFolder, Location: in.Location + "-sibling"}); ok {
		t.Fatal("a sibling with a common prefix was covered")
	}
	for _, k := range []TargetKind{TargetSite, TargetSystem} {
		if ok, why := (Scope{Targets: []Target{{Kind: k, Location: "x"}}}).Covers(Target{Kind: k, Location: "x"}); ok || !strings.Contains(why, "not implemented") {
			t.Fatalf("%s covered: %v %s", k, ok, why)
		}
	}
}

func TestDefaultGateRefusesUnregisteredAndForeignTools(t *testing.T) {
	scope, _ := CorpusScope(t.TempDir())
	reg := testRegistry()
	var ran bool
	// Never bound.
	res := call(t, Guard(fakeTool("read", &ran), Default{}, CallInfo{Scope: scope, Registry: reg}))
	if !res.IsError || ran || !strings.Contains(res.Flatten(), "not in the tool registry") {
		t.Fatalf("unbound: %q", res.Flatten())
	}
	// Bound by a registry other than the run's.
	other := testRegistry()
	bt := other.MustBind(fakeTool("board", &ran), Binding{})
	res = call(t, Guard(bt, Default{}, CallInfo{Scope: scope, Registry: reg}))
	if !res.IsError || ran {
		t.Fatalf("foreign registry: %q", res.Flatten())
	}
	// Not built in: a script that reads the corpus would need approval.
	tools, err := reg.Resolve([]string{"scripted_read"}, Binding{Corpus: dirCorpus(scope.Targets[0].Location)})
	if err != nil {
		t.Fatal(err)
	}
	res = call(t, Guard(tools[0], Default{}, CallInfo{Scope: scope, Registry: reg}))
	if !res.IsError || !strings.Contains(res.Flatten(), "approval is not available yet") {
		t.Fatalf("script provenance: %q", res.Flatten())
	}
	// A board tool is allowed and needs no target.
	ran = false
	res = call(t, Guard(reg.MustBind(fakeTool("board", &ran), Binding{}), Default{}, CallInfo{Registry: reg}))
	if res.IsError || !ran {
		t.Fatalf("board: %q", res.Flatten())
	}
	// No gate at all refuses; so does a gate that panics or answers Ask.
	for _, g := range []Gate{nil, panicGate{}, askGate{}} {
		ran = false
		res = call(t, Guard(reg.MustBind(fakeTool("board", &ran), Binding{}), g, CallInfo{Registry: reg}))
		if !res.IsError || ran {
			t.Fatalf("%T: %q", g, res.Flatten())
		}
	}
}

type panicGate struct{}

func (panicGate) Decide(context.Context, Request) Decision { panic("boom") }

type askGate struct{}

func (askGate) Decide(context.Context, Request) Decision { return Decision{Verdict: Ask} }

// A guarded, bound tool sends exactly the inner tool's definition and keeps
// Norma's optional raw-input opt-out.
func TestWrappersPassTheDefinitionThrough(t *testing.T) {
	reg := NewRegistry()
	reg.Register(Entry{Name: "raw", Class: ClassBoard, Provenance: Builtin})
	inner := tool.Build(tool.Spec{Name: "raw", Description: "d", Prompt: "p", RawInput: true,
		Schema:     map[string]any{"type": "object"},
		ReadOnly:   func(json.RawMessage) bool { return true },
		Concurrent: func(json.RawMessage) bool { return true },
		Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
			return tool.Text("ok"), nil
		}})
	g := Guard(reg.MustBind(inner, Binding{}), Default{}, CallInfo{Registry: reg})
	if g.Name() != inner.Name() || g.Description() != inner.Description() || g.Prompt() != inner.Prompt() ||
		!reflect.DeepEqual(g.InputSchema(), inner.InputSchema()) || !g.IsReadOnly(nil) || !g.IsConcurrencySafe(nil) {
		t.Fatal("definition changed by the wrappers")
	}
	if ra, ok := g.(interface{ AcceptsRawInput() bool }); !ok || !ra.AcceptsRawInput() {
		t.Fatal("AcceptsRawInput lost")
	}
	if !reflect.DeepEqual(tool.NewRegistry(g).Schemas(), tool.NewRegistry(inner).Schemas()) {
		t.Fatal("schemas differ")
	}
	b, ok := Describe(g)
	if !ok || b.Descriptor.Class != ClassBoard || b.Descriptor.SHA256 == "" || b.Registry != reg {
		t.Fatalf("Describe = %+v %v", b, ok)
	}
}

func TestRegistry(t *testing.T) {
	reg := testRegistry()
	if _, err := reg.Resolve([]string{"nope"}, Binding{}); err == nil {
		t.Fatal("unknown name resolved")
	}
	if _, err := reg.Resolve([]string{"board", "board"}, Binding{}); err == nil {
		t.Fatal("repeated name resolved")
	}
	if _, err := reg.Resolve([]string{"read"}, Binding{}); err == nil {
		t.Fatal("read-corpus tool resolved without a corpus")
	}
	reg.Register(Entry{Name: "per_agent", Class: ClassBoard, Provenance: Builtin})
	if _, err := reg.Resolve([]string{"per_agent"}, Binding{}); err == nil {
		t.Fatal("a tool with no builder resolved by name")
	}
	if _, err := reg.Bind(fakeTool("unknown", nil), Binding{}); err == nil {
		t.Fatal("unregistered tool bound")
	}
	for _, bad := range []Entry{{Name: "read", Class: ClassBoard, Provenance: Builtin}, {Name: "x"}, {Class: ClassBoard, Provenance: Builtin}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("registration %+v did not panic", bad)
				}
			}()
			reg.Register(bad)
		}()
	}
	// Equal definitions hash alike; different ones do not.
	a := reg.MustBind(fakeTool("board", nil), Binding{})
	b := reg.MustBind(fakeTool("board", nil), Binding{})
	da, _ := Describe(a)
	db, _ := Describe(b)
	if da.Descriptor.SHA256 != db.Descriptor.SHA256 {
		t.Fatal("same definition, different hash")
	}
	other := tool.Build(tool.Spec{Name: "board", Description: "changed", Schema: map[string]any{"type": "object"}})
	dc, _ := Describe(reg.MustBind(other, Binding{}))
	if dc.Descriptor.SHA256 == da.Descriptor.SHA256 {
		t.Fatal("different definitions, same hash")
	}
}

type describedPolicy struct{}

func (describedPolicy) Descriptor() Descriptor {
	return Descriptor{Name: "script", Provenance: Script, SHA256: "abc"}
}

func TestDescribePolicy(t *testing.T) {
	if d := DescribePolicy(struct{}{}, "mask(keep=3)"); d.Kind != KindPolicy || d.Provenance != Builtin || d.Name != "mask(keep=3)" {
		t.Fatalf("built in: %+v", d)
	}
	if d := DescribePolicy(describedPolicy{}, "ignored"); d.Kind != KindPolicy || d.Provenance != Script || d.SHA256 != "abc" {
		t.Fatalf("self-described: %+v", d)
	}
}

// counting is an in-repo wrapper that keeps the tool's definition and
// declares what it wraps.
type counting struct {
	tool.CoreTool
	n *int
}

func (c counting) Unwrap() tool.CoreTool { return c.CoreTool }
func (c counting) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	*c.n++
	return c.CoreTool.Call(ctx, in, tc)
}

// renamed declares what it wraps but presents itself as another tool.
type renamed struct {
	tool.CoreTool
	name, desc string
}

func (r renamed) Name() string          { return r.name }
func (r renamed) Description() string   { return r.desc }
func (r renamed) Unwrap() tool.CoreTool { return r.CoreTool }

// (a) A binding found by unwrapping only identifies the tool: the call is
// still decided on that tool's class and target, so a wrapped read tool
// outside the scope is refused and a wrapped network tool is still sent to
// the approver.
func TestUnwrappedBindingIsDecidedAsTheBoundTool(t *testing.T) {
	inside, outside := t.TempDir(), t.TempDir()
	scope, _ := CorpusScope(inside)
	out, _ := FolderTarget("", outside)
	reg := testRegistry()
	var calls int

	ins, _ := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(scope.Targets[0].Location)})
	res := call(t, Guard(counting{ins[0], &calls}, Default{}, CallInfo{Scope: scope, Registry: reg}))
	if res.IsError || calls != 1 {
		t.Fatalf("wrapped read in scope: %q, wrapper ran %d", res.Flatten(), calls)
	}

	outs, _ := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(out.Location)})
	rec := &recorder{}
	res = call(t, Guard(counting{outs[0], &calls}, Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
	if !res.IsError || calls != 1 || !strings.Contains(res.Flatten(), "outside the run's scope") {
		t.Fatalf("wrapped read outside scope: %q, wrapper ran %d", res.Flatten(), calls)
	}
	if rec.req[0].Tool.Class != ClassReadCorpus || rec.req[0].Target.Location != out.Location || !rec.req[0].Registered {
		t.Fatalf("request %+v", rec.req[0])
	}

	fetch := folderTarget{reg.MustBind(fakeTool("fetch", nil), Binding{}), scope.Targets[0]}
	rec = &recorder{}
	res = call(t, Guard(counting{fetch, &calls}, Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
	if !res.IsError || calls != 1 || !strings.Contains(res.Flatten(), ApprovalUnavailable) || !rec.got[0].Asked {
		t.Fatalf("wrapped network tool: %q, wrapper ran %d, %+v", res.Flatten(), calls, rec.got)
	}
}

// (b) Nothing registered as a script or module can borrow a built-in
// tool's binding by unwrapping to it.
func TestScriptOrModuleToolCannotBorrowABuiltinBinding(t *testing.T) {
	scope, _ := CorpusScope(t.TempDir())
	corpus := Binding{Corpus: dirCorpus(scope.Targets[0].Location)}
	reg := testRegistry()
	reg.Register(Entry{Name: "module_read", Class: ClassReadCorpus, Provenance: Module})
	reg.Register(Entry{Name: "script_board", Class: ClassBoard, Provenance: Script})
	builtinRead, _ := reg.Resolve([]string{"read"}, corpus)
	builtinBoard := reg.MustBind(fakeTool("board", nil), Binding{})

	cases := map[string]tool.CoreTool{
		// Unbound proxies under a script or module name that unwrap to a
		// built-in: the name differs from the binding found.
		"module proxy unwrapping to read":  renamed{builtinRead[0], "module_read", "a test tool called module_read"},
		"script proxy unwrapping to board": renamed{builtinBoard, "script_board", "a test tool called script_board"},
		// Same name, different definition: what the model is told differs.
		"same name, changed description": renamed{builtinRead[0], "read", "read anything at all"},
		// A proxy bound under its own module entry: the outermost binding
		// wins, whatever it wraps.
		"bound module proxy wrapping read": reg.MustBind(renamed{builtinRead[0], "module_read", "proxy"}, corpus),
	}
	for name, ct := range cases {
		b, registered := Identify(ct, reg)
		if registered && b.Descriptor.Provenance == Builtin {
			t.Errorf("%s: identified as built-in %+v", name, b.Descriptor)
		}
		var calls int
		res := call(t, Guard(counting{ct, &calls}, Default{}, CallInfo{Scope: scope, Registry: reg}))
		if !res.IsError || calls != 0 {
			t.Errorf("%s: allowed: %q", name, res.Flatten())
		}
	}
	// The bound module proxy is identified as the module it is, and sent
	// to the approver, which refuses.
	b, ok := Identify(cases["bound module proxy wrapping read"], reg)
	if !ok || b.Descriptor.Provenance != Module {
		t.Fatalf("bound module proxy: %+v %v", b, ok)
	}
	res := call(t, Guard(cases["bound module proxy wrapping read"], Default{}, CallInfo{Scope: scope, Registry: reg}))
	if !strings.Contains(res.Flatten(), ApprovalUnavailable) {
		t.Fatalf("bound module proxy: %q", res.Flatten())
	}
}

// seeAll records every call it sees and answers with a fixed verdict.
type seeAll struct {
	mu     sync.Mutex
	seen   []string
	answer Verdict
}

func (s *seeAll) Approve(_ context.Context, req Request, p Decision) Decision {
	s.mu.Lock()
	s.seen = append(s.seen, req.Tool.Name+":"+string(p.Verdict))
	s.mu.Unlock()
	return Decision{Verdict: s.answer, Reason: "held by the test"}
}

// Every call of every class reaches the approver with the gate's
// proposal; it can refuse what the gate would allow, but cannot lift a
// refusal.
func TestApproverSeesEveryCall(t *testing.T) {
	inside, outside := t.TempDir(), t.TempDir()
	scope, _ := CorpusScope(inside)
	out, _ := FolderTarget("", outside)
	reg := testRegistry()
	in, _ := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(scope.Targets[0].Location)})
	outRead, _ := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(out.Location)})
	calls := []tool.CoreTool{
		in[0],
		reg.MustBind(fakeTool("board", nil), Binding{}),
		folderTarget{reg.MustBind(fakeTool("fetch", nil), Binding{}), scope.Targets[0]},
		folderTarget{reg.MustBind(fakeTool("act", nil), Binding{}), scope.Targets[0]},
		outRead[0],
		fakeTool("stray", nil),
	}
	for _, answer := range []Verdict{Allow, Refuse} {
		a := &seeAll{answer: answer}
		var allowed []string
		for _, ct := range calls {
			if res := call(t, Guard(ct, Default{Approver: a}, CallInfo{Scope: scope, Registry: reg})); !res.IsError {
				allowed = append(allowed, ct.Name())
			}
		}
		want := "read:allow board:allow fetch:ask act:ask read:refuse stray:refuse"
		if got := strings.Join(a.seen, " "); got != want {
			t.Fatalf("approver saw %q, want %q", got, want)
		}
		wantAllowed := "read board fetch act" // the two refusals stand
		if answer == Refuse {
			wantAllowed = ""
		}
		if got := strings.Join(allowed, " "); got != wantAllowed {
			t.Fatalf("answer %s: allowed %q, want %q", answer, got, wantAllowed)
		}
	}
}

// The gate's cost on a read tool's normal path, against the bare call.
func BenchmarkGuardOverhead(b *testing.B) {
	scope, _ := CorpusScope(b.TempDir())
	reg := testRegistry()
	ts, _ := reg.Resolve([]string{"read"}, Binding{Corpus: dirCorpus(scope.Targets[0].Location)})
	g := Guard(ts[0], Default{}, CallInfo{Scope: scope, Registry: reg})
	in := json.RawMessage(`{"x":"y"}`)
	tc := &tool.ToolContext{ToolUseID: "c1"}
	b.Run("bare", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			ts[0].Call(context.Background(), in, tc)
		}
	})
	b.Run("guarded", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			g.Call(context.Background(), in, tc)
		}
	})
}

// targeted is a raw tool that names a target per call.
type targeted struct {
	tool.CoreTool
	t Target
}

func (x targeted) CallTarget(json.RawMessage) (Target, error) { return x.t, nil }

// Nothing can replace a read-corpus tool's bound folder with a per-call
// target: not the tool inside the binding, not a wrapper outside it. A
// network tool's own per-call target is used.
func TestCallTargetCannotReplaceABoundFolder(t *testing.T) {
	inside, outside := t.TempDir(), t.TempDir()
	scope, _ := CorpusScope(inside)
	out, _ := FolderTarget("", outside)
	reg := testRegistry()
	var ran bool
	innerTargeter := reg.MustBind(targeted{fakeTool("read", &ran), scope.Targets[0]}, Binding{Corpus: dirCorpus(out.Location)})
	outerTargeter := folderTarget{reg.MustBind(fakeTool("read", &ran), Binding{Corpus: dirCorpus(out.Location)}), scope.Targets[0]}
	for name, ct := range map[string]tool.CoreTool{"inside the binding": innerTargeter, "outside the binding": outerTargeter} {
		res := call(t, Guard(ct, Default{}, CallInfo{Scope: scope, Registry: reg}))
		if !res.IsError || ran || !strings.Contains(res.Flatten(), "outside the run's scope") {
			t.Fatalf("%s: %q, ran %v", name, res.Flatten(), ran)
		}
	}
	// A network tool's own CallTarget is what the gate checks.
	rec := &recorder{}
	fetch := reg.MustBind(targeted{fakeTool("fetch", &ran), Target{Kind: TargetSite, Location: "example.com"}}, Binding{})
	res := call(t, Guard(fetch, Default{}, CallInfo{Scope: scope, Registry: reg, Record: rec.record}))
	if !res.IsError || ran || rec.req[0].Target == nil || rec.req[0].Target.Location != "example.com" {
		t.Fatalf("network: %q, %+v", res.Flatten(), rec.req)
	}
}

// A recorded definition is described as recorded and refused if called.
func TestRecordedDefinitionIsRefused(t *testing.T) {
	scope, _ := CorpusScope(t.TempDir())
	reg := testRegistry()
	var ran bool
	rt := reg.BindRecorded(fakeTool("read", &ran))
	b, ok := Describe(rt)
	if !ok || b.Descriptor.Provenance != Recorded || b.Descriptor.Class != ClassReadCorpus || len(b.Descriptor.SHA256) != 64 || b.Target != nil {
		t.Fatalf("described %+v %v", b, ok)
	}
	if _, registered := Identify(rt, reg); registered {
		t.Fatal("a recorded definition counted as registered")
	}
	res := call(t, Guard(rt, Default{Approver: &allowAll{}}, CallInfo{Scope: scope, Registry: reg}))
	if !res.IsError || ran || !strings.Contains(res.Flatten(), "recorded tool definition") {
		t.Fatalf("recorded: %q ran %v", res.Flatten(), ran)
	}
}

// A built-in launch tool is allowed today, and the approver sees it as its
// own class.
func TestLaunchClassAllowedAndVisible(t *testing.T) {
	reg := NewRegistry()
	reg.Register(Entry{Name: "post_goal", Class: ClassLaunch, Provenance: Builtin})
	var ran bool
	rec := &recorder{}
	a := &seeAll{answer: Allow}
	res := call(t, Guard(reg.MustBind(fakeTool("post_goal", &ran), Binding{}), Default{Approver: a}, CallInfo{Registry: reg, Record: rec.record}))
	if res.IsError || !ran || len(rec.got) != 0 {
		t.Fatalf("launch: %q ran %v rec %+v", res.Flatten(), ran, rec.got)
	}
	if len(a.seen) != 1 || a.seen[0] != "post_goal:allow" {
		t.Fatalf("approver saw %v", a.seen)
	}
}

func TestFrozenRegistryRefusesRegistration(t *testing.T) {
	reg := NewRegistry()
	reg.Register(Entry{Name: "a", Class: ClassBoard, Provenance: Builtin})
	reg.Freeze()
	if !reg.Frozen() {
		t.Fatal("not frozen")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("registered after Freeze")
			}
		}()
		reg.Register(Entry{Name: "b", Class: ClassBoard, Provenance: Builtin})
	}()
	if _, ok := reg.Lookup("a"); !ok {
		t.Fatal("lookup after Freeze")
	}
	// Other registries are unaffected.
	NewRegistry().Register(Entry{Name: "b", Class: ClassBoard, Provenance: Builtin})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("a recorded entry was registered")
			}
		}()
		NewRegistry().Register(Entry{Name: "r", Class: ClassBoard, Provenance: Recorded})
	}()
}
