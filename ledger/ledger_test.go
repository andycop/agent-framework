package ledger

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestBuilderSplitsMessagesIntoRows(t *testing.T) {
	b := NewBuilder("run1", nil)
	user := b.Add(llm.UserText("find the answer"), 0)
	asst := b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		llm.TextBlock("looking"),
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`)},
		{Type: llm.BlockToolUse, ID: "c2", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)},
	}}, 1)
	res := b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText("c1", "a:1: x", false),
		llm.ToolResultText("c2", "1\thello", false),
	}}, 1)
	empty := b.Add(llm.Message{Role: llm.RoleAssistant}, 2)

	if len(user) != 1 || len(asst) != 3 || len(res) != 2 || len(empty) != 1 {
		t.Fatalf("row counts: %d %d %d %d", len(user), len(asst), len(res), len(empty))
	}
	if b.Messages() != 4 {
		t.Fatalf("messages = %d, want 4", b.Messages())
	}
	all := append(append(append(user, asst...), res...), empty...)
	for i, r := range all {
		if r.Seq != i || r.ID != RowID(i) || r.RunID != "run1" {
			t.Fatalf("row %d: seq=%d id=%s run=%s", i, r.Seq, r.ID, r.RunID)
		}
	}
	if asst[1].Kind != KindToolUse || asst[1].ToolName != "grep" || asst[1].CallID != "c1" {
		t.Fatalf("tool_use row: %+v", asst[1])
	}
	if res[1].Kind != KindToolResult || res[1].ToolName != "read_file" || res[1].CallID != "c2" {
		t.Fatalf("tool_result row should inherit the tool name: %+v", res[1])
	}
	if res[0].Msg != res[1].Msg || res[0].Msg == asst[0].Msg {
		t.Fatalf("msg grouping wrong: %d %d %d", res[0].Msg, res[1].Msg, asst[0].Msg)
	}
	if got := VisibleAt(all, 1); len(got) != 1 {
		t.Fatalf("VisibleAt(1) = %d rows, want 1", len(got))
	}
	if got := VisibleAt(all, 2); len(got) != 6 {
		t.Fatalf("VisibleAt(2) = %d rows, want 6", len(got))
	}
	msgs := Messages(all[:6])
	if len(msgs) != 3 || len(msgs[1].Content) != 3 || msgs[2].Content[1].ToolUseID != "c2" {
		t.Fatalf("Messages rebuild wrong: %+v", msgs)
	}
}

func TestEstimateCounter(t *testing.T) {
	c := EstimateCounter{}
	if n := c.Count(llm.TextBlock("")); n != 0 {
		t.Fatalf("empty = %d", n)
	}
	if n := c.Count(llm.TextBlock("abcde")); n != 2 {
		t.Fatalf("5 chars = %d, want 2", n)
	}
	if n := c.Count(llm.ToolResultText("x", "12345678", false)); n != 2 {
		t.Fatalf("tool result = %d, want 2", n)
	}
}

func TestBlockRoundTripIsLossless(t *testing.T) {
	blocks := []llm.ContentBlock{
		llm.TextBlock("hi"),
		{Type: llm.BlockThinking, Thinking: "hmm", Signature: "sig"},
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`), ThoughtSignature: "ts"},
		{Type: llm.BlockToolResult, ToolUseID: "c1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock("boom")}},
		{Type: llm.BlockRedactedThinking, Data: "opaque"},
	}
	for _, b := range blocks {
		s, err := MarshalBlock(b)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalBlock(s)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, b) {
			t.Fatalf("round trip changed block:\n got %+v\nwant %+v", got, b)
		}
	}
}

func TestSeedRenumbersAndKeepsOrigin(t *testing.T) {
	src := NewBuilder("parent", nil)
	var parent []Row
	parent = append(parent, src.Add(llm.UserText("task"), 0)...)
	parent = append(parent, src.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: "hmm"},
		{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`)},
	}}, 1)...)
	parent = append(parent, src.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "hit", false)}}, 1)...)

	// Drop the thinking row, as a fork to another model does.
	var seed []Row
	for _, r := range parent {
		if r.Kind != KindThinking {
			seed = append(seed, r)
		}
	}
	b := NewBuilder("child", nil)
	got := b.Seed(seed)
	if len(got) != 3 || b.Messages() != 3 {
		t.Fatalf("rows=%d messages=%d", len(got), b.Messages())
	}
	for i, r := range got {
		if r.RunID != "child" || r.ID != RowID(i) || r.Seq != i || r.Msg != i || r.Origin != seed[i].ID || r.Step != seed[i].Step {
			t.Fatalf("row %d = %+v (source %s)", i, r, seed[i].ID)
		}
	}
	if got[1].Origin != "r2" || got[1].ToolName != "grep" || got[2].ToolName != "grep" || got[2].CallID != "c1" {
		t.Fatalf("tool rows = %+v %+v", got[1], got[2])
	}
	// The copy shares no memory with the source.
	got[1].Block.Input[0] = ' '
	if string(seed[1].Block.Input) != `{"pattern":"x"}` {
		t.Fatal("seed row mutated through the copy")
	}
	// Rows added afterwards continue the numbering and know seeded tool ids.
	next := b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "again", false)}}, 2)
	if next[0].ID != "r3" || next[0].Msg != 3 || next[0].ToolName != "grep" || next[0].Origin != "" {
		t.Fatalf("next row = %+v", next[0])
	}
	if msgs := Messages(got); len(msgs) != 3 || len(msgs[1].Content) != 1 || msgs[1].Content[0].Type != llm.BlockToolUse {
		t.Fatalf("messages = %+v", msgs)
	}
}

func TestMarshalBlockKeepsInputBytes(t *testing.T) {
	for name, in := range map[string]string{
		"compact":     `{"path":"api.log"}`,
		"spaced":      "{ \"pattern\" :  \"a>b\" ,\n \"n\": 1 }",
		"escapable":   `{"q":"<b>&amp;</b>"}`,
		"invalid":     `{"path": "api.log"`,
		"not utf8":    "{\"p\":\"\xff\xfe\"}",
		"has the key": `{"input_raw":"x"}`,
	} {
		b := llm.ContentBlock{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(in)}
		s, err := MarshalBlock(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		back, err := UnmarshalBlock(s)
		if err != nil || string(back.Input) != in || back.ID != "c1" || back.Name != "grep" || back.Type != llm.BlockToolUse {
			t.Fatalf("%s: stored %s, back %+v (%v)", name, s, back, err)
		}
		if name == "compact" && strings.Contains(s, "input_raw") {
			t.Fatalf("compact input stored with a copy: %s", s)
		}
	}
	// Blocks stored before input_raw existed still read.
	back, err := UnmarshalBlock(`{"type":"tool_use","id":"c1","name":"x","input":{"a":1}}`)
	if err != nil || string(back.Input) != `{"a":1}` {
		t.Fatalf("old form: %+v %v", back, err)
	}
	// A text block that merely mentions the key is untouched.
	back, _ = UnmarshalBlock(`{"type":"text","text":"\"input_raw\":\"no\""}`)
	if back.Input != nil || back.Text != `"input_raw":"no"` {
		t.Fatalf("text block: %+v", back)
	}
}
