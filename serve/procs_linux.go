//go:build linux

package serve

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// procs follows the processes that work on one of a job's channels, so that
// the server knows when they are gone and can end them. A session's runner
// is in a process session of its own (board.ExecLauncher) and is not a child
// of the server, so it is found as whoever holds the channel's other end.
// What it starts is followed by process session, group and parent.
//
// What escapes: a process that leaves its session and whose parent ends
// between two looks, without the channel. The job sandbox still holds it.
type procs struct {
	inode uint64 // the channel's other end

	mu         sync.Mutex
	sids, pgrp map[int]bool // process sessions and groups being followed
}

// proc is one live process; start tells it from a later one with its id.
type proc struct {
	pid, ppid, pgid, sid int
	start                string
}

func followProcs(job *os.File) *procs {
	p := &procs{sids: map[int]bool{}, pgrp: map[int]bool{}}
	if c, err := job.SyscallConn(); err == nil {
		c.Control(func(fd uintptr) {
			var st syscall.Stat_t
			if syscall.Fstat(int(fd), &st) == nil {
				p.inode = st.Ino
			}
		})
	}
	return p
}

// readProc reads one process; ok is false when it has ended (a zombie runs
// nothing).
func readProc(pid int) (x proc, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return x, false
	}
	// pid (comm) state ppid pgrp session ... starttime is field 22. The name
	// may hold anything, so the fields are counted from its last bracket.
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return x, false
	}
	x = proc{pid: pid, start: f[19]}
	x.ppid, _ = strconv.Atoi(f[1])
	x.pgid, _ = strconv.Atoi(f[2])
	x.sid, _ = strconv.Atoi(f[3])
	return x, true
}

func allProcs() []proc {
	d, err := os.Open("/proc")
	if err != nil {
		return nil
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	var out []proc
	for _, n := range names {
		if pid, err := strconv.Atoi(n); err == nil {
			if x, ok := readProc(pid); ok {
				out = append(out, x)
			}
		}
	}
	return out
}

// holds reports whether a process has the channel's other end open.
func (p *procs) holds(pid int) bool {
	dir := "/proc/" + strconv.Itoa(pid) + "/fd"
	d, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	want := fmt.Sprintf("socket:[%d]", p.inode)
	for _, n := range names {
		if to, err := os.Readlink(dir + "/" + n); err == nil && to == want {
			return true
		}
	}
	return false
}

// follow adds a process and what shares its session, or only its group when
// it is still in the server's own session.
func (p *procs) follow(x proc) {
	mine, _ := readProc(os.Getpid())
	switch {
	case x.pid <= 1 || x.pid == mine.pid:
	case x.sid > 1 && x.sid != mine.sid:
		p.sids[x.sid] = true
	case x.pgid > 1 && x.pgid != mine.pgid:
		p.pgrp[x.pgid] = true
	}
}

// job follows the process group of a job the server started itself.
func (p *procs) job(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x, ok := readProc(pid); ok {
		p.follow(x)
	}
}

// look finds the processes that are there now: those holding the channel,
// those followed, and what they have started since.
func (p *procs) look() []proc {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := allProcs()
	self := os.Getpid()
	for _, x := range all {
		if x.pid != self && p.holds(x.pid) {
			p.follow(x)
		}
	}
	in := map[int]bool{}
	for {
		n := len(in)
		for _, x := range all {
			if x.pid > 1 && x.pid != self && !in[x.pid] && (p.sids[x.sid] || p.pgrp[x.pgid] || in[x.ppid]) {
				in[x.pid] = true
				p.follow(x)
			}
		}
		if len(in) == n {
			break
		}
	}
	// A session or group with nobody left is forgotten: its number may be
	// used again, by something that is not the job's.
	sids, pgrp := map[int]bool{}, map[int]bool{}
	var out []proc
	for _, x := range all {
		if in[x.pid] {
			out = append(out, x)
			sids[x.sid], pgrp[x.pgid] = p.sids[x.sid], p.pgrp[x.pgid]
		}
	}
	p.sids, p.pgrp = sids, pgrp
	return out
}

// kill ends them. Each is looked at again through a handle that stays with
// the process, so an id used again meanwhile is not signalled.
func (p *procs) kill(xs []proc) {
	for _, x := range xs {
		h, err := os.FindProcess(x.pid)
		if err != nil {
			continue
		}
		if now, ok := readProc(x.pid); ok && now.start == x.start {
			h.Signal(syscall.SIGKILL)
		}
		h.Release()
	}
}

// sees reports whether processes can be looked at here at all.
func (p *procs) sees() bool {
	_, ok := readProc(os.Getpid())
	return ok && p.inode != 0
}
