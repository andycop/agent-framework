package board

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// wakesOf reads a session's wakes as the viewer does.
func (e *env) wakesOf(t *testing.T, id string) []Wake {
	t.Helper()
	ctx := context.Background()
	evs, cut, err := e.db.ActivityEvents(ctx, id, WakeEvents...)
	if err != nil {
		t.Fatal(err)
	}
	st, err := e.db.GetBoard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	goals, _ := e.db.SessionGoals(ctx, id)
	notes, _ := e.db.SessionEventsOfTypes(ctx, id, 0, 0, EventRoundNoted)
	return WakesOf(evs, RoundsByGoal(st.Tasks, notes, goals), cut)
}

// A late answer that comes when no task has ended wakes the planner, and that
// is the reason given: not "tasks finished", as it was recorded once.
func TestLateAnswerIsTheReason(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.db.UseWeb(&siteFake{page: web.Page{Status: 200, Type: "text/plain", Text: "p"}})
	release := make(chan struct{})
	var mu sync.Mutex
	var msgs []string
	planner := func(msg string, n int, _ llm.CompletionRequest) turn {
		if n > 0 {
			return text("ok")
		}
		mu.Lock()
		msgs = append(msgs, msg)
		mu.Unlock()
		total, open, claimed, _, _ := boardCounts(msg)
		if total == 0 {
			return addTasks("one", "two")
		}
		if open+claimed == 0 {
			return tools_(tc{"update_report", `{"report":"r","uses":["f1","F9"]}`}, tc{"finish_goal", `{"summary":"done","uses":["F1"]}`})
		}
		return text("waiting")
	}
	worker := func(msg string, n int, _ llm.CompletionRequest) turn {
		switch {
		case n > 1:
			return text("ok")
		case strings.Contains(msg, "YOUR TASK (T2)"):
			if n == 0 {
				<-release
			}
			return tools_(tc{"complete_task", `{"status":"done","result":"r","used":["F1"]}`})
		case !strings.Contains(msg, "QUESTIONS PUT TO THE PERSON"):
			return tools_(tc{"ask_site", `{"site":"ripe.test","why":"w","evidence":"https://example.org/"}`})
		case n == 0:
			return tools_(tc{"post_finding", `{"headline":"a fact","text":"a longer fact"}`})
		}
		return tools_(tc{"complete_task", `{"status":"done","result":"r"}`})
	}
	res, sess := e.runFast(t, &fake{planner: planner, worker: worker}, "g", e.config(func(c *Config) {
		c.SetSites([]string{"example.org"})
		c.Escalation.Unanswered = UnansweredDefaultAfter
		c.Escalation.DecisionWait = Duration(200 * time.Millisecond)
		c.MaxConcurrentCalls = 4
	}), func(id string) {
		defer close(release)
		waitEvent(t, e.db, id, EventPlannerWoken, 2)
		if _, err := e.db.AnswerDecision(ctx, id, "D1", store.SiteAllow, "", "Andy", store.Actor{Agent: "person"}); err != nil {
			t.Error(err)
		}
		waitEvent(t, e.db, id, EventPlannerWoken, 3)
	})
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("%+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	ws := e.wakesOf(t, sess.ID)
	if len(ws) != 4 || len(msgs) != 4 {
		t.Fatalf("%d wakes, %d messages", len(ws), len(msgs))
	}
	causes := [][]WakeCause{{{CauseStarted, []string{}}}, {{CauseTask, []string{"T1"}}}, {{CauseAnsweredLate, []string{"D1"}}}, {{CauseIdle, []string{}}}}
	for i, w := range ws {
		if !reflect.DeepEqual(w.Causes, causes[i]) || !w.ReasonHolds || w.EndReason != "completed" || w.Calls == 0 || w.Ended.IsZero() {
			t.Errorf("wake %d: %+v, want causes %+v", i+1, w, causes[i])
		}
		wantAll(t, "the message", msgs[i], w.Reason)
	}
	if r := ws[2].Reason; strings.Contains(r, "tasks finished") || !strings.Contains(r, `decision D1 (the website ripe.test), whose default had applied, now has a late answer from Andy: "allow"`) {
		t.Errorf("reason %q", r)
	}
	if ws[1].Reason != "tasks finished" || ws[3].Reason != "no task is open or being worked on" {
		t.Errorf("%q, %q", ws[1].Reason, ws[3].Reason)
	}
	c := ws[1].Changed
	if !slices.Equal(c.TasksDone, []string{"T1"}) || !slices.Equal(c.Findings, []string{"F1"}) || !slices.Equal(c.Reopened, []string{"T1"}) || len(c.Renewed) != 1 ||
		!reflect.DeepEqual(c.Decisions, []DecisionMoved{{"D1", "T1", "timed_out", store.SiteRefuse, ""}}) || !c.Since.Equal(ws[0].Started) {
		t.Errorf("changed before wake 2: %+v", c)
	}
	if c := ws[2].Changed; len(c.TasksDone)+len(c.TasksFailed)+len(c.Findings) != 0 || !reflect.DeepEqual(c.Decisions, []DecisionMoved{{"D1", "T1", "answered_late", store.SiteAllow, "Andy"}}) {
		t.Errorf("changed before wake 3: %+v", c)
	}
	if d := ws[0].Decided; len(d.TasksAdded) != 2 || d.TasksAdded[0].ID != "T1" || d.TasksAdded[0].Calls != 10 || d.TasksAdded[0].Uses != nil || ws[0].Round != 1 {
		t.Errorf("wake 1 decided %+v", d)
	}
	if d := ws[3].Decided; d.Goal != "met" || !slices.Equal(d.Reports, []int{1}) || len(d.TasksAdded) != 0 {
		t.Errorf("wake 4 decided %+v", d)
	}

	// What it was shown of the budget: its share given to two tasks in the
	// first wake is set aside by the second.
	b := ws[2].Budget
	cfg, _ := ParseConfig(sess.ConfigJSON)
	if ws[0].Budget == nil || ws[0].Budget.WorkSpent != 0 || b == nil || b.WorkTotal != cfg.Limits.MaxModelCalls || b.WorkSpent == 0 || b.WorkReserved == 0 ||
		b.WorkFree != b.WorkTotal-b.WorkSpent-b.WorkReserved || b.Tasks != 2 || b.FetchesLeft == nil || b.MaxLookups == nil {
		t.Errorf("budgets %+v, %+v", ws[0].Budget, b)
	}

	// What each rests on. An id of nothing is left out, and nothing is lost.
	t2, _ := e.db.GetTask(ctx, sess.ID, "T2")
	t1, _ := e.db.GetTask(ctx, sess.ID, "T1")
	if !slices.Equal(t2.Used, []string{"F1"}) || t1.Used != nil {
		t.Errorf("used: %v, %v", t1.Used, t2.Used)
	}
	goals, _ := e.db.SessionGoals(ctx, sess.ID)
	evs, _ := e.db.SessionEvents(ctx, sess.ID, 0, 0)
	if g := WithGoalAnswers(goals, evs)[0]; !slices.Equal(g.AnswerUses, []string{"F1"}) || !slices.Equal(g.ReportUses, []string{"F1"}) || g.Answer != "done" {
		t.Errorf("%+v", g)
	}
}

// What wakes the planner under the round rules is said for each of the things
// it hears of, and for several at once.
func TestDueWake(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	add := func(typ, data string) {
		t.Helper()
		if _, err := e.db.AppendEvent(ctx, store.Event{SessionID: "S1", Type: typ, DataJSON: data}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}); err != nil {
		t.Fatal(err)
	}
	s := &session{db: e.db, sess: store.Session{ID: "S1"}, cfg: e.config(nil)}
	check := func(text string, causes ...WakeCause) {
		t.Helper()
		if r, err := s.dueWake(ctx); err != nil || r.text != text || !reflect.DeepEqual(r.causes, causes) {
			t.Errorf("%q %+v %v, want %q %+v", r.text, r.causes, err, text, causes)
		}
	}
	s.hear(CauseSiteChanged, "Andy changed their answer", "D2")
	check("Andy changed their answer", WakeCause{CauseSiteChanged, []string{"D2"}})
	add(store.EventTaskCompleted, `{"task_id":"T1","status":"done"}`)
	add(store.EventTaskAutoCompleted, `{"task_id":"T3"}`)
	add(store.EventFindingPosted, `{"finding_id":"F1","task_id":"T1"}`)
	check("tasks finished; Andy changed their answer", WakeCause{CauseTask, []string{"T1", "T3"}}, WakeCause{CauseSiteChanged, []string{"D2"}})
	s.due = wakeReason{}
	check("tasks finished", WakeCause{CauseTask, []string{"T1", "T3"}})
	s.cfg.WakeRule = WakeNewFacts
	check("new facts landed on the board", WakeCause{CauseTask, []string{"T1", "T3"}}, WakeCause{CauseFact, []string{"F1"}})
	for d, want := range map[*store.Decision]string{
		{Status: store.DecisionAnswered}:                                       CauseAnswered,
		{Status: store.DecisionDefaulted}:                                      CauseTimedOut,
		{Status: store.DecisionAnswered, DefaultedAt: time.Now()}:              CauseAnsweredLate,
		{Status: store.DecisionAnswered, Answers: make([]store.SiteAnswer, 2)}: CauseSiteChanged,
	} {
		if got := answerCause(*d); got != want {
			t.Errorf("%+v: %s, want %s", d, got, want)
		}
	}
}

// Wakes are read from the events alone: of an old session too, whose record
// can say what is not so; over goals; with a reviewer; and with a closing turn.
func TestWakesOf(t *testing.T) {
	at := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	var evs []store.Event
	add := func(run, typ, data string) {
		at = at.Add(time.Second)
		evs = append(evs, store.Event{Seq: int64(len(evs) + 1), At: at, RunID: run, Type: typ, DataJSON: data})
	}
	add("p1", EventPlannerWoken, `{"wake":1,"reason":"the session has just started and the board is empty"}`)
	add("p1", EventRunStarted, `{"role":"planner","wake":1}`)
	add("p1", store.EventTaskAdded, `{"task_id":"T1","calls":8}`)
	add("p1", store.EventDecisionNeeded, `{"decision_id":"D1"}`)
	add("w1", EventRunStarted, `{"role":"worker","task_id":"T1"}`)
	add("w1", store.EventTaskCompleted, `{"task_id":"T1","status":"failed"}`) // while the planner thinks
	add("p1", EventRunEnded, `{"reason":"completed","calls":3}`)
	add("p2", EventPlannerWoken, `{"wake":2,"reason":"tasks finished"}`)
	add("p2", EventRunStarted, `{"role":"planner","wake":2}`)
	add("p2", store.EventTaskInvalidated, `{"task_id":"T1","replaced_by":"T2"}`)
	add("p2", store.EventTaskAdded, `{"task_id":"T2","calls":4,"replaces":"T1","uses":["F1"]}`)
	add("p2", store.EventFindingRetracted, `{"finding_id":"F1"}`)
	add("p2", EventRunEnded, `{"reason":"completed","calls":1}`)
	add("", store.EventDecisionAnswered, `{"decision_id":"D1","answer":"allow","by":"Andy","changed_from":"refuse"}`)
	add("", store.EventDirectionPosted, `{"direction_id":"P1"}`)
	add("p3", EventPlannerWoken, `{"wake":3,"reason":"tasks finished"}`)
	add("p3", EventGoalProposed, `{"summary":"a"}`)
	add("r1", EventRunStarted, `{"role":"reviewer"}`)
	add("r1", EventGoalRejected, `{"reason":"no"}`)
	add("p4", EventRunStarted, `{"role":"planner","wake":3,"closing":true}`)
	add("p4", store.EventReportUpdated, `{"version":1}`)
	add("p4", EventRunEnded, `{"reason":"completed","calls":2}`)
	add("", store.EventGoalStarted, `{"goal":2}`)
	add("p5", EventPlannerWoken, `{"wake":1,"reason":"follow-on goal 2 has just started"}`)
	add("p5", store.EventTaskDropped, `{"task_id":"T2"}`)
	add("p5", EventGoalFinished, `{"summary":"a","answered":false}`)
	ws := WakesOf(evs, []GoalRounds{{Goal: 1, Rounds: []Round{{Wake: 1, Note: "n1"}, {Wake: 2, Note: "n2"}}}, {Goal: 2}}, false)
	if len(ws) != 5 {
		t.Fatalf("%d wakes", len(ws))
	}
	for i, want := range []struct {
		goal, wake, round, calls int
		run                      string
		holds, closing, ended    bool
	}{
		{1, 1, 1, 3, "p1", true, false, true}, {1, 2, 2, 1, "p2", true, false, true}, {1, 3, 0, 0, "p3", false, false, false},
		{1, 3, 0, 2, "p4", true, true, true}, {2, 1, 0, 0, "p5", true, false, false},
	} {
		w := ws[i]
		if w.Goal != want.goal || w.Wake != want.wake || w.Round != want.round || w.Calls != want.calls || w.Run != want.run ||
			w.ReasonHolds != want.holds || w.Closing != want.closing || w.Ended.IsZero() == want.ended || w.Causes != nil || w.Budget != nil {
			t.Errorf("%d: %+v, want %+v", i, w, want)
		}
	}
	if !slices.Equal(ws[1].Changed.TasksFailed, []string{"T1"}) || !slices.Equal(ws[0].Decided.Asked, []string{"D1"}) || ws[1].RoundNote != "n2" {
		t.Errorf("%+v %+v", ws[0], ws[1])
	}
	d := ws[1].Decided
	if !reflect.DeepEqual(d.TasksAdded, []TaskPlanned{{"T2", 4, []string{"F1"}, "T1"}}) || !slices.Equal(d.Invalidated, []string{"T1"}) || !slices.Equal(d.Retracted, []string{"F1"}) {
		t.Errorf("%+v", d)
	}
	if c := ws[2].Changed; len(c.TasksDone)+len(c.TasksFailed) != 0 || len(c.Decisions) != 1 || c.Decisions[0].How != "changed" || !slices.Equal(c.Directions, []string{"P1"}) {
		t.Errorf("%+v", c)
	}
	if ws[2].Decided.Goal != "proposed" || ws[2].Decided.Verdict != "rejected" || !slices.Equal(ws[3].Decided.Reports, []int{1}) ||
		ws[4].Decided.Goal != "no_answer" || !slices.Equal(ws[4].Decided.Dropped, []string{"T2"}) {
		t.Errorf("%+v\n%+v\n%+v", ws[2].Decided, ws[3].Decided, ws[4].Decided)
	}
	// Without the events before it, the first wake is not said to be wrong.
	if ws := WakesOf(evs[13:], nil, true); !ws[0].ReasonHolds {
		t.Errorf("%+v", ws[0])
	}
	if b, _ := json.Marshal(WakesOf(nil, nil, false)); string(b) != "[]" {
		t.Errorf("%s", b)
	}
}

// What a task did is counted from the events, by kind, site and host.
func TestTaskProgressOf(t *testing.T) {
	at := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	var evs []store.Event
	add := func(run, typ, data string) {
		at = at.Add(time.Second)
		evs = append(evs, store.Event{At: at, RunID: run, Agent: "w", Type: typ, DataJSON: data})
	}
	add("r1", store.EventTaskClaimed, `{"task_id":"T1","worker":"worker-1"}`)
	add("r1", store.EventWebFetch, `{"task_id":"T1","url":"https://www.a.test/x","status":404,"bytes":10}`)
	add("r1", store.EventWebFetch, `{"url":"https://b.test/","refused":"not a site"}`) // the run says which task
	add("r1", store.EventWebFetch, `{"task_id":"T1","url":"https://a.test/","failed":"down"}`)
	add("r1", store.EventNameLookup, `{"task_id":"T1","rows":["m.a.test: A 1.2.3.4","n.a.test: does not exist","1.2.3.4: PTR x"],"found":2,"missing":1,"refused":0,"failed":0}`)
	add("r1", store.EventHostCheck, `{"task_id":"T1","rows":["a.test: https 200","x.a.test: not asked"],"answered":1,"failed":1,"hosts":{"a.test":"answered","x.a.test":"down"}}`)
	for _, c := range []string{`"exit_code":0,"ms":100`, `"exit_code":2,"ms":20`, `"exit_code":-1,"ms":3,"timed_out":true`, `"refused":"no"`, `"failed":"no box"`} {
		add("r1", store.EventCommand, `{"task_id":"T1",`+c+`}`)
	}
	add("r1", store.EventWebConnection, `{"task_id":"T1","host":"a.test","port":"80","status":301,"bytes_up":5,"bytes_down":50,"ms":7}`)
	add("r1", store.EventWebConnection, `{"task_id":"T1","host":"a.test","port":"443","bytes_up":5,"bytes_down":50,"ms":7}`)
	add("r1", store.EventWebConnection, `{"task_id":"T1","host":"c.test","failed":"no answer"}`)
	add("r1", store.EventWebConnection, `{"task_id":"T1","host":"c.test","refused":"not a site","more":4}`)
	add("r1", store.EventTaskWaiting, `{"task_id":"T1","decision_id":"D1"}`)
	add("", store.EventTaskReopened, `{"task_id":"T1","decision_id":"D1"}`)
	add("r2", store.EventTaskClaimed, `{"task_id":"T1","worker":"worker-2"}`)
	add("r3", store.EventTaskClaimed, `{"task_id":"T1","worker":"worker-1"}`)
	add("r3", store.EventTaskWaiting, `{"task_id":"T1","decision_id":"D2"}`)
	waiting := at
	st := store.BoardState{Tasks: []store.Task{{ID: "T1"}, {ID: "T2"}, {ID: "T3", Origin: "S0"}},
		Findings:  []store.Finding{{ID: "F1", TaskID: "T1"}, {ID: "F2", TaskID: "T1", Origin: "S0"}},
		Decisions: []store.Decision{{ID: "D1", TaskID: "T1", Status: store.DecisionAnswered, Answer: "allow", Needs: []store.SiteNeed{{TaskID: "T2"}}}}}
	all := TaskProgressOf(st, evs, []string{"a.test"}, at.Add(10*time.Second))
	p := all["T1"]
	if p == nil || all["T2"] == nil || all["T3"] != nil {
		t.Fatalf("%+v", all)
	}
	for _, x := range []struct{ got, want any }{
		{p.Pages, PageCounts{3, 1, 1, 1, 10}},
		{p.Names, NameCounts{3, 2, 1, 0, 0}},
		{p.Hosts, HostCounts{2, 1, 0, 1}},
		{p.Commands, CommandCounts{5, 1, 1, 1, 1, 1, 123}},
		{p.Sites, []SiteCounts{{"a.test", 2, 2, 2, 2, 0, 2}, {"c.test", 0, 0, 0, 5, 4, 1}, {"b.test", 1, 0, 0, 0, 1, 0}}},
		{len(p.Connections.Hosts), 2},
		{*p.Connections.Hosts[0], HostConnections{"a.test", 2, 0, 0, 10, 100, 14, map[string]int{"301": 1}, 1}},
		{*p.Connections.Hosts[1], HostConnections{Host: "c.test", Refused: 4, Failed: 1, Statuses: map[string]int{}}},
		{[]int{p.Connections.Made, p.Connections.Refused, p.Connections.Failed, p.Findings, p.Claims, p.Handovers}, []int{2, 4, 1, 1, 3, 2}},
		{p.Workers, []string{"worker-1", "worker-2"}},
		{p.Decisions, []TaskDecision{{"D1", "answered", "allow", true}}},
		{all["T2"].Decisions, []TaskDecision{{"D1", "answered", "allow", false}}},
		{p.WaitedMS, int64(11_000)},
		{p.WaitingSince, waiting},
	} {
		if !reflect.DeepEqual(x.got, x.want) {
			t.Errorf("%+v, want %+v", x.got, x.want)
		}
	}
	if b, _ := json.Marshal(all["T2"]); strings.Contains(string(b), "null") {
		t.Errorf("a list is null: %s", b)
	}
}

// Every kind of event has a line, whatever its data; a line names no run.
func TestEventLines(t *testing.T) {
	st := store.BoardState{Findings: []store.Finding{{ID: "F1", Text: "an old fact\nin two lines"}, {ID: "F2", Text: "long", Headline: "a short one"}}}
	l := NewEventLines(st, map[string]string{"r0": "T9"})
	for _, x := range []struct{ run, typ, data, task, line string }{
		{"r0", store.EventWebFetch, `{"url":"https://a.test/","status":404}`, "T9", "read https://a.test/, status 404"},
		{"r1", store.EventTaskClaimed, `{"task_id":"T1"}`, "T1", "took T1"},
		{"r1", store.EventWebFetch, `{"url":"https://a.test/","refused":"not a site"}`, "T1", "was refused https://a.test/: not a site"},
		{"r1", store.EventFindingPosted, `{"finding_id":"F1"}`, "T1", "posted F1: an old fact in two lines"},
		{"r1", store.EventFindingPosted, `{"finding_id":"F2","headline":"a short one"}`, "T1", "posted F2: a short one"},
		{"r1", store.EventNameLookup, `{"rows":["a","b"],"found":1,"failed":1}`, "T1", "looked up 2 names: 1 found, 1 failed"},
		{"r1", store.EventHostCheck, `{"rows":["a"],"answered":1,"failed":0,"refused":0}`, "T1", "checked 1 host: 1 answered"},
		{"r1", store.EventCommand, `{"command":"ls\n-l","exit_code":2}`, "T1", "ran (exit code 2): ls -l"},
		{"r1", store.EventCommand, `{"command":"sleep 9","timed_out":true,"exit_code":-1,"ms":2000}`, "T1", "ran out of time after 2s: sleep 9"},
		{"", store.EventTaskReleased, `{"task_id":"T1","reason":"worker run 20261226-101325.529629-worker-3 ended with timeout"}`, "T1", "put T1 back: its run ended with timeout"},
		{"", store.EventDecisionAnswered, `{"decision_id":"D1","task_id":"T1","answer":"allow","by":"Andy","late":true}`, "T1", "Andy answered D1 late: allow"},
		{"", store.EventDecisionAnswered, `{"decision_id":"D1","answer":"allow","by":"Andy","changed_from":"refuse","note":"ok"}`, "", "Andy answered D1: allow, instead of refuse - ok"},
		{"p1", EventPlannerWoken, `{"wake":3,"reason":"tasks finished"}`, "", "woke the planner (wake 3): tasks finished"},
		{"", "something_new", `{}`, "", "something new"},
		{"", "", `not json`, "", "an event"},
	} {
		task, line := l.Line(store.Event{RunID: x.run, Type: x.typ, DataJSON: x.data})
		if task != x.task || line != x.line {
			t.Errorf("%s %s: %q %q, want %q %q", x.typ, x.data, task, line, x.task, x.line)
		}
	}
	long := fmt.Sprintf(`{"title":%q,"reason":%q,"text":%q,"question":%q}`, strings.Repeat("é", 999), strings.Repeat("é", 999), strings.Repeat("é", 999), strings.Repeat("é", 999))
	for _, typ := range slices.Concat(WakeEvents, ProgressEvents, []string{EventNote, EventLimitHit, EventRoundNoted, EventClosingStarted, EventClosingEnded, EventReadShortened,
		store.EventSessionCreated, store.EventSessionEnded, store.EventSessionSeeded, store.EventGoalAdded, store.EventSiteSeen, store.EventSiteClosed}) {
		for _, data := range []string{`{}`, long, `{"task_id":7,"rows":"x","calls":"y","refused":3}`} {
			if _, line := l.Line(store.Event{Type: typ, DataJSON: data}); line == "" || len([]rune(line)) > 240 || strings.Contains(line, "\n") {
				t.Errorf("%s %.30s: %q", typ, data, line)
			}
		}
	}
}
