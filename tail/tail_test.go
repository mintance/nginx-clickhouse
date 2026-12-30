package tail

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, cfg Config) <-chan Line {
	t.Helper()
	cfg.PollInterval = 5 * time.Millisecond
	if cfg.RotateWait == 0 {
		cfg.RotateWait = 50 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	lines, _, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

// expect reads the wanted lines and returns the position of the last one.
func expect(t *testing.T, lines <-chan Line, want ...string) checkpoint.Position {
	t.Helper()
	var pos checkpoint.Position
	var got []string
	for range want {
		select {
		case l := <-lines:
			got = append(got, l.Text)
			pos = l.Position
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout: got %q, want %q", got, want)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	return pos
}

func expectNone(t *testing.T, lines <-chan Line) {
	t.Helper()
	select {
	case l := <-lines:
		t.Fatalf("unexpected line %q", l.Text)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFollow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\nb\npart")
	lines := start(t, Config{Path: path})
	expect(t, lines, "a", "b")
	expectNone(t, lines) // the last line is not complete
	appendFile(t, path, "ial\nc\n")
	expect(t, lines, "partial", "c")
}

func TestFromEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "old\n")
	lines := start(t, Config{Path: path, FromEnd: true})
	appendFile(t, path, "new\n")
	pos := expect(t, lines, "new")

	// The position must be valid for a file that was not read from its start.
	appendFile(t, path, "newer\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "newer")
}

func TestMissingFile(t *testing.T) {
	if _, _, err := Start(context.Background(), Config{Path: filepath.Join(t.TempDir(), "none.log")}); err == nil {
		t.Error("expected an error")
	}
}

// Every position must work, both within and beyond the bytes that identify a file.
func TestResumeAtEveryLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	var all []string
	for i := range 30 {
		all = append(all, strings.Repeat(string(rune('a'+i%26)), 100))
	}
	writeFile(t, path, strings.Join(all, "\n")+"\n")

	lines := start(t, Config{Path: path})
	for i, want := range all {
		pos := expect(t, lines, want)
		resumed := start(t, Config{Path: path, Resume: pos, FromEnd: true})
		if i+1 < len(all) {
			expect(t, resumed, all[i+1])
		} else {
			expectNone(t, resumed)
		}
	}
}

func TestRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	lines := start(t, Config{Path: path, RotateWait: 300 * time.Millisecond})
	expect(t, lines, "a")

	// NGINX writes to the renamed file until it reopens its logs, and its workers
	// don't do that at the same moment.
	rename(t, path, path+".1")
	appendFile(t, path+".1", "b\n")
	expect(t, lines, "b")
	writeFile(t, path, "")
	appendFile(t, path+".1", "c\n")
	expect(t, lines, "c")
	appendFile(t, path, "d\n")
	time.Sleep(50 * time.Millisecond)
	appendFile(t, path+".1", "late\n")
	expect(t, lines, "late", "d")

	appendFile(t, path, "e\n")
	expect(t, lines, "e")
}

func TestTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a long first line\n")
	lines := start(t, Config{Path: path})
	expect(t, lines, "a long first line")
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, "\x00\x00b\n")
	pos := expect(t, lines, "b")
	appendFile(t, path, "c\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "c")
}

func TestResumeAfterRotation(t *testing.T) {
	for _, rotated := range []string{"access.log.1", "access-20261230.log"} {
		t.Run(rotated, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "access.log")
			writeFile(t, path, "a\n")
			pos := expect(t, start(t, Config{Path: path}), "a")

			appendFile(t, path, "b\n")
			rename(t, path, filepath.Join(dir, rotated))
			writeFile(t, path, "c\n")
			writeFile(t, filepath.Join(dir, "access.log.2"), "older\n")
			setAge(t, filepath.Join(dir, "access.log.2"), time.Hour)
			expect(t, start(t, Config{Path: path, Resume: pos}), "b", "c")
		})
	}
}

func TestResumeAfterCopyTruncate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\nb\n")
	pos := expect(t, start(t, Config{Path: path}), "a")
	writeFile(t, path+".1", "a\nb\n")
	writeFile(t, path, "c is longer than before\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "b", "c is longer than before")
}

// If the old file is gone, all lines of the current one are new, even if
// reading would normally start at the end.
func TestResumeFileGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	pos := expect(t, start(t, Config{Path: path}), "a")
	writeFile(t, path, "b\nc\n")
	expect(t, start(t, Config{Path: path, Resume: pos, FromEnd: true}), "b", "c")
}

// The start position must be usable even if nothing was read.
func TestStartPosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	for _, content := range []string{"", "old\n"} {
		writeFile(t, path, content)
		ctx, cancel := context.WithCancel(context.Background())
		_, pos, err := Start(ctx, Config{Path: path, FromEnd: true})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if pos.IsZero() || !Owns(path, pos) || Owns("/other.log", pos) {
			t.Errorf("wrong position %+v", pos)
		}
		appendFile(t, path, "new\n")
		expect(t, start(t, Config{Path: path, Resume: pos, FromEnd: true}), "new")
	}
}

// setAge sets how long ago a file was written.
func setAge(t *testing.T, path string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestSeveralRotations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "a\n")
	pos := expect(t, start(t, Config{Path: path}), "a")

	for name, f := range map[string]struct {
		content string
		age     time.Duration
	}{
		"access.log.5":        {"older\n", 5 * time.Hour},
		"access.log.4":        {"a\nb\n", 4 * time.Hour}, // the one read before
		"access.log.3":        {"c\n", 3 * time.Hour},
		"access.log.2":        {"d\n", 2 * time.Hour},
		"access.log.1.gz":     {"compressed\n", time.Hour},
		"access-api.log":      {"other log\n", 0},
		"access-api.log.1":    {"other log\n", time.Hour},
		"access.log.swp":      {"other file\n", 0},
		"access.log.1.backup": {"other file\n", 0},
		"access.log":          {"e\n", 0},
	} {
		writeFile(t, filepath.Join(dir, name), f.content)
		setAge(t, filepath.Join(dir, name), f.age)
	}
	lines := start(t, Config{Path: path, Resume: pos})
	expect(t, lines, "b", "c", "d", "e")
	expectNone(t, lines)
}

// copytruncate while reading is paused: the copy has the unread lines.
func TestCopyTruncateWhilePaused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	lines := start(t, Config{Path: path})
	expect(t, lines, "a")
	writeFile(t, path+".1", "a\nb\n")
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	expect(t, lines, "b")
	appendFile(t, path, "c is longer than before\n")
	expect(t, lines, "c is longer than before")
}

func TestIsRotated(t *testing.T) {
	for name, want := range map[string]bool{
		"access.log.1": true, "access.log.12.gz": true, "access.log-20261230": true,
		"access-20261230.log": true, "access-2026-12-30.log.gz": true, "access.log-20261230-1798594000": true,
		"access.log": false, "access-api.log": false, "access-2.log": false, "access.log.old": false, "accessible.log.1": false,
	} {
		if got := isRotated("access.log", name); got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}
