package buffer

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

const maxSegmentBytes = 10 * 1024 * 1024 // 10 MB per segment
const segmentPrefix = "segment-"
const segmentSuffix = ".log"

// positionMark starts a stored line that has a position: mark, file, head,
// offset, seq and mod time separated by ":", tab, line. NGINX escapes control
// characters, so a log line can't start with it. Lines without a position, also
// from older versions, are stored as is.
const positionMark = "\x1e"

// ErrBufferInUse means that another process uses the buffer directory. Sharing
// it would lose lines, because each process deletes the segments it has read.
var ErrBufferInUse = errors.New("another process is using this directory")

// DiskBuffer stores log lines as append-only segment files on disk,
// providing crash recovery. Lines survive process restarts.
type DiskBuffer struct {
	mu             sync.Mutex
	dir            string
	lock           *os.File
	maxBytes       int64
	currentFile    *os.File
	currentBytes   int64
	segmentCounter int
	lineCount      int
	last           checkpoint.Position // of the newest line with a position

	pending         *Batch
	pendingSegments []string
	pendingBytes    int64
	undeleted       []string // saved segments that could not be deleted
}

// NewDiskBuffer creates a disk-backed buffer that writes segment files under
// dir. It enforces an approximate total size limit of maxBytes across all
// segments. Existing segments in dir are counted so that Take returns
// them after a crash.
func NewDiskBuffer(dir string, maxBytes int64) (*DiskBuffer, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating buffer directory: %w", err)
	}

	lock, err := lockDir(dir)
	if err != nil {
		return nil, fmt.Errorf("locking buffer directory %s: %w", dir, err)
	}

	b := &DiskBuffer{
		dir:      dir,
		lock:     lock,
		maxBytes: maxBytes,
	}

	segments, err := b.listSegments()
	if err != nil {
		b.Close()
		return nil, fmt.Errorf("listing existing segments: %w", err)
	}

	// Count readable lines and keep unreadable segments for recovery.
	for _, seg := range segments {
		info, err := os.Stat(seg)
		if err != nil {
			continue
		}
		lines, last, err := readSegment(seg)
		if err != nil {
			b.currentBytes += info.Size()
			continue
		}
		if len(lines) == 0 {
			// A crash cut off its only line. If it can't be removed, Commit
			// tries again.
			_ = b.removeSegments(append(b.undeleted, seg))
			continue
		}
		b.currentBytes += info.Size()
		b.lineCount += len(lines)
		if !last.IsZero() {
			b.last = last
		}
	}

	// Derive segment counter from the highest existing segment number to
	// avoid filename collisions after a crash where segments were partially
	// cleaned up.
	if len(segments) > 0 {
		last := filepath.Base(segments[len(segments)-1])
		numStr := strings.TrimPrefix(last, segmentPrefix)
		numStr = strings.TrimSuffix(numStr, segmentSuffix)
		if n, err := strconv.Atoi(numStr); err == nil {
			b.segmentCounter = n + 1
		} else {
			b.segmentCounter = len(segments)
		}
	}

	return b, nil
}

// Write appends a single log line to the buffer. It returns ErrBufferFull if
// the total disk usage would exceed the configured maximum.
func (b *DiskBuffer) Write(line string, pos checkpoint.Position) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	data := []byte(encodeLine(line, pos))

	if b.maxBytes > 0 && b.currentBytes+int64(len(data)) > b.maxBytes {
		return ErrBufferFull
	}

	// Open a new segment if we don't have one or the current one is full.
	if b.currentFile == nil || b.currentBytes > 0 && b.needsRotation(int64(len(data))) {
		if err := b.openSegment(); err != nil {
			return fmt.Errorf("opening segment: %w", err)
		}
	}

	n, err := b.currentFile.Write(data)
	if err != nil {
		removeErr := b.removePartialLine(int64(n))
		return errors.Join(fmt.Errorf("writing to segment: %w", err), removeErr)
	}
	b.currentBytes += int64(n)
	b.lineCount++
	if !pos.IsZero() {
		b.last = pos
	}
	return nil
}

// removePartialLine removes the n bytes of a failed write from the current
// segment. If that fails too, the next line goes to a new segment. The caller
// must hold b.mu.
func (b *DiskBuffer) removePartialLine(n int64) error {
	if n == 0 {
		return nil
	}
	end, err := b.currentFile.Seek(-n, io.SeekCurrent)
	if err == nil {
		err = b.currentFile.Truncate(end)
	}
	if err != nil {
		closeErr := b.currentFile.Close()
		b.currentFile = nil
		return errors.Join(err, closeErr)
	}
	return nil
}

// Take implements Buffer. A batch has at least one segment, and more only up to
// the size of a full one, so that a large buffer isn't loaded at once. Segment
// files stay until Commit so the lines survive a crash while being saved.
func (b *DiskBuffer) Take() (*Batch, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.pending != nil {
		return b.pending, nil
	}

	// Close the current segment, so that later lines go to a new one.
	if b.currentFile != nil {
		b.currentFile.Close()
		b.currentFile = nil
	}

	segments, err := b.listSegments()
	if err != nil {
		return nil, fmt.Errorf("listing segments: %w", err)
	}

	var lines []string
	var pos checkpoint.Position
	var taken []string
	var takenBytes int64
	for _, seg := range segments {
		if slices.Contains(b.undeleted, seg) {
			continue
		}
		info, err := os.Stat(seg)
		if err != nil {
			return nil, fmt.Errorf("reading segment: %w", err)
		}
		if len(lines) > 0 && takenBytes+info.Size() > maxSegmentBytes {
			break
		}
		segLines, last, err := readSegment(seg)
		if err != nil {
			return nil, fmt.Errorf("reading segment: %w", err)
		}
		taken = append(taken, seg)
		takenBytes += info.Size()
		lines = append(lines, segLines...)
		if !last.IsZero() {
			pos = last
		}
	}
	if len(lines) == 0 {
		if len(taken) > 0 {
			_ = b.removeSegments(append(b.undeleted, taken...))
			b.currentBytes = max(0, b.currentBytes-takenBytes)
		}
		return nil, nil
	}

	b.pending = newBatch(lines, pos)
	b.pendingSegments = taken
	b.pendingBytes = takenBytes
	return b.pending, nil
}

// Commit implements Buffer. It deletes the segment files of the batch.
func (b *DiskBuffer) Commit() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.pending == nil {
		return nil
	}
	err := b.removeSegments(append(b.undeleted, b.pendingSegments...))
	b.lineCount -= len(b.pending.Lines)
	b.currentBytes -= b.pendingBytes
	b.pending, b.pendingSegments, b.pendingBytes = nil, nil, 0
	return err
}

// removeSegments deletes segments and remembers any that could not be removed.
// The caller must hold b.mu.
func (b *DiskBuffer) removeSegments(segments []string) error {
	var errs []error
	var undeleted []string
	for _, seg := range segments {
		if err := os.Remove(seg); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			undeleted = append(undeleted, seg)
		}
	}
	b.undeleted = undeleted
	return errors.Join(errs...)
}

// LastPosition returns the position of the newest buffered line that has one.
// Reading the log must continue there, because the lines before it are either
// saved or in the buffer.
func (b *DiskBuffer) LastPosition() checkpoint.Position {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lineCount == 0 {
		return checkpoint.Position{}
	}
	return b.last
}

// Len returns the approximate number of buffered lines.
func (b *DiskBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lineCount
}

// Close closes the current segment file, if any, and releases the directory.
func (b *DiskBuffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lock != nil {
		defer func() {
			b.lock.Close()
			b.lock = nil
		}()
	}
	if b.currentFile != nil {
		err := b.currentFile.Close()
		b.currentFile = nil
		return err
	}
	return nil
}

// readSegment returns the lines of a segment file and the last position in it. It
// has no limit on the line length: a line that can be written must also be
// readable, or it would block all lines buffered with it.
func readSegment(path string) ([]string, checkpoint.Position, error) {
	var last checkpoint.Position
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil, last, err
	}
	stored := strings.Split(string(data), "\n")
	// What follows the last line break was cut off by a crash. If it had a
	// position, the line will be read from the log again.
	if tail := stored[len(stored)-1]; tail == "" || strings.HasPrefix(tail, positionMark) {
		stored = stored[:len(stored)-1]
	}
	lines := make([]string, len(stored))
	for i, s := range stored {
		var pos checkpoint.Position
		if lines[i], pos = decodeLine(s); !pos.IsZero() {
			last = pos
		}
	}
	return lines, last, nil
}

func encodeLine(line string, pos checkpoint.Position) string {
	if pos.IsZero() {
		return line + "\n"
	}
	return fmt.Sprintf("%s%s:%d:%d:%d:%d\t%s\n", positionMark, pos.File, pos.Head, pos.Offset, pos.Seq, pos.ModTime, line)
}

// decodeLine reverses encodeLine for a line without its line break.
func decodeLine(s string) (string, checkpoint.Position) {
	rest, ok := strings.CutPrefix(s, positionMark)
	if !ok {
		return s, checkpoint.Position{}
	}
	header, line, ok := strings.Cut(rest, "\t")
	fields := strings.Split(header, ":")
	if !ok || len(fields) != 5 {
		return s, checkpoint.Position{}
	}
	head, errHead := strconv.Atoi(fields[1])
	offset, errOffset := strconv.ParseInt(fields[2], 10, 64)
	seq, errSeq := strconv.ParseInt(fields[3], 10, 64)
	modTime, errModTime := strconv.ParseInt(fields[4], 10, 64)
	if errHead != nil || errOffset != nil || errSeq != nil || errModTime != nil {
		return s, checkpoint.Position{}
	}
	return line, checkpoint.Position{File: fields[0], Head: head, Offset: offset, Seq: seq, ModTime: modTime}
}

// segmentName returns a zero-padded segment file name for the given counter.
func segmentName(n int) string {
	return fmt.Sprintf("%s%06d%s", segmentPrefix, n, segmentSuffix)
}

// openSegment creates a new segment file and sets it as the current file.
// The caller must hold b.mu.
func (b *DiskBuffer) openSegment() error {
	if b.currentFile != nil {
		b.currentFile.Close()
		b.currentFile = nil
	}

	name := filepath.Join(b.dir, segmentName(b.segmentCounter))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	b.currentFile = f
	b.segmentCounter++
	return nil
}

// needsRotation reports whether writing n more bytes to the current segment
// would exceed the per-segment size limit. The caller must hold b.mu.
func (b *DiskBuffer) needsRotation(n int64) bool {
	if b.currentFile == nil {
		return true
	}
	info, err := b.currentFile.Stat()
	if err != nil {
		return true
	}
	return info.Size()+n > maxSegmentBytes
}

// listSegments returns the sorted paths of all segment files in the buffer
// directory.
func (b *DiskBuffer) listSegments() ([]string, error) {
	pattern := filepath.Join(b.dir, segmentPrefix+"*"+segmentSuffix)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	// By number: the shorter name first, because numbers can outgrow the padding.
	slices.SortFunc(matches, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})
	// Filter to only files that match the expected naming pattern.
	var segments []string
	for _, m := range matches {
		base := filepath.Base(m)
		if strings.HasPrefix(base, segmentPrefix) && strings.HasSuffix(base, segmentSuffix) {
			segments = append(segments, m)
		}
	}
	return segments, nil
}
