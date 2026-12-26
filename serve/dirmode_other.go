//go:build !unix

package serve

import "os"

// chmodPrivateDir does nothing where Unix modes do not apply.
func chmodPrivateDir(string) error { return nil }

// trustedDir accepts any directory where Unix owners and modes do not
// apply; the default root behaves as before there.
func trustedDir(os.FileInfo) error { return nil }

// trustedAncestors accepts every folder above the default root there too.
func trustedAncestors(string) error { return nil }
