package serve

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/tools"
)

// Launching runs from the page, write mode only:
//
//	GET  /api/launch/options  choices for the ask box
//	POST /api/launch/run      start af run
//	GET  /api/launch/job      the running or last job, with its output
//	POST /api/launch/stop     stop the running job
//
// POST /api/launch/fork (fork_api.go) works the same way: validate fields,
// build the argument list, call startJob.

func init() {
	addWriteRoutes(
		route{"GET /api/launch/options", (*Server).handleLaunchOptions},
		route{"POST /api/launch/run", (*Server).handleLaunchRun},
		route{"POST /api/launch/preview/run", (*Server).handlePreviewRun},
		route{"GET /api/launch/job", (*Server).handleJob},
		route{"GET /api/launch/changes", (*Server).handleChanges},
		route{"POST /api/launch/stop", (*Server).handleStop},
	)
}

// Defaults and limits for af run fields. The defaults mirror af run's own
// flag defaults (cmd/af/run.go).
const (
	defaultMaxTurns    = 30
	defaultMaxDuration = "15m"
	maxTaskBytes       = 16 << 10 // stays well inside Windows' command-line limit
	maxMaxTurns        = 1000
	maxMaxDuration     = 24 * time.Hour
	maxTokenSetting    = 10_000_000
	maxTemperature     = 5
	runMatchSlack      = 2 * time.Second
)

type corpusJSON struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type launchDefaultsJSON struct {
	Policy      string   `json:"policy"`
	Tools       []string `json:"tools"`
	MaxTurns    int      `json:"max_turns"`
	MaxDuration string   `json:"max_duration"`
	Target      int      `json:"target"`
	Window      int      `json:"window"`
}

type launchOptionsJSON struct {
	Policies  []string           `json:"policies"`
	Tools     []string           `json:"tools"`
	Corpus    []corpusJSON       `json:"corpus"`
	CorpusDir string             `json:"corpus_dir"` // absolute; empty when it does not exist
	Defaults  launchDefaultsJSON `json:"defaults"`
	// PolicyOptions are the tuning flags offered under Advanced.
	PolicyOptions []policyOption `json:"policy_options"`
	// CanLaunch is false when there is no program to launch; Problem says why.
	CanLaunch bool   `json:"can_launch"`
	Problem   string `json:"problem,omitempty"`
	// Roots are the folders a run may read (outside setup mode anything
	// else is refused); Setup says whether that limit is lifted, and
	// RootsHint explains the limit and how to change it.
	Roots     []string `json:"roots"`
	Setup     bool     `json:"setup"`
	RootsHint string   `json:"roots_hint"`
}

func (s *Server) handleLaunchOptions(w http.ResponseWriter, r *http.Request) {
	out := launchOptionsJSON{
		Policies: policy.Names(), Tools: tools.Names(), Corpus: []corpusJSON{},
		Defaults: launchDefaultsJSON{
			Policy: "none", Tools: tools.DefaultNames(), MaxTurns: defaultMaxTurns, MaxDuration: defaultMaxDuration,
		},
		PolicyOptions: policyOptions,
		CanLaunch:     s.launcher != nil,
	}
	if s.launchErr != nil {
		out.Problem = "cannot find this program's own executable: " + s.launchErr.Error()
	}
	f, err := s.loadSettings()
	if err != nil {
		out.Problem = err.Error()
	}
	roots, _ := s.rootsInEffect(f)
	out.Roots, out.Setup = roots, s.setup
	rootsProblem := s.containerRootsProblem(f)
	switch {
	case rootsProblem != nil:
		out.RootsHint = rootsProblem.Error() + ". Fix the roots in Server settings (setup mode) or in the settings file."
	case s.inContainer:
		mount, err := s.corpusMount()
		if err != nil {
			out.RootsHint = "In the container, runs may read only the corpus mount, and " + err.Error() + "."
		} else {
			out.RootsHint = "In the container, runs may read only the corpus mount " + mount + " and the folders inside it."
		}
	case s.setup:
		out.RootsHint = "Setup mode: any existing folder may be used."
	case len(roots) == 0:
		out.RootsHint = "No root folders are allowed yet: create a corpus folder where af serve runs, or restart with af serve --write --setup and add one in Server settings."
		if _, problem := s.defaultRoot(); problem != "" {
			out.RootsHint = "No root folders are allowed yet: " + problem + ". Fix its owner or permissions, or restart with af serve --write --setup and add a folder in Server settings."
		}
	default:
		out.RootsHint = "Root folders are limited to " + strings.Join(roots, ", ") + " and the folders inside. Restart with af serve --write --setup to change the list."
	}
	// Offer the folders inside each allowed root (and, in setup mode, the
	// corpus directory), prefixed with the root's name when there are several.
	dirs := roots
	if rootsProblem != nil {
		dirs = nil // never list inside a refused root
	}
	if abs, err := filepath.Abs(s.corpusDir); err == nil {
		if st, err := os.Stat(abs); err == nil && st.IsDir() {
			out.CorpusDir = abs
			if s.setup && !slices.Contains(dirs, abs) {
				dirs = append([]string{abs}, dirs...)
			}
		}
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var found []corpusJSON
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if st, err := os.Stat(p); err == nil && st.IsDir() && !seen[p] {
				seen[p] = true
				name := e.Name()
				if len(dirs) > 1 {
					name = filepath.Base(dir) + "/" + name
				}
				found = append(found, corpusJSON{Name: name, Path: p})
			}
		}
		sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
		out.Corpus = append(out.Corpus, found...)
	}
	writeJSON(w, http.StatusOK, out)
}

// runRequest is the POST /api/launch/run body. Tools null means af run's
// default set; an empty list is refused.
type runRequest struct {
	Root        string    `json:"root"`
	Task        string    `json:"task"`
	Model       string    `json:"model"`
	Policy      string    `json:"policy"`
	Tools       *[]string `json:"tools"`
	MaxTurns    *int      `json:"max_turns"`
	MaxDuration string    `json:"max_duration"`
	Target      int       `json:"target"`
	Window      int       `json:"window"`
	Temperature *float64  `json:"temperature"`
	// Endpoint names the endpoint (endpoints.go); empty means the default.
	Endpoint string `json:"endpoint"`
	advancedRequest
}

// advancedRequest holds the options af run and af fork share: the model for
// a policy's own calls and the policies' tuning options. Zero or empty
// means the default, and the flag is left out.
type advancedRequest struct {
	AuxModel            string `json:"aux_model"`
	SummariseMaxTokens  int    `json:"summarise_max_tokens"`
	SummariseMinTokens  int    `json:"summarise_min_tokens"`
	SummariseInputChars int    `json:"summarise_input_chars"`
	SummariseMaxCalls   int    `json:"summarise_max_calls"`
	CurateMaxRows       int    `json:"curate_max_rows"`
	CuratePreviewChars  int    `json:"curate_preview_chars"`
	CurateAimPercent    int    `json:"curate_aim_percent"`
}

// policyOption is one policy tuning flag. Key is its field in the request
// body; the form builds its inputs from this table (launch options).
type policyOption struct {
	Key     string `json:"key"`
	Flag    string `json:"flag"`
	Policy  string `json:"policy"`
	Label   string `json:"label"`
	Help    string `json:"help"`
	Default int    `json:"default"`
	Max     int    `json:"max"`
	get     func(*advancedRequest) int
}

// maxPolicyOption bounds the policy tuning numbers.
const maxPolicyOption = 1_000_000

var policyOptions = []policyOption{
	{"summarise_max_tokens", "summarise-max-tokens", "summarise", "Summary reply cap", "tokens per summary reply",
		policy.DefaultSummariseMaxTokens, maxPolicyOption, func(a *advancedRequest) int { return a.SummariseMaxTokens }},
	{"summarise_min_tokens", "summarise-min-tokens", "summarise", "Smallest turn summarised", "smaller turns are masked instead (tokens)",
		policy.DefaultSummariseMinTokens, maxPolicyOption, func(a *advancedRequest) int { return a.SummariseMinTokens }},
	{"summarise_input_chars", "summarise-input-chars", "summarise", "Summary input cap", "characters of a turn quoted in one summary prompt",
		policy.DefaultSummariseInputChars, maxPolicyOption, func(a *advancedRequest) int { return a.SummariseInputChars }},
	{"summarise_max_calls", "summarise-max-calls", "summarise", "Summary calls per request", "cap on summary calls for one model request",
		policy.DefaultSummariseMaxCalls, maxPolicyOption, func(a *advancedRequest) int { return a.SummariseMaxCalls }},
	{"curate_max_rows", "curate-max-rows", "curate", "Index rows", "rows listed in the curator's index",
		policy.DefaultCurateMaxRows, maxPolicyOption, func(a *advancedRequest) int { return a.CurateMaxRows }},
	{"curate_preview_chars", "curate-preview-chars", "curate", "Preview characters", "characters of each index entry's preview",
		policy.DefaultCuratePreviewChars, maxPolicyOption, func(a *advancedRequest) int { return a.CuratePreviewChars }},
	{"curate_aim_percent", "curate-aim-percent", "curate", "Aim (% of target)", "share of the target the curator aims for",
		policy.DefaultCurateAimPercent, 100, func(a *advancedRequest) int { return a.CurateAimPercent }},
}

// args validates the advanced options and returns their flags, in a fixed
// order, leaving out the defaults.
func (a advancedRequest) args() ([]string, error) {
	var out []string
	if m := strings.TrimSpace(a.AuxModel); m != "" {
		if err := checkModelName(m); err != nil {
			return nil, fmt.Errorf("aux model: %w", err)
		}
		out = append(out, "-aux-model="+m)
	}
	for _, o := range policyOptions {
		switch v := o.get(&a); {
		case v < 0 || v > o.Max:
			return nil, fmt.Errorf("%s must be between 0 (the default, %d) and %d, got %d", o.Flag, o.Default, o.Max, v)
		case v > 0:
			out = append(out, "-"+o.Flag+"="+strconv.Itoa(v))
		}
	}
	return out, nil
}

// runArgs validates a run request and returns af run's arguments (after the
// subcommand), the absolute root, and the task as af run will record it.
// Every argument is one -flag=value element, so no value can be read as
// another flag.
func runArgs(q runRequest, dbPath string) (args []string, err error) {
	task := strings.TrimSpace(q.Task)
	switch {
	case task == "":
		return nil, errors.New("the task is empty")
	case len(task) > maxTaskBytes:
		return nil, fmt.Errorf("the task is longer than %d bytes", maxTaskBytes)
	case !utf8.ValidString(task) || strings.IndexByte(task, 0) >= 0:
		return nil, errors.New("the task is not valid text")
	}
	root := strings.TrimSpace(q.Root)
	if root == "" {
		return nil, errors.New("choose a root folder")
	}
	abs, err := checkRoot(root)
	if err != nil {
		return nil, err
	}
	pol := q.Policy
	if pol == "" {
		pol = "none"
	}
	if !slices.Contains(policy.Names(), pol) {
		return nil, fmt.Errorf("unknown policy %q (have %s)", pol, strings.Join(policy.Names(), ", "))
	}
	turns := defaultMaxTurns
	if q.MaxTurns != nil {
		turns = *q.MaxTurns
	}
	if turns < 1 || turns > maxMaxTurns {
		return nil, fmt.Errorf("max turns must be between 1 and %d", maxMaxTurns)
	}
	durText := strings.TrimSpace(q.MaxDuration)
	if durText == "" {
		durText = defaultMaxDuration
	}
	dur, err := time.ParseDuration(durText)
	if err != nil || dur <= 0 || dur > maxMaxDuration {
		return nil, fmt.Errorf("max duration %q: want a duration such as 90s or 15m, above zero and at most %s", durText, maxMaxDuration)
	}
	if q.Target < 0 || q.Target > maxTokenSetting || q.Window < 0 || q.Window > maxTokenSetting {
		return nil, fmt.Errorf("target and context window must be between 0 and %d tokens", maxTokenSetting)
	}
	args = []string{
		"-db=" + dbPath, "-task=" + task, "-root=" + abs, "-policy=" + pol,
		"-max-turns=" + strconv.Itoa(turns), "-max-duration=" + dur.String(),
		"-target-tokens=" + strconv.Itoa(q.Target), "-window=" + strconv.Itoa(q.Window),
	}
	if q.Tools != nil {
		names := *q.Tools
		if len(names) == 0 {
			return nil, errors.New("choose at least one tool")
		}
		known := tools.Names()
		seen := map[string]bool{}
		for _, n := range names {
			if !slices.Contains(known, n) {
				return nil, fmt.Errorf("unknown tool %q", n)
			}
			if seen[n] {
				return nil, fmt.Errorf("tool %q listed twice", n)
			}
			seen[n] = true
		}
		args = append(args, "-tools="+strings.Join(names, ","))
	}
	if q.Temperature != nil {
		t := *q.Temperature
		if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > maxTemperature {
			return nil, fmt.Errorf("temperature must be between 0 and %d", maxTemperature)
		}
		args = append(args, "-temperature="+strconv.FormatFloat(t, 'f', -1, 64))
	}
	adv, err := q.advancedRequest.args()
	if err != nil {
		return nil, err
	}
	return append(args, adv...), nil
}

// scrubbedEnv is this process's environment without any model setting or
// key: AF_BASE_URL, AF_MODEL, AF_API_KEY, every AF_KEY_<NAME> (the named
// endpoints' keys) and every AF_ENDPOINT_<n>_... variable. Subprocesses
// that call no model, such as af board stop, get it as it is, so no key
// reaches them; the others get one endpoint's settings added (jobEnvAt,
// forkEnv).
func scrubbedEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if isModelVar(k) {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// isModelVar reports whether an environment variable carries a model
// setting or key. Windows variable names are not case sensitive.
func isModelVar(k string) bool {
	k = strings.ToUpper(k)
	return k == envBaseURL || k == envModel || k == envKey ||
		strings.HasPrefix(k, keyEnvPrefix) || strings.HasPrefix(k, childEndpointPrefix)
}

// jobEnv is jobEnvAt for the default endpoint.
func (s *Server) jobEnv(model string) ([]string, error) {
	env, _, err := s.jobEnvAt("", model)
	return env, err
}

// jobEnvAt is the environment of a job that calls one endpoint (af run, af
// chat and the board sessions af chat starts): scrubbedEnv plus that
// endpoint's base URL and key, and nothing of any other endpoint. model,
// when set, is the job's model; otherwise the default endpoint uses the
// default model and any other endpoint needs one chosen. It also returns
// the endpoint, for the preview.
func (s *Server) jobEnvAt(name, model string) ([]string, endpoint, error) {
	ep, err := s.findEndpoint(name)
	if err != nil {
		return nil, endpoint{}, err
	}
	if model == "" && ep.Default {
		f, err := s.loadSettings()
		if err != nil {
			return nil, endpoint{}, err
		}
		model = s.settings.effective(f).Model
	}
	if model == "" {
		if ep.Default {
			return nil, endpoint{}, errors.New("no model: choose one, or set a default model in Server settings")
		}
		return nil, endpoint{}, fmt.Errorf("no model: choose one of endpoint %s's models", ep.Name)
	}
	if err := checkModelName(model); err != nil {
		return nil, endpoint{}, err
	}
	return ep.env(model), ep, nil
}

// env is scrubbedEnv plus this endpoint's base URL and key, and model as the
// job's model when there is one.
func (e endpoint) env(model string) []string {
	env := append(scrubbedEnv(), envBaseURL+"="+e.BaseURL)
	if model != "" {
		env = append(env, envModel+"="+model)
	}
	if e.key != "" {
		env = append(env, envKey+"="+e.key)
	}
	return env
}

// forkEnv is af fork's environment: scrubbedEnv, the default model (af fork
// itself takes models from the request or the parent), the default
// endpoint's base URL and key when the plan may use it (needDefault), and
// for each other endpoint the plan uses, AF_ENDPOINT_<n>_NAME, _URL and
// _KEY, which af fork matches to each run's endpoint so every run is sent
// its own endpoint's key and no other.
func (s *Server) forkEnv(eps []endpoint, needDefault bool) ([]string, error) {
	f, err := s.loadSettings()
	if err != nil {
		return nil, err
	}
	env := scrubbedEnv()
	if m := s.settings.effective(f).Model; m != "" {
		env = append(env, envModel+"="+m)
	}
	if needDefault {
		def, err := s.findEndpoint(defaultEndpointName)
		if err != nil {
			return nil, err
		}
		env = append(env, envBaseURL+"="+def.BaseURL)
		if def.key != "" {
			env = append(env, envKey+"="+def.key)
		}
	}
	n := 0
	for _, ep := range eps {
		if ep.Default {
			continue
		}
		n++
		env = append(env, childEndpointVar(n, "NAME")+"="+ep.Name, childEndpointVar(n, "URL")+"="+ep.BaseURL)
		if ep.key != "" {
			env = append(env, childEndpointVar(n, "KEY")+"="+ep.key)
		}
	}
	return env, nil
}

func (s *Server) handleLaunchRun(w http.ResponseWriter, r *http.Request)  { s.launchRun(w, r, false) }
func (s *Server) handlePreviewRun(w http.ResponseWriter, r *http.Request) { s.launchRun(w, r, true) }

// launchRun validates a run request and starts it, or with preview only
// reports what would start.
func (s *Server) launchRun(w http.ResponseWriter, r *http.Request, preview bool) {
	var q runRequest
	if !decodeBody(w, r, &q) {
		return
	}
	if strings.TrimSpace(q.Root) != "" {
		root, err := s.allowedRoot(q.Root)
		if err != nil {
			writeRefusal(w, err)
			return
		}
		q.Root = root
	}
	if _, err := runArgs(q, s.path); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	clamped := s.clampRun(&q)
	args, err := runArgs(q, s.path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	env, ep, err := s.jobEnvAt(q.Endpoint, strings.TrimSpace(q.Model))
	if err != nil {
		writeRefusal(w, err)
		return
	}
	s.launch(w, r, LaunchSpec{Subcommand: "run", Args: args, Env: env, Task: strings.TrimSpace(q.Task), Endpoints: []string{ep.Name},
		Models: withAux([]Use{{Endpoint: ep.Name, Model: strings.TrimSpace(q.Model)}}, q.AuxModel)}, clamped, preview)
}

// withAux adds the model of a policy's own calls to those a job may call:
// on the same endpoints, when it is set.
func withAux(models []Use, aux string) []Use {
	if aux = strings.TrimSpace(aux); aux == "" {
		return models
	}
	for _, m := range models {
		if u := (Use{Endpoint: m.Endpoint, Model: aux}); !slices.Contains(models, u) {
			models = append(models, u)
		}
	}
	return models
}

// startJob starts a job and writes 202 with it, or the refusal.
func (s *Server) startJob(w http.ResponseWriter, r *http.Request, spec LaunchSpec) {
	s.launch(w, r, spec, nil, false)
}

// previewJSON is what a preview reports: what would start, what was
// clamped, the calls it would reserve and what is left. It starts nothing.
type previewJSON struct {
	Preview  bool              `json:"preview"`
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	Clamped  map[string]string `json:"clamped,omitempty"`
	Set      map[string]string `json:"set,omitempty"`
	Reserve  int               `json:"reserve_calls"`
	Tokens   int               `json:"reserve_tokens"`
	USD      float64           `json:"reserve_usd"`
	Limits   limitsJSON        `json:"limits"`
	Busy     bool              `json:"busy"`
	MayStart bool              `json:"may_start"`
	// Endpoints names the endpoints the job would call (their keys travel
	// in its environment, never in the arguments).
	Endpoints []string `json:"endpoints,omitempty"`
	PriceNote string   `json:"price_note,omitempty"`
	// Advisory is what the person is told of the worst case; it stops nothing.
	Advisory *advisoryJSON `json:"advisory,omitempty"`
}

// launch checks a start against the limits (limits.go) and starts it,
// writing 202 with the job, or with preview reports what would happen and
// starts nothing. Every start from the viewer comes through here.
func (s *Server) launch(w http.ResponseWriter, r *http.Request, spec LaunchSpec, clamped map[string]string, preview bool) {
	if s.launcher == nil {
		writeError(w, http.StatusServiceUnavailable, "cannot launch: "+s.launchErr.Error())
		return
	}
	var set map[string]string
	if spec.Subcommand == "chat" {
		spec.Args, set = chatCaps(spec.Args)
	}
	spec = s.withModelFacts(spec)
	spec = s.boxEnv(s.webEnv(spec))
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	c := s.checkStartLocked(r, spec)
	spec.Unpriced = c.unpriced
	spec.Args = withStartedBy(spec.Args, startedByOf(c.actor, c.agent))
	if preview {
		if c.status != 0 && c.code == "locked" {
			writeLimitRefusal(w, c)
			return
		}
		cur, ok := s.launcher.Current()
		writeFor(w, r, http.StatusOK, previewJSON{Preview: true, Command: spec.Subcommand, Args: spec.Args, Clamped: clamped, Set: set, Tokens: c.tokens, USD: usd(c.usd), PriceNote: c.note,
			Reserve: c.calls, Limits: c.left, Busy: ok && cur.State == "running", MayStart: c.status == 0, Endpoints: spec.Endpoints, Advisory: c.advisory})
		return
	}
	if c.status != 0 {
		writeLimitRefusal(w, c)
		return
	}
	info, err := s.launcher.Start(spec)
	if err == nil {
		s.recordStartLocked(c, spec, info)
	}

	switch {
	case errors.Is(err, ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "busy"})
		return
	case errors.Is(err, ErrClosed):
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeFor(w, r, http.StatusAccepted, jobOut{Job: s.jobJSONOf(r, info), Clamped: clamped, Set: set, Reserve: c.calls, Tokens: c.tokens, USD: usd(c.usd), PriceNote: c.note, Advisory: c.advisory})
}

type jobJSON struct {
	ID            string   `json:"id"`
	Command       string   `json:"command"`
	Args          []string `json:"args"`
	State         string   `json:"state"`
	Started       string   `json:"started"`
	Ended         string   `json:"ended"`
	ExitCode      *int     `json:"exit_code"`
	Error         string   `json:"error"`
	Output        string   `json:"output"`
	OutputDropped int64    `json:"output_dropped"`
	// Runs lists the runs this job has created so far, newest first, found
	// in the database by start time (and task, for af run), or for a fork
	// job by its group.
	Runs []string `json:"runs"`
	// Group is the fork group a fork job reported; empty until then.
	Group string `json:"group,omitempty"`
}

type jobOut struct {
	Job *jobJSON `json:"job"`
	// Clamped lists the values lowered to the ceilings outside --setup.
	Clamped map[string]string `json:"clamped,omitempty"`
	// Set lists the caps passed as fixed arguments (af chat's, chatCaps).
	Set map[string]string `json:"set,omitempty"`
	// Reserve and Tokens are the model calls and input tokens held for the
	// job until it is settled.
	Reserve int `json:"reserve_calls"`
	Tokens  int `json:"reserve_tokens"`
	// USD is the money held, in dollars; PriceNote names the models priced
	// at the fallback rate because they have no price.
	USD       float64 `json:"reserve_usd"`
	PriceNote string  `json:"price_note,omitempty"`
	// Advisory is the worst case beside what was left before this start.
	Advisory *advisoryJSON `json:"advisory,omitempty"`
}

func (s *Server) jobJSONOf(r *http.Request, in JobInfo) *jobJSON {
	out := &jobJSON{
		ID: in.ID, Command: in.Subcommand, Args: in.Args, State: in.State,
		Started: timeJSON(in.Started), Ended: timeJSON(in.Ended), ExitCode: in.ExitCode, Error: in.Error,
		Output: in.Output, OutputDropped: in.OutputDropped,
	}
	if out.Group = s.jobGroup(r.Context(), in); out.Group != "" {
		out.Runs = s.groupRunIDs(r, out.Group)
	} else if in.Subcommand == "fork" {
		out.Runs = []string{} // a dry run, or no group yet: nothing to match by time
	} else {
		out.Runs = s.jobRuns(r, in)
	}
	return out
}

// groupRunIDs lists a group's runs, newest first.
func (s *Server) groupRunIDs(r *http.Request, group string) []string {
	out := []string{}
	db, err := s.store()
	if err != nil {
		return out
	}
	runs, err := db.GroupRuns(r.Context(), group, 1)
	if err != nil {
		return out
	}
	for i := len(runs) - 1; i >= 0; i-- {
		out = append(out, runs[i].ID)
	}
	return out
}

// jobRuns finds the runs a job created: runs that started after the job did
// (with a little slack for clock rounding) and, when the job names a task,
// carry that task. One job runs at a time, so this is exact unless a run is
// started from a terminal with the same task at the same moment.
func (s *Server) jobRuns(r *http.Request, in JobInfo) []string {
	out := []string{}
	db, err := s.store()
	if err != nil {
		return out
	}
	taskChars := utf8.RuneCountInString(in.Task) + 1
	runs, _, err := db.ListRuns(r.Context(), 20, 0, taskChars)
	if err != nil {
		return out
	}
	since := in.Started.Add(-runMatchSlack)
	for _, x := range runs {
		if x.StartedAt.Before(since) {
			continue
		}
		if in.Task != "" && x.Task != in.Task {
			continue
		}
		out = append(out, x.ID)
	}
	return out
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	if s.launcher == nil {
		writeFor(w, r, http.StatusOK, jobOut{})
		return
	}
	info, ok := s.launcher.Current()
	if !ok {
		writeFor(w, r, http.StatusOK, jobOut{})
		return
	}
	writeFor(w, r, http.StatusOK, jobOut{Job: s.jobJSONOf(r, info)})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if s.launcher == nil {
		writeError(w, http.StatusConflict, ErrNotRunning.Error())
		return
	}
	info, err := s.launcher.Stop()
	if errors.Is(err, ErrNotRunning) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeFor(w, r, http.StatusOK, jobOut{Job: s.jobJSONOf(r, info)})
}
