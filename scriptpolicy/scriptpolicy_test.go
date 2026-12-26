package scriptpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/replay"
)

// fixture: a task about the "checkout" service, then n turns of two
// parallel tool calls; odd turns' read results mention checkout, the rest
// do not.
func fixture(n int) []ledger.Row {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText("Find why the checkout service returns errors."), 0)
	for step := 1; step <= n; step++ {
		a, c := fmt.Sprintf("c%da", step), fmt.Sprintf("c%db", step)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock(fmt.Sprintf("Looking at part %d.", step)),
			{Type: llm.BlockToolUse, ID: a, Name: "read_file", Input: json.RawMessage(fmt.Sprintf(`{"path":"log%d.txt"}`, step))},
			{Type: llm.BlockToolUse, ID: c, Name: "grep", Input: json.RawMessage(fmt.Sprintf(`{"pattern":"x%d"}`, step))},
		}}, step)...)
		svc := "inventory"
		if step%2 == 1 {
			svc = "checkout"
		}
		read := strings.Repeat(fmt.Sprintf("2026-12-01 ERROR svc=%s request failed\n", svc), 40)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText(a, read, false),
			llm.ToolResultText(c, "3 matches", false),
		}}, step)...)
	}
	return rows
}

func request(rows []ledger.Row) policy.Request {
	return policy.Request{RunID: "run", Step: rows[len(rows)-1].Step + 1, Rows: rows, FullTokens: ledger.TotalTokens(rows), Budget: policy.Budget{Target: 1000}}
}

func build(t *testing.T, src string) policy.ContextPolicy {
	t.Helper()
	p, err := policy.ByName(policy.ScriptName, policy.Options{ScriptSource: src, AllowScript: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func example(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("examples", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// decide runs p and passes the result through Validate, Project and
// CheckPairs, as the bench does.
func decide(t *testing.T, p policy.ContextPolicy, rows []ledger.Row) ([]policy.Decision, map[string]ledger.State) {
	t.Helper()
	ds, err := policy.Decide(context.Background(), p, request(rows))
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Validate(rows, ds); err != nil {
		t.Fatal(err)
	}
	v := policy.Project(rows, ds, nil)
	if err := policy.CheckPairs(v.Messages); err != nil {
		t.Fatal(err)
	}
	st := map[string]ledger.State{}
	for _, it := range v.Items {
		st[it.RowID] = it.State
	}
	return ds, st
}

func TestOffByDefault(t *testing.T) {
	_, err := policy.ByName(policy.ScriptName, policy.Options{ScriptSource: "def decide(req):\n    return []\n"})
	if err == nil || !strings.Contains(err.Error(), "proof of concept") || !strings.Contains(err.Error(), "--allow-script") {
		t.Fatalf("err = %v", err)
	}
	for _, n := range policy.Names() {
		if n == policy.ScriptName {
			t.Fatal("script must not be listed among the ordinary policies")
		}
	}
	if _, err := policy.ByName(policy.ScriptName, policy.Options{AllowScript: true}); err == nil || !strings.Contains(err.Error(), "--policy-script") {
		t.Fatalf("missing source: %v", err)
	}
}

func TestExampleKeepLastN(t *testing.T) {
	rows := fixture(6) // results: 2 per turn; latest turn 6 is left alone
	_, st := decide(t, build(t, example(t, "keep_last_n.star")), rows)
	var older []ledger.Row
	for _, r := range rows {
		if r.Kind == ledger.KindToolResult && r.Step < 6 {
			older = append(older, r)
		}
	}
	for i, r := range older {
		want := ledger.StateFull
		// The last 3 older results stay; small grep results are never masked.
		if i < len(older)-3 && r.ToolName == "read_file" {
			want = ledger.StateMasked
		}
		if st[r.ID] != want {
			t.Fatalf("%s (%s, step %d) is %s, want %s", r.ID, r.ToolName, r.Step, st[r.ID], want)
		}
	}
}

func TestExampleMaskLargeOld(t *testing.T) {
	rows := fixture(6)
	ds, st := decide(t, build(t, example(t, "mask_large_old.star")), rows)
	for _, r := range rows {
		want := ledger.StateFull
		if r.Kind == ledger.KindToolResult && r.Tokens > 300 && r.Step <= 4 {
			want = ledger.StateMasked
		}
		if st[r.ID] != want {
			t.Fatalf("%s is %s, want %s", r.ID, st[r.ID], want)
		}
	}
	if len(ds) == 0 || !strings.Contains(ds[0].Reason, "over 300 tokens") {
		t.Fatalf("decisions %+v", ds)
	}
}

func TestExampleTaskTerms(t *testing.T) {
	rows := fixture(6)
	ds, st := decide(t, build(t, example(t, "task_terms.star")), rows)
	for _, r := range rows {
		if r.Kind != ledger.KindToolResult || r.ToolName != "read_file" || r.Step == 6 {
			continue
		}
		want := ledger.StateMasked
		if r.Step%2 == 1 {
			want = ledger.StateFull // mentions checkout
		}
		if st[r.ID] != want {
			t.Fatalf("%s (step %d) is %s, want %s", r.ID, r.Step, st[r.ID], want)
		}
	}
	found := false
	for _, d := range ds {
		if d.State == ledger.StateFull && strings.Contains(d.Reason, "checkout") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no kept-row reason naming the term: %+v", ds)
	}
}

func TestNameHashAndForkRebuild(t *testing.T) {
	src := example(t, "keep_last_n.star")
	p := build(t, src)
	sp := p.(*Policy)
	if !strings.HasPrefix(p.Name(), "script(sha256=") || !strings.Contains(p.Name(), sp.SHA256()[:12]) || sp.Source() != src {
		t.Fatalf("name %q", p.Name())
	}
	if build(t, src+"\n").Name() == p.Name() {
		t.Fatal("different scripts share a name")
	}
	// The run records the options as JSON; a fork rebuilds from that alone,
	// but must be allowed again.
	raw, err := json.Marshal(policy.Options{ScriptSource: src, AllowScript: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "AllowScript") {
		t.Fatalf("consent was recorded: %s", raw)
	}
	var rec policy.Options
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.ByName(policy.ScriptName, rec); err == nil {
		t.Fatal("a fork rebuilt a script policy without being allowed")
	}
	rec.AllowScript = true
	q, err := policy.ByName(policy.ScriptName, rec)
	if err != nil {
		t.Fatal(err)
	}
	rows := fixture(5)
	a, _ := decide(t, p, rows)
	b, _ := decide(t, q, rows)
	if q.Name() != p.Name() || !reflect.DeepEqual(a, b) {
		t.Fatal("rebuilt policy differs")
	}
}

func TestReplayWithScript(t *testing.T) {
	rows := fixture(6)
	p := build(t, example(t, "mask_large_old.star"))
	a, err := replay.Run(context.Background(), rows, p, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := replay.Run(context.Background(), rows, p, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatal("replay not deterministic")
	}
	if replay.NeedsModel(p) {
		t.Fatal("a script needs no model")
	}
	masked := 0
	for _, s := range a {
		if s.PolicyError != "" {
			t.Fatalf("step %d: %s", s.Step, s.PolicyError)
		}
		masked += len(s.Changes)
	}
	if masked == 0 {
		t.Fatal("replay showed no changes")
	}
	// A script error shows as a policy error in the replay, not a failure.
	bad := build(t, "def decide(req):\n    return [{\"row\": \"r999\", \"state\": \"masked\"}]\n")
	steps, err := replay.Run(context.Background(), rows, bad, policy.Budget{}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(steps[0].PolicyError, "unknown row") {
		t.Fatalf("step 1: %+v", steps[0])
	}
}

func TestRequestShape(t *testing.T) {
	rows := fixture(2)
	src := `
def decide(req):
    r = req.rows[2]
    u = req.rows[3]
    want = [req.step, req.budget.target, req.full_tokens, req.last_step, len(req.rows),
            r.id, r.kind, r.tool_name, r.input, u.kind, u.call_id, req.rows[0].role, req.rows[0].truncated]
    fail(json.encode(want))
`
	_, err := build(t, src).Decide(context.Background(), request(rows))
	want := fmt.Sprintf(`[3,1000,%d,2,11,"r2","tool_use","read_file","{\"path\":\"log1.txt\"}","tool_use","c1b","user",false]`, ledger.TotalTokens(rows))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v\nwant %s", err, want)
	}
}

func TestInputTextIsCapped(t *testing.T) {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText(strings.Repeat("é", MaxRowTextBytes)), 0)
	r := toRequest(request(rows))
	if !r.Rows[0].Truncated || len(r.Rows[0].Text) > MaxRowTextBytes || !strings.Contains(r.Rows[0].Text, "left out") {
		t.Fatalf("row text %d bytes, truncated=%v", len(r.Rows[0].Text), r.Rows[0].Truncated)
	}
}

// TestHostileScripts: every one must end in an error, quickly, without
// harming the test process.
func TestHostileScripts(t *testing.T) {
	rows := fixture(3)
	runtime := map[string]struct{ src, want string }{
		"infinite loop":      {"def decide(req):\n    for i in range(1 << 40):\n        pass\n", "too many steps"},
		"nested loops":       {"def decide(req):\n    n = 0\n    for a in range(100000):\n        for b in range(100000):\n            n += 1\n", "too many steps"},
		"huge tuple":         {"def decide(req):\n    x = (1,) * ((1 << 30) - 1)\n    return []\n", "out of memory"},
		"string doubling":    {"def decide(req):\n    s = 'x' * (1 << 20)\n    for i in range(20):\n        s = s + s\n    return []\n", "out of memory"},
		"big list":           {"def decide(req):\n    return list(range(1 << 28))\n", "out of memory"},
		"recursion":          {"def f(n):\n    return f(n + 1)\n\ndef decide(req):\n    return f(0)\n", "called recursively"},
		"lambda recursion":   {"def decide(req):\n    g = [None]\n    g[0] = lambda n: g[0](n + 1)\n    return g[0](0)\n", "called recursively"},
		"returns string":     {"def decide(req):\n    return 'all of them'\n", "must return a list"},
		"returns ints":       {"def decide(req):\n    return [1, 2]\n", "want a dict or struct"},
		"row not a string":   {"def decide(req):\n    return [{'row': 1, 'state': 'masked'}]\n", "want a string"},
		"bad state":          {"def decide(req):\n    return [{'row': 'r1', 'state': 'deleted'}]\n", "want full, masked or summary"},
		"unknown field":      {"def decide(req):\n    return [{'row': 'r1', 'state': 'masked', 'exec': 'rm'}]\n", "unknown field"},
		"text too long":      {"def decide(req):\n    return [{'row': 'r1', 'state': 'masked', 'text': 'x' * 5000}]\n", "the limit is 4000"},
		"too many":           {"def decide(req):\n    return [{'row': 'r1', 'state': 'full'}] * 20000\n", "the limit is 10000"},
		"load":               {"load('other.star', 'x')\n\ndef decide(req):\n    return []\n", "load() is not available"},
		"mutate request":     {"def decide(req):\n    req.rows.append(1)\n    return []\n", "frozen"},
		"no decide":          {"x = 1\n", "must define a function decide"},
		"wrong arity":        {"def decide():\n    return []\n", "decide"},
		"fail":               {"def decide(req):\n    fail('nope')\n", "nope"},
		"big int squaring":   {"def decide(req):\n    x = 3\n    for i in range(40):\n        x = x * x\n    return []\n", ""},
		"attribute escaping": {"def decide(req):\n    return getattr(req, '__class__')\n", "no .__class__"},
	}
	memoryBound := map[string]bool{"huge tuple": true, "big list": true, "string doubling": true}
	for name, tc := range runtime {
		if memoryBound[name] && goruntime.GOOS != "linux" {
			// Only Linux has a hard memory limit on the worker; elsewhere
			// these would really try to allocate gigabytes.
			continue
		}
		start := time.Now()
		_, err := build(t, tc.src).Decide(context.Background(), request(rows))
		ok := err != nil && strings.Contains(err.Error(), tc.want)
		if memoryBound[name] && err != nil && (strings.Contains(err.Error(), "(timeout)") || strings.Contains(err.Error(), "script worker failed")) {
			// Usually "fatal error: runtime: out of memory"; under load the
			// runtime can instead die with SIGSEGV when a mapping is refused,
			// or the kill can come first. Each ends the worker, not the run.
			ok = true
		}
		if !ok {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		t.Logf("%s: %s: %v", name, time.Since(start).Round(time.Millisecond), err)
		if d := time.Since(start); d > DefaultLimits.Timeout+killGrace+2*time.Second {
			t.Errorf("%s took %s", name, d)
		}
	}
	// Names outside the request and helpers do not exist at all: the script
	// is refused when the policy is built.
	compile := map[string]string{
		"open":         "def decide(req):\n    return open('/etc/passwd')\n",
		"os":           "def decide(req):\n    return os.environ\n",
		"time":         "def decide(req):\n    return time.now()\n",
		"while":        "def decide(req):\n    while True:\n        pass\n",
		"import":       "import os\n",
		"top-level if": "if True:\n    x = 1\n",
		"set":          "def decide(req):\n    return set()\n",
	}
	for name, src := range compile {
		if _, err := policy.ByName(policy.ScriptName, policy.Options{ScriptSource: src, AllowScript: true}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(strings.Repeat("#", MaxSourceBytes+1)); err == nil {
		t.Error("oversized script accepted")
	}
}

func TestCancelledContextStopsWorker(t *testing.T) {
	rows := fixture(2)
	p := build(t, "def decide(req):\n    x = 3\n    for i in range(40):\n        x = x * x\n    return []\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Decide(ctx, request(rows))
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

func TestEvalTimeout(t *testing.T) {
	lim := DefaultLimits
	lim.MaxSteps = 1 << 62
	lim.Timeout = 200 * time.Millisecond
	_, err := Eval("def decide(req):\n    for i in range(1 << 40):\n        pass\n", Request{}, lim)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeterministic(t *testing.T) {
	rows := fixture(6)
	p := build(t, example(t, "task_terms.star"))
	a, _ := decide(t, p, rows)
	b, _ := decide(t, build(t, example(t, "task_terms.star")), rows)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("same script and rows gave different decisions")
	}
	src := "def decide(req):\n    return [{'row': 'r1', 'state': 'full', 'reason': str(hash('abc')) + str({'b': 1, 'a': 2})}]\n"
	c, _ := decide(t, build(t, src), rows)
	d, _ := decide(t, build(t, src), rows)
	if !reflect.DeepEqual(c, d) {
		t.Fatal("hash or dict order differs between evaluations")
	}
}
