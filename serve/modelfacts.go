package serve

// Per-model facts in the settings file: what is known about a model on an
// endpoint (its context window, how many calls it takes at once, how far
// the token estimate is off), for the board's planning. Each endpoint may
// carry "model_facts": {"<model>": {...}}, the default endpoint at the top
// level beside "models". Jobs that plan (chat, board) get them all as
// AF_MODEL_FACTS. They hold no secrets.

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/board"
)

// maxFactModels is the most models one endpoint may have facts for.
const maxFactModels = 50

// cleanModelFacts validates one endpoint's facts: model names as model
// lists have them, and among listed when the endpoint lists models; each
// field 0 (unknown) or within its range (board.ModelFacts.Check). The
// context window is the model's true one, which may be above this
// server's ceiling: drafts filled from it are clamped (ContextCeilingEnv),
// and the run check is unchanged. At most maxFactModels models.
// Entries with nothing known are dropped.
func cleanModelFacts(in map[string]board.ModelFacts, listed []string) (map[string]board.ModelFacts, error) {
	if len(in) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(in))
	for m := range in {
		names = append(names, m)
	}
	sort.Strings(names)
	out := map[string]board.ModelFacts{}
	for _, m := range names {
		f := in[m]
		if err := checkModelName(m); err != nil {
			return nil, fmt.Errorf("model_facts: %v", err)
		}
		if err := f.Check(); err != nil {
			return nil, fmt.Errorf("model_facts %s: %v", m, err)
		}
		if len(listed) > 0 && !slices.Contains(listed, m) {
			return nil, fmt.Errorf("model_facts %s: the endpoint lists its models and %s is not among them: add it to the list, or remove its facts", m, m)
		}
		if f == (board.ModelFacts{}) {
			continue
		}
		out[m] = f
	}
	if len(out) > maxFactModels {
		return nil, fmt.Errorf("model_facts: at most %d models per endpoint", maxFactModels)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// modelFacts is every endpoint's facts in effect, keyed "" for the default
// endpoint (when one is in effect) and by name for the named ones, as
// models_by_endpoint is. Empty when the settings cannot be read.
func (s *Server) modelFacts() board.FactsTable {
	f, err := s.loadSettings()
	if err != nil {
		return board.FactsTable{}
	}
	return factsTable(s.settings, f)
}

// ModelFactsJSON is AF_MODEL_FACTS as af serve would give its jobs, from
// the settings file at path (af jail-check hands it to its probe).
func ModelFactsJSON(path string, getenv func(string) string) (string, error) {
	st := &settingsStore{path: path, getenv: getenv}
	f, err := st.load()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(unpriced(factsTable(st, f)))
	return string(b), err
}

// factsTable builds the table from a loaded settings file: only model
// names and numbers, never an address or a key.
func factsTable(st *settingsStore, f settingsFile) board.FactsTable {
	out := board.FactsTable{}
	if len(f.ModelFacts) > 0 && st.effective(f).BaseURL != "" {
		out[""] = f.ModelFacts
	}
	for _, e := range f.ModelEndpoints {
		if len(e.ModelFacts) > 0 {
			out[e.Name] = e.ModelFacts
		}
	}
	return out
}

// unpriced is the table without prices, as jobs get it: what a model costs
// is between the server and the person.
func unpriced(t board.FactsTable) board.FactsTable {
	out := board.FactsTable{}
	for ep, ms := range t {
		for m, f := range ms {
			f.InputPrice, f.OutputPrice = nil, nil
			if f == (board.ModelFacts{}) {
				continue
			}
			if out[ep] == nil {
				out[ep] = map[string]board.ModelFacts{}
			}
			out[ep][m] = f
		}
	}
	return out
}

// ContextCeilingEnv carries this server's ceiling on a context window
// (ceilTokens; absent in setup mode, which has none) to chat and board
// jobs, so a draft filled from a model's true window is clamped to what
// this server allows. The facts themselves keep the true window.
const ContextCeilingEnv = "AF_CONTEXT_CEILING"

// contextCeiling is the most context window a run may use here, 0 when
// there is no ceiling (setup mode).
func (s *Server) contextCeiling() int {
	if s.setup {
		return 0
	}
	return ceilTokens
}

func init() {
	// draft_api.go's facts come from the settings file, read and checked
	// here.
	settingsModelFacts = func(s *Server) board.FactsTable { return s.modelFacts() }
}

// withModelFacts sets board.ModelFactsEnv (ModelFactsEnv's table, with
// each endpoint's default model also under "") and ContextCeilingEnv in a
// job's environment, replacing any values there, for the jobs that plan:
// chat and board.
func (s *Server) withModelFacts(spec LaunchSpec) LaunchSpec {
	if spec.Subcommand != "chat" && spec.Subcommand != "board" {
		return spec
	}
	env := make([]string, 0, len(spec.Env)+2)
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, board.ModelFactsEnv+"=") || strings.HasPrefix(kv, ContextCeilingEnv+"=") ||
			strings.HasPrefix(kv, board.MaxInputEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	if v := s.ModelFactsEnv(); v != "" {
		env = append(env, board.ModelFactsEnv+"="+v)
	}
	if c := s.contextCeiling(); c > 0 {
		env = append(env, ContextCeilingEnv+"="+strconv.Itoa(c))
	}
	// What the start reserves for a call whose window nobody knows is also
	// the most the runner sends in one.
	spec.Env = append(env, board.MaxInputEnv+"="+strconv.Itoa(ceilTokens))
	return spec
}

// orEmptyFacts is facts, or an empty map for JSON (never null).
func orEmptyFacts(f map[string]board.ModelFacts) map[string]board.ModelFacts {
	if f == nil {
		return map[string]board.ModelFacts{}
	}
	return f
}
