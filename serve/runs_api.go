package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// The run list: GET /api/runs.

func init() {
	addRoutes(route{"GET /api/runs", (*Server).handleRuns})
}

type runSummaryJSON struct {
	ID             string `json:"id"`
	Task           string `json:"task"`
	TaskClipped    bool   `json:"task_clipped"`
	Model          string `json:"model"`
	Policy         string `json:"policy"`
	Started        string `json:"started"`
	Ended          string `json:"ended"`
	TerminalReason string `json:"terminal_reason"`
	Error          string `json:"error"`
	Turns          int    `json:"turns"`
	Calls          int    `json:"calls"`
	InputTokens    int    `json:"input_tokens"`
	OutputTokens   int    `json:"output_tokens"`
	ReportedCalls  int    `json:"reported_calls"`
	EstTokens      int    `json:"est_tokens"`
	// Calibration is the run's latest reported-to-estimated input factor;
	// null when no call reported usage.
	Calibration *float64 `json:"calibration"`
	costJSON
	runLinksJSON
}

type runsJSON struct {
	// NoDatabase names the database path when the file does not exist yet.
	NoDatabase string `json:"no_database,omitempty"`
	// OldDatabase explains that the database needs upgrading, and Fix is
	// the command that does it.
	OldDatabase string           `json:"old_database,omitempty"`
	Fix         string           `json:"fix,omitempty"`
	Runs        []runSummaryJSON `json:"runs"`
	Total       int              `json:"total"`
	Limit       int              `json:"limit"`
	Offset      int              `json:"offset"`
}

// setCosts fills the runs' estimated costs.
func setCosts(ctx context.Context, db *store.DB, p prices, runs []runSummaryJSON) error {
	ids := make([]string, len(runs))
	for i, x := range runs {
		ids[i] = x.ID
	}
	us, err := db.RunsUsage(ctx, ids)
	if err != nil {
		return err
	}
	for i := range runs {
		runs[i].costJSON = p.cost(withModel(us[runs[i].ID], runs[i].Endpoint, runs[i].Model))
	}
	return nil
}

// withModel is a run's usage, or, when it has made no call yet, none of its
// model, so that a missing price shows from the start.
func withModel(us []store.Usage, endpoint, model string) []store.Usage {
	if len(us) == 0 && model != "" {
		return []store.Usage{{Endpoint: endpoint, Model: model}}
	}
	return us
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	// The page polls this list; a missing database is an expected state
	// (the viewer may start before the first run), so it is a 200 here.
	_, err := s.store()
	if errors.Is(err, errNoDB) {
		writeJSON(w, http.StatusOK, runsJSON{NoDatabase: s.path, Runs: []runSummaryJSON{}})
		return
	}
	if errors.Is(err, store.ErrSchemaTooOld) {
		writeJSON(w, http.StatusOK, runsJSON{OldDatabase: err.Error(), Fix: s.upgradeFixText(), Runs: []runSummaryJSON{}})
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	limit := intParam(r, "limit", listDefault, 1, listMax)
	offset := intParam(r, "offset", 0, 0, 1<<30)
	runs, total, err := db.ListRuns(r.Context(), limit, offset, listTaskChars)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := runsJSON{Runs: make([]runSummaryJSON, 0, len(runs)), Total: total, Limit: limit, Offset: offset}
	for _, x := range runs {
		out.Runs = append(out.Runs, summaryJSON(x))
	}
	if err := setCosts(r.Context(), db, s.pricesFor(r), out.Runs); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// runLinksJSON says where a run came from: a fork's parent, the call it
// replaces, its group and the axes it varied, its mode, and the board
// session and role it belongs to. Empty fields are left out.
type runLinksJSON struct {
	ParentRunID string          `json:"parent_run_id,omitempty"`
	ForkStep    int             `json:"fork_step,omitempty"`
	GroupID     string          `json:"group_id,omitempty"`
	Axes        json.RawMessage `json:"axes,omitempty"`
	Mode        string          `json:"mode,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
	AgentRole   string          `json:"agent_role,omitempty"`
	AgentName   string          `json:"agent_name,omitempty"`
	Endpoint    string          `json:"endpoint,omitempty"`
}

// maxAxesBytes bounds the axes object passed through to the page.
const maxAxesBytes = 16 << 10

func linksJSON(l store.RunLinks) runLinksJSON {
	out := runLinksJSON{
		ParentRunID: l.ParentRunID, ForkStep: l.ForkStep, GroupID: l.GroupID, Mode: l.Mode,
		SessionID: l.SessionID, AgentRole: l.AgentRole, AgentName: l.AgentName, Endpoint: l.Endpoint,
	}
	if raw := json.RawMessage(l.AxesJSON); len(raw) > 2 && len(raw) <= maxAxesBytes && json.Valid(raw) && raw[0] == '{' {
		out.Axes = raw
	}
	return out
}

// upgradeCommand is the one-line fix for a database older than this program.
func upgradeCommand(path string) string {
	if !strings.HasPrefix(path, "file:") {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	return "af runs --db " + strconv.Quote(path)
}
