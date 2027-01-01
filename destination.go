package iqlog

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sync"
	"time"
)

// Destination is an output that gets records in addition to the logger's own,
// which is the one that Writer, SyslogHost or NativeLog in Config selects. It
// is either a Writer or the syslog server at an Address.
//
// Each destination has a queue and a goroutine, which Close ends, so all of
// them write at the same time. One that is slow, fails or hangs does not affect
// the others until its queue is full. A Writer then holds up a log call for
// about a second at most, and a server not at all.
type Destination struct {
	// Writer gets each record in one Write call, and never two calls at the
	// same time. The logger does not close it. A writer that is used twice, by
	// two destinations or by a destination and the logger itself, has to be
	// safe for concurrent use, as an *os.File is. So does one that SetConfig
	// moves from one of these uses to the other, or that hangs and comes back
	// in another func or struct.
	Writer io.Writer
	// Address is tcp://host:port or udp://host:port. The server gets each record
	// as one line:
	//
	//	<30>2027-01-31T09:30:00.123+13:00 host program[42]: INFO message
	//
	// The time is that of the record. A console record comes without colour and
	// without showing its time once more, and a JSON record is sent whole. Lines
	// that are longer than 64 KiB, or 8 KiB over UDP, are cut and end in "[cut]".
	//
	// The sender tries every 5 seconds to connect to a server that is away.
	// On Linux, a line sent over TCP stays in the queue until the server's system
	// has confirmed it, and is sent again after a lost connection, so it can
	// arrive twice. Nothing is encrypted, so use it in a trusted network only.
	//
	// Problems with a server are written to the logger's own output as warnings,
	// at most once a minute. Close and Fatal wait up to 5 seconds for the
	// lines that are queued, but Flush and Panic do not wait for a server.
	Address string
	// Hostname is where the lines for a server say they come from. Unset, it is
	// that of the system.
	Hostname string
	// Program is the program name in the lines for a server. Unset, it is
	// Config.ApplicationName, or else the name of the executable.
	Program string
	// Facility is the syslog facility of the lines for a server, 1 to 23. Zero
	// means 3 (daemon).
	Facility int
	// Format is the destination's own. Unset, it is FormatConsole, also when the
	// logger writes JSON. Console records are coloured if Writer is a terminal
	// and Config.DisableColor is not set.
	Format Format
	// Level is the lowest level the destination gets. It can be lower or
	// higher than the logger's. Unset, it is the logger's, also after SetLevel.
	Level Level
	// BufferSize is how many records can wait for the destination. Zero means
	// 1000 for a Writer and 10000 for a server. Fatal and Panic records for a
	// server can go beyond it, but its lines never take more than 16 MiB of
	// memory.
	BufferSize int
	// OverflowPolicy is for records that find the queue of a Writer full. Those
	// for a server are dropped in any case.
	//
	// With OverflowBlock, the default, a log call waits for room, for about a
	// second at most, however many destinations are full. One that has no room
	// by then counts as stuck: what does not fit is dropped without waiting,
	// until half of the queue is free again. With OverflowDrop a log call does
	// not wait at all, except that a Fatal or Panic record waits under either
	// policy. There is no OverflowSync, because a log call never writes to a
	// destination itself.
	OverflowPolicy OverflowPolicy
}

// DestinationStats counts the records of one destination. Each counts once, as
// waiting first and then as sent or dropped.
type DestinationStats struct {
	// Address is that of a server, and Connected says whether there is a
	// connection to it, which is only opened for a record. Over UDP that means
	// no more than that the last record could be sent.
	Address   string
	Connected bool
	// Waiting records are in the queue, or being written, or not confirmed by
	// the server.
	Waiting int
	// Sent records are written. Those for a server are confirmed as well, except
	// over UDP and on systems other than Linux.
	Sent uint64
	// Dropped records are lost, because the queue was full, the write failed,
	// or the time was up when the destination was closed.
	Dropped uint64
}

// DestinationStats returns the counts of every destination, in the order of
// Config.Destinations. They start when the destination is configured, and go on
// for as long as SetConfig lets it keep its queue.
func (l *Logger) DestinationStats() []DestinationStats {
	set := l.writer.destinations.Load()
	if set == nil {
		return nil
	}
	stats := make([]DestinationStats, len(set.all))
	for i, d := range set.all {
		stats[i] = d.output.stats()
	}
	return stats
}

var (
	errDestinationOutput = errors.New("iqlog: a destination needs either a Writer or an Address")
	errDestinationSync   = errors.New("iqlog: a destination cannot use OverflowSync")
)

func validateDestination(d Destination, cfg Config) error {
	hasAddress := d.Address != ""
	switch {
	case hasAddress != nilWriter(d.Writer):
		return errDestinationOutput
	case d.Facility < 0 || d.Facility > maxFacility:
		return errFacility
	case d.Format > FormatJSON:
		return errFormat
	case d.OverflowPolicy == OverflowSync:
		return errDestinationSync
	case d.OverflowPolicy > OverflowSync:
		return errOverflowPolicy
	}
	if hasAddress {
		if _, _, err := splitServerAddress(d.Address); err != nil {
			return err
		}
	}
	if err := validateJSONTime(d.Format, cfg); err != nil {
		return err
	}
	return validateBufferSize(d.BufferSize)
}

// normalizeDestinations returns a copy, so that the caller can go on using its
// slice.
func normalizeDestinations(destinations []Destination) []Destination {
	destinations = slices.Clone(destinations)
	for i := range destinations {
		d := &destinations[i]
		if d.Level != LevelUnknown {
			d.Level = clampLevel(d.Level)
		}
		if d.BufferSize == 0 {
			d.BufferSize = defaultBufferSize
			if d.Address != "" {
				d.BufferSize = defaultServerBuffer
			}
		}
	}
	return destinations
}

// destinationSet is the destinations of one configuration. Apart from the lock
// and closed, it is not modified once it is in use.
type destinationSet struct {
	// mu is held for reading while a record is handed out. When closed is set,
	// no more come from this set.
	mu     sync.RWMutex
	closed bool

	all []destination
	// formats has the formats of all destinations, following those of the ones
	// that go by the logger's level, and atLevel, for every level, those of the
	// others that want it.
	formats   formatSet
	following formatSet
	atLevel   [LevelFatal + 1]formatSet
	// lowest is the lowest level that one of them asks for by itself, and above
	// LevelFatal when none does.
	lowest Level
	// color is set when one of them shows colour.
	color bool
}

// formatSet has the bit 1<<format set for each Format in it.
type formatSet uint8

const (
	bothFormats formatSet = 1<<FormatConsole | 1<<FormatJSON
	// forServer goes along with the format that a syslog server wants: its line
	// begins with the time of the record, whether the format shows one or not.
	forServer formatSet = 1 << (FormatJSON + 1)
)

type destination struct {
	Destination
	color  bool
	server syslogServer // for an Address
	output destinationOutput
}

// destinationOutput works off what a destination gets. It is a destinationQueue
// for a Writer and a syslogSender for an Address.
type destinationOutput interface {
	setIndex(index int)
	run()
	flush(deadline time.Time)
	// close comes once, after the last record.
	close(deadline time.Time)
	// hasEnded reports whether run has returned.
	hasEnded() bool
	stats() DestinationStats
}

// newDestinationSet returns nil when there are no destinations. They have no
// outputs yet: it probes the callers' writers, which must not happen under the
// lock that useDestinations needs.
func (l *Logger) newDestinationSet(destinations []Destination, cfg *loggerConfig) *destinationSet {
	if len(destinations) == 0 {
		return nil
	}
	set := &destinationSet{lowest: LevelFatal + 1}
	for _, configured := range destinations {
		d := destination{Destination: configured}
		wants := formatSet(1) << d.Format
		if d.Address != "" {
			d.server = newSyslogServer(configured, cfg.applicationName)
			wants |= forServer
		} else {
			d.color = d.Format == FormatConsole && l.colorsDestination(cfg, d.Writer)
		}
		set.all = append(set.all, d)
		set.color = set.color || d.color
		set.formats |= wants
		if d.Level == LevelUnknown {
			set.following |= wants
			continue
		}
		set.lowest = min(set.lowest, d.Level)
		for level := d.Level; level <= LevelFatal; level++ {
			set.atLevel[level] |= wants
		}
	}
	return set
}

func (set *destinationSet) uses(format Format) bool {
	return set != nil && set.formats&(1<<format) != 0
}

// wanted returns the formats in which the logger that cfg belongs to, or a
// destination, wants a record at level.
func (set *destinationSet) wanted(level Level, cfg *loggerConfig) formatSet {
	formats := set.atLevel[level]
	if level >= cfg.level {
		formats |= set.following | 1<<cfg.format
	}
	return formats
}

// colorsDestination is colorsTerminal for a destination. Config.Color is for
// the logger's own writer: a file next to it stays plain.
func (l *Logger) colorsDestination(cfg *loggerConfig, w io.Writer) bool {
	if cfg.color {
		l.writer.detectColor.Store(true)
	}
	return l.writer.detectColor.Load() && terminalWriter(w)
}

// useDestinations makes set the current one and returns the outputs that it has
// no use for, which are to be closed. A destination keeps its output unless its
// settings have changed. l.writer.mu has to be locked.
func (l *Logger) useDestinations(set *destinationSet) []destinationOutput {
	old := l.writer.destinations.Load()
	left := old.outputs()
	if set != nil {
		for i := range set.all {
			d := &set.all[i]
			if unchanged := slices.IndexFunc(left, d.canKeep); unchanged >= 0 {
				d.output = left[unchanged]
				left = slices.Delete(left, unchanged, unchanged+1)
			}
		}
	}
	l.writer.leaving = append(slices.DeleteFunc(l.writer.leaving, destinationOutput.hasEnded), left...)
	if set != nil {
		for i := range set.all {
			l.startOutput(&set.all[i], i)
		}
	}
	if old != nil {
		// The new set comes into use under the lock. A record that still went to
		// the old one after that could come before one that was written earlier.
		old.mu.Lock()
		defer old.mu.Unlock()
		old.closed = true
	}
	l.writer.destinations.Store(set)
	return left
}

// startOutput gives d, which is at index, an output if it has not kept one.
func (l *Logger) startOutput(d *destination, index int) {
	switch {
	case d.output != nil:
		d.output.setIndex(index)
		return
	case d.Address != "":
		d.output = newSyslogSender(d.server, l.recordWriteErr, l.warnOnOwnOutput)
	default:
		queue := newDestinationQueue(d.Writer, d.BufferSize, l.recordWriteErr)
		queue.startAfter(l.writer.leaving)
		d.output = queue
	}
	d.output.setIndex(index)
	go d.output.run()
}

// closeDestinations ends all destinations. ws.mu has to be locked.
func (ws *writerState) closeDestinations() {
	deadline := time.Now().Add(destinationDrainWait)
	if set := ws.destinations.Load(); set != nil {
		set.mu.Lock()
		set.closed = true
		set.mu.Unlock()
	}
	drain(ws.outputs(), deadline, func(output destinationOutput, deadline time.Time) {
		if slices.Contains(ws.leaving, output) {
			output.flush(deadline) // SetConfig closes that one
			return
		}
		output.close(deadline)
	})
}

// outputs returns those of the destinations, and the ones that SetConfig has
// replaced and that have not ended yet. ws.mu has to be locked.
func (ws *writerState) outputs() []destinationOutput {
	ws.leaving = slices.DeleteFunc(ws.leaving, destinationOutput.hasEnded)
	return append(ws.destinations.Load().outputs(), ws.leaving...)
}

// canKeep reports whether output has the settings of d.
func (d *destination) canKeep(output destinationOutput) bool {
	switch output := output.(type) {
	case *destinationQueue:
		return cap(output.records) == d.BufferSize && output.writesTo(d.Writer)
	case *syslogSender:
		return output.server == d.server
	}
	return false
}

// warnOnOwnOutput writes a warning about a destination, which must not go to
// the destinations. Nobody called the goroutine that it comes from, so a writer
// that panics must not end the program.
func (l *Logger) warnOnOwnOutput(message string) {
	cfg := l.config.Load()
	if cfg.level > LevelWarn {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			l.recordWriteErr(writerPanic(r))
		}
	}()
	// a logger of its own formats the record, so that it looks like the others
	var record bytes.Buffer
	formatter := &Logger{writer: &writerState{}}
	formatter.writer.active.Store(&outputState{out: &record, concurrent: true, terminal: l.writer.active.Load().terminal})
	formatter.config.Store(cfg)
	formatter.level.Store(int32(cfg.level))
	formatter.WarnEvent().Msg(message)
	l.writeRecord(record.Bytes(), LevelWarn, false)
}

func (d *destination) wants(level, loggerLevel Level) bool {
	if d.Level != LevelUnknown {
		return level >= d.Level
	}
	return level >= loggerLevel
}

// wantsBelow reports whether a destination asks for level, which is below the
// logger's own.
func (set *destinationSet) wantsBelow(level Level) bool { return set != nil && set.atLevel[level] != 0 }

// gate is the lowest level that the logger or a destination wants.
func (set *destinationSet) gate(loggerLevel Level) Level {
	if set == nil {
		return loggerLevel
	}
	return min(loggerLevel, set.lowest)
}

func (set *destinationSet) configured() []Destination {
	if set == nil {
		return nil
	}
	destinations := make([]Destination, len(set.all))
	for i, d := range set.all {
		destinations[i] = d.Destination
	}
	return destinations
}

func (set *destinationSet) outputs() []destinationOutput {
	if set == nil {
		return nil
	}
	outputs := make([]destinationOutput, len(set.all))
	for i, d := range set.all {
		outputs[i] = d.output
	}
	return outputs
}

func isServer(output destinationOutput) bool {
	_, server := output.(*syslogSender)
	return server
}

// drain runs flush or close on all outputs at the same time, so that a stuck
// destination does not use up the time of the others.
func drain(outputs []destinationOutput, deadline time.Time, how func(destinationOutput, time.Time)) {
	var wg sync.WaitGroup
	for _, output := range outputs {
		wg.Go(func() { how(output, deadline) })
	}
	wg.Wait()
}

// openForDestinations begins the record in every format that is wanted at its
// level. If that is both, e is the console record and e.also the JSON one, so
// only the console side of the field methods has to look for another record.
// origin is as for newEventContextAt.
func (e *Event) openForDestinations(origin *eventOrigin) {
	cfg := e.config
	wanted := e.set.wanted(e.level, cfg)
	formats := wanted & bothFormats
	shared := e.sharedOrigin(origin, wanted)
	e.when = shared.when
	e.hasTime = shared.explicitTime || wanted&forServer != 0
	e.jsonMode = formats == 1<<FormatJSON
	// a logger that writes JSON itself needs colour only for a destination
	e.color = cfg.color && (e.set.color || cfg.format == FormatConsole && (cfg.colorForced || e.logger.writer.active.Load().terminal))
	if formats == bothFormats {
		e.also = acquireEvent(e.logger, cfg)
		e.also.level, e.also.jsonMode, e.also.captureCaller = e.level, true, e.captureCaller
		e.also.open(&shared)
	}
	e.open(&shared)
}

// sharedOrigin returns origin with what it leaves open filled in: the caller
// that was captured, and the time if a format shows it or a server wants it.
// Both are looked up once, so that all outputs agree.
func (e *Event) sharedOrigin(origin *eventOrigin, wanted formatSet) eventOrigin {
	shared := eventOrigin{
		function: unsafeString(e.callerData.callerFunc[:e.callerData.callerFuncLen]),
		file:     unsafeString(e.callerData.callerFile[:e.callerData.callerFileLen]),
	}
	if origin != nil && origin.function != "" {
		shared.function, shared.file = origin.function, origin.file
	}
	given := origin != nil && origin.explicitTime
	if given && !origin.when.IsZero() {
		shared.when, shared.explicitTime = origin.when, true
		return shared
	}
	// a slog record can say that it has no time, and then no format shows one
	shown := !given && e.config.showsTime(wanted)
	if shown || wanted&forServer != 0 {
		shared.when, shared.explicitTime = e.config.clock(), shown
	}
	return shared
}

// open begins the record in one format, with the time and caller of origin.
func (e *Event) open(origin *eventOrigin) {
	format := FormatConsole
	if e.jsonMode {
		format = FormatJSON
	}
	e.includeTime = origin.explicitTime && e.config.stamps(format)
	if e.includeTime {
		e.writeTimestamp(origin.when)
	}
	e.textStart = len(e.output)
	if e.jsonMode {
		e.writeInitialJSON(e.level, origin)
		return
	}
	e.writeInitialConsole(e.level, origin)
}

// A finished record can be needed in these forms.
const (
	formJSON = iota
	formColored
	formPlain
	forms
)

// form returns the form for an output with format, and with colour if color is
// set. Without colour in the record, there is only the plain one.
func (bsl *Event) form(format Format, color bool) int {
	switch {
	case format == FormatJSON:
		return formJSON
	case color && bsl.color:
		return formColored
	}
	return formPlain
}

// writeToAll hands the finished record to the destinations and then to the
// logger's own writer, and reports whether line was taken over. Of each form
// of the text, the last writer that needs it gets the buffer, and the others
// get copies.
func (bsl *Event) writeToAll(line []byte) bool {
	// The logger's own writer may panic, and the caller recover and still have
	// the event. Its buffers can belong to a queue by then.
	bsl.consumed = true
	set := bsl.lockDestinations()
	var destinations []destination
	if set != nil {
		destinations = set.all
	}
	var users [forms]int
	servers := false
	for i := range destinations {
		if d := &destinations[i]; bsl.goesTo(d) {
			users[bsl.form(d.Format, d.color)]++
			servers = servers || d.Address != ""
		}
	}
	own := -1
	if bsl.level >= bsl.config.level {
		own = bsl.form(bsl.config.format, bsl.config.colorForced || bsl.logger.writer.active.Load().terminal)
		users[own]++
	}
	var texts [forms][]byte
	if bsl.also != nil {
		texts[formJSON] = bsl.also.output
	}
	built := bsl.form(FormatConsole, true)
	if bsl.jsonMode {
		built = formJSON
	}
	texts[built] = line
	stripped := built == formColored && users[formPlain] > 0
	if stripped {
		texts[formPlain] = appendWithoutColor(acquireEventBuffer(), line, bsl.prefixLen)
	}
	if servers {
		bsl.addToServers(destinations, &texts, &users)
	}
	var taken [forms]bool // the buffers that a queue or the logger's own writer has now
	patience := destinationRoomWait
	for i := range destinations {
		d := &destinations[i]
		queue, ok := d.output.(*destinationQueue)
		if !ok || !bsl.goesTo(d) {
			continue
		}
		from, wait := bsl.form(d.Format, d.color), d.OverflowPolicy == OverflowBlock
		users[from]--
		if users[from] == 0 {
			taken[from] = queue.add(asyncItem{buf: texts[from], level: bsl.level}, wait, &patience)
			continue
		}
		buf := append(acquireEventBuffer(), texts[from]...)
		if !queue.add(asyncItem{buf: buf, level: bsl.level}, wait, &patience) {
			releaseEventBuffer(buf)
		}
	}
	if set != nil {
		set.mu.RUnlock()
	}
	if own >= 0 {
		taken[own] = bsl.logger.writeRecord(texts[own], bsl.level, false)
	}
	if stripped && !taken[formPlain] {
		releaseEventBuffer(texts[formPlain])
	}
	if bsl.also != nil {
		bsl.also.release(!taken[formJSON])
		bsl.also = nil
	}
	return taken[built]
}

// lockDestinations returns the destinations that the record goes to, locked for
// reading, or nil if there are none any more. Like the logger's own writer,
// they are the current ones, and not those from when the record was begun.
func (bsl *Event) lockDestinations() *destinationSet {
	set := bsl.set
	for set != nil {
		set.mu.RLock()
		if !set.closed {
			return set
		}
		set.mu.RUnlock()
		current := bsl.logger.writer.destinations.Load()
		if current == set {
			return nil // the logger is closed
		}
		// A newly added server may be the first output to need the time.
		// Consult the caller's clock outside both locks: it can panic or
		// reconfigure the logger. The next iteration checks the set again.
		if !bsl.hasTime && current != nil && current.formats&forServer != 0 {
			for i := range current.all {
				if d := &current.all[i]; d.Address != "" && bsl.goesTo(d) {
					bsl.when, bsl.hasTime = bsl.config.clock(), true
					break
				}
			}
		}
		set = current
	}
	return nil
}

// goesTo reports whether d wants the record and takes a format that it has. One
// that was begun before SetConfig may not have that of a new destination.
func (bsl *Event) goesTo(d *destination) bool {
	hasFormat := bsl.jsonMode == (d.Format == FormatJSON) || bsl.also != nil
	return hasFormat && d.wants(bsl.level, bsl.config.level)
}

// addToServers gives each server its line and takes it off users. It comes
// before the writers, because a line is a copy in any case, and a buffer is gone
// once the last writer has it.
func (bsl *Event) addToServers(destinations []destination, texts *[forms][]byte, users *[forms]int) {
	var buf [len("2006-01-02T15:04:05.000+07:00")]byte
	stamp := appendSyslogTime(buf[:0], bsl.when)
	for i := range destinations {
		d := &destinations[i]
		sender, ok := d.output.(*syslogSender)
		if !ok || !bsl.goesTo(d) {
			continue
		}
		from, start := formJSON, 0
		if d.Format == FormatConsole {
			from, start = formPlain, bsl.textStart // after the time, which is in the line
		}
		users[from]--
		sender.add(stamp, bytes.TrimSuffix(texts[from][start:], lineBreak), bsl.level)
	}
}

// appendWithoutColor appends line without the colour sequences in its first
// prefixLen bytes. No other escape bytes occur there: what comes from a caller
// is escaped.
func appendWithoutColor(dst, line []byte, prefixLen int) []byte {
	prefix := line[:prefixLen]
	for len(prefix) > 0 {
		text, sequence, _ := bytes.Cut(prefix, []byte{'\x1b'})
		dst = append(dst, text...)
		_, prefix, _ = bytes.Cut(sequence, []byte{'m'})
	}
	return append(dst, line[prefixLen:]...)
}
