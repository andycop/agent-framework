package board

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/store"
)

func boardFor(t *testing.T, mod func(*Config)) (*env, *Board) {
	t.Helper()
	e := newEnv(t)
	cfg, err := e.config(mod).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := CreateSession(context.Background(), e.db, "find the errors", cfg, store.Session{}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	return e, &Board{DB: e.runningDB(sess.ID), SessionID: sess.ID, Goal: sess.Goal, Config: cfg}
}

func find(ts []tool.CoreTool, name string) tool.CoreTool {
	for _, t := range ts {
		if t.Name() == name {
			return t
		}
	}
	return nil
}

func names(ts []tool.CoreTool) string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Name())
	}
	return strings.Join(out, ",")
}

func call(t *testing.T, tl tool.CoreTool, input string) (string, bool) {
	t.Helper()
	res, err := tl.Call(context.Background(), json.RawMessage(input), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Flatten(), res.IsError
}

func TestRoleToolSets(t *testing.T) {
	_, b := boardFor(t, nil)
	p, w, r := &Agent{Role: RolePlanner, Name: "planner"}, &Agent{Role: RoleWorker, Name: "worker-1"}, &Agent{Role: RoleReviewer, Name: "reviewer"}
	if got := names(b.PlannerTools(p)); got != "add_task,invalidate_task,drop_task,retract_finding,read_board,search_board,update_report,finish_goal,note_round,ask_person" {
		t.Fatalf("planner tools %s", got)
	}
	if got := names(b.WorkerTools(w)); got != "read_board,search_board,post_finding,complete_task" {
		t.Fatalf("worker tools %s", got)
	}
	if got := names(b.ReviewerTools(r)); got != "read_board,search_board,approve_goal,reject_goal" {
		t.Fatalf("reviewer tools %s", got)
	}
	_, b2 := boardFor(t, func(c *Config) { c.WorkersMayAddTasks = true })
	if got := names(b2.WorkerTools(w)); got != "read_board,search_board,post_finding,complete_task,add_task" {
		t.Fatalf("worker tools with add_task %s", got)
	}
	for _, tl := range append(b.PlannerTools(p), b.WorkerTools(w)...) {
		schema := tl.InputSchema()
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Fatalf("%s schema %v", tl.Name(), schema)
		}
		if ro := tl.IsReadOnly(nil); ro != (tl.Name() == "read_board" || tl.Name() == "search_board") {
			t.Fatalf("%s read-only = %v", tl.Name(), ro)
		}
	}
}

func TestToolInputValidation(t *testing.T) {
	ctx := context.Background()
	e, b := boardFor(t, func(c *Config) { c.Limits.MaxTasks = 3 })
	p := &Agent{Role: RolePlanner, Name: "planner", RunID: "run-p"}
	add := find(b.PlannerTools(p), "add_task")
	drop := find(b.PlannerTools(p), "drop_task")
	for _, tt := range []struct{ input, want string }{
		{`{"title":""}`, "title is required"},
		{`{"title":"   "}`, "title is required"},
		{`{}`, "title is required"},
		{`{"title":"` + strings.Repeat("x", 201) + `"}`, "title is 201 characters; the limit is 200"},
		{`{"title":"ok","detail":"` + strings.Repeat("d", 4001) + `"}`, "detail is 4001 characters"},
		{`{"title":"ok","priority":1}`, `unknown field "priority"`},
		{`{"title":"ok","parent_task_id":"banana"}`, "not a task id"},
		{`{"title":"ok","parent_task_id":"T9","calls":5}`, `no task "T9"`},
		{`not json`, "input is not valid JSON"},
	} {
		out, isErr := call(t, add, tt.input)
		if !isErr || !strings.Contains(out, tt.want) {
			t.Errorf("add_task %s: %v %q, want error containing %q", clipText(tt.input, 40), isErr, out, tt.want)
		}
		if strings.Contains(out, "store:") {
			t.Errorf("internal prefix leaked to the model: %q", out)
		}
	}
	out, isErr := call(t, add, `{"title":"  count errors  ","detail":"in api.log","calls":20}`)
	if isErr || out != "Added task T1: count errors (20 calls). Work budget left to allocate: 280." {
		t.Fatalf("add: %v %q", isErr, out)
	}
	out, isErr = call(t, add, `{"title":"follow up","parent_task_id":"t1","calls":5}`)
	if isErr || !strings.Contains(out, "T2") {
		t.Fatalf("add with parent: %v %q", isErr, out)
	}
	if task, _ := e.db.GetTask(ctx, b.SessionID, "T2"); task.ParentTaskID != "T1" || task.CreatedBy != "planner" {
		t.Fatalf("T2 %+v", task)
	}
	call(t, add, `{"title":"third","calls":5}`)
	if out, isErr = call(t, add, `{"title":"fourth","calls":5}`); !isErr || !strings.Contains(out, "task limit") {
		t.Fatalf("over the limit: %v %q", isErr, out)
	}
	if p.Added() != 3 {
		t.Fatalf("agent counted %d adds", p.Added())
	}
	if out, isErr = call(t, drop, `{"task_id":"T1"}`); !isErr || !strings.Contains(out, "reason is required") {
		t.Fatalf("drop without reason: %q", out)
	}
	var dropped store.Task
	b.OnTaskDropped = func(t store.Task) { dropped = t }
	if out, isErr = call(t, drop, `{"task_id":"3","reason":"dup"}`); isErr || dropped.ID != "T3" {
		t.Fatalf("drop: %v %q %+v", isErr, out, dropped)
	}
	if out, isErr = call(t, drop, `{"task_id":"T3","reason":"again"}`); !isErr || !strings.Contains(out, "already dropped") {
		t.Fatalf("second drop: %q", out)
	}

	// Worker tools act only on the worker's own task.
	task, _ := e.db.ClaimTask(ctx, b.SessionID, "T1", "worker-1", store.Actor{Agent: "worker-1"})
	w := &Agent{Role: RoleWorker, Name: "worker-1", RunID: "run-w", TaskID: task.ID}
	other := &Agent{Role: RoleWorker, Name: "worker-2", RunID: "run-w2", TaskID: "T2"}
	post := find(b.WorkerTools(w), "post_finding")
	for _, tt := range []struct{ input, want string }{
		{`{"headline":"h","text":""}`, "text is required"},
		{`{"text":"x"}`, "headline"},
		{`{"headline":" ","text":"x"}`, "headline is required"},
		{`{"headline":"` + strings.Repeat("h", 91) + `","text":"x"}`, "limit is 90"},
		{`{"headline":"h","text":"x","refs":["Q1"]}`, "not a task or finding id"},
		{`{"headline":"h","text":"x","refs":["T99"]}`, "names no task or finding"},
		{`{"headline":"h","text":"` + strings.Repeat("f", 8001) + `"}`, "limit is 8000"},
	} {
		if out, isErr := call(t, post, tt.input); !isErr || !strings.Contains(out, tt.want) {
			t.Errorf("post_finding %s: %q, want %q", clipText(tt.input, 30), out, tt.want)
		}
	}
	if out, isErr = call(t, post, `{"headline":" 7  errors ","text":"7 errors","refs":["t2"]}`); isErr || out != "Posted finding F1." {
		t.Fatalf("post: %q", out)
	}
	fs, _ := e.db.SessionFindings(ctx, b.SessionID)
	if len(fs) != 1 || fs[0].TaskID != "T1" || fs[0].RefsJSON != `["T2"]` || fs[0].Author != "worker-1" || fs[0].Headline != "7 errors" {
		t.Fatalf("finding %+v", fs)
	}
	complete := find(b.WorkerTools(w), "complete_task")
	if out, isErr = call(t, complete, `{"status":"maybe","result":"x"}`); !isErr || !strings.Contains(out, "status must be") {
		t.Fatalf("bad status: %q", out)
	}
	if out, isErr = call(t, find(b.WorkerTools(other), "complete_task"), `{"status":"done","result":"x"}`); !isErr || !strings.Contains(out, "can no longer be completed by you") {
		t.Fatalf("completing another's task: %q", out)
	}
	if out, isErr = call(t, complete, `{"status":"DONE","result":"7 errors"}`); isErr || !strings.Contains(out, "recorded as done") {
		t.Fatalf("complete: %q", out)
	}
	if out, isErr = call(t, complete, `{"status":"done","result":"again"}`); !isErr {
		t.Fatalf("second complete: %q", out)
	}

	// finish_goal once only, and no tasks after it.
	finish := find(b.PlannerTools(p), "finish_goal")
	if out, isErr = call(t, finish, `{"summary":""}`); !isErr {
		t.Fatalf("empty summary: %q", out)
	}
	// T2 is still open: finish_goal names it and asks for abandon_remaining.
	if out, isErr = call(t, finish, `{"summary":"7 errors"}`); !isErr || !strings.Contains(out, `T2 "follow up" (open)`) ||
		!strings.Contains(out, "abandon_remaining: true") {
		t.Fatalf("finish with T2 open: %q", out)
	}
	if out, isErr = call(t, finish, `{"summary":"7 errors","abandon_remaining":true}`); isErr {
		t.Fatalf("finish: %q", out)
	}
	if t2, err := e.db.GetTask(ctx, b.SessionID, "T2"); err != nil || t2.Status != store.TaskDropped || !strings.Contains(t2.Result, "abandoned: planner finished the goal while this task was still open") {
		t.Fatalf("T2 after abandon: %+v %v", t2, err)
	}
	if s, ok := b.Proposal(); !ok || s != "7 errors" {
		t.Fatalf("proposal %q %v", s, ok)
	}
	if out, isErr = call(t, finish, `{"summary":"again"}`); !isErr {
		t.Fatalf("second finish: %q", out)
	}
	if out, isErr = call(t, add, `{"title":"late"}`); !isErr || !strings.Contains(out, "already been finished") {
		t.Fatalf("add after finish: %q", out)
	}
	evs := e.eventTypes(t, b.SessionID)
	if count(evs, EventGoalFinished) != 1 {
		t.Fatalf("events %v", evs)
	}
}

func TestVerdictTools(t *testing.T) {
	_, b := boardFor(t, func(c *Config) { c.GoalDecider = DeciderReviewer })
	r := &Agent{Role: RoleReviewer, Name: "reviewer"}
	approve := find(b.ReviewerTools(r), "approve_goal")
	if out, isErr := call(t, approve, `{"reason":"fine"}`); !isErr || !strings.Contains(out, "no proposal") {
		t.Fatalf("approve without proposal: %q", out)
	}
	call(t, find(b.PlannerTools(&Agent{Role: RolePlanner, Name: "planner"}), "finish_goal"), `{"summary":"s"}`)
	if out, isErr := call(t, approve, `{"reason":"fine"}`); isErr {
		t.Fatalf("approve: %q", out)
	}
	if v, why := b.Verdict(); v != "approved" || why != "fine" {
		t.Fatalf("verdict %q %q", v, why)
	}
	if out, isErr := call(t, find(b.ReviewerTools(r), "reject_goal"), `{"reason":"no"}`); !isErr {
		t.Fatalf("second verdict: %q", out)
	}
}

func TestVisibility(t *testing.T) {
	ctx := context.Background()
	e, b := boardFor(t, nil)
	a := store.Actor{Agent: "planner"}
	e.db.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: "mine", Detail: "DETAIL-MINE"}, 0, a)
	e.db.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: "theirs", Detail: "DETAIL-THEIRS"}, 0, a)
	e.db.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: "child", ParentTaskID: "T2"}, 0, a)
	e.db.ClaimTask(ctx, b.SessionID, "T2", "worker-2", store.Actor{Agent: "worker-2"})
	e.db.CompleteTask(ctx, b.SessionID, "T2", "worker-2", store.TaskDone, "RESULT-THEIRS", nil, store.Actor{Agent: "worker-2"})
	e.db.PostFinding(ctx, store.Finding{SessionID: b.SessionID, TaskID: "T2", Text: "FINDING-ONE"}, store.Actor{Agent: "worker-2"})
	st, _ := e.db.GetBoard(ctx, b.SessionID)
	me := Viewer{Role: RoleWorker, Name: "worker-1", TaskID: "T1"}

	all := RenderBoard(st, VisAll, me)
	for _, want := range []string{"DETAIL-MINE", "DETAIL-THEIRS", "RESULT-THEIRS", "FINDING-ONE", "(worker-2)", "<- your task", "  - T3 [open] child"} {
		if !strings.Contains(all, want) {
			t.Errorf("all view lacks %q:\n%s", want, all)
		}
	}
	own := RenderBoard(st, VisOwn, me)
	for _, want := range []string{"DETAIL-MINE", "theirs", "FINDING-ONE"} {
		if !strings.Contains(own, want) {
			t.Errorf("own view lacks %q:\n%s", want, own)
		}
	}
	for _, not := range []string{"DETAIL-THEIRS", "RESULT-THEIRS"} {
		if strings.Contains(own, not) {
			t.Errorf("own view shows %q:\n%s", not, own)
		}
	}
	titles := RenderBoard(st, VisTitles, Viewer{Role: RolePlanner})
	for _, not := range []string{"DETAIL", "RESULT", "FINDING"} {
		if strings.Contains(titles, not) {
			t.Errorf("titles view shows %q:\n%s", not, titles)
		}
	}
	if !strings.Contains(titles, "T2 [done] (worker-2) theirs") {
		t.Errorf("titles view lacks the task line:\n%s", titles)
	}
	// The read_board tool honours the role's configured visibility.
	b.Config.WorkerVisibility = VisTitles
	out, _ := call(t, find(b.WorkerTools(&Agent{Role: RoleWorker, Name: "worker-1", TaskID: "T1"}), "read_board"), `{}`)
	if strings.Contains(out, "FINDING-ONE") || !strings.Contains(out, "DETAIL-MINE") {
		t.Errorf("worker read_board with titles visibility:\n%s", out)
	}
	// Caps are marked, never silent.
	big := st
	big.Findings = append(big.Findings, store.Finding{ID: "F9", Text: strings.Repeat("z", viewFindingChars+10)})
	if v := RenderBoard(big, VisAll, me); !strings.Contains(v, "[... 10 more characters not shown]") {
		t.Error("clipped finding not marked")
	}
}
