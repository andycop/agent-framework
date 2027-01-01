package serve

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Setup mode. Anything that drives the page (a person, a script, an AI
// operator in the same browser tab) holds everything the page holds, so the
// changes that could send the API key somewhere else, or let a run read
// outside the folders meant for it, are refused by the server unless it was
// started with af serve --write --setup:
//
//   - the endpoint base URL and the API key (PUT /api/settings);
//   - the allow-list of root folders a run, fork or chat may read;
//   - the extra endpoints a fork may be sent to besides the one in effect,
//     and the named endpoints with their key references (endpoints.go).
//
// Outside setup mode a root must lie inside an allowed root (symlinks
// resolved, so neither ../ nor a link can step outside) and every fork
// endpoint must be the one in effect or a listed extra one.

// setupHint names the flag that unlocks the settings.
const setupHint = "restart the viewer with af serve --write --setup to change it"

// Limits on the allow-lists.
const (
	maxRoots     = 50
	maxEndpoints = 20
)

// errLocked marks a refusal because the server is not in setup mode.
var errLocked = errors.New("locked")

// lockedError wraps errLocked with a message for the person.
type lockedError struct{ msg string }

func (e lockedError) Error() string { return e.msg }
func (e lockedError) Unwrap() error { return errLocked }

// rootsInEffect returns the allowed root folders as absolute paths and
// where they come from: the settings file, or the default (the corpus
// directory, when it exists and is trusted; see defaultRoot).
func (s *Server) rootsInEffect(f settingsFile) ([]string, string) {
	if len(f.Roots) > 0 {
		return append([]string{}, f.Roots...), sourceFile
	}
	if abs, problem := s.defaultRoot(); abs != "" && problem == "" {
		return []string{abs}, "default"
	}
	return []string{}, sourceUnset
}

// defaultRoot returns the corpus directory as an absolute path ("" when it
// does not exist) and, when it may not serve as the default root, why. On
// Unix it must belong to this user and not be writable by group or others,
// and every folder above it must belong to root or this user and not be
// writable by group or others without the sticky bit (trustedAncestors):
// otherwise another account could place files, or links to files, or swap
// the folder, and a run started from the page would then read them.
func (s *Server) defaultRoot() (abs, problem string) {
	abs, err := filepath.Abs(s.corpusDir)
	if err != nil {
		return "", ""
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", ""
	}
	if err := trustedDir(st); err != nil {
		return abs, fmt.Sprintf("the corpus folder %s is not used as the default root because %v", abs, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, fmt.Sprintf("the corpus folder %s is not used as the default root because it cannot be resolved: %v", abs, err)
	}
	if err := trustedAncestors(real); err != nil {
		return abs, fmt.Sprintf("the corpus folder %s is not used as the default root because %v", abs, err)
	}
	return abs, ""
}

// Container mode (af serve --in-container): the data folder holding the
// database and this settings file is mounted inside the container, so no
// run may read outside the corpus mount, even in setup mode. Every root,
// whether saved, typed into a form or found in a hand-edited settings file,
// must be the corpus folder (Options.CorpusDir, as track A's launcher sets
// it) or inside it. A file root outside it is refused with the reason when
// anything needs the roots, never silently dropped; CheckSettings reports
// it when the server starts.

// corpusMount returns the corpus folder, absolute with symlinks resolved,
// or why it cannot be used.
func (s *Server) corpusMount() (string, error) {
	abs, err := filepath.Abs(s.corpusDir)
	if err != nil {
		return "", fmt.Errorf("the corpus mount %s cannot be resolved: %v", s.corpusDir, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("the corpus mount %s does not exist or cannot be read", abs)
	}
	return real, nil
}

// containerRoot checks one root in container mode (a no-op otherwise): it
// must resolve to the corpus mount or a folder inside it.
func (s *Server) containerRoot(root string) error {
	if !s.inContainer {
		return nil
	}
	mount, err := s.corpusMount()
	if err != nil {
		return lockedError{"in the container, runs may read only the corpus mount, and " + err.Error()}
	}
	abs, err := filepath.Abs(root)
	if err == nil {
		if real, rerr := filepath.EvalSymlinks(abs); rerr == nil {
			abs = real
		}
	}
	if err != nil || !within(abs, mount) {
		return lockedError{fmt.Sprintf("in the container, runs may read only the corpus mount %s and the folders inside it, not %s "+
			"(the data folder with the database and settings is never readable by runs)", mount, root)}
	}
	return nil
}

// containerRootsProblem checks the settings file's roots in container mode
// and returns the first refusal, or nil.
func (s *Server) containerRootsProblem(f settingsFile) error {
	for _, r := range f.Roots {
		if err := s.containerRoot(r); err != nil {
			return fmt.Errorf("settings file %s: allowed root folder: %w", s.settings.path, err)
		}
	}
	return nil
}

// CheckSettings reads the settings file and checks it as the server will
// use it: a file that cannot be read, a bad named endpoint, or in container
// mode a root folder outside the corpus mount. The launcher calls it at
// start so a bad file is refused then, with the reason.
func (s *Server) CheckSettings() error {
	f, err := s.loadSettings()
	if err != nil {
		return err
	}
	return s.containerRootsProblem(f)
}

func (s *Server) loadSettings() (settingsFile, error) {
	s.settings.mu.Lock()
	defer s.settings.mu.Unlock()
	return s.settings.load()
}

// allowedRoot checks a root folder for a run, fork or chat and returns it
// as an absolute path with symlinks resolved. In setup mode any existing
// folder is allowed; otherwise it must be inside an allowed root.
//
// Outside setup mode the path is first compared lexically (cleaned and
// absolute) with the allowed roots, before anything touches the file
// system: a path not under one gets one uniform refusal that does not
// name it, so the routes (and their previews) cannot be used to learn
// whether a file or folder exists anywhere else. Only a path lexically
// inside an allowed root is then resolved and checked.
func (s *Server) allowedRoot(root string) (string, error) {
	if s.inContainer {
		// Even in setup mode, and before touching the file system beyond
		// the corpus mount; a bad file root refuses every start.
		f, err := s.loadSettings()
		if err != nil {
			return "", err
		}
		if err := s.containerRootsProblem(f); err != nil {
			return "", err
		}
		if strings.IndexByte(root, 0) >= 0 {
			return "", errors.New("the root folder name is not valid")
		}
		if err := s.containerRoot(root); err != nil {
			return "", err
		}
	}
	if s.setup {
		abs, err := checkRoot(root)
		if err != nil {
			return "", err
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", fmt.Errorf("root folder %s cannot be resolved: %v", abs, err)
		}
		if err := s.containerRoot(real); err != nil {
			return "", err
		}
		return real, nil
	}
	f, err := s.loadSettings()
	if err != nil {
		return "", err
	}
	roots, _ := s.rootsInEffect(f)
	if len(roots) == 0 {
		return "", lockedError{"no root folders are allowed yet: create a corpus folder next to where af serve runs, or " +
			"restart the viewer with af serve --write --setup and add one in Server settings"}
	}
	outside := lockedError{fmt.Sprintf("that root folder is outside the allowed folders (%s): %s", strings.Join(roots, ", "), setupHint+" or the list")}
	if strings.IndexByte(root, 0) >= 0 {
		return "", outside
	}
	lex, err := filepath.Abs(root)
	if err != nil {
		return "", outside
	}
	lexOK := false
	for _, r := range roots {
		// The allowed roots are the person's own: resolving them is fine.
		rr, err := filepath.EvalSymlinks(r)
		if within(lex, filepath.Clean(r)) || err == nil && within(lex, rr) {
			lexOK = true
			break
		}
	}
	if !lexOK {
		return "", outside
	}
	abs, err := checkRoot(lex)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("root folder %s cannot be resolved: %v", abs, err)
	}
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if within(real, rr) {
			if err := s.containerRoot(real); err != nil {
				return "", err
			}
			return real, nil
		}
	}
	return "", lockedError{fmt.Sprintf("root folder %s is outside the allowed folders (%s): %s", real, strings.Join(roots, ", "), setupHint+" or the list")}
}

// within reports whether p is root or inside it; both are cleaned absolute
// paths with symlinks resolved.
func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// sameEndpoint compares base URLs ignoring a trailing slash and the case of
// the scheme and host.
func sameEndpoint(a, b string) bool {
	norm := func(u string) string {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if i := strings.Index(u, "://"); i >= 0 {
			j := strings.IndexByte(u[i+3:], '/')
			if j < 0 {
				return strings.ToLower(u)
			}
			return strings.ToLower(u[:i+3+j]) + u[i+3+j:]
		}
		return u
	}
	return norm(a) == norm(b)
}

// allowedEndpoints checks fork base URLs outside setup mode: each must be
// the base URL of an endpoint in effect (endpoints.go): the default, a named
// one, or one of the older extra endpoints.
func (s *Server) allowedEndpoints(urls []string) error {
	if s.setup || len(urls) == 0 {
		return nil
	}
	f, err := s.loadSettings()
	if err != nil {
		return err
	}
	var allowed []string
	for _, e := range s.settings.endpoints(f) {
		allowed = append(allowed, e.BaseURL)
	}
	for _, u := range urls {
		ok := false
		for _, a := range allowed {
			if sameEndpoint(u, a) {
				ok = true
				break
			}
		}
		if !ok {
			shown := []string{}
			for _, a := range allowed {
				shown = append(shown, displayURL(a))
			}
			list := "none"
			if len(shown) > 0 {
				list = strings.Join(shown, ", ")
			}
			return lockedError{fmt.Sprintf("endpoint %s is not one this viewer may send forks to (allowed: %s): %s", displayURL(u), list, setupHint+" or add it to the extra endpoints")}
		}
	}
	return nil
}

// cleanRoots validates an allow-list of root folders: existing directories,
// stored absolute and cleaned, without repeats.
func cleanRoots(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, r := range in {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := checkRoot(r)
		if err != nil {
			return nil, err
		}
		abs = filepath.Clean(abs)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	if len(out) > maxRoots {
		return nil, fmt.Errorf("at most %d root folders", maxRoots)
	}
	return out, nil
}

// cleanEndpoints validates the extra fork endpoints.
func cleanEndpoints(in []string) ([]string, error) {
	out := []string{}
	for _, u := range in {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if err := checkBaseURL(u); err != nil {
			return nil, fmt.Errorf("extra endpoint %s: %v", displayURL(u), err)
		}
		dup := false
		for _, o := range out {
			dup = dup || sameEndpoint(o, u)
		}
		if !dup {
			out = append(out, u)
		}
	}
	if len(out) > maxEndpoints {
		return nil, fmt.Errorf("at most %d extra endpoints", maxEndpoints)
	}
	return out, nil
}

// SettingsView is the settings in effect, for af settings. It never carries
// the API key, only whether one is set and where it comes from.
type SettingsView struct {
	Path          string
	BaseURL       string // redacted: no user, password, query or fragment
	BaseURLSource string
	Model         string
	ModelSource   string
	Models        []string
	KeySet        bool
	KeySource     string
	// Roots are the folders a run started from the viewer may read, outside
	// setup mode; RootsSource says whether they come from the settings file
	// or the default (./corpus when it exists).
	Roots       []string
	RootsSource string
	// Endpoints are the extra endpoints forks may be sent to.
	Endpoints []string
	// Named are the endpoints in effect, default first, without keys.
	Named []EndpointView
}

// EndpointView is one endpoint in effect, for af settings: never the key,
// only where it comes from and whether it is set.
type EndpointView struct {
	Name    string
	BaseURL string // redacted
	KeyRef  string
	// KeyVar is the environment variable the key comes from (AF_API_KEY
	// for the default endpoint), "" when the endpoint has no key.
	KeyVar     string
	KeySet     bool
	KeyProblem string
	Models     []string
}

// ShowSettings reads the settings in effect. path "" means
// DefaultSettingsPath; getenv nil means os.Getenv.
func ShowSettings(path string, getenv func(string) string) (SettingsView, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if path == "" {
		p, err := DefaultSettingsPath()
		if err != nil {
			return SettingsView{}, err
		}
		path = p
	}
	s := &Server{settings: &settingsStore{path: path, getenv: getenv}, corpusDir: "corpus"}
	f, err := s.settings.load()
	if err != nil {
		return SettingsView{}, err
	}
	e := s.settings.effective(f)
	v := SettingsView{
		Path: path, BaseURLSource: e.BaseURLSource, Model: e.Model, ModelSource: e.ModelSource, Models: e.Models,
		KeySet: e.Key != "", KeySource: e.KeySource,
	}
	if e.BaseURL != "" {
		v.BaseURL = displayURL(e.BaseURL)
	}
	v.Roots, v.RootsSource = s.rootsInEffect(f)
	for _, u := range f.Endpoints {
		v.Endpoints = append(v.Endpoints, displayURL(u))
	}
	for _, ep := range s.settings.endpoints(f) {
		keyVar := ""
		if ep.Default {
			keyVar = envKey
		} else if n, err := parseKeyRef(ep.KeyRef); err == nil {
			keyVar = n
		}
		v.Named = append(v.Named, EndpointView{Name: ep.Name, BaseURL: displayURL(ep.BaseURL), KeyRef: ep.KeyRef, KeyVar: keyVar,
			KeySet: ep.KeySet, KeyProblem: ep.KeyProblem, Models: ep.Models})
	}
	return v, nil
}
