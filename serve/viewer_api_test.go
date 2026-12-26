package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

type viewerPayload struct {
	AnswerUses json.RawMessage `json:"answer_uses"`
	Session    struct {
		Goals []map[string]json.RawMessage `json:"goals"`
	} `json:"session"`
	Tasks []struct {
		ID       string
		Uses     json.RawMessage
		Used     json.RawMessage
		Progress *struct {
			Pages    board.PageCounts
			Commands board.CommandCounts
			Findings int
			Claims   int
			Sites    []board.SiteCounts
		}
	}
	Findings       []map[string]any
	Rounds         []map[string]any
	Events         []map[string]any
	Wakes          []map[string]json.RawMessage
	ReportVersions []map[string]any `json:"report_versions"`
	ProgressCut    *bool            `json:"progress_cut"`
}

func getAs(t *testing.T, h http.Handler, path string, want int, to any) {
	t.Helper()
	rec := do(h, http.MethodGet, path, testHost)
	if rec.Code != want {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	if to != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), to); err != nil {
			t.Fatal(err)
		}
	}
}

// The page's data of a session in which everything was said: headlines, what
// each thing rests on, the wakes and what was done on each task.
func TestViewerData(t *testing.T) {
	_, h, path := newWriteServer(t)
	w, ctx := open(t, path), context.Background()
	p, wk := store.Actor{RunID: "plan1", Agent: "planner"}, store.Actor{RunID: "work1", Agent: "worker-1"}
	ev := func(run, typ, data string) int64 {
		t.Helper()
		n, err := w.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: run, Agent: "x", Type: typ, DataJSON: data})
		must(t, err)
		return n
	}
	must(t, w.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", ConfigJSON: `{"web":{"sites":["a.test"]}}`}, store.Actor{}))
	must(t, w.StartSession(ctx, "S1", nil, store.Actor{Agent: "runner"}))
	ev("plan1", board.EventPlannerWoken, `{"wake":1,"reason":"it began","causes":[{"kind":"started","ids":[]}],"budget":{"work_total":300}}`)
	ev("plan1", board.EventRunStarted, `{"role":"planner","wake":1}`)
	ev("plan1", board.EventRoundNoted, `{"round":1,"note":"find out"}`)
	_, err := w.AddTask(ctx, store.Task{SessionID: "S1", Title: "one", Round: 1, Calls: 8}, 0, p)
	must(t, err)
	_, err = w.ClaimTask(ctx, "S1", "T1", "worker-1", wk)
	must(t, err)
	ev("work1", board.EventRunStarted, `{"role":"worker","task_id":"T1"}`)
	ev("work1", store.EventWebFetch, `{"task_id":"T1","url":"https://www.a.test/","status":200,"sent":true}`)
	ev("work1", store.EventCommand, `{"task_id":"T1","id":"C1","command":"ls","exit_code":0,"ms":5,"output":"LONG","sent":true}`)
	_, err = w.PostFinding(ctx, store.Finding{SessionID: "S1", TaskID: "T1", Author: "worker-1", Text: "long", Headline: "short"}, wk)
	must(t, err)
	_, err = w.CompleteTask(ctx, "S1", "T1", "worker-1", store.TaskDone, "r", []string{"F1"}, wk)
	must(t, err)
	_, err = w.AddTask(ctx, store.Task{SessionID: "S1", Title: "two", Round: 1, Uses: []string{"F1"}}, 0, p)
	must(t, err)
	_, err = w.AddReport(ctx, store.Report{SessionID: "S1", Text: "report", Wake: 1, Uses: []string{}}, p)
	must(t, err)
	ev("plan1", board.EventGoalFinished, `{"summary":"the answer","uses":["F1"]}`)
	last := ev("plan1", board.EventRunEnded, `{"reason":"completed","calls":2}`)
	_, err = w.EndSession(ctx, "S1", board.OutcomeGoalMet, "", store.Actor{Agent: "runner"})
	must(t, err)

	var got viewerPayload
	getAs(t, h, "/api/board/sessions/S1", 200, &got)
	if len(got.Tasks) != 2 || string(got.Tasks[0].Uses) != "null" || string(got.Tasks[0].Used) != `["F1"]` || string(got.Tasks[1].Uses) != `["F1"]` || string(got.Tasks[1].Used) != "null" {
		t.Errorf("tasks %+v", got.Tasks)
	}
	if x := got.Tasks[0].Progress; x == nil || x.Pages.Read != 1 || x.Commands.OK != 1 || x.Findings != 1 || x.Claims != 1 || !reflect.DeepEqual(x.Sites, []board.SiteCounts{{Site: "a.test", Pages: 1}}) {
		t.Errorf("progress %+v", x)
	}
	if got.Findings[0]["headline"] != "short" || got.Rounds[0]["n"] != 1.0 || string(got.AnswerUses) != `["F1"]` || got.ProgressCut == nil || *got.ProgressCut {
		t.Errorf("%v %v %s", got.Findings, got.Rounds, got.AnswerUses)
	}
	if g := got.Session.Goals[0]; string(g["answer_uses"]) != `["F1"]` || string(g["report_uses"]) != `[]` {
		t.Errorf("goal %s", g)
	}
	if v := got.ReportVersions; len(v) != 1 || v[0]["chars"] != 6.0 || v[0]["wake"] != 1.0 || v[0]["run"] != "plan1" || v[0]["text"] != nil {
		t.Errorf("versions %v", v)
	}
	if len(got.Wakes) != 1 {
		t.Fatalf("wakes %v", got.Wakes)
	}
	x := got.Wakes[0]
	var started, since string
	var changed, decided, budget map[string]any
	for k, to := range map[string]any{"started": &started, "changed": &changed, "decided": &decided, "budget": &budget} {
		must(t, json.Unmarshal(x[k], to))
	}
	since, _ = changed["since"].(string)
	if started == "" || since == "" || string(x["ended"]) == `""` || string(x["calls"]) != "2" || string(x["round"]) != "1" || string(x["causes"]) != `[{"kind":"started","ids":[]}]` ||
		budget["work_total"] != 300.0 || decided["goal"] != "met" || len(decided["tasks_added"].([]any)) != 2 {
		t.Errorf("wake %s", x)
	}
	for _, e := range got.Events {
		if e["summary"] == "" || e["summary"] == nil || e["task"] == nil {
			t.Errorf("event %v", e)
		}
		if e["type"] == store.EventCommand && (e["task"] != "T1" || e["summary"] != "ran: ls" || e["data"].(map[string]any)["output"] != nil) {
			t.Errorf("event %v", e)
		}
	}
	var reports struct{ Reports []map[string]any }
	getAs(t, h, "/api/board/sessions/S1/goals/1/reports", 200, &reports)
	if r := reports.Reports; len(r) != 1 || r[0]["text"] != "report" || !reflect.DeepEqual(r[0]["uses"], []any{}) {
		t.Errorf("%v", r)
	}

	// The event log, from either end and a type at a time.
	var page struct {
		Events []map[string]any
		More   bool
	}
	getAs(t, h, "/api/board/sessions/S1/events", 200, &page)
	if page.More || !reflect.DeepEqual(page.Events, got.Events) {
		t.Errorf("%d events (more: %v), not the %d of the session", len(page.Events), page.More, len(got.Events))
	}
	var walked []any
	after, more := "0", true
	for more {
		getAs(t, h, "/api/board/sessions/S1/events?limit=4&after="+after, 200, &page)
		for _, e := range page.Events {
			walked = append(walked, e["seq"])
			b, _ := json.Marshal(e["seq"])
			after = string(b)
		}
		more = page.More
	}
	if len(walked) != len(got.Events) || !slices.IsSortedFunc(walked, func(a, b any) int { return int(a.(float64) - b.(float64)) }) {
		t.Errorf("walked %v", walked)
	}
	b, _ := json.Marshal(last)
	getAs(t, h, "/api/board/sessions/S1/events?limit=1&before="+string(b), 200, &page)
	if len(page.Events) != 1 || !page.More || page.Events[0]["type"] != board.EventGoalFinished {
		t.Errorf("%v", page)
	}
	getAs(t, h, "/api/board/sessions/S1/events?type=web_fetch,run_command", 200, &page)
	if len(page.Events) != 2 || page.More || page.Events[0]["task"] != "T1" {
		t.Errorf("%v", page)
	}
	for _, q := range []string{"limit=0", "limit=5001", "limit=x", "after=-1", "before=0"} {
		getAs(t, h, "/api/board/sessions/S1/events?"+q, 400, nil)
	}
	getAs(t, h, "/api/board/sessions/S9/events", 404, nil)
}

// A session from before any of this has what its events say, and null for what
// was never recorded.
func TestViewerDataOfAnOldSession(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	var got viewerPayload
	getAs(t, h, "/api/board/sessions/S1", 200, &got)
	for _, x := range got.Tasks {
		if string(x.Uses) != "null" || string(x.Used) != "null" || x.Progress == nil {
			t.Errorf("%+v", x)
		}
	}
	if got.Findings[0]["headline"] != "" || string(got.AnswerUses) != "null" || got.ReportVersions == nil {
		t.Errorf("%+v", got)
	}
	if len(got.Wakes) != 1 || string(got.Wakes[0]["budget"]) != "null" || string(got.Wakes[0]["causes"]) != "null" || string(got.Wakes[0]["calls"]) != "2" {
		t.Errorf("%s", got.Wakes)
	}
	// One that has not run has empty lists.
	w := open(t, path)
	must(t, w.CreateSession(context.Background(), store.Session{ID: "S2", Goal: "g"}, store.Actor{}))
	got = viewerPayload{}
	getAs(t, h, "/api/board/sessions/S2", 200, &got)
	if got.Wakes == nil || got.ReportVersions == nil || len(got.Wakes)+len(got.ReportVersions) != 0 {
		t.Errorf("%+v", got)
	}
}
