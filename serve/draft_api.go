package serve

// Draft sessions (board/drafts.go): the chat agent prepares a session as a
// draft; the person reviews and changes its settings here and runs it.
//
//	GET    /api/board/sessions/{id}/settings  the settings form: groups, fields, values; editable while a draft
//	PUT    /api/board/sessions/{id}/settings  write mode: change a draft's settings (af board settings)
//	POST   /api/board/sessions/{id}/run       write mode: run a draft (af board run ID --detach, a start like any other)
//	POST   /api/board/sessions/{id}/copy      write mode: a new draft from any session (af board copy)
//	DELETE /api/board/sessions/{id}           write mode: delete a draft never run (af board delete)
//
// The viewer's database handle is read-only, so every change is written by
// a subprocess of this binary, after the server has checked it against the
// same allow-lists and ceilings as a start.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

func init() {
	addRoutes(
		route{"GET /api/board/sessions/{id}/settings", (*Server).handleDraftSettings},
	)
	addWriteRoutes(
		route{"PUT /api/board/sessions/{id}/settings", (*Server).handleDraftUpdate},
		route{"POST /api/board/sessions/{id}/run", (*Server).handleDraftRun},
		route{"POST /api/board/sessions/{id}/copy", (*Server).handleSessionCopy},
		route{"DELETE /api/board/sessions/{id}", (*Server).handleDraftDelete},
	)
}

// draftSettingsJSON is the settings form of one session.
type draftSettingsJSON struct {
	Session    string `json:"session"`
	State      string `json:"state"`
	Editable   bool   `json:"editable"`
	CopiedFrom string `json:"copied_from"`
	// SeededFrom is where a seeded copy came from (seeded_api.go); null
	// for any other session. A seeded draft's folder is locked.
	SeededFrom *seedJSON            `json:"seeded_from"`
	Settings   map[string]any       `json:"settings"`
	Groups     []board.SettingGroup `json:"groups"`
	// ModelsByEndpoint lists each endpoint's models, keyed as the endpoint
	// field's choices are ("" for the default endpoint), so the page can
	// refill the model lists when the endpoint changes, without a save.
	ModelsByEndpoint map[string]endpointModelsJSON `json:"models_by_endpoint"`
	// ModelFacts are what the settings file knows about each endpoint's
	// models (context window, calls at once, estimate ratio), keyed as
	// ModelsByEndpoint and then by model; the model "" is the endpoint's
	// default. The page shows them as the defaults when a model changes.
	ModelFacts board.FactsTable `json:"model_facts"`
	// FromFacts lists the settings whose current value is what the model
	// facts give (the window clamped to this server's ceiling): the page
	// says "from the model's facts", or, when the fact is above the value,
	// "model window <fact>; this server allows up to <value>". A key drops
	// out once the person changes its value. Worked out on each read.
	FromFacts map[string]fromFactJSON `json:"from_facts"`
	// MeasuredRatios are the measured estimate ratios of the models this
	// form can choose, keyed by model (runs record the model asked for).
	MeasuredRatios map[string]measuredRatioJSON `json:"measured_ratios"`
	// ModelFactsBounds are the bounds of each model fact, [min, max].
	ModelFactsBounds map[string][2]float64 `json:"model_facts_bounds"`
}

// fromFactJSON is one setting filled from a model's facts.
type fromFactJSON struct {
	Model string `json:"model"` // the model the fact belongs to
	Fact  int    `json:"fact"`  // the fact's true value
	Value int    `json:"value"` // the setting's value (the fact, clamped)
}

// measuredRatioJSON is a model's measured ratio of actual to estimated
// tokens: the median over its newest calls (at most ratioCalls), with the
// newest call's run and time.
type measuredRatioJSON struct {
	Ratio float64 `json:"ratio"`
	Calls int     `json:"calls"`
	Run   string  `json:"run"`
	At    string  `json:"at"`
}

// ratioCalls is how many of a model's newest calls its measured ratio is
// the median of (the runner starts from the same).
const ratioCalls = 21

// modelFactsBounds are the bounds board.ModelFacts.Check applies, for a
// form's inputs.
func modelFactsBounds() map[string][2]float64 {
	return map[string][2]float64{
		"context_window":       {board.MinFactsWindow, board.MaxFactsWindow},
		"max_concurrent_calls": {1, board.MaxFactsCalls},
		"estimate_ratio":       {board.MinFactsRatio, board.MaxFactsRatio},

		"input_price_per_mtok":  {0, board.MaxFactsPrice},
		"output_price_per_mtok": {0, board.MaxFactsPrice},
	}
}

// maxMeasuredModels bounds the models measuredRatios(ctx, nil) reports.
const maxMeasuredModels = 50

// measuredRatios returns the measured ratios of the given models, or, when
// models is nil, of the models with measured calls (newest first, at most
// maxMeasuredModels); models with no measured calls are left out, and so
// is everything when there is no database to read. It reads only the
// database, never the settings file, so a caller may hold the settings
// lock.
func (s *Server) measuredRatios(ctx context.Context, models []string) map[string]measuredRatioJSON {
	out := map[string]measuredRatioJSON{}
	db, err := s.store()
	if err != nil {
		return out
	}
	if models == nil {
		if models, err = db.CalibratedModels(ctx, maxMeasuredModels); err != nil {
			return out
		}
	}
	for _, m := range models {
		if _, done := out[m]; done || m == "" {
			continue
		}
		mr, ok, err := db.ModelRatioOf(ctx, m, ratioCalls, board.MinFactsRatio, board.MaxFactsRatio)
		if err != nil || !ok {
			continue
		}
		out[m] = measuredRatioJSON{Ratio: math.Round(mr.Ratio*100) / 100, Calls: mr.Calls, Run: mr.Run, At: timeJSON(mr.At)}
	}
	return out
}

// fromFacts lists the settings of cfg whose value is what the facts give.
func (s *Server) fromFacts(cfg board.Config, facts board.FactsTable) map[string]fromFactJSON {
	out := map[string]fromFactJSON{}
	ceiling := s.contextCeiling()
	def := s.endpointModels()[endpointKey(cfg.Endpoint)].Default
	modelOf := func(r string) string { return cmp.Or(cfg.Role(r).Model, def) }
	callsModel, calls := "", 0
	for _, r := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
		f, ok := facts.RoleFacts(cfg, r)
		if !ok {
			continue
		}
		if w := board.ClampWindow(f.ContextWindow, ceiling); f.ContextWindow > 0 && cfg.Role(r).Window == w {
			out[r+".context_window"] = fromFactJSON{Model: modelOf(r), Fact: f.ContextWindow, Value: w}
		}
		if f.MaxConcurrentCalls > 0 && (calls == 0 || f.MaxConcurrentCalls < calls) {
			callsModel, calls = modelOf(r), f.MaxConcurrentCalls
		}
	}
	if calls > 0 && cfg.MaxConcurrentCalls == calls {
		out["max_concurrent_calls"] = fromFactJSON{Model: callsModel, Fact: calls, Value: calls}
	}
	return out
}

// settingsModelFacts returns the model facts kept with the endpoints in
// the settings file, keyed as models_by_endpoint ("" for the default
// endpoint) and then by model. The settings file is read and checked on
// its owner's side, which sets this; nil means none are known.
var settingsModelFacts func(s *Server) board.FactsTable

// draftFacts is the model facts table with each endpoint's default model
// also under the model "" (a role whose model is empty runs on it).
func (s *Server) draftFacts() board.FactsTable {
	out := board.FactsTable{}
	if settingsModelFacts == nil {
		return out
	}
	models := s.endpointModels()
	for ep, ms := range settingsModelFacts(s) {
		cp := map[string]board.ModelFacts{}
		for m, f := range ms {
			if m != "" && f.Check() == nil {
				cp[m] = f
			}
		}
		if d := models[ep].Default; d != "" {
			if f, ok := cp[d]; ok {
				cp[""] = f
			}
		}
		if len(cp) > 0 {
			out[ep] = cp
		}
	}
	return out
}

// ModelFactsEnv is the AF_MODEL_FACTS value for the af jobs this server
// starts (chat and board run): the facts as JSON, no secrets. Empty when
// none are known.
func (s *Server) ModelFactsEnv() string {
	t := unpriced(s.draftFacts())
	if len(t) == 0 {
		return ""
	}
	b, _ := json.Marshal(t)
	return string(b)
}

// endpointModelsJSON is what one endpoint offers: its models (empty when
// it lists none, and any model name may then be typed) and its default
// model ("" when it has none).
type endpointModelsJSON struct {
	Models  []string `json:"models"`
	Default string   `json:"default"`
}

// endpointModels lists every endpoint's models, keyed "" for the default
// endpoint and by name for the others. The default endpoint's default
// model is listed first when its list names models but not that one.
func (s *Server) endpointModels() map[string]endpointModelsJSON {
	out := map[string]endpointModelsJSON{}
	f, err := s.loadSettings()
	if err != nil {
		return out
	}
	for _, e := range s.settings.endpoints(f) {
		m := endpointModelsJSON{Models: append([]string{}, e.Models...)}
		key := e.Name
		if e.Default {
			key = ""
			m.Default = s.settings.effective(f).Model
			if m.Default != "" && len(m.Models) > 0 && !slices.Contains(m.Models, m.Default) {
				m.Models = append([]string{m.Default}, m.Models...)
			}
		}
		out[key] = m
	}
	return out
}

// endpointKey is a configuration's endpoint as endpointModels keys it.
func endpointKey(name string) string {
	if name == defaultEndpointName {
		return ""
	}
	return name
}

// settingsBase is the configuration the form's defaults come from: the
// board's defaults within this server's ceilings, as a chat would post.
func settingsBase() board.Config {
	c := board.Defaults()
	if time.Duration(c.Limits.MaxWallTime) > ceilSessionWall {
		c.Limits.MaxWallTime = board.Duration(ceilSessionWall)
	}
	c.Escalation.Unanswered = board.UnansweredHold
	return c
}

// settingCeilings are this server's upper bounds on settings: the chat's
// caps and what a session reserves (its calls and wall time, in setup mode
// too), and outside setup
// the run ceilings on run time and context sizes.
func (s *Server) settingCeilings() map[string]int {
	m := map[string]int{
		"limits.max_model_calls":           ceilSessionCalls,
		"limits.max_planner_wakes":         ceilPlannerWakes,
		"limits.max_planner_calls":         ceilPlannerCalls,
		"limits.closing_calls":             ceilClosingCalls,
		"limits.max_wall_time_minutes":     int(ceilSessionWall / time.Minute),
		"escalation.decision_wait_minutes": maxDecisionWaitMinutes,
		"web.max_fetches":                  ceilWebFetches,
		"web.max_lookups":                  web.MaxLookupsCeiling,
		"web.site_failures":                web.SiteFailuresCeiling,
		"web.max_site_requests_per_task":   web.SiteRequestsCeiling,
		"box.max_commands":                 box.MaxCommandsCeiling,
		"box.timeout_seconds":              int(box.MaxTimeout / time.Second),
		"box.max_download_mb":              web.MaxDownloadMBCeiling,
		"box.max_connections":              web.MaxConnectionsCeiling,
		"web.timeout_seconds":              int(web.MaxTimeout / time.Second),
	}
	if !s.setup {
		for _, r := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
			m[r+".max_duration_minutes"] = int(ceilDuration / time.Minute)
			m[r+".context_window"] = ceilTokens
			m[r+".target_tokens"] = ceilTokens
		}
	}
	return m
}

// settingsGroups is the form with this server's choices (allowed folders,
// named endpoints) and ceilings filled in; current is the session's own
// root, offered even when no longer allowed so the form shows it.
func (s *Server) settingsGroups(current board.Config) []board.SettingGroup {
	groups := board.SettingsGroups(settingsBase())
	ceil := s.settingCeilings()
	var roots []string
	var eps []endpoint
	if f, err := s.loadSettings(); err == nil {
		roots, _ = s.rootsInEffect(f)
		eps = s.settings.endpoints(f)
	}
	models := s.endpointModels()
	facts := s.draftFacts()
	for gi := range groups {
		for fi := range groups[gi].Fields {
			f := &groups[gi].Fields[fi]
			if c, ok := ceil[f.Key]; ok && (f.Max == nil || *f.Max > c) {
				f.Max = &c
			}
			switch {
			case strings.HasSuffix(f.Key, ".context_window"):
				// The model's window, when the settings file knows it.
				if mf, ok := facts.RoleFacts(current, strings.TrimSuffix(f.Key, ".context_window")); ok && mf.ContextWindow > 0 {
					w := board.ClampWindow(mf.ContextWindow, s.contextCeiling())
					f.Default = w
					f.Help += fmt.Sprintf(" This model's window is %d tokens (from the endpoint's settings).", mf.ContextWindow)
					if w < mf.ContextWindow {
						f.Help += fmt.Sprintf(" This server allows up to %d.", w)
					}
				}
			case f.Key == "max_concurrent_calls":
				if n := facts.SessionCalls(current); n > 0 {
					f.Default = n
					f.Help += fmt.Sprintf(" These models take %d at once (from the endpoint's settings).", n)
				}
			case f.Key == "box.enabled" && s.noBox:
				f.Help = "Not possible here: " + strings.TrimPrefix(errNoBox.Error(), "there is ") + ". A session with this on runs without commands."
			case f.Key == "box.network" && s.noProxy:
				f.Help = "Not possible here: " + errNoProxy.Error() + "."
			case f.Key == "root":
				for _, r := range roots {
					f.Choices = append(f.Choices, board.SettingChoice{Value: r, Label: r})
				}
				// The session's own folder is offered first when it is not
				// one of the allowed roots (a folder inside one, or one no
				// longer allowed, which a run would refuse).
				if current.Root != "" && !slices.Contains(roots, current.Root) {
					label := current.Root
					if _, err := s.allowedRoot(current.Root); err != nil {
						label += " (not allowed now)"
					}
					f.Choices = append([]board.SettingChoice{{Value: current.Root, Label: label}}, f.Choices...)
				}
				f.Default = ""
				if len(roots) > 0 {
					f.Default = roots[0]
				}
			case f.Key == "endpoint":
				f.Choices = []board.SettingChoice{{Value: "", Label: "the default endpoint"}}
				for _, e := range eps {
					if !e.Default {
						f.Choices = append(f.Choices, board.SettingChoice{Value: e.Name, Label: e.Name})
					}
				}
			case strings.HasSuffix(f.Key, ".model"):
				// A choice of the endpoint's models when it lists any;
				// free text only when it lists none.
				m := models[endpointKey(current.Endpoint)]
				f.Default = m.Default
				if len(m.Models) > 0 {
					f.Kind = board.KindChoice
					f.Max = nil
					f.Choices = nil
					for _, name := range m.Models {
						label := name
						if name == m.Default {
							label += " (the endpoint's default)"
						}
						f.Choices = append(f.Choices, board.SettingChoice{Value: name, Label: label})
					}
					f.Help = "One of the endpoint's models. Change the endpoint and this list changes with it."
				} else {
					f.Help = "This endpoint lists no models: type a model name it serves."
					if m.Default != "" {
						f.Help += " Empty means its default, " + m.Default + "."
					}
				}
			}
		}
	}
	return groups
}

// checkDraftSettings checks a configuration against what only this server
// knows: the folder is allowed (returning it as the allow-list has it),
// the endpoint is named here, the models are plain names and the numbers
// are within the ceilings. It returns the setting at fault. only, when
// not nil, limits the check to those keys (a change checks what it
// changes; a run checks everything).
func (s *Server) checkDraftSettings(c board.Config, only []string) (board.Config, string, error) {
	check := func(key string) bool { return only == nil || slices.Contains(only, key) }
	if only == nil {
		norm, err := c.Normalize()
		if err != nil {
			return c, "", err
		}
		c = norm
	}
	if check("root") {
		abs, err := s.allowedRoot(c.Root)
		if err != nil {
			return c, "root", err
		}
		c.Root = abs
	}
	if c.Endpoint != "" && check("endpoint") {
		if _, err := s.findEndpoint(c.Endpoint); err != nil {
			return c, "endpoint", err
		}
	}
	// A model must be one the endpoint lists, when it lists any (checked
	// for every role when the endpoint changes, since the lists change
	// with it); empty means the endpoint's default, which must exist.
	models := s.endpointModels()[endpointKey(c.Endpoint)]
	for _, r := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
		key := r + ".model"
		if !check(key) && !check("endpoint") {
			continue
		}
		m := c.Role(r).Model
		switch {
		case m == "" && models.Default == "":
			return c, key, errors.New("choose a model: this endpoint has no default model")
		case m == "":
		case checkModelName(m) != nil:
			return c, key, checkModelName(m)
		case len(models.Models) > 0 && !slices.Contains(models.Models, m):
			return c, key, fmt.Errorf("%q is not one of the endpoint's models (%s)", m, strings.Join(models.Models, ", "))
		}
	}
	// Said when it is turned on. A draft that has it on already (made where
	// there was a box) runs without it, as its runner is told (boxEnv).
	if c.Box.Enabled && s.noBox && only != nil && check("box.enabled") {
		return c, "box.enabled", errNoBox
	}
	if c.Box.Network && s.noProxy && only != nil && check("box.network") {
		return c, "box.network", errNoProxy
	}
	vals := board.SettingsOf("", c)
	ceil := s.settingCeilings()
	keys := make([]string, 0, len(ceil))
	for k := range ceil {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if !check(key) {
			continue
		}
		if key == "escalation.decision_wait_minutes" && (c.Escalation.Hold() || len(c.Escalation.Kinds) == 0 && len(c.Web.Sites) == 0) {
			continue // no waiting time applies
		}
		if n, ok := vals[key].(int); ok && n > ceil[key] {
			return c, key, fmt.Errorf("must be at most %d here, got %d", ceil[key], n)
		}
	}
	return c, "", nil
}

// loadSessionConfig reads a session and its configuration for the routes
// here, writing the error response when it cannot.
func (s *Server) loadSessionConfig(w http.ResponseWriter, r *http.Request) (*store.DB, store.Session, board.Config, bool) {
	id := r.PathValue("id")
	if !boardSessionID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "not a session id")
		return nil, store.Session{}, board.Config{}, false
	}
	db := s.storeOr503(w)
	if db == nil {
		return nil, store.Session{}, board.Config{}, false
	}
	sess, err := db.GetSession(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no session "+id)
		return nil, sess, board.Config{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, sess, board.Config{}, false
	}
	cfg, err := board.ParseConfig(sess.ConfigJSON)
	if err != nil {
		// A session recorded with settings this version would refuse (an
		// old one, say) is still shown: read leniently over the defaults.
		// A draft's are checked again when it is changed or run.
		cfg = board.Defaults()
		json.Unmarshal([]byte(sess.ConfigJSON), &cfg)
	}
	return db, sess, cfg, true
}

func (s *Server) settingsJSON(ctx context.Context, db *store.DB, sess store.Session, cfg board.Config) draftSettingsJSON {
	state, _ := board.StateOf(ctx, db, sess)
	facts := s.draftFacts()
	models := s.endpointModels()
	var names []string
	for _, m := range models {
		names = append(names, m.Models...)
		names = append(names, m.Default)
	}
	for _, r := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
		names = append(names, cfg.Role(r).Model)
	}
	seed := sessionSeed(ctx, db, sess.ID)
	groups := s.settingsGroups(cfg)
	if seed != nil {
		lockRoot(groups, seed.Source)
	}
	return draftSettingsJSON{Session: sess.ID, State: state, Editable: sess.Draft && sess.EndedAt.IsZero(), CopiedFrom: sess.CopiedFrom,
		SeededFrom: seedJSONOf(seed, 0),
		Settings:   board.SettingsOf(sess.Goal, cfg), Groups: groups, ModelsByEndpoint: models, ModelFacts: facts,
		FromFacts: s.fromFacts(cfg, facts), MeasuredRatios: s.measuredRatios(ctx, names), ModelFactsBounds: modelFactsBounds()}
}

func (s *Server) handleDraftSettings(w http.ResponseWriter, r *http.Request) {
	db, sess, cfg, ok := s.loadSessionConfig(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.settingsJSON(r.Context(), db, sess, cfg))
}

// writeSettingsRefusal writes a refused setting: 400 {error, field}.
func writeSettingsRefusal(w http.ResponseWriter, field string, err error) {
	var se *board.SettingsError
	if errors.As(err, &se) {
		field, err = se.Field, se.Err
	}
	body := map[string]string{"error": strings.TrimPrefix(err.Error(), "board: ")}
	if field != "" {
		body["field"] = field
		body["error"] = field + ": " + body["error"]
	}
	if errors.Is(err, errLocked) {
		body["code"] = "locked"
		writeJSON(w, http.StatusForbidden, body)
		return
	}
	writeJSON(w, http.StatusBadRequest, body)
}

// draftGate allows one draft change in flight per session and a few in all.
var draftGate stopGate

// changeDraft reserves a change to a draft, or its start, or answers 409:
// another is in flight, or the job that starts it has not ended.
func (s *Server) changeDraft(w http.ResponseWriter, id string) (release func(), ok bool) {
	release, refusal := draftGate.acquire(id)
	if release == nil {
		writeCode(w, http.StatusConflict, "busy", strings.ReplaceAll(refusal, "stop", "change"))
		return nil, false
	}
	if s.launcher != nil && s.launcher.starting(id) {
		release()
		writeCode(w, http.StatusConflict, "busy", "session "+id+" is being started: its settings are those it starts with")
		return nil, false
	}
	return release, true
}

func (s *Server) handleDraftUpdate(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Settings map[string]any `json:"settings"`
	}
	if !decodeBody(w, r, &q) {
		return
	}
	db, sess, cfg, ok := s.loadSessionConfig(w, r)
	if !ok {
		return
	}
	if !sess.Draft || !sess.EndedAt.IsZero() {
		writeError(w, http.StatusConflict, "session "+sess.ID+" is not a draft: its settings are as it started")
		return
	}
	if len(q.Settings) == 0 {
		writeError(w, http.StatusBadRequest, "no settings to change")
		return
	}
	in := q.Settings
	if root, ok := in["root"].(string); ok {
		abs, err := s.allowedRoot(strings.TrimSpace(root))
		if err != nil {
			writeSettingsRefusal(w, "root", err)
			return
		}
		in["root"] = abs
		if abs != cfg.Root && sessionSeed(r.Context(), db, sess.ID) != nil {
			writeSettingsRefusal(w, "root", board.ErrSeededRoot)
			return
		}
	}
	_, next, changed, err := board.ApplySettings(sess.Goal, cfg, in)
	if err != nil {
		writeSettingsRefusal(w, "", err)
		return
	}
	// A change of model or endpoint brings the new models' windows and
	// calls at once, where they followed the old models' and this change
	// does not set them.
	if refill := s.refillFacts(cfg, next, changed, in); len(refill) > 0 {
		for k, v := range refill {
			in[k] = v
		}
		if _, next, changed, err = board.ApplySettings(sess.Goal, cfg, in); err != nil {
			writeSettingsRefusal(w, "", err)
			return
		}
	}
	if _, field, err := s.checkDraftSettings(next, changed); err != nil {
		writeSettingsRefusal(w, field, err)
		return
	}
	if len(changed) > 0 {
		if s.launcher == nil {
			writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board settings")
			return
		}
		release, ok := s.changeDraft(w, sess.ID)
		if !ok {
			return
		}
		set := map[string]any{}
		for _, k := range changed {
			set[k] = in[k]
		}
		b, _ := json.Marshal(set)
		out, runErr := boardStopCommand(r.Context(), s.launcher.exe,
			[]string{"board", "settings", sess.ID, "--db=" + s.path, "--set=" + string(b), "--by=" + byOf(r)}, scrubbedEnv())
		release()
		if runErr != nil {
			code, why := commandFailure(out, runErr)
			writeJSON(w, code, map[string]string{"error": "af board settings refused: " + why})
			return
		}
	}
	after, err := db.GetSession(r.Context(), sess.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	acfg, err := board.ParseConfig(after.ConfigJSON)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.settingsJSON(r.Context(), db, after, acfg))
}

// handleDraftRun runs a draft: a start like any other (limits, reserve,
// the in-page agent rule, the job sandbox), as af board run ID --detach,
// which marks the draft run and starts its runner in the background. The
// job ends at once; the session goes on.
func (s *Server) handleDraftRun(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > 0 {
		var q struct{}
		if !decodeBody(w, r, &q) {
			return
		}
	}
	// What is reserved is worked out from the settings the draft has now. It
	// cannot be changed from here until its start has read them, and one
	// changed some other way is not run (LaunchSpec.Config).
	release, ok := s.changeDraft(w, r.PathValue("id"))
	if !ok {
		return
	}
	defer release()
	db, sess, cfg, ok := s.loadSessionConfig(w, r)
	if !ok {
		return
	}
	goal, config := 0, sess.ConfigJSON // a follow-on goal run (followon_api.go)
	if !sess.Draft {
		gs, err := db.SessionGoals(r.Context(), sess.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if goal = nextReadyGoal(gs); goal == 0 {
			why := "session " + sess.ID + " is not a draft: it has been run already, and has no goal ready to run"
			if sess.EndedAt.IsZero() {
				why = "session " + sess.ID + " is not a draft, and its current goal has not ended: a follow-on goal runs once it has"
			}
			writeCode(w, http.StatusConflict, "not_ready", why)
			return
		}
	} else if !sess.EndedAt.IsZero() {
		writeError(w, http.StatusConflict, "session "+sess.ID+" is not a draft: it has been run already")
		return
	}
	checked, field, err := s.checkDraftSettings(cfg, nil)
	if err != nil {
		writeSettingsRefusal(w, field, err)
		return
	}
	model := cmpOr(cfg.Planner.Model, cfg.Worker.Model, cfg.Reviewer.Model)
	env, ep, err := s.jobEnvAt(cfg.Endpoint, model)
	if err != nil {
		writeSettingsRefusal(w, "endpoint", err)
		return
	}
	// The runner reads only the draft's folder; the calls and tokens its
	// own limits allow are held for it until it ends (limits.go). A
	// follow-on goal starts the same way: af board run ID marks the goal
	// started, and its runner works on it with a fresh allowance.
	if goal > 0 {
		config = ""
		aw := &addGoalTo{ResponseWriter: w, n: goal}
		defer aw.finish()
		w = aw
	}
	s.startJob(w, r, LaunchSpec{Subcommand: "board", Args: []string{"run", sess.ID, "-db=" + s.path, "-detach"}, Env: env,
		Endpoints: []string{ep.Name}, Root: checked.Root, Session: sess.ID, Config: config,
		Shares: sessionShares(checked, s.draftFacts(), s.contextCeiling())})
}

func cmpOr(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

var copiedLine = regexp.MustCompile(`(?m)^session: (\S+)$`)

// handleSessionCopy makes a new draft from any session; with
// {"with_board": true}, seeded with a snapshot of its board (seeded_api.go).
func (s *Server) handleSessionCopy(w http.ResponseWriter, r *http.Request) {
	var q copyRequest
	if r.ContentLength > 0 {
		if !decodeBody(w, r, &q) {
			return
		}
	}
	if !checkCopyRequest(w, r, &q) {
		return
	}
	db, sess, _, ok := s.loadSessionConfig(w, r)
	if !ok {
		return
	}
	if q.WithBoard && sess.Draft {
		writeCode(w, http.StatusConflict, "draft", "Session "+sess.ID+" is a draft that has not run: it has no board to carry. Copy it without the board.")
		return
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board copy")
		return
	}
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, s.copyArgs(r, sess.ID, q), scrubbedEnv())
	if runErr != nil {
		copyFailure(w, out, runErr)
		return
	}
	m := copiedLine.FindStringSubmatch(out)
	if m == nil {
		writeError(w, http.StatusInternalServerError, "af board copy did not say the new session's id")
		return
	}
	body := map[string]any{"id": m[1], "copied_from": sess.ID}
	if q.WithBoard {
		body["seeded_from"] = seedJSONOf(sessionSeed(r.Context(), db, m[1]), 0)
	}
	writeJSON(w, http.StatusCreated, body)
}

// handleDraftDelete deletes a draft never run.
func (s *Server) handleDraftDelete(w http.ResponseWriter, r *http.Request) {
	_, sess, _, ok := s.loadSessionConfig(w, r)
	if !ok {
		return
	}
	if !sess.Draft || !sess.EndedAt.IsZero() {
		writeError(w, http.StatusConflict, "session "+sess.ID+" is not a draft: only a draft that was never run can be deleted")
		return
	}
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot find this program's own executable to run af board delete")
		return
	}
	release, ok := s.changeDraft(w, sess.ID)
	if !ok {
		return
	}
	defer release()
	out, runErr := boardStopCommand(r.Context(), s.launcher.exe, []string{"board", "delete", sess.ID, "--db=" + s.path, "--by=" + byOf(r)}, scrubbedEnv())
	if runErr != nil {
		code, why := commandFailure(out, runErr)
		writeJSON(w, code, map[string]string{"error": "af board delete refused: " + why})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": sess.ID})
}

// refillFacts returns the settings a change of model or endpoint (from
// before to next) brings with it from the model facts: each changed
// role's window and the calls at once, where in does not set them.
func (s *Server) refillFacts(before, next board.Config, changed []string, in map[string]any) map[string]any {
	moved := false
	for _, k := range changed {
		if k == "endpoint" || strings.HasSuffix(k, ".model") {
			moved = true
		}
	}
	if !moved {
		return nil
	}
	keep := map[string]bool{}
	for k := range in {
		keep[k] = true
	}
	refilled := board.RefillModelFacts(before, next, s.draftFacts(), keep, s.contextCeiling())
	out := map[string]any{}
	for _, r := range []string{board.RolePlanner, board.RoleWorker, board.RoleReviewer} {
		if w := refilled.Role(r).Window; w != next.Role(r).Window {
			out[r+".context_window"] = w
		}
	}
	if refilled.MaxConcurrentCalls != next.MaxConcurrentCalls {
		out["max_concurrent_calls"] = refilled.MaxConcurrentCalls
	}
	return out
}
