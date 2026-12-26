package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/store"
)

// chatServer is an OpenAI-format, non-streaming fake. Requests for auxModel
// get a summary; others get toolTurns tool calls (toolCall(n), or list_dir
// when nil) and then an answer. It keeps
// the model named in every request.
func chatServer(t *testing.T, auxModel string, toolTurns int, toolCall func(n int) (name, args string)) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var models []string
	main := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		models = append(models, body.Model)
		n := main
		if body.Model != auxModel {
			main++
		}
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		switch {
		case body.Model == auxModel:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"SUMMARY of the listing"},"finish_reason":"stop"}]}`)
		case n < toolTurns:
			name, args := "list_dir", "{}"
			if toolCall != nil {
				name, args = toolCall(n)
			}
			quoted, _ := json.Marshal(args)
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c`+string(rune('1'+n))+
				`","type":"function","function":{"name":"`+name+`","arguments":`+string(quoted)+`}}]},"finish_reason":"tool_calls"}]}`)
		default:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &models
}

func TestRunPolicyOptionsTargetAndAuxModel(t *testing.T) {
	srv, models := chatServer(t, "small", 2, nil)
	root := t.TempDir()
	for i := range 30 {
		os.WriteFile(filepath.Join(root, strings.Repeat("f", 20)+string(rune('a'+i%26))+".log"), []byte("x"), 0o644)
	}
	dbPath := filepath.Join(t.TempDir(), "af.db")
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	t.Setenv("AF_MODEL", "big")
	err := run(context.Background(), []string{"run", "--task", "list it", "--root", root, "--db", dbPath, "--non-streaming",
		"--policy", "summarise", "--summarise-min-tokens", "1", "--target-tokens", "1", "--aux-model", "small"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := store.Open(dbPath)
	defer db.Close()
	ctx := context.Background()
	runs, _ := db.Runs(ctx)
	r := runs[0]
	if r.Policy != "summarise(min_tokens=1)" {
		t.Fatalf("policy = %q", r.Policy)
	}
	for _, want := range []string{`"aux_model":"small"`, `"target_tokens":1`, `"policy_name":"summarise"`, `"SummariseMinTokens":1`} {
		if !strings.Contains(r.ConfigJSON, want) {
			t.Fatalf("config lacks %s: %s", want, r.ConfigJSON)
		}
	}
	aux, _, _ := db.RunAuxCalls(ctx, r.ID, 0)
	if len(aux) == 0 {
		t.Fatalf("no aux calls; models requested: %v", *models)
	}
	for _, a := range aux {
		if a.Model != "small" || a.Error != "" {
			t.Fatalf("aux call = %+v", a)
		}
	}
	small := 0
	for _, m := range *models {
		if m == "small" {
			small++
		}
	}
	if small != len(aux) {
		t.Fatalf("%d requests named the aux model, %d aux calls recorded", small, len(aux))
	}

	// --target is a deprecated alias of --target-tokens.
	if err := run(ctx, []string{"run", "--task", "t", "--root", root, "--db", dbPath, "--non-streaming", "--target", "7"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	runs, _ = db.Runs(ctx)
	if !strings.Contains(runs[0].ConfigJSON, `"target_tokens":7`) {
		t.Fatalf("alias not applied: %s", runs[0].ConfigJSON)
	}
	for args, want := range map[string]string{
		"--summarise-max-calls -1": "--summarise-max-calls must be at least 0",
		"--curate-aim-percent 101": "at most 100",
		"--target-tokens -3":       "--target-tokens must be at least 0",
	} {
		a := append([]string{"run", "--task", "t", "--root", root, "--db", dbPath}, strings.Fields(args)...)
		if err := run(ctx, a, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestReplayBudgetNotesAndForkSteps(t *testing.T) {
	dbPath, id, _ := forkFixture(t)
	ctx := context.Background()
	var out strings.Builder
	if err := run(ctx, []string{"replay", id, "--policy", "summarise", "--target-tokens", "1", "--summarise-min-tokens", "1", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	db, _ := store.Open(dbPath)
	calls, _ := db.Calls(ctx, id)
	db.Close()
	for _, want := range []string{"through summarise(min_tokens=1)", "needs a model and a replay has none",
		"budget: target 1, context window 0, overhead " + itoa(calls[0].EstOverheadTokens), "notes:", "  step 2: "} {
		if !strings.Contains(o, want) {
			t.Fatalf("replay output lacks %q:\n%s", want, o)
		}
	}
	if calls[0].EstOverheadTokens == 0 {
		t.Fatal("fixture recorded no overhead")
	}
	// Without flags the recorded run's target is used, and a policy that
	// needs no model gets no note.
	out.Reset()
	if err := run(ctx, []string{"replay", id, "--policy", "none", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "needs a model") || !strings.Contains(out.String(), "budget: target 0,") {
		t.Fatalf("replay none:\n%s", out.String())
	}
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

// An unvaried summarise fork would start with a cold cache. Capped at one
// summary call per request, the parent summarised one more turn at each call
// and reused the earlier summaries; cold, the fork could summarise only one
// of the two turns at call 4. Primed from the parent's recorded decisions,
// the control reproduces the parent's view with no summary call at all,
// while a varied policy starts cold and its view differs.
func TestForkControlIsPrimedToTheParentsView(t *testing.T) {
	// Three reads of different files, so each turn gets its own summary.
	srv, models := chatServer(t, "small", 3, func(n int) (string, string) { return "read_file", fmt.Sprintf(`{"path":"f%d.txt"}`, n) })
	root := t.TempDir()
	for i := range 3 {
		os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d.txt", i)), []byte(strings.Repeat(fmt.Sprintf("line %d of the file\n", i), 60)), 0o644)
	}
	dbPath := filepath.Join(t.TempDir(), "af.db")
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	t.Setenv("AF_MODEL", "big")
	ctx := context.Background()
	if err := run(ctx, []string{"run", "--task", "list it", "--root", root, "--db", dbPath, "--non-streaming", "--policy", "summarise",
		"--summarise-min-tokens", "1", "--summarise-max-calls", "1", "--target-tokens", "1", "--aux-model", "small"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, _ := store.Open(dbPath)
	defer db.Close()
	runs, _ := db.Runs(ctx)
	parentID := runs[0].ID
	auxBefore := strings.Count(strings.Join(*models, " "), "small")
	var out strings.Builder
	if err := run(ctx, []string{"fork", "--from", parentID, "--at", "4", "--control", "--policy", "none", "--db", dbPath}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	o := out.String()
	if strings.Contains(o, "WARNING") || !strings.Contains(o, "control=yes  reason=step_complete  prime=primed  view=same") ||
		!strings.Contains(o, "control=no  reason=step_complete  prime=cold-policy  view=differs") {
		t.Fatalf("af fork output:\n%s", o)
	}
	if n := strings.Count(strings.Join(*models, " "), "small"); n != auxBefore {
		t.Fatalf("the primed fork made %d summary calls", n-auxBefore)
	}
	runs, _ = db.Runs(ctx)
	for _, r := range runs {
		if r.ParentRunID == "" {
			continue
		}
		control := strings.Contains(r.AxesJSON, `"control":true`)
		if got := strings.Contains(r.ConfigJSON, `"policy_prime":"primed, used"`); got != control {
			t.Fatalf("control %v: config %s", control, r.ConfigJSON)
		}
	}
}

func TestControlWarning(t *testing.T) {
	no, yes := false, true
	for _, tc := range []struct {
		v    *fork.ViewCheck
		want string
	}{
		{nil, ""},
		{&fork.ViewCheck{Same: &yes}, ""},
		{&fork.ViewCheck{Same: &no, Difference: "row r2 differs"}, "WARNING: control run c1 did not see the parent's view at the fork step, " +
			"so the fork point itself was not reproduced and differences between these runs cannot be put down to the axes alone (row r2 differs)\n"},
		{&fork.ViewCheck{Difference: "the parent recorded no call 9"}, "note: could not check whether control run c1 saw the parent's view (the parent recorded no call 9)\n"},
	} {
		var out strings.Builder
		controlWarning(&out, "c1", tc.v)
		if out.String() != tc.want {
			t.Errorf("%+v: %q", tc.v, out.String())
		}
	}
	var out strings.Builder
	gv := fork.GroupView{Group: store.Group{ID: "g1"}, AxisKeys: []string{fork.AxisControl}, Varied: []string{fork.AxisControl},
		Runs: []fork.RunView{
			{Run: store.RunSummary{ID: "a"}, Axes: map[string]any{fork.AxisControl: false}, View: &fork.ViewCheck{Same: &no, Difference: "d1"}},
			{Run: store.RunSummary{ID: "c"}, Axes: map[string]any{fork.AxisControl: true}, View: &fork.ViewCheck{Same: &no, Difference: "d2"}},
		}}
	if err := printGroup(&out, gv); err != nil {
		t.Fatal(err)
	}
	if g := out.String(); !strings.Contains(g, "VIEW") || !strings.Contains(g, "view differences:\n  a: d1\n  c: d2") ||
		!strings.Contains(g, "WARNING: control run c ") || strings.Contains(g, "control run a ") {
		t.Fatalf("printGroup:\n%s", g)
	}
}
