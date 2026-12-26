package serve

import (
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The peer check through an injected lookup: a change from another local
// user, or one whose user cannot be found, is refused even with the token
// and the right origin; reads are not affected.
func TestPeerUIDCheck(t *testing.T) {
	s, h, _ := newWriteServer(t)
	good := []reqOpt{withHeader("Origin", testOrigin)}
	var gotLocal, gotRemote *net.TCPAddr
	s.peerUID = func(local, remote *net.TCPAddr) (int, error) {
		gotLocal, gotRemote = local, remote
		return os.Getuid(), nil
	}
	if rec := send(h, http.MethodPost, echoPath, "{}", good...); rec.Code != http.StatusOK {
		t.Fatalf("same user = %d %s", rec.Code, rec.Body.String())
	}
	// The lookup is asked about this connection: our end and the client's.
	if gotLocal.String() != testAddr.String() || gotRemote.String() != "192.0.2.1:1234" {
		t.Errorf("lookup got local %v remote %v", gotLocal, gotRemote)
	}
	s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return os.Getuid() + 1, nil }
	rec := send(h, http.MethodPost, echoPath, "{}", good...)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "another local user") {
		t.Errorf("other user = %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(h, http.MethodGet, "/api/runs", ""); rec.Code != http.StatusOK {
		t.Errorf("GET with another user's lookup = %d (reads need only the token)", rec.Code)
	}
	s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return -1, errors.New("no /proc") }
	rec = send(h, http.MethodPost, echoPath, "{}", good...)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "cannot tell which local user") {
		t.Errorf("failed lookup = %d %s", rec.Code, rec.Body.String())
	}
	// A request with no local address (not from a real listener) is refused.
	s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return os.Getuid(), nil }
	raw := rawHandler(s)
	rec = send(raw, http.MethodPost, echoPath, "{}", withHeader("Origin", testOrigin), withHeader(TokenHeader, s.token))
	if rec.Code != http.StatusForbidden {
		t.Errorf("no local address = %d %s", rec.Code, rec.Body.String())
	}
	// Without a lookup (other platforms) the token alone decides.
	s.peerUID = nil
	if rec := send(raw, http.MethodPost, echoPath, "{}", withHeader("Origin", testOrigin), withHeader(TokenHeader, s.token)); rec.Code != http.StatusOK {
		t.Errorf("no lookup = %d %s", rec.Code, rec.Body.String())
	}
}

// Stop never signals a job that has ended: its process ID may belong to
// something else by then.
func TestSignalSkipsEndedJob(t *testing.T) {
	j := &job{done: make(chan struct{})}
	called := 0
	if !j.signal(func(*exec.Cmd) { called++ }) || called != 1 {
		t.Fatal("running job not signalled")
	}
	j.mu.Lock()
	j.ended = time.Now()
	j.mu.Unlock()
	if j.signal(func(*exec.Cmd) { called++ }) || called != 1 {
		t.Fatal("ended job signalled")
	}
}
