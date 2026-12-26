package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func thinkingToolTurn(thought string, c call) []llm.StreamEvent {
	evs := []llm.StreamEvent{{Type: llm.SEThinkingDelta, Text: thought}}
	return append(evs, toolTurn(llm.Usage{}, c)...)
}

// parentRun records a three-call forward run: list_dir, read_file, answer.
func parentRun(t *testing.T, db *store.DB, cfg Config) (Result, []ledger.Row, *scripted) {
	t.Helper()
	prov := &scripted{turns: [][]llm.StreamEvent{
		thinkingToolTurn("start with a listing", call{"c1", "list_dir", `{}`}),
		toolTurn(llm.Usage{}, call{"c2", "read_file", `{"path":"api.log","limit":5}`}),
		textTurn("There are 17."),
	}}
	cfg.Provider, cfg.Store, cfg.Model = prov, db, "parent-model"
	if cfg.Task == "" {
		cfg.Task = "How many ERROR lines?"
	}
	if cfg.MaxTurns == 0 {
		cfg.MaxTurns = 10
	}
	res, err := Run(context.Background(), cfg)
	if err != nil || res.Reason != "completed" {
		t.Fatalf("parent: reason=%s err=%v resErr=%v", res.Reason, err, res.Err)
	}
	rows, err := db.Rows(context.Background(), res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	return res, rows, prov
}

func before(rows []ledger.Row, step int) []ledger.Row {
	var out []ledger.Row
	for _, r := range rows {
		if r.Step < step {
			out = append(out, r)
		}
	}
	return out
}

func TestSeededForkRunsForwardFromForkStep(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	parent, prows, pprov := parentRun(t, db, Config{Tools: root.Tools()})

	seed := before(prows, 2)
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{InputTokens: 99}, call{"k1", "grep", `{"pattern":"ERROR"}`}),
		textTurn("17, by grep."),
	}}
	res, err := Run(ctx, Config{
		Provider: prov, Model: "child-model", Store: db, Tools: root.Tools(), MaxTurns: 10,
		Task: "How many ERROR lines?", Seed: seed, ParentRunID: parent.RunID, ForkStep: 2, GroupID: "g1",
		Axes: map[string]any{"model": "child-model"}, Endpoint: "https://u:secret@gw.example:4000/v1?key=x",
	})
	if err != nil || res.Reason != "completed" || res.Calls != 2 {
		t.Fatalf("reason=%s calls=%d err=%v resErr=%v", res.Reason, res.Calls, err, res.Err)
	}

	// The first request is the parent's request 2, byte for byte.
	if !reflect.DeepEqual(prov.reqs[0].Messages, pprov.reqs[1].Messages) {
		t.Fatalf("fork's first request differs from the parent's request 2:\n%+v\n%+v", prov.reqs[0].Messages, pprov.reqs[1].Messages)
	}

	run, err := db.GetRun(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	want := store.RunLinks{ParentRunID: parent.RunID, ForkStep: 2, GroupID: "g1", AxesJSON: `{"model":"child-model"}`,
		Mode: ModeForward, Endpoint: "gw.example:4000"}
	if run.RunLinks != want || run.Task != "How many ERROR lines?" || run.Model != "child-model" {
		t.Fatalf("run = %+v", run)
	}
	if strings.Contains(run.ConfigJSON, "secret") || !strings.Contains(run.ConfigJSON, `"seed_rows":4`) {
		t.Fatalf("config = %s", run.ConfigJSON)
	}

	rows, err := db.Rows(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range seed {
		r := rows[i]
		if r.Origin != s.ID || r.ID != s.ID || r.Step != s.Step || r.Msg != s.Msg || r.Text() != s.Text() {
			t.Fatalf("seed row %d = %+v, source %+v", i, r, s)
		}
	}
	for _, r := range rows[len(seed):] {
		if r.Origin != "" || r.Step < 2 {
			t.Fatalf("new row %+v", r)
		}
	}
	calls, err := db.Calls(ctx, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0].Step != 2 || calls[1].Step != 3 {
		t.Fatalf("calls = %+v", calls)
	}
	for _, c := range calls {
		if c.PolicyError != "" || c.Error != "" {
			t.Fatalf("call %d: policy=%q err=%q", c.Step, c.PolicyError, c.Error)
		}
		if len(c.View) != len(ledger.VisibleAt(rows, c.Step)) {
			t.Fatalf("call %d view has %d items, %d rows visible", c.Step, len(c.View), len(ledger.VisibleAt(rows, c.Step)))
		}
	}
}

func TestSeedWithDroppedRowsStaysInSync(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	parent, prows, _ := parentRun(t, db, Config{Tools: root.Tools()})

	var seed []ledger.Row
	for _, r := range before(prows, 3) {
		if r.Kind != ledger.KindThinking {
			seed = append(seed, r)
		}
	}
	if len(seed) == len(before(prows, 3)) {
		t.Fatal("parent has no thinking row to drop")
	}
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("done")}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), Seed: seed, ParentRunID: parent.RunID, ForkStep: 3})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	rows, _ := db.Rows(ctx, res.RunID)
	for i, s := range seed {
		if rows[i].ID != ledger.RowID(i) || rows[i].Origin != s.ID {
			t.Fatalf("row %d = %s origin %s, source %s", i, rows[i].ID, rows[i].Origin, s.ID)
		}
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 1 || calls[0].Step != 3 || calls[0].PolicyError != "" {
		t.Fatalf("calls = %+v", calls)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	if run.Task != "How many ERROR lines?" {
		t.Fatalf("task not taken from the seed: %q", run.Task)
	}
	for _, m := range prov.reqs[0].Messages {
		for _, b := range m.Content {
			if b.Type == llm.BlockThinking {
				t.Fatal("dropped thinking row was sent")
			}
		}
	}
}

// countingTool counts how often the harness executes it.
type countingTool struct {
	tool.CoreTool
	n *atomic.Int32
}

// Unwrap lets the approval gate see the registered tool inside
// (capability.Unwrapper); without it the gate refuses the call.
func (c countingTool) Unwrap() tool.CoreTool { return c.CoreTool }

func (c countingTool) Call(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	c.n.Add(1)
	return c.CoreTool.Call(ctx, input, tc)
}

func TestStepModeMakesOneCallAndRunsNoTool(t *testing.T) {
	ctx := context.Background()
	root := fixtureRoot(t)
	var ran atomic.Int32
	var tools []tool.CoreTool
	for _, tl := range root.Tools() {
		tools = append(tools, countingTool{tl, &ran})
	}
	script := func() *scripted {
		return &scripted{turns: [][]llm.StreamEvent{
			append([]llm.StreamEvent{{Type: llm.SETextDelta, Text: "Listing first."}},
				toolTurn(llm.Usage{InputTokens: 120, OutputTokens: 9}, call{"c1", "list_dir", `{}`})...),
			textTurn("never sent"),
		}}
	}

	// Control: the same script in forward mode does execute the tool.
	db := openDB(t)
	if _, err := Run(ctx, Config{Provider: script(), Store: db, Tools: tools, Task: "t", MaxTurns: 1}); err != nil {
		t.Fatal(err)
	}
	if ran.Load() == 0 {
		t.Fatal("control run did not execute the tool; the test proves nothing")
	}
	ran.Store(0)

	for _, nonStreaming := range []bool{false, true} {
		var prov llm.Provider = script()
		if nonStreaming {
			prov = &completer{inner: script()}
		}
		res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: tools, Task: "t", MaxTurns: 10, Mode: ModeStep, NonStreaming: nonStreaming})
		if err != nil {
			t.Fatal(err)
		}
		if res.Reason != ReasonStepComplete || res.Err != nil || res.Calls != 1 || res.Turns != 1 || res.Text != "Listing first." {
			t.Fatalf("nonStreaming=%v: %+v", nonStreaming, res)
		}
		if n := ran.Load(); n != 0 {
			t.Fatalf("nonStreaming=%v: tool executed %d times in step mode", nonStreaming, n)
		}
		run, _ := db.GetRun(ctx, res.RunID)
		if run.Mode != ModeStep || run.TerminalReason != "step_complete" || run.FinalText != "Listing first." || run.EndedAt.IsZero() {
			t.Fatalf("run = %+v", run)
		}
		rows, _ := db.Rows(ctx, res.RunID)
		if len(rows) != 3 || rows[2].Kind != ledger.KindToolUse || rows[2].Step != 1 {
			t.Fatalf("rows = %+v", rows)
		}
		calls, _ := db.Calls(ctx, res.RunID)
		if len(calls) != 1 || calls[0].InputTokens == nil || *calls[0].InputTokens != 120 || calls[0].StopReason != "tool_use" {
			t.Fatalf("calls = %+v", calls)
		}
	}
}

// completer serves Complete by draining a streaming provider, for testing
// non-streaming paths with the same scripts.
type completer struct {
	inner llm.Provider
	reqs  []llm.CompletionRequest
}

func (c *completer) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("streaming not used"))
	}
}

func (c *completer) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	c.reqs = append(c.reqs, req)
	acc := llm.NewAccumulator()
	for ev, err := range c.inner.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

func TestStepRequestMatchesForwardRequest(t *testing.T) {
	// Step mode builds its request itself; it must be what Norma's loop sends
	// at the same point. MaxTokens is left 0 so the loop's default is
	// compared too.
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	temp := 0.3
	cfg := Config{Tools: root.Tools(), Temperature: &temp, System: []string{"sys A", "sys B"}, Policy: policy.Mask{Keep: 0}}
	parent, prows, pprov := parentRun(t, db, cfg)

	for _, at := range []int{1, 2, 3} {
		prov := &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}
		c := cfg
		c.Provider, c.Store, c.Mode = prov, db, ModeStep
		c.Seed, c.ParentRunID, c.ForkStep = before(prows, at), parent.RunID, at
		if _, err := Run(ctx, c); err != nil {
			t.Fatal(err)
		}
		got, want := prov.reqs[0], pprov.reqs[at-1]
		if !reflect.DeepEqual(got.System, want.System) || !reflect.DeepEqual(got.Messages, want.Messages) ||
			!reflect.DeepEqual(got.Tools, want.Tools) || got.MaxTokens != want.MaxTokens ||
			got.Temperature == nil || want.Temperature == nil || *got.Temperature != *want.Temperature ||
			got.DynamicBoundary != want.DynamicBoundary {
			t.Fatalf("step %d request differs from the forward loop's:\nstep    %+v\nforward %+v", at, got, want)
		}
	}
}

func TestSeedValidation(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	_, prows, _ := parentRun(t, db, Config{Tools: root.Tools()})
	before0, _ := db.Runs(ctx)
	seed := before(prows, 3)
	// Ends with a user message, but call c2 is never answered.
	noResult := append([]ledger.Row(nil), seed[:len(seed)-1]...)
	noResult = append(noResult, ledger.Row{ID: "x", Msg: 99, Step: 2, Role: llm.RoleUser, Kind: ledger.KindText, Block: llm.TextBlock("go on")})
	backwards := append([]ledger.Row(nil), seed...)
	backwards[1].Step = 0
	backwards[0].Step = 1
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"starts with assistant", Config{Seed: seed[1:]}, "start with a user message"},
		{"ends with assistant", Config{Seed: seed[:len(seed)-1]}, "end with a user message"},
		{"unpaired tool call", Config{Seed: noResult}, "tool_use without result"},
		{"steps backwards", Config{Seed: backwards}, "backwards"},
		{"fork step too early", Config{Seed: seed, ForkStep: 2}, "not before ForkStep 2"},
		{"fork step without seed", Config{ForkStep: 2, Task: "t"}, "needs a Seed"},
		{"unknown mode", Config{Mode: "sideways", Task: "t"}, "unknown mode"},
	} {
		tc.cfg.Provider, tc.cfg.Store = &scripted{}, db
		_, err := Run(ctx, tc.cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if after, _ := db.Runs(ctx); len(after) != len(before0) {
		t.Fatal("a rejected configuration created a run")
	}
}

// fixedAux is a provider that answers every request with one text reply and
// keeps the requests.
type fixedAux struct {
	mu    sync.Mutex
	reply string
	usage llm.Usage
	err   error
	reqs  []llm.CompletionRequest
}

func (f *fixedAux) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		if f.err != nil {
			yield(llm.StreamEvent{}, f.err)
			return
		}
		for _, ev := range []llm.StreamEvent{
			{Type: llm.SEMessageStart, Usage: f.usage},
			{Type: llm.SETextDelta, Text: f.reply},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
			{Type: llm.SEMessageStop},
		} {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (f *fixedAux) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return (&completer{inner: f}).Complete(ctx, req)
}

// auxPolicy asks Aux one question per request and keeps the answers.
type auxPolicy struct {
	mu      sync.Mutex
	answers []string
	errs    []error
	nilAux  bool
}

func (p *auxPolicy) Name() string { return "aux-test" }
func (p *auxPolicy) Decide(ctx context.Context, req policy.Request) ([]policy.Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Aux == nil {
		p.nilAux = true
		return nil, nil
	}
	a, err := req.Aux.Complete(ctx, "summarise", "be brief", "summarise step", 0)
	p.answers, p.errs = append(p.answers, a), append(p.errs, err)
	return nil, err
}

func TestAuxCallsAreRecorded(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	aux := &fixedAux{reply: "SUMMARY", usage: llm.Usage{InputTokens: 11, OutputTokens: 3}}
	pol := &auxPolicy{}
	prov := &scripted{turns: [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("done")}}
	res, err := Run(ctx, Config{Provider: prov, Model: "big", Store: db, Policy: pol, Tools: root.Tools(), Task: "t",
		MaxTurns: 5, AuxProvider: aux, AuxModel: "small"})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	if pol.nilAux || len(pol.answers) != 2 || pol.answers[0] != "SUMMARY" || pol.errs[0] != nil {
		t.Fatalf("policy saw %+v %v nil=%v", pol.answers, pol.errs, pol.nilAux)
	}
	r := aux.reqs[0]
	if len(r.System) != 1 || r.System[0] != "be brief" || len(r.Messages) != 1 || r.Messages[0].Text() != "summarise step" ||
		r.MaxTokens != DefaultAuxMaxTokens || len(r.Tools) != 0 {
		t.Fatalf("aux request = %+v", r)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("aux calls went to the run's provider: %d requests", len(prov.reqs))
	}
	got, _, err := db.RunAuxCalls(ctx, res.RunID, 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("aux calls = %+v, %v", got, err)
	}
	for i, a := range got {
		if a.Seq != i+1 || a.Step != i+1 || a.Purpose != "summarise" || a.Model != "small" || a.Error != "" ||
			a.InputTokens == nil || *a.InputTokens != 11 || *a.OutputTokens != 3 || a.Latency < 0 || a.StartedAt.IsZero() {
			t.Fatalf("aux call %d = %+v", i, a)
		}
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 2 {
		t.Fatalf("aux calls leaked into calls: %d", len(calls))
	}
}

func TestAuxDefaultsToRunProviderAndRecordsErrors(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	// Without AuxProvider the run's own provider serves the aux call: the
	// script's first turn answers the aux question, the second the request.
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("from the run provider"), textTurn("done")}}
	pol := &auxPolicy{}
	res, err := Run(ctx, Config{Provider: prov, Model: "big", Store: db, Policy: pol, Task: "t"})
	if err != nil || res.Reason != "completed" || len(prov.reqs) != 2 || pol.answers[0] != "from the run provider" {
		t.Fatalf("reason=%s err=%v reqs=%d answers=%v", res.Reason, err, len(prov.reqs), pol.answers)
	}
	got, _, _ := db.RunAuxCalls(ctx, res.RunID, 0)
	if len(got) != 1 || got[0].Model != "big" || got[0].InputTokens != nil {
		t.Fatalf("aux calls = %+v", got)
	}

	// A failing aux call is recorded with its error and returned to the
	// policy, whose error makes that request go out full.
	pol = &auxPolicy{}
	res, err = Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("done")}}, Store: db, Policy: pol, Task: "t",
		AuxProvider: &fixedAux{err: errors.New("aux down")}})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	if pol.errs[0] == nil || !strings.Contains(pol.errs[0].Error(), "aux down") {
		t.Fatalf("policy error = %v", pol.errs)
	}
	got, _, _ = db.RunAuxCalls(ctx, res.RunID, 0)
	if len(got) != 1 || got[0].Error != "aux down" {
		t.Fatalf("aux calls = %+v", got)
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if !strings.Contains(calls[0].PolicyError, "aux down") {
		t.Fatalf("call = %+v", calls[0])
	}
}

// failingAuxStore fails every aux write.
type failingAuxStore struct{ *store.DB }

func (failingAuxStore) RecordAuxCall(context.Context, store.AuxCall) error {
	return errors.New("aux table full")
}

func TestAuxStoreFailureStopsRun(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	prov := &scripted{turns: [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("done")}}
	res, err := Run(ctx, Config{Provider: prov, Store: failingAuxStore{db}, Policy: &auxPolicy{}, Tools: fixtureRoot(t).Tools(),
		Task: "t", MaxTurns: 5, AuxProvider: &fixedAux{reply: "s"}})
	if err == nil || !strings.Contains(err.Error(), "aux table full") || res.Reason != ReasonBenchError {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	if len(prov.reqs) > 1 {
		t.Fatalf("%d requests made after the failed write", len(prov.reqs))
	}
}

func TestEndpointOf(t *testing.T) {
	for in, want := range map[string]string{
		"http://gateway.example:4000/v1":                "gateway.example:4000",
		"https://user:secret@gw.example:8443/v1?k=x": "gw.example:8443",
		"localhost:8080":                             "localhost:8080",
		"user:pw@10.0.0.5:11434/v1":                  "10.0.0.5:11434",
		"http://[::1]:9000/":                         "[::1]:9000",
		"":                                           "",
		"http://%zz":                                 "",
	} {
		if got := EndpointOf(in); got != want {
			t.Errorf("EndpointOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAppendTaskContinuesAChat(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	parent, prows, pprov := parentRun(t, db, Config{Tools: root.Tools()})
	last := prows[len(prows)-1]
	if last.Role != llm.RoleAssistant {
		t.Fatalf("parent should end with its answer, ends with %+v", last)
	}

	// The whole conversation so far is the seed; the new user turn follows.
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("Of those, 3 are from the api service.")}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), Seed: prows, AppendTask: true,
		Task: "Which service logged them?", ParentRunID: parent.RunID})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("reason=%s err=%v resErr=%v", res.Reason, err, res.Err)
	}
	run, _ := db.GetRun(ctx, res.RunID)
	if run.Task != "Which service logged them?" || run.ParentRunID != parent.RunID || !strings.Contains(run.ConfigJSON, `"append_task":true`) {
		t.Fatalf("run = %+v", run)
	}

	// The request is the parent's conversation, its final answer, then the
	// new user message.
	sent := prov.reqs[0].Messages
	wantPrefix := append(append([]llm.Message(nil), pprov.reqs[2].Messages...), llm.Message{Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{last.Block}})
	if len(sent) != len(wantPrefix)+1 || !reflect.DeepEqual(sent[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("request = %+v\nwant prefix %+v", sent, wantPrefix)
	}
	if m := sent[len(sent)-1]; m.Role != llm.RoleUser || m.Text() != "Which service logged them?" {
		t.Fatalf("appended message = %+v", m)
	}

	rows, _ := db.Rows(ctx, res.RunID)
	if len(rows) != len(prows)+2 {
		t.Fatalf("rows = %d, want seed %d + task + answer", len(rows), len(prows))
	}
	task := rows[len(prows)]
	if task.Origin != "" || task.Role != llm.RoleUser || task.Text() != "Which service logged them?" || task.Step != last.Step ||
		task.Msg != rows[len(prows)-1].Msg+1 {
		t.Fatalf("task row = %+v", task)
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 1 || calls[0].Step != last.Step+1 || calls[0].PolicyError != "" ||
		len(calls[0].View) != len(prows)+1 {
		t.Fatalf("calls = %+v", calls)
	}

	// Without AppendTask the same seed is refused (it ends with the
	// assistant), and AppendTask with no task text is refused.
	before0, _ := db.Runs(ctx)
	if _, err := Run(ctx, Config{Provider: &scripted{}, Store: db, Seed: prows, Task: "x"}); err == nil ||
		!strings.Contains(err.Error(), "unless AppendTask") {
		t.Fatalf("seed ending with assistant, no AppendTask: %v", err)
	}
	if _, err := Run(ctx, Config{Provider: &scripted{}, Store: db, Seed: prows, AppendTask: true, Task: "  "}); err == nil ||
		!strings.Contains(err.Error(), "needs a Task") {
		t.Fatalf("AppendTask without task: %v", err)
	}
	// With AppendTask the seed must end with a completed assistant turn: not
	// a tool call, and not tool results or another user message.
	if _, err := Run(ctx, Config{Provider: &scripted{}, Store: db, Seed: before(prows, 2)[:3], AppendTask: true, Task: "x"}); err == nil ||
		!strings.Contains(err.Error(), "calls a tool") {
		t.Fatalf("seed ending on a tool call: %v", err)
	}
	if _, err := Run(ctx, Config{Provider: &scripted{}, Store: db, Seed: before(prows, 3), AppendTask: true, Task: "x"}); err == nil ||
		!strings.Contains(err.Error(), "completed assistant turn, ends with user") {
		t.Fatalf("seed ending on tool results: %v", err)
	}
	if after, _ := db.Runs(ctx); len(after) != len(before0) {
		t.Fatal("a rejected configuration created a run")
	}
}

func TestOverheadAndCalibrationRecorded(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	system := []string{"You are terse."}
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{InputTokens: 900, OutputTokens: 5}, call{"c1", "list_dir", `{}`}),
		textTurn("done"), // no usage reported, like many local servers
	}}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), System: system, Task: "t", MaxTurns: 5})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("reason=%s err=%v", res.Reason, err)
	}
	want := EstimateOverhead(nil, system, prov.reqs[0].Tools)
	if want <= (ledger.EstimateCounter{}).Count(llm.TextBlock(system[0])) {
		t.Fatalf("overhead %d does not include the tool definitions", want)
	}
	calls, _ := db.Calls(ctx, res.RunID)
	for _, c := range calls {
		if c.EstOverheadTokens != want {
			t.Fatalf("call %d overhead = %d, want %d", c.Step, c.EstOverheadTokens, want)
		}
	}
	c1 := calls[0]
	if c1.Calibration == nil || *c1.Calibration != 900/float64(c1.EstViewTokens+want) {
		t.Fatalf("calibration = %v, view %d overhead %d", c1.Calibration, c1.EstViewTokens, want)
	}
	if calls[1].Calibration != nil || calls[1].EstViewTokens == 0 {
		t.Fatalf("call without usage: %+v", calls[1])
	}
	latest, ok, err := db.LatestCalibration(ctx, res.RunID)
	if err != nil || !ok || latest.Step != 1 || latest.Factor != *c1.Calibration {
		t.Fatalf("latest = %+v %v %v", latest, ok, err)
	}
}

func TestCalibration(t *testing.T) {
	n := func(v int) *int { return &v }
	if c := Calibration(n(300), 100, 50); c == nil || *c != 2 {
		t.Fatalf("got %v", c)
	}
	for _, c := range []*float64{Calibration(nil, 100, 50), Calibration(n(0), 100, 50), Calibration(n(10), 0, 0)} {
		if c != nil {
			t.Fatalf("want nil, got %v", *c)
		}
	}
}

// sleepy answers every request after a pause, like a slow local server.
type sleepy struct {
	pause time.Duration
	calls atomic.Int32
}

func (s *sleepy) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	s.calls.Add(1)
	return func(yield func(llm.StreamEvent, error) bool) {
		time.Sleep(s.pause)
		for _, ev := range textTurn("ok") {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (s *sleepy) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return (&completer{inner: s}).Complete(ctx, req)
}

// slot is a one-request-at-a-time gate that counts its uses.
type slot struct {
	ch   chan struct{}
	uses atomic.Int32
}

func newSlot() *slot { return &slot{ch: make(chan struct{}, 1)} }

func (s *slot) gate(ctx context.Context) (func(), error) {
	s.uses.Add(1)
	select {
	case s.ch <- struct{}{}:
		return func() { <-s.ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestGateWaitIsNotLatency(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	g := newSlot()
	prov := &sleepy{pause: 50 * time.Millisecond}
	var wg sync.WaitGroup
	ids := make([]string, 2)
	start := time.Now()
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := Run(ctx, Config{Provider: prov, Store: db, Task: "t", Gate: g.gate})
			if err != nil || res.Reason != "completed" {
				t.Errorf("run %d: %s %v", i, res.Reason, err)
			}
			ids[i] = res.RunID
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	if wall < 95*time.Millisecond {
		t.Fatalf("wall %s: the gate did not serialise the calls", wall)
	}
	for _, id := range ids {
		calls, _ := db.Calls(ctx, id)
		if len(calls) != 1 || calls[0].Latency >= 90*time.Millisecond || calls[0].Latency < 40*time.Millisecond {
			t.Fatalf("run %s latency %v includes the wait (wall %s)", id, calls[0].Latency, wall)
		}
	}
	if g.uses.Load() != 2 {
		t.Fatalf("gate used %d times", g.uses.Load())
	}
}

func TestGateRefusalAndAuxCalls(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)

	// A refused request never reaches the provider and is recorded with the
	// gate's error.
	prov := &sleepy{}
	res, err := Run(ctx, Config{Provider: prov, Store: db, Task: "t",
		Gate: func(context.Context) (func(), error) { return nil, errors.New("session closed") }})
	if err != nil || res.Reason != "model_error" || prov.calls.Load() != 0 {
		t.Fatalf("reason=%s err=%v provider calls=%d", res.Reason, err, prov.calls.Load())
	}
	calls, _ := db.Calls(ctx, res.RunID)
	if len(calls) != 1 || !strings.Contains(calls[0].Error, "gate: session closed") {
		t.Fatalf("calls = %+v", calls)
	}

	// Aux calls pass through the gate too; the non-streaming path is gated.
	g := newSlot()
	pol := &auxPolicy{}
	res, err = Run(ctx, Config{Provider: &completer{inner: &sleepy{}}, NonStreaming: true, Store: db, Task: "t", Policy: pol,
		AuxProvider: &fixedAux{reply: "s"}, Gate: g.gate})
	if err != nil || res.Reason != "completed" || g.uses.Load() != 2 || pol.answers[0] != "s" {
		t.Fatalf("reason=%s err=%v gate uses=%d answers=%v", res.Reason, err, g.uses.Load(), pol.answers)
	}

	// A refused aux call is recorded with the error and reaches the policy.
	pol = &auxPolicy{}
	aux := &fixedAux{reply: "s"}
	n := 0
	res, err = Run(ctx, Config{Provider: &sleepy{}, Store: db, Task: "t", Policy: pol, AuxProvider: aux,
		Gate: func(context.Context) (func(), error) {
			n++
			if n == 1 { // the aux call comes first, while the view is built
				return nil, errors.New("busy")
			}
			return nil, nil // a nil release is allowed
		}})
	if err != nil || res.Reason != "completed" || len(aux.reqs) != 0 || pol.errs[0] == nil {
		t.Fatalf("reason=%s err=%v aux reqs=%d policy errs=%v", res.Reason, err, len(aux.reqs), pol.errs)
	}
	got, _, _ := db.RunAuxCalls(ctx, res.RunID, 0)
	if len(got) != 1 || !strings.Contains(got[0].Error, "gate: busy") {
		t.Fatalf("aux calls = %+v", got)
	}
}

// budgetSpy records the budget it is given at each request.
type budgetSpy struct {
	mu      sync.Mutex
	budgets []policy.Budget
}

func (p *budgetSpy) Name() string { return "budget-spy" }
func (p *budgetSpy) Decide(_ context.Context, req policy.Request) ([]policy.Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.budgets = append(p.budgets, req.Budget)
	return nil, nil
}

func TestPolicySeesOverhead(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	for _, mode := range []string{ModeForward, ModeStep} {
		spy := &budgetSpy{}
		prov := &scripted{turns: [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("done")}}
		res, err := Run(ctx, Config{Provider: prov, Store: db, Policy: spy, Tools: root.Tools(), Task: "t", MaxTurns: 5, Mode: mode,
			Budget: policy.Budget{Target: 5000, ContextWindow: 8000}})
		if err != nil {
			t.Fatal(err)
		}
		calls, _ := db.Calls(ctx, res.RunID)
		if len(spy.budgets) != len(calls) || len(calls) == 0 {
			t.Fatalf("%s: %d budgets for %d calls", mode, len(spy.budgets), len(calls))
		}
		for i, b := range spy.budgets {
			if b.Overhead <= 0 || b.Overhead != calls[i].EstOverheadTokens || b.Target != 5000 || b.ContextWindow != 8000 {
				t.Fatalf("%s request %d: budget %+v, recorded overhead %d", mode, i+1, b, calls[i].EstOverheadTokens)
			}
		}
	}
	// An overhead the caller sets is kept.
	spy := &budgetSpy{}
	if _, err := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}, Store: db, Policy: spy, Task: "t",
		Budget: policy.Budget{Overhead: 1234}}); err != nil {
		t.Fatal(err)
	}
	if spy.budgets[0].Overhead != 1234 {
		t.Fatalf("caller's overhead replaced: %+v", spy.budgets[0])
	}
	// A negative overhead means the policy sees none; config_json records
	// what the policy saw either way.
	spy = &budgetSpy{}
	res, err := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}, Store: db, Policy: spy, Task: "t",
		Tools: root.Tools(), Budget: policy.Budget{Overhead: -1}})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := db.GetRun(ctx, res.RunID)
	calls, _ := db.Calls(ctx, res.RunID)
	if spy.budgets[0].Overhead != 0 || calls[0].EstOverheadTokens == 0 || !strings.Contains(r.ConfigJSON, `"policy_overhead":0`) {
		t.Fatalf("negative overhead: policy saw %d, recorded %d, config %s", spy.budgets[0].Overhead, calls[0].EstOverheadTokens, r.ConfigJSON)
	}
}

func TestLastStopReason(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	cut := []llm.StreamEvent{
		{Type: llm.SETextDelta, Text: "half a sen"},
		{Type: llm.SEMessageDelta, StopReason: "max_tokens"},
		{Type: llm.SEMessageStop},
	}
	for _, tc := range []struct {
		mode  string
		turns [][]llm.StreamEvent
		want  string
	}{
		{ModeForward, [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("done")}, "end_turn"},
		// Norma resumes a cut-off reply up to three times in forward mode.
		{ModeForward, [][]llm.StreamEvent{cut, cut, cut, cut}, "max_tokens"},
		{ModeForward, [][]llm.StreamEvent{cut, textTurn("tence.")}, "end_turn"},
		{ModeStep, [][]llm.StreamEvent{cut}, "max_tokens"},
		{ModeStep, [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`})}, "tool_use"},
	} {
		res, err := Run(ctx, Config{Provider: &scripted{turns: tc.turns}, Store: db, Policy: policy.None{}, Tools: fixtureRoot(t).Tools(),
			Task: "t", MaxTurns: 5, Mode: tc.mode})
		if err != nil {
			t.Fatal(err)
		}
		calls, _ := db.Calls(ctx, res.RunID)
		if res.LastStopReason != tc.want || calls[len(calls)-1].StopReason != tc.want {
			t.Errorf("%s: LastStopReason %q, recorded %q, want %q", tc.mode, res.LastStopReason, calls[len(calls)-1].StopReason, tc.want)
		}
	}
}

// Tool inputs are kept byte for byte through the store, so a fork's first
// request equals the parent's even when the model wrote spaced JSON with
// characters encoding/json would escape.
func TestForkKeepsToolInputBytes(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	odd := "{\"pattern\":  \"a>b & <c>\" ,\n \"path\" : \"api.log\"}"
	pprov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "grep", odd}),
		toolTurn(llm.Usage{}, call{"c2", "list_dir", `{ }`}),
		textTurn("done"),
	}}
	parent, err := Run(ctx, Config{Provider: pprov, Store: db, Tools: root.Tools(), Task: "t", MaxTurns: 10, Model: "m"})
	if err != nil || parent.Reason != "completed" {
		t.Fatalf("parent: %s %v %v", parent.Reason, err, parent.Err)
	}
	if got := string(pprov.reqs[1].Messages[1].Content[0].Input); got != odd {
		t.Fatalf("fixture: the parent sent %q, not the model's bytes", got)
	}
	rows, err := db.Rows(ctx, parent.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if string(rows[1].Block.Input) != odd {
		t.Fatalf("stored input = %q", rows[1].Block.Input)
	}
	for _, mode := range []string{ModeForward, ModeStep} {
		prov := &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}
		res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: root.Tools(), MaxTurns: 10, Model: "m", Mode: mode,
			Seed: before(rows, 3), ParentRunID: parent.RunID, ForkStep: 3})
		if err != nil || res.Err != nil {
			t.Fatalf("%s: %v %v", mode, err, res.Err)
		}
		if !reflect.DeepEqual(prov.reqs[0].Messages, pprov.reqs[2].Messages) || !reflect.DeepEqual(prov.reqs[0].Tools, pprov.reqs[2].Tools) ||
			!reflect.DeepEqual(prov.reqs[0].System, pprov.reqs[2].System) {
			t.Fatalf("%s: fork request differs from the parent's request 3:\n%s\n%s", mode,
				prov.reqs[0].Messages[1].Content[0].Input, pprov.reqs[2].Messages[1].Content[0].Input)
		}
		// The seed's token counts are those of the parent's rows.
		frows, _ := db.Rows(ctx, res.RunID)
		for i, r := range before(rows, 3) {
			if frows[i].Tokens != r.Tokens {
				t.Fatalf("%s: row %d tokens %d, parent %d", mode, i, frows[i].Tokens, r.Tokens)
			}
		}
	}
}

// primeSpy is a Primer that records what it was primed with.
type primeSpy struct {
	budgetSpy
	rows []ledger.Row
	rec  policy.Recorded
	err  error
}

func (p *primeSpy) Prime(rows []ledger.Row, rec policy.Recorded) error {
	p.rows, p.rec = rows, rec
	return p.err
}

func TestPrimeBeforeFirstRequest(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := fixtureRoot(t)
	parent, prows, _ := parentRun(t, db, Config{Tools: root.Tools()})
	seed := before(prows, 3)
	rec := &policy.Recorded{Policy: "budget-spy", ForkStep: 3}
	for _, tc := range []struct {
		pol  policy.ContextPolicy
		want string
	}{
		{&primeSpy{}, "primed"},
		{&primeSpy{err: errors.New("no record")}, "cold: no record"},
		{&budgetSpy{}, "stateless"},
	} {
		res, err := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}, Store: db, Policy: tc.pol,
			Tools: root.Tools(), Seed: seed, ParentRunID: parent.RunID, ForkStep: 3, Mode: ModeStep, Prime: rec})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := db.GetRun(ctx, res.RunID)
		if !strings.Contains(r.ConfigJSON, `"policy_prime":"`+tc.want+`"`) {
			t.Fatalf("%s: config %s", tc.want, r.ConfigJSON)
		}
		spy, ok := tc.pol.(*primeSpy)
		if !ok {
			continue
		}
		// Primed with the rows as recorded, before the first request.
		frows, _ := db.Rows(ctx, res.RunID)
		if !reflect.DeepEqual(spy.rows, before(frows, 3)) || spy.rec.ForkStep != 3 || len(spy.budgets) != 1 {
			t.Fatalf("primed with %+v, recorded %+v", spy.rows, before(frows, 3))
		}
		for _, r := range spy.rows {
			if r.Origin == "" {
				t.Fatalf("row %s without origin", r.ID)
			}
		}
	}
	// No Prime: nothing recorded.
	res, _ := Run(ctx, Config{Provider: &scripted{turns: [][]llm.StreamEvent{textTurn("x")}}, Store: db, Policy: &primeSpy{}, Task: "t"})
	if r, _ := db.GetRun(ctx, res.RunID); strings.Contains(r.ConfigJSON, "policy_prime") {
		t.Fatalf("config %s", r.ConfigJSON)
	}
}

// A final answer cut off at the output token limit and resumed by Norma is
// returned whole, and the resumption is counted.
func TestResumedAnswerIsJoined(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	cutAt := func(text string) []llm.StreamEvent {
		return []llm.StreamEvent{{Type: llm.SETextDelta, Text: text}, {Type: llm.SEMessageDelta, StopReason: "max_tokens"}, {Type: llm.SEMessageStop}}
	}
	for _, tc := range []struct {
		turns          [][]llm.StreamEvent
		text           string
		resumed, final int
	}{
		{[][]llm.StreamEvent{cutAt("I counted "), textTurn("7 files")}, "I counted 7 files", 1, 1},
		{[][]llm.StreamEvent{cutAt("I "), cutAt("counted "), textTurn("7 files")}, "I counted 7 files", 2, 2},
		// A resumption before a tool call is counted but is not part of the
		// final answer.
		{[][]llm.StreamEvent{cutAt("Let me "), toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("7 files")}, "7 files", 1, 0},
		{[][]llm.StreamEvent{textTurn("7 files")}, "7 files", 0, 0},
	} {
		res, err := Run(ctx, Config{Provider: &scripted{turns: tc.turns}, Store: db, Policy: policy.None{}, Tools: fixtureRoot(t).Tools(),
			Task: "t", MaxTurns: 5, Mode: ModeForward})
		if err != nil {
			t.Fatal(err)
		}
		run, _ := db.GetRun(ctx, res.RunID)
		if res.Text != tc.text || res.Resumed != tc.resumed || res.FinalResumed != tc.final || run.FinalText != tc.text {
			t.Errorf("Text %q (recorded %q), Resumed %d, FinalResumed %d; want %q, %d, %d", res.Text, run.FinalText,
				res.Resumed, res.FinalResumed, tc.text, tc.resumed, tc.final)
		}
	}
}

// A run that ends normally on a reply with no text and no tool call (only a
// thinking block) keeps Norma's reason but says the reply was empty.
func TestEmptyFinalReply(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	thinkingOnly := []llm.StreamEvent{
		{Type: llm.SEThinkingDelta, Text: "hmm"},
		{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		{Type: llm.SEMessageStop},
	}
	nothing := []llm.StreamEvent{{Type: llm.SEMessageDelta, StopReason: "end_turn"}, {Type: llm.SEMessageStop}}
	tool := toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`})
	for _, tc := range []struct {
		name   string
		mode   string
		turns  [][]llm.StreamEvent
		reason string
		empty  bool
	}{
		{"forward thinking only", ModeForward, [][]llm.StreamEvent{tool, thinkingOnly}, "completed", true},
		{"forward no content", ModeForward, [][]llm.StreamEvent{tool, nothing}, "completed", true},
		{"forward text", ModeForward, [][]llm.StreamEvent{tool, textTurn("7 files")}, "completed", false},
		{"step thinking only", ModeStep, [][]llm.StreamEvent{thinkingOnly}, "step_complete", true},
		{"step tool call", ModeStep, [][]llm.StreamEvent{tool}, "step_complete", false},
		{"forward max turns", ModeForward, [][]llm.StreamEvent{tool, tool, tool}, "max_turns", false},
	} {
		res, err := Run(ctx, Config{Provider: &scripted{turns: tc.turns}, Store: db, Policy: policy.None{}, Tools: fixtureRoot(t).Tools(),
			Task: "t", MaxTurns: 2, Mode: tc.mode})
		if err != nil {
			t.Fatal(err)
		}
		run, _ := db.GetRun(ctx, res.RunID)
		recorded := strings.Contains(run.ConfigJSON, `"final_reply":"empty"`)
		if string(res.Reason) != tc.reason || res.EmptyFinalReply != tc.empty || recorded != tc.empty {
			t.Errorf("%s: reason %s, EmptyFinalReply %v, recorded %v", tc.name, res.Reason, res.EmptyFinalReply, recorded)
		}
		sums, _, _ := db.ListRuns(ctx, 1, 0, 0)
		if (sums[0].FinalReply == FinalReplyEmpty) != tc.empty {
			t.Errorf("%s: RunSummary.FinalReply %q", tc.name, sums[0].FinalReply)
		}
	}
}
