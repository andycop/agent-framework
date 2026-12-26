package adapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// resultText returns the text of the tool result for call id.
func resultText(t *testing.T, rows []ledger.Row, id string) (string, bool) {
	t.Helper()
	for _, r := range rows {
		if r.Kind == ledger.KindToolResult && r.CallID == id {
			return r.Text(), r.Block.IsError
		}
	}
	t.Fatalf("no result for %s", id)
	return "", false
}

// netTool is a stand-in for a tool that would reach the network. It must
// never run.
func netTool(name string, ran *int) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name: name, Description: "would fetch a page", Schema: map[string]any{"type": "object"},
		ReadOnly: func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
			*ran++
			return tool.Text("fetched"), nil
		},
	})
}

// Through a whole run: a network-class and an acting-class tool are refused
// before they run, the model is told why, each refusal is recorded, and the
// run's record lists every tool with its class and provenance.
func TestGateRefusesNetworkAndActingToolsInARun(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	reg := capability.NewRegistry()
	reg.Register(capability.Entry{Name: "fetch_page", Class: capability.ClassNetwork, Provenance: capability.Builtin})
	reg.Register(capability.Entry{Name: "restart_service", Class: capability.ClassAct, Provenance: capability.Builtin})
	reg.Register(capability.Entry{Name: "read_file", Class: capability.ClassReadCorpus, Provenance: capability.Builtin})
	var ran int
	fetch := reg.MustBind(netTool("fetch_page", &ran), capability.Binding{})
	act := reg.MustBind(netTool("restart_service", &ran), capability.Binding{})
	read := reg.MustBind(root.ReadFile(), capability.Binding{Corpus: root})

	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "fetch_page", `{}`}, call{"c2", "restart_service", `{}`}, call{"c3", "read_file", `{"path":"api.log","limit":2}`}),
		textTurn("done"),
	}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: []tool.CoreTool{fetch, act, read}, Task: "t", MaxTurns: 5,
		ToolRegistry: reg, WorkingDir: root.Dir()})
	if err != nil || res.Err != nil {
		t.Fatalf("run: %v %v", err, res.Err)
	}
	if ran != 0 {
		t.Fatalf("a refused tool ran %d times", ran)
	}
	rows, _ := db.Rows(ctx, res.RunID)
	for _, id := range []string{"c1", "c2"} {
		text, isErr := resultText(t, rows, id)
		if !isErr || !strings.HasPrefix(text, capability.RefusedPrefix) || !strings.Contains(text, "must name the target") {
			t.Fatalf("%s: %q (error %v)", id, text, isErr)
		}
	}
	if text, isErr := resultText(t, rows, "c3"); isErr || !strings.Contains(text, "INFO") {
		t.Fatalf("read_file in scope: %q (error %v)", text, isErr)
	}
	gd, err := db.GateDecisions(ctx, res.RunID)
	if err != nil || len(gd) != 2 {
		t.Fatalf("gate decisions = %+v, %v", gd, err)
	}
	classes := map[string]string{}
	for _, d := range gd {
		if d.Verdict != "refuse" || d.Provenance != "builtin" {
			t.Fatalf("decision %+v", d)
		}
		classes[d.CallID] = d.Class
	}
	if classes["c1"] != "network" || classes["c2"] != "act" {
		t.Fatalf("classes = %v", classes)
	}
	p, err := db.RunProvenance(ctx, res.RunID)
	if err != nil || len(p.Components) != 4 {
		t.Fatalf("provenance = %+v, %v", p, err)
	}
	want := []store.Component{
		{Kind: "policy", Name: "none", Provenance: "builtin"},
		{Kind: "tool", Name: "fetch_page", Class: "network", Provenance: "builtin"},
		{Kind: "tool", Name: "restart_service", Class: "act", Provenance: "builtin"},
		{Kind: "tool", Name: "read_file", Class: "read_corpus", Provenance: "builtin"},
	}
	for i, w := range want {
		g := p.Components[i]
		if g.Kind != w.Kind || g.Name != w.Name || g.Class != w.Class || g.Provenance != w.Provenance {
			t.Fatalf("component %d = %+v, want %+v", i, g, w)
		}
		if g.Kind == "tool" && len(g.SHA256) != 64 {
			t.Fatalf("component %d has no definition hash: %+v", i, g)
		}
	}
	if len(p.Scope) != 1 || p.Scope[0].Kind != "folder" || p.Scope[0].Location != root.Dir() {
		t.Fatalf("scope = %+v", p.Scope)
	}
}

// A file tool bound to a folder outside the run's scope is refused, even
// though the tool itself would confine reads to its own folder.
func TestGateRefusesAToolOutsideTheScope(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	other := t.TempDir()
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}),
		textTurn("done"),
	}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), Task: "t", MaxTurns: 5, WorkingDir: other})
	if err != nil || res.Err != nil {
		t.Fatalf("run: %v %v", err, res.Err)
	}
	rows, _ := db.Rows(ctx, res.RunID)
	text, isErr := resultText(t, rows, "c1")
	if !isErr || !strings.Contains(text, "outside the run's scope") || strings.Contains(text, root.Dir()) {
		t.Fatalf("list_dir outside scope: %q (error %v)", text, isErr)
	}
	gd, _ := db.GateDecisions(ctx, res.RunID)
	if len(gd) != 1 || gd[0].Tool != "list_dir" || gd[0].Class != "read_corpus" || !strings.Contains(gd[0].Target, root.Dir()) {
		t.Fatalf("gate decisions = %+v", gd)
	}
	// An explicit scope wins over WorkingDir.
	sc, err := capability.CorpusScope(root.Dir())
	if err != nil {
		t.Fatal(err)
	}
	prov = &scripted{turns: [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("done")}}
	res, err = Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), Task: "t", MaxTurns: 5, WorkingDir: other, Scope: sc})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ = db.Rows(ctx, res.RunID)
	if text, isErr := resultText(t, rows, "c1"); isErr {
		t.Fatalf("explicit scope: %q", text)
	}
	// An allowed read writes no gate row.
	if gd, _ := db.GateDecisions(ctx, res.RunID); len(gd) != 0 {
		t.Fatalf("allowed call recorded: %+v", gd)
	}
}

// A tool that did not come out of a registry is refused and recorded as
// unregistered; the tools from package tools are registered, and a run with
// them records their provenance and, with no WorkingDir, their folder as
// its scope.
func TestUnregisteredToolRefusedAndBuiltinsRecorded(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	var ran int
	stray := netTool("stray", &ran)
	ts := append(root.Tools(), stray)
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "stray", `{}`}, call{"c2", "grep", `{"pattern":"ERROR"}`}),
		textTurn("done"),
	}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Policy: policy.Mask{Keep: 2}, Tools: ts, Task: "t", MaxTurns: 5})
	if err != nil || res.Err != nil {
		t.Fatalf("run: %v %v", err, res.Err)
	}
	rows, _ := db.Rows(ctx, res.RunID)
	if text, isErr := resultText(t, rows, "c1"); !isErr || !strings.Contains(text, "not in the tool registry") || ran != 0 {
		t.Fatalf("stray: %q ran %d", text, ran)
	}
	if text, isErr := resultText(t, rows, "c2"); isErr || !strings.Contains(text, "ERROR") {
		t.Fatalf("grep: %q", text)
	}
	gd, _ := db.GateDecisions(ctx, res.RunID)
	if len(gd) != 1 || gd[0].Provenance != UnregisteredTool {
		t.Fatalf("gate decisions = %+v", gd)
	}
	p, _ := db.RunProvenance(ctx, res.RunID)
	if len(p.Components) != 5 || p.Components[0].Name != "mask(keep=2)" || p.Components[4].Provenance != UnregisteredTool {
		t.Fatalf("components = %+v", p.Components)
	}
	for _, c := range p.Components[1:4] {
		if c.Class != string(capability.ClassReadCorpus) || c.Provenance != string(capability.Builtin) || len(c.SHA256) != 64 {
			t.Fatalf("builtin tool component %+v", c)
		}
	}
	if len(p.Scope) != 1 || p.Scope[0].Location != root.Dir() {
		t.Fatalf("scope = %+v", p.Scope)
	}
}

// The gate changes nothing the model is sent: the recorded definitions
// are the tools' own.
func TestGateKeepsToolDefinitions(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r := fixtureRoot(t)
	ts, err := tools.Select(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := []tool.CoreTool{r.ReadFile(), r.Grep(), r.ListDir(), r.Glob(), r.FileInfo(), r.Tail()}
	res, err := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("ok")}}, Store: db, Tools: ts, Task: "t", MaxTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	var conf struct {
		Schemas []llm.ToolSchema `json:"tool_schemas"`
	}
	if err := json.Unmarshal([]byte(run.ConfigJSON), &conf); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(tool.NewRegistry(raw...).Schemas())
	got, _ := json.Marshal(conf.Schemas)
	var w, g any
	json.Unmarshal(want, &w)
	json.Unmarshal(got, &g)
	wb, _ := json.Marshal(w)
	gb, _ := json.Marshal(g)
	if string(wb) != string(gb) {
		t.Fatalf("recorded definitions differ from the raw tools'\nwant %s\n got %s", wb, gb)
	}
}

// A step fork's schema-only tools copied from a recorded run are recorded
// as such, not as built in.
func TestRecordedDefinitionsInTheRunRecord(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	rec := capability.Tools.BindRecorded(netTool("read_file", new(int)))
	res, err := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("ok")}}, Store: db,
		Tools: []tool.CoreTool{rec}, Task: "t", MaxTurns: 2, Mode: ModeStep})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := db.RunProvenance(ctx, res.RunID)
	if len(p.Components) != 2 || p.Components[1].Provenance != string(capability.Recorded) ||
		p.Components[1].Class != string(capability.ClassReadCorpus) || len(p.Components[1].SHA256) != 64 {
		t.Fatalf("components = %+v", p.Components)
	}
}
