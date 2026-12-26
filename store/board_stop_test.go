package store

import (
	"context"
	"errors"
	"testing"
)

func TestStopRequestAndEndSession(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	cli := Actor{Agent: "cli"}
	for _, id := range []string{"s1", "s2"} {
		if err := db.CreateSession(ctx, Session{ID: id, Goal: "g"}, cli); err != nil {
			t.Fatal(err)
		}
	}
	st, err := db.StopState(ctx, "s1")
	if err != nil || st.Started || st.Requested || st.Ended {
		t.Fatalf("fresh session %+v %v", st, err)
	}
	if _, err := db.StopState(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	if err := db.StartSession(ctx, "s1", map[string]any{"pid": 1234}, Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	w := Actor{RunID: "run-w", Agent: "worker-1"}
	for _, title := range []string{"a", "b"} {
		if _, err := db.AddTask(ctx, Task{SessionID: "s1", Title: title}, 0, Actor{Agent: "planner"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ClaimTask(ctx, "s1", "T1", "worker-1", w); err != nil {
		t.Fatal(err)
	}
	if err := db.RequestStop(ctx, "s1", "too slow", Actor{Agent: "af board stop"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RequestStop(ctx, "s1", "again", Actor{Agent: "viewer"}); err != nil {
		t.Fatal(err)
	}
	st, _ = db.StopState(ctx, "s1")
	if !st.Started || st.RunnerPID != 1234 || !st.Requested || st.By != "af board stop" || st.Reason != "too slow" || st.Ended {
		t.Fatalf("after request %+v", st)
	}
	running, err := db.RunningSessions(ctx)
	if err != nil || len(running) != 2 || running[0].ID != "s1" || !running[0].Requested || running[1].Started || running[0].LastEventAt.IsZero() {
		t.Fatalf("running %+v %v", running, err)
	}

	n, err := db.EndSession(ctx, "s1", "cancelled", "forced", Actor{Agent: "af board stop"})
	if err != nil || n != 1 {
		t.Fatalf("end: %d %v", n, err)
	}
	if task, _ := db.GetTask(ctx, "s1", "T1"); task.Status != TaskOpen || task.ClaimedBy != "" {
		t.Fatalf("claimed task not released: %+v", task)
	}
	st, _ = db.StopState(ctx, "s1")
	if !st.Ended || st.Outcome != "cancelled" {
		t.Fatalf("after end %+v", st)
	}
	types := eventTypes(t, db, "s1")
	if types[len(types)-3] != EventTaskReleased || types[len(types)-2] != EventGoalEnded || types[len(types)-1] != EventSessionEnded {
		t.Fatalf("events %v", types)
	}
	if err := db.RequestStop(ctx, "s1", "", cli); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("stop after end: %v", err)
	}
	if _, err := db.EndSession(ctx, "s1", "cancelled", "", cli); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("end twice: %v", err)
	}
	if _, err := db.EndSession(ctx, "s2", "", "", cli); err == nil {
		t.Fatal("end without outcome")
	}
	running, _ = db.RunningSessions(ctx)
	if len(running) != 1 || running[0].ID != "s2" {
		t.Fatalf("running after end %+v", running)
	}
}

func TestCreateSessionWithExtraEventsIsOneWrite(t *testing.T) {
	ctx := context.Background()
	db, _ := boardDB(t)
	cli := Actor{Agent: "chat"}
	if err := db.CreateSession(ctx, Session{ID: "bad", Goal: "g"}, cli, Event{Type: "goal_posted", DataJSON: "{"}); err == nil {
		t.Fatal("bad extra event accepted")
	}
	if _, err := db.GetSession(ctx, "bad"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session kept after its extra event failed: %v", err)
	}
	if err := db.CreateSession(ctx, Session{ID: "ok", Goal: "g"}, cli, Event{Type: "goal_posted", DataJSON: `{"x":1}`}); err != nil {
		t.Fatal(err)
	}
	evs, err := db.SessionEvents(ctx, "ok", 0, 0)
	if err != nil || len(evs) != 2 || evs[1].Type != "goal_posted" || evs[1].SessionID != "ok" {
		t.Fatalf("events %+v %v", evs, err)
	}
}
