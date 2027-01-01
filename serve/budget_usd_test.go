package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/store"
)

// mixedFacts are the prices of an expensive planner and cheap workers and
// reviewer, and mixedModels a session of them, whose answer is reviewed.
func mixedFacts() map[string]board.ModelFacts {
	return map[string]board.ModelFacts{"big": priced(4, 20), "small": priced(0.10, 0.50)}
}

func mixedModels(c *board.Config) {
	c.Planner.Model, c.Worker.Model, c.Reviewer.Model = "big", "small", "small"
	c.GoalDecider = board.DeciderReviewer
}

func windows(n int) func(*board.Config) {
	return func(c *board.Config) {
		mixedModels(c)
		c.Planner.Window, c.Worker.Window, c.Reviewer.Window = n, n, n
	}
}

// A session reserves each role's calls at that role's own prices.
func TestDollarReservation(t *testing.T) {
	for _, x := range []struct {
		name  string
		edit  func(*board.Config)
		facts map[string]board.ModelFacts
		want  int // millionths of a dollar
		fit   int // in 100 dollars
		none  int // models without a price
	}{
		// 66 planner calls of 200,000 in and 4,096 out, 300 work calls.
		{"mixed, windows unknown", mixedModels, mixedFacts(), 66*(200_000*4+4096*20) + 300*(20_000+2048), 1, 0},
		{"mixed, 32k windows", windows(32768), mixedFacts(), 14_057_472 + 1_597_440, 6, 0},
		{"an expensive reviewer", func(c *board.Config) { windows(10_000)(c); c.Reviewer.Model = "big" }, mixedFacts(), 366 * (40_000 + 81_920), 2, 0},
		{"an expensive reviewer that never runs", func(c *board.Config) {
			windows(32768)(c)
			c.Reviewer.Model, c.GoalDecider = "big", board.DeciderPlanner
		}, mixedFacts(), 14_057_472 + 1_597_440, 6, 0},
		{"free", mixedModels, map[string]board.ModelFacts{"big": priced(0, 0), "small": priced(0, 0)}, 0, 0, 0},
		{"free workers", windows(32768), map[string]board.ModelFacts{"big": priced(4, 20), "small": priced(0, 0)}, 14_057_472, 7, 0},
		{"one model unpriced: the highest of the endpoint", windows(32768), map[string]board.ModelFacts{"big": priced(4, 20)}, 366 * 212_992, 1, 1},
		{"none priced, 32k windows", windows(32768), nil, 366 * (327_680 + 204_800), 0, 2},
		{"none priced, windows unknown", mixedModels, nil, 366 * (2_000_000 + 204_800), 0, 2},
	} {
		c := board.Defaults()
		x.edit(&c)
		shares, none := (prices{table: board.FactsTable{"": x.facts}}).priceShares(sharesOf(LaunchSpec{Subcommand: "board", Shares: sessionShares(c, nil, ceilTokens)}, nil))
		got := amountOf(shares)
		t.Logf("%s: %s", x.name, dollars(got.usd))
		if diff := got.usd - x.want; diff < 0 || diff > 366 { // rounded up, call by call
			t.Errorf("%s: reserves %d, want %d", x.name, got.usd, x.want)
		}
		if x.fit > 0 && defaultBudgetUSD*micro/got.usd != x.fit {
			t.Errorf("%s: %d fit, want %d", x.name, defaultBudgetUSD*micro/got.usd, x.fit)
		}
		if len(none) != x.none {
			t.Errorf("%s: unpriced %v", x.name, none)
		}
	}
}

// dollarServer has the mixed prices, and drafts to run on them.
func dollarServer(t *testing.T, opts ...func(*Options)) (s *Server, h http.Handler, w *store.DB, audit interface{ String() string }, draft func(func(*board.Config)) string) {
	t.Helper()
	s, h, path, buf := limitServer(t, opts...)
	if err := s.settings.save(settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: "big", Models: []string{"big", "small", "odd"}, ModelFacts: mixedFacts()}); err != nil {
		t.Fatal(err)
	}
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	root := corpusRoot(t, s)
	return s, h, w, buf, func(edit func(*board.Config)) string { return newDraft(t, w, root, edit).ID }
}

func startSession(t *testing.T, h http.Handler, id string, opts ...reqOpt) (int, map[string]any) {
	t.Helper()
	st, out := post(t, h, "/api/board/sessions/"+id+"/run", nil, opts...)
	if st == http.StatusAccepted {
		waitJob(t, h, ended)
	}
	return st, out
}

func budgetNow(t *testing.T, h http.Handler) budgetOut {
	t.Helper()
	var out budgetOut
	getJSON(t, h, "/api/budget", &out)
	return out
}

// adviceOf is the advisory of an answer.
func adviceOf(t *testing.T, out map[string]any) advisoryJSON {
	t.Helper()
	var a advisoryJSON
	b, _ := json.Marshal(out["advisory"])
	if out["advisory"] == nil || json.Unmarshal(b, &a) != nil {
		t.Fatalf("no advisory in %v", out)
	}
	return a
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

// The budget advises: a start past it goes ahead and says by how much, before
// it and in its answer, and the count goes on past the budget.
func TestAStartOverTheBudgetGoesAheadWithAdvice(t *testing.T) {
	s, h, w, audit, draft := dollarServer(t)
	first, second := draft(mixedModels), draft(func(c *board.Config) { // 66 calls: 48.72 dollars
		mixedModels(c)
		c.Limits.MaxModelCalls = 1
		c.Planner.Window = 164_000
	})
	st, out := startSession(t, h, first)
	if st != http.StatusAccepted || !near(out["reserve_usd"].(float64), 64.82) || out["price_note"] != nil {
		t.Fatalf("first = %d %v", st, out)
	}
	if a := adviceOf(t, out); a.Over || a.OverUSD != 0 || a.Budget != 100 || a.Left != 100 || !near(a.Estimate, 64.82) || len(a.Unpriced) != 0 ||
		a.Text != "Worst case about $64.82; $100.00 left of the $100.00 budget set for this server. This is advice and stops nothing: your API key's own cap is the real limit." {
		t.Errorf("first: %+v", a)
	}
	// The form of the second says so before it is run, and to no agent.
	var form draftSettingsJSON
	getJSON(t, h, "/api/board/sessions/"+second+"/settings", &form)
	if a := form.Advisory; a == nil || !a.Over || !near(a.Estimate, 48.72) || !near(a.Left, 35.18) || !near(a.OverUSD, 13.55) {
		t.Errorf("the form's advice: %+v", form.Advisory)
	}
	if rec := send(h, http.MethodGet, "/api/board/sessions/"+second+"/settings", "", asAgent("helper")...); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"advisory":null`) {
		t.Errorf("the form for an agent = %d, with advice", rec.Code)
	}
	st, out = startSession(t, h, second)
	if st != http.StatusAccepted || out["error"] != nil {
		t.Fatalf("second = %d %v", st, out)
	}
	const want = "Worst case about $48.72; $35.18 left of the $100.00 budget set for this server, so up to $13.55 over. "
	if a := adviceOf(t, out); !a.Over || !near(a.OverUSD, 13.55) || !strings.HasPrefix(a.Text, want) {
		t.Errorf("second: %+v", a)
	}
	b := budgetNow(t, h).Budget
	if b.Base != 100 || b.Left != 0 || !near(b.Over, 13.55) || !near(b.Reserved, 113.55) {
		t.Errorf("after both: %+v", b)
	}
	// A third counts from past the budget.
	third := draft(mixedModels)
	if st, out = startSession(t, h, third); st != http.StatusAccepted {
		t.Fatalf("third = %d %v", st, out)
	}
	if a := adviceOf(t, out); a.Left != 0 || !near(a.OverUSD, 13.55+64.82) {
		t.Errorf("third: %+v", a)
	}
	if line := " 0.00 dollars (13.55 over the budget, which only advises)"; !strings.Contains(audit.String(), line) {
		t.Errorf("audit lacks %q:\n%s", line, audit)
	}
	// What is not used comes back as before.
	for _, id := range []string{first, second, third} {
		if _, err := w.EndSession(context.Background(), id, "stopped", "test", store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if b := s.budget(context.Background()); b.Left != 100 || b.Over != 0 || b.Reserved != 0 {
		t.Errorf("settled: %+v", b)
	}
	// A session that has run and has no goal ready has nothing to advise on.
	form = draftSettingsJSON{}
	getJSON(t, h, "/api/board/sessions/"+second+"/settings", &form)
	if form.Advisory != nil {
		t.Errorf("advice on a session that has ended: %+v", form.Advisory)
	}
}

// Many starts of the most that can be counted do not wrap the counts round.
func TestStartsPastTheBudgetDoNotOverflow(t *testing.T) {
	left, taken := tokenBudget, 0
	for range maxStartsTotal {
		left, taken = left-maxAmount, taken+maxAmount
	}
	if left >= 0 || taken <= 0 || (money{base: maxBudgetUSD * micro, spent: taken}).left() >= 0 {
		t.Errorf("wrapped round: %d left, %d taken", left, taken)
	}
}

// An agent's start past the budget goes ahead too, and nothing tells it so.
func TestAnAgentIsNotTold(t *testing.T) {
	_, h, _, _, draft := dollarServer(t, func(o *Options) { o.AgentMayStart = true })
	startSession(t, h, draft(mixedModels))
	st, out := startSession(t, h, draft(mixedModels), asAgent("helper")...)
	if st != http.StatusAccepted {
		t.Fatalf("= %d %v", st, out)
	}
	js, _ := json.Marshal(out)
	for _, word := range []string{"budget", "advisory", "advice", "over", "dollar", "usd", "$", "price"} {
		if strings.Contains(strings.ToLower(string(js)), word) {
			t.Errorf("the answer says %q: %s", word, js)
		}
	}
}

// ofMoney matches any sign of the server's budget in an answer: its fields,
// an amount, or talk of it. Prices per token are settings, not the budget.
var ofMoney = regexp.MustCompile(`(?i)budget|exten(d|sion)|[$]\s?\d|dollar|reserved?_usd|price_note|fallback rate`)

// Whatever an agent asks, by any route, the budget is not in the answer; the
// person's answers have it as before.
func TestNoRouteShowsAnAgentWhatIsLeftToSpend(t *testing.T) {
	s, h, w, _, draft := dollarServer(t, func(o *Options) { o.AgentMayStart = true })
	root := corpusRoot(t, s)
	sess := draft(mixedModels)
	startSession(t, h, sess)
	if st, out := startSession(t, h, draft(mixedModels)); st != http.StatusAccepted || !adviceOf(t, out).Over {
		t.Fatalf("the person's second start = %d %v", st, out)
	}
	run := map[string]any{"root": root, "task": "count", "model": "odd", "max_turns": 1, "policy": "none"} // odd has no price
	ask := func(method, target string, body any, opts ...reqOpt) (int, string) {
		b, _ := json.Marshal(body)
		opts = append(opts, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		if method == http.MethodGet {
			b = nil
		}
		rec := send(h, method, target, string(b), opts...)
		return rec.Code, rec.Body.String()
	}
	reads := []struct{ method, target string }{
		{http.MethodGet, "/api/budget"}, {http.MethodGet, "/api/launch/changes"},
		{http.MethodGet, "/api/settings"}, {http.MethodPost, "/api/launch/preview/run"}, {http.MethodPost, "/api/launch/run"},
	}
	for _, x := range reads {
		st, body := ask(x.method, x.target, run, asAgent("helper")...)
		if want := x.target == "/api/budget"; (st == http.StatusForbidden) != want || !want && st >= 300 {
			t.Errorf("%s %s for an agent = %d %s", x.method, x.target, st, body)
		}
		if m := ofMoney.FindStringIndex(body); m != nil {
			t.Errorf("%s %s tells an agent ...%s...", x.method, x.target, body[max(m[0]-60, 0):min(m[1]+60, len(body))])
		}
		waitJobIfAny(t, h)
		if st, body = ask(x.method, x.target, run); st >= 300 || !ofMoney.MatchString(body) {
			t.Errorf("%s %s for the person = %d %s", x.method, x.target, st, body)
		}
		waitJobIfAny(t, h)
	}
	for _, target := range []string{"/api/launch/job", "/api/launch/options", "/api/session", "/api/endpoints", "/api/board/waiting"} {
		if st, body := ask(http.MethodGet, target, nil, asAgent("helper")...); st != http.StatusOK || ofMoney.MatchString(body) {
			t.Errorf("GET %s for an agent = %d %s", target, st, body)
		}
	}
	// The records of a session, a run and a group whose model has no price:
	// the person sees that they are priced at the fallback rate.
	ctx := context.Background()
	note, _ := json.Marshal(map[string]string{"note": store.PriceNote([]string{"odd"})})
	must(t, w.CreateGroup(ctx, store.Group{ID: "GO", CreatedAt: time.Now(), ParentRunID: "run1", ForkStep: 1}))
	must(t, w.CreateRun(ctx, store.Run{ID: "RO", StartedAt: time.Now(), Model: "odd", ConfigJSON: `{"request":"kept","price_note":` + string(note) + `}`,
		RunLinks: store.RunLinks{SessionID: sess, GroupID: "GO", ParentRunID: "run1", ForkStep: 1, Endpoint: "127.0.0.1:9"}}))
	one := 1
	must(t, w.RecordCall(ctx, store.Call{RunID: "RO", Step: 1, StartedAt: time.Now(), InputTokens: &one, OutputTokens: &one}))
	if _, err := w.AppendEvent(ctx, store.Event{SessionID: sess, Agent: "af serve", Type: store.EventPriceNote, DataJSON: string(note)}); err != nil {
		t.Fatal(err)
	}
	unpriced := regexp.MustCompile(`price_note|fallback rate|no price set`)
	for _, target := range []string{"/api/runs", "/api/runs/RO", "/api/board/sessions", "/api/board/sessions/" + sess, "/api/groups/GO"} {
		st, body := ask(http.MethodGet, target, nil, asAgent("helper")...)
		if m := unpriced.FindStringIndex(body); st != http.StatusOK || m != nil {
			t.Errorf("GET %s for an agent = %d %.300s", target, st, body[max(append(m, 0)[0]-60, 0):])
		}
		if !strings.Contains(body, `"cost_at_fallback_rate":true`) || target == "/api/runs/RO" && !strings.Contains(body, `"kept"`) {
			t.Errorf("GET %s for an agent lacks more than the note: %.300s", target, body)
		}
		if st, body = ask(http.MethodGet, target, nil); st != http.StatusOK || !unpriced.MatchString(body) {
			t.Errorf("GET %s for the person = %d %.300s", target, st, body)
		}
	}
	// Past the money, the tokens and the calls: only the person is told.
	past := func(what string) {
		t.Helper()
		st, body := ask(http.MethodPost, "/api/launch/run", run, asAgent("helper")...)
		if st != http.StatusAccepted || ofMoney.MatchString(body) || strings.Contains(body, "_over") {
			t.Errorf("an agent's start with no %s left = %d %s", what, st, body)
		}
		waitJobIfAny(t, h)
		if st, body = ask(http.MethodPost, "/api/launch/run", run); st != http.StatusAccepted || !strings.Contains(body, `"over":true`) {
			t.Errorf("the person's start with no %s left = %d %s", what, st, body)
		}
		waitJobIfAny(t, h)
		if st, body = ask(http.MethodGet, "/api/launch/changes", nil, asAgent("helper")...); st != http.StatusOK || strings.Contains(body, "_over") {
			t.Errorf("changes for an agent with no %s left = %d %s", what, st, body)
		}
	}
	for what, left := range map[string]*int{"tokens": &s.limits.tokensLeft, "calls": &s.limits.callsLeft} {
		was := *left
		*left = 1
		past(what)
		*left = was
	}
	s.limits.usdTaken += 100 * micro
	past("money")
}

func waitJobIfAny(t *testing.T, h http.Handler) {
	t.Helper()
	var out jobOut
	if getJSON(t, h, "/api/launch/job", &out); out.Job != nil {
		waitJob(t, h, ended)
	}
}

// With a settings file that cannot be read, no price or endpoint is known.
func TestAnUnreadableSettingsFileStartsNothing(t *testing.T) {
	s, h, _, _, draft := dollarServer(t)
	low := 60.0
	f, err := s.loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	f.BudgetUSD = &low
	if err := s.settings.save(f); err != nil {
		t.Fatal(err)
	}
	id := draft(func(c *board.Config) { windows(8000)(c); c.Limits.MaxModelCalls = 5 })
	cfg := settingsBase()
	mixedModels(&cfg)
	spec := LaunchSpec{Subcommand: "board", Session: id, Shares: sessionShares(cfg, nil, ceilTokens)}
	check := func(opts ...reqOpt) startCheck {
		r := httptest.NewRequest(http.MethodPost, "/api/launch/run", nil)
		for _, o := range opts {
			o(r)
		}
		s.limits.mu.Lock()
		defer s.limits.mu.Unlock()
		return s.checkStartLocked(r, spec)
	}
	// 64.82 dollars are more than 60, which only advises.
	if c := check(); c.status != 0 || c.advisory == nil || !c.advisory.Over || c.advisory.Budget != low {
		t.Fatalf("with the file = %d %q %s %+v", c.status, c.code, c.msg, c.advisory)
	}
	if err := os.WriteFile(s.settings.path, []byte(`{"budget_usd": 60,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if b := s.budget(context.Background()); b.Base > low || b.Left > low {
		t.Errorf("a file that cannot be read makes the budget %+v", b)
	}
	if c := check(); c.status != http.StatusServiceUnavailable || c.advisory != nil || !strings.Contains(c.msg, "settings file cannot be read") {
		t.Errorf("a start = %d %q %s", c.status, c.code, c.msg)
	}
	s.agentMayStart = true
	if c := check(asAgent("helper")...); c.status != http.StatusServiceUnavailable || c.said == "" || ofMoney.MatchString(c.said) {
		t.Errorf("an agent's start = %d %q", c.status, c.said)
	}
	if st, out := startSession(t, h, id); st < 400 {
		t.Errorf("over HTTP = %d %v", st, out)
	}
}

// Nor can an agent give itself more through the settings: by the budget, or by
// calling a paid model free.
func TestAnAgentCannotChangeTheBudgetOrPrices(t *testing.T) {
	s, h, _ := newWriteServer(t, setupMode)
	configure(t, h)
	put := func(body string, opts ...reqOpt) int {
		opts = append(opts, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		return send(h, http.MethodPut, "/api/settings", body, opts...).Code
	}
	const facts = `{"model_facts":{"model-a":{"input_price_per_mtok":4,"output_price_per_mtok":20%s}}}`
	if st := put(fmt.Sprintf(facts, "")); st != http.StatusOK {
		t.Fatalf("the person's prices = %d", st)
	}
	for _, body := range []string{
		`{"budget_usd":5000}`,
		`{"model_facts":{"model-a":{"input_price_per_mtok":0,"output_price_per_mtok":0}}}`,
		`{"model_facts":{}}`,
	} {
		if st := put(body, asAgent("helper")...); st != http.StatusForbidden {
			t.Errorf("an agent's %s = %d", body, st)
		}
	}
	// What is not money stays as it was.
	if st := put(fmt.Sprintf(facts, `,"context_window":32000`), asAgent("helper")...); st != http.StatusOK {
		t.Errorf("an agent's window = %d", st)
	}
	if r, ok := s.prices().of("default", "model-a"); !ok || r.in != 4 || s.budget(context.Background()).Base != 100 {
		t.Errorf("now %v, %+v", r, s.budget(context.Background()))
	}
}

// Nothing on a job's channel reaches the budget.
func TestAJobCannotReachTheBudget(t *testing.T) {
	js := reflect.TypeFor[store.JobStore]()
	for i := range js.NumMethod() {
		if n := strings.ToLower(js.Method(i).Name); strings.Contains(n, "budget") {
			t.Errorf("jobs may call %s", js.Method(i).Name)
		}
	}
}

// Whatever a job records, by any method it has, the budget does not grow:
// more is spent, never less.
func TestWhatAJobRecordsDoesNotRaiseTheBudget(t *testing.T) {
	_, h, w, _, draft := dollarServer(t)
	startSession(t, h, draft(mixedModels))
	before := budgetNow(t, h).Budget
	ctx := context.Background()
	c := jobtest.ConnectQuiet(t, w, jobstore.ChatScope("chat", ""))
	c.CreateRunWith(ctx, store.Run{ID: "C1", ConfigJSON: `{"budget_usd":1000}`, RunLinks: store.RunLinks{AgentRole: "chat"}}, store.Provenance{})
	c.MergeRunConfig(ctx, "C1", map[string]any{"budget_usd": 1000})
	n := -1_000_000_000
	c.RecordCall(ctx, store.Call{RunID: "C1", Step: 1, InputTokens: &n, OutputTokens: &n})
	if after := budgetNow(t, h).Budget; after.Base != before.Base || after.Left > before.Left {
		t.Errorf("before %+v\nafter %+v", before, after)
	}
}

// What ended work gives back is what it did not spend: by the model of each
// run, never more than was reserved.
func TestDollarSettlement(t *testing.T) {
	s, h, w, _, draft := dollarServer(t)
	ctx := context.Background()
	call := func(sess, id, role, model string, calls, in, out int) {
		t.Helper()
		if err := w.CreateRun(ctx, store.Run{ID: id, StartedAt: time.Now(), Model: model, ConfigJSON: "{}",
			RunLinks: store.RunLinks{SessionID: sess, AgentRole: role, Endpoint: "127.0.0.1:9"}}); err != nil {
			t.Fatal(err)
		}
		for i := range calls {
			if err := w.RecordCall(ctx, store.Call{RunID: id, Step: i + 1, StartedAt: time.Now(), InputTokens: &in, OutputTokens: &out}); err != nil {
				t.Fatal(err)
			}
		}
	}
	end := func(sess string) budgetJSON {
		t.Helper()
		if _, err := w.EndSession(ctx, sess, "stopped", "test", store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
		return s.budget(ctx)
	}
	a := draft(windows(32768))
	startSession(t, h, a)
	call(a, "p", "planner", "big", 10, 20_000, 1000)  // 10 * (0.08 + 0.02) = 1.00
	call(a, "k", "worker", "small", 100, 20_000, 200) // 100 * (0.002 + 0.0001) = 0.21
	if b := s.budget(ctx); b.Spent != 0 || math.Abs(b.Reserved-15.65) > 0.01 {
		t.Errorf("while it runs: %+v", b)
	}
	if b := end(a); b.Reserved != 0 || math.Abs(b.Spent-1.21) > 1e-6 || math.Abs(b.Left-98.79) > 1e-6 {
		t.Errorf("settled: %+v, want 1.21 spent", b)
	}
	// Which model a run says it used changes nothing: it is charged as the
	// dearest its role was reserved for, and a run of no such role as the
	// dearest of all. Use beyond the reservation costs the reservation.
	c := draft(windows(32768))
	startSession(t, h, c)
	call(c, "x", "", "free-they-say", 1, 1_000_000, 0) // 4.00
	if b := end(c); math.Abs(b.Spent-5.21) > 1e-6 {
		t.Errorf("another model: %+v", b)
	}
	d := draft(windows(32768))
	_, out := startSession(t, h, d)
	call(d, "y", "planner", "small", 50, 90_000_000, 90_000_000)
	call(d, "z", "worker", "small", 200, 90_000_000, 90_000_000)
	if b := end(d); math.Abs(b.Spent-5.21-out["reserve_usd"].(float64)) > 1e-6 || b.Left <= 0 {
		t.Errorf("beyond the reservation: %+v, reserved %v", b, out["reserve_usd"])
	}
}

// A model with no price starts all the same, and says so in the answer, the
// advice and the payloads.
func TestUnpricedModel(t *testing.T) {
	const note = "priced at the fallback rate: no price set for odd"
	_, h, w, _, draft := dollarServer(t)
	id := draft(func(c *board.Config) { windows(8000)(c); c.Worker.Model = "odd"; c.Limits.MaxModelCalls = 50 })
	st, out := startSession(t, h, id)
	if st != http.StatusAccepted || out["price_note"] != note {
		t.Fatalf("= %d %v", st, out)
	}
	addSessionRun(t, w, id, "r1", 2, 1_000_000)
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/"+id, &d)
	if d.EstimatedCost != nil || !d.CostAtFallback || d.FallbackCost == nil || !strings.HasPrefix(d.PriceNote, "priced at the fallback rate: no price set for m") || d.Runs[0].EstimatedCost != nil {
		t.Errorf("session cost: %+v", d.costJSON)
	}
	// The advice names the model and the roles that have it, and what it is
	// counted at: the dearest price on its endpoint and an unknown window.
	odd := draft(func(c *board.Config) { mixedModels(c); c.Planner.Model, c.Reviewer.Model = "odd", "odd" })
	var form draftSettingsJSON
	getJSON(t, h, "/api/board/sessions/"+odd+"/settings", &form)
	if form.Advisory == nil {
		t.Fatal("no advice in the form")
	}
	st, out = startSession(t, h, odd)
	if st != http.StatusAccepted {
		t.Fatalf("= %d %v", st, out)
	}
	for where, a := range map[string]advisoryJSON{"the form": *form.Advisory, "the answer": adviceOf(t, out)} {
		want := []unpricedJSON{{Model: "odd", Roles: []string{"planner", "reviewer"}, Input: 4, Output: 20, Tokens: ceilTokens}}
		if !reflect.DeepEqual(a.Unpriced, want) || !strings.Contains(a.Text, `No price is set for "odd" (planner, reviewer), so it is counted at the dearest rate here, `+
			`$4 in and $20 out per million tokens, with up to 200,000 input tokens in each call: check the name, or set its price in Server settings`) {
			t.Errorf("%s: %+v", where, a)
		}
	}
}

func TestEstimatedCostPayloads(t *testing.T) {
	_, h, w, _, draft := dollarServer(t)
	ctx := context.Background()
	id := draft(windows(8000))
	in, res := 500_000, 100_000
	if err := w.CreateRun(ctx, store.Run{ID: "c1", StartedAt: time.Now(), Model: "big", ConfigJSON: "{}", RunLinks: store.RunLinks{SessionID: id, Endpoint: "127.0.0.1:9"}}); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordCall(ctx, store.Call{RunID: "c1", Step: 1, StartedAt: time.Now(), InputTokens: &in, OutputTokens: &res}); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordAuxCall(ctx, store.AuxCall{RunID: "c1", Seq: 1, Model: "small", StartedAt: time.Now(), InputTokens: &in, OutputTokens: &res}); err != nil {
		t.Fatal(err)
	}
	const want = 4.0 + 0.1
	is := func(what string, c costJSON) {
		t.Helper()
		if c.EstimatedCost == nil || math.Abs(*c.EstimatedCost-want) > 1e-6 || c.CostAtFallback || c.PriceNote != "" {
			t.Errorf("%s: %+v, want %g", what, c, want)
		}
	}
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/"+id, &d)
	is("session", d.costJSON)
	is("its run", d.Runs[0].costJSON)
	var l struct{ Sessions []sessionListItemJSON }
	getJSON(t, h, "/api/board/sessions", &l)
	for _, x := range l.Sessions {
		if x.ID == id {
			is("sessions list", x.costJSON)
		}
	}
	var r runDetailJSON
	getJSON(t, h, "/api/runs/c1", &r)
	is("run", r.Run.costJSON)
}

func TestPriceSettings(t *testing.T) {
	s, h, _ := newWriteServer(t, setupMode)
	configure(t, h)
	put := func(body string) (int, string) {
		rec := send(h, http.MethodPut, "/api/settings", body, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		return rec.Code, rec.Body.String()
	}
	facts := func(js string) string { return `{"model_facts":{"model-a":` + js + `}}` }
	for _, bad := range []string{
		facts(`{"input_price_per_mtok":-1,"output_price_per_mtok":1}`),
		facts(`{"input_price_per_mtok":1,"output_price_per_mtok":-0.01}`),
		facts(`{"input_price_per_mtok":"4","output_price_per_mtok":1}`),
		facts(`{"input_price_per_mtok":1}`),
		facts(`{"input_price_per_mtok":10001,"output_price_per_mtok":1}`),
		`{"budget_usd":-1}`, `{"budget_usd":"100"}`, `{"budget_usd":1000001}`,
	} {
		if st, out := put(bad); st != http.StatusBadRequest {
			t.Errorf("%s = %d %s", bad, st, out)
		}
	}
	if st, out := put(`{"budget_usd":25.5,"model_facts":{"model-a":{"input_price_per_mtok":0,"output_price_per_mtok":0},"model-b":{"input_price_per_mtok":0.1,"output_price_per_mtok":0.5}}}`); st != http.StatusOK ||
		!strings.Contains(out, `"budget_usd":25.5`) || !strings.Contains(out, `"input_price_per_mtok":0,`) {
		t.Errorf("save = %d %s", st, out)
	}
	if m := s.budget(context.Background()); m.Base != 25.5 || m.Left != 25.5 {
		t.Errorf("budget: %+v", m)
	}
	if r, ok := s.prices().of("default", "model-a"); !ok || r != (rate{}) {
		t.Errorf("a free model costs %v (priced %v)", r, ok)
	}
	// Jobs are not told what models cost.
	if env := s.ModelFactsEnv(); strings.Contains(env, "price") {
		t.Errorf("jobs are given prices: %s", env)
	}
}
