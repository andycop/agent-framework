package board

// The board as shared facts: the planner amends the plan by invalidating a
// task (optionally with a replacement) and retracts a finding that later
// facts show to be wrong; every agent can search what is already known.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/store"
)

// Search bounds: a search result goes into a model's context.
const (
	maxQueryChars     = 300
	searchMaxMatches  = 5
	searchSnippetChar = 400
)

// invalidateTaskTool is the planner's preferred way to amend or cancel a
// task: the task is marked invalidated with the reason and the wake that
// did it, a worker on it is stopped, and an optional replacement is posted
// at once, linked both ways.
func (b *Board) invalidateTaskTool(a *Agent) tool.CoreTool {
	replacement := func(required ...string) map[string]any {
		return object(map[string]any{
			"title":  str(fmt.Sprintf("Short title of the replacement task (at most %d characters)", maxTitleChars)),
			"detail": str(fmt.Sprintf("What the worker should look at and what to report (at most %d characters)", maxDetailChars)),
			"calls":  callsProp(),
			"scope":  scopeProp(),
			"uses":   usesProp("Optional ids of the findings the replacement builds on, e.g. [\"F3\"]"),
		}, required...)
	}
	schema := func(replacement map[string]any) map[string]any {
		return object(map[string]any{
			"task_id":     str("Id of the task to invalidate, e.g. T2"),
			"reason":      str("Why it no longer holds, in one or two sentences"),
			"replacement": replacement,
		}, "task_id", "reason")
	}
	return boardToolChecked("invalidate_task", "Invalidate a task whose premise or result no longer holds, and optionally post the task that replaces it. "+
		"A worker on the task is stopped and its result does not count as the task's answer; its findings stay on the board, marked as from an "+
		"invalidated task (retract one with retract_finding if it is wrong). Works on open, in-progress, waiting, done and failed tasks. "+
		"This is the way to change or cancel a task: give the replacement a full title and detail, and its own calls (what the old task did not use comes back first).",
		schema(replacement("title", "calls")), schema(replacement("title")), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				TaskID      string `json:"task_id"`
				Reason      string `json:"reason"`
				Replacement *struct {
					Title  string   `json:"title"`
					Detail string   `json:"detail"`
					Calls  *int     `json:"calls"`
					Scope  string   `json:"scope"`
					Uses   []string `json:"uses"`
				} `json:"replacement"`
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
			var repl *store.Task
			if in.Replacement != nil {
				title, err := field("replacement.title", in.Replacement.Title, true, maxTitleChars)
				if err != nil {
					return tool.Errorf(err.Error())
				}
				detail, err := field("replacement.detail", in.Replacement.Detail, false, maxDetailChars)
				if err != nil {
					return tool.Errorf(err.Error())
				}
				if _, done := b.Proposal(); done && b.Config.GoalDecider == DeciderPlanner {
					return tool.Errorf("the goal has already been finished; no more tasks can be added")
				}
				if err := b.roundRoom(a); err != nil {
					return tool.Errorf(err.Error())
				}
				scope, err := resolveScope(b.Config.Root, b.Config.RootWithin, in.Replacement.Scope)
				if err != nil {
					return tool.Errorf("replacement." + err.Error())
				}
				uses, unknown, err := b.findingIDs(ctx, in.Replacement.Uses, "")
				if err != nil {
					return modelError(err)
				}
				if len(unknown) > 0 {
					return tool.Errorf(fmt.Sprintf("replacement.uses names %s, which is not a finding on the board; nothing was changed", strings.Join(unknown, ", ")))
				}
				b.workMu.Lock()
				defer b.workMu.Unlock()
				if err := b.checkShare(ctx, a, "replacement.calls", in.Replacement.Calls, id); err != nil {
					return modelError(err)
				}
				repl = &store.Task{Title: title, Detail: detail, Round: a.Wake, Calls: *in.Replacement.Calls, Scope: scope.stored(), Uses: uses}
			}
			by := a.Name
			if a.Wake > 0 {
				by = fmt.Sprintf("%s wake %d", a.Name, a.Wake)
			}
			old, added, err := b.DB.InvalidateTask(ctx, b.SessionID, id, reason, by, repl, b.Config.Limits.MaxTasks, a.actor())
			if err != nil {
				return modelError(err)
			}
			a.invalidated.Add(1)
			if b.OnTaskDropped != nil {
				b.OnTaskDropped(old) // stops a worker on it, through the drop path
			}
			if added.ID == "" {
				return tool.Text(fmt.Sprintf("Invalidated task %s.", old.ID))
			}
			a.added.Add(1)
			if b.OnTasksAdded != nil {
				b.OnTasksAdded()
			}
			return tool.Text(fmt.Sprintf("Invalidated task %s; task %s replaces it: %s (%d calls).%s", old.ID, added.ID, added.Title, added.Calls, b.leftText(ctx)))
		})
}

// EventRoundNoted records the planner's note on what a round is to find
// out ({"round": wake, "note": text}).
const EventRoundNoted = "round_noted"

// maxRoundNoteChars caps a round note.
const maxRoundNoteChars = 500

// roundRoom refuses a new task from a planner wake that has already added
// the round's share under the round-based wake rules (the soft cap): the
// planner is told why and to wait for results. Other agents and the old
// rules are not capped per wake.
func (b *Board) roundRoom(a *Agent) error {
	if a.Role != RolePlanner || !b.Config.Rounds() {
		return nil
	}
	if n, cap := a.Added(), b.Config.Limits.MaxTasksPerWake; n >= cap {
		return fmt.Errorf("this wake has already added %d tasks, the most one round may add (max_tasks_per_wake %d). "+
			"Do not add more now: wait for their results. You are woken when tasks complete, and can then add the next round", n, cap)
	}
	return nil
}

// noteRoundTool lets the planner say what a round is to find out, so the
// plan's evolution can be read on the board.
func (b *Board) noteRoundTool(a *Agent) tool.CoreTool {
	return boardTool("note_round", "Say in one line what this round of tasks is to find out, e.g. \"round 1: find which files set the ports\". "+
		"Call it once per wake in which you add tasks.",
		object(map[string]any{
			"note": str(fmt.Sprintf("What this round is to find out (at most %d characters)", maxRoundNoteChars)),
		}, "note"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Note string `json:"note"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			note, err := field("note", in.Note, true, maxRoundNoteChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			data, _ := json.Marshal(map[string]any{"round": a.Wake, "note": note})
			if _, err := b.DB.AppendEvent(ctx, store.Event{SessionID: b.SessionID, RunID: a.RunID, Agent: a.Name, Type: EventRoundNoted, DataJSON: string(data)}); err != nil {
				return modelError(err)
			}
			return tool.Text(fmt.Sprintf("Noted for round %d.", a.Wake))
		})
}

// retractFindingTool lets the planner retract a finding later facts show to
// be wrong. It stays in the record, marked retracted, and leaves the other
// agents' views and search.
func (b *Board) retractFindingTool(a *Agent) tool.CoreTool {
	return boardTool("retract_finding", "Retract a finding that later facts show to be wrong. It stays in the record, marked retracted with your reason, "+
		"and no longer appears to the workers or in search_board.",
		object(map[string]any{
			"finding_id": str("Id of the finding, e.g. F4"),
			"reason":     str("Which fact shows it is wrong, e.g. \"F9 shows the count was 12, not 7\""),
		}, "finding_id", "reason"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				FindingID string `json:"finding_id"`
				Reason    string `json:"reason"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			id, ok := normID("F", in.FindingID)
			if !ok {
				return tool.Errorf(fmt.Sprintf("finding_id %q is not a finding id like F3", in.FindingID))
			}
			reason, err := field("reason", in.Reason, true, maxReasonChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			f, err := b.DB.RetractFinding(ctx, b.SessionID, id, reason, a.actor())
			if err != nil {
				return modelError(err)
			}
			a.retracted.Add(1)
			return tool.Text(fmt.Sprintf("Retracted finding %s.", f.ID))
		})
}

// searchBoardTool lets any agent ask what is already known before doing the
// work: findings, task results and the goal's answer that contain the
// query's words.
func (b *Board) searchBoardTool(a *Agent) tool.CoreTool {
	return boardTool("search_board", fmt.Sprintf("Search what the team already knows: findings, task results and the goal's answer "+
		"containing the words of your query. Returns at most %d matches, with ids, task, author and a short snippet. "+
		"Retracted findings are left out.", searchMaxMatches),
		object(map[string]any{
			"query": str("A few words to look for, e.g. \"timeout api.log\""),
		}, "query"), true, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				Query string `json:"query"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			q, err := field("query", in.Query, true, maxQueryChars)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			st, err := b.DB.GetBoard(ctx, b.SessionID)
			if err != nil {
				return modelError(err)
			}
			answers, err := b.DB.SessionEventsOfTypes(ctx, b.SessionID, 0, 50, EventGoalFinished, EventGoalProposed)
			if err != nil {
				return modelError(err)
			}
			return tool.Text(RenderSearch(q, SearchBoard(st, answers, q)))
		})
}

// SearchMatch is one search_board result.
type SearchMatch struct {
	Kind    string // "finding", "task result" or "goal answer"
	ID      string // F3, T2, or "answer"
	TaskID  string
	Author  string
	Snippet string
	Note    string // e.g. "from invalidated task T2"
	words   int
	order   int
}

// queryWords splits a query into lower-case words of two or more letters
// or digits, without repeats.
func queryWords(q string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_' && r != '-'
	}) {
		w = strings.Trim(w, ".-_")
		if len([]rune(w)) < 2 || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// SearchBoard finds the findings (not retracted), task results and goal
// answers that contain words of q. Matches with more of the query's words
// come first, then the most recent; at most searchMaxMatches.
func SearchBoard(st store.BoardState, answers []store.Event, q string) []SearchMatch {
	words := queryWords(q)
	if len(words) == 0 {
		return nil
	}
	invalid := map[string]bool{}
	for _, t := range st.Tasks {
		if t.Status == store.TaskInvalidated {
			invalid[t.ID] = true
		}
	}
	var ms []SearchMatch
	order := 0
	try := func(m SearchMatch, text string) {
		order++
		low := strings.ToLower(text)
		n, first := 0, -1
		for _, w := range words {
			if i := strings.Index(low, w); i >= 0 {
				n++
				if first < 0 || i < first {
					first = i
				}
			}
		}
		if n == 0 {
			return
		}
		m.words, m.order, m.Snippet = n, order, snippet(text, first)
		ms = append(ms, m)
	}
	for _, f := range st.Findings {
		if f.Retracted() {
			continue
		}
		m := SearchMatch{Kind: "finding", ID: f.ID, TaskID: f.TaskID, Author: f.Author}
		if invalid[f.TaskID] {
			m.Note = "from invalidated task " + f.TaskID
		}
		if f.Carried() {
			m.Note = joinNote(m.Note, "carried over from session "+f.Origin)
		}
		try(m, f.Text)
	}
	for _, t := range st.Tasks {
		if strings.TrimSpace(t.Result) == "" || (t.Status != store.TaskDone && t.Status != store.TaskFailed && t.Status != store.TaskInvalidated) {
			continue
		}
		m := SearchMatch{Kind: "task result", ID: t.ID, TaskID: t.ID, Author: t.ClaimedBy}
		switch t.Status {
		case store.TaskFailed:
			m.Note = "the task failed; this is why"
		case store.TaskInvalidated:
			m.Note = "the task was invalidated; this result is not its answer"
		}
		if t.Carried() {
			m.Note = joinNote(m.Note, "carried over from session "+t.Origin)
		}
		try(m, t.Title+": "+t.Result)
	}
	for _, e := range answers {
		var d struct {
			Summary string `json:"summary"`
		}
		if json.Unmarshal([]byte(e.DataJSON), &d) != nil || d.Summary == "" {
			continue
		}
		m := SearchMatch{Kind: "goal answer", ID: "answer", Author: e.Agent}
		if e.Type == EventGoalProposed {
			m.Note = "proposed to the reviewer"
		}
		try(m, d.Summary)
	}
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].words != ms[j].words {
			return ms[i].words > ms[j].words
		}
		return ms[i].order > ms[j].order
	})
	if len(ms) > searchMaxMatches {
		ms = ms[:searchMaxMatches]
	}
	return ms
}

// snippet cuts text to about searchSnippetChar characters around byte
// offset at, on one line.
func snippet(text string, at int) string {
	if at < 0 {
		at = 0
	}
	r := []rune(text)
	pos := len([]rune(text[:min(at, len(text))]))
	start := max(0, pos-searchSnippetChar/4)
	end := min(len(r), start+searchSnippetChar)
	out := oneLine(string(r[start:end]))
	if start > 0 {
		out = "..." + out
	}
	if end < len(r) {
		out += "..."
	}
	return out
}

// RenderSearch writes search matches as text for a model.
func RenderSearch(q string, ms []SearchMatch) string {
	if len(ms) == 0 {
		return fmt.Sprintf("Nothing on the board matches %q. If you establish it, post it as a finding.", q)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d match(es) for %q, best first:\n", len(ms), q)
	for _, m := range ms {
		where := ""
		if m.TaskID != "" && m.Kind != "task result" {
			where = " on " + m.TaskID
		}
		by := ""
		if m.Author != "" {
			by = " by " + m.Author
		}
		note := ""
		if m.Note != "" {
			note = " (" + m.Note + ")"
		}
		fmt.Fprintf(&b, "- %s %s%s%s%s: %s\n", m.Kind, m.ID, where, by, note, m.Snippet)
	}
	b.WriteString("Use read_board for the full text.")
	return b.String()
}

// factEvents are the facts a wake shows as new (and the new_facts rule
// wakes on): findings posted and tasks finished.
var factEvents = []string{store.EventFindingPosted, store.EventTaskCompleted, store.EventTaskAutoCompleted}
