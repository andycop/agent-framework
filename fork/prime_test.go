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
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// counting is a provider that counts its requests; reply gives the n-th.
type counting struct {
	mu    sync.Mutex
	n     int
	reply func(n int) []llm.StreamEvent
}

func (c *counting) calls() int { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

func (c *counting) provider() *fake {
	return &fake{reply: func(_ int, _ llm.CompletionRequest) ([]llm.StreamEvent, error) {
		c.mu.Lock()
		n := c.n
		c.n++
		c.mu.Unlock()
		return c.reply(n), nil
	}}
}

// statefulParent records a run of policy pol that reads four different
// large files, one per call, then answers; aux replies come from aux.
func statefulParent(t *testing.T, db *store.DB, pol policy.ContextPolicy, opts policy.Options, name string, target int,
	aux func(n int) []llm.StreamEvent) (store.Run, *tools.Root) {
	t.Helper()
	dir := t.TempDir()
	for i := range 4 {
		body := strings.Repeat(fmt.Sprintf("record %d: the quick brown fox jumps over the lazy dog\n", i), 40)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	main := &fake{reply: func(n int, _ llm.CompletionRequest) ([]llm.StreamEvent, error) {
		if n < 4 {
			return toolTurn(fmt.Sprintf("c%d", n), "read_file", fmt.Sprintf(`{"path":"f%d.txt"}`, n)), nil
		}
		return textTurn("done"), nil
	}}
	res, err := adapter.Run(context.Background(), adapter.Config{Provider: main, Model: "m0", Store: db, Policy: pol,
		Tools: root.Tools(), Task: "Read the files.", MaxTurns: 10, Budget: policy.Budget{Target: target},
		AuxProvider: (&counting{reply: aux}).provider(), AuxModel: "aux",
		Extra: map[string]any{"policy_name": name, "policy_options": opts}})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("parent: %s %v %v", res.Reason, err, res.Err)
	}
	r, _ := db.GetRun(context.Background(), res.RunID)
	return r, root
}

// A summarise parent and a curate parent: forked at call 5 with a control,
// the primed control sees exactly the parent's view and makes no aux call;
// with priming turned off, the control's view is detected as different.
func TestPrimedControlReproducesStatefulParents(t *testing.T) {
	sumOpts := policy.Options{SummariseMinTokens: 1, SummariseMaxCalls: 1}
	curOpts := policy.Options{}
	for _, tc := range []struct {
		name string
		pol  policy.ContextPolicy
		opts policy.Options
		// target makes the policy reduce; minAux is the fewest aux calls
		// the parent must make for the case to prove anything.
		target, minAux int
		aux            func(n int) []llm.StreamEvent
		// forkAux answers the forks' aux calls the way a different model
		// sample might, so a cold policy cannot match the parent by luck.
		forkAux func(n int) []llm.StreamEvent
	}{
		{"summarise", policy.NewSummarise(sumOpts), sumOpts, 1500, 2,
			func(n int) []llm.StreamEvent { return textTurn(fmt.Sprintf("Summary number %d: one file read.", n)) },
			func(n int) []llm.StreamEvent { return textTurn("A fork's summary.") }},
		// The curator's one verdict, made before the fork step, is reused at
		// it: a cold fork must ask again.
		{"curate", policy.NewCurate(curOpts), curOpts, 2200, 1,
			func(n int) []llm.StreamEvent { return textTurn(fmt.Sprintf(`{"keep":[%d]}`, n%3+1)) },
			func(n int) []llm.StreamEvent { return textTurn(`{"keep":[]}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openDB(t)
			p, root := statefulParent(t, db, tc.pol, tc.opts, tc.name, tc.target, tc.aux)
			if aux, _, _ := db.RunAuxCalls(ctx, p.ID, 0); len(aux) < tc.minAux {
				t.Fatalf("fixture: the parent made %d aux calls", len(aux))
			}
			rows, _ := db.Rows(ctx, p.ID)
			for _, cold := range []bool{false, true} {
				plan, err := NewPlan(Spec{From: p.ID, At: 5, Mode: adapter.ModeStep, Repeats: 1, Control: true, Policies: []string{"none"},
					MaxRuns: 4}, p, rows, "http://gw/v1")
				if err != nil {
					t.Fatal(err)
				}
				auxFork := &counting{reply: tc.forkAux}
				newProv := func(_, model string) (llm.Provider, error) {
					if model == "aux" {
						return auxFork.provider(), nil
					}
					return &fake{reply: func(int, llm.CompletionRequest) ([]llm.StreamEvent, error) { return textTurn("next"), nil }}, nil
				}
				_, outs, err := Execute(ctx, plan, Options{Store: db, NewProvider: newProv, Tools: root.Tools(), Cold: cold})
				if err != nil {
					t.Fatal(err)
				}
				var control Outcome
				for _, o := range outs {
					if o.Planned.Control {
						control = o
					} else if o.Prime != PrimeColdPolicy {
						t.Fatalf("varied run prime = %q", o.Prime)
					}
				}
				if !cold {
					if control.Prime != PrimePrimedUsed || control.View.Text() != "same" || auxFork.calls() != 0 {
						t.Fatalf("primed control: prime %q, view %+v, %d aux calls", control.Prime, control.View, auxFork.calls())
					}
					continue
				}
				if control.Prime != PrimeColdOff || control.View.Text() != "differs" {
					t.Fatalf("cold control: prime %q, view %+v, %d aux calls", control.Prime, control.View, auxFork.calls())
				}
			}
		})
	}
}

// A primed run whose first request does not match the parent's (here a
// different target) records that the pin was not used, and why.
func TestPrimedButPinNotUsed(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	opts := policy.Options{SummariseMinTokens: 1, SummariseMaxCalls: 1}
	p, root := statefulParent(t, db, policy.NewSummarise(opts), opts, "summarise", 1500,
		func(n int) []llm.StreamEvent { return textTurn("Summary.") })
	rows, _ := db.Rows(ctx, p.ID)
	plan, err := NewPlan(Spec{From: p.ID, At: 5, Mode: adapter.ModeStep, Repeats: 1, TargetTokens: []int{1500, 1400}, MaxRuns: 4},
		p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	_, outs, err := Execute(ctx, plan, Options{Store: db, Tools: root.Tools(), NewProvider: func(_, _ string) (llm.Provider, error) {
		return &fake{reply: func(int, llm.CompletionRequest) ([]llm.StreamEvent, error) { return textTurn("next"), nil }}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outs {
		if o.Err != nil {
			t.Fatal(o.Err)
		}
		switch o.Planned.Settings.TargetTokens {
		case 1500:
			if o.Prime != PrimePrimedUsed || PrimeKind(o.Prime) != "primed" {
				t.Fatalf("same budget: %q", o.Prime)
			}
		default:
			if !strings.HasPrefix(o.Prime, PrimePrimedUnusedPrefix+"budget differs") || PrimeKind(o.Prime) != "primed-unused" {
				t.Fatalf("other budget: %q", o.Prime)
			}
		}
	}
}
