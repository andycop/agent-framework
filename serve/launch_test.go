package serve

import (
	"encoding/json"
	"github.com/andycop/agent-framework/board"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/tools"
)

const testKey = "sk-test-SECRET-0123456789"

// writeReq sends a guarded write request the way the page does.
func writeReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	tok := tokenOf(h)
	return send(h, method, target, string(b), withHeader("Origin", testOrigin), withHeader(TokenHeader, tok),
		withHeader("Content-Type", "application/json"))
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return v
}

// configure saves an endpoint and models in the server's settings file, as
// af serve --write --setup would let the page do, and gives the server
// testKey as AF_API_KEY in its environment (keys are never in the file).
// The models are free: what starts cost is budget_usd_test.go's.
func configure(t *testing.T, h http.Handler) {
	t.Helper()
	s := serverOf(h)
	err := s.settings.save(settingsFile{BaseURL: "http://127.0.0.1:9/v1", Model: "model-a", Models: []string{"model-a", "model-b"},
		ModelFacts: map[string]board.ModelFacts{"model-a": priced(0, 0), "model-b": priced(0, 0)}})
	if err != nil {
		t.Fatalf("save settings: %v", err)
	}
	withKeyEnv(s, testKey)
}

// priced is the facts of a model with these prices, in dollars per million
// tokens.
func priced(in, out float64) board.ModelFacts {
	return board.ModelFacts{InputPrice: &in, OutputPrice: &out}
}

// withKeyEnv makes the server see key as AF_API_KEY in its environment.
func withKeyEnv(s *Server, key string) {
	prev := s.settings.getenv
	get := func(k string) string {
		if k == envKey {
			return key
		}
		return prev(k)
	}
	s.getenv, s.settings.getenv = get, get
}

// writeLegacySettings writes a settings file directly, as an older version
// (which saved the key in it) would have left it.
func writeLegacySettings(t *testing.T, path string, f settingsFile) {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitJob polls the job endpoint until done reports true.
func waitJob(t *testing.T, h http.Handler, done func(*jobJSON) bool) *jobJSON {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var out jobOut
		getJSON(t, h, "/api/launch/job", &out)
		if out.Job != nil && done(out.Job) {
			return out.Job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach the expected state: %+v", out.Job)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ended(j *jobJSON) bool { return j.State != "running" }

func corpusRoot(t *testing.T, s *Server) string {
	t.Helper()
	dir := filepath.Join(s.corpusDir, "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLaunchRunEndToEnd(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	root := corpusRoot(t, s)
	var none jobOut
	getJSON(t, h, "/api/launch/job", &none)
	if none.Job != nil {
		t.Fatalf("job before any launch: %+v", none.Job)
	}
	rec := writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{
		"root": root, "task": "Count the ERROR lines", "model": "model-b", "policy": "mask",
		"tools": []string{"grep", "read_file"}, "max_turns": 5, "max_duration": "2m", "target": 1000, "window": 8000, "temperature": 0.25,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	started := decode[jobOut](t, rec).Job
	if started == nil || started.Command != "run" || started.ID == "" {
		t.Fatalf("launch response = %s", rec.Body.String())
	}
	j := waitJob(t, h, func(j *jobJSON) bool { return ended(j) && len(j.Runs) > 0 })
	if j.State != "exited" || j.ExitCode == nil || *j.ExitCode != 0 || j.Error != "" {
		t.Fatalf("job = %+v", j)
	}
	for _, want := range []string{
		"base=http://127.0.0.1:9/v1 model=model-b key-len=" + itoa(len(testKey)),
		`task="Count the ERROR lines"`, "root=" + root, "policy=mask", "tools=grep,read_file", "temperature=0.25",
	} {
		if !strings.Contains(j.Output, want) {
			t.Errorf("output lacks %q:\n%s", want, j.Output)
		}
	}
	if m := regexp.MustCompile(`run:\s+(\S+)`).FindStringSubmatch(j.Output); m == nil || j.Runs[0] != m[1] {
		t.Errorf("runs = %v, output %s", j.Runs, j.Output)
	}
	// The new run is in the database the viewer reads.
	var list runsJSON
	getJSON(t, h, "/api/runs", &list)
	if list.Runs[0].ID != j.Runs[0] || list.Runs[0].Task != "Count the ERROR lines" || list.Runs[0].Model != "model-b" {
		t.Errorf("newest run = %+v", list.Runs[0])
	}
	// The key went to the child by environment only; no response carries it.
	for _, target := range []string{"/api/launch/job", "/api/settings", "/api/launch/options", "/api/session"} {
		if strings.Contains(do(h, http.MethodGet, target, testHost).Body.String(), testKey) {
			t.Errorf("%s leaks the key", target)
		}
	}
	if strings.Contains(strings.Join(j.Args, " "), testKey) {
		t.Error("the key is in the arguments")
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// The exact argument list: one -flag=value element per field, so a task that
// looks like a flag stays a task.
func TestRunArgs(t *testing.T) {
	root := t.TempDir()
	turns := 7
	temp := 0.0
	tl := []string{"glob", "grep"}
	args, err := runArgs(runRequest{Root: root, Task: " -root=/etc\nsecond line ", Policy: "none", Tools: &tl, MaxTurns: &turns,
		MaxDuration: "90s", Target: 5, Window: 6, Temperature: &temp,
		advancedRequest: advancedRequest{AuxModel: " small ", SummariseMaxTokens: 300, CurateAimPercent: 100}}, "data/af.db")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-db=data/af.db", "-task=-root=/etc\nsecond line", "-root=" + root, "-policy=none", "-max-turns=7",
		"-max-duration=1m30s", "-target-tokens=5", "-window=6", "-tools=glob,grep", "-temperature=0",
		"-aux-model=small", "-summarise-max-tokens=300", "-curate-aim-percent=100"}
	if !slices.Equal(args, want) {
		t.Fatalf("args =\n%q\nwant\n%q", args, want)
	}
	// Defaults: af run's own tool set (no -tools), no temperature.
	args, err = runArgs(runRequest{Root: root, Task: "t"}, "x.db")
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"-db=x.db", "-task=t", "-root=" + root, "-policy=none", "-max-turns=30", "-max-duration=15m0s", "-target-tokens=0", "-window=0"}
	if !slices.Equal(args, want) {
		t.Fatalf("default args = %q", args)
	}
}

func TestLaunchValidation(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	root := corpusRoot(t, s)
	file := filepath.Join(root, "a.log")
	os.WriteFile(file, []byte("x"), 0o644)
	base := func() map[string]any { return map[string]any{"root": root, "task": "t"} }
	with := func(k string, v any) map[string]any { m := base(); m[k] = v; return m }
	cases := []struct {
		name string
		body any
		want string
	}{
		{"empty task", with("task", "  "), "task is empty"},
		{"long task", with("task", strings.Repeat("x", maxTaskBytes+1)), "longer than"},
		{"no root", with("root", ""), "root folder"},
		{"missing root", with("root", filepath.Join(root, "nope")), "does not exist"},
		{"file root", with("root", file), "not a directory"},
		{"policy", with("policy", "bogus"), "unknown policy"},
		{"tool", with("tools", []string{"grep", "rm"}), "unknown tool"},
		{"repeated tool", with("tools", []string{"grep", "grep"}), "twice"},
		{"no tools", with("tools", []string{}), "at least one tool"},
		{"turns", with("max_turns", 0), "max turns"},
		{"duration", with("max_duration", "soon"), "max duration"},
		{"negative duration", with("max_duration", "-5s"), "max duration"},
		{"target", with("target", -1), "target"},
		{"temperature", with("temperature", 9), "temperature"},
		{"aux model", with("aux_model", "two words"), "aux model"},
		{"negative option", with("summarise_max_calls", -1), "summarise-max-calls"},
		{"aim over 100", with("curate_aim_percent", 101), "curate-aim-percent must be between 0"},
		{"model", with("model", "two words"), "space"},
		{"unknown field", with("shell", "rm -rf /"), "unknown field"},
		{"not json", "nope", "bad request body"},
	}
	for _, c := range cases {
		rec := writeReq(t, h, http.MethodPost, "/api/launch/run", c.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want 400 with %q", c.name, rec.Code, rec.Body.String(), c.want)
		}
	}
	var out jobOut
	getJSON(t, h, "/api/launch/job", &out)
	if out.Job != nil {
		t.Errorf("a refused request started a job: %+v", out.Job)
	}

	// Without an endpoint or a model there is nothing to run against.
	// Outside setup mode the refusal names the flag that allows setting one.
	sameCorpus := func(o *Options) { o.CorpusDir = s.corpusDir }
	_, h2, _ := newWriteServer(t, sameCorpus)
	rec := writeReq(t, h2, http.MethodPost, "/api/launch/run", base())
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no endpoint") || !strings.Contains(rec.Body.String(), "af serve --write --setup") {
		t.Errorf("no endpoint: %d %s", rec.Code, rec.Body.String())
	}
	if err := serverOf(h2).settings.save(settingsFile{BaseURL: "http://127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
	rec = writeReq(t, h2, http.MethodPost, "/api/launch/run", base())
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no model") {
		t.Errorf("no model: %d %s", rec.Code, rec.Body.String())
	}
	_, h3, _ := newWriteServer(t, sameCorpus, func(o *Options) { o.Setup = true })
	rec = writeReq(t, h3, http.MethodPost, "/api/launch/run", base())
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "set the base URL in Server settings") {
		t.Errorf("no endpoint in setup mode: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLaunchBusyAndStop(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	root := corpusRoot(t, s)
	if rec := writeReq(t, h, http.MethodPost, "/api/launch/stop", nil); rec.Code != http.StatusConflict {
		t.Errorf("stop with nothing running = %d", rec.Code)
	}
	rec := writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "please sleep"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body.String())
	}
	waitJob(t, h, func(j *jobJSON) bool { return strings.Contains(j.Output, "started") })
	rec = writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "another"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already running") || decode[map[string]string](t, rec)["code"] != "busy" {
		t.Fatalf("second launch = %d %s", rec.Code, rec.Body.String())
	}
	rec = writeReq(t, h, http.MethodPost, "/api/launch/stop", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	j := decode[jobOut](t, rec).Job
	if j.State != "stopped" || j.Ended == "" || !strings.Contains(j.Output, "interrupted") {
		t.Fatalf("stopped job = %+v", j)
	}
	// Free again.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": root, "task": "fail now"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("launch after stop = %d %s", rec.Code, rec.Body.String())
	}
	j = waitJob(t, h, ended)
	if j.State != "failed" || j.ExitCode == nil || *j.ExitCode != 4 || !strings.Contains(j.Output, "failing on purpose") {
		t.Fatalf("failed job = %+v", j)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	saved := stopGrace
	stopGrace = 300 * time.Millisecond
	t.Cleanup(func() { stopGrace = saved })
	s, h, _ := newWriteServer(t)
	configure(t, h)
	writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": corpusRoot(t, s), "task": "stubborn"})
	waitJob(t, h, func(j *jobJSON) bool { return strings.Contains(j.Output, "started") })
	t0 := time.Now()
	rec := writeReq(t, h, http.MethodPost, "/api/launch/stop", nil)
	if j := decode[jobOut](t, rec).Job; rec.Code != http.StatusOK || j.State != "stopped" {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	if d := time.Since(t0); d < stopGrace || d > 10*time.Second {
		t.Errorf("stop took %s", d)
	}
}

func TestShutdownStopsJob(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": corpusRoot(t, s), "task": "sleep"})
	waitJob(t, h, func(j *jobJSON) bool { return strings.Contains(j.Output, "started") })
	s.Close()
	info, _ := s.launcher.Current()
	if info.State != "stopped" {
		t.Fatalf("after Close: %+v", info)
	}
	if _, err := s.launcher.Start(LaunchSpec{Subcommand: "run"}); err != ErrClosed {
		t.Errorf("start after Close: %v", err)
	}
}

func TestJobOutputBounded(t *testing.T) {
	s, h, _ := newWriteServer(t)
	configure(t, h)
	writeReq(t, h, http.MethodPost, "/api/launch/run", map[string]any{"root": corpusRoot(t, s), "task": "spam"})
	j := waitJob(t, h, ended)
	if len(j.Output) > jobOutputMax || j.OutputDropped == 0 || !strings.HasSuffix(j.Output, "end of spam\n") {
		t.Fatalf("output %d bytes, dropped %d, tail %q", len(j.Output), j.OutputDropped, j.Output[max(0, len(j.Output)-20):])
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 8}
	b.Write([]byte("abc"))
	if s, d := b.snapshot(); s != "abc" || d != 0 {
		t.Fatalf("%q %d", s, d)
	}
	b.Write([]byte("defghij"))
	if s, d := b.snapshot(); s != "cdefghij" || d != 2 {
		t.Fatalf("%q %d", s, d)
	}
	// A multi-byte character cut at the front is dropped, not mangled.
	b = &tailBuffer{max: 4}
	b.Write([]byte("x\u00e9\u00e9")) // x, then two 2-byte characters
	if s, _ := b.snapshot(); s != "\u00e9\u00e9" {
		t.Fatalf("%q", s)
	}
	b.Write([]byte("z"))
	if s, _ := b.snapshot(); s != "\u00e9z" {
		t.Fatalf("after cut: %q", s)
	}
}

func TestLaunchOptions(t *testing.T) {
	s, h, _ := newWriteServer(t)
	for _, d := range []string{"b-logs", "a-code", ".hidden"} {
		os.MkdirAll(filepath.Join(s.corpusDir, d), 0o755)
	}
	os.WriteFile(filepath.Join(s.corpusDir, "file.txt"), nil, 0o644)
	var o launchOptionsJSON
	getJSON(t, h, "/api/launch/options", &o)
	if !o.CanLaunch || o.CorpusDir != s.corpusDir || len(o.Corpus) != 2 || o.Corpus[0].Name != "a-code" ||
		o.Corpus[0].Path != filepath.Join(s.corpusDir, "a-code") || o.Corpus[1].Name != "b-logs" {
		t.Fatalf("options = %+v", o)
	}
	if !slices.Equal(o.Tools, tools.Names()) || !slices.Equal(o.Defaults.Tools, tools.DefaultNames()) || !slices.Contains(o.Policies, "none") ||
		o.Defaults.MaxTurns != 30 || o.Defaults.MaxDuration != "15m" {
		t.Fatalf("options = %+v", o)
	}
	if len(o.PolicyOptions) != len(advancedFlags) {
		t.Fatalf("policy options = %+v", o.PolicyOptions)
	}
	for i, po := range o.PolicyOptions {
		if po.Flag != advancedFlags[i] || po.Default <= 0 || po.Max < po.Default || !slices.Contains(o.Policies, po.Policy) {
			t.Errorf("policy option %d = %+v", i, po)
		}
	}
	// Each option's key is the request field its getter reads, and only that.
	for _, po := range policyOptions {
		var a advancedRequest
		if err := json.Unmarshal([]byte(`{"`+po.Key+`":7}`), &a); err != nil {
			t.Fatal(err)
		}
		for _, other := range policyOptions {
			if got, want := other.get(&a), map[bool]int{true: 7}[other.Key == po.Key]; got != want {
				t.Errorf("with %s=7, %s reads %d", po.Key, other.Key, got)
			}
		}
	}
	// No corpus directory: an empty list, not an error.
	_, h2, _ := newWriteServer(t, func(o *Options) { o.CorpusDir = filepath.Join(t.TempDir(), "absent") })
	getJSON(t, h2, "/api/launch/options", &o)
	if o.CorpusDir != "" || o.Corpus == nil || len(o.Corpus) != 0 {
		t.Fatalf("no corpus: %+v", o)
	}
}

// Read-only mode has no launch or settings endpoints at all.
func TestReadOnlyHasNoLaunching(t *testing.T) {
	_, h, _ := newTestServer(t)
	for _, target := range []string{"/api/launch/options", "/api/launch/job", "/api/settings"} {
		if rec := do(h, http.MethodGet, target, testHost); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d", target, rec.Code)
		}
	}
	for _, target := range []string{"/api/launch/run", "/api/launch/stop", "/api/settings"} {
		for _, m := range []string{http.MethodPost, http.MethodPut} {
			if rec := send(h, m, target, "{}", withHeader("Origin", testOrigin)); rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d", m, target, rec.Code)
			}
		}
	}
}

// The flags the launcher passes are flags af run defines. The fake af only
// knows these names, so this test keeps the two in step with cmd/af/run.go.
func TestRunFlagsMatchAfRun(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "cmd", "af", "run.go"))
	if err != nil {
		t.Skipf("cmd/af/run.go not readable: %v", err)
	}
	for _, name := range []string{"db", "task", "root", "policy", "max-turns", "max-duration", "target-tokens", "window", "tools", "temperature", "aux-model"} {
		if !regexp.MustCompile(`fs\.\w+\("` + regexp.QuoteMeta(name) + `"`).Match(src) {
			t.Errorf("af run has no -%s flag", name)
		}
	}
	checkPolicyFlags(t, src, "run")
}

// checkPolicyFlags checks that af's command source adds the policy option
// flags, and that cmd/af/policyflags.go defines each name the launcher
// passes.
func checkPolicyFlags(t *testing.T, cmdSrc []byte, cmd string) {
	t.Helper()
	if !strings.Contains(string(cmdSrc), "addPolicyFlags(fs)") {
		t.Errorf("af %s no longer calls addPolicyFlags", cmd)
	}
	src, err := os.ReadFile(filepath.Join("..", "cmd", "af", "policyflags.go"))
	if err != nil {
		t.Fatalf("cmd/af/policyflags.go: %v", err)
	}
	for _, name := range advancedFlags {
		if !regexp.MustCompile(`fs\.\w+\("` + regexp.QuoteMeta(name) + `"`).Match(src) {
			t.Errorf("policyflags.go has no -%s flag", name)
		}
	}
}
