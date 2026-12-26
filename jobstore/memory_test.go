package jobstore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// longColumns may hold a whole text; every other column a job can write
// holds a name, an id or a sentence.
var longColumns = map[string]bool{
	"runs.task": true, "runs.final_text": true, "runs.config_json": true,
	"rows.text": true, "rows.block_json": true, "calls.view_json": true, "decisions.text": true,
	"events.data_json": true, "groups.spec_json": true, "group_edits.edit_json": true,
	"sessions.config_json": true, "session_briefs.brief_json": true,
}

// A job cannot store a long text in a field that holds a short one, where
// the server would read it back with hundreds of others.
func TestShortFieldsStayShort(t *testing.T) {
	db, path := world(t)
	ctx := context.Background()
	big := strings.Repeat("x", 2<<20)
	run := jobtest.ConnectQuiet(t, db, jobstore.RunScope("run"))
	runner := jobtest.ConnectQuiet(t, db, jobstore.RunnerScope("runner", "S1").Running())
	fork := jobtest.ConnectQuiet(t, db, jobstore.ForkScope("fork", "R1", ""))
	must(t, run.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{}))
	me := store.Actor{Agent: "planner"}
	// tooLong: refused for its length. cut: stored, clipped, since a run must
	// be able to end whatever went wrong.
	tooLong := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, jobstore.ErrRefused) || !strings.Contains(err.Error(), "bytes, at most") {
			t.Errorf("%s: %v, want a refusal of its length", what, err)
		}
	}
	cut := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v, want it clipped", what, err)
		}
	}
	n := 0
	newRun := func(set func(*store.Run)) error {
		n++
		r := store.Run{ID: fmt.Sprintf("B%d", n), StartedAt: time.Now()}
		set(&r)
		return run.CreateRunWith(ctx, r, store.Provenance{})
	}
	for what, p := range map[string]store.Provenance{
		"a component's version": {Components: []store.Component{{Kind: "tool", Name: "x", Version: big}}},
		"a component's name":    {Components: []store.Component{{Kind: "tool", Name: big}}},
		"a scope's name":        {Scope: []store.ScopeTarget{{Kind: "folder", Name: big}}},
		"a scope's location":    {Scope: []store.ScopeTarget{{Kind: "folder", Name: "x", Location: big}}},
	} {
		tooLong(what, run.CreateRunWith(ctx, store.Run{ID: "P1", StartedAt: time.Now()}, p))
	}
	tooLong("a run's Model", newRun(func(r *store.Run) { r.Model = big }))
	tooLong("a run's Policy", newRun(func(r *store.Run) { r.Policy = big }))
	tooLong("a run's TokenCounter", newRun(func(r *store.Run) { r.TokenCounter = big }))
	tooLong("a run's AxesJSON", newRun(func(r *store.Run) { r.AxesJSON = `{"a":"` + big + `"}` }))
	tooLong("a run's Mode", newRun(func(r *store.Run) { r.Mode = big }))
	tooLong("a run's AgentName", newRun(func(r *store.Run) { r.AgentName = big }))
	tooLong("a run's AgentRole", newRun(func(r *store.Run) { r.AgentRole = big }))
	tooLong("a run's Endpoint", newRun(func(r *store.Run) { r.Endpoint = big }))
	cut("a run's Error", newRun(func(r *store.Run) { r.Error = big }))
	for i, r := range []ledger.Row{{Edit: big}, {ToolName: big}, {CallID: big}, {Origin: big}, {Role: "user", Kind: ledger.Kind(big)}} {
		r.RunID, r.ID, r.Seq = "N1", fmt.Sprintf("r%d", i), i
		tooLong(fmt.Sprintf("row %d", i), run.AppendRows(ctx, r))
	}
	cut("a call's errors", run.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, StopReason: big[:1<<20], Error: big[:1<<20], PolicyError: big[:1<<20]}))
	tooLong("a policy call's model", run.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1, Model: big}))
	tooLong("a policy call's purpose", run.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 2, Purpose: big}))
	cut("a policy call's error", run.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 3, Error: big}))
	cut("a policy's reason", run.RecordDecisions(ctx, "N1", 1, []policy.Decision{{RowID: "r1", Reason: big}}))
	tooLong("a gate's tool", run.RecordGateDecision(ctx, store.GateDecision{RunID: "N1", Tool: big, Verdict: "allow"}))
	tooLong("a gate's class", run.RecordGateDecision(ctx, store.GateDecision{RunID: "N1", Tool: "x", Class: big, Verdict: "allow"}))
	tooLong("a served model", run.SetServedModel(ctx, "N1", []string{big}))
	cut("a run's end", run.FinishRun(ctx, "N1", time.Now(), big[:1<<20], big, ""))
	tooLong("a group's label", fork.CreateGroup(ctx, store.Group{ID: "G9", ParentRunID: "R1", Label: big}))
	tooLong("a task's title", e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: big}, 0, me)))
	tooLong("a task's scope", e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", Scope: big}, 0, me)))
	tooLong("a task's author", e1(runner.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", CreatedBy: big}, 0, me)))
	tooLong("a finding's author", e1(runner.PostFinding(ctx, store.Finding{SessionID: "S1", Text: "x", Author: big}, me)))
	tooLong("a finding's references", e1(runner.PostFinding(ctx, store.Finding{SessionID: "S1", Text: "x", RefsJSON: `["` + big + `"]`}, me)))
	_, _, err := runner.ClaimNextTask(ctx, "S1", big, me)
	tooLong("a worker's name", err)
	tooLong("a question's kind", e1(runner.AskDecision(ctx, store.Decision{SessionID: "S1", Kind: big, Question: "q", Options: []string{"a"}, Default: "a"}, "", me)))
	tooLong("an agent's state", runner.SetAgentCall(ctx, "S1", "planner", "", big))
	tooLong("an outcome", e1(runner.EndSession(ctx, "S1", big, "", me)))

	raw, err := sql.Open("sqlite", path)
	must(t, err)
	defer raw.Close()
	rows, err := raw.Query(`SELECT m.name, c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite%'`)
	must(t, err)
	var cols [][2]string
	for rows.Next() {
		var c [2]string
		must(t, rows.Scan(&c[0], &c[1]))
		cols = append(cols, c)
	}
	rows.Close()
	if len(cols) < 50 {
		t.Fatalf("%d columns", len(cols))
	}
	for _, c := range cols {
		var n int
		must(t, raw.QueryRow(fmt.Sprintf(`SELECT COALESCE(max(length(%q)), 0) FROM %q`, c[1], c[0])).Scan(&n))
		if name := c[0] + "." + c[1]; n > 100<<10 && !longColumns[name] {
			t.Errorf("%s holds a text of %d characters", name, n)
		}
	}
	// The run still ended, with its error clipped.
	r, err := db.GetRun(ctx, "N1")
	must(t, err)
	if r.EndedAt.IsZero() || !strings.HasPrefix(r.Error, "xxx") {
		t.Errorf("a run with a long error did not end: %v", r.EndedAt)
	}
}

// Records already stored with long texts in short fields (before those were
// capped) are counted as they are read, whichever field it is.
func TestEveryFieldReadIsCounted(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	big := strings.Repeat("x", 1<<20)
	must(t, db.CreateRun(ctx, store.Run{ID: "C2", StartedAt: time.Now(), RunLinks: store.RunLinks{ParentRunID: "C1", AgentRole: "chat"}}))
	for i := range 60 {
		must(t, db.AppendRows(ctx, ledger.Row{RunID: "C2", Seq: i, ID: fmt.Sprintf("r%d", i), Kind: "text", Role: "user", Edit: big}))
		_, err := db.AddTask(ctx, store.Task{SessionID: "S1", Title: "x", CreatedBy: big}, 0, store.Actor{})
		must(t, err)
	}
	chat := jobtest.ConnectQuiet(t, db, jobstore.ChatScope("chat", "C2"))
	for what, read := range map[string]func() error{
		"Rows with long edits": func() error { _, err := chat.Rows(ctx, "C2"); return err },
		"tasks by long names":  func() error { _, err := chat.GetBoard(ctx, "S1"); return err },
	} {
		var err error
		grew := peakHeap(func() { err = read() })
		t.Logf("%s, 60 MiB, grew the heap by %d MiB: %.100v", what, grew>>20, err)
		if err == nil || grew > memoryCeiling {
			t.Errorf("%s, 60 MiB, grew the heap by %d MiB (%.80v)", what, grew>>20, err)
		}
	}
}

// Jobs that ask for large answers and do not read them hold at most the
// memory of the few answers that may be in hand at once.
func TestUnreadAnswersDoNotFillMemory(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	must(t, db.CreateRun(ctx, store.Run{ID: "C2", StartedAt: time.Now(), RunLinks: store.RunLinks{AgentRole: "chat"}}))
	for i := range 14 {
		must(t, db.AppendRows(ctx, ledger.Row{RunID: "C2", Seq: i, ID: fmt.Sprintf("r%d", i), Kind: "text", Role: "user", Block: textBlock(strings.Repeat("x", 1<<20))}))
	}
	grew := peakHeap(func() {
		for i := range 8 {
			c, _ := jobtest.Raw(t, db, jobstore.ChatScope(fmt.Sprintf("chat %d", i), "C2"), func(string, ...any) {})
			_, err := c.Write(rawFrame(`{"id":1,"method":"Rows","args":["C2"]}`))
			must(t, err)
		}
		time.Sleep(5 * time.Second)
	})
	t.Logf("8 unread answers of 14 MiB grew the heap by %d MiB", grew>>20)
	if grew > 250<<20 {
		t.Errorf("the heap grew by %d MiB", grew>>20)
	}
	// Another job's large read is served once they have been given up.
	start := time.Now()
	if _, err := jobtest.ConnectQuiet(t, db, jobstore.ChatScope("honest", "C2")).Rows(ctx, "C2"); err != nil {
		t.Errorf("an honest read after them: %v", err)
	}
	t.Logf("an honest read waited %s", time.Since(start))
}
