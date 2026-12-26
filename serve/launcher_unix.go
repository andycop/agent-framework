//go:build unix

package serve

import (
	"os/exec"
	"syscall"
)

// setProcAttrs puts the child in its own process group, so a stop reaches
// anything it started too.
func setProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interruptProcess asks the child's process group to stop (SIGTERM; af
// handles it by recording how the run ended).
func interruptProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}

// killProcess kills the child's process group.
func killProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
