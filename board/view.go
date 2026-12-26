package board

import (
	"fmt"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// View limits. A board view goes into a model's context, so every part of it
// is capped; a cut is always marked in the text.
const (
	viewDetailChars  = 1500
	viewResultChars  = 3000
	viewFindingChars = 3000
	viewMaxChars     = 40000
)

// Viewer is who a board view is rendered for.
type Viewer struct {
	Role   string
	Name   string
	TaskID string // a worker's own task; empty otherwise
}

// clipText cuts s to n characters, marking the cut.
func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf(" [... %d more characters not shown]", len(r)-n)
}

// indentBlock prefixes every line of s with pad.
func indentBlock(s, pad string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n")
}

// RenderBoard renders a board snapshot as text for an agent, showing what
// the visibility allows (see VisAll, VisOwn, VisTitles).
func RenderBoard(st store.BoardState, vis string, v Viewer) string {
	var b strings.Builder
	status := "running"
	if !st.Session.EndedAt.IsZero() {
		status = "ended, outcome " + st.Session.Outcome
	}
	fmt.Fprintf(&b, "Session %s (%s).\n", st.Session.ID, status)

	var c store.TaskCounts
	children := map[string][]store.Task{}
	byID := map[string]bool{}
	for _, t := range st.Tasks {
		byID[t.ID] = true
	}
	var roots []store.Task
	for _, t := range st.Tasks {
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
		if t.ParentTaskID != "" && byID[t.ParentTaskID] && t.ParentTaskID != t.ID {
			children[t.ParentTaskID] = append(children[t.ParentTaskID], t)
		} else {
			roots = append(roots, t)
		}
	}
	if len(st.Tasks) == 0 {
		b.WriteString("\nTASKS: none yet.\n")
	} else {
		inv := ""
		if c.Invalidated > 0 {
			inv = fmt.Sprintf(", %d invalidated", c.Invalidated)
		}
		fmt.Fprintf(&b, "\nTASKS (%d: %d open, %d being worked on, %d done, %d failed, %d dropped%s):\n",
			len(st.Tasks), c.Open, c.Claimed, c.Done, c.Failed, c.Dropped, inv)
		// A session given follow-on goals: tasks of earlier goals are
		// marked, so their results are read as what that goal needed.
		latest := 0
		for _, t := range st.Tasks {
			latest = max(latest, t.Goal)
		}
		if latest > 1 {
			fmt.Fprintf(&b, "(This session is on goal %d. Tasks marked [goal N] were added for an earlier goal; their results still hold.)\n", latest)
		}
		b.WriteString(carriedNote(st))
		seen := map[string]bool{}
		var walk func(t store.Task, depth int)
		walk = func(t store.Task, depth int) {
			if seen[t.ID] {
				return
			}
			seen[t.ID] = true
			if t.Goal > 0 && t.Goal < latest {
				t.Title = fmt.Sprintf("[goal %d] %s", t.Goal, t.Title)
			}
			if t.Carried() {
				t.Title = "[carried] " + t.Title
			}
			writeTask(&b, t, depth, vis, v)
			for _, ch := range children[t.ID] {
				walk(ch, depth+1)
			}
		}
		for _, t := range roots {
			walk(t, 0)
		}
		if c.Waiting > 0 {
			fmt.Fprintf(&b, "%d task(s) are waiting for the person to decide something (see DECISIONS); no one can take them until then.\n", c.Waiting)
		}
	}
	writeDecisions(&b, st.Decisions, vis, v)
	writeDirections(&b, st.Directions, vis, v)
	if vis != VisTitles {
		invalid := map[string]bool{}
		for _, t := range st.Tasks {
			if t.Status == store.TaskInvalidated {
				invalid[t.ID] = true
			}
		}
		var shown, retracted []store.Finding
		for _, f := range st.Findings {
			if f.Retracted() {
				retracted = append(retracted, f)
			} else {
				shown = append(shown, f)
			}
		}
		if len(shown) == 0 {
			b.WriteString("\nFINDINGS: none yet.\n")
		} else {
			fmt.Fprintf(&b, "\nFINDINGS (%d):\n", len(shown))
			for _, f := range shown {
				on := ""
				if f.TaskID != "" {
					on = " on " + f.TaskID
				}
				if invalid[f.TaskID] {
					on += " (from invalidated task " + f.TaskID + "; check it against later facts)"
				}
				if f.Carried() {
					on += " (carried over from session " + f.Origin + ")"
				}
				refs := ""
				if f.RefsJSON != "" && f.RefsJSON != "[]" {
					refs = " refs " + f.RefsJSON
				}
				fmt.Fprintf(&b, "- %s by %s%s%s:\n%s\n", f.ID, f.Author, on, refs, indentBlock(clipText(f.Text, viewFindingChars), "    "))
			}
		}
		// Retracted findings leave the other agents' views; the planner,
		// who retracts, sees one line each so it does not rely on them.
		if len(retracted) > 0 && v.Role == RolePlanner {
			fmt.Fprintf(&b, "\nRETRACTED FINDINGS (%d; do not rely on them):\n", len(retracted))
			for _, f := range retracted {
				fmt.Fprintf(&b, "- %s retracted: %s\n", f.ID, clipText(oneLine(f.RetractReason), 300))
			}
		}
	}
	out := b.String()
	if r := []rune(out); len(r) > viewMaxChars {
		out = string(r[:viewMaxChars]) + fmt.Sprintf("\n[board view cut here: %d more characters not shown]\n", len(r)-viewMaxChars)
	}
	return out
}

func writeTask(b *strings.Builder, t store.Task, depth int, vis string, v Viewer) {
	pad := strings.Repeat("  ", depth)
	owner := ""
	if t.ClaimedBy != "" {
		owner = " (" + t.ClaimedBy + ")"
	}
	mine := v.TaskID != "" && t.ID == v.TaskID
	label := ""
	if mine {
		label = " <- your task"
	}
	links := ""
	if t.Replaces != "" {
		links += " (replaces " + t.Replaces + ")"
	}
	if t.ReplacedBy != "" {
		links += " (replaced by " + t.ReplacedBy + ")"
	}
	if v.Role == RolePlanner {
		links += shareNote(t)
	}
	fmt.Fprintf(b, "%s- %s [%s]%s %s%s%s\n", pad, t.ID, statusWord(t.Status), owner, t.Title, links, label)
	if t.Status == store.TaskInvalidated {
		fmt.Fprintf(b, "%s    invalidated by %s because: %s\n", pad, t.InvalidBy, clipText(oneLine(t.InvalidReason), viewDetailChars))
	}
	full := vis == VisAll || mine
	if !full {
		return
	}
	if strings.TrimSpace(t.Detail) != "" {
		fmt.Fprintf(b, "%s    detail:\n%s\n", pad, indentBlock(clipText(t.Detail, viewDetailChars), pad+"      "))
	}
	if strings.TrimSpace(t.Result) != "" {
		word := "result"
		if t.Status == store.TaskDropped {
			word = "dropped because"
		}
		if t.AutoCompleted {
			word = "result (the worker's final reply; it did not call complete_task)"
		}
		if t.ResumedAfterCutOff {
			word = "result (the worker's final reply, resumed after a cut-off and joined; it did not call complete_task)"
		}
		if t.Status == store.TaskInvalidated {
			word = "result before it was invalidated (not the task's answer)"
		}
		fmt.Fprintf(b, "%s    %s:\n%s\n", pad, word, indentBlock(clipText(t.Result, viewResultChars), pad+"      "))
	}
}

func statusWord(s string) string {
	switch s {
	case store.TaskClaimed:
		return "being worked on"
	case store.TaskWaiting:
		return "waiting for a decision"
	}
	return s
}

// DecisionState says in words where a decision stands.
func DecisionState(d store.Decision) string {
	switch d.Status {
	case store.DecisionPending:
		if d.Held() {
			return "waiting for the person's answer, with no time limit"
		}
		return "waiting for the person's answer until " + d.WaitUntil.UTC().Format("15:04:05") + " UTC"
	case store.DecisionAnswered:
		if d.Changed() {
			var was []string
			for _, a := range d.Answers[:len(d.Answers)-1] {
				was = append(was, a.Answer)
			}
			return "answered by " + d.AnsweredBy + ", who had answered " + strings.Join(was, ", then ") + " before"
		}
		if d.Late() {
			return "its default applied when nobody answered in time; then answered late by " + d.AnsweredBy
		}
		return "answered by " + d.AnsweredBy
	case store.DecisionDefaulted:
		return "defaulted, nobody answered in time (the person can still answer it)"
	case store.DecisionCancelled:
		return "cancelled"
	}
	return d.Status
}

// writeDecisions lists a session's decisions needed. With titles
// visibility only those about the viewer's own task are shown.
func writeDecisions(b *strings.Builder, ds []store.Decision, vis string, v Viewer) {
	var shown []store.Decision
	for _, d := range ds {
		if vis == VisTitles && (v.TaskID == "" || !d.Concerns(v.TaskID)) {
			continue
		}
		shown = append(shown, d)
	}
	if len(shown) == 0 {
		return
	}
	fmt.Fprintf(b, "\nDECISIONS PUT TO THE PERSON (%d):\n", len(shown))
	for _, d := range shown {
		about := ""
		if d.TaskID != "" {
			about = " about " + d.TaskID
		}
		fmt.Fprintf(b, "- %s [%s], asked by %s%s:\n%s\n", d.ID, DecisionState(d), d.AskedBy, about, indentBlock(clipText(d.Question, viewDetailChars), "    "))
		if n := d.NeededBy(); len(d.Needs) > 0 && len(n) > 0 {
			fmt.Fprintf(b, "    needed by %s: %s\n", plural(len(n), "task"), strings.Join(n, ", "))
		}
		fmt.Fprintf(b, "    options: %s (default: %s)\n", strings.Join(d.Options, " | "), d.Default)
		switch d.Status {
		case store.DecisionAnswered:
			if d.Late() {
				fmt.Fprintf(b, "    answer: %s (given late; the default %q had applied first)\n", d.Answer, d.Default)
			} else {
				fmt.Fprintf(b, "    answer: %s\n", d.Answer)
			}
			if d.Note != "" {
				fmt.Fprintf(b, "    the person said:\n%s\n", indentBlock(clipText(d.Note, viewDetailChars), "      "))
			}
		case store.DecisionDefaulted:
			fmt.Fprintf(b, "    answer: %s (the default)\n", d.Answer)
		}
	}
}
