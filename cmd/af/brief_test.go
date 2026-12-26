package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// af board run takes the brief from flags or a JSON file (flags win), and
// records it with the session; af board show prints it.
func TestBoardRunBriefFileAndFlags(t *testing.T) {
	ctx := context.Background()
	root, dbPath, srv := boardEnv(t, simpleTeam)
	brief := filepath.Join(t.TempDir(), "brief.json")
	os.WriteFile(brief, []byte(`{"goal":"count the errors from the file","success_criteria":["names the count"],
		"guardrails":{"max_model_calls":40},"escalation":{"kinds":["worker_decision"],"decision_wait":"2m"}}`), 0o600)
	var out strings.Builder
	err := run(ctx, []string{"board", "run", "--brief", brief, "--criterion", "cites the file", "--criterion", "says how it counted",
		"--root", root, "--db", dbPath, "--non-streaming", "--workers", "1"}, &out)
	if err != nil {
		t.Fatal(err, out.String())
	}
	id := sessionLine.FindStringSubmatch(out.String())[1]
	db, _ := store.Open(dbPath)
	sess, _ := db.GetSession(ctx, id)
	b, err := board.LoadBrief(ctx, db, sess)
	rec, _ := db.SessionBrief(ctx, id)
	db.Close()
	if err != nil || sess.Goal != "count the errors from the file" || strings.Join(b.SuccessCriteria, "|") != "cites the file|says how it counted" ||
		b.Guardrails.MaxModelCalls != 40 || strings.Join(b.Escalation.Kinds, ",") != "worker_decision" ||
		b.Escalation.DecisionWait != board.Duration(2*time.Minute) || rec.SetBy != "af board run" {
		t.Fatalf("brief %+v %v (set by %q)", b, err, rec.SetBy)
	}
	sawCriteria := false
	for _, body := range srv.bodies {
		if strings.Contains(body, "You are the PLANNER") && strings.Contains(body, "2. says how it counted") {
			sawCriteria = true
		}
	}
	if !sawCriteria {
		t.Fatal("the planner was not shown the success criteria")
	}
	out.Reset()
	if err := run(ctx, []string{"board", "show", id, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"success 1: cites the file", "comes back to the person: worker_decision (a question waits 2m0s)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
	for args, want := range map[string]string{
		"--escalate everything":  "escalation",
		"--decision-wait 2h":     "must be shorter than limits.max_wall_time",
		"--criterion " + "\x01x": "criterion",
	} {
		a := append([]string{"board", "run", "--goal", "g", "--root", root, "--db", dbPath}, strings.Fields(args)...)
		if err := run(ctx, a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	os.WriteFile(brief, []byte(`{"goal":"g","shell":"rm"}`), 0o600)
	if err := run(ctx, []string{"board", "run", "--brief", brief, "--root", root, "--db", dbPath}, io.Discard); err == nil {
		t.Error("a brief file with an unknown field was accepted")
	}
}

// af board decide records the person's answer and reopens the task; a
// wrong option or a missing answer is refused with the options listed.
func TestBoardDecide(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := board.Defaults()
	cfg.Root = root
	sess, err := board.CreateSession(ctx, db, "a goal", cfg, store.Session{}, store.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "count"}, 10, store.Actor{Agent: "planner"})
	if _, err := db.AskDecision(ctx, store.Decision{SessionID: sess.ID, TaskID: "T1", Kind: board.KindPlannerQuestion, Question: "Which log?",
		Options: []string{"api.log", "db.log"}, Default: "api.log", WaitUntil: time.Now().Add(time.Minute)}, "", store.Actor{Agent: "planner"}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := run(ctx, []string{"board", "decide", sess.ID, "D1", "--db", dbPath}, io.Discard); err == nil || !strings.Contains(err.Error(), "api.log | db.log") {
		t.Fatalf("no answer: %v", err)
	}
	if err := run(ctx, []string{"board", "decide", sess.ID, "D1", "--answer", "both", "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("an answer that is not an option was accepted")
	}
	var out strings.Builder
	if err := run(ctx, []string{"board", "decide", sess.ID, "D1", "--answer", "db.log", "--note", "the database", "--by", "Andy", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "answered: db.log (by Andy)") || !strings.Contains(out.String(), "task T1 is now open") {
		t.Fatalf("output:\n%s", out.String())
	}
	db, _ = store.Open(dbPath)
	defer db.Close()
	d, _ := db.GetDecision(ctx, sess.ID, "D1")
	if d.Status != store.DecisionAnswered || d.Note != "the database" || d.AnsweredBy != "Andy" {
		t.Fatalf("decision %+v", d)
	}
	if err := run(ctx, []string{"board", "decide", sess.ID, "D1", "--answer", "api.log", "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("answered twice")
	}
}

// af chat --decision records the person's answer before the turn and tells
// the chat agent about it; a wrong answer stops before any model call.
func TestChatAnswersADecision(t *testing.T) {
	ctx := context.Background()
	var lastSeen string
	respond := func(role, first string, n int, last string) (string, [][2]string) {
		if role == board.RoleChat {
			lastSeen = last
			return "Noted.", nil
		}
		return simpleTeam(role, first, n, last)
	}
	root, dbPath, srv := boardEnv(t, respond)
	db, _ := store.Open(dbPath)
	cfg := board.Defaults()
	cfg.Root = root
	sess, _ := board.CreateSession(ctx, db, "a goal", cfg, store.Session{}, store.Actor{})
	db.AskDecision(ctx, store.Decision{SessionID: sess.ID, Kind: board.KindPlannerQuestion, Question: "Which log?",
		Options: []string{"api.log", "db.log"}, Default: "api.log", WaitUntil: time.Now().Add(time.Minute)}, "", store.Actor{Agent: "planner"})
	db.Close()
	if err := run(ctx, []string{"chat", "--decision", sess.ID + "/D1", "--decision-answer", "both", "--root", root, "--non-streaming", "--db", dbPath}, io.Discard); err == nil {
		t.Fatal("an answer that is not an option was accepted")
	}
	if len(srv.bodies) != 0 {
		t.Fatal("a model call was made for a refused answer")
	}
	var out strings.Builder
	if err := run(ctx, []string{"chat", "--decision", sess.ID + "/D1", "--decision-answer", "db.log", "--message", "carry on",
		"--root", root, "--non-streaming", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastSeen, "I answered decision D1 of session "+sess.ID+": db.log") || !strings.Contains(lastSeen, "carry on") {
		t.Fatalf("the chat agent saw %q", lastSeen)
	}
	db, _ = store.Open(dbPath)
	defer db.Close()
	if d, _ := db.GetDecision(ctx, sess.ID, "D1"); d.Status != store.DecisionAnswered || d.AnsweredBy != "person (af chat)" {
		t.Fatalf("decision %+v", d)
	}
	// Started by the viewer for an in-page agent: recorded as the agent's
	// answer on the person's behalf.
	db.AskDecision(ctx, store.Decision{SessionID: sess.ID, Kind: board.KindPlannerQuestion, Question: "Go on?",
		Options: []string{"yes", "no"}, Default: "no", WaitUntil: time.Now().Add(time.Minute)}, "", store.Actor{Agent: "planner"})
	if err := run(ctx, []string{"chat", "--decision", sess.ID + "/D2", "--decision-answer", "yes", "--started-by", "viewer:agent:tour",
		"--root", root, "--non-streaming", "--db", dbPath}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if d, _ := db.GetDecision(ctx, sess.ID, "D2"); d.AnsweredBy != "agent tour, on the person's behalf (af chat)" {
		t.Fatalf("decision %+v", d)
	}
}

// af board direct records a direction and applies its action; af board
// show lists it.
func TestBoardDirect(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	db, _ := store.Open(dbPath)
	cfg := board.Defaults()
	cfg.Root = root
	sess, _ := board.CreateSession(ctx, db, "a goal", cfg, store.Session{}, store.Actor{})
	db.AddTask(ctx, store.Task{SessionID: sess.ID, Title: "count"}, 10, store.Actor{Agent: "planner"})
	db.Close()
	var out strings.Builder
	if err := run(ctx, []string{"board", "direct", sess.ID, "--text", "focus on api.log", "--action", "replan", "--by", "Andy", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "direction P1 for the session recorded (by Andy)") || !strings.Contains(out.String(), "planner will be woken") {
		t.Fatalf("output:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"board", "direct", sess.ID, "--task", "T1", "--text", "not needed", "--action", "cancel", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "done: task T1 dropped (it was open)") {
		t.Fatalf("output:\n%s", out.String())
	}
	for _, args := range [][]string{
		{"--text", ""},
		{"--text", "x", "--action", "raise"},
		{"--text", "x", "--action", "cancel"},
		{"--text", "x", "--to", "gate"},
	} {
		if err := run(ctx, append([]string{"board", "direct", sess.ID, "--db", dbPath}, args...), io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	out.Reset()
	run(ctx, []string{"board", "show", sess.ID, "--db", dbPath}, &out)
	if !strings.Contains(out.String(), "directions from the person (2)") || !strings.Contains(out.String(), "P2 for task T1, from person (af board direct)") {
		t.Fatalf("show:\n%s", out.String())
	}
}

// Criteria are checked by a reviewer unless someone chose otherwise: af
// board run defaults the review on with criteria, --decider and the brief
// file's review win, and af chat --review on|off fixes it for post_goal.
func TestReviewSetting(t *testing.T) {
	ctx := context.Background()
	posted := 0
	respond := func(role, first string, n int, last string) (string, [][2]string) {
		if role == board.RoleChat {
			if n == 0 {
				posted++
				return "", [][2]string{{"post_goal", `{"goal":"count the errors","success_criteria":["names the count"]}`}}
			}
			return "Posted.", nil
		}
		return simpleTeam(role, first, n, last)
	}
	root, dbPath, _ := boardEnv(t, respond)
	decider := func(id string) string {
		db, _ := store.Open(dbPath)
		defer db.Close()
		sess, _ := db.GetSession(ctx, id)
		cfg, _ := board.ParseConfig(sess.ConfigJSON)
		return cfg.GoalDecider
	}
	brief := filepath.Join(t.TempDir(), "brief.json")
	os.WriteFile(brief, []byte(`{"goal":"g","success_criteria":["x"],"review":false}`), 0o600)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--goal", "g", "--criterion", "names the count"}, board.DeciderReviewer},
		{[]string{"--goal", "g"}, board.DeciderPlanner},
		{[]string{"--goal", "g", "--criterion", "names the count", "--decider", "planner"}, board.DeciderPlanner},
		{[]string{"--brief", brief}, board.DeciderPlanner},
	} {
		var out strings.Builder
		a := append([]string{"board", "run", "--root", root, "--db", dbPath, "--non-streaming", "--workers", "1", "--max-wall-time", "1s"}, c.args...)
		if err := run(ctx, a, &out); err != nil && !strings.Contains(out.String(), "session ") {
			t.Fatal(c.args, err, out.String())
		}
		if got := decider(sessionLine.FindStringSubmatch(out.String())[1]); got != c.want {
			t.Errorf("%v: decider %s, want %s", c.args, got, c.want)
		}
	}
	latest := func() string {
		db, _ := store.Open(dbPath)
		defer db.Close()
		ss, _, _ := db.ListSessions(ctx, 1, 0)
		cfg, _ := board.ParseConfig(ss[0].ConfigJSON)
		return cfg.GoalDecider
	}
	for review, want := range map[string]string{"auto": board.DeciderReviewer, "off": board.DeciderPlanner, "on": board.DeciderReviewer} {
		before := posted
		if err := run(ctx, []string{"chat", "--review", review, "--message", "count them", "--root", root, "--non-streaming", "--db", dbPath}, io.Discard); err != nil {
			t.Fatal(review, err)
		}
		if posted != before+1 || latest() != want {
			t.Errorf("--review %s: decider %s, want %s", review, latest(), want)
		}
	}
	for args, want := range map[string]string{"--review maybe": "auto, on or off", "--review off --decider reviewer": "not both"} {
		a := append([]string{"chat", "--message", "hi", "--root", root, "--db", dbPath}, strings.Fields(args)...)
		if err := run(ctx, a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
}
