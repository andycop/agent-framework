package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// A draft's settings show its models' facts as the defaults, and a change
// of model brings the new model's window and calls at once with it,
// unless the change sets them.
func TestDraftSettingsFollowModelFacts(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	saveEndpoints(t, s, "http://127.0.0.1:9/v1",
		endpointConfig{Name: "lab", BaseURL: "http://127.0.0.1:19/v1", Models: []string{"qwen-32k", "qwen-8k"}})
	prev := settingsModelFacts
	settingsModelFacts = func(*Server) board.FactsTable {
		return board.FactsTable{
			"":    {"model-a": {ContextWindow: 1_000_000, MaxConcurrentCalls: 4, EstimateRatio: 1.7}},
			"lab": {"qwen-32k": {ContextWindow: 32768, MaxConcurrentCalls: 1, EstimateRatio: 1.3}, "qwen-8k": {ContextWindow: 8192, MaxConcurrentCalls: 1}},
		}
	}
	t.Cleanup(func() { settingsModelFacts = prev })
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := board.Defaults()
	cfg.Root = root
	cfg.Limits.MaxWallTime = board.Duration(20 * time.Minute)
	ceiling := s.contextCeiling()
	if ceiling == 0 {
		t.Fatal("the test server is in setup mode: no ceiling to clamp to")
	}
	draft, err := board.CreateDraft(ctx, w, "g", board.ApplyModelFacts(cfg, s.draftFacts(), ceiling), store.Session{}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	fakeBoardCommands(t, w)
	get := func() draftSettingsJSON {
		var out draftSettingsJSON
		getJSON(t, h, "/api/board/sessions/"+draft.ID+"/settings", &out)
		return out
	}
	field := func(st draftSettingsJSON, key string) board.SettingField {
		for _, g := range st.Groups {
			for _, f := range g.Fields {
				if f.Key == key {
					return f
				}
			}
		}
		t.Fatalf("no field %s", key)
		return board.SettingField{}
	}
	put := func(settings map[string]any) (int, map[string]any) {
		b, _ := json.Marshal(map[string]any{"settings": settings})
		rec := send(h, http.MethodPut, "/api/board/sessions/"+draft.ID+"/settings", string(b),
			withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// A measured ratio for model-a: the median of its calls.
	if err := w.CreateRun(ctx, store.Run{ID: "r-old", StartedAt: time.Now().Add(-time.Hour), Model: "model-a", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	for i, f := range []float64{1.6, 1.7, 1.8, 0.2} { // 0.2: a cut call, outside the bounds
		f := f
		if err := w.RecordCall(ctx, store.Call{RunID: "r-old", Step: i + 1, StartedAt: time.Now().Add(time.Duration(i-60) * time.Minute), Calibration: &f}); err != nil {
			t.Fatal(err)
		}
	}
	st := get()
	if f := st.ModelFacts[""][""]; f.ContextWindow != 1_000_000 {
		t.Fatalf("default model's facts not under \"\": %+v", st.ModelFacts)
	}
	if f := field(st, "worker.context_window"); f.Default != float64(ceiling) || !strings.Contains(f.Help, "1000000 tokens") ||
		!strings.Contains(f.Help, "allows up to") {
		t.Fatalf("worker window field %+v", f)
	}
	if st.Settings["worker.context_window"] != float64(ceiling) || st.Settings["max_concurrent_calls"] != float64(4) {
		t.Fatalf("draft settings %v", st.Settings)
	}
	if ff := st.FromFacts["worker.context_window"]; ff.Model != "model-a" || ff.Fact != 1_000_000 || ff.Value != ceiling {
		t.Fatalf("from_facts %+v", st.FromFacts)
	}
	if ff := st.FromFacts["max_concurrent_calls"]; ff.Fact != 4 || ff.Value != 4 {
		t.Fatalf("from_facts calls %+v", st.FromFacts)
	}
	if mr := st.MeasuredRatios["model-a"]; mr.Ratio != 1.7 || mr.Calls != 3 || mr.Run != "r-old" || mr.At == "" {
		t.Fatalf("measured ratios %+v", st.MeasuredRatios)
	}
	// With no models named it reads only the database, so a caller that
	// holds the settings lock (GET /api/settings) cannot hang on it.
	done := make(chan map[string]measuredRatioJSON, 1)
	s.settings.mu.Lock()
	go func() { done <- s.measuredRatios(ctx, nil) }()
	select {
	case got := <-done:
		s.settings.mu.Unlock()
		if got["model-a"].Ratio != 1.7 {
			t.Fatalf("measured ratios of every model %+v", got)
		}
	case <-time.After(5 * time.Second):
		s.settings.mu.Unlock()
		t.Fatal("measuredRatios(nil) waited on the settings lock")
	}
	if b := st.ModelFactsBounds["context_window"]; b[1] != board.MaxFactsWindow {
		t.Fatalf("bounds %+v", st.ModelFactsBounds)
	}
	if env := s.ModelFactsEnv(); !strings.Contains(env, `"qwen-32k":{"context_window":32768`) {
		t.Fatalf("env %s", env)
	}
	// Moving to the lab's small model: windows and calls follow it.
	if code, out := put(map[string]any{"endpoint": "lab", "planner.model": "qwen-32k", "worker.model": "qwen-8k", "reviewer.model": "qwen-32k"}); code != http.StatusOK {
		t.Fatalf("move = %d %v", code, out)
	}
	st = get()
	if st.Settings["worker.context_window"] != float64(8192) || st.Settings["planner.context_window"] != float64(32768) ||
		st.Settings["max_concurrent_calls"] != float64(1) {
		t.Fatalf("after the move %v", st.Settings)
	}
	if f := field(st, "worker.context_window"); f.Default != float64(8192) {
		t.Fatalf("worker window default after the move %+v", f)
	}
	// A change that sets the window keeps it.
	if code, out := put(map[string]any{"worker.model": "qwen-32k", "worker.context_window": 16000}); code != http.StatusOK {
		t.Fatalf("set = %d %v", code, out)
	}
	if st = get(); st.Settings["worker.context_window"] != float64(16000) {
		t.Fatalf("kept window %v", st.Settings)
	}
	// Changed by the person: no longer from the facts.
	if _, ok := st.FromFacts["worker.context_window"]; ok {
		t.Fatalf("from_facts after a change %+v", st.FromFacts)
	}
	if _, ok := st.FromFacts["planner.context_window"]; !ok {
		t.Fatalf("from_facts lost the planner %+v", st.FromFacts)
	}
}
