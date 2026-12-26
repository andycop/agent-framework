package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

func TestCleanModelFacts(t *testing.T) {
	got, err := cleanModelFacts(map[string]board.ModelFacts{
		"m-a":   {ContextWindow: 131072, MaxConcurrentCalls: 4, EstimateRatio: 1.2},
		"m-b":   {EstimateRatio: 0.5},
		"empty": {},
	}, nil)
	if err != nil || len(got) != 2 || got["m-a"].MaxConcurrentCalls != 4 || got["m-b"].EstimateRatio != 0.5 {
		t.Fatalf("valid: %v %v", got, err)
	}
	if got, err := cleanModelFacts(nil, nil); err != nil || got != nil {
		t.Errorf("nil: %v %v", got, err)
	}
	for name, in := range map[string]map[string]board.ModelFacts{
		"window low":            {"m": {ContextWindow: 1023}},
		"window above the most": {"m": {ContextWindow: board.MaxFactsWindow + 1}},
		"calls high":            {"m": {MaxConcurrentCalls: board.MaxFactsCalls + 1}},
		"calls negative":        {"m": {MaxConcurrentCalls: -1}},
		"window negative":       {"m": {ContextWindow: -5}},
		"ratio low":             {"m": {EstimateRatio: 0.4}},
		"ratio high":            {"m": {EstimateRatio: 4.1}},
		"bad model name":        {"two words": {ContextWindow: 4096}},
		"empty model name":      {"": {ContextWindow: 4096}},
	} {
		if _, err := cleanModelFacts(in, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The model's true window, above this server's ceiling, is kept.
	if got, err := cleanModelFacts(map[string]board.ModelFacts{"m": {ContextWindow: 1_000_000}}, nil); err != nil || got["m"].ContextWindow != 1_000_000 {
		t.Errorf("a window above the ceiling: %v %v", got, err)
	}
	// An endpoint that lists its models: facts only for those.
	if _, err := cleanModelFacts(map[string]board.ModelFacts{"m": {ContextWindow: 4096}}, []string{"m", "n"}); err != nil {
		t.Errorf("listed: %v", err)
	}
	if _, err := cleanModelFacts(map[string]board.ModelFacts{"x": {ContextWindow: 4096}}, []string{"m"}); err == nil ||
		!strings.Contains(err.Error(), "not among them") {
		t.Errorf("unlisted: %v", err)
	}
	many := map[string]board.ModelFacts{}
	for i := 0; i <= maxFactModels; i++ {
		many[fmt.Sprintf("m%d", i)] = board.ModelFacts{ContextWindow: 4096}
	}
	if _, err := cleanModelFacts(many, nil); err == nil || !strings.Contains(err.Error(), "at most 50") {
		t.Errorf("51 models: %v", err)
	}
}

// Facts change only in setup mode, like the endpoints; they must name
// listed models, and a model list that drops one with facts is refused.
func TestModelFactsSettings(t *testing.T) {
	_, locked, _ := newWriteServer(t)
	configure(t, locked)
	facts := map[string]any{"model-a": map[string]any{"context_window": 32768, "max_concurrent_calls": 2}}
	if rec := writeReq(t, locked, http.MethodPut, "/api/settings", map[string]any{"model_facts": facts}); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "the model facts") {
		t.Fatalf("outside setup = %d %s", rec.Code, rec.Body)
	}
	var out settingsJSON
	getJSON(t, locked, "/api/settings", &out)
	if !strings.Contains(strings.Join(out.Locked, ","), "model_facts") {
		t.Errorf("locked %v", out.Locked)
	}
	if b := out.ModelFactsBounds; b["context_window"] != [2]float64{board.MinFactsWindow, board.MaxFactsWindow} ||
		b["max_concurrent_calls"] != [2]float64{1, board.MaxFactsCalls} || b["estimate_ratio"] != [2]float64{board.MinFactsRatio, board.MaxFactsRatio} {
		t.Errorf("bounds %v", b)
	}
	if out.MeasuredRatios == nil {
		t.Error("measured_ratios is null")
	}

	s, h, _ := newWriteServer(t, func(o *Options) { o.Setup = true })
	configure(t, h)
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_facts": facts}); rec.Code != http.StatusOK {
		t.Fatalf("setup = %d %s", rec.Code, rec.Body)
	}
	getJSON(t, h, "/api/settings", &out)
	if out.SavedModelFacts["model-a"].ContextWindow != 32768 || out.ModelEndpoints == nil {
		t.Fatalf("saved facts: %+v", out.SavedModelFacts)
	}
	for name, body := range map[string]map[string]any{
		"out of range":   {"model_facts": map[string]any{"model-a": map[string]any{"max_concurrent_calls": 99}}},
		"unlisted model": {"model_facts": map[string]any{"model-z": map[string]any{"context_window": 4096}}},
		"list drops it":  {"models": []string{"model-b"}},
	} {
		if rec := writeReq(t, h, http.MethodPut, "/api/settings", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if got := s.modelFacts(); got[""]["model-a"].MaxConcurrentCalls != 2 {
		t.Fatalf("modelFacts after refused changes: %v", got)
	}
	// Both at once: the new list and facts for it.
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"models": []string{"model-b"},
		"model_facts": map[string]any{"model-b": map[string]any{"estimate_ratio": 1.1}}}); rec.Code != http.StatusOK {
		t.Fatalf("list and facts together = %d %s", rec.Code, rec.Body)
	}
}

// An older settings file, without the field, loads unchanged and is
// written back without it.
func TestModelFactsOlderFile(t *testing.T) {
	s, h, _ := newWriteServer(t, func(o *Options) { o.Setup = true })
	raw := `{"base_url":"http://127.0.0.1:9/v1","model":"model-a","models":["model-a"],` +
		`"model_endpoints":[{"name":"other","base_url":"http://127.0.0.1:7/v1","models":["x"]}]}`
	os.MkdirAll(filepath.Dir(s.settings.path), 0o700)
	if err := os.WriteFile(s.settings.path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := s.settings.load()
	if err != nil || f.ModelFacts != nil || f.ModelEndpoints[0].ModelFacts != nil || len(s.modelFacts()) != 0 {
		t.Fatalf("older file: %+v %v", f, err)
	}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model": "model-a"}); rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}
	if b, _ := os.ReadFile(s.settings.path); strings.Contains(string(b), "model_facts") {
		t.Fatalf("written back with the field: %s", b)
	}
}

// Facts by endpoint, as jobs get them: names and numbers only, no address
// or key; a hand-written file with bad facts is refused when read.
func TestModelFactsTable(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	f, err := s.settings.load()
	if err != nil {
		t.Fatal(err)
	}
	f.ModelFacts = map[string]board.ModelFacts{"model-a": {ContextWindow: 8192}}
	f.ModelEndpoints = []endpointConfig{{Name: "other", BaseURL: "http://127.0.0.1:7/v1", KeyRef: "env:AF_KEY_OTHER", Models: []string{"x"},
		ModelFacts: map[string]board.ModelFacts{"x": {EstimateRatio: 1.5}}}}
	if err := s.settings.save(f); err != nil {
		t.Fatal(err)
	}
	got := s.modelFacts()
	if len(got) != 2 || got[""]["model-a"].ContextWindow != 8192 || got["other"]["x"].EstimateRatio != 1.5 {
		t.Fatalf("modelFacts = %v", got)
	}
	// The jobs that plan get them; others do not; an older value is replaced.
	chat := s.withModelFacts(LaunchSpec{Subcommand: "chat", Env: []string{"A=1", board.ModelFactsEnv + "=stale"}})
	var n int
	var value string
	for _, kv := range chat.Env {
		if v, ok := strings.CutPrefix(kv, board.ModelFactsEnv+"="); ok {
			n++
			value = v
		}
	}
	var table board.FactsTable
	if err := json.Unmarshal([]byte(value), &table); err != nil {
		t.Fatal(err)
	}
	if n != 1 || table["other"]["x"].EstimateRatio != 1.5 || table[""]["model-a"].ContextWindow != 8192 ||
		table[""][""].ContextWindow != 8192 || chat.Env[0] != "A=1" || !slices.Contains(chat.Env, ContextCeilingEnv+"="+strconv.Itoa(ceilTokens)) {
		t.Fatalf("chat env %v", chat.Env)
	}
	for _, bad := range []string{"://", "127.0.0.1", "AF_KEY", testKey, "base_url", "key"} {
		if strings.Contains(value, bad) {
			t.Errorf("AF_MODEL_FACTS holds %q: %s", bad, value)
		}
	}
	if b := s.withModelFacts(LaunchSpec{Subcommand: "board", Env: []string{ContextCeilingEnv + "=99999999"}}); len(b.Env) != 3 ||
		slices.Contains(b.Env, ContextCeilingEnv+"=99999999") {
		t.Errorf("board env %v", b.Env)
	}
	if r := s.withModelFacts(LaunchSpec{Subcommand: "run", Env: []string{"A=1"}}); len(r.Env) != 1 {
		t.Errorf("run env %v", r.Env)
	}
	// What af jail-check hands its probe is the same table.
	var jt board.FactsTable
	if j, err := ModelFactsJSON(s.settings.path, s.settings.getenv); err != nil || json.Unmarshal([]byte(j), &jt) != nil ||
		jt["other"]["x"] != table["other"]["x"] || jt[""]["model-a"] != table[""]["model-a"] {
		t.Errorf("ModelFactsJSON = %q %v, want the table in %q", j, err, value)
	}
	// Setup mode has no ceiling to pass on.
	setup, _, _ := newWriteServer(t, func(o *Options) { o.Setup = true })
	if e := setup.withModelFacts(LaunchSpec{Subcommand: "chat"}); slices.ContainsFunc(e.Env, func(kv string) bool { return strings.HasPrefix(kv, ContextCeilingEnv) }) {
		t.Errorf("setup env %v", e.Env)
	}
	// Hand-written and out of range: the settings are refused, with where.
	raw := `{"base_url":"http://127.0.0.1:9/v1","model_endpoints":[{"name":"other","base_url":"http://127.0.0.1:7/v1",` +
		`"model_facts":{"x":{"context_window":5}}}]}`
	if err := os.WriteFile(s.settings.path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.settings.load(); err == nil || !strings.Contains(err.Error(), "context_window") {
		t.Fatalf("hand-written bad facts: %v", err)
	}
	if len(s.modelFacts()) != 0 {
		t.Error("facts from a refused file")
	}
}

// A job cannot use the facts to raise a ceiling: a draft whose window is
// above the server's token ceiling (as a fact would fill it, were one
// allowed) is refused at run.
func TestModelFactsCannotRaiseACeiling(t *testing.T) {
	s, h, path, _ := limitServer(t)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := newDraft(t, w, corpusRoot(t, s), func(c *board.Config) {
		c.Planner.Window = ceilTokens + 1
	})
	if st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil); st != http.StatusBadRequest || out["field"] != "planner.context_window" {
		t.Fatalf("run with a window above the ceiling = %d %v", st, out)
	}
}

// GET and PUT /api/settings return while they hold the settings lock: a
// real request through the handler, with a timeout. A helper that loaded
// the settings again under that lock (as measured_ratios once did) would
// hang them, and every later settings read, for good.
func TestSettingsDoNotDeadlock(t *testing.T) {
	_, h, _ := newWriteServer(t, func(o *Options) { o.Setup = true })
	configure(t, h)
	codes := make(chan int, 3)
	go func() { codes <- send(h, http.MethodGet, "/api/settings", "").Code }()
	go func() {
		codes <- send(h, http.MethodPut, "/api/settings", `{"model":"model-a"}`,
			withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json")).Code
	}()
	for i := 0; i < 2; i++ {
		select {
		case c := <-codes:
			if c != http.StatusOK {
				t.Errorf("a settings request answered %d", c)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a settings request did not return: the settings lock is taken twice")
		}
	}
	// And the lock is free afterwards: another read returns.
	go func() { codes <- send(h, http.MethodGet, "/api/settings", "").Code }()
	select {
	case <-codes:
	case <-time.After(10 * time.Second):
		t.Fatal("the settings lock was left held")
	}
}
