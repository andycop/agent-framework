package serve

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// Follow-on goals through the API: added (never started), listed in the
// session payloads with the "ready" state, deleted while not run, and run
// through the run route as a draft is.
func TestFollowOnGoalRoutes(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fakeBoardCommands(t, w)
	cfg := settingsBase()
	cfg.Root = root
	sess, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	a := store.Actor{Agent: "test"}
	if err := w.StartSession(ctx, sess.ID, nil, a); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "look around"}, 0, a); err != nil {
		t.Fatal(err)
	}
	if err := w.FinishSession(ctx, sess.ID, board.OutcomeGoalMet, "done", a); err != nil {
		t.Fatal(err)
	}
	base := "/api/board/sessions/" + sess.ID

	// Run with nothing ready: not_ready.
	if st, out := post(t, h, base+"/run", nil); st != http.StatusConflict || out["code"] != "not_ready" {
		t.Fatalf("run with nothing ready = %d %v", st, out)
	}
	// Refusals: empty text, an agent without the person's words, a draft.
	if st, out := post(t, h, base+"/goals", map[string]string{"text": "  "}); st != http.StatusBadRequest || out["field"] != "text" {
		t.Fatalf("empty = %d %v", st, out)
	}
	if st, out := post(t, h, base+"/goals", map[string]string{"text": "then X"}, asAgent("helper")...); st != http.StatusBadRequest || out["field"] != "person_said" {
		t.Fatalf("agent without person_said = %d %v", st, out)
	}
	draft := newDraft(t, w, root, nil)
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/goals", map[string]string{"text": "then X"}); st != http.StatusConflict || out["code"] != "draft" {
		t.Fatalf("draft = %d %v", st, out)
	}
	if st, _ := post(t, h, "/api/board/sessions/S-none/goals", map[string]string{"text": "then X"}); st != http.StatusNotFound {
		t.Fatalf("unknown session = %d", st)
	}

	version := func() string {
		t.Helper()
		var v struct {
			Version string `json:"version"`
		}
		getJSON(t, h, base+"/version", &v)
		return v.Version
	}
	v0 := version()
	st, out := post(t, h, base+"/goals", map[string]string{"text": "now find where X is handled", "person_said": "find X"}, asAgent("helper")...)
	g, _ := out["goal"].(map[string]any)
	if st != http.StatusCreated || out["session"] != sess.ID || g["n"] != float64(2) || g["state"] != "ready" ||
		g["added_by"] != "agent helper, on the person's behalf (viewer)" || g["person_said"] != "find X" {
		t.Fatalf("add = %d %v", st, out)
	}
	v1 := version()
	if v1 == v0 {
		t.Fatalf("adding a goal left the version at %s", v0)
	}
	if st, out := post(t, h, base+"/goals", map[string]string{"text": "and Y"}); st != http.StatusCreated {
		t.Fatalf("add goal 3 = %d %v", st, out)
	}

	var detail boardDetailJSON
	getJSON(t, h, base, &detail)
	ds := detail.Session
	if ds.State != board.StateReady || ds.GoalN != 1 || ds.GoalsReady != 2 || len(ds.Goals) != 3 || ds.Outcome != board.OutcomeGoalMet ||
		ds.Goals[0].State != "done" || ds.Goals[0].Outcome != board.OutcomeGoalMet || ds.Goals[0].Tasks != 1 {
		t.Fatalf("detail session %+v", ds)
	}
	if len(detail.Tasks) != 1 || detail.Tasks[0].Goal != 1 {
		t.Fatalf("tasks %+v", detail.Tasks)
	}
	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	found := false
	for _, x := range list.Sessions {
		if x.ID == sess.ID {
			found = true
			if x.State != board.StateReady || x.GoalsReady != 2 || len(x.Goals) != 3 {
				t.Fatalf("list item %+v", x)
			}
		}
		if x.ID == draft.ID && (x.State != board.StateDraft || len(x.Goals) != 1 || x.Goals[0].State != "ready" || x.GoalN != 0) {
			t.Fatalf("draft item %+v", x)
		}
	}
	if !found {
		t.Fatal("session not listed")
	}

	// Delete: goal 1 never, a goal not run yes, an unknown one 404.
	del := func(n string) (int, string) {
		rec := send(h, http.MethodDelete, base+"/goals/"+n, "", withHeader("Origin", testOrigin))
		return rec.Code, rec.Body.String()
	}
	if code, body := del("1"); code != http.StatusConflict || !strings.Contains(body, "goal_started") {
		t.Fatalf("delete goal 1 = %d %s", code, body)
	}
	v2 := version()
	if code, body := del("3"); code != http.StatusOK || !strings.Contains(body, `"deleted":3`) {
		t.Fatalf("delete goal 3 = %d %s", code, body)
	}
	if version() == v2 {
		t.Fatal("deleting a goal left the version unchanged")
	}
	if code, _ := del("3"); code != http.StatusNotFound {
		t.Fatalf("delete goal 3 twice = %d", code)
	}

	// Run: goal 2 starts as a draft run does, and waits for its runner.
	st, out = post(t, h, base+"/run", nil)
	if st != http.StatusAccepted || out["goal"] != float64(2) || out["job"] == nil {
		t.Fatalf("run = %d %v", st, out)
	}
	if j := waitJob(t, h, ended); j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("run job %+v", j)
	}
	getJSON(t, h, base, &detail)
	ds = detail.Session
	if ds.State != board.StateStarting || ds.GoalN != 2 || ds.Goals[1].State != board.StateStarting || ds.Ended != "" || ds.Outcome != "" ||
		ds.Goals[0].Outcome != board.OutcomeGoalMet {
		t.Fatalf("after run %+v", ds)
	}
	if st, out := post(t, h, base+"/run", nil); st != http.StatusConflict || out["code"] != "not_ready" {
		t.Fatalf("run again = %d %v", st, out)
	}
	// Caps: three not yet run at most.
	for i := 0; i < store.MaxUnrunGoals; i++ {
		if st, out := post(t, h, base+"/goals", map[string]string{"text": "more"}); st != http.StatusCreated || out["goal"].(map[string]any)["state"] != "waiting" {
			t.Fatalf("add %d = %d %v", i, st, out)
		}
	}
	if st, out := post(t, h, base+"/goals", map[string]string{"text": "too many"}); st != http.StatusConflict || out["code"] != "goal_cap" ||
		out["error"] != "At most 3 goals may wait to be run; run or delete one first." {
		t.Fatalf("cap = %d %v", st, out)
	}

	// A goal not approved has no answer, but carries the answer the
	// reviewer last rejected, in the detail and the list.
	na, err := board.CreateSession(ctx, w, "a hard one", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	w.StartSession(ctx, na.ID, nil, a)
	for i, sum := range []string{"first try", "second try"} {
		if _, err := w.AppendEvent(ctx, store.Event{SessionID: na.ID, Type: board.EventGoalProposed, DataJSON: `{"summary":"` + sum + `"}`}); err != nil {
			t.Fatal(err)
		}
		reason := []string{"wrong file", "still the wrong file"}[i]
		if _, err := w.AppendEvent(ctx, store.Event{SessionID: na.ID, Type: board.EventGoalRejected, DataJSON: `{"reason":"` + reason + `"}`}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.FinishSession(ctx, na.ID, board.OutcomeNotApproved, "rejected twice", a); err != nil {
		t.Fatal(err)
	}
	getJSON(t, h, "/api/board/sessions/"+na.ID, &detail)
	if g := detail.Session.Goals[0]; g.Answer != "" || g.LastProposed != "second try" || g.LastRejection != "still the wrong file" ||
		g.Outcome != board.OutcomeNotApproved {
		t.Fatalf("not approved goal %+v", g)
	}
	getJSON(t, h, "/api/board/sessions", &list)
	for _, x := range list.Sessions {
		if x.ID == na.ID && (x.Goals[0].LastProposed != "second try" || x.Goals[0].LastRejection != "still the wrong file") {
			t.Fatalf("list item goal %+v", x.Goals[0])
		}
	}
}
