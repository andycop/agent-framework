package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// Blackboard sessions and chat conversations:
//
//	GET  /api/board/sessions                 sessions, newest first
//	GET  /api/board/sessions/{id}            one session: tasks, findings, runs, events
//	GET  /api/board/sessions/{id}/version    a fingerprint that changes with any progress
//	GET  /api/chat/conversations             chat conversations (their latest turns), newest first
//	GET  /api/chat/conversations/{id}       the turns of the conversation ending in run
//	POST /api/chat/send                      write mode: launch af chat for the next turn
//	POST /api/board/sessions/{id}/stop       write mode: run af board stop for a session
//	POST /api/board/sessions/{id}/decisions/{did}/answer
//	                                         write mode: run af board decide (the person's answer)
//	POST /api/board/sessions/{id}/sites/{host}/reopen
//	                                         write mode: run af board reopen-site (the person only)
//	POST /api/board/sessions/{id}/directions write mode: run af board direct (a direction from the person)
//
// Everything returned is model output or task text, shown by the page with
// textContent only.

func init() {
	addRoutes(
		route{"GET /api/board/sessions", (*Server).handleBoardSessions},
		route{"GET /api/board/sessions/{id}", (*Server).handleBoardSession},
		route{"GET /api/board/sessions/{id}/version", (*Server).handleBoardVersion},
		route{"GET /api/board/waiting", (*Server).handleBoardWaiting},
		route{"GET /api/chat/conversations", (*Server).handleChatList},
		route{"GET /api/chat/conversations/{id}", (*Server).handleChatConversation},
	)
	addWriteRoutes(
		route{"POST /api/chat/send", (*Server).handleChatSend},
		route{"POST /api/board/sessions/{id}/stop", (*Server).handleBoardStop},
		route{"POST /api/board/sessions/{id}/decisions/{did}/answer", (*Server).handleDecisionAnswer},
		route{"POST /api/board/sessions/{id}/decisions/{did}/seen", (*Server).handleSiteSeen},
		route{"POST /api/board/sessions/{id}/sites/{host}/reopen", (*Server).handleSiteReopen},
		route{"POST /api/board/sessions/{id}/directions", (*Server).handleDirection},
	)
}

// Caps on what the board endpoints return.
const (
	boardGoalChars    = 64 << 10
	boardDetailChars  = 16 << 10
	boardResultChars  = 64 << 10
	boardFindingChars = 64 << 10
	boardMaxEvents    = 5000
	chatListMax       = 200
	chatTextChars     = 64 << 10
)

type boardSessionJSON struct {
	ID              string          `json:"id"`
	Goal            string          `json:"goal"`
	Started         string          `json:"started"`
	Ended           string          `json:"ended"`
	Outcome         string          `json:"outcome"`
	ParentSessionID string          `json:"parent_session_id"`
	GroupID         string          `json:"group_id"`
	Axes            json.RawMessage `json:"axes"`
	Config          json.RawMessage `json:"config"`
	// State is draft (prepared, not run: Started is when it was
	// prepared), starting (run, no runner yet), running, parked (waiting
	// for the person) or ended (see Outcome). Draft and CopiedFrom (the
	// session it was copied from, "" when none) come from the session.
	State      string `json:"state"`
	Draft      bool   `json:"draft"`
	CopiedFrom string `json:"copied_from"`
	// GoalN is the goal running now, or the last one that ran (0 for a
	// draft); GoalsReady counts the follow-on goals ready to run (state
	// "ready"); Goals are the session's goals in order (followon_api.go).
	GoalN      int               `json:"goal_n"`
	GoalsReady int               `json:"goals_ready"`
	Goals      []sessionGoalJSON `json:"goals"`
	// SeededFrom is where a seeded copy came from (seeded_api.go); null
	// for any other session.
	SeededFrom *seedJSON `json:"seeded_from"`
	// Refusals counts what was refused in this session (refusals.go): for
	// the person only, left out for an agent.
	Refusals *int `json:"refusals,omitempty"`
}

// sessionJSONOf is a session's JSON; its state is draft or ended when the
// session says so, otherwise filled in by the caller (default running).
func sessionJSONOf(s store.Session, goalChars int) boardSessionJSON {
	goal := clipRunes(s.Goal, goalChars)
	return boardSessionJSON{
		ID: s.ID, Goal: goal, Started: timeJSON(s.StartedAt), Ended: timeJSON(s.EndedAt), Outcome: s.Outcome,
		ParentSessionID: s.ParentSessionID, GroupID: s.GroupID, Axes: rawObject(s.AxesJSON), Config: rawObject(s.ConfigJSON),
		State: board.SessionState(s, true, false), Draft: s.Draft, CopiedFrom: s.CopiedFrom,
	}
}

// rawObject passes stored JSON through, or {} if it is not valid JSON.
func rawObject(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

type boardTaskCountsJSON struct {
	Open    int `json:"open"`
	Claimed int `json:"claimed"`
	Done    int `json:"done"`
	Failed  int `json:"failed"`
	Dropped int `json:"dropped"`
	// Waiting: paused on a decision put to the person.
	Waiting int `json:"waiting"`
	// Invalidated: the planner invalidated them (see the task's
	// invalid_reason and replaced_by).
	Invalidated int `json:"invalidated"`
}

func boardCountsJSON(c store.TaskCounts) boardTaskCountsJSON {
	return boardTaskCountsJSON{Open: c.Open, Claimed: c.Claimed, Done: c.Done, Failed: c.Failed, Dropped: c.Dropped, Waiting: c.Waiting,
		Invalidated: c.Invalidated}
}

type sessionListItemJSON struct {
	boardSessionJSON
	Tasks    boardTaskCountsJSON `json:"tasks"`
	Findings int                 `json:"findings"`
	Runs     int                 `json:"runs"`
	// WaitingForYou: decisions of this running session waiting for the
	// person's answer. Parked: the session is parked, waiting for them.
	WaitingForYou int  `json:"waiting_for_you"`
	Parked        bool `json:"parked"`
	// Calls and InputTokens total all its agent runs' model calls, the
	// planner's included, so not a figure to hold against a limit (input
	// tokens as reported). ChatRun is the chat turn that created it, ""
	// when none did.
	Calls       int    `json:"calls"`
	InputTokens int    `json:"input_tokens"`
	ChatRun     string `json:"chat_run"`
	costJSON
}

func (s *Server) handleBoardSessions(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	limit := intParam(r, "limit", listDefault, 1, listMax)
	offset := intParam(r, "offset", 0, 0, 1<<30)
	list, total, err := db.ListSessions(r.Context(), limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := struct {
		Sessions []sessionListItemJSON `json:"sessions"`
		Total    int                   `json:"total"`
	}{Sessions: []sessionListItemJSON{}, Total: total}
	waiting, err := db.WaitingDecisions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	parked, err := db.ParkedSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := make([]string, len(list))
	for i, x := range list {
		ids[i] = x.Session.ID
	}
	used, err := db.SessionsUsage(r.Context(), ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	refused, err := sessionRefusals(r, db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prices := s.pricesFor(r)
	for _, x := range list {
		item := sessionListItemJSON{boardSessionJSON: sessionJSONOf(x.Session, 300), Tasks: boardCountsJSON(x.Tasks), Findings: x.Findings, Runs: x.Runs,
			WaitingForYou: waiting[x.Session.ID], Parked: parked[x.Session.ID].Parked,
			Calls: x.Calls, InputTokens: x.InputTokens, ChatRun: x.ChatRun, costJSON: prices.cost(used[x.Session.ID])}
		item.State = board.SessionState(x.Session, x.Started, item.Parked)
		item.Config = nil // not needed in the list
		item.Refusals = refused(x.Session.ID)
		goals, err := db.SessionGoals(r.Context(), x.Session.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.setGoals(goalsWithAnswers(r.Context(), db, goals), 300, 300)
		item.SeededFrom = seedJSONOf(sessionSeed(r.Context(), db, x.Session.ID), 300)
		out.Sessions = append(out.Sessions, item)
	}
	writeJSON(w, http.StatusOK, out)
}

type boardTaskJSON struct {
	ID        string `json:"id"`
	Parent    string `json:"parent"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Status    string `json:"status"`
	CreatedBy string `json:"created_by"`
	ClaimedBy string `json:"claimed_by"`
	Created   string `json:"created"`
	Claimed   string `json:"claimed"`
	Done      string `json:"done"`
	Result    string `json:"result"`
	// AutoCompleted: the runner recorded the worker's final reply as the
	// result; the worker never called complete_task.
	AutoCompleted bool `json:"auto_completed"`
	// ResumedAfterCutOff: that final reply was cut off by the output token
	// limit and resumed; the result is the joined parts.
	ResumedAfterCutOff bool `json:"resumed_after_cut_off"`
	// Replaces and ReplacedBy link a replacement task and the invalidated
	// task it replaces ("" when none). For status "invalidated",
	// InvalidReason and InvalidBy say why and which planner wake did it;
	// Result then is what the worker had before, not the task's answer.
	Replaces      string `json:"replaces"`
	ReplacedBy    string `json:"replaced_by"`
	InvalidReason string `json:"invalid_reason"`
	InvalidBy     string `json:"invalid_by"`
	// Round is the planner wake that added the task (0: added by a worker,
	// or before rounds were recorded).
	Round int `json:"round"`
	// PersonSaid are the person's notes on their answers to decisions
	// about this task ("The person said: ..."), oldest first: the
	// instructions a retried or resumed task carries to its worker.
	PersonSaid []string `json:"person_said"`
	// Goal is the session goal the task was added under (1 unless the
	// session was given follow-on goals; 0 for a carried task).
	Goal int `json:"goal"`
	// Carried: a finished task carried over into a seeded copy from
	// Origin, the session it was made in ("" for the session's own).
	Carried bool   `json:"carried"`
	Origin  string `json:"origin"`
	// CallsAllocated is the task's share of the work budget (the most model
	// calls its worker may make on it, a retry's fresh share included),
	// CallsUsed what its workers have made. 0 allocated: a task from before
	// shares. Scope is the folder or file it is confined to, inside the
	// session's folder ("" for none).
	CallsAllocated int    `json:"calls_allocated"`
	CallsUsed      int    `json:"calls_used"`
	Scope          string `json:"scope"`
	// Runs are the agent runs that worked on the task, oldest first. They
	// are in the session the task was made in: Origin for a carried task
	// (the runs stay in the source session; one since deleted is simply
	// not found), else this session.
	Runs []string `json:"runs"`
	// Uses are the findings the task builds on, as the planner said when it
	// added it; Used those its worker relied on, as it said when it completed
	// it. null: not said.
	Uses []string `json:"uses"`
	Used []string `json:"used"`
	// Progress counts what was done on it (viewer_api.go); null for a carried
	// task.
	Progress *taskProgressJSON `json:"progress"`
}

// taskGoal is a task's goal in the payload: 0 for a carried task.
func taskGoal(t store.Task) int {
	if t.Carried() {
		return 0
	}
	return max(t.Goal, 1)
}

// boardRoundJSON is one round of the plan: the planner wake that added
// tasks, its note on what the round is to find out, and its tasks.
type boardRoundJSON struct {
	Round int      `json:"round"` // the planner wake
	Note  string   `json:"note"`
	Tasks []string `json:"tasks"`
	// Goal is the session goal the round belongs to (round numbers
	// restart with each follow-on goal).
	Goal int `json:"goal"`
	// N is its place among the goal's rounds: 1, 2, ...
	N int `json:"n"`
}

type boardFindingJSON struct {
	ID     string `json:"id"`
	Task   string `json:"task"`
	Author string `json:"author"`
	// Headline is the fact in one line; "" for one from before headlines.
	Headline string   `json:"headline"`
	Text     string   `json:"text"`
	Created  string   `json:"created"`
	Refs     []string `json:"refs"`
	// Retracted: the planner retracted it (it stays in the record; agents
	// no longer see it). FromInvalidatedTask: its task was invalidated.
	Retracted           bool   `json:"retracted"`
	RetractReason       string `json:"retract_reason"`
	RetractedBy         string `json:"retracted_by"`
	RetractedAt         string `json:"retracted_at"`
	FromInvalidatedTask bool   `json:"from_invalidated_task"`
	// Carried: carried over into a seeded copy from Origin, the session it
	// was made in ("" for the session's own).
	Carried bool   `json:"carried"`
	Origin  string `json:"origin"`
}

// boardSettingsJSON is how a session's board runs: when the planner is
// woken and what each role sees of the board.
type boardSettingsJSON struct {
	WakeRule          string `json:"wake_rule"`
	WakeEvery         int    `json:"wake_every"`
	WakeSettle        string `json:"wake_settle"`
	WorkerVisibility  string `json:"worker_visibility"`
	PlannerVisibility string `json:"planner_visibility"`
	MaxPlannerWakes   int    `json:"max_planner_wakes"`
	// MaxTasksPerWake is the soft cap on tasks one planner wake may add
	// under the round-based rules; Rounds says whether they apply.
	MaxTasksPerWake int  `json:"max_tasks_per_wake"`
	Rounds          bool `json:"rounds"`
	// Unanswered is what happens to a decision nobody answers:
	// default_after (after DecisionWait) or hold (no time limit; the
	// session parks when nothing else can proceed).
	Unanswered   string `json:"unanswered"`
	DecisionWait string `json:"decision_wait"`
}

// boardParkJSON says whether a session is parked waiting for the person.
type boardParkJSON struct {
	Parked bool   `json:"parked"`
	Since  string `json:"since"`
	// RunnerGone: parked, and its runner shows no sign of life (af serve's
	// container restarted, for example). Answers are still recorded; it
	// carries on only when resumed (af board run --resume) or ends when
	// stopped.
	RunnerGone bool `json:"runner_gone"`
	// Waiting are the decisions it was waiting on when it parked.
	Waiting []string `json:"waiting"`
}

type boardEventJSON struct {
	Seq   int64           `json:"seq"`
	At    string          `json:"at"`
	Run   string          `json:"run"`
	Agent string          `json:"agent"`
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data"`
	// Task is the task it is about, or that of the run it came from; ""
	// for none. Summary says what it was in one line, never "".
	Task    string `json:"task"`
	Summary string `json:"summary"`
}

// boardWorkJSON is where the work budget of the current goal stands:
// limits.max_model_calls (Total), the model calls the workers and the
// reviewer may make. Spent are those made, Reserved what is set aside for
// the tasks in flight and not used yet, Free what the planner can still
// give out. PlannerCalls and ClosingCalls are the planner's own, on its
// wakes and in the closing turn: not counted in the budget.
type boardWorkJSON struct {
	Goal         int `json:"goal"`
	Total        int `json:"total"`
	Spent        int `json:"spent"`
	Reserved     int `json:"reserved"`
	Free         int `json:"free"`
	PlannerCalls int `json:"planner_calls"`
	ClosingCalls int `json:"closing_calls"`
}

type boardDetailJSON struct {
	Session boardSessionJSON `json:"session"`
	Started bool             `json:"started_by_runner"`
	Answer  string           `json:"answer"`
	// AnswerUses are the findings it rests on, as the planner said; null when
	// it did not.
	AnswerUses []string `json:"answer_uses"`
	Version    string   `json:"version"`
	Ended      bool     `json:"ended"`
	// Stalled: started, not ended, and no runner heartbeat for a while.
	Stalled  bool                `json:"stalled"`
	Tasks    []boardTaskJSON     `json:"tasks"`
	Counts   boardTaskCountsJSON `json:"counts"`
	Findings []boardFindingJSON  `json:"findings"`
	Runs     []runSummaryJSON    `json:"runs"`
	Events   []boardEventJSON    `json:"events"`
	// EventsTruncated reports that only the last events are included.
	EventsTruncated bool `json:"events_truncated"`
	// Brief is what the session was asked to do (board.Brief): its goal,
	// success criteria, models, tools, scope, guardrails and what comes
	// back to the person. brief.recorded is false for a session from
	// before briefs, which has only its goal.
	Brief json.RawMessage `json:"brief"`
	// Decisions are the questions the team put to the person, oldest first.
	Decisions []boardDecisionJSON `json:"decisions"`
	// CriteriaChecks are the reviewer's verdicts on the success criteria,
	// from its latest run that recorded any (a check, not a score).
	CriteriaChecks []criterionCheckJSON `json:"criteria_checks"`
	// Directions are the person's directions to the session, oldest first.
	Directions []boardDirectionJSON `json:"directions"`
	// Now is what each agent that has run is doing at this moment, from the
	// event log (board.Now): planner first, then workers, then reviewer.
	Now []agentNowJSON `json:"now"`
	// Settings: the wake rule and the board visibility the session runs
	// with (from its configuration; empty when that cannot be read).
	Settings boardSettingsJSON `json:"settings"`
	// WorkBudget is where the current goal's calls went; null when the
	// session's configuration cannot be read.
	WorkBudget *boardWorkJSON `json:"work_budget"`
	// Rounds is the plan as it evolved: each planner wake that added tasks,
	// oldest first.
	Rounds []boardRoundJSON `json:"rounds"`
	// Park: parked waiting for the person, or not. WaitingForYou counts the
	// decisions waiting for the person's answer; LateAnswerable those
	// whose default applied and that can still be answered.
	Park          boardParkJSON `json:"park"`
	WaitingForYou int           `json:"waiting_for_you"`
	// SiteUpdates counts the requests for a website that more tasks have
	// needed since the person answered (new_since_answer of the decision).
	SiteUpdates    int `json:"site_updates"`
	LateAnswerable int `json:"late_answerable"`
	// Web is the websites the team may read and its fetches (web_api.go).
	Web *sessionWebJSON `json:"web"`
	// Commands is what the team may run in the box, and ran (box_api.go).
	Commands *sessionCommandsJSON `json:"commands"`
	// Wakes are the planner's runs, and ReportVersions the versions of its
	// reports, oldest first (viewer_api.go). ProgressCut: there are too many
	// events to count them all, and the oldest are missing from both and from
	// the progress of the tasks.
	Wakes          []wakeJSON          `json:"wakes"`
	ReportVersions []reportVersionJSON `json:"report_versions"`
	ProgressCut    bool                `json:"progress_cut"`
	costJSON
}

// boardDirectionJSON is one direction from the person.
type boardDirectionJSON struct {
	ID     string `json:"id"`  // P1, P2, ...
	For    string `json:"for"` // session, planner or task
	Task   string `json:"task"`
	Text   string `json:"text"`
	Action string `json:"action"` // "", replan, cancel, reopen
	By     string `json:"by"`
	// ByAgent: an in-page agent gave it on the person's behalf.
	ByAgent bool   `json:"by_agent"`
	Result  string `json:"result"` // what the action did
	// Status: posted (not yet seen by an agent) or delivered.
	Status      string `json:"status"`
	State       string `json:"state"` // where it stands, in words
	Created     string `json:"created"`
	DeliveredTo string `json:"delivered_to"`
	Delivered   string `json:"delivered"`
}

func boardDirectionJSONOf(d store.Direction) boardDirectionJSON {
	return boardDirectionJSON{ID: d.ID, For: d.To, Task: d.TaskID, Text: d.Text, Action: d.Action, By: d.By, ByAgent: strings.HasPrefix(d.By, byAgentPrefix), Result: d.Result,
		Status: d.Status, State: board.DirectionState(d), Created: timeJSON(d.CreatedAt), DeliveredTo: d.DeliveredTo, Delivered: timeJSON(d.DeliveredAt)}
}

// agentNowJSON is board.AgentNow with the page's time format.
type agentNowJSON struct {
	Agent      string `json:"agent"`
	Role       string `json:"role"`
	State      string `json:"state"` // working, waiting, idle, finished
	Doing      string `json:"doing"`
	Run        string `json:"run"`
	TaskID     string `json:"task_id"`
	Title      string `json:"title"`
	Since      string `json:"since"`
	LastAction string `json:"last_action"`
	LastAt     string `json:"last_at"`
	Calls      int    `json:"calls"`
	Runs       int    `json:"runs"`
	// InCall: a model call is in flight; Queued: waiting for a call slot
	// (max_concurrent_calls). Stop: what limit or stop ended its last run,
	// in words, "" when none did.
	InCall bool   `json:"in_call"`
	Queued bool   `json:"queued"`
	Stop   string `json:"stop"`
}

// boardDecisionJSON is one decision put to the person.
type boardDecisionJSON struct {
	ID      string   `json:"id"`
	Task    string   `json:"task"`
	Kind    string   `json:"kind"`
	AskedBy string   `json:"asked_by"`
	Run     string   `json:"run"`
	Text    string   `json:"question"`
	Options []string `json:"options"`
	Default string   `json:"default"`
	Context string   `json:"context"`
	Created string   `json:"created"`
	// WaitUntil is when the default applies if nobody answers; "" for a
	// held decision (Held: it waits with no time limit).
	WaitUntil  string `json:"wait_until"`
	Held       bool   `json:"held"`
	Status     string `json:"status"` // pending, answered, defaulted, cancelled
	State      string `json:"state"`  // the status in words
	Answer     string `json:"answer"`
	Note       string `json:"note"`
	AnsweredBy string `json:"answered_by"`
	// AnsweredByAgent: an in-page agent answered on the person's behalf;
	// AnsweredByChat: the chat agent did, on the person's say-so.
	AnsweredByAgent bool   `json:"answered_by_agent"`
	AnsweredByChat  bool   `json:"answered_by_chat"`
	Answered        string `json:"answered"`
	// DefaultedAt is when its default applied (nobody answered in time);
	// Late: it was answered after that. Answerable: the person can still
	// answer it (waiting, or defaulted and not answered since).
	DefaultedAt string `json:"defaulted_at"`
	Late        bool   `json:"late"`
	Answerable  bool   `json:"answerable"`

	// Of a request for a website ("" for any other decision): the site, why
	// it is wanted and what points to it. Reason is the one text a request
	// from before these had in place of the last two.
	Site     string `json:"site"`
	Why      string `json:"why"`
	Evidence string `json:"evidence"`
	Reason   string `json:"reason"`
	// Entries are the further tasks that need the site, and NeededBy the
	// number of tasks that do, the first among them. NewSinceAnswer is how many
	// entries came after the person's answer and have not been seen by them:
	// nobody waits for them (0 while there is no answer).
	Entries        []siteEntryJSON `json:"entries"`
	NeededBy       int             `json:"needed_by"`
	NewSinceAnswer int             `json:"new_since_answer"`
	// Answers are all the answers the person gave, oldest first. Changeable:
	// they can give another one, also after the session has ended.
	Answers    []siteAnswerJSON `json:"answers"`
	Changeable bool             `json:"changeable"`
}

type siteEntryJSON struct {
	Agent    string `json:"agent"`
	Task     string `json:"task"`
	At       string `json:"at"`
	Why      string `json:"why"`
	Evidence string `json:"evidence"`
	New      bool   `json:"new"` // counted in new_since_answer
}

type siteAnswerJSON struct {
	Answer string `json:"answer"`
	By     string `json:"by"`
	Note   string `json:"note"`
	At     string `json:"at"`
}

func boardDecisionJSONOf(d store.Decision) boardDecisionJSON {
	opts := d.Options
	if opts == nil {
		opts = []string{}
	}
	entries, answers := []siteEntryJSON{}, []siteAnswerJSON{}
	for i, n := range d.Needs {
		entries = append(entries, siteEntryJSON{Agent: n.Agent, Task: n.TaskID, At: timeJSON(n.At), Why: n.Why, Evidence: n.Evidence, New: i >= len(d.Needs)-d.NewNeeds()})
	}
	for _, a := range d.Answers {
		answers = append(answers, siteAnswerJSON{Answer: a.Answer, By: a.By, Note: a.Note, At: timeJSON(a.At)})
	}
	return boardDecisionJSON{ID: d.ID, Task: d.TaskID, Kind: d.Kind, AskedBy: d.AskedBy, Run: d.RunID, Text: d.Question, Options: opts,
		Default: d.Default, Context: d.Context, Created: timeJSON(d.CreatedAt), WaitUntil: timeJSON(d.WaitUntil), Status: d.Status,
		State: board.DecisionState(d), Answer: d.Answer, Note: d.Note, AnsweredBy: d.AnsweredBy, Answered: timeJSON(d.AnsweredAt),
		AnsweredByAgent: strings.HasPrefix(d.AnsweredBy, byAgentPrefix), AnsweredByChat: strings.HasPrefix(d.AnsweredBy, "chat agent,"),
		Held: d.Status == store.DecisionPending && d.Held(), DefaultedAt: timeJSON(d.DefaultedAt), Late: d.Late(), Answerable: d.Answerable(),
		Site: d.Site(), Why: d.Why, Evidence: d.Evidence, Reason: d.SiteReason(),
		Entries: entries, NeededBy: len(d.NeededBy()), NewSinceAnswer: d.NewNeeds(), Answers: answers, Changeable: d.Changeable()}
}

// criterionCheckJSON is the reviewer's verdict on one success criterion.
type criterionCheckJSON struct {
	Criterion int    `json:"criterion"` // 1-based, as listed in the brief
	Verdict   string `json:"verdict"`   // met, not met, cannot tell
	Evidence  string `json:"evidence"`
	Author    string `json:"author"`
	At        string `json:"at"`
}

var criterionLabel = regexp.MustCompile(`^criterion ([0-9]{1,2}): (met|not met|cannot tell)$`)

// criteriaChecks reads the reviewer's per-criterion verdicts on a session
// from its assessments, keeping only the latest reviewer run's.
func criteriaChecks(ctx context.Context, db *store.DB, id string) []criterionCheckJSON {
	out := []criterionCheckJSON{}
	as, err := db.Assessments(ctx, store.AssessmentQuery{SessionID: id})
	if err != nil {
		return out
	}
	latest := ""
	for _, a := range as {
		if a.AuthorKind == store.AuthorReviewer && criterionLabel.MatchString(a.Label) {
			latest = a.Author
		}
	}
	for _, a := range as {
		m := criterionLabel.FindStringSubmatch(a.Label)
		if a.AuthorKind != store.AuthorReviewer || m == nil || a.Author != latest {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		out = append(out, criterionCheckJSON{Criterion: n, Verdict: m[2], Evidence: clipRunes(a.Body, 2000), Author: a.Author, At: timeJSON(a.CreatedAt)})
	}
	return out
}

// What the server reads of a session's events for one page: the newest, and
// no more of them than this. Heartbeats only say the runner is alive; they
// are left out.
const (
	maxPageEvents     = 10_000
	maxPageEventBytes = 8 << 20
)

// sessionEvents reads a session's events of some types within those bounds.
func sessionEvents(ctx context.Context, db *store.DB, id string, types ...string) ([]store.Event, error) {
	evs, _, err := db.NewestEvents(ctx, id, store.EventQuery{Events: maxPageEvents, Bytes: maxPageEventBytes, Types: types})
	return evs, err
}

// maxTurnSessions is how many sessions one chat turn is shown to have made.
const maxTurnSessions = 100

// conversation is the chat turns up to a run, with their texts clipped to
// chars characters.
func conversation(ctx context.Context, db *store.DB, run string, chars int) ([]store.Run, error) {
	turns, err := db.Lineage(ctx, run, chars)
	return slices.DeleteFunc(turns, func(r store.Run) bool { return r.AgentRole != board.RoleChat }), err
}

func (s *Server) handleBoardSession(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	version, ended, err := db.SessionVersion(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	b, err := db.GetBoard(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := boardDetailJSON{Session: sessionJSONOf(b.Session, boardGoalChars), Version: version, Ended: ended,
		Tasks: []boardTaskJSON{}, Findings: []boardFindingJSON{}, Runs: []runSummaryJSON{}, Events: []boardEventJSON{}}
	refused, err := sessionRefusals(r, db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.Session.Refusals = refused(id)
	if out.Web, err = sessionWeb(ctx, db, id, maxPageFetches); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if out.Commands, err = sessionCommands(ctx, db, id, maxCommandsListed); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.SiteUpdates = len(store.SiteUpdatesOf(b.Decisions))
	var c store.TaskCounts
	byTask := map[string][]store.Decision{}
	for _, d := range b.Decisions {
		if d.TaskID != "" {
			byTask[d.TaskID] = append(byTask[d.TaskID], d)
		}
		for _, n := range d.Needs {
			if n.TaskID != "" {
				byTask[n.TaskID] = append(byTask[n.TaskID], d)
			}
		}
	}
	taskRuns, err := taskRunIDs(ctx, db, id, b.Tasks)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	activity, progressCut, err := db.ActivityEvents(ctx, id, activityEvents...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.ProgressCut = progressCut
	progress := taskProgress(b, activity, out.Web)
	for _, t := range b.Tasks {
		said := board.PersonSaid(byTask[t.ID])
		if said == nil {
			said = []string{}
		}
		out.Tasks = append(out.Tasks, boardTaskJSON{
			ID: t.ID, Parent: t.ParentTaskID, Title: clipRunes(t.Title, 1000), Detail: clipRunes(t.Detail, boardDetailChars),
			Status: t.Status, CreatedBy: t.CreatedBy, ClaimedBy: t.ClaimedBy, Created: timeJSON(t.CreatedAt),
			Claimed: timeJSON(t.ClaimedAt), Done: timeJSON(t.DoneAt), Result: clipRunes(t.Result, boardResultChars),
			AutoCompleted: t.AutoCompleted, ResumedAfterCutOff: t.ResumedAfterCutOff,
			Replaces: t.Replaces, ReplacedBy: t.ReplacedBy, InvalidReason: clipRunes(t.InvalidReason, boardDetailChars), InvalidBy: t.InvalidBy,
			Round: t.Round, PersonSaid: said, Goal: taskGoal(t), Carried: t.Carried(), Origin: t.Origin,
			CallsAllocated: t.CallsAllocated, CallsUsed: t.CallsUsed, Scope: t.Scope,
			Runs: append([]string{}, taskRuns[runKey{cmp.Or(t.Origin, id), t.ID}]...),
			Uses: t.Uses, Used: t.Used, Progress: progress[t.ID],
		})
		switch t.Status {
		case store.TaskOpen:
			c.Open++
		case store.TaskClaimed:
			c.Claimed++
		case store.TaskDone:
			c.Done++
		case store.TaskFailed:
			c.Failed++
		case store.TaskDropped:
			c.Dropped++
		case store.TaskWaiting:
			c.Waiting++
		case store.TaskInvalidated:
			c.Invalidated++
		}
	}
	out.Counts = boardCountsJSON(c)
	if cfg, err := board.ParseConfig(b.Session.ConfigJSON); err == nil {
		out.Settings = boardSettingsJSON{WakeRule: cfg.WakeRule, WakeEvery: cfg.WakeEvery, WakeSettle: time.Duration(cfg.WakeSettle).String(),
			WorkerVisibility: cfg.WorkerVisibility, PlannerVisibility: cfg.PlannerVisibility, MaxPlannerWakes: cfg.Limits.MaxPlannerWakes,
			MaxTasksPerWake: cfg.Limits.MaxTasksPerWake, Rounds: cfg.Rounds(), Unanswered: cfg.Escalation.Unanswered,
			DecisionWait: time.Duration(cfg.Escalation.DecisionWait).String()}
	}
	if wb, ok, err := board.SessionWork(ctx, db, b.Session, b.Tasks); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	} else if ok {
		out.WorkBudget = &boardWorkJSON{Goal: wb.Goal, Total: wb.Total, Spent: wb.Spent, Reserved: wb.Reserved, Free: wb.Free(),
			PlannerCalls: wb.Planner, ClosingCalls: wb.Closing}
	}
	goals, err := db.SessionGoals(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.Rounds = []boardRoundJSON{}
	var rounds []board.GoalRounds
	if notes, err := db.SessionEventsOfTypes(ctx, id, 0, 500, board.EventRoundNoted); err == nil {
		rounds = board.RoundsByGoal(b.Tasks, notes, goals)
		for _, gr := range rounds {
			for i, r := range gr.Rounds {
				ids := []string{}
				for _, t := range r.Tasks {
					ids = append(ids, t.ID)
				}
				out.Rounds = append(out.Rounds, boardRoundJSON{Round: r.Wake, Note: clipRunes(r.Note, 1000), Tasks: ids, Goal: gr.Goal, N: i + 1})
			}
		}
	}
	invalid := map[string]bool{}
	for _, t := range b.Tasks {
		if t.Status == store.TaskInvalidated {
			invalid[t.ID] = true
		}
	}
	out.Decisions = []boardDecisionJSON{}
	for _, d := range b.Decisions {
		out.Decisions = append(out.Decisions, boardDecisionJSONOf(d))
		switch {
		case ended:
		case d.Status == store.DecisionPending:
			out.WaitingForYou++
		case d.Status == store.DecisionDefaulted:
			out.LateAnswerable++
		}
	}
	out.CriteriaChecks = criteriaChecks(ctx, db, id)
	out.Directions = []boardDirectionJSON{}
	for _, d := range b.Directions {
		out.Directions = append(out.Directions, boardDirectionJSONOf(d))
	}
	out.Brief = json.RawMessage("{}")
	if br, err := board.LoadBrief(ctx, db, b.Session); err == nil {
		br.Goal = clipRunes(br.Goal, boardGoalChars)
		out.Brief = rawObject(br.JSON())
	}
	for _, f := range b.Findings {
		var refs []string
		if json.Unmarshal([]byte(f.RefsJSON), &refs) != nil || refs == nil {
			refs = []string{}
		}
		out.Findings = append(out.Findings, boardFindingJSON{ID: f.ID, Task: f.TaskID, Author: f.Author, Headline: f.Headline,
			Text: clipRunes(f.Text, boardFindingChars), Created: timeJSON(f.CreatedAt), Refs: refs,
			Retracted: f.Retracted(), RetractReason: clipRunes(f.RetractReason, boardDetailChars), RetractedBy: f.RetractedBy,
			RetractedAt: timeJSON(f.RetractedAt), FromInvalidatedTask: invalid[f.TaskID], Carried: f.Carried(), Origin: f.Origin})
	}
	runs, err := db.SessionRuns(ctx, id, 2000)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	calls := map[string]int{}
	for _, x := range runs {
		out.Runs = append(out.Runs, summaryJSON(x))
		calls[x.ID] = x.Calls
	}
	out.Wakes = wakesJSON(board.WakesOf(activity, rounds, progressCut), b.Session, calls)
	if out.ReportVersions, err = reportVersions(ctx, db, id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	used, err := db.SessionsUsage(ctx, []string{id})
	prices := s.pricesFor(r)
	if err == nil {
		err = setCosts(ctx, db, prices, out.Runs)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.costJSON = prices.cost(used[id])
	evs, cut, err := db.NewestEvents(ctx, id, store.EventQuery{Events: maxPageEvents, Bytes: maxPageEventBytes, Not: store.EventRunnerHeartbeat})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stop, stopErr := db.StopState(ctx, id)
	// Started: a runner took on the current goal (a follow-on goal just
	// run waits for its own).
	out.Started = stopErr == nil && stop.Started
	out.Answer = board.FinalAnswer(evs, b.Session.Outcome)
	out.Now = []agentNowJSON{}
	now := board.Now(evs, b.Tasks, calls, ended)
	if cs, err := db.AgentCalls(ctx, id); err == nil {
		board.SetCalls(now, cs)
	}
	for _, a := range now {
		out.Now = append(out.Now, agentNowJSON{Agent: a.Agent, Role: a.Role, State: a.State, Doing: a.Doing, Run: a.Run, TaskID: a.TaskID,
			Title: clipRunes(a.Title, 300), Since: timeJSON(a.Since), LastAction: a.LastAction, LastAt: timeJSON(a.LastAt), Calls: a.Calls, Runs: a.Runs,
			InCall: a.InCall, Queued: a.Queued, Stop: a.Stop})
	}
	if stopErr == nil {
		out.Stalled = board.Stalled(stop, time.Now(), 0)
	}
	out.Park = boardParkJSON{Waiting: []string{}}
	if p, err := db.SessionPark(ctx, id); err == nil && p.Parked && !ended {
		out.Park.Parked, out.Park.Since, out.Park.RunnerGone = true, timeJSON(p.Since), out.Stalled
		var ps struct {
			Waiting []string `json:"waiting"`
		}
		if store.ParkData(p, &ps) == nil && ps.Waiting != nil {
			out.Park.Waiting = ps.Waiting
		}
	}
	out.Session.State = board.SessionState(b.Session, out.Started, out.Park.Parked)
	if goals = board.WithGoalAnswers(goals, evs); cut {
		goals = goalsWithAnswers(ctx, db, goals)
	}
	out.Session.setGoals(goals, boardGoalChars, 0)
	for _, g := range goals {
		if out.Answer != "" && g.Started() {
			out.AnswerUses = g.AnswerUses // of the latest
		}
	}
	out.Session.SeededFrom = seedJSONOf(sessionSeed(ctx, db, id), 0)
	out.EventsTruncated = cut
	if len(evs) > boardMaxEvents {
		evs, out.EventsTruncated = evs[len(evs)-boardMaxEvents:], true
	}
	out.Events = eventsJSON(evs, board.NewEventLines(b, runTasks(id, taskRuns)), prices.quiet)
	writeJSON(w, http.StatusOK, out)
}

// boardWaitingJSON is what waits for the person across running sessions.
type boardWaitingJSON struct {
	// Total is the number of decisions waiting for the person's answer in
	// all running sessions.
	Total    int                       `json:"total"`
	Sessions []boardWaitingSessionJSON `json:"sessions"`
	// BudgetRequests are the starts refused for want of money that wait for
	// the person's answer (budget.go), not counted in Total.
	BudgetRequests []budgetRequest `json:"budget_requests"`
	// Updated are the sessions, ended ones included, with requests for a
	// website that more tasks have needed since the person answered. Nobody
	// waits there, and it is not in Total.
	Updated []boardUpdatedJSON `json:"updated"`
}

type boardUpdatedJSON struct {
	ID       string             `json:"id"`
	Goal     string             `json:"goal"`
	Requests []store.SiteUpdate `json:"requests"`
}

type boardWaitingSessionJSON struct {
	ID      string `json:"id"`
	Goal    string `json:"goal"`
	Waiting int    `json:"waiting"`
	Parked  bool   `json:"parked"`
	// RunnerGone: parked with no runner alive (see boardParkJSON).
	RunnerGone bool `json:"runner_gone"`
}

// handleBoardWaiting returns how many decisions wait for the person, per
// running session (sessions with none and not parked are left out), most
// waiting first.
func (s *Server) handleBoardWaiting(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	ctx := r.Context()
	waiting, err := db.WaitingDecisions(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	parked, err := db.ParkedSessions(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := map[string]bool{}
	for id := range waiting {
		ids[id] = true
	}
	for id := range parked {
		ids[id] = true
	}
	updates, err := db.SiteUpdates(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := boardWaitingJSON{Sessions: []boardWaitingSessionJSON{}, BudgetRequests: s.pendingBudget(ctx), Updated: []boardUpdatedJSON{}}
	for _, id := range slices.Backward(slices.Sorted(maps.Keys(updates))) {
		if sess, err := db.GetSession(ctx, id); err == nil {
			out.Updated = append(out.Updated, boardUpdatedJSON{ID: id, Goal: clipRunes(sess.Goal, 300), Requests: updates[id]})
		}
	}
	for id := range ids {
		sess, err := db.GetSession(ctx, id)
		if err != nil {
			continue
		}
		item := boardWaitingSessionJSON{ID: id, Goal: clipRunes(sess.Goal, 300), Waiting: waiting[id], Parked: parked[id].Parked}
		if item.Parked {
			if st, err := db.StopState(ctx, id); err == nil {
				item.RunnerGone = board.Stalled(st, time.Now(), 0)
			}
		}
		out.Total += item.Waiting
		out.Sessions = append(out.Sessions, item)
	}
	sort.Slice(out.Sessions, func(i, j int) bool {
		a, b := out.Sessions[i], out.Sessions[j]
		if a.Waiting != b.Waiting {
			return a.Waiting > b.Waiting
		}
		return a.ID > b.ID
	})
	writeFor(w, r, http.StatusOK, out)
}

func (s *Server) handleBoardVersion(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	v, ended, err := db.SessionVersion(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": v, "ended": ended})
}

type chatListItemJSON struct {
	Run          string `json:"run"` // the latest turn: continue from it
	Turns        int    `json:"turns"`
	FirstMessage string `json:"first_message"`
	LastMessage  string `json:"last_message"`
	Started      string `json:"started"`
	Updated      string `json:"updated"`
	Ended        string `json:"ended"`
	Reason       string `json:"reason"`
}

// handleChatList lists conversations by their latest turn (a chat run no
// other chat run continues), newest first.
func (s *Server) handleChatList(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	ctx := r.Context()
	limit := intParam(r, "limit", 50, 1, chatListMax)
	chats, err := db.RunsByRole(ctx, board.RoleChat, 2000, 300)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	continued := map[string]bool{}
	for _, c := range chats {
		if c.ParentRunID != "" {
			continued[c.ParentRunID] = true
		}
	}
	out := struct {
		Conversations []chatListItemJSON `json:"conversations"`
	}{Conversations: []chatListItemJSON{}}
	for _, c := range chats { // newest first
		if continued[c.ID] {
			continue
		}
		if len(out.Conversations) >= limit {
			break
		}
		turns, err := conversation(ctx, db, c.ID, 300)
		if err != nil || len(turns) == 0 {
			continue
		}
		first := turns[0]
		out.Conversations = append(out.Conversations, chatListItemJSON{
			Run: c.ID, Turns: len(turns), FirstMessage: clipRunes(first.Task, 300), LastMessage: c.Task,
			Started: timeJSON(first.StartedAt), Updated: timeJSON(c.StartedAt), Ended: timeJSON(c.EndedAt), Reason: c.TerminalReason,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type chatSessionRefJSON struct {
	ID      string `json:"id"`
	Goal    string `json:"goal"`
	Outcome string `json:"outcome"`
	Ended   string `json:"ended"`
	// SuccessCriteria are the session brief's, shown with the goal.
	SuccessCriteria []string `json:"success_criteria"`
	// Review: a reviewer checks the criteria (goal_decider reviewer).
	Review bool `json:"review"`
	// Pending are the decisions waiting for the person's answer.
	Pending []boardDecisionJSON `json:"pending"`
	// State is the session's state (see boardSessionJSON), or "deleted"
	// for a draft the person deleted (DeletedBy says who).
	State      string `json:"state"`
	Draft      bool   `json:"draft"`
	CopiedFrom string `json:"copied_from"`
	// SeededFrom is the source session of a seeded copy, "" otherwise.
	SeededFrom string `json:"seeded_from"`
	DeletedBy  string `json:"deleted_by,omitempty"`
}

type chatTurnJSON struct {
	Run      string               `json:"run"`
	Message  string               `json:"message"`
	Reply    string               `json:"reply"`
	Started  string               `json:"started"`
	Ended    string               `json:"ended"`
	Reason   string               `json:"reason"`
	Error    string               `json:"error"`
	Sessions []chatSessionRefJSON `json:"sessions"`
}

type chatConversationJSON struct {
	Turns []chatTurnJSON `json:"turns"`
	// Next lists chat runs that continue the last turn shown (when it is
	// not the latest turn of its conversation).
	Next []string `json:"next"`
}

func (s *Server) handleChatConversation(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	last, err := db.FindRun(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no run "+id)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if last.AgentRole != board.RoleChat {
		writeError(w, http.StatusBadRequest, "run "+id+" is not a chat run")
		return
	}
	turns, err := conversation(ctx, db, id, chatTextChars)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := chatConversationJSON{Turns: []chatTurnJSON{}, Next: []string{}}
	for _, t := range turns {
		turn := chatTurnJSON{Run: t.ID, Message: clipRunes(t.Task, chatTextChars), Reply: clipRunes(t.FinalText, chatTextChars),
			Started: timeJSON(t.StartedAt), Ended: timeJSON(t.EndedAt), Reason: t.TerminalReason, Error: clipRunes(t.Error, 4000),
			Sessions: []chatSessionRefJSON{}}
		ids, err := db.EventSessions(ctx, t.ID, board.EventGoalPosted, maxTurnSessions)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, sid := range ids {
			ref := chatSessionRefJSON{ID: sid, SuccessCriteria: []string{}, Pending: []boardDecisionJSON{}}
			if deleted, by, _, err := db.DeletedDraft(ctx, sid, board.EventGoalPosted); err == nil && deleted {
				ref.State, ref.DeletedBy = board.StateDeleted, by
				turn.Sessions = append(turn.Sessions, ref)
				continue
			}
			if sess, err := db.GetSession(ctx, sid); err == nil {
				ref.Goal, ref.Outcome, ref.Ended = clipRunes(sess.Goal, 300), sess.Outcome, timeJSON(sess.EndedAt)
				ref.State, ref.Draft, ref.CopiedFrom, ref.SeededFrom = board.SessionState(sess, true, false), sess.Draft, sess.CopiedFrom, sess.SeededFrom
				if st, err := board.StateOf(ctx, db, sess); err == nil {
					ref.State = st
				}
				if br, err := board.LoadBrief(ctx, db, sess); err == nil && br.SuccessCriteria != nil {
					ref.SuccessCriteria, ref.Review = br.SuccessCriteria, br.Review
				}
			}
			if ds, err := db.SessionDecisions(ctx, sid); err == nil {
				for _, d := range ds {
					if d.Status == store.DecisionPending {
						ref.Pending = append(ref.Pending, boardDecisionJSONOf(d))
					}
				}
			}
			turn.Sessions = append(turn.Sessions, ref)
		}
		out.Turns = append(out.Turns, turn)
	}
	kids, err := db.RunChildren(ctx, id, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, k := range kids {
		if k.AgentRole == board.RoleChat {
			out.Next = append(out.Next, k.ID)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// boardChatRequest is the POST /api/chat/send body. Continue names the chat run
// to continue; without it a new conversation starts, and Root is required.
// Workers and Decomposition, when set, apply to goals this turn posts.
type boardChatRequest struct {
	Continue      string `json:"continue"`
	Message       string `json:"message"`
	Root          string `json:"root"`
	Workers       int    `json:"workers"`
	Decomposition string `json:"decomposition"`
	// WakeRule and WorkerVisibility, when set, apply to goals this turn
	// posts: when the planner is woken (on_completion by default) and what a
	// worker sees of the board (all by default).
	WakeRule         string `json:"wake_rule"`
	WorkerVisibility string `json:"worker_visibility"`
	// Endpoint names the endpoint (endpoints.go) the chat agent and the
	// board sessions it starts all call; empty means the one an earlier turn
	// used when continuing, else the default. ChatModel is the chat agent's
	// model, and the role models' default; the role models are the board
	// roles' models, all on the same endpoint. Empty means the default.
	Endpoint      string `json:"endpoint"`
	ChatModel     string `json:"chat_model"`
	PlannerModel  string `json:"planner_model"`
	WorkerModel   string `json:"worker_model"`
	ReviewerModel string `json:"reviewer_model"`
	// The brief of goals this turn posts, beyond the goal itself: success
	// criteria (one plain statement each), what comes back to the person
	// (escalation kinds, added to the defaults), and how long a question
	// waits for the person, in minutes. The chat agent can tighten these
	// further, never loosen them.
	SuccessCriteria     []string `json:"success_criteria"`
	Escalate            []string `json:"escalate"`
	DecisionWaitMinutes int      `json:"decision_wait_minutes"`
	// Unanswered is what happens to a question nobody answers: hold (it
	// waits for the person with no time limit; the chat's default) or
	// default_after (its default applies after the waiting time).
	Unanswered string `json:"unanswered"`
	// Review says whether a reviewer checks the final answer against the
	// success criteria; absent means the default (yes when a goal has
	// criteria). Its calls count against the session's call cap.
	Review *bool `json:"review"`
	// Decision answers a decision the team put to the person before the
	// turn; the chat agent is told the answer.
	Decision *chatDecisionAnswer `json:"decision"`
}

// chatDecisionAnswer names a pending decision and the person's answer.
type chatDecisionAnswer struct {
	Session string `json:"session"`
	ID      string `json:"id"`
	Answer  string `json:"answer"`
	Note    string `json:"note"`
}

// maxDecisionWaitMinutes caps the waiting limit a chat send may set: well
// inside the session wall-time cap (ceilSessionWall), so a waiting session
// still ends by its default before its limit.
const maxDecisionWaitMinutes = 10

// byOf is who an answer or a direction is recorded as given by: the person
// using the viewer, or, when the request carries the in-page agent marker
// (X-AF-Actor: agent, self-reported like every start's label), that agent
// acting on the person's behalf. It is attribution, not a control.
func byOf(r *http.Request) string {
	actor, agent := actorOf(r)
	if actor != actorAgent {
		return byPerson
	}
	if agent == "" {
		agent = "unnamed"
	}
	return byAgentPrefix + agent + ", on the person's behalf (viewer)"
}

const (
	byPerson      = "person (viewer)"
	byAgentPrefix = "agent "
)

// boardDecisionID is what a decision id looks like (D1, D2, ...).
var boardDecisionID = regexp.MustCompile(`^D[0-9]{1,4}$`)

// checkPendingDecision reads a decision and checks the answer is one of its
// options and the decision can still be answered (waiting, or defaulted:
// a late answer; or a request for a website that they answer otherwise now);
// the store checks again when the answer is recorded.
func (s *Server) checkPendingDecision(ctx context.Context, session, id, answer, note string) (store.Decision, error) {
	switch {
	case !boardSessionID.MatchString(session):
		return store.Decision{}, errors.New("not a session id")
	case !boardDecisionID.MatchString(id):
		return store.Decision{}, errors.New("not a decision id")
	case len(note) > store.MaxDecisionNote || !utf8.ValidString(note) || strings.IndexByte(note, 0) >= 0:
		return store.Decision{}, fmt.Errorf("the note must be valid text of at most %d bytes", store.MaxDecisionNote)
	}
	db, err := s.store()
	if err != nil {
		return store.Decision{}, fmt.Errorf("cannot read the database: %v", err)
	}
	d, err := db.GetDecision(ctx, session, id)
	if err != nil {
		return d, fmt.Errorf("no decision %s in session %s", id, session)
	}
	if !d.Answerable() && !(d.Changeable() && (answer != d.Answer || d.Status == store.DecisionCancelled)) {
		return d, fmt.Errorf("decision %s can no longer be answered (%s)", id, board.DecisionState(d))
	}
	if !slices.Contains(d.Options, answer) {
		return d, fmt.Errorf("the answer must be one of: %s", strings.Join(d.Options, " | "))
	}
	return d, nil
}

// chatArgs validates a chat request and returns af chat's arguments after
// the subcommand, each one -flag=value element.
func (s *Server) chatArgs(r *http.Request, q boardChatRequest) ([]string, string, error) {
	msg := strings.TrimSpace(q.Message)
	if msg == "" && q.Decision != nil {
		msg = "(answering decision " + clipRunes(q.Decision.ID, 10) + ")"
	}
	switch {
	case msg == "":
		return nil, "", errors.New("the message is empty")
	case len(msg) > maxTaskBytes:
		return nil, "", fmt.Errorf("the message is longer than %d bytes", maxTaskBytes)
	case !utf8.ValidString(msg) || strings.IndexByte(msg, 0) >= 0:
		return nil, "", errors.New("the message is not valid text")
	}
	args := []string{"-db=" + s.path, "-message=" + msg}
	cont := strings.TrimSpace(q.Continue)
	if c := cont; c != "" {
		db, err := s.store()
		if err != nil {
			return nil, "", fmt.Errorf("cannot read the database: %v", err)
		}
		run, err := db.FindRun(r.Context(), c)
		if err != nil {
			return nil, "", fmt.Errorf("no run %s to continue", c)
		}
		if run.AgentRole != board.RoleChat {
			return nil, "", fmt.Errorf("run %s is not a chat run", c)
		}
		if run.EndedAt.IsZero() {
			return nil, "", fmt.Errorf("run %s is still running: wait for its reply", c)
		}
		args = append(args, "-continue="+c)
	}
	if root := strings.TrimSpace(q.Root); root != "" {
		abs, err := s.allowedRoot(root) // inside the allow-list unless in setup mode; wraps errLocked
		if err != nil {
			return nil, "", err
		}
		args = append(args, "-root="+abs)
	} else if cont == "" {
		return nil, "", errors.New("choose a root folder for the team to read")
	}
	if q.Workers != 0 {
		if q.Workers < 1 || q.Workers > 8 {
			return nil, "", errors.New("workers must be between 1 and 8")
		}
		args = append(args, "-workers="+strconv.Itoa(q.Workers))
	}
	if q.Decomposition != "" {
		if !slices.Contains([]string{board.DecomposeCoarse, board.DecomposeMedium, board.DecomposeFine}, q.Decomposition) {
			return nil, "", fmt.Errorf("decomposition must be coarse, medium or fine")
		}
		args = append(args, "-decomposition="+q.Decomposition)
	}
	if q.WakeRule != "" {
		if !slices.Contains([]string{board.WakeOnCompletion, board.WakeNewFacts, board.WakeQueueEmpty, board.WakeEveryCompletion, board.WakeEveryN}, q.WakeRule) {
			return nil, "", fmt.Errorf("wake_rule must be on_completion, new_facts, queue_empty, every_completion or every_n")
		}
		args = append(args, "-wake="+q.WakeRule)
	}
	if q.Unanswered != "" {
		if q.Unanswered != board.UnansweredHold && q.Unanswered != board.UnansweredDefaultAfter {
			return nil, "", fmt.Errorf("unanswered must be hold or default_after")
		}
		args = append(args, "-unanswered="+q.Unanswered)
	}
	if q.WorkerVisibility != "" {
		if !slices.Contains([]string{board.VisAll, board.VisOwn, board.VisTitles}, q.WorkerVisibility) {
			return nil, "", fmt.Errorf("worker_visibility must be all, own or titles")
		}
		args = append(args, "-worker-visibility="+q.WorkerVisibility)
	}
	for _, m := range []struct{ flag, v string }{{"chat-model", q.ChatModel}, {"planner-model", q.PlannerModel},
		{"worker-model", q.WorkerModel}, {"reviewer-model", q.ReviewerModel}} {
		if v := strings.TrimSpace(m.v); v != "" {
			if err := checkModelName(v); err != nil {
				return nil, "", fmt.Errorf("%s: %w", strings.ReplaceAll(m.flag, "-", " "), err)
			}
			args = append(args, "-"+m.flag+"="+v)
		}
	}
	if len(q.SuccessCriteria) > 0 {
		cs, err := board.CleanCriteria(q.SuccessCriteria)
		if err != nil {
			return nil, "", fmt.Errorf("success criteria: %s", strings.TrimPrefix(err.Error(), "board: "))
		}
		for _, c := range cs { // each one -criterion=TEXT element
			args = append(args, "-criterion="+c)
		}
	}
	if len(q.Escalate) > 0 {
		// Only known kind names reach the command line, rebuilt from the
		// constants, always added to the defaults (never fewer).
		kinds := map[string]bool{}
		for _, k := range board.DefaultEscalation().Kinds {
			kinds[k] = true
		}
		for _, k := range q.Escalate {
			ok := false
			for _, e := range board.EscalationKinds {
				if e.Kind == k {
					kinds[e.Kind], ok = true, true
				}
			}
			if !ok {
				return nil, "", fmt.Errorf("escalate: %q is not one of the kinds that can come back to the person", clipRunes(k, 40))
			}
		}
		var list []string
		for _, e := range board.EscalationKinds {
			if kinds[e.Kind] {
				list = append(list, e.Kind)
			}
		}
		args = append(args, "-escalate="+strings.Join(list, ","))
	}
	if q.Review != nil {
		args = append(args, "-review="+map[bool]string{true: "on", false: "off"}[*q.Review])
	}
	if q.DecisionWaitMinutes != 0 {
		if q.DecisionWaitMinutes < 1 || q.DecisionWaitMinutes > maxDecisionWaitMinutes {
			return nil, "", fmt.Errorf("the decision wait must be 1 to %d minutes", maxDecisionWaitMinutes)
		}
		args = append(args, "-decision-wait="+(time.Duration(q.DecisionWaitMinutes)*time.Minute).String())
	}
	if d := q.Decision; d != nil {
		cur, err := s.checkPendingDecision(r.Context(), d.Session, d.ID, d.Answer, d.Note)
		if err == nil {
			err = personsAnswer(r, cur)
		}
		if err != nil {
			return nil, "", err
		}
		args = append(args, "-decision="+d.Session+"/"+d.ID, "-decision-answer="+d.Answer)
		if note := strings.TrimSpace(d.Note); note != "" {
			args = append(args, "-decision-note="+note)
		}
	}
	// No -started-by here: s.launch adds the label for every start
	// (withStartedBy), with the same caps as runs and forks.
	return args, msg, nil
}

func (s *Server) handleChatSend(w http.ResponseWriter, r *http.Request) {
	var q boardChatRequest
	if !decodeBody(w, r, &q) {
		return
	}
	args, msg, err := s.chatArgs(r, q)
	if err != nil {
		writeRefusal(w, err) // 403 "locked" for a root outside the allow-list, else 400
		return
	}
	endpoint, model := strings.TrimSpace(q.Endpoint), strings.TrimSpace(q.ChatModel)
	if endpoint == "" && strings.TrimSpace(q.Continue) != "" {
		endpoint, model = s.chatEndpointOf(r, strings.TrimSpace(q.Continue), model)
	}
	env, ep, err := s.jobEnvAt(endpoint, model)
	if err != nil {
		writeRefusal(w, err)
		return
	}
	// The drafts the chat creates record its endpoint by name (never the
	// URL or key), so they run on the same one unless the person changes it.
	if !ep.Default {
		args = append(args, "-endpoint-name="+ep.Name)
	}
	s.startJob(w, r, LaunchSpec{Subcommand: "chat", Args: args, Env: env, Task: msg, Endpoints: []string{ep.Name}})
}

// chatEndpointOf is the endpoint a conversation's earlier turn used, found
// by its recorded base URL, and its model when none is chosen; the default
// endpoint ("" and model) when no endpoint in effect has that address.
func (s *Server) chatEndpointOf(r *http.Request, runID, model string) (string, string) {
	db, err := s.store()
	if err != nil {
		return "", model
	}
	run, err := db.FindRun(r.Context(), runID)
	if err != nil {
		return "", model
	}
	var cfg struct {
		BaseURL string `json:"base_url"`
	}
	if json.Unmarshal([]byte(run.ConfigJSON), &cfg) != nil || cfg.BaseURL == "" {
		return "", model
	}
	f, err := s.loadSettings()
	if err != nil {
		return "", model
	}
	for _, e := range s.settings.endpoints(f) {
		if sameEndpoint(displayURL(e.BaseURL), cfg.BaseURL) {
			// A reply carries no model of its own: the conversation keeps
			// the one it started with, on the default endpoint too.
			if model == "" {
				model = run.Model
			}
			if e.Default {
				return "", model
			}
			return e.Name, model
		}
	}
	return "", model
}

// boardSessionID is what a session id may look like on the stop route:
// nothing that could be read as a flag or a path.
var boardSessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// boardStopRequest is the POST /api/board/sessions/{id}/stop body. Force
// ends the session even if its runner does not respond (for a runner that is
// gone), releasing its claimed tasks.
type boardStopRequest struct {
	Force bool `json:"force"`
}

// boardStopCommand runs af board stop. The viewer's database handle is
// read-only, so the stop request is written by a subprocess of the same
// binary, with env (scrubbedEnv: no model settings, no key). Tests replace
// it.
var boardStopCommand = func(ctx context.Context, exe string, args, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *Server) handleBoardStop(w http.ResponseWriter, r *http.Request) {
	var q boardStopRequest
	if !decodeBody(w, r, &q) {
		return
	}
	id := r.PathValue("id")
	if !boardSessionID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "not a session id")
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	if _, err := db.StopState(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board stop")
		return
	}
	release, refusal := s.stops.acquire(id) // one per session, a few in all (serve/limits.go)
	if release == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": refusal, "code": "busy"})
		return
	}
	defer release()
	// The reason says who asked: the person, or an in-page agent on their
	// behalf (byOf), as answers and directions are recorded.
	args := []string{"board", "stop", id, "--db", s.path, "--wait", "10s", "--reason", "stopped from the viewer by " + byOf(r)}
	if q.Force {
		args = append(args, "--force")
	}
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, args, scrubbedEnv())
	st, err := db.StopState(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"output": clipRunes(strings.TrimSpace(out), 4000), "ended": st.Ended, "outcome": st.Outcome, "requested": st.Requested}
	if runErr != nil {
		resp["error"] = "af board stop failed: " + runErr.Error()
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// boardDecideRequest is the POST .../decisions/{did}/answer body: one of
// the decision's options, and an optional note for the resuming agent.
type boardDecideRequest struct {
	Answer string `json:"answer"`
	Note   string `json:"note"`
}

// decideGate allows one af board decide in flight per session and a few in
// all, as stopGate does for stops.
var decideGate stopGate

// handleDecisionAnswer records the person's answer to a decision by
// running af board decide (the viewer's handle is read-only), with a fixed
// argument list: the ids are checked against strict patterns, the answer
// must be one of the decision's options and the note is capped; each is
// one --name=value element. A request carrying the in-page agent marker
// is recorded as that agent's answer on the person's behalf (byOf).
func (s *Server) handleDecisionAnswer(w http.ResponseWriter, r *http.Request) {
	var q boardDecideRequest
	if !decodeBody(w, r, &q) {
		return
	}
	id, did := r.PathValue("id"), r.PathValue("did")
	note := strings.TrimSpace(q.Note)
	d, err := s.checkPendingDecision(r.Context(), id, did, q.Answer, note)
	if err != nil {
		code := http.StatusBadRequest
		if strings.HasPrefix(err.Error(), "no decision") {
			code = http.StatusNotFound
		} else if strings.Contains(err.Error(), "can no longer be answered") {
			code = http.StatusConflict
		}
		writeError(w, code, err.Error())
		return
	}
	if err := personsAnswer(r, d); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board decide")
		return
	}
	release, refusal := decideGate.acquire(id)
	if release == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": strings.ReplaceAll(refusal, "stop", "answer"), "code": "busy"})
		return
	}
	defer release()
	args := []string{"board", "decide", id, d.ID, "--db=" + s.path, "--answer=" + q.Answer, "--by=" + byOf(r)}
	if note != "" {
		args = append(args, "--note="+note)
	}
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, args, scrubbedEnv())
	resp := map[string]any{"output": clipRunes(strings.TrimSpace(out), 4000)}
	if db, err := s.store(); err == nil {
		if after, err := db.GetDecision(r.Context(), id, d.ID); err == nil {
			resp["decision"] = boardDecisionJSONOf(after)
		}
	}
	if runErr != nil {
		code, why := commandFailure(out, runErr)
		resp["error"] = "af board decide refused: " + why
		writeJSON(w, code, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// boardDirectionRequest is the POST .../directions body: the direction's
// text, optionally the task it is for (or "planner" in to), and at most one
// action.
type boardDirectionRequest struct {
	Text   string `json:"text"`
	Task   string `json:"task"`
	To     string `json:"to"`
	Action string `json:"action"`
}

var boardTaskID = regexp.MustCompile(`^T[0-9]{1,5}$`)

// handleDirection records a direction from the person by running af board
// direct with a fixed argument list; every field is checked here (the
// store checks again) and passed as one --name=value element. Who gave it
// is recorded as for an answer (byOf).
func (s *Server) handleDirection(w http.ResponseWriter, r *http.Request) {
	var q boardDirectionRequest
	if !decodeBody(w, r, &q) {
		return
	}
	id := r.PathValue("id")
	text := strings.TrimSpace(q.Text)
	switch {
	case !boardSessionID.MatchString(id):
		writeError(w, http.StatusBadRequest, "not a session id")
		return
	case text == "" || utf8.RuneCountInString(text) > store.MaxDirectionText || !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("the direction must be text of 1 to %d characters", store.MaxDirectionText))
		return
	case q.Task != "" && !boardTaskID.MatchString(q.Task):
		writeError(w, http.StatusBadRequest, "not a task id")
		return
	case !slices.Contains([]string{"", store.DirectedToSession, store.DirectedToPlanner}, q.To):
		writeError(w, http.StatusBadRequest, "to must be session or planner (or name a task)")
		return
	case !slices.Contains([]string{store.DirectionNote, store.DirectionReplan, store.DirectionCancel, store.DirectionReopen}, q.Action):
		writeError(w, http.StatusBadRequest, "action must be replan, cancel or reopen (or none)")
		return
	case (q.Action == store.DirectionCancel || q.Action == store.DirectionReopen) && q.Task == "":
		writeError(w, http.StatusBadRequest, q.Action+" needs a task")
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	st, err := db.StopState(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if st.Ended {
		writeError(w, http.StatusConflict, "session "+id+" has ended")
		return
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board direct")
		return
	}
	release, refusal := decideGate.acquire(id)
	if release == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": strings.ReplaceAll(refusal, "stop", "change"), "code": "busy"})
		return
	}
	defer release()
	args := []string{"board", "direct", id, "--db=" + s.path, "--text=" + text, "--by=" + byOf(r)}
	if q.Task != "" {
		args = append(args, "--task="+q.Task)
	}
	if q.To != "" {
		args = append(args, "--to="+q.To)
	}
	if q.Action != "" {
		args = append(args, "--action="+q.Action)
	}
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, args, scrubbedEnv())
	resp := map[string]any{"output": clipRunes(strings.TrimSpace(out), 4000)}
	if dirs, err := db.SessionDirections(r.Context(), id); err == nil && len(dirs) > 0 {
		resp["direction"] = boardDirectionJSONOf(dirs[len(dirs)-1])
	}
	if runErr != nil {
		code, why := commandFailure(out, runErr)
		resp["error"] = "af board direct refused: " + why
		writeJSON(w, code, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// commandFailure turns a failed af board decide or direct into the status
// and reason the page shows: the first meaningful line of the command's
// output (clipped, as text), with a 4xx status when the cause is the
// request (the session ended, the decision is no longer waiting, not an
// option, a task in the wrong state, something that does not exist) and
// 500 otherwise.
func commandFailure(out string, runErr error) (int, string) {
	why := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Usage") {
			continue
		}
		why = strings.TrimPrefix(line, "af: ")
		break
	}
	if why == "" {
		return http.StatusInternalServerError, runErr.Error()
	}
	why = clipRunes(why, 500)
	switch {
	case strings.Contains(why, store.ErrSessionEnded.Error()), strings.Contains(why, store.ErrDecisionState.Error()),
		strings.Contains(why, store.ErrTaskState.Error()), strings.Contains(why, "only a failed task can be reopened"),
		strings.Contains(why, store.ErrNotDraft.Error()), strings.Contains(why, store.ErrDraft.Error()):
		return http.StatusConflict, why
	case strings.Contains(why, store.ErrNotFound.Error()):
		return http.StatusNotFound, why
	case strings.Contains(why, "is not one of the options"), strings.Contains(why, store.ErrDirection.Error()),
		strings.Contains(why, "store: the note"), strings.Contains(why, "store: the direction"), strings.Contains(why, "store: who "):
		return http.StatusBadRequest, why
	}
	return http.StatusInternalServerError, why
}
