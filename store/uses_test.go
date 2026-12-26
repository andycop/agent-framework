package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The findings a task, a result and a report rest on are kept as said: a list,
// an empty list, or not said at all. They must be findings of the session.
func TestUses(t *testing.T) {
	ctx, db, a := context.Background(), openTest(t), Actor{Agent: "planner"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, a))
	must(db.StartSession(ctx, "S1", nil, a))
	t1, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "one"}, 0, a)
	must(err)
	if _, err := db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: "T1", Author: "w", Text: "x", Headline: strings.Repeat("h", 91)}, a); err == nil {
		t.Error("a headline of 91 characters was kept")
	}
	for _, h := range []string{" seven\n errors ", ""} {
		_, err = db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: "T1", Author: "w", Text: "x", Headline: h}, a)
		must(err)
	}
	fs, err := db.SessionFindings(ctx, "S1")
	must(err)
	if fs[0].Headline != "seven errors" || fs[1].Headline != "" {
		t.Errorf("headlines %+v", fs)
	}
	for _, bad := range [][]string{{"F9"}, {"T1"}} {
		if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "x", Uses: bad}, 0, a); !errors.Is(err, ErrNotFound) {
			t.Errorf("uses %v: %v", bad, err)
		}
	}
	if _, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "x", Uses: []string{"F1", "F1"}}, 0, a); err == nil {
		t.Error("a finding named twice was kept")
	}
	for i, uses := range [][]string{{"F2", "F1"}, {}, nil} {
		tk, err := db.AddTask(ctx, Task{SessionID: "S1", Title: "x", Uses: uses}, 0, a)
		must(err)
		_, err = db.ClaimTask(ctx, "S1", tk.ID, "w", a)
		must(err)
		if _, err := db.CompleteTask(ctx, "S1", tk.ID, "w", TaskDone, "r", []string{"F7"}, a); !errors.Is(err, ErrNotFound) {
			t.Errorf("used F7: %v", err)
		}
		_, err = db.CompleteTask(ctx, "S1", tk.ID, "w", TaskDone, "r", uses, a)
		must(err)
		got, err := db.GetTask(ctx, "S1", tk.ID)
		must(err)
		if !slices.Equal(got.Uses, uses) || !slices.Equal(got.Used, uses) || (got.Uses == nil) != (uses == nil) || (got.Used == nil) != (uses == nil) {
			t.Errorf("uses %#v used %#v, want %#v", got.Uses, got.Used, uses)
		}
		r, err := db.AddReport(ctx, Report{SessionID: "S1", Text: "é report", Uses: uses}, a)
		must(err)
		vs, err := db.ReportVersions(ctx, "S1")
		must(err)
		if len(vs) != i+1 || vs[i].Version != r.Version || vs[i].Chars != 8 || !slices.Equal(vs[i].Uses, uses) || (vs[i].Uses == nil) != (uses == nil) {
			t.Errorf("versions %+v", vs)
		}
	}
	if t1.Uses != nil {
		t.Errorf("%+v", t1)
	}
}

// A database of version 14 opens, with nothing said where nothing was.
func TestMigrateV14(t *testing.T) {
	ctx, a := context.Background(), Actor{Agent: "planner"}
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, a))
	must(db.StartSession(ctx, "S1", nil, a))
	_, err = db.AddTask(ctx, Task{SessionID: "S1", Title: "one"}, 0, a)
	must(err)
	_, err = db.PostFinding(ctx, Finding{SessionID: "S1", TaskID: "T1", Author: "w", Text: "x"}, a)
	must(err)
	_, err = db.AddReport(ctx, Report{SessionID: "S1", Text: "r"}, a)
	must(err)
	for _, q := range []string{`ALTER TABLE findings DROP COLUMN headline`, `ALTER TABLE tasks DROP COLUMN uses_json`, `ALTER TABLE tasks DROP COLUMN used_json`,
		`ALTER TABLE session_reports DROP COLUMN uses_json`, `PRAGMA user_version = 14`} {
		_, err := db.db.ExecContext(ctx, q)
		must(err)
	}
	db.Close()
	db, err = Open(path)
	must(err)
	defer db.Close()
	b, err := db.GetBoard(ctx, "S1")
	must(err)
	vs, err := db.ReportVersions(ctx, "S1")
	must(err)
	if b.Tasks[0].Uses != nil || b.Tasks[0].Used != nil || b.Findings[0].Headline != "" || len(vs) != 1 || vs[0].Uses != nil {
		t.Errorf("%+v %+v", b, vs)
	}
	_, err = db.AddTask(ctx, Task{SessionID: "S1", Title: "two", Uses: []string{"F1"}}, 0, a)
	must(err)
}

// The events read for counting have no long texts, and a page of events is
// taken from either end.
func TestEventPages(t *testing.T) {
	ctx, db := context.Background(), openTest(t)
	if err := db.CreateSession(ctx, Session{ID: "S1", Goal: "g"}, Actor{}); err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for range 6 {
		n, err := db.AppendEvent(ctx, Event{SessionID: "S1", Type: EventCommand, DataJSON: `{"id":"C1","output":"long"}`})
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, n)
	}
	evs, cut, err := db.ActivityEvents(ctx, "S1", EventCommand)
	if err != nil || cut || len(evs) != 6 || evs[0].Seq != seqs[0] || evs[0].DataJSON != `{"id":"C1"}` {
		t.Errorf("%+v %v %v", evs, cut, err)
	}
	for _, x := range []struct {
		q    EventQuery
		want []int64
		more bool
	}{
		{EventQuery{Events: 2}, seqs[4:], true},
		{EventQuery{Events: 2, Before: seqs[4]}, seqs[2:4], true},
		{EventQuery{Events: 9, Before: seqs[1]}, seqs[:1], false},
		{EventQuery{Events: 2, First: true, After: seqs[0]}, seqs[1:3], true},
		{EventQuery{Events: 5, First: true, After: seqs[3]}, seqs[4:], false},
		{EventQuery{Events: 5, First: true, After: seqs[5]}, nil, false},
	} {
		x.q.Bytes, x.q.Types = 1<<20, []string{EventCommand}
		evs, more, err := db.NewestEvents(ctx, "S1", x.q)
		var got []int64
		for _, e := range evs {
			got = append(got, e.Seq)
		}
		if err != nil || more != x.more || !slices.Equal(got, x.want) {
			t.Errorf("%+v: %v %v %v, want %v", x.q, got, more, err, x.want)
		}
	}
}
