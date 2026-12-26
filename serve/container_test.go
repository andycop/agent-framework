package serve

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// In container mode the peer check is off on every platform, everything
// else holds, and a refused claim points at ./run app url instead of the
// token address (which is never printed there).
func TestContainerMode(t *testing.T) {
	s, h, _ := newWriteServer(t, func(o *Options) { o.InContainer = true })
	if s.peerUID != nil || s.PeerChecked() || !s.InContainer() {
		t.Fatalf("container mode keeps a peer check: checked=%v in=%v", s.PeerChecked(), s.InContainer())
	}
	// A write from a connection no lookup could place still needs the token
	// and the page's own origin.
	if rec := send(h, http.MethodPost, "/api/runs", "{}", noToken, withHeader("Origin", testOrigin)); rec.Code != http.StatusUnauthorized {
		t.Errorf("write without the token = %d", rec.Code)
	}
	if rec := send(h, http.MethodPost, "/api/runs", "{}", withHeader("Origin", "http://evil.example")); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin write = %d", rec.Code)
	}
	if rec := send(h, http.MethodGet, "/api/session", "", noToken); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), `"code":"no_token"`) || !strings.Contains(rec.Body.String(), "./run app url") ||
		strings.Contains(rec.Body.String(), "#t=") {
		t.Errorf("API read without the token = %d %s", rec.Code, rec.Body.String())
	}
	// Outside container mode the refusal still points at the printed address.
	_, plain, _ := newWriteServer(t)
	if rec := send(plain, http.MethodGet, "/api/session", "", noToken); !strings.Contains(rec.Body.String(), "#t=") ||
		strings.Contains(rec.Body.String(), "./run app url") {
		t.Errorf("host-mode no-token message = %s", rec.Body.String())
	}
	if rec := send(h, http.MethodGet, "/", "", withHost("af-app:8123")); rec.Code != http.StatusForbidden {
		t.Errorf("container host name accepted as Host = %d", rec.Code)
	}
	code := claimCode(t, s.OpenURL(testAddr))
	if st, out := claimReq(h, code); st != http.StatusOK || out["token"] != s.token {
		t.Fatalf("claim = %d %v", st, out)
	}
	st, out := claimReq(h, code)
	if st != http.StatusForbidden || !strings.Contains(out["error"], "./run app url") || strings.Contains(out["error"], "#t=") {
		t.Errorf("spent claim in container mode = %d %v", st, out)
	}

	// Read-only container mode: GET only.
	path := filepath.Join(t.TempDir(), "af.db")
	seed(t, path)
	r := NewWithOptions(path, Options{InContainer: true})
	t.Cleanup(func() { r.Close() })
	rh := testHandler(r, false)
	if r.PeerChecked() {
		t.Fatal("read-only container mode keeps a peer check")
	}
	if rec := send(rh, http.MethodPost, "/api/runs", "{}", withHeader("Origin", testOrigin)); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("write to a read-only container server = %d", rec.Code)
	}
}

// The claim socket hands out a fresh one-time address per connection; each
// replaces the one before, and the address claims the token once.
func TestClaimSocket(t *testing.T) {
	s, h, _ := newWriteServer(t, func(o *Options) { o.InContainer = true })
	s.claimPeer = func(net.Conn) error { return nil } // who may ask is tested in claimpeer_linux_test.go
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "claim.sock")
	ln, err := ListenClaimSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory mode: %v %v", fi, err)
	}
	if _, err := ListenClaimSocket(path); err == nil {
		t.Fatal("a second listener on the same path was allowed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeClaimSocket(ctx, ln, testAddr) }()

	first, err := NewAddress(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewAddress(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(second, "http://127.0.0.1:8123/#c=") || first == second || strings.Contains(second, s.token) {
		t.Fatalf("addresses %q then %q", first, second)
	}
	if st, _ := claimReq(h, claimCode(t, first)); st != http.StatusForbidden {
		t.Errorf("replaced address claimed: %d", st)
	}
	if st, out := claimReq(h, claimCode(t, second)); st != http.StatusOK || out["token"] != s.token {
		t.Errorf("fresh address = %d %v", st, out)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("ServeClaimSocket: %v", err)
	}
	if _, err := NewAddress(path); err == nil {
		t.Error("the socket still answers after the server stopped")
	}
	// A socket that answers something else is not taken for an address.
	bad := filepath.Join(dir, "bad.sock")
	bl, err := net.Listen("unix", bad)
	if err != nil {
		t.Fatal(err)
	}
	defer bl.Close()
	go func() {
		if c, err := bl.Accept(); err == nil {
			c.Write([]byte("hello\n"))
			c.Close()
		}
	}()
	if _, err := NewAddress(bad); err == nil {
		t.Error("a non-address answer was accepted")
	}
}
