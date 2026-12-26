package serve

// What a hostile job may have left in the database: the pages, the lists and
// the settling of budgets read it without running out of memory.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
)

// heapPeak runs f and returns how far the heap in use rose above where it
// began.
func heapPeak(f func()) uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base, peak := m.HeapAlloc, atomic.Uint64{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak.Store(max(peak.Load(), m.HeapAlloc))
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	return max(peak.Load(), base) - base
}

func open(t *testing.T, path string) *store.DB {
	t.Helper()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const pageCeiling = 150 << 20

// A session full of the largest events a runner may append opens, and shows
// the newest of them.
func TestAHostileSessionOpens(t *testing.T) {
	_, h, path := newWriteServer(t)
	w, ctx := open(t, path), context.Background()
	must(t, w.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	big, _ := json.Marshal(map[string]string{"x": strings.Repeat("x", 255<<10)})
	var last int64
	for range 1000 {
		seq, err := w.AppendEvent(ctx, store.Event{SessionID: "S1", Agent: "planner", Type: "note", DataJSON: string(big)})
		must(t, err)
		last = seq
	}
	var code int
	var body []byte
	grew := heapPeak(func() {
		rec := do(h, http.MethodGet, "/api/board/sessions/S1", testHost)
		code, body = rec.Code, rec.Body.Bytes()
	})
	t.Logf("a session of 250 MiB of events: %d, %d MiB, and the heap grew by %d MiB", code, len(body)>>20, grew>>20)
	if grew > pageCeiling {
		t.Errorf("the heap grew by %d MiB", grew>>20)
	}
	var out struct {
		Events []struct {
			Seq int64 `json:"seq"`
		} `json:"events"`
		Truncated bool `json:"events_truncated"`
	}
	if err := json.Unmarshal(body, &out); code != http.StatusOK || err != nil {
		t.Fatalf("the page = %d %.200s %v", code, body, err)
	}
	if n := len(out.Events); n == 0 || out.Events[n-1].Seq != last || !out.Truncated {
		t.Errorf("%d events shown, truncated %v, not up to the last", n, out.Truncated)
	}
}

// Names of a megabyte (recorded before they were capped) are clipped in
// every list that reads many runs or groups, and in settling a job.
func TestListsClipWhatTheyRead(t *testing.T) {
	s, h, path, _ := limitServer(t)
	w, ctx := open(t, path), context.Background()
	big := strings.Repeat("x", 1<<20)
	spec, _ := json.Marshal(map[string]string{"x": big})
	for i := range 250 {
		must(t, w.CreateRun(ctx, store.Run{ID: fmt.Sprintf("B%d", i), StartedAt: time.Now(), Model: big, Policy: "none"}))
		must(t, w.CreateGroup(ctx, store.Group{ID: fmt.Sprintf("G%d", i), CreatedAt: time.Now(), Label: "g", ParentRunID: "run1", SpecJSON: string(spec)}))
	}
	for what, f := range map[string]func(){
		"/api/runs":           func() { getOK(t, h, "/api/runs?limit=1000") },
		"/api/groups":         func() { getOK(t, h, "/api/groups") },
		"/api/goals":          func() { getOK(t, h, "/api/goals") },
		"/api/launch/changes": func() { getOK(t, h, "/api/launch/changes") },
		"settling a job": func() {
			s.limits.mu.Lock()
			defer s.limits.mu.Unlock()
			s.limits.pending = &reservation{jobID: "none-such", started: time.Now().Add(-time.Minute), amount: amount{calls: 1}}
			s.settleLocked(ctx)
			if s.limits.pending != nil {
				t.Error("not settled")
			}
		},
	} {
		grew := heapPeak(f)
		t.Logf("%s grew the heap by %d MiB", what, grew>>20)
		if grew > 60<<20 {
			t.Errorf("%s grew the heap by %d MiB", what, grew>>20)
		}
	}
}

func getOK(t *testing.T, h http.Handler, target string) *json.RawMessage {
	t.Helper()
	rec := do(h, http.MethodGet, target, testHost)
	if rec.Code != http.StatusOK {
		t.Errorf("GET %s = %d %.200s", target, rec.Code, rec.Body)
	}
	b := json.RawMessage(rec.Body.Bytes())
	return &b
}

// Whatever a page does not clip is refused past a limit, with a message,
// and the server is well after it.
func TestAPageLoadsOnlySoMuch(t *testing.T) {
	_, h, path := newWriteServer(t)
	w, ctx := open(t, path), context.Background()
	must(t, w.CreateSession(ctx, store.Session{ID: "S1", Goal: "g"}, store.Actor{}))
	big := strings.Repeat("x", 1<<20)
	for range 150 {
		_, err := w.PostFinding(ctx, store.Finding{SessionID: "S1", Text: big}, store.Actor{})
		must(t, err)
	}
	var code int
	grew := heapPeak(func() { code = do(h, http.MethodGet, "/api/board/sessions/S1", testHost).Code })
	t.Logf("150 findings of 1 MiB: %d, and the heap grew by %d MiB", code, grew>>20)
	if code != http.StatusInternalServerError || grew > pageCeiling {
		t.Errorf("the page = %d, and the heap grew by %d MiB", code, grew>>20)
	}
	getOK(t, h, "/api/board/sessions")
}
