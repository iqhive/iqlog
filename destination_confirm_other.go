//go:build !linux

package iqlog

import "net"

// confirmedBytes cannot ask this system, so what is written counts as
// confirmed. Lines that go into a connection that is already dead are lost.
func confirmedBytes(_ net.Conn, written int64) int64 { return written }
