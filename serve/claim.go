package serve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The address af serve opens in the browser carries a one-shot claim code,
// not the token: a browser's command line is readable by every local user
// (/proc/PID/cmdline), so the long-lived token must not be on it. The page
// trades the code for the token once (POST ClaimPath), within ClaimTTL.
// The printed address (Server.URL, with #t=) still carries the token: the
// terminal is the person's own.

// ClaimPath is the one /api/ route that needs no token, and the one route
// that returns it.
const ClaimPath = "/api/session/claim"

const (
	// ClaimTTL is how long an opened address's code can be claimed.
	ClaimTTL = 60 * time.Second
	// claimRate caps the distinct wrong codes tried per claimWindow; once
	// it is reached every claim waits, the right code included.
	//
	// Accepted nuisance (S6): another site can navigate the person to the
	// page with a fresh bogus #c= each time, and claimRate such visits
	// block claims for claimWindow, the opened address included. It gains
	// nothing (no code is learnt, no token leaves), and the printed #t=
	// address always works; the refusal says to paste it.
	claimRate   = 10
	claimWindow = time.Minute
	// codeNoClaim marks a refused claim so the page can say what to do.
	codeNoClaim = "claim_refused"
)

// claimState is the current code: at most one exists, and opening the
// address again replaces it.
type claimState struct {
	mu      sync.Mutex
	code    string
	expires time.Time
	// wrong holds the distinct wrong codes tried in the last claimWindow,
	// as hashes; it never grows past claimRate, since claims stop there.
	wrong []wrongClaim
}

// wrongClaim is one distinct wrong code: when it was first tried and its
// SHA-256 (the code itself is not kept).
type wrongClaim struct {
	at  time.Time
	sum [sha256.Size]byte
}

// pruneLocked drops wrong codes older than claimWindow and reports whether
// the cap is reached. mu is held.
func (c *claimState) pruneLocked(now time.Time) (capped bool) {
	recent := c.wrong[:0]
	for _, w := range c.wrong {
		if now.Sub(w.at) < claimWindow {
			recent = append(recent, w)
		}
	}
	c.wrong = recent
	return len(c.wrong) >= claimRate
}

// noteWrongLocked counts a wrong code against the limit, once per distinct
// code: another site can send the person here with a bogus #c= as often as
// it likes, and repeats of one code cost one attempt. mu is held.
func (c *claimState) noteWrongLocked(now time.Time, code string) {
	sum := sha256.Sum256([]byte(code))
	for _, w := range c.wrong {
		if w.sum == sum {
			return
		}
	}
	c.wrong = append(c.wrong, wrongClaim{at: now, sum: sum})
}

// OpenURL returns the address to open in a browser: the listener's URL
// with a fresh one-shot code in the fragment (#c=...). The code works once,
// for ClaimTTL, and never contains the token. Each call replaces the
// previous code.
func (s *Server) OpenURL(a net.Addr) string {
	code := newToken()[:32]
	s.claim.mu.Lock()
	s.claim.code = code
	s.claim.expires = s.now().Add(ClaimTTL)
	s.claim.mu.Unlock()
	return URL(a) + "#c=" + code
}

// ContainerURLHint is what to do for the viewer's address when the server
// runs in the app container: no address is ever printed there, since the
// container's output is kept in the engine's log files. ./run app url
// prints the durable address, or a one-time one with AF_APP_ADDRESS=once.
const ContainerURLHint = "run ./run app url on the host for the viewer's address"

// claimHint says what to do when a claim is refused.
func (s *Server) claimHint() string {
	if s.inContainer {
		return ContainerURLHint
	}
	return "paste the address af serve printed in the terminal (it ends in #t=...)"
}

// ListenClaimSocket opens the Unix socket ServeClaimSocket answers on. Its
// directory is created private (0700) if missing, and the socket is made
// 0600, so only this account can reach it. An existing file at path is an
// error rather than removed: it may be another server's.
func ListenClaimSocket(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("claim socket %s already exists: is another af serve running?", path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// ServeClaimSocket hands out one-time addresses on ln until ctx is done:
// each connection gets OpenURL(viewer) and a newline, then is closed. It
// reads nothing from the client. This is how ./run app url issues a fresh
// address for a server in the app container ("podman exec ... af serve
// --new-address"). Only a process inside the container, as its user, can
// reach the socket, and of those only one started by podman exec is
// answered (defaultClaimPeer): af serve's own children share its uid, so
// they are refused by who started them, and get "refused: <reason>". Each
// address replaces the one before it.
func (s *Server) ServeClaimSocket(ctx context.Context, ln net.Listener, viewer net.Addr) error {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if err := s.claimPeer(c); err != nil {
			// The audit line first: by the time the refused process
			// hears back, the refusal is on record.
			out := s.auditOut
			if out == nil {
				out = os.Stderr
			}
			fmt.Fprintf(out, "af serve: claim socket refused a connection: %v\n", err)
			fmt.Fprintln(c, "refused: "+err.Error())
			c.Close()
			continue
		}
		fmt.Fprintln(c, s.OpenURL(viewer))
		c.Close()
	}
}

// NewAddress asks a running server's claim socket for a fresh one-time
// address.
func NewAddress(path string) (string, error) {
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 512)
	n, err := io.ReadFull(c, b)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	line := strings.TrimSpace(string(b[:n]))
	if strings.HasPrefix(line, "refused: ") {
		return "", errors.New(line)
	}
	if !strings.HasPrefix(line, "http://") || !strings.Contains(line, "#c=") {
		return "", fmt.Errorf("unexpected answer from %s", path)
	}
	return line, nil
}

// PeerChecked reports whether write requests are checked to come from this
// local user (Linux). Where they are not, the token alone grants write, so
// af serve refuses --write there unless told otherwise.
func (s *Server) PeerChecked() bool { return s.peerUID != nil }

// isClaim reports whether a request is for the claim route.
func isClaim(r *http.Request) bool { return path.Clean("/"+r.URL.Path) == ClaimPath }

type claimRequest struct {
	Code string `json:"code"`
}

type claimJSON struct {
	Token       string `json:"token"`
	TokenHeader string `json:"token_header"`
}

// handleClaim trades the open address's code for the token. It runs before
// guardAPI (it is how the page gets the token) in both modes, and checks
// what guardWrite would: the page's own origin and, on Linux, this user's
// connection. Codes are compared in constant time and a right code is
// spent at once, so it works only once. Only failed matches count against
// the rate limit, once per distinct wrong code; the time for the expiry
// check is taken after the body has been read.
func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, msg string) {
		writeJSON(w, status, map[string]string{"error": msg, "code": codeNoClaim})
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		refuse(http.StatusMethodNotAllowed, "the claim takes POST")
		return
	}
	if !sameOrigin(r) {
		refuse(http.StatusForbidden, "cross-origin request refused")
		return
	}
	if err := s.peerOK(r); err != nil {
		refuse(http.StatusForbidden, "claim refused: "+err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var q claimRequest
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		refuse(http.StatusBadRequest, "bad request body")
		return
	}
	now := s.now() // after the body, so a slow body cannot outlive the code
	s.claim.mu.Lock()
	if s.claim.pruneLocked(now) {
		s.claim.mu.Unlock()
		refuse(http.StatusTooManyRequests, "too many attempts: "+s.claimHint())
		return
	}
	ok := s.claim.code != "" && q.Code != "" && now.Before(s.claim.expires) &&
		subtle.ConstantTimeCompare([]byte(q.Code), []byte(s.claim.code)) == 1
	if ok {
		s.claim.code = "" // spent
	} else {
		s.claim.noteWrongLocked(now, q.Code)
	}
	s.claim.mu.Unlock()
	if !ok {
		refuse(http.StatusForbidden, "this one-time address was already used, has expired (after a minute) or is wrong: "+
			s.claimHint())
		return
	}
	writeJSON(w, http.StatusOK, claimJSON{Token: s.token, TokenHeader: TokenHeader})
}
