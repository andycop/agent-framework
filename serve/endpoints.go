package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andycop/agent-framework/board"
)

// Named model endpoints. Each endpoint has a name (what the page shows and
// sends back), a base URL, where its key comes from, and an optional
// hand-written model list:
//
//   - "default" is the endpoint in effect from AF_BASE_URL (or the saved
//     base URL) with AF_API_KEY (or the saved key), as before.
//   - The settings file's model_endpoints add more, each with a key
//     reference: the name of an environment variable holding its key,
//     written "env:AF_KEY_<NAME>". The key itself is never in the file.
//   - The older "endpoints" list (extra fork base URLs, no key) still works:
//     each becomes an endpoint named extra-1, extra-2, ... with no key.
//
// Only setup mode may change the list (lockedFields). The page sees names,
// display URLs and whether a key is set; never a key, and the model list
// route never shows even the reference.
//
// Key routing: a job started for an endpoint gets that endpoint's base URL
// and key as AF_BASE_URL and AF_API_KEY, and every other model setting and
// key is removed from its environment (scrubbedEnv). af fork, which may use
// several endpoints, gets each one as AF_ENDPOINT_<n>_NAME, _URL and _KEY.
//
// Key references are limited to AF_API_KEY and AF_KEY_<NAME> so that setup
// mode cannot point any other secret in the server's environment at an
// endpoint, and so that children's environments can be scrubbed by name.
//
// Extension point: a Vault reference ("vault:<path>#<field>") is recognised
// by parseKeyRef and refused as not supported yet. Supporting it means
// resolving it in resolveKey; nothing else changes, since the resolved key
// only ever travels in a job's environment.

// defaultEndpointName is the name of the endpoint in effect from AF_BASE_URL
// or the saved base URL.
const defaultEndpointName = "default"

// Environment variables a child receives per endpoint (af fork). n counts
// from 1.
const (
	childEndpointPrefix = "AF_ENDPOINT_"
	keyEnvPrefix        = "AF_KEY_"
)

// childEndpointVar names the variable for endpoint n's field (NAME, URL, KEY).
func childEndpointVar(n int, field string) string {
	return childEndpointPrefix + strconv.Itoa(n) + "_" + field
}

var (
	endpointNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	keyEnvRe       = regexp.MustCompile(`^AF_KEY_[A-Z0-9_]{1,64}$`)
)

// endpointConfig is one named endpoint as saved in the settings file.
type endpointConfig struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	// KeyRef says where the key comes from: "env:AF_KEY_<NAME>" (or
	// "env:AF_API_KEY"); empty means the endpoint needs no key. Never the
	// key itself.
	KeyRef string   `json:"key_ref,omitempty"`
	Models []string `json:"models,omitempty"`
	// ModelFacts are this endpoint's per-model facts (modelfacts.go).
	ModelFacts map[string]board.ModelFacts `json:"model_facts,omitempty"`
}

// endpoint is a named endpoint in effect, with its key resolved. The key is
// unexported and the type is never written to a response as it is.
type endpoint struct {
	Name    string
	BaseURL string
	KeyRef  string // the reference, or a description for the default
	KeySet  bool
	// KeyProblem says why a referenced key is missing.
	KeyProblem string
	Models     []string // hand-written
	Default    bool
	key        string
}

// checkEndpointName accepts lower-case letters, digits and dash, starting
// with a letter or digit, at most 40 characters (the container's forwarders
// are named after endpoints, so the names stay plain).
func checkEndpointName(n string) error {
	if !endpointNameRe.MatchString(n) {
		return fmt.Errorf("endpoint name %q: use lower-case letters, digits and dash, starting with a letter or digit, at most 40", n)
	}
	return nil
}

// parseKeyRef returns the environment variable a key reference names ("" for
// no key).
func parseKeyRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		return "", nil
	case strings.HasPrefix(ref, "vault:"):
		return "", errors.New("Vault key references are not supported yet: put the key in an environment variable and use env:AF_KEY_<NAME>")
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		if name == envKey || keyEnvRe.MatchString(name) {
			return name, nil
		}
		// The value is not repeated: it may be a key pasted by mistake.
		return "", errors.New("key reference: the variable must be AF_API_KEY or start with AF_KEY_ (capitals, digits and underscores)")
	}
	return "", errors.New("key reference: write env:AF_KEY_<NAME>, the name of the environment variable that holds the key (never the key itself)")
}

// cleanEndpointConfigs validates the named endpoints for the settings file.
func cleanEndpointConfigs(in []endpointConfig) ([]endpointConfig, error) {
	out := []endpointConfig{}
	names := map[string]bool{}
	for _, e := range in {
		e.Name = strings.TrimSpace(e.Name)
		e.BaseURL = strings.TrimSpace(e.BaseURL)
		e.KeyRef = strings.TrimSpace(e.KeyRef)
		if e.Name == "" && e.BaseURL == "" && e.KeyRef == "" && len(e.Models) == 0 && len(e.ModelFacts) == 0 {
			continue // an empty row in the form
		}
		if err := checkEndpointName(e.Name); err != nil {
			return nil, err
		}
		if e.Name == defaultEndpointName {
			return nil, errors.New(`endpoint name "default" is taken by the endpoint in effect (AF_BASE_URL or the saved base URL)`)
		}
		if names[e.Name] {
			return nil, fmt.Errorf("endpoint name %q is used twice", e.Name)
		}
		names[e.Name] = true
		if err := checkBaseURL(e.BaseURL); err != nil {
			return nil, fmt.Errorf("endpoint %s: %v", e.Name, err)
		}
		for _, o := range out {
			if sameEndpoint(o.BaseURL, e.BaseURL) {
				return nil, fmt.Errorf("endpoints %s and %s have the same base URL: one endpoint per address, since forks tell keys apart by address", o.Name, e.Name)
			}
		}
		if _, err := parseKeyRef(e.KeyRef); err != nil {
			return nil, fmt.Errorf("endpoint %s: %v", e.Name, err)
		}
		ms, err := cleanModels(e.Models)
		if err != nil {
			return nil, fmt.Errorf("endpoint %s: %v", e.Name, err)
		}
		e.Models = ms
		if e.ModelFacts, err = cleanModelFacts(e.ModelFacts, e.Models); err != nil {
			return nil, fmt.Errorf("endpoint %s: %v", e.Name, err)
		}
		out = append(out, e)
	}
	if len(out) > maxEndpoints {
		return nil, fmt.Errorf("at most %d named endpoints", maxEndpoints)
	}
	return out, nil
}

// resolveKey returns the key a reference names, from the environment.
func (st *settingsStore) resolveKey(ref string) (key, problem string) {
	name, err := parseKeyRef(ref)
	if err != nil {
		return "", err.Error()
	}
	if name == "" {
		return "", ""
	}
	if v := st.getenv(name); v != "" {
		return v, ""
	}
	return "", name + " is not set in the environment af serve was started from"
}

// endpoints lists the endpoints in effect: the default first (when a base
// URL is in effect), then the named ones, then the older extra endpoints.
func (st *settingsStore) endpoints(f settingsFile) []endpoint {
	e := st.effective(f)
	var out []endpoint
	if e.BaseURL != "" {
		ref := "AF_API_KEY"
		if e.KeySource == sourceFile {
			ref = "the key saved in Server settings"
		}
		out = append(out, endpoint{Name: defaultEndpointName, BaseURL: e.BaseURL, KeyRef: ref, KeySet: e.Key != "",
			Models: e.Models, Default: true, key: e.Key})
	}
	for _, c := range f.ModelEndpoints {
		key, problem := st.resolveKey(c.KeyRef)
		out = append(out, endpoint{Name: c.Name, BaseURL: c.BaseURL, KeyRef: c.KeyRef, KeySet: key != "", KeyProblem: problem,
			Models: append([]string{}, c.Models...), key: key})
	}
	n := 0
	for _, u := range f.Endpoints {
		dup := false
		for _, o := range out {
			dup = dup || (!o.Default && sameEndpoint(o.BaseURL, u))
		}
		if dup {
			continue
		}
		n++
		out = append(out, endpoint{Name: "extra-" + strconv.Itoa(n), BaseURL: u, Models: []string{}})
	}
	return out
}

// endpointNames lists the names, for messages.
func endpointNames(eps []endpoint) string {
	var ns []string
	for _, e := range eps {
		ns = append(ns, e.Name)
	}
	if len(ns) == 0 {
		return "none"
	}
	return strings.Join(ns, ", ")
}

// findEndpoint returns the endpoint with this name; "" means the default.
func (s *Server) findEndpoint(name string) (endpoint, error) {
	f, err := s.loadSettings()
	if err != nil {
		return endpoint{}, err
	}
	eps := s.settings.endpoints(f)
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultEndpointName
	}
	for _, e := range eps {
		if e.Name == name {
			return e, nil
		}
	}
	if name == defaultEndpointName {
		if s.setup {
			return endpoint{}, errors.New("no endpoint: set the base URL in Server settings (or AF_BASE_URL before starting af serve), or choose a named endpoint")
		}
		return endpoint{}, lockedError{"no endpoint is configured and the environment sets none: choose a named endpoint, or restart the viewer with af serve --write --setup " +
			"to set the base URL and key in Server settings, or set AF_BASE_URL and AF_API_KEY before starting af serve"}
	}
	return endpoint{}, fmt.Errorf("no endpoint named %q (have: %s)", name, endpointNames(eps))
}

// allSecrets lists every key in effect and every password in an endpoint URL,
// to keep out of messages.
func (st *settingsStore) allSecrets(f settingsFile) []string {
	var out []string
	add := func(v string) {
		if len(v) >= 6 {
			out = append(out, v)
		}
	}
	for _, e := range st.endpoints(f) {
		add(e.key)
		if u, err := url.Parse(e.BaseURL); err == nil && u.User != nil {
			pw, _ := u.User.Password()
			add(pw)
		}
	}
	add(f.APIKey)
	add(st.getenv(envKey))
	return out
}

// redactAll replaces each secret in msg.
func redactAll(msg string, secrets []string) string {
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	return msg
}

// ---------- model lists ----------

func init() {
	addWriteRoutes(route{"GET /api/endpoints", (*Server).handleEndpoints})
}

// How long a model list is kept, how long a failure is, how soon a refresh
// may ask again, and the limits on one listing.
const (
	modelListTTL     = 60 * time.Second
	modelListFailTTL = 10 * time.Second
	modelListMinAge  = 5 * time.Second
	modelListTimeout = 10 * time.Second
	modelListMaxBody = 4 << 20
	modelListMax     = 500
)

// Model kinds. Every kind but chat is a guess from the name (guessKind).
const (
	kindChat       = "chat"
	kindEmbedding  = "embedding"
	kindImage      = "image"
	kindAudio      = "audio"
	kindRerank     = "rerank"
	kindModeration = "moderation"
)

// modelHeuristic explains the kind and alias tags to the person.
const modelHeuristic = "Kinds and aliases are a guess from the model's name only: a name with embed, image, audio, speech, rerank or moderation in it is " +
	"probably not a chat model, and a name with no digit in it may be a task alias that hides which real model answers, which makes runs " +
	"harder to compare. The guess never blocks a choice."

// guessKind is a heuristic from the name only (see modelHeuristic). It
// never decides what may be chosen; the page uses it to sort and label.
func guessKind(id string) (kind string, alias bool) {
	n := strings.ToLower(id)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(n, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("embed"):
		kind = kindEmbedding
	case has("rerank"):
		kind = kindRerank
	case has("moderation"):
		kind = kindModeration
	case has("image", "dall-e", "dalle", "diffusion", "sdxl"):
		kind = kindImage
	case has("whisper", "tts", "audio", "speech", "transcri"):
		kind = kindAudio
	default:
		kind = kindChat
	}
	alias = !strings.ContainsAny(n, "0123456789")
	return kind, alias
}

type modelJSON struct {
	ID string `json:"id"`
	// Kind is chat, embedding, image, audio, rerank or moderation: a guess
	// from the name.
	Kind string `json:"kind"`
	// Alias is true when the name looks like a task alias hiding the real
	// model: a guess from the name.
	Alias bool `json:"alias"`
}

type endpointJSON struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"` // without user, password, query or fragment
	Default bool   `json:"default"`
	KeySet  bool   `json:"key_set"`
	// KeyProblem says why a referenced key is missing.
	KeyProblem string `json:"key_problem,omitempty"`
	// Source is where Models come from: "endpoint" (its own list),
	// "hand-written" (the settings, because the endpoint's list could not
	// be read) or "none".
	Source string `json:"source"`
	// Problem says why the endpoint's own list could not be read.
	Problem string      `json:"problem,omitempty"`
	Fetched string      `json:"fetched,omitempty"`
	Models  []modelJSON `json:"models"`
}

type endpointsJSON struct {
	Endpoints []endpointJSON `json:"endpoints"`
	// DefaultEndpoint and DefaultModel are what a form preselects.
	DefaultEndpoint string `json:"default_endpoint"`
	DefaultModel    string `json:"default_model"`
	Heuristic       string `json:"heuristic"`
	Setup           bool   `json:"setup"`
}

// modelList is one cached listing.
type modelList struct {
	at     time.Time
	models []string
	err    string
}

// modelCache keeps listings by settings file, endpoint name, base URL and a
// fingerprint of the key, so a changed key or URL is listed afresh.
var modelCache = struct {
	sync.Mutex
	m map[string]modelList
}{m: map[string]modelList{}}

func cacheKey(path string, e endpoint) string {
	sum := sha256.Sum256([]byte(e.key))
	return path + "\x00" + e.Name + "\x00" + e.BaseURL + "\x00" + hex.EncodeToString(sum[:8])
}

// errListRedirect refuses a redirect from a model listing.
var errListRedirect = errors.New("redirect refused")

// modelListClient lists models. It follows no redirect, so the key is never
// sent on to another address.
var modelListClient = &http.Client{
	Timeout:       modelListTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return errListRedirect },
}

// fetchModels asks an endpoint for its models (GET <base>/models, OpenAI
// style). Errors never carry the response body; the caller redacts them.
func fetchModels(ctx context.Context, baseURL, key string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, errors.New("the base URL cannot be used for a request")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := modelListClient.Do(req)
	if err != nil {
		if errors.Is(err, errListRedirect) {
			return nil, errors.New("the endpoint answered with a redirect, which is refused so the key is never sent to another address; set the base URL to the final address")
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			if ue.Timeout() {
				return nil, errors.New("the endpoint did not answer in time")
			}
			err = ue.Err
		}
		return nil, fmt.Errorf("could not reach the endpoint: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("the endpoint answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, modelListMaxBody+1))
	if err != nil {
		return nil, errors.New("the endpoint's answer could not be read")
	}
	if len(body) > modelListMaxBody {
		return nil, errors.New("the endpoint's model list is too large")
	}
	var doc struct {
		Data *[]struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Data == nil {
		return nil, errors.New("the endpoint's answer is not an OpenAI-style model list")
	}
	out := []string{}
	seen := map[string]bool{}
	for _, m := range *doc.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] || checkModelName(id) != nil || strings.Contains(id, ",") {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) == modelListMax {
			break
		}
	}
	sort.Strings(out)
	return out, nil
}

// listModels returns an endpoint's models from the cache or the endpoint.
func (s *Server) listModels(ctx context.Context, e endpoint, refresh bool, secrets []string) modelList {
	k := cacheKey(s.settings.path, e)
	now := time.Now()
	modelCache.Lock()
	c, ok := modelCache.m[k]
	modelCache.Unlock()
	if ok {
		age := now.Sub(c.at)
		ttl := modelListTTL
		if c.err != "" {
			ttl = modelListFailTTL
		}
		if age < modelListMinAge || (!refresh && age < ttl) {
			return c
		}
	}
	ms, err := fetchModels(ctx, e.BaseURL, e.key)
	c = modelList{at: now, models: ms}
	if err != nil {
		c.err = redactAll(err.Error(), secrets)
	}
	modelCache.Lock()
	modelCache.m[k] = c
	modelCache.Unlock()
	return c
}

func modelsOut(ids []string) []modelJSON {
	out := []modelJSON{}
	for _, id := range ids {
		k, a := guessKind(id)
		out = append(out, modelJSON{ID: id, Kind: k, Alias: a})
	}
	return out
}

// handleEndpoints lists the endpoints in effect with their models, read by
// the server from each endpoint with that endpoint's own key. ?refresh=1
// asks again unless the last answer is only seconds old.
func (s *Server) handleEndpoints(w http.ResponseWriter, r *http.Request) {
	f, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	eps := s.settings.endpoints(f)
	secrets := s.settings.allSecrets(f)
	refresh := r.URL.Query().Get("refresh") == "1"
	out := endpointsJSON{Endpoints: make([]endpointJSON, len(eps)), Heuristic: modelHeuristic, Setup: s.setup,
		DefaultModel: s.settings.effective(f).Model}
	if len(eps) > 0 {
		out.DefaultEndpoint = eps[0].Name
	}
	ctx, cancel := context.WithTimeout(r.Context(), modelListTimeout+2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, e := range eps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ej := endpointJSON{Name: e.Name, BaseURL: displayURL(e.BaseURL), Default: e.Default, KeySet: e.KeySet,
				KeyProblem: e.KeyProblem, Models: []modelJSON{}}
			l := s.listModels(ctx, e, refresh, secrets)
			switch {
			case l.err == "" && len(l.models) > 0:
				ej.Source, ej.Models = "endpoint", modelsOut(l.models)
			case len(e.Models) > 0:
				ej.Source, ej.Models = "hand-written", modelsOut(e.Models)
			default:
				ej.Source = "none"
			}
			if l.err != "" {
				ej.Problem = "could not list this endpoint's models: " + l.err
			} else if len(l.models) == 0 {
				ej.Problem = "the endpoint listed no models"
			}
			ej.Fetched = timeJSON(l.at)
			out.Endpoints[i] = ej
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, out)
}

// ---------- endpoint settings, for the page ----------

// endpointSettingJSON is a named endpoint as the settings form shows it:
// the key reference (a variable name) is shown so it can be edited; the key
// never is.
type endpointSettingJSON struct {
	Name       string   `json:"name"`
	BaseURL    string   `json:"base_url"`
	KeyRef     string   `json:"key_ref"`
	KeySet     bool     `json:"key_set"`
	KeyProblem string   `json:"key_problem,omitempty"`
	Models     []string `json:"models"`
	// ModelFacts are the endpoint's per-model facts as saved.
	ModelFacts map[string]board.ModelFacts `json:"model_facts"`
}

func (s *Server) endpointSettingsOut(f settingsFile) []endpointSettingJSON {
	out := []endpointSettingJSON{}
	for _, c := range f.ModelEndpoints {
		key, problem := s.settings.resolveKey(c.KeyRef)
		out = append(out, endpointSettingJSON{Name: c.Name, BaseURL: displayURL(c.BaseURL), KeyRef: c.KeyRef, KeySet: key != "",
			KeyProblem: problem, Models: append([]string{}, c.Models...), ModelFacts: orEmptyFacts(c.ModelFacts)})
	}
	return out
}
