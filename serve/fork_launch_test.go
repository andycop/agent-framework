package serve

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestForkArgs(t *testing.T) {
	root := t.TempDir()
	args, err := forkArgs(forkRequest{
		From: "run1", At: 3, Policies: []string{"none", " mask "}, Models: []string{"a", "b"}, BaseURLs: []string{"http://h:1/v1"},
		Temperatures: []float64{0, 0.7}, TargetTokens: []int{0, 4000}, ContextWindows: []int{8000}, Mode: "forward", Repeats: 3,
		Control: true, Label: " sweep ", Root: root, Parallel: 2, MaxRuns: 50, DryRun: true, MaxTurns: 9, MaxDuration: "2m",
		advancedRequest: advancedRequest{AuxModel: "small", SummariseMinTokens: 50, CurateMaxRows: 40},
	}, "data/af.db")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-db=data/af.db", "-from=run1", "-at=3", "-mode=forward", "-repeats=3", "-parallel=2", "-max-runs=50",
		"-policy=none,mask", "-model=a,b", "-base-url=http://h:1/v1", "-temperature=0,0.7", "-target-tokens=0,4000",
		"-context-window=8000", "-control", "-label=sweep", "-root=" + root, "-max-turns=9", "-max-duration=2m0s",
		"-aux-model=small", "-summarise-min-tokens=50", "-curate-max-rows=40", "-dry-run"}
	if !slices.Equal(args, want) {
		t.Fatalf("args =\n%q\nwant\n%q", args, want)
	}
	// Defaults: af fork's own (step mode, one repeat, one at a time, 12 runs
	// at most) and every axis the parent's.
	args, err = forkArgs(forkRequest{From: "run1", At: 1}, "x.db")
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"-db=x.db", "-from=run1", "-at=1", "-mode=step", "-repeats=1", "-parallel=1", "-max-runs=12"}
	if !slices.Equal(args, want) {
		t.Fatalf("default args = %q", args)
	}

	for name, q := range map[string]forkRequest{
		"no run":            {At: 1},
		"flag as run":       {From: "-db=/etc/x", At: 1},
		"no call":           {From: "r"},
		"bad mode":          {From: "r", At: 1, Mode: "both"},
		"unknown policy":    {From: "r", At: 1, Policies: []string{"best"}},
		"policy twice":      {From: "r", At: 1, Policies: []string{"none", "none"}},
		"comma in model":    {From: "r", At: 1, Models: []string{"a,b"}},
		"blank model":       {From: "r", At: 1, Models: []string{" "}},
		"bad base url":      {From: "r", At: 1, BaseURLs: []string{"ftp://h"}},
		"key in base url":   {From: "r", At: 1, BaseURLs: []string{"http://u:p@h/v1"}},
		"temperature high":  {From: "r", At: 1, Temperatures: []float64{9}},
		"negative target":   {From: "r", At: 1, TargetTokens: []int{-1}},
		"forward, no root":  {From: "r", At: 1, Mode: "forward"},
		"missing root":      {From: "r", At: 1, Root: filepath.Join(root, "nope")},
		"too many repeats":  {From: "r", At: 1, Repeats: 101},
		"max runs too high": {From: "r", At: 1, MaxRuns: 201},
		"parallel too high": {From: "r", At: 1, Parallel: 17},
		"two-line label":    {From: "r", At: 1, Label: "a\nb"},
		"turns in step":     {From: "r", At: 1, MaxTurns: 5},
		"turns too high":    {From: "r", At: 1, Mode: "forward", Root: root, MaxTurns: 1001},
		"bad duration":      {From: "r", At: 1, MaxDuration: "soon"},
		"duration too long": {From: "r", At: 1, MaxDuration: "25h"},
		"bad aux model":     {From: "r", At: 1, advancedRequest: advancedRequest{AuxModel: "a b"}},
		"aim over 100":      {From: "r", At: 1, advancedRequest: advancedRequest{CurateAimPercent: 101}},
		"negative option":   {From: "r", At: 1, advancedRequest: advancedRequest{SummariseInputChars: -1}},
		"too many values":   {From: "r", At: 1, Models: strings.Split("a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q,r,s,t,u", ",")},
	} {
		if _, err := forkArgs(q, "x.db"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every flag the page passes to af fork exists there.
func TestForkFlagsMatchAfFork(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "cmd", "af", "fork.go"))
	if err != nil {
		t.Skipf("cmd/af/fork.go not readable: %v", err)
	}
	for _, name := range []string{"db", "from", "at", "mode", "repeats", "parallel", "max-runs", "policy", "model", "base-url",
		"temperature", "target-tokens", "context-window", "control", "label", "root", "dry-run", "max-turns", "max-duration", "aux-model", "pairs"} {
		if !regexp.MustCompile(`fs\.\w+\("` + regexp.QuoteMeta(name) + `"`).Match(src) {
			t.Errorf("af fork has no -%s flag", name)
		}
	}
	checkPolicyFlags(t, src, "fork")
	if !strings.Contains(string(src), `"group: %s\n", g.ID`) {
		t.Error(`af fork no longer prints "group: ID"; jobGroup reads that line`)
	}
}

func TestLaunchForkEndToEnd(t *testing.T) {
	s, h, path := newWriteServer(t)
	configure(t, h)
	seedForks(t, path)

	// A dry run: a plan, no group, no runs.
	rec := writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "policies": []string{"none", "mask"}, "dry_run": true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("dry run = %d %s", rec.Code, rec.Body.String())
	}
	j := waitJob(t, h, ended)
	if j.Command != "fork" || j.State != "exited" || !strings.Contains(j.Output, "2 runs planned") || !strings.Contains(j.Output, "dry run") ||
		j.Group != "" || len(j.Runs) != 0 || !slices.Contains(j.Args, "-dry-run") {
		t.Fatalf("dry run job = %+v", j)
	}
	// af fork takes models from the request or the parent; the endpoint and
	// key come from settings as for af run.
	if !strings.Contains(j.Output, "base=http://127.0.0.1:9/v1 model=model-a key-len="+itoa(len(testKey))) {
		t.Errorf("env: %s", j.Output)
	}

	// A refusal is a failed job whose output says why.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "label": "toomany", "dry_run": true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refused fork launch = %d %s", rec.Code, rec.Body.String())
	}
	j = waitJob(t, h, ended)
	if j.State != "failed" || j.ExitCode == nil || *j.ExitCode != 1 || !strings.Contains(j.Output, "too many runs planned") {
		t.Fatalf("refused job = %+v", j)
	}

	// A real fork: the job reports its group and the group's runs.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "policies": []string{"none"}, "label": "from the page"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("fork = %d %s", rec.Code, rec.Body.String())
	}
	j = waitJob(t, h, func(j *jobJSON) bool { return ended(j) && j.Group != "" })
	m := regexp.MustCompile(`(?m)^group: (\S+)$`).FindStringSubmatch(j.Output)
	if j.State != "exited" || m == nil || j.Group != m[1] || len(j.Runs) != 2 || j.Runs[0] != m[1]+"-02" || j.Runs[1] != m[1]+"-01" {
		t.Fatalf("fork job = %+v", j)
	}
	var g groupViewJSON
	getJSON(t, h, "/api/groups/"+j.Group, &g)
	if g.Group.Label != "from the page" || len(g.Runs) != 2 || g.Parent == nil || g.Parent.ID != "run1" {
		t.Fatalf("group = %+v", g)
	}
	_ = s

	// Validation errors come back before anything starts.
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "policies": []string{"magic"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown policy") {
		t.Fatalf("bad policy = %d %s", rec.Code, rec.Body.String())
	}
	rec = writeReq(t, h, http.MethodPost, "/api/launch/fork", map[string]any{"from": "run1", "at": 2, "surprise": 1})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s", rec.Code, rec.Body.String())
	}
}

// When the "group:" line has scrolled out of the kept output, the group is
// found in the database instead: the newest one forked from the job's
// parent since the job started.
func TestJobGroupFallback(t *testing.T) {
	s, _, path := newWriteServer(t)
	seedForks(t, path)
	info := JobInfo{Subcommand: "fork", Args: []string{"-from=run1"}, Output: "...", OutputDropped: 100}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	if got := s.jobGroup(r.Context(), info); got != "g1" {
		t.Fatalf("fallback group = %q, want g1", got)
	}
	info.Output, info.OutputDropped = "group: abc\n", 0
	if got := s.jobGroup(r.Context(), info); got != "abc" {
		t.Fatalf("group from output = %q", got)
	}
	info.Output = "fork of run1 ...\n"
	if got := s.jobGroup(r.Context(), info); got != "" {
		t.Fatalf("no group line and nothing dropped = %q", got)
	}
	if got := s.jobGroup(r.Context(), JobInfo{Subcommand: "run", Output: "group: x\n"}); got != "" {
		t.Fatalf("a run job has a group: %q", got)
	}
}

func TestForkRouteReadOnly(t *testing.T) {
	_, h, _ := newTestServer(t)
	if rec := send(h, http.MethodPost, "/api/launch/fork", `{}`, withHeader("Origin", testOrigin)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("read-only POST = %d", rec.Code)
	}
}
