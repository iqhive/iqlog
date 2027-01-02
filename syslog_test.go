//go:build !windows

package iqlog

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Dialling UDP only picks a route, so these tests need no server.

// SetSyslogHost keeps the connection when it already is what the call asks
// for, however the host was spelled, and dials again when only the tag is out
// of date.
func TestSetSyslogHostKeepsMatchingConnection(t *testing.T) {
	for _, host := range []string{"127.0.0.1:514", "127.0.0.1"} {
		l := MustNew(Config{SyslogHost: host, ApplicationName: "before", WriterMode: WriterAsync, BufferSize: 16})
		before := l.GetWriter()
		l.SetSyslogHost(host)
		if l.GetWriter() != before {
			t.Errorf("SetSyslogHost(%q) replaced the writer configured with that host", host)
		}
		l.SetApplicationName("after")
		l.SetSyslogHost(host)
		conn, ok := l.GetWriter().(*ownedWriter)
		if !ok || conn.tag != "after" {
			t.Errorf("SetApplicationName, then SetSyslogHost(%q): the writer is %T and keeps the old tag", host, l.GetWriter())
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// NativeLog takes precedence over SyslogHost in a Config, so a host can be
	// recorded that no record is sent to
	l := MustNew(Config{Writer: io.Discard})
	state := *l.writer.active.Load()
	state.syslogHost, state.nativeLog = "127.0.0.1:514", true
	l.writer.active.Store(&state)
	l.SetSyslogHost("127.0.0.1:514")
	if _, ok := l.GetWriter().(*ownedWriter); !ok || l.Config().NativeLog {
		t.Errorf("SetSyslogHost kept native logging: the writer is %T", l.GetWriter())
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// The host belongs to the shared writer, so a copy acts on the one in use.
func TestSetSyslogHostOnCopy(t *testing.T) {
	const a, b = "127.0.0.1:5141", "127.0.0.1:5142"
	base := MustNew(Config{SyslogHost: a, ApplicationName: "t"})
	copied := base.WithFields(map[string]any{"copy": true})
	base.SetSyslogHost(b)
	if got := copied.Config().SyslogHost; got != b {
		t.Errorf("the copy reports host %q after the original moved to %q", got, b)
	}
	connection := base.GetWriter()
	copied.SetSyslogHost(a)
	if got := base.Config().SyslogHost; base.GetWriter() == connection || got != a {
		t.Errorf("SetSyslogHost(%q) on the copy was ignored: records go to %q", a, got)
	}
	if err := base.SetWriter(io.Discard); err != nil {
		t.Fatal(err)
	}
	if cfg := copied.Config(); cfg.SyslogHost != "" || cfg.Writer != io.Discard {
		t.Errorf("the copy reports host %q and a %T after SetWriter on the original", cfg.SyslogHost, cfg.Writer)
	}
}

// The host is recorded together with the connection, so a setter that runs
// beside SetSyslogHost cannot leave Config() naming a host that is not in use.
func TestSyslogHostIsRecordedWithConnection(t *testing.T) {
	const host = "127.0.0.1:514"
	l := MustNew(Config{Writer: io.Discard})
	l.cfgMu.Lock() // as another setter does while it changes the configuration
	done := make(chan struct{})
	go func() { defer close(done); l.SetSyslogHost(host) }()
	for l.GetWriter() == io.Discard {
		time.Sleep(time.Millisecond)
	}
	if got := l.Config().SyslogHost; got != host {
		t.Errorf("records go to %s while Config() reports host %q", host, got)
	}
	l.cfgMu.Unlock()
	<-done
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// Init has no error to return, and a logging library must not end the program
// it serves, so a host that cannot be dialled leaves standard error in use.
func TestInitWithUnusableSyslogHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stderr")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	logger, stderr := Default(), os.Stderr
	defer func() {
		SetDefault(logger)
		os.Stderr = stderr
		_ = out.Close()
	}()
	os.Stderr = out
	Init("app", "127.0.0.1:99999", true) // no such port, and no lookup to find out
	Debug("still here")
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(text); !strings.Contains(got, "Unable to init syslog to (127.0.0.1:99999)") || !strings.Contains(got, "still here") {
		t.Errorf("standard error holds %q", got)
	}
	if cfg := Default().Config(); cfg.ApplicationName != "app" || cfg.CallerDepth != 1 || cfg.SyslogHost != "" || cfg.Level != LevelDebug {
		t.Errorf("Init installed %+v", cfg)
	}
}
