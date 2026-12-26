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

// mixedFacts are an expensive planner and cheap workers and reviewer.
func mixedFacts() map[string]board.ModelFacts {
	return map[string]board.ModelFacts{"big": priced(4, 20), "small": priced(0.10, 0.50)}
}

func mixedModels(c *board.Config) {
	c.Planner.Model, c.Worker.Model, c.Reviewer.Model = "big", "small", "small"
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

func TestExtensionSteps(t *testing.T) {
	for i, want := range []int{20 * micro, 4 * micro, 800_000, 160_000} {
		if got := extension(100*micro, i+1); got != want {
			t.Errorf("step %d of 100 dollars = %d, want %d", i+1, got, want)
		}
	}
	if a, b, c := extension(callBudget, 1), extension(callBudget, 2), extension(tokenBudget, 1); a != 600 || b != 120 || c != 40_000_000 {
		t.Errorf("steps of the backstops: %d %d %d", a, b, c)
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

// The whole of an extension: a refusal with its figures, the request, the
// person's answer, and the start that then fits.
func TestBudgetReachedAndExtended(t *testing.T) {
	s, h, _, audit, draft := dollarServer(t)
	first, second := draft(mixedModels), draft(func(c *board.Config) { // 66 calls: 48.70 dollars
		mixedModels(c)
		c.Limits.MaxModelCalls = 1
		c.Planner.Window = 164_000
	})
	st, out := startSession(t, h, first)
	if st != http.StatusAccepted || math.Abs(out["reserve_usd"].(float64)-64.82) > 0.01 || out["price_note"] != nil {
		t.Fatalf("first = %d %v", st, out)
	}
	st, out = startSession(t, h, second)
	want := "this start may cost up to $48.72, and this server's budget has $35.18 left: $100.00 in all, $64.82 reserved by running work, $0.00 spent"
	if st != http.StatusTooManyRequests || out["code"] != codeBudget || !strings.HasPrefix(out["error"].(string), want) ||
		out["next_extension_usd"] != 20.0 || out["request"] != "B1" {
		t.Fatalf("second = %d %v\nwant %s", st, out, want)
	}
	// Asked again, there is still one request; it is in the waiting data.
	startSession(t, h, second)
	var waiting boardWaitingJSON
	getJSON(t, h, "/api/board/waiting", &waiting)
	if len(waiting.BudgetRequests) != 1 || waiting.Total != 0 {
		t.Fatalf("waiting: %+v", waiting)
	}
	q := waiting.BudgetRequests[0]
	if q.ID != "B2" || q.By != "person" || q.Kind != "board" || q.Session != second || !q.Covers || q.Extension != 20 || math.Abs(q.Short-13.54) > 0.01 {
		t.Errorf("request: %+v", q)
	}
	calls, tokens, _ := budget(s)

	// An agent may not answer; refusing changes nothing.
	if st, out := post(t, h, "/api/budget/requests/B2", map[string]any{"approve": true}, asAgent("helper")...); st != http.StatusForbidden || out["code"] != "person_only" {
		t.Errorf("an agent's approval = %d %v", st, out)
	}
	if st, _ := post(t, h, "/api/budget/requests/B2", map[string]any{}); st != http.StatusBadRequest {
		t.Errorf("no answer given = %d", st)
	}
	if st, out := post(t, h, "/api/budget/requests/B2", map[string]any{"approve": false}); st != http.StatusOK {
		t.Fatalf("refuse = %d %v", st, out)
	}
	b := budgetNow(t, h)
	if b.Budget.Total != 100 || b.Budget.Next != 20 || b.Budget.Extensions != 0 || b.Requests[0].State != requestRefused {
		t.Errorf("after a refusal: %+v", b)
	}
	if st, out := post(t, h, "/api/budget/requests/B2", map[string]any{"approve": true}); st != http.StatusConflict {
		t.Errorf("approving a refused request = %d %v", st, out)
	}

	// Approved: one step, the backstops too, and nothing starts by itself.
	startSession(t, h, second)
	starts := s.limits.total
	if st, out := post(t, h, "/api/budget/requests/B3", map[string]any{"approve": true}); st != http.StatusOK {
		t.Fatalf("approve = %d %v", st, out)
	}
	b = budgetNow(t, h)
	if b.Budget.Total != 120 || b.Budget.Extended != 20 || b.Budget.Next != 4 || b.Budget.Extensions != 1 {
		t.Errorf("after an approval: %+v", b.Budget)
	}
	if c, tk, _ := budget(s); c != calls+600 || tk != tokens+40_000_000 || s.limits.total != starts {
		t.Errorf("backstops: %d calls and %d tokens, were %d and %d; starts %d, were %d", c, tk, calls, tokens, s.limits.total, starts)
	}
	if st, out := post(t, h, "/api/budget/requests/B3", map[string]any{"approve": true}); st != http.StatusConflict {
		t.Errorf("approving twice = %d %v", st, out)
	}
	if st, out := startSession(t, h, second); st != http.StatusAccepted {
		t.Fatalf("after the extension = %d %v", st, out)
	}

	// The next step is smaller, and says so when it is not enough.
	st, out = startSession(t, h, draft(mixedModels))
	if st != http.StatusTooManyRequests || out["next_extension_usd"] != 4.0 {
		t.Fatalf("third = %d %v", st, out)
	}
	b = budgetNow(t, h)
	if q := b.Requests[len(b.Requests)-1]; q.Covers || !strings.Contains(q.Text, "The next extension is $4.00, which does not cover it: $") {
		t.Errorf("request: %+v", q)
	}
	for _, line := range []string{"budget extension B1 requested by=\"person\" kind=board session=\"" + second + "\" needs_usd=48.72 extension_usd=20.00; budget: 100.00 dollars, 35.18 left",
		"budget extension B2 refused by=\"person\"", "budget extension B3 approved by=\"person\" kind=board", "budget: 120.00 dollars, 55.18 left"} {
		if !strings.Contains(audit.String(), line) {
			t.Errorf("audit lacks %q:\n%s", line, audit)
		}
	}
	// A restart starts from the setting again.
	again := NewWithOptions(s.path, Options{Write: true, Executable: fakeAF(t), SettingsPath: s.settings.path, Getenv: s.getenv})
	defer again.Close()
	if m := again.budget(context.Background()); m.Total != 100 || m.Next != 20 {
		t.Errorf("after a restart: %+v", m)
	}
}

// A request whose start has room again without an extension stops waiting.
func TestBudgetRequestLapses(t *testing.T) {
	_, h, w, _, draft := dollarServer(t)
	a, b := draft(mixedModels), draft(mixedModels)
	startSession(t, h, a)
	if st, _ := startSession(t, h, b); st != http.StatusTooManyRequests {
		t.Fatalf("second = %d", st)
	}
	addSessionRun(t, w, a, "R1", 1, 1000)
	if _, err := w.EndSession(context.Background(), a, "stopped", "test", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	if out := budgetNow(t, h); out.Requests[0].State != requestLapsed || out.Budget.Reserved != 0 {
		t.Errorf("%+v", out)
	}
	if st, _ := post(t, h, "/api/budget/requests/B1", map[string]any{"approve": true}); st != http.StatusConflict {
		t.Errorf("approving a lapsed request = %d", st)
	}
}

// An agent's refused start is recorded for the person, and tells the agent
// only that it was refused.
func TestAgentIsNotOfferedMore(t *testing.T) {
	_, h, _, _, draft := dollarServer(t, func(o *Options) { o.AgentMayStart = true })
	startSession(t, h, draft(mixedModels))
	st, out := startSession(t, h, draft(mixedModels), asAgent("helper")...)
	if st != http.StatusTooManyRequests || out["code"] != codeLimit {
		t.Fatalf("= %d %v", st, out)
	}
	js, _ := json.Marshal(out)
	for _, word := range []string{"budget", "extension", "extend", "request", "approve", "dollar", "usd", "$", "price"} {
		if strings.Contains(strings.ToLower(string(js)), word) {
			t.Errorf("the refusal says %q: %s", word, js)
		}
	}
	if b := budgetNow(t, h); len(b.Requests) != 1 || b.Requests[0].By != "agent helper" {
		t.Errorf("requests: %+v", b.Requests)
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
	if st, out := startSession(t, h, draft(mixedModels)); st != http.StatusTooManyRequests || out["request"] == nil {
		t.Fatalf("the person's second start = %d %v", st, out) // leaves a request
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
		{http.MethodGet, "/api/budget"}, {http.MethodGet, "/api/launch/changes"}, {http.MethodGet, "/api/board/waiting"},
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
	for _, target := range []string{"/api/launch/job", "/api/launch/options", "/api/session", "/api/endpoints"} {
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
	// Refusals: for money, for tokens and for calls.
	refused := func(what string) {
		t.Helper()
		st, body := ask(http.MethodPost, "/api/launch/run", run, asAgent("helper")...)
		if st != http.StatusTooManyRequests || ofMoney.MatchString(body) {
			t.Errorf("an agent's start with no %s left = %d %s", what, st, body)
		}
		if st, body = ask(http.MethodPost, "/api/launch/run", run); st != http.StatusTooManyRequests || !strings.Contains(body, "budget") {
			t.Errorf("the person's start with no %s left = %d %s", what, st, body)
		}
	}
	for what, left := range map[string]*int{"tokens": &s.limits.tokensLeft, "calls": &s.limits.callsLeft} {
		was := *left
		*left = 1
		refused(what)
		*left = was
	}
	s.limits.usdTaken += 100 * micro
	refused("money")
}

func waitJobIfAny(t *testing.T, h http.Handler) {
	t.Helper()
	var out jobOut
	if getJSON(t, h, "/api/launch/job", &out); out.Job != nil {
		waitJob(t, h, ended)
	}
}

// A settings file that cannot be read is no reason to spend the default.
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
	// 64.82 dollars do not fit in 60, but would in the default 100.
	if c := check(); c.code != codeBudget {
		t.Fatalf("with the file = %d %q %s", c.status, c.code, c.msg)
	}
	if err := os.WriteFile(s.settings.path, []byte(`{"budget_usd": 60,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if b := s.budget(context.Background()); b.Total > low || b.Left > low || b.Next > low/extensionShare {
		t.Errorf("a file that cannot be read makes the budget %+v", b)
	}
	if c := check(); c.status != http.StatusServiceUnavailable || !strings.Contains(c.msg, "settings file cannot be read") {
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
func TestAJobCannotExtendTheBudget(t *testing.T) {
	js := reflect.TypeFor[store.JobStore]()
	for i := range js.NumMethod() {
		if n := strings.ToLower(js.Method(i).Name); strings.Contains(n, "budget") || strings.Contains(n, "exten") {
			t.Errorf("jobs may call %s", js.Method(i).Name)
		}
	}
	w, err := store.Open(t.TempDir() + "/af.db")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	conn, _ := jobtest.Raw(t, w, jobstore.ChatScope("chat", ""), func(string, ...any) {})
	body := `{"id":1,"method":"ApproveExtension","args":["B1",true]}`
	conn.Write(append([]byte{0, 0, 0, byte(len(body))}, body...))
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if n <= 4 && err == nil {
		m, e := conn.Read(buf[n:])
		n, err = n+m, e
	}
	if err != nil || !strings.Contains(string(buf[:n]), "refused") && !strings.Contains(string(buf[:n]), "unknown") {
		t.Errorf("answer %q, %v", buf[:n], err)
	}
}

// Whatever a job records, by any method it has, the budget does not grow: a
// request that waits stays unanswered, and more is spent, never less.
func TestWhatAJobRecordsDoesNotAnswerABudgetRequest(t *testing.T) {
	_, h, w, _, draft := dollarServer(t)
	startSession(t, h, draft(mixedModels))
	if st, _ := startSession(t, h, draft(mixedModels)); st != http.StatusTooManyRequests {
		t.Fatalf("second = %d", st)
	}
	before := budgetNow(t, h)
	ctx := context.Background()
	c := jobtest.ConnectQuiet(t, w, jobstore.ChatScope("chat", ""))
	c.CreateRunWith(ctx, store.Run{ID: "C1", ConfigJSON: `{"budget_usd":1000}`, RunLinks: store.RunLinks{AgentRole: "chat"}}, store.Provenance{})
	c.MergeRunConfig(ctx, "C1", map[string]any{"budget_usd": 1000, "extensions": 5})
	n := -1_000_000_000
	c.RecordCall(ctx, store.Call{RunID: "C1", Step: 1, InputTokens: &n, OutputTokens: &n})
	for _, id := range []string{before.Requests[0].ID, before.Requests[0].Session} {
		c.AnswerDecision(ctx, id, before.Requests[0].ID, "approve", "", "person", store.Actor{Agent: "person"})
		c.AppendEvent(ctx, store.Event{SessionID: id, Type: "budget_extended", Agent: "person", DataJSON: `{"approve":true}`})
	}
	after := budgetNow(t, h)
	if after.Budget.Total != before.Budget.Total || after.Budget.Left > before.Budget.Left || after.Budget.Extensions != 0 || after.Requests[0].State != requestPending {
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

// A model with no price starts all the same when it fits, and says so in the
// answer, the refusal and the payloads.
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
	st, out = startSession(t, h, draft(func(c *board.Config) { c.Worker.Model = "odd" }))
	if st != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "It is "+note+"; a price is set in Settings, in setup mode") {
		t.Errorf("refused = %d %v", st, out)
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
	if m := s.budget(context.Background()); m.Base != 25.5 || m.Next != 5.1 {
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
