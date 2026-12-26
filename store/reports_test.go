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

// A version 10 database is refused read-only and upgraded in place: its
// goals have no report, and one can be written.
func TestMigrateVersion10InPlace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v10.db")
	writeV6(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := ts(time.Now())
	for _, s := range []string{migrateV6toV7, migrateV7toV8,
		`INSERT INTO sessions (id, goal, config_json, started_at, outcome, axes_json, draft) VALUES
			('S1', 'map the repo', '{}', '` + now + `', '', '{}', 0)`,
		migrateV8toV9, migrateV9toV10, `PRAGMA user_version = 10`} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	raw.Close()
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrSchemaTooOld) || !strings.Contains(err.Error(), "version 10") {
		t.Fatalf("read-only open of v10: %v", err)
	}

	// A failed upgrade changes nothing.
	saved := migrations[10]
	migrations[10] = migrateV10toV11 + "\nINSERT INTO no_such_table VALUES (1);\n"
	_, err = Open(path)
	migrations[10] = saved
	if err == nil {
		t.Fatal("a broken upgrade succeeded")
	}
	raw, _ = sql.Open("sqlite", path)
	var v, n int
	raw.QueryRow(`PRAGMA user_version`).Scan(&v)
	raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'session_reports'`).Scan(&n)
	raw.Close()
	if v != 10 || n != 0 {
		t.Fatalf("partial upgrade left behind: version %d, tables %d", v, n)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gs, err := db.SessionGoals(ctx, "S1")
	if err != nil || len(gs) != 1 || gs[0].Report != "" || gs[0].ReportVersion != 0 || !gs[0].ReportUpdated.IsZero() {
		t.Fatalf("goals %+v %v", gs, err)
	}
	if r, err := db.AddReport(ctx, Report{SessionID: "S1", Text: "## Findings\nnone yet"}, Actor{Agent: "planner", RunID: "r1"}); err != nil || r.Version != 1 || r.Goal != 1 {
		t.Fatalf("report %+v %v", r, err)
	}
}

// Every version of a report is kept, each goal has its own, the goal
// carries the latest, and an ended session takes none.
func TestReportVersions(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := Actor{Agent: "planner", RunID: "run-1"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "map the repo"}, a); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.LatestReport(ctx, "S1", 1); ok || err != nil {
		t.Fatalf("a report before any was written: %v %v", ok, err)
	}
	for _, bad := range []string{" \n", strings.Repeat("x", MaxReportChars+1)} {
		if _, err := db.AddReport(ctx, Report{SessionID: "S1", Text: bad}, a); !errors.Is(err, ErrReportSize) {
			t.Fatalf("%d characters: %v", len(bad), err)
		}
	}
	// The cap counts characters, not bytes.
	if _, err := db.AddReport(ctx, Report{SessionID: "S1", Text: strings.Repeat("é", MaxReportChars), Wake: 1}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddReport(ctx, Report{SessionID: "S1", Text: "second", Wake: 2, Closing: true}, a); err != nil {
		t.Fatal(err)
	}
	rs, err := db.Reports(ctx, "S1", 1)
	if err != nil || len(rs) != 2 || rs[0].Version != 1 || rs[1].Version != 2 || rs[1].Text != "second" || rs[1].RunID != "run-1" ||
		rs[1].Wake != 2 || !rs[1].Closing || rs[0].Closing || rs[1].At.IsZero() {
		t.Fatalf("history %d %v", len(rs), err)
	}
	g, err := db.CurrentGoal(ctx, "S1")
	if err != nil || g.Report != "second" || g.ReportVersion != 2 || g.ReportUpdated.IsZero() {
		t.Fatalf("goal %+v %v", g, err)
	}
	evs, _ := db.SessionEvents(ctx, "S1", 0, 0)
	last := evs[len(evs)-1]
	if last.Type != EventReportUpdated || last.DataJSON != `{"chars":6,"closing":true,"goal":1,"version":2,"wake":2}` {
		t.Fatalf("event %s %s", last.Type, last.DataJSON)
	}

	if err := db.FinishSession(ctx, "S1", "limit_model_calls", "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddReport(ctx, Report{SessionID: "S1", Text: "late"}, a); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("report on an ended session: %v", err)
	}
	if _, err := db.AddGoal(ctx, "S1", "now go deeper", "person", "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartNextGoal(ctx, "S1", "person", a); err != nil {
		t.Fatal(err)
	}
	if r, err := db.AddReport(ctx, Report{SessionID: "S1", Text: "goal two"}, a); err != nil || r.Goal != 2 || r.Version != 1 {
		t.Fatalf("goal 2 report %+v %v", r, err)
	}
	gs, _ := db.SessionGoals(ctx, "S1")
	if gs[0].Report != "second" || gs[1].Report != "goal two" {
		t.Fatalf("goals %+v", gs)
	}
}
