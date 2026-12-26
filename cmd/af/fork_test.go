package main

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// replies is a non-streaming fake provider playing back one message per call.
type replies struct {
	mu   sync.Mutex
	msgs []llm.Message
}

func (r *replies) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, errors.New("not used")) }
}

func (r *replies) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.msgs) == 0 {
		return llm.Message{}, "", llm.Usage{}, errors.New("script exhausted")
	}
	m := r.msgs[0]
	r.msgs = r.msgs[1:]
	stop := "end_turn"
	if len(m.ToolUses()) > 0 {
		stop = "tool_use"
	}
	return m, stop, llm.Usage{InputTokens: 100, OutputTokens: 5}, nil
}

// forkFixture records a non-streaming two-call parent run (list_dir, then
// the answer) in a new database and returns the database path and run id.
func forkFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.log"), []byte("ERROR x\n"), 0o644)
	dbPath := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := tools.NewRoot(root, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	prov := &replies{msgs: []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "c1", Name: "list_dir", Input: []byte(`{}`)}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("One error.")}},
	}}
	res, err := adapter.Run(context.Background(), adapter.Config{Provider: prov, Model: "m0", Store: db, Tools: r.Tools(),
		Task: "Count errors", MaxTurns: 5, NonStreaming: true, Extra: map[string]any{"root": r.Dir()}})
	if err != nil || res.Reason != "completed" {
		t.Fatalf("parent: %s %v %v", res.Reason, err, res.Err)
	}
	return dbPath, res.RunID, root
}

func TestForkDryRunAndRefusals(t *testing.T) {
	dbPath, id, _ := forkFixture(t)
	t.Setenv("AF_BASE_URL", "http://gw.example:4000/v1")
	t.Setenv("AF_API_KEY", "k")
	var out strings.Builder
	err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--model", "a,b", "--repeats", "2", "--control",
		"--base-url", "http://gw.example:4000/v1,http://other:1/v1", "--dry-run", "--db", dbPath}, &out)
	if err != nil {
		t.Fatal(err)
	}
	o := out.String()
	if !strings.Contains(o, "10 runs planned, mode step, sequential") || !strings.Contains(o, "#10") ||
		!strings.Contains(o, "control=yes") || !strings.Contains(o, "repeat=2") || !strings.Contains(o, "dry run: nothing was called") {
		t.Fatalf("output:\n%s", o)
	}
	if n := strings.Count(o, "(no key: no endpoint in the environment with a key has this address)"); n != 4 {
		t.Fatalf("%d runs marked keyless, want 4:\n%s", n, o)
	}
	db, _ := store.Open(dbPath)
	groups, _ := db.ListGroups(context.Background())
	runs, _ := db.Runs(context.Background())
	db.Close()
	if len(groups) != 0 || len(runs) != 1 {
		t.Fatalf("dry run wrote: %d groups, %d runs", len(groups), len(runs))
	}

	for args, want := range map[string]string{
		"--repeats 13":           "13 planned, --max-runs is 12",
		"--mode forward":         "needs --root",
		"--temperature hot":      "--temperature",
		"--target-tokens -5":     "--target-tokens",
		"--at 3":                 "cannot fork run",
		"--model a --max-runs 0": "--max-runs",
		"--policy nope":          "unknown policy",
	} {
		a := append([]string{"fork", "--from", id, "--at", "2", "--dry-run", "--db", dbPath}, strings.Fields(args)...)
		if err := run(context.Background(), a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	out.Reset()
	if err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--policy", "summarise,curate",
		"--summarise-max-tokens", "99", "--curate-max-rows", "5", "--aux-model", "small", "--dry-run", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "policy=summarise(max_tokens=99)") || !strings.Contains(out.String(), "policy=curate(max_rows=5)") {
		t.Fatalf("option flags not applied:\n%s", out.String())
	}
	if err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--curate-aim-percent", "200", "--dry-run", "--db", dbPath}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "at most 100") {
		t.Fatalf("bad option: %v", err)
	}
	if err := run(context.Background(), []string{"fork", "--from", "nope", "--at", "2", "--db", dbPath}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), `no run "nope"`) {
		t.Fatalf("unknown run: %v", err)
	}
}

func TestForkSendsKeyOnlyToItsEndpoint(t *testing.T) {
	dbPath, id, root := forkFixture(t)
	var mu sync.Mutex
	hits := map[string][]string{}
	server := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[name] = append(hits[name], r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"reply from `+name+`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":321,"completion_tokens":4}}`)
		}))
	}
	a, b := server("a"), server("b")
	defer a.Close()
	defer b.Close()
	const key = "sekrit-key-123"
	t.Setenv("AF_BASE_URL", a.URL+"/v1")
	t.Setenv("AF_API_KEY", key)

	var out strings.Builder
	err := run(context.Background(), []string{"fork", "--from", id, "--at", "2", "--base-url", a.URL + "/v1," + b.URL + "/v1",
		"--root", root, "--label", "endpoints", "--db", dbPath}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits["a"]) != 1 || hits["a"][0] != "Bearer "+key || len(hits["b"]) != 1 || hits["b"][0] != "Bearer none" {
		t.Fatalf("authorization headers: %v", hits)
	}
	o := out.String()
	if strings.Contains(o, key) || !strings.Contains(o, "group: g") || strings.Count(o, "reason=step_complete") != 2 ||
		!strings.Contains(o, "next: text: reply from b") {
		t.Fatalf("output:\n%s", o)
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	groups, _ := db.ListGroups(ctx)
	runs, _ := db.Runs(ctx)
	if len(groups) != 1 || len(runs) != 3 {
		t.Fatalf("groups=%d runs=%d", len(groups), len(runs))
	}
	if strings.Contains(groups[0].SpecJSON, key) {
		t.Fatal("key in spec_json")
	}
	for _, r := range runs {
		if strings.Contains(r.ConfigJSON, key) || strings.Contains(r.AxesJSON, key) || strings.Contains(r.Endpoint, key) {
			t.Fatalf("key recorded in run %s", r.ID)
		}
		if r.ParentRunID == id && (r.GroupID != groups[0].ID || r.Mode != "step" || r.ForkStep != 2 || !strings.HasPrefix(r.Endpoint, "127.0.0.1:")) {
			t.Fatalf("fork run = %+v", r)
		}
	}
	db.Close()

	out.Reset()
	if err := run(ctx, []string{"groups", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), groups[0].ID) || !strings.Contains(out.String(), "endpoints") || !strings.Contains(out.String(), id) {
		t.Fatalf("groups:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"group", groups[0].ID, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	g := out.String()
	for _, want := range []string{"BASE_URL", a.URL + "/v1", b.URL + "/v1", "forked from " + id + " at call 2",
		"parent's action: text: One error.", "same for every run:", "model=m0", "321", "text: reply from a"} {
		if !strings.Contains(g, want) {
			t.Fatalf("group output lacks %q:\n%s", want, g)
		}
	}
	if err := run(ctx, []string{"group", "nope", "--db", dbPath}, io.Discard); err == nil || !strings.Contains(err.Error(), `no group "nope"`) {
		t.Fatalf("unknown group: %v", err)
	}

	var forkID string
	for _, r := range runs {
		if r.ParentRunID == id {
			forkID = r.ID
		}
	}
	out.Reset()
	if err := run(ctx, []string{"show", forkID, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "forked from "+id+" at call 2, mode step, group "+groups[0].ID) ||
		!strings.Contains(s, "EST_OVERHEAD") || !strings.Contains(s, "CALIB") {
		t.Fatalf("show:\n%s", s)
	}

	// Replaying a fork covers its steps up to its last call (call 2), not
	// just as many steps as it has calls.
	out.Reset()
	if err := run(ctx, []string{"replay", forkID, "--policy", "none", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "total over 2 steps") {
		t.Fatalf("replay of a fork:\n%s", out.String())
	}
}

func TestSameEndpoint(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"http://gw:4000/v1", "http://gw:4000/other", true},
		{"http://GW:4000/v1", "http://gw:4000/v1", true},
		{"http://gw:4000/v1", "https://gw:4000/v1", false},
		{"http://gw:4000/v1", "http://gw:4001/v1", false},
		{"http://evil/v1", "", false},
		{"", "", false},
	} {
		if got := sameEndpoint(tc.a, tc.b); got != tc.want {
			t.Errorf("sameEndpoint(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}
