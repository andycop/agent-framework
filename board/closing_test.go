package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

func isClosing(first string) bool { return strings.Contains(first, "This is the CLOSING TURN") }

// explorer adds one more task every wake and never finishes the goal; in
// the closing turn it does what closing says.
func explorer(seen *firsts, closing script) script {
	return func(first string, n int, req llm.CompletionRequest) turn {
		if isClosing(first) {
			if n == 0 {
				seen.add(first)
			}
			return closing(first, n, req)
		}
		if n > 0 {
			return text("ok")
		}
		return addTasksOf(6, fmt.Sprintf("task for wake %d", wakeOf(first)))
	}
}

func writesReport(first string, n int, _ llm.CompletionRequest) turn {
	if n == 0 {
		return tools_(tc{"update_report", `{"report":"## Reasoning\nr\n## Findings\nF1\n## Progress\np\n## Planned next steps\nread the rest"}`})
	}
	return text("the report is up to date")
}

func eventData(t *testing.T, e *env, session, typ string) []map[string]any {
	t.Helper()
	evs, err := e.db.SessionEventsOfTypes(context.Background(), session, 0, 0, typ)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		m := map[string]any{}
		json.Unmarshal([]byte(ev.DataJSON), &m)
		out = append(out, m)
	}
	return out
}

// Each limit that ends a goal gives the planner one closing turn on its own
// allowance; the outcome stays the limit, with a note of the report.
func TestClosingTurnOnEachLimit(t *testing.T) {
	ctx := context.Background()
	reads := func(string, int, llm.CompletionRequest) turn { // reads forever
		return tools_(tc{"read_file", `{"path":"api.log","limit":1}`})
	}
	stuck := func(string, int, llm.CompletionRequest) turn { return blockTurn }
	for name, c := range map[string]struct {
		worker  script
		mod     func(*Config)
		outcome string
		detail  string
	}{
		"model calls": {reads, func(c *Config) { c.Limits.MaxModelCalls = 6 }, OutcomeLimitModelCalls, "max_model_calls 6 reached"},
		"wall time":   {stuck, func(c *Config) { c.Limits.MaxWallTime = Duration(400 * time.Millisecond) }, OutcomeLimitWallTime, "max_wall_time 400ms reached"},
		"last planner wake": {diligentWorker, func(c *Config) { c.Limits.MaxPlannerWakes = 2 }, OutcomeLimitPlannerWakes,
			"max_planner_wakes 2 reached: the planner's last wake did not finish the goal"},
		"planner wakes": {diligentWorker, func(c *Config) { c.Limits.MaxPlannerWakes = 2; c.WakeRule = WakeQueueEmpty }, OutcomeLimitPlannerWakes,
			"max_planner_wakes 2 reached"},
		"tasks": {diligentWorker, func(c *Config) { c.Limits.MaxTasks = 1 }, OutcomeNoProgress, "the planner was woken with no task open"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var seen firsts
			f := &fake{planner: explorer(&seen, writesReport), worker: c.worker}
			res, sess := e.run(t, ctx, f, "g", e.config(func(cfg *Config) { cfg.Workers = 1; c.mod(cfg) }))
			if res.Outcome != c.outcome || !strings.Contains(res.Detail, c.detail) || !strings.HasSuffix(res.Detail, "; a closing report was written (version 1)") {
				t.Fatalf("result %+v", res)
			}
			if res.ClosingCalls != 2 || res.Answer != "" {
				t.Fatalf("closing calls %d, answer %q", res.ClosingCalls, res.Answer)
			}
			if calls, _ := f.stats(); calls != res.ModelCalls+res.PlannerCalls+2 {
				t.Fatalf("provider saw %d calls; counted %d and 2 closing", calls, res.ModelCalls)
			}
			msgs := seen.all()
			if len(msgs) != 1 {
				t.Fatalf("%d closing turns", len(msgs))
			}
			wantAll(t, "closing message", msgs[0], "This is the CLOSING TURN (at most 6 model calls). The limit that was reached: ",
				"YOUR REPORT: none yet", "THE FINAL BOARD", "T1 [")
			g, _ := e.db.CurrentGoal(ctx, sess.ID)
			if g.Outcome != c.outcome || g.Detail != res.Detail || !strings.Contains(g.Report, "Planned next steps") {
				t.Fatalf("goal %+v", g)
			}
			st, en := eventData(t, e, sess.ID, EventClosingStarted), eventData(t, e, sess.ID, EventClosingEnded)
			if len(st) != 1 || len(en) != 1 || st[0]["limit"] != c.outcome || st[0]["calls"] != 6.0 || en[0]["calls"] != 2.0 || en[0]["report_version"] != 1.0 {
				t.Fatalf("events %v %v", st, en)
			}
			// The workers had stopped and their tasks were released first.
			types := e.eventTypes(t, sess.ID)
			at := func(typ string) int {
				for i, x := range types {
					if x == typ {
						return i
					}
				}
				return -1
			}
			if rel := at(store.EventTaskReleased); rel > at(EventClosingStarted) || at(EventClosingEnded) > at(store.EventGoalEnded) {
				t.Fatalf("order %v", types)
			}
			closing, err := ClosingRuns(ctx, e.db, sess.ID)
			if err != nil || len(closing) != 1 {
				t.Fatalf("closing runs %v %v", closing, err)
			}
			for id := range closing {
				run, err := e.db.GetRun(ctx, id)
				if err != nil || run.AgentRole != RolePlanner || !strings.Contains(run.ConfigJSON, `"closing":true`) || strings.Contains(run.ConfigJSON, "finish_goal") ||
					strings.Contains(run.ConfigJSON, "add_task") || strings.Contains(run.ConfigJSON, "list_dir") {
					t.Fatalf("closing run %+v %v", run, err)
				}
			}
			if s := FormatStatus(must(LoadStatus(ctx, e.db, sess.ID, 5))); !strings.Contains(s, "Planner's report (version 1, written ") {
				t.Fatalf("status %s", s)
			}
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// The closing turn is capped at closing_calls model calls whatever the
// planner does, and says when it wrote no report.
func TestClosingTurnIsCapped(t *testing.T) {
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: explorer(&seen, func(string, int, llm.CompletionRequest) turn {
		return tools_(tc{"read_board", `{}`}) // never writes
	})}
	res, _ := e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Limits.MaxPlannerWakes = 2; c.Limits.SetClosing(3) }))
	if res.Outcome != OutcomeLimitPlannerWakes || res.ClosingCalls != 3 || !strings.Contains(res.Detail, "; the closing turn wrote no report: ") {
		t.Fatalf("result %+v", res)
	}
	if calls, _ := f.stats(); calls != res.ModelCalls+res.PlannerCalls+3 {
		t.Fatalf("provider saw %d calls, %d counted", calls, res.ModelCalls)
	}
}

// A closing turn whose model fails still ends the session cleanly with the
// limit outcome.
func TestClosingTurnFailure(t *testing.T) {
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: explorer(&seen, func(string, int, llm.CompletionRequest) turn { return nil })}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) { c.Limits.MaxPlannerWakes = 2; c.Limits.SetClosing(1) }))
	if res.Outcome != OutcomeLimitPlannerWakes || !strings.Contains(res.Detail, "the closing turn wrote no report: ") || !strings.Contains(res.Detail, "scripted model failure") {
		t.Fatalf("result %+v", res)
	}
	if s, _ := e.db.GetSession(context.Background(), sess.ID); s.EndedAt.IsZero() || s.Outcome != OutcomeLimitPlannerWakes {
		t.Fatalf("session %+v", s)
	}
}

// With closing_calls 0 a limit ends the session at once, as before.
func TestNoClosingTurnWhenOff(t *testing.T) {
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: explorer(&seen, writesReport)}
	res, sess := e.run(t, context.Background(), f, "g", e.config(func(c *Config) {
		c.Limits.MaxPlannerWakes, c.WakeRule = 2, WakeQueueEmpty
		c.Limits.SetClosing(0)
	}))
	if res.Outcome != OutcomeLimitPlannerWakes || res.Detail != "max_planner_wakes 2 reached" || res.ClosingCalls != 0 || len(seen.all()) != 0 {
		t.Fatalf("result %+v", res)
	}
	if types := e.eventTypes(t, sess.ID); count(types, EventClosingStarted)+count(types, EventClosingEnded)+count(types, store.EventReportUpdated) != 0 {
		t.Fatalf("events %v", types)
	}
	// The setting survives the round trip: 0 is off, absent the default.
	cfg, err := ParseConfig(sess.ConfigJSON)
	if err != nil || cfg.Limits.Closing() != 0 {
		t.Fatalf("closing %d %v", cfg.Limits.Closing(), err)
	}
	if cfg, err = ParseConfig(`{"root":"/x"}`); err != nil || cfg.Limits.Closing() != DefaultClosingCalls {
		t.Fatalf("default %d %v", cfg.Limits.Closing(), err)
	}
	if _, err = ParseConfig(`{"root":"/x","limits":{"closing_calls":-1}}`); err == nil {
		t.Fatal("a negative allowance was accepted")
	}
}

// Finishing the goal, and a stop by the person, get no closing turn.
func TestNoClosingTurnOnFinishOrStop(t *testing.T) {
	e := newEnv(t)
	f := &fake{planner: plannerPlanThenFinish("a"), worker: diligentWorker}
	res, sess := e.run(t, context.Background(), f, "g", e.config(nil))
	if res.Outcome != OutcomeGoalMet || count(e.eventTypes(t, sess.ID), EventClosingStarted) != 0 {
		t.Fatalf("result %+v", res)
	}

	var seen firsts
	f = &fake{planner: explorer(&seen, writesReport), worker: func(string, int, llm.CompletionRequest) turn { return blockTurn }}
	res, sess = e.runFast(t, f, "g", e.config(nil), func(id string) {
		waitFor(t, "a worker run", func() bool { return count(e.eventTypes(t, id), store.EventTaskClaimed) > 0 })
		if _, err := StopSession(context.Background(), e.db, id, StopOptions{Reason: "enough", Actor: store.Actor{Agent: "Andy"}, Wait: -1}); err != nil {
			t.Error(err)
		}
	})
	if res.Outcome != OutcomeCancelled || len(seen.all()) != 0 || count(e.eventTypes(t, sess.ID), EventClosingStarted) != 0 {
		t.Fatalf("result %+v", res)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Errorf("timed out waiting for %s", what)
}

// A stop during the closing turn ends it at once; the outcome stays the
// limit the goal had ended on.
func TestStopDuringTheClosingTurn(t *testing.T) {
	e := newEnv(t)
	var seen firsts
	f := &fake{worker: diligentWorker, planner: explorer(&seen, func(string, int, llm.CompletionRequest) turn { return blockTurn })}
	var took time.Duration
	res, _ := e.runFast(t, f, "g", e.config(func(c *Config) { c.Limits.MaxPlannerWakes = 2 }), func(id string) {
		waitFor(t, "the closing turn", func() bool { return len(seen.all()) > 0 })
		start := time.Now()
		st, err := StopSession(context.Background(), e.db, id, StopOptions{Actor: store.Actor{Agent: "Andy"}, Poll: 5 * time.Millisecond})
		took = time.Since(start)
		if err != nil || !st.Ended {
			t.Errorf("stop %+v %v", st, err)
		}
	})
	if res.Outcome != OutcomeLimitPlannerWakes || !strings.Contains(res.Detail, "the closing turn wrote no report: stopped: Andy asked the session to stop") {
		t.Fatalf("result %+v", res)
	}
	if took > 10*time.Second {
		t.Fatalf("the stop took %s", took)
	}
}

// Each follow-on goal has its own report, budget and closing turn, and the
// next goal's first wake shows the report of one that ended without an
// answer.
func TestFollowOnGoalHasItsOwnReport(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen, wakes firsts
	inner := explorer(&seen, writesReport)
	f := &fake{worker: diligentWorker, planner: func(first string, n int, req llm.CompletionRequest) turn {
		if n == 0 && !isClosing(first) {
			wakes.add(first)
		}
		return inner(first, n, req)
	}}
	res, sess := e.runFast(t, f, "map it", e.config(func(c *Config) { c.Workers = 1; c.Limits.MaxPlannerWakes = 2 }), nil)
	if res.Outcome != OutcomeLimitPlannerWakes {
		t.Fatalf("goal 1 %+v", res)
	}
	before := len(wakes.all())
	if _, err := e.db.AddGoal(ctx, sess.ID, "go deeper", "person", "", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.StartNextGoal(ctx, sess.ID, "person", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(ctx, sess.ID)
	if err != nil || res.Outcome != OutcomeLimitPlannerWakes || !strings.HasSuffix(res.Detail, "a closing report was written (version 1)") {
		t.Fatalf("goal 2 %+v %v", res, err)
	}
	wantAll(t, "goal 2's first wake", wakes.all()[before], "It ended with no answer.", "Its last report:", "read the rest", "YOUR REPORT: none yet",
		"(your own are not counted): 300 in all, 0 spent, 0 reserved by 0 task(s) in flight, 300 free to allocate.", "- Planner wakes: 1 used of 2", "- Tasks: 0 issued of at most 30")
	gs, err := e.db.SessionGoals(ctx, sess.ID)
	if err != nil || len(gs) != 2 || gs[0].ReportVersion != 1 || gs[1].ReportVersion != 1 {
		t.Fatalf("goals %+v %v", gs, err)
	}
	if n := len(eventData(t, e, sess.ID, EventClosingStarted)); n != 2 {
		t.Fatalf("%d closing turns", n)
	}

	// A copy of the session carries the report with the goal.
	copied, _, err := CopySeeded(ctx, e.db, sess.ID, "person", SeedOptions{}, store.Actor{Agent: "test"})
	if err == nil {
		sd, ok, serr := e.db.SessionSeed(ctx, copied.ID)
		if serr != nil || !ok || len(sd.Goals) != 2 || !strings.Contains(sd.Goals[1].Report, "read the rest") {
			t.Fatalf("seed %+v %v", sd, serr)
		}
	} else {
		t.Fatal(err)
	}
}

// A runner that dies during the closing turn leaves a session that is ended
// with its limit, by a resume or a stop, and never gets a second turn.
func TestRunnerDiedDuringTheClosingTurn(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"resume", "stop"} {
		e := newEnv(t)
		a := store.Actor{Agent: RunnerAgent}
		sess, err := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{Agent: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.db.StartSession(ctx, sess.ID, map[string]any{"pid": 1}, a); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.AppendEvent(ctx, store.Event{SessionID: sess.ID, Agent: RunnerAgent, Type: EventClosingStarted,
			DataJSON: `{"goal":1,"limit":"limit_model_calls","detail":"max_model_calls 6 reached","calls":6}`}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.AddReport(ctx, store.Report{SessionID: sess.ID, Text: "r", Closing: true}, store.Actor{Agent: RolePlanner}); err != nil {
			t.Fatal(err)
		}
		f := &fake{}
		r := &Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}
		if _, err := r.Resume(ctx, sess.ID); !errors.Is(err, store.ErrNotResumable) || !strings.Contains(err.Error(), "closing turn") {
			t.Fatalf("resume while it may be alive: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
		if how == "resume" {
			r.StalledAfter = e.staleAfter(10 * time.Millisecond)
			res, err := r.Resume(ctx, sess.ID)
			if err != nil || res.Outcome != OutcomeLimitModelCalls {
				t.Fatalf("resume %+v %v", res, err)
			}
		} else if st, err := StopSession(ctx, e.db, sess.ID, StopOptions{StalledAfter: 10 * time.Millisecond}); err != nil || st.Outcome != OutcomeLimitModelCalls || !st.Stalled {
			t.Fatalf("stop %+v %v", st, err)
		}
		g, _ := e.db.CurrentGoal(ctx, sess.ID)
		if g.Outcome != OutcomeLimitModelCalls || !strings.HasPrefix(g.Detail, "max_model_calls 6 reached; the runner stopped during the closing turn, after it had written its report (version 1)") {
			t.Fatalf("%s: goal %+v", how, g)
		}
		if calls, _ := f.stats(); calls != 0 {
			t.Fatalf("%s made %d model calls", how, calls)
		}
	}
}

// The closing turn's board shows every finding however many there are,
// shorter as they grow, and marks the ones the planner has not seen.
func TestClosingBoardShowsEveryFinding(t *testing.T) {
	st := store.BoardState{Tasks: []store.Task{{ID: "T1", Title: "a", Status: store.TaskDone, Goal: 1, Result: "found it"}, {ID: "T2", Title: "b", Status: store.TaskOpen, Goal: 2}}}
	for i := 1; i <= 120; i++ {
		st.Findings = append(st.Findings, store.Finding{ID: fmt.Sprintf("F%d", i), TaskID: "T1", Author: "worker-1", Text: strings.Repeat("word ", 300)})
	}
	fresh := []store.Event{{Type: store.EventFindingPosted, DataJSON: `{"finding_id":"F120"}`}, {Type: store.EventTaskCompleted, DataJSON: `{"task_id":"T1"}`}}
	g := goalRun{cur: store.Goal{N: 2}}
	got := renderClosingBoard(st, g, fresh, VisAll)
	wantAll(t, "board", got, "- NEW T1 [done] a [added for goal 1]", "result: found it", "- F1 by worker-1 on T1", "- F119 by", "- NEW F120 by worker-1")
	if n := len([]rune(got)); n > viewMaxChars*3/2 {
		t.Fatalf("%d characters", n)
	}
	if got := renderClosingBoard(st, g, fresh, VisTitles); strings.Contains(got, "F1 ") || strings.Contains(got, "found it") {
		t.Fatalf("titles visibility shows more:\n%s", got)
	}
}
