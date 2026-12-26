package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func claimCode(t *testing.T, url string) string {
	t.Helper()
	_, code, ok := strings.Cut(url, "#c=")
	if !ok || len(code) != 32 {
		t.Fatalf("OpenURL = %q, want ...#c=<32 hex>", url)
	}
	return code
}

func claimReq(h http.Handler, code string, opts ...reqOpt) (int, map[string]string) {
	body, _ := json.Marshal(map[string]string{"code": code})
	opts = append([]reqOpt{noToken, withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json")}, opts...)
	rec := send(h, http.MethodPost, ClaimPath, string(body), opts...)
	var out map[string]string
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestClaimOnce(t *testing.T) {
	for _, write := range []bool{false, true} {
		var s *Server
		var h http.Handler
		if write {
			s, h, _ = newWriteServer(t)
		} else {
			s, h, _ = newTestServer(t)
		}
		url := s.OpenURL(testAddr)
		if strings.Contains(url, s.token) || strings.Contains(url, "#t=") {
			t.Fatalf("OpenURL carries the token: %q", url)
		}
		code := claimCode(t, url)
		st, out := claimReq(h, code)
		if st != http.StatusOK || out["token"] != s.token || out["token_header"] != TokenHeader {
			t.Fatalf("write=%v claim = %d %v", write, st, out)
		}
		// The token it returned works.
		if rec := send(h, http.MethodGet, "/api/session", "", noToken, withHeader(TokenHeader, out["token"])); rec.Code != http.StatusOK {
			t.Errorf("session with the claimed token = %d", rec.Code)
		}
		// Spent: a second use is refused and says what to do.
		st, out = claimReq(h, code)
		if st != http.StatusForbidden || out["code"] != codeNoClaim || out["token"] != "" || !strings.Contains(out["error"], "#t=") {
			t.Errorf("second claim = %d %v", st, out)
		}
	}
}

func TestClaimRefusals(t *testing.T) {
	s, h, _ := newTestServer(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	// No code issued yet.
	if st, out := claimReq(h, strings.Repeat("a", 32)); st != http.StatusForbidden || out["token"] != "" {
		t.Errorf("claim before OpenURL = %d %v", st, out)
	}
	code := claimCode(t, s.OpenURL(testAddr))
	// A wrong code is refused and does not spend the right one.
	for _, bad := range []string{"", strings.Repeat("0", 32), code[:31], code + "0", strings.ToUpper(code)} {
		if bad == code {
			continue
		}
		if st, out := claimReq(h, bad); st != http.StatusForbidden || out["token"] != "" {
			t.Errorf("claim %q = %d %v", bad, st, out)
		}
	}
	// Expiry: a minute later the code is dead.
	now = now.Add(ClaimTTL)
	if st, out := claimReq(h, code); st != http.StatusForbidden || out["token"] != "" {
		t.Errorf("expired claim = %d %v", st, out)
	}
	now = now.Add(time.Hour) // clear the rate window
	// A new OpenURL replaces the code: the old one is dead, the new works.
	old := code
	code = claimCode(t, s.OpenURL(testAddr))
	if st, _ := claimReq(h, old); st != http.StatusForbidden {
		t.Errorf("replaced code = %d", st)
	}
	// Cross-origin, a wrong method and another user are refused before
	// the code is looked at, so the right code survives them.
	if st, _ := claimReq(h, code, withHeader("Origin", "http://evil.example")); st != http.StatusForbidden {
		t.Errorf("cross-origin claim = %d", st)
	}
	if st, _ := claimReq(h, code, withHeader("Sec-Fetch-Site", "cross-site")); st != http.StatusForbidden {
		t.Errorf("cross-site claim = %d", st)
	}
	if rec := send(h, http.MethodGet, ClaimPath+"?code="+code, "", noToken); rec.Code != http.StatusMethodNotAllowed || strings.Contains(rec.Body.String(), s.token) {
		t.Errorf("GET claim = %d", rec.Code)
	}
	s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return 4242, nil }
	if st, out := claimReq(h, code); st != http.StatusForbidden || !strings.Contains(out["error"], "another local user") {
		t.Errorf("claim from another uid = %d %v", st, out)
	}
	s.peerUID = func(_, _ *net.TCPAddr) (int, error) { return 0, errors.New("no entry") }
	if st, _ := claimReq(h, code); st != http.StatusForbidden {
		t.Errorf("claim with a failed peer lookup = %d", st)
	}
	s.peerUID = nil
	if st, out := claimReq(h, code); st != http.StatusOK || out["token"] != s.token {
		t.Errorf("claim after refusals = %d %v", st, out)
	}
}

func TestClaimRateLimit(t *testing.T) {
	s, h, _ := newTestServer(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	code := claimCode(t, s.OpenURL(testAddr))
	for i := 0; i < claimRate; i++ {
		claimReq(h, fmt.Sprintf("%032d", i)) // distinct wrong codes
	}
	// Over the limit even the right code waits.
	if st, out := claimReq(h, code); st != http.StatusTooManyRequests || out["token"] != "" {
		t.Errorf("claim over the rate = %d %v", st, out)
	}
	now = now.Add(claimWindow)
	code = claimCode(t, s.OpenURL(testAddr)) // the first one has expired too
	if st, _ := claimReq(h, code); st != http.StatusOK {
		t.Errorf("claim after the window = %d", st)
	}
}

// TestClaimRepeatsCostOne: another site can send the person to the page
// with one bogus #c= over and over; that costs one attempt, so the right
// code still works. A right code costs nothing, and a bad body is not a
// guess.
func TestClaimRepeatsCostOne(t *testing.T) {
	s, h, _ := newTestServer(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	code := claimCode(t, s.OpenURL(testAddr))
	bogus := strings.Repeat("b", 32)
	for i := 0; i < 5*claimRate; i++ {
		if st, _ := claimReq(h, bogus); st != http.StatusForbidden {
			t.Fatalf("repeat %d of one bogus code = %d, want 403", i, st)
		}
		send(h, http.MethodPost, ClaimPath, "{not json", noToken, withHeader("Origin", testOrigin))
	}
	if n := len(s.claim.wrong); n != 1 {
		t.Errorf("one bogus code repeated counted %d times", n)
	}
	for i := 0; i < claimRate-2; i++ {
		claimReq(h, fmt.Sprintf("%032d", i))
	}
	if st, out := claimReq(h, code); st != http.StatusOK || out["token"] != s.token {
		t.Fatalf("right code after %d distinct wrong ones = %d %v", claimRate-1, st, out)
	}
	if n := len(s.claim.wrong); n != claimRate-1 {
		t.Errorf("the right code counted: %d wrong", n)
	}
	// The overall cap holds: one more distinct wrong code reaches it.
	code = claimCode(t, s.OpenURL(testAddr))
	claimReq(h, "one more")
	if st, _ := claimReq(h, code); st != http.StatusTooManyRequests {
		t.Errorf("claim at the cap = %d, want 429", st)
	}
}

// clockBody advances the test clock while the body is read, as a slow
// client would.
type clockBody struct {
	r    io.Reader
	tick func()
}

func (c *clockBody) Read(p []byte) (int, error) {
	c.tick()
	return c.r.Read(p)
}

// TestClaimExpiryAfterBody: the expiry check uses the time after the body
// was read, so a body that trickles in past ClaimTTL cannot claim a code
// that was fresh when the request began.
func TestClaimExpiryAfterBody(t *testing.T) {
	s, h, _ := newTestServer(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	code := claimCode(t, s.OpenURL(testAddr))
	slow := func(r *http.Request) {
		r.Body = io.NopCloser(&clockBody{r: strings.NewReader(`{"code":"` + code + `"}`), tick: func() { now = now.Add(ClaimTTL) }})
	}
	if st, out := claimReq(h, "", slow); st != http.StatusForbidden || out["token"] != "" {
		t.Errorf("claim whose body outlived the code = %d %v", st, out)
	}
	code = claimCode(t, s.OpenURL(testAddr))
	if st, _ := claimReq(h, code); st != http.StatusOK {
		t.Errorf("fresh claim = %d", st)
	}
}

// TestClaimIsTheOnlyTokenRoute pins the single, named exception to "no
// route returns the token": the claim route lives outside the route table
// (so TestTokenNeverReturned and TestAPINeedsToken cover every other route)
// and returns the token only for a right, fresh code.
func TestClaimIsTheOnlyTokenRoute(t *testing.T) {
	for _, rt := range routes {
		if _, p, _ := strings.Cut(rt.pattern, " "); strings.TrimSuffix(p, "{$}") == ClaimPath {
			t.Fatalf("the claim route is in the route table: %s", rt.pattern)
		}
	}
	s, h, _ := newWriteServer(t)
	for _, p := range []string{ClaimPath, ClaimPath + "/", "/api/session/../session/claim", "/api/session/claim?x=1"} {
		rec := send(h, http.MethodPost, p, `{"code":"`+strings.Repeat("1", 32)+`"}`, noToken, withHeader("Origin", testOrigin))
		if strings.Contains(rec.Body.String(), s.token) {
			t.Errorf("POST %s with a wrong code leaks the token", p)
		}
	}
	var sess sessionJSON
	getJSON(t, h, "/api/session", &sess)
	if sess.PeerChecked != s.PeerChecked() {
		t.Errorf("session peer_checked = %v, server %v", sess.PeerChecked, s.PeerChecked())
	}
}
