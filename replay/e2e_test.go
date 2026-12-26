package replay_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/replay"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// fakeProvider plays a scripted agent and answers summary requests (told
// apart by their system prompt) with a fixed summary. It keeps every request.
type fakeProvider struct {
	mu    sync.Mutex
	turns [][]llm.StreamEvent
	main  []llm.CompletionRequest
	aux   []llm.CompletionRequest
}

func (f *fakeProvider) events(req llm.CompletionRequest) ([]llm.StreamEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(strings.Join(req.System, "\n"), "condense part of an AI agent's working history") {
		f.aux = append(f.aux, req)
		return textTurn(fmt.Sprintf("Summary %d: api.log has ERROR lines every 7th request.", len(f.aux))), nil
	}
	n := len(f.main)
	f.main = append(f.main, req)
	if n >= len(f.turns) {
		return nil, errors.New("script exhausted")
	}
	return f.turns[n], nil
}

func (f *fakeProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	evs, err := f.events(req)
	return func(yield func(llm.StreamEvent, error) bool) {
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

func (f *fakeProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("not used")
}

func toolTurn(id, name, input string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEMessageStart},
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEToolInputJSON, Text: input},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

func textTurn(s string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SETextDelta, Text: s},
		{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		{Type: llm.SEMessageStop},
	}
}

// TestSummariseEndToEnd runs the summarise policy inside adapter.Run with a
// scripted provider and checks that its model calls are recorded as aux calls
// and that later requests carry the summaries.
func TestSummariseEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 200; i++ {
		level := "INFO"
		if i%7 == 0 {
			level = "ERROR"
		}
		fmt.Fprintf(&sb, "2026-12-01T10:%02d:00Z %s service=api request handled id=%d\n", i%60, level, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "api.log"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Distinct arguments: identical turns would share one cached summary.
	prov := &fakeProvider{turns: [][]llm.StreamEvent{
		toolTurn("c1", "read_file", `{"path":"api.log"}`),
		toolTurn("c2", "read_file", `{"path":"api.log","offset":2}`),
		toolTurn("c3", "read_file", `{"path":"api.log","offset":3}`),
		textTurn("There are 28 ERROR lines."),
	}}
	p, err := policy.ByName("summarise", policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := adapter.Run(ctx, adapter.Config{
		Provider: prov, Model: "scripted", Store: db, Policy: p,
		Tools: root.Tools(), Task: "How many ERROR lines are in api.log?", MaxTurns: 10,
		Budget: policy.Budget{Target: 4000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Err != nil || res.Calls != 4 {
		t.Fatalf("calls=%d err=%v", res.Calls, res.Err)
	}

	aux, _, err := db.RunAuxCalls(ctx, res.RunID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Each read is about 3k tokens: request 3 must summarise turn 1, request 4
	// turn 2 (turn 1 comes from the cache), each with one aux call.
	if len(aux) != 2 || len(prov.aux) != 2 {
		t.Fatalf("aux calls recorded %d, sent %d: %+v", len(aux), len(prov.aux), aux)
	}
	for i, a := range aux {
		if a.Purpose != "summarise" || a.Step != i+3 || a.Error != "" || a.Model != "scripted" {
			t.Fatalf("aux call %d = %+v", i, a)
		}
	}
	if prov.aux[0].MaxTokens != policy.DefaultSummariseMaxTokens {
		t.Fatalf("aux max tokens = %d", prov.aux[0].MaxTokens)
	}
	// The last main request carries both summaries and still pairs every call.
	last := prov.main[len(prov.main)-1]
	var text strings.Builder
	for _, m := range last.Messages {
		for _, b := range m.Content {
			text.WriteString(ledger.BlockText(b))
		}
	}
	if !strings.Contains(text.String(), "[summary] Summary of this turn's messages and tool results: Summary 1") ||
		!strings.Contains(text.String(), "Summary 2") {
		t.Fatalf("last request lacks the summaries:\n%s", text.String())
	}
	if err := policy.CheckPairs(last.Messages); err != nil {
		t.Fatal(err)
	}
	calls, err := db.Calls(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if calls[3].EstViewTokens > 4000 || calls[3].PolicyError != "" {
		t.Fatalf("call 4: view %d, policy error %q", calls[3].EstViewTokens, calls[3].PolicyError)
	}

	// A replay of the recorded run through summarise has no model: it says
	// so and shows the masking fallback instead.
	rows, err := db.Rows(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	fresh, _ := policy.ByName("summarise", policy.Options{})
	steps, err := replay.Run(ctx, rows, fresh, policy.Budget{Target: 4000}, ledger.EstimateCounter{}, len(calls))
	if err != nil {
		t.Fatal(err)
	}
	if replay.ModelNote(fresh) == "" || !strings.Contains(strings.Join(steps[3].Notes, "|"), "no aux") {
		t.Fatalf("replay step 4 notes = %q", steps[3].Notes)
	}
}
