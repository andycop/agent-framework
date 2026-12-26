package board

// An event of a session in one line, for people.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// EventLines says what a session's events were, in words, and which task each
// was about. It is fed the events in order, since a run names its task once.
type EventLines struct {
	findings map[string]string // id -> its headline, or how it starts
	runs     map[string]string // run -> task
}

// NewEventLines takes the board the events are of, and the runs that worked on
// its tasks (task -> runs), for runs that began before the first event.
func NewEventLines(st store.BoardState, runs map[string]string) *EventLines {
	l := &EventLines{findings: map[string]string{}, runs: map[string]string{}}
	for run, task := range runs {
		l.runs[run] = task
	}
	for _, f := range st.Findings {
		l.findings[f.ID] = cmpOr(f.Headline, f.Text)
	}
	return l
}

// runIDs are the ids of runs that a reason may name: nothing a reader of the
// line can look up by them.
var runIDs = regexp.MustCompile(`(?:worker |planner )?run \d{8}-\d{6}\.\d+[-\w]*`)

// short is a text in one line of at most n characters.
func short(s string, n int) string {
	s = oneLine(runIDs.ReplaceAllString(s, "its run"))
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n-3])) + "..."
	}
	return s
}

// Line returns the task an event is about ("" for none) and what it was.
func (l *EventLines) Line(e store.Event) (task, line string) {
	x := map[string]any{}
	json.Unmarshal([]byte(e.DataJSON), &x)
	task = textOf(x["task_id"])
	if e.RunID != "" {
		if e.Type == store.EventTaskClaimed || e.Type == EventRunStarted {
			if task != "" {
				l.runs[e.RunID] = task
			}
		}
		if task == "" {
			task = l.runs[e.RunID]
		}
	}
	if line = short(l.words(e, x), 240); line == "" {
		line = strings.ReplaceAll(e.Type, "_", " ")
	}
	return task, cmpOr(line, "an event")
}

func textOf(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%v", v)
	}
	return ""
}

// tail puts a text after what an event was, when there is one.
func tail(sep, s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	return sep + s
}

// came is how a thing asked of the web or the box went, in words: one of three.
func came(x map[string]any, refused, failed, ok string) string {
	switch {
	case textOf(x["refused"]) != "":
		return refused
	case textOf(x["failed"]) != "" && textOf(x["failed"]) != "0":
		return failed
	}
	return ok
}

// tally lists the counts of an event that are not 0.
func tally(x map[string]any, keys ...string) string {
	var out []string
	for _, k := range keys {
		if n, _ := x[k].(float64); n > 0 {
			out = append(out, fmt.Sprintf("%.0f %s", n, k))
		}
	}
	return strings.Join(out, ", ")
}

func (l *EventLines) words(e store.Event, x map[string]any) string {
	s := func(k string) string { return textOf(x[k]) }
	n := func(k string) int { f, _ := x[k].(float64); return int(f) }
	or := func(k, none string) string { return cmpOr(s(k), none) }
	byWhom := tail(" by ", s("by"))
	why := func(k string) string { return tail(": ", short(s(k), 160)) }
	took := func() string {
		return (time.Duration(n("ms")) * time.Millisecond).Round(100 * time.Millisecond).String()
	}
	task := or("task_id", "a task")
	switch e.Type {
	case store.EventSessionCreated:
		if s("copied_from") != "" {
			return "made the session as a copy of another"
		}
		return "made the session"
	case store.EventSessionStarted:
		return "started the session"
	case store.EventSessionEnded:
		return "ended the session: " + strings.ReplaceAll(or("outcome", "done"), "_", " ") + tail(", ", s("detail"))
	case store.EventSessionGrouped:
		return "put the session in a group"
	case store.EventSessionParked:
		return "paused the session: it waits for the person"
	case store.EventSessionResumed:
		return "carried on with the session" + why("because")
	case store.EventSessionSeeded:
		return fmt.Sprintf("carried over %s and %s from another session", plural(n("findings"), "finding"), plural(n("tasks"), "task"))
	case store.EventDraftChanged:
		return "changed the draft" + byWhom
	case store.EventDraftRun:
		return "ran the draft" + byWhom
	case EventRunnerLaunched:
		return "started the program that runs the session"
	case store.EventRunnerResumed:
		return "started the program that runs the session again"
	case store.EventRunnerHeartbeat:
		return "is running"
	case store.EventStopRequested:
		return "asked the session to stop" + why("reason")
	case EventNote:
		return or("text", "left a note")
	case store.EventPriceNote:
		return or("note", "noted the price used")
	case EventLimitHit:
		return "reached a limit" + tail(": ", strings.ReplaceAll(cmpOr(s("detail"), s("limit")), "_", " "))
	case EventPlannerWoken:
		return fmt.Sprintf("woke the planner (wake %d)", n("wake")) + why("reason")
	case EventRunStarted:
		if s("role") == RolePlanner && x["closing"] == true {
			return "began the closing turn"
		}
		if s("task_id") != "" {
			return "began to work on " + task
		}
		return "began a turn"
	case EventRunEnded:
		end := "ended its turn"
		if s("task_id") != "" {
			end = "ended its turn on " + task
		}
		if r := s("reason"); r != "" && r != "completed" {
			end += " (" + strings.ReplaceAll(r, "_", " ") + ")"
		}
		return end + " after " + plural(n("calls"), "model call") + tail(": ", cmpOr(s("stop"), s("error")))
	case EventRoundNoted:
		return or("note", "noted what the round is to find out")
	case EventClosingStarted:
		return "gave the planner a closing turn to write its report"
	case EventClosingEnded:
		return or("note", "ended the closing turn")
	case EventContextTruncated:
		return "the model server seems to have cut the context"
	case EventReadShortened:
		of := ""
		if n("lines") > 0 {
			of = fmt.Sprintf(" of %d", n("lines"))
		}
		return fmt.Sprintf("read %s: shown lines %d to %d%s", or("path", "a file"), n("shown_from"), n("shown_to"), of)

	case store.EventTaskAdded:
		return "added " + task + tail(" in place of ", s("replaces")) + why("title")
	case store.EventTaskClaimed:
		return "took " + task
	case store.EventTaskReleased:
		return "put " + task + " back" + why("reason")
	case store.EventTaskCompleted:
		if s("status") == store.TaskFailed {
			if s("decision_id") != "" {
				return task + " was left failed (" + s("decision_id") + ")"
			}
			return "gave up on " + task
		}
		return "finished " + task
	case store.EventTaskAutoCompleted:
		return "finished " + task + ": its worker's last reply is the result"
	case store.EventTaskDropped:
		return "dropped " + task + why("reason")
	case store.EventTaskInvalidated:
		return "invalidated " + task + tail(", replaced by ", s("replaced_by")) + why("reason")
	case store.EventTaskWaiting:
		return "paused " + task + tail(" until there is an answer to ", s("decision_id"))
	case store.EventTaskReopened:
		return "opened " + task + " again" + tail(" after ", s("decision_id")) + why("reason")
	case store.EventTaskCallsRenewed:
		return fmt.Sprintf("gave %s %s for another attempt", task, plural(n("calls"), "more model call"))
	case store.EventFindingPosted:
		id := s("finding_id")
		return "posted " + cmpOr(id, "a finding") + tail(": ", short(cmpOr(s("headline"), l.findings[id]), 160))
	case store.EventFindingRetracted:
		return "retracted " + or("finding_id", "a finding") + why("reason")
	case store.EventReportUpdated:
		return fmt.Sprintf("wrote the report (version %d, %d characters)", n("version"), n("chars"))

	case store.EventDecisionNeeded:
		return "asked the person (" + or("decision_id", "a decision") + ")" + why("question")
	case store.EventDecisionAnswered:
		how := ""
		if x["late"] == true {
			how = " late"
		}
		said := fmt.Sprintf("%s answered %s%s: %s", or("by", "the person"), or("decision_id", "a decision"), how, short(s("answer"), 160))
		return said + tail(", instead of ", short(s("changed_from"), 60)) + tail(" - ", short(s("note"), 100))
	case store.EventDecisionDefaulted:
		return "nobody answered " + or("decision_id", "a decision") + " in time: its default applies" + why("answer")
	case store.EventDecisionCancelled:
		return "cancelled the question " + s("decision_id") + why("note")
	case store.EventSiteNeeded:
		return "needs " + or("site", "the website") + " too" + tail(", request ", s("decision_id")) + why("why")
	case store.EventSiteSeen:
		return or("by", "the person") + " saw what was added to " + or("decision_id", "a request")
	case store.EventDirectionPosted:
		return or("by", "the person") + " gave direction " + s("direction_id") + tail(" to ", s("to")) + why("text")
	case store.EventDirectionDelivered:
		return "direction " + s("direction_id") + " reached " + or("to", "the team")

	case store.EventGoalAdded:
		return fmt.Sprintf("added goal %d", n("goal")) + why("text")
	case store.EventGoalDeleted:
		return fmt.Sprintf("deleted goal %d", n("goal")) + byWhom
	case store.EventGoalStarted:
		return fmt.Sprintf("started goal %d", n("goal")) + why("text")
	case store.EventGoalEnded:
		return fmt.Sprintf("goal %d ended: %s", n("goal"), strings.ReplaceAll(or("outcome", "done"), "_", " ")) + tail(", ", s("detail"))
	case EventGoalPosted:
		return "posted the goal"
	case EventGoalFinished:
		if x["answered"] == false {
			return "ended the goal: it could not be answered"
		}
		return "declared the goal met"
	case EventGoalProposed:
		return "proposed an answer"
	case EventGoalApproved:
		return "approved the answer" + why("reason")
	case EventGoalRejected:
		return "sent the answer back" + why("reason")

	case store.EventWebFetch:
		return came(x, "was refused ", "could not read ", "read ") + short(or("url", "a page"), 140) + why("refused") + why("failed") + tail(", status ", s("status"))
	case store.EventNameLookup:
		rows, _ := x["rows"].([]any)
		return "looked up " + plural(len(rows), "name") + tail(": ", tally(x, "found", "missing", "refused", "failed"))
	case store.EventHostCheck:
		rows, _ := x["rows"].([]any)
		return "checked " + plural(len(rows), "host") + tail(": ", tally(x, "answered", "refused", "failed"))
	case store.EventSiteClosed:
		return fmt.Sprintf("closed %s for this session after %s in a row", or("host", "a website"), plural(n("failures"), "failure"))
	case store.EventSiteReopened:
		return "opened " + or("host", "a website") + " again" + byWhom
	case store.EventWebConnection:
		if n("more") > 0 {
			return fmt.Sprintf("was refused %s from commands", plural(n("more"), "more connection"))
		}
		return came(x, "was refused a connection", "could not connect", "connected") + " from a command to " + or("host", "a website") + why("refused") + why("failed") + tail(", status ", s("status"))
	case store.EventCommand:
		cmd := short(or("command", "a command"), 120)
		if x["timed_out"] == true {
			return "ran out of time after " + took() + ": " + cmd
		}
		end := ""
		if n("exit_code") != 0 {
			end = fmt.Sprintf(" (exit code %d)", n("exit_code"))
		}
		return came(x, "was refused the command", "could not run", "ran") + end + ": " + cmd + why("refused") + why("failed")
	}
	return ""
}
