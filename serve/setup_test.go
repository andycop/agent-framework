package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func setupMode(o *Options) { o.Setup = true }

// Outside setup mode the endpoint, the key and the allow-lists cannot be
// changed, even by a request that passes every other check; the model and
// the model list still can.
func TestSettingsLockedWithoutSetup(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	before, _ := os.ReadFile(s.settings.path)
	locked := []map[string]any{
		{"base_url": "http://evil.example/v1"},
		{"base_url": ""},
		{"api_key": "sk-other"},
		{"clear_key": true},
		{"roots": []string{"/"}},
		{"roots": []string{}},
		{"endpoints": []string{"http://evil.example/v1"}},
		{"model": "m", "base_url": "http://evil.example/v1"},
		{"budget_usd": 100000},
		{"model_facts": map[string]any{"model-a": map[string]any{"input_price_per_mtok": 0, "output_price_per_mtok": 0}}},
	}
	for _, body := range locked {
		rec := writeReq(t, h, http.MethodPut, "/api/settings", body)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"locked"`) ||
			!strings.Contains(rec.Body.String(), "af serve --write --setup") {
			t.Errorf("PUT %v = %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if after, _ := os.ReadFile(s.settings.path); string(after) != string(before) {
		t.Fatalf("a refused PUT changed the file:\n%s", after)
	}
	// An empty api_key is "leave it", as the form sends it.
	rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model": "model-b", "models": []string{"model-b", "model-a"}, "api_key": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT model = %d %s", rec.Code, rec.Body.String())
	}
	st := decode[settingsJSON](t, rec)
	if st.Model != "model-b" || st.SavedBaseURL != "http://127.0.0.1:9/v1" || !st.KeySet || st.SavedKeySet || st.Setup {
		t.Fatalf("after PUT model: %+v", st)
	}
	if !slices.Equal(st.Locked, lockedFields) || !strings.Contains(st.SetupHint, "af serve --write --setup") {
		t.Fatalf("locks: %+v", st)
	}
}

// No code path writes a key value to the settings file, in any mode: the
// page cannot save one (setup mode, container mode, as a key reference),
// save refuses a file that would hold one, and a file an older version
// left with a key is read but not rewritten until the key is removed.
func TestKeyNeverWrittenToSettingsFile(t *testing.T) {
	inContainer := func(o *Options) { o.InContainer = true }
	for name, opts := range map[string][]func(*Options){
		"write": nil, "setup": {setupMode}, "container setup": {setupMode, inContainer},
	} {
		t.Run(name, func(t *testing.T) {
			s, h, _ := newWriteServer(t, opts...)
			configure(t, h)
			for _, body := range []map[string]any{
				{"api_key": testKey},
				{"model": "m", "api_key": testKey},
				{"model_endpoints": []map[string]any{{"name": "x", "base_url": "https://x.example/v1", "key_ref": testKey}}},
				{"model_endpoints": []map[string]any{{"name": "x", "base_url": "https://x.example/v1", "key_ref": "env:" + testKey}}},
			} {
				rec := writeReq(t, h, http.MethodPut, "/api/settings", body)
				if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), testKey) {
					t.Errorf("PUT %v = %d %s", body, rec.Code, rec.Body.String())
				}
			}
			// Saving everything else still works, and still writes no key.
			rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model": "model-b"})
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT model = %d %s", rec.Code, rec.Body.String())
			}
			b, _ := os.ReadFile(s.settings.path)
			if strings.Contains(string(b), testKey) || strings.Contains(string(b), "api_key") {
				t.Fatalf("the settings file holds a key:\n%s", b)
			}
		})
	}
	st := &settingsStore{path: filepath.Join(t.TempDir(), "s.json"), getenv: func(string) string { return "" }}
	if err := st.save(settingsFile{Model: "m", APIKey: testKey}); !errors.Is(err, errKeyInFile) {
		t.Fatalf("save with a key: %v", err)
	}
	if _, err := os.Stat(st.path); err == nil {
		t.Fatal("save with a key wrote a file")
	}

	// A key left by an older version: read and used, never rewritten.
	s, h, _ := newWriteServer(t, setupMode)
	writeLegacySettings(t, s.settings.path, settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: "model-a", APIKey: testKey})
	var view settingsJSON
	getJSON(t, h, "/api/settings", &view)
	if !view.SavedKeySet || !view.KeySet {
		t.Fatalf("legacy key not read: %+v", view)
	}
	before, _ := os.ReadFile(s.settings.path)
	rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model": "model-b"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "AF_API_KEY") || strings.Contains(rec.Body.String(), testKey) {
		t.Fatalf("PUT over a legacy key = %d %s", rec.Code, rec.Body.String())
	}
	if after, _ := os.ReadFile(s.settings.path); string(after) != string(before) {
		t.Fatal("the file was rewritten")
	}
	rec = writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model": "model-b", "clear_key": true})
	if b, _ := os.ReadFile(s.settings.path); rec.Code != http.StatusOK || strings.Contains(string(b), testKey) {
		t.Fatalf("clearing the key = %d %s\n%s", rec.Code, rec.Body.String(), b)
	}
}

func TestSettingsInSetupMode(t *testing.T) {
	s, h, _ := newWriteServer(t, setupMode)
	withKeyEnv(s, testKey)
	extra := t.TempDir()
	rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{
		"base_url": "http://127.0.0.1:9/v1", "model": "model-a",
		"roots": []string{extra, extra + "/", " "}, "endpoints": []string{"http://127.0.0.1:10/v1", "HTTP://127.0.0.1:10/v1/"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	st := decode[settingsJSON](t, rec)
	if !st.Setup || len(st.Locked) != 0 || st.SetupHint != "" || !st.KeySet || st.BaseURL != "http://127.0.0.1:9/v1" {
		t.Fatalf("settings = %+v", st)
	}
	if !slices.Equal(st.Roots, []string{extra}) || st.RootsSource != sourceFile || !slices.Equal(st.Endpoints, []string{"http://127.0.0.1:10/v1"}) {
		t.Fatalf("lists = %v %s %v", st.Roots, st.RootsSource, st.Endpoints)
	}
	if strings.Contains(rec.Body.String(), testKey) {
		t.Fatal("PUT response carries the key")
	}
	for body, want := range map[string]string{
		`{"roots":["` + filepath.Join(extra, "nope") + `"]}`: "does not exist",
		`{"endpoints":["ftp://x/"]}`:                         "http:// or https://",
		`{"endpoints":["http://u:p@x/"]}`:                    "user name",
	} {
		rec := send(h, http.MethodPut, "/api/settings", body, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("PUT %s = %d %s, want %q", body, rec.Code, rec.Body.String(), want)
		}
	}
	_ = s
}

// When nothing is configured and the environment provides nothing, the
// settings and the New run form say how to set things up.
func TestNothingConfiguredHint(t *testing.T) {
	_, h, _ := newWriteServer(t)
	var st settingsJSON
	getJSON(t, h, "/api/settings", &st)
	if !strings.Contains(st.SetupHint, "No endpoint or API key is configured") || !strings.Contains(st.SetupHint, "af serve --write --setup") {
		t.Fatalf("hint = %q", st.SetupHint)
	}
	env := func(o *Options) {
		o.Getenv = func(k string) string {
			if k == envBaseURL {
				return "http://127.0.0.1:9/v1"
			}
			return ""
		}
	}
	_, h2, _ := newWriteServer(t, env)
	var st2 settingsJSON
	getJSON(t, h2, "/api/settings", &st2)
	if !strings.HasPrefix(st2.SetupHint, "No API key is configured") {
		t.Fatalf("key-only hint = %q", st2.SetupHint)
	}
	_, h3, _ := newWriteServer(t, setupMode)
	var st3 settingsJSON
	getJSON(t, h3, "/api/settings", &st3)
	if st3.SetupHint != "" {
		t.Fatalf("setup-mode hint = %q", st3.SetupHint)
	}
}

// The root allow-list: inside the corpus folder (the default) is fine;
// outside it, a sibling whose name starts the same, a ../ path, a link
// pointing out and a link outside pointing in are all refused. Setup mode lifts the limit.
func TestRootAllowList(t *testing.T) {
	base := t.TempDir()
	corpus := filepath.Join(base, "corpus")
	inside := filepath.Join(corpus, "logs")
	sibling := filepath.Join(base, "corpus-evil")
	outside := filepath.Join(base, "secret")
	for _, d := range []string{inside, sibling, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(corpus, 0o755) // whatever the umask: the default root must not be group writable
	withCorpus := func(o *Options) { o.CorpusDir = corpus }
	s, h, _ := newWriteServer(t, withCorpus)
	configure(t, h)
	ok := []string{corpus, inside, filepath.Join(inside, ".."), corpus + "/./logs/"}
	refused := []string{outside, sibling, base, filepath.Join(inside, "..", "..", "secret"), corpus + "/../secret"}
	if runtime.GOOS != "windows" {
		linkOut := filepath.Join(corpus, "link-out")
		if err := os.Symlink(outside, linkOut); err != nil {
			t.Fatal(err)
		}
		linkIn := filepath.Join(base, "link-in")
		if err := os.Symlink(inside, linkIn); err != nil {
			t.Fatal(err)
		}
		// A link outside pointing in is refused too: the path is compared
		// lexically before anything outside the roots is looked at.
		refused = append(refused, linkOut, filepath.Join(linkOut, "."), linkIn)
	}
	for _, r := range ok {
		got, err := s.allowedRoot(r)
		if err != nil {
			t.Errorf("allowedRoot(%s): %v", r, err)
			continue
		}
		real, _ := filepath.EvalSymlinks(corpus)
		if !within(got, real) {
			t.Errorf("allowedRoot(%s) = %s, outside %s", r, got, real)
		}
	}
	for _, r := range refused {
		if got, err := s.allowedRoot(r); err == nil {
			t.Errorf("allowedRoot(%s) = %s, want refused", r, got)
		} else if !strings.Contains(err.Error(), "af serve --write --setup") {
			t.Errorf("allowedRoot(%s): %v", r, err)
		}
	}
	// Through the handlers: a run and a fork outside are refused with 403.
	rec := writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": outside, "task": "t"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"locked"`) {
		t.Errorf("run outside = %d %s", rec.Code, rec.Body.String())
	}
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "mode": "forward", "root": outside, "dry_run": true})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"locked"`) {
		t.Errorf("fork outside = %d %s", rec.Code, rec.Body.String())
	}
	var job jobOut
	getJSON(t, h, "/api/launch/job", &job)
	if job.Job != nil {
		t.Fatalf("a refused request started a job: %+v", job.Job)
	}

	// A list in the settings file replaces the default.
	if err := s.settings.save(settingsFile{Roots: []string{outside}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.allowedRoot(outside); err != nil {
		t.Errorf("listed root refused: %v", err)
	}
	if _, err := s.allowedRoot(inside); err == nil {
		t.Error("the default still applies with a list saved")
	}

	// No corpus folder and no list: nothing is allowed, and the message
	// says how to fix that.
	s2, _, _ := newWriteServer(t)
	if _, err := s2.allowedRoot(outside); err == nil || !strings.Contains(err.Error(), "no root folders are allowed yet") {
		t.Errorf("no allow-list: %v", err)
	}
	// Setup mode: any existing folder, resolved.
	s3, _, _ := newWriteServer(t, withCorpus, setupMode)
	if got, err := s3.allowedRoot(outside); err != nil || got == "" {
		t.Errorf("setup mode: %q %v", got, err)
	}
	if _, err := s3.allowedRoot(filepath.Join(base, "nope")); err == nil {
		t.Error("setup mode accepted a missing folder")
	}

	// The New run form lists the allowed folders and says how to change them.
	var opts launchOptionsJSON
	getJSON(t, h, "/api/launch/options", &opts)
	if !slices.Equal(opts.Roots, []string{outside}) || opts.Setup || !strings.Contains(opts.RootsHint, "--setup") {
		t.Errorf("launch options = %+v", opts)
	}
}

func TestWithin(t *testing.T) {
	sep := string(filepath.Separator)
	root := sep + filepath.Join("a", "corpus")
	for p, want := range map[string]bool{
		root: true, root + sep + "x": true, root + sep + "x" + sep + "y": true, root + sep + "..x": true,
		root + "-evil": false, sep + "a": false, sep + filepath.Join("a", "corpus2", "x"): false, sep: false,
	} {
		if got := within(p, root); got != want {
			t.Errorf("within(%s, %s) = %v", p, root, got)
		}
	}
}

// Fork endpoints outside setup mode: the one in effect and the listed extra
// ones only. The key would go along with the request, so this is what
// stops the page sending it somewhere else.
func TestForkEndpointAllowList(t *testing.T) {
	s, h, path := newWriteServer(t)
	configure(t, h)
	seedForks(t, path)
	if err := s.allowedEndpoints([]string{"http://127.0.0.1:9/v1", "HTTP://127.0.0.1:9/v1/"}); err != nil {
		t.Errorf("endpoint in effect refused: %v", err)
	}
	err := s.allowedEndpoints([]string{"http://127.0.0.1:9/v1", "https://evil.example/v1"})
	if err == nil || !strings.Contains(err.Error(), "evil.example") || !strings.Contains(err.Error(), "af serve --write --setup") {
		t.Errorf("other endpoint: %v", err)
	}
	for _, u := range []string{"http://127.0.0.1:9/v2", "http://127.0.0.1:90/v1", "https://127.0.0.1:9/v1"} {
		if s.allowedEndpoints([]string{u}) == nil {
			t.Errorf("%s accepted", u)
		}
	}
	rec := writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "base_urls": []string{"https://evil.example/v1"}, "dry_run": true})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"locked"`) {
		t.Fatalf("fork to another endpoint = %d %s", rec.Code, rec.Body.String())
	}
	// A listed extra endpoint is fine.
	f, _ := s.settings.load()
	f.Endpoints = []string{"https://other.example/v1"}
	if err := s.settings.save(f); err != nil {
		t.Fatal(err)
	}
	if err := s.allowedEndpoints([]string{"https://other.example/v1/"}); err != nil {
		t.Errorf("extra endpoint refused: %v", err)
	}
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "base_urls": []string{"https://other.example/v1"}, "dry_run": true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("fork to a listed endpoint = %d %s", rec.Code, rec.Body.String())
	}
	waitJob(t, h, ended)
	// Setup mode: anything checkBaseURL accepts.
	s2, _, _ := newWriteServer(t, setupMode)
	if err := s2.allowedEndpoints([]string{"https://evil.example/v1"}); err != nil {
		t.Errorf("setup mode: %v", err)
	}
}

// ShowSettings, for af settings: what is in effect, never the key.
func TestShowSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "settings.json")
	writeLegacySettings(t, path, settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: "m", Models: []string{"n"}, APIKey: testKey, Endpoints: []string{"http://h:1/v1"}})
	env := func(k string) string {
		if k == envBaseURL {
			return "https://user:pw@env.example/v1?key=x"
		}
		return ""
	}
	v, err := ShowSettings(path, env)
	if err != nil {
		t.Fatal(err)
	}
	if v.BaseURL != "https://env.example/v1" || v.BaseURLSource != sourceEnv || v.Model != "m" || !v.KeySet || v.KeySource != sourceFile ||
		!slices.Equal(v.Models, []string{"m", "n"}) || !slices.Equal(v.Endpoints, []string{"http://h:1/v1"}) || v.Path != path {
		t.Fatalf("view = %+v", v)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), testKey) || strings.Contains(string(b), "pw") {
		t.Fatalf("view leaks a secret: %s", b)
	}
	if _, err := ShowSettings(filepath.Join(t.TempDir(), "none.json"), env); err != nil {
		t.Fatalf("missing file: %v", err)
	}
}

// The settings directory is made private even when it already existed.
func TestSettingsDirMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes on Windows")
	}
	dir := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o755)
	st := &settingsStore{path: filepath.Join(dir, "settings.json"), getenv: func(string) string { return "" }}
	if err := st.save(settingsFile{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	di, _ := os.Stat(dir)
	fi, _ := os.Stat(st.path)
	if di.Mode().Perm() != 0o700 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("modes: dir %v, file %v", di.Mode().Perm(), fi.Mode().Perm())
	}
}

// TestRootRefusalUniform: outside setup mode, a file, a folder and a
// missing path outside the allowed folders get byte-identical refusals
// from run, fork and chat (and the previews), so none of them is an
// existence oracle for the file system.
func TestRootRefusalUniform(t *testing.T) {
	base := t.TempDir()
	corpus := filepath.Join(base, "corpus")
	if err := os.MkdirAll(filepath.Join(corpus, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(corpus, 0o700)
	dir := filepath.Join(base, "secret-dir")
	file := filepath.Join(base, "secret-file")
	missing := filepath.Join(base, "no-such-thing")
	os.Mkdir(dir, 0o700)
	os.WriteFile(file, []byte("x"), 0o600)
	_, h, path := newWriteServer(t, func(o *Options) { o.CorpusDir = corpus })
	configure(t, h)
	seedForks(t, path)
	for _, c := range []struct {
		route string
		body  func(root string) map[string]any
	}{
		{"/api/launch/run", func(r string) map[string]any { return map[string]any{"root": r, "task": "t"} }},
		{"/api/launch/preview/run", func(r string) map[string]any { return map[string]any{"root": r, "task": "t"} }},
		{"/api/launch/fork", func(r string) map[string]any {
			return map[string]any{"from": "run1", "at": 1, "mode": "forward", "root": r, "policies": []string{"none"}}
		}},
		{"/api/launch/preview/fork", func(r string) map[string]any {
			return map[string]any{"from": "run1", "at": 1, "mode": "forward", "root": r, "policies": []string{"none"}}
		}},
		{"/api/chat/send", func(r string) map[string]any { return map[string]any{"message": "hi", "root": r} }},
	} {
		var bodies []string
		for _, p := range []string{dir, file, missing, filepath.Join(dir, "..", "no-such-thing")} {
			rec := writeReq(t, h, http.MethodPost, c.route, c.body(p))
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s = %d %s", c.route, p, rec.Code, rec.Body.String())
			}
			bodies = append(bodies, rec.Body.String())
		}
		for i, b := range bodies[1:] {
			if b != bodies[0] {
				t.Errorf("%s: refusal %d differs:\n%s\n%s", c.route, i+1, bodies[0], b)
			}
		}
		if strings.Contains(bodies[0], "secret") || strings.Contains(bodies[0], "exist") || strings.Contains(bodies[0], "directory") {
			t.Errorf("%s: refusal names or describes the path: %s", c.route, bodies[0])
		}
	}
}

// Container mode: runs may read only the corpus mount, even in setup mode.
// A root outside it is refused when saved, when typed into a start, and when
// found in a hand-edited settings file (at start, with the reason, never
// silently dropped).
func TestContainerRootsStayInCorpus(t *testing.T) {
	inContainer := func(o *Options) { o.InContainer = true }
	s, h, dbPath := newWriteServer(t, setupMode, inContainer)
	configure(t, h)
	inside := corpusRoot(t, s)   // <corpus>/logs
	data := filepath.Dir(dbPath) // the database and the settings file
	mount, _ := filepath.EvalSymlinks(s.corpusDir)
	link := filepath.Join(inside, "to-data")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSettings(); err != nil {
		t.Fatalf("clean settings: %v", err)
	}

	// Save.
	rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"roots": []string{data}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "corpus mount "+mount) {
		t.Fatalf("PUT data root = %d %s", rec.Code, rec.Body.String())
	}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"roots": []string{link}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT link to data = %d %s", rec.Code, rec.Body.String())
	}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"roots": []string{inside}}); rec.Code != http.StatusOK {
		t.Fatalf("PUT corpus root = %d %s", rec.Code, rec.Body.String())
	}

	// Start: setup mode's "any folder" does not apply in the container.
	for _, root := range []string{data, link, "/"} {
		rec := writeReq(t, h, http.MethodPost, "/api/launch/preview/run", map[string]any{"root": root, "task": "t"})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "corpus mount") {
			t.Errorf("start in %s = %d %s", root, rec.Code, rec.Body.String())
		}
	}
	if rec := writeReq(t, h, http.MethodPost, "/api/launch/preview/run", map[string]any{"root": inside, "task": "t"}); rec.Code != http.StatusOK {
		t.Fatalf("start in the corpus = %d %s", rec.Code, rec.Body.String())
	}

	// Read: a hand-edited file with a root outside the mount.
	f, _ := s.settings.load()
	f.Roots = []string{inside, data}
	b, _ := json.Marshal(f)
	if err := os.WriteFile(s.settings.path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSettings(); err == nil || !strings.Contains(err.Error(), "corpus mount") || !strings.Contains(err.Error(), s.settings.path) {
		t.Fatalf("CheckSettings = %v", err)
	}
	var st settingsJSON
	getJSON(t, h, "/api/settings", &st)
	if !strings.Contains(st.RootsProblem, "corpus mount") {
		t.Fatalf("settings roots problem = %q", st.RootsProblem)
	}
	// Every start is refused with the reason, even in an allowed folder.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/preview/run", map[string]any{"root": inside, "task": "t"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "settings file") {
		t.Fatalf("start with a bad file root = %d %s", rec.Code, rec.Body.String())
	}
	var opts launchOptionsJSON
	getJSON(t, h, "/api/launch/options", &opts)
	if !strings.Contains(opts.RootsHint, "corpus mount") {
		t.Fatalf("hint = %q", opts.RootsHint)
	}
	for _, c := range opts.Corpus {
		if within(c.Path, data) && !within(c.Path, s.corpusDir) {
			t.Errorf("lists a folder in the data folder: %s", c.Path)
		}
	}

	// Outside the container, setup mode still allows any existing folder.
	s2, _, _ := newWriteServer(t, setupMode)
	if _, err := s2.allowedRoot(data); err != nil {
		t.Errorf("host setup mode refused %s: %v", data, err)
	}
	if err := s2.CheckSettings(); err != nil {
		t.Errorf("host CheckSettings: %v", err)
	}
}
