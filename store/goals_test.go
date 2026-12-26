package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A version 8 database upgrades in place: every session gets its goal as
// goal 1, ended as the session ended (with the session_ended detail), and
// its tasks belong to goal 1.
func TestMigrateVersion8InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v8.db")
	writeV6(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := ts(time.Now())
	for _, s := range []string{migrateV6toV7, migrateV7toV8, `PRAGMA user_version = 8`,
		`INSERT INTO sessions (id, goal, config_json, started_at, ended_at, outcome, axes_json, draft) VALUES
			('S1', 'map the repo', '{}', '` + now + `', '` + now + `', 'goal_met', '{}', 0),
			('S2', 'still going', '{}', '` + now + `', NULL, '', '{}', 0),
			('S3', 'a draft', '{}', '` + now + `', NULL, '', '{}', 1)`,
		`INSERT INTO tasks (session_id, id, title, created_at) VALUES ('S1', 'T1', 'look', '` + now + `')`,
		`INSERT INTO events (at, session_id, agent, type, data_json) VALUES ('` + now + `', 'S1', 'runner', 'session_ended', '{"outcome":"goal_met","detail":"the reviewer approved"}')`,
	} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 8") {
		t.Fatalf("read-only open of v8: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gs, err := db.SessionGoals(ctx, "S1")
	if err != nil || len(gs) != 1 || gs[0].Text != "map the repo" || gs[0].State != GoalDone || gs[0].Outcome != "goal_met" ||
		gs[0].Detail != "the reviewer approved" || gs[0].Tasks != 1 {
		t.Fatalf("S1 goals %+v %v", gs, err)
	}
	if gs, _ := db.SessionGoals(ctx, "S2"); len(gs) != 1 || gs[0].State != GoalRunning {
		t.Fatalf("S2 goals %+v", gs)
	}
	if gs, _ := db.SessionGoals(ctx, "S3"); len(gs) != 1 || !gs[0].StartedAt.IsZero() {
		t.Fatalf("S3 goals %+v", gs)
	}
	tasks, _ := db.SessionTasks(ctx, "S1")
	if len(tasks) != 1 || tasks[0].Goal != 1 {
		t.Fatalf("tasks %+v", tasks)
	}
	// An upgraded session takes a follow-on goal like any other.
	if g, err := db.AddGoal(ctx, "S1", "then find X", "person", "", Actor{Agent: "test"}); err != nil || g.N != 2 || g.State != GoalReady {
		t.Fatalf("add to upgraded: %+v %v", g, err)
	}
}

// The goals of a session, from goal 1 through a follow-on goal's end.
func TestGoalsLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "test"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "map the repo", StartedBy: "viewer"}, a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "S1", map[string]any{"pid": 1}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	t1, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "look"}, 2, a)
	if err != nil || t1.Goal != 1 {
		t.Fatalf("task %+v %v", t1, err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "left open"}, 2, a); err != nil {
		t.Fatal(err)
	}
	if err := db.RequestStop(ctx, "S1", "enough", a); err != nil {
		t.Fatal(err)
	}
	// Added while goal 1 runs: it waits.
	g2, err := db.AddGoal(ctx, "S1", "then find X", "person (viewer)", "", a)
	if err != nil || g2.N != 2 || g2.State != GoalWaiting {
		t.Fatalf("goal 2 %+v %v", g2, err)
	}
	if _, err := db.StartNextGoal(ctx, "S1", "person", a); !errors.Is(err, ErrNoReadyGoal) {
		t.Fatalf("start while goal 1 runs: %v", err)
	}
	db.AddGoal(ctx, "S1", "and Y", "person (viewer)", "", a)
	g4, _ := db.AddGoal(ctx, "S1", "and Z", "person (viewer)", "", a)
	if _, err := db.AddGoal(ctx, "S1", "one too many", "person", "", a); !errors.Is(err, ErrGoalCap) || !strings.Contains(err.Error(), "wait to be run") {
		t.Fatalf("unrun cap: %v", err)
	}
	// Deleting: goal 1 never, a goal not yet run yes; numbers not reused.
	if err := db.DeleteGoal(ctx, "S1", 1, "person", a); !errors.Is(err, ErrGoalStarted) {
		t.Fatalf("delete goal 1: %v", err)
	}
	if err := db.DeleteGoal(ctx, "S1", g4.N, "person", a); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteGoal(ctx, "S1", g4.N, "person", a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	if g5, _ := db.AddGoal(ctx, "S1", "and W", "person", "", a); g5.N != 5 {
		t.Fatalf("goal after a deleted one is %d, want 5", g5.N)
	}

	if err := db.FinishSession(ctx, "S1", "cancelled", "stopped by the person", Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	gs, _ := db.SessionGoals(ctx, "S1")
	if len(gs) != 4 || gs[0].State != GoalDone || gs[0].Outcome != "cancelled" || gs[1].State != GoalReady || gs[2].State != GoalReady {
		t.Fatalf("after goal 1: %+v", gs)
	}

	// Goal 2 starts: the open task of goal 1 is dropped, the session
	// reopens and waits for its runner; goal 1's stop does not count.
	started, err := db.StartNextGoal(ctx, "S1", "person (viewer)", a)
	if err != nil || started.N != 2 {
		t.Fatalf("start: %+v %v", started, err)
	}
	if _, err := db.StartNextGoal(ctx, "S1", "person (viewer)", a); !errors.Is(err, ErrNoReadyGoal) {
		t.Fatalf("second start: %v", err)
	}
	tasks, _ := db.SessionTasks(ctx, "S1")
	if tasks[1].Status != TaskDropped || !strings.Contains(tasks[1].Result, "goal 2 started") {
		t.Fatalf("goal 1's open task: %+v", tasks[1])
	}
	sess, _ := db.GetSession(ctx, "S1")
	if !sess.EndedAt.IsZero() || sess.Outcome != "" || sess.Goal != "map the repo" {
		t.Fatalf("session after the start: %+v", sess)
	}
	st, _ := db.StopState(ctx, "S1")
	if st.Started || st.Requested || st.Ended {
		t.Fatalf("stop state before the runner: %+v", st)
	}
	if err := db.DeleteGoal(ctx, "S1", 2, "person", a); !errors.Is(err, ErrGoalStarted) {
		t.Fatalf("delete the running goal: %v", err)
	}
	if err := db.StartSession(ctx, "S1", map[string]any{"pid": 2}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "S1", map[string]any{"pid": 3}, Actor{Agent: "runner"}); !errors.Is(err, ErrSessionStarted) {
		t.Fatalf("second runner: %v", err)
	}
	if st, _ := db.StopState(ctx, "S1"); !st.Started || st.RunnerPID != 2 || st.Requested {
		t.Fatalf("stop state with the runner: %+v", st)
	}
	// Ids keep counting; the task cap is per goal.
	t3, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "find X"}, 2, a)
	if err != nil || t3.ID != "T3" || t3.Goal != 2 {
		t.Fatalf("goal 2 task %+v %v", t3, err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "more"}, 2, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "too many"}, 2, a); !errors.Is(err, ErrTaskLimit) {
		t.Fatalf("per-goal cap: %v", err)
	}
	if _, err := db.EndSession(ctx, "S1", "goal_met", "done", a); err != nil {
		t.Fatal(err)
	}
	gs, _ = db.SessionGoals(ctx, "S1")
	if gs[0].Outcome != "cancelled" || gs[0].Detail != "stopped by the person" || gs[1].Outcome != "goal_met" || gs[1].State != GoalDone ||
		gs[1].Tasks != 2 || gs[2].State != GoalReady {
		t.Fatalf("after goal 2: %+v", gs)
	}
	if cur, _ := db.CurrentGoal(ctx, "S1"); cur.N != 2 {
		t.Fatalf("current goal %d", cur.N)
	}
	evs, _ := db.SessionEventsOfTypes(ctx, "S1", 0, 0, EventGoalAdded, EventGoalDeleted, EventGoalStarted, EventGoalEnded)
	var types []string
	for _, e := range evs {
		types = append(types, e.Type)
	}
	if got := strings.Join(types, " "); got != "goal_added goal_added goal_added goal_deleted goal_added goal_ended goal_started goal_ended" {
		t.Fatalf("goal events %s", got)
	}
}

// Drafts take no follow-on goal; changing a draft's goal changes goal 1;
// deleting a draft deletes its goals.
func TestGoalsOfADraft(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "test"}
	if err := db.CreateSession(ctx, Session{ID: "D1", Goal: "first", Draft: true}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddGoal(ctx, "D1", "more", "person", "", a); !errors.Is(err, ErrDraft) {
		t.Fatalf("add to a draft: %v", err)
	}
	if err := db.UpdateDraft(ctx, "D1", "second", "{}", "", "person", nil, a); err != nil {
		t.Fatal(err)
	}
	if gs, _ := db.SessionGoals(ctx, "D1"); len(gs) != 1 || gs[0].Text != "second" {
		t.Fatalf("goals %+v", gs)
	}
	if err := db.DeleteDraft(ctx, "D1", "person", "goal_posted"); err != nil {
		t.Fatal(err)
	}
	var n int
	db.db.QueryRow(`SELECT count(*) FROM session_goals WHERE session_id = 'D1'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d goal rows left", n)
	}
	if _, err := db.AddGoal(ctx, "nope", "more", "person", "", a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}

// The goal cap counts every goal not deleted.
func TestGoalCap(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "test"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g1"}, a); err != nil {
		t.Fatal(err)
	}
	db.StartSession(ctx, "S1", nil, a)
	db.FinishSession(ctx, "S1", "goal_met", "", a)
	for n := 2; n <= MaxGoals; n++ {
		if _, err := db.AddGoal(ctx, "S1", "next", "person", "", a); err != nil {
			t.Fatalf("goal %d: %v", n, err)
		}
		if _, err := db.StartNextGoal(ctx, "S1", "person", a); err != nil {
			t.Fatal(err)
		}
		if err := db.FinishSession(ctx, "S1", "goal_met", "", a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddGoal(ctx, "S1", "eleventh", "person", "", a); !errors.Is(err, ErrGoalCap) || !strings.Contains(err.Error(), "at most 10 goals") {
		t.Fatalf("cap: %v", err)
	}
}

func openTest(t *testing.T) *DB {
	t.Helper()
	db, _ := boardDB(t)
	return db
}

// A session that ended while parked is not parked once a follow-on goal
// starts.
func TestFollowOnGoalIsNotParked(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "test"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g1"}, a); err != nil {
		t.Fatal(err)
	}
	db.StartSession(ctx, "S1", nil, a)
	if _, err := db.AppendEvent(ctx, Event{SessionID: "S1", Type: EventSessionParked}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EndSession(ctx, "S1", "cancelled", "stopped while parked", a); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.SessionPark(ctx, "S1"); !p.Parked {
		t.Fatal("the park record was lost")
	}
	db.AddGoal(ctx, "S1", "g2", "person", "", a)
	if _, err := db.StartNextGoal(ctx, "S1", "person", a); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.SessionPark(ctx, "S1"); p.Parked {
		t.Fatal("goal 2 reads as parked")
	}
	if ps, _ := db.ParkedSessions(ctx); len(ps) != 0 {
		t.Fatalf("parked sessions %v", ps)
	}
}
