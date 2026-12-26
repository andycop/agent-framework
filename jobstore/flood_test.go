package jobstore_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

func rawFrame(body string) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	return append(b, body...)
}

// readAnswer reads one response frame, or reports that the channel ended.
func readAnswer(c net.Conn) (string, error) {
	var head [4]byte
	c.SetReadDeadline(time.Now().Add(60 * time.Second))
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(c, int64(binary.BigEndian.Uint32(head[:]))))
	return string(b), err
}

// peakHeap runs f and returns how far the heap in use rose above where it
// began.
func peakHeap(f func()) uint64 {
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
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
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
	if peak.Load() < base {
		return 0
	}
	return peak.Load() - base
}

// A second job's channel is asked throughout f and must keep answering.
func whileAnother(t *testing.T, db *store.DB, f func()) {
	t.Helper()
	other := jobtest.Connect(t, db, jobstore.RunnerScope("other", "S2").Running())
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var asked int
	var worst time.Duration
	wg.Go(func() {
		for {
			start := time.Now()
			if _, err := other.AppendEvent(context.Background(), store.Event{SessionID: "S2", Type: "note"}); err != nil {
				t.Errorf("the other job: %v", err)
				return
			}
			worst = max(worst, time.Since(start))
			asked++
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	f()
	close(stop)
	wg.Wait()
	t.Logf("the other job was answered %d times, at worst in %s", asked, worst)
	if worst > 3*time.Second {
		t.Errorf("the other job waited %s", worst)
	}
}

const memoryCeiling = 100 << 20

// Messages made to cost far more to decode than to send do not grow the
// server's memory past a ceiling, however many jobs send them at once, and
// another job is still answered.
func TestAFloodDoesNotFillMemory(t *testing.T) {
	const size = 3 << 20
	pad := func(open, item, end string) string {
		return open + item + strings.Repeat(","+item, (size-len(open)-len(end))/(len(item)+1)) + end
	}
	for name, body := range map[string]string{
		"many small rows":                     pad(`{"id":1,"method":"AppendRows","args":[[`, `{}`, `]]}`),
		"many small fixes":                    pad(`{"id":1,"method":"AppendRows","args":[[]],"fix":[`, `{}`, `]}`),
		"many small arguments":                pad(`{"id":1,"method":"GetBoard","args":[`, `0`, `]}`),
		"many rows on a method not for a run": pad(`{"id":1,"method":"CreateSession","args":[{},{},[`, `{}`, `]]}`),
		"many config keys":                    pad(`{"id":1,"method":"MergeRunConfig","args":["R1",{"a":[`, `0`, `]}]}`),
		"as many small rows as allowed":       `{"id":1,"method":"AppendRows","args":[[{}` + strings.Repeat(",{}", 49_000) + `]]}`,
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := world(t)
			whileAnother(t, db, func() {
				grew := peakHeap(func() {
					var wg sync.WaitGroup
					for i := range 6 {
						c, _ := jobtest.Raw(t, db, jobstore.RunScope(fmt.Sprintf("run %d", i)), func(string, ...any) {})
						wg.Go(func() {
							if _, err := c.Write(rawFrame(body)); err != nil {
								return
							}
							readAnswer(c)
						})
					}
					wg.Wait()
				})
				t.Logf("6 requests of %d KiB grew the heap by %d MiB", len(body)>>10, grew>>20)
				if grew > memoryCeiling {
					t.Errorf("the heap grew by %d MiB", grew>>20)
				}
			})
		})
	}
}

// One request near the old limit is turned away by its length alone.
func TestAHugeRequestIsNotRead(t *testing.T) {
	db, _ := world(t)
	whileAnother(t, db, func() {
		grew := peakHeap(func() {
			c, _ := jobtest.Raw(t, db, jobstore.RunScope("run"), func(string, ...any) {})
			c.SetWriteDeadline(time.Now().Add(20 * time.Second))
			c.Write(binary.BigEndian.AppendUint32(nil, 60<<20))
			chunk := bytes.Repeat([]byte(" "), 1<<20)
			for range 60 {
				if _, err := c.Write(chunk); err != nil {
					break
				}
			}
		})
		t.Logf("the heap grew by %d MiB", grew>>20)
		if grew > 20<<20 {
			t.Errorf("the heap grew by %d MiB for a request of 60 MiB", grew>>20)
		}
	})
}

// What a job stored, a little at a time, is not read back into memory all at
// once.
func TestABigAnswerIsRefused(t *testing.T) {
	db, _ := world(t)
	ctx := context.Background()
	chat := jobtest.Connect(t, db, jobstore.ChatScope("chat", ""))
	must(t, chat.CreateRunWith(ctx, store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{}))
	text := strings.Repeat("x", 1<<20)
	for i := range 80 {
		must(t, chat.AppendRows(ctx, ledger.Row{RunID: "N1", Seq: i + 1, ID: fmt.Sprintf("r%d", i), Kind: "text", Role: "user", Block: textBlock(text)}))
	}
	for i := range 80 {
		data, _ := json.Marshal(text)
		_, err := db.AppendEvent(ctx, store.Event{SessionID: "S1", RunID: "N1", Type: "note", DataJSON: string(data)})
		must(t, err)
		_ = i
	}
	runner := jobtest.Connect(t, db, jobstore.RunnerScope("runner", "S1").Running())
	whileAnother(t, db, func() {
		for what, read := range map[string]func() error{
			"Rows":          func() error { _, err := chat.Rows(ctx, "N1"); return err },
			"RunEvents":     func() error { _, err := chat.RunEvents(ctx, "N1", 1000); return err },
			"Snapshot":      func() error { _, err := runner.Snapshot(ctx, "S1", 1); return err },
			"SessionEvents": func() error { _, err := runner.SessionEvents(ctx, "S1", 0, 10000); return err },
			"SessionEventsOfTypes": func() error {
				_, err := runner.SessionEventsOfTypes(ctx, "S1", 0, 10000, "note")
				return err
			},
		} {
			var err error
			grew := peakHeap(func() { err = read() })
			t.Logf("%s of 80 MiB grew the heap by %d MiB: %.120v", what, grew>>20, err)
			if err == nil || grew > memoryCeiling {
				t.Errorf("%s of 80 MiB grew the heap by %d MiB (%.80v)", what, grew>>20, err)
			}
		}
	})
}

// A job that starts a message and stops, or never reads its answers, holds
// up nobody else.
func TestAStalledJobHoldsNobodyUp(t *testing.T) {
	db, _ := world(t)
	whileAnother(t, db, func() {
		for i := range 20 {
			c, _ := jobtest.Raw(t, db, jobstore.RunScope(fmt.Sprintf("run %d", i)), func(string, ...any) {})
			c.Write(binary.BigEndian.AppendUint32(nil, 1<<20))
			c.Write([]byte(`{"id":1,`))
		}
		for i := range 5 {
			c, _ := jobtest.Raw(t, db, jobstore.RunnerScope(fmt.Sprintf("runner %d", i), "S1").Running(), func(string, ...any) {})
			go func() {
				for {
					if _, err := c.Write(rawFrame(`{"id":1,"method":"GetBoard","args":["S1"]}`)); err != nil {
						return
					}
				}
			}()
		}
		big := jobtest.Connect(t, db, jobstore.RunScope("big"))
		must(t, big.CreateRunWith(context.Background(), store.Run{ID: "N1", StartedAt: time.Now()}, store.Provenance{}))
		must(t, big.AppendRows(context.Background(), ledger.Row{RunID: "N1", Seq: 1, ID: "r1", Kind: "text", Role: "user", Block: textBlock(strings.Repeat("x", 1<<20))}))
		time.Sleep(200 * time.Millisecond)
	})
}

func textBlock(s string) llm.ContentBlock { return llm.ContentBlock{Type: llm.BlockText, Text: s} }
