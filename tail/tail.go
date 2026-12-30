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
	maxRetryWait        = 30 * time.Second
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
	cfg       Config
	lines     chan Line
	file      *os.File
	reader    *bufio.Reader
	offset    int64     // end of the last complete line
	seq       int64     // see checkpoint.Position
	modTime   int64     // see checkpoint.Position
	head      []byte    // first bytes of the file, at least up to offset or headSize
	id        string    // cached identity, set once head is complete
	rotatedAt time.Time // when another file was first seen to have lines
	broken    bool      // file can't be used anymore and must be opened again
}

// errTruncated means that the file no longer has the content read before.
var errTruncated = errors.New("log file was truncated")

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
	if err := t.open(cfg.Resume); err != nil {
		return nil, checkpoint.Position{}, err
	}
	start := t.position()
	go t.run(ctx)
	return t.lines, start, nil
}

// open opens the file that has the position resume and moves there. If that file
// is gone, it takes the oldest one written after it.
func (t *tailer) open(resume checkpoint.Position) error {
	f, err := os.Open(t.cfg.Path)
	if err != nil {
		return err
	}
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

	t.seq = resume.Seq
	if resume.Head > 0 {
		same, err := matches(f, t.cfg.Path, resume)
		if err != nil {
			f.Close()
			return err
		}
		if same {
			return t.use(f, resume.Offset)
		}
		// The log was rotated while nothing was reading it. Finish the old file
		// first. With logrotate's copytruncate, it is the copy.
		if old := findRotated(t.cfg.Path, resume); old != nil {
			f.Close()
			logrus.WithField("path", old.Name()).Info("continuing in the rotated log file")
			return t.use(old, resume.Offset)
		}
		logrus.WithField("path", t.cfg.Path).Warn("the log file read before was emptied or removed, continuing with the files written since")
	}
	if next := t.nextRotated(resume, time.Unix(0, resume.ModTime), nil, true); next != "" {
		f.Close()
		if f, err = os.Open(next); err != nil {
			return err
		}
	}
	return t.use(f, 0)
}

// use makes f the current file, read from offset.
func (t *tailer) use(f *os.File, offset int64) error {
	info, modTime, err := stat(f)
	var head []byte
	if err == nil {
		head, err = readHead(f, int(min(info.Size(), headSize)))
	}
	if err == nil && info.Size() < offset {
		err = errTruncated
	}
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
	t.file, t.offset, t.modTime, t.head, t.id = f, offset, modTime, head, ""
	t.rotatedAt, t.broken = time.Time{}, false
	t.reader = bufio.NewReaderSize(t, 64*1024)
	return nil
}

func (t *tailer) run(ctx context.Context) {
	defer close(t.lines)
	defer func() { t.file.Close() }()

	wait := t.cfg.PollInterval
	for ctx.Err() == nil {
		again, err := t.step(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			wait = min(2*wait, maxRetryWait)
			logrus.WithError(err).WithField("retry_in", wait).Error("can't read the log file")
		} else {
			wait = t.cfg.PollInterval
		}
		if again {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// step reads what is new and moves on to the next file after a rotation. It
// reports whether there is more to read right away.
func (t *tailer) step(ctx context.Context) (again bool, err error) {
	if t.broken {
		if err := t.open(t.position()); err != nil {
			return false, err
		}
	}
	// Checked before reading, so that the old file is read once more after the
	// wait and before it is closed.
	leave := !t.rotatedAt.IsZero() && time.Since(t.rotatedAt) >= t.cfg.RotateWait

	if err := t.readLines(ctx, leave); err != nil {
		t.broken = true
		if errors.Is(err, errTruncated) {
			logrus.WithField("path", t.file.Name()).Info("log file was truncated")
			return false, nil
		}
		return false, err
	}
	if leave {
		f, err := t.openNext()
		if err != nil {
			return false, err
		}
		return true, t.use(f, 0)
	}

	rotated, err := t.rotated()
	if !rotated {
		t.rotatedAt = time.Time{}
	} else if t.rotatedAt.IsZero() {
		t.rotatedAt = time.Now()
	}
	return false, err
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
			t.reader.Reset(t)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		if known := int64(len(t.head)); known < headSize && t.offset+int64(len(data)) > known {
			end := min(int64(len(data)), headSize-t.offset)
			t.head = append(t.head, data[known-t.offset:end]...)
		}
		t.offset += int64(len(data))
		t.seq += int64(len(data))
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

// Read reads from the file for t.reader. It returns errTruncated if the file was
// truncated, even if it has grown beyond the offset again. Checking after the
// read makes sure that the bytes read are what follows the offset.
func (t *tailer) Read(p []byte) (int, error) {
	n, err := t.file.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	info, modTime, statErr := stat(t.file)
	if statErr != nil {
		return 0, statErr
	}
	if info.Size() < t.offset {
		return 0, errTruncated
	}
	head, headErr := readHead(t.file, max(len(t.head), int(min(info.Size(), headSize))))
	if headErr != nil && !errors.Is(headErr, io.EOF) {
		return 0, headErr
	}
	if headErr != nil || !bytes.HasPrefix(head, t.head) {
		return 0, errTruncated
	}
	if len(t.head) == 0 {
		t.head = head // the file was empty
	}
	t.modTime = modTime
	return n, err
}

// rotated reports whether there is another file with lines to go on with. Until
// then, NGINX may still write to the current one.
func (t *tailer) rotated() (bool, error) {
	current, err := t.file.Stat()
	if err != nil {
		return false, err
	}
	atPath, err := os.Stat(t.cfg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // between two steps of a rotation
	}
	if err != nil || os.SameFile(current, atPath) {
		return false, err
	}
	return atPath.Size() > 0 || t.nextRotated(t.position(), current.ModTime(), current, false) != "", nil
}

func (t *tailer) position() checkpoint.Position {
	id := t.id
	if id == "" {
		id = fileID(t.cfg.Path, t.head)
		if len(t.head) == headSize {
			t.id = id
		}
	}
	return checkpoint.Position{File: id, Head: len(t.head), Offset: t.offset, Seq: t.seq, ModTime: t.modTime}
}

// openNext opens the file that follows the current one: the oldest rotated file
// written after it, or the one at the path. There can be rotated files in
// between if reading was paused or stopped for long.
func (t *tailer) openNext() (*os.File, error) {
	current, err := t.file.Stat()
	if err != nil {
		return nil, err
	}
	if next := t.nextRotated(t.position(), current.ModTime(), current, true); next != "" {
		return os.Open(next)
	}
	return os.Open(t.cfg.Path)
}

// nextRotated returns the path of the oldest rotated file that has content and
// was written after the given time, or "" if there is none. It leaves out the
// current file and copies of the file that pos belongs to. With verbose, it logs
// which file comes next and which ones it can't read.
func (t *tailer) nextRotated(pos checkpoint.Position, after time.Time, current os.FileInfo, verbose bool) string {
	atPath, err := os.Stat(t.cfg.Path)
	if err != nil {
		return ""
	}
	skip := func(name, reason string) {
		if verbose {
			logrus.WithFields(logrus.Fields{"path": t.sibling(name), "reason": reason}).
				Warn("skipping a rotated log file that may have unread lines, import it with -stdin")
		}
	}

	var next os.FileInfo
	for _, e := range siblings(t.cfg.Path) {
		info, err := e.Info()
		if err != nil || !isRotated(filepath.Base(t.cfg.Path), e.Name()) || !info.ModTime().After(after) || info.Size() == 0 ||
			os.SameFile(info, current) || os.SameFile(info, atPath) {
			continue
		}
		if isCompressed(e.Name()) {
			skip(e.Name(), "compressed")
			continue
		}
		if next != nil && !info.ModTime().Before(next.ModTime()) {
			continue
		}
		f, err := os.Open(t.sibling(e.Name()))
		if err != nil {
			skip(e.Name(), err.Error())
			continue
		}
		isCopy := false
		if pos.Head > 0 {
			isCopy, err = matches(f, t.cfg.Path, pos)
		}
		f.Close()
		if err != nil {
			skip(e.Name(), err.Error())
		} else if !isCopy {
			next = info
		}
	}
	if next == nil {
		return ""
	}
	if verbose {
		logrus.WithField("path", t.sibling(next.Name())).Info("reading a rotated log file")
	}
	return t.sibling(next.Name())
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

// readHead returns the first n bytes of a file.
func readHead(f *os.File, n int) ([]byte, error) {
	head := make([]byte, n)
	if n == 0 {
		return head, nil
	}
	if _, err := f.ReadAt(head, 0); err != nil {
		return nil, err
	}
	return head, nil
}

// stat returns information about f and the time to store as the ModTime of a
// position in it. An empty file has no identity, so what matters is that lines
// written from now on are new. File times can be some milliseconds behind.
func stat(f *os.File) (info os.FileInfo, modTime int64, err error) {
	now := time.Now().Add(-10 * time.Millisecond)
	if info, err = f.Stat(); err != nil {
		return nil, 0, err
	}
	if info.Size() == 0 {
		return info, now.UnixNano(), nil
	}
	return info, info.ModTime().UnixNano(), nil
}

// matches reports whether pos is a position in f, a file of the log at path. An
// error means that it is not known.
func matches(f *os.File, path string, pos checkpoint.Position) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() < max(pos.Offset, int64(pos.Head)) {
		return false, nil
	}
	head, err := readHead(f, pos.Head)
	if errors.Is(err, io.EOF) { // truncated just now
		return false, nil
	}
	return err == nil && fileID(path, head) == pos.File, err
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
// name that starts like the log will do. Of several matches, it prefers names of
// rotated files, because others can hold more than one log, and then the longest
// file, because a copy can lack the last lines.
func findRotated(path string, pos checkpoint.Position) *os.File {
	var found *os.File
	var foundRotated bool
	var foundSize int64
	for _, e := range siblings(path) {
		name := filepath.Join(filepath.Dir(path), e.Name())
		f, err := os.Open(name)
		if err != nil {
			continue // other logs may not be readable
		}
		same, err := matches(f, path, pos)
		if err != nil {
			logrus.WithError(err).WithField("path", name).Warn("can't tell whether this file has unread lines")
		}
		if same {
			rotated := isRotated(filepath.Base(path), e.Name())
			info, err := f.Stat()
			if err == nil && (found == nil || rotated && !foundRotated || rotated == foundRotated && info.Size() > foundSize) {
				found, f = f, found
				foundRotated, foundSize = rotated, info.Size()
			}
		}
		if f != nil {
			f.Close()
		}
	}
	return found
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
