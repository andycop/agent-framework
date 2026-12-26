package serve

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Keys for the named endpoints in these tests. testKey is the default's.
const (
	keyOther = "sk-other-SECRET-987654"
	keyHop   = "sk-hop-SECRET-555555"
)

// withOSEnv makes the server read its environment from the process's, which
// a test sets with t.Setenv, so the key lookup and the children's scrubbed
// environment see the same variables.
func withOSEnv(o *Options) { o.Getenv = os.Getenv }

// clearModelEnv unsets every model variable in this process for the test,
// so a developer's own AF_ settings cannot leak into it.
func clearModelEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if isModelVar(k) {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
}

// keyRecorder is a fake endpoint that records the Authorization header of
// every request it receives.
type keyRecorder struct {
	mu   sync.Mutex
	seen []string
	srv  *httptest.Server
}

func newRecorder(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *keyRecorder {
	k := &keyRecorder{}
	k.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		k.seen = append(k.seen, r.Header.Get("Authorization"))
		k.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(k.srv.Close)
	return k
}

func (k *keyRecorder) got() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.seen...)
}

func modelsReply(ids ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var parts []string
		for _, id := range ids {
			parts = append(parts, `{"id":"`+id+`","object":"model","owned_by":"x"}`)
		}
		w.Write([]byte(`{"object":"list","data":[` + strings.Join(parts, ",") + `]}`))
	}
}

// saveEndpoints writes a default endpoint at base with testKey, and the
// named endpoints given.
func saveEndpoints(t *testing.T, s *Server, base string, named ...endpointConfig) {
	t.Helper()
	if err := s.settings.save(settingsFile{BaseURL: base, Model: "model-a", Models: []string{"model-a"}, ModelEndpoints: named}); err != nil {
		t.Fatal(err)
	}
	withKeyEnv(s, testKey)
}

func TestEndpointSettings(t *testing.T) {
	clearModelEnv(t)
	t.Setenv("AF_KEY_OTHER", keyOther)
	good := []map[string]any{{"name": "other", "base_url": "https://other.example/v1", "key_ref": "env:AF_KEY_OTHER", "models": []string{"m1", " m2 ", "m1"}}}

	// Outside setup mode the list is locked.
	_, h, _ := newWriteServer(t, withOSEnv)
	configure(t, h)
	rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": good})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "named endpoints") {
		t.Fatalf("locked PUT = %d %s", rec.Code, rec.Body.String())
	}

	s, h, _ := newWriteServer(t, setupMode, withOSEnv)
	configure(t, h)
	rec = writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": good})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	out := decode[settingsJSON](t, rec)
	if len(out.ModelEndpoints) != 1 || out.ModelEndpoints[0].KeyRef != "env:AF_KEY_OTHER" || !out.ModelEndpoints[0].KeySet ||
		!slices.Equal(out.ModelEndpoints[0].Models, []string{"m1", "m2"}) || !slices.Equal(out.EndpointNames, []string{"default", "other"}) {
		t.Fatalf("settings = %+v", out)
	}
	for _, target := range []string{"/api/settings"} {
		body := do(h, http.MethodGet, target, testHost).Body.String()
		if strings.Contains(body, keyOther) || strings.Contains(body, testKey) {
			t.Fatalf("%s leaks a key", target)
		}
	}
	saved, _ := os.ReadFile(s.settings.path)
	if strings.Contains(string(saved), keyOther) {
		t.Fatal("the settings file holds a named endpoint's key")
	}

	// Refusals; a value that may be a key pasted by mistake is not repeated.
	for _, c := range []struct {
		ep   map[string]any
		want string
	}{
		{map[string]any{"name": "default", "base_url": "https://x.example/v1"}, "taken"},
		{map[string]any{"name": "Bad Name", "base_url": "https://x.example/v1"}, "lower-case"},
		{map[string]any{"name": "x", "base_url": "https://u:p@x.example/v1"}, "user name or password"},
		{map[string]any{"name": "x", "base_url": "https://x.example/v1", "key_ref": "sk-pasted-KEY-0000"}, "env:AF_KEY_"},
		{map[string]any{"name": "x", "base_url": "https://x.example/v1", "key_ref": "env:sk-pasted-KEY-0000"}, "AF_KEY_"},
		{map[string]any{"name": "x", "base_url": "https://x.example/v1", "key_ref": "env:HOME"}, "AF_KEY_"},
		{map[string]any{"name": "x", "base_url": "https://x.example/v1", "key_ref": "vault:secret/x#key"}, "not supported yet"},
	} {
		rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": []map[string]any{c.ep}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) || strings.Contains(rec.Body.String(), "sk-pasted") {
			t.Errorf("%v = %d %s", c.ep, rec.Code, rec.Body.String())
		}
	}
	two := []map[string]any{{"name": "a", "base_url": "https://x.example/v1"}, {"name": "a", "base_url": "https://y.example/v1"}}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": two}); rec.Code != http.StatusBadRequest {
		t.Errorf("two names alike = %d", rec.Code)
	}
	two = []map[string]any{{"name": "a", "base_url": "https://x.example/v1"}, {"name": "b", "base_url": "HTTPS://X.example/v1/"}}
	if rec := writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": two}); rec.Code != http.StatusBadRequest {
		t.Errorf("two addresses alike = %d", rec.Code)
	}
	// A key variable that is not set is reported, not an error.
	rec = writeReq(t, h, http.MethodPut, "/api/settings", map[string]any{"model_endpoints": []map[string]any{
		{"name": "gone", "base_url": "https://gone.example/v1", "key_ref": "env:AF_KEY_GONE"}}})
	out = decode[settingsJSON](t, rec)
	if rec.Code != http.StatusOK || out.ModelEndpoints[0].KeySet || !strings.Contains(out.ModelEndpoints[0].KeyProblem, "AF_KEY_GONE is not set") {
		t.Fatalf("unset key = %d %s", rec.Code, rec.Body.String())
	}
}

// A settings file from before named endpoints keeps working: the endpoint
// in effect is "default" with its key, and each extra fork endpoint is
// offered as extra-<n>, with no key.
func TestLegacySettingsKeepWorking(t *testing.T) {
	clearModelEnv(t)
	s, h, _ := newWriteServer(t, withOSEnv)
	writeLegacySettings(t, s.settings.path, settingsFile{BaseURL: "http://127.0.0.1:9/v1", APIKey: testKey, Model: "model-a",
		Endpoints: []string{"https://other.example/v1", "http://127.0.0.1:9/v1/"}})
	f, _ := s.settings.load()
	eps := s.settings.endpoints(f)
	if len(eps) != 3 || eps[0].Name != "default" || eps[0].key != testKey || eps[1].Name != "extra-1" || eps[1].key != "" ||
		eps[2].Name != "extra-2" {
		t.Fatalf("endpoints = %+v", eps)
	}
	var st settingsJSON
	getJSON(t, h, "/api/settings", &st)
	if !slices.Equal(st.EndpointNames, []string{"default", "extra-1", "extra-2"}) || !slices.Equal(st.Endpoints, []string{"https://other.example/v1", "http://127.0.0.1:9/v1/"}) {
		t.Fatalf("settings = %+v", st)
	}
	// AF_BASE_URL and AF_API_KEY in the environment still win.
	t.Setenv(envBaseURL, "http://env.example/v1")
	t.Setenv(envKey, keyHop)
	eps = s.settings.endpoints(f)
	if eps[0].BaseURL != "http://env.example/v1" || eps[0].key != keyHop {
		t.Fatalf("environment default = %+v", eps[0])
	}
}

// The model list: read by the server from each endpoint with that
// endpoint's own key, with the hand-written list as the fallback; a key
// never reaches another endpoint (not even through a redirect) and never
// appears in the answer, nor does any key reference.
func TestEndpointModelListing(t *testing.T) {
	clearModelEnv(t)
	t.Setenv("AF_KEY_OTHER", keyOther)
	t.Setenv("AF_KEY_HOP", keyHop)
	def := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		modelsReply("gpt-x-1", "text-embedding-3", "summarisation", "dall-e-3", "bad name")(w, r)
	})
	// other fails and echoes the key it was sent, as a broken server might.
	other := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key "+r.Header.Get("Authorization"), http.StatusInternalServerError)
	})
	catcher := newRecorder(t, modelsReply("caught-1"))
	hop := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, catcher.srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	plain := newRecorder(t, modelsReply("open-model-7b"))

	s, h, _ := newWriteServer(t, withOSEnv)
	saveEndpoints(t, s, def.srv.URL+"/v1",
		endpointConfig{Name: "other", BaseURL: other.srv.URL + "/v1", KeyRef: "env:AF_KEY_OTHER", Models: []string{"hand-1"}},
		endpointConfig{Name: "hop", BaseURL: hop.srv.URL + "/v1", KeyRef: "env:AF_KEY_HOP"},
		endpointConfig{Name: "plain", BaseURL: plain.srv.URL + "/v1/"})

	rec := do(h, http.MethodGet, "/api/endpoints", testHost)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, secret := range []string{testKey, keyOther, keyHop, "AF_KEY_", "AF_API_KEY"} {
		if strings.Contains(body, secret) {
			t.Fatalf("the answer carries %q: %s", secret, body)
		}
	}
	out := decode[endpointsJSON](t, rec)
	if len(out.Endpoints) != 4 || out.DefaultEndpoint != "default" || out.DefaultModel != "model-a" || out.Heuristic == "" {
		t.Fatalf("answer = %+v", out)
	}
	byName := map[string]endpointJSON{}
	for _, e := range out.Endpoints {
		byName[e.Name] = e
	}
	d := byName["default"]
	kinds := map[string]modelJSON{}
	for _, m := range d.Models {
		kinds[m.ID] = m
	}
	if d.Source != "endpoint" || d.Problem != "" || len(d.Models) != 4 || !d.KeySet || !d.Default ||
		kinds["gpt-x-1"] != (modelJSON{"gpt-x-1", kindChat, false}) || kinds["text-embedding-3"].Kind != kindEmbedding ||
		kinds["dall-e-3"].Kind != kindImage || !kinds["summarisation"].Alias || kinds["summarisation"].Kind != kindChat {
		t.Fatalf("default = %+v", d)
	}
	if o := byName["other"]; o.Source != "hand-written" || len(o.Models) != 1 || o.Models[0].ID != "hand-1" || !strings.Contains(o.Problem, "500") {
		t.Fatalf("other = %+v", o)
	}
	if hp := byName["hop"]; hp.Source != "none" || !strings.Contains(hp.Problem, "redirect") {
		t.Fatalf("hop = %+v", hp)
	}
	if p := byName["plain"]; p.Source != "endpoint" || len(p.Models) != 1 || p.KeySet {
		t.Fatalf("plain = %+v", p)
	}

	// Each endpoint saw its own key only; the redirect target saw nothing.
	if g := def.got(); len(g) != 1 || g[0] != "Bearer "+testKey {
		t.Errorf("default saw %q", g)
	}
	if g := other.got(); len(g) != 1 || g[0] != "Bearer "+keyOther {
		t.Errorf("other saw %q", g)
	}
	if g := hop.got(); len(g) != 1 || g[0] != "Bearer "+keyHop {
		t.Errorf("hop saw %q", g)
	}
	if g := plain.got(); len(g) != 1 || g[0] != "" {
		t.Errorf("plain saw %q", g)
	}
	if g := catcher.got(); len(g) != 0 {
		t.Errorf("the redirect target was reached: %q", g)
	}

	// Cached: neither a second look nor an early refresh asks again.
	do(h, http.MethodGet, "/api/endpoints", testHost)
	do(h, http.MethodGet, "/api/endpoints?refresh=1", testHost)
	if len(def.got()) != 1 || len(plain.got()) != 1 {
		t.Errorf("asked again: default %d, plain %d", len(def.got()), len(plain.got()))
	}

	// A read-only server has no such route.
	_, ro, _ := newTestServer(t)
	if rec := do(ro, http.MethodGet, "/api/endpoints", testHost); rec.Code == http.StatusOK {
		t.Errorf("read-only server lists endpoints: %d", rec.Code)
	}
}

func TestGuessKind(t *testing.T) {
	for _, c := range []struct {
		id    string
		kind  string
		alias bool
	}{
		{"some-chat-model-4", kindChat, false},
		{"vendor/Embed-small-2", kindEmbedding, false},
		{"image-gen", kindImage, true},
		{"x-tts-1", kindAudio, false},
		{"rerank-v3", kindRerank, false},
		{"text-moderation-007", kindModeration, false},
		{"deep-reasoning", kindChat, true},
	} {
		if k, a := guessKind(c.id); k != c.kind || a != c.alias {
			t.Errorf("guessKind(%s) = %s %v, want %s %v", c.id, k, a, c.kind, c.alias)
		}
	}
}

// namedServer is a write server whose default endpoint and "other" endpoint
// are configured, with stray model variables in the environment that no
// child may inherit.
func namedServer(t *testing.T, opts ...func(*Options)) (*Server, http.Handler, string) {
	t.Helper()
	clearModelEnv(t)
	t.Setenv("AF_KEY_OTHER", keyOther)
	t.Setenv("AF_KEY_UNUSED", keyHop)
	t.Setenv("AF_ENDPOINT_7_KEY", keyHop)
	s, h, path := newWriteServer(t, append([]func(*Options){withOSEnv}, opts...)...)
	saveEndpoints(t, s, "http://127.0.0.1:9/v1",
		endpointConfig{Name: "other", BaseURL: "http://127.0.0.1:19/v1", KeyRef: "env:AF_KEY_OTHER"},
		endpointConfig{Name: "nokey", BaseURL: "http://127.0.0.1:29/v1"})
	return s, h, path
}

func TestRunOnNamedEndpoint(t *testing.T) {
	s, h, _ := namedServer(t)
	root := corpusRoot(t, s)
	rec := writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "on other", "endpoint": "other", "model": "m-other"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	j := waitJob(t, h, ended)
	if !strings.Contains(j.Output, "base=http://127.0.0.1:19/v1 model=m-other key-len="+itoa(len(keyOther))) ||
		!strings.Contains(j.Output, "endpoint-env=[]") {
		t.Fatalf("output:\n%s", j.Output)
	}
	if strings.Contains(strings.Join(j.Args, " "), keyOther) {
		t.Fatal("key in the arguments")
	}
	// The default endpoint, by name or by leaving it out, as before.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "on default"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	j = waitJob(t, h, func(j *jobJSON) bool { return ended(j) && strings.Contains(j.Output, "on default") })
	if !strings.Contains(j.Output, "base=http://127.0.0.1:9/v1 model=model-a key-len="+itoa(len(testKey))) || !strings.Contains(j.Output, "endpoint-env=[]") {
		t.Fatalf("output:\n%s", j.Output)
	}
	// An endpoint with no key: none is sent.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "on nokey", "endpoint": "nokey", "model": "m"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	j = waitJob(t, h, func(j *jobJSON) bool { return ended(j) && strings.Contains(j.Output, "on nokey") })
	if !strings.Contains(j.Output, "base=http://127.0.0.1:29/v1 model=m key-len=0") {
		t.Fatalf("output:\n%s", j.Output)
	}
	// The preview names the endpoint.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/preview/run", map[string]any{"root": root, "task": "p", "endpoint": "other", "model": "m"})
	if p := decode[previewJSON](t, rec); rec.Code != http.StatusOK || !slices.Equal(p.Endpoints, []string{"other"}) {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	// Refusals: an unknown endpoint, and no model for a named one.
	for body, want := range map[string]string{
		`"endpoint":"nowhere","model":"m"`: `no endpoint named \"nowhere\" (have: default, other, nokey)`,
		`"endpoint":"other"`:               "no model",
	} {
		rec := send(h, http.MethodPost, "/api/launch/run", `{"root":"`+root+`","task":"t",`+body+`}`, withHeader("Origin", testOrigin),
			withHeader(TokenHeader, tokenOf(h)), withHeader("Content-Type", "application/json"))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body.String())
		}
	}
}

// TestAuditNamesEveryEndpoint checks the line printed for each start names
// every endpoint it uses, by name and address, including a fork given only
// pairs (no -base-url and no AF_BASE_URL), and never a key.
func TestAuditNamesEveryEndpoint(t *testing.T) {
	s, h, path := namedServer(t)
	seedForks(t, path)
	root := corpusRoot(t, s)
	var mu sync.Mutex
	var buf bytes.Buffer
	s.auditOut = lockedWriter{&mu, &buf}
	start := func(route string, q map[string]any) string {
		t.Helper()
		mu.Lock()
		buf.Reset()
		mu.Unlock()
		rec := writeReq(t, h, http.MethodPost, route, q)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s %v = %d %s", route, q, rec.Code, rec.Body.String())
		}
		waitJob(t, h, ended)
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	for _, c := range []struct {
		route string
		q     map[string]any
		want  []string
	}{
		{"/api/launch/fork", map[string]any{"from": "run1", "at": 2, "dry_run": true,
			"pairs": []map[string]string{{"endpoint": "other", "model": "m2"}}},
			[]string{`endpoint="http://127.0.0.1:19"`, `endpoints="other"`}},
		{"/api/launch/fork", map[string]any{"from": "run1", "at": 2, "dry_run": true,
			"pairs": []map[string]string{{"endpoint": "default", "model": "model-a"}, {"endpoint": "nokey", "model": "m"}}},
			[]string{`endpoint="http://127.0.0.1:9,http://127.0.0.1:29"`, `endpoints="default,nokey"`}},
		{"/api/launch/run", map[string]any{"root": root, "task": "on other", "endpoint": "other", "model": "m-other"},
			[]string{`endpoint="http://127.0.0.1:19"`, `endpoints="other"`}},
		{"/api/launch/run", map[string]any{"root": root, "task": "on default"},
			[]string{`endpoint="http://127.0.0.1:9"`, `endpoints="default"`}},
	} {
		line := start(c.route, c.q)
		for _, w := range c.want {
			if !strings.Contains(line, w) {
				t.Errorf("%s %v: audit line lacks %s:\n%s", c.route, c.q, w, line)
			}
		}
		for _, k := range []string{testKey, keyOther, keyHop} {
			if strings.Contains(line, k) {
				t.Errorf("%s: key in the audit line", c.route)
			}
		}
	}
}

// lockedWriter serialises writes to a buffer a test reads.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestForkPairsRouting(t *testing.T) {
	s, h, path := namedServer(t)
	seedForks(t, path)
	_ = s
	fork := func(q map[string]any) *jobJSON {
		t.Helper()
		q["from"], q["at"], q["dry_run"] = "run1", 2, true
		rec := writeReq(t, h, http.MethodPost, "/api/launch/fork", q)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("fork %v = %d %s", q, rec.Code, rec.Body.String())
		}
		return waitJob(t, h, ended)
	}
	otherEnv := "AF_ENDPOINT_1_KEY=len" + itoa(len(keyOther)) + " AF_ENDPOINT_1_NAME=other AF_ENDPOINT_1_URL=http://127.0.0.1:19/v1"

	// Two endpoints: each run's key travels in the environment, names on
	// the command line.
	j := fork(map[string]any{"pairs": []map[string]string{{"endpoint": "default", "model": "model-a"}, {"endpoint": "other", "model": "m2"}}})
	if !slices.Contains(j.Args, "-pairs=default=model-a,other=m2") ||
		!strings.Contains(j.Output, "base=http://127.0.0.1:9/v1 model=model-a key-len="+itoa(len(testKey))) ||
		!strings.Contains(j.Output, "endpoint-env=["+otherEnv+"]") {
		t.Fatalf("job = %+v", j)
	}
	// Only a named endpoint and no control run: the default's key stays out.
	j = fork(map[string]any{"pairs": []map[string]string{{"endpoint": "other", "model": "m2"}, {"endpoint": "other", "model": "m3"}}})
	if !strings.Contains(j.Output, "base= model=model-a key-len=0") || !strings.Contains(j.Output, "endpoint-env=["+otherEnv+"]") {
		t.Fatalf("job = %+v", j)
	}
	// A control run uses the parent's settings, on the default endpoint.
	j = fork(map[string]any{"pairs": []map[string]string{{"endpoint": "other", "model": "m2"}}, "control": true})
	if !strings.Contains(j.Output, "key-len="+itoa(len(testKey))) || !strings.Contains(j.Output, otherEnv) {
		t.Fatalf("job = %+v", j)
	}
	// The older base_urls form: a named endpoint's address gets its key.
	j = fork(map[string]any{"base_urls": []string{"http://127.0.0.1:19/v1"}, "models": []string{"m2"}})
	if !strings.Contains(j.Output, "key-len=0") || !strings.Contains(j.Output, "endpoint-env=["+otherEnv+"]") {
		t.Fatalf("job = %+v", j)
	}
	// No pairs, no base URLs: the default only, as before.
	j = fork(map[string]any{"policies": []string{"none"}})
	if !strings.Contains(j.Output, "key-len="+itoa(len(testKey))) || !strings.Contains(j.Output, "endpoint-env=[]") {
		t.Fatalf("job = %+v", j)
	}
	// The preview names the endpoints.
	rec := writeReq(t, h, http.MethodPost, "/api/launch/preview/fork", map[string]any{"from": "run1", "at": 2,
		"pairs": []map[string]string{{"endpoint": "other", "model": "m2"}}, "control": true})
	if p := decode[previewJSON](t, rec); rec.Code != http.StatusOK || !slices.Equal(p.Endpoints, []string{"default", "other"}) {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}

	for _, c := range []struct {
		q    map[string]any
		want string
	}{
		{map[string]any{"pairs": []map[string]string{{"endpoint": "nowhere", "model": "m"}}}, "no endpoint named"},
		{map[string]any{"pairs": []map[string]string{{"endpoint": "other", "model": "m"}}, "models": []string{"x"}}, "not both"},
		{map[string]any{"pairs": []map[string]string{{"endpoint": "other", "model": "m"}, {"endpoint": "other", "model": "m"}}}, "listed twice"},
		{map[string]any{"pairs": []map[string]string{{"endpoint": "other", "model": "a,b"}}}, "not valid"},
		{map[string]any{"pairs": []map[string]string{{"endpoint": "Other!", "model": "m"}}}, "endpoint name"},
	} {
		c.q["from"], c.q["at"], c.q["dry_run"] = "run1", 2, true
		rec := writeReq(t, h, http.MethodPost, "/api/launch/fork", c.q)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%v = %d %s", c.q, rec.Code, rec.Body.String())
		}
	}
	// No response of any kind carries a key.
	for _, target := range []string{"/api/launch/job", "/api/settings", "/api/launch/options", "/api/session"} {
		b := do(h, http.MethodGet, target, testHost).Body.String()
		for _, k := range []string{testKey, keyOther, keyHop} {
			if strings.Contains(b, k) {
				t.Errorf("%s leaks a key", target)
			}
		}
	}
}

// Two endpoints with one address in one fork would leave af fork unable to
// tell their keys apart, so the server refuses.
func TestForkRefusesTwoEndpointsAtOneAddress(t *testing.T) {
	clearModelEnv(t)
	s, h, path := newWriteServer(t, withOSEnv)
	seedForks(t, path)
	saveEndpoints(t, s, "http://127.0.0.1:9/v1", endpointConfig{Name: "twin", BaseURL: "http://127.0.0.1:9/v1/"})
	rec := writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "dry_run": true,
		"pairs": []map[string]string{{"endpoint": "default", "model": "a"}, {"endpoint": "twin", "model": "b"}}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same address") {
		t.Fatalf("fork = %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatOnNamedEndpoint(t *testing.T) {
	s, h, _ := namedServer(t)
	root := corpusRoot(t, s)
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hello", "root": root, "endpoint": "other",
		"chat_model": "m-chat", "planner_model": "m-plan", "worker_model": "m-work"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body.String())
	}
	j := waitJob(t, h, ended)
	if !strings.Contains(j.Output, "base=http://127.0.0.1:19/v1 model=m-chat key-len="+itoa(len(keyOther))) ||
		!strings.Contains(j.Output, "endpoint-env=[]") || !slices.Contains(j.Args, "-chat-model=m-chat") ||
		!slices.Contains(j.Args, "-planner-model=m-plan") || !slices.Contains(j.Args, "-worker-model=m-work") {
		t.Fatalf("job = %+v", j)
	}
	rec = writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hello", "root": root, "endpoint": "other"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no model") {
		t.Fatalf("chat without a model = %d %s", rec.Code, rec.Body.String())
	}
	rec = writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "hello", "root": root, "planner_model": "bad name"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad role model = %d %s", rec.Code, rec.Body.String())
	}
}

// Endpoint and role model fields change nothing but the model names and the
// endpoint: the chat's fixed caps, its argument list otherwise and its
// reserve stay as they are, whatever the model names hold.
func TestChatModelsLeaveCapsAlone(t *testing.T) {
	s, h, _ := namedServer(t)
	root := corpusRoot(t, s)
	start := func(q map[string]any) jobOut {
		t.Helper()
		q["message"], q["root"] = "same message", root
		rec := writeReq(t, h, http.MethodPost, "/api/chat/send", q)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("chat %v = %d %s", q, rec.Code, rec.Body.String())
		}
		waitJob(t, h, ended)
		return decode[jobOut](t, rec)
	}
	base := start(map[string]any{})
	sneaky := "-max-model-calls=99999"
	with := start(map[string]any{"endpoint": "other", "chat_model": sneaky, "planner_model": "-chat-max-turns=999",
		"worker_model": "w", "reviewer_model": "-max-goals-per-turn=50"})
	if base.Reserve != with.Reserve || base.Tokens != with.Tokens || fmt.Sprint(base.Set) != fmt.Sprint(with.Set) {
		t.Fatalf("reserve or caps moved: %d %v / %d %v", base.Reserve, base.Set, with.Reserve, with.Set)
	}
	strip := func(args []string) []string {
		var out []string
		for _, a := range args {
			if !strings.HasPrefix(a, "-chat-model=") && !strings.HasPrefix(a, "-planner-model=") &&
				!strings.HasPrefix(a, "-worker-model=") && !strings.HasPrefix(a, "-reviewer-model=") &&
				!strings.HasPrefix(a, "-endpoint-name=") { // the endpoint's name, for the drafts the chat creates
				out = append(out, a)
			}
		}
		return out
	}
	if !slices.Equal(strip(base.Job.Args), strip(with.Job.Args)) {
		t.Fatalf("arguments differ beyond the models:\n%q\n%q", base.Job.Args, with.Job.Args)
	}
	if !slices.Contains(with.Job.Args, "-chat-model="+sneaky) || !slices.Contains(with.Job.Args, "-max-model-calls=300") {
		t.Fatalf("args = %q", with.Job.Args)
	}
	// A model name cannot carry a second argument.
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "m", "root": root, "worker_model": "w -max-model-calls=9"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("model with a space = %d %s", rec.Code, rec.Body.String())
	}
}

func TestScrubbedEnv(t *testing.T) {
	t.Setenv("AF_KEY_X", "1")
	t.Setenv("AF_ENDPOINT_3_URL", "2")
	t.Setenv("AF_API_KEY", "3")
	t.Setenv("KEEP_ME", "4")
	env := strings.Join(scrubbedEnv(), "\n")
	if strings.Contains(env, "AF_KEY_X") || strings.Contains(env, "AF_ENDPOINT_3") || strings.Contains(env, "AF_API_KEY") || !strings.Contains(env, "KEEP_ME=4") {
		t.Fatalf("scrubbed env:\n%s", env)
	}
}
