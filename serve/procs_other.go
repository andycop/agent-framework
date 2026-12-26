//go:build !linux

package serve

import "os"

// Off Linux the server does not find a runner's processes: it knows only
// that the runner's channel has closed (see procs_linux.go).
type procs struct{}

type proc struct{}

func followProcs(*os.File) *procs { return &procs{} }

func (*procs) job(int)      {}
func (*procs) look() []proc { return nil }
func (*procs) kill([]proc)  {}
func (*procs) sees() bool   { return false }
