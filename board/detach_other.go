//go:build !unix && !windows

package board

import "os/exec"

// detach does nothing where there is no portable way to detach a child; it
// still runs without being waited for.
func detach(*exec.Cmd) {}
