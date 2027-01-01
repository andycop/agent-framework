package serve

import (
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
)

// costSettings are the settings of the form's "Size and cost" group.
var costSettings = []string{"endpoint", "planner.model", "worker.model", "reviewer.model", "review",
	"limits.max_model_calls", "limits.max_planner_calls", "limits.max_planner_wakes", "limits.closing_calls",
	"planner.context_window", "worker.context_window", "reviewer.context_window",
	"planner.max_tokens", "worker.max_tokens", "reviewer.max_tokens"}

// The form's "Size and cost" group holds every setting that changes the
// estimate, and no other setting does: each is changed on its own, from a
// start where it can count, and the estimate worked out again.
func TestCostGroupIsWhatTheEstimateReads(t *testing.T) {
	facts := board.FactsTable{"": mixedFacts(), "other": {"big": priced(8, 40), "small": priced(8, 40)}}
	facts[""]["mid"] = priced(5, 25)
	estimate := func(c board.Config) amount {
		shares, _ := (prices{table: facts}).priceShares(sharesOf(LaunchSpec{Subcommand: "board", Shares: sessionShares(c, facts, ceilTokens)}, facts))
		return amountOf(shares)
	}
	with := func(c board.Config, in map[string]any) board.Config {
		t.Helper()
		_, c, _, err := board.ApplySettings("g", c, in)
		if err != nil {
			t.Fatalf("%v: %v", in, err)
		}
		return c
	}
	base := board.Defaults()
	base.Root = t.TempDir()
	windows(10_000)(&base)
	// Another value for the settings a rule of their own ties to others, or
	// whose kind does not say one.
	other := map[string]any{"goal": "another", "success_criteria": []string{"it adds up"}, "root": t.TempDir(), "web.sites": []string{"example.org"}, "endpoint": "other",
		"planner.model": "mid", "worker.model": "mid", "reviewer.model": "mid", "web.site_delay_seconds": "7", "escalation.kinds": []string{},
		"limits.max_planner_wakes": 1, "box.network": nil, "escalation.decision_wait_minutes": 7}
	// The dearer of the two is counted, so the reviewer's own size counts once
	// it is that.
	from := map[string]func(*board.Config){"reviewer.max_tokens": func(c *board.Config) { c.Reviewer.Model = "mid" }, "worker.max_tokens": func(c *board.Config) { c.Worker.Model = "mid" },
		"review": func(c *board.Config) { c.Reviewer.Model = "mid" }}
	var got []string
	for _, g := range board.SettingsGroups(base) {
		for _, f := range g.Fields {
			if g.ID == board.GroupCost {
				got = append(got, f.Key)
			}
			c := base
			if edit := from[f.Key]; edit != nil {
				edit(&c)
			}
			v, set := other[f.Key]
			if !set {
				switch now := board.SettingsOf("g", c)[f.Key]; f.Kind {
				case board.KindBool:
					v = !now.(bool)
				case board.KindNumber:
					v = now.(int) + 1
				case board.KindChoice:
					i := slices.IndexFunc(f.Choices, func(x board.SettingChoice) bool { return x.Value != now })
					v = f.Choices[i].Value
				default:
					t.Fatalf("no other value for %s", f.Key)
				}
			}
			in := map[string]any{f.Key: v}
			if f.Key == "box.network" { // needs a box and a site
				in = map[string]any{f.Key: true, "box.enabled": true, "web.sites": []string{"example.org"}}
			}
			if moves := estimate(with(c, in)) != estimate(c); moves != (g.ID == board.GroupCost) {
				t.Errorf("%s (group %s): changes the estimate %v", f.Key, g.ID, moves)
			}
		}
	}
	if !slices.Equal(got, costSettings) {
		t.Errorf("Size and cost holds %v", got)
	}
}

// The parts of the advice add up to it, and say which model is counted.
func TestAdvisoryParts(t *testing.T) {
	s, h, _, _, draft := dollarServer(t)
	form := func(edit func(*board.Config), opts ...reqOpt) *advisoryJSON {
		t.Helper()
		var out draftSettingsJSON
		rec := send(h, http.MethodGet, "/api/board/sessions/"+draft(edit)+"/settings", "", opts...)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("= %d %v", rec.Code, err)
		}
		return out.Advisory
	}
	sum := func(name string, a *advisoryJSON) {
		t.Helper()
		calls, total := 0, 0.0
		for _, p := range a.Parts {
			calls, total = calls+p.Calls, total+p.Estimate
			if math.Abs(p.PerCall*float64(p.Calls)-p.Estimate) > 1e-6 {
				t.Errorf("%s: %+v", name, p)
			}
		}
		if len(a.Parts) == 0 || calls != a.Calls || math.Abs(total-a.Estimate) > 1e-6 {
			t.Errorf("%s: parts come to %d calls and %g, of %d and %g", name, calls, total, a.Calls, a.Estimate)
		}
	}
	for name, x := range map[string]struct {
		edit   func(*board.Config)
		model  string // that prices the work
		priced string
	}{
		"the same model":        {windows(8000), "small", "worker,reviewer"},
		"an expensive reviewer": {func(c *board.Config) { windows(8000)(c); c.Reviewer.Model = "big" }, "big", "reviewer"},
		"no reviewer runs": {func(c *board.Config) {
			windows(8000)(c)
			c.Reviewer.Model, c.GoalDecider = "big", board.DeciderPlanner
		}, "small", "worker"},
		"no price": {func(c *board.Config) { mixedModels(c); c.Worker.Model = "odd" }, "odd", "worker"},
	} {
		a := form(x.edit)
		sum(name, a)
		if len(a.Parts) != 2 || a.Parts[0].Part != "planner" || a.Parts[0].Model != "big" || a.Parts[0].Note != "60 planner calls and 6 closing calls" {
			t.Fatalf("%s: %+v", name, a.Parts)
		}
		if w := a.Parts[1]; w.Part != "work" || w.Calls != 300 || w.Model != x.model || strings.Join(w.PricedRoles, ",") != x.priced || w.Unpriced != (x.model == "odd") {
			t.Errorf("%s: %+v", name, w)
		}
	}
	few := form(func(c *board.Config) { windows(8000)(c); c.Limits.MaxPlannerWakes = 2; c.Limits.SetClosing(0) })
	sum("few wakes", few)
	if p := few.Parts[0]; p.Calls != 40 || p.Note != "40 planner calls (all that 2 planner wakes of at most 20 turns allow)" {
		t.Errorf("few wakes: %+v", p)
	}
	if a := form(windows(8000), asAgent("x")...); a != nil {
		t.Errorf("an agent is shown %+v", a)
	}
	// Settings Run would refuse have no estimate, and the form says why.
	var bad draftSettingsJSON
	getJSON(t, h, "/api/board/sessions/"+draft(func(c *board.Config) { mixedModels(c); c.Limits.MaxModelCalls = ceilSessionCalls + 1 })+"/settings", &bad)
	if bad.Advisory != nil || bad.NoField != "limits.max_model_calls" || !strings.HasPrefix(bad.NoEstimate, "must be at most") {
		t.Errorf("refused settings: %+v, %q %q", bad.Advisory, bad.NoField, bad.NoEstimate)
	}
	// A run has one part, of no role.
	_, out := post(t, h, "/api/launch/preview/run", map[string]any{"root": corpusRoot(t, s), "task": "t", "policy": "none"})
	run := adviceOf(t, out)
	sum("a run", &run)
	if p := run.Parts[0]; len(run.Parts) != 1 || p.Part != "calls" || p.Model != "big" || len(p.Roles) != 0 {
		t.Errorf("a run: %+v", run.Parts)
	}
}
