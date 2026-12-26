package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// Follow-on goals (store/goals.go; contract: tmp/phase3/followon-api.md):
//
//	GET    /api/board/sessions/{id}/goals/{n}/reports  every version of the planner's report on a goal (contract: tmp/phase3/report-api.md)
//	POST   /api/board/sessions/{id}/goals      write mode: af board goal (add a follow-on goal)
//	DELETE /api/board/sessions/{id}/goals/{n}  write mode: af board goal --delete (a goal not yet run)
//
// POST /api/board/sessions/{id}/run (draft_api.go) runs the next ready goal
// of a session in state "ready". Goals come in the session payloads.

func init() {
	addRoutes(route{"GET /api/board/sessions/{id}/goals/{n}/reports", (*Server).handleGoalReports})
	addWriteRoutes(
		route{"POST /api/board/sessions/{id}/goals", (*Server).handleGoalAdd},
		route{"DELETE /api/board/sessions/{id}/goals/{n}", (*Server).handleGoalDelete},
	)
}

// sessionGoalJSON is one goal of a session.
type sessionGoalJSON struct {
	N int `json:"n"`
	// Text is the goal; State is done, running, parked, starting, ready
	// or waiting.
	Text    string `json:"text"`
	State   string `json:"state"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail"`
	// Answer is the goal's final answer ("" unless its outcome is
	// goal_met or no_answer).
	Answer string `json:"answer"`
	// LastProposed is the planner's last proposed answer for this goal,
	// whatever its outcome (for not_approved, what the reviewer last
	// rejected), so the page need not find it in the event window.
	LastProposed string `json:"last_proposed"`
	// LastRejection is the reviewer's last reason for rejecting this
	// goal's answer ("" when never rejected), whatever its outcome.
	LastRejection string `json:"last_rejection"`
	AddedBy       string `json:"added_by"`
	PersonSaid    string `json:"person_said"`
	AddedAt       string `json:"added_at"`
	StartedAt     string `json:"started_at"`
	EndedAt       string `json:"ended_at"`
	// Tasks counts the tasks added under this goal.
	Tasks int `json:"tasks"`
	// Report is the planner's current report on this goal, markdown ("" when
	// it wrote none), its version (0: none) and when it was written: what
	// there is to read when a goal ends without an answer. Clipped in lists.
	Report        string `json:"report"`
	ReportVersion int    `json:"report_version"`
	ReportUpdated string `json:"report_updated"`
	// AnswerUses and ReportUses are the findings each rests on, as the
	// planner said; null when it did not.
	AnswerUses []string `json:"answer_uses"`
	ReportUses []string `json:"report_uses"`
}

// setGoals fills a session payload's goals, goal_n, goals_ready and the
// "ready" state from its goals. The running goal takes the session's state
// (running, parked or starting); goal 1 of a draft is ready. answerChars
// above zero clips the answers (the list).
func (j *boardSessionJSON) setGoals(gs []store.Goal, textChars, answerChars int) {
	j.Goals = make([]sessionGoalJSON, 0, len(gs))
	j.GoalN, j.GoalsReady = 0, 0
	for _, g := range gs {
		state := g.State
		switch {
		case j.Draft && g.N == 1:
			state = store.GoalReady
		case g.State == store.GoalRunning && (j.State == board.StateParked || j.State == board.StateStarting):
			state = j.State
		}
		if g.Started() && !j.Draft {
			j.GoalN = g.N
		}
		if g.State == store.GoalReady {
			j.GoalsReady++
		}
		answer, proposed, rejection, report := g.Answer, g.LastProposed, g.LastRejection, g.Report // a report is capped when stored
		if answerChars > 0 {
			answer, proposed, rejection = clipRunes(answer, answerChars), clipRunes(proposed, answerChars), clipRunes(rejection, answerChars)
			report = clipRunes(report, answerChars)
		} else {
			answer, proposed, rejection = clipRunes(answer, boardResultChars), clipRunes(proposed, boardResultChars), clipRunes(rejection, boardDetailChars)
		}
		j.Goals = append(j.Goals, sessionGoalJSON{N: g.N, Text: clipRunes(g.Text, textChars), State: state, Outcome: g.Outcome,
			Detail: clipRunes(g.Detail, boardDetailChars), Answer: answer, LastProposed: proposed, LastRejection: rejection, AddedBy: g.AddedBy, PersonSaid: g.PersonSaid,
			AddedAt: timeJSON(g.AddedAt), StartedAt: timeJSON(g.StartedAt), EndedAt: timeJSON(g.EndedAt), Tasks: g.Tasks,
			Report: report, ReportVersion: g.ReportVersion, ReportUpdated: timeJSON(g.ReportUpdated),
			AnswerUses: g.AnswerUses, ReportUses: g.ReportUses})
	}
	j.State = board.WithGoals(j.State, gs)
}

// goalsWithAnswers fills the goals' answers and last proposals, reading the
// session's answer events only when a goal ended with one or was not
// approved.
func goalsWithAnswers(ctx context.Context, db *store.DB, gs []store.Goal) []store.Goal {
	for _, g := range gs {
		if g.Outcome == board.OutcomeGoalMet || g.Outcome == board.OutcomeNoAnswer || g.Outcome == board.OutcomeNotApproved {
			evs, err := sessionEvents(ctx, db, g.SessionID, board.EventGoalFinished, board.EventGoalProposed,
				board.EventGoalApproved, board.EventGoalRejected, store.EventGoalStarted)
			if err != nil {
				return gs
			}
			return board.WithGoalAnswers(gs, evs)
		}
	}
	return gs
}

// goalReportJSON is one version of the planner's report on a goal.
type goalReportJSON struct {
	Version int    `json:"version"`
	Text    string `json:"text"`
	Run     string `json:"run"`  // the planner run that wrote it
	Wake    int    `json:"wake"` // the planner wake that wrote it (the last wake, for the closing turn)
	Closing bool   `json:"closing"`
	At      string `json:"at"`
	// Uses are the findings it rests on; null when the planner did not say.
	Uses []string `json:"uses"`
}

// handleGoalReports lists every version of a goal's report, oldest first.
func (s *Server) handleGoalReports(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if !boardSessionID.MatchString(id) || err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "not a session id and goal number")
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	goals, err := db.SessionGoals(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !slices.ContainsFunc(goals, func(g store.Goal) bool { return g.N == n }) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no goal %d in session %s", n, id))
		return
	}
	var rs []store.Report
	if err == nil {
		rs, err = db.Reports(r.Context(), id, n)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := struct {
		Session string           `json:"session"`
		Goal    int              `json:"goal"`
		Reports []goalReportJSON `json:"reports"`
	}{Session: id, Goal: n, Reports: []goalReportJSON{}}
	for _, x := range rs {
		out.Reports = append(out.Reports, goalReportJSON{Version: x.Version, Text: x.Text, Run: x.RunID, Wake: x.Wake, Closing: x.Closing, At: timeJSON(x.At), Uses: x.Uses})
	}
	writeJSON(w, http.StatusOK, out)
}

type goalAddRequest struct {
	Text       string `json:"text"`
	PersonSaid string `json:"person_said"`
}

// maxGoalPersonSaid caps the person's words an in-page agent quotes.
const maxGoalPersonSaid = 500

func writeCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

func writeField(w http.ResponseWriter, field, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg, "field": field})
}

// goalFailure maps a failed af board goal to the status, code and reason
// the page shows: af board goal prints "refused: CODE" for a refusal, and
// its error ("af: board goal: SENTENCE") carries one plain sentence, which
// is all the page is sent.
func goalFailure(w http.ResponseWriter, out string, runErr error) {
	refusal, why := "", ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "refused: "); ok {
			refusal = v
		} else if v, ok := strings.CutPrefix(line, "af: board goal: "); ok {
			why = clipRunes(v, 500)
		}
	}
	switch refusal {
	case "goal_cap", "goal_started", "draft":
		writeCode(w, http.StatusConflict, refusal, why)
		return
	case "not_found":
		writeCode(w, http.StatusNotFound, refusal, why)
		return
	}
	if why != "" {
		writeError(w, http.StatusBadRequest, why) // the goal's text, refused by the store
		return
	}
	code, msg := commandFailure(out, runErr)
	writeJSON(w, code, map[string]string{"error": "The goal could not be changed: " + msg})
}

// goalSession loads the session a goal route names: 400 for a bad id, 404
// when there is none.
func (s *Server) goalSession(w http.ResponseWriter, r *http.Request) (*store.DB, store.Session, bool) {
	id := r.PathValue("id")
	if !boardSessionID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "not a session id")
		return nil, store.Session{}, false
	}
	db := s.storeOr503(w)
	if db == nil {
		return nil, store.Session{}, false
	}
	sess, err := db.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return nil, store.Session{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, store.Session{}, false
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board goal")
		return nil, store.Session{}, false
	}
	return db, sess, true
}

var goalAddedLine = func(out string) int {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "goal: "); ok {
			n, _ := strconv.Atoi(v)
			return n
		}
	}
	return 0
}

// handleGoalAdd adds a follow-on goal: it never starts anything.
func (s *Server) handleGoalAdd(w http.ResponseWriter, r *http.Request) {
	var q goalAddRequest
	if !decodeBody(w, r, &q) {
		return
	}
	text := strings.TrimSpace(q.Text)
	said := strings.TrimSpace(q.PersonSaid)
	switch {
	case text == "" || len(text) > store.MaxGoalText || !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0:
		writeField(w, "text", fmt.Sprintf("The goal must be text of 1 to %d characters.", store.MaxGoalText))
		return
	case utf8.RuneCountInString(said) > maxGoalPersonSaid || !utf8.ValidString(said) || strings.IndexByte(said, 0) >= 0:
		writeField(w, "person_said", fmt.Sprintf("What the person said is at most %d characters.", maxGoalPersonSaid))
		return
	}
	if actor, _ := actorOf(r); actor == actorAgent && said == "" {
		writeField(w, "person_said", "An agent adding a goal on the person's behalf must quote what the person asked, in person_said.")
		return
	}
	db, sess, ok := s.goalSession(w, r)
	if !ok {
		return
	}
	if sess.Draft {
		writeCode(w, http.StatusConflict, "draft", "Session "+sess.ID+" is a draft: change its goal in its settings, or run it first.")
		return
	}
	release, refusal := decideGate.acquire(sess.ID)
	if release == nil {
		writeCode(w, http.StatusConflict, "busy", strings.ReplaceAll(refusal, "stop", "change"))
		return
	}
	defer release()
	args := []string{"board", "goal", sess.ID, "--db=" + s.path, "--text=" + text, "--by=" + byOf(r)}
	if said != "" {
		args = append(args, "--person-said="+said)
	}
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, args, scrubbedEnv())
	if runErr != nil {
		goalFailure(w, out, runErr)
		return
	}
	n := goalAddedLine(out)
	gs, err := db.SessionGoals(r.Context(), sess.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	j := sessionJSONOf(sess, boardGoalChars)
	if latest, err := db.GetSession(r.Context(), sess.ID); err == nil {
		j = sessionJSONOf(latest, boardGoalChars)
		if st, err := board.StateOf(r.Context(), db, latest); err == nil {
			j.State = st
		}
	}
	j.setGoals(gs, boardGoalChars, 0)
	for _, g := range j.Goals {
		if g.N == n {
			writeJSON(w, http.StatusCreated, map[string]any{"session": sess.ID, "goal": g})
			return
		}
	}
	writeError(w, http.StatusInternalServerError, "af board goal did not say the new goal's number")
}

// handleGoalDelete deletes a goal not yet run.
func (s *Server) handleGoalDelete(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > 1000 {
		writeError(w, http.StatusBadRequest, "not a goal number")
		return
	}
	db, sess, ok := s.goalSession(w, r)
	if !ok {
		return
	}
	gs, err := db.SessionGoals(r.Context(), sess.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var found *store.Goal
	for i := range gs {
		if gs[i].N == n {
			found = &gs[i]
		}
	}
	switch {
	case found == nil:
		writeCode(w, http.StatusNotFound, "not_found", fmt.Sprintf("Session %s has no goal %d.", sess.ID, n))
		return
	case found.Started():
		msg := fmt.Sprintf("Goal %d has run or is running; only a goal not yet run can be deleted.", n)
		if n == 1 {
			msg = "Goal 1 is the session's own goal; it cannot be deleted."
		}
		writeCode(w, http.StatusConflict, "goal_started", msg)
		return
	}
	release, refusal := decideGate.acquire(sess.ID)
	if release == nil {
		writeCode(w, http.StatusConflict, "busy", strings.ReplaceAll(refusal, "stop", "change"))
		return
	}
	defer release()
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, []string{"board", "goal", sess.ID, "--db=" + s.path,
		"--delete=" + strconv.Itoa(n), "--by=" + byOf(r)}, scrubbedEnv())
	if runErr != nil {
		goalFailure(w, out, runErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess.ID, "deleted": n})
}

// nextReadyGoal is the lowest goal ready to run, 0 when none.
func nextReadyGoal(gs []store.Goal) int {
	for _, g := range gs {
		if g.State == store.GoalReady {
			return g.N
		}
	}
	return 0
}

// addGoalTo passes a 202 start response through with "goal": n added; any
// other response passes through unchanged.
type addGoalTo struct {
	http.ResponseWriter
	n      int
	status int
	buf    bytes.Buffer
}

func (a *addGoalTo) WriteHeader(status int) {
	a.status = status
	if status != http.StatusAccepted {
		a.ResponseWriter.WriteHeader(status)
	}
}

func (a *addGoalTo) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.WriteHeader(http.StatusOK)
	}
	if a.status != http.StatusAccepted {
		return a.ResponseWriter.Write(p)
	}
	return a.buf.Write(p)
}

// finish writes a held 202 with the goal number added.
func (a *addGoalTo) finish() {
	if a.status != http.StatusAccepted {
		return
	}
	var m map[string]any
	if json.Unmarshal(a.buf.Bytes(), &m) != nil {
		a.ResponseWriter.WriteHeader(a.status)
		a.ResponseWriter.Write(a.buf.Bytes())
		return
	}
	m["goal"] = a.n
	writeJSON(a.ResponseWriter, http.StatusAccepted, m)
}
