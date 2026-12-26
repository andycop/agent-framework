package jobstore_test

import (
	"context"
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

// full reports whether err says that the job has written all it may.
func full(err error) bool {
	return errors.Is(err, jobstore.ErrRefused) && strings.Contains(err.Error(), "this job has written")
}

// Every kind of job may write only so much in all, by whatever request, and
// what a runner may still send late is no exception. It can still end its
// session.
func TestEveryJobMayWriteOnlySoMuch(t *testing.T) {
	const most, part = 1 << 20, 100 << 10
	text := strings.Repeat("x", part)
	ctx := context.Background()
	inSession := store.RunLinks{SessionID: "S1", AgentRole: "planner", AgentName: "planner"}
	for name, x := range map[string]struct {
		scope *jobstore.Scope
		links store.RunLinks
	}{
		"run":    {jobstore.RunScope("run"), store.RunLinks{}},
		"fork":   {jobstore.ForkScope("fork", "R1", ""), store.RunLinks{}},
		"chat":   {jobstore.ChatScope("chat", "C1"), store.RunLinks{}},
		"runner": {jobstore.RunnerScope("runner", "S1").Running(), inSession},
		"start":  {jobstore.StartScope("start", "S1").Running(), store.RunLinks{}},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := world(t)
			c := jobtest.ConnectQuiet(t, db, x.scope.Most(most))
			write := func(i int) error {
				return c.AppendRows(ctx, ledger.Row{RunID: "N1", Seq: i, ID: fmt.Sprintf("r%d", i), Kind: "text", Role: "user", Block: textBlock(text)})
			}
			if name == "start" { // its one event, over and over
				write = func(int) error {
					return e1(c.AppendEvent(ctx, store.Event{SessionID: "S1", Type: "runner_launched", DataJSON: `"` + text + `"`}))
				}
			} else {
				must(t, c.CreateRunWith(ctx, store.Run{ID: "N1", RunLinks: x.links}, store.Provenance{}))
			}
			stored, stopped := 0, false
			for i := range 3 * most / part {
				err := write(i)
				if err == nil {
					stored += part
				}
				stopped = full(err)
			}
			if !stopped || stored > most {
				t.Errorf("%d KiB stored of at most %d, and at the end stopped %v", stored>>10, most>>10, stopped)
			}
			late := func(when string) {
				t.Helper()
				one := 1
				for what, err := range map[string]error{
					"rows":            c.AppendRows(ctx, ledger.Row{RunID: "N1", ID: "late"}),
					"decisions":       c.RecordDecisions(ctx, "N1", 1, []policy.Decision{{RowID: "r1"}}),
					"a call":          c.RecordCall(ctx, store.Call{RunID: "N1", Step: 1, InputTokens: &one}),
					"a policy's call": c.RecordAuxCall(ctx, store.AuxCall{RunID: "N1", Seq: 1}),
					"a gate decision": c.RecordGateDecision(ctx, store.GateDecision{RunID: "N1", Tool: "x", Verdict: "allow"}),
					"settings":        c.MergeRunConfig(ctx, "N1", map[string]any{"x": 1}),
					"a served model":  c.SetServedModel(ctx, "N1", []string{"m"}),
					"the run's end":   c.FinishRun(ctx, "N1", time.Now(), "completed", "", ""),
				} {
					if !full(err) {
						t.Errorf("%s, %s: %v", what, when, err)
					}
				}
				if name != "runner" {
					return
				}
				for what, err := range map[string]error{
					"an event":       e1(c.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "N1", Agent: "planner", Type: "run_ended"})),
					"an agent state": c.SetAgentCall(ctx, "S1", "planner", "N1", "waiting"),
					"a task's calls": c.SetTaskCallsUsed(ctx, "S1", "T1", 3),
				} {
					if !full(err) {
						t.Errorf("%s, %s: %v", what, when, err)
					}
				}
			}
			if name != "start" {
				late("while it works")
			}
			if name == "runner" || name == "start" {
				must(t, c.FinishSession(ctx, "S1", "error", "", store.Actor{}))
			}
			if name == "runner" {
				late("after the end")
			}
		})
	}
	if jobstore.JobBytes < 64<<20 || jobstore.JobBytes > 1<<30 {
		t.Errorf("a job may write %d MiB", jobstore.JobBytes>>20)
	}
}

// Records that say nothing count as what the database keeps of them.
func TestEmptyRecordsCountToo(t *testing.T) {
	const most = 1 << 20
	db, _ := world(t)
	ctx := context.Background()
	id := strings.Repeat("n", 200)
	c := jobtest.ConnectQuiet(t, db, jobstore.RunScope("run").Most(most))
	must(t, c.CreateRunWith(ctx, store.Run{ID: id}, store.Provenance{}))
	ds := make([]policy.Decision, 1000)
	for i := range ds {
		ds[i].RowID = fmt.Sprint(i)
	}
	kept := 0
	for step := range 20 {
		if c.RecordDecisions(ctx, id, step+1, ds) == nil {
			kept += len(ds) * (len(id) + 100)
		}
	}
	if kept == 0 || kept > most {
		t.Errorf("%d KiB of empty decisions kept, at most %d", kept>>10, most>>10)
	}
}

// One message gives a session only a few directions, so a chat cannot use up
// what the session takes in its lifetime; other sessions, and the next
// message, have their own.
func TestAChatGivesASessionFewDirections(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	turn := func(id string) (given map[string]int) {
		c := jobtest.ConnectQuiet(t, db, jobstore.ChatScope(id, "C1"))
		must(t, c.CreateRunWith(ctx, store.Run{ID: id, RunLinks: store.RunLinks{ParentRunID: "C1"}}, store.Provenance{}))
		given = map[string]int{}
		// One the store refuses does not count.
		if _, err := c.PostDirection(ctx, store.Direction{SessionID: "S1", Text: "x", Action: "nonsense"}, store.Actor{}); err == nil {
			t.Error("a direction with no such action was given")
		}
		for range store.MaxDirectionsPerSession + 5 {
			for _, s := range []string{"S1", "S2"} {
				_, err := c.PostDirection(ctx, store.Direction{SessionID: s, To: "session", Text: "x"}, store.Actor{})
				if err == nil {
					given[s]++
				} else {
					refused(t, "a direction too many", err)
				}
			}
		}
		return given
	}
	for _, id := range []string{"N1", "N2"} {
		if g := turn(id); g["S1"] != 3 || g["S2"] != 3 {
			t.Errorf("message %s gave %v directions, want 3 each", id, g)
		}
	}
	// The person's own are not held up.
	_, err := db.PostDirection(ctx, store.Direction{SessionID: "S1", Text: "x", By: "person"}, store.Actor{})
	must(t, err)
}

// The job that starts a runner may end its session when it cannot, in its own
// name only.
func TestAStartJobEndsItsSessionInItsOwnName(t *testing.T) {
	db, _ := openDB(t)
	ctx := context.Background()
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g", Draft: true}, store.Actor{}))
	c := jobtest.Connect(t, db, jobstore.StartScope("start", "S1"))
	must(t, c.RunDraft(ctx, "S1", "x", store.Actor{}))
	must(t, c.FinishSession(ctx, "S1", "error", "could not start the runner", store.Actor{Agent: "person"}))
	evs, err := db.SessionEventsOfTypes(ctx, "S1", 0, 0, store.EventSessionEnded, store.EventGoalEnded)
	must(t, err)
	if len(evs) == 0 {
		t.Fatal("no end recorded")
	}
	for _, e := range evs {
		if e.Agent != "af board run" || e.RunID != "" {
			t.Errorf("%s by %q in run %q", e.Type, e.Agent, e.RunID)
		}
	}
}
