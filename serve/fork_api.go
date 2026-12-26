package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Forking from the page, write mode only:
//
//	POST /api/launch/fork  start af fork (or af fork --dry-run for a preview)
//
// The job is the same as af run's: GET /api/launch/job follows it, and for a
// fork job it also reports the group id once af fork has printed it.

func init() {
	addWriteRoutes(route{"POST /api/launch/fork", (*Server).handleLaunchFork},
		route{"POST /api/launch/preview/fork", (*Server).handlePreviewFork})
}

// Limits for af fork fields.
const (
	defaultForkMaxRuns = 12 // af fork's own default
	maxForkMaxRuns     = 200
	maxForkRepeats     = 100
	maxForkParallel    = 16
	maxForkAxisValues  = 20
	maxForkLabelBytes  = 200
	maxForkStep        = 1 << 20
)

// forkRequest is the POST /api/launch/fork body. Each axis list holds the
// values to try; an empty list means the parent's value.
type forkRequest struct {
	From     string   `json:"from"`
	At       int      `json:"at"`
	Policies []string `json:"policies"`
	Models   []string `json:"models"`
	BaseURLs []string `json:"base_urls"`
	// Pairs are endpoint-and-model values to try, in place of Models and
	// BaseURLs, so only models an endpoint has are planned on it.
	Pairs          []pairRequest `json:"pairs"`
	Temperatures   []float64     `json:"temperatures"`
	TargetTokens   []int         `json:"target_tokens"`
	ContextWindows []int         `json:"context_windows"`
	Mode           string        `json:"mode"`
	Repeats        int           `json:"repeats"`
	Control        bool          `json:"control"`
	Label          string        `json:"label"`
	Root           string        `json:"root"`
	Parallel       int           `json:"parallel"`
	MaxRuns        int           `json:"max_runs"`
	DryRun         bool          `json:"dry_run"`
	// MaxTurns (forward mode) and MaxDuration: 0 or empty means the
	// parent's.
	MaxTurns    int    `json:"max_turns"`
	MaxDuration string `json:"max_duration"`
	advancedRequest
}

// pairRequest is one endpoint-and-model value of a fork: an endpoint by
// name (endpoints.go; empty means the default) and a model.
type pairRequest struct {
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
}

var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// forkArgs validates a fork request and returns af fork's arguments (after
// the subcommand). Every argument is one -flag=value element.
func forkArgs(q forkRequest, dbPath string) ([]string, error) {
	from := strings.TrimSpace(q.From)
	if !runIDPattern.MatchString(from) {
		return nil, errors.New("choose the run to fork")
	}
	if q.At < 1 || q.At > maxForkStep {
		return nil, errors.New("the call to fork at must be 1 or more")
	}
	mode := q.Mode
	if mode == "" {
		mode = "step"
	}
	if mode != "step" && mode != "forward" {
		return nil, fmt.Errorf("mode must be step or forward, got %q", mode)
	}
	repeats := q.Repeats
	if repeats == 0 {
		repeats = 1
	}
	if repeats < 1 || repeats > maxForkRepeats {
		return nil, fmt.Errorf("repeats must be between 1 and %d", maxForkRepeats)
	}
	parallel := q.Parallel
	if parallel == 0 {
		parallel = 1
	}
	if parallel < 1 || parallel > maxForkParallel {
		return nil, fmt.Errorf("runs at once must be between 1 and %d", maxForkParallel)
	}
	maxRuns := q.MaxRuns
	if maxRuns == 0 {
		maxRuns = defaultForkMaxRuns
	}
	if maxRuns < 1 || maxRuns > maxForkMaxRuns {
		return nil, fmt.Errorf("max runs must be between 1 and %d", maxForkMaxRuns)
	}
	label := strings.TrimSpace(q.Label)
	if len(label) > maxForkLabelBytes || strings.ContainsAny(label, "\x00\r\n") {
		return nil, fmt.Errorf("the label must be one line of at most %d bytes", maxForkLabelBytes)
	}
	args := []string{"-db=" + dbPath, "-from=" + from, "-at=" + strconv.Itoa(q.At), "-mode=" + mode,
		"-repeats=" + strconv.Itoa(repeats), "-parallel=" + strconv.Itoa(parallel), "-max-runs=" + strconv.Itoa(maxRuns)}

	list := func(flag, what string, vals []string, check func(string) error) error {
		if len(vals) == 0 {
			return nil
		}
		if len(vals) > maxForkAxisValues {
			return fmt.Errorf("at most %d %s", maxForkAxisValues, what)
		}
		seen := map[string]bool{}
		for i, v := range vals {
			v = strings.TrimSpace(v)
			if v == "" || strings.ContainsAny(v, ",\x00\r\n") {
				return fmt.Errorf("%s %q is not valid (no commas or blanks)", what, vals[i])
			}
			if seen[v] {
				return fmt.Errorf("%s %q listed twice", what, v)
			}
			seen[v] = true
			if err := check(v); err != nil {
				return err
			}
			vals[i] = v
		}
		args = append(args, "-"+flag+"="+strings.Join(vals, ","))
		return nil
	}
	known := policy.Names()
	if err := list("policy", "policy", q.Policies, func(p string) error {
		if !slices.Contains(known, p) {
			return fmt.Errorf("unknown policy %q (have %s)", p, strings.Join(known, ", "))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := list("model", "model", q.Models, checkModelName); err != nil {
		return nil, err
	}
	if err := list("base-url", "base URL", q.BaseURLs, checkBaseURL); err != nil {
		return nil, err
	}
	if len(q.Pairs) > 0 {
		if len(q.Models) > 0 || len(q.BaseURLs) > 0 {
			return nil, errors.New("give endpoint-and-model pairs, or models and base URLs, not both")
		}
		var ps []string
		for i := range q.Pairs {
			p := &q.Pairs[i]
			p.Endpoint, p.Model = strings.TrimSpace(p.Endpoint), strings.TrimSpace(p.Model)
			if p.Endpoint == "" {
				p.Endpoint = defaultEndpointName
			}
			if err := checkEndpointName(p.Endpoint); err != nil {
				return nil, err
			}
			if err := checkModelName(p.Model); err != nil {
				return nil, err
			}
			ps = append(ps, p.Endpoint+"="+p.Model)
		}
		if err := list("pairs", "endpoint-and-model pair", ps, func(string) error { return nil }); err != nil {
			return nil, err
		}
	}
	var temps []string
	for _, t := range q.Temperatures {
		if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > maxTemperature {
			return nil, fmt.Errorf("temperatures must be between 0 and %d", maxTemperature)
		}
		temps = append(temps, strconv.FormatFloat(t, 'f', -1, 64))
	}
	if err := list("temperature", "temperature", temps, func(string) error { return nil }); err != nil {
		return nil, err
	}
	counts := func(flag, what string, vals []int) error {
		var ss []string
		for _, n := range vals {
			if n < 0 || n > maxTokenSetting {
				return fmt.Errorf("%s must be between 0 and %d tokens", what, maxTokenSetting)
			}
			ss = append(ss, strconv.Itoa(n))
		}
		return list(flag, what, ss, func(string) error { return nil })
	}
	if err := counts("target-tokens", "target tokens", q.TargetTokens); err != nil {
		return nil, err
	}
	if err := counts("context-window", "context window", q.ContextWindows); err != nil {
		return nil, err
	}
	if q.Control {
		args = append(args, "-control")
	}
	if label != "" {
		args = append(args, "-label="+label)
	}
	root := strings.TrimSpace(q.Root)
	if mode == "forward" && root == "" {
		return nil, errors.New("forward mode runs tools, so choose the root folder (the parent's corpus)")
	}
	if root != "" {
		abs, err := checkRoot(root)
		if err != nil {
			return nil, err
		}
		args = append(args, "-root="+abs)
	}
	if q.MaxTurns < 0 || q.MaxTurns > maxMaxTurns {
		return nil, fmt.Errorf("max turns must be between 0 (the parent's) and %d", maxMaxTurns)
	}
	if q.MaxTurns > 0 && mode != "forward" {
		return nil, errors.New("max turns applies to forward mode only")
	}
	if q.MaxTurns > 0 {
		args = append(args, "-max-turns="+strconv.Itoa(q.MaxTurns))
	}
	if d := strings.TrimSpace(q.MaxDuration); d != "" {
		dur, err := time.ParseDuration(d)
		if err != nil || dur <= 0 || dur > maxMaxDuration {
			return nil, fmt.Errorf("max duration %q: want a duration such as 90s or 15m, above zero and at most %s", d, maxMaxDuration)
		}
		args = append(args, "-max-duration="+dur.String())
	}
	adv, err := q.advancedRequest.args()
	if err != nil {
		return nil, err
	}
	args = append(args, adv...)
	if q.DryRun {
		args = append(args, "-dry-run")
	}
	return args, nil
}

// checkRoot returns root as an absolute path to an existing directory.
func checkRoot(root string) (string, error) {
	if strings.IndexByte(root, 0) >= 0 {
		return "", errors.New("the root folder name is not valid")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("root folder: %v", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("root folder %s does not exist or cannot be read", abs)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("root folder %s is not a directory", abs)
	}
	return abs, nil
}

func (s *Server) handleLaunchFork(w http.ResponseWriter, r *http.Request)  { s.launchFork(w, r, false) }
func (s *Server) handlePreviewFork(w http.ResponseWriter, r *http.Request) { s.launchFork(w, r, true) }

// launchFork validates a fork request and starts af fork, or with preview
// only reports what would start.
func (s *Server) launchFork(w http.ResponseWriter, r *http.Request, preview bool) {
	var q forkRequest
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
	if _, err := forkArgs(q, s.path); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The parent must exist (af fork would refuse too, but only after
	// starting): a preview says so plainly.
	var parent fork.ParentConfig
	parentModel := ""
	if db, err := s.store(); err == nil {
		run, err := db.FindRun(r.Context(), strings.TrimSpace(q.From))
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no run "+strconv.Quote(strings.TrimSpace(q.From))+" to fork from")
			return
		}
		if err == nil {
			_ = json.Unmarshal([]byte(run.ConfigJSON), &parent)
			parentModel = run.Model
		}
	}
	clamped, err := s.clampFork(r.Context(), &q)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	args, err := forkArgs(q, s.path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.allowedEndpoints(q.BaseURLs); err != nil {
		writeRefusal(w, err)
		return
	}
	eps, needDefault, err := s.forkEndpoints(q)
	if err != nil {
		writeRefusal(w, err)
		return
	}
	env, err := s.forkEnv(eps, needDefault)
	if err != nil {
		writeRefusal(w, err)
		return
	}
	var names []string
	if needDefault {
		names = append(names, defaultEndpointName)
	}
	for _, e := range eps {
		if !e.Default {
			names = append(names, e.Name)
		}
	}
	s.launch(w, r, LaunchSpec{Subcommand: "fork", Args: args, Env: env, ParentWindow: parent.ContextWindow, Endpoints: names,
		Models: s.forkModels(q, parentModel, parent)}, clamped, preview)
}

// forkModels is the models a fork may call and where: its pairs, or its
// models (else the parent's) on each of its base URLs (else the default
// endpoint), the parent's own for a control run, and each time the model of
// the policy's own calls.
func (s *Server) forkModels(q forkRequest, parentModel string, parent fork.ParentConfig) []Use {
	var out []Use
	for _, p := range q.Pairs {
		out = append(out, Use{Endpoint: p.Endpoint, Model: p.Model})
	}
	if len(out) == 0 {
		names := []string{defaultEndpointName}
		if len(q.BaseURLs) > 0 {
			names = nil
			f, _ := s.loadSettings()
			for _, u := range q.BaseURLs {
				name := u // not a named endpoint: no price is known
				for _, e := range s.settings.endpoints(f) {
					if sameEndpoint(e.BaseURL, u) {
						name = e.Name
						break
					}
				}
				names = append(names, name)
			}
		}
		models := q.Models
		if len(models) == 0 {
			models = []string{parentModel}
		}
		for _, n := range names {
			for _, m := range models {
				out = append(out, Use{Endpoint: n, Model: m})
			}
		}
	}
	if q.Control {
		out = append(out, Use{Endpoint: defaultEndpointName, Model: parentModel})
	}
	out = withAux(out, cmpOr(strings.TrimSpace(q.AuxModel), parent.AuxModel))
	for i := range out {
		out[i].Output = parent.MaxTokens
	}
	return out
}

// forkEndpoints returns the endpoints a fork uses besides the default, and
// whether it uses the default: with no pairs and no base URLs, or with a
// control run (both the parent's settings, AF_BASE_URL), or when a pair
// names it or a base URL is its address. A base URL that is the address of
// a named endpoint uses that endpoint (and so its key). Two endpoints with
// one address in the same fork are refused: af fork tells keys apart by
// address.
func (s *Server) forkEndpoints(q forkRequest) ([]endpoint, bool, error) {
	needDefault := (len(q.Pairs) == 0 && len(q.BaseURLs) == 0) || q.Control
	var eps []endpoint
	add := func(e endpoint) error {
		for _, o := range eps {
			if o.Name == e.Name {
				return nil
			}
			if sameEndpoint(o.BaseURL, e.BaseURL) {
				return fmt.Errorf("endpoints %s and %s have the same address, so one fork cannot use both: use one of them", o.Name, e.Name)
			}
		}
		eps = append(eps, e)
		return nil
	}
	for _, p := range q.Pairs {
		e, err := s.findEndpoint(p.Endpoint)
		if err != nil {
			return nil, false, err
		}
		if err := add(e); err != nil {
			return nil, false, err
		}
	}
	if len(q.BaseURLs) > 0 {
		f, err := s.loadSettings()
		if err != nil {
			return nil, false, err
		}
		all := s.settings.endpoints(f)
		for _, u := range q.BaseURLs {
			for _, e := range all {
				if sameEndpoint(e.BaseURL, u) {
					if err := add(e); err != nil {
						return nil, false, err
					}
					break
				}
			}
		}
	}
	for _, e := range eps {
		needDefault = needDefault || e.Default
	}
	if needDefault {
		for _, e := range eps {
			if !e.Default {
				if def, err := s.findEndpoint(defaultEndpointName); err == nil && sameEndpoint(def.BaseURL, e.BaseURL) {
					return nil, false, fmt.Errorf("endpoint %s has the default endpoint's address, so one fork cannot use both: use one of them", e.Name)
				}
			}
		}
	}
	return eps, needDefault, nil
}

// groupLine is how af fork reports the group it created or joined, before
// the first run starts.
var groupLine = regexp.MustCompile(`(?m)^group: ([A-Za-z0-9][A-Za-z0-9._:-]{0,127})\r?$`)

// jobGroup returns the group a fork job reported, from its output, or, if
// that line has scrolled out of the kept output, the newest group forked
// from the job's parent since the job started.
func (s *Server) jobGroup(ctx context.Context, in JobInfo) string {
	if in.Subcommand != "fork" {
		return ""
	}
	if m := groupLine.FindStringSubmatch(in.Output); m != nil {
		return m[1]
	}
	if in.OutputDropped == 0 {
		return ""
	}
	from := ""
	for _, a := range in.Args {
		if v, ok := strings.CutPrefix(a, "-from="); ok {
			from = v
		}
	}
	db, err := s.store()
	if err != nil || from == "" {
		return ""
	}
	groups, err := db.RecentGroups(ctx, groupsMax, 0)
	if err != nil {
		return ""
	}
	since := in.Started.Add(-runMatchSlack)
	for _, g := range groups {
		if g.ParentRunID == from && !g.CreatedAt.Before(since) {
			return g.ID
		}
	}
	return ""
}
