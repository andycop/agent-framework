package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// fake is a provider whose reply to each request comes from reply.
type fake struct {
	mu    sync.Mutex
	n     int
	reply func(n int, req llm.CompletionRequest) ([]llm.StreamEvent, error)
}

func (f *fake) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	f.mu.Lock()
	n := f.n
	f.n++
	f.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		evs, err := f.reply(n, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (f *fake) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("not used")
}

func toolTurn(id, name, input string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEMessageStart, Usage: llm.Usage{InputTokens: 500}},
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEToolInputJSON, Text: input},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

func textTurn(s string) []llm.StreamEvent {
	return []llm.StreamEvent{{Type: llm.SETextDelta, Text: s}, {Type: llm.SEMessageDelta, StopReason: "end_turn"}, {Type: llm.SEMessageStop}}
}

func corpus(t *testing.T) *tools.Root {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "api.log"), []byte("INFO ok\nERROR disk full\nINFO ok\nERROR timeout\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// parent records a three-call run with model "m0": thinking plus list_dir,
// then read_file, then the answer.
func parent(t *testing.T, db *store.DB, root *tools.Root, extra map[string]any) store.Run {
	t.Helper()
	prov := &fake{reply: func(n int, _ llm.CompletionRequest) ([]llm.StreamEvent, error) {
		switch n {
		case 0:
			return append([]llm.StreamEvent{{Type: llm.SEThinkingDelta, Text: "list first"}}, toolTurn("c1", "list_dir", `{}`)...), nil
		case 1:
			return toolTurn("c2", "read_file", `{"path":"api.log","limit":10}`), nil
		}
		return textTurn("Two ERROR lines."), nil
	}}
	res, err := adapter.Run(context.Background(), adapter.Config{Provider: prov, Model: "m0", Store: db, Tools: root.Tools(),
		Task: "How many ERROR lines?", MaxTurns: 10, Extra: extra})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("parent: %s %v %v", res.Reason, err, res.Err)
	}
	r, err := db.GetRun(context.Background(), res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestPlanCrossProductUniformAxesAndThinkingDrop(t *testing.T) {
	db := openDB(t)
	p := parent(t, db, corpus(t), nil)
	rows, _ := db.Rows(context.Background(), p.ID)
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Models: []string{"m0", "m1"}, Temperatures: []float64{0, 0.7},
		Mode: adapter.ModeStep, Repeats: 2, Control: true, MaxRuns: 12}, p, rows, "http://u:pw@gw:4000/v1?key=k")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Runs) != 2*2*2+2 {
		t.Fatalf("runs = %d", len(plan.Runs))
	}
	want := append([]string(nil), AxisKeys...)
	sort.Strings(want)
	combos := map[string]int{}
	for i, r := range plan.Runs {
		var keys []string
		for k := range r.Axes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != strings.Join(want, ",") {
			t.Fatalf("run %d keys = %v", i, keys)
		}
		if r.Axes[AxisBaseURL] != "http://gw:4000/v1" || r.Axes[AxisPolicy] != "none" || r.Axes[AxisMode] != "step" ||
			r.Axes[AxisTargetTokens] != 0 || r.Axes[AxisContextWindow] != 0 {
			t.Fatalf("run %d axes = %v", i, r.Axes)
		}
		thinking := 0
		for _, row := range r.Seed {
			if row.Step >= 2 {
				t.Fatalf("seed row %s of step %d", row.ID, row.Step)
			}
			if row.Kind == ledger.KindThinking {
				thinking++
			}
		}
		switch r.Settings.Model {
		case "m0":
			if thinking != 1 || r.Axes[AxisDroppedThinking] != 0 {
				t.Fatalf("same model must keep thinking: %d %v", thinking, r.Axes)
			}
		case "m1":
			if thinking != 0 || r.Axes[AxisDroppedThinking] != 1 {
				t.Fatalf("new model must drop thinking: %d %v", thinking, r.Axes)
			}
		}
		if r.Control {
			if r.Axes[AxisControl] != true || r.Axes[AxisModel] != "m0" || r.Axes[AxisTemperature] != nil {
				t.Fatalf("control axes = %v", r.Axes)
			}
			continue
		}
		combos[fmt.Sprintf("%v/%v", r.Axes[AxisModel], r.Axes[AxisTemperature])]++
	}
	if len(combos) != 4 {
		t.Fatalf("combinations = %v", combos)
	}
	for c, n := range combos {
		if n != 2 {
			t.Fatalf("combination %s has %d repeats", c, n)
		}
	}
}

func TestPlanRefusals(t *testing.T) {
	db := openDB(t)
	p := parent(t, db, corpus(t), nil)
	rows, _ := db.Rows(context.Background(), p.ID)
	base := Spec{From: p.ID, At: 2, Mode: adapter.ModeStep, Repeats: 1, MaxRuns: 12}
	weird := p
	weird.Policy = "homemade(x=1)"
	for _, tc := range []struct {
		name string
		edit func(*Spec)
		run  store.Run
		want string
	}{
		{"too many", func(s *Spec) { s.Models = []string{"a", "b"}; s.Repeats = 2; s.MaxRuns = 3 }, p, "4 planned, --max-runs is 3"},
		{"at zero", func(s *Spec) { s.At = 0 }, p, "--at must be at least 1"},
		{"after the end", func(s *Spec) { s.At = 4 }, p, "cannot fork run"},
		{"bad mode", func(s *Spec) { s.Mode = "sideways" }, p, "--mode"},
		{"no repeats", func(s *Spec) { s.Repeats = 0 }, p, "--repeats"},
		{"unknown policy", func(s *Spec) { s.Policies = []string{"nope"} }, p, "unknown policy"},
		{"unrebuildable parent policy", func(*Spec) {}, weird, "pass --policy"},
		{"control needs the parent policy", func(s *Spec) { s.Policies = []string{"none"}; s.Control = true }, weird, "pass --policy"},
	} {
		s := base
		tc.edit(&s)
		if _, err := NewPlan(s, tc.run, rows, "http://gw/v1"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	// Naming the policy works even when the parent's cannot be rebuilt.
	s := base
	s.Policies = []string{"mask"}
	plan, err := NewPlan(s, weird, rows, "http://gw/v1")
	if err != nil || plan.Runs[0].Axes[AxisPolicy] != "mask(keep=3)" {
		t.Fatalf("plan = %+v, %v", plan.Runs, err)
	}
	if _, err := NewPlan(Spec{From: p.ID, At: 2, Mode: adapter.ModeStep, Repeats: 1, MaxRuns: 1, Models: []string{"a", "b"}}, p, rows, ""); !errors.Is(err, ErrTooManyRuns) {
		t.Fatalf("not ErrTooManyRuns: %v", err)
	}
}

func TestParentPolicy(t *testing.T) {
	keep := policy.Options{MaskKeep: 5}
	for _, tc := range []struct {
		display string
		pc      ParentConfig
		name    string
		keep    int
	}{
		{"none", ParentConfig{}, "none", 0},
		{"mask(keep=2)", ParentConfig{}, "mask", 2},
		{"anything", ParentConfig{PolicyName: "mask", PolicyOptions: &keep}, "mask", 5},
	} {
		name, opts, err := ParentPolicy(store.Run{Policy: tc.display}, tc.pc)
		if err != nil || name != tc.name || opts.MaskKeep != tc.keep {
			t.Errorf("%s: %s %+v %v", tc.display, name, opts, err)
		}
	}
}

func TestActions(t *testing.T) {
	row := func(step int, role llm.Role, b llm.ContentBlock) ledger.Row {
		return ledger.Row{Step: step, Role: role, Kind: ledger.KindOf(b), Block: b}
	}
	use := func(id, name, in string) llm.ContentBlock {
		return llm.ContentBlock{Type: llm.BlockToolUse, ID: id, Name: name, Input: json.RawMessage(in)}
	}
	a := ActionAt([]ledger.Row{
		row(1, llm.RoleAssistant, use("x", "grep", `{"pattern":"ERROR","path":"a"}`)),
		row(2, llm.RoleAssistant, llm.ContentBlock{Type: llm.BlockThinking, Thinking: "hm"}),
		row(2, llm.RoleAssistant, llm.TextBlock("Looking.")),
		row(2, llm.RoleAssistant, use("c9", "grep", `{ "path": "a", "pattern": "ERROR" }`)),
		row(2, llm.RoleUser, llm.ToolResultText("c9", "hit", false)),
	}, 2)
	b := ActionAt([]ledger.Row{row(2, llm.RoleAssistant, use("other-id", "grep", `{"pattern":"ERROR","path":"a"}`))}, 2)
	if a.Missing || len(a.Tools) != 1 || a.Tools[0].Args != `{"path":"a","pattern":"ERROR"}` || a.Text != "Looking." {
		t.Fatalf("a = %+v", a)
	}
	if !a.Equal(b) || !b.Equal(a) {
		t.Fatal("same call with other id, key order and spacing not equal")
	}
	c := ActionAt([]ledger.Row{row(2, llm.RoleAssistant, use("c", "grep", `{"pattern":"WARN","path":"a"}`))}, 2)
	if a.Equal(c) {
		t.Fatal("different arguments compared equal")
	}
	t1 := ActionAt([]ledger.Row{row(3, llm.RoleAssistant, llm.TextBlock("  Two.  "))}, 3)
	t2 := ActionAt([]ledger.Row{row(3, llm.RoleAssistant, llm.TextBlock("Two."))}, 3)
	if !t1.Equal(t2) || t1.Equal(a) || t1.Summary(0) != "text: Two." {
		t.Fatalf("text actions: %+v %+v", t1, t2)
	}
	none := ActionAt(nil, 5)
	if !none.Missing || none.Equal(none) || none.Summary(0) != "(no reply recorded)" {
		t.Fatalf("missing = %+v", none)
	}
	if s := a.Summary(10); s != `grep {"pat...` {
		t.Fatalf("summary = %q", s)
	}
}

// byModel answers like the parent at call 2 for model "m0" and "same", with
// another tool call for "diff", and fails for "broken".
func byModel(groupCheck func() error) func(baseURL, model string) (llm.Provider, error) {
	return func(baseURL, model string) (llm.Provider, error) {
		return &fake{reply: func(n int, req llm.CompletionRequest) ([]llm.StreamEvent, error) {
			if err := groupCheck(); err != nil {
				return nil, err
			}
			switch model {
			case "broken":
				return nil, errors.New("server on fire")
			case "diff":
				if n == 0 {
					return toolTurn("k1", "grep", `{"pattern":"ERROR"}`), nil
				}
			default:
				if n == 0 {
					return toolTurn("k1", "read_file", `{"limit":10,"path":"api.log"}`), nil
				}
			}
			return textTurn("2"), nil
		}}, nil
	}
}

func TestExecuteStepGroup(t *testing.T) {
	for _, parallel := range []int{1, 3} {
		t.Run(fmt.Sprintf("parallel=%d", parallel), func(t *testing.T) {
			ctx := context.Background()
			db := openDB(t)
			root := corpus(t)
			p := parent(t, db, root, nil)
			rows, _ := db.Rows(ctx, p.ID)
			plan, err := NewPlan(Spec{From: p.ID, At: 2, Models: []string{"same", "diff", "broken"}, Mode: adapter.ModeStep,
				Repeats: 1, Control: true, Label: "models", MaxRuns: 12}, p, rows, "http://gw:4000/v1")
			if err != nil {
				t.Fatal(err)
			}
			// Every model call first checks that the group row already exists.
			groupCheck := func() error {
				if _, err := db.GetGroup(ctx, "gtest"); err != nil {
					return fmt.Errorf("group row missing when a run started: %w", err)
				}
				return nil
			}
			var events []string
			group, outs, err := Execute(ctx, plan, Options{
				Store: db, NewProvider: byModel(groupCheck), Tools: root.Tools(), Parallel: parallel,
				RunIDBase: "f", GroupID: "gtest",
				OnGroup: func(g store.Group) { events = append(events, "group "+g.ID) },
				OnDone:  func(o Outcome) { events = append(events, "done "+o.RunID) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if group.ID != "gtest" || len(outs) != 4 || len(events) != 5 || events[0] != "group gtest" {
				t.Fatalf("group=%+v outcomes=%d events=%v", group, len(outs), events)
			}
			g, err := db.GetGroup(ctx, "gtest")
			if err != nil || g.ParentRunID != p.ID || g.ForkStep != 2 || g.Label != "models" || !strings.Contains(g.SpecJSON, `"planned_runs":4`) {
				t.Fatalf("group row = %+v, %v", g, err)
			}
			byModel := map[string]Outcome{}
			for _, o := range outs {
				key := o.Planned.Settings.Model
				if o.Planned.Control {
					key = "control"
				}
				byModel[key] = o
			}
			if o := byModel["same"]; o.Result.Reason != adapter.ReasonStepComplete || o.SameAsParent == nil || !*o.SameAsParent {
				t.Fatalf("same: %+v", o)
			}
			if o := byModel["control"]; o.SameAsParent == nil || !*o.SameAsParent || o.Planned.Settings.Model != "m0" {
				t.Fatalf("control: %+v", o)
			}
			if o := byModel["diff"]; o.SameAsParent == nil || *o.SameAsParent || o.Action.Tools[0].Name != "grep" {
				t.Fatalf("diff: %+v", o)
			}
			broken := byModel["broken"]
			if broken.SameAsParent != nil || !broken.Action.Missing || broken.Result.Reason != "model_error" {
				t.Fatalf("broken: %+v", broken)
			}
			// The failed run is recorded with its error, in the group.
			br, err := db.GetRun(ctx, broken.RunID)
			if err != nil || br.GroupID != "gtest" || !strings.Contains(br.Error, "server on fire") || br.EndedAt.IsZero() {
				t.Fatalf("broken run row = %+v, %v", br, err)
			}

			gv, err := LoadGroup(ctx, db, "gtest")
			if err != nil {
				t.Fatal(err)
			}
			if !gv.ParentFound || gv.ParentAction.Tools[0].Name != "read_file" || len(gv.Runs) != 4 {
				t.Fatalf("view = %+v", gv)
			}
			if strings.Join(gv.AxisKeys, ",") != strings.Join(AxisKeys, ",") {
				t.Fatalf("axis keys = %v", gv.AxisKeys)
			}
			if strings.Join(gv.Varied, ",") != "model,control,dropped_thinking_rows" {
				t.Fatalf("varied = %v", gv.Varied)
			}
			sames := 0
			for _, rv := range gv.Runs {
				if rv.Run.Mode != adapter.ModeStep || rv.Run.ForkStep != 2 || len(rv.Axes) != len(AxisKeys) {
					t.Fatalf("run view = %+v", rv)
				}
				if rv.SameAsParent != nil && *rv.SameAsParent {
					sames++
				}
			}
			if sames != 2 {
				t.Fatalf("%d runs match the parent, want 2", sames)
			}
		})
	}
}

func TestExecuteForwardReexecutesTools(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	p := parent(t, db, root, map[string]any{"policy_name": "mask", "policy_options": policy.Options{MaskKeep: 1}})
	rows, _ := db.Rows(ctx, p.ID)
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Models: []string{"diff"}, Mode: adapter.ModeForward, Repeats: 1, MaxRuns: 12},
		p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Runs[0].Axes[AxisPolicy] != "mask(keep=1)" {
		t.Fatalf("parent policy options not reused: %v", plan.Runs[0].Axes)
	}
	_, outs, err := Execute(ctx, plan, Options{Store: db, NewProvider: byModel(func() error { return nil }), Tools: root.Tools(),
		Root: root.Dir(), WorkingDir: root.Dir()})
	if err != nil {
		t.Fatal(err)
	}
	o := outs[0]
	if o.Result.Reason != "completed" || o.Result.Calls != 2 {
		t.Fatalf("outcome = %+v", o.Result)
	}
	got, _ := db.Rows(ctx, o.RunID)
	var result string
	for _, r := range got {
		if r.Kind == ledger.KindToolResult && r.CallID == "k1" {
			result = r.Text()
		}
	}
	if !strings.Contains(result, "ERROR disk full") || !strings.Contains(result, "ERROR timeout") {
		t.Fatalf("grep did not run against the root: %q", result)
	}
	run, _ := db.GetRun(ctx, o.RunID)
	if !strings.Contains(run.ConfigJSON, `"root":`+mustJSON(root.Dir())) || !strings.Contains(run.ConfigJSON, `"policy_name":"mask"`) {
		t.Fatalf("config = %s", run.ConfigJSON)
	}
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestJoinGroup(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	p := parent(t, db, root, nil)
	rows, _ := db.Rows(ctx, p.ID)
	mk := func(at int, group string) Plan {
		plan, err := NewPlan(Spec{From: p.ID, At: at, Mode: adapter.ModeStep, Repeats: 1, GroupID: group, MaxRuns: 12}, p, rows, "http://gw/v1")
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	opts := Options{Store: db, NewProvider: byModel(func() error { return nil }), Tools: root.Tools(), GroupID: "g1", RunIDBase: "a"}
	if _, _, err := Execute(ctx, mk(2, ""), opts); err != nil {
		t.Fatal(err)
	}
	opts.RunIDBase = "b"
	if _, _, err := Execute(ctx, mk(2, "g1"), opts); err != nil {
		t.Fatal(err)
	}
	if runs, _ := db.GroupRuns(ctx, "g1", 10); len(runs) != 2 {
		t.Fatalf("joined group has %d runs", len(runs))
	}
	opts.RunIDBase = "c"
	if _, outs, err := Execute(ctx, mk(3, "g1"), opts); err == nil || !strings.Contains(err.Error(), "at call 2, not run") || len(outs) != 0 {
		t.Fatalf("mismatched join: %v", err)
	}
	if _, _, err := Execute(ctx, mk(2, "nope"), opts); err == nil || !strings.Contains(err.Error(), `no group "nope"`) {
		t.Fatalf("unknown group: %v", err)
	}
	if runs, _ := db.GroupRuns(ctx, "g1", 10); len(runs) != 2 {
		t.Fatalf("a refused join added runs: %d", len(runs))
	}
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://u:p@h:1/v1?key=x#f":   "http://h:1/v1",
		"http://gateway.example:4000": "http://gateway.example:4000",
		"":                            "",
	} {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q", in, got)
		}
	}
}

func TestCancelSkipsRunsNotStarted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := openDB(t)
	root := corpus(t)
	p := parent(t, db, root, nil)
	rows, _ := db.Rows(ctx, p.ID)
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Mode: adapter.ModeStep, Repeats: 4, MaxRuns: 12}, p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	_, outs, err := Execute(ctx, plan, Options{Store: db, NewProvider: byModel(func() error { return nil }), Tools: root.Tools(),
		GroupID: "gc", OnDone: func(Outcome) { cancel() }})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 1 || outs[0].Planned.Repeat != 1 {
		t.Fatalf("outcomes = %d", len(outs))
	}
	if runs, _ := db.GroupRuns(context.Background(), "gc", 10); len(runs) != 1 {
		t.Fatalf("%d runs recorded after cancelling", len(runs))
	}
}

func TestPolicyOverridesAndAuxModel(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	p := parent(t, db, root, map[string]any{"aux_model": "tiny"})
	rows, _ := db.Rows(ctx, p.ID)
	keep := 2
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Policies: []string{"summarise", "mask"}, MaskKeep: &keep,
		PolicyOverrides: policy.Options{SummariseMaxTokens: 99, MaskKeep: 7}, Mode: adapter.ModeStep, Repeats: 1,
		Control: true, MaxRuns: 12}, p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, r := range plan.Runs {
		key := r.Settings.PolicyName
		if r.Control {
			key = "control"
		}
		labels[key] = r.Axes[AxisPolicy].(string)
		if r.Settings.AuxModel != "tiny" { // the parent's, since --aux-model was not given
			t.Fatalf("%s aux model = %q", key, r.Settings.AuxModel)
		}
	}
	// Overrides reach every non-control run (MaskKeep only through its own
	// field); the control keeps the parent's settings.
	if labels["summarise"] != "summarise(max_tokens=99)" || labels["mask"] != "mask(keep=2)" || labels["control"] != "none" {
		t.Fatalf("labels = %v", labels)
	}

	plan, err = NewPlan(Spec{From: p.ID, At: 2, AuxModel: "small", Mode: adapter.ModeStep, Repeats: 1, Control: true, MaxRuns: 12},
		p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Runs[0].Settings.AuxModel != "small" || plan.Runs[1].Settings.AuxModel != "tiny" {
		t.Fatalf("aux models = %q (fork), %q (control)", plan.Runs[0].Settings.AuxModel, plan.Runs[1].Settings.AuxModel)
	}
	var asked []string
	var mu sync.Mutex
	newProv := byModel(func() error { return nil })
	_, outs, err := Execute(ctx, plan, Options{Store: db, Tools: root.Tools(), NewProvider: func(u, m string) (llm.Provider, error) {
		mu.Lock()
		asked = append(asked, m)
		mu.Unlock()
		return newProv(u, m)
	}})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(asked)
	if strings.Join(asked, ",") != "m0,small,tiny" {
		t.Fatalf("clients built for %v", asked)
	}
	run, _ := db.GetRun(ctx, outs[0].RunID)
	if !strings.Contains(run.ConfigJSON, `"aux_model":"small"`) {
		t.Fatalf("config = %s", run.ConfigJSON)
	}
}
