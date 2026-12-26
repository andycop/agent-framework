package jobstore

import (
	"context"
	"time"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// The methods of store.JobStore, each one request. A result the server sent
// with an error (a session's last state, say) is returned with it, as the
// store does.

var _ store.JobStore = (*Client)(nil)

func args(vs ...any) []any { return vs }

func (c *Client) CreateRunWith(ctx context.Context, r store.Run, p store.Provenance) error {
	return c.call(ctx, "CreateRunWith", nil, args(r, p))
}

func (c *Client) FinishRun(ctx context.Context, id string, ended time.Time, reason, errText, finalText string) error {
	return c.call(ctx, "FinishRun", nil, args(id, ended, reason, errText, finalText))
}

func (c *Client) RecordDecisions(ctx context.Context, runID string, step int, ds []policy.Decision) error {
	return c.call(ctx, "RecordDecisions", nil, args(runID, step, ds))
}

func (c *Client) RecordCall(ctx context.Context, m store.Call) error {
	return c.call(ctx, "RecordCall", nil, args(m))
}

func (c *Client) RecordAuxCall(ctx context.Context, a store.AuxCall) error {
	return c.call(ctx, "RecordAuxCall", nil, args(a))
}

func (c *Client) RecordGateDecision(ctx context.Context, d store.GateDecision) error {
	return c.call(ctx, "RecordGateDecision", nil, args(d))
}

func (c *Client) MergeRunConfig(ctx context.Context, runID string, kv map[string]any) error {
	return c.call(ctx, "MergeRunConfig", nil, args(runID, kv))
}

func (c *Client) SetServedModel(ctx context.Context, runID string, models []string) error {
	return c.call(ctx, "SetServedModel", nil, args(runID, models))
}

func (c *Client) GetRun(ctx context.Context, id string) (store.Run, error) {
	var r store.Run
	err := c.call(ctx, "GetRun", args(&r), args(id))
	return r, err
}

func (c *Client) FindRun(ctx context.Context, id string) (store.Run, error) {
	var r store.Run
	err := c.call(ctx, "FindRun", args(&r), args(id))
	return r, err
}

func (c *Client) Rows(ctx context.Context, runID string) ([]ledger.Row, error) {
	var r []ledger.Row
	err := c.call(ctx, "Rows", args(&r), args(runID))
	return r, err
}

func (c *Client) RowsAtStep(ctx context.Context, runID string, step int) ([]ledger.Row, error) {
	var r []ledger.Row
	err := c.call(ctx, "RowsAtStep", args(&r), args(runID, step))
	return r, err
}

func (c *Client) Calls(ctx context.Context, runID string) ([]store.Call, error) {
	var r []store.Call
	err := c.call(ctx, "Calls", args(&r), args(runID))
	return r, err
}

func (c *Client) CallAt(ctx context.Context, runID string, step int) (store.Call, error) {
	var r store.Call
	err := c.call(ctx, "CallAt", args(&r), args(runID, step))
	return r, err
}

func (c *Client) Decisions(ctx context.Context, runID string, step int) ([]policy.Decision, error) {
	var r []policy.Decision
	err := c.call(ctx, "Decisions", args(&r), args(runID, step))
	return r, err
}

func (c *Client) RunLineage(ctx context.Context, runID string) ([]store.Run, error) {
	var r []store.Run
	err := c.call(ctx, "RunLineage", args(&r), args(runID))
	return r, err
}

func (c *Client) RunEvents(ctx context.Context, runID string, limit int) ([]store.Event, error) {
	var r []store.Event
	err := c.call(ctx, "RunEvents", args(&r), args(runID, limit))
	return r, err
}

func (c *Client) ModelCalibrations(ctx context.Context, model, except string, limit int) ([]float64, error) {
	var r []float64
	err := c.call(ctx, "ModelCalibrations", args(&r), args(model, except, limit))
	return r, err
}

func (c *Client) CreateGroup(ctx context.Context, g store.Group) error {
	return c.call(ctx, "CreateGroup", nil, args(g))
}

func (c *Client) GetGroup(ctx context.Context, id string) (store.Group, error) {
	var r store.Group
	err := c.call(ctx, "GetGroup", args(&r), args(id))
	return r, err
}

func (c *Client) RecordGroupEdit(ctx context.Context, e store.GroupEdit) error {
	return c.call(ctx, "RecordGroupEdit", nil, args(e))
}

func (c *Client) GetSession(ctx context.Context, id string) (store.Session, error) {
	var r store.Session
	err := c.call(ctx, "GetSession", args(&r), args(id))
	return r, err
}

func (c *Client) GetBoard(ctx context.Context, sessionID string) (store.BoardState, error) {
	var r store.BoardState
	err := c.call(ctx, "GetBoard", args(&r), args(sessionID))
	return r, err
}

func (c *Client) Snapshot(ctx context.Context, sessionID string, taskChars int) (store.SessionSnapshot, error) {
	var r store.SessionSnapshot
	err := c.call(ctx, "Snapshot", args(&r), args(sessionID, taskChars))
	return r, err
}

func (c *Client) StopState(ctx context.Context, id string) (store.StopState, error) {
	var r store.StopState
	err := c.call(ctx, "StopState", args(&r), args(id))
	return r, err
}

func (c *Client) SessionPark(ctx context.Context, id string) (store.ParkState, error) {
	var r store.ParkState
	err := c.call(ctx, "SessionPark", args(&r), args(id))
	return r, err
}

func (c *Client) SessionBrief(ctx context.Context, sessionID string) (store.BriefRecord, error) {
	var r store.BriefRecord
	err := c.call(ctx, "SessionBrief", args(&r), args(sessionID))
	return r, err
}

func (c *Client) SessionGoals(ctx context.Context, id string) ([]store.Goal, error) {
	var r []store.Goal
	err := c.call(ctx, "SessionGoals", args(&r), args(id))
	return r, err
}

func (c *Client) CurrentGoal(ctx context.Context, id string) (store.Goal, error) {
	var r store.Goal
	err := c.call(ctx, "CurrentGoal", args(&r), args(id))
	return r, err
}

func (c *Client) LatestReport(ctx context.Context, id string, n int) (store.Report, bool, error) {
	var r0 store.Report
	var r1 bool
	err := c.call(ctx, "LatestReport", args(&r0, &r1), args(id, n))
	return r0, r1, err
}

func (c *Client) SessionSeed(ctx context.Context, id string) (store.Seed, bool, error) {
	var r0 store.Seed
	var r1 bool
	err := c.call(ctx, "SessionSeed", args(&r0, &r1), args(id))
	return r0, r1, err
}

func (c *Client) SessionTasks(ctx context.Context, sessionID string) ([]store.Task, error) {
	var r []store.Task
	err := c.call(ctx, "SessionTasks", args(&r), args(sessionID))
	return r, err
}

func (c *Client) GetTask(ctx context.Context, sessionID, id string) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "GetTask", args(&r), args(sessionID, id))
	return r, err
}

func (c *Client) CountTasks(ctx context.Context, sessionID string) (store.TaskCounts, error) {
	var r store.TaskCounts
	err := c.call(ctx, "CountTasks", args(&r), args(sessionID))
	return r, err
}

func (c *Client) TaskClaims(ctx context.Context, sessionID, taskID string) (int, error) {
	var r int
	err := c.call(ctx, "TaskClaims", args(&r), args(sessionID, taskID))
	return r, err
}

func (c *Client) TaskResumes(ctx context.Context, sessionID, taskID string) (int, error) {
	var r int
	err := c.call(ctx, "TaskResumes", args(&r), args(sessionID, taskID))
	return r, err
}

func (c *Client) GoalCalls(ctx context.Context, sessionID string, n int) (store.CallUse, error) {
	var r store.CallUse
	err := c.call(ctx, "GoalCalls", args(&r), args(sessionID, n))
	return r, err
}

func (c *Client) SessionDecisions(ctx context.Context, sessionID string) ([]store.Decision, error) {
	var r []store.Decision
	err := c.call(ctx, "SessionDecisions", args(&r), args(sessionID))
	return r, err
}

func (c *Client) GetDecision(ctx context.Context, sessionID, id string) (store.Decision, error) {
	var r store.Decision
	err := c.call(ctx, "GetDecision", args(&r), args(sessionID, id))
	return r, err
}

func (c *Client) SessionDirections(ctx context.Context, sessionID string) ([]store.Direction, error) {
	var r []store.Direction
	err := c.call(ctx, "SessionDirections", args(&r), args(sessionID))
	return r, err
}

func (c *Client) SessionEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]store.Event, error) {
	var r []store.Event
	err := c.call(ctx, "SessionEvents", args(&r), args(sessionID, afterSeq, limit))
	return r, err
}

func (c *Client) SessionEventsOfTypes(ctx context.Context, sessionID string, afterSeq int64, limit int, types ...string) ([]store.Event, error) {
	var r []store.Event
	err := c.call(ctx, "SessionEventsOfTypes", args(&r), args(sessionID, afterSeq, limit, types))
	return r, err
}

func (c *Client) DeletedDraft(ctx context.Context, id, keep string) (bool, string, time.Time, error) {
	var r0 bool
	var r1 string
	var r2 time.Time
	err := c.call(ctx, "DeletedDraft", args(&r0, &r1, &r2), args(id, keep))
	return r0, r1, r2, err
}

func (c *Client) CreateSession(ctx context.Context, sess store.Session, a store.Actor, extra ...store.Event) error {
	return c.call(ctx, "CreateSession", nil, args(sess, a, extra))
}

func (c *Client) CreateSeededSession(ctx context.Context, sess store.Session, source string, goals []store.SeedGoal, by, personSaid string, a store.Actor, extra ...store.Event) (store.Seed, error) {
	var r store.Seed
	err := c.call(ctx, "CreateSeededSession", args(&r), args(sess, source, goals, by, personSaid, a, extra))
	return r, err
}

func (c *Client) AddGoal(ctx context.Context, id, text, by, personSaid string, a store.Actor) (store.Goal, error) {
	var r store.Goal
	err := c.call(ctx, "AddGoal", args(&r), args(id, text, by, personSaid, a))
	return r, err
}

func (c *Client) PostDirection(ctx context.Context, d store.Direction, a store.Actor) (store.Direction, error) {
	var r store.Direction
	err := c.call(ctx, "PostDirection", args(&r), args(d, a))
	return r, err
}

func (c *Client) AnswerDecision(ctx context.Context, sessionID, id, answer, note, by string, a store.Actor) (store.Decision, error) {
	var r store.Decision
	err := c.call(ctx, "AnswerDecision", args(&r), args(sessionID, id, answer, note, by, a))
	return r, err
}

func (c *Client) RunDraft(ctx context.Context, id, by string, a store.Actor) error {
	return c.call(ctx, "RunDraft", nil, args(id, by, a))
}

func (c *Client) StartNextGoal(ctx context.Context, id, by string, a store.Actor) (store.Goal, error) {
	var r store.Goal
	err := c.call(ctx, "StartNextGoal", args(&r), args(id, by, a))
	return r, err
}

func (c *Client) StartSession(ctx context.Context, id string, data map[string]any, a store.Actor) error {
	return c.call(ctx, "StartSession", nil, args(id, data, a))
}

func (c *Client) ResumeSession(ctx context.Context, id string, staleAfter time.Duration, data map[string]any, a store.Actor) (store.ParkState, error) {
	var r store.ParkState
	err := c.call(ctx, "ResumeSession", args(&r), args(id, staleAfter, data, a))
	return r, err
}

func (c *Client) FinishSession(ctx context.Context, id, outcome, detail string, a store.Actor) error {
	return c.call(ctx, "FinishSession", nil, args(id, outcome, detail, a))
}

func (c *Client) EndSession(ctx context.Context, id, outcome, detail string, a store.Actor) (int, error) {
	var r int
	err := c.call(ctx, "EndSession", args(&r), args(id, outcome, detail, a))
	return r, err
}

func (c *Client) AppendEvent(ctx context.Context, e store.Event) (int64, error) {
	var r int64
	err := c.call(ctx, "AppendEvent", args(&r), args(e))
	return r, err
}

func (c *Client) SetAgentCall(ctx context.Context, sessionID, agent, runID, state string) error {
	return c.call(ctx, "SetAgentCall", nil, args(sessionID, agent, runID, state))
}

func (c *Client) AddTask(ctx context.Context, t store.Task, maxTasks int, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "AddTask", args(&r), args(t, maxTasks, a))
	return r, err
}

func (c *Client) ClaimNextTask(ctx context.Context, sessionID, worker string, a store.Actor) (store.Task, bool, error) {
	var r0 store.Task
	var r1 bool
	err := c.call(ctx, "ClaimNextTask", args(&r0, &r1), args(sessionID, worker, a))
	return r0, r1, err
}

func (c *Client) CompleteTask(ctx context.Context, sessionID, taskID, worker, status, result string, used []string, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "CompleteTask", args(&r), args(sessionID, taskID, worker, status, result, used, a))
	return r, err
}

func (c *Client) AutoCompleteTask(ctx context.Context, sessionID, taskID, worker, result string, resumed int, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "AutoCompleteTask", args(&r), args(sessionID, taskID, worker, result, resumed, a))
	return r, err
}

func (c *Client) ReleaseTask(ctx context.Context, sessionID, taskID, worker, reason string, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "ReleaseTask", args(&r), args(sessionID, taskID, worker, reason, a))
	return r, err
}

func (c *Client) RenewTaskCalls(ctx context.Context, sessionID, taskID string, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "RenewTaskCalls", args(&r), args(sessionID, taskID, a))
	return r, err
}

func (c *Client) SetTaskCallsUsed(ctx context.Context, sessionID, taskID string, used int) error {
	return c.call(ctx, "SetTaskCallsUsed", nil, args(sessionID, taskID, used))
}

func (c *Client) DropTask(ctx context.Context, sessionID, taskID, reason string, a store.Actor) (store.Task, error) {
	var r store.Task
	err := c.call(ctx, "DropTask", args(&r), args(sessionID, taskID, reason, a))
	return r, err
}

func (c *Client) InvalidateTask(ctx context.Context, sessionID, taskID, reason, by string, repl *store.Task, maxTasks int, a store.Actor) (store.Task, store.Task, error) {
	var r0 store.Task
	var r1 store.Task
	err := c.call(ctx, "InvalidateTask", args(&r0, &r1), args(sessionID, taskID, reason, by, repl, maxTasks, a))
	return r0, r1, err
}

func (c *Client) PostFinding(ctx context.Context, f store.Finding, a store.Actor) (store.Finding, error) {
	var r store.Finding
	err := c.call(ctx, "PostFinding", args(&r), args(f, a))
	return r, err
}

func (c *Client) RetractFinding(ctx context.Context, sessionID, findingID, reason string, a store.Actor) (store.Finding, error) {
	var r store.Finding
	err := c.call(ctx, "RetractFinding", args(&r), args(sessionID, findingID, reason, a))
	return r, err
}

func (c *Client) AddReport(ctx context.Context, rep store.Report, a store.Actor) (store.Report, error) {
	var r store.Report
	err := c.call(ctx, "AddReport", args(&r), args(rep, a))
	return r, err
}

func (c *Client) AddAssessment(ctx context.Context, a store.Assessment) (int64, error) {
	var r int64
	err := c.call(ctx, "AddAssessment", args(&r), args(a))
	return r, err
}

func (c *Client) AskDecision(ctx context.Context, d store.Decision, worker string, a store.Actor) (store.Decision, error) {
	var r store.Decision
	err := c.call(ctx, "AskDecision", args(&r), args(d, worker, a))
	return r, err
}

func (c *Client) AskSite(ctx context.Context, d store.Decision, ask store.SiteAsk, worker string, a store.Actor) (store.SiteReply, error) {
	var r store.SiteReply
	err := c.call(ctx, "AskSite", args(&r), args(d, ask, worker, a))
	return r, err
}

func (c *Client) StartWebFetch(ctx context.Context, sessionID, taskID, url string, a store.Actor) (string, error) {
	var r string
	err := c.call(ctx, "StartWebFetch", args(&r), args(sessionID, taskID, url, a))
	return r, err
}

func (c *Client) WebFetchResult(ctx context.Context, sessionID, id string) (web.Page, bool, error) {
	var p web.Page
	var done bool
	err := c.call(ctx, "WebFetchResult", args(&p, &done), args(sessionID, id))
	return p, done, err
}

func (c *Client) StartLookup(ctx context.Context, sessionID, taskID string, names, types []string, a store.Actor) (string, error) {
	var r string
	err := c.call(ctx, "StartLookup", args(&r), args(sessionID, taskID, names, types, a))
	return r, err
}

func (c *Client) LookupResult(ctx context.Context, sessionID, id string) ([]web.NameAnswer, bool, error) {
	var as []web.NameAnswer
	var done bool
	err := c.call(ctx, "LookupResult", args(&as, &done), args(sessionID, id))
	return as, done, err
}

func (c *Client) StartHostCheck(ctx context.Context, sessionID, taskID string, hosts []string, a store.Actor) (string, error) {
	var r string
	err := c.call(ctx, "StartHostCheck", args(&r), args(sessionID, taskID, hosts, a))
	return r, err
}

func (c *Client) HostCheckResult(ctx context.Context, sessionID, id string) ([]web.HostReport, bool, error) {
	var hs []web.HostReport
	var done bool
	err := c.call(ctx, "HostCheckResult", args(&hs, &done), args(sessionID, id))
	return hs, done, err
}

func (c *Client) SessionSites(ctx context.Context, sessionID string) (store.SessionSites, error) {
	var r store.SessionSites
	err := c.call(ctx, "SessionSites", args(&r), args(sessionID))
	return r, err
}

func (c *Client) WebAllowance(ctx context.Context, sessionID string) (store.WebAllowance, error) {
	var r store.WebAllowance
	err := c.call(ctx, "WebAllowance", args(&r), args(sessionID))
	return r, err
}

func (c *Client) StartCommand(ctx context.Context, sessionID, taskID, command string, seconds int, a store.Actor) (string, error) {
	var r string
	err := c.call(ctx, "StartCommand", args(&r), args(sessionID, taskID, command, seconds, a))
	return r, err
}

func (c *Client) CommandResult(ctx context.Context, sessionID, id string) (store.CommandOutcome, bool, error) {
	var out store.CommandOutcome
	var done bool
	err := c.call(ctx, "CommandResult", args(&out, &done), args(sessionID, id))
	return out, done, err
}

func (c *Client) EndCommands(ctx context.Context, sessionID, taskID string, a store.Actor) error {
	return c.call(ctx, "EndCommands", nil, args(sessionID, taskID, a))
}

func (c *Client) DefaultDecision(ctx context.Context, sessionID, id string, now time.Time, a store.Actor) (store.Decision, error) {
	var r store.Decision
	err := c.call(ctx, "DefaultDecision", args(&r), args(sessionID, id, now, a))
	return r, err
}

func (c *Client) CancelDecision(ctx context.Context, sessionID, id, reason string, a store.Actor) (store.Decision, error) {
	var r store.Decision
	err := c.call(ctx, "CancelDecision", args(&r), args(sessionID, id, reason, a))
	return r, err
}

func (c *Client) DeliverDirection(ctx context.Context, sessionID, id, to string, a store.Actor) error {
	return c.call(ctx, "DeliverDirection", nil, args(sessionID, id, to, a))
}
