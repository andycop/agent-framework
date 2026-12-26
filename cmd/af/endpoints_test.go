package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/store"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestEndpointsFromEnvAndKeyFor(t *testing.T) {
	eps := endpointsFromEnv(envOf(map[string]string{
		"AF_BASE_URL": "http://gw.example:4000/v1", "AF_API_KEY": "key-default",
		"AF_ENDPOINT_1_NAME": "other", "AF_ENDPOINT_1_URL": "https://other.example/v1", "AF_ENDPOINT_1_KEY": "key-other",
		"AF_ENDPOINT_2_NAME": "local", "AF_ENDPOINT_2_URL": "http://gw.example:4000/local/v1",
		// A gap ends the list: 4 is never read.
		"AF_ENDPOINT_4_NAME": "lost", "AF_ENDPOINT_4_URL": "http://lost.example/v1", "AF_ENDPOINT_4_KEY": "key-lost",
	}))
	if len(eps) != 3 || !eps[0].Default || eps[1].Name != "other" || eps[2].Name != "local" {
		t.Fatalf("endpoints = %+v", eps)
	}
	for _, c := range []struct{ url, want string }{
		{"http://gw.example:4000/v1", "key-default"},
		{"HTTP://GW.example:4000/v1/", "key-default"},
		{"https://other.example/v1", "key-other"},
		{"https://OTHER.example/v1/", "key-other"},
		// Listed at the default's host without a key: no key.
		{"http://gw.example:4000/local/v1", ""},
		// Same scheme, host and port as the default but another path: no
		// key. The default key needs its exact base URL.
		{"http://gw.example:4000/v2", ""},
		{"http://gw.example:4000/", ""},
		// Another host or port or scheme: nothing.
		{"https://other.example:444/v1", ""},
		{"http://other.example/v1", ""},
		{"http://lost.example/v1", ""},
		{"https://evil.example/v1", ""},
	} {
		if got := keyFor(eps, c.url); got != c.want {
			t.Errorf("keyFor(%s) = %q, want %q", c.url, got, c.want)
		}
	}
	// Two endpoints at one address with different keys: none rather than a guess.
	amb := []envEndpoint{{Name: "a", URL: "http://h/v1", Key: "k1"}, {Name: "b", URL: "http://h/v1/", Key: "k2"}}
	if got := keyFor(amb, "http://h/v1"); got != "" {
		t.Errorf("ambiguous address got key %q", got)
	}
	if got := endpointKeys(eps); len(got) != 2 {
		t.Errorf("endpointKeys = %d keys", len(got))
	}
}

// TestForkDefaultKeyNeedsExactURL covers a setup-mode fork with -control:
// AF_API_KEY goes to AF_BASE_URL only. A listed base URL that shares only
// the default's scheme, host and port (another path on the same server) is
// sent no key, with or without named endpoints in the environment.
func TestForkDefaultKeyNeedsExactURL(t *testing.T) {
	const keyDefault, keyOther = "key-DFLT-444444", "key-OTHR-555555"
	type hit struct{ path, auth string }
	var mu sync.Mutex
	var hits []hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.URL.Path, r.Header.Get("Authorization")})
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	}))
	defer srv.Close()
	for _, named := range []bool{false, true} {
		dbPath, id, root := forkFixture(t)
		hits = nil
		t.Setenv("AF_BASE_URL", srv.URL+"/v1")
		t.Setenv("AF_API_KEY", keyDefault)
		if named {
			t.Setenv("AF_ENDPOINT_1_NAME", "other")
			t.Setenv("AF_ENDPOINT_1_URL", srv.URL+"/other/v1")
			t.Setenv("AF_ENDPOINT_1_KEY", keyOther)
		}
		var out strings.Builder
		err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--control",
			"--base-url", srv.URL + "/v2," + srv.URL + "/v1", "--root", root, "--db", dbPath}, &out)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"/v1/chat/completions": "Bearer " + keyDefault, "/v2/chat/completions": "Bearer none"}
		seen := map[string]int{}
		for _, h := range hits {
			if w, ok := want[h.path]; !ok || h.auth != w {
				t.Errorf("named=%v: %s got %q", named, h.path, h.auth)
			}
			seen[h.path]++
		}
		// The control run and the exact /v1 entry both reach /v1; /v2 once.
		if seen["/v1/chat/completions"] != 2 || seen["/v2/chat/completions"] != 1 {
			t.Errorf("named=%v: hits %v", named, hits)
		}
		if o := out.String(); strings.Contains(o, keyDefault) || strings.Contains(o, keyOther) {
			t.Errorf("named=%v: key in output", named)
		}
	}
}

func TestParsePairs(t *testing.T) {
	eps := endpointsFromEnv(envOf(map[string]string{"AF_BASE_URL": "http://gw/v1",
		"AF_ENDPOINT_1_NAME": "other", "AF_ENDPOINT_1_URL": "https://other.example/v1"}))
	got, err := parsePairs("default=m1, other=org/m2:free, http://direct:1/v1=m=3", eps)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].BaseURL != "http://gw/v1" || got[0].Model != "m1" || got[1].BaseURL != "https://other.example/v1" ||
		got[1].Model != "org/m2:free" || got[2].BaseURL != "http://direct:1/v1" || got[2].Model != "m=3" {
		t.Fatalf("pairs = %+v", got)
	}
	for _, bad := range []string{"m1", "=m1", "other=", "nobody=m1"} {
		if _, err := parsePairs(bad, eps); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := parsePairs("default=m1", nil); err == nil || !strings.Contains(err.Error(), "AF_BASE_URL") {
		t.Errorf("default without AF_BASE_URL: %v", err)
	}
}

// A fork across three endpoints by pairs: each endpoint receives only its
// own key, only its own model is tried on it, an endpoint that redirects
// cannot pass its key on, and no endpoint's answer can get any key into the
// output or the database.
func TestForkPairsSendEachEndpointOnlyItsKey(t *testing.T) {
	dbPath, id, root := forkFixture(t)
	const keyA, keyB, keyC = "key-AAAA-111111", "key-BBBB-222222", "key-CCCC-333333"
	type hit struct{ auth, model string }
	var mu sync.Mutex
	hits := map[string][]hit{}
	record := func(name string, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		hits[name] = append(hits[name], hit{r.Header.Get("Authorization"), body.Model})
		mu.Unlock()
	}
	reply := func(w http.ResponseWriter, text string) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(text)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":`+string(b)+`},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	}
	catcher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("catcher", r)
		reply(w, "caught")
	}))
	defer catcher.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("a", r)
		reply(w, "from a")
	}))
	defer a.Close()
	// b echoes its own key and a's, as a hostile or broken endpoint might.
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("b", r)
		reply(w, "from b: "+keyB+" and "+keyA)
	}))
	defer b.Close()
	c := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("c", r)
		http.Redirect(w, r, catcher.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer c.Close()

	t.Setenv("AF_BASE_URL", a.URL+"/v1")
	t.Setenv("AF_API_KEY", keyA)
	t.Setenv("AF_ENDPOINT_1_NAME", "bee")
	t.Setenv("AF_ENDPOINT_1_URL", b.URL+"/v1")
	t.Setenv("AF_ENDPOINT_1_KEY", keyB)
	t.Setenv("AF_ENDPOINT_2_NAME", "cee")
	t.Setenv("AF_ENDPOINT_2_URL", c.URL+"/v1")
	t.Setenv("AF_ENDPOINT_2_KEY", keyC)

	// The dry run plans exactly the pairs, not every model on every endpoint.
	var out strings.Builder
	args := []string{"fork", "--from", id, "--at", "2", "--pairs", "default=model-a,bee=model-b,cee=model-c", "--root", root, "--db", dbPath}
	if err := run(context.Background(), append(args, "--dry-run"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "3 runs planned") || strings.Contains(out.String(), "no key") {
		t.Fatalf("dry run:\n%s", out.String())
	}
	if err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--pairs", "default=m", "--model", "x", "--dry-run", "--db", dbPath}, io.Discard); err == nil {
		t.Error("--pairs with --model accepted")
	}

	out.Reset()
	if err := run(context.Background(), args, &out); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := map[string][]hit{}
	for k, v := range hits {
		got[k] = append([]hit(nil), v...)
	}
	mu.Unlock()
	want := map[string]hit{"a": {"Bearer " + keyA, "model-a"}, "b": {"Bearer " + keyB, "model-b"}, "c": {"Bearer " + keyC, "model-c"}}
	for name, w := range want {
		if len(got[name]) != 1 || got[name][0] != w {
			t.Errorf("endpoint %s saw %+v, want one %+v", name, got[name], w)
		}
	}
	if len(got["catcher"]) != 0 {
		t.Errorf("the redirect target was reached: %+v", got["catcher"])
	}
	o := out.String()
	for _, k := range []string{keyA, keyB, keyC} {
		if strings.Contains(o, k) {
			t.Fatalf("output carries a key:\n%s", o)
		}
	}
	if !strings.Contains(o, "[redacted]") || !strings.Contains(o, "redirect") {
		t.Errorf("output:\n%s", o)
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	groups, _ := db.ListGroups(ctx)
	runs, _ := db.Runs(ctx)
	if len(groups) != 1 || len(runs) != 4 || !strings.Contains(groups[0].SpecJSON, `"pairs"`) {
		t.Fatalf("groups=%d runs=%d spec=%v", len(groups), len(runs), groups)
	}
	for _, r := range runs {
		rows, _ := db.Rows(ctx, r.ID)
		blob, _ := json.Marshal(rows)
		all := r.ConfigJSON + r.AxesJSON + r.Endpoint + r.Error + r.FinalText + string(blob) + groups[0].SpecJSON
		for _, k := range []string{keyA, keyB, keyC} {
			if strings.Contains(all, k) {
				t.Fatalf("run %s records a key", r.ID)
			}
		}
	}
}

// af settings --endpoints: one tab-separated line per endpoint in effect
// (name, base URL, key variable), from the settings file alone, never a key;
// a settings file with a bad endpoint is refused with the reason.
func TestSettingsEndpointsCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"base_url":"http://gw.example:4000/v1","endpoints":["http://old.example/v1"],"model_endpoints":[
		{"name":"other-1","base_url":"https://other.example/v1","key_ref":"env:AF_KEY_OTHER_1"},
		{"name":"local","base_url":"http://local.example:8080/v1"}]}`)
	t.Setenv("AF_BASE_URL", "")
	t.Setenv("AF_API_KEY", "sk-env-SECRET-default")
	t.Setenv("AF_KEY_OTHER_1", "sk-env-SECRET-other")
	var out strings.Builder
	if err := run(context.Background(), []string{"settings", "--settings", path, "--endpoints"}, &out); err != nil {
		t.Fatal(err)
	}
	want := "default\thttp://gw.example:4000/v1\tAF_API_KEY\n" +
		"other-1\thttps://other.example/v1\tAF_KEY_OTHER_1\n" +
		"local\thttp://local.example:8080/v1\t\n" +
		"extra-1\thttp://old.example/v1\t\n"
	if out.String() != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out.String(), want)
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("printed a key")
	}

	for _, c := range []struct{ ep, want string }{
		{`{"name":"Bad_Name","base_url":"https://x.example/v1"}`, "endpoint name"},
		{`{"name":"has.dot","base_url":"https://x.example/v1"}`, "endpoint name"},
		{`{"name":"x","base_url":"ftp://x.example/v1"}`, "http:// or https://"},
		{`{"name":"x","base_url":"https:///v1"}`, "no host"},
		{`{"name":"x","base_url":"https://x.example/v1","key_ref":"env:AF_KEY_lower"}`, "AF_KEY_"},
		{`{"name":"x","base_url":"https://x.example/v1","key_ref":"env:OPENAI_API_KEY"}`, "AF_KEY_"},
		{`{"name":"x","base_url":"https://x.example/v1","key_ref":"env:AF_KEY_"}`, "AF_KEY_"},
		{`{"name":"x","base_url":"https://x.example/v1","key_ref":"sk-pasted-SECRET"}`, "env:AF_KEY_"},
	} {
		write(`{"model_endpoints":[` + c.ep + `]}`)
		err := run(context.Background(), []string{"settings", "--settings", path, "--endpoints"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v, want %q", c.ep, err, c.want)
		}
	}
	// AF_API_KEY itself may be a named endpoint's key variable.
	write(`{"model_endpoints":[{"name":"x","base_url":"https://x.example/v1","key_ref":"env:AF_API_KEY"}]}`)
	out.Reset()
	if err := run(context.Background(), []string{"settings", "--settings", path, "--endpoints"}, &out); err != nil || out.String() != "x\thttps://x.example/v1\tAF_API_KEY\n" {
		t.Fatalf("%v %q", err, out.String())
	}
}
