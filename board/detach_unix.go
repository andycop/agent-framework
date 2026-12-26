//go:build unix

package board

import (
	"os/exec"
	"syscall"
)

// detach starts the child in a new session, so it outlives this process
// and is not stopped with this process's group (for example when the viewer
// stops the chat turn that posted the goal).
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
