// Package checkpoint stores how far a log file has been read, so that a restart
// continues there instead of reading the file again.
package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Position is a place in a log file: the end of a line. The zero value means
// that the position is unknown, as for lines read from stdin.
type Position struct {
	// File identifies the log file by its content, so it stays the same when the
	// file is renamed or copied by log rotation. It has no spaces.
	File string `json:"file"`
	// Head is how many bytes at the start of the file File was made from. It is 0
	// if the file was empty, so that File says nothing.
	Head int `json:"head"`
	// Offset is the number of bytes up to and including the line.
	Offset int64 `json:"offset"`
	// Seq counts the bytes read from all files of the log so far. Of two
	// positions, the one with the higher Seq was read later.
	Seq int64 `json:"seq"`
	// ModTime is when the file was last seen to change, in Unix nanoseconds. Files
	// that follow it were written later.
	ModTime int64 `json:"mod_time"`
}

// IsZero reports whether the position is unknown.
func (p Position) IsZero() bool { return p == Position{} }

// Store keeps the position of one log file in a small JSON file.
type Store struct {
	path    string
	logPath string
	lastSeq int64 // of the saved position
}

type state struct {
	LogPath string `json:"log_path"`
	Position
}

// NewStore returns a Store that writes to path. It creates the directory and
// checks that it is writable, so that a wrong path is found at startup.
func NewStore(path, logPath string) (*Store, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating checkpoint directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".checkpoint-*")
	if err != nil {
		return nil, fmt.Errorf("checkpoint directory is not writable: %w", err)
	}
	f.Close()
	os.Remove(f.Name())
	return &Store{path: path, logPath: logPath}, nil
}

// LogPath returns the path of the log that the checkpoint at path belongs to, or
// "" if there is no checkpoint yet.
func LogPath(path string) (string, error) {
	st, err := read(path)
	return st.LogPath, err
}

// read returns the state in the file at path, or an empty one without a file.
func read(path string) (state, error) {
	var st state
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("reading checkpoint: %w", err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return state{}, fmt.Errorf("parsing checkpoint %s: %w", path, err)
	}
	return st, nil
}

// Load returns the saved position. It is zero if nothing was saved yet, or if
// the checkpoint belongs to another log path.
func (s *Store) Load() (Position, error) {
	st, err := read(s.path)
	if err != nil || st.LogPath != s.logPath {
		return Position{}, err
	}
	s.lastSeq = st.Seq
	return st.Position, nil
}

// Save replaces the saved position. A crash leaves either the old or the new
// one, never a partial file. It ignores a position before the saved one, such as
// that of old lines left in a disk buffer: going back would store all lines since
// then again.
func (s *Store) Save(p Position) error {
	if p.Seq < s.lastSeq {
		return nil
	}
	data, err := json.Marshal(state{LogPath: s.logPath, Position: p})
	if err != nil {
		return fmt.Errorf("encoding checkpoint: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".checkpoint-*")
	if err != nil {
		return fmt.Errorf("creating checkpoint: %w", err)
	}
	defer os.Remove(f.Name()) // fails after the rename, which is fine
	_, err = f.Write(append(data, '\n'))
	// An import can run as another user than the service, which must still be able
	// to read the file. Some network drives don't support this.
	_ = f.Chmod(0o644)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), s.path)
	}
	if err != nil {
		return fmt.Errorf("writing checkpoint: %w", err)
	}
	s.lastSeq = p.Seq
	return nil
}
