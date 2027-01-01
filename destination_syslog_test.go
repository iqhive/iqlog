package iqlog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

// fakeServer is a syslog server in memory. The clock of a synctest bubble
// stands still while a goroutine waits for a real connection.
type fakeServer struct {
	mu     sync.Mutex
	down   bool // refuses connections
	silent bool // does not answer to an attempt to connect
	hangs  bool // takes connections but does not read
	// pause is how long the server waits before it reads the next KiB, after it
	// has read that much. Unset, it does not wait.
	pause func(read int) time.Duration
	// confirms returns how much of what was written is confirmed. Unset, it is
	// all of it.
	confirms func(written int64) int64
	tried    []time.Duration
	start    time.Time
	conns    []net.Conn
	lines    []string
}

func (f *fakeServer) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.start.IsZero() {
		f.start = time.Now()
	}
	f.tried = append(f.tried, time.Since(f.start))
	if f.silent {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		return nil, ctx.Err()
	}
	if f.down {
		return nil, errors.New("nobody listens")
	}
	client, server := net.Pipe()
	f.conns = append(f.conns, server)
	if !f.hangs {
		go f.read(server)
	}
	return client, nil
}

func (f *fakeServer) read(conn net.Conn) {
	lines := bufio.NewReader(conn)
	if f.pause != nil {
		lines = bufio.NewReader(&slowReader{conn: conn, pause: f.pause})
	}
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return
		}
		f.mu.Lock()
		f.lines = append(f.lines, line)
		f.mu.Unlock()
	}
}

type slowReader struct {
	conn  net.Conn
	pause func(read int) time.Duration
	read  int
}

func (r *slowReader) Read(p []byte) (int, error) {
	time.Sleep(r.pause(r.read))
	n, err := r.conn.Read(p[:min(len(p), 1024)])
	r.read += n
	return n, err
}

func (f *fakeServer) set(down, hangs bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.hangs = down, hangs
}

func (f *fakeServer) disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, conn := range f.conns {
		_ = conn.Close()
	}
	f.conns = nil
}

func (f *fakeServer) attempts() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tried)
}

func (f *fakeServer) soFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lines)
}

// all returns the lines once everything that was written is read.
func (f *fakeServer) all() []string {
	synctest.Wait()
	return f.soFar()
}

// got returns the texts of all lines, without their headers.
func (f *fakeServer) got() []string { return textsOf(f.all()) }

func textsOf(lines []string) []string {
	var texts []string
	for _, line := range lines {
		_, text, _ := strings.Cut(line, "]: ")
		texts = append(texts, strings.TrimSuffix(text, "\n"))
	}
	return texts
}

func senders(l *Logger) []*syslogSender {
	var all []*syslogSender
	for _, output := range l.writer.destinations.Load().outputs() {
		if sender, ok := output.(*syslogSender); ok {
			all = append(all, sender)
		}
	}
	return all
}

// connectedAndIdle reports whether everything that is queued has been written.
func (s *syslogSender) connectedAndIdle() bool { return s.stats().Connected && len(s.unsent()) == 0 }

// connect gives the servers among l's destinations, in their order, these ones
// to talk to. It has to come before the first record.
func connect(l *Logger, servers ...*fakeServer) {
	for i, sender := range senders(l) {
		sender.dial = servers[i].dial
		if confirms := servers[i].confirms; confirms != nil {
			sender.confirmed = func(_ net.Conn, written int64) int64 { return confirms(written) }
		}
	}
}

const anyServer = "tcp://192.0.2.1:601"

// late is for a server that confirms everything, but only after a while.
func late(by time.Duration) func(written int64) int64 {
	type write struct {
		at    time.Time
		total int64
	}
	var writes []write
	confirmed := int64(0)
	return func(written int64) int64 {
		if len(writes) == 0 || writes[len(writes)-1].total != written {
			writes = append(writes, write{time.Now(), written})
		}
		for len(writes) > 0 && time.Since(writes[0].at) >= by {
			confirmed, writes = writes[0].total, writes[1:]
		}
		return confirmed
	}
}

func TestServerLines(t *testing.T) {
	program := filepath.Base(os.Args[0])
	pid := fmt.Sprintf("[%d]: ", os.Getpid())
	host, _ := os.Hostname()
	at := time.Date(2027, 1, 31, 9, 30, 0, 123_987_654, time.FixedZone("", 13*3600))
	const stamp = "2027-01-31T09:30:00.123+13:00"
	for name, test := range map[string]struct {
		cfg  Config
		d    Destination
		log  func(*Logger)
		want string
	}{
		"console":         {d: Destination{Hostname: "web-1", Program: "app"}, log: func(l *Logger) { l.Info("hello") }, want: "<30>" + stamp + " web-1 app" + pid + "INFO hello"},
		"defaults":        {log: func(l *Logger) { l.Info("hello") }, want: "<30>" + stamp + " " + host + " " + program + pid + "INFO hello"},
		"application":     {cfg: Config{ApplicationName: "my app"}, log: func(l *Logger) { l.Info("") }, want: "<30>" + stamp + " " + host + " my_app" + pid + "INFO "},
		"header injected": {d: Destination{Hostname: "a b\n", Program: "x]: y"}, log: func(l *Logger) { l.Info("m") }, want: "<30>" + stamp + " a_b_ x___y" + pid + "INFO m"},
		"facility":        {d: Destination{Hostname: "h", Program: "p", Facility: 23}, log: func(l *Logger) { l.Info("m") }, want: "<190>" + stamp + " h p" + pid + "INFO m"},
		"trace":           {cfg: Config{Level: LevelTrace}, d: Destination{Hostname: "h", Program: "p", Facility: 1}, log: func(l *Logger) { l.Trace("m") }, want: "<15>" + stamp + " h p" + pid + "DBUG m"},
		"debug":           {d: Destination{Hostname: "h", Program: "p", Level: LevelDebug}, log: func(l *Logger) { l.Debug("m") }, want: "<31>" + stamp + " h p" + pid + "DBUG m"},
		"warn":            {d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) { l.Warn("m") }, want: "<28>" + stamp + " h p" + pid + "WARN m"},
		"error":           {d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) { l.Error("m") }, want: "<27>" + stamp + " h p" + pid + "ERRR m"},
		"fatal":           {cfg: Config{ExitFunc: func(int) {}}, d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) { l.Fatal("m") }, want: "<26>" + stamp + " h p" + pid + "FATL m"},
		"time and color":  {cfg: Config{IncludeTime: true, Color: true, TimestampLayout: "Jan 2 15:04:05"}, d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) { l.Info("m") }, want: "<30>" + stamp + " h p" + pid + "INFO m"},
		"line breaks":     {d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) { l.InfoEvent().Str("k", "a\nb").Msg("one\ntwo\x1b[31m") }, want: "<30>" + stamp + " h p" + pid + `INFO k=a\nb one\ntwo\x1b[31m`},
		"json": {cfg: Config{JSONTimeMode: JSONTimeUTC}, d: Destination{Hostname: "h", Program: "p", Format: FormatJSON}, log: func(l *Logger) { l.InfoEvent().RawJSON("raw", []byte("{\n\"a\":1}")).Msg("one\ntwo") },
			want: "<30>" + stamp + " h p" + pid + `{"time":"2027-01-30T20:30:00.123987Z","level":"INFO","raw":{"a":1},"message":"one\ntwo"}`},
		"record's own time": {cfg: Config{JSONTimeMode: JSONTimeUTC}, d: Destination{Hostname: "h", Program: "p", Format: FormatJSON}, log: func(l *Logger) {
			_ = l.SlogHandler().Handle(context.Background(), slog.NewRecord(time.Date(2026, 5, 6, 7, 8, 9, 9_000_000, time.UTC), slog.LevelInfo, "m", 0))
		}, want: "<30>2026-05-06T07:08:09.009Z h p" + pid + `{"time":"2026-05-06T07:08:09.009000Z","level":"INFO","message":"m"}`},
		"record without time": {cfg: Config{IncludeTime: true}, d: Destination{Hostname: "h", Program: "p"}, log: func(l *Logger) {
			_ = l.SlogHandler().Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0))
		}, want: "<30>" + stamp + " h p" + pid + "INFO m"},
	} {
		synctest.Test(t, func(t *testing.T) {
			server := &fakeServer{}
			test.d.Address, test.cfg.Writer, test.cfg.Now = anyServer, io.Discard, func() time.Time { return at }
			test.cfg.Destinations = []Destination{test.d}
			l := MustNew(test.cfg)
			connect(l, server)
			test.log(l)
			if err := l.Close(); err != nil {
				t.Error(err)
			}
			if got, want := server.all(), []string{test.want + "\n"}; !slices.Equal(got, want) {
				t.Errorf("%s:\n got %q\nwant %q", name, got, want)
			}
		})
	}
}

func TestHeaderName(t *testing.T) {
	for name, want := range map[string]string{
		"": "-", "host": "host", "a b[c]:<d>\n": "a_b_c___d__", strings.Repeat("x", 300): strings.Repeat("x", 255),
	} {
		if got := headerName(name); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
}

func TestSyslogTime(t *testing.T) {
	const layout = "2006-01-02T15:04:05.000Z07:00"
	zones := []*time.Location{time.UTC, time.Local, time.FixedZone("", -90*60), time.FixedZone("", 13*3600)}
	for _, year := range []int{0, 1, 999, 1970, 2027, 9999, 10000, 12345} {
		for _, nanos := range []int{0, 999_999, 1_000_000, 45_000_000, 999_999_999} {
			for _, zone := range zones {
				at := time.Date(year, 6, 7, 8, 9, 10, nanos, zone)
				if got, want := string(appendSyslogTime([]byte("x"), at)), "x"+at.Format(layout); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			}
		}
	}
}

// The header shows the time that the record shows, which is when it was begun.
// The clock is read once for a record, also when no format shows a time.
func TestServerClock(t *testing.T) {
	for _, stamped := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			read, server, own := 0, &fakeServer{}, &recorder{}
			now := func() time.Time { read++; return time.Unix(int64(read), 0).UTC() }
			cfg := Config{Writer: own, Level: LevelWarn, IncludeTime: stamped, Now: now, Destinations: []Destination{{Writer: io.Discard, Level: LevelInfo}, {Address: anyServer, Format: FormatJSON, Level: LevelError}}}
			if stamped {
				cfg.JSONTimeMode = JSONTimeUTC
			}
			l := MustNew(cfg)
			connect(l, server)
			l.Info("not for the server")
			before := read
			event := l.ErrorEvent()
			begun := read
			event.Msg("for the server")
			_ = l.Close()
			wantBefore := 0
			if stamped {
				wantBefore = 1
			}
			if before != wantBefore || begun != before+1 || read != begun {
				t.Errorf("read the clock %d times, and then %d times at the start of a record and %d times at its end", before, begun-before, read-begun)
			}
			at, line := time.Unix(int64(read), 0).UTC(), server.all()[0]
			if want := "<27>" + at.Format("2006-01-02T15:04:05.000Z "); !strings.HasPrefix(line, want) {
				t.Errorf("got %q, want %q", line, want)
			}
			if stamped && (!strings.Contains(line, at.Format(`"time":"2006-01-02T15:04:05.000000Z"`)) || !strings.HasPrefix(own.text(), at.Format("[2006-01-02T15:04:05.000000]"))) {
				t.Errorf("other times in %q and %q", line, own.text())
			}
			if !stamped && strings.Contains(server.got()[0]+own.text(), "1970") {
				t.Errorf("a time that was not asked for: %q and %q", server.got()[0], own.text())
			}
		})
	}
}

// An event that had no use for the time can need it when SetConfig adds
// a server. A panic in the clock must leave SetConfig and Close usable.
func TestLateServerClockPanic(t *testing.T) {
	cfg := Config{Writer: io.Discard, Now: func() time.Time { panic("clock") }, Destinations: []Destination{{Writer: io.Discard}}}
	l := MustNew(cfg)
	late := l.InfoEvent()
	cfg.Destinations = []Destination{{Address: anyServer}}
	if err := l.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if got := recover(); got != "clock" {
				t.Fatalf("panic = %v, want clock", got)
			}
		}()
		late.Msg("late")
	}()
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(l.SetConfig(Config{Writer: io.Discard}), l.Close())
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("clock panic left the destinations locked")
	}
}

func TestServerClockMayReturnZero(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{}
		reads := 0
		l := MustNew(Config{Writer: io.Discard, Now: func() time.Time {
			reads++
			return time.Time{}
		}, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.Info("one")
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		if lines := server.all(); reads != 1 || len(lines) != 1 || !strings.HasPrefix(lines[0], "<30>0001-01-01T00:00:00.000Z ") {
			t.Errorf("clock read %d times, server got %q", reads, lines)
		}
	})
}

// A server must get the same text as a separate logger writes with its format
// and level, next to every other output.
func TestServersGetWhatSeparateLoggersWrite(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 678_901_234, time.UTC)
	for _, base := range []Config{{IncludeTime: true, JSONTimeMode: JSONTimeUTC, CallerDepth: 1}, {Color: true, CallerDepth: 1, CallerPathMode: CallerPathFile}, {Format: FormatJSON, IncludeTime: true, Color: true}, {Level: LevelFatal + 1}} {
		base.Now = func() time.Time { return now }
		for _, others := range [][]Destination{nil, {{}}, {{Format: FormatJSON}}, {{Format: FormatJSON, Level: LevelDebug}, {Level: LevelTrace}}} {
			synctest.Test(t, func(t *testing.T) {
				cfg := base
				cfg.Destinations = others
				own, writers := writeEverything(t, cfg)

				w, servers := &recorder{}, []*fakeServer{{}, {}, {}}
				cfg.Writer, cfg.Destinations = w, []Destination{{Address: anyServer}}
				for _, d := range others {
					d.Writer = &recorder{}
					cfg.Destinations = append(cfg.Destinations, d)
				}
				cfg.Destinations = append(cfg.Destinations, Destination{Address: anyServer, Format: FormatJSON, Level: LevelDebug}, Destination{Address: anyServer, Level: LevelWarn})
				l := MustNew(cfg)
				connect(l, servers...)
				logEverything(l)
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
				sameRecords(t, "logger", w.got(), own)
				for i := range others {
					sameRecords(t, "writer", cfg.Destinations[i+1].Writer.(*recorder).got(), writers[i])
				}
				for i, d := range []Destination{{Level: base.Level}, {Format: FormatJSON, Level: LevelDebug}, {Level: LevelWarn}} {
					alone := base
					alone.Format, alone.Level, alone.IncludeTime, alone.Color = d.Format, d.Level, false, false
					want, _ := writeEverything(t, alone)
					for i := range want {
						want[i] = strings.TrimSuffix(want[i], "\n")
					}
					sameRecords(t, fmt.Sprintf("%+v, %+v, server %d", base, others, i), servers[i].got(), want)
				}
			})
		}
	}
}

func TestServerConfigurationErrors(t *testing.T) {
	for name, d := range map[string]Destination{
		"writer as well": {Writer: io.Discard, Address: anyServer},
		"no scheme":      {Address: "192.0.2.1:601"}, "other scheme": {Address: "http://192.0.2.1:601"}, "no port": {Address: "tcp://192.0.2.1"},
		"empty port": {Address: "tcp://192.0.2.1:"}, "port 0": {Address: "tcp://192.0.2.1:0"}, "huge port": {Address: "tcp://192.0.2.1:65536"},
		"no host": {Address: "tcp://:601"}, "path": {Address: "tcp://192.0.2.1:601/"}, "user": {Address: "tcp://u@192.0.2.1:601"}, "query": {Address: "tcp://192.0.2.1:601?a"},
		"facility": {Address: anyServer, Facility: 24}, "negative facility": {Address: anyServer, Facility: -1},
		"negative size": {Address: anyServer, BufferSize: -1}, "sync policy": {Address: anyServer, OverflowPolicy: OverflowSync}, "unknown format": {Address: anyServer, Format: FormatJSON + 1},
	} {
		l, err := New(Config{Writer: io.Discard, Destinations: []Destination{{Writer: io.Discard}, d}})
		if err == nil {
			_ = l.Close()
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "Destinations[1]") {
			t.Errorf("%s: %q does not say which destination", name, err)
		}
	}
	for address, want := range map[string]string{
		"tcp://logs.internal:601": "tcp logs.internal:601", "udp://192.0.2.1:65535": "udp 192.0.2.1:65535", "tcp://[2001:db8::1]:601": "tcp [2001:db8::1]:601",
	} {
		network, hostPort, err := splitServerAddress(address)
		if got := network + " " + hostPort; err != nil || got != want {
			t.Errorf("%s: got %s, %v", address, got, err)
		}
	}
}

// A server that is away costs the program nothing. It gets its lines when it is
// back, and the logger's own output says what happened, once a minute at most.
func TestServerComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server, own, other := &fakeServer{down: true}, &recorder{}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: other}, {Address: anyServer}}})
		connect(l, server)
		for i := range 3 {
			l.Infof("line %d", i)
		}
		if err := l.Flush(); err != nil || time.Since(start) != 0 {
			t.Errorf("Flush took %v and returned %v", time.Since(start), err)
		}
		time.Sleep(12 * time.Second)
		if stats := l.DestinationStats()[1]; stats != (DestinationStats{Address: anyServer, Waiting: 3}) {
			t.Errorf("while the server is away: %+v", stats)
		}
		server.set(false, false)
		time.Sleep(12 * time.Second)
		if want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 15 * time.Second}; !slices.Equal(server.attempts(), want) {
			t.Errorf("tried to connect at %v, want %v", server.attempts(), want)
		}
		sameRecords(t, "server", server.got(), []string{"INFO line 0", "INFO line 1", "INFO line 2"})
		if stats := l.DestinationStats()[1]; stats != (DestinationStats{Address: anyServer, Connected: true, Sent: 3}) {
			t.Errorf("after the return: %+v", stats)
		}
		time.Sleep(time.Minute - time.Since(start) - 1)
		synctest.Wait()
		messages := func() []string {
			return slices.DeleteFunc(own.got(), func(record string) bool { return strings.HasPrefix(record, "INFO line ") })
		}
		news := []string{"WARN iqlog: cannot send to " + anyServer + ", trying again every 5s: nobody listens\n"}
		sameRecords(t, "within the minute", messages(), news)
		time.Sleep(1)
		synctest.Wait()
		sameRecords(t, "after a minute", messages(), append(news, "WARN iqlog: sending to "+anyServer+" again\n"))
		if len(other.got()) != 3 || len(server.got()) != 3 {
			t.Errorf("messages about a server went to the destinations: %q and %q", other.got(), server.got())
		}

		// a long time away is worth one message, and not one a minute
		server.set(true, false)
		server.disconnect()
		synctest.Wait()
		l.Info("line 3")
		time.Sleep(time.Hour - time.Second)
		if n := len(server.attempts()); n != 4+720 {
			t.Errorf("tried %d times, want 724", n)
		}
		if got := messages()[2:]; !slices.Equal(got, news) {
			t.Errorf("after an hour: %q", got)
		}
		server.set(false, false)
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
}

// An attempt to connect that gets no answer is given up after 5 seconds, or
// when the time for closing is over.
func TestServerDoesNotAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{silent: true}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.Info("record")
		time.Sleep(12 * time.Second)
		if want := []time.Duration{0, 5 * time.Second, 10 * time.Second}; !slices.Equal(server.attempts(), want) {
			t.Errorf("tried to connect at %v, want %v", server.attempts(), want)
		}
		if got := own.text(); !strings.Contains(got, "trying again every 5s: context deadline exceeded\n") {
			t.Errorf("got %q", got)
		}
		start := time.Now()
		if err := l.Close(); err == nil || time.Since(start) != 5*time.Second {
			t.Errorf("Close took %v and returned %v", time.Since(start), err)
		}
	})
}

// A line counts as sent when all of it is confirmed. What is not confirmed when
// the connection is lost is sent again, from the start of a line.
func TestServerConfirmsInPieces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{}, &recorder{}
		var limit atomic.Int64
		server.confirms = func(written int64) int64 { return min(written, limit.Load()) }
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		for i := range 3 {
			l.Infof("line %d", i)
		}
		size := int64(len(server.all()[0]))
		for _, step := range []struct {
			confirmed int64
			sent      uint64
		}{{size - 1, 0}, {size, 1}, {size + 1, 1}, {2*size - 1, 1}} {
			limit.Store(step.confirmed)
			time.Sleep(time.Second)
			if stats := l.DestinationStats()[0]; stats.Sent != step.sent || stats.Waiting != 3-int(step.sent) {
				t.Errorf("%d bytes of lines with %d are confirmed: %+v", step.confirmed, size, stats)
			}
		}
		server.disconnect()
		time.Sleep(10 * time.Second)
		sameRecords(t, "server", server.got(), []string{"INFO line 0", "INFO line 1", "INFO line 2", "INFO line 1", "INFO line 2"})
		limit.Store(1000)
		if err := l.Close(); err != nil {
			t.Error(err)
		}
		if stats := l.DestinationStats()[0]; stats.Sent != 3 || stats.Dropped != 0 {
			t.Errorf("got %+v", stats)
		}
	})
}

// A server that confirms nothing for 10 seconds counts as gone, even if it
// takes what is written. One that is slow does not.
func TestServerStopsConfirming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{}, &recorder{}
		start := time.Now()
		var asked atomic.Int32
		// one byte every nine seconds for a minute, and then no more
		server.confirms = func(written int64) int64 {
			asked.Add(1)
			return min(written, int64(min(time.Since(start), time.Minute)/(9*time.Second)))
		}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		time.Sleep(time.Second)
		l.Info("record")
		time.Sleep(time.Minute)
		if want := []time.Duration{0}; !slices.Equal(server.attempts(), want) {
			t.Errorf("tried to connect at %v, want %v", server.attempts(), want)
		}
		if n := asked.Load(); n > 500 {
			t.Errorf("asked %d times in a minute", n)
		}
		time.Sleep(4 * time.Second)
		// the last byte was confirmed at 54 seconds, and the first attempt began at one
		if want := []time.Duration{0, 63 * time.Second}; len(server.attempts()) != 2 || server.attempts()[1].Round(time.Second) != want[1] {
			t.Errorf("tried to connect at %v, want %v", server.attempts(), want)
		}
		if !strings.Contains(own.text(), "the server doesn't confirm what it gets\n") {
			t.Errorf("got %q", own.got())
		}
		_ = l.Close()
	})
	// the 10 seconds begin with the line, however long there was none
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{confirms: late(9 * time.Second)}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		for range 3 {
			l.Info("record")
			time.Sleep(time.Hour)
		}
		if len(server.attempts()) != 1 || len(server.got()) != 3 || len(own.got()) != 3 {
			t.Errorf("tried to connect at %v, %q", server.attempts(), own.got())
		}
		_ = l.Close()
	})
}

// A connection that takes longer than 10 seconds for a line is slow, but not
// dead. One on which nothing moves for that long is.
func TestSlowServer(t *testing.T) {
	const size = 60_000
	all := func(_ time.Duration, written int64) int64 { return written }
	stops := func(read int) time.Duration {
		if read >= 4<<10 {
			return time.Hour
		}
		return 0
	}
	for name, test := range map[string]struct {
		pause    func(read int) time.Duration
		confirms func(since time.Duration, written int64) int64
		again    time.Duration // when the sender connects for the second time
		arrived  int           // of two lines
	}{
		"2 KiB per second": {func(int) time.Duration { return time.Second / 2 }, all, 0, 2},
		// there is no room for the second line, while the first is confirmed bit by bit
		"confirms slowly": {func(read int) time.Duration {
			if read/1000 == size/1000 {
				return 30 * time.Second
			}
			return 0
		}, func(since time.Duration, written int64) int64 {
			if since > 40*time.Second {
				return written
			}
			return min(written, 1+int64(since/(5*time.Second)))
		}, 0, 2},
		// the first write gets rid of 4 KiB, and the second of nothing
		"stops":                       {stops, all, 20 * time.Second, 0},
		"stops, and confirms nothing": {stops, func(time.Duration, int64) int64 { return 0 }, 10 * time.Second, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			server := &fakeServer{pause: test.pause, confirms: func(written int64) int64 { return test.confirms(time.Since(start), written) }}
			own := &recorder{}
			l := MustNew(Config{Writer: own, Level: LevelWarn, Destinations: []Destination{{Address: anyServer, Level: LevelInfo}}})
			connect(l, server)
			for range 2 {
				l.Info(strings.Repeat("x", size))
			}
			time.Sleep(65 * time.Second)
			attempts := append(server.attempts(), 0)
			if attempts[1] != test.again || len(server.got()) != test.arrived || (len(own.got()) == 0) != (test.again == 0) {
				t.Errorf("%s: tried to connect at %v, %d of 2 lines arrived, messages %q", name, server.attempts(), len(server.got()), own.got())
			}
			server.disconnect()
			_ = l.Close()
			time.Sleep(2 * time.Hour) // the server is still in a pause
		})
	}
}

// Syslog servers and what is in front of them close connections that are idle.
// That is not worth a message, or a wait for the next line.
func TestServerClosesIdleConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.Info("one")
		time.Sleep(time.Minute)
		server.disconnect()
		time.Sleep(time.Hour)
		if stats := l.DestinationStats()[0]; stats.Connected || stats.Sent != 1 {
			t.Errorf("got %+v", stats)
		}
		l.Info("two")
		synctest.Wait()
		sameRecords(t, "server", server.got(), []string{"INFO one", "INFO two"})
		sameRecords(t, "logger", own.got(), []string{"INFO one\n", "INFO two\n"})
		// but one that closes each connection does not get a new one for each line
		for range 100 {
			server.disconnect()
			synctest.Wait()
			l.Info("more")
			synctest.Wait()
		}
		if n := len(server.attempts()); n != 2 {
			t.Errorf("%d connections, want 2", n)
		}
		_ = l.Close()
	})
}

// A line that comes right after the server has closed the connection is not
// written into it, as it could be lost there.
func TestServerGoneBeforeTheLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, own := &fakeServer{}, &recorder{}
		server.confirms = func(written int64) int64 {
			time.Sleep(time.Second) // the sender is busy when both things happen
			return written
		}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.Info("one")
		time.Sleep(500 * time.Millisecond)
		server.disconnect()
		l.Info("two")
		time.Sleep(2 * time.Minute) // messages come once a minute
		sameRecords(t, "server", server.got(), []string{"INFO one", "INFO two"})
		sameRecords(t, "logger", own.got(), []string{
			"INFO one\n", "INFO two\n",
			"WARN iqlog: cannot send to " + anyServer + ", trying again every 5s: the server closed the connection\n",
			"WARN iqlog: sending to " + anyServer + " again\n",
		})
		_ = l.Close()
	})
}

// A server that takes connections but does not read holds up neither the
// program nor another destination.
func TestHangingServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		hangs, good, own, w := &fakeServer{hangs: true}, &fakeServer{}, &recorder{}, &recorder{}
		l := MustNew(Config{Writer: own, Destinations: []Destination{{Writer: w}, {Address: anyServer, BufferSize: 10}, {Address: anyServer}}})
		connect(l, hangs, good)
		const records = 1000
		for i := range records {
			l.Infof("line %d", i)
			if i == 0 {
				synctest.Wait() // for the write that gets stuck
			}
		}
		err := l.Flush()
		if took := time.Since(start); took != 0 {
			t.Errorf("logging and Flush took %v", took)
		}
		if !errors.Is(err, ErrWriteDropped) || !strings.Contains(err.Error(), "(Destinations[1])") || strings.Contains(err.Error(), "(Destinations[2])") {
			t.Errorf("Flush returned %v", err)
		}
		synctest.Wait()
		if len(w.got()) != records || len(good.got()) != records {
			t.Errorf("the other destinations got %d and %d records", len(w.got()), len(good.got()))
		}
		if stats := l.DestinationStats()[1]; stats != (DestinationStats{Address: anyServer, Connected: true, Waiting: 10, Dropped: records - 10}) {
			t.Errorf("got %+v", stats)
		}
		time.Sleep(16 * time.Second)
		// a write fails after 10 seconds, and the next attempt is long due then
		if want := []time.Duration{0, 10 * time.Second}; !slices.Equal(hangs.attempts(), want) {
			t.Errorf("tried to connect at %v, want %v", hangs.attempts(), want)
		}
		want := "WARN iqlog: cannot send to " + anyServer + ", trying again every 5s: write pipe: i/o timeout; 990 line(s) did not fit in the queue\n"
		if got := own.got()[records:]; len(got) != 1 || got[0] != want {
			t.Errorf("got %q, want %q", got, want)
		}
		hangs.set(false, false)
		time.Sleep(10 * time.Minute)
		if got, again := own.got()[records+1:], "WARN iqlog: sending to "+anyServer+" again\n"; !slices.Equal(got, []string{again}) {
			t.Errorf("got %q, want %q", got, again)
		}
		if got := hangs.got(); len(got) != 10 || got[0] != "INFO line 0" || got[9] != "INFO line 9" {
			t.Errorf("got %q", got)
		}
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
}

// Close has 5 seconds, whatever the sender is in the middle of.
func TestCloseWaitsForServers(t *testing.T) {
	const unsent = "WARN iqlog: 3 line(s) were not sent to " + anyServer + " in time\n"
	for name, test := range map[string]struct {
		server   *fakeServer
		idle     time.Duration // between the records and Close
		returns  time.Duration // when the server works again, after Close began
		took     time.Duration
		arrived  int
		messages int
	}{
		"works":                  {server: &fakeServer{}},
		"hangs":                  {server: &fakeServer{hangs: true}, idle: 3 * time.Second, returns: time.Hour, took: 5 * time.Second, messages: 1},
		"is away":                {server: &fakeServer{down: true}, idle: 7 * time.Second, returns: time.Hour, took: 5 * time.Second, messages: 2},
		"is away, other time":    {server: &fakeServer{down: true}, idle: 5300 * time.Millisecond, returns: time.Hour, took: 5 * time.Second, messages: 2},
		"returns":                {server: &fakeServer{down: true}, idle: 6 * time.Second, returns: 1200 * time.Millisecond, took: 1500 * time.Millisecond, arrived: 3, messages: 1},
		"has worked all the way": {server: &fakeServer{}, idle: time.Hour},
	} {
		synctest.Test(t, func(t *testing.T) {
			server, own := test.server, &recorder{}
			l := MustNew(Config{Writer: own, WriterMode: WriterAsync, Destinations: []Destination{{Writer: io.Discard}, {Address: anyServer}}})
			connect(l, server)
			for range 3 {
				l.Info("record")
			}
			time.Sleep(test.idle)
			time.AfterFunc(test.returns, func() { server.set(false, false) })
			start := time.Now()
			err := l.Close()
			if took := time.Since(start); took != test.took {
				t.Errorf("%s: Close took %v, want %v", name, took, test.took)
			}
			stats := l.DestinationStats()[1]
			if test.took == 5*time.Second {
				if err == nil || err.Error() != "iqlog: records not written in time: 3 (Destinations[1])" {
					t.Errorf("%s: Close returned %v", name, err)
				}
				if stats != (DestinationStats{Address: anyServer, Dropped: 3}) {
					t.Errorf("%s: got %+v", name, stats)
				}
				if got := own.got(); got[len(got)-1] != unsent {
					t.Errorf("%s: got %q, want %q at the end", name, got, unsent)
				}
			} else if err != nil || stats != (DestinationStats{Address: anyServer, Sent: 3}) {
				t.Errorf("%s: Close returned %v, and %+v", name, err, stats)
			}
			if n := len(own.got()) - 3; n != test.messages {
				t.Errorf("%s: %d messages: %q", name, n, own.got()[3:])
			}
			l.Info("after the end")
			if l.DestinationStats()[1] != stats {
				t.Errorf("%s: counts a record from after Close", name)
			}
			server.disconnect()
			time.Sleep(2 * time.Hour)
		})
	}
}

// The logger's own output, which gets the messages about a server, can hang as
// well. Close then takes a second longer, and still says what was lost.
func TestCloseWithHangingOutput(t *testing.T) {
	// the first message is that the server is away, the second what was not sent
	for _, hangsAt := range []int32{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			var messages atomic.Int32
			gate := make(chan struct{})
			own := writerFunc(func(p []byte) (int, error) {
				if messages.Add(1) == hangsAt {
					<-gate
				}
				return len(p), nil
			})
			l := MustNew(Config{Writer: own, Level: LevelWarn, Destinations: []Destination{{Address: anyServer, Level: LevelInfo}}})
			connect(l, &fakeServer{down: true})
			l.Info("only for the server")
			time.Sleep(time.Second)
			start := time.Now()
			err := l.Close()
			if took := time.Since(start); took != 6*time.Second {
				t.Errorf("message %d hangs: Close took %v", hangsAt, took)
			}
			if err == nil || err.Error() != "iqlog: records not written in time: 1 (Destinations[0])" {
				t.Errorf("message %d hangs: Close returned %v", hangsAt, err)
			}
			if stats := l.DestinationStats()[0]; stats != (DestinationStats{Address: anyServer, Dropped: 1}) {
				t.Errorf("message %d hangs: got %+v", hangsAt, stats)
			}
			close(gate)
			synctest.Wait()
			if n := messages.Load(); n != hangsAt {
				t.Errorf("message %d hangs: got %d messages", hangsAt, n)
			}
		})
	}
}

// Fatal waits for the servers, and for no longer than 5 seconds. Panic and
// Flush do not, because the program can go on after them.
func TestFatalWaitsForServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, atExit := &fakeServer{down: true}, -1
		var l *Logger
		l = MustNew(Config{Writer: io.Discard, ExitFunc: func(int) { atExit = len(server.got()) }, Destinations: []Destination{{Address: anyServer, BufferSize: 2}}})
		connect(l, server)
		start := time.Now()
		for range 5 {
			l.Info("record")
		}
		func() {
			defer func() { _ = recover() }()
			l.Panic("panic")
		}()
		_ = l.Flush()
		if took := time.Since(start); took != 0 {
			t.Errorf("Panic and Flush took %v", took)
		}
		time.Sleep(time.Second)
		start = time.Now()
		time.AfterFunc(1200*time.Millisecond, func() { server.set(false, false) })
		// others go on logging, which must not keep the program from ending
		var logging sync.WaitGroup
		logging.Go(func() {
			for time.Since(start) < 10*time.Second {
				l.Warn("more")
				time.Sleep(time.Millisecond)
			}
		})
		l.Fatal("the end")
		if took := time.Since(start); took != 1500*time.Millisecond {
			t.Errorf("Fatal took %v", took)
		}
		// a full queue has no room for more records, except those that end the program
		if got := server.got(); atExit < 4 || !slices.Equal(got[:4], []string{"INFO record", "INFO record", "PANC panic", "FATL the end"}) {
			t.Errorf("at the exit, %d lines had arrived: %q", atExit, got)
		}
		logging.Wait()

		server.set(true, false)
		server.disconnect()
		synctest.Wait()
		l.Info("record")
		for i, end := range []func(){func() { l.Fatal("again") }, func() { l.FatalEvent().Discard() }} {
			start = time.Now()
			if end(); time.Since(start) != 5*time.Second {
				t.Errorf("%d: ending without a server took %v", i, time.Since(start))
			}
		}
		// a program that goes on after Fatal is in no hurry any more
		tries := len(server.attempts())
		time.Sleep(58 * time.Second)
		if n := len(server.attempts()) - tries; n != 11 {
			t.Errorf("tried to connect %d times in 58 seconds after Fatal, want 11", n)
		}
		l.SetLevel(LevelFatal + 1)
		cfg := l.Config()
		cfg.Destinations[0].Level = LevelFatal + 1
		server.set(false, false)
		_ = l.SetConfig(cfg)
		_ = l.Close()
	})
}

// Fatal waits for the lines from before, and not until there is none at all.
func TestFatalWhileOthersLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{confirms: late(time.Second)}
		l := MustNew(Config{Writer: io.Discard, ExitFunc: func(int) {}, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		start := time.Now()
		var logging sync.WaitGroup
		logging.Go(func() {
			for time.Since(start) < 10*time.Second {
				l.Info("more")
				time.Sleep(100 * time.Millisecond)
			}
		})
		time.Sleep(3 * time.Second)
		l.Fatal("the end")
		if took := time.Since(start) - 3*time.Second; took < time.Second || took > 1200*time.Millisecond {
			t.Errorf("Fatal took %v", took)
		}
		logging.Wait()
		start = time.Now()
		l.Info("last")
		if err := l.Close(); err != nil || time.Since(start) < time.Second || time.Since(start) > 1200*time.Millisecond {
			t.Errorf("Close took %v and returned %v", time.Since(start), err)
		}
	})
}

// A logger that writes nothing at the level of Fatal still ends the program, and
// waits for the earlier lines.
func TestDisabledFatalWaitsForServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, atExit := &fakeServer{down: true}, -1
		l := MustNew(Config{Writer: io.Discard, Level: LevelFatal + 1, ExitFunc: func(int) { atExit = len(server.got()) }, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.SetLevel(LevelInfo)
		l.Info("record")
		time.Sleep(time.Second)
		server.set(false, false)
		l.SetLevel(LevelFatal + 1)
		start := time.Now()
		l.Fatal("not shown")
		if atExit != 1 || time.Since(start) != 0 {
			t.Errorf("%d of 1 lines had arrived at the exit after %v", atExit, time.Since(start))
		}
		_ = l.Close()
	})
}

func TestReconfiguringServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second, own := &fakeServer{}, &fakeServer{}, &recorder{}
		l := MustNew(Config{Writer: own, ApplicationName: "app", Destinations: []Destination{{Address: anyServer}, {Address: "udp://192.0.2.2:514", Program: "fixed"}}})
		connect(l, first, second)
		before := senders(l)
		l.Info("one")
		synctest.Wait()
		cfg := l.Config()
		if want := []Destination{{Address: anyServer, BufferSize: 10_000}, {Address: "udp://192.0.2.2:514", Program: "fixed", BufferSize: 10_000}}; !slices.Equal(cfg.Destinations, want) {
			t.Errorf("got %+v", cfg.Destinations)
		}
		slices.Reverse(cfg.Destinations)
		cfg.Destinations[1].Level, cfg.Destinations[1].Format = LevelWarn, FormatJSON
		if err := l.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if after := senders(l); after[0] != before[1] || after[1] != before[0] {
			t.Error("a new place, level and format replaced the connections")
		}
		l.Warn("two")
		synctest.Wait()

		// the program name is part of each line, and comes from ApplicationName
		late := l.WarnEvent()
		cfg.ApplicationName = "renamed"
		if err := l.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		renamed := senders(l)
		if renamed[0] != before[1] || renamed[1] == before[0] {
			t.Error("the wrong connection was replaced")
		}
		renamed[1].dial = first.dial
		late.Msg("late")
		start := time.Now()
		if err := l.Close(); err != nil || time.Since(start) != 0 {
			t.Errorf("Close took %v and returned %v", time.Since(start), err)
		}
		sameRecords(t, "first", first.got(), []string{"INFO one", `{"level":"WARN","message":"two"}`, `{"level":"WARN","message":"late"}`})
		sameRecords(t, "second", second.got(), []string{"INFO one", "WARN two", "WARN late"})
		for i, want := range []string{" app[", " app[", " renamed["} {
			if line := first.all()[i]; !strings.Contains(line, want) {
				t.Errorf("got %q, want the program%s", line, want)
			}
		}
		if n := len(own.got()); n != 3 {
			t.Errorf("got %q", own.got())
		}
	})
}

// SetConfig sends what a server that it removes still has to get, and says what
// is lost.
func TestRemovingServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		returns, away, own := &fakeServer{down: true}, &fakeServer{down: true}, &recorder{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: anyServer}, {Address: "tcp://192.0.2.2:601"}}})
		connect(l, returns, away)
		l.Info("record")
		late := l.InfoEvent()
		time.Sleep(time.Second)
		returns.set(false, false)
		start := time.Now()
		if err := l.SetConfig(Config{Writer: own}); err != nil {
			t.Error(err)
		}
		if took := time.Since(start); took != 5*time.Second {
			t.Errorf("SetConfig took %v", took)
		}
		if n := len(l.writer.outputs()); n != 0 {
			t.Errorf("the logger still holds %d replaced senders", n)
		}
		late.Msg("late")
		sameRecords(t, "server", returns.got(), []string{"INFO record"})
		sameRecords(t, "logger", own.got(), []string{"WARN iqlog: 1 line(s) were not sent to tcp://192.0.2.2:601 in time\n", "INFO late\n"})
		if err := l.Close(); err == nil || err.Error() != "iqlog: records not written in time: 1 (Destinations[1])" {
			t.Errorf("Close returned %v", err)
		}
	})
}

// Messages about a server look like the logger's own records, and one that the
// logger's own writer does not survive must not end the program.
func TestServerMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		message := func(cfg Config, terminal bool) []string {
			own, server := &recorder{}, &fakeServer{down: true}
			cfg.Writer, cfg.Now, cfg.Destinations = own, func() time.Time { return time.Unix(0, 0).UTC() }, []Destination{{Address: anyServer, Level: LevelTrace}}
			l := MustNew(cfg)
			state := *l.writer.active.Load()
			state.terminal = terminal
			l.writer.active.Store(&state)
			connect(l, server)
			l.Trace("only for the server")
			synctest.Wait()
			server.set(false, false)
			_ = l.Close()
			return own.got()
		}
		const text = "iqlog: cannot send to " + anyServer + ", trying again every 5s: nobody listens"
		colored := string(ansiColourPrefix(LevelWarn)) + text + "\n"
		for name, test := range map[string]struct {
			cfg      Config
			terminal bool
			want     []string
		}{
			"console":  {Config{IncludeTime: true, CallerDepth: 1}, false, []string{"[1970-01-01T00:00:00.000000] WARN " + text + "\n"}},
			"color":    {Config{Color: true}, false, []string{colored}},
			"terminal": {Config{}, true, []string{colored}},
			"json":     {Config{Format: FormatJSON, JSONTimeMode: JSONTimeUTC, CallerDepth: 1}, false, []string{`{"time":"1970-01-01T00:00:00.000000Z","level":"WARN","message":"` + text + `"}` + "\n"}},
			"warn":     {Config{Level: LevelWarn}, false, []string{"WARN " + text + "\n"}},
			"error":    {Config{Level: LevelError}, false, nil},
		} {
			if got := message(test.cfg, test.terminal); !slices.Equal(got, test.want) {
				t.Errorf("%s:\n got %q\nwant %q", name, got, test.want)
			}
		}

		server := &fakeServer{down: true}
		l := MustNew(Config{Writer: writerFunc(func([]byte) (int, error) { panic("broken") }), Destinations: []Destination{{Address: anyServer, Level: LevelTrace}}})
		connect(l, server)
		l.Trace("record")
		synctest.Wait()
		if err := l.LastWriteError(); err == nil || err.Error() != "iqlog: log writer panicked: broken" {
			t.Errorf("got %v", err)
		}
		server.set(false, false)
		_ = l.Close()
		sameRecords(t, "server", server.got(), []string{"DBUG record"})
	})
}

// A line that is too long is cut between two characters.
func TestServerCutsLongLines(t *testing.T) {
	for address, limit := range map[string]int{anyServer: 64 << 10, "udp://192.0.2.1:514": 8 << 10} {
		for name, text := range map[string]string{"two bytes": strings.Repeat("ü", 40_000), "shifted": "x" + strings.Repeat("ü", 40_000), "three bytes": strings.Repeat("€", 40_000), "JSON": strings.Repeat("ü", 40_000)} {
			synctest.Test(t, func(t *testing.T) {
				server, own := &fakeServer{}, &recorder{}
				d := Destination{Address: address}
				if name == "JSON" {
					d.Format = FormatJSON
				}
				l := MustNew(Config{Writer: own, Destinations: []Destination{d}})
				connect(l, server)
				l.Info(text)
				l.Info("next")
				_ = l.Close()
				lines := server.all()
				line := lines[0]
				if len(line) > limit || len(line) < limit-3 || !utf8.ValidString(line) || !strings.HasSuffix(line, " [cut]\n") {
					t.Errorf("%s, %s: %d bytes, valid %v, end %q", address, name, len(line), utf8.ValidString(line), line[len(line)-10:])
				}
				if len(lines) != 2 || own.got()[0] != "INFO "+text+"\n" {
					t.Errorf("%s, %s: %d lines, and the logger wrote %d bytes", address, name, len(lines), len(own.got()[0]))
				}
			})
		}
	}
	long := newSyslogServer(Destination{Hostname: strings.Repeat("h", 9000), Program: strings.Repeat("p", 9000)}, "")
	if len(long.header) > 600 {
		t.Errorf("the header has %d bytes", len(long.header))
	}
	// the longest line that is not cut
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		l.Info("")
		fits := 64<<10 - len(server.all()[0])
		l.Info(strings.Repeat("x", fits))
		l.Info(strings.Repeat("x", fits+1))
		_ = l.Close()
		whole, cut := server.all()[1], server.all()[2]
		if len(whole) != 64<<10 || strings.Contains(whole, "cut") || len(cut) != 64<<10 || !strings.HasSuffix(cut, "x [cut]\n") {
			t.Errorf("got %d and %d bytes", len(whole), len(cut))
		}
	})
	// bytes that are no text are not taken for one long character
	if got := cutText([]byte("text\xa0\xa0\xa0\xa0\xa0\xa0\xa0\xa0"), 10); len(got) != 10 {
		t.Errorf("got %q", got)
	}
}

// Lines for a server that is away take 16 MiB at most.
func TestServerMemoryIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{down: true}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: anyServer}}})
		connect(l, server)
		for i := range 400 {
			l.InfoEvent().Int("i", i).Msg(strings.Repeat("x", 60_000))
		}
		sender := senders(l)[0]
		total := cap(sender.lines.spare)
		for _, chunk := range sender.lines.chunks {
			total += cap(chunk)
		}
		if stats := l.DestinationStats()[0]; total != 16<<20 || stats.Waiting != 256 || stats.Dropped != 144 {
			t.Errorf("%d bytes, %+v", total, stats)
		}
		server.set(false, false)
		_ = l.Close()
		if got := server.got(); len(got) != 256 || !strings.HasPrefix(got[255], "INFO i=255 ") {
			t.Errorf("got %d lines", len(got))
		}
	})
}

// lineQueue is compared with the plain text of all lines while lines are added,
// written, confirmed in pieces and written again after a lost connection.
func TestLineQueue(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var q lineQueue
		var stream []byte          // every line that was added
		written, confirmed := 0, 0 // how much of it
		left := 0                  // lines
		write := func(n int) {
			if got, want := q.unsent()[:n], stream[written:written+n]; !bytes.Equal(got, want) {
				t.Fatalf("at byte %d: got %.50q, want %.50q", written, got, want)
			}
			q.written(n)
			written += n
		}
		longest := []int{10, 1000, lineChunkSize - 20}[random.IntN(3)]
		for range 400 {
			switch action := random.IntN(10); {
			case action < 4:
				line := fmt.Sprintf("%d:%s", len(stream), strings.Repeat("x", random.IntN(longest)))
				if last := len(q.chunks) - 1; last >= 0 && action == 0 {
					// as long as what is left of the chunk, or one byte less
					left := cap(q.chunks[last]) - len(q.chunks[last]) - random.IntN(2)
					line = strings.Repeat("y", min(max(left, 2), lineChunkSize-1))
				}
				if q.add(line[:2], "", line[2:]) {
					stream = append(append(stream, line...), '\n')
					left++
				} else if len(q.chunks) != maxLineChunks {
					t.Fatalf("no room with %d chunks", len(q.chunks))
				}
			case action < 6:
				write(len(q.unsent()))
			case action < 7:
				write(random.IntN(len(q.unsent()) + 1))
			case action < 9:
				n := written - confirmed
				if action == 7 {
					n = random.IntN(n + 1)
				}
				want := bytes.Count(stream[confirmed:confirmed+n], lineBreak)
				if got := q.confirm(n); got != want {
					t.Fatalf("confirmed %d lines, want %d", got, want)
				}
				confirmed += n
				left -= want
			default:
				confirmed = bytes.LastIndexByte(stream[:confirmed], '\n') + 1
				written = confirmed
				q.rewind()
			}
			if q.count != left {
				t.Fatalf("%d lines left, want %d", q.count, left)
			}
			for i, chunk := range q.chunks {
				if cap(chunk) != lineChunkSize {
					t.Fatalf("chunk %d of %d has grown to %d bytes", i, len(q.chunks), cap(chunk))
				}
			}
		}
		for len(q.unsent()) > 0 {
			write(len(q.unsent()))
		}
		q.confirm(written - confirmed)
		if written != len(stream) || q.count != 0 || len(q.chunks) > 1 || len(q.unsent()) != 0 {
			t.Fatalf("wrote %d of %d bytes, and %d lines in %d chunks are left", written, len(stream), q.count, len(q.chunks))
		}
	}
}

// Chunks are used again, also when the queue is never empty.
func TestLineQueueReusesChunks(t *testing.T) {
	var q lineQueue
	line := strings.Repeat("x", 999)
	for range 70 {
		q.add(line)
	}
	if n := testing.AllocsPerRun(10, func() {
		for range 1000 {
			q.add(line)
			q.written(len(q.unsent()))
			q.confirm(1000)
		}
	}); n != 0 {
		t.Errorf("%v allocations for a thousand lines", n)
	}
}

// realServer is a syslog server with a real connection, for what only the
// operating system can tell.
type realServer struct {
	fakeServer
	listener net.Listener
}

func startServer(t *testing.T, address string) *realServer {
	t.Helper()
	var listener net.Listener
	eventually(t, "listening on "+address, func() bool {
		var err error
		listener, err = net.Listen("tcp", address) // a port can stay in use for a moment
		return err == nil
	})
	s := &realServer{listener: listener}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			hangs := s.hangs
			s.mu.Unlock()
			if !hangs {
				go s.read(conn)
			}
		}
	}()
	t.Cleanup(s.stop)
	return s
}

func (s *realServer) stop() {
	_ = s.listener.Close()
	s.disconnect()
}

// got returns what has arrived so far.
func (s *realServer) got() []string { return textsOf(s.soFar()) }

func (s *realServer) address() string { return "tcp://" + s.listener.Addr().String() }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// hasten shortens the waits of l's senders. It has to come before the first
// record.
func hasten(l *Logger) {
	for _, sender := range senders(l) {
		sender.timing.retry, sender.timing.silent = 20*time.Millisecond, 200*time.Millisecond
	}
}

// Lines that a server did not confirm arrive after it has restarted, in order.
func TestServerRestarts(t *testing.T) {
	server := startServer(t, "127.0.0.1:0")
	address := server.listener.Addr().String()
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: "tcp://" + address}}})
	hasten(l)
	var all []string
	const rounds, lines = 5, 200
	for round := range rounds {
		for i := range lines {
			l.Infof("line %d", round*(lines+1)+i)
		}
		last := fmt.Sprintf("INFO line %d", round*(lines+1)+lines-1)
		eventually(t, "lines before the restart", func() bool { return slices.Contains(server.got(), last) })
		server.stop()
		if runtime.GOOS != "linux" {
			// A line that goes into the old connection now is lost there, because
			// other systems do not say what has arrived.
			eventually(t, "the end of the connection", func() bool { return !l.DestinationStats()[0].Connected })
		}
		l.Infof("line %d", round*(lines+1)+lines)
		all = append(all, server.got()...)
		server = startServer(t, address)
	}
	if err := l.Close(); err != nil {
		t.Error(err)
	}
	eventually(t, "the last line", func() bool { return slices.Contains(server.got(), fmt.Sprintf("INFO line %d", rounds*(lines+1)-1)) })
	next := 0
	for _, text := range append(all, server.got()...) {
		n := 0
		if _, err := fmt.Sscanf(text, "INFO line %d", &n); err != nil || n > next {
			t.Fatalf("got %q after line %d", text, next-1)
		}
		next = max(next, n+1)
	}
	if next != rounds*(lines+1) {
		t.Errorf("got %d of %d lines", next, rounds*(lines+1))
	}
}

// The buffers of the system fill up when a server does not read, and then
// nothing more is confirmed. Once it reads again, it gets every line.
func TestRealServerHangs(t *testing.T) {
	for name, test := range map[string]struct {
		confirmed func(net.Conn, int64) int64
		resets    bool
	}{
		// what is still on its way over the old connection is taken back
		"this system": {confirmedBytes, runtime.GOOS == "linux"},
		// and where it counts as sent, it has to arrive
		"other systems": {func(_ net.Conn, written int64) int64 { return written }, false},
	} {
		server := startServer(t, "127.0.0.1:0")
		server.set(false, true)
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: server.address()}}})
		hasten(l)
		senders(l)[0].confirmed = test.confirmed
		long := strings.Repeat("x", 30_000)
		const records = 500 // more than the system keeps
		for i := range records {
			l.Infof("%d %s", i, long)
		}
		connections := func() []net.Conn {
			server.mu.Lock()
			defer server.mu.Unlock()
			return slices.Clone(server.conns)
		}
		eventually(t, "another connection", func() bool { return len(connections()) > 1 })
		if stats := l.DestinationStats()[0]; stats.Waiting == 0 || stats.Waiting+int(stats.Sent) != records {
			t.Errorf("%s: got %+v", name, stats)
		}
		server.set(false, false)
		for _, conn := range connections()[1:] {
			go server.read(conn)
		}
		first, err := io.ReadAll(connections()[0])
		if reset := err != nil; reset != test.resets {
			t.Errorf("%s: the old connection ended with %v", name, err)
		}
		if err := l.Close(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if stats := l.DestinationStats()[0]; stats.Sent != records || stats.Dropped != 0 {
			t.Errorf("%s: got %+v", name, stats)
		}
		all := strings.SplitAfter(string(first), "\n")
		missing := 0
		eventually(t, name+": all lines", func() bool {
			arrived := map[int]bool{}
			for _, text := range append(server.got(), textsOf(all[:len(all)-1])...) {
				var i int
				if _, err := fmt.Sscanf(text, "INFO %d ", &i); err != nil || len(text) < len(long) {
					t.Fatalf("%s: got %.100q", name, text)
				}
				arrived[i] = true
			}
			missing = records - len(arrived)
			return missing == 0
		})
	}
}

// When the time for closing is over, the sender does not take back what the
// system is still sending.
func TestClosingLeavesLinesToTheSystem(t *testing.T) {
	server := startServer(t, "127.0.0.1:0")
	server.set(false, true)
	for range 20 {
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: server.address()}}})
		sender := senders(l)[0]
		sender.confirmed = func(net.Conn, int64) int64 { return 0 }
		l.Info("record")
		eventually(t, "a written line", func() bool { return sender.connectedAndIdle() })
		sender.close(time.Now())
		var conn net.Conn
		eventually(t, "the connection", func() bool {
			server.mu.Lock()
			defer server.mu.Unlock()
			if len(server.conns) == 0 {
				return false
			}
			conn, server.conns = server.conns[0], nil
			return true
		})
		if got, err := io.ReadAll(conn); err != nil || !strings.HasSuffix(string(got), "INFO record\n") {
			t.Fatalf("got %q, %v", got, err)
		}
		_ = conn.Close()
	}
}

// Multipath TCP, which a GODEBUG setting switches on for a whole program, leaves
// confirmedBytes without an answer.
func TestServerConnectionIsNotMultipath(t *testing.T) {
	t.Setenv("GODEBUG", "multipathtcp=1")
	server := startServer(t, "127.0.0.1:0")
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: server.address()}}})
	defer l.Close()
	conn, err := senders(l)[0].dial(t.Context(), "tcp", server.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if multipath, err := conn.(*net.TCPConn).MultipathTCP(); multipath || err != nil {
		t.Errorf("got multipath %v, %v", multipath, err)
	}
}

// What is only in the buffers of this system is not confirmed.
func TestConfirmedBytes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	other, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if runtime.GOOS != "linux" {
		if got := confirmedBytes(conn, 100); got != 100 {
			t.Errorf("%d of 100 bytes are confirmed", got)
		}
		return
	}
	// nobody reads, so the buffers of both sides run full
	chunk, written := make([]byte, 64<<10), int64(0)
	eventually(t, "full buffers", func() bool {
		_ = conn.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
		n, _ := conn.Write(chunk)
		written += int64(n)
		confirmed := confirmedBytes(conn, written)
		return n == 0 && confirmed > 0 && confirmed < written
	})
	go io.Copy(io.Discard, other)
	eventually(t, "the rest", func() bool { return confirmedBytes(conn, written) == written })
	_ = conn.Close()
	if got := confirmedBytes(conn, written+1); got != 0 {
		t.Errorf("a closed connection confirms %d bytes", got)
	}
}

// A datagram that cannot be sent is tried again.
func TestServerMissesDatagram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{}
		l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: "udp://192.0.2.1:514"}}})
		connect(l, server)
		l.Info("one")
		synctest.Wait()
		server.disconnect()
		l.Info("two")
		synctest.Wait()
		if stats := l.DestinationStats()[0]; stats.Sent != 1 || stats.Waiting != 1 || stats.Connected {
			t.Errorf("got %+v", stats)
		}
		time.Sleep(5 * time.Second)
		sameRecords(t, "server", server.got(), []string{"INFO one", "INFO two"})
		_ = l.Close()
	})
}

func TestServerGetsDatagrams(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := MustNew(Config{Writer: io.Discard, Destinations: []Destination{{Address: "udp://" + conn.LocalAddr().String()}}})
	hasten(l)
	buf := make([]byte, 64<<10)
	for i := range 20 {
		l.Infof("line %d", i)
		if i == 10 {
			l.Infof("line 10 again, %s", strings.Repeat("x", 9000))
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var got []string
	for range 21 {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatal(err)
		}
		if n > maxDatagramLine || bytes.Count(buf[:n], lineBreak) != 1 || buf[n-1] != '\n' {
			t.Errorf("got a datagram of %d bytes: %.100q", n, buf[:n])
		}
		got = append(got, textsOf([]string{string(buf[:n])})...)
	}
	if got[0] != "INFO line 0" || got[20] != "INFO line 19" || !strings.HasSuffix(got[11], "x [cut]") {
		t.Errorf("got %.100q", got)
	}
	eventually(t, "the counts", func() bool { return l.DestinationStats()[0].Sent == 21 })
	if runtime.GOOS != "linux" {
		_ = l.Close()
		return // others may not report that nobody listens
	}
	// The system reports that nobody listens for a line, and the next one is
	// tried again until somebody does.
	address := conn.LocalAddr().String()
	_ = conn.Close()
	eventually(t, "a failure", func() bool {
		l.Info("lost")
		time.Sleep(time.Millisecond)
		return l.DestinationStats()[0].Waiting > 0
	})
	if conn, err = net.ListenPacket("udp", address); err != nil {
		t.Skip("the port is taken:", err)
	}
	defer conn.Close()
	if err := l.Close(); err != nil {
		t.Error(err)
	}
	if stats := l.DestinationStats()[0]; stats.Waiting != 0 || stats.Dropped != 0 {
		t.Errorf("got %+v", stats)
	}
}

// Many goroutines log to two servers while the destinations change. Every line
// arrives once at the server that stays, and in the order of its goroutine.
func TestServersUnderLoad(t *testing.T) {
	stays, changes := startServer(t, "127.0.0.1:0"), startServer(t, "127.0.0.1:0")
	configure := func(l *Logger, size int) {
		cfg := Config{Writer: io.Discard, Destinations: []Destination{{Address: stays.address(), BufferSize: 1 << 20}, {Address: changes.address(), BufferSize: size, Format: FormatJSON}}}
		if err := l.SetConfig(cfg); err != nil {
			t.Error(err)
		}
	}
	l := MustNew(Config{Writer: io.Discard})
	configure(l, 1<<20)
	const goroutines, records = 8, 2000
	var logging sync.WaitGroup
	for g := range goroutines {
		logging.Go(func() {
			for i := range records {
				l.InfoEvent().Int("g", g).Int("i", i).Msg("record")
				if i%500 == 0 {
					_ = l.DestinationStats()
					_ = l.Flush()
				}
			}
		})
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for size := 1 << 19; ; size++ {
			select {
			case <-stop:
				return
			default:
				configure(l, size)
			}
		}
	}()
	logging.Wait()
	close(stop)
	<-stopped
	if err := l.Close(); err != nil {
		t.Error(err)
	}
	eventually(t, "all lines", func() bool { return len(stays.got()) >= goroutines*records && len(changes.got()) >= goroutines*records })
	next := [goroutines]int{}
	for _, text := range stays.got() {
		g, i := 0, 0
		if _, err := fmt.Sscanf(text, "INFO g=%d i=%d record", &g, &i); err != nil || next[g] != i {
			t.Fatalf("got %q, want i=%d", text, next[g])
		}
		next[g]++
	}
	seen := map[string]int{}
	for _, text := range changes.got() {
		seen[text]++
	}
	if len(seen) != goroutines*records || len(changes.got()) != goroutines*records {
		t.Errorf("the other server got %d lines, %d of them different", len(changes.got()), len(seen))
	}
}

// A record for a server takes no allocation, neither in the log call nor in the
// goroutine that sends it.
func TestServersDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates for its own bookkeeping")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	l := MustNew(Config{Writer: io.Discard, IncludeTime: true, JSONTimeMode: JSONTimeUTC, Destinations: []Destination{
		{Address: "tcp://" + listener.Addr().String(), Facility: 23}, {Address: "tcp://" + listener.Addr().String(), Format: FormatJSON}, {Address: "udp://" + conn.LocalAddr().String()},
	}})
	defer l.Close()
	for name, pause := range map[string]time.Duration{"steady": 0, "one at a time": 2 * time.Millisecond} {
		runs := 2000
		if pause > 0 {
			runs = 100
		}
		log := func() {
			l.InfoEvent().Str("rate", "15").Int("low", 16).Msg("message")
			if pause > 0 {
				time.Sleep(pause)
			}
		}
		runtime.GC()
		for range 100 {
			log()
		}
		if n := testing.AllocsPerRun(runs, log); n != 0 {
			t.Errorf("%s: %v allocations per record", name, n)
		}
	}
	if stats := l.DestinationStats(); stats[0].Dropped != 0 || stats[1].Dropped != 0 || stats[0].Sent == 0 {
		t.Errorf("got %+v", stats)
	}
}
