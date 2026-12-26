//go:build !unix

package tools

import "os"

// openFlags is a plain read-only open. On Windows syscall.O_NONBLOCK exists
// (0x800) but syscall.Open and os.Root ignore it, so passing it would only
// suggest a guarantee that is not there. None is needed for FIFOs: Windows
// named pipes live in their own namespace (\\.\pipe\), not in directory trees,
// and reserved device names such as NUL or COM1 are refused before any open by
// filepath.IsLocal and by os.Root.
const openFlags = os.O_RDONLY
