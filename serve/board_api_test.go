package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// seedBoard adds a finished board session with two tasks, a finding, a
// planner and a worker run, and a two-turn chat that posted it.
func seedBoard(t *testing.T, path string) string {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	mkRun := func(id, role, name, session, parent, task, final string, at time.Time) {
		if err := w.CreateRun(ctx, store.Run{ID: id, StartedAt: at, Task: task, Model: "m", Policy: "none", TokenCounter: "est",
			ConfigJSON: `{"board_config":{"root":"/x"}}`,
			RunLinks:   store.RunLinks{SessionID: session, AgentRole: role, AgentName: name, ParentRunID: parent}}); err != nil {
			t.Fatal(err)
		}
		if err := w.FinishRun(ctx, id, at.Add(time.Second), "completed", "", final); err != nil {
			t.Fatal(err)
		}
	}
	mkRun("chat1", board.RoleChat, "chat", "", "", "count the <b>errors</b>", "Posted it.", start)
	sid := "S1"
	if err := w.CreateSession(ctx, store.Session{ID: sid, Goal: "Count <script>x</script> errors", StartedAt: start,
		ConfigJSON: `{"workers":2}`, AxesJSON: `{"workers":2}`, GroupID: "G1"}, store.Actor{RunID: "chat1", Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	w.AppendEvent(ctx, store.Event{SessionID: sid, RunID: "chat1", Agent: "chat", Type: board.EventGoalPosted, DataJSON: `{"session_id":"S1"}`})
	w.StartSession(ctx, sid, map[string]any{"pid": 1}, store.Actor{Agent: board.RunnerAgent})
	p := store.Actor{RunID: "plan1", Agent: "planner"}
	mkRun("plan1", board.RolePlanner, "planner", sid, "", "plan", "ok", start.Add(time.Second))
	ev := func(run, agent, typ, data string, at time.Time) {
		if _, err := w.AppendEvent(ctx, store.Event{SessionID: sid, RunID: run, Agent: agent, Type: typ, DataJSON: data, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	ev("plan1", "planner", board.EventRunStarted, `{"role":"planner","wake":1}`, start.Add(time.Second))
	ev("plan1", "planner", board.EventRunEnded, `{"role":"planner","reason":"completed","calls":2}`, start.Add(20*time.Second))
	ev("work1", "worker-1", board.EventRunStarted, `{"role":"worker","task_id":"T1"}`, start.Add(25*time.Second))
	ev("work1", "worker-1", board.EventRunEnded, `{"role":"worker","task_id":"T1","reason":"completed","calls":3}`, start.Add(90*time.Second))
	w.AddTask(ctx, store.Task{SessionID: sid, Title: "read api.log", Detail: "count"}, 0, p)
	w.AddTask(ctx, store.Task{SessionID: sid, Title: "follow up", ParentTaskID: "T1"}, 0, p)
	wk := store.Actor{RunID: "work1", Agent: "worker-1"}
	mkRun("work1", board.RoleWorker, "worker-1", sid, "", "YOUR TASK (T1)", "done", start.Add(2*time.Second))
	w.ClaimTask(ctx, sid, "T1", "worker-1", wk)
	w.PostFinding(ctx, store.Finding{SessionID: sid, TaskID: "T1", Text: "7 errors", RefsJSON: `["T1"]`}, wk)
	w.CompleteTask(ctx, sid, "T1", "worker-1", store.TaskDone, "7", nil, wk)
	w.DropTask(ctx, sid, "T2", "not needed", p)
	w.AppendEvent(ctx, store.Event{SessionID: sid, RunID: "plan1", Agent: "planner", Type: board.EventGoalFinished, DataJSON: `{"summary":"there are 7"}`})
	w.FinishSession(ctx, sid, board.OutcomeGoalMet, "", store.Actor{Agent: board.RunnerAgent})
	mkRun("chat2", board.RoleChat, "chat", "", "chat1", "and now?", "It found 7.", start.Add(time.Minute))
	return sid
}

func boardServer(t *testing.T) (http.Handler, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	sid := seedBoard(t, path)
	s := New(path)
	t.Cleanup(func() { s.Close() })
	return testHandler(s, false), sid
}

func TestBoardAPI(t *testing.T) {
	h, sid := boardServer(t)
	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
		Total    int                   `json:"total"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	if list.Total != 1 || len(list.Sessions) != 1 || list.Sessions[0].ID != sid || list.Sessions[0].Tasks.Done != 1 ||
		list.Sessions[0].Tasks.Dropped != 1 || list.Sessions[0].Findings != 1 || list.Sessions[0].Runs != 2 || list.Sessions[0].Outcome != "goal_met" {
		t.Fatalf("list %+v", list)
	}

	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/"+sid, &d)
	if d.Session.Goal != "Count <script>x</script> errors" || d.Session.GroupID != "G1" || string(d.Session.Axes) != `{"workers":2}` ||
		!strings.Contains(string(d.Session.Config), `"workers":2`) || !d.Started || !d.Ended || d.Answer != "there are 7" || d.Version == "" {
		t.Fatalf("detail session %+v", d)
	}
	if len(d.Tasks) != 2 || d.Tasks[1].Parent != "T1" || d.Tasks[0].ClaimedBy != "worker-1" || d.Tasks[0].Result != "7" ||
		d.Tasks[1].Status != "dropped" || d.Counts.Done != 1 || d.Counts.Dropped != 1 {
		t.Fatalf("tasks %+v counts %+v", d.Tasks, d.Counts)
	}
	if len(d.Findings) != 1 || d.Findings[0].Task != "T1" || len(d.Findings[0].Refs) != 1 || d.Findings[0].Author != "worker-1" {
		t.Fatalf("findings %+v", d.Findings)
	}
	if len(d.Runs) != 2 || d.Runs[0].ID != "plan1" || d.Runs[1].AgentName != "worker-1" {
		t.Fatalf("runs %+v", d.Runs)
	}
	types := map[string]int{}
	for _, e := range d.Events {
		types[e.Type]++
		if !json.Valid(e.Data) {
			t.Fatalf("event data %s", e.Data)
		}
	}
	if types[store.EventTaskAdded] != 2 || types[store.EventSessionEnded] != 1 || types[board.EventGoalPosted] != 1 || d.EventsTruncated {
		t.Fatalf("events %v", types)
	}
	if rec := do(h, http.MethodGet, "/api/board/sessions/nope", testHost); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", rec.Code)
	}
	var v struct {
		Version string `json:"version"`
		Ended   bool   `json:"ended"`
	}
	getJSON(t, h, "/api/board/sessions/"+sid+"/version", &v)
	if v.Version != d.Version || !v.Ended {
		t.Fatalf("version %+v", v)
	}
}

func TestChatAPI(t *testing.T) {
	h, sid := boardServer(t)
	var list struct {
		Conversations []chatListItemJSON `json:"conversations"`
	}
	getJSON(t, h, "/api/chat/conversations", &list)
	if len(list.Conversations) != 1 {
		t.Fatalf("conversations %+v", list)
	}
	c := list.Conversations[0]
	if c.Run != "chat2" || c.Turns != 2 || c.FirstMessage != "count the <b>errors</b>" || c.LastMessage != "and now?" {
		t.Fatalf("conversation %+v", c)
	}
	var conv chatConversationJSON
	getJSON(t, h, "/api/chat/conversations/chat2", &conv)
	if len(conv.Turns) != 2 || conv.Turns[0].Reply != "Posted it." || conv.Turns[1].Message != "and now?" || len(conv.Next) != 0 {
		t.Fatalf("turns %+v", conv)
	}
	if ss := conv.Turns[0].Sessions; len(ss) != 1 || ss[0].ID != sid || ss[0].Outcome != "goal_met" {
		t.Fatalf("sessions of turn 1 %+v", ss)
	}
	getJSON(t, h, "/api/chat/conversations/chat1", &conv)
	if len(conv.Turns) != 1 || len(conv.Next) != 1 || conv.Next[0] != "chat2" {
		t.Fatalf("partial conversation %+v", conv)
	}
	if rec := do(h, http.MethodGet, "/api/chat/conversations/plan1", testHost); rec.Code != http.StatusBadRequest {
		t.Fatalf("planner run as a conversation: %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/api/chat/conversations/nope", testHost); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d", rec.Code)
	}
	// Read-only: the send route does not exist.
	if rec := send(h, http.MethodPost, "/api/chat/send", `{"message":"x"}`); rec.Code == http.StatusAccepted {
		t.Fatal("read-only server accepted a chat send")
	}
}

func TestChatSend(t *testing.T) {
	env := func(o *Options) {
		o.Getenv = func(k string) string {
			switch k {
			case envBaseURL:
				return "http://127.0.0.1:1/v1"
			case envModel:
				return "m"
			}
			return ""
		}
	}
	srv, h, path := newWriteServer(t, env)
	seedBoard(t, path)
	tok := tokenOf(h)
	post := func(body string) *httptest.ResponseRecorder {
		return send(h, http.MethodPost, "/api/chat/send", body, withHeader(TokenHeader, tok), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json"))
	}
	// Roots must be inside the allow-list (by default the corpus folder).
	root := filepath.Join(srv.corpusDir, "logs")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if rec := post(`{"message":"hi","root":"` + outside + `"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"locked"`) {
		t.Fatalf("root outside the allow-list: %d %s", rec.Code, rec.Body.String())
	}
	for body, want := range map[string]string{
		`{"message":""}`:                                             "the message is empty",
		`{"message":"hi"}`:                                           "choose a root folder",
		`{"message":"hi","continue":"plan1"}`:                        "not a chat run",
		`{"message":"hi","continue":"nope"}`:                         "no run nope",
		`{"message":"hi","root":"` + root + `","workers":9}`:         "workers must be between 1 and 8",
		`{"message":"hi","root":"` + root + `","decomposition":"x"}`: "decomposition must be",
		`{"message":"hi","surprise":1}`:                              "unknown field",
	} {
		rec := post(body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %q", body, rec.Code, rec.Body.String(), want)
		}
	}
	rec := post(`{"message":"  and then?  ","continue":"chat2","workers":3,"decomposition":"fine"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	var out jobOut
	json.Unmarshal(rec.Body.Bytes(), &out)
	want := []string{"-db=" + path, "-message=and then?", "-continue=chat2", "-workers=3", "-decomposition=fine",
		"-chat-max-turns=20", "-max-model-calls=300", "-max-goals-per-turn=1", "-chat-timeout=15m0s", "-max-wall-time=30m0s", "-started-by=viewer"}
	if out.Job == nil || out.Job.Command != "chat" || strings.Join(out.Job.Args, "|") != strings.Join(want, "|") {
		t.Fatalf("job %+v", out.Job)
	}
}

func TestBoardStopRoute(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CreateSession(ctx, store.Session{ID: "S2", Goal: "still going"}, store.Actor{Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	// Stand in for the af subprocess: check its arguments, then do what af
	// board stop does, through a read-write handle of our own.
	var gotArgs, gotEnv []string
	t.Setenv(envKey, "sk-must-not-pass")
	t.Setenv(envBaseURL, "http://inherited.example/v1")
	// Named endpoints' keys and af fork's per-endpoint variables stay out too.
	t.Setenv("AF_KEY_OTHER", "sk-must-not-pass-other")
	t.Setenv("AF_ENDPOINT_1_KEY", "sk-must-not-pass-fork")
	t.Setenv("AF_ENDPOINT_1_URL", "http://inherited.example/v1")
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		gotArgs, gotEnv = args, env
		res, err := board.StopSession(ctx, w, args[2], board.StopOptions{Wait: -1, Force: strings.Contains(strings.Join(args, " "), "--force"),
			Actor: store.Actor{Agent: "af board stop"}})
		return fmt.Sprintf("ended=%v", res.Ended), err
	}
	tok := tokenOf(h)
	post := func(target, body string) *httptest.ResponseRecorder {
		return send(h, http.MethodPost, target, body, withHeader(TokenHeader, tok), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json"))
	}
	for target, code := range map[string]int{
		"/api/board/sessions/nope/stop":   http.StatusNotFound,
		"/api/board/sessions/-x/stop":     http.StatusBadRequest,
		"/api/board/sessions/..%2Fx/stop": http.StatusBadRequest,
	} {
		if rec := post(target, `{}`); rec.Code != code {
			t.Errorf("%s: %d %s, want %d", target, rec.Code, rec.Body.String(), code)
		}
	}
	if rec := post("/api/board/sessions/S2/stop", `{"surprise":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	if gotArgs != nil {
		t.Fatalf("ran af for a refused request: %v", gotArgs)
	}
	rec := post("/api/board/sessions/S2/stop", `{"force":true}`)
	var out struct {
		Ended   bool   `json:"ended"`
		Outcome string `json:"outcome"`
		Output  string `json:"output"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || !out.Ended || out.Outcome != board.OutcomeCancelled || out.Output != "ended=true" {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	want := "board stop S2 --db " + path + " --wait 10s --reason stopped from the viewer by person (viewer) --force"
	if strings.Join(gotArgs, " ") != want {
		t.Fatalf("args %q\nwant %q", strings.Join(gotArgs, " "), want)
	}
	// af board stop calls no model: it gets no key and no endpoint.
	if len(gotEnv) == 0 {
		t.Fatal("af board stop got no environment at all (PATH and HOME should pass)")
	}
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, envKey+"=") || strings.HasPrefix(kv, envBaseURL+"=") || strings.Contains(kv, "sk-must-not-pass") ||
			strings.HasPrefix(kv, "AF_KEY_") || strings.HasPrefix(kv, "AF_ENDPOINT_") {
			t.Errorf("af board stop inherited %q", kv)
		}
	}
	// Without the token, or on a read-only server, there is no stop.
	if rec := send(h, http.MethodPost, "/api/board/sessions/S2/stop", `{}`, withHeader("Origin", testOrigin), noToken); rec.Code == http.StatusOK {
		t.Fatal("stop accepted without the token")
	}
	ro, _ := boardServer(t)
	if rec := send(ro, http.MethodPost, "/api/board/sessions/S1/stop", `{}`); rec.Code == http.StatusOK {
		t.Fatal("read-only server ran a stop")
	}
}
