package policy

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/ledger"
)

// parentRun walks p through steps 1..last of rows, as a live run would, and
// returns the recorded decisions per step and the Aux calls made per step.
func parentRun(t *testing.T, p ContextPolicy, aux *fakeAux, rows []ledger.Row, target, last int) ([]RecordedStep, []int) {
	t.Helper()
	var rec []RecordedStep
	var calls []int
	for k := 1; k <= last; k++ {
		before := aux.n()
		ds, _ := check(t, p, req(ledger.VisibleAt(rows, k), target, aux))
		rec = append(rec, RecordedStep{Step: k, Decisions: ds})
		calls = append(calls, aux.n()-before)
	}
	return rec, calls
}

// forkRows seeds a fork's ledger with the parent's rows before step from,
// optionally dropping thinking rows (as a fork to another model does), so
// the fork's ids differ from the parent's.
func forkRows(parent []ledger.Row, from int, dropThinking bool) (*ledger.Builder, []ledger.Row) {
	var seed []ledger.Row
	for _, r := range ledger.VisibleAt(parent, from) {
		if dropThinking && r.Kind == ledger.KindThinking {
			continue
		}
		seed = append(seed, r)
	}
	b := ledger.NewBuilder("fork", nil)
	return b, b.Seed(seed)
}

// toParent maps fork decisions back to parent ids for comparison.
func toParent(rows []ledger.Row, ds []Decision) []Decision {
	origin := map[string]string{}
	for _, r := range rows {
		origin[r.ID] = r.Origin
	}
	out := make([]Decision, len(ds))
	for i, d := range ds {
		d.RowID = origin[d.RowID]
		out[i] = d
	}
	return out
}

func TestPrimedForkReproducesParent(t *testing.T) {
	parent := workRun(9, 40, false)
	full := ledger.TotalTokens(ledger.VisibleAt(parent, 7))
	target := full / 2
	// At F = 6 the curate parent makes a verdict, and at step 7 reuses it
	// without a call, so continuing needs the restored verdict.
	const F = 6
	type policyCase struct {
		name string
		mk   func() (ContextPolicy, *fakeAux)
	}
	cases := []policyCase{
		{"summarise", func() (ContextPolicy, *fakeAux) { return NewSummarise(Options{SummariseMaxCalls: 2}), summaryAux() }},
		{"curate", func() (ContextPolicy, *fakeAux) { return NewCurate(Options{}), keepAux(`{"keep":[1,4]}`) }},
	}
	for _, pc := range cases {
		for _, drop := range []bool{false, true} {
			p, aux := pc.mk()
			rec, parentCalls := parentRun(t, p, aux, parent, target, F+1)
			if parentCalls[F-1] == 0 && pc.name == "summarise" {
				t.Fatalf("fixture: parent made no summary call at the fork step")
			}

			b, rows := forkRows(parent, F, drop)
			if drop && rows[len(rows)-1].ID == parent[len(ledger.VisibleAt(parent, F))-1].ID {
				t.Fatal("fixture: fork ids should differ from the parent's")
			}
			// Cold, without a model, the fork does not reproduce the parent.
			cold, _ := pc.mk()
			coldDs, _ := check(t, cold, req(rows, target, nil))
			if reflect.DeepEqual(toParent(rows, coldDs), rec[F-1].Decisions) {
				t.Fatalf("%s: a cold policy already reproduces the parent; the test proves nothing", pc.name)
			}

			fp, faux := pc.mk()
			pr, ok := fp.(Primer)
			if !ok {
				t.Fatalf("%s is not a Primer", pc.name)
			}
			if err := pr.Prime(rows, Recorded{Policy: p.Name(), Budget: Budget{Target: target}, ForkStep: F, Steps: rec}); err != nil {
				t.Fatalf("%s drop=%v: %v", pc.name, drop, err)
			}
			ds, _ := check(t, fp, req(rows, target, faux))
			if !reflect.DeepEqual(toParent(rows, ds), rec[F-1].Decisions) {
				t.Fatalf("%s drop=%v: fork step differs:\nparent %+v\nfork   %+v", pc.name, drop, rec[F-1].Decisions, toParent(rows, ds))
			}
			if faux.n() != 0 {
				t.Fatalf("%s drop=%v: primed fork made %d aux calls at the fork step", pc.name, drop, faux.n())
			}

			// Next step: the fork receives the same turn the parent did and
			// carries on from the primed state.
			var next []ledger.Row
			for _, r := range parent {
				if r.Step == F && !(drop && r.Kind == ledger.KindThinking) {
					next = append(next, r)
				}
			}
			rows = append(rows, b.Seed(next)...)
			ds, _ = check(t, fp, req(rows, target, faux))
			if !drop {
				if !reflect.DeepEqual(toParent(rows, ds), rec[F].Decisions) {
					t.Fatalf("%s: step %d differs from the parent's:\nparent %+v\nfork   %+v", pc.name, F+1, rec[F].Decisions, toParent(rows, ds))
				}
				if faux.n() != parentCalls[F] {
					t.Fatalf("%s: step %d made %d aux calls, the parent %d", pc.name, F+1, faux.n(), parentCalls[F])
				}
			}
			// Nothing the parent had summarised by the fork step is
			// summarised again.
			upTo := 0
			for _, n := range parentCalls[:F] {
				upTo += n
			}
			seen := map[string]bool{}
			for _, c := range aux.calls[:upTo] {
				seen[c.prompt] = true
			}
			for _, c := range faux.calls {
				if c.purpose == "summarise" && seen[c.prompt] {
					t.Fatalf("%s: fork re-summarised a turn the parent had summarised", pc.name)
				}
			}
		}
	}
}

func TestPrimeAppliesOnlyToTheExactRequest(t *testing.T) {
	parent := workRun(8, 40, false)
	const F = 7
	target := ledger.TotalTokens(ledger.VisibleAt(parent, F)) / 2
	p, aux := NewSummarise(Options{}), summaryAux()
	rec, _ := parentRun(t, p, aux, parent, target, F)
	_, rows := forkRows(parent, F, false)

	// A fork that varies the target gets fresh decisions, but the turns the
	// parent summarised come from the primed cache.
	fp, faux := NewSummarise(Options{}), summaryAux()
	if err := fp.Prime(rows, Recorded{Policy: p.Name(), Budget: Budget{Target: target}, ForkStep: F, Steps: rec}); err != nil {
		t.Fatal(err)
	}
	ds, v := check(t, fp, req(rows, target/2, faux))
	if v.Tokens > target/2 && !hasReason(ds, "not reachable") {
		t.Fatalf("varied target not honoured: view %d", v.Tokens)
	}
	parentPrompts := map[string]bool{}
	for _, c := range aux.calls {
		parentPrompts[c.prompt] = true
	}
	for _, c := range faux.calls {
		if parentPrompts[c.prompt] {
			t.Fatal("primed cache missed a turn the parent summarised")
		}
	}
}

func TestPrimeRefusesMismatches(t *testing.T) {
	parent := workRun(8, 40, false)
	const F = 7
	target := ledger.TotalTokens(ledger.VisibleAt(parent, F)) / 2
	p, aux := NewSummarise(Options{}), summaryAux()
	rec, _ := parentRun(t, p, aux, parent, target, F)
	_, rows := forkRows(parent, F, false)
	good := Recorded{Policy: p.Name(), Budget: Budget{Target: target}, ForkStep: F, Steps: rec}

	bad := map[string]Recorded{}
	r := good
	r.Policy = "summarise(max_tokens=99)"
	bad["other policy"] = r
	r = good
	r.Steps = rec[:F-1]
	bad["no fork step record"] = r
	r = good
	r.ForkStep = F - 1
	bad["rows after fork step"] = r
	r = good
	steps := append([]RecordedStep{}, rec...)
	steps[F-1] = RecordedStep{Step: F, Decisions: append([]Decision{{RowID: "r999", State: ledger.StateMasked, Reason: "x"}}, rec[F-1].Decisions...)}
	r.Steps = steps
	bad["unknown row"] = r
	for name, rr := range bad {
		fp, faux := NewSummarise(Options{}), summaryAux()
		if err := fp.Prime(rows, rr); err == nil {
			t.Fatalf("%s: accepted", name)
		}
		// A refused Prime leaves the policy cold: without a model it masks.
		ds, _ := check(t, fp, req(rows, target, nil))
		if !hasReason(ds, "no aux") || faux.n() != 0 {
			t.Fatalf("%s: policy not cold after a refused Prime: %+v", name, ds)
		}
	}
	c := NewCurate(Options{})
	if err := c.Prime(rows, Recorded{Policy: "summarise", ForkStep: F, Steps: rec}); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("curate primed from a summarise parent: %v", err)
	}
	for _, n := range []string{"none", "mask", "window"} {
		pol, _ := ByName(n, Options{})
		if _, ok := pol.(Primer); ok {
			t.Fatalf("%s is stateless and should not need priming", n)
		}
	}
}

// TestPrimeReproducesATransientFallback covers what a warm cache alone cannot:
// the parent's summary call failed at the fork step, so it masked. The primed
// fork must mask too, with the same reason and no call, even though its own
// model works.
func TestPrimeReproducesATransientFallback(t *testing.T) {
	parent := workRun(8, 40, false)
	const F = 7
	target := ledger.TotalTokens(ledger.VisibleAt(parent, F)) / 2
	p := NewSummarise(Options{})
	ok := summaryAux()
	var rec []RecordedStep
	for k := 1; k <= F; k++ {
		aux := ok
		if k == F {
			aux = &fakeAux{reply: func(string, string, string) (string, error) { return "", errFailed }}
		}
		ds, _ := check(t, p, req(ledger.VisibleAt(parent, k), target, aux))
		rec = append(rec, RecordedStep{Step: k, Decisions: ds})
	}
	if !hasReason(rec[F-1].Decisions, "summary call failed") {
		t.Fatalf("fixture: parent did not fall back at the fork step: %+v", rec[F-1].Decisions)
	}
	_, rows := forkRows(parent, F, true)
	fp, faux := NewSummarise(Options{}), summaryAux()
	if err := fp.Prime(rows, Recorded{Policy: p.Name(), Budget: Budget{Target: target}, ForkStep: F, Steps: rec}); err != nil {
		t.Fatal(err)
	}
	ds, _ := check(t, fp, req(rows, target, faux))
	if !reflect.DeepEqual(toParent(rows, ds), rec[F-1].Decisions) || faux.n() != 0 {
		t.Fatalf("fork step not reproduced (calls %d):\nparent %+v\nfork   %+v", faux.n(), rec[F-1].Decisions, toParent(rows, ds))
	}
}

var errFailed = errors.New("server down")

func TestPinReport(t *testing.T) {
	parent := workRun(8, 40, false)
	const F = 7
	target := ledger.TotalTokens(ledger.VisibleAt(parent, F)) / 2
	p, aux := NewSummarise(Options{}), summaryAux()
	rec, _ := parentRun(t, p, aux, parent, target, F)
	_, rows := forkRows(parent, F, false)
	r := Recorded{Policy: p.Name(), Budget: Budget{Target: target}, ForkStep: F, Steps: rec}

	var _ PinReporter = NewCurate(Options{})
	fresh := NewSummarise(Options{})
	if used, why := fresh.PinReport(); used || why != "not primed" {
		t.Fatalf("unprimed: %v %q", used, why)
	}
	altered := ledger.CloneRows(rows)
	altered[5].Tokens++ // same shape, but not the rows the parent saw
	cases := []struct {
		name   string
		req    Request
		used   bool
		reason string
	}{
		{"used", req(rows, target, summaryAux()), true, ""},
		{"budget", req(rows, target/2, summaryAux()), false, "budget differs"},
		{"rows", req(altered, target, summaryAux()), false, "rows differ"},
	}
	for _, c := range cases {
		fp := NewSummarise(Options{})
		if err := fp.Prime(rows, r); err != nil {
			t.Fatal(err)
		}
		if used, why := fp.PinReport(); used || !strings.Contains(why, "no request decided") {
			t.Fatalf("%s before Decide: %v %q", c.name, used, why)
		}
		check(t, fp, c.req)
		used, why := fp.PinReport()
		if used != c.used || !strings.Contains(why, c.reason) {
			t.Fatalf("%s: %v %q", c.name, used, why)
		}
		// Later requests do not change the report of the first one.
		check(t, fp, req(rows, target, summaryAux()))
		if u2, w2 := fp.PinReport(); u2 != used || w2 != why {
			t.Fatalf("%s: report changed after a later Decide: %v %q", c.name, u2, w2)
		}
	}
}
