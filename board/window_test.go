package board

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// bigFile writes a file of n lines of about 60 characters, as physics.py
// was (1,114 lines, 67k characters).
func bigFile(t *testing.T, dir, name string, n int) {
	t.Helper()
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "    engine_%04d = select_engine(box3d=None, mujoco=None)  # %d\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// withUsage gives a turn a reported usage, as a provider's message_delta
// carries it.
func withUsage(tr turn, input, output int) turn {
	out := append(turn{}, tr...)
	for i := range out {
		if out[i].Type == llm.SEMessageDelta {
			out[i].Usage = llm.Usage{InputTokens: input, OutputTokens: output}
		}
	}
	return out
}

// lastToolResults is the JSON of the request's last message (the tool
// results of the previous turn).
func lastToolResults(req llm.CompletionRequest) string {
	b, _ := json.Marshal(req.Messages[len(req.Messages)-1])
	return string(b)
}

// A read that would not fit in the room left is cut to whole lines that
// do, and says so plainly; the worker is told to search first.
func TestReadIsCutToTheRoomLeft(t *testing.T) {
	e := newEnv(t)
	bigFile(t, e.dir, "physics.py", 1114)
	var mu sync.Mutex
	var result, system string
	f := &fake{planner: plannerPlanThenFinish("find the selection")}
	f.worker = func(first string, n int, req llm.CompletionRequest) turn {
		switch n {
		case 0:
			mu.Lock()
			system = strings.Join(req.System, "\n")
			mu.Unlock()
			// About 3,000 tokens in the context, as the server reports.
			return withUsage(tools_(tc{"read_file", `{"path":"physics.py"}`}), 3000, 50)
		case 1:
			mu.Lock()
			result = lastToolResults(req)
			mu.Unlock()
			return tools_(tc{"complete_task", `{"status":"done","result":"seen"}`})
		}
		return text("done")
	}
	res, sess := e.runFast(t, f, "find where the engine is selected in physics.py", e.config(func(c *Config) {
		c.Workers = 1
		c.Worker.Window = 8000
		c.Worker.MaxTokens = 2048
	}), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	m := regexp.MustCompile(`this file has 1114 lines; you were shown lines 1 to (\d+) because your context has room for about (\d+) more tokens; use grep or read a range`).
		FindStringSubmatch(result)
	if m == nil {
		t.Fatalf("no cut note in:\n%.2000s", result)
	}
	last, _ := strconv.Atoi(m[1])
	room, _ := strconv.Atoi(m[2])
	// read_file shows at most 200 lines (20,000 characters, about 5,000
	// tokens); 8,000 less at least the 3,050 reported and the 2,048
	// reserve leaves under 2,902.
	if last < 10 || last >= 200 || room < 500 || room > 2902 || (last*62)/4 > room+100 {
		t.Fatalf("shown 1 to %d with room %d", last, room)
	}
	if strings.Contains(result, fmt.Sprintf("engine_%04d", last+1)) {
		t.Fatalf("line %d shown after the cut", last+1)
	}
	// The cut is recorded on the run, for the viewer.
	evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 10, EventReadShortened)
	if len(evs) != 1 || evs[0].Agent != "worker-1" || !strings.Contains(evs[0].RunID, "worker") {
		t.Fatalf("read_shortened events %+v", evs)
	}
	var d map[string]any
	json.Unmarshal([]byte(evs[0].DataJSON), &d)
	if d["path"] != "physics.py" || d["shown_from"] != float64(1) || d["shown_to"] != float64(last) || d["lines"] != float64(1114) ||
		d["room_tokens"] != float64(room) || d["task_id"] != "T1" || d["tool"] != "read_file" {
		t.Fatalf("read_shortened data %v", d)
	}
	if !strings.Contains(system, "Search before you read") {
		t.Fatalf("worker prompt lacks the search-first rule:\n%s", system)
	}
}

// With no window known, nothing is cut.
func TestReadIsWholeWithoutAWindow(t *testing.T) {
	e := newEnv(t)
	bigFile(t, e.dir, "physics.py", 150)
	var mu sync.Mutex
	var result string
	f := &fake{planner: plannerPlanThenFinish("read")}
	f.worker = func(first string, n int, req llm.CompletionRequest) turn {
		switch n {
		case 0:
			return tools_(tc{"read_file", `{"path":"physics.py"}`})
		case 1:
			mu.Lock()
			result = lastToolResults(req)
			mu.Unlock()
			return tools_(tc{"complete_task", `{"status":"done","result":"seen"}`})
		}
		return text("done")
	}
	res, sess := e.runFast(t, f, "read physics.py", e.config(func(c *Config) { c.Workers = 1 }), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	if evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 10, EventReadShortened); len(evs) != 0 {
		t.Fatalf("read_shortened without a window: %+v", evs)
	}
	if strings.Contains(result, "you were shown") || !strings.Contains(result, "engine_0150") {
		t.Fatalf("read was cut without a window:\n%.500s", result)
	}
}

// When the reported input stays flat while what was sent grows, the run
// gets a context_truncated_by_server event and the planner is told at its
// next wake.
func TestSilentTruncationIsRecordedAndTold(t *testing.T) {
	e := newEnv(t)
	bigFile(t, e.dir, "physics.py", 400)
	var mu sync.Mutex
	var wakes []string
	f := &fake{}
	base := plannerPlanThenFinish("read it")
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 {
			mu.Lock()
			wakes = append(wakes, first)
			mu.Unlock()
		}
		return base(first, n, req)
	}
	f.worker = func(first string, n int, req llm.CompletionRequest) turn {
		switch n {
		case 0:
			return withUsage(tools_(tc{"read_file", `{"path":"physics.py"}`}), 3000, 40)
		case 1:
			// The file (about 7,000 tokens) was sent, yet the server
			// reports the same input: it cut the context.
			return withUsage(tools_(tc{"complete_task", `{"status":"done","result":"seen"}`}), 3010, 40)
		}
		return text("done")
	}
	res, sess := e.runFast(t, f, "read physics.py", e.config(func(c *Config) { c.Workers = 1; c.WakeRule = WakeQueueEmpty }), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	evs, err := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 10, EventContextTruncated)
	if err != nil || len(evs) != 1 {
		t.Fatalf("truncation events %d (%v)", len(evs), err)
	}
	var d map[string]any
	json.Unmarshal([]byte(evs[0].DataJSON), &d)
	if evs[0].Agent != "worker-1" || !strings.Contains(evs[0].RunID, "worker") || d["reported_input"] != float64(3010) || d["reported_input_before"] != float64(3000) {
		t.Fatalf("event %+v", evs[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if last := wakes[len(wakes)-1]; !strings.Contains(last, "CONTEXT CUT BY THE MODEL SERVER") || !strings.Contains(last, "worker-1 (task T1)") {
		t.Fatalf("the planner's last wake:\n%s", last)
	}
	if strings.Contains(wakes[0], "CONTEXT CUT") {
		t.Fatal("the first wake mentioned a cut")
	}
}

// The ratio calibrates from each call's reported usage, and a call that
// looks cut leaves it as it was.
func TestRatioCalibratesFromUsage(t *testing.T) {
	var got []map[string]any
	ri := &runInfo{win: windowState{window: 32768, reserve: 4096, ratio: 1, from: "none",
		onTruncated: func(d map[string]any) { got = append(got, d) }}}
	ri.callEnded(1000, llm.Usage{InputTokens: 1000, CacheReadTokens: 300})
	if ri.win.ratio != 1.3 || ri.win.from != "this run" {
		t.Fatalf("ratio %v from %s", ri.win.ratio, ri.win.from)
	}
	room, ratio, ok := ri.room()
	if !ok || ratio != 1.3 || room != 32768-1300-4096 {
		t.Fatalf("room %d ratio %v", room, ratio)
	}
	ri.added(500)
	if r2, _, _ := ri.room(); r2 != room-500 {
		t.Fatalf("room after a result %d", r2)
	}
	ri.callEnded(6000, llm.Usage{InputTokens: 1250})
	if len(got) != 1 || ri.win.ratio != 1.3 {
		t.Fatalf("truncations %v, ratio %v", got, ri.win.ratio)
	}
	// What was cut still counts as sent: the room uses the estimate.
	if r3, _, _ := ri.room(); r3 != 32768-int(6000*1.3)-4096 {
		t.Fatalf("room after a cut %d", r3)
	}
	// Small growth is noise, not a cut.
	ri.callEnded(6100, llm.Usage{InputTokens: 1250})
	if len(got) != 1 {
		t.Fatalf("truncations %v", got)
	}
}

// A run's starting ratio comes from the model's facts, else from the
// model's calls in earlier runs; a window of 0 follows the facts.
func TestRunWindowFromFactsAndEarlierRuns(t *testing.T) {
	e := newEnv(t)
	run := func(r *Runner) map[string]any {
		f := &fake{planner: plannerPlanThenFinish("count"), worker: func(first string, n int, req llm.CompletionRequest) turn {
			if n == 0 {
				return withUsage(tools_(tc{"read_file", `{"path":"api.log","limit":5}`}), 1500, 20)
			}
			return withUsage(tools_(tc{"complete_task", `{"status":"done","result":"ok"}`}), 1700, 20)
		}}
		sess, err := CreateSession(context.Background(), e.db, "count", e.config(func(c *Config) { c.Workers = 1 }), store.Session{}, store.Actor{Agent: "test"})
		if err != nil {
			t.Fatal(err)
		}
		r.DB, r.Factory = e.db, e.factory(f)
		if _, err := r.Run(context.Background(), sess.ID); err != nil {
			t.Fatal(err)
		}
		evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 100, EventRunStarted)
		for _, ev := range evs {
			var d map[string]any
			json.Unmarshal([]byte(ev.DataJSON), &d)
			if d["role"] == RoleWorker {
				return d
			}
		}
		t.Fatal("no worker run")
		return nil
	}
	d := run(&Runner{Facts: FactsTable{"": {"fake-worker": {ContextWindow: 32768, EstimateRatio: 1.3}}}})
	if d["estimate_ratio"] != 1.3 || d["ratio_from"] != "model facts" || d["context_window"] != float64(32768) {
		t.Fatalf("with facts: %v", d)
	}
	d = run(&Runner{})
	if d["ratio_from"] != "earlier runs" || d["estimate_ratio"].(float64) <= 0 || d["context_window"] != nil {
		t.Fatalf("from earlier runs: %v", d)
	}
}

// Drafts follow their models' facts: windows when unknown, calls at once
// from the lowest; a change of model refills what followed the old one.
func TestModelFactsFillAndRefill(t *testing.T) {
	facts := FactsTable{
		"":    {"": {ContextWindow: 200000, MaxConcurrentCalls: 4}, "big": {ContextWindow: 200000, MaxConcurrentCalls: 4}},
		"lab": {"qwen": {ContextWindow: 32768, MaxConcurrentCalls: 1, EstimateRatio: 1.3}},
	}
	c := Defaults()
	c = ApplyModelFacts(c, facts, 0)
	if c.Planner.Window != 200000 || c.Worker.Window != 200000 || c.MaxConcurrentCalls != 4 {
		t.Fatalf("applied %d %d calls %d", c.Planner.Window, c.Worker.Window, c.MaxConcurrentCalls)
	}
	// The person set the planner's window: it stays when the model moves.
	c.Planner.Window = 100000
	next := c
	next.Endpoint = "lab"
	next.Planner.Model, next.Worker.Model, next.Reviewer.Model = "qwen", "qwen", "qwen"
	got := RefillModelFacts(c, next, facts, nil, 0)
	if got.Planner.Window != 100000 || got.Worker.Window != 32768 || got.MaxConcurrentCalls != 1 {
		t.Fatalf("refilled %d %d calls %d", got.Planner.Window, got.Worker.Window, got.MaxConcurrentCalls)
	}
	// What the change itself sets is kept.
	got = RefillModelFacts(c, next, facts, map[string]bool{"worker.context_window": true, "max_concurrent_calls": true}, 0)
	if got.Worker.Window != 200000 || got.MaxConcurrentCalls != 4 {
		t.Fatalf("kept %d calls %d", got.Worker.Window, got.MaxConcurrentCalls)
	}
	// Under a ceiling the windows are clamped, and a window equal to the
	// old model's clamped one still follows the new model.
	clamped := ApplyModelFacts(Defaults(), facts, 150000)
	if clamped.Worker.Window != 150000 {
		t.Fatalf("clamped window %d", clamped.Worker.Window)
	}
	moved := clamped
	moved.Endpoint = "lab"
	moved.Worker.Model = "qwen"
	if got := RefillModelFacts(clamped, moved, facts, nil, 150000); got.Worker.Window != 32768 {
		t.Fatalf("refill after a clamp %d", got.Worker.Window)
	}
	if ClampWindow(32768, 150000) != 32768 || ClampWindow(1_000_000, 0) != 1_000_000 {
		t.Fatal("ClampWindow")
	}
	t.Setenv(ContextCeilingEnv, "200000")
	if CeilingFromEnv() != 200000 {
		t.Fatal("CeilingFromEnv")
	}
	t.Setenv(ContextCeilingEnv, "junk")
	if CeilingFromEnv() != 0 {
		t.Fatal("CeilingFromEnv junk")
	}
	if err := (ModelFacts{ContextWindow: 100}).Check(); err == nil {
		t.Fatal("a 100-token window passed")
	}
	if err := (ModelFacts{EstimateRatio: 9}).Check(); err == nil {
		t.Fatal("ratio 9 passed")
	}
	t.Setenv(ModelFactsEnv, `{"lab":{"qwen":{"context_window":32768},"bad":{"context_window":5}}}`)
	env := FactsFromEnv()
	if f, ok := env.Lookup("lab", "qwen"); !ok || f.ContextWindow != 32768 {
		t.Fatalf("env facts %v", env)
	}
	if _, ok := env.Lookup("lab", "bad"); ok {
		t.Fatal("an invalid fact was kept")
	}
}

// A draft from the chat takes its models' facts.
func TestChatDraftTakesModelFacts(t *testing.T) {
	e := newEnv(t)
	c := chatFor(t, e, nil, false)
	c.Endpoint = "lab"
	c.Facts = FactsTable{"lab": {"": {ContextWindow: 32768, MaxConcurrentCalls: 1}}, "big": {"": {ContextWindow: 1_000_000}}}
	sess, out := postFromChat(t, e, c, `{"goal":"count the errors"}`)
	if sess.ID == "" {
		t.Fatalf("post_goal: %s", out)
	}
	cfg, err := ParseConfig(sess.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.Window != 32768 || cfg.Planner.Window != 32768 || cfg.MaxConcurrentCalls != 1 {
		t.Fatalf("draft windows %d %d calls %d", cfg.Planner.Window, cfg.Worker.Window, cfg.MaxConcurrentCalls)
	}
	// A model above this server's ceiling: the draft's window is clamped,
	// so the run check cannot refuse it.
	c.Endpoint, c.Ceiling = "big", 200000
	c.Limits.MaxGoalsPerTurn = 20
	sess, out = postFromChat(t, e, c, `{"goal":"count them again"}`)
	if sess.ID == "" {
		t.Fatalf("post_goal: %s", out)
	}
	if cfg, err = ParseConfig(sess.ConfigJSON); err != nil || cfg.Worker.Window != 200000 {
		t.Fatalf("clamped draft window %d (%v)", cfg.Worker.Window, err)
	}
}

// The model the provider said it served is recorded with the run.
func TestServedModelIsRecorded(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("count"), worker: diligentWorker}
	sess, err := CreateSession(context.Background(), e.db, "count", e.config(func(c *Config) { c.Workers = 1 }), store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	base := e.factory(f)
	factory := func(role string, rc RoleConfig) (AgentSpec, error) {
		spec, err := base(role, rc)
		spec.Served = func() []string { return []string{"claude-opus-5-6"} }
		return spec, err
	}
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: factory}).Run(context.Background(), sess.ID); err != nil {
		t.Fatal(err)
	}
	evs, _ := e.db.SessionEventsOfTypes(context.Background(), sess.ID, 0, 100, EventRunEnded)
	if len(evs) == 0 {
		t.Fatal("no runs")
	}
	for _, ev := range evs {
		m, err := e.db.ServedModel(context.Background(), ev.RunID)
		if err != nil || m != "claude-opus-5-6" || !strings.Contains(ev.DataJSON, `"served_model":"claude-opus-5-6"`) {
			t.Fatalf("run %s served %q (%v), ended %s", ev.RunID, m, err, ev.DataJSON)
		}
	}
}
