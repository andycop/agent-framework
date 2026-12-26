package jobstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
)

// MethodNames is the request set, for the tests outside the package.
func MethodNames() []string {
	var out []string
	for name := range methods {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// Each request does the store method of its own name, and those marked as
// only reading do only that: they are given a handle that cannot write.
func TestEachRequestIsItsMethod(t *testing.T) {
	db := reflect.TypeFor[*store.DB]()
	for name, m := range methods {
		want, ok := db.MethodByName(name)
		if !ok || reflect.TypeOf(m.fn) != want.Type || runtime.FuncForPC(reflect.ValueOf(m.fn).Pointer()).Name() != "github.com/andycop/agent-framework/store.(*DB)."+name {
			t.Errorf("%s does %s", name, runtime.FuncForPC(reflect.ValueOf(m.fn).Pointer()).Name())
		}
		if m.kinds == 0 || m.check == nil {
			t.Errorf("%s has no job or no check", name)
		}
		if m.late && m.kinds&KindRunner == 0 || m.read && m.late {
			t.Errorf("%s is marked late", name)
		}
	}
}

// Every error package store exports travels by name, so errors.Is works in a
// job as it does with the database.
func TestEveryStoreErrorTravels(t *testing.T) {
	files, err := filepath.Glob("../store/*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	re := regexp.MustCompile(`(?m)^(?:var )?\s*(Err[A-Z]\w*)\s*=`)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			n++
			if sentinels[m[1]] == nil {
				t.Errorf("%s (%s) does not travel", m[1], f)
			}
		}
	}
	if n < 10 {
		t.Errorf("found only %d errors", n)
	}
	for name, s := range sentinels {
		if err := toWireError(errors.Join(errors.New("x"), s)).err(); !errors.Is(err, s) || errors.Is(err, io.EOF) {
			t.Errorf("%s lost on the way", name)
		}
	}
}

// serve starts a server on a pipe and returns the job's raw end.
func serve(t *testing.T, scope *Scope) (net.Conn, *bytes.Buffer) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "af.db"))
	if err != nil {
		t.Fatal(err)
	}
	server, job := net.Pipe()
	log := &bytes.Buffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewServer(db, nil).Serve(context.Background(), server, scope, func(f string, args ...any) { log.WriteString(f) })
	}()
	t.Cleanup(func() { job.Close(); <-done; db.Close() })
	job.SetDeadline(time.Now().Add(10 * time.Second))
	return job, log
}

func ask(t *testing.T, conn net.Conn, q request) response {
	t.Helper()
	if err := writeFrame(conn, q, maxRequest); err != nil {
		t.Fatal(err)
	}
	var r response
	if err := readFrame(conn, &r, maxResponse); err != nil {
		t.Fatal(err)
	}
	return r
}

// A job can send anything. The server answers what is a request with an
// error and goes on, and closes the channel on what is not.
func TestBadRequests(t *testing.T) {
	conn, _ := serve(t, RunScope("job"))
	raw := func(s ...string) (out []json.RawMessage) {
		for _, x := range s {
			out = append(out, json.RawMessage(x))
		}
		return out
	}
	for i, q := range []request{
		{Method: "Exec", Args: raw(`"DELETE FROM runs"`)},
		{Method: "ListSessions", Args: raw(`1`, `2`)},
		{Method: ""},
		{Method: "FinishRun"},
		{Method: "FinishRun", Args: raw(`1`, `2`, `3`, `4`, `5`)},
		{Method: "SetServedModel", Args: raw(`"x"`, `["a"]`), Fix: []fix{{I: 99, B: []byte("x")}}},
		{Method: "AppendRows", Args: raw(`[{"Row":{},"Block":"not json"}]`)},
		{Method: "CreateRunWith", Args: raw(`{}`, `{}`)},
	} {
		q.ID = uint64(i + 1)
		if r := ask(t, conn, q); r.ID != q.ID || r.Error == nil {
			t.Errorf("%q: %+v", q.Method, r)
		}
	}
	if r := ask(t, conn, request{ID: 99, Method: "CreateRunWith", Args: raw(`{"ID":"R1"}`, `{}`)}); r.Error != nil {
		t.Errorf("a good request after them: %+v", r.Error)
	}
	frameOf := func(b []byte) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) }
	values := func(n int) []byte {
		return []byte(`{"id":1,"method":"AppendRows","args":[[{}` + strings.Repeat(",{}", n-1) + `]]}`)
	}
	for name, msg := range map[string][]byte{
		"a length over the limit": binary.BigEndian.AppendUint32(nil, maxRequest+1),
		"not JSON":                append(binary.BigEndian.AppendUint32(nil, 3), "abc"...),
		"JSON of another shape":   frameOf([]byte(`[1,2,3]`)),
		"no message":              frameOf(nil),
		"too many values":         frameOf(values(maxValues)),
	} {
		conn, log := serve(t, RunScope("job"))
		conn.Write(msg)
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("%s: %v, want the channel closed", name, err)
		}
		if !strings.Contains(log.String(), "job store") {
			t.Errorf("%s: nothing logged", name)
		}
	}
	// A large message inside the limits is a request like any other.
	conn, _ = serve(t, RunScope("job"))
	go conn.Write(frameOf(values(maxValues/2 - 10)))
	var r response
	if err := readFrame(conn, &r, maxResponse); err != nil || r.Error == nil {
		t.Errorf("a large request: %+v %v", r, err)
	}
	if r := ask(t, conn, request{ID: 2, Method: "CreateRunWith", Args: raw(`{"ID":"R1"}`, `{}`)}); r.Error != nil {
		t.Errorf("a good request after it: %+v", r.Error)
	}
	// One that stops half way ends with its sender, and is not applied.
	conn, _ = serve(t, RunScope("job"))
	half := frameOf([]byte(`{"id":1,"method":"CreateRunWith","args":[{"ID":"R1"},{}]}`))
	conn.Write(half[:len(half)-5])
	conn.Close()
}

// A fault in handling one request is answered, logged, and the end of it:
// also one in the middle of a write, on the database's only connection.
func TestAPanicIsContained(t *testing.T) {
	methods["testPanic"] = method{fn: (*store.DB).FinishRun, kinds: anyKind, check: func(*call) error { panic("boom") }}
	methods["testPanicInWrite"] = method{kinds: anyKind, check: func(*call) error { return nil },
		fn: func(db *store.DB, ctx context.Context) error {
			if err := db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}); err != nil {
				return err
			}
			// The first record read inside the transaction.
			return db.FinishSession(store.WithReadMeter(ctx, func(int) error { panic("boom") }), "S1", "x", "", store.Actor{})
		}}
	defer delete(methods, "testPanic")
	defer delete(methods, "testPanicInWrite")
	conn, log := serve(t, RunScope("job"))
	q := request{ID: 1, Method: "testPanic", Args: []json.RawMessage{[]byte(`"a"`), []byte(`"2001-01-01T00:00:00Z"`), []byte(`""`), []byte(`""`), []byte(`""`)}}
	if r := ask(t, conn, q); r.Error == nil || strings.Contains(r.Error.Text, "boom") {
		t.Errorf("%+v", r.Error)
	}
	if r := ask(t, conn, request{ID: 2, Method: "testPanicInWrite"}); r.Error == nil || !strings.Contains(r.Error.Text, "could not handle") {
		t.Errorf("%+v", r.Error)
	}
	if r := ask(t, conn, request{ID: 3, Method: "CreateRunWith", Args: []json.RawMessage{[]byte(`{"ID":"R1"}`), []byte(`{}`)}}); r.ID != 3 || r.Error != nil {
		t.Errorf("a write after it: %+v", r.Error)
	}
	if strings.Count(log.String(), "job store") != 2 {
		t.Errorf("log %q", log)
	}
}

// A server that never answers does not hang the job.
func TestNoAnswerBreaksTheChannel(t *testing.T) {
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	defer func() { callTimeout = old }()
	server, job := net.Pipe()
	defer server.Close()
	go io.Copy(io.Discard, server)
	c := NewClient(job)
	if err := c.FinishRun(context.Background(), "R1", time.Now(), "", "", ""); !errors.Is(err, ErrServerGone) {
		t.Errorf("no answer: %v", err)
	}
	// Nor does one that does not even read.
	server2, job2 := net.Pipe()
	defer server2.Close()
	if err := NewClient(job2).FinishRun(context.Background(), "R1", time.Now(), "", "", ""); !errors.Is(err, ErrServerGone) {
		t.Errorf("nothing read: %v", err)
	}
}
