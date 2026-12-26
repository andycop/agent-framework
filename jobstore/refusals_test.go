package jobstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/store"
)

// What a job is refused is kept with who asked: the session, the goal, the
// run and the agent. A name that is not the session's is only in the reason.
func TestRefusalsAreKept(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	must(t, db.CreateSession(ctx, store.Session{ID: "S2", Goal: "other"}, store.Actor{}))
	c := jobtest.Connect(t, db, jobstore.RunnerScope("job 7's runner", "S1").Job("7"))
	must(t, c.StartSession(ctx, "S1", nil, store.Actor{}))
	must(t, c.CreateRunWith(ctx, store.Run{ID: "W1", RunLinks: store.RunLinks{SessionID: "S1", AgentRole: "worker", AgentName: "worker-1"}}, store.Provenance{}))
	if rs, err := db.Refusals(ctx, "", 10); err != nil || len(rs) != 0 {
		t.Fatalf("before any: %+v %v", rs, err)
	}
	refused(t, "a task elsewhere", e1(c.AddTask(ctx, store.Task{SessionID: "S2", Title: "x"}, 0, store.Actor{RunID: "W1", Agent: "worker-1"})))
	refused(t, "a report as nobody", e1(c.AddReport(ctx, store.Report{SessionID: "S1", Text: "x"}, store.Actor{Agent: "root"})))
	refused(t, "a draft", c.RunDraft(ctx, "S2", "x", store.Actor{Agent: "planner"}))
	rs, err := db.Refusals(ctx, "S1", 10)
	must(t, err)
	if len(rs) != 3 {
		t.Fatalf("%d refusals: %+v", len(rs), rs)
	}
	want := []store.Refusal{
		{RunID: "", Agent: "planner", Method: "RunDraft", Reason: "RunDraft is not for a session runner job"},
		{RunID: "", Agent: "", Method: "AddReport", Reason: `"root" is not one of this session's agents`},
		{RunID: "W1", Agent: "worker-1", Method: "AddTask", Reason: `session "S2" is not this job's`},
	}
	for i, r := range rs {
		if time.Since(r.At) > time.Minute || r.ID == 0 {
			t.Errorf("%+v", r)
		}
		w := want[i]
		w.ID, w.At, w.Kind, w.Job, w.JobKind, w.SessionID, w.Goal, w.Count = r.ID, r.At, store.RefusalJob, "7", "session runner", "S1", 1, 1
		if r != w {
			t.Errorf("kept %+v\nwant %+v", r, w)
		}
	}
	if n, err := db.SessionRefusals(ctx); err != nil || n["S1"] != 3 || n["S2"] != 0 {
		t.Errorf("counted %v %v", n, err)
	}
}

// A chat's are kept with its own run, and a channel that sends something
// else than requests is one more.
func TestRefusalsOfAChatAndOfGarbage(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	c := jobtest.Connect(t, db, jobstore.ChatScope("job 1", "").Job("1"))
	must(t, c.CreateRunWith(ctx, store.Run{ID: "C1", RunLinks: store.RunLinks{AgentRole: "chat", AgentName: "chat"}}, store.Provenance{}))
	refused(t, "a session", c.CreateSession(ctx, store.Session{ID: "S9", Goal: "g"}, store.Actor{}))
	conn, _ := jobtest.Raw(t, db, jobstore.RunScope("job 2").Job("2"), t.Logf)
	conn.Write([]byte("\x00\x00\x00\x02hi"))
	conn.Read(make([]byte, 1)) // until the server closes it
	rs, err := db.Refusals(ctx, "", 10)
	must(t, err)
	if len(rs) != 2 || rs[0].Job != "2" || rs[0].Method != "" || !strings.HasPrefix(rs[0].Reason, "not a request") ||
		rs[1].RunID != "C1" || rs[1].Agent != "chat" || rs[1].JobKind != "chat" {
		t.Fatalf("%+v", rs)
	}
}

// A flood of refusals is counted, not kept.
func TestAFloodOfRefusalsIsCounted(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	c, end := jobtest.ConnectConn(t, db, jobstore.RunnerScope("flood", "S1").Job("1"), func(string, ...any) {})
	const sent = store.MaxRefusals + 1000
	for range sent {
		refused(t, "a task", e1(c.AddTask(ctx, store.Task{SessionID: "S2", Title: strings.Repeat("x", 2000)}, 0, store.Actor{})))
	}
	end.Close()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		n, err := db.SessionRefusals(ctx)
		must(t, err)
		if n["S1"] == sent {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%d of %d counted", n["S1"], sent)
		}
	}
	if rs, err := db.Refusals(ctx, "", 10_000); err != nil || len(rs) != store.MaxRefusals+1 || rs[0].Count != sent-store.MaxRefusals {
		t.Errorf("%d rows kept, %+v, %v", len(rs), rs[0], err)
	}
}
