//go:build !linux

package grpc

import (
	"errors"
	"net"
)

// peerPID is never reached here: these platforms only listen on TCP.
func peerPID(net.Conn) (int, error) {
	return 0, errors.New("peer pid is not supported on this platform")
}
