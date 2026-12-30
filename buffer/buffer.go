// Package buffer provides buffering strategies for log lines before they
// are flushed to ClickHouse.
package buffer

import (
	"crypto/rand"
	"errors"
	"sync"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

// ErrBufferFull is returned when the buffer has reached its maximum capacity.
var ErrBufferFull = errors.New("buffer full")

// Batch is a group of lines taken from a buffer to be saved together.
type Batch struct {
	Lines []string
	// Position is the end of the last line that has a known position.
	Position checkpoint.Position
	// Token identifies the batch. It stays the same when the batch is taken
	// again, so that ClickHouse can recognize a repeated insert.
	Token string
	// Retried is set if the batch was taken before and not committed.
	Retried bool
}

// Buffer stores log lines between flushes. Implementations must be safe
// for concurrent use.
type Buffer interface {
	// Write appends a single log line to the buffer. pos is zero if the line has
	// no position in a log file.
	Write(line string, pos checkpoint.Position) error
	// Take returns the buffered lines, or nil if there are none. They stay in the
	// buffer until Commit. Without a Commit, the next Take returns the same batch,
	// without the lines written since.
	Take() (*Batch, error)
	// Commit removes the batch returned by the last Take.
	Commit() error
	// Len returns the current number of buffered lines, including a batch that
	// was taken but not committed.
	Len() int
}

func newBatch(lines []string, pos checkpoint.Position) *Batch {
	return &Batch{Lines: lines, Position: pos, Token: rand.Text()}
}

// again returns a copy of b marked as retried.
func (b *Batch) again() *Batch {
	c := *b
	c.Retried = true
	return &c
}

// MemoryBuffer holds log lines in memory. Lines are lost on crash.
type MemoryBuffer struct {
	mu      sync.Mutex
	lines   []string
	last    checkpoint.Position // of lines
	pending *Batch
	maxSize int
}

// NewMemoryBuffer creates a buffer that holds up to maxSize lines.
func NewMemoryBuffer(maxSize int) *MemoryBuffer {
	return &MemoryBuffer{
		lines:   make([]string, 0, maxSize),
		maxSize: maxSize,
	}
}

// Write appends a single log line to the buffer. It returns ErrBufferFull
// if the buffer has reached its maximum capacity.
func (b *MemoryBuffer) Write(line string, pos checkpoint.Position) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.len() >= b.maxSize {
		return ErrBufferFull
	}
	b.lines = append(b.lines, line)
	if !pos.IsZero() {
		b.last = pos
	}
	return nil
}

// Take implements Buffer.
func (b *MemoryBuffer) Take() (*Batch, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending != nil {
		return b.pending.again(), nil
	}
	if len(b.lines) == 0 {
		return nil, nil
	}
	b.pending = newBatch(b.lines, b.last)
	b.lines, b.last = nil, checkpoint.Position{}
	return b.pending, nil
}

// Commit implements Buffer.
func (b *MemoryBuffer) Commit() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = nil
	return nil
}

// Len returns the current number of buffered lines.
func (b *MemoryBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.len()
}

// len is Len for callers that hold b.mu.
func (b *MemoryBuffer) len() int {
	n := len(b.lines)
	if b.pending != nil {
		n += len(b.pending.Lines)
	}
	return n
}
