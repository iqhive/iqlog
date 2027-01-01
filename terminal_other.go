//go:build !windows

package iqlog

import (
	"io"

	"golang.org/x/term"
)

// enableConsoleColor does nothing: a terminal needs no preparation here.
func enableConsoleColor(io.Writer) {}

// consoleSupportsColor reports whether fd is a terminal.
func consoleSupportsColor(fd uintptr) bool {
	return term.IsTerminal(int(fd))
}
