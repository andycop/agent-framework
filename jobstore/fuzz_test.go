package jobstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
)

// fuzzWorld is a server with another job's run and session in it. Its
// scopes are of every kind and none of them owns those.
type fuzzWorld struct {
	db    *store.DB
	srv   *Server
	other string
	mu    sync.Mutex
	log   []string
}

func newFuzzWorld(f *testing.F) *fuzzWorld {
	f.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(f.TempDir(), "af.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { db.Close() })
	a := store.Actor{Agent: "test"}
	for _, err := range []error{
		db.CreateRunWith(ctx, store.Run{ID: "theirs", Task: "secret", ConfigJSON: "{}"}, store.Provenance{}),
		db.CreateRunWith(ctx, store.Run{ID: "R1", ConfigJSON: "{}"}, store.Provenance{}),
		db.CreateSession(ctx, store.Session{ID: "S-theirs", Goal: "secret"}, a),
		db.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, a),
	} {
		if err != nil {
			f.Fatal(err)
		}
	}
	w := &fuzzWorld{db: db, srv: NewServer(db, nil)}
	w.other = w.theirs(f)
	return w
}

// theirs is what no job of the fuzz test may change (a chat may act on any
// session, so it is left out for those).
func (w *fuzzWorld) theirs(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	r, err := w.db.FindRun(ctx, "theirs")
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.db.GetSession(ctx, "S-theirs")
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%+v %s %s", r, s.Goal, s.Outcome)
}

func (w *fuzzWorld) scope(kind byte, session string) *Scope {
	switch kind % 5 {
	case 0:
		return RunScope("fuzz")
	case 1:
		return ForkScope("fuzz", "R1", "")
	case 2:
		return ChatScope("fuzz", "R1").StartedBy("viewer").Records(Answer{Session: session, Decision: "D1", Answer: "a"})
	case 3:
		return StartScope("fuzz", session).StartedBy("viewer")
	}
	return RunnerScope("fuzz", session).Running()
}

// send gives a channel some bytes and closes it, and checks that the server
// is well after it. It returns what the server answered.
func (w *fuzzWorld) send(t *testing.T, scope *Scope, raw []byte) []byte {
	t.Helper()
	server, job := net.Pipe()
	done := make(chan struct{})
	w.log = nil
	go func() {
		defer close(done)
		w.srv.Serve(context.Background(), server, scope, func(f string, args ...any) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.log = append(w.log, fmt.Sprintf(f, args...))
		})
	}()
	got := make(chan []byte)
	go func() {
		var b bytes.Buffer
		b.ReadFrom(job)
		got <- b.Bytes()
	}()
	job.SetWriteDeadline(time.Now().Add(20 * time.Second))
	job.Write(raw)
	// A request in hand is answered before the end is seen.
	job.Write(ping)
	job.Close()
	out := <-got
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the server is still busy with it")
	}
	w.mu.Lock()
	lines := strings.Join(w.log, "\n")
	w.mu.Unlock()
	if strings.Contains(lines, "panicked") {
		t.Fatalf("the server panicked: %s", lines)
	}
	if len(lines) > (maxLogLines+1)*(maxLogText+200) {
		t.Fatalf("%d bytes logged", len(lines))
	}
	if now := w.theirs(t); now != w.other {
		t.Fatalf("another job's data changed:\nwas %s\nnow %s", w.other, now)
	}
	return out
}

var ping = asFrame([]byte(`{"id":1,"method":"ping"}`))

func asFrame(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

// seeds are one well formed request of every kind, with zero values and
// with the ids that exist.
func seeds(f *testing.F) (out [][]byte) {
	ids := strings.NewReplacer(`"ID":""`, `"ID":"R9"`, `"SessionID":""`, `"SessionID":"S1"`, `"RunID":""`, `"RunID":"R9"`)
	for _, name := range MethodNames() {
		t := reflect.TypeOf(methods[name].fn)
		in := make([]reflect.Value, 0, t.NumIn())
		for i := 2; i < t.NumIn(); i++ {
			v := reflect.New(t.In(i)).Elem()
			if v.Kind() == reflect.String {
				v.SetString("S1")
			}
			if v.Kind() == reflect.Slice {
				v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			}
			in = append(in, v)
		}
		raw, fixes, err := encodeValues(in)
		if err != nil {
			f.Fatal(name, err)
		}
		b, err := json.Marshal(request{ID: 1, Method: name, Args: raw, Fix: fixes})
		if err != nil {
			f.Fatal(name, err)
		}
		out = append(out, b, []byte(ids.Replace(string(b))))
	}
	return out
}

// FuzzFrames sends any bytes at all on a channel.
func FuzzFrames(f *testing.F) {
	w := newFuzzWorld(f)
	for i, s := range seeds(f) {
		f.Add(byte(i), asFrame(s))
	}
	f.Add(byte(0), []byte{})
	f.Add(byte(0), []byte{0xff, 0xff, 0xff, 0xff, 1})
	f.Add(byte(0), []byte{0, 0x40, 0, 0})
	f.Fuzz(func(t *testing.T, kind byte, raw []byte) { w.send(t, w.scope(kind, "S1"), raw) })
}

// FuzzRequest sends any text as one request, after a request that gives the
// job a run of its own. Every input has a session of its own, which it calls
// S1: one that an earlier input ended would refuse everything.
func FuzzRequest(f *testing.F) {
	w := newFuzzWorld(f)
	for i, s := range seeds(f) {
		for k := range 5 {
			if (i+k)%2 == 0 {
				f.Add(byte(k), string(s))
			}
		}
	}
	n := 0
	f.Fuzz(func(t *testing.T, kind byte, body string) {
		if len(body) > maxRequest {
			return
		}
		n++
		sess := fmt.Sprintf("S%d-", os.Getpid()) + strconv.Itoa(n)
		if err := w.db.CreateSession(context.Background(), store.Session{ID: sess, Goal: "g", Draft: kind%5 == 3}, store.Actor{Agent: "test"}); err != nil {
			t.Fatal(err)
		}
		body = strings.ReplaceAll(body, "S1", sess)
		own := fmt.Sprintf(`{"id":7,"method":"CreateRunWith","args":[{"ID":"own-%d","SessionID":%q},{}]}`, time.Now().UnixNano(), map[bool]string{true: sess}[kind%5 == 4])
		out := w.send(t, w.scope(kind, sess), append(asFrame([]byte(own)), asFrame([]byte(body))...))
		if kind%5 != 2 && bytes.Contains(out, []byte("secret")) && !strings.Contains(body, "secret") {
			t.Fatalf("another job's data was answered: %.300s", out)
		}
	})
}
