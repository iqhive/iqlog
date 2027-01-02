//go:build windows

package iqlog

import (
	"io"
	"os"
)

func prepareSyslog(host, appName string, ws *writerState) (io.Writer, error) { return os.Stderr, nil }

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
func (l *Logger) setCallerDepth(depth int) {
	if depth < 0 {
		depth = 0
	}
	l.updateConfig(func(cfg *loggerConfig) { cfg.callerDepth = depth })
}

// setUseColor forces colour on or off. DisableColor still wins, as it does
// for Config.Color.
func (l *Logger) setUseColor(enabled bool) {
	l.updateConfig(func(cfg *loggerConfig) {
		cfg.colorForced = enabled
		cfg.color = enabled && !cfg.disableColor
	})
	if enabled {
		enableConsoleColor(l.writer.active.Load().configured)
	}
}
func (l *Logger) setFormat(format Format) {
	l.updateConfig(func(cfg *loggerConfig) { cfg.format = format })
}
func (l *Logger) setSyslogHostLegacy(host string) { _ = l.setSyslogHost(host) }
func (l *Logger) setSyslogHost(host string) error {
	if l.writer.active.Load().syslogHost == host {
		// no change: keep the current writer, as the unix implementation does
		return nil
	}
	if host != "" {
		l.Warnf("Syslog is not supported on Windows. Host %s will be ignored.", host)
	}
	return l.replaceWriter(os.Stderr, WriterSync, host)
}
