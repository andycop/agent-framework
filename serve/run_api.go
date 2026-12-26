package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// One run: its detail, its version (polled while it is live) and the full
// content of one row.

func init() {
	addRoutes(
		route{"GET /api/runs/{id}", (*Server).handleRun},
		route{"GET /api/runs/{id}/version", (*Server).handleVersion},
		route{"GET /api/runs/{id}/rows/{row}", (*Server).handleRow},
		route{"GET /api/runs/{id}/lineage", (*Server).handleLineage},
	)
}

type runJSON struct {
	ID             string          `json:"id"`
	Task           string          `json:"task"`
	Model          string          `json:"model"`
	Policy         string          `json:"policy"`
	TokenCounter   string          `json:"token_counter"`
	Started        string          `json:"started"`
	Ended          string          `json:"ended"`
	TerminalReason string          `json:"terminal_reason"`
	Error          string          `json:"error"`
	FinalText      string          `json:"final_text"`
	Config         json.RawMessage `json:"config"`
	// StartedBy is config_json started_by (af --started-by): who started
	// the run, "" when not recorded. A label, not a control.
	StartedBy string `json:"started_by,omitempty"`
	// Script is the scripted policy's source and sha256 for a run that
	// used it, read-only (see scriptOf); absent otherwise.
	Script *scriptJSON `json:"script,omitempty"`
	costJSON
	runLinksJSON
}

type rowJSON struct {
	ID      string `json:"id"`
	Seq     int    `json:"seq"`
	Msg     int    `json:"msg"`
	Step    int    `json:"step"`
	Role    string `json:"role"`
	Kind    string `json:"kind"`
	Tool    string `json:"tool,omitempty"`
	CallID  string `json:"call_id,omitempty"`
	Tokens  int    `json:"tokens"`
	Chars   int    `json:"chars"`
	Preview string `json:"preview"`
	IsError bool   `json:"is_error,omitempty"`
	Args    string `json:"args,omitempty"`
	Created string `json:"created"`
	// Origin is the parent's row id for a row copied into a fork's seed.
	Origin string `json:"origin,omitempty"`
	// Edit marks a row a fork's context edit changed or inserted: a comma
	// list of replaced, truncated, noted, inserted (see ledger.Row.Edit).
	Edit string `json:"edit,omitempty"`
}

type viewItemJSON struct {
	Row    string `json:"row"`
	State  string `json:"state"`
	Tokens int    `json:"tokens"`
}

type countsJSON struct {
	Full    int `json:"full"`
	Masked  int `json:"masked"`
	Summary int `json:"summary"`
}

type callJSON struct {
	Step          int            `json:"step"`
	Started       string         `json:"started"`
	DurationMS    int64          `json:"duration_ms"`
	InputTokens   *int           `json:"input_tokens"`
	OutputTokens  *int           `json:"output_tokens"`
	CachedTokens  *int           `json:"cached_tokens"`
	EstViewTokens int            `json:"est_view_tokens"`
	EstFullTokens int            `json:"est_full_tokens"`
	StopReason    string         `json:"stop_reason"`
	Error         string         `json:"error"`
	PolicyError   string         `json:"policy_error"`
	Counts        countsJSON     `json:"counts"`
	View          []viewItemJSON `json:"view"`
	// EstOverheadTokens estimates the system prompt and tool definitions;
	// 0 means not recorded (runs from before it was measured).
	EstOverheadTokens int `json:"est_overhead_tokens"`
	// Calibration is this call's reported input divided by its estimated
	// view plus overhead; null when usage was not reported.
	Calibration *float64 `json:"calibration"`
}

type calibrationJSON struct {
	Step   int     `json:"step"`
	Factor float64 `json:"factor"`
}

// auxCallJSON is a model call a policy made on the run's behalf.
type auxCallJSON struct {
	Seq          int    `json:"seq"`
	Step         int    `json:"step"`
	Purpose      string `json:"purpose"`
	Model        string `json:"model"`
	Started      string `json:"started"`
	DurationMS   int64  `json:"duration_ms"`
	InputTokens  *int   `json:"input_tokens"`
	OutputTokens *int   `json:"output_tokens"`
	Error        string `json:"error"`
}

type decisionJSON struct {
	Step   int    `json:"step"`
	Row    string `json:"row"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Text   string `json:"text,omitempty"`
}

type runDetailJSON struct {
	Run                runJSON        `json:"run"`
	Version            string         `json:"version"`
	Ended              bool           `json:"ended"`
	Rows               []rowJSON      `json:"rows"`
	RowsTruncated      bool           `json:"rows_truncated"`
	Calls              []callJSON     `json:"calls"`
	CallsTruncated     bool           `json:"calls_truncated"`
	Decisions          []decisionJSON `json:"decisions"`
	DecisionsTruncated bool           `json:"decisions_truncated"`
	// Calibration is the run's latest calibration; null when no call
	// reported usage.
	Calibration  *calibrationJSON `json:"calibration"`
	AuxCalls     []auxCallJSON    `json:"aux_calls"`
	AuxTruncated bool             `json:"aux_truncated"`
}

type versionJSON struct {
	Version string `json:"version"`
	Ended   bool   `json:"ended"`
}

type rowContentJSON struct {
	rowJSON
	Text      string         `json:"text"`
	Truncated bool           `json:"truncated"`
	Block     string         `json:"block,omitempty"`
	Decisions []decisionJSON `json:"decisions"`
}

func rowInfoJSON(x store.RowInfo) rowJSON {
	return rowJSON{
		ID: x.ID, Seq: x.Seq, Msg: x.Msg, Step: x.Step, Role: x.Role, Kind: x.Kind, Tool: x.ToolName, CallID: x.CallID,
		Tokens: x.Tokens, Chars: x.Chars, Preview: x.Preview, IsError: x.IsError, Args: x.Args, Created: timeJSON(x.CreatedAt),
		Origin: x.Origin, Edit: x.Edit,
	}
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	detail, err := db.GetRunDetail(r.Context(), id, store.DetailLimits{
		PreviewChars: rowPreview, MaxRows: maxRows, MaxCalls: maxCalls, MaxDecisions: maxDecisions,
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no run "+strconv.Quote(id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	run, rows, calls, ds := detail.Run, detail.Rows, detail.Calls, detail.Decisions
	task, _ := clip(run.Task, runTaskChars)
	final, _ := clip(run.FinalText, runFinalChars)
	errText, _ := clip(run.Error, runErrorChars)
	config := json.RawMessage(run.ConfigJSON)
	if len(run.ConfigJSON) > runConfigBytes || !json.Valid(config) {
		config = json.RawMessage(`{}`)
	}
	out := runDetailJSON{
		Run: runJSON{
			ID: run.ID, Task: task, Model: run.Model, Policy: run.Policy, TokenCounter: run.TokenCounter,
			Started: timeJSON(run.StartedAt), Ended: timeJSON(run.EndedAt), TerminalReason: run.TerminalReason,
			Error: errText, FinalText: final, Config: configFor(r, config), StartedBy: startedByLabel(run.ConfigJSON), Script: scriptOf(run.ConfigJSON), runLinksJSON: linksJSON(run.RunLinks),
		},
		Version: detail.Version, Ended: detail.Ended,
		Rows: make([]rowJSON, 0, len(rows)), RowsTruncated: detail.RowsTruncated,
		Calls: make([]callJSON, 0, len(calls)), CallsTruncated: detail.CallsTruncated,
		Decisions: make([]decisionJSON, 0, len(ds)), DecisionsTruncated: detail.DecisionsTruncated,
	}
	us, err := db.RunsUsage(r.Context(), []string{id})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.Run.costJSON = s.pricesFor(r).cost(withModel(us[id], run.Endpoint, run.Model))
	for _, x := range rows {
		out.Rows = append(out.Rows, rowInfoJSON(x))
	}
	for _, c := range calls {
		cj := callJSON{
			Step: c.Step, Started: timeJSON(c.StartedAt), DurationMS: c.Latency.Milliseconds(),
			InputTokens: c.InputTokens, OutputTokens: c.OutputTokens, CachedTokens: c.CachedTokens,
			EstViewTokens: c.EstViewTokens, EstFullTokens: c.EstFullTokens,
			StopReason: c.StopReason, Error: c.Error, PolicyError: c.PolicyError,
			View:              make([]viewItemJSON, 0, len(c.View)),
			EstOverheadTokens: c.EstOverheadTokens, Calibration: c.Calibration,
		}
		for _, it := range c.View {
			switch it.State {
			case ledger.StateMasked:
				cj.Counts.Masked++
			case ledger.StateSummary:
				cj.Counts.Summary++
			default:
				cj.Counts.Full++
			}
			cj.View = append(cj.View, viewItemJSON{Row: it.RowID, State: string(it.State), Tokens: it.Tokens})
		}
		out.Calls = append(out.Calls, cj)
	}
	for _, d := range ds {
		out.Decisions = append(out.Decisions, decisionJSON{Step: d.Step, Row: d.RowID, State: string(d.State), Reason: d.Reason})
	}
	if detail.Calibration != nil {
		out.Calibration = &calibrationJSON{Step: detail.Calibration.Step, Factor: detail.Calibration.Factor}
	}
	aux, auxTrunc, err := db.RunAuxCalls(r.Context(), id, maxAuxCalls)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.AuxCalls, out.AuxTruncated = make([]auxCallJSON, 0, len(aux)), auxTrunc
	for _, a := range aux {
		out.AuxCalls = append(out.AuxCalls, auxCallJSON{
			Seq: a.Seq, Step: a.Step, Purpose: a.Purpose, Model: a.Model, Started: timeJSON(a.StartedAt),
			DurationMS: a.Latency.Milliseconds(), InputTokens: a.InputTokens, OutputTokens: a.OutputTokens, Error: a.Error,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	version, ended, err := db.RunVersion(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no run "+strconv.Quote(id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, versionJSON{Version: version, Ended: ended})
}

func (s *Server) handleRow(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id, rowID := r.PathValue("id"), r.PathValue("row")
	rc, err := db.GetRowContent(r.Context(), id, rowID, rowMaxChars)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no row "+strconv.Quote(rowID)+" in run "+strconv.Quote(id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := rowContentJSON{
		rowJSON: rowInfoJSON(rc.RowInfo), Text: rc.Text, Truncated: rc.Truncated, Block: rc.Block,
		Decisions: make([]decisionJSON, 0, len(rc.Decisions)),
	}
	for _, d := range rc.Decisions {
		out.Decisions = append(out.Decisions, decisionJSON{Step: d.Step, Row: d.RowID, State: string(d.State), Reason: d.Reason, Text: d.Text})
	}
	writeJSON(w, http.StatusOK, out)
}

// maxAuxCalls bounds the aux calls sent with a run.
const maxAuxCalls = 2000

// lineageJSON is one run of a lineage, root first.
type lineageJSON struct {
	ID          string `json:"id"`
	ParentRunID string `json:"parent_run_id,omitempty"`
	ForkStep    int    `json:"fork_step,omitempty"`
	GroupID     string `json:"group_id,omitempty"`
	Model       string `json:"model"`
	Policy      string `json:"policy"`
}

// handleLineage returns a run and its ancestors, root first, so the page can
// tell when two runs share a fork history and where they part.
func (s *Server) handleLineage(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	runs, err := db.Lineage(r.Context(), id, 1)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no run "+strconv.Quote(id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]lineageJSON, 0, len(runs))
	for _, x := range runs {
		out = append(out, lineageJSON{ID: x.ID, ParentRunID: x.ParentRunID, ForkStep: x.ForkStep, GroupID: x.GroupID, Model: x.Model, Policy: x.Policy})
	}
	writeJSON(w, http.StatusOK, map[string]any{"lineage": out})
}

// startedByLabel reads a run's started_by from its config_json, clipped to
// af's own limit on a label.
func startedByLabel(configJSON string) string {
	by, _ := clip(fork.ParseStartedBy(configJSON), startedByChars)
	return by
}
