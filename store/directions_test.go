package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDirectionsShareTheTableButNotTheQuestions(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "planner"}
	t1, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "count"}, 0, a)
	t2, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "cite"}, 0, a)
	q, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: t2.ID, Kind: "planner_question", Question: "q",
		Options: []string{"a", "b"}, Default: "a", WaitUntil: time.Now().Add(time.Hour)}, "", a)
	if err != nil {
		t.Fatal(err)
	}
	person := Actor{Agent: "person"}
	p1, err := db.PostDirection(ctx, Direction{SessionID: "S1", Text: "  Focus on api.log only. ", By: "Andy", Action: DirectionReplan}, person)
	if err != nil || p1.ID != "P1" || p1.To != DirectedToSession || p1.Text != "Focus on api.log only." || p1.Status != DirectionPosted {
		t.Fatalf("P1 %+v %v", p1, err)
	}
	p2, err := db.PostDirection(ctx, Direction{SessionID: "S1", TaskID: t1.ID, Text: "Count WARN too", By: "Andy"}, person)
	if err != nil || p2.ID != "P2" || p2.To != DirectedToTask {
		t.Fatalf("P2 %+v %v", p2, err)
	}
	// Questions and directions stay apart.
	ds, _ := db.SessionDecisions(ctx, "S1")
	dirs, _ := db.SessionDirections(ctx, "S1")
	if len(ds) != 1 || ds[0].ID != q.ID || len(dirs) != 2 {
		t.Fatalf("decisions %+v directions %+v", ds, dirs)
	}
	if _, err := db.GetDecision(ctx, "S1", "P1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a direction read as a decision: %v", err)
	}
	if _, err := db.AnswerDecision(ctx, "S1", "P1", "a", "", "Andy", Actor{}); err == nil {
		t.Fatal("a direction was answered as a decision")
	}
	b, _ := db.GetBoard(ctx, "S1")
	if len(b.Directions) != 2 || len(b.Decisions) != 1 {
		t.Fatalf("board %d directions %d decisions", len(b.Directions), len(b.Decisions))
	}
	// Delivery is recorded once.
	if err := db.DeliverDirection(ctx, "S1", "P2", "worker-1", Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	db.DeliverDirection(ctx, "S1", "P2", "worker-2", Actor{Agent: "runner"})
	dirs, _ = db.SessionDirections(ctx, "S1")
	if dirs[1].Status != DirectionDelivered || dirs[1].DeliveredTo != "worker-1" || dirs[1].DeliveredAt.IsZero() {
		t.Fatalf("delivered %+v", dirs[1])
	}
	// Cancelling a waiting task drops it through the drop rule (its
	// question is cancelled first).
	p3, err := db.PostDirection(ctx, Direction{SessionID: "S1", TaskID: t2.ID, Text: "not needed", By: "Andy", Action: DirectionCancel}, person)
	if err != nil || !strings.Contains(p3.Result, "dropped (it was waiting)") {
		t.Fatalf("P3 %+v %v", p3, err)
	}
	tk, _ := db.GetTask(ctx, "S1", t2.ID)
	got, _ := db.GetDecision(ctx, "S1", q.ID)
	if tk.Status != TaskDropped || got.Status != DecisionCancelled {
		t.Fatalf("task %s question %s", tk.Status, got.Status)
	}
	// Reopen only a failed task; it gains an attempt (TaskResumes).
	if _, err := db.PostDirection(ctx, Direction{SessionID: "S1", TaskID: t2.ID, Text: "again", By: "Andy", Action: DirectionReopen}, person); !errors.Is(err, ErrTaskState) {
		t.Fatalf("reopened a dropped task: %v", err)
	}
	db.ClaimTask(ctx, "S1", t1.ID, "worker-1", Actor{Agent: "worker-1"})
	db.CompleteTask(ctx, "S1", t1.ID, "worker-1", TaskFailed, "gave up", nil, Actor{Agent: "worker-1"})
	before, _ := db.TaskResumes(ctx, "S1", t1.ID)
	if _, err := db.PostDirection(ctx, Direction{SessionID: "S1", TaskID: t1.ID, Text: "try again with grep", By: "Andy", Action: DirectionReopen}, person); err != nil {
		t.Fatal(err)
	}
	after, _ := db.TaskResumes(ctx, "S1", t1.ID)
	tk, _ = db.GetTask(ctx, "S1", t1.ID)
	if tk.Status != TaskOpen || after != before+1 {
		t.Fatalf("reopened task %+v resumes %d -> %d", tk, before, after)
	}
	// Refusals.
	for name, d := range map[string]Direction{
		"empty":          {SessionID: "S1", Text: " ", By: "Andy"},
		"no one":         {SessionID: "S1", Text: "x"},
		"too long":       {SessionID: "S1", Text: strings.Repeat("x", MaxDirectionText+1), By: "Andy"},
		"cancel no task": {SessionID: "S1", Text: "x", By: "Andy", Action: DirectionCancel},
		"odd action":     {SessionID: "S1", Text: "x", By: "Andy", Action: "raise_limits"},
		"odd addressee":  {SessionID: "S1", Text: "x", By: "Andy", To: "gate"},
		"no such task":   {SessionID: "S1", TaskID: "T9", Text: "x", By: "Andy"},
	} {
		if _, err := db.PostDirection(ctx, d, person); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A question cannot pose as a direction.
	if _, err := db.AskDecision(ctx, Decision{SessionID: "S1", Kind: KindDirection, Question: "q", Options: []string{"a", "b"}, Default: "a",
		WaitUntil: time.Now().Add(time.Hour)}, "", a); err == nil {
		t.Fatal("a question with the direction kind was accepted")
	}
	// After the session ends, no direction.
	db.FinishSession(ctx, "S1", "cancelled", "", Actor{Agent: "runner"})
	if _, err := db.PostDirection(ctx, Direction{SessionID: "S1", Text: "x", By: "Andy"}, person); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("direction after the end: %v", err)
	}
}
