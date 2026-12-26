package board

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
)

func TestDraftSettingsValidateAndPersist(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sess, err := CreateDraft(ctx, e.db, "count errors", e.config(nil), store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !sess.Draft {
		t.Fatal("not a draft")
	}
	// A draft is never picked up by a runner.
	if _, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(&fake{})}).Run(ctx, sess.ID); !errors.Is(err, store.ErrDraft) {
		t.Fatalf("runner on a draft: %v", err)
	}
	// Refusals name the field and change nothing.
	for in, want := range map[string]map[string]any{
		"workers":                {"workers": 50},
		"nope":                   {"nope": 1},
		"goal":                   {"goal": "  "},
		"escalation.unanswered":  {"escalation.unanswered": "maybe"},
		"worker.policy":          {"worker.policy": "magic"},
		"limits.max_model_calls": {"limits.max_model_calls": "lots"},
	} {
		_, _, err := UpdateDraft(ctx, e.db, sess.ID, want, "person (test)", store.Actor{Agent: "test"})
		var se *SettingsError
		if !errors.As(err, &se) || se.Field != in {
			t.Errorf("%v: %v", want, err)
		}
	}
	after, _ := e.db.GetSession(ctx, sess.ID)
	if after.ConfigJSON != sess.ConfigJSON {
		t.Fatal("a refused change was stored")
	}
	// A good change persists, with its brief, and is recorded.
	got, changed, err := UpdateDraft(ctx, e.db, sess.ID, map[string]any{
		"goal": "count the ERROR lines", "workers": 3, "success_criteria": []any{"names the count"},
		"escalation.unanswered": "hold", "worker.policy": "window", "worker.context_window": 20000, "limits.max_model_calls": 40,
	}, "person (test)", store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 7 {
		t.Fatalf("changed %v", changed)
	}
	cfg, _ := ParseConfig(got.ConfigJSON)
	if got.Goal != "count the ERROR lines" || cfg.Workers != 3 || cfg.Worker.Policy != "window" || cfg.Worker.Window != 20000 ||
		cfg.Limits.MaxModelCalls != 40 || !cfg.Escalation.Hold() || len(cfg.SuccessCriteria) != 1 {
		t.Fatalf("stored %s / %+v", got.Goal, cfg)
	}
	vals := SettingsOf(got.Goal, cfg)
	if vals["workers"] != 3 || vals["goal"] != "count the ERROR lines" {
		t.Fatalf("settings %v", vals)
	}
	b, _ := LoadBrief(ctx, e.db, got)
	if len(b.SuccessCriteria) != 1 || b.Goal != "count the ERROR lines" {
		t.Fatalf("brief %+v", b)
	}
	if evs := e.eventTypes(t, sess.ID); count(evs, store.EventDraftChanged) != 1 {
		t.Fatalf("events %v", evs)
	}
	// The same values again change nothing.
	if _, changed, err := UpdateDraft(ctx, e.db, sess.ID, map[string]any{"workers": 3}, "p", store.Actor{}); err != nil || len(changed) != 0 {
		t.Fatalf("no-op change: %v %v", changed, err)
	}
	// The form describes every setting it returns.
	keys := map[string]bool{}
	for _, g := range SettingsGroups(Defaults()) {
		for _, f := range g.Fields {
			if f.Label == "" || f.Help == "" || keys[f.Key] {
				t.Errorf("field %+v", f)
			}
			keys[f.Key] = true
		}
	}
	for k := range vals {
		if !keys[k] {
			t.Errorf("setting %s has no field", k)
		}
	}

	// Run: the settings are what the runner uses; then nothing changes.
	if err := RunDraft(ctx, e.db, sess.ID, "person (test)", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := RunDraft(ctx, e.db, sess.ID, "person (test)", store.Actor{Agent: "test"}); !errors.Is(err, store.ErrNotDraft) {
		t.Fatalf("ran twice: %v", err)
	}
	if _, _, err := UpdateDraft(ctx, e.db, sess.ID, map[string]any{"workers": 2}, "p", store.Actor{}); !errors.Is(err, store.ErrNotDraft) {
		t.Fatalf("changed after the run: %v", err)
	}
	if err := DeleteDraft(ctx, e.db, sess.ID, "p"); err == nil {
		t.Fatal("deleted a session that was run")
	}
	ran, _ := e.db.GetSession(ctx, sess.ID)
	if ran.Draft || !ran.StartedAt.After(sess.StartedAt) {
		t.Fatalf("after the run: draft %v, started %v (created %v)", ran.Draft, ran.StartedAt, sess.StartedAt)
	}
	if st, _ := StateOf(ctx, e.db, ran); st != StateStarting {
		t.Fatalf("state %q", st)
	}
	f := &fake{planner: plannerPlanThenFinish("a"), worker: diligentWorker}
	if res := e.runSession(t, f, sess.ID); res.Outcome != OutcomeGoalMet {
		t.Fatalf("run %+v", res)
	}
	runs, _ := e.db.SessionRuns(ctx, sess.ID, 0)
	workers := 0
	for _, r := range runs {
		if strings.Contains(r.Policy, "window") {
			workers++
		}
	}
	if workers == 0 {
		t.Fatalf("no worker ran with the window policy set in the draft: %+v", runs)
	}
}

func TestCopyAndDeleteDrafts(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	c := &Chat{DB: e.chatDB(), Config: e.config(nil)}
	a := &Agent{Role: RoleChat, Name: "chat", RunID: "chat-run"}
	if err := c.DB.CreateRunWith(ctx, store.Run{ID: "chat-run", StartedAt: time.Now(), RunLinks: store.RunLinks{AgentRole: RoleChat}}, store.Provenance{}); err != nil {
		t.Fatal(err)
	}
	out, isErr := call(t, find(c.ChatTools(a), "post_goal"), `{"goal":"count errors","success_criteria":["names the count"],"workers":2}`)
	if isErr {
		t.Fatal(out)
	}
	src := draftIDs(t, e)[0]
	// Copy: a new draft with the same goal, criteria and settings.
	cp, err := CopySession(ctx, e.db, src, "person (test)", store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	srcSess, _ := e.db.GetSession(ctx, src)
	if !cp.Draft || cp.CopiedFrom != src || cp.Goal != srcSess.Goal || cp.ConfigJSON != srcSess.ConfigJSON || cp.ID == src {
		t.Fatalf("copy %+v", cp)
	}
	// A copy of a session that ended is a draft too.
	e.db.FinishSession(ctx, src, OutcomeCancelled, "x", store.Actor{})
	if cp2, err := CopySession(ctx, e.db, src, "p", store.Actor{}); err != nil || !cp2.Draft || cp2.CopiedFrom != src {
		t.Fatalf("copy of an ended session: %+v %v", cp2, err)
	}
	if _, err := CopySession(ctx, e.db, "S-none", "p", store.Actor{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("copy of nothing: %v", err)
	}

	// Delete: a second chat draft is deleted for real; the turn's record
	// says so, and the chat is told on its next turn.
	before := time.Now().Add(-time.Second)
	out, isErr = call(t, find(c.ChatTools(a), "post_goal"), `{"goal":"list files"}`)
	if isErr {
		t.Fatal(out)
	}
	var del string
	for _, id := range draftIDs(t, e) {
		if s, _ := e.db.GetSession(ctx, id); s.Goal == "list files" {
			del = id
		}
	}
	if _, _, err := UpdateDraft(ctx, e.db, del, map[string]any{"workers": 4}, "person (viewer)", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDraft(ctx, e.db, del, "person (viewer)"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.GetSession(ctx, del); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted draft still there: %v", err)
	}
	if evs, _ := e.db.SessionEvents(ctx, del, 0, 0); len(evs) != 1 || evs[0].Type != EventGoalPosted {
		t.Fatalf("events left: %+v", evs)
	}
	gone, by, at, err := e.db.DeletedDraft(ctx, del, EventGoalPosted)
	if err != nil || !gone || by != "person (viewer)" || at.Before(before) {
		t.Fatalf("deleted record: %v %q %v %v", gone, by, at, err)
	}
	if err := DeleteDraft(ctx, e.db, del, "p"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted twice: %v", err)
	}
	// A kept draft whose settings the person changed.
	if out, isErr = call(t, find(c.ChatTools(a), "post_goal"), `{"goal":"list folders"}`); isErr {
		t.Fatal(out)
	}
	kept := draftIDs(t, e)[0]
	if _, _, err := UpdateDraft(ctx, e.db, kept, map[string]any{"workers": 4}, "person (viewer)", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	news, err := c.draftNews(ctx, "chat-run", before)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NOTE FROM THE VIEWER", "draft " + del + " was deleted by person (viewer)", "session " + src + " ended",
		"draft " + kept + "'s settings were changed by person (viewer) (workers)"} {
		if !strings.Contains(news, want) {
			t.Errorf("news lacks %q:\n%s", want, news)
		}
	}
	if news, _ := c.draftNews(ctx, "chat-run", time.Now().Add(time.Minute)); news != "" {
		t.Fatalf("news of nothing: %q", news)
	}
}

func TestNowShowsCallStateAndStopWords(t *testing.T) {
	now := []AgentNow{{Agent: "worker-1", State: NowWorking, Run: "r1"}, {Agent: "worker-2", State: NowWorking, Run: "r2"},
		{Agent: "worker-3", State: NowIdle, Run: "r3"}, {Agent: "worker-4", State: NowWorking, Run: "r4"}}
	SetCalls(now, map[string]store.AgentCall{
		"worker-1": {RunID: "r1", State: store.CallIn},
		"worker-2": {RunID: "r2", State: store.CallQueued},
		"worker-3": {RunID: "r3", State: store.CallIn}, // its run is over: not shown
		"worker-4": {RunID: "r0", State: store.CallIn}, // an older run's state
	})
	if !now[0].InCall || now[0].Queued || !now[1].Queued || now[1].InCall || now[2].InCall || now[3].InCall {
		t.Fatalf("now %+v", now)
	}
	evs := []store.Event{
		{Agent: "worker-1", RunID: "r1", Type: EventRunStarted, DataJSON: `{"role":"worker","task_id":"T1"}`},
		{Agent: "worker-1", RunID: "r1", Type: EventRunEnded, DataJSON: `{"role":"worker","reason":"timeout","stop":"stopped: the run reached its 2m limit"}`},
	}
	got := Now(evs, nil, nil, false)
	if len(got) != 1 || got[0].Stop != "stopped: the run reached its 2m limit" {
		t.Fatalf("now %+v", got)
	}
	evs = append(evs, store.Event{Agent: "worker-1", RunID: "r2", Type: EventRunStarted, DataJSON: `{"role":"worker","task_id":"T2"}`})
	if got := Now(evs, nil, nil, false); got[0].Stop != "" {
		t.Fatalf("a new run keeps the old stop: %+v", got)
	}
}
