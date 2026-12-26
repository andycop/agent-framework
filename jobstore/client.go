package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	"github.com/andycop/agent-framework/ledger"
)

// callTimeout is how long a call waits for its answer before the channel is
// taken as broken. The server answers from a local database, so only a
// server that has stopped working comes near it.
var callTimeout = 60 * time.Second

// Client is a job's store: every method is one request to the server that
// started the job. It is safe for concurrent use.
//
// A call whose context is already done is not sent. Once sent, a call waits
// for its answer even if its context ends, so the caller always knows
// whether a write was applied.
type Client struct {
	conn io.ReadWriteCloser

	wmu sync.Mutex // one message at a time on the wire

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan response
	err     error // why the channel ended
	closed  bool  // by Close, not by the server

	gone chan struct{} // closed when the server is gone
}

// NewClient starts a client on a job's end of the channel, which it owns.
func NewClient(conn io.ReadWriteCloser) *Client {
	c := &Client{conn: conn, pending: map[uint64]chan response{}, gone: make(chan struct{})}
	go c.read()
	return c
}

// Gone is closed when the server is gone, and not when the job itself
// closes the channel: a job can end then rather than at its next write.
func (c *Client) Gone() <-chan struct{} { return c.gone }

// Close ends the channel. Calls still waiting, and later ones, fail.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.end(errors.New("job store: closed"))
	return nil
}

// end records why the channel ended, once, and fails every waiting call.
func (c *Client) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	if !c.closed {
		close(c.gone)
	}
	c.conn.Close()
}

func (c *Client) read() {
	for {
		var r response
		if err := readFrame(c.conn, &r, maxResponse); err != nil {
			c.end(fmt.Errorf("%w (%v)", ErrServerGone, err))
			return
		}
		c.mu.Lock()
		ch := c.pending[r.ID]
		delete(c.pending, r.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- r // buffered
		}
	}
}

// call sends one request and decodes its results into the pointers given.
func (c *Client) call(ctx context.Context, method string, results, params []any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	vs := make([]reflect.Value, len(params))
	for i, p := range params {
		vs[i] = reflect.ValueOf(p)
	}
	raw, fixes, err := encodeValues(vs)
	if err != nil {
		return err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	if c.err != nil {
		defer c.mu.Unlock()
		return c.err
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	msg, err := frame(request{ID: id, Method: method, Args: raw, Fix: fixes}, maxRequest)
	if err != nil { // nothing sent: only this call fails
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("%s: %w", method, err)
	}
	// The timer covers the write too: closing the channel ends a write a
	// stuck server never reads.
	timer := time.AfterFunc(callTimeout, func() {
		c.end(fmt.Errorf("%w (no answer to %s within %s)", ErrServerGone, method, callTimeout))
	})
	defer timer.Stop()
	c.wmu.Lock()
	_, err = c.conn.Write(msg)
	c.wmu.Unlock()
	if err != nil {
		c.end(fmt.Errorf("%w (%v)", ErrServerGone, err))
	}
	r, ok := <-ch
	if !ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	}
	if len(r.Results) > 0 || r.Error == nil {
		if err := decodeResults(r, results); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
	}
	return r.Error.err()
}

func decodeResults(r response, results []any) error {
	types := make([]reflect.Type, len(results))
	for i, p := range results {
		types[i] = reflect.TypeOf(p).Elem()
	}
	raw := r.Results
	if raw == nil {
		raw = []json.RawMessage{}
	}
	vs, err := decodeValues(raw, r.Fix, types)
	if err != nil {
		return err
	}
	for i, p := range results {
		reflect.ValueOf(p).Elem().Set(vs[i])
	}
	return nil
}

// Rows are sent in parts of about this size, well under the server's limit
// on one request.
const (
	partBytes = 512 << 10
	partRows  = 500
)

// AppendRows implements store.JobStore. A long append (a fork's or a chat's
// whole seed) goes as several requests, in order: if one fails, the rows
// before it stay.
func (c *Client) AppendRows(ctx context.Context, rows ...ledger.Row) error {
	for start := 0; ; {
		end, size := start, 0
		for end < len(rows) && end-start < partRows && (end == start || size < partBytes) {
			b := rows[end].Block
			size += len(rows[end].Text()) + len(b.Input) + recordBytes
			end++
		}
		if err := c.appendPart(ctx, rows[start:end]); err != nil {
			return err
		}
		if start = end; start >= len(rows) {
			return nil
		}
	}
}

// recordBytes is about what a row's other fields take.
const recordBytes = 500

func (c *Client) appendPart(ctx context.Context, rows []ledger.Row) error {
	err := c.call(ctx, "AppendRows", nil, args(rows))
	if errors.Is(err, errTooLarge) && len(rows) > 1 {
		half := len(rows) / 2 // nothing was sent
		if err := c.appendPart(ctx, rows[:half]); err != nil {
			return err
		}
		return c.appendPart(ctx, rows[half:])
	}
	return err
}
