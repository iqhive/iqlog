//go:build !windows

package iqlog

import (
	"io"
	"log/syslog"
	"os"
)

// prepareSyslog dials host. The connection belongs to the logger that owns ws,
// which closes it when it is retired.
func prepareSyslog(host, appName string, ws *writerState) (io.Writer, error) {
	tag := sanitizeSyslogTag(appName)
	w, err := syslog.Dial("udp", syslogAddr(host), syslog.LOG_DAEMON|syslog.LOG_INFO, tag)
	if err != nil {
		return nil, err
	}
	return &ownedWriter{Writer: w, closer: w, opener: opener{ws}, tag: tag}, nil
}

// installAsyncWriter queues w behind a fresh async writer. The queue is
// retired again when it cannot be installed, so a closed logger does not
// leak its goroutine.
func (l *Logger) installAsyncWriter(w io.Writer, capacity int, policy OverflowPolicy, mode WriterMode) error {
	if nilWriter(w) {
		return errNilWriter
	}
	aw := newAsyncWriter(w, capacity, policy, l.queueError, &l.writer.writeMu)
	if err := l.replaceWriter(aw, mode, ""); err != nil {
		_ = aw.Close()
		return err
	}
	return nil
}

func (l *Logger) setAsyncWriter(w io.Writer, capacity int, policy OverflowPolicy) error {
	return l.installAsyncWriter(w, capacity, policy, WriterAsync)
}
func (l *Logger) setAsyncWriterLegacy(w io.Writer) error {
	return l.setAsyncWriter(w, 1000, OverflowBlock)
}

func (l *Logger) setRingBufferWriter(w io.Writer, capacity int, policy OverflowPolicy) error {
	return l.installAsyncWriter(w, capacity, policy, WriterRing)
}
func (l *Logger) setRingBufferWriterLegacy(w io.Writer) error {
	return l.setRingBufferWriter(w, 10000, OverflowSync)
}

func (l *Logger) getWriter() io.Writer {
	return l.writer.active.Load().out
}
func (l *Logger) setApplicationName(name string) {
	l.updateConfig(func(cfg *loggerConfig) { cfg.applicationName = name })
}
func (l *Logger) setCallerDepth(d int) {
	if d < 0 {
		d = 0
	}
	l.updateConfig(func(cfg *loggerConfig) { cfg.callerDepth = d })
}

// setUseColor forces colour on or off. DisableColor still wins, as it does
// for Config.Color.
func (l *Logger) setUseColor(d bool) {
	l.updateConfig(func(cfg *loggerConfig) {
		cfg.colorForced = d
		cfg.color = d && !cfg.disableColor
	})
}
func (l *Logger) setFormat(format Format) {
	l.updateConfig(func(cfg *loggerConfig) { cfg.format = format })
}

func (l *Logger) setSyslogHostLegacy(newhost string) {
	_ = l.setSyslogHost(newhost)
}
func (l *Logger) setSyslogHost(newhost string) error {
	newhost = syslogAddr(newhost)
	appName := l.config.Load().applicationName
	state := l.writer.active.Load()
	unchanged := syslogAddr(state.syslogHost) == newhost
	if unchanged && newhost != "" {
		// the records go elsewhere when NativeLog took precedence over the
		// host, and a connection keeps the tag it was dialled with
		conn, ok := state.configured.(*ownedWriter)
		unchanged = ok && conn.tag == sanitizeSyslogTag(appName)
	}
	if unchanged {
		// no change
		l.Debugf("Syslog host not changed to (%s) - already set to that", newhost)
		return nil
	}
	if newhost == "" {
		l.Info("Log output changed to StdErr")
		return l.replaceWriter(os.Stderr, WriterSync, "")
	}
	conn, err := prepareSyslog(newhost, appName, l.writer)
	if err != nil {
		// keep the current writer rather than terminating the host process;
		// a logging library must not exit the application
		l.Errorf("ERROR: Unable to init syslog to (%s): %v", newhost, err)
		return err
	}
	if err := l.replaceWriter(conn, WriterSync, newhost); err != nil {
		// the logger turned out to be closed already
		_ = l.writer.retireWriter(conn, nil)
		return err
	}
	return nil
}
