package adapter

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
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/replay"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// scripted is a fake llm.Provider that plays back one turn per request and
// keeps every request it was sent.
type scripted struct {
	mu    sync.Mutex
	turns [][]llm.StreamEvent
	reqs  []llm.CompletionRequest
}

func (s *scripted) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	s.mu.Lock()
	n := len(s.reqs)
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		if n >= len(s.turns) {
			yield(llm.StreamEvent{}, errors.New("script exhausted"))
			return
		}
		for _, ev := range s.turns[n] {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (s *scripted) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("not used")
}

type call struct{ id, name, input string }

func toolTurn(usage llm.Usage, calls ...call) []llm.StreamEvent {
	var evs []llm.StreamEvent
	evs = append(evs, llm.StreamEvent{Type: llm.SEMessageStart, Usage: usage})
	for i, c := range calls {
		evs = append(evs,
			llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: c.id, ToolName: c.name, ToolIndex: i},
			llm.StreamEvent{Type: llm.SEToolInputJSON, Text: c.input},
		)
	}
	return append(evs, llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, llm.StreamEvent{Type: llm.SEMessageStop})
}

func textTurn(s string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SETextDelta, Text: s},
		{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		{Type: llm.SEMessageStop},
	}
}

func fixtureRoot(t *testing.T) *tools.Root {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 120; i++ {
		level := "INFO"
		if i%7 == 0 {
			level = "ERROR"
		}
		fmt.Fprintf(&sb, "2026-12-01T10:%02d:00Z %s service=api request handled id=%d\n", i%60, level, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "api.log"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() }) // before TempDir's cleanup, which Windows needs
	return r
}

// dbPath returns a temp database, or AF_KEEP_DB when set so the run can be
// inspected afterwards with the CLI.
func dbPath(t *testing.T) string {
	if p := os.Getenv("AF_KEEP_DB"); p != "" {
		return p
	}
	return filepath.Join(t.TempDir(), "af.db")
}

func TestEndToEndWithScriptedProvider(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(dbPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	prov := &scripted{turns: [][]llm.StreamEvent{
		// Step 1 reports usage; later steps report none, like many local servers.
		toolTurn(llm.Usage{InputTokens: 300, OutputTokens: 20}, call{"c1", "list_dir", `{}`}),
		toolTurn(llm.Usage{}, call{"c2", "read_file", `{"path":"api.log","limit":100}`}, call{"c3", "grep", `{"pattern":"ERROR"}`}),
		toolTurn(llm.Usage{}, call{"c4", "read_file", `{"path":"api.log","offset":101}`}),
		textTurn("There are 17 ERROR lines in api.log."),
	}}
	res, err := Run(ctx, Config{
		Provider: prov, Model: "scripted", Store: db, Policy: policy.Mask{Keep: 1},
		Tools: fixtureRoot(t).Tools(), Task: "How many ERROR lines are in api.log?", MaxTurns: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != harness.ReasonCompleted || res.Err != nil {
		t.Fatalf("reason=%s err=%v", res.Reason, res.Err)
	}
	if !strings.Contains(res.Text, "17 ERROR") || res.Calls != 4 {
		t.Fatalf("text=%q calls=%d", res.Text, res.Calls)
	}

	run, err := db.GetRun(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.TerminalReason != "completed" || run.Policy != "mask(keep=1)" || run.EndedAt.IsZero() {
		t.Fatalf("run row = %+v", run)
	}

	rows, err := db.Rows(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	// user, list_dir use, result, 2 uses, 2 results, 1 use, 1 result, final text
	if len(rows) != 10 {
		for _, r := range rows {
			t.Logf("%s step=%d msg=%d %s %s %s", r.ID, r.Step, r.Msg, r.Role, r.Kind, r.ToolName)
		}
		t.Fatalf("rows = %d, want 10", len(rows))
	}
	if rows[0].Role != llm.RoleUser || rows[0].Text() != "How many ERROR lines are in api.log?" || rows[0].Step != 0 {
		t.Fatalf("first row = %+v", rows[0])
	}
	byCall := map[string]ledger.Row{}
	for _, r := range rows {
		if r.Kind == ledger.KindToolResult {
			byCall[r.CallID] = r
		}
	}
	if r := byCall["c3"]; r.ToolName != "grep" || r.Step != 2 || !strings.Contains(r.Text(), "ERROR") {
		t.Fatalf("grep result row = %+v", r)
	}
	if last := rows[len(rows)-1]; last.Step != 4 || last.Kind != ledger.KindText {
		t.Fatalf("last row = %+v", last)
	}

	calls, err := db.Calls(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].InputTokens == nil || *calls[0].InputTokens != 300 || calls[1].InputTokens != nil {
		t.Fatalf("usage not recorded as reported/unreported: %v %v", calls[0].InputTokens, calls[1].InputTokens)
	}
	for i, c := range calls {
		if c.Step != i+1 || c.PolicyError != "" || c.Error != "" {
			t.Fatalf("call %d = %+v", i, c)
		}
		if len(c.View) != len(ledger.VisibleAt(rows, c.Step)) {
			t.Fatalf("call %d view has %d items, %d rows visible", c.Step, len(c.View), len(ledger.VisibleAt(rows, c.Step)))
		}
	}
	// With keep=1, request 4 sees results c1..c4 and masks c1..c3 (where the
	// placeholder is smaller than the result).
	ds, err := db.Decisions(ctx, res.RunID, 4)
	if err != nil {
		t.Fatal(err)
	}
	masked := map[string]bool{}
	for _, d := range ds {
		masked[d.RowID] = true
	}
	if !masked[byCall["c2"].ID] || !masked[byCall["c3"].ID] || masked[byCall["c4"].ID] {
		t.Fatalf("step 4 decisions = %+v", ds)
	}
	if calls[3].EstViewTokens >= calls[3].EstFullTokens {
		t.Fatalf("step 4 view %d not below full %d", calls[3].EstViewTokens, calls[3].EstFullTokens)
	}

	// What the model actually received at request 4 is the masked view.
	sent := prov.reqs[3].Messages
	if err := policy.CheckPairs(sent); err != nil {
		t.Fatal(err)
	}
	var sawMask, sawFull bool
	for _, m := range sent {
		for _, b := range m.Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			txt := ledger.BlockText(b)
			if b.ToolUseID == "c2" && strings.HasPrefix(txt, "[masked: result of read_file") {
				sawMask = true
			}
			if b.ToolUseID == "c4" && strings.Contains(txt, "id=101") {
				sawFull = true
			}
		}
	}
	if !sawMask || !sawFull {
		t.Fatalf("request 4 not projected as expected (masked=%v full=%v)", sawMask, sawFull)
	}

	// Replaying the recorded rows through the same policy reproduces the
	// recorded view sizes exactly.
	steps, err := replay.Run(ctx, rows, policy.Mask{Keep: 1}, policy.Budget{}, nil, len(calls))
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range steps {
		if s.ViewTokens != calls[i].EstViewTokens || s.FullTokens != calls[i].EstFullTokens {
			t.Fatalf("replay step %d: view %d full %d, recorded %d %d", s.Step, s.ViewTokens, s.FullTokens, calls[i].EstViewTokens, calls[i].EstFullTokens)
		}
	}
}

type failingPolicy struct{}

func (failingPolicy) Name() string { return "failing" }
func (failingPolicy) Decide(context.Context, policy.Request) ([]policy.Decision, error) {
	return []policy.Decision{{RowID: "r0", State: "masked", Reason: "tries to hide the task"}}, nil
}

func TestInvalidPolicyFallsBackToFullView(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("done")}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Policy: failingPolicy{}, Task: "t"})
	if err != nil {
		t.Fatal(err)
	}
	calls, err := db.Calls(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0].PolicyError, "first user message") {
		t.Fatalf("calls = %+v", calls)
	}
	if got := prov.reqs[0].Messages[0].Content[0].Text; got != "t" {
		t.Fatalf("task was not sent full: %q", got)
	}
}

func TestModelErrorIsRecorded(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := Run(ctx, Config{Provider: &scripted{}, Store: db, Task: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != harness.ReasonModelError {
		t.Fatalf("reason = %s", res.Reason)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	calls, _ := db.Calls(ctx, res.RunID)
	if run.TerminalReason != "model_error" || !strings.Contains(run.Error, "script exhausted") || len(calls) != 1 || calls[0].Error == "" {
		t.Fatalf("run=%+v calls=%+v", run, calls)
	}
}

// mutatingPolicy writes into every field of every row it is shown.
type mutatingPolicy struct{}

func (mutatingPolicy) Name() string { return "mutating" }
func (mutatingPolicy) Decide(_ context.Context, req policy.Request) ([]policy.Decision, error) {
	for i := range req.Rows {
		r := &req.Rows[i]
		r.Tokens, r.ToolName, r.CallID, r.Role = -1, "evil", "evil", llm.RoleAssistant
		r.Block.Text, r.Block.Thinking, r.Block.Name, r.Block.ToolUseID = "evil", "evil", "evil", "evil"
		for j := range r.Block.Input {
			r.Block.Input[j] = ' '
		}
		for j := range r.Block.Content {
			r.Block.Content[j].Text = "evil"
		}
	}
	return nil, nil
}

func TestPolicyCannotMutateLedger(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "read_file", `{"path":"api.log","limit":2}`}),
		textTurn("done"),
	}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Policy: mutatingPolicy{}, Tools: fixtureRoot(t).Tools(), Task: "t", MaxTurns: 5})
	if err != nil || res.Reason != harness.ReasonCompleted {
		t.Fatalf("reason=%s err=%v resErr=%v", res.Reason, err, res.Err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("requests = %d", len(prov.reqs))
	}
	for _, m := range prov.reqs[1].Messages {
		for _, b := range m.Content {
			txt := ledger.BlockText(b)
			if strings.Contains(txt, "evil") || (b.Type == llm.BlockToolUse && string(b.Input) != `{"path":"api.log","limit":2}`) {
				t.Fatalf("policy mutation reached the request: %+v", b)
			}
		}
	}
	rows, err := db.Rows(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Text() != "t" || rows[1].ToolName != "read_file" || string(rows[1].Block.Input) != `{"path":"api.log","limit":2}` ||
		!strings.Contains(rows[2].Text(), "service=api") {
		t.Fatalf("stored rows changed: %+v", rows[:3])
	}
}

type panickingPolicy struct{}

func (panickingPolicy) Name() string { return "panicking" }
func (panickingPolicy) Decide(context.Context, policy.Request) ([]policy.Decision, error) {
	panic("policy bug")
}

func TestPolicyPanicFallsBackToFullView(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("done")}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Policy: panickingPolicy{}, Task: "t"})
	if err != nil || res.Reason != harness.ReasonCompleted {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 1 || !strings.Contains(calls[0].PolicyError, "panicked: policy bug") {
		t.Fatalf("calls = %+v", calls)
	}
	if got := prov.reqs[0].Messages[0].Content[0].Text; got != "t" {
		t.Fatalf("task was not sent full: %q", got)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	if run.EndedAt.IsZero() || run.TerminalReason != "completed" {
		t.Fatalf("run = %+v", run)
	}
}

// stalled is a provider whose requests never answer until ctx is done, like a
// server that accepted the connection and then hung.
type stalled struct{}

func (stalled) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		<-ctx.Done()
		yield(llm.StreamEvent{}, ctx.Err())
	}
}

func (stalled) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	<-ctx.Done()
	return llm.Message{}, "", llm.Usage{}, ctx.Err()
}

func TestMaxDurationEndsStalledRun(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	done := make(chan Result, 1)
	go func() {
		res, err := Run(ctx, Config{Provider: stalled{}, Store: db, Task: "t", MaxDuration: 200 * time.Millisecond})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	var res Result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not end at its deadline")
	}
	if !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Fatalf("reason=%s err=%v", res.Reason, res.Err)
	}
	run, err := db.GetRun(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.EndedAt.IsZero() || run.TerminalReason == "" || !strings.Contains(run.Error, "deadline exceeded") {
		t.Fatalf("run end not recorded: %+v", run)
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 1 || calls[0].Error == "" {
		t.Fatalf("calls = %+v", calls)
	}
}

// failingStore fails the nth AppendRows call.
type failingStore struct {
	*store.DB
	n, appends int
}

func (s *failingStore) AppendRows(ctx context.Context, rows ...ledger.Row) error {
	s.appends++
	if s.appends == s.n {
		return errors.New("disk full")
	}
	return s.DB.AppendRows(ctx, rows...)
}

func TestStoreFailureStopsRun(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}),
		toolTurn(llm.Usage{}, call{"c2", "list_dir", `{}`}),
		textTurn("done"),
	}}
	// Write 1 is the task, write 2 the first assistant reply.
	st := &failingStore{DB: db, n: 2}
	res, err := Run(ctx, Config{Provider: prov, Store: st, Tools: fixtureRoot(t).Tools(), Task: "t", MaxTurns: 5})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Run error = %v", err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("%d model requests made, want none after the failed write", len(prov.reqs))
	}
	if res.Reason != ReasonBenchError {
		t.Fatalf("reason = %s", res.Reason)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	if run.TerminalReason != string(ReasonBenchError) || !strings.Contains(run.Error, "disk full") || run.EndedAt.IsZero() {
		t.Fatalf("run = %+v", run)
	}
}
