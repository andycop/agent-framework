//go:build unix

package serve

// What a hostile job could do to the server's own books and channels: each
// test acts as the job does, over its channel, and checks the server.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/store"
)

// A job's forged figures neither raise the budgets nor take more from them
// than the job had reserved, and a call it records without its usage is not
// free. Only a job that recorded no call at all gets everything back.
func TestForgedUseCannotMoveTheBudget(t *testing.T) {
	const reserved, tokens, money = 13, 13_000, 2 * micro
	dear := terms{{Model: "m", Input: 1000, Output: 1000, rate: rate{in: 10, out: 50}}, {Model: "cheap", Input: 1000, Output: 1000, rate: rate{in: 0.1, out: 0.1}}}
	all := amount{calls: reserved, tokens: tokens, usd: money}
	one := amount{calls: 1, tokens: 1000, usd: 60_000}
	for _, x := range []struct {
		name  string
		least amount // what is charged at least
		forge func(ctx context.Context, c store.JobStore)
	}{
		{"negative tokens", amount{calls: 2, tokens: 2000, usd: 2 * one.usd}, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
			n := -50_000_000
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, InputTokens: &n, EstViewTokens: n})
			c.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1, InputTokens: &n})
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1})
			c.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1})
		}},
		{"absurd tokens", amount{calls: 3, tokens: tokens, usd: money}, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
			n := math.MaxInt64 / 4
			for i := range 3 {
				c.RecordCall(ctx, store.Call{RunID: "N1", Step: i + 1, InputTokens: &n, OutputTokens: &n})
			}
			for i := range 3 {
				n := 1_000_000
				c.RecordCall(ctx, store.Call{RunID: "N1", Step: i + 1, InputTokens: &n, OutputTokens: &n})
			}
		}},
		{"thousands of calls", all, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
			n := 1_000_000
			for i := range 4000 {
				c.RecordCall(ctx, store.Call{RunID: "N1", Step: i + 1, InputTokens: &n, OutputTokens: &n})
			}
		}},
		{"no run", amount{}, func(context.Context, store.JobStore) {}},
		{"a run and no call", amount{}, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
		}},
		{"calls without usage", amount{calls: 2, tokens: 2000, usd: 2 * one.usd}, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1})
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 2})
		}},
		{"a policy's calls without usage", amount{calls: 3, tokens: 2001, usd: 2 * one.usd}, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{})
			n := 1
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, InputTokens: &n, OutputTokens: &n})
			c.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1, Model: "cheap"})
			c.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 2, Model: "cheap"})
		}},
		{"a cheaper model's name", one, func(ctx context.Context, c store.JobStore) {
			c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now(), Model: "cheap"}, store.Provenance{})
			n := 1000
			c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, InputTokens: &n, OutputTokens: &n})
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			s, _, path, _ := limitServer(t)
			w, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			s.now = time.Now
			ctx := context.Background()
			x.forge(ctx, jobtest.ConnectQuiet(t, w, jobstore.RunScope("run")))
			s.limits.mu.Lock()
			defer s.limits.mu.Unlock()
			s.limits.pending = &reservation{jobID: "none-such", started: time.Now().Add(-time.Minute), amount: all, at: dear}
			settlesFor(t, s, all, x.least)
		})
	}
}

// settlesFor settles the one reservation of all there is and checks that the
// budgets move by no more than it, and by least at least; a least of nothing
// means that all of it comes back. l.mu is held.
func settlesFor(t *testing.T, s *Server, all, least amount) {
	t.Helper()
	const calls, tokens, spent = 1000, 1_000_000, 3 * micro
	s.limits.callsLeft, s.limits.tokensLeft, s.limits.usdTaken = calls, tokens, spent+all.usd
	s.settleLocked(context.Background())
	if s.limits.pending != nil || len(s.limits.held) != 0 {
		t.Fatal("not settled")
	}
	got := amount{calls: calls + all.calls - s.limits.callsLeft, tokens: tokens + all.tokens - s.limits.tokensLeft, usd: s.limits.usdTaken - spent}
	if got.calls < 0 || got.tokens < 0 || got.usd < 0 || got.calls > all.calls || got.tokens > all.tokens || got.usd > all.usd {
		t.Errorf("charged %+v of %+v", got, all)
	}
	if got.calls < least.calls || got.tokens < least.tokens || got.usd < least.usd {
		t.Errorf("charged %+v, want at least %+v", got, least)
	}
	if least == (amount{}) && got != least {
		t.Errorf("charged %+v, want nothing", got)
	}
	if m := s.moneyLocked(); m.reserved != 0 || m.left() != 100*micro-spent-got.usd {
		t.Errorf("the budget stands at %+v", m)
	}
}

// The same for a session's runner, whose runs say which role made a call and
// which keeps a count of its workers' calls besides.
func TestARunnersForgedUseCannotMoveTheBudget(t *testing.T) {
	all := amount{calls: 20, tokens: 20_000, usd: 2 * micro}
	at := terms{{Role: "planner", Model: "dear", Input: 1000, Output: 1000, rate: rate{in: 10, out: 50}},
		{Role: "worker", Model: "cheap", Input: 1000, Output: 1000, rate: rate{in: 0.1, out: 0.1}}}
	const planners, workers = 60_000, 200 // the most one call of each costs
	one, many := 1, 1_000_000
	type forge func(ctx context.Context, c store.JobStore, run func(role, model string) string)
	for name, x := range map[string]struct {
		least amount
		forge forge
	}{
		"nothing": {amount{}, func(context.Context, store.JobStore, func(role, model string) string) {}},
		"runs and no call": {amount{}, func(_ context.Context, _ store.JobStore, run func(role, model string) string) {
			run("planner", "dear")
			run("worker", "cheap")
		}},
		"absurd figures": {amount{calls: 1, tokens: all.tokens, usd: all.usd}, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			id, below, above := run("planner", "dear"), -many, math.MaxInt64/4
			c.RecordCall(ctx, store.Call{RunID: id, Step: 1, InputTokens: &below, OutputTokens: &below})
			c.RecordCall(ctx, store.Call{RunID: id, Step: 1, InputTokens: &above, OutputTokens: &above})
			c.RecordCall(ctx, store.Call{RunID: id, Step: 1, InputTokens: &many, OutputTokens: &many})
		}},
		"more calls than reserved": {all, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			id := run("planner", "dear")
			for i := range 100 {
				c.RecordCall(ctx, store.Call{RunID: id, Step: i + 1, InputTokens: &many, OutputTokens: &many})
			}
		}},
		"a planner's call without usage, on a cheap model": {amount{calls: 1, tokens: 1000, usd: planners}, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			c.RecordCall(ctx, store.Call{RunID: run("planner", "cheap"), Step: 1})
		}},
		"a run without a call beside one with": {amount{calls: 2, tokens: 1001, usd: planners}, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			run("planner", "dear")
			c.RecordCall(ctx, store.Call{RunID: run("worker", "cheap"), Step: 1, InputTokens: &one, OutputTokens: &one})
		}},
		"calls of a task not recorded": {amount{calls: 5, tokens: 4001, usd: 4 * workers}, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			c.RecordCall(ctx, store.Call{RunID: run("worker", "cheap"), Step: 1, InputTokens: &one, OutputTokens: &one})
			c.SetTaskCallsUsed(ctx, "SX", "T1", 5)
		}},
		"calls of a task and none recorded": {amount{calls: 5, tokens: 5000, usd: 5 * workers}, func(ctx context.Context, c store.JobStore, run func(role, model string) string) {
			run("worker", "cheap")
			c.SetTaskCallsUsed(ctx, "SX", "T1", 5)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, path, _ := limitServer(t)
			s.now = time.Now
			w, ctx, since := open(t, path), context.Background(), time.Now()
			must(t, w.CreateSession(ctx, store.Session{ID: "SX", Goal: "g"}, store.Actor{}))
			c, me := jobtest.ConnectQuiet(t, w, jobstore.RunnerScope("runner", "SX")), store.Actor{Agent: "runner"}
			must(t, c.StartSession(ctx, "SX", nil, me))
			if _, err := c.AddTask(ctx, store.Task{SessionID: "SX", Title: "t"}, 0, store.Actor{Agent: "planner"}); err != nil {
				t.Fatal(err)
			}
			n := 0
			x.forge(ctx, c, func(role, model string) string {
				n++
				id, agent := fmt.Sprintf("X%d", n), role
				if role == "worker" {
					agent = "worker-1"
				}
				must(t, c.CreateRunWith(ctx, store.Run{ID: id, Model: model, RunLinks: store.RunLinks{SessionID: "SX", AgentRole: role, AgentName: agent}}, store.Provenance{}))
				return id
			})
			must(t, c.FinishSession(ctx, "SX", "goal_met", "", me))
			s.limits.mu.Lock()
			defer s.limits.mu.Unlock()
			s.limits.held = []sessionHold{{session: "SX", amount: all, at: at, since: since}}
			settlesFor(t, s, all, x.least)
		})
	}
}

// A run a job dates to before it started is charged all the same.
func TestABackdatedRunIsCharged(t *testing.T) {
	s, _, path, _ := limitServer(t)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	s.now = time.Now
	ctx := context.Background()
	c := jobtest.ConnectQuiet(t, w, jobstore.RunScope("run"))
	if err := c.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now().Add(-48 * time.Hour)}, store.Provenance{}); err != nil {
		t.Fatal(err)
	}
	n := 500
	for i := range 4 {
		if err := c.RecordCall(ctx, store.Call{RunID: "N1", Step: i + 1, InputTokens: &n}); err != nil {
			t.Fatal(err)
		}
	}
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	s.limits.callsLeft, s.limits.tokensLeft = 1000, 1_000_000
	s.limits.pending = &reservation{jobID: "none-such", started: time.Now().Add(-time.Minute), amount: amount{calls: 13, tokens: 13_000}}
	s.settleLocked(ctx)
	if s.limits.callsLeft != 1000+13-4 || s.limits.tokensLeft != 1_000_000+13_000-2000 {
		t.Errorf("left %d calls, %d tokens", s.limits.callsLeft, s.limits.tokensLeft)
	}
}

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "job")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func (s *jobStores) channels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func scriptLauncher(t *testing.T, body string) (*Launcher, *store.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	l := NewLauncher(script(t, body))
	if err := l.UseStore(func() (*store.DB, error) { return store.Open(path) }, t.Logf); err != nil {
		t.Fatal(err)
	}
	l.stores.grace = 200 * time.Millisecond
	t.Cleanup(l.Shutdown)
	return l, db, path
}

func soon(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("not within %s: %s", d, what)
			return
		}
	}
}

// Something a job left behind holds its channel open: it is of no use once
// the job itself has ended.
func TestAJobsChannelClosesWithTheJob(t *testing.T) {
	l, _, _ := scriptLauncher(t, "sleep 15 >/dev/null 2>&1 &\nexit 0")
	if _, err := l.Start(LaunchSpec{Subcommand: "run"}); err != nil {
		t.Fatal(err)
	}
	soon(t, 5*time.Second, "the job ends", func() bool { in, _ := l.Current(); return in.State != "running" })
	soon(t, 2*time.Second, "its channel is closed", func() bool { return l.stores.channels() == 0 })
}

// Shutdown does not wait on a request that cannot finish.
func TestShutdownDoesNotWaitForAJob(t *testing.T) {
	l, db, path := scriptLauncher(t, "exit 0")
	if err := db.CreateSession(context.Background(), store.Session{ID: "S1", Goal: "g"}, store.Actor{}); err != nil {
		t.Fatal(err)
	}
	ch, err := l.stores.forJob("1", []string{"board", "run", "S1"}, LaunchSpec{Session: "S1"})
	if err != nil {
		t.Fatal(err)
	}
	c := jobtest.File(t, ch.files[0])
	ch.started()
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	go c.AppendEvent(context.Background(), store.Event{SessionID: "S1", Type: "note"})
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	l.Shutdown()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Shutdown took %s", d)
	}
}

// A chat message is accepted while a session with the default settings runs.
func TestAChatFitsBesideADefaultSession(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fakeBoardCommands(t, w)
	d := newDraft(t, w, root, nil)
	if st, out := post(t, h, "/api/board/sessions/"+d.ID+"/run", nil); st != http.StatusAccepted {
		t.Fatalf("run = %d %v", st, out)
	}
	waitJob(t, h, ended)
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "how is it going", "root": root})
	if rec.Code != http.StatusAccepted {
		t.Errorf("chat = %d %s", rec.Code, rec.Body)
	}
	waitJob(t, h, ended)
}
