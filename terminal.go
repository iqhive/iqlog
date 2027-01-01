package iqlog

import (
	"io"
	"os"
	"syscall"
)

type fileDescriptor interface {
	Fd() uintptr
}

// terminalWriter reports whether writer is a terminal that should receive
// ANSI colour. The environment conventions are honoured first; the
// descriptor probe is platform-specific because a Windows console only
// interprets ANSI sequences once virtual-terminal processing is enabled on
// it.
func terminalWriter(writer io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return colorConsole(writer)
}

// colorConsole runs the descriptor probe on writer. It prefers SyscallConn,
// which leaves the caller's file as it is: File.Fd puts a pipe into blocking
// mode, after which its deadlines are ignored and Close no longer releases a
// blocked write. Network connections have that method too, but no Fd, and one
// that is not open yet panics when it is asked.
func colorConsole(writer io.Writer) bool {
	writer = behindQueues(writer)
	if writer == nil {
		writer = os.Stderr
	}
	file, ok := writer.(fileDescriptor)
	if !ok {
		return false
	}
	if raw, ok := writer.(syscall.Conn); ok {
		if conn, err := raw.SyscallConn(); err == nil {
			supported := false
			if conn.Control(func(fd uintptr) { supported = consoleSupportsColor(fd) }) == nil {
				return supported
			}
		}
	}
	return consoleSupportsColor(file.Fd())
}
