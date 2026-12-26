package grpc

import (
	"net"

	"github.com/miru-project/miru-core/pkg/logger"
)

// lockedPID is the only process the abstract sockets serve; 0 means any. An
// abstract socket has no file permissions, so without this every process on
// the device could connect.
var lockedPID int

// LockToPID puts pid in the abstract socket names and refuses every other
// process there. The embedded core calls it before it listens; the standalone
// CLI does not, because its clients are other processes.
func LockToPID(pid int) { lockedPID = pid }

// pidListener drops connections whose peer is not pid.
type pidListener struct {
	net.Listener
	pid int
}

func (l pidListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		peer, err := peerPID(conn)
		if err == nil && peer == l.pid {
			return conn, nil
		}
		logger.Printf("refused %s connection from pid %d: %v", l.Addr(), peer, err)
		conn.Close()
	}
}
