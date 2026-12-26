package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/andycop/agent-framework/board"
)

// Model settings: GET and PUT /api/settings, write mode only. No response
// ever carries the key, only whether one is set and where it comes from.

func init() {
	addWriteRoutes(
		route{"GET /api/settings", (*Server).handleGetSettings},
		route{"PUT /api/settings", (*Server).handlePutSettings},
	)
}

type settingsJSON struct {
	Path string `json:"path"`
	// In effect (environment first, then the file).
	BaseURL       string   `json:"base_url"`
	BaseURLSource string   `json:"base_url_source"`
	Model         string   `json:"model"`
	ModelSource   string   `json:"model_source"`
	Models        []string `json:"models"`
	KeySet        bool     `json:"key_set"`
	KeySource     string   `json:"key_source"`
	// As saved in the file, for the form.
	SavedBaseURL string   `json:"saved_base_url"`
	SavedModel   string   `json:"saved_model"`
	SavedModels  []string `json:"saved_models"`
	// SavedModelFacts are the default endpoint's per-model facts as saved.
	SavedModelFacts map[string]board.ModelFacts `json:"saved_model_facts"`
	// ModelFactsBounds are each fact's lowest and highest value, and
	// MeasuredRatios each model's estimate ratio as measured from its
	// recent calls (models with none left out), for the facts form.
	ModelFactsBounds map[string][2]float64        `json:"model_facts_bounds"`
	MeasuredRatios   map[string]measuredRatioJSON `json:"measured_ratios"`
	SavedKeySet      bool                         `json:"saved_key_set"`
	// Budget is the money this server may spend: budget.budget_usd is the
	// setting in effect, SavedBudget the one in the file (null: the default).
	Budget      budgetJSON `json:"budget"`
	SavedBudget *float64   `json:"saved_budget_usd"`
	// Env lists the environment variables that override the file.
	Env []string `json:"env"`
	// Setup is true in setup mode. Outside it, Locked names the fields the
	// server refuses to change and SetupHint says how to unlock them (also
	// when nothing is configured at all).
	Setup     bool     `json:"setup"`
	Locked    []string `json:"locked"`
	SetupHint string   `json:"setup_hint,omitempty"`
	// Roots are the folders runs may read outside setup mode, and where
	// that list comes from (settings file, default, unset).
	Roots       []string `json:"roots"`
	RootsSource string   `json:"roots_source"`
	// RootsProblem says why the roots are refused (container mode: a root
	// outside the corpus mount); runs cannot start until it is fixed.
	RootsProblem string `json:"roots_problem,omitempty"`
	// Endpoints are the extra endpoints forks may be sent to (the older
	// form, without keys).
	Endpoints []string `json:"endpoints"`
	// ModelEndpoints are the named endpoints as saved: name, base URL, key
	// reference (an environment variable name, never the key), whether
	// that variable is set, and the hand-written models.
	ModelEndpoints []endpointSettingJSON `json:"model_endpoints"`
	// EndpointNames are the endpoints in effect, default first.
	EndpointNames []string `json:"endpoint_names"`
}

// settingsUpdate is the PUT body. A null or missing field is left as it
// is. api_key sets the key when non-empty; clear_key removes it.
type settingsUpdate struct {
	BaseURL *string   `json:"base_url"`
	Model   *string   `json:"model"`
	Models  *[]string `json:"models"`
	// ModelFacts replaces the default endpoint's per-model facts.
	ModelFacts *map[string]board.ModelFacts `json:"model_facts"`
	// BudgetUSD is the money the server may spend until it is restarted.
	BudgetUSD *float64 `json:"budget_usd"`
	APIKey    *string  `json:"api_key"`
	ClearKey  bool     `json:"clear_key"`
	// Setup mode only, with base_url and the key.
	Roots          *[]string         `json:"roots"`
	Endpoints      *[]string         `json:"endpoints"`
	ModelEndpoints *[]endpointConfig `json:"model_endpoints"`
}

// lockedFields are the settings only setup mode may change.
var lockedFields = []string{"base_url", "api_key", "roots", "endpoints", "model_endpoints", "model_facts", "budget_usd"}

func (s *Server) settingsOut(ctx context.Context, f settingsFile) settingsJSON {
	e := s.settings.effective(f)
	out := settingsJSON{
		Path: s.settings.path, BaseURLSource: e.BaseURLSource, Model: e.Model, ModelSource: e.ModelSource,
		Models: e.Models, KeySet: e.Key != "", KeySource: e.KeySource,
		SavedBaseURL: f.BaseURL, SavedModel: f.Model, SavedModels: append([]string{}, f.Models...), SavedKeySet: f.APIKey != "",
		SavedBudget:     f.BudgetUSD,
		SavedModelFacts: orEmptyFacts(f.ModelFacts), ModelFactsBounds: modelFactsBounds(),
		Env: []string{}, Setup: s.setup, Locked: []string{}, Endpoints: []string{},
	}
	if e.BaseURL != "" {
		out.BaseURL = displayURL(e.BaseURL)
	}
	out.Roots, out.RootsSource = s.rootsInEffect(f)
	if err := s.containerRootsProblem(f); err != nil {
		out.RootsProblem = err.Error()
	}
	for _, u := range f.Endpoints {
		out.Endpoints = append(out.Endpoints, displayURL(u))
	}
	out.ModelEndpoints = s.endpointSettingsOut(f)
	if out.MeasuredRatios = s.measuredRatios(ctx, nil); out.MeasuredRatios == nil {
		out.MeasuredRatios = map[string]measuredRatioJSON{}
	}
	out.EndpointNames = []string{}
	for _, e := range s.settings.endpoints(f) {
		out.EndpointNames = append(out.EndpointNames, e.Name)
	}
	if !s.setup {
		out.Locked = append(out.Locked, lockedFields...)
		switch {
		case e.BaseURL == "" && e.Key == "":
			out.SetupHint = "No endpoint or API key is configured, and the environment provides none. Restart with af serve --write --setup to set them here, or set AF_BASE_URL and AF_API_KEY before starting af serve."
		case e.BaseURL == "":
			out.SetupHint = "No endpoint is configured, and the environment provides none. Restart with af serve --write --setup to set it here, or set AF_BASE_URL before starting af serve."
		case e.Key == "":
			out.SetupHint = "No API key is configured, and the environment provides none. Restart with af serve --write --setup to set it here, or set AF_API_KEY before starting af serve (a local server may not need one)."
		default:
			out.SetupHint = "The endpoints, API keys, allowed root folders and extra endpoints are locked. Restart with af serve --write --setup to change them."
		}
	}
	for _, k := range []string{envBaseURL, envModel, envKey} {
		if s.getenv(k) != "" {
			out.Env = append(out.Env, k)
		}
	}
	return out
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	f, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeSettings(w, r, f)
}

// writeSettings answers with the settings and the budget. The settings' lock
// must be free: the budget's is always taken first.
func (s *Server) writeSettings(w http.ResponseWriter, r *http.Request, f settingsFile) {
	out := s.settingsOut(r.Context(), f)
	out.Budget = s.budget(r.Context())
	writeFor(w, r, http.StatusOK, out)
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	if before, f, ok := s.putSettings(w, r); ok {
		s.recordSettings(r, before, f)
		s.writeSettings(w, r, f)
	}
}

// putSettings checks and saves a change of settings, or writes the refusal.
func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) (before, f settingsFile, ok bool) {
	var u settingsUpdate
	if !decodeBody(w, r, &u) {
		return
	}
	if !s.setup {
		var asked []string
		if u.BaseURL != nil {
			asked = append(asked, "the endpoint base URL")
		}
		if (u.APIKey != nil && *u.APIKey != "") || u.ClearKey {
			asked = append(asked, "the API key")
		}
		if u.Roots != nil {
			asked = append(asked, "the allowed root folders")
		}
		if u.Endpoints != nil {
			asked = append(asked, "the extra endpoints")
		}
		if u.ModelEndpoints != nil {
			asked = append(asked, "the named endpoints")
		}
		if u.ModelFacts != nil {
			asked = append(asked, "the model facts")
		}
		if u.BudgetUSD != nil {
			asked = append(asked, "the budget")
		}
		if len(asked) > 0 {
			writeRefusal(w, lockedError{"cannot change " + strings.Join(asked, ", ") + " here: " + setupHint + ". " +
				"The model and the model list can be changed without it."})
			return
		}
	}
	s.settings.mu.Lock()
	defer s.settings.mu.Unlock()
	f, err := s.settings.load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	before = f
	if u.BaseURL != nil {
		v := strings.TrimSpace(*u.BaseURL)
		if v != "" {
			if err := checkBaseURL(v); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		f.BaseURL = v
	}
	if u.Model != nil {
		v := strings.TrimSpace(*u.Model)
		if v != "" {
			if err := checkModelName(v); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		f.Model = v
	}
	if u.Models != nil {
		ms, err := cleanModels(*u.Models)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.Models = ms
	}
	if u.ModelFacts != nil {
		f.ModelFacts = *u.ModelFacts
	}
	// Checked against the model list as it will be saved, so a new list
	// that drops a model with facts is refused, not saved for the next
	// start to refuse.
	mf, err := cleanModelFacts(f.ModelFacts, f.Models)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	f.ModelFacts = mf
	if u.BudgetUSD != nil {
		if err := checkBudget(u.BudgetUSD); err != nil {
			writeField(w, "budget_usd", err.Error())
			return
		}
		f.BudgetUSD = u.BudgetUSD
	}
	if u.APIKey != nil && *u.APIKey != "" {
		// Keys are never written to the settings file, in any mode.
		writeError(w, http.StatusBadRequest, "keys are not saved in the settings file: set AF_API_KEY (in .env or the environment af serve "+
			"starts from) for the default endpoint, and name an AF_KEY_<NAME> variable as the key reference of each other endpoint")
		return
	}
	if u.ClearKey {
		f.APIKey = ""
	}
	if u.Roots != nil {
		rs, err := cleanRoots(*u.Roots)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		for _, r := range rs {
			if err := s.containerRoot(r); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		f.Roots = rs
	}
	if u.Endpoints != nil {
		es, err := cleanEndpoints(*u.Endpoints)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.Endpoints = es
	}
	if u.ModelEndpoints != nil {
		es, err := cleanEndpointConfigs(*u.ModelEndpoints)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f.ModelEndpoints = es
	}
	if actor, _ := actorOf(r); actor == actorAgent && !sameMoney(before, f) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may change the budget or a model's price")
		return
	}
	if err := s.settings.save(f); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errKeyInFile) {
			code = http.StatusConflict
		}
		writeError(w, code, "could not save settings: "+err.Error())
		return
	}
	return before, f, true
}

// decodeBody reads a JSON request body into v, refusing unknown fields and
// trailing data. It writes the error response and returns false on failure.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "request body too large") {
			code = http.StatusRequestEntityTooLarge
		}
		writeError(w, code, "bad request body: "+err.Error())
		return false
	}
	if dec.More() {
		writeError(w, http.StatusBadRequest, "bad request body: trailing data")
		return false
	}
	return true
}
