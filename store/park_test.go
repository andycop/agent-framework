package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A held decision has no waiting limit: no default applies to it, and it
// counts as waiting for the person until it is answered.
func TestHeldDecisionWaitsForThePerson(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "runner"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
	db.ClaimTask(ctx, "S1", task.ID, "worker-1", a)
	d, err := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "task_failed", Question: "T1 failed. Now?",
		Options: []string{"leave it failed", "try it once more"}, Default: "leave it failed", FailOption: "leave it failed"}, "worker-1", a)
	if err != nil || !d.Held() || !d.WaitUntil.IsZero() {
		t.Fatalf("ask = %+v %v", d, err)
	}
	if _, err := db.DefaultDecision(ctx, "S1", d.ID, time.Now().Add(24*time.Hour), a); !errors.Is(err, ErrDecisionState) {
		t.Fatalf("default of a held decision: %v", err)
	}
	evs, _ := db.SessionEventsOfTypes(ctx, "S1", 0, 5, EventDecisionNeeded)
	if len(evs) != 1 || !strings.Contains(evs[0].DataJSON, `"held":true`) {
		t.Fatalf("asked event %+v", evs)
	}
	w, err := db.WaitingDecisions(ctx)
	if err != nil || w["S1"] != 1 {
		t.Fatalf("waiting = %v %v", w, err)
	}
	if _, err := db.AnswerDecision(ctx, "S1", d.ID, "try it once more", "use grep", "Andy", Actor{Agent: "person"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := db.WaitingDecisions(ctx); w["S1"] != 0 {
		t.Fatalf("waiting after the answer = %v", w)
	}
}

// A defaulted decision can still be answered: the record keeps both, and
// an answer other than a fail option the default applied reopens the task.
func TestLateAnswerAfterADefault(t *testing.T) {
	db, ctx := decisionDB(t)
	a := Actor{Agent: "runner"}
	task, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t"}, 0, a)
	db.ClaimTask(ctx, "S1", task.ID, "worker-1", a)
	d, _ := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: task.ID, Kind: "task_failed", Question: "T1 failed. Now?",
		Options: []string{"leave it failed", "try it once more"}, Default: "leave it failed", FailOption: "leave it failed",
		WaitUntil: time.Now().Add(-time.Second)}, "worker-1", a)
	d, err := db.DefaultDecision(ctx, "S1", d.ID, time.Now(), a)
	if err != nil || d.DefaultedAt.IsZero() || d.Late() || !d.Answerable() {
		t.Fatalf("default = %+v %v", d, err)
	}
	d, err = db.AnswerDecision(ctx, "S1", d.ID, "try it once more", "use grep", "Andy", Actor{Agent: "person"})
	if err != nil || d.Status != DecisionAnswered || !d.Late() || d.DefaultedAt.IsZero() || d.Note != "use grep" || d.AnsweredBy != "Andy" {
		t.Fatalf("late answer = %+v %v", d, err)
	}
	got, _ := db.GetTask(ctx, "S1", task.ID)
	if got.Status != TaskOpen || !got.DoneAt.IsZero() {
		t.Fatalf("task = %+v", got)
	}
	if n, _ := db.TaskResumes(ctx, "S1", task.ID); n != 1 {
		t.Fatalf("resumes = %d", n)
	}
	evs, _ := db.SessionEventsOfTypes(ctx, "S1", 0, 5, EventDecisionAnswered)
	if len(evs) != 1 || !strings.Contains(evs[0].DataJSON, `"late":true`) {
		t.Fatalf("answered event %+v", evs)
	}
	if _, err := db.AnswerDecision(ctx, "S1", d.ID, "leave it failed", "", "Andy", Actor{}); !errors.Is(err, ErrDecisionState) {
		t.Fatalf("second answer: %v", err)
	}

	// A late answer that agrees with the default changes no task.
	t2, _ := db.AddTask(ctx, Task{SessionID: "S1", Title: "t2"}, 0, a)
	db.ClaimTask(ctx, "S1", t2.ID, "worker-1", a)
	d2, _ := db.AskDecision(ctx, Decision{SessionID: "S1", TaskID: t2.ID, Kind: "task_failed", Question: "T2 failed. Now?",
		Options: []string{"leave it failed", "try it once more"}, Default: "leave it failed", FailOption: "leave it failed",
		WaitUntil: time.Now().Add(-time.Second)}, "worker-1", a)
	db.DefaultDecision(ctx, "S1", d2.ID, time.Now(), a)
	if _, err := db.AnswerDecision(ctx, "S1", d2.ID, "leave it failed", "", "Andy", Actor{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetTask(ctx, "S1", t2.ID); got.Status != TaskFailed {
		t.Fatalf("t2 = %+v", got)
	}
}

// Parking is read from the session's events; a parked session whose
// runner is gone can be taken over once, and not while its runner lives.
func TestParkAndResume(t *testing.T) {
	db, ctx := decisionDB(t)
	runner := Actor{Agent: "runner"}
	if _, err := db.ResumeSession(ctx, "S1", time.Millisecond, nil, runner); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("resume before a start: %v", err)
	}
	if err := db.StartSession(ctx, "S1", map[string]any{"pid": 11}, runner); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.SessionPark(ctx, "S1"); p.Parked {
		t.Fatalf("parked at the start: %+v", p)
	}
	db.AppendEvent(ctx, Event{SessionID: "S1", Agent: "runner", Type: EventSessionParked, DataJSON: `{"wakes":2}`})
	p, err := db.SessionPark(ctx, "S1")
	if err != nil || !p.Parked || p.Since.IsZero() {
		t.Fatalf("park = %+v %v", p, err)
	}
	var v struct{ Wakes int }
	if err := ParkData(p, &v); err != nil || v.Wakes != 2 {
		t.Fatalf("park data %+v %v", v, err)
	}
	if ps, _ := db.ParkedSessions(ctx); !ps["S1"].Parked {
		t.Fatalf("parked sessions %v", ps)
	}
	if _, err := db.ResumeSession(ctx, "S1", time.Hour, nil, runner); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("resume while the runner lives: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := db.ResumeSession(ctx, "S1", 10*time.Millisecond, map[string]any{"pid": 22}, runner); err != nil {
		t.Fatal(err)
	}
	if st, _ := db.StopState(ctx, "S1"); st.RunnerPID != 22 {
		t.Fatalf("runner pid after resume = %+v", st)
	}
	// Taken over: its new runner is alive now, so a second resume is refused.
	if _, err := db.ResumeSession(ctx, "S1", 10*time.Second, nil, runner); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("second resume: %v", err)
	}
	db.AppendEvent(ctx, Event{SessionID: "S1", Agent: "runner", Type: EventSessionResumed, DataJSON: `{}`})
	if p, _ := db.SessionPark(ctx, "S1"); p.Parked {
		t.Fatalf("still parked after session_resumed: %+v", p)
	}
	if ps, _ := db.ParkedSessions(ctx); ps["S1"].Parked {
		t.Fatalf("parked sessions %v", ps)
	}
}
