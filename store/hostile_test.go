package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func hostileDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// SQLite's own sum() fails the whole query when integers overflow. This is
// the fact the queries below guard against.
func TestSQLiteSumOverflows(t *testing.T) {
	db := hostileDB(t)
	var n int64
	err := db.db.QueryRow(`SELECT sum(x) FROM (SELECT 9223372036854775807 AS x UNION ALL SELECT 9223372036854775807)`).Scan(&n)
	if err == nil {
		t.Fatalf("sum() gave %d, no overflow", n)
	}
	t.Logf("sum(): %v", err)
}

// Figures no model could report, already in the database, do not stop the
// lists of runs and sessions from being read.
func TestAbsurdTokensDoNotBreakTheLists(t *testing.T) {
	db := hostileDB(t)
	ctx := context.Background()
	a := Actor{Agent: "x"}
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, a); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"R1", "R2"} {
		if err := db.CreateRun(ctx, Run{ID: id, StartedAt: time.Now(), RunLinks: RunLinks{SessionID: "S1"}}); err != nil {
			t.Fatal(err)
		}
		for step := 1; step <= 2; step++ {
			most := math.MaxInt64
			if err := db.RecordCall(ctx, Call{RunID: id, Step: step, StartedAt: time.Now(), InputTokens: &most, OutputTokens: &most, EstViewTokens: most}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, _, err := db.ListRuns(ctx, 10, 0, 1); err != nil {
		t.Errorf("ListRuns: %v", err)
	}
	if _, err := db.SessionRuns(ctx, "S1", 1); err != nil {
		t.Errorf("SessionRuns: %v", err)
	}
	if _, err := db.Snapshot(ctx, "S1", 1); err != nil {
		t.Errorf("Snapshot: %v", err)
	}
	if _, _, err := db.ListSessions(ctx, 10, 0); err != nil {
		t.Errorf("ListSessions: %v", err)
	}
}

// A panic inside a write leaves no transaction open on the one connection.
func TestAPanicInAWriteRollsBack(t *testing.T) {
	db := hostileDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		db.writeTx(ctx, func(q execQuerier) error {
			if _, err := q.ExecContext(ctx, `INSERT INTO events (at, agent, type) VALUES ('', 'x', 'half done')`); err != nil {
				t.Error(err)
			}
			panic("boom")
		})
	}()
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, Actor{}); err != nil {
		t.Errorf("the next write: %v", err)
	}
	var n int
	if err := db.db.QueryRow(`SELECT count(*) FROM events WHERE type = 'half done'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows of the write that panicked were kept (%v)", n, err)
	}
}

// One run's calls cannot make up most of the sample another run's starting
// ratio is taken from.
func TestOneRunCannotSetTheCalibration(t *testing.T) {
	db := hostileDB(t)
	ctx := context.Background()
	record := func(id string, at time.Time, calls int, f float64) {
		if err := db.CreateRun(ctx, Run{ID: id, StartedAt: at, Model: "m"}); err != nil {
			t.Fatal(err)
		}
		for i := range calls {
			if err := db.RecordCall(ctx, Call{RunID: id, Step: i + 1, StartedAt: at, Calibration: &f}); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Now()
	for i := range 6 {
		record(string(rune('a'+i)), now.Add(-time.Duration(i+1)*time.Hour), 3, 1.3)
	}
	record("hostile", now, 50, 4)
	cs, err := db.ModelCalibrations(ctx, "m", "", 21)
	if err != nil {
		t.Fatal(err)
	}
	forged := 0
	for _, c := range cs {
		if c == 4 {
			forged++
		}
	}
	if len(cs) == 0 || forged*2 >= len(cs) {
		t.Errorf("%d of the %d samples come from one run", forged, len(cs))
	}
}
