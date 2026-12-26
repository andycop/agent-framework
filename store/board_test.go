package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func boardDB(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func eventTypes(t *testing.T, db *DB, session string) []string {
	t.Helper()
	evs, err := db.SessionEvents(context.Background(), session, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func TestSessionLifecycleAndEvents(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	planner := Actor{RunID: "run-p", Agent: "planner"}
	if err := db.CreateSession(ctx, Session{ID: "s1", Goal: "count errors", ConfigJSON: `{"workers":2}`, GroupID: "g1"}, Actor{Agent: "cli"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, Session{ID: "s2", Goal: " "}, Actor{}); err == nil {
		t.Fatal("empty goal accepted")
	}
	if err := db.CreateSession(ctx, Session{ID: "s3", Goal: "g", ConfigJSON: "{"}, Actor{}); err == nil {
		t.Fatal("bad config JSON accepted")
	}
	got, err := db.GetSession(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal != "count errors" || got.ConfigJSON != `{"workers":2}` || got.AxesJSON != "{}" || got.GroupID != "g1" || !got.EndedAt.IsZero() {
		t.Fatalf("session round trip: %+v", got)
	}
	if _, err := db.GetSession(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	t1, err := db.AddTask(ctx, Task{SessionID: "s1", Title: "read api.log", Detail: "count ERROR lines"}, 0, planner)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := db.AddTask(ctx, Task{SessionID: "s1", Title: "follow up", ParentTaskID: t1.ID}, 0, planner)
	if err != nil {
		t.Fatal(err)
	}
	if t1.ID != "T1" || t2.ID != "T2" || t2.ParentTaskID != "T1" || t1.CreatedBy != "planner" || t1.Status != TaskOpen {
		t.Fatalf("task ids: %+v %+v", t1, t2)
	}
	if err := db.StartSession(ctx, "s1", map[string]any{"pid": 1}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "s1", nil, Actor{Agent: "runner"}); !errors.Is(err, ErrSessionStarted) {
		t.Fatalf("second start: %v", err)
	}
	if err := db.FinishSession(ctx, "s1", "goal_met", "done", planner); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishSession(ctx, "s1", "error", "", planner); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("second finish: %v", err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "s1", Title: "late"}, 0, planner); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("add after end: %v", err)
	}
	if _, _, err := db.ClaimNextTask(ctx, "s1", "w1", Actor{Agent: "w1"}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("claim after end: %v", err)
	}
	got, _ = db.GetSession(ctx, "s1")
	if got.Outcome != "goal_met" || got.EndedAt.IsZero() {
		t.Fatalf("finished session: %+v", got)
	}
	// Grouping works after the end, is idempotent, and never moves a
	// session between groups.
	if err := db.SetSessionGroup(ctx, "s1", "g1", Actor{}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSessionGroup(ctx, "s1", "g2", Actor{}); err == nil {
		t.Fatal("moved a session to another group")
	}
	if gs, _ := db.GroupSessions(ctx, "g1"); len(gs) != 1 || gs[0].ID != "s1" {
		t.Fatalf("group sessions %+v", gs)
	}
	if err := db.StartSession(ctx, "s1", nil, Actor{}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("start after end: %v", err)
	}
	want := []string{EventSessionCreated, EventTaskAdded, EventTaskAdded, EventSessionStarted, EventGoalEnded, EventSessionEnded}
	if g := eventTypes(t, db, "s1"); strings.Join(g, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v, want %v", g, want)
	}
	evs, _ := db.SessionEvents(ctx, "s1", 0, 0)
	if evs[1].RunID != "run-p" || evs[1].Agent != "planner" || !strings.Contains(evs[1].DataJSON, `"task_id":"T1"`) {
		t.Fatalf("event attribution: %+v", evs[1])
	}
	if !strings.Contains(evs[4].DataJSON, `"outcome":"goal_met"`) {
		t.Fatalf("end event: %+v", evs[4])
	}
}

func TestFailedMutationWritesNoEvent(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	a := Actor{Agent: "planner"}
	db.CreateSession(ctx, Session{ID: "s", Goal: "g"}, a)
	before := len(eventTypes(t, db, "s"))
	if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: "x", ParentTaskID: "T9"}, 0, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad parent: %v", err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: ""}, 0, a); err == nil {
		t.Fatal("empty title accepted")
	}
	if _, err := db.PostFinding(ctx, Finding{SessionID: "s", Text: "x", RefsJSON: `["T1"]`}, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad ref: %v", err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "nope", Title: "x"}, 0, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
	if after := len(eventTypes(t, db, "s")); after != before {
		t.Fatalf("failed mutations wrote %d events", after-before)
	}
	tasks, _ := db.SessionTasks(ctx, "s")
	if len(tasks) != 0 {
		t.Fatalf("failed adds left tasks: %+v", tasks)
	}
}

func TestTaskLimit(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	a := Actor{Agent: "planner"}
	db.CreateSession(ctx, Session{ID: "s", Goal: "g"}, a)
	for i := 0; i < 3; i++ {
		if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: fmt.Sprint("t", i)}, 3, a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: "fourth"}, 3, a); !errors.Is(err, ErrTaskLimit) {
		t.Fatalf("fourth task: %v", err)
	}
	// Dropped tasks still count: the limit bounds what the planner may post.
	if _, err := db.DropTask(ctx, "s", "T1", "not needed", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: "fourth"}, 3, a); !errors.Is(err, ErrTaskLimit) {
		t.Fatalf("after drop: %v", err)
	}
}

func TestTaskTransitions(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	p := Actor{Agent: "planner"}
	w1, w2 := Actor{RunID: "r1", Agent: "worker-1"}, Actor{RunID: "r2", Agent: "worker-2"}
	db.CreateSession(ctx, Session{ID: "s", Goal: "g"}, p)
	for _, title := range []string{"a", "b", "c"} {
		db.AddTask(ctx, Task{SessionID: "s", Title: title}, 0, p)
	}
	got, ok, err := db.ClaimNextTask(ctx, "s", "worker-1", w1)
	if err != nil || !ok || got.ID != "T1" || got.Status != TaskClaimed || got.ClaimedBy != "worker-1" || got.ClaimedAt.IsZero() {
		t.Fatalf("first claim: %+v %v %v", got, ok, err)
	}
	if _, err := db.ClaimTask(ctx, "s", "T1", "worker-2", w2); !errors.Is(err, ErrTaskState) {
		t.Fatalf("claim of claimed task: %v", err)
	}
	if _, err := db.CompleteTask(ctx, "s", "T1", "worker-2", TaskDone, "x", nil, w2); !errors.Is(err, ErrTaskState) {
		t.Fatalf("complete by non-holder: %v", err)
	}
	if _, err := db.CompleteTask(ctx, "s", "T1", "worker-1", "maybe", "x", nil, w1); err == nil {
		t.Fatal("bad status accepted")
	}
	// Release returns it to the queue; the next claim gets it again.
	rel, err := db.ReleaseTask(ctx, "s", "T1", "worker-1", "timeout", w1)
	if err != nil || rel.Status != TaskOpen || rel.ClaimedBy != "" {
		t.Fatalf("release: %+v %v", rel, err)
	}
	got, ok, _ = db.ClaimNextTask(ctx, "s", "worker-2", w2)
	if !ok || got.ID != "T1" || got.ClaimedBy != "worker-2" {
		t.Fatalf("reclaim: %+v", got)
	}
	if n, _ := db.TaskClaims(ctx, "s", "T1"); n != 2 {
		t.Fatalf("T1 claims = %d, want 2", n)
	}
	done, err := db.CompleteTask(ctx, "s", "T1", "worker-2", TaskDone, "14 errors", nil, w2)
	if err != nil || done.Status != TaskDone || done.Result != "14 errors" || done.DoneAt.IsZero() {
		t.Fatalf("complete: %+v %v", done, err)
	}
	// A task dropped while claimed can no longer be completed by its holder.
	db.ClaimTask(ctx, "s", "T2", "worker-1", w1)
	dropped, err := db.DropTask(ctx, "s", "T2", "duplicate", p)
	if err != nil || dropped.Status != TaskDropped || dropped.ClaimedBy != "worker-1" {
		t.Fatalf("drop: %+v %v", dropped, err)
	}
	if _, err := db.CompleteTask(ctx, "s", "T2", "worker-1", TaskDone, "x", nil, w1); !errors.Is(err, ErrTaskState) {
		t.Fatalf("complete after drop: %v", err)
	}
	if _, err := db.DropTask(ctx, "s", "T1", "x", p); !errors.Is(err, ErrTaskState) {
		t.Fatalf("drop of done task: %v", err)
	}
	c, _ := db.CountTasks(ctx, "s")
	if c != (TaskCounts{Open: 1, Done: 1, Dropped: 1}) || c.Active() != 1 || c.Total() != 3 {
		t.Fatalf("counts %+v", c)
	}
	f, err := db.PostFinding(ctx, Finding{SessionID: "s", TaskID: "T1", Text: "errors cluster at 10:07", RefsJSON: `["T1"]`}, w2)
	if err != nil || f.ID != "F1" || f.Author != "worker-2" {
		t.Fatalf("finding: %+v %v", f, err)
	}
	f2, err := db.PostFinding(ctx, Finding{SessionID: "s", Text: "see F1", RefsJSON: `["F1","T3"]`}, w2)
	if err != nil || f2.ID != "F2" {
		t.Fatalf("second finding: %+v %v", f2, err)
	}
	if _, err := db.PostFinding(ctx, Finding{SessionID: "s", Text: "x", RefsJSON: `{"a":1}`}, w2); err == nil {
		t.Fatal("non-array refs accepted")
	}
	want := []string{EventSessionCreated, EventTaskAdded, EventTaskAdded, EventTaskAdded, EventTaskClaimed, EventTaskReleased,
		EventTaskClaimed, EventTaskCompleted, EventTaskClaimed, EventTaskDropped, EventFindingPosted, EventFindingPosted}
	if g := eventTypes(t, db, "s"); strings.Join(g, ",") != strings.Join(want, ",") {
		t.Fatalf("events\n got %v\nwant %v", g, want)
	}
}

// TestClaimIsAtomicUnderConcurrency races many claimers, through two
// separate database handles on one file (as two processes would), over a
// queue of tasks: every task must be claimed exactly once.
func TestClaimIsAtomicUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	db, path := boardDB(t)
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	p := Actor{Agent: "planner"}
	db.CreateSession(ctx, Session{ID: "s", Goal: "g"}, p)
	const tasks, claimers = 40, 8
	for i := 0; i < tasks; i++ {
		if _, err := db.AddTask(ctx, Task{SessionID: "s", Title: fmt.Sprint("task ", i)}, 0, p); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	claimedBy := map[string][]string{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, claimers)
	for c := 0; c < claimers; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			h := db
			if c%2 == 1 {
				h = db2
			}
			name := fmt.Sprint("worker-", c)
			<-start
			for {
				task, ok, err := h.ClaimNextTask(ctx, "s", name, Actor{Agent: name})
				if err != nil {
					errs <- err
					return
				}
				if !ok {
					return
				}
				mu.Lock()
				claimedBy[task.ID] = append(claimedBy[task.ID], name)
				mu.Unlock()
			}
		}(c)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(claimedBy) != tasks {
		t.Fatalf("%d tasks claimed, want %d", len(claimedBy), tasks)
	}
	for id, who := range claimedBy {
		if len(who) != 1 {
			t.Fatalf("task %s claimed by %v", id, who)
		}
	}
	all, _ := db.SessionTasks(ctx, "s")
	for _, task := range all {
		if task.Status != TaskClaimed || claimedBy[task.ID][0] != task.ClaimedBy {
			t.Fatalf("stored claim disagrees: %+v vs %v", task, claimedBy[task.ID])
		}
	}
	n := 0
	for _, typ := range eventTypes(t, db, "s") {
		if typ == EventTaskClaimed {
			n++
		}
	}
	if n != tasks {
		t.Fatalf("%d claim events, want %d", n, tasks)
	}
}

// TestConcurrentAddsGetDistinctIDs checks id assignment under concurrent
// writers on two handles.
func TestConcurrentAddsGetDistinctIDs(t *testing.T) {
	ctx := context.Background()
	db, path := boardDB(t)
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	db.CreateSession(ctx, Session{ID: "s", Goal: "g"}, Actor{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ids []string
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h := db
			if i%2 == 1 {
				h = db2
			}
			task, err := h.AddTask(ctx, Task{SessionID: "s", Title: "t"}, 0, Actor{Agent: "x"})
			if err != nil {
				t.Error(err)
				return
			}
			f, err := h.PostFinding(ctx, Finding{SessionID: "s", Text: "f"}, Actor{Agent: "x"})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			ids = append(ids, task.ID, f.ID)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	sort.Strings(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatalf("duplicate id %s", ids[i])
		}
	}
	if len(ids) != 40 {
		t.Fatalf("%d ids", len(ids))
	}
}

func TestBoardReadsOnReadOnlyHandle(t *testing.T) {
	ctx := context.Background()
	db, path := boardDB(t)
	a := Actor{Agent: "planner"}
	db.CreateSession(ctx, Session{ID: "s", Goal: "g", ParentSessionID: "s0", AxesJSON: `{"workers":3}`}, a)
	db.AddTask(ctx, Task{SessionID: "s", Title: "a", Detail: "d"}, 0, a)
	db.PostFinding(ctx, Finding{SessionID: "s", Text: "f", TaskID: "T1"}, a)
	db.CreateRun(ctx, Run{ID: "r1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est",
		RunLinks: RunLinks{SessionID: "s", AgentRole: "planner", AgentName: "planner"}})
	db.CreateRun(ctx, Run{ID: "c1", StartedAt: time.Now(), Task: "hi", Model: "m", Policy: "none", TokenCounter: "est",
		RunLinks: RunLinks{AgentRole: "chat", AgentName: "chat"}})
	if _, err := db.AppendEvent(ctx, Event{SessionID: "s", RunID: "r1", Agent: "planner", Type: "planner_woken", DataJSON: `{"wake":1}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendEvent(ctx, Event{Type: "x", DataJSON: "{"}); err == nil {
		t.Fatal("invalid event JSON accepted")
	}
	v1, ended, err := db.SessionVersion(ctx, "s")
	if err != nil || ended {
		t.Fatal(v1, ended, err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	b, err := ro.GetBoard(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if b.Session.ParentSessionID != "s0" || b.Session.AxesJSON != `{"workers":3}` || len(b.Tasks) != 1 || b.Tasks[0].Detail != "d" ||
		len(b.Findings) != 1 || b.Findings[0].TaskID != "T1" || b.Findings[0].RefsJSON != "[]" || b.LastSeq == 0 {
		t.Fatalf("board: %+v", b)
	}
	if _, err := ro.GetBoard(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing board: %v", err)
	}
	list, total, err := ro.ListSessions(ctx, 10, 0)
	if err != nil || total != 1 || len(list) != 1 || list[0].Tasks.Open != 1 || list[0].Findings != 1 || list[0].Runs != 1 {
		t.Fatalf("list: %+v %d %v", list, total, err)
	}
	runs, err := ro.SessionRuns(ctx, "s", 50)
	if err != nil || len(runs) != 1 || runs[0].AgentRole != "planner" {
		t.Fatalf("session runs: %+v %v", runs, err)
	}
	chats, err := ro.RunsByRole(ctx, "chat", 10, 50)
	if err != nil || len(chats) != 1 || chats[0].ID != "c1" {
		t.Fatalf("chat runs: %+v %v", chats, err)
	}
	tail, err := ro.SessionEventsTail(ctx, "s", 2)
	if err != nil || len(tail) != 2 || tail[1].Type != "planner_woken" {
		t.Fatalf("tail: %+v %v", tail, err)
	}
	if evs, _ := ro.RunEvents(ctx, "r1", 0); len(evs) != 1 {
		t.Fatalf("run events: %+v", evs)
	}
	v2, _, _ := ro.SessionVersion(ctx, "s")
	if v2 != v1 {
		t.Fatalf("version moved without a write: %s vs %s", v1, v2)
	}
	if _, err := ro.AddTask(ctx, Task{SessionID: "s", Title: "x"}, 0, a); err == nil {
		t.Fatal("write through read-only handle succeeded")
	}
	db.AddTask(ctx, Task{SessionID: "s", Title: "b"}, 0, a)
	if v3, _, _ := ro.SessionVersion(ctx, "s"); v3 == v1 {
		t.Fatal("version did not change after a write")
	}
}
