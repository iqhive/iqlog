package iqlog

import (
	"net"

	"golang.org/x/sys/unix"
)

// confirmedBytes returns how many of the bytes written to conn the other system
// has confirmed. A write only hands them to this system, which keeps them until
// then. The program on the other side may still not have read them.
func confirmedBytes(conn net.Conn, written int64) int64 {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return written
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return 0
	}
	var unconfirmed int
	var queryErr error
	if err := raw.Control(func(fd uintptr) { unconfirmed, queryErr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ) }); err != nil || queryErr != nil {
		return 0
	}
	return written - int64(unconfirmed)
}
