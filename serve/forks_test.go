package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// seedForks adds to a seeded database a fork group g1 of three runs forked
// from run1 at call 2: f1 repeats the parent's action, f2 does something
// else, f3 has no reply. It also gives run1 an aux call at step 2 and f1 a
// call with an overhead estimate and calibration.
func seedForks(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	if err := w.CreateGroup(ctx, store.Group{ID: "g1", CreatedAt: start, Label: "policy sweep", ParentRunID: "run1", ForkStep: 2,
		SpecJSON: `{"at":2}`}); err != nil {
		t.Fatal(err)
	}
	parentRows, err := w.Rows(ctx, "run1")
	if err != nil {
		t.Fatal(err)
	}
	var seedRows []ledger.Row
	for _, r := range parentRows {
		if r.Step < 2 {
			seedRows = append(seedRows, r)
		}
	}
	in, out, calib := 300, 5, 1.25
	// f1 saw the parent's context and was primed; f2 used a context edit,
	// so its policy started cold and its context differs; f3 was recorded
	// before view checks and edits (no config keys, no edit axis).
	for i, f := range []struct {
		id, policy string
		repeat     int
		reply      *llm.Message
		edit       string
		config     string
	}{
		{"f1", "mask(keep=3)", 1, &llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("100 errors")}},
			"none", `{"view_same_as_parent":true,"view_difference":"","policy_prime":"primed","edit":"none"}`},
		{"f2", "none", 1, &llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "c9", Name: "read_file", Input: json.RawMessage(`{"path":"<b>x</b>"}`)}}},
			"note-r0", `{"view_same_as_parent":false,"view_difference":"row r0 has other text <i>here</i>","view_difference_where":"edits","policy_prime":"cold: the seed was edited","edit":"note-r0","edit_summary":"noted the task; inserted 1 row"}`},
		{"f3", "none", 2, nil, "", ""},
	} {
		ax := map[string]any{"policy": f.policy, "model": "m", "repeat": f.repeat, "control": false, "mode": "step"}
		if f.edit != "" {
			ax["edit"] = f.edit
		}
		axes, _ := json.Marshal(ax)
		if err := w.CreateRun(ctx, store.Run{ID: f.id, StartedAt: start.Add(time.Duration(i) * time.Second), Task: "Count the errors", Model: "m",
			Policy: f.policy, TokenCounter: "est", ConfigJSON: f.config, RunLinks: store.RunLinks{ParentRunID: "run1", ForkStep: 2, GroupID: "g1",
				AxesJSON: string(axes), Mode: "step", Endpoint: "localhost:1"}}); err != nil {
			t.Fatal(err)
		}
		b := ledger.NewBuilder(f.id, nil)
		rows := b.Seed(seedRows)
		if f.edit == "note-r0" {
			rows[0].Edit = ledger.EditNoted
		}
		if f.reply != nil {
			rows = append(rows, b.Add(*f.reply, 2)...)
		}
		if err := w.AppendRows(ctx, rows...); err != nil {
			t.Fatal(err)
		}
		if f.id == "f1" {
			view := []policy.ViewItem{{RowID: "r0", State: ledger.StateFull, Tokens: rows[0].Tokens}}
			if err := w.RecordCall(ctx, store.Call{RunID: "f1", Step: 2, StartedAt: start, Latency: time.Second, InputTokens: &in, OutputTokens: &out,
				EstViewTokens: 40, EstFullTokens: 40, View: view, EstOverheadTokens: 200, Calibration: &calib}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.FinishRun(ctx, f.id, start.Add(time.Minute), "completed", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.RecordGroupEdit(ctx, store.GroupEdit{GroupID: "g1", SHA256: strings.Repeat("ab", 32), Name: "note-r0", Note: "add a <b>note</b>",
		JSON: `{"name":"note-r0","ops":[{"op":"task_note","text":"<script>x</script>"}]}`}); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordAuxCall(ctx, store.AuxCall{RunID: "run1", Seq: 1, Step: 2, Purpose: "summarise", Model: "small", StartedAt: start,
		Latency: 300 * time.Millisecond, InputTokens: &in, OutputTokens: &out}); err != nil {
		t.Fatal(err)
	}
	// f1 made two policy calls, one without reported usage and failed.
	for _, a := range []store.AuxCall{
		{RunID: "f1", Seq: 1, Step: 3, Purpose: "summarise", Model: "small", StartedAt: start, InputTokens: &in, OutputTokens: &out},
		{RunID: "f1", Seq: 2, Step: 3, Purpose: "summarise", Model: "small", StartedAt: start, Error: "timeout"},
	} {
		if err := w.RecordAuxCall(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
}

func newForkServer(t *testing.T) http.Handler {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	seedForks(t, path)
	s := New(path)
	t.Cleanup(func() { s.Close() })
	return testHandler(s, false)
}

func TestRunLinksInLists(t *testing.T) {
	h := newForkServer(t)
	var list runsJSON
	getJSON(t, h, "/api/runs", &list)
	byID := map[string]runSummaryJSON{}
	for _, r := range list.Runs {
		byID[r.ID] = r
	}
	f2 := byID["f2"]
	if f2.ParentRunID != "run1" || f2.ForkStep != 2 || f2.GroupID != "g1" || f2.Mode != "step" || f2.Endpoint != "localhost:1" {
		t.Fatalf("f2 links = %+v", f2.runLinksJSON)
	}
	var axes map[string]any
	if err := json.Unmarshal(f2.Axes, &axes); err != nil || axes["policy"] != "none" {
		t.Fatalf("f2 axes = %s (%v)", f2.Axes, err)
	}
	if f1 := byID["f1"]; f1.Calibration == nil || *f1.Calibration != 1.25 {
		t.Fatalf("f1 calibration = %v", f1.Calibration)
	}
	// A plain run carries no link fields at all.
	rec := do(h, http.MethodGet, "/api/runs", testHost)
	var raw struct{ Runs []map[string]any }
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, r := range raw.Runs {
		if r["id"] == "run1" {
			for _, k := range []string{"parent_run_id", "group_id", "axes", "fork_step", "session_id"} {
				if _, ok := r[k]; ok {
					t.Errorf("run1 has %s", k)
				}
			}
			if r["calibration"] != nil {
				t.Errorf("run1 calibration = %v, want null (no call recorded one)", r["calibration"])
			}
		}
	}
}

func TestRunDetailForkFields(t *testing.T) {
	h := newForkServer(t)
	var d runDetailJSON
	getJSON(t, h, "/api/runs/f1", &d)
	if d.Run.ParentRunID != "run1" || d.Run.GroupID != "g1" || d.Run.ForkStep != 2 {
		t.Fatalf("links = %+v", d.Run.runLinksJSON)
	}
	seedN := 0
	for _, r := range d.Rows {
		if r.Origin != "" {
			seedN++
			if r.Step >= 2 {
				t.Errorf("row %s from step %d has origin %s", r.ID, r.Step, r.Origin)
			}
		}
	}
	if seedN != 4 {
		t.Errorf("%d seed rows, want 4 (task, thinking, tool call, tool result)", seedN)
	}
	if len(d.Calls) != 1 || d.Calls[0].EstOverheadTokens != 200 || d.Calls[0].Calibration == nil || *d.Calls[0].Calibration != 1.25 {
		t.Fatalf("calls = %+v", d.Calls)
	}
	if d.Calibration == nil || d.Calibration.Step != 2 || d.Calibration.Factor != 1.25 {
		t.Fatalf("run calibration = %+v", d.Calibration)
	}
	if len(d.AuxCalls) != 2 || d.AuxCalls[1].Error != "timeout" || d.AuxCalls[1].InputTokens != nil {
		t.Fatalf("f1 aux calls = %#v", d.AuxCalls)
	}
	var f2 runDetailJSON
	getJSON(t, h, "/api/runs/f2", &f2)
	if f2.AuxCalls == nil || len(f2.AuxCalls) != 0 {
		t.Fatalf("f2 aux calls = %#v, want an empty list", f2.AuxCalls)
	}

	var p runDetailJSON
	getJSON(t, h, "/api/runs/run1", &p)
	if len(p.AuxCalls) != 1 || p.AuxCalls[0].Step != 2 || p.AuxCalls[0].Purpose != "summarise" || *p.AuxCalls[0].InputTokens != 300 {
		t.Fatalf("run1 aux calls = %+v", p.AuxCalls)
	}
	if p.Calibration != nil || p.Calls[0].EstOverheadTokens != 0 || p.Calls[0].Calibration != nil {
		t.Fatalf("an old-style run shows overhead or calibration: %+v %+v", p.Calibration, p.Calls[0])
	}
}

func TestLineage(t *testing.T) {
	h := newForkServer(t)
	var out struct{ Lineage []lineageJSON }
	getJSON(t, h, "/api/runs/f2/lineage", &out)
	if len(out.Lineage) != 2 || out.Lineage[0].ID != "run1" || out.Lineage[1].ID != "f2" || out.Lineage[1].ForkStep != 2 || out.Lineage[1].GroupID != "g1" {
		t.Fatalf("lineage = %+v", out.Lineage)
	}
	if rec := do(h, http.MethodGet, "/api/runs/nope/lineage", testHost); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown run lineage = %d", rec.Code)
	}
}

func TestGroupsAPI(t *testing.T) {
	h := newForkServer(t)
	var list struct{ Groups []groupJSON }
	getJSON(t, h, "/api/groups", &list)
	if len(list.Groups) != 1 || list.Groups[0].ID != "g1" || list.Groups[0].Runs != 3 || list.Groups[0].Label != "policy sweep" ||
		list.Groups[0].ParentRunID != "run1" || list.Groups[0].ForkStep != 2 || string(list.Groups[0].Spec) != `{"at":2}` {
		t.Fatalf("groups = %+v", list.Groups)
	}

	var g groupViewJSON
	getJSON(t, h, "/api/groups/g1", &g)
	if g.Parent == nil || g.Parent.ID != "run1" || g.ParentAction == nil || g.ParentAction.Text != "100 errors" {
		t.Fatalf("parent = %+v action = %+v", g.Parent, g.ParentAction)
	}
	if strings.Join(g.Varied, ",") != "policy,repeat,edit" {
		t.Errorf("varied = %v", g.Varied)
	}
	if len(g.Runs) != 3 {
		t.Fatalf("runs = %+v", g.Runs)
	}
	f1, f2, f3 := g.Runs[0], g.Runs[1], g.Runs[2]
	if f1.ID != "f1" || f1.SameAsParent == nil || !*f1.SameAsParent || f1.Action.Key != g.ParentAction.Key {
		t.Errorf("f1 = %+v same %v", f1.Action, f1.SameAsParent)
	}
	if f2.SameAsParent == nil || *f2.SameAsParent || len(f2.Action.Tools) != 1 || f2.Action.Tools[0].Name != "read_file" ||
		f2.Action.Tools[0].Args != `{"path":"<b>x</b>"}` || f2.Action.Key == f1.Action.Key {
		t.Errorf("f2 = %+v same %v", f2.Action, f2.SameAsParent)
	}
	if f3.SameAsParent != nil || !f3.Action.Missing || f3.Action.Key != "missing" {
		t.Errorf("f3 = %+v same %v", f3.Action, f3.SameAsParent)
	}
	if f1.AxesShown["policy"] != "mask(keep=3)" || f3.AxesShown["repeat"] != "2" || f1.AxesShown["control"] != "no" || f1.Control {
		t.Errorf("axes shown = %v / %v", f1.AxesShown, f3.AxesShown)
	}
	if f1.TerminalReason != "completed" || f1.InputTokens != 300 || f1.GroupID != "g1" {
		t.Errorf("f1 summary = %+v", f1.runSummaryJSON)
	}
	if want := (auxTotalsJSON{Calls: 2, InputTokens: 300, OutputTokens: 5, Unreported: 1, Errors: 1}); f1.Aux != want {
		t.Errorf("f1 aux = %+v, want %+v", f1.Aux, want)
	}
	if f2.Aux != (auxTotalsJSON{}) {
		t.Errorf("f2 aux = %+v", f2.Aux)
	}
	// Fidelity: the view check, how the policy started, the edit.
	if f1.View == nil || f1.View.Same == nil || !*f1.View.Same || f1.View.Text != "same" || f1.Prime != "primed" || f1.PrimeKind != "primed" || f1.Edit != "none" {
		t.Errorf("f1 fidelity = %+v prime %q/%q edit %q", f1.View, f1.Prime, f1.PrimeKind, f1.Edit)
	}
	if f2.View == nil || f2.View.Same == nil || *f2.View.Same || f2.View.Text != "edits only" || f2.View.Where != "edits" ||
		f2.View.Difference != "row r0 has other text <i>here</i>" || f2.PrimeKind != "cold-edit" || f2.Edit != "note-r0" ||
		f2.EditSummary != "noted the task; inserted 1 row" {
		t.Errorf("f2 fidelity = %+v prime %q/%q edit %q %q", f2.View, f2.Prime, f2.PrimeKind, f2.Edit, f2.EditSummary)
	}
	if f3.View != nil || f3.Prime != "" || f3.PrimeKind != "" || f3.Edit != "" {
		t.Errorf("f3 (recorded before checks) fidelity = %+v %q %q", f3.View, f3.Prime, f3.Edit)
	}
	if len(g.Edits) != 1 || g.Edits[0].Name != "note-r0" || g.Edits[0].Note != "add a <b>note</b>" || !strings.Contains(g.Edits[0].JSON, `"task_note"`) ||
		g.Edits[0].SHA256 != strings.Repeat("ab", 32) || g.Edits[0].JSONClipped {
		t.Errorf("edits = %+v", g.Edits)
	}
	if f3.AxesShown["edit"] != "(not set)" || f2.AxesShown["edit"] != "note-r0" {
		t.Errorf("edit axis shown = %q / %q", f2.AxesShown["edit"], f3.AxesShown["edit"])
	}
	// A row the edit changed carries its marker; copied rows carry none.
	var d struct{ Rows []rowJSON }
	getJSON(t, h, "/api/runs/f2", &d)
	if len(d.Rows) < 2 || d.Rows[0].Edit != "noted" || d.Rows[1].Edit != "" || d.Rows[1].Origin == "" {
		t.Errorf("f2 rows = %+v", d.Rows)
	}
	// Nothing in the response ranks or scores.
	body := do(h, http.MethodGet, "/api/groups/g1", testHost).Body.String()
	for _, word := range []string{"score", "rank", "winner", "best", "worse"} {
		if strings.Contains(strings.ToLower(body), `"`+word) {
			t.Errorf("group view has a %q field", word)
		}
	}
	if rec := do(h, http.MethodGet, "/api/groups/nope", testHost); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown group = %d", rec.Code)
	}
}

func TestActionKeyMatchesEqual(t *testing.T) {
	// Text beside tool calls is not compared, so it must not change the key.
	a := actionOf(fakeAction([]string{"grep", `{"p":1}`}, "thinking aloud"))
	b := actionOf(fakeAction([]string{"grep", `{"p":1}`}, ""))
	c := actionOf(fakeAction([]string{"grep", `{"p":2}`}, ""))
	if a.Key != b.Key || a.Key == c.Key {
		t.Fatalf("keys %s %s %s", a.Key, b.Key, c.Key)
	}
	long := actionOf(fakeAction([]string{"write", `{"text":"` + strings.Repeat("x", 1000) + `"}`}, ""))
	if !long.Tools[0].ArgsClipped || len([]rune(long.Tools[0].Args)) != actionArgsChars {
		t.Fatalf("args not clipped: %d", len(long.Tools[0].Args))
	}
}

func TestGroupsWithoutForks(t *testing.T) {
	_, h, _ := newTestServer(t)
	var list struct{ Groups []groupJSON }
	getJSON(t, h, "/api/groups", &list)
	if list.Groups == nil || len(list.Groups) != 0 {
		t.Fatalf("groups = %#v, want an empty list", list.Groups)
	}
	// No database yet: still an empty list, like the runs list.
	s := New(filepath.Join(t.TempDir(), "missing.db"))
	defer s.Close()
	getJSON(t, testHandler(s, false), "/api/groups", &list)
	if len(list.Groups) != 0 {
		t.Fatalf("groups = %#v", list.Groups)
	}
}

func fakeAction(tool []string, text string) fork.Action {
	return fork.Action{Step: 1, Tools: []fork.ToolCall{{Name: tool[0], Args: tool[1]}}, Text: text}
}

// An old database is explained with the command that upgrades it, not
// shown as an empty list or a bare server error.
func TestSchemaTooOld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE runs (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s := New(path)
	defer s.Close()
	h := testHandler(s, false)

	var list runsJSON
	getJSON(t, h, "/api/runs", &list)
	if !strings.Contains(list.OldDatabase, "older than this program") || list.Fix != `af runs --db "`+path+`"` || list.Runs == nil {
		t.Fatalf("runs = %+v", list)
	}
	for _, target := range []string{"/api/runs/x", "/api/groups", "/api/groups/g"} {
		rec := do(h, http.MethodGet, target, testHost)
		var e struct{ Error, Code, Fix string }
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusServiceUnavailable || e.Code != "schema_too_old" || e.Fix != list.Fix || e.Error == "" {
			t.Errorf("GET %s = %d %+v", target, rec.Code, e)
		}
	}
}
