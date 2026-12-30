package buffer

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/mintance/nginx-clickhouse/checkpoint"
)

func TestMemoryBufferWrite(t *testing.T) {
	buf := NewMemoryBuffer(10)
	for _, line := range []string{"a", "b", "c"} {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): unexpected error: %v", line, err)
		}
	}
	if got := buf.Len(); got != 3 {
		t.Errorf("Len() = %d, want 3", got)
	}
}

func TestMemoryBufferReadAll(t *testing.T) {
	buf := NewMemoryBuffer(10)
	want := []string{"x", "y", "z"}
	for _, line := range want {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): unexpected error: %v", line, err)
		}
	}

	batch, err := buf.Take()
	if err != nil {
		t.Fatalf("Take(): unexpected error: %v", err)
	}
	if batch == nil {
		t.Fatal("Take() = nil, want lines")
	}
	if !slices.Equal(batch.Lines, want) {
		t.Errorf("Take().Lines = %q, want %q", batch.Lines, want)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit(): unexpected error: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("Len() after Commit = %d, want 0", buf.Len())
	}
}

func TestMemoryBufferFull(t *testing.T) {
	buf := NewMemoryBuffer(2)
	if err := buf.Write("a", checkpoint.Position{}); err != nil {
		t.Fatalf("Write(a): unexpected error: %v", err)
	}
	if err := buf.Write("b", checkpoint.Position{}); err != nil {
		t.Fatalf("Write(b): unexpected error: %v", err)
	}
	err := buf.Write("c", checkpoint.Position{})
	if !errors.Is(err, ErrBufferFull) {
		t.Errorf("Write(c) = %v, want ErrBufferFull", err)
	}
}

func TestMemoryBufferFullWithPending(t *testing.T) {
	buf := NewMemoryBuffer(2)
	for _, line := range []string{"a", "b"} {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): unexpected error: %v", line, err)
		}
	}
	batch, err := buf.Take()
	if err != nil || batch == nil {
		t.Fatalf("Take() = %v, %v; want batch", batch, err)
	}
	if buf.Len() != 2 {
		t.Errorf("Len() with pending batch = %d, want 2", buf.Len())
	}
	if err := buf.Write("c", checkpoint.Position{}); !errors.Is(err, ErrBufferFull) {
		t.Errorf("Write(c) while pending = %v, want ErrBufferFull", err)
	}
	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit(): unexpected error: %v", err)
	}
	if err := buf.Write("c", checkpoint.Position{}); err != nil {
		t.Errorf("Write(c) after Commit: unexpected error: %v", err)
	}
}

func TestMemoryBufferReplay(t *testing.T) {
	buf := NewMemoryBuffer(10)
	batch, err := buf.Take()
	if err != nil {
		t.Fatalf("Take(): unexpected error: %v", err)
	}
	if batch != nil {
		t.Errorf("Take() = %v, want nil", batch)
	}
}

func TestMemoryBufferTakeRetry(t *testing.T) {
	buf := NewMemoryBuffer(10)
	for _, line := range []string{"a", "b"} {
		if err := buf.Write(line, checkpoint.Position{}); err != nil {
			t.Fatalf("Write(%q): unexpected error: %v", line, err)
		}
	}
	first, err := buf.Take()
	if err != nil || first == nil {
		t.Fatalf("first Take() = %v, %v; want batch", first, err)
	}
	if first.Retried {
		t.Error("first Take().Retried = true, want false")
	}
	if err := buf.Write("c", checkpoint.Position{}); err != nil {
		t.Fatalf("Write(c): unexpected error: %v", err)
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
	if !second.Retried {
		t.Error("second Take().Retried = false, want true")
	}
	if buf.Len() != 3 {
		t.Errorf("Len() = %d, want 3", buf.Len())
	}

	if err := buf.Commit(); err != nil {
		t.Fatalf("Commit(): unexpected error: %v", err)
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
	if next.Retried {
		t.Error("Take() after Commit Retried = true, want false")
	}
}

func TestMemoryBufferBatchPosition(t *testing.T) {
	buf := NewMemoryBuffer(10)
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
			t.Fatalf("Write(%q): unexpected error: %v", w.line, err)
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

func TestMemoryBufferConcurrent(t *testing.T) {
	const n = 100
	buf := NewMemoryBuffer(n)

	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(i int) {
			defer wg.Done()
			_ = buf.Write("line", checkpoint.Position{})
		}(i)
	}
	wg.Wait()

	if got := buf.Len(); got != n {
		t.Errorf("Len() = %d, want %d", got, n)
	}
}
