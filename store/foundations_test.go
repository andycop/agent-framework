package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeV3 writes a version 3 database holding run old1 (see writeV1).
func writeV3(t *testing.T, path string) {
	t.Helper()
	writeV1(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{migrateV1toV2, migrateV2toV3, `PRAGMA user_version = 3`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// v4Objects counts the tables and indexes version 4 adds that exist in the
// file at path, and returns its user_version.
func v4Objects(t *testing.T, path string) (version, objects int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.QueryRow(`PRAGMA user_version`).Scan(&version)
	raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN
		('run_components', 'run_scope', 'gate_decisions', 'gate_decisions_run', 'assessments_run', 'assessments_session')`).Scan(&objects)
	return version, objects
}

// A version 3 database is refused read-only (the viewer) until a writing
// open upgrades it; the upgrade keeps its runs and adds the new tables.
func TestMigrateVersion3InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v3.db")
	writeV3(t, path)
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("read-only open of v3: %v", err)
	}
	if v, n := v4Objects(t, path); v != 3 || n != 0 {
		t.Fatalf("read-only open changed the file: version %d, %d new objects", v, n)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := db.GetRun(ctx, "old1"); err != nil || r.Task != "count errors" {
		t.Fatalf("old run: %+v, %v", r, err)
	}
	if p, err := db.RunProvenance(ctx, "old1"); err != nil || len(p.Components) != 0 || len(p.Scope) != 0 {
		t.Fatalf("old run provenance: %+v, %v", p, err)
	}
	if _, err := db.AddAssessment(ctx, Assessment{Subject: Subject{Kind: SubjectRun, RunID: "old1"}, AuthorKind: AuthorPerson, Body: "fine"}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if v, n := v4Objects(t, path); v != SchemaVersion || n != 6 {
		t.Fatalf("after upgrade: version %d, %d new objects", v, n)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("read-only open after upgrade: %v", err)
	}
	ro.Close()
}

// An upgrade that fails part way, after some of its tables were created,
// leaves the database exactly at version 3.
func TestInterruptedMigrationV3toV4LeavesVersion3(t *testing.T) {
	ctx := context.Background()
	t.Run("a statement fails part way", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "odd.db")
		writeV3(t, path)
		// An assessments table of some other shape: run_components,
		// run_scope and gate_decisions are created, then the index on
		// assessments(run_id) fails.
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TABLE assessments (note TEXT)`); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "upgrade from version 3") {
			t.Fatalf("Open = %v", err)
		}
		if v, n := v4Objects(t, path); v != 3 || n != 0 {
			t.Fatalf("partial upgrade left behind: version %d, %d new objects", v, n)
		}
	})
	t.Run("fails after every statement, before commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "late.db")
		writeV3(t, path)
		saved := migrations[3]
		migrations[3] = migrateV3toV4 + "\nINSERT INTO no_such_table VALUES (1);\n"
		_, err := Open(path)
		migrations[3] = saved
		if err == nil {
			t.Fatal("the broken upgrade succeeded")
		}
		if v, n := v4Objects(t, path); v != 3 || n != 0 {
			t.Fatalf("partial upgrade left behind: version %d, %d new objects", v, n)
		}
		// The same file then upgrades cleanly, its run intact.
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.GetRun(ctx, "old1"); err != nil {
			t.Fatal(err)
		}
		if v, n := v4Objects(t, path); v != SchemaVersion || n != 6 {
			t.Fatalf("retry: version %d, %d new objects", v, n)
		}
	})
}

func TestProvenanceRecordedWithTheRun(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := Provenance{
		Components: []Component{
			{Kind: "policy", Name: "script", Provenance: "script", SHA256: "abc"},
			{Kind: "tool", Name: "read_file", Class: "read_corpus", Provenance: "builtin", Version: "rev", SHA256: "def"},
		},
		Scope: []ScopeTarget{{Kind: "folder", Name: "corpus", Location: "/data/corpus"}},
	}
	r := Run{ID: "r1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "est"}
	if err := db.CreateRunWith(ctx, r, p); err != nil {
		t.Fatal(err)
	}
	got, err := db.RunProvenance(ctx, "r1")
	if err != nil || len(got.Components) != 2 || got.Components[0] != p.Components[0] || got.Components[1] != p.Components[1] ||
		len(got.Scope) != 1 || got.Scope[0] != p.Scope[0] {
		t.Fatalf("provenance = %+v, %v", got, err)
	}
	// An incomplete component fails the whole insert: no run without its
	// record.
	bad := Provenance{Components: []Component{{Kind: "tool", Name: "x"}}}
	if err := db.CreateRunWith(ctx, Run{ID: "r2", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "est"}, bad); err == nil {
		t.Fatal("incomplete component stored")
	}
	if _, err := db.GetRun(ctx, "r2"); err == nil {
		t.Fatalf("run r2 stored without its provenance: %v", err)
	}
}

func TestGateDecisions(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateRun(ctx, Run{ID: "r1", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	d := GateDecision{RunID: "r1", CallID: "c1", Tool: "fetch", Class: "network", Provenance: "builtin", Verdict: "refuse",
		Asked: true, Reason: "approval is not available yet", Target: "site example.com"}
	if err := db.RecordGateDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordGateDecision(ctx, GateDecision{RunID: "r1"}); err == nil {
		t.Fatal("empty decision stored")
	}
	if err := db.RecordGateDecision(ctx, GateDecision{RunID: "nope", Tool: "x", Verdict: "refuse"}); err == nil {
		t.Fatal("decision for a missing run stored")
	}
	got, err := db.GateDecisions(ctx, "r1")
	if err != nil || len(got) != 1 {
		t.Fatalf("decisions = %+v, %v", got, err)
	}
	g := got[0]
	if g.CallID != "c1" || g.Tool != "fetch" || g.Class != "network" || g.Verdict != "refuse" || !g.Asked || g.Reason != d.Reason || g.Target != d.Target || g.At.IsZero() {
		t.Fatalf("decision = %+v", g)
	}
}

func TestAssessments(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	if err := db.CreateRun(ctx, Run{ID: "r1", StartedAt: now, Task: "t", Model: "m", Policy: "p", TokenCounter: "est"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordCall(ctx, Call{RunID: "r1", Step: 1, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`INSERT INTO sessions (id, goal, started_at) VALUES ('S1', 'g', '2026-12-23T10:00:00Z')`,
		`INSERT INTO tasks (session_id, id, title, created_at) VALUES ('S1', 'T1', 'look', '2026-12-23T10:00:00Z')`,
	} {
		if _, err := db.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	ok := []Assessment{
		{Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorPerson, Author: "Andy", Label: "wrong file", Body: "It read the old log."},
		{Subject: Subject{Kind: SubjectCall, RunID: "r1", Step: 1}, AuthorKind: AuthorReviewer, Author: "reviewer run R9", Body: "This call repeated the last one."},
		{Subject: Subject{Kind: SubjectSession, SessionID: "S1"}, AuthorKind: AuthorPerson, Body: "Answered in two minutes."},
		{Subject: Subject{Kind: SubjectTask, SessionID: "S1", TaskID: "T1"}, AuthorKind: AuthorReviewer, Label: "agree", Body: "Checked by hand."},
	}
	for _, a := range ok {
		if id, err := db.AddAssessment(ctx, a); err != nil || id == 0 {
			t.Fatalf("%+v: id %d, %v", a.Subject, id, err)
		}
	}
	byRun, err := db.Assessments(ctx, AssessmentQuery{RunID: "r1"})
	if err != nil || len(byRun) != 2 || byRun[0].Label != "wrong file" || byRun[1].Subject.Step != 1 || byRun[1].AuthorKind != AuthorReviewer {
		t.Fatalf("by run = %+v, %v", byRun, err)
	}
	bySession, err := db.Assessments(ctx, AssessmentQuery{SessionID: "S1"})
	if err != nil || len(bySession) != 2 || bySession[1].Subject.TaskID != "T1" || bySession[0].CreatedAt.IsZero() {
		t.Fatalf("by session = %+v, %v", bySession, err)
	}
	if _, err := db.Assessments(ctx, AssessmentQuery{}); err == nil {
		t.Fatal("listing with no subject allowed")
	}

	bad := map[string]Assessment{
		"scorer":            {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorScorer, Body: "0.7"},
		"unknown author":    {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: "model", Body: "x"},
		"no body":           {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorPerson, Body: "  "},
		"long label":        {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorPerson, Body: "x", Label: strings.Repeat("l", MaxAssessmentLabel+1)},
		"two-line label":    {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorPerson, Body: "x", Label: "a\nb"},
		"long body":         {Subject: Subject{Kind: SubjectRun, RunID: "r1"}, AuthorKind: AuthorPerson, Body: strings.Repeat("b", MaxAssessmentBody+1)},
		"unknown subject":   {Subject: Subject{Kind: "group", RunID: "r1"}, AuthorKind: AuthorPerson, Body: "x"},
		"call with no step": {Subject: Subject{Kind: SubjectCall, RunID: "r1"}, AuthorKind: AuthorPerson, Body: "x"},
		"run and session":   {Subject: Subject{Kind: SubjectRun, RunID: "r1", SessionID: "S1"}, AuthorKind: AuthorPerson, Body: "x"},
		"task, no task id":  {Subject: Subject{Kind: SubjectTask, SessionID: "S1"}, AuthorKind: AuthorPerson, Body: "x"},
		"missing run":       {Subject: Subject{Kind: SubjectRun, RunID: "nope"}, AuthorKind: AuthorPerson, Body: "x"},
		"missing call":      {Subject: Subject{Kind: SubjectCall, RunID: "r1", Step: 9}, AuthorKind: AuthorPerson, Body: "x"},
		"missing task":      {Subject: Subject{Kind: SubjectTask, SessionID: "S1", TaskID: "T9"}, AuthorKind: AuthorPerson, Body: "x"},
		"missing session":   {Subject: Subject{Kind: SubjectSession, SessionID: "S9"}, AuthorKind: AuthorPerson, Body: "x"},
	}
	for name, a := range bad {
		if _, err := db.AddAssessment(ctx, a); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if _, err := db.AddAssessment(ctx, bad["scorer"]); !errors.Is(err, ErrScorerHeld) {
		t.Fatalf("scorer: %v", err)
	}
	if _, err := db.AddAssessment(ctx, bad["missing run"]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	if all, _ := db.Assessments(ctx, AssessmentQuery{RunID: "r1"}); len(all) != 2 {
		t.Fatalf("a refused assessment was stored: %d", len(all))
	}
}
