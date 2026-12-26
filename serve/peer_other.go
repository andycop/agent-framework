//go:build !linux

package serve

import (
	"errors"
	"net"
)

// defaultPeerUID is nil off Linux: there is no portable way to find which
// user owns the other end of a loopback connection, so the token is the
// only check there.
var defaultPeerUID func(local, remote *net.TCPAddr) (int, error)

// defaultClaimPeer refuses every connection off Linux: the claim socket
// serves the app container, which is always Linux, and there is no peer
// credential check here.
func defaultClaimPeer(net.Conn) error {
	return errors.New("the claim socket is served only on Linux")
}

// MakeUndumpable does nothing off Linux.
func MakeUndumpable() error { return nil }
