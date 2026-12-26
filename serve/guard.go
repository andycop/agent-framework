package serve

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
)

// TokenHeader carries the per-process token on every /api/ request, in both
// modes. The page gets the token from the fragment of the URL af serve
// printed (Server.URL); no endpoint ever returns it.
const TokenHeader = "X-AF-Token"

// codeNoToken marks the refusal of an /api/ request without the token, so
// the page can tell the person to open the printed address.
const codeNoToken = "no_token"

// maxWriteBody caps the body of a write request.
const maxWriteBody = 1 << 20

// newToken returns 32 random bytes as hex. It panics if the system has no
// randomness, which crypto/rand documents as unrecoverable anyway.
func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("serve: no randomness for the write token: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// guardAPI refuses any /api/ request, GET included, that lacks the token.
// Static files (the page, its script and styles) stay open: they hold no
// data. Without this, any local process or account could read every run,
// even in read-only mode, since the database itself may be private (0600).
func (s *Server) guardAPI(w http.ResponseWriter, r *http.Request) bool {
	p := path.Clean("/" + r.URL.Path)
	if p != "/api" && !strings.HasPrefix(p, "/api/") {
		return true
	}
	if s.tokenOK(r) {
		return true
	}
	msg := "this request needs the viewer's token: open the address af serve printed (it ends in #t=...)"
	if s.inContainer {
		// The token address is never printed in container mode.
		msg = "this request needs the viewer's token: " + ContainerURLHint
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error": msg,
		"code":  codeNoToken,
	})
	return false
}

func (s *Server) tokenOK(r *http.Request) bool {
	got := r.Header.Get(TokenHeader)
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

// guardWrite runs after the Host check and before routing. GET passes. Any
// other method is refused unless the server runs in write mode; in write mode
// the request must also come from the page itself: an Origin header equal to
// this server's own origin, a Sec-Fetch-Site of same-origin when the browser
// sends one, and the per-process token in TokenHeader. On Linux the client
// end of the connection must also belong to this user (peerOK). It reports
// whether the request may go on, having written the refusal if not.
func (s *Server) guardWrite(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	if !s.write {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "only GET is served: the viewer is read-only (start af serve with --write to allow changes)")
		return false
	}
	if !sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin request refused: changes are accepted only from the viewer page itself")
		return false
	}
	if !s.tokenOK(r) {
		writeError(w, http.StatusForbidden, "missing or wrong "+TokenHeader+" header: open the address af serve printed")
		return false
	}
	if err := s.peerOK(r); err != nil {
		writeError(w, http.StatusForbidden, "change refused: "+err.Error())
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWriteBody)
	return true
}

// peerOK checks, where the platform allows (Linux: /proc/net/tcp), that the
// client end of the connection is owned by the user running af serve, so
// another local account cannot make changes even if it learns the token.
// A failed lookup refuses. Without a lookup (peerUID nil) it passes and the
// token is the only check.
func (s *Server) peerOK(r *http.Request) error {
	if s.peerUID == nil {
		return nil
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	la, _ := local.(*net.TCPAddr)
	ra, err := parseTCPAddr(r.RemoteAddr)
	if la == nil || err != nil {
		return errors.New("cannot tell which local user sent it")
	}
	uid, err := s.peerUID(la, ra)
	if err != nil {
		return fmt.Errorf("cannot tell which local user sent it (%v)", err)
	}
	if uid != os.Getuid() {
		return fmt.Errorf("it came from another local user (uid %d)", uid)
	}
	return nil
}

func parseTCPAddr(hostport string) (*net.TCPAddr, error) {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(h)
	port, err := strconv.Atoi(p)
	if ip == nil || err != nil {
		return nil, fmt.Errorf("bad address %q", hostport)
	}
	return &net.TCPAddr{IP: ip, Port: port}, nil
}

// sameOrigin reports whether a request names this server as its origin. The
// Host header has already passed HostAllowed, so an Origin equal to
// http://<Host> is this server as the browser reached it.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || r.Host == "" || !strings.EqualFold(origin, "http://"+r.Host) {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	return true
}
