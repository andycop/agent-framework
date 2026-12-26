package board

import (
	"context"
	"sync"

	"github.com/andycop/agent-framework/store"
)

// callRecorder keeps each agent's model-call state (store.SetAgentCall:
// in a call, queued for a slot, neither) for the viewer, off the call
// path: set only notes the latest state, and one goroutine writes what is
// new, so a model call never waits for a database write and a burst of
// changes costs one write per agent. The calls made on a task go the same way.
type callRecorder struct {
	db      store.JobStore
	session string

	mu      sync.Mutex
	pending map[string]callEntry
	used    map[string]int // task id -> model calls made on it in all
	kick    chan struct{}
	done    chan struct{}
}

type callEntry struct{ run, state string }

func newCallRecorder(db store.JobStore, session string) *callRecorder {
	return &callRecorder{db: db, session: session, pending: map[string]callEntry{}, used: map[string]int{}, kick: make(chan struct{}, 1), done: make(chan struct{})}
}

// set notes an agent's call state in its run.
func (c *callRecorder) set(agent, run, state string) {
	c.mu.Lock()
	c.pending[agent] = callEntry{run, state}
	c.mu.Unlock()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// setUsed notes how many model calls a task's runs have made.
func (c *callRecorder) setUsed(taskID string, n int) {
	c.mu.Lock()
	c.used[taskID] = max(c.used[taskID], n)
	c.mu.Unlock()
}

// run writes noted states until ctx ends, then writes what is left.
func (c *callRecorder) run(ctx context.Context) {
	defer close(c.done)
	for {
		select {
		case <-c.kick:
			c.flush()
		case <-ctx.Done():
			c.flush()
			return
		}
	}
}

func (c *callRecorder) flush() {
	c.mu.Lock()
	batch := c.pending
	c.pending = map[string]callEntry{}
	used := c.used
	c.used = map[string]int{}
	c.mu.Unlock()
	for agent, e := range batch {
		// A failed write only leaves the viewer's display behind.
		c.db.SetAgentCall(context.Background(), c.session, agent, e.run, e.state)
	}
	for id, n := range used {
		// The run's end writes the final figure (runWorker).
		c.db.SetTaskCallsUsed(context.Background(), c.session, id, n)
	}
}
