package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/store"
)

// Input caps for board tools. Inputs come from a model: anything over a cap
// is refused with an error saying the limit, never silently cut, so the
// model can shorten it and try again.
const (
	maxTitleChars   = 200
	maxDetailChars  = 4000
	maxFindingChars = 8000
	maxResultChars  = 8000
	maxReasonChars  = 2000
	maxSummaryChars = 8000
	maxRefsPerCall  = 20
	// headlineChars is what a headline is asked to keep to; a little more is
	// taken (store.MaxHeadline), since models do not count characters well.
	headlineChars = 80
)

// Event types the board tools and the runner append (besides the store's).
const (
	EventGoalProposed = "goal_proposed" // planner's finish_goal under a reviewer
	EventGoalFinished = "goal_finished" // planner's finish_goal when the planner decides
	EventGoalApproved = "goal_approved"
	EventGoalRejected = "goal_rejected"
)

// Board is one session's board as seen by its agents. The runner sets the
// hooks; the tools call them after a change has been stored.
type Board struct {
	DB        store.JobStore
	SessionID string
	Goal      string
	Config    Config

	// OnTasksAdded is called after any agent adds a task (workers waiting
	// for work are woken by it).
	OnTasksAdded func()
	// OnTaskDropped is called after a task is dropped; t.ClaimedBy names the
	// worker that held it, if any, so its run can be stopped.
	OnTaskDropped func(t store.Task)
	// OnDecision is called after an agent posts a decision needed.
	OnDecision func(d store.Decision)
	// OnFinding is called after an agent posts a finding (a new fact for
	// the new_facts wake rule).
	OnFinding func()
	// Work measures the goal's work budget, leaving out what is set aside
	// for one task (workbudget.go); nil reads it from the store.
	Work func(ctx context.Context, except string) (WorkBudget, error)

	// workMu is held from measuring the budget until the share taken from
	// it is stored, so two agents cannot be given the same calls.
	workMu sync.Mutex

	goal goalState

	pages   pageStore   // read with web_fetch (web.go)
	outputs outputStore // of run_command (box.go)
}

// goalState tracks finish_goal and the reviewer's verdict.
type goalState struct {
	mu       sync.Mutex
	proposed bool
	summary  string
	by       string
	verdict  string // "", "approved" or "rejected" for the current review
	reason   string
	// noAnswer: the answer says the goal could not be answered (the
	// planner's finish_goal answered:false, or the reviewer's approve_goal
	// answers_goal:false).
	noAnswer bool
}

// Agent is one agent run's identity on the board. Its counters are read by
// the runner after the run.
type Agent struct {
	Role   string
	Name   string
	RunID  string
	TaskID string // a worker's claimed task
	Wake   int    // the planner's wake number (0 for other roles)

	added       atomic.Int32 // tasks added by this run
	dropped     atomic.Int32
	invalidated atomic.Int32
	retracted   atomic.Int32
	findings    atomic.Int32
	completed   atomic.Bool  // a worker called complete_task
	finishCall  atomic.Bool  // the planner called finish_goal
	verdict     atomic.Bool  // the reviewer gave a verdict
	asked       atomic.Bool  // the agent put a question to the person
	calls       atomic.Int32 // model calls made by this run
	reports     atomic.Int32 // report versions written by this run
	commands    atomic.Int32 // commands this run asked the box for
	short       atomic.Bool  // a task was refused because the work budget could not give its share
	// reportedAt is the number of the call that follows a worker's
	// complete_task (its closing line); 0 before.
	reportedAt atomic.Int32

	// cap is the most model calls this run may make, its task's share (0:
	// the role's max_turns); usedBefore what the task's earlier attempts
	// used. scope confines its file tools (nil: the session's folder).
	cap, usedBefore int
	scope           *taskScope

	closing *closingRun // set for the planner's closing turn (closing.go)

	checkedMu sync.Mutex
	checked   map[int]bool // criteria the reviewer has checked in this run

	notesMu sync.Mutex
	notes   []string // notes from the person for this run, not yet delivered
}

// notify queues a note from the person for this run; it is delivered with
// the run's next board tool result.
func (a *Agent) notify(text string) {
	a.notesMu.Lock()
	a.notes = append(a.notes, text)
	a.notesMu.Unlock()
}

func (a *Agent) takeNotes() []string {
	a.notesMu.Lock()
	defer a.notesMu.Unlock()
	n := a.notes
	a.notes = nil
	return n
}

func (a *Agent) actor() store.Actor { return store.Actor{RunID: a.RunID, Agent: a.Name} }

// Changed reports whether this run changed the board's plan: added,
// dropped or invalidated a task, retracted a finding, finished the goal, or
// asked the person a question.
func (a *Agent) Changed() bool {
	return a.added.Load() > 0 || a.dropped.Load() > 0 || a.invalidated.Load() > 0 || a.retracted.Load() > 0 ||
		a.finishCall.Load() || a.asked.Load()
}

// Asked reports whether this run put a question to the person.
func (a *Agent) Asked() bool { return a.asked.Load() }

// Added is the number of tasks this run added.
func (a *Agent) Added() int { return int(a.added.Load()) }

// Proposal returns the planner's finish_goal summary and whether one was
// made.
func (b *Board) Proposal() (summary string, ok bool) {
	b.goal.mu.Lock()
	defer b.goal.mu.Unlock()
	return b.goal.summary, b.goal.proposed
}

// withdrawProposal clears a rejected proposal so the planner can finish
// again.
func (b *Board) withdrawProposal() {
	b.goal.mu.Lock()
	defer b.goal.mu.Unlock()
	b.goal.proposed, b.goal.summary, b.goal.by, b.goal.verdict, b.goal.reason, b.goal.noAnswer = false, "", "", "", "", false
}

// NoAnswer reports whether the current answer says the goal could not be
// answered (see goalState.noAnswer).
func (b *Board) NoAnswer() bool {
	b.goal.mu.Lock()
	defer b.goal.mu.Unlock()
	return b.goal.noAnswer
}

// Verdict returns the reviewer's verdict on the current proposal ("" when
// none) and its reason.
func (b *Board) Verdict() (verdict, reason string) {
	b.goal.mu.Lock()
	defer b.goal.mu.Unlock()
	return b.goal.verdict, b.goal.reason
}

// PlannerTools returns the planner's board tools; ask_person only when the
// brief sends the planner's decisions back to the person.
func (b *Board) PlannerTools(a *Agent) []tool.CoreTool {
	ts := []tool.CoreTool{b.addTaskTool(a), b.invalidateTaskTool(a), b.dropTaskTool(a), b.retractFindingTool(a),
		b.readBoardTool(a, b.Config.PlannerVisibility), b.searchBoardTool(a), b.updateReportTool(a), b.finishGoalTool(a)}
	if b.Config.Rounds() {
		ts = append(ts, b.noteRoundTool(a))
	}
	if b.Config.Escalation.Has(EscPlannerDecision) {
		ts = append(ts, b.askTool(a))
	}
	return append(append(ts, b.webTools(a)...), b.boxTools(a)...)
}

// WorkerTools returns a worker's board tools; add_task only when the session
// lets workers post tasks, ask_person only when the brief sends workers'
// questions back to the person.
func (b *Board) WorkerTools(a *Agent) []tool.CoreTool {
	ts := []tool.CoreTool{b.readBoardTool(a, b.Config.WorkerVisibility), b.searchBoardTool(a), b.postFindingTool(a), b.completeTaskTool(a)}
	if b.Config.WorkersMayAddTasks {
		ts = append(ts, b.addTaskTool(a))
	}
	if b.Config.Escalation.Has(EscWorkerDecision) {
		ts = append(ts, b.askTool(a))
	}
	return append(append(ts, b.webTools(a)...), b.boxTools(a)...)
}

// ReviewerTools returns the reviewer's board tools. The reviewer always sees
// the whole board; check_criterion only when the brief has success
// criteria.
func (b *Board) ReviewerTools(a *Agent) []tool.CoreTool {
	ts := []tool.CoreTool{b.readBoardTool(a, VisAll), b.searchBoardTool(a), b.verdictTool(a, true), b.verdictTool(a, false)}
	if len(b.Config.SuccessCriteria) > 0 {
		ts = append(ts, b.checkCriterionTool(a))
	}
	return append(append(ts, b.webTools(a)...), b.boxTools(a)...)
}

// View renders the board for an agent with the given visibility.
func (b *Board) View(ctx context.Context, vis string, v Viewer) (string, store.BoardState, error) {
	st, err := b.DB.GetBoard(ctx, b.SessionID)
	if err != nil {
		return "", st, err
	}
	return RenderBoard(st, vis, v), st, nil
}

func allowBoard(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func never(json.RawMessage) bool  { return false }
func always(json.RawMessage) bool { return true }

// boardToolNames are the board and chat tools that read and write board
// sessions in the bench's database and start nothing (class board).
// wait_session can block up to its stated cap. They are built per agent here
// (they need the live session), not resolved by name.
//
// web_fetch is one of them: a job reaches no network with it, it asks the
// board's server for a page, and the server holds the request to the
// session's sites. So the gate has nothing of its own to decide. The same goes
// for run_command: the server has the box run it, never the job.
var boardToolNames = []string{
	"add_task", "drop_task", "read_board", "finish_goal", "post_finding", "complete_task",
	"approve_goal", "reject_goal", "session_status", "wait_session", "ask_person", "check_criterion",
	"invalidate_task", "retract_finding", "search_board", "note_round", "direct_session", "answer_decision", "add_goal", "copy_session",
	"update_report", WebFetchTool, LookupTool, CheckTool, "ask_site", CommandTool,
}

// launchToolNames are the chat tools that start new work (class launch):
// post_goal creates a session and starts a runner process for it.
var launchToolNames = []string{"post_goal"}

func init() {
	for _, n := range boardToolNames {
		capability.Tools.Register(capability.Entry{Name: n, Class: capability.ClassBoard, Provenance: capability.Builtin})
	}
	for _, n := range launchToolNames {
		capability.Tools.Register(capability.Entry{Name: n, Class: capability.ClassLaunch, Provenance: capability.Builtin})
	}
}

// boardTool builds a board tool, bound to its registry descriptor. Writes
// are neither read-only nor concurrency-safe, so Norma runs them one at a
// time.
//
// A board tool checks its own input (RawInput): the same schema check
// Norma applies, except that an input cut off part-way (a reply that hit
// the output token limit in the middle of the call) is answered with what
// happened and what to do, not a JSON parse error. Notes from the person
// queued for the run (Agent.notify) are added to the result.
func boardTool(name, desc string, schema map[string]any, readOnly bool, run func(ctx context.Context, raw json.RawMessage) tool.Result) tool.CoreTool {
	return boardToolChecked(name, desc, schema, schema, readOnly, run)
}

// boardToolChecked is boardTool whose input is checked against check rather
// than the schema the model is shown, for a tool that answers some mistakes
// itself with more than the schema can say.
func boardToolChecked(name, desc string, schema, check map[string]any, readOnly bool, run func(ctx context.Context, raw json.RawMessage) tool.Result) tool.CoreTool {
	ro := never
	if readOnly {
		ro = always
	}
	return capability.Tools.MustBind(tool.Build(tool.Spec{
		Name: name, Description: desc, Schema: schema,
		ReadOnly: ro, Concurrent: ro, Permissions: allowBoard, RawInput: true,
		Run: func(ctx context.Context, raw json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
			var res tool.Result
			if tc != nil && runFrom(ctx).wasCut(tc.ToolUseID) {
				res = tool.Errorf(CutOffMessage(name))
			} else if msg := checkInput(name, check, raw); msg != "" {
				res = tool.Errorf(msg)
			} else {
				res = run(ctx, raw)
			}
			if ri := runFrom(ctx); ri != nil && ri.agent != nil {
				for _, n := range ri.agent.takeNotes() {
					res.Content = append(res.Content, llm.TextBlock("NOTE FROM THE PERSON: "+n))
				}
			}
			return res, nil
		},
	}), capability.Binding{})
}

// CutOffMessage is what an agent is told when a tool call's input was cut
// off part-way, which happens when its reply reached the output token
// limit in the middle of the call.
func CutOffMessage(toolName string) string {
	msg := "Your reply was cut off at the output limit, so this " + toolName + " call arrived incomplete and was not run. "
	switch toolName {
	case "complete_task":
		return msg + "Give a shorter result and put detail in findings (post_finding) first."
	case "finish_goal":
		return msg + "Give a shorter summary; the details are on the board."
	case "post_finding":
		return msg + "Post shorter findings, one fact each."
	case "update_report":
		return msg + "Your previous report still stands. Write a shorter one: cite finding ids instead of repeating the findings."
	}
	return msg + "Call it again with a shorter input."
}

// checkInput is Norma's schema check for a board tool's raw input, with a
// plain answer for an input cut off part-way. It returns "" when the input
// may run.
func checkInput(name string, schema map[string]any, raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !json.Valid(trimmed) {
		var v any
		err := json.Unmarshal(trimmed, &v)
		var syn *json.SyntaxError
		if err != nil && (errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "unexpected end of JSON input") ||
			(errors.As(err, &syn) && syn.Offset >= int64(len(trimmed)))) {
			return CutOffMessage(name)
		}
	}
	if err := tool.ValidateInput(schema, trimmed); err != nil {
		return "Error: invalid tool input: " + err.Error()
	}
	return ""
}

func object(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// decode reads a tool input strictly: unknown fields are an error naming the
// field, so a model that misnames one learns which.
func decode(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid input: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

// field validates one text input: trimmed, at least one character when
// required, at most max characters.
func field(name, s string, required bool, max int) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" && required {
		return "", fmt.Errorf("%s is required and must not be empty", name)
	}
	if n := len([]rune(s)); n > max {
		return "", fmt.Errorf("%s is %d characters; the limit is %d. Shorten it and call again", name, n, max)
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%s contains a NUL character", name)
	}
	return s, nil
}

// normID accepts "T3", "t3" or "3" for prefix "T" and returns "T3".
func normID(prefix, s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if strings.EqualFold(s[:1], prefix) {
		s = s[1:]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return "", false
	}
	return prefix + strconv.Itoa(n), true
}

// modelError turns a store error into text a model can act on.
func modelError(err error) tool.Result {
	msg := err.Error()
	msg = strings.ReplaceAll(msg, "store: ", "")
	return tool.Errorf(msg)
}

func (b *Board) addTaskTool(a *Agent) tool.CoreTool {
	props := map[string]any{
		"title":  str(fmt.Sprintf("Short title of the task (at most %d characters)", maxTitleChars)),
		"detail": str(fmt.Sprintf("What the worker should look at and what to report (at most %d characters)", maxDetailChars)),
	}
	props["calls"] = callsProp()
	props["uses"] = usesProp("Optional ids of the findings this task builds on, e.g. [\"F3\"]")
	desc := "Post a new open task to the board for a worker to claim, with its share of the work budget. Returns the new task's id."
	if a.Role == RolePlanner {
		props["scope"] = scopeProp()
		props["parent_task_id"] = str("Optional id of an earlier task this one follows up or refines, e.g. T2")
	} else {
		desc = "Post a new open task to the board, outside your own task, for another worker to claim, with its share of the team's work budget (not of your own allowance). It is recorded as following up your task."
	}
	return boardToolChecked("add_task", desc, object(props, "title", "calls"), object(props, "title"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
		var in struct {
			Title        string   `json:"title"`
			Detail       string   `json:"detail"`
			ParentTaskID string   `json:"parent_task_id"`
			Calls        *int     `json:"calls"`
			Scope        string   `json:"scope"`
			Uses         []string `json:"uses"`
		}
		if err := decode(raw, &in); err != nil {
			return tool.Errorf(err.Error())
		}
		title, err := field("title", in.Title, true, maxTitleChars)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		detail, err := field("detail", in.Detail, false, maxDetailChars)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		if _, done := b.Proposal(); done && b.Config.GoalDecider == DeciderPlanner {
			return tool.Errorf("the goal has already been finished; no more tasks can be added")
		}
		if err := b.roundRoom(a); err != nil {
			return tool.Errorf(err.Error())
		}
		parent := ""
		switch {
		case a.Role != RolePlanner:
			parent = a.TaskID
		case strings.TrimSpace(in.ParentTaskID) != "":
			id, ok := normID("T", in.ParentTaskID)
			if !ok {
				return tool.Errorf(fmt.Sprintf("parent_task_id %q is not a task id like T3", in.ParentTaskID))
			}
			parent = id
		}
		scope, err := resolveScope(b.Config.Root, b.Config.RootWithin, in.Scope)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		uses, unknown, err := b.findingIDs(ctx, in.Uses, "")
		if err != nil {
			return modelError(err)
		}
		if len(unknown) > 0 {
			return tool.Errorf(fmt.Sprintf("uses names %s, which is not a finding on the board; the task was not added", strings.Join(unknown, ", ")))
		}
		b.workMu.Lock()
		defer b.workMu.Unlock()
		if err := b.checkShare(ctx, a, "calls", in.Calls, ""); err != nil {
			return modelError(err)
		}
		t, err := b.DB.AddTask(ctx, store.Task{SessionID: b.SessionID, Title: title, Detail: detail, ParentTaskID: parent, Round: a.Wake,
			Calls: *in.Calls, Scope: scope.stored(), Uses: uses},
			b.Config.Limits.MaxTasks, a.actor())
		if err != nil {
			return modelError(err)
		}
		a.added.Add(1)
		if b.OnTasksAdded != nil {
			b.OnTasksAdded()
		}
		return tool.Text(fmt.Sprintf("Added task %s: %s (%d calls).%s", t.ID, t.Title, t.Calls, b.leftText(ctx)))
	})
}

func callsProp() map[string]any {
	return map[string]any{"type": "integer", "description": fmt.Sprintf("The most model calls the worker may spend on this task (%d to %d), out of the work budget. "+
		"The worker is stopped when they are used; what it does not use comes back", MinTaskCalls, MaxTaskCalls)}
}

func scopeProp() map[string]any {
	return str("Optional: a folder or file inside the team's folder, as your file tools name it, that the task is confined to; its worker can open nothing outside it")
}

func (b *Board) dropTaskTool(a *Agent) tool.CoreTool {
	return boardTool("drop_task", "Remove an open task, or one being worked on, from the board because it is no longer needed at all. "+
		"A worker on it is stopped. Done and failed tasks cannot be dropped. To change a task, or because its premise is wrong, use invalidate_task instead.",
		object(map[string]any{
			"task_id": str("Id of the task to drop, e.g. T4"),
			"reason":  str("Why it is no longer needed"),
		}, "task_id", "reason"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				TaskID string `json:"task_id"`
				Reason string `json:"reason"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			id, ok := normID("T", in.TaskID)
			if !ok {
				return tool.Errorf(fmt.Sprintf("task_id %q is not a task id like T3", in.TaskID))
			}
			reason, err := field("reason", in.Reason, true, maxReasonChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			t, err := b.DB.DropTask(ctx, b.SessionID, id, reason, a.actor())
			if err != nil {
				return modelError(err)
			}
			a.dropped.Add(1)
			if b.OnTaskDropped != nil {
				b.OnTaskDropped(t)
			}
			return tool.Text(fmt.Sprintf("Dropped task %s.", t.ID))
		})
}

func (b *Board) readBoardTool(a *Agent, vis string) tool.CoreTool {
	return boardTool("read_board", "Read the current board: the tasks with their status and the findings posted so far.",
		object(map[string]any{}), true, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct{}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			text, _, err := b.View(ctx, vis, Viewer{Role: a.Role, Name: a.Name, TaskID: a.TaskID})
			if err != nil {
				return modelError(err)
			}
			return tool.Text(text)
		})
}

func (b *Board) postFindingTool(a *Agent) tool.CoreTool {
	return boardTool("post_finding", "Post a finding to the board: one fact you established, with where you found it. "+
		"It is attached to your task and visible to the team.",
		object(map[string]any{
			"headline": str(fmt.Sprintf("The fact in one line of plain words, to be read on a small note (at most %d characters)", headlineChars)),
			"text":     str(fmt.Sprintf("The finding, standing on its own (at most %d characters)", maxFindingChars)),
			"refs": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Optional ids of tasks or findings this one relates to, e.g. [\"T2\", \"F5\"]"},
		}, "headline", "text"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Headline string   `json:"headline"`
				Text     string   `json:"text"`
				Refs     []string `json:"refs"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			text, err := field("text", in.Text, true, maxFindingChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			headline, err := field("headline", oneLine(in.Headline), true, store.MaxHeadline)
			if err != nil {
				// After its run's last call it cannot try again: the fact counts
				// for more than its headline.
				if a.cap == 0 || a.callsLeft() > 0 {
					return tool.Errorf(err.Error())
				}
				headline = ""
			}
			if len(in.Refs) > maxRefsPerCall {
				return tool.Errorf(fmt.Sprintf("refs has %d ids; the limit is %d", len(in.Refs), maxRefsPerCall))
			}
			refs := []string{}
			for _, r := range in.Refs {
				id, ok := normID("T", r)
				if !ok {
					id, ok = normID("F", r)
				}
				if !ok {
					return tool.Errorf(fmt.Sprintf("ref %q is not a task or finding id like T3 or F2", r))
				}
				refs = append(refs, id)
			}
			refsJSON, _ := json.Marshal(refs)
			f, err := b.DB.PostFinding(ctx, store.Finding{SessionID: b.SessionID, TaskID: a.TaskID, Text: text, Headline: headline, RefsJSON: string(refsJSON)}, a.actor())
			if err != nil {
				return modelError(err)
			}
			a.findings.Add(1)
			if b.OnFinding != nil {
				b.OnFinding()
			}
			return tool.Text(fmt.Sprintf("Posted finding %s.", f.ID))
		})
}

func (b *Board) completeTaskTool(a *Agent) tool.CoreTool {
	return boardTool("complete_task", "Finish your task: status \"done\" with the result, or \"failed\" with the reason. Call it once, at the end.",
		object(map[string]any{
			"status": map[string]any{"type": "string", "enum": []string{store.TaskDone, store.TaskFailed}},
			"result": str(fmt.Sprintf("The answer to your task, or why it failed (at most %d characters)", maxResultChars)),
			"used":   usesProp("Optional ids of the findings of other tasks that you relied on, e.g. [\"F3\"]"),
		}, "status", "result"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Status string   `json:"status"`
				Result string   `json:"result"`
				Used   []string `json:"used"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			status := strings.ToLower(strings.TrimSpace(in.Status))
			if status != store.TaskDone && status != store.TaskFailed {
				return tool.Errorf(fmt.Sprintf("status must be %q or %q, got %q", store.TaskDone, store.TaskFailed, in.Status))
			}
			result, err := field("result", in.Result, true, maxResultChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			if a.TaskID == "" {
				return tool.Errorf("you have no task to complete")
			}
			used, unknown, err := b.findingIDs(ctx, in.Used, a.TaskID)
			if err != nil {
				return modelError(err)
			}
			if _, err := b.DB.CompleteTask(ctx, b.SessionID, a.TaskID, a.Name, status, result, used, a.actor()); err != nil {
				if errors.Is(err, store.ErrTaskState) {
					return tool.Errorf(fmt.Sprintf("task %s can no longer be completed by you (%s). Stop work and reply with one short line.",
						a.TaskID, strings.ReplaceAll(err.Error(), "store: ", "")))
				}
				return modelError(err)
			}
			a.reportedAt.Store(a.calls.Load() + 1)
			a.completed.Store(true)
			return tool.Text(fmt.Sprintf("Task %s recorded as %s.%s Reply with one short line and make no further tool call.", a.TaskID, status, notFindings("used", unknown)))
		})
}

func (b *Board) finishGoalTool(a *Agent) tool.CoreTool {
	desc := "Declare the goal met and give the final answer. This ends the session."
	if b.Config.GoalDecider == DeciderReviewer {
		desc = "Propose that the goal is met and give the final answer. A reviewer checks it; if rejected you are woken again with the reason."
	}
	desc += " Every task should be done, failed or dropped first: the task states on the board are what counts, not what a result or finding says. " +
		"If tasks are still open, waiting or being worked on, the call is refused and names them, unless you set abandon_remaining to true, " +
		"which stops them and marks them abandoned."
	return boardTool("finish_goal", desc, object(map[string]any{
		"summary": str(fmt.Sprintf("The final answer to the goal, written for the person who set it (at most %d characters)", maxSummaryChars)),
		"abandon_remaining": map[string]any{"type": "boolean", "description": "Only when you decide to finish while tasks are still open, waiting or " +
			"being worked on: true stops them and marks them abandoned. Leave it out otherwise."},
		"answered": map[string]any{"type": "boolean", "description": "false when the answer is that the goal could not be answered " +
			"(for example the file or the fact was not found). Leave it out when the answer answers the goal."},
		"uses": usesProp("The ids of the findings the answer rests on, e.g. [\"F3\", \"F8\"]"),
	}, "summary"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
		var in struct {
			Summary          string   `json:"summary"`
			AbandonRemaining bool     `json:"abandon_remaining"`
			Answered         *bool    `json:"answered"`
			Uses             []string `json:"uses"`
		}
		if err := decode(raw, &in); err != nil {
			return tool.Errorf(err.Error())
		}
		summary, err := field("summary", in.Summary, true, maxSummaryChars)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		b.goal.mu.Lock()
		if b.goal.proposed {
			b.goal.mu.Unlock()
			return tool.Errorf("finish_goal was already called; reply with one short line and make no further tool call")
		}
		b.goal.mu.Unlock()
		uses, unknown, err := b.findingIDs(ctx, in.Uses, "")
		if err != nil {
			return modelError(err)
		}
		tasks, err := b.DB.SessionTasks(ctx, b.SessionID)
		if err != nil {
			return modelError(err)
		}
		var remaining []store.Task
		for _, t := range tasks {
			if t.Status == store.TaskOpen || t.Status == store.TaskClaimed || t.Status == store.TaskWaiting {
				remaining = append(remaining, t)
			}
		}
		if len(remaining) > 0 && !in.AbandonRemaining {
			return tool.Errorf(fmt.Sprintf("refused: these tasks are not finished, by the board's own record: %s. "+
				"The task states are authoritative, whatever a result or finding claims. Either stop now and wait for them (you are woken when they finish), "+
				"or, if the goal is met without them, call finish_goal again with abandon_remaining: true to stop them and mark them abandoned.",
				remainingText(remaining)))
		}
		var abandoned []string
		for _, t := range remaining {
			why := fmt.Sprintf("abandoned: %s finished the goal while this task was still %s", a.Name, taskStateWord(t))
			dt, err := b.DB.DropTask(ctx, b.SessionID, t.ID, why, a.actor())
			if err != nil {
				if errors.Is(err, store.ErrTaskState) {
					continue // it finished meanwhile
				}
				return modelError(err)
			}
			abandoned = append(abandoned, t.ID)
			a.dropped.Add(1)
			if b.OnTaskDropped != nil {
				b.OnTaskDropped(dt)
			}
		}
		b.goal.mu.Lock()
		if b.goal.proposed {
			b.goal.mu.Unlock()
			return tool.Errorf("finish_goal was already called; reply with one short line and make no further tool call")
		}
		typ := EventGoalFinished
		if b.Config.GoalDecider == DeciderReviewer {
			typ = EventGoalProposed
		}
		evData := map[string]any{"summary": summary}
		if len(abandoned) > 0 {
			evData["abandoned"] = abandoned
		}
		noAnswer := in.Answered != nil && !*in.Answered
		if noAnswer {
			evData["answered"] = false
		}
		if uses != nil {
			evData["uses"] = uses
		}
		data, _ := json.Marshal(evData)
		if _, err := b.DB.AppendEvent(ctx, store.Event{SessionID: b.SessionID, RunID: a.RunID, Agent: a.Name, Type: typ, DataJSON: string(data)}); err != nil {
			b.goal.mu.Unlock()
			return modelError(err)
		}
		b.goal.proposed, b.goal.summary, b.goal.by, b.goal.verdict, b.goal.reason, b.goal.noAnswer = true, summary, a.Name, "", "", noAnswer
		b.goal.mu.Unlock()
		a.finishCall.Store(true)
		if typ == EventGoalProposed {
			return tool.Text("Submitted to the reviewer." + notFindings("uses", unknown) + " Reply with one short line and make no further tool call.")
		}
		return tool.Text("The goal is recorded as met and the session will end." + notFindings("uses", unknown) + " Reply with one short line and make no further tool call.")
	})
}

func (b *Board) verdictTool(a *Agent, approve bool) tool.CoreTool {
	name, desc, typ, word := "reject_goal", "Reject the proposed final answer, saying exactly what is missing or wrong.", EventGoalRejected, "rejected"
	if approve {
		name, desc, typ, word = "approve_goal", "Accept the proposed final answer: the goal is met.", EventGoalApproved, "approved"
	}
	props := map[string]any{"reason": str("Why, with reference to the goal and the board")}
	if approve {
		props["answers_goal"] = map[string]any{"type": "boolean", "description": "false when the answer you accept says the goal could not be answered " +
			"(for example the file or the fact was not found): it is then recorded as no_answer, not as the goal met. Leave it out when the answer answers the goal."}
	}
	return boardTool(name, desc, object(props, "reason"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
		var in struct {
			Reason      string `json:"reason"`
			AnswersGoal *bool  `json:"answers_goal"`
		}
		if err := decode(raw, &in); err != nil {
			return tool.Errorf(err.Error())
		}
		reason, err := field("reason", in.Reason, true, maxReasonChars)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		b.goal.mu.Lock()
		defer b.goal.mu.Unlock()
		if !b.goal.proposed {
			return tool.Errorf("there is no proposal to review")
		}
		if b.goal.verdict != "" {
			return tool.Errorf("you already gave a verdict; reply with one short line and make no further tool call")
		}
		evData := map[string]any{"reason": reason}
		if approve && in.AnswersGoal != nil {
			evData["answers_goal"] = *in.AnswersGoal
		}
		data, _ := json.Marshal(evData)
		if _, err := b.DB.AppendEvent(ctx, store.Event{SessionID: b.SessionID, RunID: a.RunID, Agent: a.Name, Type: typ, DataJSON: string(data)}); err != nil {
			return modelError(err)
		}
		b.goal.verdict, b.goal.reason = word, reason
		if approve && in.AnswersGoal != nil {
			b.goal.noAnswer = !*in.AnswersGoal // the reviewer's reading wins
		}
		a.verdict.Store(true)
		return tool.Text(fmt.Sprintf("Recorded: %s. Reply with one short line and make no further tool call.", word))
	})
}

// remainingText names unfinished tasks for finish_goal's refusal.
func remainingText(ts []store.Task) string {
	var parts []string
	for _, t := range ts {
		parts = append(parts, fmt.Sprintf("%s %q (%s)", t.ID, clipText(t.Title, 80), taskStateWord(t)))
	}
	return strings.Join(parts, ", ")
}

// taskStateWord is a task's state in plain words, with its worker.
func taskStateWord(t store.Task) string {
	switch t.Status {
	case store.TaskClaimed:
		if t.ClaimedBy != "" {
			return "in progress (" + t.ClaimedBy + ")"
		}
		return "in progress"
	case store.TaskWaiting:
		return "waiting for the person"
	}
	return t.Status
}

// Caps on ask_person and check_criterion inputs.
const maxEvidenceChars = 500

func (b *Board) decisionWait() time.Duration {
	w := time.Duration(b.Config.Escalation.DecisionWait)
	if w <= 0 {
		w = DefaultDecisionWait
	}
	return w
}

// waitUntil is the waiting limit of a decision asked now: zero (held for
// the person, no time limit) under the hold setting.
func (b *Board) waitUntil() time.Time {
	if b.Config.Escalation.Hold() {
		return time.Time{}
	}
	return time.Now().Add(b.decisionWait())
}

// askTool is ask_person: an agent puts a choice the brief does not settle
// to the person. The question is stored as data and shown to the person as
// text; the agent cannot answer it, and nothing it says is run.
func (b *Board) askTool(a *Agent) tool.CoreTool {
	wait := b.decisionWait()
	hold := b.Config.Escalation.Hold()
	props := map[string]any{
		"question": str(fmt.Sprintf("The question, standing on its own: what must be decided and why it matters (at most %d characters)", store.MaxDecisionQuestion)),
		"options": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": fmt.Sprintf("2 to %d short, distinct answers to choose from, one line each", store.MaxDecisionOptions)},
		"default": str("The option you would choose; it applies if nobody answers in time. Must be one of the options."),
	}
	desc := fmt.Sprintf("Ask the person who set the goal to decide something the brief does not settle and that changes the work. "+
		"Give 2 to %d short options and your default, which applies if nobody answers within %s. "+
		"Use it rarely, for a real choice only: never for something you can find out with your tools or decide from the brief.", store.MaxDecisionOptions, wait)
	if hold {
		props["default"] = str("The option you would choose, shown to the person as your suggestion. Must be one of the options. " +
			"It does not apply by itself: the question waits for the person's answer.")
		desc = fmt.Sprintf("Ask the person who set the goal to decide something the brief does not settle and that changes the work. "+
			"Give 2 to %d short options and your suggested default. The question waits for the person's answer with no time limit "+
			"(they may answer much later). Use it rarely, for a real choice only: never for something you can find out with your tools or decide from the brief.", store.MaxDecisionOptions)
	}
	kind := KindWorkerQuestion
	if a.Role == RolePlanner {
		kind = KindPlannerQuestion
		props["task_id"] = str("Optional: the id of an OPEN task the question concerns, e.g. T3. That task is paused until the answer, and the worker who takes it then sees the answer.")
		desc += " Without task_id the question is about the whole plan: you are woken with the answer."
	} else {
		desc += " Your task is paused until the answer; a worker then resumes it with the answer in front of it."
	}
	return boardTool("ask_person", desc, object(props, "question", "options", "default"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
		var in struct {
			Question string   `json:"question"`
			Options  []string `json:"options"`
			Default  string   `json:"default"`
			TaskID   string   `json:"task_id"`
		}
		if err := decode(raw, &in); err != nil {
			return tool.Errorf(err.Error())
		}
		question, err := field("question", in.Question, true, store.MaxDecisionQuestion)
		if err != nil {
			return tool.Errorf(err.Error())
		}
		opts, def, err := store.CheckDecisionOptions(in.Options, in.Default)
		if err != nil {
			return modelError(err)
		}
		if a.asked.Load() {
			return tool.Errorf("you have already asked the person a question in this run; carry on with what does not depend on it, or stop")
		}
		d := store.Decision{SessionID: b.SessionID, Kind: kind, Question: question, Options: opts, Default: def,
			WaitUntil: b.waitUntil()}
		worker := ""
		switch {
		case a.Role != RolePlanner:
			if a.TaskID == "" {
				return tool.Errorf("you have no task to ask about")
			}
			d.TaskID, worker = a.TaskID, a.Name
		case strings.TrimSpace(in.TaskID) != "":
			id, ok := normID("T", in.TaskID)
			if !ok {
				return tool.Errorf(fmt.Sprintf("task_id %q is not a task id like T3", in.TaskID))
			}
			d.TaskID = id
		}
		d, err = b.DB.AskDecision(ctx, d, worker, a.actor())
		if err != nil {
			return modelError(err)
		}
		a.asked.Store(true)
		if b.OnDecision != nil {
			b.OnDecision(d)
		}
		if hold {
			switch {
			case a.Role != RolePlanner:
				return tool.Text(fmt.Sprintf("Recorded as decision %s. Your task %s is paused until the person answers (there is no time limit). "+
					"A worker will resume it with the answer. Stop now: reply with one short line and make no further tool call.", d.ID, d.TaskID))
			case d.TaskID != "":
				return tool.Text(fmt.Sprintf("Recorded as decision %s. Task %s is paused until the person answers (there is no time limit). "+
					"Carry on with anything that does not depend on it, then stop.", d.ID, d.TaskID))
			}
			return tool.Text(fmt.Sprintf("Recorded as decision %s. You will be woken with the answer when the person gives it (there is no time limit). "+
				"Carry on with anything that does not depend on it, then stop.", d.ID))
		}
		if a.Role != RolePlanner {
			return tool.Text(fmt.Sprintf("Recorded as decision %s. Your task %s is paused until the person answers, or for at most %s, "+
				"after which your default %q applies. A worker will resume it with the answer. Stop now: reply with one short line and make no further tool call.",
				d.ID, d.TaskID, wait, def))
		}
		if d.TaskID != "" {
			return tool.Text(fmt.Sprintf("Recorded as decision %s. Task %s is paused until the person answers, or for at most %s (then %q applies). "+
				"Carry on with anything that does not depend on it, then stop.", d.ID, d.TaskID, wait, def))
		}
		return tool.Text(fmt.Sprintf("Recorded as decision %s. You will be woken with the answer, or with your default %q after %s if nobody answers. "+
			"Carry on with anything that does not depend on it, then stop.", d.ID, def, wait))
	})
}

// Criterion verdicts the reviewer may give.
const (
	VerdictMet        = "met"
	VerdictNotMet     = "not met"
	VerdictCannotTell = "cannot tell"
)

// CriterionLabel is the assessment label of a reviewer's verdict on
// criterion n (1-based).
func CriterionLabel(n int, verdict string) string { return fmt.Sprintf("criterion %d: %s", n, verdict) }

// checkCriterionTool records the reviewer's verdict on one success
// criterion as an assessment of the session. It is a check, not a score:
// a verdict word and one sentence of evidence, nothing computed from it.
func (b *Board) checkCriterionTool(a *Agent) tool.CoreTool {
	n := len(b.Config.SuccessCriteria)
	return boardTool("check_criterion", fmt.Sprintf("Record your verdict on one success criterion (numbered 1 to %d in your checklist): "+
		"met, not met, or cannot tell, with one sentence of evidence from the board or the material. Call it once for each criterion.", n),
		object(map[string]any{
			"criterion": map[string]any{"type": "integer", "description": fmt.Sprintf("The criterion's number, 1 to %d", n)},
			"verdict":   map[string]any{"type": "string", "enum": []string{VerdictMet, VerdictNotMet, VerdictCannotTell}},
			"evidence":  str(fmt.Sprintf("One sentence: why, with where you saw it (at most %d characters)", maxEvidenceChars)),
		}, "criterion", "verdict", "evidence"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Criterion int    `json:"criterion"`
				Verdict   string `json:"verdict"`
				Evidence  string `json:"evidence"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			if in.Criterion < 1 || in.Criterion > n {
				return tool.Errorf(fmt.Sprintf("criterion must be 1 to %d, got %d", n, in.Criterion))
			}
			verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
			if verdict != VerdictMet && verdict != VerdictNotMet && verdict != VerdictCannotTell {
				return tool.Errorf(fmt.Sprintf("verdict must be %q, %q or %q, got %q", VerdictMet, VerdictNotMet, VerdictCannotTell, in.Verdict))
			}
			evidence, err := field("evidence", in.Evidence, true, maxEvidenceChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			a.checkedMu.Lock()
			defer a.checkedMu.Unlock()
			if a.checked[in.Criterion] {
				return tool.Errorf(fmt.Sprintf("you already recorded a verdict on criterion %d", in.Criterion))
			}
			if _, err := b.DB.AddAssessment(ctx, store.Assessment{
				Subject:    store.Subject{Kind: store.SubjectSession, SessionID: b.SessionID},
				AuthorKind: store.AuthorReviewer, Author: "reviewer run " + a.RunID,
				Label: CriterionLabel(in.Criterion, verdict), Body: evidence,
			}); err != nil {
				return modelError(err)
			}
			if a.checked == nil {
				a.checked = map[int]bool{}
			}
			a.checked[in.Criterion] = true
			return tool.Text(fmt.Sprintf("Recorded: criterion %d %s.", in.Criterion, verdict))
		})
}
