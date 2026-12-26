//go:build linux && (amd64 || arm64)

package container

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// rlimitNproc is RLIMIT_NPROC (not in package syscall).
const rlimitNproc = 6

// listFlag collects a repeated flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// JailMain is "af jail": it enters the job sandbox and execs the job's
// program in it. The server builds the arguments (serve/launcher.go);
// nothing here is chosen by a job.
//
//	af jail [--read P]... [--exec F]... [--rw F]... [--files D]... [--full D]... [--connect PORT]...
//	        [--own-proc] [--nproc N] [--address-space BYTES] -- PROGRAM ARGS...
//
// Descriptors the server passed on (the job's channel to it, jobstore) are
// inherited through the exec: the sandbox governs what a job opens, not what
// it was handed.
//
// /proc is not readable in the sandbox (command lines there need no ptrace
// right, and the server's jobs carry chat messages and tasks in theirs);
// --own-proc grants the job's own /proc/<pid> only (its pid survives the
// exec). --nproc and --address-space set RLIMIT_NPROC (which counts every
// task of the uid, so the server keeps the headroom above it) and
// RLIMIT_AS, and the job's OOM score is raised to the maximum, so when the
// container runs out of memory the kernel kills a job, not af serve.
// On success it does not return.
func JailMain(args []string) error {
	fs := flag.NewFlagSet("jail", flag.ContinueOnError)
	var read, execs, rw, files, full, connect listFlag
	fs.Var(&read, "read", "file or folder (and everything beneath) the job may read")
	fs.Var(&execs, "exec", "file the job may execute")
	fs.Var(&rw, "rw", "existing file the job may read and write (not remove)")
	fs.Var(&files, "files", "folder in which the job may make, read, write and remove plain files (its runner logs)")
	fs.Var(&full, "full", "folder in which the job may do anything (its own temporary folder)")
	fs.Var(&connect, "connect", "TCP port the job may connect to")
	ownProc := fs.Bool("own-proc", false, "let the job read its own /proc/<pid> (and no other process's)")
	nproc := fs.Uint64("nproc", 0, "RLIMIT_NPROC for the job (0: unchanged)")
	addrSpace := fs.Uint64("address-space", 0, "RLIMIT_AS in bytes for each process of the job (0: unchanged)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return errors.New("jail: no program given after --")
	}
	if !filepath.IsAbs(argv[0]) {
		return fmt.Errorf("jail: the program must be an absolute path, not %q", argv[0])
	}
	p := Policy{Read: read, Exec: execs, ReadWrite: rw, Files: files, Full: full}
	if *ownProc {
		p.Read = append(p.Read, "/proc/"+strconv.Itoa(os.Getpid()))
	}
	for _, c := range connect {
		n, err := strconv.ParseUint(c, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("jail: bad --connect port %q", c)
		}
		p.Connect = append(p.Connect, uint16(n))
	}
	for _, l := range []struct {
		res int
		max uint64
	}{{rlimitNproc, *nproc}, {syscall.RLIMIT_AS, *addrSpace}} {
		if l.max == 0 {
			continue
		}
		var cur syscall.Rlimit
		if err := syscall.Getrlimit(l.res, &cur); err != nil {
			return fmt.Errorf("jail: getrlimit: %w", err)
		}
		lim := syscall.Rlimit{Cur: min(l.max, cur.Max), Max: min(l.max, cur.Max)}
		if err := syscall.Setrlimit(l.res, &lim); err != nil {
			return fmt.Errorf("jail: setrlimit %d: %w", l.res, err)
		}
	}
	// Raising one's own OOM score needs no privilege.
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0); err != nil {
		return fmt.Errorf("jail: oom_score_adj: %w", err)
	}
	// Landlock binds the calling thread: enter and exec on the same one.
	runtime.LockOSThread()
	if err := Restrict(p); err != nil {
		return fmt.Errorf("jail: %w", err)
	}
	err := syscall.Exec(argv[0], argv, os.Environ())
	return fmt.Errorf("jail: exec %s: %w", argv[0], err)
}
