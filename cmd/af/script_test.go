package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/store"
)

// maskOld masks every tool result before the latest turn and says which
// target it saw, so a test can tell the budget reached the script.
const maskOld = `
def decide(req):
    out = []
    for r in req.rows:
        if r.kind == "tool_result" and r.step < req.last_step:
            out.append({"row": r.id, "state": "masked", "reason": "old, target %d" % req.budget.target})
    return out
`

const keepAll = `
def decide(req):
    return None
`

func writeScript(t *testing.T, name, src string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestScriptPolicyRunForkReplay(t *testing.T) {
	ctx := context.Background()
	srv, _ := chatServer(t, "", 3, nil)
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.log"), []byte(strings.Repeat("ERROR x\n", 50)), 0o644)
	dbPath := filepath.Join(t.TempDir(), "af.db")
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	t.Setenv("AF_MODEL", "big")
	script := writeScript(t, "mask.star", maskOld)
	base := []string{"run", "--task", "list it", "--root", root, "--db", dbPath, "--non-streaming", "--target-tokens", "7"}

	// Refusals: no consent, no script, a script for another policy. None
	// of them creates the database.
	for args, want := range map[string]string{
		"--policy script --policy-script " + script: "--allow-script",
		"--policy script --allow-script":            "--policy script needs --policy-script FILE",
		"--policy none --policy-script " + script:   "--policy-script is for --policy script",
	} {
		err := run(ctx, append(append([]string{}, base...), strings.Fields(args)...), io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", args, err, want)
		}
		if _, err := os.Stat(dbPath); err == nil {
			t.Fatalf("%s: the refused run created the database", args)
		}
	}

	var out strings.Builder
	if err := run(ctx, append(base, "--policy", "script", "--policy-script", script, "--allow-script"), &out); err != nil {
		t.Fatal(err)
	}
	runID := field(out.String(), "run:")
	db, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := db.GetRun(ctx, runID)
	var conf struct {
		PolicyName    string         `json:"policy_name"`
		PolicyOptions map[string]any `json:"policy_options"`
		SHA           string         `json:"policy_script_sha256"`
	}
	json.Unmarshal([]byte(parent.ConfigJSON), &conf)
	if conf.PolicyName != "script" || conf.PolicyOptions["ScriptSource"] != maskOld || conf.SHA != sum(maskOld) ||
		parent.Policy != "script(sha256="+sum(maskOld)[:12]+")" {
		t.Fatalf("parent: policy %q, config %+v", parent.Policy, conf)
	}
	if strings.Contains(parent.ConfigJSON, "AllowScript") || strings.Contains(parent.ConfigJSON, "allow") {
		t.Fatalf("consent was recorded: %s", parent.ConfigJSON)
	}
	ds, _ := db.Decisions(ctx, runID, 3)
	if len(ds) == 0 || ds[0].Reason != "old, target 7" {
		t.Fatalf("decisions at call 3: %+v", ds)
	}
	db.Close()

	// A fork rebuilds the script from the record, but needs consent again;
	// refused, it creates nothing.
	err = run(ctx, []string{"fork", "--from", runID, "--at", "3", "--control", "--db", dbPath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--allow-script") {
		t.Fatalf("fork without consent: %v", err)
	}
	db, _ = store.OpenReadOnly(dbPath)
	if gs, _ := db.ListGroups(ctx); len(gs) != 0 {
		t.Fatalf("a refused fork made a group: %+v", gs)
	}
	db.Close()
	other := writeScript(t, "keep.star", keepAll)
	out.Reset()
	if err := run(ctx, []string{"fork", "--from", runID, "--at", "3", "--control", "--policy", "none,script",
		"--policy-script", other, "--allow-script", "--db", dbPath}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "control=yes  reason=step_complete  prime=stateless  view=same") {
		t.Fatalf("fork:\n%s", out.String())
	}
	db, _ = store.OpenReadOnly(dbPath)
	defer db.Close()
	gs, _ := db.ListGroups(ctx)
	sums, _ := db.GroupRuns(ctx, gs[0].ID, 0)
	got := map[string]string{} // policy label -> recorded sha
	for _, rs := range sums {
		r, _ := db.GetRun(ctx, rs.ID)
		var c struct {
			SHA  string         `json:"policy_script_sha256"`
			Opts map[string]any `json:"policy_options"`
		}
		json.Unmarshal([]byte(r.ConfigJSON), &c)
		if c.SHA != "" && (c.Opts["ScriptSource"] == nil || sum(c.Opts["ScriptSource"].(string)) != c.SHA) {
			t.Fatalf("run %s records sha %s for another source", r.ID, c.SHA)
		}
		if strings.Contains(r.ConfigJSON, "AllowScript") {
			t.Fatalf("consent was recorded: %s", r.ConfigJSON)
		}
		got[r.Policy] = c.SHA
	}
	if len(got) != 3 || got["script(sha256="+sum(maskOld)[:12]+")"] != sum(maskOld) ||
		got["script(sha256="+sum(keepAll)[:12]+")"] != sum(keepAll) || got["none"] != "" {
		t.Fatalf("fork runs: %v", got)
	}

	// A fork's --policy-script with no script run in the plan is refused.
	err = run(ctx, []string{"fork", "--from", runID, "--at", "3", "--policy", "none", "--policy-script", other, "--dry-run",
		"--db", dbPath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no run here uses it") {
		t.Fatalf("stray --policy-script: %v", err)
	}

	// Replay reuses the recorded script, needs consent, and passes the
	// budget given with --target.
	err = run(ctx, []string{"replay", runID, "--policy", "script", "--db", dbPath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--allow-script") {
		t.Fatalf("replay without consent: %v", err)
	}
	out.Reset()
	if err := run(ctx, []string{"replay", runID, "--policy", "script", "--allow-script", "--target", "9", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if o := out.String(); !strings.Contains(o, "script(sha256="+sum(maskOld)[:12]+")") || !strings.Contains(o, "old, target 9") {
		t.Fatalf("replay:\n%s", o)
	}
}

// field returns the value after a "name" prefix in the output, trimmed.
func field(out, name string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, name); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
