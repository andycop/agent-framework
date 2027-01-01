package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/andycop/agent-framework/board"
)

// Model settings for runs launched from the page: endpoint base URL, default
// model, the model names to offer, and the named endpoints (endpoints.go).
// They live in a JSON file readable only by its owner (0600), by default
// under the user config directory (af serve --settings names another, as
// the container does). Keys are never written to it: they come from the
// environment. A key saved there by an older version is still read (never
// returned to the page), and save refuses to rewrite the file until it is
// removed. AF_BASE_URL, AF_MODEL and AF_API_KEY in the server's
// environment, when set, take precedence over the file, exactly as for af
// run in a terminal.

// Environment variable names, shared with af run.
const (
	envBaseURL = "AF_BASE_URL"
	envModel   = "AF_MODEL"
	envKey     = "AF_API_KEY"
)

// Where a setting in effect comes from.
const (
	sourceEnv   = "environment"
	sourceFile  = "settings file"
	sourceUnset = "unset"
)

// Limits on settings values.
const (
	maxModels    = 100
	maxModelName = 200
	maxURLLen    = 2048
)

// settingsFile is the file's shape.
type settingsFile struct {
	BaseURL string   `json:"base_url,omitempty"`
	Model   string   `json:"model,omitempty"`
	Models  []string `json:"models,omitempty"`
	// ModelFacts are the default endpoint's per-model facts (modelfacts.go).
	ModelFacts map[string]board.ModelFacts `json:"model_facts,omitempty"`
	APIKey     string                      `json:"api_key,omitempty"`
	// BudgetUSD is what this server may spend, in US dollars, until it is
	// restarted (budget.go); nil means defaultBudgetUSD.
	BudgetUSD *float64 `json:"budget_usd,omitempty"`
	// Roots is the allow-list of root folders (setup mode only to change).
	Roots []string `json:"roots,omitempty"`
	// Endpoints are extra base URLs forks may use (setup mode only). The
	// older form: each is offered as an endpoint named extra-<n>, with no key.
	Endpoints []string `json:"endpoints,omitempty"`
	// ModelEndpoints are the named endpoints, each with a key reference and
	// an optional model list (setup mode only; see endpoints.go).
	ModelEndpoints []endpointConfig `json:"model_endpoints,omitempty"`
}

// settingsStore reads and writes the settings file.
type settingsStore struct {
	path   string
	getenv func(string) string

	mu sync.Mutex
}

// DefaultSettingsPath is os.UserConfigDir()/agent-framework/settings.json.
func DefaultSettingsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agent-framework", "settings.json"), nil
}

func (s *settingsStore) load() (settingsFile, error) {
	var f settingsFile
	if s.path == "" {
		return f, errors.New("no settings file location: the user config directory is unknown")
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("settings file %s: %w", s.path, err)
	}
	// The file may be written by hand (in the container it sits on the data
	// folder): named endpoints are checked as strictly as the page's.
	mf, err := cleanModelFacts(f.ModelFacts, f.Models)
	if err != nil {
		return f, fmt.Errorf("settings file %s: %w", s.path, err)
	}
	f.ModelFacts = mf
	if err := checkBudget(f.BudgetUSD); err != nil {
		return f, fmt.Errorf("settings file %s: %w", s.path, err)
	}
	if len(f.ModelEndpoints) > 0 {
		es, err := cleanEndpointConfigs(f.ModelEndpoints)
		if err != nil {
			return f, fmt.Errorf("settings file %s: model_endpoints: %w", s.path, err)
		}
		f.ModelEndpoints = es
	}
	return f, nil
}

// errKeyInFile refuses to write a settings file that would hold a key.
var errKeyInFile = errors.New("this settings file holds an API key, and af no longer writes keys to it: put the key in AF_API_KEY " +
	"(in .env or the environment af serve starts from), then remove the saved key in Server settings (setup mode) or delete the api_key line from the file")

// save writes the file atomically with mode 0600, in a 0700 directory. It
// never writes a key: keys come from the environment only (AF_API_KEY, and
// AF_KEY_<NAME> for named endpoints, which the file names but never holds).
// A key saved by an older version is still read, but the file is not
// rewritten until it is removed, so no code path writes a key value.
func (s *settingsStore) save(f settingsFile) error {
	if s.path == "" {
		return errors.New("no settings file location: the user config directory is unknown")
	}
	if f.APIKey != "" {
		return errKeyInFile
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll leaves an existing directory's mode alone; the file holds
	// the key, so make sure its directory is private too (a no-op on
	// Windows, where modes do not apply).
	if err := chmodPrivateDir(dir); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	return os.Chmod(s.path, 0o600)
}

// effective are the settings in force: environment first, then the file.
type effective struct {
	BaseURL, BaseURLSource string
	Model, ModelSource     string
	Key, KeySource         string
	Models                 []string
}

func (s *settingsStore) effective(f settingsFile) effective {
	pick := func(env, saved string) (string, string) {
		if v := s.getenv(env); v != "" {
			return v, sourceEnv
		}
		if saved != "" {
			return saved, sourceFile
		}
		return "", sourceUnset
	}
	var e effective
	e.BaseURL, e.BaseURLSource = pick(envBaseURL, f.BaseURL)
	e.Model, e.ModelSource = pick(envModel, f.Model)
	e.Key, e.KeySource = pick(envKey, f.APIKey)
	e.Models = modelChoices(e.Model, f.Models)
	return e
}

// modelChoices is the saved list with the model in effect first if missing.
func modelChoices(current string, saved []string) []string {
	out := []string{}
	if current != "" {
		out = append(out, current)
	}
	for _, m := range saved {
		if m != current {
			out = append(out, m)
		}
	}
	return out
}

// checkBaseURL accepts an absolute http or https URL with a host and no
// credentials, query or fragment (a key belongs in the key field, where it
// is never shown again).
func checkBaseURL(raw string) error {
	if len(raw) > maxURLLen {
		return errors.New("base URL is too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("base URL: %v", err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("base URL must start with http:// or https://")
	case u.Host == "":
		return errors.New("base URL has no host")
	case u.User != nil:
		return errors.New("base URL must not carry a user name or password: put the key in the key field")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return errors.New("base URL must not have a query or fragment")
	}
	return nil
}

// displayURL strips anything secret from a URL before it is shown. The
// environment value is not validated, so it may carry credentials.
func displayURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(set, but not a URL)"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// checkModelName accepts a model name: printable, no spaces, bounded.
func checkModelName(m string) error {
	if m == "" {
		return errors.New("model name is empty")
	}
	if len(m) > maxModelName {
		return fmt.Errorf("model name %.40q... is too long", m)
	}
	for _, r := range m {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return fmt.Errorf("model name %q has a space or control character", m)
		}
	}
	return nil
}

// cleanModels trims, drops empties and repeats, and validates a model list.
func cleanModels(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		if err := checkModelName(m); err != nil {
			return nil, err
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) > maxModels {
		return nil, fmt.Errorf("at most %d model names", maxModels)
	}
	return out, nil
}
