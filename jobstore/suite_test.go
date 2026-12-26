package jobstore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// suite drives every method of store.JobStore against one implementation:
// open returns the store a job of a scope would be given. Each result is
// compared with what the database itself says and added to the transcript,
// so the two implementations can be compared line by line.
type suite struct {
	t    *testing.T
	ctx  context.Context
	db   *store.DB
	open func(*jobstore.Scope) store.JobStore
	// stale sets how long a runner must be silent before another takes over,
	// where the server decides it.
	stale  func(time.Duration)
	log    []string
	called map[string]bool
}

// do calls a method by name, as the job, and records its results.
func (s *suite) do(j store.JobStore, method string, args ...any) []any {
	s.t.Helper()
	s.called[method] = true
	return s.record(method, callMethod(s.ctx, j, method, args))
}

// read is do for a method that changes nothing: the job must get exactly
// what the database gives.
func (s *suite) read(j store.JobStore, method string, args ...any) []any {
	s.t.Helper()
	got, want := callMethod(s.ctx, j, method, args), callMethod(s.ctx, s.db, method, args)
	for i := range want {
		ge, _ := got[i].(error)
		we, _ := want[i].(error)
		if ge != nil || we != nil {
			if ge == nil || we == nil || ge.Error() != we.Error() || errors.Is(ge, store.ErrNotFound) != errors.Is(we, store.ErrNotFound) {
				s.t.Errorf("%s error %v, want %v", method, got[i], want[i])
			}
			continue
		}
		if !reflect.DeepEqual(got[i], want[i]) {
			s.t.Errorf("%s result %d\n got %#v\nwant %#v", method, i, got[i], want[i])
		}
	}
	s.called[method] = true
	return s.record(method, got)
}

func (s *suite) record(method string, out []any) []any {
	b := &strings.Builder{}
	fmt.Fprintf(b, "%s:", method)
	for _, o := range out {
		if err, ok := o.(error); ok {
			fmt.Fprintf(b, " error(%v)", err)
			continue
		}
		if rows, ok := o.([]ledger.Row); ok { // may hold input that is not JSON
			fmt.Fprintf(b, " %+v", rows)
			continue
		}
		j, err := json.Marshal(o)
		if err != nil {
			s.t.Fatalf("%s: %v", method, err)
		}
		fmt.Fprintf(b, " %s", j)
	}
	s.log = append(s.log, b.String())
	return out
}

func callMethod(ctx context.Context, j store.JobStore, method string, args []any) []any {
	fn := reflect.ValueOf(j).MethodByName(method)
	in := []reflect.Value{reflect.ValueOf(ctx)}
	for i, a := range args {
		if a == nil {
			in = append(in, reflect.Zero(fn.Type().In(i+1)))
			continue
		}
		in = append(in, reflect.ValueOf(a))
	}
	var out []any
	for _, v := range fn.Call(in) {
		out = append(out, v.Interface())
	}
	return out
}

func (s *suite) ok(out []any) []any {
	s.t.Helper()
	if err, _ := out[len(out)-1].(error); err != nil {
		s.t.Fatalf("%s", s.log[len(s.log)-1])
	}
	return out
}

func (s *suite) fails(out []any, want error) {
	s.t.Helper()
	if err, _ := out[len(out)-1].(error); !errors.Is(err, want) {
		s.t.Errorf("%s: want %v", s.log[len(s.log)-1], want)
	}
}

const startedByViewer = `{"started_by":"viewer"}`

func at(sec int) time.Time { return time.Date(2001, 2, 3, 4, 5, sec, 678901234, time.UTC) }

func ptr[T any](v T) *T { return &v }

// awkward is text a tool can return: markup, a line separator, a NUL and
// bytes that are not UTF-8.
const awkward = "<b>&\u2028\x00 \xff\xfe caf\xc3 \ufffd end"

func (s *suite) runs() {
	j := s.open(jobstore.RunScope("run"))
	run := store.Run{ID: "R1", StartedAt: at(1), Task: "count <all> & " + awkward, Model: "m", Policy: "mask", TokenCounter: "est",
		ConfigJSON: `{"b":1,"a":[1.0,2]}`}
	prov := store.Provenance{Components: []store.Component{{Kind: "tool", Name: "grep", Class: "read", Provenance: "builtin", Version: "1"}},
		Scope: []store.ScopeTarget{{Kind: "folder", Name: "logs", Location: "/x"}}}
	s.ok(s.do(j, "CreateRunWith", run, prov))
	if err, _ := s.do(j, "CreateRunWith", run, prov)[0].(error); err == nil {
		s.t.Error("the same run was created twice")
	}
	rows := []ledger.Row{
		{RunID: "R1", ID: "r0", Seq: 0, Role: llm.RoleUser, Kind: ledger.KindText, Tokens: 3, Block: llm.ContentBlock{Type: llm.BlockText, Text: awkward}, CreatedAt: at(2)},
		{RunID: "R1", ID: "r1", Seq: 1, Msg: 1, Step: 1, Role: llm.RoleAssistant, Kind: ledger.KindToolUse, ToolName: "grep", CallID: "c1", Tokens: 4,
			Block: llm.ContentBlock{Type: llm.BlockToolUse, ID: "c1", Name: "grep", Input: json.RawMessage(`{ "z": 1.50,  "a":"<x>" }`)}, CreatedAt: at(3)},
		{RunID: "R1", ID: "r2", Seq: 2, Msg: 1, Step: 1, Role: llm.RoleAssistant, Kind: ledger.KindToolUse, ToolName: "grep", CallID: "c2", Tokens: 4,
			Block: llm.ContentBlock{Type: llm.BlockToolUse, ID: "c2", Name: "grep", Input: json.RawMessage(`{"cut off`)}, CreatedAt: at(3), Origin: "r9", Edit: ledger.EditNoted},
	}
	s.ok(s.do(j, "AppendRows", rows[0], rows[1], rows[2]))
	s.ok(s.do(j, "AppendRows"))
	s.ok(s.do(j, "RecordCall", store.Call{RunID: "R1", Step: 1, StartedAt: at(4), Latency: 1234567 * time.Nanosecond, InputTokens: ptr(0), OutputTokens: ptr(7),
		EstViewTokens: 10, EstFullTokens: 11, View: []policy.ViewItem{{RowID: "r0", State: ledger.StateMasked, Tokens: 1}}, StopReason: "end_turn",
		EstOverheadTokens: 3, Calibration: ptr(1.0 / 3)}))
	s.ok(s.do(j, "RecordCall", store.Call{RunID: "R1", Step: 2, StartedAt: at(5), Error: awkward}))
	s.ok(s.do(j, "RecordDecisions", "R1", 1, []policy.Decision{{RowID: "r0", State: ledger.StateMasked, Text: "gone " + awkward, Reason: "old"}}))
	s.ok(s.do(j, "RecordAuxCall", store.AuxCall{RunID: "R1", Step: 1, Purpose: "summary", Model: "m", StartedAt: at(6), Latency: time.Second, InputTokens: ptr(5)}))
	s.ok(s.do(j, "RecordGateDecision", store.GateDecision{RunID: "R1", At: at(6), Tool: "grep", Class: "read", Provenance: "builtin", Verdict: "allow", Reason: "r", Target: awkward}))
	s.ok(s.do(j, "MergeRunConfig", "R1", map[string]any{"big": int64(1) << 60, "f": 1.0, "html": "<&>", "bad": "\xff",
		"obj": struct {
			Z int     `json:"z"`
			A float64 `json:"a"`
		}{1, 1e21}, "nil": nil}))
	s.ok(s.do(j, "SetServedModel", "R1", []string{"m-2026", "m-other"}))
	s.ok(s.do(j, "ModelCalibrations", "m", "", 10))
	s.read(j, "ModelCalibrations", "m", "R1", 10)
	s.ok(s.do(j, "FinishRun", "R1", at(9), "completed", "", "7 errors "+awkward))
}

func (s *suite) fork() {
	j := s.open(jobstore.ForkScope("fork", "R1", ""))
	s.ok(s.read(j, "FindRun", "R1"))
	s.fails(s.read(j, "FindRun", "nope"), store.ErrNotFound)
	s.ok(s.read(j, "GetRun", "R1"))
	s.ok(s.read(j, "Rows", "R1"))
	s.ok(s.read(j, "RowsAtStep", "R1", 1))
	s.ok(s.read(j, "Calls", "R1"))
	s.ok(s.read(j, "CallAt", "R1", 1))
	s.ok(s.read(j, "Decisions", "R1", 1))
	s.ok(s.do(j, "CreateGroup", store.Group{ID: "G1", CreatedAt: at(10), Label: "l", ParentRunID: "R1", ForkStep: 1, SpecJSON: `{"a":1}`}))
	s.ok(s.read(j, "GetGroup", "G1"))
	s.fails(s.do(s.open(jobstore.ForkScope("fork", "R1", "G9")), "GetGroup", "G9"), store.ErrNotFound)
	s.ok(s.do(j, "RecordGroupEdit", store.GroupEdit{GroupID: "G1", SHA256: "aa", Name: "n", Note: awkward, JSON: `{"x":1}`}))
	s.ok(s.do(j, "CreateRunWith", store.Run{ID: "R2", StartedAt: at(11), Task: "t", Model: "m", RunLinks: store.RunLinks{ParentRunID: "R1", ForkStep: 1, GroupID: "G1",
		AxesJSON: `{"model":"m"}`, Mode: store.ModeStep}}, store.Provenance{}))
	s.ok(s.read(j, "Rows", "R2"))
}

func (s *suite) chat() (draft string) {
	// What the server records whatever the job says is given here as the
	// server gives it, so that both ways store the same (hostile_test.go has
	// jobs that say otherwise).
	j := s.open(jobstore.ChatScope("chat", "R1").StartedBy("viewer").Drafts(9).Message("what the person said", nil))
	s.ok(s.do(j, "CreateRunWith", store.Run{ID: "C1", StartedAt: at(20), Task: "hello", Model: "m", ConfigJSON: startedByViewer, RunLinks: store.RunLinks{ParentRunID: "R1", AgentRole: "chat", AgentName: "chat"}}, store.Provenance{}))
	s.ok(s.read(j, "RunLineage", "C1"))
	a := store.Actor{RunID: "C1", Agent: "chat"}
	s.ok(s.do(j, "CreateSession", store.Session{ID: "S1", Goal: "count", ConfigJSON: `{"workers":2,"escalation":{"decision_wait":"1ms"},"root":"/c/p","web":{"sites":["example.org"]},"box":{"enabled":true}}`, StartedAt: at(21), StartedBy: "viewer", Draft: true,
		BriefJSON: `{"task":"count"}`, BriefSetBy: store.ChatBy("C1")}, a, store.Event{RunID: "C1", Agent: "chat", Type: "goal_posted", DataJSON: `{"goal":"count"}`}))
	s.ok(s.read(j, "RunEvents", "C1", 0))
	s.ok(s.read(j, "GetSession", "S1"))
	s.fails(s.read(j, "GetSession", "S0"), store.ErrNotFound)
	s.ok(s.read(j, "DeletedDraft", "S1", "goal_posted"))
	s.fails(s.do(j, "AddGoal", "S1", "more", store.ChatBy("C1"), "said", a), store.ErrDraft)
	return "S1"
}

func (s *suite) board(id string) {
	viewer, starter := store.StarterBy("viewer"), store.Actor{Agent: "af board run"}
	d := s.open(jobstore.StartScope("start", id).StartedBy("viewer"))
	s.ok(s.read(d, "GetSession", id))
	s.ok(s.do(d, "RunDraft", id, viewer, store.Actor{Agent: "af board run"}))
	s.ok(s.do(d, "AppendEvent", store.Event{SessionID: id, Agent: "af board run", Type: "runner_launched", DataJSON: `{"pid":1}`}))

	r := s.open(jobstore.RunnerScope("runner", id))
	chat := s.open(jobstore.ChatScope("chat", "").StartedBy("viewer").Message("as I said, go on", func(context.Context, store.JobStore, string) ([]store.SeedGoal, error) {
		return []store.SeedGoal{{N: 1, Text: "count", Outcome: "goal_met", Answer: "7"}}, nil
	}))
	s.ok(s.do(chat, "CreateRunWith", store.Run{ID: "C2", StartedAt: at(29), Model: "m", ConfigJSON: startedByViewer, RunLinks: store.RunLinks{AgentRole: "chat", AgentName: "chat"}}, store.Provenance{}))
	run, agent, by := store.Actor{Agent: "runner"}, store.Actor{RunID: "C2", Agent: "chat"}, store.ChatBy("C2")
	s.ok(s.do(r, "StartSession", id, map[string]any{"pid": 7, "x": "<"}, run))
	s.fails(s.do(r, "StartSession", id, map[string]any{"pid": 7}, run), store.ErrSessionStarted)
	s.ok(s.do(r, "CreateRunWith", store.Run{ID: "P1", StartedAt: at(30), Model: "m", ConfigJSON: startedByViewer, RunLinks: store.RunLinks{SessionID: id, AgentRole: "planner", AgentName: "planner"}}, store.Provenance{}))
	s.ok(s.do(r, "SetAgentCall", id, "planner", "P1", "waiting"))
	s.ok(s.do(r, "AppendEvent", store.Event{SessionID: id, RunID: "P1", Agent: "planner", Type: "run_started", DataJSON: `{"role":"planner"}`}))
	s.ok(s.do(r, "RecordCall", store.Call{RunID: "P1", Step: 1, StartedAt: at(31)}))
	planner := store.Actor{RunID: "P1", Agent: "planner"}
	for i := range 6 {
		s.ok(s.do(r, "AddTask", store.Task{SessionID: id, Title: fmt.Sprintf("task %d", i+1), Detail: awkward, Calls: 5 * i, Scope: "logs/" + awkward[:3]}, 7, planner))
	}
	claim := func(worker string) string {
		out := s.ok(s.do(r, "ClaimNextTask", id, worker, store.Actor{RunID: "W-" + worker, Agent: worker}))
		if !out[1].(bool) {
			s.t.Fatal("nothing to claim")
		}
		return out[0].(store.Task).ID
	}
	t1 := claim("worker-1")
	s.ok(s.do(r, "CompleteTask", id, t1, "worker-1", store.TaskDone, "7", []string{}, store.Actor{Agent: "worker-1"}))
	s.fails(s.do(r, "CompleteTask", id, t1, "worker-1", store.TaskDone, "7", nil, store.Actor{Agent: "worker-1"}), store.ErrTaskState)
	t2 := claim("worker-1")
	s.ok(s.do(r, "AutoCompleteTask", id, t2, "worker-1", "eight", 1, run))
	t3 := claim("worker-1")
	s.ok(s.do(r, "SetTaskCallsUsed", id, t3, 4))
	s.ok(s.do(r, "SetTaskCallsUsed", id, t3, 2)) // late: ignored
	s.fails(s.do(r, "SetTaskCallsUsed", id, "T99", 2), store.ErrNotFound)
	if t := s.ok(s.do(r, "RenewTaskCalls", id, t3, run))[0].(store.Task); t.Calls != 10 || t.CallsAllocated != 14 || t.CallsUsed != 4 || t.CallsLeft() != 10 {
		s.t.Errorf("renewed %+v", t)
	}
	s.fails(s.do(r, "RenewTaskCalls", id, t1, run), store.ErrTaskState)
	s.ok(s.do(r, "ReleaseTask", id, t3, "worker-1", "gave up", run))
	s.ok(s.do(r, "DropTask", id, t3, "not needed", planner))
	t4 := claim("worker-1")
	s.ok(s.do(r, "InvalidateTask", id, t4, "wrong", "planner wake 2", &store.Task{Title: "again"}, 0, planner))
	s.ok(s.do(r, "InvalidateTask", id, t1, "wrong too", "planner", nil, 0, planner))
	s.ok(s.read(r, "TaskClaims", id, t3))
	s.ok(s.read(r, "TaskResumes", id, t3))
	s.fails(s.read(r, "GetTask", id, "T99"), store.ErrNotFound)
	f := s.ok(s.do(r, "PostFinding", store.Finding{SessionID: id, TaskID: t2, Text: awkward + "found", Headline: "found"}, planner))[0].(store.Finding)
	s.ok(s.do(r, "PostFinding", store.Finding{SessionID: id, Text: "kept"}, planner))
	s.ok(s.do(r, "RetractFinding", id, f.ID, "no", planner))
	s.ok(s.do(r, "AddReport", store.Report{SessionID: id, Text: "so far"}, planner))
	s.ok(s.do(r, "AddAssessment", store.Assessment{Subject: store.Subject{Kind: store.SubjectSession, SessionID: id}, AuthorKind: store.AuthorReviewer,
		Author: "reviewer run P1", Label: "met", Body: "evidence"}))

	t5 := claim("worker-2")
	ask := store.Decision{SessionID: id, TaskID: t5, Kind: "worker_question", Question: "which?", Options: []string{"a", "b"}, Default: "a"}
	d1 := s.ok(s.do(r, "AskDecision", ask, "worker-2", store.Actor{Agent: "worker-2"}))[0].(store.Decision)
	s.ok(s.read(chat, "GetDecision", id, d1.ID))
	s.ok(s.do(chat, "AnswerDecision", id, d1.ID, "b", "note", by, agent))
	s.fails(s.do(chat, "AnswerDecision", id, d1.ID, "a", "", by, agent), store.ErrDecisionState)
	ask.TaskID, ask.WaitUntil = "", time.Now().Add(time.Millisecond)
	d2 := s.ok(s.do(r, "AskDecision", ask, "", planner))[0].(store.Decision)
	time.Sleep(5 * time.Millisecond)
	s.ok(s.do(r, "DefaultDecision", id, d2.ID, time.Now(), run))
	d3 := s.ok(s.do(r, "AskDecision", ask, "", planner))[0].(store.Decision)
	s.ok(s.do(r, "CancelDecision", id, d3.ID, "moot", run))
	d4 := s.ok(s.do(r, "AskSite", ask, store.SiteAsk{Site: "docs.test", Why: "read\nthe manual", Evidence: "https://example.org/"}, "", planner))[0].(store.SiteReply).Decision
	s.ok(s.read(r, "SessionSites", id))
	time.Sleep(5 * time.Millisecond)
	s.ok(s.do(r, "DefaultDecision", id, d4.ID, time.Now(), run))
	for i, u := range []string{"https://www.example.org/a?b=<c>", "https://docs.test/"} {
		n := s.ok(s.do(r, "StartWebFetch", id, t2, u, planner))[0].(string)
		for range 200 {
			if u, err := s.db.SessionWeb(s.ctx, id); err != nil || u.Fetched+u.Refused > i {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond) // it is recorded, then given out
		s.ok(s.do(r, "WebFetchResult", id, n))
		s.fails(s.do(r, "WebFetchResult", id, n), store.ErrNotFound)
	}
	seen := func(n int, of func(store.WebUse) int) { // it is recorded, then given out
		for range 200 {
			if u, err := s.db.SessionWeb(s.ctx, id); err != nil || of(u) >= n {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
	}
	n := s.ok(s.do(r, "StartLookup", id, t2, []string{"www.example.org", "docs.test"}, []string{"TXT"}, planner))[0].(string)
	seen(2, func(u store.WebUse) int { return u.Names.Found + u.Names.Refused })
	s.ok(s.do(r, "LookupResult", id, n))
	s.fails(s.do(r, "LookupResult", id, n), store.ErrNotFound)
	n = s.ok(s.do(r, "StartHostCheck", id, t2, []string{"www.example.org", "docs.test"}, planner))[0].(string)
	seen(2, func(u store.WebUse) int { return u.Hosts.Answered + u.Hosts.Refused })
	s.ok(s.do(r, "HostCheckResult", id, n))
	s.fails(s.do(r, "HostCheckResult", id, n), store.ErrNotFound)
	s.ok(s.read(r, "WebAllowance", id))
	for i, sh := range []string{"cat a <b >c", " "} {
		n := s.ok(s.do(r, "StartCommand", id, t2, sh, 5, planner))[0].(string)
		for range 200 {
			if u, err := s.db.SessionCommands(s.ctx, id); err != nil || u.All() > i {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		s.ok(s.do(r, "CommandResult", id, n))
		s.fails(s.do(r, "CommandResult", id, n), store.ErrNotFound)
	}
	s.ok(s.do(r, "EndCommands", id, t2, planner))
	p := s.ok(s.do(chat, "PostDirection", store.Direction{SessionID: id, To: "session", Text: "be quick", By: by}, agent))[0].(store.Direction)
	s.ok(s.do(r, "DeliverDirection", id, p.ID, "planner", run))

	s.ok(s.do(r, "AppendEvent", store.Event{SessionID: id, Agent: "runner", Type: store.EventSessionParked, DataJSON: `{"why":"held"}`}))
	s.ok(s.read(chat, "SessionPark", id))
	s.fails(s.do(r, "ResumeSession", id, time.Hour, map[string]any{"pid": 8}, run), store.ErrNotResumable)
	s.stale(0)
	s.ok(s.do(r, "ResumeSession", id, time.Duration(0), nil, run))

	for _, j := range []store.JobStore{r, chat} {
		s.ok(s.read(j, "GetBoard", id))
		s.ok(s.read(j, "Snapshot", id, 200))
		s.ok(s.read(j, "StopState", id))
		s.ok(s.read(j, "SessionBrief", id))
		s.fails(s.read(chat, "SessionBrief", "S0"), store.ErrNotFound)
		s.ok(s.read(j, "SessionGoals", id))
		s.ok(s.read(j, "CurrentGoal", id))
		s.ok(s.read(j, "LatestReport", id, 1))
		s.ok(s.read(j, "LatestReport", id, 9))
		s.ok(s.read(j, "SessionSeed", id))
		s.ok(s.read(j, "SessionTasks", id))
		s.ok(s.read(j, "GetTask", id, t2))
		s.ok(s.read(j, "CountTasks", id))
		s.ok(s.read(j, "GoalCalls", id, 0))
		if u := s.ok(s.read(j, "GoalCalls", id, 1))[0].(store.CallUse); u != (store.CallUse{Planner: 1}) {
			s.t.Errorf("calls %+v", u)
		}
		s.ok(s.read(j, "SessionDecisions", id))
		s.ok(s.read(j, "SessionDirections", id))
		s.ok(s.read(j, "SessionEvents", id, int64(0), 0))
		s.ok(s.read(j, "SessionEventsOfTypes", id, int64(0), 5, store.EventTaskAdded, store.EventTaskClaimed))
	}
	s.ok(s.do(r, "EndSession", id, "goal_met", "done", run))
	s.fails(s.do(r, "AddTask", store.Task{SessionID: id, Title: "late"}, 0, planner), store.ErrSessionEnded)

	s.ok(s.do(chat, "CreateSeededSession", store.Session{ID: "S2", Goal: "next", ConfigJSON: "{}", StartedAt: at(40), StartedBy: "viewer", CopiedFrom: id, Draft: true}, id,
		[]store.SeedGoal{{N: 1, Text: "count", Outcome: "goal_met", Answer: "7"}}, by, "go on", agent))
	s.ok(s.read(chat, "SessionSeed", "S2"))
	s.fails(s.do(d, "StartNextGoal", id, viewer, starter), store.ErrNoReadyGoal)
	s.ok(s.do(chat, "AddGoal", id, "and then", by, "said", agent))
	s.ok(s.do(d, "StartNextGoal", id, viewer, starter))
	r = s.open(jobstore.RunnerScope("runner of the next goal", id))
	s.ok(s.do(r, "StartSession", id, nil, run))
	s.ok(s.do(r, "FinishSession", id, "error", "gone", run))
}

// site is a fetcher that answers with what it was asked.
// shell is a box that says what it was asked.
type shell struct{ box.Box }

func (shell) Prepare(context.Context, box.Place) error { return nil }

func (shell) Exec(_ context.Context, c box.Command) (box.Result, error) {
	return box.Result{ExitCode: 3, Took: time.Second, Output: awkward[:8] + c.Folder + c.Worker + c.Job + c.Shell + c.Timeout.String(), Bytes: 1 << 40, Cut: 7}, nil
}

func (shell) End(context.Context, string, string, string) error { return nil }

type site struct{}

func (site) Fetch(_ context.Context, r web.Request) (web.Page, error) {
	return web.Page{URL: r.URL, FinalURL: r.URL, Status: 200, Type: "text/html", Bytes: 9, Title: "T", Text: awkward[:8] + strings.Join(r.Sites, ","),
		Links: []web.Link{{Text: "x", URL: "https://example.org/x"}}}, nil
}

func (site) Lookup(_ context.Context, r web.LookupRequest) (out []web.NameAnswer, err error) {
	for _, n := range r.Names {
		out = append(out, web.NameAnswer{Name: n, Records: []web.Record{{Type: r.Types[0], Value: awkward[:8], Private: true}}, NoAnswer: []string{"A"}})
	}
	return out, nil
}

func (site) Check(_ context.Context, r web.CheckRequest) (out []web.HostReport, err error) {
	for _, h := range r.Hosts {
		out = append(out, web.HostReport{Host: h, HTTPS: web.Answer{Status: 200}, Title: awkward[:8], Headers: []web.Header{{Name: "server", Value: "x"}},
			Cert: &web.Cert{Subject: h, NotAfter: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC), Names: []string{h}, NameCount: 1}})
	}
	return out, nil
}

var (
	msRE    = regexp.MustCompile(`,?\\*"ms\\*":\d+`)
	nowRE   = regexp.MustCompile(`20\d\d-\d\d-\d\dT[0-9:.]+Z`)
	endedRE = regexp.MustCompile(`AddTask: refused by the server: session "\w+" has ended: `)
	agoRE   = regexp.MustCompile(`signs of life \S+ ago`)
)

// clean removes the times the store took from the clock, and those the
// server sets where the job gives its own (TestTheServerSetsTheTimes). It
// also leaves out that it was the server, not the store, that said a session
// has ended.
func clean(s string) string {
	return msRE.ReplaceAllString(agoRE.ReplaceAllString(nowRE.ReplaceAllString(endedRE.ReplaceAllString(s, ""), "NOW"), "AGO"), "")
}

// dump is every row of every table a job can write to, byte for byte apart
// from the clock. What the server refused is its own record.
func dump(t *testing.T, path string) []string {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	names, err := raw.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT IN ('refusals', 'sqlite_sequence') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables, out []string
	for names.Next() {
		var n string
		names.Scan(&n)
		tables = append(tables, n)
	}
	names.Close()
	for _, n := range tables {
		rows, err := raw.Query(`SELECT * FROM "` + n + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				t.Fatal(err)
			}
			line := n + ":"
			for i, v := range vals {
				line += fmt.Sprintf(" %s=%T(%q)", cols[i], *v.(*any), fmt.Sprint(*v.(*any)))
			}
			if n == "rows" { // kept exactly, when it was written included
				out = append(out, line)
				continue
			}
			out = append(out, clean(line))
		}
		rows.Close()
	}
	return out
}

func diff(t *testing.T, what string, a, b []string) {
	t.Helper()
	if len(a) != len(b) {
		t.Errorf("%s: %d lines direct, %d over the channel", what, len(a), len(b))
	}
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Errorf("%s line %d:\n direct  %s\n channel %s", what, i, a[i], b[i])
		}
	}
}

// The same work through the database and through the channel: the same
// results, the same errors, and the same rows in every table.
func TestSameStoreEitherWay(t *testing.T) {
	var logs, dumps [2][]string
	for i, name := range []string{"direct", "channel"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "af.db")
			db, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.UseWeb(site{})
			db.UseBox(shell{}, "/c")
			s := &suite{t: t, ctx: context.Background(), db: db, called: map[string]bool{}}
			s.open = func(sc *jobstore.Scope) store.JobStore {
				if i == 0 {
					return db
				}
				return jobtest.Connect(t, db, sc)
			}
			s.stale = func(d time.Duration) {
				if i == 1 {
					jobtest.Server(t, db).SetStaleAfter(d)
				}
			}
			s.runs()
			s.fork()
			s.board(s.chat())
			for m := range reflect.TypeFor[store.JobStore]().Methods() {
				if m.Name != "Close" && !s.called[m.Name] {
					t.Errorf("the suite never calls %s", m.Name)
				}
			}
			for _, l := range s.log {
				logs[i] = append(logs[i], clean(l))
			}
			dumps[i] = dump(t, path)
		})
	}
	diff(t, "results", logs[0], logs[1])
	diff(t, "rows", dumps[0], dumps[1])
	if len(dumps[0]) < 50 {
		t.Errorf("only %d rows compared", len(dumps[0]))
	}
}
