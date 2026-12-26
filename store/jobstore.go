package store

import (
	"context"
	"time"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/web"
)

// JobStore is the part of the store that a job uses: a run (af run), a
// fork (af fork), a chat turn (af chat) and a board session's runner (af
// board run). It has two implementations:
//
//   - *DB, the database itself: af typed in a shell, af serve, and tests;
//   - *jobstore.Client, for a job af serve started: each call is a request
//     to the server, which checks that it touches only what the job owns
//     and applies it to the database. Such a job never opens the file.
//
// Each method is one operation on the store: a claim, a completion or a
// heartbeat is one call that either happened or did not. There is no
// general query. Whatever only af serve or a command typed by a person
// needs (listing every session, stopping one, changing a draft) is left
// off on purpose and stays on *DB; a method added here also needs an entry
// in package jobstore, which says which jobs may call it and on what.
type JobStore interface {
	Close() error

	// One run's record.
	CreateRunWith(ctx context.Context, r Run, p Provenance) error
	FinishRun(ctx context.Context, id string, ended time.Time, reason, errText, finalText string) error
	AppendRows(ctx context.Context, rows ...ledger.Row) error
	RecordDecisions(ctx context.Context, runID string, step int, ds []policy.Decision) error
	RecordCall(ctx context.Context, c Call) error
	RecordAuxCall(ctx context.Context, a AuxCall) error
	RecordGateDecision(ctx context.Context, d GateDecision) error
	MergeRunConfig(ctx context.Context, runID string, kv map[string]any) error
	SetServedModel(ctx context.Context, runID string, models []string) error

	// Reading a run: a fork's parent, a chat's earlier turns.
	GetRun(ctx context.Context, id string) (Run, error)
	FindRun(ctx context.Context, id string) (Run, error)
	Rows(ctx context.Context, runID string) ([]ledger.Row, error)
	RowsAtStep(ctx context.Context, runID string, step int) ([]ledger.Row, error)
	Calls(ctx context.Context, runID string) ([]Call, error)
	CallAt(ctx context.Context, runID string, step int) (Call, error)
	Decisions(ctx context.Context, runID string, step int) ([]policy.Decision, error)
	RunLineage(ctx context.Context, runID string) ([]Run, error)
	RunEvents(ctx context.Context, runID string, limit int) ([]Event, error)
	ModelCalibrations(ctx context.Context, model, except string, limit int) ([]float64, error)

	// Fork groups.
	CreateGroup(ctx context.Context, g Group) error
	GetGroup(ctx context.Context, id string) (Group, error)
	RecordGroupEdit(ctx context.Context, e GroupEdit) error

	// Reading a session.
	GetSession(ctx context.Context, id string) (Session, error)
	GetBoard(ctx context.Context, sessionID string) (BoardState, error)
	Snapshot(ctx context.Context, sessionID string, taskChars int) (SessionSnapshot, error)
	StopState(ctx context.Context, id string) (StopState, error)
	SessionPark(ctx context.Context, id string) (ParkState, error)
	SessionBrief(ctx context.Context, sessionID string) (BriefRecord, error)
	SessionGoals(ctx context.Context, id string) ([]Goal, error)
	CurrentGoal(ctx context.Context, id string) (Goal, error)
	LatestReport(ctx context.Context, id string, n int) (Report, bool, error)
	SessionSeed(ctx context.Context, id string) (Seed, bool, error)
	SessionTasks(ctx context.Context, sessionID string) ([]Task, error)
	GetTask(ctx context.Context, sessionID, id string) (Task, error)
	CountTasks(ctx context.Context, sessionID string) (TaskCounts, error)
	TaskClaims(ctx context.Context, sessionID, taskID string) (int, error)
	TaskResumes(ctx context.Context, sessionID, taskID string) (int, error)
	GoalCalls(ctx context.Context, sessionID string, n int) (CallUse, error)
	SessionDecisions(ctx context.Context, sessionID string) ([]Decision, error)
	GetDecision(ctx context.Context, sessionID, id string) (Decision, error)
	SessionDirections(ctx context.Context, sessionID string) ([]Direction, error)
	SessionEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]Event, error)
	SessionEventsOfTypes(ctx context.Context, sessionID string, afterSeq int64, limit int, types ...string) ([]Event, error)
	DeletedDraft(ctx context.Context, id, keep string) (bool, string, time.Time, error)

	// What a chat does: prepare drafts, and act on sessions for the person.
	CreateSession(ctx context.Context, sess Session, a Actor, extra ...Event) error
	CreateSeededSession(ctx context.Context, sess Session, source string, goals []SeedGoal, by, personSaid string, a Actor, extra ...Event) (Seed, error)
	AddGoal(ctx context.Context, id, text, by, personSaid string, a Actor) (Goal, error)
	PostDirection(ctx context.Context, d Direction, a Actor) (Direction, error)
	AnswerDecision(ctx context.Context, sessionID, id, answer, note, by string, a Actor) (Decision, error)

	// Starting a session's runner.
	RunDraft(ctx context.Context, id, by string, a Actor) error
	StartNextGoal(ctx context.Context, id, by string, a Actor) (Goal, error)

	// A session's runner. A claim, and the heartbeat (AppendEvent) that
	// keeps the session from counting as stalled, are single operations.
	StartSession(ctx context.Context, id string, data map[string]any, a Actor) error
	ResumeSession(ctx context.Context, id string, staleAfter time.Duration, data map[string]any, a Actor) (ParkState, error)
	FinishSession(ctx context.Context, id, outcome, detail string, a Actor) error
	EndSession(ctx context.Context, id, outcome, detail string, a Actor) (int, error)
	AppendEvent(ctx context.Context, e Event) (int64, error)
	SetAgentCall(ctx context.Context, sessionID, agent, runID, state string) error
	AddTask(ctx context.Context, t Task, maxTasks int, a Actor) (Task, error)
	ClaimNextTask(ctx context.Context, sessionID, worker string, a Actor) (t Task, ok bool, err error)
	CompleteTask(ctx context.Context, sessionID, taskID, worker, status, result string, used []string, a Actor) (Task, error)
	AutoCompleteTask(ctx context.Context, sessionID, taskID, worker, result string, resumed int, a Actor) (Task, error)
	ReleaseTask(ctx context.Context, sessionID, taskID, worker, reason string, a Actor) (Task, error)
	RenewTaskCalls(ctx context.Context, sessionID, taskID string, a Actor) (Task, error)
	SetTaskCallsUsed(ctx context.Context, sessionID, taskID string, used int) error
	DropTask(ctx context.Context, sessionID, taskID, reason string, a Actor) (Task, error)
	InvalidateTask(ctx context.Context, sessionID, taskID, reason, by string, repl *Task, maxTasks int, a Actor) (old, added Task, err error)
	PostFinding(ctx context.Context, f Finding, a Actor) (Finding, error)
	RetractFinding(ctx context.Context, sessionID, findingID, reason string, a Actor) (Finding, error)
	AddReport(ctx context.Context, r Report, a Actor) (Report, error)
	AddAssessment(ctx context.Context, a Assessment) (int64, error)
	AskDecision(ctx context.Context, d Decision, worker string, a Actor) (Decision, error)
	AskSite(ctx context.Context, d Decision, ask SiteAsk, worker string, a Actor) (SiteReply, error)
	StartWebFetch(ctx context.Context, sessionID, taskID, url string, a Actor) (string, error)
	WebFetchResult(ctx context.Context, sessionID, id string) (p web.Page, done bool, err error)
	StartLookup(ctx context.Context, sessionID, taskID string, names, types []string, a Actor) (string, error)
	LookupResult(ctx context.Context, sessionID, id string) (as []web.NameAnswer, done bool, err error)
	StartHostCheck(ctx context.Context, sessionID, taskID string, hosts []string, a Actor) (string, error)
	HostCheckResult(ctx context.Context, sessionID, id string) (hs []web.HostReport, done bool, err error)
	WebAllowance(ctx context.Context, sessionID string) (WebAllowance, error)
	SessionSites(ctx context.Context, sessionID string) (SessionSites, error)
	StartCommand(ctx context.Context, sessionID, taskID, command string, seconds int, a Actor) (string, error)
	CommandResult(ctx context.Context, sessionID, id string) (out CommandOutcome, done bool, err error)
	EndCommands(ctx context.Context, sessionID, taskID string, a Actor) error
	DefaultDecision(ctx context.Context, sessionID, id string, now time.Time, a Actor) (Decision, error)
	CancelDecision(ctx context.Context, sessionID, id, reason string, a Actor) (Decision, error)
	DeliverDirection(ctx context.Context, sessionID, id, to string, a Actor) error
}

var _ JobStore = (*DB)(nil)
