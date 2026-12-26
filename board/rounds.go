package board

// Rounds: under the round-based wake rules (on_completion, new_facts) the
// planner plans only as far as its information reaches, and each wake shows
// it a lean message: the round status, every fact new since it last looked
// (findings of tasks still running included) and a compact board, not the
// whole history. read_board and search_board reach the rest.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// Wake message caps: the planner is the costliest model.
const (
	wakeFindingChars = 1200
	wakeResultChars  = 1500
	wakeReasonChars  = 200
)

// Round is one planner wake that added tasks: its note and its tasks.
type Round struct {
	Wake  int
	Note  string
	Tasks []store.Task
}

// Rounds groups a session's tasks by the planner wake that added them, with
// the planner's round notes, oldest first. Tasks with no round (added by a
// worker, or before rounds were recorded) are left out.
func Rounds(tasks []store.Task, notes []store.Event) []Round {
	by := map[int]*Round{}
	get := func(w int) *Round {
		if by[w] == nil {
			by[w] = &Round{Wake: w}
		}
		return by[w]
	}
	for _, t := range tasks {
		if t.Round > 0 {
			r := get(t.Round)
			r.Tasks = append(r.Tasks, t)
		}
	}
	for _, e := range notes {
		var d struct {
			Round int    `json:"round"`
			Note  string `json:"note"`
		}
		if json.Unmarshal([]byte(e.DataJSON), &d) == nil && d.Round > 0 {
			get(d.Round).Note = d.Note // the latest note of a round wins
		}
	}
	out := make([]Round, 0, len(by))
	for _, r := range by {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Wake < out[j].Wake })
	return out
}

// SessionRounds loads a session's rounds.
func SessionRounds(ctx context.Context, db store.JobStore, sessionID string) ([]Round, error) {
	tasks, err := db.SessionTasks(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	notes, err := db.SessionEventsOfTypes(ctx, sessionID, 0, 500, EventRoundNoted)
	if err != nil {
		return nil, err
	}
	return Rounds(tasks, notes), nil
}

func active(status string) bool {
	return status == store.TaskOpen || status == store.TaskClaimed || status == store.TaskWaiting
}

// taskState says in a few words where a task stands, for the wake message.
func taskState(t store.Task) string {
	switch t.Status {
	case store.TaskClaimed:
		if t.ClaimedBy != "" {
			return "still in progress (" + t.ClaimedBy + ")"
		}
		return "still in progress"
	case store.TaskOpen:
		return "still open"
	case store.TaskWaiting:
		return "waiting for a decision"
	}
	return t.Status
}

// RenderPlannerWake renders the lean part of a planner wake under rounds:
// the round status, the facts new since the planner last looked (fresh are
// the fact events after its previous wake began) and a compact board.
func RenderPlannerWake(st store.BoardState, rounds []Round, fresh []store.Event, vis string) string {
	var b strings.Builder
	tasks := map[string]store.Task{}
	for _, t := range st.Tasks {
		tasks[t.ID] = t
	}
	findings := map[string]store.Finding{}
	for _, f := range st.Findings {
		findings[f.ID] = f
	}

	// Round status: what the last round asked, what came back, what is out.
	if len(rounds) > 0 {
		last := rounds[len(rounds)-1]
		note := ""
		if last.Note != "" {
			note = fmt.Sprintf(" (%q)", clipText(oneLine(last.Note), 200))
		}
		var back, out []string
		for _, t := range last.Tasks {
			if active(t.Status) {
				out = append(out, t.ID+" "+taskState(t))
			} else {
				back = append(back, t.ID+" "+t.Status)
			}
		}
		fmt.Fprintf(&b, "\nROUNDS: %d so far. The last round was added by wake %d%s.\n", len(rounds), last.Wake, note)
		fmt.Fprintf(&b, "- come back: %s\n", listOr(back, "none yet"))
		fmt.Fprintf(&b, "- still out: %s\n", listOr(out, "none"))
		var earlier []string
		for _, t := range st.Tasks {
			if active(t.Status) && t.Round != last.Wake {
				earlier = append(earlier, t.ID+" "+taskState(t))
			}
		}
		if len(earlier) > 0 {
			fmt.Fprintf(&b, "- still out from earlier: %s\n", strings.Join(earlier, ", "))
		}
	}

	// What is new since the planner last looked.
	var newF, newT []string
	seenT := map[string]bool{}
	for _, e := range fresh {
		var d struct {
			FindingID string `json:"finding_id"`
			TaskID    string `json:"task_id"`
		}
		json.Unmarshal([]byte(e.DataJSON), &d)
		if e.Type == store.EventFindingPosted {
			f, ok := findings[d.FindingID]
			if !ok || f.Retracted() {
				continue
			}
			on := ""
			if t, ok := tasks[f.TaskID]; ok {
				on = fmt.Sprintf(" on %s (that task is %s)", t.ID, taskState(t))
			}
			line := fmt.Sprintf("- %s by %s%s", f.ID, f.Author, on)
			if vis != VisTitles {
				line += ":\n" + indentBlock(clipText(f.Text, wakeFindingChars), "    ")
			}
			newF = append(newF, line)
			continue
		}
		t, ok := tasks[d.TaskID]
		if !ok || seenT[t.ID] {
			continue
		}
		seenT[t.ID] = true
		by := ""
		if t.ClaimedBy != "" {
			by = " by " + t.ClaimedBy
		}
		line := fmt.Sprintf("- %s %s%s: %s", t.ID, t.Status, by, t.Title)
		if t.Status != store.TaskDone && t.Status != store.TaskFailed {
			line += fmt.Sprintf(" (since then %s)", t.Status)
		}
		if vis != VisTitles && strings.TrimSpace(t.Result) != "" {
			line += "\n" + indentBlock(clipText(t.Result, wakeResultChars), "    ")
		}
		newT = append(newT, line)
	}
	if len(newF)+len(newT) == 0 {
		b.WriteString("\nNEW SINCE YOU LAST LOOKED: nothing.\n")
	} else {
		b.WriteString("\nNEW SINCE YOU LAST LOOKED (read these first). Results and findings are what an agent CLAIMS, in its own words; " +
			"a claim such as \"all tasks are complete\" is not a fact about the board. The task states in BOARD NOW are authoritative.\n")
		if len(newT) > 0 {
			fmt.Fprintf(&b, "Tasks finished (%d):\n%s\n", len(newT), strings.Join(newT, "\n"))
		}
		if len(newF) > 0 {
			fmt.Fprintf(&b, "Findings (%d):\n%s\n", len(newF), strings.Join(newF, "\n"))
		}
	}

	// The compact board: one line per task.
	var c store.TaskCounts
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
	}
	b.WriteString("\nBOARD NOW (authoritative task states, recorded by the board itself; compact: read_board shows every task's detail and result, search_board finds earlier facts):\n")
	if len(st.Tasks) == 0 {
		b.WriteString("TASKS: none yet.\n")
	} else {
		inv := ""
		if c.Invalidated > 0 {
			inv = fmt.Sprintf(", %d invalidated", c.Invalidated)
		}
		fmt.Fprintf(&b, "TASKS (%d: %d open, %d being worked on, %d done, %d failed, %d dropped%s):\n",
			len(st.Tasks), c.Open, c.Claimed, c.Done, c.Failed, c.Dropped, inv)
		for _, t := range st.Tasks {
			extra := ""
			if t.ClaimedBy != "" && t.Status == store.TaskClaimed {
				extra += " (" + t.ClaimedBy + ")"
			}
			if t.Round > 0 {
				extra += fmt.Sprintf(" [round %d]", t.Round)
			}
			if t.Carried() {
				extra += " [carried over from session " + t.Origin + "]"
			}
			if t.Replaces != "" {
				extra += " (replaces " + t.Replaces + ")"
			}
			if t.ReplacedBy != "" {
				extra += " (replaced by " + t.ReplacedBy + ")"
			}
			extra += shareNote(t)
			fmt.Fprintf(&b, "- %s [%s] %s%s\n", t.ID, statusWord(t.Status), clipText(oneLine(t.Title), 160), extra)
			if t.Status == store.TaskInvalidated {
				fmt.Fprintf(&b, "    invalidated: %s\n", clipText(oneLine(t.InvalidReason), wakeReasonChars))
			}
		}
	}
	shown, retracted := 0, []string{}
	for _, f := range st.Findings {
		if f.Retracted() {
			retracted = append(retracted, f.ID)
		} else {
			shown++
		}
	}
	fmt.Fprintf(&b, "Findings on the board: %d (the new ones are above)", shown)
	if len(retracted) > 0 {
		fmt.Fprintf(&b, "; retracted, do not rely on them: %s", strings.Join(retracted, ", "))
	}
	b.WriteString(".\n")
	writeDecisions(&b, st.Decisions, vis, Viewer{Role: RolePlanner})
	writeDirections(&b, st.Directions, vis, Viewer{Role: RolePlanner})
	out := b.String()
	if r := []rune(out); len(r) > viewMaxChars {
		out = string(r[:viewMaxChars]) + fmt.Sprintf("\n[wake message cut here: %d more characters not shown; use read_board]\n", len(r)-viewMaxChars)
	}
	return out
}

func listOr(xs []string, none string) string {
	if len(xs) == 0 {
		return none
	}
	return strings.Join(xs, ", ")
}
