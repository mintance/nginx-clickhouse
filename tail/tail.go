// Package tail follows a log file through rotation and reports the position of
// each line, so that reading can continue there after a restart.
package tail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

const (
	// headSize is how much of the start of a file identifies it. Log lines start
	// with an address and a time, so 1 KB is unique in practice.
	headSize = 1024

	defaultPollInterval = 250 * time.Millisecond
	defaultRotateWait   = time.Second
)

// Line is a log line without its line break.
type Line struct {
	Text string
	// Position is the end of the line in the file.
	Position checkpoint.Position
}

// Config says which file to follow and where to start.
type Config struct {
	Path string
	// Resume is the position to continue from. If it is zero, reading starts at
	// the beginning of the file, or at its end if FromEnd is set.
	Resume  checkpoint.Position
	FromEnd bool

	// PollInterval is how often to look for new lines (default: 250ms).
	PollInterval time.Duration
	// RotateWait is how long to keep reading a rotated file after the new one has
	// its first line, because NGINX workers switch files one by one (default: 1s).
	RotateWait time.Duration
}

type tailer struct {
	cfg    Config
	lines  chan Line
	file   *os.File
	reader *bufio.Reader
	offset int64  // end of the last complete line
	head   []byte // first bytes of the file, up to headSize and offset
	id     string // cached identity, set once head is complete
}

// Start opens the file and sends its lines on the returned channel until ctx is
// done. It also returns the position it starts at. It fails if the file can't be
// opened; later errors are retried.
func Start(ctx context.Context, cfg Config) (<-chan Line, checkpoint.Position, error) {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.RotateWait <= 0 {
		cfg.RotateWait = defaultRotateWait
	}
	t := &tailer{cfg: cfg, lines: make(chan Line)}
	if err := t.open(); err != nil {
		return nil, checkpoint.Position{}, err
	}
	start := t.position()
	go t.run(ctx)
	return t.lines, start, nil
}

// open opens the file to start with and moves to the start position.
func (t *tailer) open() error {
	f, err := os.Open(t.cfg.Path)
	if err != nil {
		return err
	}
	resume := t.cfg.Resume
	if resume.IsZero() {
		var offset int64
		if t.cfg.FromEnd {
			info, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			offset = info.Size()
		}
		return t.use(f, offset)
	}

	if matches(f, t.cfg.Path, resume) {
		return t.use(f, resume.Offset)
	}
	// The log was rotated while nothing was reading it. Finish the old file first.
	if old := findRotated(t.cfg.Path, resume); old != nil {
		f.Close()
		logrus.WithField("path", old.Name()).Info("continuing in the rotated log file")
		return t.use(old, resume.Offset)
	}
	logrus.WithField("path", t.cfg.Path).Warn("the log file read before is gone, reading the current one from its start")
	return t.use(f, 0)
}

// use makes f the current file, read from offset.
func (t *tailer) use(f *os.File, offset int64) error {
	head, err := readHead(f, offset)
	if err == nil {
		_, err = f.Seek(offset, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return fmt.Errorf("reading %s: %w", f.Name(), err)
	}
	if t.file != nil {
		t.file.Close()
	}
	t.file, t.offset, t.head, t.id = f, offset, head, ""
	t.reader = bufio.NewReaderSize(f, 64*1024)
	return nil
}

func (t *tailer) run(ctx context.Context) {
	defer close(t.lines)
	defer func() { t.file.Close() }()

	var rotatedAt time.Time // when the new file was first seen to have lines
	failing := false
	for ctx.Err() == nil {
		// Checked before reading, so that the old file is read once more after
		// the wait and before it is closed.
		leave := !rotatedAt.IsZero() && time.Since(rotatedAt) >= t.cfg.RotateWait

		err := t.readLines(ctx, leave)
		if err == nil && leave {
			var f *os.File
			if f, err = t.openNext(); err == nil {
				if err = t.use(f, 0); err == nil {
					rotatedAt = time.Time{}
					continue
				}
			}
		}
		if err == nil {
			var rotated bool
			if rotated, err = t.checkFile(); rotated && rotatedAt.IsZero() {
				rotatedAt = time.Now()
			} else if !rotated {
				rotatedAt = time.Time{}
			}
		}
		if err != nil && !failing && ctx.Err() == nil {
			logrus.WithError(err).Error("can't read the log file, retrying")
		}
		failing = err != nil

		select {
		case <-ctx.Done():
		case <-time.After(t.cfg.PollInterval):
		}
	}
}

// readLines sends all complete lines up to the end of the file. If last is set,
// it also sends a final line that has no line break.
func (t *tailer) readLines(ctx context.Context, last bool) error {
	for {
		data, err := t.reader.ReadBytes('\n')
		complete := err == nil
		if !complete && (!errors.Is(err, io.EOF) || len(data) == 0 || !last) {
			// Read an incomplete line again when the rest has been written.
			if _, seekErr := t.file.Seek(t.offset, io.SeekStart); seekErr != nil {
				return seekErr
			}
			t.reader.Reset(t.file)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		t.offset += int64(len(data))
		if missing := headSize - len(t.head); missing > 0 {
			t.head = append(t.head, data[:min(missing, len(data))]...)
		}
		// Truncating a file that is still written to can leave NUL bytes.
		text := bytes.TrimLeft(bytes.TrimSuffix(data, []byte("\n")), "\x00")
		select {
		case t.lines <- Line{Text: string(text), Position: t.position()}:
		case <-ctx.Done():
			return ctx.Err()
		}
		if !complete {
			return nil
		}
	}
}

// checkFile starts over if the file was truncated, and reports whether the path
// now leads to another file that has content. Until then, NGINX may still write
// to the current one.
func (t *tailer) checkFile() (rotated bool, err error) {
	current, err := t.file.Stat()
	if err != nil {
		return false, err
	}
	if pos := t.position(); !matches(t.file, t.cfg.Path, pos) {
		// logrotate's copytruncate leaves a copy, which may have unread lines.
		if old := findRotated(t.cfg.Path, pos); old != nil {
			if info, err := old.Stat(); err == nil && info.Size() > pos.Offset {
				return false, t.use(old, pos.Offset)
			}
			old.Close()
		}
		logrus.WithField("path", t.file.Name()).Info("log file was truncated, reading it from its start")
		if _, err := t.file.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		t.offset, t.head, t.id = 0, nil, ""
		t.reader.Reset(t.file)
	}
	atPath, err := os.Stat(t.cfg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // between two steps of a rotation
	}
	if err != nil {
		return false, err
	}
	return !os.SameFile(current, atPath) && atPath.Size() > 0, nil
}

func (t *tailer) position() checkpoint.Position {
	id := t.id
	if id == "" {
		id = fileID(t.cfg.Path, t.head)
		if len(t.head) == headSize {
			t.id = id
		}
	}
	return checkpoint.Position{File: id, Offset: t.offset}
}

// openNext opens the file that follows the current one: the oldest rotated file
// written after it, or the one at the path. There can be rotated files in
// between if reading was paused or stopped for long.
func (t *tailer) openNext() (*os.File, error) {
	current, err := t.file.Stat()
	if err != nil {
		return nil, err
	}
	atPath, err := os.Stat(t.cfg.Path)
	if err != nil {
		return nil, err
	}

	var next os.FileInfo
	pos := t.position()
	for _, e := range siblings(t.cfg.Path) {
		info, err := e.Info()
		if err != nil || !isRotated(filepath.Base(t.cfg.Path), e.Name()) || !info.ModTime().After(current.ModTime()) ||
			os.SameFile(info, current) || os.SameFile(info, atPath) {
			continue
		}
		if isCompressed(e.Name()) {
			logrus.WithField("path", e.Name()).Warn("skipping a compressed log file that may have unread lines, import it with -stdin")
			continue
		}
		if next != nil && !info.ModTime().Before(next.ModTime()) {
			continue
		}
		if f, err := os.Open(t.sibling(e.Name())); err == nil {
			if pos.Offset == 0 || !matches(f, t.cfg.Path, pos) { // not a copy of the current file
				next = info
			}
			f.Close()
		}
	}
	if next == nil {
		return os.Open(t.cfg.Path)
	}
	logrus.WithField("path", next.Name()).Info("reading a rotated log file")
	return os.Open(t.sibling(next.Name()))
}

func (t *tailer) sibling(name string) string {
	return filepath.Join(filepath.Dir(t.cfg.Path), name)
}

// fileID identifies a file of the log at path by the first bytes of its content.
func fileID(path string, head []byte) string {
	content := sha256.Sum256(head)
	return logID(path) + "-" + hex.EncodeToString(content[:8])
}

func logID(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:4])
}

// Owns reports whether pos is a position in the log at path, including its
// rotated files.
func Owns(path string, pos checkpoint.Position) bool {
	return strings.HasPrefix(pos.File, logID(path)+"-")
}

// readHead returns the bytes that identify a file read up to offset.
func readHead(f *os.File, offset int64) ([]byte, error) {
	head := make([]byte, min(offset, headSize))
	if len(head) == 0 {
		return head, nil
	}
	if _, err := f.ReadAt(head, 0); err != nil {
		return nil, err
	}
	return head, nil
}

// matches reports whether pos is a position in f, a file of the log at path.
func matches(f *os.File, path string, pos checkpoint.Position) bool {
	info, err := f.Stat()
	if err != nil || info.Size() < pos.Offset {
		return false
	}
	head, err := readHead(f, pos.Offset)
	return err == nil && fileID(path, head) == pos.File
}

// siblings lists the other regular files next to path whose names start like it.
// Opening something else, like a named pipe, could block.
func siblings(path string) []os.DirEntry {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	base := filepath.Base(path)
	prefix := strings.TrimSuffix(base, filepath.Ext(base))
	return slices.DeleteFunc(entries, func(e os.DirEntry) bool {
		return e.Name() == base || !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), prefix)
	})
}

// findRotated returns the file next to path that pos belongs to, or nil if there
// is none, for example because it was compressed. The content decides, so any
// name that starts like the log will do.
func findRotated(path string, pos checkpoint.Position) *os.File {
	for _, e := range siblings(path) {
		f, err := os.Open(filepath.Join(filepath.Dir(path), e.Name()))
		if err != nil {
			continue
		}
		if matches(f, path, pos) {
			return f
		}
		f.Close()
	}
	return nil
}

var (
	// rotatedSuffix matches what follows the log name, as in access.log.1.
	rotatedSuffix = regexp.MustCompile(`^[.-]\d[\d_-]*$`)
	// rotatedDate matches what stands before the extension, as in
	// access-20261230.log. It needs a date: access-2.log may be another log.
	rotatedDate = regexp.MustCompile(`^[.-]\d{4}[_-]?\d{2}[\d_-]*$`)
	compressed  = []string{".gz", ".bz2", ".xz", ".zst"}
)

func isCompressed(name string) bool {
	return slices.Contains(compressed, filepath.Ext(name))
}

// isRotated reports whether name is a rotated file of the log named base. It is
// strict, because the directory can hold other logs, such as access-api.log.
func isRotated(base, name string) bool {
	if isCompressed(name) {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	if suffix, ok := strings.CutPrefix(name, base); ok {
		return rotatedSuffix.MatchString(suffix)
	}
	ext := filepath.Ext(base)
	rest, ok := strings.CutPrefix(name, strings.TrimSuffix(base, ext))
	date, ok2 := strings.CutSuffix(rest, ext)
	return ok && ok2 && rotatedDate.MatchString(date)
}
