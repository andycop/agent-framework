//go:build !unix && !windows

package selftest

import "errors"

func mkfifo(string) error                    { return errors.ErrUnsupported }
func unblockFIFO(string)                     {}
func makeJunction(target, link string) error { return errors.ErrUnsupported }
func observeACL(string) string               { return "" }
func makeUnreadable(string) error            { return errors.ErrUnsupported }
