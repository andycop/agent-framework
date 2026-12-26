package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// Seeded copies (store/seeds.go): POST /api/board/sessions/{id}/copy with
// {"with_board": true} makes a draft that starts with a snapshot of the
// session's board. The contract is tmp/phase3/seeded-api.md.

// seedJSON is where a seeded copy came from: the source, the fork point
// (the source's last event seq and the time) and what was carried.
type seedJSON struct {
	Session  string         `json:"session"`
	Seq      int64          `json:"seq"`
	At       string         `json:"at"`
	Findings int            `json:"findings"`
	Tasks    int            `json:"tasks"`
	Goals    []seedGoalJSON `json:"goals"`
	By       string         `json:"by"`
}

type seedGoalJSON struct {
	N       int    `json:"n"`
	Text    string `json:"text"`
	Outcome string `json:"outcome"`
	Answer  string `json:"answer"`
}

// seedJSONOf is a seed's JSON, its goal texts and answers clipped to
// chars (0: not clipped); nil for nil.
func seedJSONOf(sd *store.Seed, chars int) *seedJSON {
	if sd == nil {
		return nil
	}
	clip := func(s string) string {
		if chars > 0 {
			return clipRunes(s, chars)
		}
		return s
	}
	j := &seedJSON{Session: sd.Source, Seq: sd.SourceSeq, At: timeJSON(sd.At), Findings: sd.Findings, Tasks: sd.Tasks,
		Goals: []seedGoalJSON{}, By: sd.By}
	for _, g := range sd.Goals {
		j.Goals = append(j.Goals, seedGoalJSON{N: g.N, Text: clip(g.Text), Outcome: g.Outcome, Answer: clip(g.Answer)})
	}
	return j
}

// lockRoot marks the folder field of a seeded draft's form locked, saying
// why.
func lockRoot(groups []board.SettingGroup, source string) {
	for gi := range groups {
		for fi := range groups[gi].Fields {
			if f := &groups[gi].Fields[fi]; f.Key == "root" {
				f.Locked = true
				f.Help = "This draft was copied with the board of session " + source +
					", and the findings it carries name paths under this folder, so it cannot change. Make a plain copy to use another folder."
			}
		}
	}
}

// runKey names a task in the session it was made in.
type runKey struct{ session, task string }

// taskRunIDs maps each task to the runs that worked on it (run_started
// events naming it), read in the session it was made in: this session
// for its own tasks, the origin for carried ones.
func taskRunIDs(ctx context.Context, db *store.DB, id string, tasks []store.Task) (map[runKey][]string, error) {
	sessions := []string{id}
	for _, t := range tasks {
		if t.Origin != "" && !slices.Contains(sessions, t.Origin) {
			sessions = append(sessions, t.Origin)
		}
	}
	out := map[runKey][]string{}
	for _, sid := range sessions {
		evs, err := sessionEvents(ctx, db, sid, board.EventRunStarted)
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			var d struct {
				TaskID string `json:"task_id"`
			}
			if e.RunID == "" || json.Unmarshal([]byte(e.DataJSON), &d) != nil || d.TaskID == "" {
				continue
			}
			k := runKey{sid, d.TaskID}
			if !slices.Contains(out[k], e.RunID) {
				out[k] = append(out[k], e.RunID)
			}
		}
	}
	return out, nil
}

// sessionSeed reads where a session was seeded from; nil when it was not
// (or cannot be read: the payload then only lacks the note).
func sessionSeed(ctx context.Context, db *store.DB, id string) *store.Seed {
	sd, ok, err := db.SessionSeed(ctx, id)
	if err != nil || !ok {
		return nil
	}
	return &sd
}

// copyRequest is the copy route's optional body.
type copyRequest struct {
	WithBoard  bool   `json:"with_board"`
	Goal       string `json:"goal"`
	PersonSaid string `json:"person_said"`
}

// checkCopyRequest checks a copy request, writing the refusal; ok is false
// when it was refused.
func checkCopyRequest(w http.ResponseWriter, r *http.Request, q *copyRequest) bool {
	q.Goal, q.PersonSaid = strings.TrimSpace(q.Goal), strings.TrimSpace(q.PersonSaid)
	if !q.WithBoard {
		if q.Goal != "" || q.PersonSaid != "" {
			writeField(w, "with_board", "goal and person_said go with a copy made with the board (with_board).")
			return false
		}
		return true
	}
	switch {
	case len(q.Goal) > store.MaxGoalText || !utf8.ValidString(q.Goal) || strings.IndexByte(q.Goal, 0) >= 0:
		writeField(w, "goal", fmt.Sprintf("The goal must be text of at most %d characters.", store.MaxGoalText))
		return false
	case utf8.RuneCountInString(q.PersonSaid) > maxGoalPersonSaid || !utf8.ValidString(q.PersonSaid) || strings.IndexByte(q.PersonSaid, 0) >= 0:
		writeField(w, "person_said", fmt.Sprintf("What the person said is at most %d characters.", maxGoalPersonSaid))
		return false
	}
	if actor, _ := actorOf(r); actor == actorAgent && q.PersonSaid == "" {
		writeField(w, "person_said", "An agent copying a session with its board on the person's behalf must quote what the person asked, in person_said.")
		return false
	}
	return true
}

// copyArgs are af board copy's arguments for a request.
func (s *Server) copyArgs(r *http.Request, id string, q copyRequest) []string {
	args := []string{"board", "copy", id, "--db=" + s.path, "--by=" + byOf(r)}
	if q.WithBoard {
		args = append(args, "--with-board")
		if q.Goal != "" {
			args = append(args, "--goal="+q.Goal)
		}
		if q.PersonSaid != "" {
			args = append(args, "--person-said="+q.PersonSaid)
		}
	}
	return args
}

// copyFailure writes af board copy's refusal: the store's codes as for
// goals (draft 409, not_found 404), anything else as before.
func copyFailure(w http.ResponseWriter, out string, runErr error) {
	refusal, why := "", ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "refused: "); ok {
			refusal = v
		} else if v, ok := strings.CutPrefix(line, "af: board copy: "); ok {
			why = clipRunes(strings.TrimPrefix(v, "board: "), 500)
		}
	}
	switch refusal {
	case "draft":
		writeCode(w, http.StatusConflict, refusal, why)
		return
	case "not_found":
		writeCode(w, http.StatusNotFound, refusal, why)
		return
	}
	code, msg := commandFailure(out, runErr)
	writeJSON(w, code, map[string]string{"error": "af board copy refused: " + msg})
}
