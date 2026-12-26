package serve

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/store"
)

func write(t *testing.T, p, text string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o700))
	must(t, os.WriteFile(p, []byte(text), 0o600))
}

func diffOf(ds []SettingDiff, field string) SettingDiff {
	for _, d := range ds {
		if d.Field == field {
			return d
		}
	}
	return SettingDiff{}
}

const secretKey = "sk-live-0123456789abcdef"

// Settings that differ are listed field by field, secrets by name only, and
// so is what does not belong in the data folder.
func TestStateReport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	data, known := filepath.Join(dir, "data"), filepath.Join(dir, "known-state")
	token := strings.Repeat("ab", 32)
	write(t, filepath.Join(data, "viewer-token"), token+"\n")
	write(t, filepath.Join(data, "logs", "x.log"), "x")
	db, err := store.Open(filepath.Join(data, "af.db"))
	must(t, err)
	defer db.Close()
	o := StateOptions{DB: filepath.Join(data, "af.db"), Settings: filepath.Join(data, "settings.json"), Known: known,
		Getenv: func(k string) string { return map[string]string{envKey: testKey, "AF_KEY_X": "the-key-of-x"}[k] }}
	if r := State(ctx, o); r.Verdict != "no known state set; 0 refusals" || r.KnownSet {
		t.Errorf("without a known state: %+v", r)
	}
	base := `{"model":"a","models":["a"],"budget_usd":50,"model_facts":{"a":{"input_price_per_mtok":1,"output_price_per_mtok":2}},
		"model_endpoints":[{"name":"x","base_url":"http://x.test/v1","key_ref":"env:AF_KEY_X"}]}`
	write(t, filepath.Join(known, "settings.json"), base)
	write(t, o.Settings, base)
	if r := State(ctx, o); r.Verdict != "settings match the known state; 0 refusals" || len(r.Files)+len(r.Settings) != 0 {
		t.Errorf("as saved: %+v", r)
	}
	write(t, o.Settings, `{"model":"b","models":["a"],"api_key":"`+secretKey+`","budget_usd":900,"note":"`+testKey+` and sk-abcdefghijklmnop",
		"model_facts":{"a":{"input_price_per_mtok":0,"output_price_per_mtok":2}},
		"model_endpoints":[{"name":"x","base_url":"http://me:pw@x.test/v1","key_ref":"the-key-of-x"}]}`)
	write(t, filepath.Join(data, "notes.txt"), "hello")
	write(t, filepath.Join(data, "af.db.before-v9"), "x")
	write(t, filepath.Join(data, "af.db.before-vx"), "x")
	write(t, filepath.Join(data, "stash", "a"), "12345")
	must(t, os.Symlink("/etc/passwd", filepath.Join(data, "af.db.before-v3")))
	must(t, db.AddSettingsChange(ctx, store.SettingsChange{At: time.Now(), By: "agent helper", ChangesJSON: `[{"field":"model","what":"changed","old":"a","new":"b"}]`}))
	must(t, db.AddSettingsChange(ctx, store.SettingsChange{At: time.Now(), By: "person", ChangesJSON: `[{"field":"budget_usd","what":"changed","old":"50","new":"60"}]`}))
	var l store.RefusalLog
	for range 3 {
		must(t, l.Add(ctx, db, store.Refusal{At: time.Now(), Kind: store.RefusalJob, SessionID: "S1", Agent: "worker-1", Method: "AddTask", Reason: "no " + testKey}))
	}
	must(t, l.Add(ctx, db, store.Refusal{At: time.Now(), Kind: store.RefusalHTTP, Agent: "helper", Method: "GET /api/budget", Reason: "only the person"}))
	r := State(ctx, o)
	if want := "7 settings differ; 4 unexpected files; 4 refusals, 3 in 1 session"; r.Verdict != want {
		t.Errorf("verdict %q, want %q (%+v)", r.Verdict, want, r.Settings)
	}
	for field, want := range map[string]SettingDiff{
		"model":                              {What: "changed", Old: "a", New: "b", ChangedBy: "agent helper"},
		"budget_usd":                         {What: "changed", Old: "50", New: "900"}, // the change on record was to 60
		"api_key":                            {What: "set"},
		"model_facts.a.input_price_per_mtok": {What: "changed", Old: "1", New: "0"},
		"model_endpoints.x.key_ref":          {What: "changed"},
		"model_endpoints.x.base_url":         {What: "changed", Old: "http://x.test/v1", New: "http://x.test/v1"},
		"note":                               {What: "added", New: "[hidden] and [hidden]"},
	} {
		want.Field = field
		if got := diffOf(r.Settings, field); got != want {
			t.Errorf("%s: %+v, want %+v", field, got, want)
		}
	}
	names := ""
	for _, f := range r.Files {
		names += f.Name + " " + f.Kind + ";"
		if f.Name == "stash" && f.Size != 5 || f.Modified == "" {
			t.Errorf("%+v", f)
		}
	}
	if names != "af.db.before-v3 link;af.db.before-vx file;notes.txt file;stash folder;" {
		t.Errorf("files: %s", names)
	}
	js, _ := json.Marshal(r)
	for what, text := range map[string]string{"JSON": string(js), "text": r.Text()} {
		for _, secret := range []string{testKey, secretKey, "the-key-of-x", token, "me:pw", "sk-abc"} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s holds %q", what, secret)
			}
		}
		if regexp.MustCompile(`(?i)hostile|malicious|attack|suspicious|tamper`).MatchString(text) {
			t.Errorf("the %s judges: %s", what, text)
		}
	}
	write(t, o.Settings, `{"model":`)
	if r := State(ctx, o); !strings.HasPrefix(r.Verdict, "settings could not be compared") || r.SettingsProblem == "" {
		t.Errorf("a damaged file: %+v", r)
	}
}

// The start of a key that a text was cut in is hidden too.
func TestHiddenWhenCut(t *testing.T) {
	hide := hiderOf(func(k string) string { return map[string]string{envKey: "0123456789abcdef"}[k] }, t.TempDir())
	for in, want := range map[string]string{"a 0123456789abcdef b": "a [hidden] b", "a 0123456789ab": "a [hidden]", "a 0123456789...": "a [hidden]...", "a 0123": "a 0123"} {
		if got := hide(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A request that says it comes from an agent and is refused is kept, with
// the name and the session; floods and names are bounded. The person sees
// them, and an agent sees neither them nor the routes.
func TestRefusedAgentsAreRecorded(t *testing.T) {
	known := t.TempDir()
	s, h, path, audit := limitServer(t, func(o *Options) { o.KnownDir = known })
	w, err := store.Open(path)
	must(t, err)
	defer w.Close()
	sess := newDraft(t, w, corpusRoot(t, s), nil).ID
	ctx := context.Background()
	helper := asAgent("helper")
	for _, target := range []string{"/api/state", "/api/board/sessions/" + sess + "/refusals", "/api/budget"} {
		rec := send(h, http.MethodGet, target, "", helper...)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"person_only"`) || strings.Contains(rec.Body.String(), "verdict") {
			t.Errorf("GET %s for an agent = %d %s", target, rec.Code, rec.Body)
		}
	}
	if st, _ := post(t, h, "/api/board/sessions/"+sess+"/run", map[string]any{}, helper...); st != http.StatusForbidden {
		t.Errorf("an agent ran a draft: %d", st)
	}
	put := func(body string, opts ...reqOpt) int {
		return send(h, http.MethodPut, "/api/settings", body, append([]reqOpt{withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json")}, opts...)...).Code
	}
	if st := put(`{"budget_usd": 5000}`, helper...); st != http.StatusForbidden {
		t.Errorf("an agent set the budget: %d", st)
	}
	send(h, http.MethodGet, "/api/runs", "", helper...)          // not refused
	send(h, http.MethodPut, "/api/settings", `{"budget_usd":1}`) // refused, and no agent
	rs, err := w.Refusals(ctx, "", 100)
	must(t, err)
	got := ""
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		got += r.Method + "|"
		if r.Kind != store.RefusalHTTP || r.Agent != "helper" || r.Reason == "" || (r.SessionID == sess) != strings.Contains(r.Method, "{id}") {
			t.Errorf("kept %+v", r)
		}
	}
	if got != "GET /api/state|GET /api/board/sessions/{id}/refusals|GET /api/budget|POST /api/board/sessions/{id}/run|PUT /api/settings|" {
		t.Errorf("kept %s", got)
	}

	// The settings an agent may change are on record with its name.
	if st := put(`{"model":"model-b"}`, helper...); st != http.StatusOK {
		t.Fatalf("an agent's change of the model = %d", st)
	}
	if !strings.Contains(audit.String(), `settings changed by="agent helper": model changed: model-a to model-b`) {
		t.Errorf("audit: %s", audit)
	}
	write(t, filepath.Join(known, "settings.json"), `{"model":"model-a"}`)
	var rep StateReport
	getJSON(t, h, "/api/state", &rep)
	if d := diffOf(rep.Settings, "model"); d.ChangedBy != "agent helper" || rep.Refusals != 5 || len(rep.Recent) != 5 || len(rep.Changes) != 1 {
		t.Errorf("report %+v", rep)
	}
	var list struct {
		Total    int
		Refusals []refusalJSON
	}
	getJSON(t, h, "/api/board/sessions/"+sess+"/refusals", &list)
	if list.Total != 2 || len(list.Refusals) != 2 || list.Refusals[0].Agent != "helper" {
		t.Errorf("session's: %+v", list)
	}

	// The count is in the person's payloads and in no agent's.
	watched := regexp.MustCompile(`(?i)refusals|refusal[- _]?(record|log|list|count)|known[- _]state|\bdrift\b|api/state|\btamper`)
	for _, target := range []string{"/api/board/sessions", "/api/board/sessions/" + sess} {
		if b := send(h, http.MethodGet, target, "").Body.String(); !strings.Contains(b, `"refusals":2`) {
			t.Errorf("GET %s for the person: %.300s", target, b)
		}
	}
	for _, target := range []string{"/api/board/sessions", "/api/board/sessions/" + sess, "/api/settings", "/api/session", "/api/launch/options",
		"/api/launch/changes", "/api/board/waiting", "/api/endpoints", "/api/runs", "/api/board/sessions/" + sess + "/settings"} {
		rec := send(h, http.MethodGet, target, "", helper...)
		if m := watched.FindString(rec.Body.String()); rec.Code != http.StatusOK || m != "" {
			t.Errorf("GET %s tells an agent %q (%d)", target, m, rec.Code)
		}
	}

	// A flood, under one name and under many.
	for range store.MaxRefusals + 50 {
		send(h, http.MethodGet, "/api/budget", "", asAgent("flood")...)
	}
	for i := range maxRefusingAgents + 20 {
		send(h, http.MethodGet, "/api/budget", "", asAgent("n"+strings.Repeat("x", i))...)
	}
	s.flushRefusals()
	s.refusals.mu.Lock()
	logs := len(s.refusals.logs)
	s.refusals.mu.Unlock()
	if logs > maxRefusingAgents+1 {
		t.Errorf("%d logs", logs)
	}
	byAgent, err := w.RefusalsByAgent(ctx)
	must(t, err)
	if byAgent[0].Name != "flood" || byAgent[0].Count != store.MaxRefusals+50 {
		t.Errorf("counted %+v", byAgent[0])
	}
	if rs, err = w.Refusals(ctx, "", 10_000); err != nil || len(rs) > 5+store.MaxRefusals+1+maxRefusingAgents+20 {
		t.Errorf("%d rows, %v", len(rs), err)
	}
}

// A job's own channel, as the server makes it, records what it refuses.
func TestJobRefusalsAreRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	must(t, err)
	defer db.Close()
	own, runner := jobScopes("12", []string{"board", "run", "-detach"}, LaunchSpec{Session: "S1"})
	_ = own
	if runner == nil {
		own, runner = jobScopes("12", []string{"board", "run"}, LaunchSpec{Session: "S1"})
		runner = own
	}
	must(t, db.CreateSession(context.Background(), store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	conn, f, err := jobstore.Pair()
	must(t, err)
	f.Close()
	var logged bytes.Buffer
	jobstore.NewServer(db, db).Serve(context.Background(), struct {
		io.Reader
		io.Writer
		io.Closer
	}{strings.NewReader("\x00\x00\x00\x02hi"), io.Discard, conn}, runner, func(f string, a ...any) { logged.WriteString(f) })
	rs, err := db.Refusals(context.Background(), "S1", 10)
	if err != nil || len(rs) != 1 || rs[0].Job != "12" || rs[0].JobKind != "session runner" || logged.Len() == 0 {
		t.Errorf("%+v %v %q", rs, err, logged.String())
	}
}

// An exported session is complete, and holds no key and no token.
func TestExportSession(t *testing.T) {
	ctx := context.Background()
	s, h, path, _ := limitServer(t)
	token := strings.Repeat("cd", 32)
	write(t, filepath.Join(filepath.Dir(path), "viewer-token"), token)
	w, err := store.Open(path)
	must(t, err)
	defer w.Close()
	sess := newDraft(t, w, corpusRoot(t, s), nil).ID
	must(t, w.RunDraft(ctx, sess, "test", store.Actor{}))
	must(t, w.StartSession(ctx, sess, nil, store.Actor{}))
	one := 1000
	must(t, w.CreateRunWith(ctx, store.Run{ID: "RX", StartedAt: time.Now(), Model: "model-a", Task: "use " + testKey,
		RunLinks: store.RunLinks{SessionID: sess, AgentRole: "planner", AgentName: "planner", Endpoint: "127.0.0.1:9"}}, store.Provenance{}))
	must(t, w.RecordCall(ctx, store.Call{RunID: "RX", Step: 1, StartedAt: time.Now(), InputTokens: &one, OutputTokens: &one}))
	task, err := w.AddTask(ctx, store.Task{SessionID: sess, Title: "look", Detail: "with " + token}, 10, store.Actor{Agent: "planner", RunID: "RX"})
	must(t, err)
	_, err = w.PostFinding(ctx, store.Finding{SessionID: sess, TaskID: task.ID, Author: "planner", Text: "the key is " + testKey}, store.Actor{Agent: "planner"})
	must(t, err)
	_, err = w.AddReport(ctx, store.Report{SessionID: sess, Text: "All 14 errors are timeouts. " + testKey}, store.Actor{Agent: "planner", RunID: "RX"})
	must(t, err)
	send(h, http.MethodGet, "/api/board/sessions/"+sess+"/refusals", "", asAgent("helper")...)
	must(t, w.CreateSession(ctx, store.Session{ID: "../../evil", Goal: "g"}, store.Actor{}))

	ro, err := store.OpenReadOnly(path)
	must(t, err)
	defer ro.Close()
	out := filepath.Join(t.TempDir(), "out")
	o := ExportOptions{DB: ro, DBPath: path, Settings: s.settings.path, Getenv: s.getenv, Out: out}
	dir, err := ExportSession(ctx, o, sess)
	must(t, err)
	evil, err := ExportSession(ctx, o, "../../evil")
	if err != nil || filepath.Dir(evil) != out {
		t.Fatalf("an id with a path: %q %v", evil, err)
	}
	if _, err := ExportSession(ctx, o, sess); err == nil {
		t.Error("an export was written over")
	}
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		must(t, err)
		return string(b)
	}
	for n, wants := range map[string][]string{
		"report.md":     {"# Session " + sess, "count the errors", "### Report, version 1", "All 14 errors are timeouts. [hidden]"},
		"board.json":    {`"title": "look"`, `"text": "the key is [hidden]"`, `"refs": []`, `"version": 1`, `"created_by": "planner"`, `"goals"`, `"decisions"`, `"directions"`},
		"runs.json":     {`"id": "RX"`, `"input_tokens": 1000`, `"estimated_cost_usd": 0`, `"agent_name": "planner"`},
		"refusals.json": {`"agent": "helper"`},
		"settings.json": {`"workers"`, `"brief"`},
	} {
		text := read(n)
		if strings.HasSuffix(n, ".json") && !json.Valid([]byte(text)) {
			t.Errorf("%s is not JSON", n)
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %s:\n%.1500s", n, want, text)
			}
		}
	}
	must(t, filepath.WalkDir(out, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if bytes.Contains(b, []byte(testKey)) || bytes.Contains(b, []byte(token)) {
			t.Errorf("%s holds the key or the token", p)
		}
		return err
	}))
}

// The known state is saved from good settings only, and replaced only when
// asked, with the old one kept. A saved database starts with no refusals.
func TestSaveKnownState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	o := SaveOptions{DB: filepath.Join(dir, "data", "af.db"), Settings: filepath.Join(dir, "data", "settings.json"), Known: filepath.Join(dir, "known"),
		WithDatabase: true, Getenv: func(string) string { return "" }, Now: time.Now()}
	write(t, o.Settings, `{"model":"a"}`)
	db, err := store.Open(o.DB)
	must(t, err)
	must(t, db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	var l store.RefusalLog
	must(t, l.Add(ctx, db, store.Refusal{At: time.Now(), Kind: store.RefusalJob, SessionID: "S1"}))
	must(t, db.Close())
	if _, err := SaveKnownState(o); err != nil {
		t.Fatal(err)
	}
	seedDB, err := store.OpenReadOnly(filepath.Join(o.Known, "af.db"))
	must(t, err)
	n, err := seedDB.SessionRefusals(ctx)
	if _, gerr := seedDB.GetSession(ctx, "S1"); err != nil || gerr != nil || len(n) != 0 {
		t.Errorf("the saved database: %v %v %v", n, err, gerr)
	}
	seedDB.Close()
	write(t, o.Settings, `{"model":"b"}`)
	if _, err := SaveKnownState(o); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Errorf("replaced without being asked: %v", err)
	}
	o.Replace, o.WithDatabase = true, false
	if _, err := SaveKnownState(o); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(o.Known, "settings.json"))
	kept, _ := filepath.Glob(filepath.Join(o.Known, "settings.json.replaced-*"))
	if string(b) != `{"model":"b"}` || len(kept) != 1 {
		t.Errorf("replaced: %s, kept %v", b, kept)
	}
	for _, bad := range []string{`{"model":`, `{"api_key":"` + secretKey + `"}`} {
		write(t, o.Settings, bad)
		if _, err := SaveKnownState(o); err == nil || strings.Contains(err.Error(), secretKey) {
			t.Errorf("%s was saved: %v", bad, err)
		}
	}
}

// A version 12 database is copied, then upgraded at the start.
func TestStartUpgradesVersion12(t *testing.T) {
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	must(t, err)
	must(t, db.Close())
	raw, err := sql.Open("sqlite", path)
	must(t, err)
	for _, q := range []string{`DROP TABLE refusals`, `DROP TABLE settings_changes`, `ALTER TABLE board_decisions DROP COLUMN why`, `ALTER TABLE board_decisions DROP COLUMN evidence`,
		`ALTER TABLE findings DROP COLUMN headline`, `ALTER TABLE tasks DROP COLUMN uses_json`, `ALTER TABLE tasks DROP COLUMN used_json`, `ALTER TABLE session_reports DROP COLUMN uses_json`, `PRAGMA user_version = 12`} {
		_, err := raw.Exec(q)
		must(t, err)
	}
	must(t, raw.Close())
	r, err := PrepareDatabase(path, true, "")
	if err != nil || r.From != 12 || r.To != store.SchemaVersion || r.Copy != fmt.Sprintf("%s.before-v%d", path, store.SchemaVersion) {
		t.Fatalf("%+v %v", r, err)
	}
	if v, _, err := fileVersion(r.Copy); err != nil || v != 12 {
		t.Errorf("the copy is version %d %v", v, err)
	}
	if fs, err := unexpectedFiles(path, ""); err != nil || len(fs) != 0 {
		t.Errorf("the copy counts as unexpected: %+v %v", fs, err)
	}
}
