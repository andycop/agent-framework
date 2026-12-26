// Package jobtest connects a job store client to a server in one process,
// for tests.
package jobtest

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/store"
)

// Connect returns the store a job with this scope would use, served from db
// over a real socket pair until the test ends.
func Connect(tb testing.TB, db *store.DB, scope *jobstore.Scope) *jobstore.Client {
	tb.Helper()
	c, _ := ConnectConn(tb, db, scope, tb.Logf)
	return c
}

// ConnectConn is Connect with the server's end of the channel, so a test can
// close it, and the server's log.
func ConnectConn(tb testing.TB, db *store.DB, scope *jobstore.Scope, logf func(string, ...any)) (*jobstore.Client, io.Closer) {
	tb.Helper()
	conn, server := Raw(tb, db, scope, logf)
	c := jobstore.NewClient(conn)
	tb.Cleanup(func() { c.Close() })
	return c, server
}

// Raw is the job's end of a served channel with no client on it, for a test
// that writes the bytes itself, and the server's end.
func Raw(tb testing.TB, db *store.DB, scope *jobstore.Scope, logf func(string, ...any)) (net.Conn, io.Closer) {
	tb.Helper()
	srv := Server(tb, db)
	server, job, err := jobstore.Pair()
	if err != nil {
		tb.Skipf("no job channel here: %v", err)
	}
	conn, err := net.FileConn(job)
	job.Close()
	if err != nil {
		tb.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); srv.Serve(context.Background(), server, scope, logf) }()
	tb.Cleanup(func() { conn.Close(); <-done })
	return conn, server
}

// ConnectQuiet is Connect without the server's log.
func ConnectQuiet(tb testing.TB, db *store.DB, scope *jobstore.Scope) *jobstore.Client {
	tb.Helper()
	c, _ := ConnectConn(tb, db, scope, func(string, ...any) {})
	return c
}

// File is a client on a copy of the job's end of a channel, as the job
// inherits it.
func File(tb testing.TB, f *os.File) *jobstore.Client {
	tb.Helper()
	conn, err := net.FileConn(f)
	if err != nil {
		tb.Fatal(err)
	}
	c := jobstore.NewClient(conn)
	tb.Cleanup(func() { c.Close() })
	return c
}

var (
	mu      sync.Mutex
	servers = map[*store.DB]*jobstore.Server{}
)

// Server is the one server of db's channels in a test, as in af serve, with
// a read-only handle of its own.
func Server(tb testing.TB, db *store.DB) *jobstore.Server {
	tb.Helper()
	mu.Lock()
	defer mu.Unlock()
	if s := servers[db]; s != nil {
		return s
	}
	path, err := db.Path(context.Background())
	if err != nil {
		tb.Fatal(err)
	}
	reads, err := store.OpenReadOnly(path)
	if err != nil {
		tb.Fatal(err)
	}
	reads.SetReaders(jobstore.Readers)
	s := jobstore.NewServer(db, reads)
	servers[db] = s
	tb.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		delete(servers, db)
		reads.Close()
	})
	return s
}
