package board

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
)

// wakes records the first message of every planner wake, in order.
type wakes struct {
	mu   sync.Mutex
	msgs []string
}

func (w *wakes) add(first string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, first)
	return len(w.msgs)
}

func (w *wakes) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string{}, w.msgs...)
}

// The new defaults: the planner wakes on task completion and plans in
// rounds, and workers see the whole board.
func TestNewBoardDefaults(t *testing.T) {
	d := Defaults()
	if d.WakeRule != WakeOnCompletion || d.WorkerVisibility != VisAll || d.Limits.MaxPlannerWakes != 30 || time.Duration(d.WakeSettle) != 5*time.Second {
		t.Fatalf("defaults %+v", d)
	}
	for workers, want := range map[int]int{1: 4, 2: 4, 4: 4, 6: 6} {
		c := Defaults()
		c.Root, c.Workers = "/x", workers
		if n, err := c.Normalize(); err != nil || n.Limits.MaxTasksPerWake != want {
			t.Errorf("workers %d: per-wake cap %d %v, want %d", workers, n.Limits.MaxTasksPerWake, err, want)
		}
	}
	for _, rule := range []string{WakeNewFacts, WakeQueueEmpty, WakeEveryCompletion, WakeEveryN} {
		c := Defaults()
		c.Root, c.WakeRule = "/x", rule
		if _, err := c.Normalize(); err != nil {
			t.Errorf("%s: %v", rule, err)
		}
	}
	c := Defaults()
	c.Root, c.WakeSettle = "/x", Duration(2*time.Minute)
	if _, err := c.Normalize(); err == nil || !strings.Contains(err.Error(), "wake_settle") {
		t.Fatalf("a 2m settle window: %v", err)
	}
}

// Completions that land together give one wake, which shows every fact new
// since the planner last looked, findings of a task still running included
// (marked so). A finding alone does not wake the planner.
func TestCompletionWakeShowsAllNewFacts(t *testing.T) {
	e := newEnv(t)
	var seen wakes
	release := make(chan struct{})
	var once sync.Once
	f := &fake{}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		switch seen.add(first) {
		case 1:
			return addTasks("count api.log", "count db.log", "count app.log")
		case 2:
			once.Do(func() { close(release) })
			return text("keeping the plan")
		}
		return tools_(tc{"finish_goal", `{"summary":"done"}`})
	}
	f.worker = func(first string, n int, _ llm.CompletionRequest) turn {
		switch id := taskOf(first); {
		case id == "T1" && n == 0:
			return tools_(tc{"post_finding", `{"headline":"a fact","text":"api.log has 7 ERROR lines"}`}, tc{"post_finding", `{"headline":"a fact","text":"first at 10:02"}`},
				tc{"post_finding", `{"headline":"a fact","text":"last at 11:40"}`})
		case id == "T1" && n == 1:
			return tools_(tc{"complete_task", `{"status":"done","result":"7 ERROR lines in api.log"}`})
		case id == "T2" && n == 0:
			return tools_(tc{"post_finding", `{"headline":"a fact","text":"db.log mentions api.log twice"}`})
		case id == "T2" && n == 1:
			<-release // T2 is still running when the completion wake comes
			return tools_(tc{"complete_task", `{"status":"done","result":"db.log: 3"}`})
		case id == "T3" && n == 0:
			return tools_(tc{"complete_task", `{"status":"done","result":"app.log: none"}`})
		}
		return text("done")
	}
	res, _ := e.runFast(t, f, "count errors", e.config(func(c *Config) {
		c.Workers, c.MaxConcurrentCalls, c.WakeSettle = 3, 4, Duration(150*time.Millisecond)
	}), nil)
	msgs := seen.all()
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 3 || len(msgs) != 3 {
		t.Fatalf("result %+v, %d wakes", res, len(msgs))
	}
	w2 := msgs[1]
	for _, want := range []string{"Why you were woken: tasks finished.", "NEW SINCE YOU LAST LOOKED (read these first).",
		"Tasks finished (2):", "- T1 done by worker-", "7 ERROR lines in api.log", "app.log: none",
		"Findings (4):", "on T1 (that task is done):", "api.log has 7 ERROR lines",
		"on T2 (that task is still in progress (worker-", "db.log mentions api.log twice",
		"- come back: T1 done, T3 done", "- still out: T2 still in progress"} {
		if !strings.Contains(w2, want) {
			t.Fatalf("wake 2 lacks %q:\n%s", want, w2)
		}
	}
	w3 := msgs[2]
	if strings.Contains(w3, "api.log has 7 ERROR lines") || !strings.Contains(w3, "Tasks finished (1):") || !strings.Contains(w3, "db.log: 3") {
		t.Fatalf("wake 3 should show only what is new:\n%s", w3)
	}
}

// A task completing wakes the planner, which sees a finding of a task still
// running and invalidates that task with a replacement: its worker is
// stopped at once, its finding stays marked as from an invalidated task,
// and the tasks are linked both ways.
func TestInvalidateRunningTaskOnTheStrengthOfItsFinding(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen wakes
	var workerView atomic.Value
	f := &fake{}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		switch seen.add(first) {
		case 1:
			return addTasks("count errors in every log", "find which logs are in scope")
		case 2:
			if !strings.Contains(first, "on T1 (that task is still in progress") || !strings.Contains(first, "only api.log is in scope") {
				return text("I cannot see T1's finding")
			}
			return tools_(tc{"invalidate_task", `{"task_id":"T1","reason":"F1 shows only api.log matters",` +
				`"replacement":{"title":"count errors in api.log","detail":"api.log only","calls":8}}`})
		}
		return tools_(tc{"finish_goal", `{"summary":"7"}`})
	}
	f.worker = func(first string, n int, _ llm.CompletionRequest) turn {
		switch taskOf(first) {
		case "T1":
			if n == 0 {
				return tools_(tc{"post_finding", `{"headline":"a fact","text":"only api.log is in scope"}`})
			}
			return blockTurn // works on until stopped
		case "T2":
			if n == 0 {
				time.Sleep(50 * time.Millisecond) // after T1's finding
			}
		case "T3":
			workerView.Store(first)
		}
		return diligentWorker(first, n, llm.CompletionRequest{})
	}
	res, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) { c.Workers, c.MaxConcurrentCalls = 2, 3 }), nil)
	if res.Outcome != OutcomeGoalMet || res.PlannerWakes != 3 {
		t.Fatalf("result %+v", res)
	}
	t1, _ := e.db.GetTask(ctx, sess.ID, "T1")
	t3, _ := e.db.GetTask(ctx, sess.ID, "T3")
	if t1.Status != store.TaskInvalidated || t1.InvalidBy != "planner wake 2" || t1.InvalidReason != "F1 shows only api.log matters" ||
		t1.ReplacedBy != "T3" || t1.Result != "" || t3.Replaces != "T1" || t3.Status != store.TaskDone || t3.Round != 2 || t1.Round != 1 {
		t.Fatalf("T1 %+v\nT3 %+v", t1, t3)
	}
	// T1's worker run ended (stopped) before T3 was completed.
	evs, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	var stoppedAt, t3DoneAt int64
	for _, ev := range evs {
		if ev.Type == EventRunEnded && strings.Contains(ev.DataJSON, `"task_id":"T1"`) && stoppedAt == 0 {
			stoppedAt = ev.Seq
		}
		if ev.Type == store.EventTaskCompleted && strings.Contains(ev.DataJSON, `"task_id":"T3"`) {
			t3DoneAt = ev.Seq
		}
	}
	if stoppedAt == 0 || t3DoneAt == 0 || stoppedAt > t3DoneAt {
		t.Fatalf("T1's run ended at %d, T3 completed at %d", stoppedAt, t3DoneAt)
	}
	fs, _ := e.db.SessionFindings(ctx, sess.ID)
	if len(fs) < 1 || fs[0].TaskID != "T1" || fs[0].Retracted() {
		t.Fatalf("findings %+v", fs)
	}
	view, _ := workerView.Load().(string)
	for _, want := range []string{"T1 [invalidated]", "(replaced by T3)", "invalidated by planner wake 2 because: F1 shows only api.log matters",
		"on T1 (from invalidated task T1", "count errors in api.log (replaces T1) <- your task"} {
		if !strings.Contains(view, want) {
			t.Fatalf("worker view lacks %q:\n%s", want, view)
		}
	}
}

// When the planner invalidates every task and adds nothing, the session
// ends cleanly: it is woken once with nothing open, and a wake that neither
// adds a task nor finishes ends it as no progress.
func TestEveryTaskInvalidatedEndsCleanly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen wakes
	f := &fake{}
	f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		switch seen.add(first) {
		case 1:
			return addTasks("a", "b")
		case 2:
			return tools_(tc{"invalidate_task", `{"task_id":"T1","reason":"wrong premise"}`}, tc{"invalidate_task", `{"task_id":"T2","reason":"wrong premise"}`})
		}
		return text("nothing to do")
	}
	f.worker = func(first string, n int, _ llm.CompletionRequest) turn {
		if n == 0 && taskOf(first) == "T1" {
			return tools_(tc{"post_finding", `{"headline":"a fact","text":"the premise is wrong"}`})
		}
		return blockTurn
	}
	// new_facts (not the default): T1's finding alone wakes the planner.
	res, sess := e.runFast(t, f, "g", e.config(func(c *Config) { c.Workers, c.MaxConcurrentCalls, c.WakeRule = 2, 3, WakeNewFacts }), nil)
	msgs := seen.all()
	if res.Outcome != OutcomeNoProgress || res.PlannerWakes != 3 || !strings.Contains(msgs[2], "no task is open or being worked on") {
		t.Fatalf("result %+v", res)
	}
	c, _ := e.db.CountTasks(ctx, sess.ID)
	if c.Invalidated != 2 || c.Active() != 0 || c.Claimed != 0 {
		t.Fatalf("counts %+v", c)
	}
}

// Under rounds the last allowed wake is kept for when the work settles
// and tells the planner to finish; a planner that does finishes, one that
// does not ends the session at the wake limit at once.
func TestWakeLimitUnderRoundsGivesALastChance(t *testing.T) {
	for _, finishes := range []bool{true, false} {
		e := newEnv(t)
		var seen wakes
		f := &fake{worker: diligentWorker, delay: 15 * time.Millisecond}
		f.planner = func(first string, n int, _ llm.CompletionRequest) turn {
			if n > 0 {
				return text("ok")
			}
			if seen.add(first) == 1 {
				return addTasks("a", "b", "c", "d")
			}
			if finishes && strings.Contains(first, "THIS IS YOUR LAST WAKE") {
				return tools_(tc{"finish_goal", `{"summary":"what the board shows"}`})
			}
			return text("keeping the plan")
		}
		res, sess := e.runFast(t, f, "g", e.config(func(c *Config) { c.Workers, c.Limits.MaxPlannerWakes = 1, 3; c.Limits.SetClosing(0) }), nil)
		msgs := seen.all()
		if len(msgs) != 3 || !strings.Contains(msgs[1], "tasks finished") || !strings.Contains(msgs[2], "THIS IS YOUR LAST WAKE") ||
			!strings.Contains(msgs[2], "no task is open or being worked on") || strings.Contains(msgs[1], "LAST WAKE") {
			t.Fatalf("finishes=%v: %d wakes; last:\n%s", finishes, len(msgs), msgs[len(msgs)-1])
		}
		if finishes && res.Outcome != OutcomeGoalMet {
			t.Fatalf("result %+v", res)
		}
		if !finishes && (res.Outcome != OutcomeLimitPlannerWakes || !strings.Contains(res.Detail, "last wake did not finish")) {
			t.Fatalf("result %+v", res)
		}
		c, _ := e.db.CountTasks(context.Background(), sess.ID)
		if c.Done != 4 {
			t.Fatalf("finishes=%v: counts %+v", finishes, c)
		}
	}
}

// search_board finds findings, task results and the goal's answer; a
// retracted finding leaves search and the workers' view, and the planner
// sees one line for it.
func TestSearchBoardAndRetract(t *testing.T) {
	ctx := context.Background()
	e, b := boardFor(t, nil)
	p := &Agent{Role: RolePlanner, Name: "planner", RunID: "run-p", Wake: 2}
	w := &Agent{Role: RoleWorker, Name: "worker-1", RunID: "run-w"}
	t1, _ := e.db.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: "count api.log errors"}, 0, store.Actor{Agent: "planner"})
	e.db.ClaimTask(ctx, b.SessionID, t1.ID, "worker-1", store.Actor{Agent: "worker-1"})
	w.TaskID = t1.ID
	call(t, find(b.WorkerTools(w), "post_finding"), `{"headline":"a fact","text":"api.log has 7 ERROR lines, first at 10:02"}`)
	call(t, find(b.WorkerTools(w), "post_finding"), `{"headline":"a fact","text":"api.log has 9 ERROR lines (miscounted)"}`)
	call(t, find(b.WorkerTools(w), "post_finding"), `{"headline":"a fact","text":"db.log is empty"}`)
	call(t, find(b.WorkerTools(w), "complete_task"), `{"status":"done","result":"7 ERROR lines in api.log"}`)

	out, isErr := call(t, find(b.WorkerTools(w), "search_board"), `{"query":"api.log ERROR"}`)
	if isErr || !strings.Contains(out, "3 match(es)") || !strings.Contains(out, "finding F1 on T1 by worker-1") ||
		!strings.Contains(out, "task result T1 by worker-1") || strings.Contains(out, "db.log is empty") {
		t.Fatalf("search:\n%s", out)
	}
	if out, _ := call(t, find(b.PlannerTools(p), "retract_finding"), `{"finding_id":"F2","reason":"F1 and T1 agree on 7"}`); out != "Retracted finding F2." {
		t.Fatal(out)
	}
	out, _ = call(t, find(b.WorkerTools(w), "search_board"), `{"query":"miscounted"}`)
	if !strings.Contains(out, "Nothing on the board matches") {
		t.Fatalf("a retracted finding was found:\n%s", out)
	}
	wv, _, _ := b.View(ctx, b.Config.WorkerVisibility, Viewer{Role: RoleWorker, Name: "worker-2"})
	pv, _, _ := b.View(ctx, b.Config.PlannerVisibility, Viewer{Role: RolePlanner, Name: "planner"})
	if strings.Contains(wv, "miscounted") || strings.Contains(wv, "F2") || !strings.Contains(wv, "result:") {
		t.Fatalf("worker view:\n%s", wv)
	}
	if !strings.Contains(pv, "RETRACTED FINDINGS (1; do not rely on them):\n- F2 retracted: F1 and T1 agree on 7") || strings.Contains(pv, "miscounted") {
		t.Fatalf("planner view:\n%s", pv)
	}
	// The goal's answer is searchable; an invalidated task's result is
	// marked as not its answer.
	call(t, find(b.PlannerTools(p), "finish_goal"), `{"summary":"There are 7 ERROR lines in api.log."}`)
	call(t, find(b.PlannerTools(p), "invalidate_task"), `{"task_id":"T1","reason":"recount"}`)
	out, _ = call(t, find(b.ReviewerTools(&Agent{Role: RoleReviewer, Name: "reviewer"}), "search_board"), `{"query":"7 error"}`)
	if !strings.Contains(out, "goal answer answer by planner") || !strings.Contains(out, "this result is not its answer") ||
		!strings.Contains(out, "from invalidated task T1") {
		t.Fatalf("search after invalidation:\n%s", out)
	}
	for in, want := range map[string]string{
		`{"query":""}`:                                 "query is required",
		`{"query":"x","limit":3}`:                      "unknown field",
		`{"query":"` + strings.Repeat("a", 301) + `"}`: "limit is 300",
	} {
		if out, isErr := call(t, find(b.WorkerTools(w), "search_board"), in); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: %s", in, out)
		}
	}
	for in, want := range map[string]string{
		`{"task_id":"T1","reason":"x"}`:                  "already invalidated",
		`{"task_id":"T9","reason":"x"}`:                  "no task",
		`{"task_id":"zz","reason":"x"}`:                  "not a task id",
		`{"task_id":"T1"}`:                               "reason is required",
		`{"task_id":"T1","reason":"x","replacement":{}}`: "replacement.title is required",
		`{"finding_id":"F2","reason":"x"}`:               "",
	} {
		name := "invalidate_task"
		if strings.Contains(in, "finding_id") {
			name, want = "retract_finding", "already retracted"
		}
		if out, isErr := call(t, find(b.PlannerTools(p), name), in); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s %s: %s", name, in, out)
		}
	}
}

// A first wake that tries to post 16 tasks is held to the per-wake cap
// (max(4, workers)); a later wake adds the next round once facts are back;
// the session ends when that round returns and the planner finishes. Rounds
// are recorded: which wake added which tasks, with the round notes.
func TestRoundsCapAndNextRound(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var seen wakes
	var round2 atomic.Bool
	var refused atomic.Value
	f := &fake{worker: diligentWorker}
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		if n == 1 && seen.len() == 1 {
			refused.Store(fmt.Sprint(req.Messages))
		}
		if n > 0 {
			return text("ok")
		}
		w := seen.add(first)
		total, open, claimed, _, _ := boardCounts(first)
		switch {
		case w == 1:
			calls := []tc{{"note_round", `{"note":"round 1: find which logs exist and what they hold"}`}}
			for i := 1; i <= 16; i++ {
				calls = append(calls, tc{"add_task", fmt.Sprintf(`{"title":"part %d","detail":"look at api.log","calls":6}`, i)})
			}
			return tools_(calls...)
		case !round2.Load() && total > 0:
			round2.Store(true)
			return tools_(tc{"note_round", `{"note":"round 2: count the errors the first round located"}`},
				tc{"add_task", `{"title":"count in api.log","parent_task_id":"T1","calls":6}`}, tc{"add_task", `{"title":"count in db.log","parent_task_id":"T2","calls":6}`})
		case round2.Load() && open+claimed == 0:
			return tools_(tc{"finish_goal", `{"summary":"7 and 3"}`})
		}
		return text("waiting for the round")
	}
	res, sess := e.runFast(t, f, "count errors", e.config(func(c *Config) { c.Workers = 2 }), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	if got, _ := refused.Load().(string); strings.Count(got, "max_tasks_per_wake 4") != 12 || !strings.Contains(got, "wait for their results") {
		t.Fatalf("the planner was not told why 12 tasks were refused:\n%s", clipText(got, 3000))
	}
	rounds, err := SessionRounds(ctx, e.db, sess.ID)
	if err != nil || len(rounds) != 2 || len(rounds[0].Tasks) != 4 || rounds[0].Wake != 1 || len(rounds[1].Tasks) != 2 ||
		!strings.HasPrefix(rounds[0].Note, "round 1:") || !strings.HasPrefix(rounds[1].Note, "round 2:") {
		t.Fatalf("rounds %+v %v", rounds, err)
	}
	msgs := seen.all()
	var w2 string
	for _, m := range msgs[1:] {
		if strings.Contains(m, "ROUNDS: 1 so far. The last round was added by wake 1 (\"round 1: find which logs exist and what they hold\").") {
			w2 = m
			break
		}
	}
	if w2 == "" || !strings.Contains(w2, "- come back: T") || !strings.Contains(w2, "[round 1]") {
		t.Fatalf("no wake showed round 1's status:\n%s", msgs[1])
	}
	// How large a wake is: the lean message against the full board view the
	// old rules send, for the final board.
	st, _ := e.db.GetBoard(ctx, sess.ID)
	full := RenderBoard(st, VisAll, Viewer{Role: RolePlanner})
	sizes := []int{}
	for _, m := range msgs {
		sizes = append(sizes, len(m))
	}
	t.Logf("planner wake messages (chars): %v; the full board view of the final board: %d chars", sizes, len(full))
}

func (w *wakes) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.msgs)
}

// The lean wake against the full board view, on a board shaped like a
// real run: 16 tasks done with a 1500-character result and two
// 600-character findings each, of which two tasks and their findings are
// new since the planner last looked.
func TestLeanWakeSize(t *testing.T) {
	st := store.BoardState{Session: store.Session{ID: "S1"}}
	var fresh []store.Event
	para := func(n int) string { return strings.Repeat("word ", n/5) }
	for i := 1; i <= 16; i++ {
		id := fmt.Sprintf("T%d", i)
		st.Tasks = append(st.Tasks, store.Task{ID: id, Title: "look at part " + id, Detail: para(300), Status: store.TaskDone,
			ClaimedBy: "worker-1", Result: para(1500), Round: 1 + (i-1)/4})
		for j := 1; j <= 2; j++ {
			fid := fmt.Sprintf("F%d", len(st.Findings)+1)
			st.Findings = append(st.Findings, store.Finding{ID: fid, TaskID: id, Author: "worker-1", Text: para(600), RefsJSON: "[]"})
			if i > 14 {
				fresh = append(fresh, store.Event{Type: store.EventFindingPosted, DataJSON: fmt.Sprintf(`{"finding_id":%q,"task_id":%q}`, fid, id)})
			}
		}
		if i > 14 {
			fresh = append(fresh, store.Event{Type: store.EventTaskCompleted, DataJSON: fmt.Sprintf(`{"task_id":%q,"status":"done"}`, id)})
		}
	}
	lean := RenderPlannerWake(st, Rounds(st.Tasks, nil), fresh, VisAll)
	full := RenderBoard(st, VisAll, Viewer{Role: RolePlanner})
	t.Logf("lean wake %d chars, full board view %d chars", len(lean), len(full))
	if len(lean)*4 > len(full) {
		t.Fatalf("the lean wake (%d) is not a quarter of the full view (%d)", len(lean), len(full))
	}
}

// The per-wake cap holds only a planner wake under the round-based rules:
// not a worker's add_task, not the old rules, and each wake starts afresh.
func TestPerWakeCapScope(t *testing.T) {
	_, b := boardFor(t, func(c *Config) { c.Limits.MaxTasksPerWake = 2; c.WorkersMayAddTasks = true })
	add := func(a *Agent, title string) (string, bool) {
		var ts = b.PlannerTools(a)
		if a.Role == RoleWorker {
			ts = b.WorkerTools(a)
		}
		return call(t, find(ts, "add_task"), `{"title":"`+title+`","calls":5}`)
	}
	p1 := &Agent{Role: RolePlanner, Name: "planner", Wake: 1}
	add(p1, "a")
	add(p1, "b")
	if out, isErr := add(p1, "c"); !isErr || !strings.Contains(out, "max_tasks_per_wake 2") {
		t.Fatalf("third task of a wake: %s", out)
	}
	if out, isErr := call(t, find(b.PlannerTools(p1), "invalidate_task"), `{"task_id":"T1","reason":"x","replacement":{"title":"a2","calls":5}}`); !isErr || !strings.Contains(out, "max_tasks_per_wake") {
		t.Fatalf("a replacement over the cap: %s", out)
	}
	if out, isErr := add(&Agent{Role: RolePlanner, Name: "planner", Wake: 2}, "c"); isErr {
		t.Fatalf("a new wake: %s", out)
	}
	w := &Agent{Role: RoleWorker, Name: "worker-1", TaskID: "T1"}
	for _, title := range []string{"w1", "w2", "w3"} {
		if out, isErr := add(w, title); isErr {
			t.Fatalf("worker add: %s", out)
		}
	}
	if out, isErr := call(t, find(b.PlannerTools(p1), "note_round"), `{"note":""}`); !isErr || !strings.Contains(out, "note is required") {
		t.Fatalf("empty note: %s", out)
	}
	_, old := boardFor(t, func(c *Config) { c.Limits.MaxTasksPerWake = 1; c.WakeRule = WakeQueueEmpty })
	q := &Agent{Role: RolePlanner, Name: "planner", Wake: 1}
	for _, title := range []string{"a", "b", "c"} {
		if out, isErr := call(t, find(old.PlannerTools(q), "add_task"), `{"title":"`+title+`","calls":5}`); isErr {
			t.Fatalf("queue_empty is not capped per wake: %s", out)
		}
	}
	if find(old.PlannerTools(q), "note_round") != nil {
		t.Fatal("note_round offered without rounds")
	}
}
