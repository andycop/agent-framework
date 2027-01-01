package serve

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// onlyWorker is a reviewed session that names the worker's model alone.
func onlyWorker(c *board.Config) {
	c.Worker.Model, c.GoalDecider = "small", board.DeciderReviewer
}

// A role without a model runs on its endpoint's default, never on another
// role's model: in what the runner is given, in the estimate and in the form,
// for a draft, a copy, a seeded copy and a follow-on goal alike.
func TestBlankRoleRunsOnTheDefaultModel(t *testing.T) {
	s, h, w, _, draft := dollarServer(t)
	save := func(def string) {
		t.Helper()
		facts := mixedFacts()
		for m, n := range map[string]int{"big": 50_000, "small": 20_000} {
			f := facts[m]
			f.ContextWindow = n
			facts[m] = f
		}
		if err := s.settings.save(settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: def, Models: []string{"big", "small", "odd"}, ModelFacts: facts}); err != nil {
			t.Fatal(err)
		}
	}
	save("big")
	ctx, a := context.Background(), store.Actor{Agent: "test"}
	ids := map[string]string{"a draft": draft(onlyWorker), "a follow-on goal": draft(onlyWorker)}
	cp, err := board.CopySession(ctx, w, ids["a draft"], "test", a)
	if err != nil {
		t.Fatal(err)
	}
	ran := ids["a follow-on goal"]
	if err := board.RunDraft(ctx, w, ran, "test", a); err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, ran, nil, a); err != nil {
		t.Fatal(err)
	}
	if err := w.FinishSession(ctx, ran, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := board.CopySeeded(ctx, w, ran, "test", board.SeedOptions{}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AddGoal(ctx, ran, "and then", "test", "", a); err != nil {
		t.Fatal(err)
	}
	ids["a copy"], ids["a seeded copy"] = cp.ID, seeded.ID

	check := func(name, id, def string, window int) {
		t.Helper()
		sess, err := w.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := board.ParseConfig(sess.ConfigJSON)
		if err != nil {
			t.Fatal(err)
		}
		spec, _, err := s.sessionSpec(sess, cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := envValue(spec.Env, envModel); got != def {
			t.Errorf("%s: the runner gets %s=%q, want %q", name, envModel, got, def)
		}
		var form draftSettingsJSON
		getJSON(t, h, "/api/board/sessions/"+id+"/settings", &form)
		if form.Advisory == nil || len(form.Advisory.Parts) != 2 {
			t.Fatalf("%s: %+v, %q", name, form.Advisory, form.NoEstimate)
		}
		p, work := form.Advisory.Parts[0], form.Advisory.Parts[1]
		if p.Model != def || p.Input != window || work.Model != def || !slices.Equal(work.PricedRoles, []string{"reviewer"}) || !slices.Equal(work.Roles, []string{"worker", "reviewer"}) {
			t.Errorf("%s: parts %+v", name, form.Advisory.Parts)
		}
		if form.Settings["planner.model"] != "" || form.Settings["worker.model"] != "small" {
			t.Errorf("%s: settings %v", name, form.Settings)
		}
		for _, g := range form.Groups {
			for _, f := range g.Fields {
				if strings.HasSuffix(f.Key, ".model") && f.Default != def {
					t.Errorf("%s: %s says its default is %v", name, f.Key, f.Default)
				}
			}
		}
	}
	for name, id := range ids {
		check(name, id, "big", 50_000)
	}
	// They run on what is the default when they are run.
	save("odd")
	for name, id := range ids {
		check(name+", another default", id, "odd", ceilTokens)
	}
}

// A role that would run and has no model is refused by name, the same way by
// Run and in the form; one that never runs needs none.
func TestBlankRoleWithoutADefaultIsRefused(t *testing.T) {
	s, h, _, _, draft := dollarServer(t)
	if err := s.settings.save(settingsFile{BaseURL: "http://127.0.0.1:9/v1", Models: []string{"big", "small"}, ModelFacts: mixedFacts(),
		ModelEndpoints: []endpointConfig{{Name: "lab", BaseURL: "http://127.0.0.1:19/v1"}}}); err != nil {
		t.Fatal(err)
	}
	const choose = " in Session settings, Size and cost"
	for _, x := range []struct {
		name  string
		edit  func(*board.Config)
		field string
		want  string
	}{
		{"one role", func(c *board.Config) { onlyWorker(c); c.Reviewer.Model = "big" }, "planner.model",
			"no model is set for the planner, and this server has no default model: choose one" + choose},
		{"two roles", onlyWorker, "planner.model",
			"no model is set for the planner and the reviewer, and this server has no default model: choose one for each" + choose},
		{"a named endpoint", func(c *board.Config) { c.Endpoint, c.Planner.Model = "lab", "big" }, "worker.model",
			"no model is set for the worker, and the endpoint lab has no default model: choose one" + choose},
	} {
		id := draft(x.edit)
		var form draftSettingsJSON
		getJSON(t, h, "/api/board/sessions/"+id+"/settings", &form)
		if form.Advisory != nil || form.NoEstimate != x.want || form.NoField != x.field {
			t.Errorf("%s: the form: %+v %q %q", x.name, form.Advisory, form.NoField, form.NoEstimate)
		}
		for _, g := range form.Groups {
			for _, f := range g.Fields {
				if f.Key == x.field && f.Default != "" {
					t.Errorf("%s: %s has the default %v", x.name, f.Key, f.Default)
				}
			}
		}
		if st, out := startSession(t, h, id); st != http.StatusBadRequest || out["field"] != x.field || out["error"] != x.field+": "+x.want {
			t.Errorf("%s: run = %d %v", x.name, st, out)
		}
	}
	// No reviewer runs, so its model may be missing; and with no default the
	// runner is given none, so no role can fall back on another's.
	id := draft(func(c *board.Config) { c.Planner.Model, c.Worker.Model = "big", "small" })
	var spec LaunchSpec
	db, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := db.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := board.ParseConfig(sess.ConfigJSON)
	if spec, _, err = s.sessionSpec(sess, cfg); err != nil || slices.ContainsFunc(spec.Env, func(kv string) bool { return strings.HasPrefix(kv, envModel+"=") }) {
		t.Errorf("no default: %v, %s=%q", err, envModel, envValue(spec.Env, envModel))
	}
	if st, out := startSession(t, h, id); st != http.StatusAccepted {
		t.Errorf("a missing reviewer that never runs: %d %v", st, out)
	}
}
