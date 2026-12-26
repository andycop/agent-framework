package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Read paths the viewer uses for a group's plan and its scripted policy.

func TestPlannedAxes(t *testing.T) {
	for _, c := range []struct {
		spec string
		want string
		runs int
	}{
		{`{"policies":["none","mask"],"control":true,"repeats":1,"planned_runs":3}`, "policy", 3},
		{`{"policies":["script"],"control":true,"repeats":2,"planned_runs":4}`, "policy,repeat", 4},
		{`{"policies":["mask"],"control":false,"repeats":1}`, "", 0},
		{`{"models":["a","b"],"temperatures":[0.2],"edits":[{"name":"x"}],"control":true}`, "model,temperature,edit", 0},
		{`{"at":2}`, "", 0},
		{`not json`, "", 0},
	} {
		got, runs := plannedAxes(c.spec)
		if strings.Join(got, ",") != c.want || runs != c.runs {
			t.Errorf("plannedAxes(%s) = %v, %d; want %q, %d", c.spec, got, runs, c.want, c.runs)
		}
	}
}

// scriptConfig is a run config that used the scripted policy with src.
func scriptConfig(t *testing.T, src string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"policy_name": policy.ScriptName, "policy_options": policy.Options{MaskKeep: 3, ScriptSource: src}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestScriptOfForDisplay(t *testing.T) {
	src := "def decide(req):\n    return []\n"
	sc := scriptOf(scriptConfig(t, src))
	if sc == nil || sc.Text != src || len(sc.SHA256) != 64 || sc.Clipped {
		t.Errorf("script run: %+v", sc)
	}
	if sc := scriptOf(`{"policy_name":"mask"}`); sc != nil {
		t.Errorf("mask run: %+v", sc)
	}
}

// TestScriptIsDisplayOnly: the script the viewer shows is never accepted
// back. No request that starts or previews a run, fork or chat takes a
// "script" field; each refuses it as unknown.
func TestScriptIsDisplayOnly(t *testing.T) {
	_, h, _ := newWriteServer(t)
	script := map[string]any{"text": "def decide(req):\n    return []\n", "sha256": strings.Repeat("ab", 32)}
	for path, body := range map[string]map[string]any{
		"/api/launch/run":          {"root": t.TempDir(), "task": "t"},
		"/api/launch/preview/run":  {"root": t.TempDir(), "task": "t"},
		"/api/launch/fork":         {"from": "run1", "at": 1},
		"/api/launch/preview/fork": {"from": "run1", "at": 1},
		"/api/chat/send":           {"message": "hi"},
	} {
		body["script"] = script
		rec := writeReq(t, h, http.MethodPost, path, body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `unknown field \"script\"`) {
			t.Errorf("%s with a script field = %d %s, want it refused as an unknown field", path, rec.Code, rec.Body.String())
		}
	}
}

// TestGroupPlanAndScripts: a group view carries the axes its request plans
// to vary and the script text its runs used, once per distinct script.
func TestGroupPlanAndScripts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	seedForks(t, path)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	if err := w.CreateGroup(ctx, store.Group{ID: "g2", CreatedAt: start, Label: "script", ParentRunID: "run1", ForkStep: 2,
		SpecJSON: `{"at":2,"policies":["script"],"control":true,"repeats":1,"planned_runs":3}`}); err != nil {
		t.Fatal(err)
	}
	src := "def decide(req):\n    return [] # <b>not html</b>\n"
	cfg := scriptConfig(t, src)
	for i, id := range []string{"s1", "s2"} {
		if err := w.CreateRun(ctx, store.Run{ID: id, StartedAt: start.Add(time.Duration(i) * time.Second), Task: "Count the errors", Model: "m",
			Policy: "script", TokenCounter: "est", ConfigJSON: cfg, RunLinks: store.RunLinks{ParentRunID: "run1", ForkStep: 2, GroupID: "g2",
				AxesJSON: `{"policy":"script","repeat":1,"control":false,"mode":"step"}`, Mode: "step"}}); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	s := New(path)
	t.Cleanup(func() { s.Close() })
	h := testHandler(s, false)

	var g groupViewJSON
	getJSON(t, h, "/api/groups/g2", &g)
	if strings.Join(g.PlannedAxes, ",") != "policy" || g.PlannedRuns != 3 {
		t.Errorf("plan = %v, %d", g.PlannedAxes, g.PlannedRuns)
	}
	if len(g.Scripts) != 1 || g.Scripts[0].Text != src || g.Scripts[0].Runs != 2 || len(g.Scripts[0].SHA256) != 64 || g.Scripts[0].Clipped {
		t.Errorf("scripts = %+v", g.Scripts)
	}
	// The run detail carries the same script, read-only.
	var d struct{ Run runJSON }
	getJSON(t, h, "/api/runs/s1", &d)
	if d.Run.Script == nil || d.Run.Script.Text != src || d.Run.Script.SHA256 != g.Scripts[0].SHA256 {
		t.Errorf("run script = %+v", d.Run.Script)
	}
	var d1 struct{ Run runJSON }
	getJSON(t, h, "/api/runs/f1", &d1)
	if d1.Run.Script != nil {
		t.Errorf("f1 (no script) = %+v", d1.Run.Script)
	}
	var g1 groupViewJSON
	getJSON(t, h, "/api/groups/g1", &g1)
	if len(g1.PlannedAxes) != 0 || g1.PlannedRuns != 0 || len(g1.Scripts) != 0 || g1.Scripts == nil {
		t.Errorf("g1 plan = %v %d scripts %v", g1.PlannedAxes, g1.PlannedRuns, g1.Scripts)
	}
}
