//go:build unix

package jobstore

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"syscall"
)

// Supported reports whether a job can be given a channel on this system.
const Supported = true

// Pair makes one channel: the server's end, and the job's, to pass to the
// child process (exec.Cmd.ExtraFiles) and then close here.
func Pair() (server io.ReadWriteCloser, job *os.File, err error) {
	// Both ends are close-on-exec, so no other child can inherit them: only
	// ExtraFiles passes the job's end on. The lock covers the moment between
	// making them and marking them.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("job store: %w", err)
	}
	job = os.NewFile(uintptr(fds[1]), "job-store")
	f := os.NewFile(uintptr(fds[0]), "job-store-server")
	defer f.Close() // FileConn has its own copy
	conn, err := net.FileConn(f)
	if err != nil {
		job.Close()
		return nil, nil, fmt.Errorf("job store: %w", err)
	}
	return conn, job, nil
}

// take opens the descriptor an environment variable names, once: the
// variable is removed, and the descriptor is not passed to anything this
// process starts.
func take(env string) (*os.File, error) {
	v, ok := os.LookupEnv(env)
	if !ok {
		return nil, nil
	}
	os.Unsetenv(env)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("job store: %s=%q does not name a descriptor", env, v)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("job store: descriptor %d (%s): %w", fd, env, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
		return nil, fmt.Errorf("job store: descriptor %d (%s) is not a socket", fd, env)
	}
	syscall.CloseOnExec(fd)
	// Non-blocking, so that closing the file ends a read in progress.
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("job store: descriptor %d (%s): %w", fd, env, err)
	}
	return os.NewFile(uintptr(fd), "job-store"), nil
}
