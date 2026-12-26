//go:build linux

package serve

import (
	"os/exec"
	"syscall"
	"unsafe"
)

// awaitExit blocks until the job's process has exited, without reaping it
// (waitid with WNOWAIT), so its process ID, which is also its process
// group's ID, cannot be reused while the caller still signals the group.
// It reports whether that wait worked; cmd.Wait reaps the process after.
func awaitExit(cmd *exec.Cmd) bool {
	if cmd.Process == nil {
		return false
	}
	const (
		pPID    = 1
		wExited = 4
		wNoWait = 0x01000000
	)
	var info [128]byte // siginfo_t
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(cmd.Process.Pid),
			uintptr(unsafe.Pointer(&info[0])), wExited|wNoWait, 0, 0)
		switch errno {
		case 0:
			return true
		case syscall.EINTR:
			continue
		default:
			return false
		}
	}
}
