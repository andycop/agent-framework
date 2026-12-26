package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

func TestRunLinksRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	links := RunLinks{ParentRunID: "p", ForkStep: 3, GroupID: "g", AxesJSON: `{"model":"b"}`, Mode: ModeStep,
		SessionID: "s", AgentRole: "worker", AgentName: "w1", Endpoint: "gw:4000"}
	if err := db.CreateRun(ctx, Run{ID: "p", StartedAt: t0, Task: "t", Model: "a", Policy: "none", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateRun(ctx, Run{ID: "c", StartedAt: t0.Add(time.Second), Task: "t", Model: "b", Policy: "none", TokenCounter: "est", RunLinks: links}); err != nil {
		t.Fatal(err)
	}
	var nullFork, nullParent int
	db.db.QueryRow(`SELECT count(*) FROM runs WHERE id = 'p' AND fork_step IS NULL AND group_id IS NULL AND session_id IS NULL`).Scan(&nullFork)
	db.db.QueryRow(`SELECT count(*) FROM runs WHERE id = 'p' AND parent_run_id IS NULL`).Scan(&nullParent)
	if nullFork != 1 || nullParent != 1 {
		t.Fatal("empty links not stored as NULL")
	}
	db.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	c, err := ro.FindRun(ctx, "c")
	if err != nil || c.RunLinks != links {
		t.Fatalf("FindRun links = %+v, %v", c.RunLinks, err)
	}
	p, _ := ro.FindRun(ctx, "p")
	if p.RunLinks != (RunLinks{AxesJSON: "{}", Mode: ModeForward}) {
		t.Fatalf("defaults = %+v", p.RunLinks)
	}
	sums, _, err := ro.ListRuns(ctx, 10, 0, 10)
	if err != nil || len(sums) != 2 || sums[0].ID != "c" || sums[0].RunLinks != links {
		t.Fatalf("ListRuns = %+v, %v", sums, err)
	}
}

func TestForkTreeGroupsAndLineage(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	add := func(id string, at int, l RunLinks) {
		t.Helper()
		if err := db.CreateRun(ctx, Run{ID: id, StartedAt: t0.Add(time.Duration(at) * time.Second), Task: "task " + id,
			Model: "m", Policy: "none", TokenCounter: "est", RunLinks: l}); err != nil {
			t.Fatal(err)
		}
	}
	add("root", 0, RunLinks{})
	add("a", 1, RunLinks{ParentRunID: "root", ForkStep: 2, GroupID: "g1"})
	add("b", 2, RunLinks{ParentRunID: "a", ForkStep: 4})
	add("c", 3, RunLinks{ParentRunID: "root", ForkStep: 2, GroupID: "g1"})
	add("orphan", 4, RunLinks{ParentRunID: "gone", ForkStep: 1})
	g := Group{ID: "g1", CreatedAt: t0, Label: "model sweep", ParentRunID: "root", ForkStep: 2, SpecJSON: `{"repeats":2}`}
	if err := db.CreateGroup(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateGroup(ctx, Group{ID: "g2", CreatedAt: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateGroup(ctx, g); err == nil {
		t.Fatal("duplicate group id accepted")
	}
	db.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ids := func(rs []RunSummary) (out []string) {
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	kids, err := ro.RunChildren(ctx, "root", 50)
	if err != nil || len(kids) != 2 || kids[0].ID != "a" || kids[1].ID != "c" || kids[0].ForkStep != 2 {
		t.Fatalf("RunChildren = %v, %v", ids(kids), err)
	}
	if kids, _ := ro.RunChildren(ctx, "c", 50); len(kids) != 0 {
		t.Fatalf("leaf has children %v", ids(kids))
	}
	members, err := ro.GroupRuns(ctx, "g1", 50)
	if err != nil || len(members) != 2 || members[0].ID != "a" || members[1].ID != "c" || members[1].Task != "task c" {
		t.Fatalf("GroupRuns = %v, %v", ids(members), err)
	}
	lin, err := ro.RunLineage(ctx, "b")
	if err != nil || len(lin) != 3 || lin[0].ID != "root" || lin[1].ID != "a" || lin[2].ID != "b" {
		t.Fatalf("RunLineage(b) = %+v, %v", lin, err)
	}
	if lin, err := ro.RunLineage(ctx, "root"); err != nil || len(lin) != 1 {
		t.Fatalf("RunLineage(root) = %+v, %v", lin, err)
	}
	if lin, err := ro.RunLineage(ctx, "orphan"); err != nil || len(lin) != 1 || lin[0].ID != "orphan" {
		t.Fatalf("RunLineage(orphan) = %+v, %v", lin, err)
	}
	if _, err := ro.RunLineage(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunLineage(unknown) = %v", err)
	}
	got, err := ro.GetGroup(ctx, "g1")
	if err != nil || got != g {
		t.Fatalf("GetGroup = %+v, %v", got, err)
	}
	if _, err := ro.GetGroup(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetGroup(unknown) = %v", err)
	}
	all, err := ro.ListGroups(ctx)
	if err != nil || len(all) != 2 || all[0].ID != "g2" || all[0].SpecJSON != "{}" {
		t.Fatalf("ListGroups = %+v, %v", all, err)
	}
}

func TestRunLineageStopsOnCycle(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t0 := time.Now()
	for _, r := range []Run{
		{ID: "x", StartedAt: t0, Task: "t", Model: "m", Policy: "p", TokenCounter: "e", RunLinks: RunLinks{ParentRunID: "y"}},
		{ID: "y", StartedAt: t0, Task: "t", Model: "m", Policy: "p", TokenCounter: "e", RunLinks: RunLinks{ParentRunID: "x"}},
	} {
		if err := db.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	lin, err := db.RunLineage(ctx, "x")
	if err != nil || len(lin) != 2 {
		t.Fatalf("lineage = %+v, %v", lin, err)
	}
}

func TestAuxCallsOriginAndAccountingRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	if err := db.CreateRun(ctx, Run{ID: "r", StartedAt: t0, Task: "t", Model: "m", Policy: "p", TokenCounter: "e"}); err != nil {
		t.Fatal(err)
	}
	in, out := 40, 7
	aux := []AuxCall{
		{RunID: "r", Seq: 1, Step: 3, Purpose: "summarise", Model: "small", StartedAt: t0, Latency: 1200 * time.Millisecond, InputTokens: &in, OutputTokens: &out},
		{RunID: "r", Seq: 2, Step: 3, Purpose: "curate", Model: "small", StartedAt: t0, Latency: time.Second, Error: "boom"},
	}
	for _, a := range aux {
		if err := db.RecordAuxCall(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordAuxCall(ctx, aux[0]); err == nil {
		t.Fatal("duplicate aux seq accepted")
	}
	b := ledger.NewBuilder("r", nil)
	rows := b.Seed([]ledger.Row{{ID: "r7", Msg: 4, Step: 0, Role: llm.RoleUser, Kind: ledger.KindText, Block: llm.TextBlock("t")}})
	if err := db.AppendRows(ctx, rows...); err != nil {
		t.Fatal(err)
	}
	calib := 1.7
	if err := db.RecordCall(ctx, Call{RunID: "r", Step: 1, StartedAt: t0, EstViewTokens: 10, EstFullTokens: 10,
		EstOverheadTokens: 250, Calibration: &calib, InputTokens: &in}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	got, trunc, err := ro.RunAuxCalls(ctx, "r", 0)
	if err != nil || trunc || len(got) != 2 {
		t.Fatalf("aux = %+v %v %v", got, trunc, err)
	}
	if a := got[0]; a.Seq != 1 || a.Step != 3 || a.Purpose != "summarise" || a.Model != "small" || *a.InputTokens != 40 ||
		*a.OutputTokens != 7 || a.Latency != 1200*time.Millisecond || !a.StartedAt.Equal(t0) {
		t.Fatalf("aux[0] = %+v", a)
	}
	if a := got[1]; a.InputTokens != nil || a.Error != "boom" {
		t.Fatalf("aux[1] = %+v", a)
	}
	if got, trunc, _ := ro.RunAuxCalls(ctx, "r", 1); len(got) != 1 || !trunc {
		t.Fatal("limit not applied")
	}
	infos, _, err := ro.RunRows(ctx, "r", 10, 0)
	if err != nil || len(infos) != 1 || infos[0].Origin != "r7" || infos[0].ID != "r0" {
		t.Fatalf("RunRows = %+v, %v", infos, err)
	}
	full, err := ro.Rows(ctx, "r")
	if err != nil || full[0].Origin != "r7" {
		t.Fatalf("Rows = %+v, %v", full, err)
	}
	calls, _, err := ro.RunCalls(ctx, "r", 0)
	if err != nil || len(calls) != 1 || calls[0].EstOverheadTokens != 250 || calls[0].Calibration == nil || *calls[0].Calibration != 1.7 {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
}

func TestLatestCalibrationAndRowsAtStep(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	for _, id := range []string{"r", "bare"} {
		if err := db.CreateRun(ctx, Run{ID: id, StartedAt: t0, Task: "t", Model: "m", Policy: "p", TokenCounter: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	f1, f2 := 1.5, 1.8
	for _, c := range []Call{
		{RunID: "r", Step: 1, StartedAt: t0, Calibration: &f1},
		{RunID: "r", Step: 2, StartedAt: t0, Calibration: &f2},
		{RunID: "r", Step: 3, StartedAt: t0}, // unreported: does not reset the latest
	} {
		if err := db.RecordCall(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	b := ledger.NewBuilder("r", nil)
	rows := b.Add(llm.UserText("t"), 0)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("a"), llm.TextBlock("b")}}, 1)...)
	rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("c")}}, 2)...)
	if err := db.AppendRows(ctx, rows...); err != nil {
		t.Fatal(err)
	}
	db.Close()

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	c, ok, err := ro.LatestCalibration(ctx, "r")
	if err != nil || !ok || c.Step != 2 || c.Factor != 1.8 {
		t.Fatalf("latest = %+v %v %v", c, ok, err)
	}
	if _, ok, err := ro.LatestCalibration(ctx, "bare"); ok || err != nil {
		t.Fatalf("bare run: ok=%v err=%v", ok, err)
	}
	sums, _, _ := ro.ListRuns(ctx, 10, 0, 10)
	for _, s := range sums {
		if (s.ID == "r") != (s.Calibration != nil) || (s.ID == "r" && *s.Calibration != 1.8) {
			t.Fatalf("summary %s calibration = %v", s.ID, s.Calibration)
		}
	}
	d, err := ro.GetRunDetail(ctx, "r", DetailLimits{})
	if err != nil || d.Calibration == nil || d.Calibration.Factor != 1.8 || d.Calibration.Step != 2 {
		t.Fatalf("detail calibration = %+v, %v", d.Calibration, err)
	}
	got, err := ro.RowsAtStep(ctx, "r", 1)
	if err != nil || len(got) != 2 || got[0].Text() != "a" || got[1].Text() != "b" {
		t.Fatalf("RowsAtStep = %+v, %v", got, err)
	}
	if got, _ := ro.RowsAtStep(ctx, "r", 9); len(got) != 0 {
		t.Fatalf("empty step = %+v", got)
	}
}
