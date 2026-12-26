//go:build !(linux && (amd64 || arm64))

package container

import (
	"errors"
	"io"
)

// MinABI is the Landlock version a job sandbox needs.
const MinABI = 6

// ABI is 0 here: the job sandbox exists only on Linux (amd64 and arm64),
// which is what the app container runs.
func ABI() int { return 0 }

// Policy is what one job may do (see the Linux version).
type Policy struct {
	Read      []string
	Exec      []string
	ReadWrite []string
	Files     []string
	Full      []string
	Connect   []uint16
}

// Restrict always fails here.
func Restrict(Policy) error { return errors.New("the job sandbox needs Linux (Landlock)") }

// JailMain always fails here: the job sandbox is Linux only.
func JailMain([]string) error { return errors.New("af jail needs Linux (Landlock)") }

// ProbeMain always fails here.
func ProbeMain([]string, io.Writer) error { return errors.New("af jail-probe needs Linux") }
