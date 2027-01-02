package iqlog

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	// defaultServerBuffer is more than defaultBufferSize, because a server can
	// be away for a while.
	defaultServerBuffer = 10_000
	// maxStreamLine and maxDatagramLine are what common syslog servers take: 64
	// KiB for a line on a connection, and far less for a datagram.
	maxStreamLine   = 64 << 10
	maxDatagramLine = 8 << 10
	cutMark         = " [cut]"

	defaultFacility = 3 // daemon
	maxFacility     = 23
	// maxHeaderName is the longest host name that RFC 5424 allows.
	maxHeaderName = 255

	// A sender asks after firstPoll whether what it wrote is confirmed, and then
	// less and less often, up to longestPoll.
	firstPoll   = time.Millisecond
	longestPoll = 200 * time.Millisecond

	// stopWait is how long close waits for a sender that it has stopped. Only
	// the logger's own output can hold that one up.
	stopWait = time.Second
)

var (
	errFacility     = fmt.Errorf("iqlog: the syslog facility must be 1 to %d", maxFacility)
	errServerClosed = errors.New("the server closed the connection")
	errServerSilent = errors.New("the server doesn't confirm what it gets")
)

func splitServerAddress(address string) (network, hostPort string, err error) {
	u, err := url.Parse(address)
	if err != nil || !isServerURL(u) {
		return "", "", fmt.Errorf("iqlog: invalid address %q, which must be tcp://host:port or udp://host:port", address)
	}
	return u.Scheme, net.JoinHostPort(u.Hostname(), u.Port()), nil
}

// isServerURL reports whether u has a scheme, a host and a port, and nothing
// else.
func isServerURL(u *url.URL) bool {
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return (u.Scheme == "tcp" || u.Scheme == "udp") && u.Hostname() != "" && err == nil && port > 0 && *u == url.URL{Scheme: u.Scheme, Host: u.Host}
}

// syslogServer is what a Destination says about its server, with the defaults
// filled in. A sender stays in use as long as this is the same.
type syslogServer struct {
	address  string
	header   string // of every line, between the time and the text
	facility int
	size     int // Destination.BufferSize
}

func newSyslogServer(d Destination, applicationName string) syslogServer {
	host := d.Hostname
	if host == "" {
		host, _ = os.Hostname()
	}
	program := cmp.Or(d.Program, applicationName)
	if program == "" && len(os.Args) > 0 {
		program = filepath.Base(os.Args[0])
	}
	return syslogServer{
		address: d.Address, facility: cmp.Or(d.Facility, defaultFacility), size: d.BufferSize,
		header: " " + headerName(host) + " " + headerName(program) + "[" + strconv.Itoa(os.Getpid()) + "]: ",
	}
}

func headerName(name string) string {
	return sanitizeSyslogTag(cmp.Or(name[:min(len(name), maxHeaderName)], "-"))
}

func syslogSeverity(level Level) int {
	switch {
	case level >= LevelPanic:
		return 2 // critical
	case level >= LevelError:
		return 3
	case level >= LevelWarn:
		return 4
	case level >= LevelInfo:
		return 6
	}
	return 7 // debug
}

// appendSyslogTime appends when as 2006-01-02T15:04:05.000Z07:00. Formatting
// with that layout takes three times as long, as the time package has a
// shortcut for RFC3339 only.
func appendSyslogTime(dst []byte, when time.Time) []byte {
	dst = when.AppendFormat(dst, time.RFC3339)
	zone := len(dst) - len("+07:00")
	if dst[len(dst)-1] == 'Z' {
		zone = len(dst) - len("Z")
	}
	millis := when.Nanosecond() / int(time.Millisecond)
	var fraction [len(".000+07:00")]byte
	fraction[0], fraction[1], fraction[2], fraction[3] = '.', byte('0'+millis/100), byte('0'+millis/10%10), byte('0'+millis%10)
	rest := append(fraction[:len(".000")], dst[zone:]...)
	return append(dst[:zone], rest...)
}

// syslogTiming has the waits of a syslogSender, which tests shorten.
type syslogTiming struct {
	retry   time.Duration // from one attempt to connect to the next
	connect time.Duration // for one attempt
	silent  time.Duration // until a server that confirms nothing counts as gone
	report  time.Duration // from one message about a server to the next
}

// syslogSender sends lines to a syslog server from a goroutine of its own. It
// never holds up a log call, which only adds a line to the queue.
//
// A line stays there until the server's system has confirmed it, as
// confirmedBytes tells. After a lost connection the others are sent again, so
// a line can arrive twice, but it is not lost in a connection that was already
// dead when it was written.
type syslogSender struct {
	destinationErrors
	// tell writes a message to the logger's own output.
	tell func(message string)

	server   syslogServer
	network  string
	hostPort string
	maxLine  int
	timing   syslogTiming
	// These two reach the operating system, and are fields so that tests can
	// stand in for it.
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	confirmed func(conn net.Conn, written int64) int64

	wake  chan struct{} // capacity 1: a change that the goroutine has to see
	ended chan struct{} // closed when the goroutine has ended
	// stopped ends, through stop, when the time for closing is over.
	stopped context.Context
	stop    context.CancelFunc

	dropped atomic.Uint64

	mu        sync.Mutex
	lines     lineQueue
	sent      uint64
	connected bool
	closing   bool
	// progress is closed when lines are confirmed. It is nil unless flush waits.
	progress chan struct{}

	// Only run uses the ones below.
	timer       *time.Timer
	away        bool
	news        string // for the logger's own output
	toldDropped uint64
	toldAt      time.Time
}

func newSyslogSender(server syslogServer, report func(error), tell func(string)) *syslogSender {
	s := &syslogSender{
		destinationErrors: destinationErrors{report: report}, tell: tell, server: server, maxLine: maxStreamLine,
		timing:    syslogTiming{retry: 5 * time.Second, connect: 5 * time.Second, silent: 10 * time.Second, report: time.Minute},
		confirmed: confirmedBytes, wake: make(chan struct{}, 1), ended: make(chan struct{}),
	}
	s.network, s.hostPort, _ = splitServerAddress(server.address) // validateDestination has checked it
	if s.network == "udp" {
		s.maxLine = maxDatagramLine
	}
	dialer := &net.Dialer{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 5 * time.Second, Count: 3}}
	dialer.SetMultipathTCP(false) // confirmedBytes gets no answer about it
	s.dial = dialer.DialContext
	s.stopped, s.stop = context.WithCancel(context.Background())
	return s
}

// add queues text as one line, or drops it when the queue is full. A Fatal or
// Panic record only has to find room in memory, as it is the one that says why
// the program ended.
func (s *syslogSender) add(stamp, text []byte, level Level) {
	var buf [len("<191>")]byte
	priority := strconv.AppendInt(append(buf[:0], '<'), int64(s.server.facility<<3|syslogSeverity(level)), 10)
	priority = append(priority, '>')
	mark := ""
	if room := s.maxLine - len(priority) - len(stamp) - len(s.server.header) - len(lineBreak); len(text) > room {
		mark = cutMark
		text = cutText(text, room-len(mark))
	}
	s.mu.Lock()
	added := (s.lines.count < s.server.size || level.terminal()) &&
		s.lines.add(unsafeString(priority), unsafeString(stamp), s.server.header, unsafeString(text), mark)
	s.mu.Unlock()
	if !added {
		s.dropped.Add(1)
		s.reportDropped()
		return
	}
	s.signal()
}

// cutText returns the first size bytes of text, or up to three less where that
// would split a character.
func cutText(text []byte, size int) []byte {
	for back := range utf8.UTFMax {
		if utf8.RuneStart(text[size-back]) {
			return text[:size-back]
		}
	}
	return text[:size]
}

func (s *syslogSender) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *syslogSender) run() {
	defer close(s.ended)
	s.timer = time.NewTimer(0)
	defer s.timer.Stop()
	var tried time.Time
	for s.awaitLines() {
		s.pause(tried)
		tried = time.Now()
		err := s.serve()
		s.mu.Lock()
		s.connected = false
		s.lines.rewind()
		s.mu.Unlock()
		if err != nil && !s.away && s.stopped.Err() == nil {
			s.away = true
			s.news = fmt.Sprintf("iqlog: cannot send to %s, trying again every %v: %v", s.server.address, s.timing.retry, err)
		}
	}
	if left := s.dropRest(); left > 0 {
		s.tell(fmt.Sprintf("iqlog: %d line(s) were not sent to %s in time", left, s.server.address))
	}
}

// awaitLines returns false when there is nothing left to do. A connection is
// only opened for a line.
func (s *syslogSender) awaitLines() bool {
	for {
		s.tellNews()
		lines, closing := s.waiting()
		switch {
		case s.stopped.Err() != nil, closing && lines == 0:
			return false
		case lines > 0:
			return true
		}
		s.sleep(s.untilNews(), nil)
	}
}

// pause waits until the next attempt to connect is due. That is sooner when
// someone waits for the lines.
func (s *syslogSender) pause(tried time.Time) {
	for s.stopped.Err() == nil {
		s.tellNews()
		s.mu.Lock()
		hurry := s.closing || s.progress != nil
		s.mu.Unlock()
		wait := s.timing.retry
		if hurry {
			wait /= 10
		}
		wait -= time.Since(tried)
		if wait <= 0 {
			return
		}
		s.sleep(wait, nil)
	}
}

// serve opens a connection and sends over it until it fails or is not needed
// any more.
func (s *syslogSender) serve() error {
	ctx, cancel := context.WithTimeout(s.stopped, s.timing.connect)
	defer cancel()
	conn, err := s.dial(ctx, s.network, s.hostPort)
	if err != nil {
		return err
	}
	defer conn.Close()
	// a write can be stuck when the time for closing is over
	defer context.AfterFunc(s.stopped, func() { _ = conn.Close() })()
	s.mu.Lock()
	s.connected = true
	s.mu.Unlock()
	if s.away {
		s.away = false
		s.news = "iqlog: sending to " + s.server.address + " again"
	}
	if s.network == "udp" {
		return s.serveDatagrams(conn)
	}
	return s.serveStream(conn)
}

func (s *syslogSender) serveStream(conn net.Conn) error {
	// A syslog server never answers. Reading shows when it has gone, so that no
	// line is written into a connection that is dead.
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _ = io.Copy(io.Discard, conn)
	}()
	defer func() {
		_ = conn.SetReadDeadline(time.Now())
		<-gone
	}()
	var written, confirmed int64 // bytes on this connection
	defer func() {
		// What is not confirmed is sent again over the next connection. Without
		// this, the system would go on sending it over this one as well.
		if tcp, ok := conn.(*net.TCPConn); ok && written > confirmed && s.stopped.Err() == nil {
			_ = tcp.SetLinger(0)
		}
	}()
	progress, poll := time.Now(), firstPoll
	for {
		s.tellNews()
		serverGone := isClosed(gone)
		before := written + confirmed
		var err error
		if batch := s.unsent(); len(batch) > 0 && !serverGone {
			if written == confirmed {
				progress = time.Now()
			}
			_ = conn.SetWriteDeadline(time.Now().Add(s.timing.silent))
			var n int
			n, err = conn.Write(batch)
			written += int64(n)
			s.wrote(n)
		}
		if now := s.confirmed(conn, written); now > confirmed {
			s.confirm(int(now - confirmed))
			confirmed = now
			progress, poll = time.Now(), firstPoll
		}
		if written+confirmed > before && errors.Is(err, os.ErrDeadlineExceeded) {
			err = nil // the connection is slow, but it works
		}
		lines, closing := s.waiting()
		switch {
		case err != nil:
			return err
		case lines == 0 && (serverGone || closing):
			return nil
		case serverGone || s.stopped.Err() != nil:
			return errServerClosed
		case written > confirmed && time.Since(progress) >= s.timing.silent:
			return errServerSilent
		case len(s.unsent()) > 0:
			continue
		}
		wait := s.untilNews()
		if written > confirmed {
			wait = poll
			poll = min(2*poll, longestPoll)
		}
		s.sleep(wait, gone)
	}
}

func (s *syslogSender) serveDatagrams(conn net.Conn) error {
	for {
		s.tellNews()
		line := s.unsent()
		line = line[:bytes.IndexByte(line, '\n')+1]
		if len(line) > 0 {
			// An error is often about the line before: the server's system said
			// that nobody listens. This one is tried again in any case.
			if _, err := conn.Write(line); err != nil {
				return err
			}
			s.wrote(len(line))
			s.confirm(len(line))
			continue
		}
		if _, closing := s.waiting(); closing || s.stopped.Err() != nil {
			return nil
		}
		s.sleep(s.untilNews(), nil)
	}
}

func (s *syslogSender) unsent() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lines.unsent()
}

func (s *syslogSender) wrote(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines.written(n)
}

func (s *syslogSender) confirm(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent += uint64(s.lines.confirm(n))
	s.endWait()
}

// endWait makes everyone who waits in flush look again. s.mu has to be locked.
func (s *syslogSender) endWait() {
	if s.progress != nil {
		close(s.progress)
		s.progress = nil
	}
}

func (s *syslogSender) waiting() (lines int, closing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lines.count, s.closing
}

// sleep ends early when there is a change, or gone is closed.
func (s *syslogSender) sleep(d time.Duration, gone <-chan struct{}) {
	s.timer.Reset(d)
	select {
	case <-s.wake:
	case <-gone:
	case <-s.stopped.Done():
	case <-s.timer.C:
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// tellNews writes what has changed to the logger's own output, but not more
// often than timing.report says. Of several changes, only the last one counts.
func (s *syslogSender) tellNews() {
	if s.untilNews() > 0 {
		return
	}
	message := s.news
	if dropped := s.dropped.Load(); dropped > s.toldDropped {
		if message != "" {
			message += "; "
		} else {
			message = "iqlog: " + s.server.address + ": "
		}
		message += fmt.Sprintf("%d line(s) did not fit in the queue", dropped-s.toldDropped)
		s.toldDropped = dropped
	}
	s.news, s.toldAt = "", time.Now()
	s.tell(message)
}

// untilNews is how long the goroutine can sleep when it has nothing else to do.
func (s *syslogSender) untilNews() time.Duration {
	if s.news == "" && s.dropped.Load() == s.toldDropped {
		return time.Hour
	}
	return s.timing.report - time.Since(s.toldAt)
}

// flush waits until the server has what was queued before, but not past
// deadline.
func (s *syslogSender) flush(deadline time.Time) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for target := s.sent + uint64(s.lines.count); s.sent < target && s.lines.count > 0; {
		if s.progress == nil {
			s.progress = make(chan struct{})
		}
		progress := s.progress
		s.mu.Unlock()
		s.signal()
		more := inTime(progress, timer.C)
		s.mu.Lock()
		if !more {
			s.endWait() // there is no hurry any more, unless another flush says so
			return
		}
	}
}

// close sends what is queued, and at the deadline drops the rest. If the
// logger's own output hangs while it gets a message about the server, the
// goroutine stays until that output goes on.
func (s *syslogSender) close(deadline time.Time) {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.signal()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ended := inTime(s.ended, timer.C)
	s.stop()
	if !ended {
		timer.Reset(stopWait)
		inTime(s.ended, timer.C)
	}
	s.dropRest()
}

// dropRest empties the queue for good, and returns how many lines it had.
func (s *syslogSender) dropRest() int {
	s.mu.Lock()
	left := s.lines.count
	s.lines = lineQueue{}
	s.endWait() // there is nothing left to wait for
	s.mu.Unlock()
	if left > 0 {
		s.dropped.Add(uint64(left))
		s.report(s.named(errUnwritten(left)))
	}
	return left
}

func (s *syslogSender) hasEnded() bool { return isClosed(s.ended) }

func (s *syslogSender) stats() DestinationStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return DestinationStats{Address: s.server.address, Connected: s.connected, Waiting: s.lines.count, Sent: s.sent, Dropped: s.dropped.Load()}
}
