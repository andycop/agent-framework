//go:build linux

package serve

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestStatPPid(t *testing.T) {
	for in, want := range map[string]int{
		"4 (sh) S 0 4 4 0 -1":                 0,
		"9 (a b) (c)) R 7 9 9 0":              7,
		"12 ((sd-pam)) S 1 12 12":             1,
		"30 (af) S 2 30 1 34816 30 4194560 1": 2,
	} {
		if got, err := statPPid(in); err != nil || got != want {
			t.Errorf("statPPid(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "4 sh S 0", "4 (sh)", "4 (sh) S"} {
		if _, err := statPPid(bad); err == nil {
			t.Errorf("statPPid(%q) accepted", bad)
		}
	}
	if pp, err := procPPid(os.Getpid()); err != nil || pp != os.Getppid() {
		t.Errorf("procPPid(self) = %d, %v; want %d", pp, err, os.Getppid())
	}
}

// claimSocketHelper runs in a child process of the test (as af serve's
// children run under it) and asks the claim socket for an address.
func TestClaimSocketHelper(t *testing.T) {
	path := os.Getenv("AF_TEST_CLAIM_SOCKET")
	if path == "" {
		t.Skip("helper for TestClaimSocketRefusesInsiders")
	}
	u, err := NewAddress(path)
	if err != nil {
		os.Stdout.WriteString("ERR " + err.Error() + "\n")
		return
	}
	os.Stdout.WriteString("GOT " + u + "\n")
}

// With the real rule, neither the server's own process nor a process it
// started (here: the test and a child of it, whose parents are inside the
// same pid namespace) gets an address; each is told why.
func TestClaimSocketRefusesInsiders(t *testing.T) {
	s, _, _ := newWriteServer(t, func(o *Options) { o.InContainer = true })
	if s.claimPeer == nil {
		t.Fatal("no claim peer rule")
	}
	// The server writes the audit from its own goroutine.
	audit := &lockedBuilder{}
	s.auditOut = audit
	path := filepath.Join(t.TempDir(), "claim.sock")
	ln, err := ListenClaimSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.ServeClaimSocket(ctx, ln, testAddr)

	if _, err := NewAddress(path); err == nil || !strings.Contains(err.Error(), "refused: ") {
		t.Fatalf("the server's own process got an address: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestClaimSocketHelper$")
	cmd.Env = append(os.Environ(), fakeAFEnv+"=0", "AF_TEST_CLAIM_SOCKET="+path) // a test, not the fake af
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "GOT ") || !strings.Contains(string(out), "started inside the container (parent pid") {
		t.Fatalf("a child of the server got an address or no reason:\n%s", out)
	}
	if strings.Count(audit.String(), "claim socket refused a connection") != 2 || strings.Contains(audit.String(), "#c=") {
		t.Errorf("audit:\n%s", audit.String())
	}
	s.claim.mu.Lock()
	minted := s.claim.code != ""
	s.claim.mu.Unlock()
	if minted {
		t.Error("a refused connection still minted a code")
	}
}

// MakeUndumpableHelper marks its own process undumpable and waits, so the
// test can try to read its environment from outside.
func TestMakeUndumpableHelper(t *testing.T) {
	if os.Getenv("AF_TEST_UNDUMPABLE") == "" {
		t.Skip("helper for TestMakeUndumpable")
	}
	if err := MakeUndumpable(); err != nil {
		os.Stdout.WriteString("ERR " + err.Error() + "\n")
		return
	}
	d, _, _ := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_GET_DUMPABLE, 0, 0)
	os.Stdout.WriteString("DUMPABLE " + map[uintptr]string{0: "0", 1: "1"}[d] + "\n")
	os.Stdin.Read(make([]byte, 1)) // until the test closes stdin
}

func TestMakeUndumpable(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestMakeUndumpableHelper$")
	cmd.Env = append(os.Environ(), fakeAFEnv+"=0", "AF_TEST_UNDUMPABLE=1", "AF_TEST_SECRET=sk-undumpable-probe")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer stdin.Close()
	buf := make([]byte, 64)
	n, _ := stdout.Read(buf)
	if got := string(buf[:n]); !strings.HasPrefix(got, "DUMPABLE 0") {
		t.Fatalf("helper said %q", got)
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/environ")
	if err == nil && strings.Contains(string(b), "sk-undumpable-probe") {
		t.Fatal("the parent read the undumpable child's environment")
	}
}

// lockedBuilder is a strings.Builder safe for one writer goroutine and a
// reader.
type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuilder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
