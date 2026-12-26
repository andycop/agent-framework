//go:build linux && (amd64 || arm64)

package container

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// The jail's seccomp filter closes what Landlock does not cover (each found
// or confirmed on kernel 7.3, 2026-12-23):
//
//   - Sockets: only Unix, IPv4 and IPv6; for the inet families only stream
//     and datagram sockets with protocol 0, TCP or UDP. Landlock's port
//     rules cover TCP only: a Multipath TCP socket (protocol 262) could bind
//     and connect to any port, the viewer's included. Netlink (sock_diag
//     lists every socket in the container) and packet sockets are refused
//     with the rest. bind is refused outright: a job connects, it never
//     listens, so no UDP or Unix listener either. io_uring, which can make
//     sockets without the socket call, is refused.
//   - Modes and owners: Landlock does not restrict chmod, chown or extended
//     attributes. chmod by path is refused (chmod("/app/data", 0600) would
//     take the search bit away and lock the server out of its settings and
//     database); fchmod, on a file the job could open, is allowed only to
//     0600 or 0700 (a runner makes its log private that way on every
//     open); chown and setting or removing extended attributes (a
//     system.posix_acl_access attribute rewrites the mode bits) are refused.
//   - Executing: memfd_create, memfd_secret and execveat are refused, so the
//     only program a job can run stays the one Landlock lets it execute.
//   - System calls from another ABI (i386 on amd64, x32) kill the process.

type sockFilter struct {
	code uint16
	jt   uint8
	jf   uint8
	k    uint32
}

type sockFprog struct {
	len    uint16
	_      [6]byte
	filter *sockFilter
}

const (
	bpfLdWAbs = 0x20
	bpfJeqK   = 0x15
	bpfJgeK   = 0x35
	bpfRetK   = 0x06
	bpfAndK   = 0x54

	retAllow        = 0x7fff0000
	retErrno        = 0x00050000
	retKillProcess  = 0x80000000
	eprotonosupport = 93
	eafnosupport    = 97

	afUnix     = 1
	afInet     = 2
	afInet6    = 10
	sockStream = 1
	sockDgram  = 2

	prSetSeccomp      = 22
	seccompModeFilter = 2

	x32Bit = 0x40000000
)

// sysMemfdCreateNr is memfd_create on this architecture (for the probe).
var sysMemfdCreateNr = map[string]uintptr{"amd64": 319, "arm64": 279}[runtime.GOARCH]

// sysTable is one architecture's system call numbers.
type sysTable struct {
	arch       uint32
	socket     uint32
	socketpair uint32
	fchmod     uint32   // allowed to 0600 or 0700 only (mode is argument 1)
	refused    []uint32 // EPERM
}

func table() (sysTable, error) {
	switch runtime.GOARCH {
	case "amd64":
		return sysTable{arch: 0xc000003e, socket: 41, socketpair: 53, fchmod: 91, refused: []uint32{
			49,           // bind
			90, 268, 452, // chmod, fchmodat, fchmodat2
			92, 93, 94, 260, // chown, fchown, lchown, fchownat
			188, 189, 190, 197, 198, 199, 463, 466, 469, // set/remove xattr (+at), file_setattr
			319, 322, 447, // memfd_create, execveat, memfd_secret
			425, 426, 427, // io_uring
		}}, nil
	case "arm64":
		return sysTable{arch: 0xc00000b7, socket: 198, socketpair: 199, fchmod: 52, refused: []uint32{
			200,     // bind
			53, 452, // fchmodat, fchmodat2
			54, 55, // fchownat, fchown
			5, 6, 7, 14, 15, 16, 463, 466, 469, // set/remove xattr (+at), file_setattr
			279, 281, 447, // memfd_create, execveat, memfd_secret
			425, 426, 427, // io_uring
		}}, nil
	}
	return sysTable{}, fmt.Errorf("no seccomp filter for %s", runtime.GOARCH)
}

// insn is one instruction; a jump names its targets by label ("" is the
// next instruction).
type insn struct {
	label  string
	f      sockFilter
	jt, jf string
}

func ld(off uint32) insn { return insn{f: sockFilter{code: bpfLdWAbs, k: off}} }
func ret(v uint32) insn  { return insn{f: sockFilter{code: bpfRetK, k: v}} }
func jeq(k uint32, jt, jf string) insn {
	return insn{f: sockFilter{code: bpfJeqK, k: k}, jt: jt, jf: jf}
}
func at(label string, i insn) insn { i.label = label; return i }

// arg is the offset of the low 32 bits of system call argument n in struct
// seccomp_data (little-endian on both architectures).
func arg(n uint32) uint32 { return 16 + 8*n }

func assemble(prog []insn) ([]sockFilter, error) {
	pos := map[string]int{}
	for i, in := range prog {
		if in.label != "" {
			pos[in.label] = i
		}
	}
	out := make([]sockFilter, len(prog))
	for i, in := range prog {
		f := in.f
		for _, j := range []struct {
			name string
			dst  *uint8
		}{{in.jt, &f.jt}, {in.jf, &f.jf}} {
			if j.name == "" {
				continue
			}
			p, ok := pos[j.name]
			if !ok || p <= i || p-i-1 > 255 {
				return nil, fmt.Errorf("seccomp: bad jump to %q", j.name)
			}
			*j.dst = uint8(p - i - 1)
		}
		out[i] = f
	}
	return out, nil
}

// filterProgram builds the filter for this architecture.
func filterProgram() ([]sockFilter, error) {
	t, err := table()
	if err != nil {
		return nil, err
	}
	p := []insn{
		ld(4), // arch
		jeq(t.arch, "", "kill"),
		ld(0), // nr
		{f: sockFilter{code: bpfJgeK, k: x32Bit}, jt: "kill"},
		jeq(t.socket, "socket", ""),
		jeq(t.socketpair, "socketpair", ""),
		jeq(t.fchmod, "fchmod", ""),
	}
	for _, n := range t.refused {
		p = append(p, jeq(n, "eperm", ""))
	}
	p = append(p,
		ret(retAllow),
		// socket(domain, type, protocol)
		at("socket", ld(arg(0))),
		jeq(afUnix, "allow", ""),
		jeq(afInet, "inet", ""),
		jeq(afInet6, "inet", "eafnosupport"),
		at("inet", ld(arg(1))),
		insn{f: sockFilter{code: bpfAndK, k: 0xff}},
		jeq(sockStream, "proto", ""),
		jeq(sockDgram, "proto", "eafnosupport"),
		at("proto", ld(arg(2))),
		jeq(0, "allow", ""),
		jeq(syscall.IPPROTO_TCP, "allow", ""),
		jeq(syscall.IPPROTO_UDP, "allow", ""),
		ret(retErrno|eprotonosupport),
		// socketpair: Unix only
		at("socketpair", ld(arg(0))),
		jeq(afUnix, "allow", "eafnosupport"),
		// fchmod(fd, mode)
		at("fchmod", ld(arg(1))),
		jeq(0o600, "allow", ""),
		jeq(0o700, "allow", "eperm"),
		at("allow", ret(retAllow)),
		at("eperm", ret(retErrno|uint32(syscall.EPERM))),
		at("eafnosupport", ret(retErrno|eafnosupport)),
		at("kill", ret(retKillProcess)),
	)
	return assemble(p)
}

// installFilter applies the filter to the calling thread (inherited across
// exec, like the Landlock domain). no_new_privs must already be set.
func installFilter() error {
	prog, err := filterProgram()
	if err != nil {
		return err
	}
	fp := sockFprog{len: uint16(len(prog)), filter: &prog[0]}
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetSeccomp, seccompModeFilter, uintptr(unsafe.Pointer(&fp))); e != 0 {
		return fmt.Errorf("seccomp: %v", e)
	}
	runtime.KeepAlive(prog)
	return nil
}
