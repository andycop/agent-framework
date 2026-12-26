//go:build unix

package tools

import (
	"os"
	"syscall"
)

// openFlags opens files non-blocking, so opening a FIFO that was swapped in
// after the type check returns at once instead of waiting for a writer. The
// type of the opened file is then checked again. For a regular file the flag
// changes nothing.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK
