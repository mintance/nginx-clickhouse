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
// done. It fails if the file can't be opened; later errors are retried.
func Start(ctx context.Context, cfg Config) (<-chan Line, error) {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.RotateWait <= 0 {
		cfg.RotateWait = defaultRotateWait
	}
	t := &tailer{cfg: cfg, lines: make(chan Line)}
	if err := t.open(); err != nil {
		return nil, err
	}
	go t.run(ctx)
	return t.lines, nil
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

	if matches(f, resume) {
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
			if f, err = os.Open(t.cfg.Path); err == nil {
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
	if current.Size() < t.offset {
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
		id = identity(t.head)
		if len(t.head) == headSize {
			t.id = id
		}
	}
	return checkpoint.Position{File: id, Offset: t.offset}
}

func identity(head []byte) string {
	sum := sha256.Sum256(head)
	return hex.EncodeToString(sum[:8])
}

// readHead returns the bytes that identify a file read up to offset.
func readHead(f *os.File, offset int64) ([]byte, error) {
	head := make([]byte, min(offset, headSize))
	if _, err := f.ReadAt(head, 0); err != nil && !(errors.Is(err, io.EOF) && len(head) == 0) {
		return nil, err
	}
	return head, nil
}

// matches reports whether pos is a position in f.
func matches(f *os.File, pos checkpoint.Position) bool {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || pos.Offset <= 0 || info.Size() < pos.Offset {
		return false
	}
	head, err := readHead(f, pos.Offset)
	return err == nil && identity(head) == pos.File
}

// findRotated looks next to path for the file that pos belongs to. It covers
// names such as access.log.1 and access-20261230.log. It returns nil if there is
// none, for example because the file was compressed.
func findRotated(path string, pos checkpoint.Position) *os.File {
	base := filepath.Base(path)
	prefix := strings.TrimSuffix(base, filepath.Ext(base))
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	for _, e := range entries {
		// Opening something like a named pipe could block.
		if e.Name() == base || !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		f, err := os.Open(filepath.Join(filepath.Dir(path), e.Name()))
		if err != nil {
			continue
		}
		if matches(f, pos) {
			return f
		}
		f.Close()
	}
	return nil
}
