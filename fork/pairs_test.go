package fork

import (
	"context"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/adapter"
)

// Pairs plan exactly the endpoint-and-model combinations given, never every
// model on every endpoint, and cannot be mixed with the separate lists.
func TestPlanPairs(t *testing.T) {
	db := openDB(t)
	p := parent(t, db, corpus(t), nil)
	rows, _ := db.Rows(context.Background(), p.ID)
	pairs := []EndpointModel{{BaseURL: "http://a/v1", Model: "m1"}, {BaseURL: "http://b/v1", Model: "m2"}, {BaseURL: "http://a/v1", Model: "m3"}}
	plan, err := NewPlan(Spec{From: p.ID, At: 2, Pairs: pairs, Mode: adapter.ModeStep, Repeats: 2, Control: true, MaxRuns: 8},
		p, rows, "http://gw/v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Runs) != 3*2+2 {
		t.Fatalf("runs = %d", len(plan.Runs))
	}
	got := map[EndpointModel]int{}
	for _, r := range plan.Runs {
		if r.Control {
			if r.Settings.BaseURL != "http://gw/v1" {
				t.Errorf("control endpoint = %s", r.Settings.BaseURL)
			}
			continue
		}
		got[EndpointModel{r.Settings.BaseURL, r.Settings.Model}]++
		if r.Axes[AxisBaseURL] != r.Settings.BaseURL || r.Axes[AxisModel] != r.Settings.Model {
			t.Errorf("axes = %v", r.Axes)
		}
	}
	if len(got) != 3 || got[pairs[0]] != 2 || got[pairs[1]] != 2 || got[pairs[2]] != 2 {
		t.Fatalf("combinations = %v", got)
	}
	if !strings.Contains(specJSON(plan), `"pairs":[{"base_url":"http://a/v1","model":"m1"}`) {
		t.Errorf("spec_json = %s", specJSON(plan))
	}

	for _, c := range []struct {
		s    Spec
		want string
	}{
		{Spec{Pairs: pairs, Models: []string{"x"}}, "not both"},
		{Spec{Pairs: pairs, BaseURLs: []string{"http://c/v1"}}, "not both"},
		{Spec{Pairs: []EndpointModel{{BaseURL: "http://a/v1"}}}, "needs both"},
		{Spec{Pairs: []EndpointModel{pairs[0], pairs[0]}}, "listed twice"},
		{Spec{Pairs: pairs, MaxRuns: 2}, "too many runs"},
	} {
		s := c.s
		s.From, s.At, s.Mode, s.Repeats = p.ID, 2, adapter.ModeStep, 1
		if s.MaxRuns == 0 {
			s.MaxRuns = 10
		}
		if _, err := NewPlan(s, p, rows, "http://gw/v1"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.s, err, c.want)
		}
	}
}
