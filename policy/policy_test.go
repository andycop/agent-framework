package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

// conversation builds a ledger with n tool rounds, each with two parallel tool
// calls whose results are large.
func conversation(n int) []ledger.Row {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText("Summarise the incident logs."), 0)
	big := strings.Repeat("log line with plenty of detail\n", 40)
	for step := 1; step <= n; step++ {
		a, c := fmt.Sprintf("c%da", step), fmt.Sprintf("c%db", step)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock(fmt.Sprintf("round %d", step)),
			{Type: llm.BlockToolUse, ID: a, Name: "read_file", Input: json.RawMessage(fmt.Sprintf(`{"path":"log%d.txt"}`, step))},
			{Type: llm.BlockToolUse, ID: c, Name: "grep", Input: json.RawMessage(fmt.Sprintf(`{"pattern":"ERR%d"}`, step))},
		}}, step)...)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText(a, big, false),
			llm.ToolResultText(c, big, false),
		}}, step)...)
	}
	return rows
}

func decide(t *testing.T, p ContextPolicy, rows []ledger.Row) ([]Decision, View) {
	t.Helper()
	ds, err := p.Decide(context.Background(), Request{Step: 99, Rows: rows, FullTokens: ledger.TotalTokens(rows)})
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(rows, ds); err != nil {
		t.Fatalf("%s produced invalid decisions: %v", p.Name(), err)
	}
	v := Project(rows, ds, nil)
	if err := CheckPairs(v.Messages); err != nil {
		t.Fatalf("%s broke tool pairing: %v", p.Name(), err)
	}
	return ds, v
}

func TestNoneSendsEverythingFull(t *testing.T) {
	rows := conversation(3)
	ds, v := decide(t, None{}, rows)
	if len(ds) != 0 {
		t.Fatalf("none made %d decisions", len(ds))
	}
	if v.Tokens != ledger.TotalTokens(rows) || len(v.Items) != len(rows) {
		t.Fatalf("view %d tokens / %d items, want %d / %d", v.Tokens, len(v.Items), ledger.TotalTokens(rows), len(rows))
	}
	if got, want := v.Messages, ledger.Messages(rows); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal("none view differs from the ledger")
	}
}

func TestMaskKeepsRecentResultsAndPairs(t *testing.T) {
	rows := conversation(3) // 6 tool results
	ds, v := decide(t, Mask{Keep: 2}, rows)
	if len(ds) != 4 {
		t.Fatalf("mask(keep=2) masked %d rows, want 4", len(ds))
	}
	state := map[string]ledger.State{}
	for _, it := range v.Items {
		state[it.RowID] = it.State
	}
	var results []ledger.Row
	for _, r := range rows {
		if r.Kind == ledger.KindToolResult {
			results = append(results, r)
		} else if state[r.ID] != ledger.StateFull {
			t.Fatalf("non-result row %s (%s) was %s", r.ID, r.Kind, state[r.ID])
		}
	}
	for i, r := range results {
		want := ledger.StateMasked
		if i >= len(results)-2 {
			want = ledger.StateFull
		}
		if state[r.ID] != want {
			t.Fatalf("result %d (%s) is %s, want %s", i, r.ID, state[r.ID], want)
		}
	}
	// The placeholder names the tool and quotes its arguments.
	first := ds[0]
	if !strings.Contains(first.Text, "read_file") || !strings.Contains(first.Text, `"path":"log1.txt"`) {
		t.Fatalf("placeholder lacks tool name or arguments: %q", first.Text)
	}
	if first.Reason == "" {
		t.Fatal("decision has no reason")
	}
	// The masked block is still a tool_result answering the same call.
	blk := v.Messages[2].Content[0]
	if blk.Type != llm.BlockToolResult || blk.ToolUseID != "c1a" || !strings.Contains(ledger.BlockText(blk), "masked") {
		t.Fatalf("masked block wrong: %+v", blk)
	}
	if v.Tokens >= ledger.TotalTokens(rows) {
		t.Fatalf("mask did not shrink the view: %d >= %d", v.Tokens, ledger.TotalTokens(rows))
	}
	// The ledger itself is untouched.
	if !strings.Contains(rows[4].Text(), "log line") {
		t.Fatal("policy mutated a ledger row")
	}
}

func TestMaskSkipsResultsSmallerThanPlaceholder(t *testing.T) {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText("task"), 0)
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("c%d", i)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: id, Name: "list_dir", Input: json.RawMessage(`{}`)},
		}}, i+1)...)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id, "ok", false)}}, i+1)...)
	}
	ds, _ := decide(t, Mask{Keep: 0}, rows)
	if len(ds) != 0 {
		t.Fatalf("masked %d tiny results", len(ds))
	}
}

func TestValidateInvariants(t *testing.T) {
	rows := conversation(1) // r0 user, r1 text, r2/r3 tool_use, r4/r5 tool_result
	cases := []struct {
		name string
		d    Decision
		ok   bool
	}{
		{"mask tool result", Decision{RowID: "r4", State: ledger.StateMasked}, true},
		{"summarise assistant text", Decision{RowID: "r1", State: ledger.StateSummary, Text: "s"}, true},
		{"explicit full on first user", Decision{RowID: "r0", State: ledger.StateFull}, true},
		{"mask first user message", Decision{RowID: "r0", State: ledger.StateMasked}, false},
		{"mask tool call", Decision{RowID: "r2", State: ledger.StateMasked}, false},
		{"summary without text", Decision{RowID: "r4", State: ledger.StateSummary}, false},
		{"unknown row", Decision{RowID: "r99", State: ledger.StateMasked}, false},
		{"unknown state", Decision{RowID: "r4", State: "dropped"}, false},
	}
	for _, c := range cases {
		err := Validate(rows, []Decision{c.d})
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
	}
	dup := []Decision{{RowID: "r4", State: ledger.StateMasked}, {RowID: "r4", State: ledger.StateFull}}
	if Validate(rows, dup) == nil {
		t.Error("duplicate decisions accepted")
	}
}

func TestCheckPairsDetectsOrphans(t *testing.T) {
	use := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "a", Name: "x"}}}
	res := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("a", "r", false)}}
	if err := CheckPairs([]llm.Message{use, res}); err != nil {
		t.Fatal(err)
	}
	if CheckPairs([]llm.Message{use}) == nil {
		t.Fatal("missing result not detected")
	}
	if CheckPairs([]llm.Message{res}) == nil {
		t.Fatal("orphan result not detected")
	}
}

func TestByName(t *testing.T) {
	for _, n := range Names() {
		if _, err := ByName(n, Options{MaskKeep: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ByName("nope", Options{}); err == nil {
		t.Fatal("unknown policy accepted")
	}
}
