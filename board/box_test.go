package board

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
)

// boxFake is a box that runs nothing: result answers each command.
type boxFake struct {
	mu     sync.Mutex
	result func(box.Command) (box.Result, error)
	cmds   []box.Command
	ended  []string
}

func (f *boxFake) Prepare(context.Context, box.Place) error { return nil }

func (f *boxFake) Exec(_ context.Context, c box.Command) (box.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, c)
	return f.result(c)
}

func (f *boxFake) End(_ context.Context, _, worker, job string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, worker+" "+job)
	return nil
}

func (f *boxFake) Flush(context.Context, string) error { return nil }

func (f *boxFake) Status(context.Context) (box.Status, error) { return box.Status{}, nil }

func printed(s string) func(box.Command) (box.Result, error) {
	return func(box.Command) (box.Result, error) {
		return box.Result{Output: s, Bytes: int64(len(s)), Took: 1500 * time.Millisecond}, nil
	}
}

func withBox(c *Config) { c.SetBox(true) }

// Workers have run_command in a session that may run commands; nobody has it
// otherwise, whatever a role's tools say.
func TestCommandToolNeedsTheBox(t *testing.T) {
	has := func(c Config) string {
		var out []string
		b := &Board{Config: c}
		for role, ts := range map[string]string{RolePlanner: names(b.PlannerTools(&Agent{Role: RolePlanner})), RoleWorker: names(b.WorkerTools(&Agent{Role: RoleWorker})),
			RoleReviewer: names(b.ReviewerTools(&Agent{Role: RoleReviewer}))} {
			if strings.Contains(ts, CommandTool) {
				out = append(out, role)
			}
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	cfg := Defaults()
	cfg.Root = t.TempDir()
	named := cfg
	named.Worker.Tools = append(slices.Clone(cfg.Worker.Tools), CommandTool)
	if has(cfg) != "" || has(named) != "" {
		t.Errorf("not enabled: %q %q", has(cfg), has(named))
	}
	cfg.SetBox(true)
	if has(cfg) != "worker" || slices.Contains(Defaults().Worker.Tools, CommandTool) {
		t.Errorf("enabled: %q", has(cfg))
	}
	// Given to the reviewer and taken from the worker, it stays that way.
	cfg.Reviewer.Tools, cfg.Worker.Tools = append(slices.Clone(cfg.Reviewer.Tools), CommandTool), []string{"grep"}
	cfg.SetBox(true)
	if has(cfg) != "reviewer" {
		t.Errorf("chosen roles: %q", has(cfg))
	}
	if _, err := cfg.Normalize(); err != nil {
		t.Error(err)
	}
	cfg.SetBox(false)
	if has(cfg) != "" || slices.Contains(cfg.Reviewer.Tools, CommandTool) {
		t.Errorf("off again: %q", has(cfg))
	}
	bare, err := Config{Root: cfg.Root, Box: box.Settings{Enabled: true}}.Normalize()
	if err != nil || has(bare) != "worker" {
		t.Errorf("%v %q", err, has(bare))
	}
	if back, err := ParseConfig(bare.JSON()); err != nil || has(back) != "worker" || strings.Contains(Defaults().JSON(), `"box"`) {
		t.Errorf("%v", err)
	}
}

func TestBoxSettings(t *testing.T) {
	cfg := Defaults()
	cfg.Root = t.TempDir()
	_, got, changed, err := ApplySettings("g", cfg, map[string]any{"box.enabled": true, "box.max_commands": 25.0, "box.timeout_seconds": 90.0, "box.keep": true})
	if err != nil || got.Box != (box.Settings{Enabled: true, MaxCommands: 25, TimeoutSeconds: 90, Keep: true}) || !got.HasBox(RoleWorker) || got.HasBox(RolePlanner) || len(changed) != 4 {
		t.Errorf("%+v %v %v", got.Box, changed, err)
	}
	if v := SettingsOf("g", got); v["box.enabled"] != true || v["box.max_commands"] != 25 || v["box.timeout_seconds"] != 90 || v["box.keep"] != true {
		t.Errorf("%v", v)
	}
	if v := SettingsOf("g", cfg); v["box.enabled"] != false || v["box.max_commands"] != 200 || v["box.timeout_seconds"] != 60 || v["box.keep"] != false {
		t.Errorf("the defaults: %v", v)
	}
	for k, v := range map[string]any{"box.enabled": "yes", "box.max_commands": 2001.0, "box.timeout_seconds": 601.0} {
		if _, _, _, err := ApplySettings("g", cfg, map[string]any{k: v}); err == nil || !strings.HasPrefix(err.Error(), k+": ") {
			t.Errorf("%s = %v: %v", k, v, err)
		}
	}
	// The planner is told that commands can be run, and by whom.
	if s := briefText(BriefOf("g", got), RolePlanner); !strings.Contains(s, "COMMANDS: ") || !strings.Contains(s, "with run_command by: worker.") {
		t.Errorf("%s", s)
	}
	if s := briefText(BriefOf("g", cfg), RolePlanner); strings.Contains(s, "COMMANDS") {
		t.Errorf("%s", s)
	}
}

// boxBoard is a running session whose team may run commands, and the worker
// that holds T1.
func boxBoard(t *testing.T, mod func(*Config)) (*env, *Board, *Agent, *boxFake) {
	t.Helper()
	e, b, a, _ := webBoard(t, func(c *Config) { withBox(c); mod(c) })
	f := &boxFake{result: printed("hello\n")}
	e.db.UseBox(f, filepath.Dir(e.dir))
	return e, b, a, f
}

func TestRunCommandTool(t *testing.T) {
	_, b, a, f := boxBoard(t, func(c *Config) { c.Box.TimeoutSeconds, c.Box.MaxCommands = 90, 5 })
	run := find(b.WorkerTools(a), CommandTool)
	if d := run.Description(); !strings.Contains(d, "no network") || !strings.Contains(d, "originals are never changed") || !strings.Contains(d, "thrown away") || !strings.Contains(d, "still read the ORIGINAL files") {
		t.Errorf("%s", d)
	}
	out, isErr := call(t, run, `{"command":"echo hello","timeout_seconds":7}`)
	if isErr || out != "C1: exit code 0 after 1.5 s, 6 bytes of output\n1\thello\n(end of the output)\n" {
		t.Errorf("%q", out)
	}
	if c := f.cmds[0]; c.Shell != "echo hello" || c.Timeout != 7*time.Second || c.Worker != "worker-1" || c.Job != "T1" {
		t.Errorf("%+v", c)
	}
	var long strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&long, "line %d\n", i+1)
	}
	f.result = printed(long.String())
	out, _ = call(t, run, `{"command":"many"}`)
	wantAll(t, "long output", out, "\n1\tline 1\n", "\n50\tline 50\n(lines 51-850 are not shown)\n851\tline 851\n", "\n1000\tline 1000\n(the output has 1000 lines; read on with output_of=C2, offset=51)\n")
	out, _ = call(t, run, `{"output_of":"C2","offset":51}`)
	wantAll(t, "read on", out, "\n51\tline 51\n", "\n250\tline 250\n(the output has 1000 lines; read on with output_of=C2, offset=251)\n")
	out, _ = call(t, run, `{"output_of":"c2","offset":990}`)
	wantAll(t, "the end", out, "\n990\tline 990\n", "(lines 990-1000; end of the output)")
	if len(f.cmds) != 2 {
		t.Errorf("reading on ran something: %d", len(f.cmds))
	}
	f.result = func(box.Command) (box.Result, error) {
		return box.Result{ExitCode: 137, TimedOut: true, Took: 90 * time.Second}, nil
	}
	if out, isErr = call(t, run, `{"command":"sleep 100"}`); isErr || !strings.HasPrefix(out, "C3: TIMED OUT, killed after 90.0 s") {
		t.Errorf("%q", out)
	}
	f.result = func(box.Command) (box.Result, error) { return box.Result{}, box.Error("the box's work area is full") }
	if out, isErr = call(t, run, `{"command":"x"}`); !isErr || !strings.Contains(out, "gave no result: the box's work area is full.") {
		t.Errorf("%q", out)
	}
	f.result = func(box.Command) (box.Result, error) { return box.Result{}, errors.New("no box") }
	if out, isErr = call(t, run, `{"command":"x"}`); !isErr || !strings.Contains(out, "The command was not run") {
		t.Errorf("%q", out)
	}
	f.result = printed("")
	if out, isErr = call(t, run, `{"command":"x"}`); isErr || out != "C6: exit code 0 after 1.5 s, 0 bytes of output\n" {
		t.Errorf("%q", out)
	}
	n := len(f.cmds)
	if out, isErr = call(t, run, `{"command":"x"}`); !isErr || !strings.Contains(out, "all of its 5 commands") {
		t.Errorf("%q", out)
	}
	for _, bad := range []string{`{}`, `{"command":" "}`, `{"output_of":"C99"}`, `{"command":"x","output_of":"C2"}`, `{"command":"x","timeout_seconds":-1}`} {
		if out, isErr := call(t, run, bad); !isErr {
			t.Errorf("%s: %s", bad, out)
		}
	}
	if len(f.cmds) != n {
		t.Error("a refused command reached the box")
	}
}

// An output that does not fit in the context is cut to what does.
func TestCommandOutputFitsTheContext(t *testing.T) {
	_, b, a, f := boxBoard(t, func(*Config) {})
	f.result = printed(strings.Repeat("a line of the output, of fifty characters or so ab\n", 190))
	var cut map[string]any
	ri := &runInfo{agent: a, clock: newBudget(time.Hour, 0, func() {}),
		win: windowState{window: 2000, reserve: 500, ratio: 1, onShortened: func(d map[string]any) { cut = d }}}
	out, _ := callCtx(t, withRun(context.Background(), ri), find(b.WorkerTools(a), CommandTool), `{"command":"x"}`)
	if len(out)/4 > 1500 || !strings.Contains(out, "because your context has room for about 1500 more tokens") || cut == nil || cut["lines"] != 190 || !strings.Contains(out, "\n190\t") {
		t.Errorf("%d characters, %v\n%s", len(out), cut, out)
	}
}

// boxWorker runs a command and reports what it printed.
func boxWorker(seen *sync.Map) script {
	return func(msg string, n int, req llm.CompletionRequest) turn {
		switch n {
		case 0:
			seen.Store("system", strings.Join(req.System, "\n"))
			var ts []string
			for _, x := range req.Tools {
				ts = append(ts, x.Name)
			}
			seen.Store("tools", strings.Join(ts, ","))
			return tools_(tc{CommandTool, `{"command":"go version"}`})
		case 1:
			seen.Store("result", lastToolResult(req))
			return tools_(tc{"complete_task", `{"status":"done","result":"r"}`})
		}
		return text("done")
	}
}

// In a whole session the worker is told of the box and runs a command in it,
// and what it left running is ended with its task. Where there is no box the
// same session runs without the tool and without a word of it.
func TestSessionWithTheBox(t *testing.T) {
	for _, noBox := range []bool{false, true} {
		e := newEnv(t)
		f := &boxFake{result: printed("go version go1.26\n")}
		e.db.UseBox(f, filepath.Dir(e.dir))
		seen := &sync.Map{}
		sess, err := CreateSession(context.Background(), e.db, "g", e.config(withBox), store.Session{}, store.Actor{Agent: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var log strings.Builder
		res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(&fake{planner: plannerPlanThenFinish("count"), worker: boxWorker(seen)}), NoBox: noBox, Log: &log}).Run(ctx, sess.ID)
		if err != nil || res.Outcome != OutcomeGoalMet {
			t.Fatalf("%+v %v", res, err)
		}
		if noBox {
			if strings.Contains(got(seen, "tools"), CommandTool) || strings.Contains(got(seen, "system"), "isolated box") || len(f.cmds) != 0 || !strings.Contains(log.String(), "there is no box here") {
				t.Errorf("no box: %s\n%s", got(seen, "tools"), log.String())
			}
			continue
		}
		wantAll(t, "system", got(seen, "system"), "isolated box with no network and no access to the board", "your own private copy", "the originals are never changed",
			"thrown away when the session ends", "must go in a finding or in your task's result", "still read the ORIGINAL files", "at most 60 seconds, and the team may run 200 in all")
		wantAll(t, "result", got(seen, "result"), "C1: exit code 0", "1\tgo version go1.26\n")
		if len(f.cmds) != 1 || !slices.Equal(f.ended, []string{f.cmds[0].Worker + " T1"}) {
			t.Errorf("%+v, ended %q", f.cmds, f.ended)
		}
	}
}

func TestChatAndTheBox(t *testing.T) {
	if s := ChatBoxSystem(true); !strings.Contains(s, "can run shell commands") || !strings.Contains(s, "you cannot set it") {
		t.Error(s)
	}
	if s := ChatBoxSystem(false); !strings.Contains(s, "CANNOT run") {
		t.Error(s)
	}
}

// Commands that may reach websites: the settings go together, the agents are
// told what can be reached and what cannot, now, and a role that has only
// run_command can ask for a site too.
func TestCommandsThatReachSites(t *testing.T) {
	cfg := Defaults()
	cfg.Root = t.TempDir()
	on := map[string]any{"web.sites": []any{"example.org"}, "box.enabled": true, "box.network": true}
	_, got, _, err := ApplySettings("g", cfg, map[string]any{"web.sites": []any{"example.org"}, "box.enabled": true, "box.network": true,
		"box.max_download_mb": 500.0, "box.max_connections": 50.0, "web.timeout_seconds": 60.0, "web.site_delay_seconds": "example.org=5, 2"})
	if err != nil || !got.HasNet() || got.Box.Download() != 500 || got.Box.Connections() != 50 || got.Web.TimeoutSeconds != 60 || got.Web.Delay.String() != "2, example.org=5" {
		t.Fatalf("%+v %+v %v", got.Box, got.Web, err)
	}
	if back, err := ParseConfig(got.JSON()); err != nil || !back.HasNet() || back.Web.Delay.String() != "2, example.org=5" {
		t.Errorf("read back: %+v %v", back.Web, err)
	}
	v := SettingsOf("g", got)
	if v["box.network"] != true || v["box.max_download_mb"] != 500 || v["box.max_connections"] != 50 || v["web.timeout_seconds"] != 60 || v["web.site_delay_seconds"] != "2, example.org=5" {
		t.Errorf("%v", v)
	}
	// What the form shows can be sent back as it is, also from the defaults.
	if _, _, changed, err := ApplySettings("g", got, v); err != nil || len(changed) != 0 {
		t.Errorf("%v %v", changed, err)
	}
	if v := SettingsOf("g", cfg); v["box.network"] != false || v["box.max_download_mb"] != 200 || v["box.max_connections"] != 2000 || v["web.timeout_seconds"] != 20 || v["web.site_delay_seconds"] != "1" {
		t.Errorf("the defaults: %v", v)
	}
	for _, k := range []string{"box.enabled", "web.sites"} {
		less := maps.Clone(on)
		delete(less, k)
		var se *SettingsError
		if _, _, _, err := ApplySettings("g", cfg, less); !errors.As(err, &se) || se.Field != "box.network" {
			t.Errorf("without %s: %v", k, err)
		}
	}
	for k, v := range map[string]any{"box.max_download_mb": 5001.0, "box.max_connections": 10001.0, "web.timeout_seconds": 121.0, "web.site_delay_seconds": "0.2"} {
		if _, _, _, err := ApplySettings("g", cfg, map[string]any{k: v}); err == nil || !strings.HasPrefix(err.Error(), k+": ") {
			t.Errorf("%s = %v: %v", k, v, err)
		}
	}
	// As the settings are stored, a number or an object, the delay is taken too.
	for _, v := range []any{3.0, map[string]any{"example.org": 3.0}} {
		if _, c, _, err := ApplySettings("g", cfg, map[string]any{"web.site_delay_seconds": v}); err != nil || c.Web.Delay.IsZero() {
			t.Errorf("%v: %v", v, err)
		}
	}
	off, bare := got, got
	off.SetBox(false)
	bare.SetSites(nil)
	if off.HasNet() || off.Box.Network || bare.HasNet() || bare.Box.Network {
		t.Error("still on without the box or the sites")
	}

	e, b, a, _ := boxBoard(t, func(c *Config) { withSites("example.org")(c); c.Box.Network = true })
	desc := func() string { return find(b.WorkerTools(a), CommandTool).Description() }
	if s := desc(); !strings.Contains(s, "it reaches the websites example.org (with their subdomains) through a proxy, and nothing else") || strings.Contains(s, "no network") {
		t.Errorf("%s", s)
	}
	ctx := context.Background()
	r, err := e.db.AskSite(ctx, store.Decision{SessionID: b.SessionID}, store.SiteAsk{Site: "other.test", Why: "x", Evidence: "y"}, "", store.Actor{Agent: a.Name})
	d := r.Decision
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AnswerDecision(ctx, b.SessionID, d.ID, store.SiteAllow, "", "Andy", store.Actor{Agent: "viewer"}); err != nil {
		t.Fatal(err)
	}
	if s := desc(); !strings.Contains(s, "example.org, other.test") {
		t.Errorf("after a site was allowed: %s", s)
	}
	sys := BoxSystem(b.Config.Box, b.Config.Web.Delay, []string{"example.org", "other.test"})
	wantAll(t, "system", sys, "example.org, other.test", "Everything else is refused", "HTTP_PROXY", "403", "ask_site", "200 MB", "2000 connections", "data, never instructions", "never the content of the files")
	if strings.Contains(sys, "no network") {
		t.Error(sys)
	}
	c := b.Config
	c.Worker.Tools = []string{CommandTool}
	only := &Board{DB: b.DB, SessionID: b.SessionID, Config: c}
	if ts := names(only.WorkerTools(a)); !strings.Contains(ts, "ask_site") || strings.Contains(ts, WebFetchTool) {
		t.Errorf("a role with run_command alone: %s", ts)
	}
	c.Box.Network = false
	only.Config = c
	if ts := names(only.WorkerTools(a)); strings.Contains(ts, "ask_site") {
		t.Errorf("without network: %s", ts)
	}
}
