package board

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// seededPlanner plans and finishes as plannerPlanThenFinish does; in a
// seeded copy it records its first wake message and the board it reads,
// adds one task and finishes once nothing is open.
func seededPlanner(firsts *[]string, mu *sync.Mutex) script {
	one := plannerPlanThenFinish("count errors")
	return func(first string, n int, req llm.CompletionRequest) turn {
		if !strings.Contains(first, "CARRIED OVER") {
			return one(first, n, req)
		}
		if n > 0 {
			return text("ok")
		}
		if wakeOf(first) == 1 {
			mu.Lock()
			*firsts = append(*firsts, first)
			mu.Unlock()
			return addTasks("list the request ids of the errors")
		}
		if _, open, claimed, _, _ := boardCounts(first); open+claimed == 0 {
			return tools_(tc{"finish_goal", `{"summary":"the ids are 7 and 14"}`})
		}
		return text("waiting")
	}
}

// A seeded copy of an ended session starts with its findings and finished
// tasks (ids kept, marked carried), its planner is told what was carried
// and the source's goal and answer, its own ids continue after the
// source's, the carried tasks do not count against its limits, and the
// source is not changed.
func TestSeededCopyRunsOnACopyOfTheBoard(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: seededPlanner(&firsts, &mu), worker: diligentWorker}
	cfg := e.config(func(c *Config) {
		c.Workers = 1
		c.WakeRule = WakeQueueEmpty
		c.SuccessCriteria = []string{"names the count"}
		c.Limits.MaxTasks = 1 // the copy may still add its own task
	})
	res1, src := e.runFast(t, f, "How many ERROR lines are in api.log?", cfg, nil)
	if res1.Outcome != OutcomeGoalMet {
		t.Fatalf("source: %+v", res1)
	}
	srcEvents, _ := e.db.SessionEvents(ctx, src.ID, 0, 0)

	cp, seed, err := CopySeeded(ctx, e.db, src.ID, "person (test)", SeedOptions{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !cp.Draft || cp.CopiedFrom != src.ID || cp.Goal != src.Goal || seed.Findings != 1 || seed.Tasks != 1 ||
		len(seed.Goals) != 1 || seed.Goals[0].Answer != res1.Answer || seed.Goals[0].Outcome != OutcomeGoalMet {
		t.Fatalf("copy %+v seed %+v", cp, seed)
	}
	ccfg, _ := ParseConfig(cp.ConfigJSON)
	if len(ccfg.SuccessCriteria) != 1 || ccfg.Root != cfg.Root {
		t.Fatalf("copy settings %+v", ccfg)
	}
	// The folder cannot change; other settings can.
	var se *SettingsError
	if _, _, err := UpdateDraft(ctx, e.db, cp.ID, map[string]any{"root": t.TempDir()}, "person", store.Actor{Agent: "test"}); !errors.As(err, &se) ||
		se.Field != "root" || !errors.Is(err, ErrSeededRoot) {
		t.Fatalf("root change: %v", err)
	}
	if _, changed, err := UpdateDraft(ctx, e.db, cp.ID, map[string]any{"workers": 2}, "person", store.Actor{Agent: "test"}); err != nil || len(changed) != 1 {
		t.Fatalf("workers change: %v %v", changed, err)
	}
	// What agents see of the board before it runs.
	st, _ := e.db.GetBoard(ctx, cp.ID)
	view := RenderBoard(st, VisAll, Viewer{Role: RolePlanner})
	for _, want := range []string{"T1 [done] (worker-1) [carried] count errors", "F1 by worker-1 on T1 (carried over from session " + src.ID + ")",
		"Tasks marked [carried] were carried over"} {
		if !strings.Contains(view, want) {
			t.Errorf("board view lacks %q:\n%s", want, view)
		}
	}
	if ms := SearchBoard(st, nil, "ERROR"); len(ms) == 0 || !strings.Contains(ms[0].Note, "carried over from session "+src.ID) {
		t.Errorf("search matches %+v", ms)
	}

	if err := RunDraft(ctx, e.db, cp.ID, "person (test)", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	res2 := e.runSession(t, f, cp.ID)
	if res2.Outcome != OutcomeGoalMet || res2.Answer != "the ids are 7 and 14" {
		t.Fatalf("copy: %+v", res2)
	}
	if len(firsts) != 1 {
		t.Fatalf("seeded first wake seen %d times", len(firsts))
	}
	w := firsts[0]
	for _, want := range []string{
		"CARRIED OVER: this session was copied from session " + src.ID,
		"It starts with 1 findings and 1 finished tasks carried over",
		"- Goal 1 (goal_met): How many ERROR lines are in api.log?",
		"Its answer: " + res1.Answer,
		"- T1 (done): count errors",
		"Search the board (search_board) before adding a task",
		"- Tasks: 0 issued of at most 1, 1 left.",
		"started with work carried over from session " + src.ID,
	} {
		if !strings.Contains(w, want) {
			t.Errorf("the copy's first wake lacks %q:\n%s", want, w)
		}
	}
	if strings.Contains(w, "FOLLOW-ON GOAL") {
		t.Errorf("a seeded copy is not a follow-on goal:\n%s", w)
	}
	tasks, _ := e.db.SessionTasks(ctx, cp.ID)
	if len(tasks) != 2 || tasks[0].ID != "T1" || !tasks[0].Carried() || tasks[1].ID != "T2" || tasks[1].Carried() || tasks[1].Goal != 1 {
		t.Fatalf("copy tasks %+v", tasks)
	}
	fs, _ := e.db.SessionFindings(ctx, cp.ID)
	if len(fs) != 2 || fs[0].ID != "F1" || !fs[0].Carried() || fs[1].ID != "F2" || fs[1].Carried() {
		t.Fatalf("copy findings %+v", fs)
	}
	// Rounds are the copy's own.
	rounds, _ := goalRounds(ctx, e.db, cp.ID, goalRun{cur: store.Goal{N: 1}})
	for _, r := range rounds {
		for _, tk := range r.Tasks {
			if tk.ID == "T1" {
				t.Fatalf("a carried task is in the copy's rounds: %+v", rounds)
			}
		}
	}
	// The source is not changed.
	after, _ := e.db.SessionEvents(ctx, src.ID, 0, 0)
	if len(after) != len(srcEvents) {
		t.Fatalf("source events %d, were %d", len(after), len(srcEvents))
	}
	if ts, _ := e.db.SessionTasks(ctx, src.ID); len(ts) != 1 {
		t.Fatalf("source tasks %+v", ts)
	}
	stat, _ := LoadStatus(ctx, e.db, cp.ID, 0)
	if stat.Seed == nil || !strings.Contains(FormatStatus(stat), "Seeded from session "+src.ID) {
		t.Fatalf("status:\n%s", FormatStatus(stat))
	}
}

// A seeded copy's goal is the source's current goal: a follow-on goal's
// text, without goal 1's success criteria; a changed goal replaces it; a
// draft never run has no board to copy.
func TestSeededCopyGoal(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var mu sync.Mutex
	var firsts []string
	f := &fake{planner: twoGoalPlanner(&firsts, &mu), worker: diligentWorker}
	cfg := e.config(func(c *Config) {
		c.Workers = 1
		c.WakeRule = WakeQueueEmpty
		c.SuccessCriteria = []string{"names the count"}
	})
	_, src := e.runFast(t, f, "count errors", cfg, nil)
	if _, err := e.db.AddGoal(ctx, src.ID, "and the ids", "person", "", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	// A goal not yet run is not the current goal.
	cp, seed, err := CopySeeded(ctx, e.db, src.ID, "person", SeedOptions{}, store.Actor{Agent: "test"})
	if err != nil || cp.Goal != "count errors" || len(seed.Goals) != 1 {
		t.Fatalf("before goal 2 runs: %+v %+v %v", cp, seed, err)
	}
	e.startGoal(t, f, src.ID)
	cp, seed, err = CopySeeded(ctx, e.db, src.ID, "person", SeedOptions{}, store.Actor{Agent: "test"})
	if err != nil || cp.Goal != "and the ids" || len(seed.Goals) != 2 || seed.Goals[1].Answer == "" {
		t.Fatalf("after goal 2: %+v %+v %v", cp, seed, err)
	}
	if c, _ := ParseConfig(cp.ConfigJSON); len(c.SuccessCriteria) != 0 {
		t.Fatalf("a follow-on goal's copy kept goal 1's criteria: %v", c.SuccessCriteria)
	}
	cp, _, err = CopySeeded(ctx, e.db, src.ID, "person", SeedOptions{Goal: "try it with grep"}, store.Actor{Agent: "test"})
	if err != nil || cp.Goal != "try it with grep" {
		t.Fatalf("changed goal: %+v %v", cp, err)
	}
	if _, _, err := CopySeeded(ctx, e.db, cp.ID, "person", SeedOptions{}, store.Actor{Agent: "test"}); !errors.Is(err, store.ErrDraft) {
		t.Fatalf("copy of a draft: %v", err)
	}
}

// The chat agent makes a seeded copy only with the person's words, and it
// counts against the conversation's draft caps as post_goal does.
func TestChatCopySession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cfg := e.config(nil)
	sess, err := CreateSession(ctx, e.db, "map the repo", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	c := &Chat{DB: e.chatDB(), Config: cfg}
	e.chatRun("chat-run")
	tools := c.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "chat-run"})
	cp := func(input string) (string, bool) { return call(t, find(tools, "copy_session"), input) }
	if out, isErr := cp(`{"session_id":"` + sess.ID + `"}`); !isErr || !strings.Contains(out, "person_said") {
		t.Fatalf("no person_said: %s", out)
	}
	out, isErr := cp(`{"session_id":"` + sess.ID + `","goal":"map it with grep","person_said":"try that again with grep"}`)
	if isErr || !strings.Contains(out, "Created DRAFT session") || !strings.Contains(out, "is not changed") {
		t.Fatalf("copy: %s", out)
	}
	all, _, drafts, err := c.conversationSessions(ctx, "chat-run")
	if err != nil || len(all) != 1 || len(drafts) != 1 {
		t.Fatalf("the copy is not counted: %v %v %v", all, drafts, err)
	}
	sd, ok, _ := e.db.SessionSeed(ctx, drafts[0])
	if !ok || sd.PersonSaid != "try that again with grep" || sd.By != ChatBy("chat-run") {
		t.Fatalf("seed %+v", sd)
	}
	if s := mustSession(t, e.db, drafts[0]); s.Goal != "map it with grep" {
		t.Fatalf("goal %q", s.Goal)
	}
	// The per-message cap is shared with post_goal.
	lim := c.Limits.Normalized()
	for i := 1; i < lim.MaxGoalsPerTurn; i++ {
		if out, isErr := call(t, find(tools, "post_goal"), fmt.Sprintf(`{"goal":"goal %d"}`, i)); isErr {
			t.Fatalf("post %d: %s", i, out)
		}
	}
	if out, isErr := cp(`{"session_id":"` + sess.ID + `","person_said":"again"}`); !isErr || !strings.Contains(out, "refused") {
		t.Fatalf("over the per-message cap: %s", out)
	}
	if !strings.Contains(ChatSystem(), "copy_session") {
		t.Fatal("the chat prompt does not mention copy_session")
	}
}
