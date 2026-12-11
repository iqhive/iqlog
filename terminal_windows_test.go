//go:build windows

package iqlog

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// openClassicConsole opens the process's console in the mode a classic console
// starts with, in which it prints escape sequences as text.
func openClassicConsole(t *testing.T) (*os.File, func() uint32) {
	t.Helper()
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		_, _, _ = windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole").Call()
		if f, err = os.OpenFile("CONOUT$", os.O_RDWR, 0); err != nil {
			t.Skip("no console:", err)
		}
	}
	h := windows.Handle(f.Fd())
	mode := func() uint32 {
		var m uint32
		if err := windows.GetConsoleMode(h, &m); err != nil {
			t.Skip("GetConsoleMode:", err)
		}
		return m
	}
	before := mode()
	t.Cleanup(func() {
		_ = windows.SetConsoleMode(h, before)
		f.Close()
	})
	if err := windows.SetConsoleMode(h, windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_WRAP_AT_EOL_OUTPUT); err != nil {
		t.Skip("SetConsoleMode:", err)
	}
	return f, mode
}

// Forced colour skips the detection that switches a classic console to
// interpreting escape sequences, so it has to be switched on separately.
func TestColorPreparesClassicConsole(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "")
	for name, open := range map[string]func(*os.File) *Logger{
		"detected":     func(f *os.File) *Logger { return MustNew(Config{Writer: f}) },
		"Config.Color": func(f *os.File) *Logger { return MustNew(Config{Writer: f, Color: true}) },
		"SetUseColor": func(f *os.File) *Logger {
			l := MustNew(Config{Writer: f, Format: FormatJSON})
			l.setFormat(FormatConsole)
			l.SetUseColor(true)
			return l
		},
		"setFormat": func(f *os.File) *Logger {
			l := MustNew(Config{Writer: f, Format: FormatJSON, Color: true})
			l.setFormat(FormatConsole)
			return l
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, mode := openClassicConsole(t)
			if l := open(f); !startsColored(l) {
				t.Skip("records are not coloured here")
			}
			if mode()&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
				t.Error("records carry escape sequences that this console prints as text")
			}
		})
	}
}
