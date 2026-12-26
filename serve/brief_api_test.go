package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// seedDecision adds session S3 with a brief, task T1 waiting on decision
// D1, an answered D2 about T2, and the reviewer's checks from two runs.
func seedDecision(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	cfg.SuccessCriteria = []string{"names the count", "cites the <b>file</b>"}
	if _, err := board.CreateSession(ctx, w, "count the errors", cfg, store.Session{ID: "S3", BriefSetBy: "test"}, store.Actor{Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	p := store.Actor{Agent: "planner"}
	w.AddTask(ctx, store.Task{SessionID: "S3", Title: "count"}, 0, p)
	w.AddTask(ctx, store.Task{SessionID: "S3", Title: "cite"}, 0, p)
	w.ClaimTask(ctx, "S3", "T1", "worker-1", store.Actor{Agent: "worker-1"})
	until := time.Now().Add(time.Hour)
	if _, err := w.AskDecision(ctx, store.Decision{SessionID: "S3", TaskID: "T1", Kind: board.KindWorkerQuestion, Question: "Which <i>log</i>?",
		Options: []string{"api.log", "db.log"}, Default: "api.log", WaitUntil: until}, "worker-1", store.Actor{Agent: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AskDecision(ctx, store.Decision{SessionID: "S3", TaskID: "T2", Kind: board.KindPlannerQuestion, Question: "Cite all?",
		Options: []string{"yes", "no"}, Default: "no", WaitUntil: until}, "", p); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AnswerDecision(ctx, "S3", "D2", "yes", "all of them", "Andy", store.Actor{}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []store.Assessment{
		{Author: "reviewer run R1", Label: board.CriterionLabel(1, "not met"), Body: "old"},
		{Author: "reviewer run R2", Label: board.CriterionLabel(1, "met"), Body: "Says 7."},
		{Author: "reviewer run R2", Label: board.CriterionLabel(2, "cannot tell"), Body: "No file named."},
	} {
		a.Subject, a.AuthorKind = store.Subject{Kind: store.SubjectSession, SessionID: "S3"}, store.AuthorReviewer
		if _, err := w.AddAssessment(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBoardAPIBriefDecisionsAndChecks(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	seedDecision(t, path)
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S3", &d)
	var brief board.Brief
	if err := json.Unmarshal(d.Brief, &brief); err != nil || !brief.Recorded || brief.Goal != "count the errors" ||
		brief.SuccessCriteria[1] != "cites the <b>file</b>" || brief.Escalation == nil || brief.Guardrails == nil {
		t.Fatalf("brief %s %v", d.Brief, err)
	}
	if d.Counts.Waiting != 1 || d.Counts.Open != 1 || len(d.Decisions) != 2 {
		t.Fatalf("counts %+v decisions %+v", d.Counts, d.Decisions)
	}
	d1, d2 := d.Decisions[0], d.Decisions[1]
	if d1.ID != "D1" || d1.Status != store.DecisionPending || d1.Text != "Which <i>log</i>?" || !slices.Equal(d1.Options, []string{"api.log", "db.log"}) ||
		d1.Default != "api.log" || d1.Task != "T1" || d1.AskedBy != "worker-1" || d1.WaitUntil == "" || !strings.Contains(d1.State, "waiting") {
		t.Fatalf("D1 %+v", d1)
	}
	if d2.Status != store.DecisionAnswered || d2.Answer != "yes" || d2.Note != "all of them" || d2.AnsweredBy != "Andy" || d2.Answered == "" {
		t.Fatalf("D2 %+v", d2)
	}
	if len(d.CriteriaChecks) != 2 || d.CriteriaChecks[0].Verdict != "met" || d.CriteriaChecks[1].Criterion != 2 ||
		d.CriteriaChecks[1].Verdict != "cannot tell" || d.CriteriaChecks[1].Author != "reviewer run R2" {
		t.Fatalf("checks %+v", d.CriteriaChecks)
	}
	// A session from before briefs: its goal only, no decisions, no checks.
	getJSON(t, h, "/api/board/sessions/S1", &d)
	if err := json.Unmarshal(d.Brief, &brief); err != nil || brief.Recorded || brief.Goal == "" || len(d.Decisions) != 0 || len(d.CriteriaChecks) != 0 {
		t.Fatalf("old session brief %s decisions %+v", d.Brief, d.Decisions)
	}
}

func TestDecisionAnswerRoute(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	seedDecision(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var gotArgs, gotEnv []string
	t.Setenv(envKey, "sk-must-not-pass")
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		gotArgs, gotEnv = args, env
		val := func(name string) string {
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
					return v
				}
			}
			return ""
		}
		d, err := w.AnswerDecision(ctx, args[2], args[3], val("answer"), val("note"), val("by"), store.Actor{Agent: "af board decide"})
		return fmt.Sprintf("answered %s", d.Answer), err
	}
	post := func(target, body string, opts ...reqOpt) int {
		rec := send(h, http.MethodPost, target, body, append([]reqOpt{withHeader(TokenHeader, tokenOf(h)), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json")}, opts...)...)
		return rec.Code
	}
	for target, c := range map[string]struct {
		body string
		code int
	}{
		"/api/board/sessions/S3/decisions/D1/answer":     {`{"answer":"both"}`, http.StatusBadRequest},
		"/api/board/sessions/S3/decisions/D9/answer":     {`{"answer":"api.log"}`, http.StatusNotFound},
		"/api/board/sessions/S3/decisions/-x/answer":     {`{"answer":"api.log"}`, http.StatusBadRequest},
		"/api/board/sessions/-S3/decisions/D1/answer":    {`{"answer":"api.log"}`, http.StatusBadRequest},
		"/api/board/sessions/S3/decisions/D2/answer":     {`{"answer":"no"}`, http.StatusConflict},
		"/api/board/sessions/S3/decisions/D1/answer?x=1": {`{"answer":"api.log","surprise":1}`, http.StatusBadRequest},
	} {
		if code := post(target, c.body); code != c.code {
			t.Errorf("%s %s: %d, want %d", target, c.body, code, c.code)
		}
	}
	if code := post("/api/board/sessions/S3/decisions/D1/answer", `{"answer":"api.log","note":"`+strings.Repeat("x", store.MaxDecisionNote+1)+`"}`); code != http.StatusBadRequest {
		t.Errorf("long note: %d", code)
	}
	if gotArgs != nil {
		t.Fatalf("ran af for a refused request: %q", gotArgs)
	}
	rec := send(h, http.MethodPost, "/api/board/sessions/S3/decisions/D1/answer", `{"answer":"db.log","note":"  -the database --force  "}`,
		withHeader(TokenHeader, tokenOf(h)), withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"answer":"db.log"`) {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
	}
	want := []string{"board", "decide", "S3", "D1", "--db=" + path, "--answer=db.log", "--by=person (viewer)", "--note=-the database --force"}
	if !slices.Equal(gotArgs, want) {
		t.Fatalf("args %q\nwant %q", gotArgs, want)
	}
	for _, kv := range gotEnv {
		if strings.Contains(kv, "sk-must-not-pass") {
			t.Fatal("af board decide got the key")
		}
	}
	d, _ := w.GetDecision(ctx, "S3", "D1")
	tk, _ := w.GetTask(ctx, "S3", "T1")
	if d.Status != store.DecisionAnswered || d.AnsweredBy != "person (viewer)" || d.Note != "-the database --force" || tk.Status != store.TaskOpen {
		t.Fatalf("decision %+v task %+v", d, tk)
	}
	// An in-page agent may answer; the record says it was the agent, on
	// the person's behalf, and the card can show it.
	if _, err := w.AskDecision(ctx, store.Decision{SessionID: "S3", Kind: board.KindPlannerQuestion, Question: "Go on?",
		Options: []string{"yes", "no"}, Default: "no", WaitUntil: time.Now().Add(time.Hour)}, "", store.Actor{Agent: "planner"}); err != nil {
		t.Fatal(err)
	}
	if code := post("/api/board/sessions/S3/decisions/D3/answer", `{"answer":"yes"}`, withHeader(ActorHeader, "agent"),
		withHeader(AgentHeader, "claude tour")); code != http.StatusOK {
		t.Fatalf("agent answer: %d", code)
	}
	if d3, _ := w.GetDecision(ctx, "S3", "D3"); d3.AnsweredBy != "agent claudetour, on the person's behalf (viewer)" {
		t.Fatalf("agent answer recorded as %q", d3.AnsweredBy)
	}
	var detail boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S3", &detail)
	if !detail.Decisions[2].AnsweredByAgent || detail.Decisions[0].AnsweredByAgent {
		t.Fatalf("decisions %+v", detail.Decisions)
	}
	ro, _ := boardServer(t)
	if rec := send(ro, http.MethodPost, "/api/board/sessions/S3/decisions/D1/answer", `{"answer":"api.log"}`); rec.Code == http.StatusOK {
		t.Fatal("read-only server answered a decision")
	}
}

// The brief fields of a chat send are each one fixed element, leave the
// chat's caps and reserve alone, and only tighten.
func TestChatBriefFieldsLeaveCapsAlone(t *testing.T) {
	s, h, path := namedServer(t)
	root := corpusRoot(t, s)
	seedBoard(t, path)
	seedDecision(t, path)
	start := func(q map[string]any) jobOut {
		t.Helper()
		if _, ok := q["message"]; !ok {
			q["message"] = "same message"
		}
		q["root"] = root
		rec := writeReq(t, h, http.MethodPost, "/api/chat/send", q)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("chat %v = %d %s", q, rec.Code, rec.Body.String())
		}
		waitJob(t, h, ended)
		return decode[jobOut](t, rec)
	}
	base := start(map[string]any{})
	sneaky := "-max-model-calls=99999"
	with := start(map[string]any{"success_criteria": []string{sneaky, "cites the file"}, "escalate": []string{"worker_decision"}, "review": false,
		"wake_rule": "queue_empty", "worker_visibility": "own",
		"decision_wait_minutes": 3, "decision": map[string]any{"session": "S3", "id": "D1", "answer": "db.log", "note": "-chat-max-turns=999"}})
	if base.Reserve != with.Reserve || base.Tokens != with.Tokens || fmt.Sprint(base.Set) != fmt.Sprint(with.Set) {
		t.Fatalf("reserve or caps moved: %d %v / %d %v", base.Reserve, base.Set, with.Reserve, with.Set)
	}
	added := []string{"-criterion=" + sneaky, "-criterion=cites the file", "-escalate=planner_decision,worker_decision,task_failed,gate_ask",
		"-decision-wait=3m0s", "-decision=S3/D1", "-decision-answer=db.log", "-decision-note=-chat-max-turns=999", "-review=off",
		"-wake=queue_empty", "-worker-visibility=own"}
	var rest []string
	for _, a := range with.Job.Args {
		if !slices.Contains(added, a) {
			rest = append(rest, a)
		}
	}
	if !slices.Equal(rest, base.Job.Args) {
		t.Fatalf("arguments differ beyond the brief:\n%q\n%q", base.Job.Args, with.Job.Args)
	}
	for _, a := range added {
		if !slices.Contains(with.Job.Args, a) {
			t.Fatalf("args %q lack %q", with.Job.Args, a)
		}
	}
	if !slices.Contains(with.Job.Args, "-max-model-calls=300") || !slices.Contains(with.Job.Args, "-max-wall-time=30m0s") {
		t.Fatalf("args = %q", with.Job.Args)
	}
	// A decision answer alone is a message of its own.
	only := start(map[string]any{"message": "", "decision": map[string]any{"session": "S3", "id": "D1", "answer": "api.log"}})
	if !slices.Contains(only.Job.Args, "-message=(answering decision D1)") {
		t.Fatalf("args = %q", only.Job.Args)
	}
	for _, q := range []map[string]any{
		{"success_criteria": []string{strings.Repeat("x", board.MaxCriterionChars+1)}},
		{"success_criteria": []string{"bell \x07"}},
		{"success_criteria": strings.Split("a b c d e f g h i j k", " ")},
		{"escalate": []string{"everything"}},
		{"escalate": []string{"task_failed -max-model-calls=9"}},
		{"decision_wait_minutes": 11},
		{"review": "yes"},
		{"wake_rule": "sometimes"},
		{"wake_rule": "new_facts -max-model-calls=9"},
		{"worker_visibility": "everything"},
		{"decision_wait_minutes": -1},
		{"decision": map[string]any{"session": "S3", "id": "D1", "answer": "both"}},
		{"decision": map[string]any{"session": "S3", "id": "D2", "answer": "yes"}},
		{"decision": map[string]any{"session": "-S3", "id": "D1", "answer": "api.log"}},
		{"decision": map[string]any{"session": "S3", "id": "D1 -x", "answer": "api.log"}},
	} {
		q["message"], q["root"] = "m", root
		if rec := writeReq(t, h, http.MethodPost, "/api/chat/send", q); rec.Code != http.StatusBadRequest {
			t.Errorf("%v = %d %s", q, rec.Code, rec.Body.String())
		}
	}
}

func TestDirectionRouteAndNow(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	seedDecision(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// A worker run in progress for the now view.
	w.AppendEvent(ctx, store.Event{SessionID: "S3", RunID: "w1", Agent: "worker-1", Type: board.EventRunStarted, DataJSON: `{"role":"worker","task_id":"T1"}`})
	var gotArgs []string
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		gotArgs = args
		val := func(name string) string {
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
					return v
				}
			}
			return ""
		}
		d, err := w.PostDirection(ctx, store.Direction{SessionID: args[2], Text: val("text"), TaskID: val("task"), To: val("to"),
			Action: val("action"), By: val("by")}, store.Actor{Agent: "af board direct"})
		return "recorded " + d.ID, err
	}
	post := func(target, body string, opts ...reqOpt) *httptest.ResponseRecorder {
		return send(h, http.MethodPost, target, body, append([]reqOpt{withHeader(TokenHeader, tokenOf(h)), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json")}, opts...)...)
	}
	for body, code := range map[string]int{
		`{"text":""}`:                                  http.StatusBadRequest,
		`{"text":"x","task":"T1 --force"}`:             http.StatusBadRequest,
		`{"text":"x","to":"gate"}`:                     http.StatusBadRequest,
		`{"text":"x","action":"raise_limits"}`:         http.StatusBadRequest,
		`{"text":"x","action":"cancel"}`:               http.StatusBadRequest,
		`{"text":"x","max_model_calls":999}`:           http.StatusBadRequest,
		`{"text":"` + strings.Repeat("x", 2001) + `"}`: http.StatusBadRequest,
	} {
		if rec := post("/api/board/sessions/S3/directions", body); rec.Code != code {
			t.Errorf("%.60s: %d, want %d", body, rec.Code, code)
		}
	}
	if rec := post("/api/board/sessions/nope/directions", `{"text":"x"}`); rec.Code != http.StatusNotFound {
		t.Errorf("unknown session: %d", rec.Code)
	}
	if rec := post("/api/board/sessions/S1/directions", `{"text":"x"}`); rec.Code != http.StatusConflict {
		t.Errorf("ended session: %d", rec.Code)
	}
	if gotArgs != nil {
		t.Fatalf("ran af for a refused request: %q", gotArgs)
	}
	rec := post("/api/board/sessions/S3/directions", `{"text":"--action=cancel Focus on api.log","task":"T1","action":"replan"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"P1"`) {
		t.Fatalf("direction: %d %s", rec.Code, rec.Body.String())
	}
	want := []string{"board", "direct", "S3", "--db=" + path, "--text=--action=cancel Focus on api.log", "--by=person (viewer)", "--task=T1", "--action=replan"}
	if !slices.Equal(gotArgs, want) {
		t.Fatalf("args %q\nwant %q", gotArgs, want)
	}
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S3", &d)
	if len(d.Directions) != 1 || d.Directions[0].Action != "replan" || d.Directions[0].For != "task" || d.Directions[0].Status != "posted" ||
		d.Directions[0].By != "person (viewer)" || !strings.Contains(d.Directions[0].State, "not yet seen") {
		t.Fatalf("directions %+v", d.Directions)
	}
	// An in-page agent's direction is recorded as the agent's.
	if rec := post("/api/board/sessions/S3/directions", `{"text":"also check db.log"}`, withHeader(ActorHeader, "agent"), withHeader(AgentHeader, "tour")); rec.Code != http.StatusOK {
		t.Fatalf("agent direction: %d %s", rec.Code, rec.Body.String())
	}
	getJSON(t, h, "/api/board/sessions/S3", &d)
	if len(d.Directions) != 2 || d.Directions[1].By != "agent tour, on the person's behalf (viewer)" || !d.Directions[1].ByAgent || d.Directions[0].ByAgent {
		t.Fatalf("directions %+v", d.Directions)
	}
	if len(d.Decisions) != 2 {
		t.Fatalf("a direction showed up as a decision: %+v", d.Decisions)
	}
	if len(d.Now) != 1 || d.Now[0].Agent != "worker-1" || d.Now[0].State != board.NowWorking || d.Now[0].TaskID != "T1" ||
		d.Now[0].Title != "count" || d.Now[0].Since == "" || d.Now[0].Doing != "working on T1" {
		t.Fatalf("now %+v", d.Now)
	}
}

// A failed af board decide or direct reports the command's own reason in
// error, with a 4xx status when the request is the cause.
func TestDecideAndDirectFailuresSayWhy(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	seedDecision(t, path)
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	reply := ""
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		return reply, errors.New("exit status 1")
	}
	for _, c := range []struct {
		target, body, out string
		code              int
		want              string
	}{
		{"/api/board/sessions/S3/decisions/D1/answer", `{"answer":"api.log"}`, "\naf: board decide: S3 D1: store: the session has ended\n",
			http.StatusConflict, "af board decide refused: board decide: S3 D1: store: the session has ended"},
		{"/api/board/sessions/S3/decisions/D1/answer", `{"answer":"api.log"}`, "af: board decide: S3 D1: store: the decision is no longer waiting for an answer: D1 is answered",
			http.StatusConflict, "no longer waiting"},
		{"/api/board/sessions/S3/directions", `{"text":"x","task":"T2","action":"reopen"}`,
			"af: board direct: store: the task is not in a state that allows this: task T2 is waiting; only a failed task can be reopened",
			http.StatusConflict, "af board direct refused: board direct: store: the task is not in a state"},
		{"/api/board/sessions/S3/directions", `{"text":"x","task":"T9"}`, `af: board direct: store: not found: no task "T9"`,
			http.StatusNotFound, "no task"},
		{"/api/board/sessions/S3/directions", `{"text":"x"}`, "", http.StatusInternalServerError, "af board direct refused: exit status 1"},
		{"/api/board/sessions/S3/directions", `{"text":"x"}`, "af: database is locked", http.StatusInternalServerError, "database is locked"},
	} {
		reply = c.out
		rec := writeReq(t, h, http.MethodPost, c.target, json.RawMessage(c.body))
		var got struct {
			Error string `json:"error"`
		}
		json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != c.code || !strings.Contains(got.Error, c.want) {
			t.Errorf("%s %q: %d %q, want %d %q", c.target, c.out, rec.Code, got.Error, c.code, c.want)
		}
	}
}

// The session route carries the wake rule and visibility, invalidated tasks
// with their reason and links, and retracted findings.
func TestBoardAPIInvalidatedAndRetracted(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	if _, err := board.CreateSession(ctx, w, "count", cfg, store.Session{ID: "S9"}, store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	p := store.Actor{Agent: "planner"}
	w.AddTask(ctx, store.Task{SessionID: "S9", Title: "count all", Round: 1}, 0, p)
	w.AppendEvent(ctx, store.Event{SessionID: "S9", Agent: "planner", Type: board.EventRoundNoted, DataJSON: `{"round":1,"note":"round 1: find the logs"}`})
	w.PostFinding(ctx, store.Finding{SessionID: "S9", TaskID: "T1", Text: "db.log has 3"}, store.Actor{Agent: "worker-1"})
	w.PostFinding(ctx, store.Finding{SessionID: "S9", TaskID: "T1", Text: "api.log has 7"}, store.Actor{Agent: "worker-1"})
	if _, _, err := w.InvalidateTask(ctx, "S9", "T1", "only api.log", "planner wake 2", &store.Task{Title: "count api.log", Round: 2}, 0, p); err != nil {
		t.Fatal(err)
	}
	if _, err := w.RetractFinding(ctx, "S9", "F1", "out of scope", p); err != nil {
		t.Fatal(err)
	}
	w.Close()
	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S9", &d)
	if d.Settings.WakeRule != board.WakeOnCompletion || d.Settings.WorkerVisibility != board.VisAll || d.Settings.WakeSettle != "5s" ||
		d.Settings.MaxPlannerWakes != 30 || d.Settings.MaxTasksPerWake != 4 || !d.Settings.Rounds {
		t.Fatalf("settings %+v", d.Settings)
	}
	t1, t2 := d.Tasks[0], d.Tasks[1]
	if t1.Status != store.TaskInvalidated || t1.InvalidReason != "only api.log" || t1.InvalidBy != "planner wake 2" || t1.ReplacedBy != "T2" ||
		t2.Replaces != "T1" || d.Counts.Invalidated != 1 || d.Counts.Open != 1 || t1.Round != 1 || t2.Round != 2 {
		t.Fatalf("tasks %+v %+v counts %+v", t1, t2, d.Counts)
	}
	if len(d.Rounds) != 2 || d.Rounds[0].Round != 1 || d.Rounds[0].Note != "round 1: find the logs" || d.Rounds[0].Tasks[0] != "T1" ||
		d.Rounds[1].Round != 2 || d.Rounds[1].Tasks[0] != "T2" {
		t.Fatalf("rounds %+v", d.Rounds)
	}
	f1, f2 := d.Findings[0], d.Findings[1]
	if !f1.Retracted || f1.RetractReason != "out of scope" || f1.RetractedBy != "planner" || f1.RetractedAt == "" || !f1.FromInvalidatedTask ||
		f2.Retracted || !f2.FromInvalidatedTask {
		t.Fatalf("findings %+v %+v", f1, f2)
	}
}
