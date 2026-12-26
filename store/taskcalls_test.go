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

// A version 11 database is refused read-only and upgraded in place: its
// tasks have no share and no scope, and a new one can be given both.
func TestMigrateVersion11InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v11.db")
	writeV6(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := ts(time.Now())
	for _, s := range []string{migrateV6toV7, migrateV7toV8,
		`INSERT INTO sessions (id, goal, config_json, started_at, outcome, axes_json, draft) VALUES
			('S1', 'map the repo', '{}', '` + now + `', '', '{}', 0)`,
		migrateV8toV9, migrateV9toV10, migrateV10toV11,
		`INSERT INTO tasks (id, session_id, title, status, created_by, created_at) VALUES ('T1', 'S1', 'old', 'open', 'planner', '` + now + `')`,
		`PRAGMA user_version = 11`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 11") {
		t.Fatalf("read-only open of v11: %v", err)
	}

	// A failed upgrade changes nothing.
	saved := migrations[11]
	migrations[11] = migrateV11toV12 + "\nINSERT INTO no_such_table VALUES (1);\n"
	_, err = Open(path)
	migrations[11] = saved
	if err == nil {
		t.Fatal("a broken upgrade succeeded")
	}
	raw, _ = sql.Open("sqlite", path)
	var v, n int
	raw.QueryRow(`PRAGMA user_version`).Scan(&v)
	raw.QueryRow(`SELECT count(*) FROM pragma_table_info('tasks') WHERE name IN ('calls', 'calls_allocated', 'calls_used', 'scope')`).Scan(&n)
	raw.Close()
	if v != 11 || n != 0 {
		t.Fatalf("partial upgrade left behind: version %d, columns %d", v, n)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old, err := db.GetTask(ctx, "S1", "T1")
	if err != nil || old.Title != "old" || old.Calls != 0 || old.CallsAllocated != 0 || old.CallsUsed != 0 || old.Scope != "" || old.CallsLeft() != 0 {
		t.Fatalf("old task %+v %v", old, err)
	}
	nt, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "new", Calls: 7, Scope: "logs"}, 0, Actor{Agent: "planner"})
	if err != nil || nt.Calls != 7 || nt.CallsAllocated != 7 || nt.Scope != "logs" {
		t.Fatalf("new task %+v %v", nt, err)
	}
}

// A task's share: set when it is added, used as its runs report, renewed
// for a next attempt, and left alone once it has ended.
func TestTaskCalls(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "runner", RunID: "r1"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "x", Calls: -1}, 0, a); err == nil {
		t.Fatal("a negative share was stored")
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "count", Calls: 10, Scope: "logs/api.log"}, 0, a); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{3, 6, 4} { // the last is late
		if err := db.SetTaskCallsUsed(ctx, "S1", "T1", n); err != nil {
			t.Fatal(err)
		}
	}
	if x, _ := db.GetTask(ctx, "S1", "T1"); x.CallsUsed != 6 || x.CallsLeft() != 4 {
		t.Fatalf("used: %+v", x)
	}
	x, err := db.RenewTaskCalls(ctx, "S1", "T1", a)
	if err != nil || x.CallsAllocated != 16 || x.CallsLeft() != 10 || x.Calls != 10 {
		t.Fatalf("renewed: %+v %v", x, err)
	}
	evs, _ := db.SessionEvents(ctx, "S1", 0, 0)
	if e := evs[len(evs)-1]; e.Type != EventTaskCallsRenewed || e.DataJSON != `{"allocated":16,"calls":10,"task_id":"T1","used":6}` {
		t.Fatalf("event %s %s", e.Type, e.DataJSON)
	}
	if _, err := db.DropTask(ctx, "S1", "T1", "not needed", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RenewTaskCalls(ctx, "S1", "T1", a); !errors.Is(err, ErrTaskState) {
		t.Fatalf("renewing an ended task: %v", err)
	}
	// Its last run's figure may come after it ended.
	if err := db.SetTaskCallsUsed(ctx, "S1", "T1", 8); err != nil {
		t.Fatal(err)
	}
	if err := db.SetTaskCallsUsed(ctx, "S1", "T9", 8); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown task: %v", err)
	}
}

// GoalCalls tells the planner's calls, its closing turn's and everyone
// else's apart, per goal; refused calls are not counted, a policy's own are.
func TestGoalCalls(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "runner"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, a); err != nil {
		t.Fatal(err)
	}
	run := func(id, role, data string, calls, refused, aux int) {
		t.Helper()
		if err := db.CreateRun(ctx, Run{ID: id, StartedAt: time.Now(), Task: "t", Model: "m", Policy: "none", TokenCounter: "est", ConfigJSON: "{}",
			RunLinks: RunLinks{SessionID: "S1", AgentRole: role}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.AppendEvent(ctx, Event{SessionID: "S1", RunID: id, Agent: role, Type: "run_started", DataJSON: data}); err != nil {
			t.Fatal(err)
		}
		for i := range calls + refused {
			c := Call{RunID: id, Step: i + 1, StartedAt: time.Now()}
			if i >= calls {
				c.Error = "adapter: gate: board: model call limit reached"
			}
			if err := db.RecordCall(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		for i := range aux {
			if err := db.RecordAuxCall(ctx, AuxCall{RunID: id, Seq: i + 1, Step: 1, StartedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	run("p1", "planner", `{}`, 3, 1, 1)
	run("w1", "worker", `{}`, 5, 1, 2)
	run("v1", "reviewer", `{}`, 2, 0, 0)
	run("c1", "planner", `{"closing":true}`, 2, 0, 0)
	if err := db.FinishSession(ctx, "S1", "goal_met", "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddGoal(ctx, "S1", "more", "person", "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartNextGoal(ctx, "S1", "person", a); err != nil {
		t.Fatal(err)
	}
	run("p2", "planner", `{}`, 1, 0, 0)
	run("w2", "worker", `{}`, 4, 0, 0)
	for n, want := range map[int]CallUse{0: {Work: 13, Planner: 5, Closing: 2}, 1: {Work: 9, Planner: 4, Closing: 2}, 2: {Work: 4, Planner: 1}} {
		if got, err := db.GoalCalls(ctx, "S1", n); err != nil || got != want {
			t.Errorf("goal %d: %+v %v, want %+v", n, got, err, want)
		}
	}
}
