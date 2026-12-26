package serve

import (
	"net/http"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// The context window a run, a fork or a chat asks for does not lower what
// it reserves: nothing holds the job's requests to it.
func TestAWindowOfOneLowersNoReservation(t *testing.T) {
	s, h, path, _ := limitServer(t)
	if err := s.settings.save(settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: "big", Models: []string{"big", "m"},
		ModelFacts: map[string]board.ModelFacts{"big": priced(4, 20), "m": priced(4, 20)}}); err != nil {
		t.Fatal(err)
	}
	root := corpusRoot(t, s)
	seedForks(t, path)
	reserve := func(kind string, q map[string]any) (float64, float64) {
		t.Helper()
		st, out := post(t, h, "/api/launch/preview/"+kind, q)
		if st != http.StatusOK {
			t.Fatalf("%s preview = %d %v", kind, st, out)
		}
		return out["reserve_tokens"].(float64), out["reserve_usd"].(float64)
	}
	for _, x := range []struct {
		kind, field string
		small       any
		q           map[string]any
	}{
		{"run", "window", 1, map[string]any{"root": root, "task": "count", "max_turns": 10, "policy": "none"}},
		{"fork", "context_windows", []int{1}, map[string]any{"from": "run1", "at": 1, "root": root, "policies": []string{"none"}}},
	} {
		tokens, usd := reserve(x.kind, x.q)
		x.q[x.field] = x.small
		t1, u1 := reserve(x.kind, x.q)
		if t1 < tokens || u1 < usd || usd == 0 {
			t.Errorf("a %s with a window of 1 reserves %.0f tokens and %.4f dollars, without one %.0f and %.4f", x.kind, t1, u1, tokens, usd)
		}
	}
	if n := reqTokens(LaunchSpec{Subcommand: "chat", Args: []string{"-window=1"}}, 0); n != ceilTokens {
		t.Errorf("a chat's request of at most %d", n)
	}
	// A window the person has set for the model is one that holds, whatever
	// is asked for.
	facts := board.FactsTable{"": {"m": {ContextWindow: 32_000}, "wide": {ContextWindow: 1_000_000}}}
	for m, want := range map[string]int{"m": 32_000, "wide": 1_000_000, "other": ceilTokens} {
		for _, w := range []string{"1", "150000"} {
			got := sharesOf(LaunchSpec{Subcommand: "run", Args: []string{"-window=" + w}, Models: []Use{{Model: m}}}, facts)
			if n := got[0].input(); n != want {
				t.Errorf("a request to %s, window %s, of at most %d tokens, want %d", m, w, n, want)
			}
		}
	}
}

// A product too large to count reserves the most there is, never what is left
// of it after it wrapped round.
func TestAnOverflowReservesTheCeiling(t *testing.T) {
	r := rate{in: 1, out: 1}
	for _, x := range []struct{ calls, input int }{{16, 1 << 60}, {1 << 32, 1 << 32}, {3, 1 << 62}, {1 << 40, 1 << 23}} {
		kind := Use{Input: x.input, Output: 1, rate: r}
		if a := amountOf([]Share{{Calls: x.calls, Kinds: []Use{kind}}}); a.tokens != maxAmount || a.usd != maxAmount {
			t.Errorf("%d calls of %d tokens reserve %+v", x.calls, x.input, a)
		}
		if a := kind.worst(x.calls); a.tokens != maxAmount || a.usd != maxAmount {
			t.Errorf("%d calls of %d tokens take at most %+v", x.calls, x.input, a)
		}
	}
	if a := used([]store.Spend{{Calls: 16, Blank: 16, NoOutput: 16}}, terms{{Input: 1 << 60, Output: 1 << 60, rate: r}}); a.tokens != maxAmount || a.usd != maxAmount {
		t.Errorf("16 calls of no known size are charged %+v", a)
	}
	// Through a start: a fork of a run whose recorded window is absurd.
	spec := LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=1", "-policy=none"}, ParentWindow: 1 << 62}
	if a := amountOf(sharesOf(spec, nil)); a.calls != 1+normaResumes || a.tokens != maxAmount {
		t.Errorf("the fork reserves %+v", a)
	}
	const huge = "4611686018427387904" // 1 << 62
	for _, spec := range []LaunchSpec{
		{Subcommand: "run", Args: []string{"-policy=summarise", "-max-turns=" + huge, "-summarise-max-calls=" + huge}},
		{Subcommand: "fork", Args: []string{"-policy=curate", "-mode=forward", "-max-runs=" + huge, "-max-turns=" + huge}},
	} {
		if n := reserveFor(spec); n != maxAmount {
			t.Errorf("a %s with absurd limits reserves %d calls", spec.Subcommand, n)
		}
	}
}
