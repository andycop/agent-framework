//go:build !linux

package serve

import "os/exec"

// awaitExit is a no-op off Linux: the group is not signalled after its
// leader has exited (see the Linux version).
func awaitExit(*exec.Cmd) bool { return false }
