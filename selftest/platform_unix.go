//go:build unix

package selftest

import (
	"errors"
	"os"
	"syscall"
)

// mkfifo creates a FIFO at path.
func mkfifo(path string) error { return syscall.Mkfifo(path, 0o600) }

// unblockFIFO opens the FIFO for writing without blocking and closes it
// again. A reader stuck opening the FIFO counts as a reader, so this open
// succeeds and releases it; with no reader it fails at once and changes
// nothing.
func unblockFIFO(path string) {
	if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		f.Close()
	}
}

// makeJunction is Windows only.
func makeJunction(target, link string) error { return errors.ErrUnsupported }

// observeACL is Windows only.
func observeACL(string) string { return "" }

// makeUnreadable takes every permission away from path.
func makeUnreadable(path string) error { return os.Chmod(path, 0) }
