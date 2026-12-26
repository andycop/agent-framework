package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/store"
)

// Fork groups:
//
//	GET /api/groups       every group, newest first, with its run count
//	GET /api/groups/{id}  one group as a grid: each run's axes, next action,
//	                      and whether it matched the parent's action
//
// Nothing here scores or ranks runs. The grid shows sameness and
// difference only.

func init() {
	addRoutes(
		route{"GET /api/groups", (*Server).handleGroups},
		route{"GET /api/groups/{id}", (*Server).handleGroup},
	)
}

// Clipping for actions shown in grid cells.
const (
	actionArgsChars = 300
	actionTextChars = 400
	groupLabelChars = 200
)

type groupJSON struct {
	ID          string          `json:"id"`
	Created     string          `json:"created"`
	Label       string          `json:"label"`
	ParentRunID string          `json:"parent_run_id,omitempty"`
	ForkStep    int             `json:"fork_step,omitempty"`
	Spec        json.RawMessage `json:"spec,omitempty"`
	Runs        int             `json:"runs"`
}

func groupOf(g store.Group, runs int) groupJSON {
	out := groupJSON{
		ID: g.ID, Created: timeJSON(g.CreatedAt), Label: clipRunes(g.Label, groupLabelChars),
		ParentRunID: g.ParentRunID, ForkStep: g.ForkStep, Runs: runs,
	}
	if raw := json.RawMessage(g.SpecJSON); len(raw) > 2 && len(raw) <= maxAxesBytes && json.Valid(raw) {
		out.Spec = raw
	}
	return out
}

// groupsMax is how many groups a list shows, the newest.
const groupsMax = 1000

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store(); errors.Is(err, errNoDB) {
		writeJSON(w, http.StatusOK, map[string]any{"groups": []groupJSON{}})
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	groups, err := db.RecentGroups(r.Context(), groupsMax, maxAxesBytes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]groupJSON, 0, len(groups))
	for _, g := range groups {
		runs, err := db.GroupRuns(r.Context(), g.ID, 1)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, groupOf(g, len(runs)))
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": out})
}

type toolCallJSON struct {
	Name        string `json:"name"`
	Args        string `json:"args"`
	ArgsClipped bool   `json:"args_clipped,omitempty"`
}

type actionJSON struct {
	Step        int            `json:"step"`
	Tools       []toolCallJSON `json:"tools,omitempty"`
	Text        string         `json:"text,omitempty"`
	TextClipped bool           `json:"text_clipped,omitempty"`
	Missing     bool           `json:"missing,omitempty"`
	// Empty: a reply was recorded but has no text and no tool call.
	Empty bool `json:"empty,omitempty"`
	// Summary is the action on one line, as af group prints it.
	Summary string `json:"summary"`
	// Key is the same for two actions exactly when fork.Action.Equal would
	// call them equal (missing actions share the key "missing"), so the page
	// can group identical actions without seeing them in full.
	Key string `json:"key"`
}

func actionOf(a fork.Action) actionJSON {
	out := actionJSON{Step: a.Step, Missing: a.Missing, Empty: a.Empty, Summary: a.Summary(160), Key: "missing"}
	if !a.Missing {
		// The same fields Equal compares: tool calls when there are any,
		// otherwise the trimmed text.
		var basis any = a.Text
		if len(a.Tools) > 0 {
			basis = a.Tools
		}
		raw, _ := json.Marshal(basis)
		sum := sha256.Sum256(raw)
		out.Key = hex.EncodeToString(sum[:8])
	}
	for _, t := range a.Tools {
		args := clipRunes(t.Args, actionArgsChars)
		out.Tools = append(out.Tools, toolCallJSON{Name: t.Name, Args: args, ArgsClipped: args != t.Args})
	}
	out.Text = clipRunes(a.Text, actionTextChars)
	out.TextClipped = out.Text != a.Text
	return out
}

type groupRunJSON struct {
	runSummaryJSON
	// AxesShown is each axis value formatted for a cell.
	AxesShown    map[string]string `json:"axes_shown"`
	Control      bool              `json:"control"`
	Action       actionJSON        `json:"action"`
	SameAsParent *bool             `json:"same_as_parent"`
	// Aux totals the calls a policy made on the run's behalf, part of what
	// the run cost beyond its own requests.
	Aux auxTotalsJSON `json:"aux"`
	// View says whether the run's first request showed the model the same
	// context as the parent's request at the fork step; nil when the run
	// recorded no check.
	View *viewCheckJSON `json:"view"`
	// Prime is how the run's policy started (fork.Prime* notes) and
	// PrimeKind its sort (primed, stateless, cold-policy, cold-off,
	// cold-edit, cold-failed); empty for runs recorded before priming.
	Prime     string `json:"prime,omitempty"`
	PrimeKind string `json:"prime_kind,omitempty"`
	// Edit is the run's context edit ("none" when unedited, "" for runs
	// recorded before edits) and EditSummary what it did to the seed.
	Edit        string `json:"edit,omitempty"`
	EditSummary string `json:"edit_summary,omitempty"`
}

// viewCheckJSON is fork.ViewCheck for the page. Text is "same", "differs",
// "edits only" or "unknown".
type viewCheckJSON struct {
	Same       *bool  `json:"same"`
	Text       string `json:"text"`
	Difference string `json:"difference,omitempty"`
	Where      string `json:"where,omitempty"`
}

func viewCheckOf(c *fork.ViewCheck) *viewCheckJSON {
	if c == nil {
		return nil
	}
	return &viewCheckJSON{Same: c.Same, Text: c.Text(), Difference: clipRunes(c.Difference, viewDifferenceChars), Where: c.Where}
}

// groupEditJSON is a context edit a group used, as recorded (untrusted
// text: the page shows it through textContent).
type groupEditJSON struct {
	Name        string `json:"name"`
	Note        string `json:"note"`
	SHA256      string `json:"sha256"`
	JSON        string `json:"json"`
	JSONClipped bool   `json:"json_clipped,omitempty"`
}

// Limits on what a group view carries about fidelity and edits.
const (
	viewDifferenceChars = 1000
	editJSONBytes       = 64 << 10
	maxGroupEdits       = 50
)

// auxTotalsJSON sums a run's aux calls. Unreported counts the calls whose
// provider reported no usage, so their tokens are not in the sums; More
// says the run has more calls than were summed.
type auxTotalsJSON struct {
	Calls        int  `json:"calls"`
	InputTokens  int  `json:"input_tokens"`
	OutputTokens int  `json:"output_tokens"`
	Unreported   int  `json:"unreported"`
	Errors       int  `json:"errors"`
	More         bool `json:"more,omitempty"`
}

// auxTotals sums one run's aux calls (at most maxAuxCalls of them).
func auxTotals(ctx context.Context, db *store.DB, runID string) (auxTotalsJSON, error) {
	calls, more, err := db.RunAuxCalls(ctx, runID, maxAuxCalls)
	if err != nil {
		return auxTotalsJSON{}, err
	}
	t := auxTotalsJSON{Calls: len(calls), More: more}
	for _, a := range calls {
		if a.InputTokens == nil && a.OutputTokens == nil {
			t.Unreported++
		}
		if a.InputTokens != nil {
			t.InputTokens += *a.InputTokens
		}
		if a.OutputTokens != nil {
			t.OutputTokens += *a.OutputTokens
		}
		if a.Error != "" {
			t.Errors++
		}
	}
	return t, nil
}

type groupParentJSON struct {
	ID     string `json:"id"`
	Task   string `json:"task"`
	Model  string `json:"model"`
	Policy string `json:"policy"`
}

type groupViewJSON struct {
	Group        groupJSON        `json:"group"`
	Parent       *groupParentJSON `json:"parent"`
	ParentAction *actionJSON      `json:"parent_action"`
	AxisKeys     []string         `json:"axis_keys"`
	Varied       []string         `json:"varied"`
	Runs         []groupRunJSON   `json:"runs"`
	// Edits are the context edits the group's runs used.
	Edits []groupEditJSON `json:"edits"`
	// PlannedAxes are the axes the group's recorded request will vary, in
	// display order, and PlannedRuns how many runs it plans (0 when not
	// recorded). While a group is still filling, Varied only knows the runs
	// started so far; these say what the finished group will vary.
	PlannedAxes []string `json:"planned_axes"`
	PlannedRuns int      `json:"planned_runs"`
	// Scripts are the scripted-policy texts the group's runs used, as
	// recorded with each run, for reading only.
	Scripts []groupScriptJSON `json:"scripts"`
}

// groupScriptJSON is one script and how many of the group's runs used it.
type groupScriptJSON struct {
	scriptJSON
	Runs int `json:"runs"`
}

// maxScriptBytes bounds one script text shown by the viewer.
const maxScriptBytes = 64 << 10

// scriptJSON is a scripted policy's source as recorded with a run, for
// reading only: nothing that starts a run or a fork accepts it.
type scriptJSON struct {
	Text    string `json:"text"`
	SHA256  string `json:"sha256"`
	Clipped bool   `json:"clipped,omitempty"`
}

// scriptOf reads a run's script for display; nil for runs without one.
func scriptOf(configJSON string) *scriptJSON {
	text, sum := fork.ScriptOf(configJSON)
	if text == "" {
		return nil
	}
	shown, clipped := clip(text, maxScriptBytes)
	return &scriptJSON{Text: shown, SHA256: sum, Clipped: clipped}
}

// groupPlan is the part of a group's recorded request (spec_json) that
// says which axes it varies. Values are left raw: only their count matters.
type groupPlan struct {
	Policies       []json.RawMessage `json:"policies"`
	Models         []json.RawMessage `json:"models"`
	BaseURLs       []json.RawMessage `json:"base_urls"`
	Temperatures   []json.RawMessage `json:"temperatures"`
	TargetTokens   []json.RawMessage `json:"target_tokens"`
	ContextWindows []json.RawMessage `json:"context_windows"`
	Edits          []json.RawMessage `json:"edits"`
	Repeats        int               `json:"repeats"`
	Control        bool              `json:"control"`
	PlannedRuns    int               `json:"planned_runs"`
}

// plannedAxes reads which axes a group's request varies: an axis with
// several values, or with one value beside a control run (which keeps the
// parent's value), and repeat when there are several repeats. An
// unreadable spec plans nothing.
func plannedAxes(specJSON string) ([]string, int) {
	var p groupPlan
	if err := json.Unmarshal([]byte(specJSON), &p); err != nil {
		return []string{}, 0
	}
	varies := func(n int) bool { return n > 1 || (n == 1 && p.Control) }
	by := map[string]bool{
		fork.AxisPolicy:        varies(len(p.Policies)),
		fork.AxisModel:         varies(len(p.Models)),
		fork.AxisBaseURL:       varies(len(p.BaseURLs)),
		fork.AxisTemperature:   varies(len(p.Temperatures)),
		fork.AxisTargetTokens:  varies(len(p.TargetTokens)),
		fork.AxisContextWindow: varies(len(p.ContextWindows)),
		fork.AxisEdit:          varies(len(p.Edits)),
		fork.AxisRepeat:        p.Repeats > 1,
	}
	out := []string{}
	for _, k := range fork.AxisKeys {
		if by[k] {
			out = append(out, k)
		}
	}
	return out, p.PlannedRuns
}

func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request) {
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	id := r.PathValue("id")
	gv, err := fork.LoadGroup(r.Context(), db, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no group "+strconv.Quote(id))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := groupViewJSON{
		Group: groupOf(gv.Group, len(gv.Runs)), AxisKeys: nonNil(gv.AxisKeys), Varied: nonNil(gv.Varied),
		Runs: make([]groupRunJSON, 0, len(gv.Runs)), Edits: []groupEditJSON{},
	}
	out.PlannedAxes, out.PlannedRuns = plannedAxes(gv.Group.SpecJSON)
	out.Scripts = []groupScriptJSON{}
	scriptAt := map[string]int{}
	for _, rv := range gv.Runs {
		run, err := db.FindRun(r.Context(), rv.Run.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		sc := scriptOf(run.ConfigJSON)
		if sc == nil {
			continue
		}
		if i, ok := scriptAt[sc.SHA256]; ok {
			out.Scripts[i].Runs++
			continue
		}
		scriptAt[sc.SHA256] = len(out.Scripts)
		out.Scripts = append(out.Scripts, groupScriptJSON{scriptJSON: *sc, Runs: 1})
	}
	edits, err := db.GroupEdits(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i, e := range edits {
		if i == maxGroupEdits {
			break
		}
		js, clipped := clip(e.JSON, editJSONBytes)
		out.Edits = append(out.Edits, groupEditJSON{Name: e.Name, Note: clipRunes(e.Note, 500), SHA256: e.SHA256, JSON: js, JSONClipped: clipped})
	}
	if gv.ParentFound {
		p := gv.Parent
		out.Parent = &groupParentJSON{ID: p.ID, Task: clipRunes(p.Task, listTaskChars), Model: p.Model, Policy: p.Policy}
		pa := actionOf(gv.ParentAction)
		out.ParentAction = &pa
	}
	for _, rv := range gv.Runs {
		x := rv.Run
		shown := make(map[string]string, len(gv.AxisKeys))
		for _, k := range gv.AxisKeys {
			if v, ok := rv.Axes[k]; ok {
				shown[k] = fork.FormatAxis(v)
			} else {
				shown[k] = "(not set)"
			}
		}
		control, _ := rv.Axes[fork.AxisControl].(bool)
		aux, err := auxTotals(r.Context(), db, x.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out.Runs = append(out.Runs, groupRunJSON{
			runSummaryJSON: summaryJSON(x), AxesShown: shown, Control: control,
			Action: actionOf(rv.Action), SameAsParent: rv.SameAsParent, Aux: aux,
			View: viewCheckOf(rv.View), Prime: clipRunes(rv.Prime, 300), PrimeKind: fork.PrimeKind(rv.Prime),
			Edit: rv.Edit, EditSummary: clipRunes(rv.EditSummary, 500),
		})
	}
	costs := make([]runSummaryJSON, len(out.Runs))
	for i, x := range out.Runs {
		costs[i] = x.runSummaryJSON
	}
	if err := setCosts(r.Context(), db, s.pricesFor(r), costs); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range costs {
		out.Runs[i].costJSON = costs[i].costJSON
	}
	writeJSON(w, http.StatusOK, out)
}

// summaryJSON converts a store summary for the page.
func summaryJSON(x store.RunSummary) runSummaryJSON {
	return runSummaryJSON{
		ID: x.ID, Task: x.Task, TaskClipped: x.TaskChars > utf8.RuneCountInString(x.Task), Model: x.Model, Policy: x.Policy,
		Started: timeJSON(x.StartedAt), Ended: timeJSON(x.EndedAt), TerminalReason: x.TerminalReason, Error: x.Error,
		Turns: x.Turns, Calls: x.Calls, InputTokens: x.InputTokens, OutputTokens: x.OutputTokens,
		ReportedCalls: x.ReportedCalls, EstTokens: x.EstViewTokens, Calibration: x.Calibration,
		runLinksJSON: linksJSON(x.RunLinks),
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// clipRunes cuts s to at most n characters.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
