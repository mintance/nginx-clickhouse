package buffer

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

func TestDiskBufferWriteRead(t *testing.T) {
	dir := t.TempDir()
	buf, err := NewDiskBuffer(dir, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskBuffer: %v", err)
	}
	defer buf.Close()

	want := []string{"line1", "line2", "line3", "line4", "line5"}
	for _, line := range want {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): %v", line, err)
		}
	}

	batch, err := buf.Take()
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if batch == nil {
		t.Fatal("Take = nil, want lines")
	}
	if !slices.Equal(batch.Lines, want) {
		t.Errorf("Take().Lines = %q, want %q", batch.Lines, want)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Buffer should be empty after Commit.
	if buf.Len() != 0 {
		t.Errorf("Len() after Commit = %d, want 0", buf.Len())
	}
	next, err := buf.Take()
	if err != nil {
		t.Fatalf("second Take: %v", err)
	}
	if next != nil {
		t.Errorf("second Take = %v, want nil", next)
	}
}

func TestDiskBufferReplay(t *testing.T) {
	dir := t.TempDir()

	// Simulate first session: write lines and close without taking.
	buf1, err := NewDiskBuffer(dir, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskBuffer (session 1): %v", err)
	}
	want := []string{"alpha", "bravo", "charlie"}
	for _, line := range want {
		if err := buf1.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): %v", line, err)
		}
	}
	buf1.Close()

	// Simulate second session: create new buffer pointing at same dir.
	buf2, err := NewDiskBuffer(dir, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskBuffer (session 2): %v", err)
	}
	defer buf2.Close()

	batch, err := buf2.Take()
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if batch == nil {
		t.Fatal("Take = nil, want lines")
	}
	if !slices.Equal(batch.Lines, want) {
		t.Errorf("Take().Lines = %q, want %q", batch.Lines, want)
	}
}

func TestDiskBufferRotation(t *testing.T) {
	dir := t.TempDir()

	// Write 1 MB lines until rotation at maxSegmentBytes creates a second
	// segment.
	buf, err := NewDiskBuffer(dir, 50*1024*1024) // 50 MB limit
	if err != nil {
		t.Fatalf("NewDiskBuffer: %v", err)
	}
	defer buf.Close()

	bigLine := strings.Repeat("x", 1024*1024) // 1 MB
	for i := 0; i < 15; i++ {
		if err := buf.Write(bigLine, checkpoint.Position{}); err != nil {
			t.Fatalf("Write #%d: %v", i, err)
		}
	}

	// Close current segment so all files are flushed.
	buf.Close()

	// Count segment files.
	matches, err := filepath.Glob(filepath.Join(dir, segmentPrefix+"*"+segmentSuffix))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(matches) < 2 {
		t.Errorf("expected at least 2 segment files after rotation, got %d", len(matches))
	}
}

func TestDiskBufferEmpty(t *testing.T) {
	dir := t.TempDir()
	buf, err := NewDiskBuffer(dir, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskBuffer: %v", err)
	}
	defer buf.Close()

	batch, err := buf.Take()
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if batch != nil {
		t.Errorf("Take on empty buffer = %v, want nil", batch)
	}
}

func TestDiskBufferMaxBytes(t *testing.T) {
	dir := t.TempDir()
	// Allow only 100 bytes total.
	buf, err := NewDiskBuffer(dir, 100)
	if err != nil {
		t.Fatalf("NewDiskBuffer: %v", err)
	}
	defer buf.Close()

	var gotFull bool
	for i := 0; i < 200; i++ {
		err := buf.Write("this is a moderately long line that eats space quickly", checkpoint.Position{})
		if errors.Is(err, ErrBufferFull) {
			gotFull = true
			break
		}
		if err != nil {
			t.Fatalf("Write #%d: unexpected error: %v", i, err)
		}
	}
	if !gotFull {
		t.Error("expected ErrBufferFull but never received it")
	}

	// Verify no segment files exceed the limit by much.
	var totalSize int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		info, _ := e.Info()
		if info != nil {
			totalSize += info.Size()
		}
	}
	if totalSize > 100 {
		// The buffer should not have written beyond maxBytes.
		t.Errorf("total disk usage = %d, exceeds maxBytes = 100", totalSize)
	}
}

func TestDiskBufferMaxBytesFreedAfterCommit(t *testing.T) {
	dir := t.TempDir()
	const line = "line"
	size := int64(len(line) + 1) // encoded without a position
	buf, err := NewDiskBuffer(dir, size)
	if err != nil {
		t.Fatalf("NewDiskBuffer: %v", err)
	}
	defer buf.Close()

	if err := buf.Write(line, checkpoint.Position{}); err != nil {
		t.Fatalf("Write first line: %v", err)
	}
	if err := buf.Write(line, checkpoint.Position{}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Write second line = %v, want ErrBufferFull", err)
	}
	if _, err := buf.Take(); err != nil {
		t.Fatalf("Take: %v", err)
	}
	if err := buf.Write(line, checkpoint.Position{}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Write while taken = %v, want ErrBufferFull", err)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := buf.Write(line, checkpoint.Position{}); err != nil {
		t.Fatalf("Write after Commit: %v", err)
	}
}

func TestDiskBufferLongLine(t *testing.T) {
	dir := t.TempDir()
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{strings.Repeat("x", 2<<20), "short"}
	for _, line := range want {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatal(err)
		}
	}
	buf.Close()

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	if n := buf.Len(); n != 2 {
		t.Errorf("Len() = %d after reopening, want 2", n)
	}
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, want) {
		t.Errorf("Take().Lines = %d lines with wrong content, want the 2 lines written", len(batch.Lines))
	}
}

func TestDiskBufferInUse(t *testing.T) {
	dir := t.TempDir()
	first, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewDiskBuffer(dir, 0); !errors.Is(err, ErrBufferInUse) {
		t.Errorf("second buffer: err=%v, want ErrBufferInUse", err)
	}
	first.Close()
	second, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatalf("after Close: %v", err)
	}
	second.Close()
}

func TestDiskBufferTakeRetry(t *testing.T) {
	dir := t.TempDir()
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()

	for _, line := range []string{"a", "b"} {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): %v", line, err)
		}
	}
	first, err := buf.Take()
	if err != nil || first == nil {
		t.Fatalf("first Take() = %v, %v; want batch", first, err)
	}
	if err := buf.Write("c", checkpoint.Position{}); err != nil {
		t.Fatalf("Write(c): %v", err)
	}

	second, err := buf.Take()
	if err != nil || second == nil {
		t.Fatalf("second Take() = %v, %v; want batch", second, err)
	}
	if !slices.Equal(second.Lines, []string{"a", "b"}) {
		t.Errorf("second Take().Lines = %q, want [a b]", second.Lines)
	}
	if second.Token != first.Token {
		t.Errorf("second Take().Token = %q, want %q", second.Token, first.Token)
	}
	if buf.Len() != 3 {
		t.Errorf("Len() = %d, want 3", buf.Len())
	}

	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	if buf.Len() != 1 {
		t.Errorf("Len() after Commit = %d, want 1", buf.Len())
	}
	next, err := buf.Take()
	if err != nil || next == nil {
		t.Fatalf("Take() after Commit = %v, %v; want batch", next, err)
	}
	if !slices.Equal(next.Lines, []string{"c"}) {
		t.Errorf("Take() after Commit lines = %q, want [c]", next.Lines)
	}
	if next.Token == first.Token {
		t.Error("Token after Commit equals the committed token, want a new one")
	}
}

func TestDiskBufferBatchPosition(t *testing.T) {
	dir := t.TempDir()
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()

	p1 := checkpoint.Position{File: "log", Offset: 10}
	p2 := checkpoint.Position{File: "log", Offset: 30}
	writes := []struct {
		line string
		pos  checkpoint.Position
	}{
		{"a", p1},
		{"b", checkpoint.Position{}},
		{"c", p2},
		{"d", checkpoint.Position{}},
	}
	for _, w := range writes {
		if err := buf.Write(w.line, w.pos); err != nil {
			t.Fatalf("Write(%q): %v", w.line, err)
		}
	}
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() = %v, %v; want batch", batch, err)
	}
	if batch.Position != p2 {
		t.Errorf("Batch.Position = %+v, want %+v", batch.Position, p2)
	}
}

func TestDiskBufferLastPosition(t *testing.T) {
	dir := t.TempDir()
	p1 := checkpoint.Position{File: "log", Offset: 10}
	p2 := checkpoint.Position{File: "log", Offset: 20}

	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := buf.Write("a", p1); err != nil {
		t.Fatal(err)
	}
	if err := buf.Write("b", p2); err != nil {
		t.Fatal(err)
	}
	if got := buf.LastPosition(); got != p2 {
		t.Errorf("LastPosition() = %+v, want %+v", got, p2)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := buf.LastPosition(); got != p2 {
		t.Errorf("LastPosition() after reopen = %+v, want %+v", got, p2)
	}
	if _, err := buf.Take(); err != nil {
		t.Fatalf("Take: %v", err)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	if got := buf.LastPosition(); !got.IsZero() {
		t.Errorf("LastPosition() when empty = %+v, want zero", got)
	}
}

func TestDiskBufferTakeWithoutCommitSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	p := checkpoint.Position{File: "log", Offset: 42}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"a", "b"} {
		if err := buf.Write(line, p); err != nil {
			t.Fatalf("Write(%q): %v", line, err)
		}
	}
	if _, err := buf.Take(); err != nil {
		t.Fatalf("Take: %v", err)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() after reopen = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, []string{"a", "b"}) {
		t.Errorf("Take() after reopen lines = %q, want [a b]", batch.Lines)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	if buf.Len() != 0 {
		t.Errorf("Len() after Commit and reopen = %d, want 0", buf.Len())
	}
	batch, err = buf.Take()
	if err != nil {
		t.Fatalf("Take() after Commit and reopen: %v", err)
	}
	if batch != nil {
		t.Errorf("Take() after Commit and reopen = %v, want nil", batch)
	}
}

func TestDiskBufferWriteAfterTakeSurvivesCommitAndReopen(t *testing.T) {
	dir := t.TempDir()
	p := checkpoint.Position{File: "log", Offset: 7}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := buf.Write("a", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if _, err := buf.Take(); err != nil {
		t.Fatalf("Take: %v", err)
	}
	if err := buf.Write("b", p); err != nil {
		t.Fatalf("Write(b): %v", err)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() after reopen = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, []string{"b"}) {
		t.Errorf("Take() after reopen lines = %q, want [b]", batch.Lines)
	}
	if batch.Position != p {
		t.Errorf("Batch.Position = %+v, want %+v", batch.Position, p)
	}
}

func TestDiskBufferCutOffPositionedLineDropped(t *testing.T) {
	dir := t.TempDir()
	p := checkpoint.Position{File: "log", Offset: 10}
	data := encodeLine("kept", p) + positionMark + "log:20\tcut off"
	if err := os.WriteFile(filepath.Join(dir, segmentName(0)), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, []string{"kept"}) {
		t.Errorf("Take().Lines = %q, want [kept]", batch.Lines)
	}
	if batch.Position != p {
		t.Errorf("Batch.Position = %+v, want %+v", batch.Position, p)
	}
}

func TestDiskBufferCutOffPlainLineKept(t *testing.T) {
	dir := t.TempDir()
	data := encodeLine("kept", checkpoint.Position{}) + "cut off"
	if err := os.WriteFile(filepath.Join(dir, segmentName(0)), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, []string{"kept", "cut off"}) {
		t.Errorf("Take().Lines = %q, want [kept, cut off]", batch.Lines)
	}
}

func TestDiskBufferPlainSegment(t *testing.T) {
	dir := t.TempDir()
	data := "old one\nold two\n"
	if err := os.WriteFile(filepath.Join(dir, segmentName(0)), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, []string{"old one", "old two"}) {
		t.Errorf("Take().Lines = %q, want [old one, old two]", batch.Lines)
	}
	if !batch.Position.IsZero() {
		t.Errorf("Batch.Position = %+v, want zero", batch.Position)
	}
}

func TestDiskBufferTabsAndColons(t *testing.T) {
	dir := t.TempDir()
	p := checkpoint.Position{File: "log-1", Offset: 123456789}
	lines := []string{"GET /a\tb:c\tstatus:200", "plain:with\ttab"}
	buf, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := buf.Write(lines[0], p); err != nil {
		t.Fatal(err)
	}
	if err := buf.Write(lines[1], checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if err := buf.Close(); err != nil {
		t.Fatal(err)
	}

	buf, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() after reopen = %v, %v; want batch", batch, err)
	}
	if !slices.Equal(batch.Lines, lines) {
		t.Errorf("Take().Lines = %q, want %q", batch.Lines, lines)
	}
	if batch.Position != p {
		t.Errorf("Batch.Position = %+v, want %+v", batch.Position, p)
	}
}

func TestDiskBufferPositionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := checkpoint.Position{File: "log-1", Head: 23, Offset: 456, Seq: 789, ModTime: 1234567890}
	b, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Write("line", want); err != nil {
		t.Fatal(err)
	}
	if got, pos := decodeLine(strings.TrimSuffix(encodeLine("line", want), "\n")); got != "line" || pos != want {
		t.Errorf("decodeLine() = %q, %+v; want line, %+v", got, pos, want)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b, err = NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	batch, err := b.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() after reopen = %v, %v; want batch", batch, err)
	}
	if batch.Position != want {
		t.Errorf("Batch.Position = %+v, want %+v", batch.Position, want)
	}
}

func TestDiskBufferMalformedPositionHeader(t *testing.T) {
	line := positionMark + "log:not-a-head:4:5:6\tplain"
	got, pos := decodeLine(line)
	if got != line || !pos.IsZero() {
		t.Errorf("decodeLine() = %q, %+v; want unchanged line and zero position", got, pos)
	}
}

func TestDiskBufferDropsEmptySegmentOnOpen(t *testing.T) {
	dir := t.TempDir()
	cutOff := positionMark + "log:1:2:3:4\tcut off"
	path := filepath.Join(dir, segmentName(0))
	if err := os.WriteFile(path, []byte(cutOff), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := NewDiskBuffer(dir, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty segment still exists, stat error = %v", err)
	}
	if err := b.Write("fresh", checkpoint.Position{}); err != nil {
		t.Fatalf("Write after reopening: %v", err)
	}
}

func TestDiskBufferTakeDropsEmptySegment(t *testing.T) {
	dir := t.TempDir()
	b, err := NewDiskBuffer(dir, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	path := filepath.Join(dir, segmentName(0))
	cutOff := positionMark + "log:1:2:3:4\tcut off"
	if err := os.WriteFile(path, []byte(cutOff), 0o644); err != nil {
		t.Fatal(err)
	}
	batch, err := b.Take()
	if err != nil || batch != nil {
		t.Fatalf("Take() = %v, %v; want nil", batch, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty segment still exists, stat error = %v", err)
	}
	if err := b.Write("fresh", checkpoint.Position{}); err != nil {
		t.Fatalf("Write after Take: %v", err)
	}
}

func TestDiskBufferDoesNotDeleteUnreadableSegment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, segmentName(0))
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Errorf("unreadable segment stat = %v, %v; want existing directory", info, err)
	}
}

// Saved lines must not come back if their segment can't be deleted.
func TestDiskBufferUndeletedSegment(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can delete files in a read-only directory")
	}
	dir := t.TempDir()
	b, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Write("a", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Take(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	commitErr := b.Commit()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if commitErr == nil {
		t.Error("Commit reported no error")
	}
	if batch, err := b.Take(); batch != nil || err != nil || b.Len() != 0 {
		t.Errorf("got %+v, err=%v, Len=%d, want nothing", batch, err, b.Len())
	}

	// The next Commit deletes it.
	if err := b.Write("b", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if batch, err := b.Take(); err != nil || batch == nil || len(batch.Lines) != 1 || batch.Lines[0] != "b" {
		t.Fatalf("got %+v, err=%v, want line b", batch, err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if segments, _ := b.listSegments(); len(segments) != 0 {
		t.Errorf("segments left: %q", segments)
	}
}

// Segment numbers can outgrow their padding.
func TestDiskBufferSegmentOrder(t *testing.T) {
	dir := t.TempDir()
	for name, line := range map[string]string{"segment-999999.log": "old\n", "segment-1000000.log": "new\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Write("newest", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	batch, err := b.Take()
	if err != nil || batch == nil || strings.Join(batch.Lines, " ") != "old new newest" {
		t.Errorf("got %+v, err=%v, want old new newest", batch, err)
	}
}

func TestDiskBufferRemovePartialLine(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Write("a", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.currentFile.WriteString("part"); err != nil {
		t.Fatal(err)
	}
	if err := b.removePartialLine(4); err != nil {
		t.Fatal(err)
	}
	if err := b.Write("b", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	batch, err := b.Take()
	if err != nil || batch == nil || strings.Join(batch.Lines, " ") != "a b" {
		t.Errorf("got %+v, err=%v, want a b", batch, err)
	}
	if n := len(b.pendingSegments); n != 1 {
		t.Errorf("got %d segments, want 1", n)
	}
}

func TestDiskBufferRemovePartialLineReportsClosedFile(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Write("a", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	if err := b.currentFile.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.removePartialLine(1); err == nil {
		t.Error("removePartialLine() on closed file returned nil")
	}
}

// A large buffer must not become one huge insert.
func TestDiskBufferTakesPartOfLargeBuffer(t *testing.T) {
	b, err := NewDiskBuffer(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	line := strings.Repeat("x", 1024*1024)
	const total = 25
	for range total {
		if err := b.Write(line, checkpoint.Position{}); err != nil {
			t.Fatal(err)
		}
	}
	got, batches := 0, 0
	for {
		batch, err := b.Take()
		if err != nil {
			t.Fatal(err)
		}
		if batch == nil {
			break
		}
		got += len(batch.Lines)
		batches++
		if err := b.Commit(); err != nil {
			t.Fatal(err)
		}
		if b.Len() != total-got {
			t.Fatalf("Len = %d, want %d", b.Len(), total-got)
		}
	}
	if got != total || batches != 3 || b.currentBytes != 0 {
		t.Errorf("got %d lines in %d batches, %d bytes left, want %d in 3, 0 left", got, batches, b.currentBytes, total)
	}
}
