package store

import (
	"context"
	"errors"
	"testing"
)

// A seeded copy carries the source's findings (retracted ones included)
// and finished tasks with their ids, marked with their origin; open and
// claimed tasks stay behind; the copy's own ids continue after the
// source's highest; the source is not changed; and a copy of the copy
// keeps the first origin.
func TestSeededCopy(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "test"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "map the repo"}, a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "S1", map[string]any{"pid": 1}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	add := func(title string) Task {
		tk, err := db.AddTask(ctx, Task{SessionID: "S1", Title: title}, 10, a)
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	t1, t2, t3, t4 := add("list folders"), add("read main"), add("read docs"), add("still open")
	for _, tk := range []Task{t1, t2, t3} {
		if _, err := db.ClaimTask(ctx, "S1", tk.ID, "worker-1", a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.CompleteTask(ctx, "S1", t1.ID, "worker-1", TaskDone, "three folders", nil, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CompleteTask(ctx, "S1", t2.ID, "worker-1", TaskFailed, "could not read", []string{}, a); err != nil {
		t.Fatal(err)
	}
	f1, err := db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: t1.ID, Author: "worker-1", Text: "src, docs, cmd", Headline: "three folders"}, a)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: t3.ID, Author: "worker-1", Text: "a wrong guess"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RetractFinding(ctx, "S1", f2.ID, "wrong", a); err != nil {
		t.Fatal(err)
	}
	before, _ := db.SessionEvents(ctx, "S1", 0, 0)

	goals := []SeedGoal{{N: 1, Text: "map the repo", Outcome: "", Answer: ""}}
	seed, err := db.CreateSeededSession(ctx, Session{ID: "S2", Goal: "map the repo", Draft: true, CopiedFrom: "S1"}, "S1", goals, "person", "", a)
	if err != nil {
		t.Fatal(err)
	}
	if seed.Findings != 2 || seed.Tasks != 2 || seed.SourceSeq != before[len(before)-1].Seq {
		t.Fatalf("seed %+v, last source seq %d", seed, before[len(before)-1].Seq)
	}
	got, ok, err := db.SessionSeed(ctx, "S2")
	if err != nil || !ok || got.Source != "S1" || got.Findings != 2 || len(got.Goals) != 1 || got.By != "person" {
		t.Fatalf("SessionSeed %+v %v %v", got, ok, err)
	}
	if _, ok, _ := db.SessionSeed(ctx, "S1"); ok {
		t.Fatal("the source is not a seeded copy")
	}

	tasks, _ := db.SessionTasks(ctx, "S2")
	if len(tasks) != 2 || tasks[0].ID != t1.ID || tasks[0].Origin != "S1" || tasks[0].Goal != 0 || tasks[0].Result != "three folders" ||
		tasks[0].Used != nil || tasks[1].Used == nil || tasks[1].ID != t2.ID || tasks[1].Status != TaskFailed {
		t.Fatalf("carried tasks %+v", tasks)
	}
	fs, _ := db.SessionFindings(ctx, "S2")
	if len(fs) != 2 || fs[0].ID != f1.ID || fs[0].Headline != "three folders" || fs[1].Headline != "" || !fs[0].Carried() || fs[0].Origin != "S1" || !fs[1].Retracted() || fs[1].TaskID != t3.ID {
		t.Fatalf("carried findings %+v", fs)
	}

	// The source is unchanged: no new events, its rows not marked.
	after, _ := db.SessionEvents(ctx, "S1", 0, 0)
	if len(after) != len(before) {
		t.Fatalf("source events %d, were %d", len(after), len(before))
	}
	if st, _ := db.SessionTasks(ctx, "S1"); len(st) != 4 || st[0].Origin != "" {
		t.Fatalf("source tasks %+v", st)
	}

	// The copy's own ids continue after the source's highest, open T4
	// included.
	if err := db.RunDraft(ctx, "S2", "person", a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, "S2", map[string]any{"pid": 2}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	t5, err := db.AddTask(ctx, Task{SessionID: "S2", Title: "next"}, 1, a)
	if err != nil {
		t.Fatalf("a carried task must not count against max tasks: %v", err)
	}
	if t5.ID != "T5" || t5.Goal != 1 || t5.Origin != "" || t4.ID != "T4" {
		t.Fatalf("new task %+v", t5)
	}
	f3, err := db.PostFinding(ctx, Finding{SessionID: "S2", TaskID: t5.ID, Author: "worker-1", Text: "new"}, a)
	if err != nil || f3.ID != "F3" {
		t.Fatalf("new finding %+v %v", f3, err)
	}
	// Nothing can claim a carried task.
	if _, ok, err := db.ClaimNextTask(ctx, "S2", "worker-2", a); err != nil || !ok {
		t.Fatalf("claim next: %v %v", ok, err)
	} else if tk, _ := db.SessionTasks(ctx, "S2"); tk[0].Status != TaskDone {
		t.Fatalf("a carried task changed: %+v", tk[0])
	}

	// A copy of the copy keeps where each row was made.
	if _, err := db.CreateSeededSession(ctx, Session{ID: "S3", Goal: "again", Draft: true, CopiedFrom: "S2"}, "S2", nil, "person", "", a); err != nil {
		t.Fatal(err)
	}
	fs, _ = db.SessionFindings(ctx, "S3")
	if len(fs) != 3 || fs[0].Origin != "S1" || fs[2].Origin != "S2" {
		t.Fatalf("copy of a copy %+v", fs)
	}

	// Refusals: an unknown source, a draft never run, a non-draft copy.
	if _, err := db.CreateSeededSession(ctx, Session{ID: "S4", Goal: "g", Draft: true}, "S9", nil, "p", "", a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown source: %v", err)
	}
	if _, err := db.CreateSeededSession(ctx, Session{ID: "S4", Goal: "g", Draft: true}, "S3", nil, "p", "", a); !errors.Is(err, ErrDraft) {
		t.Fatalf("draft source: %v", err)
	}
	if _, err := db.CreateSeededSession(ctx, Session{ID: "S4", Goal: "g"}, "S1", nil, "p", "", a); err == nil {
		t.Fatal("a seeded copy must be a draft")
	}
	if _, err := db.GetSession(ctx, "S4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused copy left a session: %v", err)
	}
	// Deleting a seeded draft deletes its seed and carried rows.
	if err := db.DeleteDraft(ctx, "S3", "person", "goal_posted"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.SessionSeed(ctx, "S3"); ok {
		t.Fatal("seed left behind")
	}
}
