package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/box"
)

// fakeBox runs nothing and keeps what it was asked, in order.
type fakeBox struct {
	mu    sync.Mutex
	calls []string
	cmds  []box.Command
	exec  func(context.Context, box.Command) (box.Result, error)
}

func (f *fakeBox) note(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeBox) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeBox) Prepare(_ context.Context, p box.Place) error {
	f.note("prepare %s %s %s", p.Session, p.Worker, p.Folder)
	return nil
}

func (f *fakeBox) Exec(ctx context.Context, c box.Command) (box.Result, error) {
	f.note("exec %s %s %s %s: %s", c.Session, c.Worker, c.Folder, c.Job, c.Shell)
	f.mu.Lock()
	f.cmds = append(f.cmds, c)
	exec := f.exec
	f.mu.Unlock()
	if exec != nil {
		return exec(ctx, c)
	}
	return box.Result{Output: "ok\n", Bytes: 3, Took: 5 * time.Millisecond}, nil
}

func (f *fakeBox) End(_ context.Context, session, worker, job string) error {
	f.note("end %s %s %s", session, worker, job)
	return nil
}

func (f *fakeBox) Flush(_ context.Context, session string) error {
	f.note("flush %s", session)
	return nil
}

func (f *fakeBox) Status(context.Context) (box.Status, error) { return box.Status{}, nil }

func boxDB(t *testing.T, settings string) (*DB, *fakeBox) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fakeBox{}
	db.UseBox(f, "/corpus")
	boxSession1(t, db, "S1", settings)
	return db, f
}

func boxSession1(t *testing.T, db *DB, id, settings string) {
	t.Helper()
	ctx, a := context.Background(), Actor{Agent: "planner"}
	if err := db.CreateSession(ctx, Session{ID: id, Goal: "g", ConfigJSON: `{"root":"/corpus/proj","box":` + settings + `}`}, a); err != nil {
		t.Fatal(err)
	}
	if err := db.StartSession(ctx, id, nil, a); err != nil {
		t.Fatal(err)
	}
	for _, task := range []Task{{SessionID: id, Title: "all"}, {SessionID: id, Title: "part", Scope: "sub/dir"}} {
		if _, err := db.AddTask(ctx, task, 0, a); err != nil {
			t.Fatal(err)
		}
	}
}

func command(t *testing.T, db *DB, id, task, shell string, seconds int) CommandOutcome {
	t.Helper()
	n, err := db.StartCommand(context.Background(), id, task, shell, seconds, worker)
	if err != nil {
		t.Fatal(err)
	}
	for range 1000 {
		out, done, err := db.CommandResult(context.Background(), id, n)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return out
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("no result")
	return CommandOutcome{}
}

func TestCommandsAreRecorded(t *testing.T) {
	ctx := context.Background()
	db, f := boxDB(t, `{"enabled":true,"timeout_seconds":90}`)
	if out := command(t, db, "S1", "T1", "ls -l", 0); out.Output != "ok\n" || out.ID != "C1" || out.Refused+out.Failed != "" {
		t.Errorf("%+v", out)
	}
	f.exec = func(_ context.Context, c box.Command) (box.Result, error) {
		switch c.Shell {
		case "slow":
			return box.Result{ExitCode: 137, TimedOut: true, Took: c.Timeout}, nil
		case "huge":
			return box.Result{ExitCode: 0}, box.Error("the box has no room for another process")
		}
		return box.Result{ExitCode: 2, Output: strings.Repeat("x", 9000) + "end", Bytes: 9003}, nil
	}
	command(t, db, "S1", "T2", "make "+strings.Repeat("y", 3000), 5)
	command(t, db, "S1", "T1", "slow", 9999)
	command(t, db, "S1", "T1", "huge", 0)
	command(t, db, "S1", "T1", "  ", 0)
	// The folder is the session's, or the part of it the task is confined to;
	// the time is the session's limit at most.
	var got []string
	for _, c := range f.cmds {
		got = append(got, fmt.Sprintf("%s %s %s %s", c.Folder, c.Worker, c.Job, c.Timeout))
	}
	if want := []string{"proj worker-1 T1 1m30s", "proj/sub/dir worker-1 T2 5s", "proj worker-1 T1 1m30s", "proj worker-1 T1 1m30s"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	u, err := db.SessionCommands(ctx, "S1")
	if want := (CommandUse{Enabled: true, Max: 200, Timeout: 90, Sent: 4, OK: 1, Nonzero: 1, TimedOut: 1, Refused: 1, Failed: 1}); err != nil || u != want || u.All() != 5 {
		t.Errorf("%+v %v", u, err)
	}
	cs, err := db.Commands(ctx, "S1", 0)
	if err != nil || len(cs) != 5 {
		t.Fatalf("%+v %v", cs, err)
	}
	if c := cs[0]; c.ID != "C1" || c.Agent != "worker-1" || c.TaskID != "T1" || c.RunID != "run-1" || c.Command != "ls -l" || c.Output != "ok\n" || c.Bytes != 3 || c.MS != 5 || !c.Sent || c.At.IsZero() {
		t.Errorf("%+v", c)
	}
	if c := cs[1]; c.ExitCode != 2 || c.Bytes != 9003 || len(c.Command) != commandText+3 || len(c.Output) > commandKept+60 || !strings.HasSuffix(c.Output, "end") || !strings.Contains(c.Output, "bytes not kept here") {
		t.Errorf("%+v", c)
	}
	if !cs[2].TimedOut || cs[3].Failed == "" || cs[4].Refused == "" || cs[4].Sent {
		t.Errorf("%+v", cs[2:])
	}
	if cs, _ := db.Commands(ctx, "S1", 2); len(cs) != 2 || cs[1].ID != "C5" {
		t.Errorf("the newest two: %+v", cs)
	}
	if rs, _ := db.Refusals(ctx, "S1", 9); len(rs) != 1 || rs[0].Method != EventCommand || rs[0].Agent != "worker-1" || !strings.Contains(rs[0].Reason, "empty") {
		t.Errorf("%+v", rs)
	}
}

func TestCommandsRefused(t *testing.T) {
	ctx := context.Background()
	db, f := boxDB(t, `{}`)
	if out := command(t, db, "S1", "T1", "ls", 0); !strings.Contains(out.Refused, "may not run commands") {
		t.Errorf("not enabled: %+v", out)
	}
	boxSession1(t, db, "S2", `{"enabled":true,"max_commands":2}`)
	for i := range 4 {
		if out := command(t, db, "S2", "", "ls", 0); (out.Refused != "") != (i >= 2) || i >= 2 && !strings.Contains(out.Refused, "all of its 2 commands") {
			t.Errorf("command %d: %+v", i, out)
		}
	}
	boxSession1(t, db, "S3", `{"enabled":true,"max_commands":999999,"timeout_seconds":999999}`)
	if u, _ := db.SessionCommands(ctx, "S3"); u.Max != box.MaxCommandsCeiling || u.Timeout != 600 {
		t.Errorf("the ceilings: %+v", u)
	}
	f.exec = func(context.Context, box.Command) (box.Result, error) { return box.Result{}, box.ErrUnreachable }
	if out := command(t, db, "S3", "", "ls", 0); !strings.Contains(out.Refused, "could not be reached") {
		t.Errorf("unreachable: %+v", out)
	}
	if u, _ := db.SessionCommands(ctx, "S3"); u.Sent != 0 || u.Refused != 1 {
		t.Errorf("one that was not run counts: %+v", u)
	}
	for id, n := range map[string]int{"S1": 1, "S2": 2, "S3": 1} {
		if rs, _ := db.Refusals(ctx, id, 9); len(rs) != n {
			t.Errorf("refusals of %s: %+v", id, rs)
		}
	}
	if n := len(f.cmds); n != 3 {
		t.Errorf("%d commands reached the box", n)
	}
	other, err := Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	boxSession1(t, other, "S1", `{"enabled":true}`)
	if _, err := other.StartCommand(ctx, "S1", "", "ls", 0, worker); !errors.Is(err, ErrNoBox) {
		t.Errorf("no box: %v", err)
	}
	if err := other.FlushBox(ctx, "S1", 1); err != nil {
		t.Error(err)
	}
}

func TestBoxFolder(t *testing.T) {
	for _, c := range [][4]string{{"/corpus", "/corpus/a/b", "", "a/b"}, {"/corpus", "/corpus", "", "."}, {"/corpus", "/corpus", "x/y.go", "x/y.go"}, {"/corpus", "/corpus/a", "x", "a/x"},
		{"/corpus", "/corpus/../etc", "", ""}, {"/corpus", "/corpus2", "", ""}, {"/corpus", "", "", ""}, {"", "/corpus", "", ""}, {"/corpus", "/corpus/a", "../b", ""}, {"/corpus", "/corpus/a", "/etc", ""}, {"/corpus", "a", "", ""}} {
		if got, err := boxFolder(c[0], c[1], c[2]); got != c[3] || (err != nil) != (c[3] == "") {
			t.Errorf("%q: %q %v", c, got, err)
		}
	}
}

func TestFlushBox(t *testing.T) {
	ctx := context.Background()
	db, f := boxDB(t, `{"enabled":true}`)
	command(t, db, "S1", "T1", "ls", 0)
	if err := db.EndCommands(ctx, "S1", "T1", worker); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EndCommands(ctx, "S1", "T2", worker), db.EndCommands(ctx, "S9", "T1", worker)); err != nil {
		t.Fatal(err)
	}
	db.box.wg.Wait()
	// The end comes while a command runs: it is stopped, and recorded.
	f.exec = func(ctx context.Context, _ box.Command) (box.Result, error) {
		<-ctx.Done()
		return box.Result{}, ctx.Err()
	}
	if _, err := db.StartCommand(ctx, "S1", "T1", "sleep 9", 0, worker); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EndSession(ctx, "S1", "stopped", "", Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.FlushBox(ctx, "S1", 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.FlushBox(ctx, "S1", 2); err != nil {
		t.Fatal(err)
	}
	if u, _ := db.SessionCommands(ctx, "S1"); u.Failed != 1 || u.OK != 1 {
		t.Errorf("%+v", u)
	}
	// A follow-on goal has files of its own, whatever comes late of the first.
	f.exec = nil
	if _, err := db.AddGoal(ctx, "S1", "more", "Andy", "", Actor{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartNextGoal(ctx, "S1", "Andy", Actor{}); err != nil {
		t.Fatal(err)
	}
	command(t, db, "S1", "", "ls", 0)
	if err := errors.Join(db.FlushBox(ctx, "S1", 1), db.FlushBox(ctx, "S1", 2)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range f.seen() {
		if !strings.HasPrefix(c, "exec") {
			got = append(got, c)
		}
	}
	if want := []string{"prepare S1 worker-1 proj", "end S1 worker-1 T1", "prepare S1 worker-1 proj", "flush S1", "prepare S1.goal2 worker-1 proj", "flush S1.goal2"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

// A session whose runner died before its end can be taken up again.
func TestFlushBoxOfAnOpenSession(t *testing.T) {
	db, f := boxDB(t, `{"enabled":true}`)
	command(t, db, "S1", "", "ls", 0)
	if err := db.FlushBox(context.Background(), "S1", 1); err != nil {
		t.Fatal(err)
	}
	command(t, db, "S1", "", "pwd", 0)
	if got := f.seen(); len(got) != 5 || got[2] != "flush S1" || got[3] != "prepare S1 worker-1 proj" {
		t.Errorf("%q", got)
	}
}

// With box.keep the files stay and what still runs is stopped.
func TestFlushBoxKeeps(t *testing.T) {
	ctx := context.Background()
	db, f := boxDB(t, `{"enabled":true,"keep":true}`)
	command(t, db, "S1", "T1", "ls", 0)
	if _, err := db.EndSession(ctx, "S1", "stopped", "", Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	if err := db.FlushBox(ctx, "S1", 1); err != nil {
		t.Fatal(err)
	}
	if got := f.seen(); !slices.Equal(got, []string{"prepare S1 worker-1 proj", "exec S1 worker-1 proj T1: ls", "end S1 worker-1 T1"}) {
		t.Errorf("%q", got)
	}
	if _, err := db.StartCommand(ctx, "S1", "T1", "ls", 0, worker); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("a command after the end: %v", err)
	}
}
