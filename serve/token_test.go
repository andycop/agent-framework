package serve

import (
	"net"
	"strings"
	"testing"
)

func TestSuppliedToken(t *testing.T) {
	good := strings.Repeat("ab", 32)
	for tok, want := range map[string]bool{good: true, strings.ToUpper(good): false, good[:63]: false, good + "a": false,
		strings.Repeat("g", 64): false, "": false} {
		if ValidToken(tok) != want {
			t.Errorf("ValidToken(%q) = %v", tok, !want)
		}
	}
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 47858}
	s := NewWithOptions("x.db", Options{InContainer: true, Write: true, Token: good})
	if !strings.HasSuffix(s.URL(addr), "#t="+good) {
		t.Fatalf("supplied token not used: %s", s.URL(addr))
	}
	s2 := NewWithOptions("x.db", Options{InContainer: true, Write: true, Token: "short"})
	if strings.HasSuffix(s2.URL(addr), "#t=short") || !ValidToken(s2.token) {
		t.Fatalf("a malformed token was used: %s", s2.URL(addr))
	}
}
