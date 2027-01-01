package serve

// A draft run from the page (af board run ID --detach): its sandbox, the
// calls and tokens it holds, and what is refused before it starts.

import (
	"context"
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

func TestStartsRunners(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want bool
	}{
		{[]string{"chat", "-message=x"}, true},
		{[]string{"board", "run", "S1", "-db=x", "-detach"}, true},
		{[]string{"board", "run", "S1", "--detach"}, true},
		{[]string{"board", "run", "S1"}, false},
		{[]string{"board", "settings", "S1", "-detach"}, false},
		{[]string{"run", "-detach"}, false},
		{nil, false},
	} {
		if got := startsRunners(c.argv); got != c.want {
			t.Errorf("startsRunners(%q) = %v, want %v", c.argv, got, c.want)
		}
	}
}

// A draft run reads only the folder the server names (LaunchSpec.Root),
// not the corpus, and gets its own runner-log folder as a chat does.
func TestJobJailWrapDraftRun(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.Mkdir(data, 0o700)
	j, err := ContainerJobJail(filepath.Join(data, "af.db"), filepath.Join(dir, "corpus"))
	if err != nil {
		t.Fatal(err)
	}
	j.TmpRoot = filepath.Join(dir, "jobs")
	exe := filepath.Join(dir, "af")
	root := filepath.Join(dir, "corpus", "repo")
	argv, env, tmp, err := j.wrapIn(exe, []string{"board", "run", "S1", "-db=" + j.DB, "-detach"}, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(tmp)
	line := strings.Join(argv, " ") + " "
	logs := filepath.Join(data, "logs", filepath.Base(tmp))
	for _, want := range []string{"--read " + root + " ", "--files " + logs + " ", "-- " + exe + " board run S1"} {
		if !strings.Contains(line, want) {
			t.Errorf("argv lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "--read "+filepath.Join(dir, "corpus")+" ") {
		t.Errorf("a draft run reads the whole corpus:\n%s", line)
	}
	if !slices.Contains(env, board.LogDirEnv+"="+logs) {
		t.Errorf("env lacks the log folder: %v", env)
	}
	if _, _, tmp, err := j.wrapIn(exe, []string{"board", "run", "S1", "-detach"}, nil, "corpus/repo"); err == nil || tmp != "" {
		t.Errorf("a relative folder: %v %q", err, tmp)
	}
	// A -root= argument still wins over the setting.
	argv, _, tmp, err = j.wrapIn(exe, []string{"run", "-root=" + root}, nil, filepath.Join(dir, "corpus", "other"))
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(tmp)
	if line := strings.Join(argv, " ") + " "; !strings.Contains(line, "--read "+root+" ") || strings.Contains(line, "other") ||
		strings.Contains(line, "--files ") {
		t.Errorf("run with -root:\n%s", line)
	}
}

func TestBoardReservation(t *testing.T) {
	spec := LaunchSpec{Subcommand: "board", Args: []string{"run", "S1", "-detach"}, Session: "S1",
		Shares: []Share{{Calls: 10, Kinds: []Use{{Input: 30000}}}, {Calls: 40, Kinds: []Use{{Input: 5000}, {Input: 20000}}}}}
	if got := amountOf(sharesOf(spec, nil)); got != (amount{calls: 50, tokens: 10*30000 + 40*20000}) || reserveFor(spec) != 50 {
		t.Errorf("reserved %+v, want the session's own", got)
	}
	spec.Shares = nil
	most := ceilSessionCalls + ceilPlannerCalls + ceilClosingCalls
	if got := amountOf(sharesOf(spec, nil)); got != (amount{calls: most, tokens: most * ceilTokens}) {
		t.Errorf("without the session's limits: %+v", got)
	}
}

// What a session reserves is what its settings let it spend: each role's
// calls at its own window, set or known, else the server's ceiling.
func TestSessionShares(t *testing.T) {
	facts := board.FactsTable{"": {"": {ContextWindow: 32768}, "big": {ContextWindow: 1_000_000}}}
	for _, x := range []struct {
		name   string
		edit   func(*board.Config)
		facts  board.FactsTable
		calls  int
		tokens int
	}{
		{"defaults, windows unknown", nil, nil, 366, 366 * ceilTokens},
		{"defaults, windows known", nil, facts, 366, 366 * 32768},
		{"a window over the ceiling", func(c *board.Config) { c.Planner.Model = "big" }, facts, 366, 66*ceilTokens + 300*32768},
		{"windows set", func(c *board.Config) {
			c.Planner.Window, c.Worker.Window, c.Reviewer.Window = 100_000, 8000, 16_000
			c.GoalDecider = board.DeciderReviewer
		}, facts, 366, 66*100_000 + 300*16_000},
		{"windows set, no reviewer", func(c *board.Config) { c.Planner.Window, c.Worker.Window, c.Reviewer.Window = 100_000, 8000, 16_000 }, facts, 366, 66*100_000 + 300*8000},
		{"one work window unknown", func(c *board.Config) {
			c.Planner.Window, c.Worker.Window = 1000, 8000
			c.GoalDecider = board.DeciderReviewer
		}, nil, 366, 66*1000 + 300*ceilTokens},
		{"few wakes", func(c *board.Config) { c.Limits.MaxPlannerWakes, c.Planner.MaxTurns = 2, 3; c.Limits.SetClosing(0) }, facts, 306, 306 * 32768},
	} {
		c := board.Defaults()
		if x.edit != nil {
			x.edit(&c)
		}
		got := amountOf(sessionShares(c, x.facts, ceilTokens))
		if got != (amount{calls: x.calls, tokens: x.tokens}) || got.calls != board.SessionCallLimit(c) {
			t.Errorf("%s: %+v, want %d calls and %d tokens", x.name, got, x.calls, x.tokens)
		}
	}
}

// The reservation holds for every setting the server lets a session have,
// and two default sessions fit together when their windows are known.
func TestSessionsFit(t *testing.T) {
	s, h, path, audit := limitServer(t)
	root := corpusRoot(t, s)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	known := func(c *board.Config) { c.Planner.Window, c.Worker.Window, c.Reviewer.Window = 32768, 32768, 32768 }
	run := func(edit func(*board.Config)) (int, map[string]any) {
		d := newDraft(t, w, root, edit)
		st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil)
		if st == http.StatusAccepted {
			waitJob(t, h, ended)
		}
		return st, out
	}
	for i := range 2 {
		if st, out := run(known); st != http.StatusAccepted {
			t.Fatalf("session %d = %d %v", i+1, st, out)
		}
	}
	if c, tk, holds := budget(s); holds != 2 || c != callBudget-2*366 || tk != tokenBudget-2*366*32768 {
		t.Errorf("two sessions hold: %d calls and %d tokens left, %d holds (%s)", c, tk, holds, audit)
	}
	if st, out := run(func(c *board.Config) { c.Limits.MaxPlannerWakes = ceilPlannerWakes + 1 }); st != http.StatusBadRequest || out["field"] != "limits.max_planner_wakes" {
		t.Errorf("wakes over the ceiling = %d %v", st, out)
	}
	if st, out := run(func(c *board.Config) { c.Limits.MaxPlannerCalls = ceilPlannerCalls + 1 }); st != http.StatusBadRequest || out["field"] != "limits.max_planner_calls" {
		t.Errorf("planner calls over the ceiling = %d %v", st, out)
	}
}

func newDraft(t *testing.T, w *store.DB, root string, edit func(*board.Config)) store.Session {
	t.Helper()
	cfg := settingsBase()
	cfg.Root = root
	if edit != nil {
		edit(&cfg)
	}
	d, err := board.CreateDraft(context.Background(), w, "count the errors", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A draft run holds the calls and tokens its own limits allow for that
// session until it ends, and the runner reads only its folder.
func TestDraftRunHoldsItsOwnLimits(t *testing.T) {
	s, h, path, audit := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	draft := newDraft(t, w, root, func(c *board.Config) {
		c.Limits.MaxModelCalls = 28
		c.Limits.MaxPlannerWakes, c.Planner.MaxTurns = 2, 3 // held too: 6
		c.Limits.SetClosing(6)                              // and these: 40 in all
		c.Planner.Window, c.Worker.Window, c.Reviewer.Window = 20000, 20000, 10000
	})
	calls0, tokens0 := s.limits.callsLeft, s.limits.tokensLeft
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run = %d %v", st, out)
	}
	if j := waitJob(t, h, ended); j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("run job %+v", j)
	}
	if !strings.Contains(audit.String(), "kind=board") || !strings.Contains(audit.String(), "root=\""+root+"\"") ||
		!strings.Contains(audit.String(), "reserved_calls=40 reserved_tokens=800000") {
		t.Errorf("audit: %s", audit)
	}
	s.limits.mu.Lock()
	s.settleLocked(ctx)
	held := append([]sessionHold(nil), s.limits.held...)
	calls, tokens := s.limits.callsLeft, s.limits.tokensLeft
	s.limits.mu.Unlock()
	if len(held) != 1 || held[0].calls != 40 || held[0].tokens != 40*20000 || held[0].session != draft.ID {
		t.Fatalf("held %+v", held)
	}
	if calls != calls0-40 || tokens != tokens0-40*20000 {
		t.Fatalf("left %d calls %d tokens, want %d %d", calls, tokens, calls0-40, tokens0-40*20000)
	}
	// Ended after one call: the rest comes back.
	addSessionRun(t, w, draft.ID, "R1", 1, 1000)
	if _, err := w.EndSession(ctx, draft.ID, "stopped", "test", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	s.limits.mu.Lock()
	s.settleLocked(ctx)
	n, calls, tokens := len(s.limits.held), s.limits.callsLeft, s.limits.tokensLeft
	s.limits.mu.Unlock()
	if n != 0 || calls != calls0-1 || tokens != tokens0-1000 {
		t.Fatalf("after the end: %d holds, %d calls, %d tokens", n, calls, tokens)
	}
}

// Refused before anything starts: a model-call limit above the server's
// ceiling (at save and at run), and an endpoint not in effect.
func TestDraftRunRefusals(t *testing.T) {
	s, h, path, audit := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fakeBoardCommands(t, w)
	for _, c := range []struct {
		name, field string
		edit        func(*board.Config)
	}{
		{"closing calls above the ceiling", "limits.closing_calls", func(c *board.Config) { c.Limits.SetClosing(ceilClosingCalls + 1) }},
		{"calls above the ceiling", "limits.max_model_calls", func(c *board.Config) { c.Limits.MaxModelCalls = ceilSessionCalls + 1 }},
		{"endpoint not in effect", "endpoint", func(c *board.Config) { c.Endpoint = "gone" }},
	} {
		d := newDraft(t, w, root, c.edit)
		st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil)
		if st != http.StatusBadRequest || out["field"] != c.field {
			t.Errorf("%s: run = %d %v", c.name, st, out)
		}
		if x, _ := w.GetSession(ctx, d.ID); !x.Draft {
			t.Errorf("%s: the refused draft was run", c.name)
		}
	}
	d := newDraft(t, w, root, nil)
	rec := send(h, http.MethodPut, "/api/board/sessions/"+d.ID+"/settings", `{"settings":{"limits.max_model_calls":`+
		strconv.Itoa(ceilSessionCalls+1)+`}}`, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "limits.max_model_calls") {
		t.Errorf("save above the ceiling = %d %s", rec.Code, rec.Body)
	}
	if _, ok := s.launcher.Current(); ok || audit.Len() != 0 || s.limits.total != 0 {
		t.Errorf("a refusal started something: %s", audit)
	}
	// An in-page agent needs --agent-may-start (TestDraftRoutes); with it,
	// the run goes ahead.
	sa, ha, patha, _ := limitServer(t, func(o *Options) { o.AgentMayStart = true })
	wa, err := store.Open(patha)
	if err != nil {
		t.Fatal(err)
	}
	defer wa.Close()
	da := newDraft(t, wa, corpusRoot(t, sa), nil)
	if st, out := post(t, ha, "/api/board/sessions/"+da.ID+"/run", nil, asAgent("helper")...); st != http.StatusAccepted {
		t.Errorf("agent run with the flag = %d %v", st, out)
	}
	waitJob(t, ha, ended)
}

// Settlement: neither a draft run whose job never marked the draft run nor a
// chat that created a draft leaves a hold, and with no call recorded both get
// all of it back.
func TestDraftSettlement(t *testing.T) {
	s, _, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := newDraft(t, w, root, nil)
	for _, c := range []struct {
		name    string
		session string
	}{{"draft run that never ran the draft", d.ID}, {"chat that created a draft", ""}} {
		s.limits.mu.Lock()
		calls0 := s.limits.callsLeft
		s.limits.callsLeft -= 50
		s.limits.pending = &reservation{jobID: "x", started: time.Now().Add(-time.Minute), amount: amount{calls: 50}, session: c.session}
		s.settleLocked(ctx)
		n, calls := len(s.limits.held), s.limits.callsLeft
		s.limits.held = nil
		s.limits.callsLeft = calls0
		s.limits.mu.Unlock()
		if n != 0 || calls != calls0 {
			t.Errorf("%s: %d holds, %d calls left, want 0 and %d", c.name, n, calls, calls0)
		}
	}
}
