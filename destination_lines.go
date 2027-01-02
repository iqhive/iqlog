package iqlog

import (
	"bytes"
	"slices"
)

const (
	// maxServerBytes bounds the memory that the lines for one server take. 10,000
	// long records would otherwise need more than a small program has.
	maxServerBytes = 16 << 20
	// lineChunkSize fits the longest line.
	lineChunkSize = maxStreamLine
	maxLineChunks = maxServerBytes / lineChunkSize
)

var lineBreak = []byte{'\n'}

// lineQueue holds lines until a server has confirmed them. They are stored back
// to back in chunks that are used again, so that a line costs no allocation and
// a chunk can be written to a connection as it is.
//
// The caller has to lock it, except for reading what unsent returned: add only
// writes behind that, and the goroutine that reads it is the one that frees
// chunks, with confirm.
type lineQueue struct {
	count int // lines that are not confirmed yet
	// chunks has the oldest lines first. No line is split between two chunks,
	// and only a single chunk can be empty.
	chunks [][]byte
	spare  []byte
	// The server has confirmed the first chunk up to confirmed. What was not
	// written yet begins at offset in chunks[current].
	confirmed int
	current   int
	offset    int
}

// add appends a line that consists of parts, and reports whether there was
// room for it.
func (q *lineQueue) add(parts ...string) bool {
	size := len(lineBreak)
	for _, part := range parts {
		size += len(part)
	}
	last := len(q.chunks) - 1
	if last < 0 || size > cap(q.chunks[last])-len(q.chunks[last]) {
		if len(q.chunks) == maxLineChunks {
			return false
		}
		if q.spare == nil {
			q.spare = make([]byte, 0, lineChunkSize)
		}
		q.chunks, q.spare = append(q.chunks, q.spare), nil
		last++
	}
	chunk := q.chunks[last]
	for _, part := range parts {
		chunk = append(chunk, part...)
	}
	q.chunks[last] = append(chunk, lineBreak...)
	q.count++
	return true
}

// unsent returns what has to be written next, as far as it is in one chunk.
func (q *lineQueue) unsent() []byte {
	if len(q.chunks) == 0 {
		return nil
	}
	if q.offset == len(q.chunks[q.current]) && q.current < len(q.chunks)-1 {
		q.current, q.offset = q.current+1, 0
	}
	return q.chunks[q.current][q.offset:]
}

// written says that the first n bytes of unsent have been written.
func (q *lineQueue) written(n int) { q.offset += n }

// confirm removes the oldest n bytes, all of which have been written, and
// returns how many lines end in them.
func (q *lineQueue) confirm(n int) int {
	before := q.count
	for n > 0 && q.count > 0 {
		first := q.chunks[0]
		part := first[q.confirmed:min(q.confirmed+n, len(first))]
		q.count -= bytes.Count(part, lineBreak)
		q.confirmed += len(part)
		n -= len(part)
		if q.confirmed == len(first) {
			q.freeFirst()
		}
	}
	return before - q.count
}

func (q *lineQueue) freeFirst() {
	first := q.chunks[0][:0]
	q.confirmed = 0
	if q.current > 0 {
		q.current--
	} else {
		q.offset = 0
	}
	if len(q.chunks) == 1 {
		q.chunks[0] = first
		return
	}
	q.spare = first
	q.chunks = slices.Delete(q.chunks, 0, 1)
}

// rewind is for a new connection, which has to get every line that is not
// confirmed, and all of one that is confirmed in part.
func (q *lineQueue) rewind() {
	if len(q.chunks) > 0 {
		q.confirmed = bytes.LastIndexByte(q.chunks[0][:q.confirmed], '\n') + 1
	}
	q.current, q.offset = 0, q.confirmed
}
