//go:build linux && (amd64 || arm64)

// Package container holds the job sandbox used inside the app container:
// a Landlock domain each job enters before it becomes af run, af fork, af
// chat or a board runner. Landlock needs no privilege (only
// no-new-privileges, which the container already sets), so it works with
// every capability dropped. See docs/job-isolation.md.
package container

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// Landlock system calls (the same numbers on every architecture).
const (
	sysCreateRuleset = 444
	sysAddRule       = 445
	sysRestrictSelf  = 446

	createRulesetVersion = 1 << 0
	rulePathBeneath      = 1
	ruleNetPort          = 2

	oPath           = 0x200000 // O_PATH on amd64 and arm64
	prSetNoNewPrivs = 38
)

// File system rights.
const (
	fsExecute    = 1 << 0
	fsWriteFile  = 1 << 1
	fsReadFile   = 1 << 2
	fsReadDir    = 1 << 3
	fsRemoveDir  = 1 << 4
	fsRemoveFile = 1 << 5
	fsMakeChar   = 1 << 6
	fsMakeDir    = 1 << 7
	fsMakeReg    = 1 << 8
	fsMakeSock   = 1 << 9
	fsMakeFifo   = 1 << 10
	fsMakeBlock  = 1 << 11
	fsMakeSym    = 1 << 12
	fsRefer      = 1 << 13 // ABI 2
	fsTruncate   = 1 << 14 // ABI 3
	fsIoctlDev   = 1 << 15 // ABI 5
	// ABI 9: connecting to a pathname Unix socket made outside the domain
	// (the claim socket, for one). Handled and never granted.
	fsResolveUnix = 1 << 16

	// Rights that can be granted on a file (not a directory).
	fsFileRights = fsExecute | fsWriteFile | fsReadFile | fsTruncate | fsIoctlDev
)

// Network rights (ABI 4) and scopes (ABI 6).
const (
	netBindTCP    = 1 << 0
	netConnectTCP = 1 << 1

	scopeAbstractUnix = 1 << 0
	scopeSignal       = 1 << 1
)

// MinABI is the Landlock version a job sandbox needs: 6 is the first that
// can stop a job signalling processes outside its own domain (the server,
// other jobs). Earlier versions are refused rather than half applied.
const MinABI = 6

// ABI returns the kernel's Landlock version, or 0 when Landlock is
// unavailable (not built in, disabled, or blocked by a seccomp filter).
func ABI() int {
	v, _, e := syscall.Syscall(sysCreateRuleset, 0, 0, createRulesetVersion)
	if e != 0 {
		return 0
	}
	return int(v)
}

// Policy is what one job may do. Anything not granted is refused: no
// file outside these paths can be read, written, created or removed, no
// TCP port can be bound, only the listed TCP ports can be connected to,
// and (always) no process outside the job's own domain can be signalled,
// traced or have its /proc memory or environment read.
type Policy struct {
	Read      []string // files or directories (and everything beneath) to read
	Exec      []string // files that may be executed (and read)
	ReadWrite []string // existing files that may be read and written (not removed)
	Files     []string // directories in which plain files may be made, read, written and removed (nothing else)
	Full      []string // directories in which anything but executing may be done
	Connect   []uint16 // TCP ports that may be connected to
}

func handledFS(abi int) uint64 {
	h := uint64(fsExecute | fsWriteFile | fsReadFile | fsReadDir | fsRemoveDir | fsRemoveFile | fsMakeChar | fsMakeDir |
		fsMakeReg | fsMakeSock | fsMakeFifo | fsMakeBlock | fsMakeSym)
	if abi >= 2 {
		h |= fsRefer
	}
	if abi >= 3 {
		h |= fsTruncate
	}
	if abi >= 5 {
		h |= fsIoctlDev
	}
	if abi >= 9 {
		h |= fsResolveUnix
	}
	return h
}

// Restrict puts the calling thread into a new Landlock domain built from
// p, and adds the seccomp filter in seccomp_linux.go. It applies to this OS thread only: the caller must hold
// runtime.LockOSThread and exec the job's program from the same thread at
// once, so the program starts inside the domain (and everything it starts
// inherits it). There is no way out of a domain.
func Restrict(p Policy) error {
	abi := ABI()
	if abi < MinABI {
		if abi == 0 {
			return errors.New("Landlock is not available here (kernel, LSM list or seccomp filter)")
		}
		return fmt.Errorf("Landlock version %d is too old: the job sandbox needs %d (signal scoping)", abi, MinABI)
	}
	fsAll := handledFS(abi)
	attr := make([]byte, 24)
	binary.NativeEndian.PutUint64(attr[0:], fsAll)
	binary.NativeEndian.PutUint64(attr[8:], netBindTCP|netConnectTCP)
	binary.NativeEndian.PutUint64(attr[16:], scopeAbstractUnix|scopeSignal)
	rfd, _, e := syscall.Syscall(sysCreateRuleset, uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)), 0)
	if e != 0 {
		return fmt.Errorf("landlock_create_ruleset: %v", e)
	}
	defer syscall.Close(int(rfd))

	add := func(path string, dirRights, fileRights uint64) error {
		fd, err := syscall.Open(path, oPath|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENOENT) {
			return nil // optional paths (for example /etc/ssl) may be missing
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		defer syscall.Close(fd)
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		rights := dirRights
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			rights = fileRights
		}
		rights &= fsAll
		if rights == 0 {
			return nil
		}
		b := make([]byte, 12) // struct landlock_path_beneath_attr is packed
		binary.NativeEndian.PutUint64(b[0:], rights)
		binary.NativeEndian.PutUint32(b[8:], uint32(int32(fd)))
		if _, _, e := syscall.Syscall6(sysAddRule, rfd, rulePathBeneath, uintptr(unsafe.Pointer(&b[0])), 0, 0, 0); e != 0 {
			return fmt.Errorf("landlock_add_rule %s: %v", path, e)
		}
		return nil
	}
	for _, path := range p.Read {
		if err := add(path, fsReadFile|fsReadDir, fsReadFile); err != nil {
			return err
		}
	}
	for _, path := range p.Exec {
		if err := add(path, 0, fsExecute|fsReadFile); err != nil {
			return err
		}
	}
	for _, path := range p.ReadWrite {
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("read-write file %s: %w", path, err)
		}
		if err := add(path, 0, fsReadFile|fsWriteFile|fsTruncate); err != nil {
			return err
		}
	}
	for _, path := range p.Files {
		if err := add(path, fsReadDir|fsReadFile|fsWriteFile|fsTruncate|fsMakeReg|fsRemoveFile, fsReadFile|fsWriteFile|fsTruncate); err != nil {
			return err
		}
	}
	for _, path := range p.Full {
		// No execute: "only the af binary runs" stays true.
		if err := add(path, fsAll&^fsExecute, fsAll&fsFileRights&^fsExecute); err != nil {
			return err
		}
	}
	for _, port := range p.Connect {
		b := make([]byte, 16)
		binary.NativeEndian.PutUint64(b[0:], netConnectTCP)
		binary.NativeEndian.PutUint64(b[8:], uint64(port))
		if _, _, e := syscall.Syscall6(sysAddRule, rfd, ruleNetPort, uintptr(unsafe.Pointer(&b[0])), 0, 0, 0); e != 0 {
			return fmt.Errorf("landlock_add_rule port %d: %v", port, e)
		}
	}
	// Already set by the container; set again so Restrict is sound anywhere.
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0); e != 0 {
		return fmt.Errorf("no_new_privs: %v", e)
	}
	if _, _, e := syscall.Syscall(sysRestrictSelf, rfd, 0, 0); e != 0 {
		return fmt.Errorf("landlock_restrict_self: %v", e)
	}
	// What Landlock's TCP rules miss (seccomp_linux.go).
	return installFilter()
}
