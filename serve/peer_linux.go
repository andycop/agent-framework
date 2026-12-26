//go:build linux

package serve

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// defaultPeerUID finds the uid owning the client end of a TCP connection to
// this server in /proc/net/tcp and /proc/net/tcp6: the socket whose local
// address is the client's and whose remote address is ours.
var defaultPeerUID = func(local, remote *net.TCPAddr) (int, error) {
	return procPeerUID([]string{"/proc/net/tcp", "/proc/net/tcp6"}, local, remote)
}

func procPeerUID(files []string, local, remote *net.TCPAddr) (int, error) {
	var firstErr error
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		uid, found, err := scanProcTCP(f, local, remote)
		f.Close()
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if found {
			return uid, nil
		}
	}
	if firstErr != nil {
		return -1, firstErr
	}
	return -1, errors.New("connection not found in /proc/net/tcp")
}

// scanProcTCP reads one /proc/net/tcp* table. Columns: sl, local_address,
// rem_address, st, tx:rx, tr:when, retrnsmt, uid, ...
func scanProcTCP(f *os.File, server, client *net.TCPAddr) (int, bool, error) {
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 8 {
			continue
		}
		la, err1 := parseProcAddr(fl[1])
		ra, err2 := parseProcAddr(fl[2])
		if err1 != nil || err2 != nil {
			continue
		}
		if sameAddr(la, client) && sameAddr(ra, server) {
			uid, err := strconv.Atoi(fl[7])
			if err != nil {
				return -1, false, fmt.Errorf("bad uid %q", fl[7])
			}
			return uid, true, nil
		}
	}
	return -1, false, sc.Err()
}

func sameAddr(a, b *net.TCPAddr) bool { return a.Port == b.Port && a.IP.Equal(b.IP) }

// parseProcAddr decodes "0100007F:1F90" (IPv4) or a 32-digit IPv6 address:
// each 32-bit word is in host (little-endian) order, the port is big-endian.
func parseProcAddr(s string) (*net.TCPAddr, error) {
	h, p, ok := strings.Cut(s, ":")
	if !ok {
		return nil, errors.New("no port")
	}
	b, err := hex.DecodeString(h)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil, errors.New("bad address")
	}
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return nil, err
	}
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return &net.TCPAddr{IP: ip, Port: int(port)}, nil
}

// defaultClaimPeer decides who may take a one-time address from the claim
// socket (ServeClaimSocket). Every process in the app container shares one
// uid, so the socket's file mode cannot tell af serve's own children (runs,
// forks, chats, board runners) from the person. The kernel's record of the
// peer (SO_PEERCRED) can: a process started by "podman exec", as ./run app
// up and ./run app url start af serve --new-address, has parent pid 0 in
// the container's pid namespace, because its parent is outside it. Every
// process started inside the container (af serve's descendants, and any
// orphan the container's init has adopted) has a parent inside, so it is
// refused. Checked on rootless Podman 6 (crun, --init), 2026-12-23.
func defaultClaimPeer(c net.Conn) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("not a Unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if cerr != nil {
		return fmt.Errorf("cannot read the peer's credentials: %v", cerr)
	}
	if int(cred.Uid) != os.Getuid() {
		return fmt.Errorf("the asking process runs as another user (uid %d)", cred.Uid)
	}
	pid := int(cred.Pid)
	if pid == os.Getpid() || pid == 1 {
		return fmt.Errorf("the asking process (pid %d) is af serve or the container's init", pid)
	}
	ppid, err := procPPid(pid)
	if err != nil {
		return fmt.Errorf("cannot tell who started the asking process (pid %d): %v", pid, err)
	}
	if ppid != 0 {
		return fmt.Errorf("the asking process (pid %d) was started inside the container (parent pid %d), not by podman exec", pid, ppid)
	}
	return nil
}

// procPPid reads a process's parent pid from /proc/<pid>/stat.
func procPPid(pid int) (int, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1, err
	}
	return statPPid(string(b))
}

// statPPid parses the parent pid from a /proc/<pid>/stat line: "pid (comm)
// state ppid ...". The command name may hold spaces and parentheses, so the
// fields are counted from the last ")".
func statPPid(stat string) (int, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return -1, errors.New("malformed stat line")
	}
	f := strings.Fields(stat[i+1:])
	if len(f) < 2 {
		return -1, errors.New("malformed stat line")
	}
	return strconv.Atoi(f[1])
}

// MakeUndumpable marks this process not dumpable (prctl PR_SET_DUMPABLE
// 0). The kernel then refuses other processes of the same uid, without
// CAP_SYS_PTRACE, access to its /proc/<pid>/environ and memory and to
// ptrace: af serve's children in the app container can no longer read the
// keys in its environment or the token in its memory. It is not inherited
// across exec, so children are unaffected. af serve --in-container calls
// it at start.
func MakeUndumpable() error {
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0); e != 0 {
		return e
	}
	return nil
}
