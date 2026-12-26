//go:build linux

package scriptpolicy

import (
	"fmt"
	"syscall"
)

// setrlimit and getrlimit are variables so a test can make them fail.
var (
	setrlimit = syscall.Setrlimit
	getrlimit = syscall.Getrlimit
)

// applyLimits sets hard OS limits on the worker process: data size, CPU
// seconds (a backstop behind the parent's wall-clock kill) and file size
// zero (it has no reason to write a file). A limit that cannot be set is an
// error: the worker then refuses to run the script, and the policy reports
// it, rather than running it unbounded. A hard limit already lower than the
// one wanted is kept.
func applyLimits(lim Limits) error {
	cpu := uint64(lim.Timeout.Seconds()) + 2
	for _, l := range []struct {
		name     string
		resource int
		want     uint64
	}{
		// RLIMIT_DATA, not RLIMIT_AS: the Go runtime reserves far more
		// address space than it uses, while since Linux 4.7 RLIMIT_DATA
		// counts the writable private mappings it actually commits.
		{"data size", syscall.RLIMIT_DATA, workerDataLimit},
		{"CPU time", syscall.RLIMIT_CPU, cpu},
		{"file size", syscall.RLIMIT_FSIZE, 0},
	} {
		var cur syscall.Rlimit
		if err := getrlimit(l.resource, &cur); err != nil {
			return fmt.Errorf("script worker: cannot read the %s limit: %v", l.name, err)
		}
		v := min(l.want, cur.Max)
		if err := setrlimit(l.resource, &syscall.Rlimit{Cur: v, Max: v}); err != nil {
			return fmt.Errorf("script worker: cannot set the %s limit: %v", l.name, err)
		}
	}
	return nil
}
