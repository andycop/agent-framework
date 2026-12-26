package serve

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/andycop/agent-framework/store"
)

// What answering one request may load from the database. The lists and pages
// clip and page what they read; this holds for the rest, and for whatever a
// job managed to store: jobs write the records, and the server that reads
// them must not run out of memory over it.
const (
	maxPageBytes = 64 << 20
	// A request past bigPageBytes waits for one of bigPages places.
	bigPageBytes = 8 << 20
	bigPages     = 2
	bigPageWait  = 10 * time.Second
)

var (
	errPageTooLarge = errors.New("the records behind this page are over 64 MiB, more than the viewer loads at once")
	errPagesBusy    = errors.New("the viewer is busy with other large pages: try again")
)

// metered serves a request with its reads counted.
func (s *Server) metered(h http.Handler, w http.ResponseWriter, r *http.Request) {
	loaded, placed := 0, false
	defer func() {
		if placed {
			<-s.bigPages
		}
	}()
	ctx := store.WithReadMeter(r.Context(), func(n int) error {
		if loaded += n; loaded > maxPageBytes {
			return errPageTooLarge
		}
		if loaded > bigPageBytes && !placed {
			wait, cancel := context.WithTimeout(r.Context(), bigPageWait)
			defer cancel()
			select {
			case s.bigPages <- struct{}{}:
				placed = true
			case <-wait.Done():
				return errPagesBusy
			}
		}
		return nil
	})
	h.ServeHTTP(w, r.WithContext(ctx))
}
