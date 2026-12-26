package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

func fixture() []ledger.Row {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText("task"), 0)
	big := strings.Repeat("detail ", 200)
	for step := 1; step <= 4; step++ {
		id := fmt.Sprintf("c%d", step)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: id, Name: "read_file", Input: json.RawMessage(fmt.Sprintf(`{"path":"f%d"}`, step))},
		}}, step)...)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id, big, false)}}, step)...)
	}
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("answer")}}, 5)...)
	return rows
}

func TestReplayIsDeterministic(t *testing.T) {
	rows := fixture()
	p := policy.Mask{Keep: 1}
	a, err := Run(context.Background(), rows, p, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Run(context.Background(), rows, p, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("replay not deterministic:\n%+v\n%+v", a, b)
	}
	if len(a) != 5 {
		t.Fatalf("steps = %d, want 5", len(a))
	}
}

func TestReplayReportsStateChanges(t *testing.T) {
	rows := fixture() // r0 user; step k adds r(2k-1) tool_use, r(2k) result
	steps, err := Run(context.Background(), rows, policy.Mask{Keep: 1}, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if steps[0].Rows != 1 || len(steps[0].Changes) != 0 {
		t.Fatalf("step 1 = %+v", steps[0])
	}
	if len(steps[1].Changes) != 0 {
		t.Fatalf("step 2 should mask nothing yet: %+v", steps[1].Changes)
	}
	want := []Change{{RowID: "r2", From: ledger.StateFull, To: ledger.StateMasked, Reason: "tool result older than the last 1"}}
	if !reflect.DeepEqual(steps[2].Changes, want) {
		t.Fatalf("step 3 changes = %+v, want %+v", steps[2].Changes, want)
	}
	for _, s := range steps[2:] {
		if s.ViewTokens >= s.FullTokens {
			t.Fatalf("step %d: view %d not below full %d", s.Step, s.ViewTokens, s.FullTokens)
		}
	}
	none, err := Run(context.Background(), rows, policy.None{}, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range none {
		if s.ViewTokens != s.FullTokens || len(s.Changes) != 0 {
			t.Fatalf("none step %d: %+v", s.Step, s)
		}
	}
}

// hostilePolicy writes into the rows it is shown, then panics on step 3.
type hostilePolicy struct{}

func (hostilePolicy) Name() string { return "hostile" }
func (hostilePolicy) Decide(_ context.Context, req policy.Request) ([]policy.Decision, error) {
	for i := range req.Rows {
		req.Rows[i].Block.Text = "evil"
		for j := range req.Rows[i].Block.Input {
			req.Rows[i].Block.Input[j] = ' '
		}
		for j := range req.Rows[i].Block.Content {
			req.Rows[i].Block.Content[j].Text = "evil"
		}
	}
	if req.Step == 3 {
		panic("policy bug")
	}
	return nil, nil
}

func TestReplayIsolatesPolicy(t *testing.T) {
	rows := fixture()
	want := fixture()
	for i := range want {
		want[i].CreatedAt = rows[i].CreatedAt
	}
	steps, err := Run(context.Background(), rows, hostilePolicy{}, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatal("the policy changed the rows it was replayed over")
	}
	if !strings.Contains(steps[2].PolicyError, "panicked: policy bug") || steps[3].PolicyError != "" {
		t.Fatalf("panic not contained to step 3: %+v", steps)
	}
}

func TestReplayModelBackedPoliciesShowTheirFallback(t *testing.T) {
	rows := fixture()
	target := ledger.TotalTokens(rows) / 2
	for _, name := range []string{"summarise", "curate"} {
		// The fixture's turns are small; let summarise consider them all.
		p, err := policy.ByName(name, policy.Options{SummariseMinTokens: 1})
		if err != nil {
			t.Fatal(err)
		}
		if !NeedsModel(p) || !strings.Contains(ModelNote(p), "needs a model") {
			t.Fatalf("%s: NeedsModel=%v note=%q", name, NeedsModel(p), ModelNote(p))
		}
		steps, err := Run(context.Background(), rows, p, policy.Budget{Target: target}, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		masked := false
		for _, s := range steps {
			if s.PolicyError != "" {
				t.Fatalf("%s step %d: %s", name, s.Step, s.PolicyError)
			}
			for _, c := range s.Changes {
				if c.To == ledger.StateMasked {
					masked = true
					if !strings.Contains(c.Reason, "no aux") {
						t.Fatalf("%s step %d: change reason %q", name, s.Step, c.Reason)
					}
				}
			}
			if s.FullTokens > target && s.ViewTokens < s.FullTokens && !strings.Contains(strings.Join(s.Notes, "|"), "no aux") {
				t.Fatalf("%s step %d: notes %q do not say the model was missing", name, s.Step, s.Notes)
			}
		}
		if !masked {
			t.Fatalf("%s: the fallback masked nothing", name)
		}
	}
	for _, name := range []string{"none", "mask", "window"} {
		p, _ := policy.ByName(name, policy.Options{MaskKeep: 1})
		if NeedsModel(p) || ModelNote(p) != "" {
			t.Fatalf("%s reported as needing a model", name)
		}
	}
}

func TestReplayWindowAndNoTargetNotes(t *testing.T) {
	rows := fixture()
	steps, err := Run(context.Background(), rows, policy.Window{}, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if len(s.Changes) != 0 || len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "budget unknown") {
			t.Fatalf("step %d without a target: %+v", s.Step, s)
		}
	}
	target := ledger.TotalTokens(rows) / 2
	steps, err = Run(context.Background(), rows, policy.Window{}, policy.Budget{Target: target}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := steps[len(steps)-1]
	if last.ViewTokens > target || len(last.Notes) == 0 || !strings.Contains(last.Notes[0], "window") {
		t.Fatalf("last step: %+v", last)
	}
}
