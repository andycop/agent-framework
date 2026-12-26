package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// Seeded copies through the API: the copy route's with_board option,
// seeded_from in the session and settings payloads, carried and origin on
// findings and tasks, the locked folder, and the refusals.
func TestSeededCopyRoutes(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	other := filepath.Join(s.corpusDir, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fakeBoardCommands(t, w)
	cfg := settingsBase()
	cfg.Root = root
	src, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	a := store.Actor{Agent: "test"}
	if err := w.StartSession(ctx, src.ID, nil, a); err != nil {
		t.Fatal(err)
	}
	t1, _ := w.AddTask(ctx, store.Task{SessionID: src.ID, Title: "look around"}, 0, a)
	w.AddTask(ctx, store.Task{SessionID: src.ID, Title: "still open"}, 0, a)
	w.ClaimTask(ctx, src.ID, t1.ID, "worker-1", a)
	if _, err := w.AppendEvent(ctx, store.Event{SessionID: src.ID, RunID: "run-w1", Agent: "worker-1", Type: board.EventRunStarted,
		DataJSON: `{"role":"worker","task_id":"` + t1.ID + `"}`}); err != nil {
		t.Fatal(err)
	}
	w.CompleteTask(ctx, src.ID, t1.ID, "worker-1", store.TaskDone, "three folders", nil, a)
	if _, err := w.PostFinding(ctx, store.Finding{SessionID: src.ID, TaskID: t1.ID, Author: "worker-1", Text: "src, docs, cmd"}, a); err != nil {
		t.Fatal(err)
	}
	base := "/api/board/sessions/" + src.ID

	// Refusals: goal without with_board; an agent without the person's
	// words; a draft never run.
	if st, out := post(t, h, base+"/copy", map[string]any{"goal": "x"}); st != http.StatusBadRequest || out["field"] != "with_board" {
		t.Fatalf("goal without with_board = %d %v", st, out)
	}
	if st, out := post(t, h, base+"/copy", map[string]any{"with_board": true}, asAgent("helper")...); st != http.StatusBadRequest || out["field"] != "person_said" {
		t.Fatalf("agent without person_said = %d %v", st, out)
	}
	draft := newDraft(t, w, root, nil)
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/copy", map[string]any{"with_board": true}); st != http.StatusConflict || out["code"] != "draft" {
		t.Fatalf("seeded copy of a draft = %d %v", st, out)
	}
	// A plain copy is as before: no seeded_from.
	st, out := post(t, h, base+"/copy", nil)
	if _, has := out["seeded_from"]; st != http.StatusCreated || has {
		t.Fatalf("plain copy = %d %v", st, out)
	}

	// A seeded copy, from the running source.
	st, out = post(t, h, base+"/copy", map[string]any{"with_board": true, "person_said": "try it again"}, asAgent("helper")...)
	if st != http.StatusCreated || out["copied_from"] != src.ID {
		t.Fatalf("seeded copy = %d %v", st, out)
	}
	cp, _ := out["id"].(string)
	seed, _ := out["seeded_from"].(map[string]any)
	if seed["session"] != src.ID || seed["findings"] != float64(1) || seed["tasks"] != float64(1) || seed["seq"].(float64) <= 0 {
		t.Fatalf("seeded_from %v", seed)
	}
	if goals, _ := seed["goals"].([]any); len(goals) != 1 {
		t.Fatalf("seeded_from goals %v", seed["goals"])
	}

	// The detail payload: seeded_from, and carried rows.
	var detail struct {
		Session  boardSessionJSON   `json:"session"`
		Tasks    []boardTaskJSON    `json:"tasks"`
		Findings []boardFindingJSON `json:"findings"`
	}
	getJSON(t, h, "/api/board/sessions/"+cp, &detail)
	if detail.Session.SeededFrom == nil || detail.Session.SeededFrom.Session != src.ID {
		t.Fatalf("detail seeded_from %+v", detail.Session.SeededFrom)
	}
	if len(detail.Tasks) != 1 || !detail.Tasks[0].Carried || detail.Tasks[0].Origin != src.ID || detail.Tasks[0].Goal != 0 ||
		len(detail.Tasks[0].Runs) != 1 || detail.Tasks[0].Runs[0] != "run-w1" {
		t.Fatalf("detail tasks %+v", detail.Tasks)
	}
	if len(detail.Findings) != 1 || !detail.Findings[0].Carried || detail.Findings[0].Origin != src.ID || detail.Findings[0].ID != "F1" {
		t.Fatalf("detail findings %+v", detail.Findings)
	}
	// The source's own rows are not carried; its seeded_from is null.
	var raw map[string]json.RawMessage
	getJSON(t, h, base, &raw)
	var srcSess map[string]json.RawMessage
	json.Unmarshal(raw["session"], &srcSess)
	if string(srcSess["seeded_from"]) != "null" {
		t.Fatalf("source seeded_from %s", srcSess["seeded_from"])
	}

	// The source's own task has the same run; the session row carries the
	// seed's source; the source's does not.
	var srcDetail struct {
		Tasks []boardTaskJSON `json:"tasks"`
	}
	getJSON(t, h, base, &srcDetail)
	if len(srcDetail.Tasks) != 2 || len(srcDetail.Tasks[0].Runs) != 1 || srcDetail.Tasks[1].Runs == nil || len(srcDetail.Tasks[1].Runs) != 0 {
		t.Fatalf("source task runs %+v", srcDetail.Tasks)
	}
	if s, _ := w.GetSession(ctx, cp); s.SeededFrom != src.ID {
		t.Fatalf("store.Session.SeededFrom %q", s.SeededFrom)
	}
	if s, _ := w.GetSession(ctx, src.ID); s.SeededFrom != "" {
		t.Fatalf("source SeededFrom %q", s.SeededFrom)
	}

	// The list.
	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	found := false
	for _, x := range list.Sessions {
		if x.ID == cp {
			found = x.SeededFrom != nil && x.SeededFrom.Findings == 1
		}
	}
	if !found {
		t.Fatal("the list lacks the copy's seeded_from")
	}

	// Settings: seeded_from, the folder locked, a folder change refused,
	// other changes allowed.
	var set draftSettingsJSON
	getJSON(t, h, "/api/board/sessions/"+cp+"/settings", &set)
	if set.SeededFrom == nil || set.SeededFrom.Session != src.ID || !set.Editable {
		t.Fatalf("settings %+v", set.SeededFrom)
	}
	locked := false
	for _, g := range set.Groups {
		for _, f := range g.Fields {
			if f.Key == "root" {
				locked = f.Locked
			}
		}
	}
	if !locked {
		t.Fatal("the folder is not locked on a seeded draft")
	}
	put := func(settings map[string]any) (int, map[string]any) {
		b, _ := json.Marshal(map[string]any{"settings": settings})
		rec := send(h, http.MethodPut, "/api/board/sessions/"+cp+"/settings", string(b), withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if st, out := put(map[string]any{"root": other}); st != http.StatusBadRequest || out["field"] != "root" {
		t.Fatalf("folder change = %d %v", st, out)
	}
	if st, out := put(map[string]any{"workers": 2}); st != http.StatusOK {
		t.Fatalf("workers change = %d %v", st, out)
	}
	// A plain draft's folder is not locked.
	set = draftSettingsJSON{}
	getJSON(t, h, "/api/board/sessions/"+draft.ID+"/settings", &set)
	for _, g := range set.Groups {
		for _, f := range g.Fields {
			if f.Key == "root" && f.Locked {
				t.Fatal("a plain draft's folder is locked")
			}
		}
	}
	if set.SeededFrom != nil {
		t.Fatalf("plain draft seeded_from %+v", set.SeededFrom)
	}
}
