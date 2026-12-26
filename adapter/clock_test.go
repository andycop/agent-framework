package adapter

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
)

// The clocked-mode allowance: both hooks can hold a run until released,
// and a cancelled wait ends the run cleanly. The mode itself is not built;
// these fakes stand in for it.

func (s *scripted) sent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

// heldApprover holds every tool call until released, then lets the
// gate's proposal stand.
type heldApprover struct {
	waiting chan capability.Request
	release chan struct{}
}

func newHeldApprover() *heldApprover {
	return &heldApprover{waiting: make(chan capability.Request, 8), release: make(chan struct{})}
}

func (h *heldApprover) Approve(ctx context.Context, req capability.Request, p capability.Decision) capability.Decision {
	h.waiting <- req
	select {
	case <-h.release:
		return p
	case <-ctx.Done():
		return capability.Decision{Verdict: capability.Refuse, Reason: "stopped while waiting to be released: " + ctx.Err().Error()}
	}
}

type runOutcome struct {
	res Result
	err error
}

func countedTools(t *testing.T, n *atomic.Int32) []tool.CoreTool {
	var ts []tool.CoreTool
	for _, tl := range fixtureRoot(t).Tools() {
		ts = append(ts, countingTool{tl, n})
	}
	return ts
}

// awaitNothing checks that done stays open for a while.
func awaitNothing(t *testing.T, done <-chan runOutcome, what string) {
	t.Helper()
	select {
	case o := <-done:
		t.Fatalf("%s: the run went on while held: %+v", what, o)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestApproverHoldsAToolCallUntilReleased(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	var ran atomic.Int32
	h := newHeldApprover()
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "read_file", `{"path":"api.log","limit":3}`}),
		textTurn("done"),
	}}
	done := make(chan runOutcome, 1)
	go func() {
		res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: countedTools(t, &ran), Task: "t", MaxTurns: 5,
			ToolGate: capability.Default{Approver: h}})
		done <- runOutcome{res, err}
	}()
	req := <-h.waiting
	if req.Tool.Name != "read_file" || req.Tool.Class != capability.ClassReadCorpus || req.CallID != "c1" {
		t.Fatalf("held request %+v", req)
	}
	awaitNothing(t, done, "tool call")
	if ran.Load() != 0 || prov.sent() != 1 {
		t.Fatalf("while held: tool ran %d times, %d model calls", ran.Load(), prov.sent())
	}
	close(h.release)
	o := <-done
	if o.err != nil || o.res.Err != nil || o.res.Text != "done" || ran.Load() != 1 || prov.sent() != 2 {
		t.Fatalf("after release: %+v %v, tool ran %d, %d model calls", o.res, o.err, ran.Load(), prov.sent())
	}
	// Held and released as a plain allow: nothing extra recorded.
	if gd, _ := db.GateDecisions(ctx, o.res.RunID); len(gd) != 0 {
		t.Fatalf("gate decisions = %+v", gd)
	}
}

func TestCancelledToolHoldEndsTheRunCleanly(t *testing.T) {
	for _, how := range []string{"time limit", "stop"} {
		t.Run(how, func(t *testing.T) {
			db := openDB(t)
			var ran atomic.Int32
			h := newHeldApprover()
			prov := &scripted{turns: [][]llm.StreamEvent{
				toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}),
				textTurn("never reached while held"),
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := Config{Provider: prov, Store: db, Tools: countedTools(t, &ran), Task: "t", MaxTurns: 5,
				ToolGate: capability.Default{Approver: h}}
			if how == "time limit" {
				// Long enough that the run reaches the held approval first
				// even on a loaded machine; the hold then outlasts it.
				cfg.MaxDuration = 3 * time.Second
			}
			done := make(chan runOutcome, 1)
			start := time.Now()
			go func() {
				res, err := Run(ctx, cfg)
				done <- runOutcome{res, err}
			}()
			select {
			case <-h.waiting:
			case o := <-done:
				t.Fatalf("the run ended before its tool call was held: %+v %v", o.res, o.err)
			case <-time.After(10 * time.Second):
				t.Fatal("the run did not reach the held approval")
			}
			if how == "stop" {
				cancel()
			}
			var o runOutcome
			select {
			case o = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the run did not end after its held wait was cancelled")
			}
			if o.err != nil || ran.Load() != 0 || time.Since(start) > 8*time.Second {
				t.Fatalf("outcome %+v %v, tool ran %d", o.res, o.err, ran.Load())
			}
			run, err := db.GetRun(context.Background(), o.res.RunID)
			if err != nil || run.EndedAt.IsZero() || run.TerminalReason == "" || run.TerminalReason == string(ReasonBenchError) {
				t.Fatalf("recorded run %+v, %v", run, err)
			}
			t.Logf("ended: %s, %v", run.TerminalReason, o.res.Err)
			gd, _ := db.GateDecisions(context.Background(), o.res.RunID)
			if len(gd) != 1 || gd[0].Verdict != "refuse" || !strings.Contains(gd[0].Reason, "stopped while waiting") {
				t.Fatalf("gate decisions = %+v", gd)
			}
		})
	}
}

// heldModel holds every model request until released.
type heldModel struct {
	waiting chan capability.ModelCall
	release chan struct{}
}

func (h *heldModel) BeforeModelCall(ctx context.Context, c capability.ModelCall) error {
	h.waiting <- c
	select {
	case <-h.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestModelHookHoldsTheRequestUntilReleased(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	h := &heldModel{waiting: make(chan capability.ModelCall, 8), release: make(chan struct{})}
	prov := &scripted{turns: [][]llm.StreamEvent{
		toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}),
		textTurn("done"),
	}}
	done := make(chan runOutcome, 1)
	go func() {
		res, err := Run(ctx, Config{Provider: prov, Store: db, Tools: fixtureRoot(t).Tools(), Task: "the task", MaxTurns: 5, ModelHook: h})
		done <- runOutcome{res, err}
	}()
	c := <-h.waiting
	if c.Step != 1 || c.Aux || len(c.Request.Messages) != 1 || c.Request.Messages[0].Text() != "the task" || len(c.Request.Tools) != 3 {
		t.Fatalf("first held call %+v", c)
	}
	awaitNothing(t, done, "model call")
	if prov.sent() != 0 {
		t.Fatalf("the request was sent while held (%d)", prov.sent())
	}
	close(h.release)
	o := <-done
	if o.err != nil || o.res.Text != "done" || prov.sent() != 2 {
		t.Fatalf("after release: %+v %v, %d sent", o.res, o.err, prov.sent())
	}
	if c2 := <-h.waiting; c2.Step != 2 {
		t.Fatalf("second held call step %d", c2.Step)
	}
}

func TestCancelledModelHoldEndsTheRunCleanly(t *testing.T) {
	db := openDB(t)
	h := &heldModel{waiting: make(chan capability.ModelCall, 8), release: make(chan struct{})}
	prov := &scripted{turns: [][]llm.StreamEvent{textTurn("never sent")}}
	res, err := Run(context.Background(), Config{Provider: prov, Store: db, Tools: fixtureRoot(t).Tools(), Task: "t",
		MaxTurns: 5, MaxDuration: 300 * time.Millisecond, ModelHook: h})
	if err != nil || prov.sent() != 0 || res.Err == nil {
		t.Fatalf("result %+v %v, %d sent", res, err, prov.sent())
	}
	run, err := db.GetRun(context.Background(), res.RunID)
	if err != nil || run.EndedAt.IsZero() || run.TerminalReason == "" || run.TerminalReason == string(ReasonBenchError) {
		t.Fatalf("recorded run %+v, %v", run, err)
	}
	t.Logf("ended: %s, %v", run.TerminalReason, res.Err)
	// The held request is recorded as a failed call, with the reason.
	calls, err := db.Calls(context.Background(), res.RunID)
	if err != nil || len(calls) != 1 || !strings.Contains(calls[0].Error, "held before the model call") {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
}

// With no MaxDuration, a run whose gate can hold it still has a deadline,
// so a hold that is never released and never stopped cannot wait forever.
func TestHoldCeilingWithoutMaxDuration(t *testing.T) {
	saved := holdCeiling
	holdCeiling = 300 * time.Millisecond
	defer func() { holdCeiling = saved }()
	db := openDB(t)
	var ran atomic.Int32
	h := newHeldApprover()
	prov := &scripted{turns: [][]llm.StreamEvent{toolTurn(llm.Usage{}, call{"c1", "list_dir", `{}`}), textTurn("x")}}
	done := make(chan runOutcome, 1)
	go func() {
		res, err := Run(context.Background(), Config{Provider: prov, Store: db, Tools: countedTools(t, &ran), Task: "t", MaxTurns: 5,
			ToolGate: capability.Default{Approver: h}})
		done <- runOutcome{res, err}
	}()
	<-h.waiting
	var o runOutcome
	select {
	case o = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a held run with no MaxDuration did not end at the ceiling")
	}
	run, err := db.GetRun(context.Background(), o.res.RunID)
	if o.err != nil || err != nil || run.EndedAt.IsZero() || ran.Load() != 0 || !strings.Contains(run.ConfigJSON, `"hold_ceiling":"300ms"`) {
		t.Fatalf("outcome %+v %v; run %+v %v", o.res, o.err, run, err)
	}
	// Without a gate or hook nothing is added.
	if runLimit(Config{}) != 0 || runLimit(Config{MaxDuration: time.Second, ModelHook: &heldModel{}}) != time.Second ||
		runLimit(Config{ModelHook: &heldModel{}}) != holdCeiling {
		t.Fatal("runLimit")
	}
}
