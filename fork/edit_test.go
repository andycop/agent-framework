package fork

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// The parent (see parent) has, before call 3:
//
//	r0 user task | r1 thinking, r2 tool_use c1 | r3 tool_result c1 | r4 tool_use c2 | r5 tool_result c2
func editSeed(t *testing.T) (*store.DB, store.Run, []ledger.Row) {
	t.Helper()
	db := openDB(t)
	p := parent(t, db, corpus(t), nil)
	rows, _ := db.Rows(context.Background(), p.ID)
	return db, p, seedRows(rows, 3)
}

func mustEdit(t *testing.T, js string) Edit {
	t.Helper()
	e, err := ParseEdit([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// shape renders rows as "msg:role:kind:id[edit]" for comparison.
func shape(rows []ledger.Row) string {
	var parts []string
	for _, r := range rows {
		s := r.ID
		if s == "" {
			s = "+"
		}
		if r.Edit != "" {
			s += "[" + r.Edit + "]"
		}
		parts = append(parts, string(r.Role[0])+string(rune('0'+r.Msg))+":"+s)
	}
	return strings.Join(parts, " ")
}

func TestApplyEditOperations(t *testing.T) {
	_, _, seed := editSeed(t)
	before := ledger.CloneRows(seed)
	for _, tc := range []struct {
		name, edit, shape string
		check             func(t *testing.T, rows []ledger.Row, eff EditEffect)
	}{
		{"drop_pair joins the assistant turns around it", `{"name":"a","ops":[{"op":"drop_pair","row":"r3"}]}`,
			"u0:r0 a1:r1 a1:r4 u2:r5", func(t *testing.T, _ []ledger.Row, eff EditEffect) {
				if strings.Join(eff.Dropped, ",") != "r3,r2" || eff.TokensAfter >= eff.TokensBefore {
					t.Fatalf("effect %+v", eff)
				}
			}},
		{"drop a whole exchange", `{"name":"a","ops":[{"op":"drop","rows":["r4","r5"]}]}`, "u0:r0 a1:r1 a1:r2 u2:r3", nil},
		{"replace a tool result", `{"name":"a","ops":[{"op":"replace_text","row":"r5","text":"1\tERROR only"}]}`,
			"u0:r0 a1:r1 a1:r2 u2:r3 a3:r4 u4:r5[replaced]", func(t *testing.T, rows []ledger.Row, _ EditEffect) {
				b := rows[5].Block
				if b.Type != llm.BlockToolResult || b.ToolUseID != "c2" || len(b.Content) != 1 || b.Content[0].Text != "1\tERROR only" {
					t.Fatalf("block %+v", b)
				}
			}},
		{"truncate", `{"name":"a","ops":[{"op":"truncate","row":"r5","chars":9}]}`,
			"u0:r0 a1:r1 a1:r2 u2:r3 a3:r4 u4:r5[truncated]", func(t *testing.T, rows []ledger.Row, _ EditEffect) {
				if got := rows[5].Text(); !strings.HasPrefix(got, "1\tINFO ok\n[truncated by a context edit: 9 of ") {
					t.Fatalf("text %q", got)
				}
			}},
		{"insert after a turn's results", `{"name":"a","ops":[{"op":"insert_user","after":"r3","text":"Only read api.log."}]}`,
			"u0:r0 a1:r1 a1:r2 u2:r3 u2:+[inserted] a3:r4 u4:r5", func(t *testing.T, rows []ledger.Row, eff EditEffect) {
				if rows[4].Origin != "" || rows[4].Step != 1 || rows[4].Text() != "Only read api.log." || eff.InsertedAfter[0] != "r3" {
					t.Fatalf("inserted %+v %+v", rows[4], eff)
				}
			}},
		{"insert after the task", `{"name":"a","ops":[{"op":"insert_user","after":"r0","text":"Be brief."}]}`,
			"u0:r0 u0:+[inserted] a1:r1 a1:r2 u2:r3 a3:r4 u4:r5", nil},
		{"task note and a second change to a row", `{"name":"a","ops":[{"op":"task_note","text":"Count only ERROR."},{"op":"replace_text","row":"r0","text":"How many lines?"},{"op":"task_note","text":"Again."}]}`,
			"u0:r0[noted,replaced] a1:r1 a1:r2 u2:r3 a3:r4 u4:r5", func(t *testing.T, rows []ledger.Row, _ EditEffect) {
				if rows[0].Text() != "How many lines?\n\nAgain." {
					t.Fatalf("task %q", rows[0].Text())
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, eff, err := ApplyEdit(seed, mustEdit(t, tc.edit), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := shape(rows); got != tc.shape {
				t.Fatalf("shape %s, want %s", got, tc.shape)
			}
			if err := adapter.CheckSeed(rows, 3, false); err != nil {
				t.Fatalf("edited seed fails CheckSeed: %v", err)
			}
			if err := checkEditedHistory(rows); err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, rows, eff)
			}
		})
	}
	if !reflect.DeepEqual(seed, before) {
		t.Fatal("ApplyEdit changed its input")
	}
}

func TestApplyEditRefusals(t *testing.T) {
	_, _, seed := editSeed(t)
	for edit, want := range map[string]string{
		`{"name":"a","ops":[{"op":"drop","rows":["r4"]}]}`:                                          `op 1 (drop): row r4 is a tool_use; dropping it without row r5 would break the tool call's pairing`,
		`{"name":"a","ops":[{"op":"drop","rows":["r0"]}]}`:                                          `op 1 (drop): row r0 is the task and cannot be dropped`,
		`{"name":"a","ops":[{"op":"drop","rows":["r9"]}]}`:                                          `op 1 (drop): no row r9 before the fork step`,
		`{"name":"a","ops":[{"op":"drop_pair","row":"r2"},{"op":"truncate","row":"r3","chars":2}]}`: `op 2 (truncate): row r3 was dropped by op 1`,
		`{"name":"a","ops":[{"op":"drop_pair","row":"r1"}]}`:                                        `op 1 (drop_pair): row r1 is a thinking row, not a tool_use or tool_result`,
		`{"name":"a","ops":[{"op":"replace_text","row":"r2","text":"x"}]}`:                          `op 1 (replace_text): row r2 is a tool_use row; only text and tool_result rows`,
		`{"name":"a","ops":[{"op":"truncate","row":"r3","chars":500}]}`:                             `op 1 (truncate): row r3 has`,
		// Between a tool call and its result: the text would precede the
		// result in the joined user message.
		`{"name":"a","ops":[{"op":"insert_user","after":"r2","text":"x"}]}`: `tool_result row r3 comes after text in its message`,
		`{"name":"a","ops":[{"op":"insert_user","after":"r4","text":"x"}]}`: `tool_result row r5 comes after text in its message`,
		`{"name":"a","ops":[{"op":"drop","rows":["r2","r3","r4","r5"]}]}`:   `must end with a user message`,
	} {
		_, _, err := ApplyEdit(seed, mustEdit(t, edit), nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s:\n got %v\nwant %s", edit, err, want)
		}
	}
	for js, want := range map[string]string{
		`{"name":"a","ops":[{"op":"drop","rows":["r1"],"text":"x"}]}`: "does not use",
		`{"name":"a","ops":[{"op":"explode"}]}`:                       "unknown operation",
		`{"name":"a","ops":[{"row":"r1"}]}`:                           `"op" is required`,
		`{"name":"a","ops":[]}`:                                       "no operations",
		`{"name":"none","ops":[{"op":"task_note","text":"x"}]}`:       "reserved",
		`{"name":"a b","ops":[{"op":"task_note","text":"x"}]}`:        "must be 1 to 64",
		`{"name":"a","ops":[{"op":"task_note","text":"  "}]}`:         "text is empty",
		`{"name":"a","ops":[{"op":"truncate","row":"r1"}]}`:           `"chars" must be at least 1`,
		`{"name":"a","oops":1,"ops":[{"op":"task_note","text":"x"}]}`: "unknown field",
		`{"name":"a","ops":[{"op":"task_note","text":"x"}]} {}`:       "more than one JSON value",
	} {
		if _, err := ParseEdit([]byte(js)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", js, err, want)
		}
	}
}

// capture records every request; it answers with text, and in forward mode
// with a tool call first.
type capture struct {
	mu   sync.Mutex
	reqs map[string][]llm.CompletionRequest // by model
}

func (c *capture) provider(model string, toolFirst bool) llm.Provider {
	return &fake{reply: func(n int, req llm.CompletionRequest) ([]llm.StreamEvent, error) {
		c.mu.Lock()
		c.reqs[model] = append(c.reqs[model], req)
		c.mu.Unlock()
		if toolFirst && n == 0 {
			return toolTurn("k1", "read_file", `{"path":"api.log"}`), nil
		}
		return textTurn("answer"), nil
	}}
}

func TestEditedForks(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{adapter.ModeStep, adapter.ModeForward} {
		t.Run(mode, func(t *testing.T) {
			db := openDB(t)
			root := corpus(t)
			p := parent(t, db, root, nil)
			parentRows, _ := db.Rows(ctx, p.ID)
			edits := []Edit{
				mustEdit(t, `{"name":"no-listing","note":"as if the listing never happened","ops":[{"op":"drop_pair","row":"r2"}]}`),
				mustEdit(t, `{"name":"hint","ops":[{"op":"replace_text","row":"r5","text":"1\tERROR disk full"},{"op":"insert_user","after":"r5","text":"Answer in one word."}]}`),
			}
			plan, err := NewPlan(Spec{From: p.ID, At: 3, Mode: mode, Repeats: 1, Control: true, Edits: edits, Models: []string{"m0", "m1"},
				MaxRuns: 12}, p, parentRows, "http://gw/v1")
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Runs) != 5 {
				t.Fatalf("%d runs planned", len(plan.Runs))
			}
			// Uniform axes: every run has every key.
			keys := func(m map[string]any) string {
				var ks []string
				for k := range m {
					ks = append(ks, k)
				}
				sort.Strings(ks)
				return strings.Join(ks, ",")
			}
			for _, r := range plan.Runs[1:] {
				if keys(r.Axes) != keys(plan.Runs[0].Axes) {
					t.Fatalf("axes differ: %s vs %s", keys(r.Axes), keys(plan.Runs[0].Axes))
				}
			}
			c := &capture{reqs: map[string][]llm.CompletionRequest{}}
			g, outs, err := Execute(ctx, plan, Options{Store: db, Tools: root.Tools(), WorkingDir: root.Dir(),
				NewProvider: func(_, model string) (llm.Provider, error) {
					return c.provider(model, mode == adapter.ModeForward), nil
				}, Parallel: 1})
			if err != nil {
				t.Fatal(err)
			}
			// The parent's ledger is untouched.
			after, _ := db.Rows(ctx, p.ID)
			if !reflect.DeepEqual(after, parentRows) {
				t.Fatal("the parent's rows changed")
			}
			edited := map[string][]ledger.Row{}
			for _, pr := range plan.Runs {
				if pr.Edit != nil && pr.Settings.Model == "m0" {
					edited[pr.Edit.Name] = pr.Seed
				}
			}
			for i, o := range outs {
				pr := o.Planned
				name := pr.Axes[AxisEdit].(string)
				rows, _ := db.Rows(ctx, o.RunID)
				seedLen := len(pr.Seed)
				// The fork's first request is exactly the edited history: the
				// seed rows as recorded, which are the plan's edited seed.
				want := ledger.Messages(pr.Seed)
				if !reflect.DeepEqual(ledger.Messages(rows[:seedLen]), want) {
					t.Fatalf("run %s (%s): recorded seed differs from the planned one", o.RunID, name)
				}
				sent := false
				for _, req := range c.reqs[pr.Settings.Model] {
					sent = sent || reflect.DeepEqual(req.Messages, want)
				}
				if !sent {
					t.Fatalf("run %s (%s): no request carried exactly the edited history", o.RunID, name)
				}
				_ = i
				if name == NoEdit {
					if o.View.Text() != "same" {
						t.Fatalf("unedited run view %+v", o.View)
					}
					continue
				}
				// With the parent's model the view differs only where edited;
				// with m1 the thinking row is dropped as well, outside the edit.
				wantWhere := map[string]string{"m0": WhereEdits, "m1": WhereElsewhere}[pr.Settings.Model]
				if o.Prime != PrimeStateless || o.View == nil || o.View.Where != wantWhere {
					t.Fatalf("%s %s: prime %q view %+v", name, pr.Settings.Model, o.Prime, o.View)
				}
				// Markers: changed rows keep their origin, inserted have none.
				for _, r := range rows[:seedLen] {
					switch {
					case r.Edit == ledger.EditInserted && r.Origin != "":
						t.Fatalf("inserted row with origin %+v", r)
					case r.Edit == ledger.EditReplaced && r.Origin != "r5":
						t.Fatalf("replaced row %+v", r)
					case r.Edit == "" && r.Origin == "":
						t.Fatalf("unmarked row without origin %+v", r)
					}
				}
				if mode == adapter.ModeForward && o.Result.Reason != "completed" {
					t.Fatalf("forward run %s: %s %v", name, o.Result.Reason, o.Result.Err)
				}
			}
			ge, _ := db.GroupEdits(ctx, g.ID)
			if len(ge) != 2 || ge[0].Name != "hint" || ge[1].Name != "no-listing" || ge[1].Note != "as if the listing never happened" ||
				ge[0].SHA256 != edits[1].SHA256 || ge[0].JSON != string(edits[1].Raw) {
				t.Fatalf("group edits %+v", ge)
			}
			gv, err := LoadGroup(ctx, db, g.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, rv := range gv.Runs {
				switch rv.Edit {
				case "no-listing":
					if !strings.HasPrefix(rv.EditSummary, "dropped r2, r3; tokens ") {
						t.Fatalf("summary %q", rv.EditSummary)
					}
				case "hint":
					if !strings.HasPrefix(rv.EditSummary, "replaced r5; inserted 1 user text after r5; tokens ") {
						t.Fatalf("summary %q", rv.EditSummary)
					}
				case NoEdit:
				default:
					t.Fatalf("run edit %q", rv.Edit)
				}
			}
			if !contains(gv.Varied, AxisEdit) {
				t.Fatalf("varied %v", gv.Varied)
			}
		})
	}
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

// A view that differs in rows the edit did not touch is reported as such.
func TestCompareEditedElsewhere(t *testing.T) {
	parent := []viewEntry{{row: "r0", state: "full"}, {row: "r1", state: "masked", text: "m"}, {row: "r2", state: "full"}, {row: "r3", state: "full"}}
	fork := []viewEntry{{row: "r0", state: "full"}, {row: "r1", state: "full"}, {row: "r3", state: "full", edit: "replaced"},
		{row: "new row r9", state: "full", edit: "inserted"}}
	c := compareEdited(parent, fork, []string{"r2"})
	if c.Same == nil || *c.Same || c.Where != WhereElsewhere || !strings.Contains(c.Difference, "row r1 is masked in the parent but full in the fork") {
		t.Fatalf("%+v", c)
	}
	fork[1].state, fork[1].text = "masked", "m"
	if c := compareEdited(parent, fork, []string{"r2"}); c.Where != WhereEdits || c.Text() != "edits only" {
		t.Fatalf("%+v", c)
	}
}

// A stateful parent's policy is not primed on an edited seed (the pin would
// replay the parent's decisions onto rows the edit changed): the edited run
// records PrimeColdEdit while the unedited control is primed.
func TestEditedRunOfStatefulParentStartsCold(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	opts := policy.Options{SummariseMinTokens: 1, SummariseMaxCalls: 1}
	p, root := statefulParent(t, db, policy.NewSummarise(opts), opts, "summarise", 1500,
		func(n int) []llm.StreamEvent { return textTurn("Summary.") })
	rows, _ := db.Rows(ctx, p.ID)
	e := mustEdit(t, `{"name":"note","ops":[{"op":"task_note","text":"Be brief."}]}`)
	plan, err := NewPlan(Spec{From: p.ID, At: 5, Mode: adapter.ModeStep, Repeats: 1, Control: true, Edits: []Edit{e}, MaxRuns: 4},
		p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	_, outs, err := Execute(ctx, plan, Options{Store: db, Tools: root.Tools(), NewProvider: func(_, _ string) (llm.Provider, error) {
		return &fake{reply: func(int, llm.CompletionRequest) ([]llm.StreamEvent, error) { return textTurn("next"), nil }}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outs {
		want := PrimeColdEdit
		if o.Planned.Control {
			want = PrimePrimedUsed
		}
		if o.Prime != want || PrimeKind(o.Prime) == "cold-failed" {
			t.Fatalf("control=%v prime %q, want %q", o.Planned.Control, o.Prime, want)
		}
	}
}

func TestActionEmptyReply(t *testing.T) {
	rows := []ledger.Row{
		{Step: 0, Role: llm.RoleUser, Kind: ledger.KindText, Block: llm.TextBlock("task")},
		{Step: 1, Role: llm.RoleAssistant, Kind: ledger.KindThinking, Block: llm.ContentBlock{Type: llm.BlockThinking, Thinking: "hmm"}},
		{Step: 2, Role: llm.RoleAssistant, Kind: ledger.KindText, Block: llm.TextBlock("7 files")},
	}
	if a := ActionAt(rows, 1); !a.Empty || a.Missing || a.Summary(0) != "(no text and no tool call)" {
		t.Fatalf("thinking only: %+v %q", a, a.Summary(0))
	}
	if a := ActionAt(rows, 2); a.Empty || a.Summary(0) != "text: 7 files" {
		t.Fatalf("text: %+v", a)
	}
	if a := ActionAt(rows, 3); a.Empty || !a.Missing {
		t.Fatalf("missing: %+v", a)
	}
}
