package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
)

// limitServer is a configured write server whose audit lines go to buf.
func limitServer(t *testing.T, opts ...func(*Options)) (*Server, http.Handler, string, *bytes.Buffer) {
	t.Helper()
	s, h, path := newWriteServer(t, opts...)
	configure(t, h)
	var buf bytes.Buffer
	s.auditOut = &buf
	return s, h, path, &buf
}

func asAgent(name string) []reqOpt {
	return []reqOpt{withHeader(ActorHeader, "agent"), withHeader(AgentHeader, name)}
}

func post(t *testing.T, h http.Handler, target string, body any, opts ...reqOpt) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	opts = append([]reqOpt{withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json")}, opts...)
	rec := send(h, http.MethodPost, target, string(b), opts...)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestAgentStartsNeedTheFlag(t *testing.T) {
	s, h, _, audit := limitServer(t)
	root := corpusRoot(t, s)
	run := map[string]any{"root": root, "task": "count", "policy": "none"}
	for _, target := range []string{"/api/launch/run", "/api/launch/preview/run"} {
		st, out := post(t, h, target, run, asAgent("helper")...)
		if st != http.StatusForbidden || out["code"] != "locked" || out["flag"] != AgentMayStartFlag || !strings.Contains(out["error"].(string), AgentMayStartFlag) {
			t.Errorf("%s as an agent without the flag = %d %v", target, st, out)
		}
	}
	if st, out := post(t, h, "/api/launch/fork", map[string]any{"from": "run1", "at": 1}, asAgent("helper")...); st != http.StatusForbidden || out["code"] != "locked" {
		t.Errorf("fork as an agent without the flag = %d %v", st, out)
	}
	if audit.Len() != 0 {
		t.Errorf("a refused start was audited: %s", audit)
	}
	// Stop is never gated: with nothing running it says so, not "locked".
	if st, out := post(t, h, "/api/launch/stop", map[string]any{}, asAgent("helper")...); st != http.StatusConflict {
		t.Errorf("stop as an agent = %d %v", st, out)
	}
	// The session reports the flag read-only, and the page (no actor
	// header) can still start.
	if sessionOf(t, h).AgentMayStart {
		t.Error("session reports agent_may_start without the flag")
	}
	if st, out := post(t, h, "/api/launch/run", run); st != http.StatusAccepted {
		t.Fatalf("page start = %d %v", st, out)
	}
	if j := waitJob(t, h, ended); j.Args[len(j.Args)-1] != "-started-by=viewer" {
		t.Errorf("page job args lack the label: %v", j.Args)
	}

	// With the flag, an agent may start, and the audit names it.
	s2, h2, _, audit2 := limitServer(t, func(o *Options) { o.AgentMayStart = true })
	root2 := corpusRoot(t, s2)
	if !sessionOf(t, h2).AgentMayStart {
		t.Error("session does not report agent_may_start")
	}
	st, out := post(t, h2, "/api/launch/run", map[string]any{"root": root2, "task": "count", "policy": "summarise"},
		asAgent("helper\x1b[31m\nrm -rf ~ \"x\"")...)
	if st != http.StatusAccepted {
		t.Fatalf("agent start with the flag = %d %v", st, out)
	}
	if j := waitJob(t, h2, ended); !strings.Contains(strings.Join(j.Args, " "), "-started-by=viewer:agent:helper31mrm-rfx") {
		t.Errorf("agent job args lack the label: %v", j.Args)
	}
	line := audit2.String()
	for _, want := range []string{"started_by=\"viewer:agent:helper31mrm-rfx\" kind=run", "root=\"" + root2 + "\"",
		"endpoint=\"http://127.0.0.1:9\"", "policy=\"summarise\"", "reserved_calls=132",
		fmt.Sprintf("; left: %d starts this hour, %d in all, %d model calls", maxStartsPerHour-1, maxStartsTotal-1, callBudget-132)} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line lacks %q:\n%s", want, line)
		}
	}
	if strings.Count(line, "\n") != 1 || strings.Contains(line, "\x1b") || strings.Contains(line, testKey) {
		t.Errorf("audit line is not one clean line without the key: %q", line)
	}
	// The flag is a process flag only: without write mode it is off, the
	// settings route has no field for it, and the settings file cannot
	// turn it on.
	if NewWithOptions("x.db", Options{AgentMayStart: true}).AgentMayStart() {
		t.Error("AgentMayStart without write mode")
	}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"agent_may_start": true}); rec.Code != http.StatusBadRequest {
		t.Errorf("settings PUT agent_may_start = %d", rec.Code)
	}
	os.WriteFile(s.settings.path, []byte(`{"base_url":"http://127.0.0.1:9/v1","agent_may_start":true}`), 0o600)
	if sessionOf(t, h).AgentMayStart {
		t.Error("the settings file turned agent starts on")
	}
	// (The settings file refuses the unknown key outright.)
	if st, _ := post(t, h, "/api/launch/preview/run", run, asAgent("helper")...); st == http.StatusOK {
		t.Errorf("agent preview after the settings file said yes = %d", st)
	}
}

func TestPreviewStartsNothing(t *testing.T) {
	s, h, _, audit := limitServer(t)
	root := corpusRoot(t, s)
	st, out := post(t, h, "/api/launch/preview/run", map[string]any{"root": root, "task": "count", "max_turns": 500, "max_duration": "3h", "policy": "curate"})
	if st != http.StatusOK || out["preview"] != true || out["may_start"] != true {
		t.Fatalf("preview = %d %v", st, out)
	}
	cl, _ := out["clamped"].(map[string]any)
	if cl["max_turns"] != "60" || cl["max_duration"] != "30m0s" || out["reserve_calls"] != float64((60+normaResumes)*2) {
		t.Errorf("preview clamps = %v reserve %v", cl, out["reserve_calls"])
	}
	args := strings.Join(toStrings(out["args"]), " ")
	if !strings.Contains(args, "-max-turns=60") || !strings.Contains(args, "-max-duration=30m0s") {
		t.Errorf("preview args = %s", args)
	}
	if _, ok := s.launcher.Current(); ok || audit.Len() != 0 || s.limits.total != 0 || s.limits.callsLeft != callBudget {
		t.Errorf("preview started something: audit %q total %d calls %d", audit, s.limits.total, s.limits.callsLeft)
	}
	// Bad input is refused by preview as by start.
	if st, _ := post(t, h, "/api/launch/preview/run", map[string]any{"root": root, "task": ""}); st != http.StatusBadRequest {
		t.Errorf("preview of an empty task = %d", st)
	}
	if st, _ := post(t, h, "/api/launch/preview/run", map[string]any{"root": "/etc", "task": "x"}); st != http.StatusForbidden {
		t.Errorf("preview outside the roots = %d", st)
	}
	// Values under the ceilings are kept: clamped down, never up.
	_, out = post(t, h, "/api/launch/preview/run", map[string]any{"root": root, "task": "count", "max_turns": 5, "max_duration": "2m"})
	if out["clamped"] != nil || !strings.Contains(strings.Join(toStrings(out["args"]), " "), "-max-turns=5 -max-duration=2m0s") {
		t.Errorf("small values changed: %v", out)
	}
	// A fork: runs clamped; in forward mode the parent's turn limit (3,
	// under the ceiling) and its duration (none recorded: af fork's 15m)
	// are left alone; a turn limit over the ceiling is lowered.
	_, out = post(t, h, "/api/launch/preview/fork", map[string]any{"from": "run1", "at": 1, "max_runs": 150, "mode": "forward", "root": root, "policies": []string{"none"}})
	cl, _ = out["clamped"].(map[string]any)
	if cl["max_runs"] != "24" || cl["max_turns"] != nil || cl["max_duration"] != nil {
		t.Errorf("fork clamps = %v (%v)", cl, out)
	}
	_, out = post(t, h, "/api/launch/preview/fork", map[string]any{"from": "run1", "at": 1, "max_turns": 400, "max_duration": "2h", "mode": "forward", "root": root, "policies": []string{"none"}})
	cl, _ = out["clamped"].(map[string]any)
	if cl["max_runs"] != nil || cl["max_turns"] != "60" || cl["max_duration"] != "30m0s" || out["reserve_calls"] != float64(defaultForkMaxRuns*(60+normaResumes)) {
		t.Errorf("fork clamps = %v reserve %v (%v)", cl, out["reserve_calls"], out)
	}
	if st, _ := post(t, h, "/api/launch/preview/fork", map[string]any{"from": "nope", "at": 1}); st != http.StatusNotFound {
		t.Errorf("preview of a fork from a missing run = %d", st)
	}
	// A dry run reserves nothing.
	_, out = post(t, h, "/api/launch/preview/fork", map[string]any{"from": "run1", "at": 1, "dry_run": true})
	if out["reserve_calls"] != float64(0) {
		t.Errorf("dry run reserve = %v", out["reserve_calls"])
	}
	// Setup mode: no clamps.
	ss, hs, _, _ := limitServer(t, func(o *Options) { o.Setup = true })
	_, out = post(t, hs, "/api/launch/preview/run", map[string]any{"root": corpusRoot(t, ss), "task": "count", "max_turns": 500})
	if out["clamped"] != nil || !strings.Contains(strings.Join(toStrings(out["args"]), " "), "-max-turns=500") {
		t.Errorf("setup mode clamped: %v", out)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestStartLimits(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	now := time.Now()
	s.now = func() time.Time { return now }
	run := map[string]any{"root": root, "task": "count", "policy": "none", "max_turns": 10}

	// The call budget only advises: a start that may need more goes ahead.
	s.limits.callsLeft = 12
	st, out := post(t, h, "/api/launch/preview/run", run)
	if a := adviceOf(t, out); st != http.StatusOK || out["may_start"] != true || !a.Over || a.CallsLeft != 12 || a.CallsOver != 1 || !strings.Contains(a.Text, "up to 13 model calls, 1 more than") {
		t.Errorf("preview over the call budget = %d %v", st, out)
	}
	s.limits.callsLeft = callBudget

	// Starts per hour, then in total.
	s.limits.starts = make([]time.Time, maxStartsPerHour)
	for i := range s.limits.starts {
		s.limits.starts[i] = now.Add(-time.Minute)
	}
	st, out = post(t, h, "/api/launch/run", run)
	lim, _ := out["limits"].(map[string]any)
	if st != http.StatusTooManyRequests || out["code"] != codeLimit || out["advisory"] != nil || lim["starts_this_hour_left"] != float64(0) || !strings.Contains(out["error"].(string), "last hour") {
		t.Errorf("hourly cap = %d %v", st, out)
	}
	now = now.Add(time.Hour) // the hour rolls over
	s.limits.total = maxStartsTotal
	st, out = post(t, h, "/api/launch/run", run)
	if st != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "until af serve is restarted") {
		t.Errorf("total cap = %d %v", st, out)
	}
	s.limits.total = 0

	// Running board sessions across the database.
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.now = time.Now
	for _, id := range []string{"R1", "R2", "R3"} {
		if err := w.CreateSession(ctx, store.Session{ID: id, Goal: "g", StartedAt: time.Now().UTC()}, store.Actor{Agent: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	st, out = post(t, h, "/api/launch/run", run)
	if st != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "3 board sessions") {
		t.Errorf("running sessions cap = %d %v", st, out)
	}
	if _, err := w.EndSession(ctx, "R3", "cancelled", "", store.Actor{Agent: "t"}); err != nil {
		t.Fatal(err)
	}
	w.Close()

	// Under every limit it starts; a refusal never spent anything.
	if s.limits.total != 0 || s.limits.callsLeft != callBudget {
		t.Fatalf("refusals spent: total %d calls %d", s.limits.total, s.limits.callsLeft)
	}
	if st, out = post(t, h, "/api/launch/run", run); st != http.StatusAccepted {
		t.Fatalf("start = %d %v", st, out)
	}
	if s.limits.total != 1 || s.limits.callsLeft != callBudget-13 {
		t.Errorf("after a start: total %d calls %d", s.limits.total, s.limits.callsLeft)
	}
	waitJob(t, h, ended)
	// Settled once the job has ended: the fake run recorded one call, so
	// the rest of the reservation comes back. changes reports it.
	var ch changesJSON
	getJSON(t, h, "/api/launch/changes", &ch)
	if ch.Limits.CallsLeft != callBudget-1 || len(ch.Starts) != 1 || ch.Starts[0].StartedBy != "viewer" || ch.Starts[0].Reserved != 13 || ch.Job == nil {
		t.Errorf("changes = %+v", ch)
	}
	if ch.Limits.StartsLeft != maxStartsTotal-1 || ch.Limits.CeilTurns != ceilTurns {
		t.Errorf("limits = %+v", ch.Limits)
	}
	// Past the call budget it starts all the same.
	s.limits.callsLeft = 12
	if st, out = post(t, h, "/api/launch/run", run); st != http.StatusAccepted || adviceOf(t, out).CallsOver != 1 {
		t.Errorf("over the call budget = %d %v", st, out)
	}
	waitJob(t, h, ended)
}

// TestSettleCharges: the settled amount is what the database recorded for
// runs started while the job ran, and never more than was reserved: the
// records are the job's own.
func TestSettleCharges(t *testing.T) {
	s, _, path, _ := limitServer(t)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	started := time.Now().UTC().Add(-time.Minute)
	ctx := context.Background()
	if err := w.CreateRun(ctx, store.Run{ID: "spent", StartedAt: started.Add(time.Second), Task: "t", Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 12; step++ {
		if err := w.RecordCall(ctx, store.Call{RunID: "spent", Step: step, StartedAt: started}); err != nil {
			t.Fatal(err)
		}
	}
	s.limits.mu.Lock()
	s.limits.callsLeft = 100
	s.limits.pending = &reservation{jobID: "none-such", started: started, amount: amount{calls: 20}}
	s.settleLocked(ctx)
	left := s.limits.callsLeft
	s.limits.callsLeft = 100
	s.limits.pending = &reservation{jobID: "none-such", started: started, amount: amount{calls: 5}}
	s.settleLocked(ctx)
	over := s.limits.callsLeft
	s.limits.mu.Unlock()
	if left != 100+20-12 || over != 100 {
		t.Errorf("calls left = %d and %d, want %d and 100", left, over, 100+20-12)
	}
}

func TestReserveFor(t *testing.T) {
	for _, c := range []struct {
		spec LaunchSpec
		want int
	}{
		{LaunchSpec{Subcommand: "run", Args: []string{"-max-turns=7", "-policy=none"}}, 10},
		{LaunchSpec{Subcommand: "run", Args: []string{"-max-turns=7", "-policy=summarise"}}, 10 * 4},
		{LaunchSpec{Subcommand: "run", Args: []string{"-max-turns=7", "-policy=summarise", "-summarise-max-calls=1"}}, 10 * 2},
		{LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=5", "-mode=step", "-policy=none,mask"}}, 5 * 4},
		{LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=5", "-mode=step", "-policy=none", "-control"}}, 5 * 4 * 4},
		{LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=5", "-mode=step"}}, 5 * 4 * 4},
		{LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=5", "-mode=forward", "-max-turns=3", "-policy=curate"}}, 5 * 6 * 2},
		{LaunchSpec{Subcommand: "fork", Args: []string{"-max-runs=5", "-dry-run"}}, 0},
		{LaunchSpec{Subcommand: "chat"}, ceilChatTurns + normaResumes},
		{LaunchSpec{Subcommand: "chat", Args: []string{"-chat-max-turns=5", "-max-model-calls=40", "-max-goals-per-turn=1"}}, 5 + normaResumes},
		{LaunchSpec{Subcommand: "chat", Args: []string{"-chat-max-turns=500", "-max-model-calls=9999"}}, ceilChatTurns + normaResumes},
	} {
		if got := reserveFor(c.spec); got != c.want {
			t.Errorf("reserveFor(%v) = %d, want %d", c.spec, got, c.want)
		}
	}
	if got := endpointOf(LaunchSpec{Env: []string{envBaseURL + "=https://user:pw@h.example:8443/v1?k=1"}}); got != "https://h.example:8443" {
		t.Errorf("endpointOf = %q", got)
	}
	_ = filepath.Join
}

// TestStaleSessionsNotCounted: a session without an event for sessionStale
// is not counted as running (its runner is most likely gone), so a crashed
// session cannot block starts forever.
func TestStaleSessionsNotCounted(t *testing.T) {
	s, _, path, _ := limitServer(t)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := w.CreateSession(ctx, store.Session{ID: "R1", Goal: "g", StartedAt: time.Now().UTC()}, store.Actor{Agent: "t"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if n, err := s.runningSessions(ctx); err != nil || n != 1 {
		t.Fatalf("running = %d %v", n, err)
	}
	s.now = func() time.Time { return time.Now().Add(sessionStale + time.Minute) }
	if n, _ := s.runningSessions(ctx); n != 0 {
		t.Errorf("stale session counted: %d", n)
	}
}

// TestStartedByMatchesAf checks that af run, fork and chat take
// --started-by, and that every label the launcher builds is inside af's
// rules (at most 80 characters of letters, digits, space and . _ : -).
func TestStartedByMatchesAf(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "cmd", "af", "startedby.go"))
	if err != nil {
		t.Skipf("cmd/af/startedby.go not readable: %v", err)
	}
	if !strings.Contains(string(src), `fs.String("started-by"`) {
		t.Error("cmd/af/startedby.go no longer declares -started-by")
	}
	for _, cmd := range []string{"run", "fork", "chat"} {
		b, err := os.ReadFile(filepath.Join("..", "cmd", "af", cmd+".go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "addStartedByFlag(fs)") {
			t.Errorf("af %s has no -started-by flag", cmd)
		}
	}
	rule := regexp.MustCompile(`^[A-Za-z0-9 ._:-]{1,80}$`)
	cases := map[string]string{
		"":                           "viewer:agent:unnamed",
		"Claude in Chrome":           "viewer:agent:ClaudeinChrome",
		"a/b\\c;$(x)`y`\u00e9\u202e": "viewer:agent:abcxy",
		strings.Repeat("n", 100):     "viewer:agent:" + strings.Repeat("n", maxAgentName),
		"ok.name_1-2":                "viewer:agent:ok.name_1-2",
	}
	for in, want := range cases {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set(ActorHeader, "agent")
		r.Header.Set(AgentHeader, in)
		got := startedByOf(actorOf(r))
		if got != want || !rule.MatchString(got) {
			t.Errorf("label for %q = %q, want %q", in, got, want)
		}
	}
	page := httptest.NewRequest(http.MethodPost, "/", nil)
	page.Header.Set(AgentHeader, "someone")
	if got := startedByOf(actorOf(page)); got != "viewer" {
		t.Errorf("page label = %q", got)
	}
	// The server's label replaces any other.
	got := withStartedBy([]string{"-db=x", "-started-by=forged", "--started-by=f2", "-task=t"}, "viewer")
	if strings.Join(got, " ") != "-db=x -task=t -started-by=viewer" {
		t.Errorf("withStartedBy = %v", got)
	}
}

// TestStartedByArgvAllKinds: for run, fork and chat the label reaches the
// job's argv as one fixed argument at the end, from the page and from an
// agent, and a hostile agent name cannot add or change an argument.
func TestStartedByArgvAllKinds(t *testing.T) {
	s, h, path, _ := limitServer(t, func(o *Options) { o.AgentMayStart = true })
	seedForks(t, path)
	seedBoard(t, path)
	root := corpusRoot(t, s)
	hostile := "x -root=/etc\n--model=evil\x00 -started-by=me;$(id) \u202e"
	const hostileLabel = "-started-by=viewer:agent:x-rootetc--modelevil-started-bymeid"
	kinds := []struct {
		kind, path string
		body       map[string]any
	}{
		{"run", "/api/launch/run", map[string]any{"root": root, "task": "count", "policy": "none"}},
		{"fork", "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "policies": []string{"none"}}},
		{"chat", "/api/chat/send", map[string]any{"message": "hi", "root": root}},
	}
	for _, k := range kinds {
		var argv [2][]string
		for i, opts := range [][]reqOpt{nil, asAgent(hostile)} {
			st, out := post(t, h, k.path, k.body, opts...)
			if st != http.StatusAccepted {
				t.Fatalf("%s start %d = %d %v", k.kind, i, st, out)
			}
			j := waitJob(t, h, ended)
			argv[i] = j.Args
			var labels []string
			for _, a := range j.Args {
				if strings.Contains(a, "started-by") {
					labels = append(labels, a)
				}
			}
			want := "-started-by=viewer"
			if i == 1 {
				want = hostileLabel
			}
			if len(labels) != 1 || j.Args[len(j.Args)-1] != want {
				t.Errorf("%s: started-by args %q in %q, want one %q at the end", k.kind, labels, j.Args, want)
			}
		}
		// The agent's job differs from the page's only in the label.
		if len(argv[0]) != len(argv[1]) || strings.Join(argv[0][:len(argv[0])-1], "\x00") != strings.Join(argv[1][:len(argv[1])-1], "\x00") {
			t.Errorf("%s: the agent name changed the argv:\npage  %q\nagent %q", k.kind, argv[0], argv[1])
		}
	}
}

// TestChatCaps: a chat send carries af chat's caps as fixed arguments at
// the ceilings, says so in the response, and reserves exactly their bound.
func TestChatCaps(t *testing.T) {
	s, h, path, _ := limitServer(t)
	seedBoard(t, path)
	root := corpusRoot(t, s)
	before := s.limits.callsLeft
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hi", "root": root})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("chat send = %d %s", rec.Code, rec.Body.String())
	}
	var job jobOut
	json.Unmarshal(rec.Body.Bytes(), &job)
	bound := ceilChatTurns + normaResumes // the chat's own calls: a draft reserves for itself when it is run
	s.limits.mu.Lock()
	reserved := before - s.limits.callsLeft
	if s.limits.pending != nil {
		reserved = s.limits.pending.calls
	}
	s.limits.mu.Unlock()
	if reserved != bound {
		t.Errorf("chat reserved %d, want %d", reserved, bound)
	}
	wantSet := map[string]string{"chat-max-turns": "20", "max-model-calls": "300", "max-goals-per-turn": "1",
		"chat-timeout": "15m0s", "max-wall-time": "30m0s"}
	if fmt.Sprint(job.Set) != fmt.Sprint(wantSet) {
		t.Errorf("set = %v", job.Set)
	}
	args := strings.Join(job.Job.Args, " ")
	for _, a := range []string{"-chat-max-turns=20", "-max-model-calls=300", "-max-goals-per-turn=1", "-chat-timeout=15m0s", "-max-wall-time=30m0s"} {
		if strings.Count(args, a) != 1 {
			t.Errorf("chat args lack one %s: %s", a, args)
		}
	}
	waitJob(t, h, ended)
	// Asked-for values inside the ceilings are kept; above them, or bare
	// flags, become the ceiling; each flag appears once.
	got, set := chatCaps([]string{"-m=x", "-chat-max-turns=5", "--max-model-calls=9999", "-max-goals-per-turn", "-max-model-calls=40",
		"-chat-timeout=2m", "-max-wall-time=5h"})
	if strings.Join(got, " ") != "-m=x -chat-max-turns=5 -max-model-calls=40 -max-goals-per-turn=1 -chat-timeout=2m0s -max-wall-time=30m0s" || set["chat-max-turns"] != "5" {
		t.Errorf("chatCaps = %v %v", got, set)
	}
	if n := reserveFor(LaunchSpec{Subcommand: "chat", Args: got}); n != 5+normaResumes {
		t.Errorf("reserved %d", n)
	}
}

// TestStartedByReadBack: af.write.changes and the run detail read the
// label back from the database, for runs and board sessions.
func TestStartedByReadBack(t *testing.T) {
	_, h, path, _ := limitServer(t)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i, by := range []string{"", "viewer", "viewer:agent:helper"} {
		cfg := `{}`
		if by != "" {
			cfg = `{"started_by":"` + by + `"}`
		}
		if err := w.CreateRun(ctx, store.Run{ID: fmt.Sprintf("sb%d", i), StartedAt: at.Add(time.Duration(i) * time.Minute), Task: "t", Model: "m",
			Policy: "none", TokenCounter: "est", ConfigJSON: cfg}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.CreateSession(ctx, store.Session{ID: "SB", Goal: "g", StartedAt: at.Add(10 * time.Minute), StartedBy: "viewer"}, store.Actor{Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	var ch changesJSON
	getJSON(t, h, "/api/launch/changes", &ch)
	var got []string
	for _, r := range ch.Recorded {
		got = append(got, r.Kind+" "+r.ID+" "+r.StartedBy)
	}
	if strings.Join(got, ",") != "session SB viewer,run sb2 viewer:agent:helper,run sb1 viewer" {
		t.Errorf("recorded = %q", got)
	}
	var d struct {
		Run runJSON `json:"run"`
	}
	getJSON(t, h, "/api/runs/sb2", &d)
	if d.Run.StartedBy != "viewer:agent:helper" {
		t.Errorf("run detail started_by = %q", d.Run.StartedBy)
	}
	d.Run = runJSON{}
	getJSON(t, h, "/api/runs/sb0", &d)
	if d.Run.StartedBy != "" {
		t.Errorf("unlabelled run started_by = %q", d.Run.StartedBy)
	}
}

// TestChatCapFlagsMatchAfChat: af chat declares every flag chatCaps passes.
func TestChatCapFlagsMatchAfChat(t *testing.T) {
	chat, err := os.ReadFile(filepath.Join("..", "cmd", "af", "chat.go"))
	if err != nil {
		t.Skipf("cmd/af/chat.go not readable: %v", err)
	}
	board, err := os.ReadFile(filepath.Join("..", "cmd", "af", "board.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(chat), "addBoardFlags(fs)") {
		t.Error("af chat no longer adds the board flags")
	}
	var names []string
	for _, f := range chatCapFlags {
		names = append(names, f.name)
	}
	for _, f := range chatTimeFlags {
		names = append(names, f.name)
	}
	for _, n := range names {
		q := regexp.QuoteMeta(`("` + n + `"`)
		if !regexp.MustCompile(`fs\.\w+`+q).Match(chat) && !regexp.MustCompile(`(num|dur)`+q).Match(board) {
			t.Errorf("af chat has no -%s flag", n)
		}
	}
}

// TestTokenBudget: each start reserves calls x per-request tokens; one that
// does not fit, as the worst-case fork never does, starts with a warning, and
// settlement gives back what was not used.
func TestTokenBudget(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	seedForks(t, path)
	run := map[string]any{"root": root, "task": "count", "max_turns": 60}
	_, out := post(t, h, "/api/launch/preview/run", run)
	if out["reserve_tokens"] != float64((60+normaResumes)*ceilTokens) {
		t.Errorf("60-turn run reserves %v tokens", out["reserve_tokens"])
	}
	// The window asked for bounds nothing: a request may be larger.
	_, out = post(t, h, "/api/launch/preview/run", map[string]any{"root": root, "task": "count", "max_turns": 10, "window": 8000})
	if out["reserve_tokens"] != float64((10+normaResumes)*ceilTokens) {
		t.Errorf("windowed run reserves %v tokens", out["reserve_tokens"])
	}
	// A reserve that does not fit what is left says so.
	s.limits.tokensLeft = (60+normaResumes)*ceilTokens - 1
	_, out = post(t, h, "/api/launch/preview/run", run)
	if a := adviceOf(t, out); out["may_start"] != true || !a.Over || a.TokensOver != 1 || !strings.Contains(a.Text, "up to 12,600,000 input tokens, 1 more than") {
		t.Errorf("preview over the token budget = %v", out)
	}
	s.limits.tokensLeft = tokenBudget
	// The worst-case fork (24 forward runs at the turn ceiling, no window)
	// does not fit the default budget.
	worst := map[string]any{"from": "run1", "at": 1, "mode": "forward", "root": root, "max_runs": 24, "max_turns": 60}
	_, out = post(t, h, "/api/launch/preview/fork", worst)
	if out["may_start"] != true || out["reserve_tokens"].(float64) <= tokenBudget || !adviceOf(t, out).Over {
		t.Errorf("worst-case fork preview = %v", out)
	}
	// A start holds its tokens; the fake run recorded one call of 1000, so
	// settling gives the others back.
	st, out := post(t, h, "/api/launch/run", run)
	if st != http.StatusAccepted || out["reserve_tokens"] != float64((60+normaResumes)*ceilTokens) {
		t.Fatalf("start = %d %v", st, out)
	}
	if s.limits.tokensLeft != tokenBudget-(60+normaResumes)*ceilTokens {
		t.Errorf("tokens held while running: %d", s.limits.tokensLeft)
	}
	waitJob(t, h, ended)
	var ch changesJSON
	getJSON(t, h, "/api/launch/changes", &ch)
	if ch.Limits.TokensLeft != tokenBudget-1000 || ch.Starts[0].Tokens != (60+normaResumes)*ceilTokens {
		t.Errorf("after settling: %+v", ch.Limits)
	}
	// The worst-case fork starts, and the count goes past what is left.
	if st, out := post(t, h, "/api/launch/fork", worst); st != http.StatusAccepted || !adviceOf(t, out).Over {
		t.Errorf("worst-case fork start = %d %v", st, out)
	}
	if s.limits.tokensLeft >= 0 {
		t.Errorf("tokens left while the fork runs: %d", s.limits.tokensLeft)
	}
	waitJob(t, h, ended)
}

// TestSettleRetriesFailedRead: when the session a job ran cannot be read as
// the job is settled, nothing is given back and the next limits check
// settles it.
func TestSettleRetriesFailedRead(t *testing.T) {
	s, _, _, _ := limitServer(t)
	old := sessionForSettle
	t.Cleanup(func() { sessionForSettle = old })
	fail := true
	sessionForSettle = func(ctx context.Context, db *store.DB, id string) (store.Session, error) {
		if fail {
			return store.Session{}, errors.New("database is locked")
		}
		return old(ctx, db, id)
	}
	s.limits.callsLeft -= 50
	s.limits.pending = &reservation{jobID: "x", started: time.Now(), amount: amount{calls: 50}, session: "gone"}
	if c, _, holds := budget(s); c != callBudget-50 || holds != 0 || s.limits.pending == nil {
		t.Errorf("after a failed read: %d calls, %d holds, pending %v", c, holds, s.limits.pending)
	}
	fail = false
	// The session is gone, and no call is recorded for it: all comes back.
	if c, _, holds := budget(s); c != callBudget || holds != 0 || s.limits.pending != nil {
		t.Errorf("after the retry: %d calls, %d holds, pending %v", c, holds, s.limits.pending)
	}
}

// TestTokenAndOptionClamps: outside setup, target and window (run fields
// and fork axes, and a fork parent's values it would inherit) and the
// policy tuning options are lowered to their ceilings, never raised, and
// the reserve counts the summary calls each request may make.
func TestTokenAndOptionClamps(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	_, out := post(t, h, "/api/launch/preview/run", map[string]any{"root": root, "task": "t", "policy": "summarise",
		"target": 5_000_000, "window": 9_000_000, "summarise_max_calls": 50, "curate_aim_percent": 90, "summarise_max_tokens": 100})
	cl, _ := out["clamped"].(map[string]any)
	want := map[string]any{"target": "200000", "window": "200000", "summarise_max_calls": "3", "curate_aim_percent": "60"}
	if fmt.Sprint(cl) != fmt.Sprint(want) {
		t.Errorf("run clamps = %v", cl)
	}
	args := strings.Join(toStrings(out["args"]), " ")
	for _, a := range []string{"-target-tokens=200000", "-window=200000", "-summarise-max-calls=3", "-curate-aim-percent=60", "-summarise-max-tokens=100"} {
		if !strings.Contains(args, a) {
			t.Errorf("run args lack %s: %s", a, args)
		}
	}
	if out["reserve_calls"] != float64((defaultMaxTurns+normaResumes)*(1+3)) {
		t.Errorf("run reserve = %v", out["reserve_calls"])
	}

	// A parent recorded with values above the ceilings (as in setup mode).
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := w.CreateRun(ctx, store.Run{ID: "big", StartedAt: time.Now().Add(-time.Hour), Task: "t", Model: "m", Policy: "summarise", TokenCounter: "est",
		ConfigJSON: `{"target_tokens":1000000,"context_window":2000000,"max_turns":5,"policy_name":"summarise","policy_options":{"SummariseMaxCalls":99}}`}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	fk := map[string]any{"from": "big", "at": 1, "target_tokens": []int{300000, 500000, 1000}}
	_, out = post(t, h, "/api/launch/preview/fork", fk)
	cl, _ = out["clamped"].(map[string]any)
	args = strings.Join(toStrings(out["args"]), " ")
	if cl["target_tokens"] != "200000" || cl["context_windows"] != "200000" || cl["summarise_max_calls"] != "3" {
		t.Errorf("fork clamps = %v", cl)
	}
	for _, a := range []string{"-target-tokens=200000,1000", "-context-window=200000", "-summarise-max-calls=3"} {
		if !strings.Contains(args, a) {
			t.Errorf("fork args lack %s: %s", a, args)
		}
	}
	// A control run would repeat the parent's values: refused.
	fk["control"] = true
	if st, out := post(t, h, "/api/launch/preview/fork", fk); st != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "control run") {
		t.Errorf("control fork of an over-ceiling parent = %d %v", st, out)
	}
	// Setup mode lifts the ceilings.
	ss, sh, _, _ := limitServer(t, func(o *Options) { o.Setup = true })
	_, out = post(t, sh, "/api/launch/preview/run", map[string]any{"root": corpusRoot(t, ss), "task": "t", "target": 5_000_000, "summarise_max_calls": 50})
	if out["clamped"] != nil || !strings.Contains(strings.Join(toStrings(out["args"]), " "), "-target-tokens=5000000") {
		t.Errorf("setup mode clamped: %v", out)
	}
}

// TestBoardStopInFlight: one af board stop per session at a time and at
// most maxStopsInFlight in all (409 otherwise); once one finishes, its
// session can be stopped again.
func TestBoardStopInFlight(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"T1", "T2", "T3", "T4", "T5"}
	for _, id := range ids {
		if err := w.CreateSession(ctx, store.Session{ID: id, Goal: "g"}, store.Actor{Agent: "chat"}); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	gate := make(chan struct{})
	entered := make(chan string, 10)
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		entered <- args[2]
		<-gate
		return "stopped", nil
	}
	stop := func(id string) int {
		return writeReq(t, h, http.MethodPost, "/api/board/sessions/"+id+"/stop", map[string]any{}).Code
	}
	done := make(chan int, 10)
	for _, id := range ids[:maxStopsInFlight] {
		go func(id string) { done <- stop(id) }(id)
		<-entered
	}
	if c := stop("T1"); c != http.StatusConflict {
		t.Errorf("second stop of T1 in flight = %d, want 409", c)
	}
	if c := stop("T5"); c != http.StatusConflict {
		t.Errorf("stop over the cap = %d, want 409", c)
	}
	close(gate)
	for range ids[:maxStopsInFlight] {
		if c := <-done; c != http.StatusOK {
			t.Errorf("stop in flight = %d", c)
		}
	}
	if c := stop("T5"); c != http.StatusOK {
		t.Errorf("stop once the others finished = %d", c)
	}
	if c := stop("T1"); c != http.StatusOK {
		t.Errorf("T1 again once its stop finished = %d", c)
	}
}

func TestLimitsBanner(t *testing.T) {
	s, _, _ := newWriteServer(t)
	b := s.LimitsBanner()
	for _, want := range []string{"ADVICE ONLY: budgets of 3000 model calls", "goes ahead with a warning", "200000000 input tokens", "$100.00 by the prices", "gets back what it did not use", "Ceilings: 60 turns"} {
		if !strings.Contains(b, want) {
			t.Errorf("banner lacks %q: %s", want, b)
		}
	}
}
