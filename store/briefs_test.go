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

// writeV4 writes a version 4 database holding run old1 and a session
// with one task (no brief: briefs came with version 5).
func writeV4(t *testing.T, path string) {
	t.Helper()
	writeV3(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{migrateV3toV4, `PRAGMA user_version = 4`,
		`INSERT INTO sessions (id, goal, config_json, started_at) VALUES ('Sold', 'old goal', '{}', '2026-12-01T10:00:00Z')`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func v5Objects(t *testing.T, path string) (version, objects int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.QueryRow(`PRAGMA user_version`).Scan(&version)
	raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('session_briefs', 'board_decisions', 'board_decisions_pending')`).Scan(&objects)
	return version, objects
}

// A version 4 database is refused read-only until a writing open upgrades
// it; the upgrade keeps its sessions, which then read as having no brief.
func TestMigrateVersion4InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v4.db")
	writeV4(t, path)
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("read-only open of v4: %v", err)
	}
	if v, n := v5Objects(t, path); v != 4 || n != 0 {
		t.Fatalf("read-only open changed the file: version %d, %d objects", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if s, err := db.GetSession(ctx, "Sold"); err != nil || s.Goal != "old goal" {
		t.Fatalf("old session: %+v %v", s, err)
	}
	if _, err := db.SessionBrief(ctx, "Sold"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old session brief: %v", err)
	}
	if ds, err := db.SessionDecisions(ctx, "Sold"); err != nil || len(ds) != 0 {
		t.Fatalf("old session decisions: %v %v", ds, err)
	}
	if v, n := v5Objects(t, path); v != SchemaVersion || n != 3 {
		t.Fatalf("after upgrade: version %d, %d objects", v, n)
	}
}

// An upgrade that fails part way, or after its last statement, leaves the
// database exactly at version 4, and a later open upgrades it cleanly.
func TestInterruptedMigrationV4toV5LeavesVersion4(t *testing.T) {
	t.Run("a statement fails part way", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "odd.db")
		writeV4(t, path)
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		// A board_decisions table of another shape: session_briefs is
		// created, then the index on board_decisions(status) fails.
		if _, err := raw.Exec(`CREATE TABLE board_decisions (x TEXT)`); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "upgrade from version 4") {
			t.Fatalf("Open = %v", err)
		}
		raw, _ = sql.Open("sqlite", path)
		defer raw.Close()
		var v, n int
		raw.QueryRow(`PRAGMA user_version`).Scan(&v)
		raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('session_briefs', 'board_decisions_pending')`).Scan(&n)
		if v != 4 || n != 0 {
			t.Fatalf("partial upgrade left behind: version %d, %d objects", v, n)
		}
	})
	t.Run("fails after every statement, before commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "late.db")
		writeV4(t, path)
		saved := migrations[4]
		migrations[4] = migrateV4toV5 + "\nINSERT INTO no_such_table VALUES (1);\n"
		_, err := Open(path)
		migrations[4] = saved
		if err == nil {
			t.Fatal("the broken upgrade succeeded")
		}
		if v, n := v5Objects(t, path); v != 4 || n != 0 {
			t.Fatalf("partial upgrade left behind: version %d, %d objects", v, n)
		}
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if v, n := v5Objects(t, path); v != SchemaVersion || n != 3 {
			t.Fatalf("retry: version %d, %d objects", v, n)
		}
	})
}

func decisionDB(t *testing.T) (*DB, context.Context) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g", BriefJSON: `{"goal":"g","success_criteria":["a"]}`, BriefSetBy: "test"}, Actor{Agent: "t"}); err != nil {
		t.Fatal(err)
	}
	return db, ctx
}

func TestBriefStoredWithTheSession(t *testing.T) {
	db, ctx := decisionDB(t)
	b, err := db.SessionBrief(ctx, "S1")
	if err != nil || b.JSON != `{"goal":"g","success_criteria":["a"]}` || b.SetBy != "test" {
		t.Fatalf("brief = %+v %v", b, err)
	}
	// A bad brief fails the whole session insert.
	if err := db.CreateSession(ctx, Session{ID: "S2", Goal: "g", BriefJSON: `{not json`}, Actor{}); err == nil {
		t.Fatal("bad brief stored")
	}
	if _, err := db.GetSession(ctx, "S2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session without its brief was left behind: %v", err)
	}
}

func TestDecisionPausesAndResumesATask(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "worker-1", RunID: "r1"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, Actor{Agent: "planner"})
	if _, err := db.ClaimTask(ctx, "S1", task.ID, "worker-1", a); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	// Only the worker holding the task can pause it.
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "worker_question", Question: "q",
		Options: []string{"a", "b"}, Default: "a", WaitUntil: until}, "worker-2", a); !errors.Is(err, ErrTaskState) {
		t.Fatalf("other worker asked: %v", err)
	}
	d, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "worker_question", Question: "Which file?",
		Options: []string{"api.log", "db.log"}, Default: "api.log", WaitUntil: until}, "worker-1", a)
	if err != nil || d.ID != "D1" || d.Status != DecisionPending {
		t.Fatalf("ask = %+v %v", d, err)
	}
	got, _ := db.GetTask(ctx, "S1", task.ID)
	if got.Status != TaskWaiting || got.ClaimedBy != "" {
		t.Fatalf("task = %+v", got)
	}
	if _, ok, _ := db.ClaimNextTask(ctx, "S1", "worker-2", a); ok {
		t.Fatal("a waiting task was claimable")
	}
	c, _ := db.CountTasks(ctx, "S1")
	if c.Waiting != 1 || c.Active() != 0 || c.Total() != 1 {
		t.Fatalf("counts = %+v", c)
	}
	// Not an option: refused, nothing changes.
	if _, err := db.AnswerDecision(ctx, "S1", "D1", "other.log", "", "Andy", Actor{Agent: "person"}); err == nil {
		t.Fatal("answer outside the options accepted")
	}
	// Not yet past its waiting limit: the default cannot apply.
	if _, err := db.DefaultDecision(ctx, "S1", "D1", time.Now(), Actor{}); !errors.Is(err, ErrDecisionState) {
		t.Fatalf("early default: %v", err)
	}
	d, err = db.AnswerDecision(ctx, "S1", "D1", "db.log", "the db one", "Andy", Actor{Agent: "person"})
	if err != nil || d.Status != DecisionAnswered || d.Answer != "db.log" || d.AnsweredBy != "Andy" || d.Note != "the db one" || d.AnsweredAt.IsZero() {
		t.Fatalf("answer = %+v %v", d, err)
	}
	got, _ = db.GetTask(ctx, "S1", task.ID)
	if got.Status != TaskOpen {
		t.Fatalf("task after answer = %+v", got)
	}
	if n, _ := db.TaskResumes(ctx, "S1", task.ID); n != 1 {
		t.Fatalf("resumes = %d", n)
	}
	// Answered once: a second answer (or a default) is refused.
	if _, err := db.AnswerDecision(ctx, "S1", "D1", "api.log", "", "someone", Actor{}); !errors.Is(err, ErrDecisionState) {
		t.Fatalf("second answer: %v", err)
	}
}

func TestDecisionDefaultsAndFailOption(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "runner"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
	db.ClaimTask(ctx, "S1", task.ID, "worker-1", a)
	past := time.Now().Add(-time.Second)
	d, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "task_failed", Question: "T1 failed. Now?",
		Options: []string{"leave it failed", "try it once more"}, Default: "leave it failed", FailOption: "leave it failed",
		Context: "worker run ended without completing", WaitUntil: past}, "worker-1", a)
	if err != nil {
		t.Fatal(err)
	}
	d, err = db.DefaultDecision(ctx, "S1", d.ID, time.Now(), a)
	if err != nil || d.Status != DecisionDefaulted || d.Answer != "leave it failed" || d.AnsweredBy != "" {
		t.Fatalf("default = %+v %v", d, err)
	}
	got, _ := db.GetTask(ctx, "S1", task.ID)
	if got.Status != TaskFailed || !strings.Contains(got.Result, "worker run ended without completing") || !strings.Contains(got.Result, "nobody answered") {
		t.Fatalf("task = %+v", got)
	}
}

func TestPlannerQuestionNeedsAnOpenTask(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "planner"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
	until := time.Now().Add(time.Hour)
	db.ClaimTask(ctx, "S1", task.ID, "worker-1", a)
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "planner_question", Question: "q",
		Options: []string{"a", "b"}, Default: "b", WaitUntil: until}, "", a); !errors.Is(err, ErrTaskState) {
		t.Fatalf("planner paused a claimed task: %v", err)
	}
	// A question about the whole plan pauses nothing.
	d, err := db.AskDecision(ctx, Decision{SessionID: "S1", Kind: "planner_question", Question: "scope?",
		Options: []string{"a", "b"}, Default: "b", WaitUntil: until}, "", a)
	if err != nil || d.TaskID != "" {
		t.Fatalf("ask = %+v %v", d, err)
	}
}

func TestDecisionInputChecks(t *testing.T) {
	db, ctx := decisionDB(t)
	until := time.Now().Add(time.Hour)
	for name, d := range map[string]Decision{
		"one option":         {Question: "q", Options: []string{"a"}, Default: "a"},
		"default not option": {Question: "q", Options: []string{"a", "b"}, Default: "c"},
		"duplicate":          {Question: "q", Options: []string{"a", "a"}, Default: "a"},
		"multi-line option":  {Question: "q", Options: []string{"a\nb", "c"}, Default: "c"},
		"no question":        {Question: " ", Options: []string{"a", "b"}, Default: "a"},
		"NUL":                {Question: "q\x00", Options: []string{"a", "b"}, Default: "a"},
		"long question":      {Question: strings.Repeat("x", MaxDecisionQuestion+1), Options: []string{"a", "b"}, Default: "a"},
		"too many options":   {Question: "q", Options: []string{"a", "b", "c", "d", "e", "f"}, Default: "a"},
	} {
		d.SessionID, d.Kind, d.WaitUntil = "S1", "planner_question", until
		if _, err := db.AskDecision(ctx, d, "", Actor{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for i := 0; i < MaxDecisionsPerSession; i++ {
		if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", Kind: "planner_question", Question: "q",
			Options: []string{"a", "b"}, Default: "a", WaitUntil: until}, "", Actor{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", Kind: "planner_question", Question: "q",
		Options: []string{"a", "b"}, Default: "a", WaitUntil: until}, "", Actor{}); err == nil {
		t.Fatal("more questions than the session cap")
	}
}

// Ending a session, by its runner or by force, never leaves a question
// open or a task held waiting.
func TestEndingASessionCancelsPendingDecisions(t *testing.T) {
	for _, how := range []string{"finish", "end"} {
		t.Run(how, func(t *testing.T) {
			db, ctx := decisionDB(t)
			a := Actor{Agent: "planner"}
			task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
			d, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "planner_question", Question: "q",
				Options: []string{"a", "b"}, Default: "a", WaitUntil: time.Now().Add(time.Hour)}, "", a)
			if err != nil {
				t.Fatal(err)
			}
			if how == "finish" {
				err = db.FinishSession(ctx, "S1", "cancelled", "stopped", Actor{Agent: "runner"})
			} else {
				_, err = db.EndSession(ctx, "S1", "cancelled", "forced", Actor{Agent: "stop"})
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _ := db.GetDecision(ctx, "S1", d.ID)
			tk, _ := db.GetTask(ctx, "S1", task.ID)
			if got.Status != DecisionCancelled || tk.Status != TaskOpen {
				t.Fatalf("after end: decision %s, task %s", got.Status, tk.Status)
			}
			if _, err := db.AnswerDecision(ctx, "S1", d.ID, "a", "", "Andy", Actor{}); !errors.Is(err, ErrSessionEnded) {
				t.Fatalf("answer after end: %v", err)
			}
		})
	}
}

func TestDroppingAWaitingTaskCancelsItsQuestion(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "planner"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
	d, _ := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "planner_question", Question: "q",
		Options: []string{"a", "b"}, Default: "a", WaitUntil: time.Now().Add(time.Hour)}, "", a)
	if _, err := db.DropTask(ctx, "S1", task.ID, "not needed", a); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetDecision(ctx, "S1", d.ID)
	tk, _ := db.GetTask(ctx, "S1", task.ID)
	if got.Status != DecisionCancelled || tk.Status != TaskDropped {
		t.Fatalf("decision %s, task %s", got.Status, tk.Status)
	}
	b, _ := db.GetBoard(ctx, "S1")
	if len(b.Decisions) != 1 {
		t.Fatalf("board decisions = %+v", b.Decisions)
	}
}
