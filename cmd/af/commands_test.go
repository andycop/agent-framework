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

func TestRegistryHasEveryCommand(t *testing.T) {
	var out strings.Builder
	if err := run(context.Background(), []string{"help"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"run", "runs", "show", "replay", "serve", "fork", "groups", "group"} {
		c, ok := commands[name]
		if !ok || c.fn == nil || c.help == "" {
			t.Errorf("command %q not registered with help", name)
		}
		if !strings.Contains(out.String(), "  "+name+" ") {
			t.Errorf("usage does not list %q:\n%s", name, out.String())
		}
	}
	if err := run(context.Background(), []string{"nope"}, io.Discard); err == nil || !strings.Contains(err.Error(), `unknown command "nope"`) {
		t.Fatalf("unknown command: %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registering a name twice did not panic")
		}
	}()
	register("run", cmdRun, "again")
}

func TestRunToolsAndTemperature(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"all done"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.log"), []byte("x\n"), 0o644)
	dbPath := filepath.Join(t.TempDir(), "af.db")
	t.Setenv("AF_BASE_URL", strings.Replace(srv.URL, "http://", "http://user:secret@", 1)+"/v1?key=hidden")
	t.Setenv("AF_MODEL", "m")
	t.Setenv("AF_API_KEY", "")

	var out strings.Builder
	err := run(context.Background(), []string{"run", "--task", "t", "--root", root, "--db", dbPath, "--non-streaming",
		"--tools", "grep, list_dir", "--temperature", "0.25"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "all done") || !strings.Contains(out.String(), "reason:   completed") {
		t.Fatalf("output = %s", out.String())
	}
	if len(bodies) != 1 {
		t.Fatalf("%d requests", len(bodies))
	}
	var names []string
	for _, tl := range bodies[0]["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "grep,list_dir" {
		t.Fatalf("tools sent = %v", names)
	}
	if bodies[0]["temperature"] != 0.25 {
		t.Fatalf("temperature sent = %v", bodies[0]["temperature"])
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runs, _ := db.Runs(context.Background())
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	r := runs[0]
	host := strings.TrimPrefix(srv.URL, "http://")
	if r.Endpoint != host || r.Mode != store.ModeForward {
		t.Fatalf("endpoint=%q mode=%q", r.Endpoint, r.Mode)
	}
	if strings.Contains(r.ConfigJSON, "secret") || strings.Contains(r.ConfigJSON, "hidden") ||
		!strings.Contains(r.ConfigJSON, `"tools":["grep","list_dir"]`) || !strings.Contains(r.ConfigJSON, `"temperature":0.25`) {
		t.Fatalf("config = %s", r.ConfigJSON)
	}

	// Without --tools the default set is offered and no temperature is sent.
	bodies = nil
	if err := run(context.Background(), []string{"run", "--task", "t", "--root", root, "--db", dbPath, "--non-streaming"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[0]["temperature"]; ok || len(bodies[0]["tools"].([]any)) < 3 {
		t.Fatalf("defaults: %v", bodies[0])
	}
}

func TestRunRejectsBadToolsAndTemperature(t *testing.T) {
	t.Setenv("AF_BASE_URL", "http://127.0.0.1:1/v1")
	t.Setenv("AF_MODEL", "m")
	db := filepath.Join(t.TempDir(), "af.db")
	for args, want := range map[string]string{
		"--tools nope":       `unknown tool "nope"`,
		"--tools grep,grep":  "named twice",
		"--temperature -1":   "at least 0",
		"--temperature warm": "at least 0",
		"--temperature NaN":  "at least 0",
	} {
		a := append([]string{"run", "--task", "t", "--root", t.TempDir(), "--db", db}, strings.Fields(args)...)
		if err := run(context.Background(), a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("a rejected run created the database")
	}
}

func TestRedactURLAndSplitList(t *testing.T) {
	for in, want := range map[string]string{
		"http://u:p@h:1/v1?key=x#f":   "http://h:1/v1",
		"http://gateway.example:4000": "http://gateway.example:4000",
		"http://%zz":                  "",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := strings.Join(splitList(" a, ,b,"), "|"); got != "a|b" {
		t.Errorf("splitList = %q", got)
	}
	if splitList("") != nil {
		t.Error("empty list not nil")
	}
}
