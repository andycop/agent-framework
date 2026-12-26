package serve

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/policy"
)

// The scripted policy is a proof of concept for the CLI only: it runs
// operator-supplied code, so the page must never be able to start one.
// These tests pin that the launcher cannot produce --allow-script or
// --policy-script, and that "script" is never offered or accepted.

// scriptFlag reports whether an argument would set either script flag.
func scriptFlag(arg string) bool {
	name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return strings.HasPrefix(arg, "-") && (name == "allow-script" || name == "policy-script")
}

func TestScriptPolicyNotOffered(t *testing.T) {
	for _, n := range policy.Names() {
		if n == policy.ScriptName {
			t.Fatalf("policy.Names() offers %q; the launcher would accept it", n)
		}
	}
	_, h, _ := newWriteServer(t)
	var opts struct {
		Policies      []string `json:"policies"`
		PolicyOptions []struct {
			Policy string `json:"policy"`
			Flag   string `json:"flag"`
			Key    string `json:"key"`
		} `json:"policy_options"`
	}
	getJSON(t, h, "/api/launch/options", &opts)
	if len(opts.Policies) == 0 {
		t.Fatal("no policies offered")
	}
	for _, p := range opts.Policies {
		if strings.Contains(strings.ToLower(p), "script") {
			t.Errorf("launch options offer policy %q", p)
		}
	}
	for _, o := range opts.PolicyOptions {
		if strings.Contains(strings.ToLower(o.Policy+o.Flag+o.Key), "script") {
			t.Errorf("launch options offer a script option %+v", o)
		}
	}
	body := do(h, http.MethodGet, "/api/launch/options", testHost).Body.String()
	if strings.Contains(strings.ToLower(body), "script") {
		t.Errorf("launch options mention script: %s", body)
	}
}

func TestLauncherCannotStartScript(t *testing.T) {
	root := t.TempDir()
	// The script policy itself is refused by name, in either launcher.
	if _, err := runArgs(runRequest{Root: root, Task: "t", Policy: policy.ScriptName}, "x.db"); err == nil {
		t.Error("runArgs accepted the script policy")
	}
	if _, err := forkArgs(forkRequest{From: "run1", At: 1, Policies: []string{"none", policy.ScriptName}}, "x.db"); err == nil {
		t.Error("forkArgs accepted the script policy")
	}

	// No value in any field becomes a flag of its own: every argument is
	// one "-flag=value" with a fixed flag name.
	hostile := []string{"-allow-script", "--allow-script", "x -allow-script", "--policy-script=/tmp/p.star", "x\n--allow-script",
		"none --allow-script", "a,--allow-script"}
	turns := 3
	for _, v := range hostile {
		tl := []string{v}
		runs := []runRequest{
			{Root: root, Task: v},
			{Root: root, Task: "t", Policy: v},
			{Root: root, Task: "t", Model: v},
			{Root: root, Task: "t", MaxDuration: v, MaxTurns: &turns},
			{Root: root, Task: "t", Tools: &tl},
			{Root: root, Task: "t", advancedRequest: advancedRequest{AuxModel: v}},
		}
		for _, q := range runs {
			args, _ := runArgs(q, "x.db")
			for _, a := range args {
				if scriptFlag(a) {
					t.Errorf("runArgs(%+v) produced %q", q, a)
				}
			}
		}
		forks := []forkRequest{
			{From: v, At: 1},
			{From: "run1", At: 1, Policies: []string{v}},
			{From: "run1", At: 1, Models: []string{v}},
			{From: "run1", At: 1, BaseURLs: []string{v}},
			{From: "run1", At: 1, Label: v},
			{From: "run1", At: 1, MaxDuration: v},
			{From: "run1", At: 1, Root: v},
			{From: "run1", At: 1, advancedRequest: advancedRequest{AuxModel: v}},
		}
		for _, q := range forks {
			args, _ := forkArgs(q, "x.db")
			for _, a := range args {
				if scriptFlag(a) {
					t.Errorf("forkArgs(%+v) produced %q", q, a)
				}
			}
		}
	}

	// The request bodies have no field for either flag: unknown fields are
	// refused, so a page (or anyone holding the token) cannot add one.
	_, h, _ := newWriteServer(t)
	configure(t, h)
	for _, path := range []string{"/api/launch/run", "/api/launch/fork"} {
		for _, field := range []string{"allow_script", "policy_script", "script"} {
			body := map[string]any{"root": root, "task": "t", field: true}
			if strings.HasSuffix(path, "fork") {
				body = map[string]any{"from": "run1", "at": 1, field: true}
			}
			rec := writeReq(t, h, http.MethodPost, path, body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `unknown field \"`+field+`\"`) {
				t.Errorf("%s with %q = %d %s, want it refused as an unknown field", path, field, rec.Code, rec.Body.String())
			}
		}
	}
}

// TestNoScriptFlagInSource walks serve's own code and page: the flag names
// appear nowhere, so no code path can emit them.
func TestNoScriptFlagInSource(t *testing.T) {
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "jstest" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, "_test.go") || !(strings.HasSuffix(p, ".go") || strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".html") || strings.HasSuffix(p, ".txt")) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, bad := range []string{"allow-script", "policy-script", "allow_script", "policy_script", "AllowScript", "ScriptSource"} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s mentions %q", p, bad)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
