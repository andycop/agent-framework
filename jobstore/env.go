package jobstore

import (
	"os"
	"sync"
)

// The variables that name a job's inherited descriptors. af serve sets them
// for the jobs it starts; nobody sets them by hand.
const (
	// EnvFD is the job's own channel.
	EnvFD = "AF_JOB_STORE_FD"
	// EnvRunnerFD is, for a job that starts a session's runner, the channel
	// the server made for that runner: the job passes it on unread, as the
	// runner's own EnvFD.
	EnvRunnerFD = "AF_JOB_STORE_RUNNER_FD"
)

var inherited = sync.OnceValues(func() (*Client, error) {
	f, err := take(EnvFD)
	if f == nil || err != nil {
		return nil, err
	}
	return NewClient(f), nil
})

// Inherited returns the store of a process af serve started as a job, or nil
// for any other process. With an error the process is a job whose channel
// does not work: it must stop, not open the database itself. Every call
// returns the same client.
func Inherited() (*Client, error) { return inherited() }

// RunnerChannel takes the channel meant for the runner this job starts; nil
// when it was given none.
func RunnerChannel() (*os.File, error) { return take(EnvRunnerFD) }
