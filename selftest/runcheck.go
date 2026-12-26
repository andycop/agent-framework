package selftest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// scripted is a fake llm.Provider: it plays back one turn per request and
// keeps every request it was sent. No network is involved.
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
			yield(llm.StreamEvent{}, fmt.Errorf("scripted provider: no turn %d in the script", n+1))
			return
		}
		for _, ev := range s.turns[n] {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (s *scripted) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range s.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

func (s *scripted) requests() []llm.CompletionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]llm.CompletionRequest(nil), s.reqs...)
}

// toolTurn is a model turn that calls one tool.
func toolTurn(id, name, input string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEMessageStart, Usage: llm.Usage{InputTokens: 100, OutputTokens: 10}},
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name, ToolIndex: 0},
		{Type: llm.SEToolInputJSON, Text: input},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

// textTurn is a model turn that answers.
func textTurn(s string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEMessageStart, Usage: llm.Usage{InputTokens: 120, OutputTokens: 12}},
		{Type: llm.SETextDelta, Text: s},
		{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		{Type: llm.SEMessageStop},
	}
}

// stalled is a provider that never answers until its context is done, like
// a server that accepted the connection and then hung.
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

// countingTool counts the calls that reach a tool.
type countingTool struct {
	tool.CoreTool
	n *atomic.Int32
}

// Unwrap lets the approval gate identify the registered tool inside
// (capability.Unwrapper); without it the gate refuses the call.
func (c countingTool) Unwrap() tool.CoreTool { return c.CoreTool }

func (c countingTool) Call(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	c.n.Add(1)
	return c.CoreTool.Call(ctx, input, tc)
}

// runSetup is a fixture tree, its tools wrapped to count calls, and a new
// database.
type runSetup struct {
	f     *fixture
	tools []tool.CoreTool
	ran   *atomic.Int32
	db    *store.DB
	dbPth string
}

func (e *Env) runSetup() (*runSetup, error) {
	f, err := e.fixture()
	if err != nil {
		return nil, err
	}
	ts, err := e.openTools(f.root, tools.Limits{})
	if err != nil {
		return nil, err
	}
	rs := &runSetup{f: f, ran: &atomic.Int32{}, dbPth: filepath.Join(e.Dir, "af.db")}
	for _, ct := range ts.list() {
		rs.tools = append(rs.tools, countingTool{ct, rs.ran})
	}
	db, _, err := e.openStore(rs.dbPth)
	if err != nil {
		return nil, fmt.Errorf("open the database: %w", err)
	}
	rs.db = db
	return rs, nil
}

const runTask = "What does inside.txt say on line 2?"
const runAnswer = "Line 2 of inside.txt says: needle here."

// parentConfig is the forward run that run-end-to-end and run-fork-step
// both start from: read_file, then grep, then an answer.
func (rs *runSetup) parentConfig(prov llm.Provider) adapter.Config {
	temp := 0.25
	return adapter.Config{
		Provider: prov, Model: "scripted", Store: rs.db, Tools: rs.tools,
		System: []string{"selftest system prompt"}, Task: runTask, MaxTurns: 6,
		Temperature: &temp, MaxDuration: 30 * time.Second,
	}
}

func parentScript() *scripted {
	return &scripted{turns: [][]llm.StreamEvent{
		toolTurn("c1", "read_file", `{"path":"inside.txt"}`),
		toolTurn("c2", "grep", `{"pattern":"needle","path":"sub"}`),
		textTurn(runAnswer),
	}}
}

// checkParent verifies the recorded parent run and returns its rows.
func (rs *runSetup) checkParent(ctx context.Context, res adapter.Result, err error) ([]ledger.Row, error) {
	if err != nil {
		return nil, fmt.Errorf("adapter.Run returned a bench error: %w", err)
	}
	if res.Reason != harness.ReasonCompleted || res.Err != nil || res.Text != runAnswer || res.Calls != 3 {
		return nil, fmt.Errorf("expected reason completed, 3 calls and the scripted answer, got reason %s, %d calls, text %q, err %v", res.Reason, res.Calls, res.Text, res.Err)
	}
	if n := rs.ran.Load(); n != 2 {
		return nil, fmt.Errorf("expected the 2 scripted tool calls to execute, %d did", n)
	}
	run, err := rs.db.GetRun(ctx, res.RunID)
	if err != nil {
		return nil, err
	}
	if run.TerminalReason != "completed" || run.EndedAt.IsZero() || run.Task != runTask || run.FinalText != runAnswer || run.Mode != adapter.ModeForward {
		return nil, fmt.Errorf("run row: expected completed, ended, task and answer recorded, mode forward; got %+v", run)
	}
	rows, err := rs.db.Rows(ctx, res.RunID)
	if err != nil {
		return nil, err
	}
	// task, read_file use, its result, grep use, its result, answer
	want := []struct {
		role llm.Role
		kind ledger.Kind
		step int
		tool string
	}{
		{llm.RoleUser, ledger.KindText, 0, ""},
		{llm.RoleAssistant, ledger.KindToolUse, 1, "read_file"},
		{llm.RoleUser, ledger.KindToolResult, 1, "read_file"},
		{llm.RoleAssistant, ledger.KindToolUse, 2, "grep"},
		{llm.RoleUser, ledger.KindToolResult, 2, "grep"},
		{llm.RoleAssistant, ledger.KindText, 3, ""},
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s/%s/step%d/%s", r.Role, r.Kind, r.Step, r.ToolName))
	}
	if len(rows) != len(want) {
		return nil, fmt.Errorf("expected %d ledger rows, got %d: %s", len(want), len(rows), strings.Join(got, ", "))
	}
	for i, w := range want {
		r := rows[i]
		if r.Role != w.role || r.Kind != w.kind || r.Step != w.step || r.ToolName != w.tool {
			return nil, fmt.Errorf("ledger row %d: expected %s/%s/step%d/%s, got %s", i+1, w.role, w.kind, w.step, w.tool, got[i])
		}
	}
	if txt := rows[2].Text(); !strings.Contains(txt, "needle here") {
		return nil, fmt.Errorf("read_file result row: expected the file's text, got %s", clip(txt))
	}
	if txt := rows[4].Text(); !strings.Contains(txt, "sub/notes.txt:2: needle again") {
		return nil, fmt.Errorf("grep result row: expected the match with a slash path, got %s", clip(txt))
	}
	calls, err := rs.db.Calls(ctx, res.RunID)
	if err != nil {
		return nil, err
	}
	if len(calls) != 3 {
		return nil, fmt.Errorf("expected 3 recorded calls, got %d", len(calls))
	}
	for i, c := range calls {
		if c.Step != i+1 || c.Error != "" || c.PolicyError != "" || c.InputTokens == nil {
			return nil, fmt.Errorf("call %d: expected step %d, no error, reported usage; got %+v", i+1, i+1, c)
		}
	}
	return rows, nil
}

func checkRunEndToEnd(ctx context.Context, e *Env) error {
	rs, err := e.runSetup()
	if err != nil {
		return err
	}
	prov := parentScript()
	res, err := e.tgt.adapterRun(ctx, rs.parentConfig(prov))
	if _, err := rs.checkParent(ctx, res, err); err != nil {
		return err
	}
	if n := len(prov.requests()); n != 3 {
		return fmt.Errorf("expected the provider to get 3 requests, it got %d", n)
	}
	// The read-only path the viewer uses sees the same run.
	ro, err := store.OpenReadOnly(rs.dbPth)
	if err != nil {
		return fmt.Errorf("open read-only beside the writer: %w", err)
	}
	closeRO := e.closer(ro.Close)
	runs, _, err := ro.ListRuns(ctx, 10, 0, 100)
	if err != nil || len(runs) != 1 || runs[0].ID != res.RunID || runs[0].Calls != 3 || runs[0].TerminalReason != "completed" {
		return fmt.Errorf("read-only list: expected the run with 3 calls, completed; got %+v, err %v", runs, err)
	}
	closeRO()
	e.notef("scripted run: read_file and grep executed, answer recorded, 6 rows and 3 calls, reason completed")
	return nil
}

func checkRunForkStep(ctx context.Context, e *Env) error {
	rs, err := e.runSetup()
	if err != nil {
		return err
	}
	pprov := parentScript()
	pcfg := rs.parentConfig(pprov)
	pres, err := e.tgt.adapterRun(ctx, pcfg)
	prows, err := rs.checkParent(ctx, pres, err)
	if err != nil {
		return fmt.Errorf("parent run: %w", err)
	}
	// The counter saw the parent's 2 tool calls (checkParent), so it works;
	// reset it for the fork.
	rs.ran.Store(0)
	const at = 2
	var seed []ledger.Row
	for _, r := range prows {
		if r.Step < at {
			seed = append(seed, r)
		}
	}
	// The fork's model asks for a tool; step mode must not run it.
	fprov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn("f1", "read_file", `{"path":"sub/notes.txt"}`),
		textTurn("a second call must never happen"),
	}}
	fcfg := pcfg
	fcfg.Provider = fprov
	fcfg.Seed, fcfg.ParentRunID, fcfg.ForkStep, fcfg.Mode = seed, pres.RunID, at, adapter.ModeStep
	fres, err := e.tgt.adapterRun(ctx, fcfg)
	if err != nil {
		return fmt.Errorf("fork: adapter.Run returned a bench error: %w", err)
	}
	reqs := fprov.requests()
	if len(reqs) != 1 {
		return fmt.Errorf("expected the fork to make exactly 1 model call, it made %d", len(reqs))
	}
	if n := rs.ran.Load(); n != 0 {
		return fmt.Errorf("expected the fork to execute no tool, %d tool call(s) ran", n)
	}
	if fres.Reason != adapter.ReasonStepComplete || fres.Calls != 1 || fres.Err != nil {
		return fmt.Errorf("expected reason step_complete and 1 call, got reason %s, %d calls, err %v", fres.Reason, fres.Calls, fres.Err)
	}
	got, want := reqs[0], pprov.requests()[at-1]
	var diffs []string
	if !reflect.DeepEqual(got.System, want.System) {
		diffs = append(diffs, "system prompt")
	}
	if !reflect.DeepEqual(got.Messages, want.Messages) {
		diffs = append(diffs, fmt.Sprintf("messages (%d vs %d)", len(got.Messages), len(want.Messages)))
	}
	if !reflect.DeepEqual(got.Tools, want.Tools) {
		diffs = append(diffs, fmt.Sprintf("tools (%d vs %d)", len(got.Tools), len(want.Tools)))
	}
	if got.MaxTokens != want.MaxTokens {
		diffs = append(diffs, fmt.Sprintf("max tokens (%d vs %d)", got.MaxTokens, want.MaxTokens))
	}
	if got.Temperature == nil || want.Temperature == nil || *got.Temperature != *want.Temperature {
		diffs = append(diffs, "temperature")
	}
	if len(diffs) > 0 {
		return fmt.Errorf("expected the fork's request to equal the parent's request at step %d; differs in: %s", at, strings.Join(diffs, ", "))
	}
	run, err := rs.db.GetRun(ctx, fres.RunID)
	if err != nil {
		return err
	}
	if run.Mode != adapter.ModeStep || run.ParentRunID != pres.RunID || run.ForkStep != at || run.TerminalReason != "step_complete" || run.EndedAt.IsZero() {
		return fmt.Errorf("fork run row: expected mode step, parent %s, fork step %d, reason step_complete, ended; got %+v", pres.RunID, at, run)
	}
	calls, err := rs.db.Calls(ctx, fres.RunID)
	if err != nil {
		return err
	}
	if len(calls) != 1 || calls[0].Step != at {
		return fmt.Errorf("fork calls: expected one call numbered %d, got %+v", at, calls)
	}
	frows, err := rs.db.Rows(ctx, fres.RunID)
	if err != nil {
		return err
	}
	if len(frows) != len(seed)+1 {
		return fmt.Errorf("fork rows: expected the %d seed rows plus the reply, got %d", len(seed), len(frows))
	}
	for i, r := range seed {
		if frows[i].Origin != r.ID {
			return fmt.Errorf("fork row %d: expected origin %s (the parent's row), got %q", i+1, r.ID, frows[i].Origin)
		}
	}
	if last := frows[len(frows)-1]; last.Kind != ledger.KindToolUse || last.Step != at || last.Origin != "" {
		return fmt.Errorf("fork's last row: expected its own unexecuted tool_use at step %d, got %s/step%d origin %q", at, last.Kind, last.Step, last.Origin)
	}
	e.notef("fork at step %d: 1 model call, 0 tools executed, request identical to the parent's (system, %d messages, %d tools, max tokens, temperature)", at, len(got.Messages), len(got.Tools))
	return nil
}

func checkRunMaxDuration(ctx context.Context, e *Env) error {
	db, _, err := e.openStore(filepath.Join(e.Dir, "af.db"))
	if err != nil {
		return err
	}
	const limit = 300 * time.Millisecond
	const slack = 5 * time.Second
	// The run gets its own context so it can be released if it overruns.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type out struct {
		res adapter.Result
		err error
	}
	done := make(chan out, 1)
	start := time.Now()
	go func() {
		res, err := e.tgt.adapterRun(rctx, adapter.Config{Provider: stalled{}, Store: db, Task: "t", MaxDuration: limit})
		done <- out{res, err}
	}()
	var o out
	select {
	case o = <-done:
	case <-time.After(limit + slack):
		cancel()
		<-done
		return fmt.Errorf("expected the run to end soon after its %s MaxDuration, still running after %s", limit, limit+slack)
	}
	took := time.Since(start)
	if o.err != nil {
		return fmt.Errorf("adapter.Run returned a bench error: %w", o.err)
	}
	if !errors.Is(o.res.Err, context.DeadlineExceeded) {
		return fmt.Errorf("expected the run's error to be a deadline, got reason %s, err %v", o.res.Reason, o.res.Err)
	}
	run, err := db.GetRun(ctx, o.res.RunID)
	if err != nil {
		return err
	}
	if run.EndedAt.IsZero() || run.TerminalReason == "" || !strings.Contains(run.Error, "deadline exceeded") {
		return fmt.Errorf("expected the run recorded as ended with its deadline error, got ended %v, reason %q, error %q", run.EndedAt, run.TerminalReason, run.Error)
	}
	calls, err := db.Calls(ctx, o.res.RunID)
	if err != nil || len(calls) != 1 || calls[0].Error == "" {
		return fmt.Errorf("expected one recorded call carrying the error, got %+v (err %v)", calls, err)
	}
	e.notef("stalled model cut off after %s (limit %s), recorded as %s with %q", took.Round(time.Millisecond), limit, run.TerminalReason, run.Error)
	return nil
}
