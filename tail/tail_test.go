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

// A restart must skip compressed and stale rotations after the saved file disappears.
func TestResumeAfterTwoRotations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "a\n")
	setAge(t, path, 4*time.Hour)
	pos := expect(t, start(t, Config{Path: path}), "a")
	writeFile(t, filepath.Join(dir, "access.log.3"), "stale\n")
	setAge(t, filepath.Join(dir, "access.log.3"), 5*time.Hour)
	writeFile(t, filepath.Join(dir, "access.log.2.gz"), "compressed\n")
	setAge(t, filepath.Join(dir, "access.log.2.gz"), 2*time.Hour)
	writeFile(t, filepath.Join(dir, "access.log.1"), "b\n")
	setAge(t, filepath.Join(dir, "access.log.1"), time.Hour)
	writeFile(t, path, "c\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "b", "c")
}

// An empty start position must use file ages to find the rotated content first.
func TestResumeFromEmptyStartAfterRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "")
	ctx, cancel := context.WithCancel(context.Background())
	_, pos, err := Start(ctx, Config{Path: path})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "access.log.2"), "stale\n")
	setAge(t, filepath.Join(dir, "access.log.2"), time.Hour)
	writeFile(t, filepath.Join(dir, "access.log.1"), "rotated\n")
	writeFile(t, path, "current\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "rotated", "current")
}

// A zero offset in an old nonempty file still resumes from the start of its rotation.
func TestResumeAtZeroOffsetAfterRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "old\n")
	ctx, cancel := context.WithCancel(context.Background())
	_, pos, err := Start(ctx, Config{Path: path})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	setAge(t, path, time.Hour)
	rename(t, path, path+".1")
	writeFile(t, path, "new\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "old", "new")
}

func manualTailer(t *testing.T, path string) *tailer {
	t.Helper()
	tail := &tailer{cfg: Config{Path: path, PollInterval: 5 * time.Millisecond, RotateWait: 50 * time.Millisecond}, lines: make(chan Line, 10)}
	if err := tail.open(checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if tail.file != nil {
			tail.file.Close()
		}
	})
	return tail
}

func stepLines(t *testing.T, tail *tailer, want ...string) {
	t.Helper()
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, text := range want {
		select {
		case line := <-tail.lines:
			if line.Text != text {
				t.Fatalf("got %q, want %q", line.Text, text)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing line %q", text)
		}
	}
	select {
	case line := <-tail.lines:
		t.Fatalf("unexpected line %q", line.Text)
	default:
	}
}

// A truncate and regrow between polls must never splice old and new bytes into a line.
func TestTruncateAndRegrowBetweenSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "old-long\n")
	tail := manualTailer(t, path)
	stepLines(t, tail, "old-long")
	writeFile(t, path, "fresh whole line\n")
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	stepLines(t, tail, "fresh whole line")
}

// Copytruncate recovery must deliver copied unread lines before new file lines.
func TestCopyTruncateBetweenSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "first\n")
	tail := manualTailer(t, path)
	stepLines(t, tail, "first")
	writeFile(t, path+".1", "first\ncopy unread\n")
	writeFile(t, path, "new whole line\n")
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-tail.lines:
		if line.Text != "copy unread" {
			t.Fatalf("got %q, want copy unread", line.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("missing copied line")
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := tail.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-tail.lines:
		if line.Text != "new whole line" {
			t.Fatalf("got %q, want new whole line", line.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("missing new line")
	}
}

// A failed descriptor is reopened at its saved offset, including after rename rotation.
func TestStepRecoversFromClosedFile(t *testing.T) {
	for _, rotated := range []bool{false, true} {
		t.Run(map[bool]string{false: "same", true: "rotated"}[rotated], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "access.log")
			writeFile(t, path, "a\n")
			tail := manualTailer(t, path)
			stepLines(t, tail, "a")
			appendFile(t, path, "b\n")
			if rotated {
				rename(t, path, path+".1")
				writeFile(t, path, "c\n")
			} else {
				appendFile(t, path, "c\n")
			}
			if err := tail.file.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := tail.step(context.Background()); err == nil {
				t.Fatal("step with closed file succeeded")
			}
			if _, err := tail.step(context.Background()); err != nil {
				t.Fatal(err)
			}
			if rotated {
				select {
				case line := <-tail.lines:
					if line.Text != "b" {
						t.Fatalf("got %q, want b", line.Text)
					}
				case <-time.After(time.Second):
					t.Fatal("missing rotated line")
				}
				time.Sleep(60 * time.Millisecond)
				if _, err := tail.step(context.Background()); err != nil {
					t.Fatal(err)
				}
				if _, err := tail.step(context.Background()); err != nil {
					t.Fatal(err)
				}
				select {
				case line := <-tail.lines:
					if line.Text != "c" {
						t.Fatalf("got %q, want c", line.Text)
					}
				case <-time.After(time.Second):
					t.Fatal("missing current line")
				}
			} else {
				stepLines(t, tail, "b", "c")
			}
		})
	}
}

// A broken tailer must retry a missing path and continue when it returns.
func TestStepRecoversWhenPathReturns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	tail := manualTailer(t, path)
	stepLines(t, tail, "a")
	tail.file.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := tail.step(context.Background()); err == nil {
		t.Fatal("step with missing path succeeded")
	}
	writeFile(t, path, "b\n")
	stepLines(t, tail, "b")
}

// New unread rotations must be discovered even when the current log stays empty.
func TestResumeFindsRotationWithoutNewTraffic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "old\nend\n")
	pos := expect(t, start(t, Config{Path: path}), "old", "end")
	rename(t, path, path+".2")
	setAge(t, path+".2", 2*time.Hour)
	writeFile(t, path+".1", "unread\n")
	setAge(t, path+".1", time.Hour)
	writeFile(t, path, "")
	expect(t, start(t, Config{Path: path, Resume: pos}), "unread")
}

// Sequence numbers must remain increasing across rotations and restarts.
func TestSeqContinuesAcrossRotationAndResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	p1 := expect(t, start(t, Config{Path: path}), "a")
	rename(t, path, path+".1")
	writeFile(t, path, "b\n")
	p2 := expect(t, start(t, Config{Path: path, Resume: p1}), "b")
	if p2.Seq <= p1.Seq {
		t.Fatalf("Seq did not increase: %d then %d", p1.Seq, p2.Seq)
	}
	appendFile(t, path, "c\n")
	p3 := expect(t, start(t, Config{Path: path, Resume: p2}), "c")
	if p3.Seq <= p2.Seq {
		t.Fatalf("Seq did not increase after resume: %d then %d", p2.Seq, p3.Seq)
	}
}

// An unreadable rotated file must not block reading the current log.
func TestUnreadableRotationIsSkipped(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 files")
	}
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	pos := expect(t, start(t, Config{Path: path}), "a")
	appendFile(t, path, "unread\n")
	setAge(t, path, -time.Second) // file times are coarse
	rename(t, path, path+".1")
	if err := os.Chmod(path+".1", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path+".1", 0o644) })
	writeFile(t, path, "current\n")
	expect(t, start(t, Config{Path: path, Resume: pos}), "current")
}

// A crash of NGINX can leave a last line without a line break in the old file.
func TestLastLineOfRotatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\ncut off")
	lines := start(t, Config{Path: path})
	expect(t, lines, "a")
	expectNone(t, lines) // could still be completed
	rename(t, path, path+".1")
	writeFile(t, path, "b\n")
	expect(t, lines, "cut off", "b")
}

func TestRunRetriesAfterErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeFile(t, path, "a\n")
	tail := manualTailer(t, path)
	stepLines(t, tail, "a")
	rename(t, path, path+".moved")
	tail.broken = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tail.run(ctx)
	expectNone(t, tail.lines)
	appendFile(t, path+".moved", "b\n")
	rename(t, path+".moved", path)
	expect(t, tail.lines, "b")
}

// A copy made by hand can lack the lines logged after it was made, or have those
// of the next file too.
func TestResumeWithPartialCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeFile(t, path, "a\n")
	pos := expect(t, start(t, Config{Path: path}), "a")
	writeFile(t, filepath.Join(dir, "access-backup.log"), "a\nb\n")
	writeFile(t, path+".1", "a\nb\nc\n")
	writeFile(t, path+".all", "a\nb\nc\nd\n")
	writeFile(t, path, "d\n")
	lines := start(t, Config{Path: path, Resume: pos})
	expect(t, lines, "b", "c", "d")
	expectNone(t, lines)
}
