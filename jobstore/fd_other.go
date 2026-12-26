//go:build !unix

package jobstore

import (
	"errors"
	"io"
	"os"
)

// Supported reports whether a job can be given a channel on this system.
// Here a child process cannot be handed a socket pair: jobs open the
// database themselves, as before.
const Supported = false

var errUnsupported = errors.New("job store: no job channel on this system")

// Pair is not available here.
func Pair() (server io.ReadWriteCloser, job *os.File, err error) { return nil, nil, errUnsupported }

func take(env string) (*os.File, error) {
	if _, ok := os.LookupEnv(env); ok {
		return nil, errUnsupported
	}
	return nil, nil
}
