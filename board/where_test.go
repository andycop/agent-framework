package board

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/tools"
)

func TestWhereNamesTheFolderAsThePersonDoes(t *testing.T) {
	w := whereOf("/c/scrapscrap/explorer/tools", "/c/scrapscrap")
	if w.name != "scrapscrap/explorer/tools" {
		t.Fatalf("name %q", w.name)
	}
	txt := w.text("Find where the engine is selected in explorer/tools/physics.py.")
	for _, want := range []string{"shown to you as '.'", "On the person's machine it is scrapscrap/explorer/tools.",
		"A path in the goal such as explorer/tools/physics.py is ./physics.py here.", "scrapscrap/explorer/tools/, explorer/tools/, tools/"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	// No path in the goal: a made-up example in the folder's terms.
	if txt := w.text("how does it work?"); !strings.Contains(txt, "such as explorer/tools/NAME is ./NAME here") {
		t.Errorf("no-path example:\n%s", txt)
	}
	// Without the allowed folder, or one that does not contain the root:
	// the folder's own name.
	for _, within := range []string{"", "/elsewhere"} {
		if w := whereOf("/c/scrapscrap/explorer/tools", within); w.name != "tools" {
			t.Errorf("within %q: name %q", within, w.name)
		}
	}
	// The root is the allowed folder itself.
	if w := whereOf("/c/scrapscrap", "/c/scrapscrap"); w.name != "scrapscrap" {
		t.Errorf("same folder: name %q", w.name)
	}
	if whereOf("", "").text("g") != "" {
		t.Error("no root, yet a where text")
	}
}

func TestWhereHintForPathsThatRepeatTheFolder(t *testing.T) {
	w := whereOf("/c/scrapscrap/explorer/tools", "/c/scrapscrap")
	for _, c := range []struct{ tool, in, want string }{
		{"list_dir", `{"path":"explorer/tools"}`, "names '.' itself"},
		{"read_file", `{"path":"explorer/tools/physics.py"}`, "Use ./physics.py."},
		{"read_file", `{"path":"./scrapscrap/explorer/tools/physics.py"}`, "Use ./physics.py."},
		{"read_file", `{"path":"/c/scrapscrap/explorer/tools/sub/a.py"}`, "Use ./sub/a.py."},
		{"glob", `{"pattern":"explorer/tools/**/*.py"}`, "Use ./**/*.py."},
		{"glob", `{"pattern":"**/explorer/**"}`, "explorer is a folder above '.'"},
		{"read_file", `{"path":"physics.py"}`, ""},
		{"grep", `{"pattern":"explorer/tools","path":"."}`, ""}, // grep's pattern is text, not a path
	} {
		if got := w.hint(c.tool, json.RawMessage(c.in)); (c.want == "" && got != "") || !strings.Contains(got, c.want) {
			t.Errorf("%s %s: hint %q, want %q", c.tool, c.in, got, c.want)
		}
	}
}

// Every role is told where it is, and a file tool that fails on a path
// repeating the folder's name says so.
func TestEveryRoleIsToldWhereItIs(t *testing.T) {
	e := newEnv(t)
	within := filepath.Join(e.dir, "scrapscrap")
	rootDir := filepath.Join(within, "explorer", "tools")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "physics.py"), []byte("import mujoco\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := tools.NewRoot(rootDir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	e.root, e.dir = root, rootDir

	var mu sync.Mutex
	firsts := map[string]string{}
	var toolResults string
	note := func(role, first string) {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := firsts[role]; !ok {
			firsts[role] = first
		}
	}
	f := &fake{}
	f.planner = func(first string, n int, req llm.CompletionRequest) turn {
		note(RolePlanner, first)
		return plannerPlanThenFinish("find the selection")(first, n, req)
	}
	f.worker = func(first string, n int, req llm.CompletionRequest) turn {
		note(RoleWorker, first)
		switch n {
		case 0:
			return tools_(tc{"list_dir", `{"path":"explorer/tools"}`}, tc{"read_file", `{"path":"explorer/tools/physics.py"}`})
		case 1:
			b, _ := json.Marshal(req.Messages[len(req.Messages)-1])
			mu.Lock()
			toolResults = string(b)
			mu.Unlock()
			return tools_(tc{"complete_task", `{"status":"done","result":"line 1 imports mujoco"}`})
		}
		return text("done")
	}
	f.reviewer = func(first string, n int, _ llm.CompletionRequest) turn {
		note(RoleReviewer, first)
		if n == 0 {
			return tools_(tc{"approve_goal", `{"reason":"supported"}`})
		}
		return text("done")
	}
	res, _ := e.runFast(t, f, "Find where the engine is selected in explorer/tools/physics.py.", e.config(func(c *Config) {
		c.Workers = 1
		c.RootWithin = within
		c.GoalDecider = DeciderReviewer
	}), nil)
	if res.Outcome != OutcomeGoalMet {
		t.Fatalf("result %+v", res)
	}
	for _, role := range []string{RolePlanner, RoleWorker, RoleReviewer} {
		got := firsts[role]
		if !strings.Contains(got, "On the person's machine it is scrapscrap/explorer/tools.") ||
			!strings.Contains(got, "explorer/tools/physics.py is ./physics.py here") {
			t.Errorf("%s was not told where it is:\n%s", role, got)
		}
	}
	for _, want := range []string{"names '.' itself", "Use ./physics.py."} {
		if !strings.Contains(toolResults, want) {
			t.Errorf("tool results lack %q:\n%s", want, toolResults)
		}
	}
}

// The chat narrows the folder only when told to: without scope_folder the
// draft reads the conversation's folder; with it, the draft keeps how the
// person names the narrowed folder. The rule is in the chat's prompt and
// in the tool's description.
func TestChatScopeFolderOnlyWhenNamed(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.dir, "explorer", "tools")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	c := chatFor(t, e, nil, false)
	sess, out := postFromChat(t, e, c, `{"goal":"find where the engine is selected in explorer/tools/physics.py"}`)
	if sess.ID == "" {
		t.Fatalf("post_goal: %s", out)
	}
	cfg, err := ParseConfig(sess.ConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	realDir, _ := filepath.EvalSymlinks(e.dir)
	if (cfg.Root != e.dir && cfg.Root != realDir) || cfg.RootWithin != c.Config.Root {
		t.Fatalf("no scope_folder: root %q within %q (chat root %q)", cfg.Root, cfg.RootWithin, c.Config.Root)
	}
	sess, out = postFromChat(t, e, c, `{"goal":"find the engine selection in physics.py","scope_folder":"explorer/tools"}`)
	if sess.ID == "" {
		t.Fatalf("post_goal with scope_folder: %s", out)
	}
	if cfg, err = ParseConfig(sess.ConfigJSON); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(cfg.Root) != "tools" || cfg.RootWithin != c.Config.Root {
		t.Fatalf("scope_folder: root %q within %q", cfg.Root, cfg.RootWithin)
	}
	b := BriefOf(sess.Goal, cfg)
	if !strings.Contains(b.Where, "On the person's machine it is "+filepath.Base(c.Config.Root)+"/explorer/tools.") {
		t.Fatalf("where: %s", b.Where)
	}
	desc := find(c.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "r"}), "post_goal").InputSchema()
	raw, _ := json.Marshal(desc)
	if !strings.Contains(string(raw), "Never infer it from a file path in the goal") {
		t.Fatalf("scope_folder description: %s", raw)
	}
	if !strings.Contains(ChatSystem(), "Set scope_folder only when the person named a folder to confine the team to") {
		t.Fatal("ChatSystem lacks the scope_folder rule")
	}
}
