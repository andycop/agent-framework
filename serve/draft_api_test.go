package serve

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// fakeBoard is the fake af's "af board run ID --detach": it marks the
// draft run as af board run does and records the runner launched, without
// starting one (fakeaf_test.go dispatches to it).
func fakeBoard(args []string) int {
	if len(args) < 2 || args[0] != "run" {
		fmt.Fprintf(os.Stderr, "fake af: unknown board command %q\n", args)
		return 2
	}
	id := args[1]
	fs := flag.NewFlagSet("board run", flag.ContinueOnError)
	dbPath := fs.String("db", "", "")
	detach := fs.Bool("detach", false, "")
	startedBy := fs.String("started-by", "", "")
	if err := fs.Parse(args[2:]); err != nil || !*detach || fs.NArg() > 0 {
		return 2
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	if sess, err := db.GetSession(ctx, id); err == nil && !sess.Draft {
		// A follow-on goal (af board run on an ended session).
		if _, err := db.StartNextGoal(ctx, id, "person ("+*startedBy+")", store.Actor{Agent: "af board run"}); err != nil {
			fmt.Fprintln(os.Stderr, "af: board run:", err)
			return 1
		}
	} else if err := board.RunDraft(ctx, db, id, "person ("+*startedBy+")", store.Actor{Agent: "af board run"}); err != nil {
		fmt.Fprintln(os.Stderr, "af: board run:", err)
		return 1
	}
	db.AppendEvent(ctx, store.Event{SessionID: id, Agent: "af board run", Type: board.EventRunnerLaunched, DataJSON: `{"pid":4242}`})
	fmt.Printf("session: %s\nrunner: started in the background (pid 4242)\n", id)
	return 0
}

// goalRefusedOutput is what af board goal prints for a refused change.
func goalRefusedOutput(err error) string {
	out := ""
	if code := store.GoalRefusalCode(err); code != "" {
		out = "refused: " + code + "\n"
	}
	return out + "af: board goal: " + err.Error()
}

// fakeBoardCommands stands in for the af board subcommands the draft
// routes run (settings, copy, delete), writing through w as af would.
func fakeBoardCommands(t *testing.T, w *store.DB) *[][]string {
	t.Helper()
	var calls [][]string
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
		calls = append(calls, args)
		val := func(name string) string {
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
					return v
				}
			}
			return ""
		}
		a := store.Actor{Agent: "af board " + args[1]}
		switch args[1] {
		case "settings":
			var in map[string]any
			if err := json.Unmarshal([]byte(val("set")), &in); err != nil {
				return "af: " + err.Error(), err
			}
			_, changed, err := board.UpdateDraft(ctx, w, args[2], in, val("by"), a)
			if err != nil {
				return "af: board settings: " + err.Error(), err
			}
			return "changed: " + strings.Join(changed, ", "), nil
		case "copy":
			if slices.Contains(args, "--with-board") {
				s, sd, err := board.CopySeeded(ctx, w, args[2], val("by"), board.SeedOptions{Goal: val("goal"), PersonSaid: val("person-said")}, a)
				if err != nil {
					out := ""
					if code := store.GoalRefusalCode(err); code != "" {
						out = "refused: " + code + "\n"
					}
					return out + "af: board copy: " + err.Error(), err
				}
				return fmt.Sprintf("session: %s\ncopied from: %s\nseeded from: %s at event %d", s.ID, args[2], args[2], sd.SourceSeq), nil
			}
			s, err := board.CopySession(ctx, w, args[2], val("by"), a)
			if err != nil {
				return "af: board copy: " + err.Error(), err
			}
			return "session: " + s.ID + "\ncopied from: " + args[2], nil
		case "delete":
			if err := board.DeleteDraft(ctx, w, args[2], val("by")); err != nil {
				return "af: board delete: " + err.Error(), err
			}
			return "deleted draft " + args[2], nil
		case "goal":
			if d := val("delete"); d != "" {
				n, _ := strconv.Atoi(d)
				if err := w.DeleteGoal(ctx, args[2], n, val("by"), a); err != nil {
					return goalRefusedOutput(err), err
				}
				return "deleted goal " + d, nil
			}
			g, err := w.AddGoal(ctx, args[2], val("text"), val("by"), val("person-said"), a)
			if err != nil {
				return goalRefusedOutput(err), err
			}
			return fmt.Sprintf("goal: %d\nsession: %s\nstate: %s", g.N, args[2], g.State), nil
		}
		return "", fmt.Errorf("unexpected %v", args)
	}
	return &calls
}

func TestDraftRoutes(t *testing.T) {
	s, h, path, _ := limitServer(t)
	seedBoard(t, path)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := board.Defaults()
	cfg.Root = root
	cfg.Limits.MaxWallTime = board.Duration(20 * time.Minute)
	draft, err := board.CreateDraft(ctx, w, "count the errors", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	calls := fakeBoardCommands(t, w)
	settingsOf := func(id string) draftSettingsJSON {
		t.Helper()
		var out draftSettingsJSON
		getJSON(t, h, "/api/board/sessions/"+id+"/settings", &out)
		return out
	}
	put := func(id string, settings map[string]any, opts ...reqOpt) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"settings": settings})
		rec := send(h, http.MethodPut, "/api/board/sessions/"+id+"/settings", string(b),
			append([]reqOpt{withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json")}, opts...)...)
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// The form: editable while a draft, with the server's choices and caps.
	st := settingsOf(draft.ID)
	if !st.Editable || st.State != board.StateDraft || st.Settings["goal"] != "count the errors" || st.Settings["root"] != root {
		t.Fatalf("settings %+v", st)
	}
	fields := map[string]board.SettingField{}
	var groups []string
	for _, g := range st.Groups {
		groups = append(groups, g.ID)
		for _, f := range g.Fields {
			fields[f.Key] = f
		}
	}
	if strings.Join(groups, ",") != "goal,cost,team,box,planning,context,limits,decisions" {
		t.Fatalf("groups %v", groups)
	}
	for i, g := range st.Groups {
		if g.Advanced != (i > 1) {
			t.Errorf("group %s: advanced %v", g.ID, g.Advanced)
		}
	}
	if f := fields["limits.max_model_calls"]; f.Max == nil || *f.Max > ceilSessionCalls {
		t.Fatalf("calls field %+v", f)
	}
	if f := fields["root"]; len(f.Choices) != 2 || f.Choices[0].Value != root || f.Choices[0].Label != root || f.Choices[1].Value != s.corpusDir && !strings.HasSuffix(f.Choices[1].Value, "corpus") {
		t.Fatalf("root field %+v", f)
	}
	if f := fields["endpoint"]; len(f.Choices) == 0 || f.Choices[0].Value != "" {
		t.Fatalf("endpoint field %+v", f)
	}

	// Change: validated here, written by af board settings.
	code, out := put(draft.ID, map[string]any{"workers": 3, "escalation.unanswered": "hold"})
	if code != http.StatusOK || out["settings"].(map[string]any)["workers"] != float64(3) {
		t.Fatalf("put = %d %v", code, out)
	}
	for k, v := range map[string]any{"workers": 99, "limits.max_model_calls": ceilSessionCalls + 1, "root": "/etc", "nope": 1,
		"limits.max_wall_time_minutes": 999, "endpoint": "missing", "planner.model": "bad model name\n"} {
		if code, out := put(draft.ID, map[string]any{k: v}); (code != http.StatusBadRequest && (k != "root" || code != http.StatusForbidden)) || out["field"] != k {
			t.Errorf("put %s=%v = %d %v", k, v, code, out)
		}
	}
	if code, _ := put(draft.ID, map[string]any{}); code != http.StatusBadRequest {
		t.Errorf("empty put = %d", code)
	}
	if code, _ := put("S1", map[string]any{"workers": 2}); code != http.StatusConflict {
		t.Errorf("put on a started session = %d", code)
	}
	if got := settingsOf(draft.ID); got.Settings["workers"] != float64(3) || got.Settings["escalation.unanswered"] != board.UnansweredHold {
		t.Fatalf("not persisted: %v", got.Settings)
	}
	if last := (*calls)[len(*calls)-1]; last[1] != "settings" || !strings.HasPrefix(last[len(last)-1], "--by=person (viewer)") {
		t.Fatalf("settings call %v", last)
	}
	if st := settingsOf("S1"); st.Editable || st.State != board.StateEnded {
		t.Fatalf("started session settings %+v", st)
	}

	// Copy any session; delete drafts only.
	rec := writeReq(t, h, http.MethodPost, "/api/board/sessions/"+draft.ID+"/copy", nil)
	cp := decode[map[string]string](t, rec)
	if rec.Code != http.StatusCreated || cp["copied_from"] != draft.ID || cp["id"] == "" {
		t.Fatalf("copy = %d %v", rec.Code, cp)
	}
	if s, _ := w.GetSession(ctx, cp["id"]); !s.Draft || s.CopiedFrom != draft.ID {
		t.Fatalf("copy %+v", s)
	}
	if rec := writeReq(t, h, http.MethodDelete, "/api/board/sessions/"+cp["id"], nil); rec.Code != http.StatusOK ||
		decode[map[string]string](t, rec)["deleted"] != cp["id"] {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec := writeReq(t, h, http.MethodDelete, "/api/board/sessions/S1", nil); rec.Code != http.StatusConflict {
		t.Fatalf("delete of a started session = %d", rec.Code)
	}
	if rec := writeReq(t, h, http.MethodDelete, "/api/board/sessions/S404", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("delete of nothing = %d", rec.Code)
	}

	// The list and the detail say draft.
	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	states := map[string]string{}
	for _, x := range list.Sessions {
		states[x.ID] = x.State
		if x.ID == "S1" && (x.ChatRun != "chat1" || x.Calls < 0) {
			t.Errorf("S1 item %+v", x)
		}
	}
	if states[draft.ID] != board.StateDraft || states["S1"] != board.StateEnded {
		t.Fatalf("states %v", states)
	}
	var detail boardDetailJSON
	getJSON(t, h, "/api/board/sessions/"+draft.ID, &detail)
	if detail.Session.State != board.StateDraft || !detail.Session.Draft {
		t.Fatalf("detail session %+v", detail.Session)
	}

	// Run: an in-page agent needs the flag; the page may.
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil, asAgent("helper")...); st != http.StatusForbidden || out["code"] != "locked" {
		t.Fatalf("agent run = %d %v", st, out)
	}
	if s, _ := w.GetSession(ctx, draft.ID); !s.Draft {
		t.Fatal("a refused run ran the draft")
	}
	st2, out2 := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil)
	if st2 != http.StatusAccepted {
		t.Fatalf("page run = %d %v", st2, out2)
	}
	j := waitJob(t, h, ended)
	if j.Command != "board" || j.ExitCode == nil || *j.ExitCode != 0 || !containsArg(j.Args, "-detach") || !containsArg(j.Args, "-started-by=viewer") {
		t.Fatalf("run job %+v", j)
	}
	if after, _ := w.GetSession(ctx, draft.ID); after.Draft {
		t.Fatal("still a draft after the run")
	}
	evs, _ := w.SessionEvents(ctx, draft.ID, 0, 0)
	if evs[len(evs)-1].Type != board.EventRunnerLaunched {
		t.Fatalf("events %+v", evs)
	}
	if st, _ := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil); st != http.StatusConflict {
		t.Fatalf("second run = %d", st)
	}
	if st := settingsOf(draft.ID); st.Editable || st.State != board.StateStarting {
		t.Fatalf("after the run %+v", st)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// A draft whose folder is no longer allowed cannot run, and says why.
func TestDraftRunRecheckesSettings(t *testing.T) {
	s, h, path, _ := limitServer(t)
	corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := board.Defaults()
	cfg.Root = t.TempDir() // not on the allowed list
	draft, err := board.CreateDraft(ctx, w, "g", cfg, store.Session{}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil); st != http.StatusForbidden || out["field"] != "root" ||
		!strings.Contains(out["error"].(string), "outside the allowed folders") {
		t.Fatalf("run with a refused folder = %d %v", st, out)
	}
}

// Chat references say a deleted draft is deleted; now[] rows say who is in
// a model call or queued for one, and what stopped a run.
func TestDeletedDraftRefAndCallState(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	ev := store.Event{RunID: "chat1", Agent: "chat", Type: board.EventGoalPosted}
	d, err := board.CreateDraft(ctx, w, "list files", cfg, store.Session{ID: "S77"}, store.Actor{RunID: "chat1", Agent: "chat"},
		func() store.Event { ev.DataJSON = `{"session_id":"S77"}`; return ev }())
	if err != nil {
		t.Fatal(err)
	}
	if err := board.DeleteDraft(ctx, w, d.ID, "person (viewer)"); err != nil {
		t.Fatal(err)
	}
	// S88 is running; its planner run plan9 is in a model call.
	if _, err := board.CreateSession(ctx, w, "running", cfg, store.Session{ID: "S88"}, store.Actor{Agent: "cli"}); err != nil {
		t.Fatal(err)
	}
	w.StartSession(ctx, "S88", map[string]any{"pid": 1}, store.Actor{Agent: board.RunnerAgent})
	w.AppendEvent(ctx, store.Event{SessionID: "S88", RunID: "plan9", Agent: "planner", Type: board.EventRunStarted, DataJSON: `{"role":"planner","wake":2}`})
	if err := w.SetAgentCall(ctx, "S88", "planner", "plan9", store.CallIn); err != nil {
		t.Fatal(err)
	}
	// The chat copied S88 with its board: its reference names the source.
	seeded, _, err := board.CopySeeded(ctx, w, "S88", "chat", board.SeedOptions{PersonSaid: "again",
		Extra: []store.Event{{RunID: "chat1", Agent: "chat", Type: board.EventGoalPosted, DataJSON: `{}`}}}, store.Actor{RunID: "chat1", Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	w.Close()

	var conv chatConversationJSON
	getJSON(t, h, "/api/chat/conversations/chat1", &conv)
	var found, seenSeeded bool
	for _, turn := range conv.Turns {
		for _, ref := range turn.Sessions {
			if ref.ID == "S77" {
				found = ref.State == board.StateDeleted && ref.DeletedBy == "person (viewer)"
			}
			if ref.ID == "S1" && ref.State != board.StateEnded {
				t.Errorf("S1 ref state %q", ref.State)
			}
			if (ref.ID == seeded.ID) != (ref.SeededFrom == "S88") {
				t.Errorf("ref %s seeded_from %q", ref.ID, ref.SeededFrom)
			}
			seenSeeded = seenSeeded || ref.ID == seeded.ID
		}
	}
	if !found || !seenSeeded {
		t.Fatalf("deleted draft ref or seeded ref missing: %+v", conv)
	}
	var detail boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S88", &detail)
	inCall := false
	for _, a := range detail.Now {
		if a.Agent == "planner" {
			inCall = a.InCall && !a.Queued && a.Run == "plan9"
		}
	}
	if !inCall {
		t.Fatalf("now %+v", detail.Now)
	}
	v1 := detail.Version
	w, _ = store.Open(path)
	time.Sleep(2 * time.Millisecond)
	w.SetAgentCall(ctx, "S88", "planner", "plan9", store.CallIdle)
	w.Close()
	var v struct {
		Version string `json:"version"`
	}
	getJSON(t, h, "/api/board/sessions/S88/version", &v)
	if v.Version == v1 {
		t.Fatal("a call state change did not change the version")
	}
}

// Model fields offer the draft's endpoint's models, with every endpoint's
// list for the page to refill from; a model it does not list is refused at
// save and at run; free text only where an endpoint lists none.
func TestDraftModelChoices(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	saveEndpoints(t, s, "http://127.0.0.1:9/v1",
		endpointConfig{Name: "lab", BaseURL: "http://127.0.0.1:19/v1", Models: []string{"lab-small", "lab-big"}},
		endpointConfig{Name: "open", BaseURL: "http://127.0.0.1:29/v1"})
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := board.Defaults()
	cfg.Root = root
	cfg.Limits.MaxWallTime = board.Duration(20 * time.Minute)
	cfg.Planner.Model, cfg.Worker.Model, cfg.Reviewer.Model = "model-a", "model-a", "model-a"
	cfg.GoalDecider = board.DeciderReviewer // so the reviewer needs a model too
	draft, err := board.CreateDraft(ctx, w, "g", cfg, store.Session{}, store.Actor{Agent: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	fakeBoardCommands(t, w)
	get := func() draftSettingsJSON {
		var out draftSettingsJSON
		getJSON(t, h, "/api/board/sessions/"+draft.ID+"/settings", &out)
		return out
	}
	field := func(st draftSettingsJSON, key string) board.SettingField {
		for _, g := range st.Groups {
			for _, f := range g.Fields {
				if f.Key == key {
					return f
				}
			}
		}
		t.Fatalf("no field %s", key)
		return board.SettingField{}
	}
	put := func(settings map[string]any) (int, map[string]any) {
		b, _ := json.Marshal(map[string]any{"settings": settings})
		rec := send(h, http.MethodPut, "/api/board/sessions/"+draft.ID+"/settings", string(b),
			withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	st := get()
	if f := field(st, "worker.model"); f.Kind != board.KindChoice || f.Default != "model-a" || len(f.Choices) != 1 || f.Choices[0].Value != "model-a" {
		t.Fatalf("default endpoint's worker model field %+v", f)
	}
	mb := st.ModelsByEndpoint
	if len(mb) != 3 || mb[""].Default != "model-a" || strings.Join(mb["lab"].Models, ",") != "lab-small,lab-big" || mb["lab"].Default != "" ||
		len(mb["open"].Models) != 0 {
		t.Fatalf("models by endpoint %+v", mb)
	}
	// Not listed: refused, naming the list.
	if code, out := put(map[string]any{"worker.model": "model-z"}); code != http.StatusBadRequest || out["field"] != "worker.model" ||
		!strings.Contains(out["error"].(string), "model-a") {
		t.Fatalf("unlisted model = %d %v", code, out)
	}
	// Changing the endpoint checks every role against the new list.
	if code, out := put(map[string]any{"endpoint": "lab"}); code != http.StatusBadRequest || out["field"] != "planner.model" {
		t.Fatalf("endpoint alone = %d %v", code, out)
	}
	if code, out := put(map[string]any{"endpoint": "lab", "planner.model": "lab-big", "worker.model": "lab-small", "reviewer.model": "lab-small"}); code != http.StatusOK {
		t.Fatalf("endpoint with its models = %d %v", code, out)
	}
	st = get()
	if f := field(st, "planner.model"); f.Kind != board.KindChoice || len(f.Choices) != 2 || st.Settings["endpoint"] != "lab" {
		t.Fatalf("after the change: %+v %v", f, st.Settings["endpoint"])
	}
	// An endpoint listing no models takes any plain name; empty needs a
	// default model, which it has not.
	if code, out := put(map[string]any{"endpoint": "open", "planner.model": "anything-1", "worker.model": "anything-2", "reviewer.model": ""}); code != http.StatusBadRequest ||
		out["field"] != "reviewer.model" {
		t.Fatalf("empty model on an endpoint without a default = %d %v", code, out)
	}
	if code, out := put(map[string]any{"endpoint": "open", "planner.model": "anything-1", "worker.model": "anything-2", "reviewer.model": "anything-3"}); code != http.StatusOK {
		t.Fatalf("free text on an endpoint listing none = %d %v", code, out)
	}
	if f := field(get(), "worker.model"); f.Kind != board.KindText || len(f.Choices) != 0 {
		t.Fatalf("open endpoint's field %+v", f)
	}
	// At run: a model the endpoint no longer lists is refused.
	saveEndpoints(t, s, "http://127.0.0.1:9/v1", endpointConfig{Name: "open", BaseURL: "http://127.0.0.1:29/v1", Models: []string{"only-this"}})
	if st, out := post(t, h, "/api/board/sessions/"+draft.ID+"/run", nil); st != http.StatusBadRequest || out["field"] != "planner.model" {
		t.Fatalf("run with an unlisted model = %d %v", st, out)
	}
}

// A chat on a named endpoint passes its name for the drafts it creates;
// on the default endpoint nothing is added.
func TestChatSendPassesEndpointName(t *testing.T) {
	s, h, _ := namedServer(t)
	root := corpusRoot(t, s)
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hello", "root": root, "endpoint": "other", "chat_model": "m-chat"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body.String())
	}
	if j := waitJob(t, h, ended); !containsArg(j.Args, "-endpoint-name=other") {
		t.Fatalf("args %v", j.Args)
	}
	rec = writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hello", "root": root})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body.String())
	}
	for _, a := range waitJob(t, h, func(j *jobJSON) bool { return ended(j) && j.ID != "1" }).Args {
		if strings.HasPrefix(a, "-endpoint-name") {
			t.Fatalf("default endpoint passed a name: %s", a)
		}
	}
}
