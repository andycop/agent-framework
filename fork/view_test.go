package fork

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// firstSeen masks every tool result with text naming the call at which the
// policy first saw it: state kept across calls, like summarise's cache.
type firstSeen struct {
	mu   sync.Mutex
	seen map[string]int // row text -> step first seen
}

func (p *firstSeen) Name() string { return "first-seen" }
func (p *firstSeen) Decide(_ context.Context, req policy.Request) ([]policy.Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = map[string]int{}
	}
	var ds []policy.Decision
	for _, r := range req.Rows {
		if r.Kind != ledger.KindToolResult {
			continue
		}
		key := r.Block.ToolUseID
		if _, ok := p.seen[key]; !ok {
			p.seen[key] = req.Step
		}
		ds = append(ds, policy.Decision{RowID: r.ID, State: ledger.StateMasked, Text: fmt.Sprintf("[first seen at call %d]", p.seen[key])})
	}
	return ds, nil
}

// bigLog makes api.log big enough that masking its read pays off.
func bigLog(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "api.log"), []byte(strings.Repeat("ERROR disk full on volume seven\n", 200)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckView(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	bigLog(t, root.Dir())
	turns := func() *fake {
		return &fake{reply: func(n int, _ llm.CompletionRequest) ([]llm.StreamEvent, error) {
			switch n {
			case 0:
				return toolTurn("c1", "list_dir", `{}`), nil
			case 1:
				return toolTurn("c2", "read_file", `{"path":"api.log"}`), nil
			}
			return textTurn("done"), nil
		}}
	}
	run := func(pol policy.ContextPolicy, seed []ledger.Row, parentID string, at int) string {
		t.Helper()
		res, err := adapter.Run(ctx, adapter.Config{Provider: turns(), Model: "m", Store: db, Policy: pol, Tools: root.Tools(),
			Task: "t", MaxTurns: 5, Seed: seed, ParentRunID: parentID, ForkStep: at, Mode: map[bool]string{true: adapter.ModeStep, false: adapter.ModeForward}[seed != nil]})
		if err != nil {
			t.Fatal(err)
		}
		return res.RunID
	}
	fork := func(parentID string, pol policy.ContextPolicy, at int) string {
		rows, _ := db.Rows(ctx, parentID)
		var seed []ledger.Row
		for _, r := range rows {
			if r.Step < at {
				seed = append(seed, r)
			}
		}
		return run(pol, seed, parentID, at)
	}

	// A stateful policy started cold at call 3 names call 3 for the result
	// of call 1, where the warm parent named call 2.
	warm := run(&firstSeen{}, nil, "", 0)
	c, err := CheckView(ctx, db, warm, fork(warm, &firstSeen{}, 3), 3)
	if err != nil {
		t.Fatal(err)
	}
	if c.Same == nil || *c.Same || !strings.Contains(c.Difference, "with different text") ||
		!strings.Contains(c.Difference, "parent 5 rows: 3 full, 2 masked") {
		// 5 rows: task, two tool_use, two results (one born at call 2).
		t.Fatalf("cold stateful fork: %+v", c)
	}
	if c.Text() != "differs" {
		t.Fatal(c.Text())
	}

	// A stateless policy reproduces the parent's view.
	plain := run(policy.Mask{Keep: 0}, nil, "", 0)
	if pc, _ := db.CallAt(ctx, plain, 3); !strings.Contains(fmt.Sprint(pc.View), "masked") {
		t.Fatalf("fixture: nothing masked at call 3: %v", pc.View)
	}
	c, err = CheckView(ctx, db, plain, fork(plain, policy.Mask{Keep: 0}, 3), 3)
	if err != nil || c.Same == nil || !*c.Same || c.Difference != "" || c.Text() != "same" {
		t.Fatalf("stateless fork: %+v %v", c, err)
	}
	// A different policy is reported with counts.
	c, _ = CheckView(ctx, db, plain, fork(plain, policy.None{}, 3), 3)
	if c.Same == nil || *c.Same || !strings.Contains(c.Difference, "masked in the parent but full in the fork") {
		t.Fatalf("other policy: %+v", c)
	}
	// Unknown: no parent call there, or no fork call.
	if c, _ := CheckView(ctx, db, plain, plain, 9); c.Same != nil || !strings.Contains(c.Difference, "no call 9") || c.Text() != "unknown" {
		t.Fatalf("no parent call: %+v", c)
	}
}

func TestExecuteRecordsViewCheck(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	bigLog(t, root.Dir())
	p := parent(t, db, root, nil) // policy none: every row full
	rows, _ := db.Rows(ctx, p.ID)
	keep := 0
	plan, err := NewPlan(Spec{From: p.ID, At: 3, Policies: []string{"mask"}, MaskKeep: &keep, Mode: adapter.ModeStep,
		Repeats: 1, Control: true, MaxRuns: 12}, p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	g, outs, err := Execute(ctx, plan, Options{Store: db, NewProvider: byModel(func() error { return nil }), Tools: root.Tools()})
	if err != nil {
		t.Fatal(err)
	}
	want := map[bool]string{true: "same", false: "differs"} // control: same
	for _, o := range outs {
		if o.View == nil || o.View.Text() != want[o.Planned.Control] {
			t.Fatalf("control %v: view %+v", o.Planned.Control, o.View)
		}
		r, _ := db.GetRun(ctx, o.RunID)
		if !strings.Contains(r.ConfigJSON, `"view_same_as_parent":`+map[bool]string{true: "true", false: "false"}[o.Planned.Control]) ||
			!strings.Contains(r.ConfigJSON, `"view_difference":`) {
			t.Fatalf("config: %s", r.ConfigJSON)
		}
	}
	gv, err := LoadGroup(ctx, db, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, rv := range gv.Runs {
		control := rv.Axes[AxisControl] == true
		if rv.View == nil || rv.View.Text() != want[control] {
			t.Fatalf("LoadGroup %s: %+v", rv.Run.ID, rv.View)
		}
		if !control && !strings.Contains(rv.View.Difference, "full in the parent but masked in the fork") {
			t.Fatalf("difference: %q", rv.View.Difference)
		}
	}
	// A run recorded before the check has none.
	if ParseViewCheck(p.ConfigJSON) != nil {
		t.Fatal("parent has a view check")
	}
}

func TestForkTurnBudget(t *testing.T) {
	for _, tc := range []struct {
		spec       Spec
		forkStep   int
		parentMax  int
		want       int
		wantSource string
	}{
		{Spec{At: 3}, 0, 10, 8, MaxTurnsParentRemaining},
		{Spec{At: 4}, 2, 5, 3, MaxTurnsParentRemaining}, // the parent is a fork whose calls start at 2
		{Spec{At: 30}, 0, 10, 1, MaxTurnsParentRemaining},
		{Spec{At: 3, MaxTurns: 4}, 0, 10, 4, MaxTurnsFlag},
		{Spec{At: 3}, 0, 0, 0, MaxTurnsDefault},
	} {
		n, src := forkTurns(tc.spec, storeRun(tc.forkStep), ParentConfig{MaxTurns: tc.parentMax})
		if n != tc.want || src != tc.wantSource {
			t.Errorf("%+v: %d %s, want %d %s", tc, n, src, tc.want, tc.wantSource)
		}
	}

	// A forward fork runs with what the parent had left, and says so.
	ctx := context.Background()
	db := openDB(t)
	root := corpus(t)
	p := parent(t, db, root, nil) // max_turns 10
	rows, _ := db.Rows(ctx, p.ID)
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Mode: adapter.ModeForward, Repeats: 1, Control: true, MaxRuns: 12}, p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	_, outs, err := Execute(ctx, plan, Options{Store: db, NewProvider: byModel(func() error { return nil }), Tools: root.Tools(), WorkingDir: root.Dir()})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := db.GetRun(ctx, outs[0].RunID)
	if !strings.Contains(r.ConfigJSON, `"max_turns":9`) || !strings.Contains(r.AxesJSON, `"max_turns":9`) ||
		!strings.Contains(r.AxesJSON, `"max_turns_from":"parent_remaining"`) {
		t.Fatalf("config %s\naxes %s", r.ConfigJSON, r.AxesJSON)
	}
	if _, err := NewPlan(Spec{From: p.ID, At: 2, Mode: adapter.ModeForward, Repeats: 1, MaxRuns: 12, MaxTurns: -1}, p, rows, ""); err == nil {
		t.Fatal("negative --max-turns accepted")
	}
}

func storeRun(forkStep int) store.Run {
	return store.Run{RunLinks: store.RunLinks{ForkStep: forkStep}}
}
