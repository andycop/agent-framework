package serve

// What the session page shows besides the board itself: the planner's wakes,
// what each task did, the versions of the reports, and the event log.
//
//	GET /api/board/sessions/{id}/events  a session's events, a page at a time
//
// The first three are part of GET /api/board/sessions/{id}. All of it is worked
// out from the record, so an old session has it too, but for what was not
// recorded then, which is null (contract: tmp/phase3/viewer-data-api.md).

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

func init() {
	addRoutes(route{"GET /api/board/sessions/{id}/events", (*Server).handleBoardEvents})
}

// activityEvents are what the wakes and the tasks' progress are read from.
var activityEvents = slices.Concat(board.WakeEvents, board.ProgressEvents)

type taskProgressJSON struct {
	*board.TaskProgress
	WaitingSince string `json:"waiting_since"`
}

func taskProgress(b store.BoardState, evs []store.Event, w *sessionWebJSON) map[string]*taskProgressJSON {
	var sites []string
	if w != nil {
		sites = slices.Clone(w.Sites)
		for _, a := range w.Approved {
			sites = append(sites, a.Site)
		}
	}
	out := map[string]*taskProgressJSON{}
	for id, p := range board.TaskProgressOf(b, evs, sites, time.Now()) {
		out[id] = &taskProgressJSON{p, timeJSON(p.WaitingSince)}
	}
	return out
}

type wakeJSON struct {
	board.Wake
	Started string          `json:"started"`
	Ended   string          `json:"ended"`
	Changed wakeChangedJSON `json:"changed"`
}

type wakeChangedJSON struct {
	Since string `json:"since"`
	board.WakeChanged
}

// wakesJSON takes the model calls made so far by each run, for one that has
// not ended.
func wakesJSON(ws []board.Wake, sess store.Session, calls map[string]int) []wakeJSON {
	out := make([]wakeJSON, 0, len(ws))
	for _, w := range ws {
		if w.Ended.IsZero() {
			w.Calls = calls[w.Run]
		}
		since := w.Changed.Since
		if since.IsZero() {
			since = sess.StartedAt
		}
		w.Reason, w.RoundNote = clipRunes(w.Reason, boardDetailChars), clipRunes(w.RoundNote, 1000)
		out = append(out, wakeJSON{Wake: w, Started: timeJSON(w.Started), Ended: timeJSON(w.Ended), Changed: wakeChangedJSON{timeJSON(since), w.Changed}})
	}
	return out
}

// reportVersionJSON is one version of a goal's report, without its text
// (handleGoalReports has that).
type reportVersionJSON struct {
	Goal    int      `json:"goal"`
	Version int      `json:"version"`
	Wake    int      `json:"wake"`
	Run     string   `json:"run"`
	Closing bool     `json:"closing"`
	At      string   `json:"at"`
	Chars   int      `json:"chars"`
	Uses    []string `json:"uses"`
}

func reportVersions(ctx context.Context, db *store.DB, id string) ([]reportVersionJSON, error) {
	rs, err := db.ReportVersions(ctx, id)
	out := []reportVersionJSON{}
	for _, r := range rs {
		out = append(out, reportVersionJSON{r.Goal, r.Version, r.Wake, r.RunID, r.Closing, timeJSON(r.At), r.Chars, r.Uses})
	}
	return out, err
}

// runTasks is the task of each run of a session.
func runTasks(session string, taskRuns map[runKey][]string) map[string]string {
	out := map[string]string{}
	for k, runs := range taskRuns {
		if k.session == session {
			for _, r := range runs {
				out[r] = k.task
			}
		}
	}
	return out
}

// eventsJSON is a list of events for the page. quiet leaves out what only the
// person is told of prices.
func eventsJSON(evs []store.Event, lines *board.EventLines, quiet bool) []boardEventJSON {
	out := make([]boardEventJSON, 0, len(evs))
	for _, e := range evs {
		task, line := lines.Line(e)
		if e.Type == store.EventPriceNote && quiet {
			continue
		}
		out = append(out, boardEventJSON{Seq: e.Seq, At: timeJSON(e.At), Run: e.RunID, Agent: e.Agent, Type: e.Type,
			Data: rawObject(withoutOutput(e.Type, e.DataJSON)), Task: task, Summary: line})
	}
	return out
}

const defaultEvents = 1000

// handleBoardEvents lists a session's events, oldest first: the first past
// ?after, or the newest (before ?before).
func (s *Server) handleBoardEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := store.EventQuery{Events: defaultEvents, Bytes: maxPageEventBytes, Not: store.EventRunnerHeartbeat}
	num := func(name string, least, most int64) (int64, bool) {
		n, err := strconv.ParseInt(r.FormValue(name), 10, 64)
		if err != nil || n < least || most > 0 && n > most {
			writeError(w, http.StatusBadRequest, name+" is not a number that is allowed there")
			return 0, false
		}
		return n, true
	}
	var ok bool
	if r.FormValue("after") != "" {
		if q.After, ok = num("after", 0, 0); !ok {
			return
		}
		q.First = true
	}
	if r.FormValue("before") != "" {
		if q.Before, ok = num("before", 1, 0); !ok {
			return
		}
	}
	if r.FormValue("limit") != "" {
		n, ok := num("limit", 1, boardMaxEvents)
		if !ok {
			return
		}
		q.Events = int(n)
	}
	if t := r.FormValue("type"); t != "" {
		if q.Types = strings.Split(t, ","); len(q.Types) > 100 {
			writeError(w, http.StatusBadRequest, "at most 100 types")
			return
		}
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	ctx := r.Context()
	b, err := db.GetBoard(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return
	}
	var runs map[runKey][]string
	if err == nil {
		runs, err = taskRunIDs(ctx, db, id, slices.DeleteFunc(slices.Clone(b.Tasks), store.Task.Carried))
	}
	var evs []store.Event
	var more bool
	if err == nil {
		evs, more, err = db.NewestEvents(ctx, id, q)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Events []boardEventJSON `json:"events"`
		More   bool             `json:"more"`
	}{eventsJSON(evs, board.NewEventLines(b, runTasks(id, runs)), s.pricesFor(r).quiet), more})
}
