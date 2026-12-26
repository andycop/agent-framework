//go:build !unix

package serve

import (
	"os/exec"
)

// On Windows and other non-Unix systems there is no portable way to deliver
// an interrupt to another process, so a stop kills the child directly. af
// run starts no processes of its own, so there is no group to reach.

func setProcAttrs(cmd *exec.Cmd) {}

func interruptProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		cmd.Process.Kill()
	}
}

func killProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		cmd.Process.Kill()
	}
}
