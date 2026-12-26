//go:build linux

package serve

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseProcAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0100007F:1F90":                         "127.0.0.1:8080",
		"00000000000000000000000001000000:0050": "[::1]:80",
		"0000000000000000FFFF00000100007F:B8AD": "127.0.0.1:47277", // IPv4-mapped
	} {
		a, err := parseProcAddr(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if a.String() != want {
			t.Errorf("%s = %s, want %s", in, a, want)
		}
	}
	for _, bad := range []string{"", "0100007F", "zz00007F:1F90", "0100:1F90", "0100007F:XYZ"} {
		if _, err := parseProcAddr(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A table naming another uid for this connection reports that uid; a
// connection missing from every table is an error, not uid 0.
func TestProcPeerUIDTable(t *testing.T) {
	dir := t.TempDir()
	tcp := filepath.Join(dir, "tcp")
	table := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1\n" +
		"   1: 0100007F:B8AD 0100007F:1F90 01 00000000:00000000 00:00000000 00000000  4242        0 2 1\n" +
		"   2: 0100007F:1F90 0100007F:B8AD 01 00000000:00000000 00:00000000 00000000  1000        0 3 1\n"
	os.WriteFile(tcp, []byte(table), 0o600)
	server := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	client := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 47277}
	uid, err := procPeerUID([]string{tcp, filepath.Join(dir, "missing")}, server, client)
	if err != nil || uid != 4242 {
		t.Fatalf("uid = %d, %v", uid, err)
	}
	other := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	if uid, err := procPeerUID([]string{tcp}, server, other); err == nil {
		t.Fatalf("unknown connection gave uid %d", uid)
	}
}

// End to end on a real loopback connection: the real /proc lookup finds
// this process's user, so a change from the page's own user goes through.
func TestPeerUIDRealLoopback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "af.db")
	seed(t, path)
	s := NewWithOptions(path, Options{Write: true, Executable: fakeAF(t), SettingsPath: filepath.Join(dir, "settings.json"),
		CorpusDir: filepath.Join(dir, "corpus"), Getenv: func(string) string { return "" }})
	defer s.Close()
	if s.peerUID == nil {
		t.Fatal("no peer lookup on Linux")
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		ln, err := Listen(addr, false)
		if err != nil {
			if strings.Contains(addr, "::1") {
				continue // no IPv6 loopback here
			}
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Serve(ctx, ln, false) }()
		base := URL(ln.Addr())
		req, _ := http.NewRequest(http.MethodPost, base+"api/test/echo", strings.NewReader(`{"a":1}`))
		req.Header.Set(TokenHeader, s.token)
		req.Header.Set("Origin", strings.TrimSuffix(base, "/"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"read":7`) {
			t.Errorf("%s: POST = %d %s", addr, res.StatusCode, body)
		}
		// With a lookup claiming another user the same request is refused,
		// so the check above really ran.
		real := s.peerUID
		s.peerUID = func(l, r *net.TCPAddr) (int, error) { u, err := real(l, r); return u + 1, err }
		req, _ = http.NewRequest(http.MethodPost, base+"api/test/echo", strings.NewReader(`{}`))
		req.Header.Set(TokenHeader, s.token)
		req.Header.Set("Origin", strings.TrimSuffix(base, "/"))
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		s.peerUID = real
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: other user = %d", addr, res.StatusCode)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
