package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mintance/nginx-clickhouse/buffer"
	"github.com/mintance/nginx-clickhouse/checkpoint"
	"github.com/mintance/nginx-clickhouse/clickhouse"
	configParser "github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/filter"
	"github.com/mintance/nginx-clickhouse/nginx"
	"github.com/mintance/nginx-clickhouse/tail"
)

func TestScanLinesFromReader(t *testing.T) {
	input := "line1\nline2\nline3\n"
	ch := scanLines(strings.NewReader(input))

	var got []string
	for line := range ch {
		got = append(got, line)
	}

	if len(got) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(got))
	}
	if got[0] != "line1" || got[1] != "line2" || got[2] != "line3" {
		t.Errorf("unexpected lines: %v", got)
	}
}

func TestScanLinesEmpty(t *testing.T) {
	ch := scanLines(strings.NewReader(""))

	var got []string
	for line := range ch {
		got = append(got, line)
	}

	if len(got) != 0 {
		t.Errorf("expected 0 lines, got %d", len(got))
	}
}

func TestScanLinesClosesFile(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.log")
	if err := os.WriteFile(tmpFile, []byte("hello\nworld\n"), 0644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(tmpFile)
	if err != nil {
		t.Fatal(err)
	}

	ch := scanLines(f)
	var got []string
	for line := range ch {
		got = append(got, line)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(got))
	}

	// File should be closed after channel is drained.
	_, err = f.Read(make([]byte, 1))
	if err == nil {
		t.Error("expected error reading from closed file, got nil")
	}
}

func TestScanLinesFromPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	ch := scanLines(r)

	go func() {
		io.WriteString(w, "from-pipe-1\nfrom-pipe-2\n")
		w.Close()
	}()

	var got []string
	for line := range ch {
		got = append(got, line)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(got))
	}
	if got[0] != "from-pipe-1" || got[1] != "from-pipe-2" {
		t.Errorf("unexpected lines: %v", got)
	}
}

func TestScanLinesNoTrailingNewline(t *testing.T) {
	input := "line1\nline2"
	ch := scanLines(strings.NewReader(input))

	var got []string
	for line := range ch {
		got = append(got, line)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(got))
	}
	if got[1] != "line2" {
		t.Errorf("expected last line 'line2', got %q", got[1])
	}
}

func TestImportOK(t *testing.T) {
	tests := []struct {
		name     string
		totals   lineTotals
		buffered int
		want     bool
	}{
		{"empty input", lineTotals{}, 0, true},
		{"some rejected", lineTotals{saved: 2, rejected: 1}, 0, true},
		{"some unparseable", lineTotals{saved: 2, parseErrors: 1}, 0, true},
		{"all filtered", lineTotals{filtered: 3}, 0, true},
		{"filtered and unparseable", lineTotals{filtered: 3, parseErrors: 1}, 0, true},
		{"all rejected", lineTotals{rejected: 1}, 0, false},
		{"all unparseable", lineTotals{parseErrors: 1}, 0, false},
		{"lines left in the buffer", lineTotals{saved: 1}, 1, false},
		{"lines dropped", lineTotals{saved: 1, dropped: 1}, 0, false},
		{"input ended early", lineTotals{saved: 1, readErrors: 1}, 0, false},
		{"only recovered lines saved", lineTotals{saved: 3, parseErrors: 1, recovered: 3}, 0, false},
		{"recovered and own lines saved", lineTotals{saved: 4, parseErrors: 1, recovered: 3}, 0, true},
		{"buffer unreadable", lineTotals{saved: 1, bufferFailed: true}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.totals.importOK(tt.buffered); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// slowBuffer records whether two flushes ever drain it at the same time.
type slowBuffer struct {
	buffer.Buffer
	active, overlaps atomic.Int32
}

func (b *slowBuffer) Len() int { return 0 }

func (b *slowBuffer) Take() (*buffer.Batch, error) {
	if b.active.Add(1) > 1 {
		b.overlaps.Add(1)
	}
	time.Sleep(20 * time.Millisecond)
	b.active.Add(-1)
	return nil, nil
}

// A flush at shutdown must wait for one that is already running, which holds
// lines that it has not saved yet.
func TestFlushRunsOneAtATime(t *testing.T) {
	buf := &slowBuffer{}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { flush(buf, nil, nil, nil, nil) })
	}
	wg.Wait()
	if n := buf.overlaps.Load(); n > 0 {
		t.Errorf("%d flushes ran while another was running", n)
	}
}

// When the buffer is full, reading must pause and not lose the line.
func TestWaitWrite(t *testing.T) {
	buf := buffer.NewMemoryBuffer(1)
	line := tail.Line{Text: "b", Position: checkpoint.Position{File: "f", Offset: 4}}
	if err := buf.Write("a", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	done := make(chan error)
	go func() { done <- waitWrite(buf, line, buffer.ErrBufferFull, stop) }()
	select {
	case err := <-done:
		t.Fatalf("did not wait for room: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if _, err := buf.Take(); err != nil {
		t.Fatal(err)
	}
	if err := buf.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if batch, _ := buf.Take(); batch == nil || batch.Lines[0] != "b" || batch.Position != line.Position {
		t.Errorf("got %+v, want line b", batch)
	}

	close(stop)
	if err := waitWrite(buf, line, buffer.ErrBufferFull, stop); !errors.Is(err, errStopped) {
		t.Errorf("got %v, want errStopped", err)
	}
	// The buffer can become empty just after it refused the line.
	if err := waitWrite(buffer.NewMemoryBuffer(1), line, buffer.ErrBufferFull, nil); err != nil {
		t.Errorf("line dropped although the buffer has room: %v", err)
	}
	// A line that can never fit must not block reading.
	if err := waitWrite(buffer.NewMemoryBuffer(0), line, buffer.ErrBufferFull, nil); !errors.Is(err, buffer.ErrBufferFull) {
		t.Errorf("got %v, want ErrBufferFull", err)
	}
}

func TestCheckpointBuffer(t *testing.T) {
	store, err := checkpoint.NewStore(filepath.Join(t.TempDir(), "checkpoint.json"), "a.log")
	if err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(logFile, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines, _, err := tail.Start(ctx, tail.Config{Path: logFile})
	if err != nil {
		t.Fatal(err)
	}
	line := <-lines

	// Lines of another log must not move the position of this one.
	for _, tt := range []struct {
		logPath string
		want    checkpoint.Position
	}{{"b.log", checkpoint.Position{}}, {logFile, line.Position}} {
		buf := checkpointBuffer{Buffer: buffer.NewMemoryBuffer(1), store: store, logPath: tt.logPath}
		if err := buf.Write(line.Text, line.Position); err != nil {
			t.Fatal(err)
		}
		if _, err := buf.Take(); err != nil {
			t.Fatal(err)
		}
		if err := buf.Commit(); err != nil {
			t.Fatal(err)
		}
		if got, err := store.Load(); err != nil || got != tt.want || buf.Len() != 0 {
			t.Errorf("%s: got %+v, err=%v, Len=%d, want %+v", tt.logPath, got, err, buf.Len(), tt.want)
		}
	}
}

// The lines are saved, so they must leave the buffer even if the position can't
// be stored.
func TestCheckpointBufferSaveFails(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "a.log")
	if err := os.WriteFile(logFile, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines, _, err := tail.Start(ctx, tail.Config{Path: logFile})
	if err != nil {
		t.Fatal(err)
	}
	line := <-lines
	path := filepath.Join(dir, "state", "checkpoint.json")
	store, err := checkpoint.NewStore(path, logFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil { // can't be replaced by a file
		t.Fatal(err)
	}
	buf := checkpointBuffer{Buffer: buffer.NewMemoryBuffer(1), store: store, logPath: logFile}
	if err := buf.Write(line.Text, line.Position); err != nil {
		t.Fatal(err)
	}
	if err := buf.Commit(); err != nil || buf.Len() != 0 {
		t.Errorf("Commit() = %v, Len() = %d, want no error and an empty buffer", err, buf.Len())
	}
}

func resetFlushState(t *testing.T) {
	t.Helper()
	prepared = preparedBatch{}
	totals = lineTotals{}
	saveFailed.Store(false)
	t.Cleanup(func() {
		prepared = preparedBatch{}
		totals = lineTotals{}
		saveFailed.Store(false)
	})
}

// Reusing a failed batch keeps its sampled rows stable across retries.
func TestFlushBatchKeepsPreparedEntries(t *testing.T) {
	resetFlushState(t)
	cfg := &configParser.Config{}
	cfg.ClickHouse.Host = "127.0.0.1"
	cfg.ClickHouse.Port = "1"
	cfg.ClickHouse.Columns = map[string]string{"Status": "status"}
	cfg.Settings.Retry.MaxRetries = 1
	client := clickhouse.NewClient(cfg)
	buf := buffer.NewMemoryBuffer(256)
	for i := range 200 {
		line, err := json.Marshal(map[string]int{"status": 200 + i%2})
		if err != nil {
			t.Fatal(err)
		}
		if err := buf.Write(string(line), checkpoint.Position{}); err != nil {
			t.Fatal(err)
		}
	}
	fc, err := filter.NewChain([]configParser.FilterRule{{Expr: "status >= 200", Action: "drop", SampleRate: 0.5}}, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := flushBatch(buf, nil, client, nil, fc); ok || n != 200 {
		t.Fatalf("first flushBatch = (%d, %v), want (200, false)", n, ok)
	}
	first := append([]nginx.LogEntry(nil), prepared.entries...)
	if len(first) == 0 {
		t.Fatal("sample unexpectedly dropped every entry")
	}
	if n, ok := flushBatch(buf, nil, client, nil, fc); ok || n != 200 {
		t.Fatalf("second flushBatch = (%d, %v), want (200, false)", n, ok)
	}
	if !reflect.DeepEqual(prepared.entries, first) {
		t.Fatal("prepared entries changed after retry")
	}
	if buf.Len() != 200 {
		t.Fatalf("buffer Len() = %d, want 200", buf.Len())
	}
}

// Successful filtered batches commit and clear their prepared cache.
func TestFlushBatchClearsPreparedAfterFilteredCommit(t *testing.T) {
	resetFlushState(t)
	buf := buffer.NewMemoryBuffer(2)
	if err := buf.Write(`{"status":200}`, checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	fc, err := filter.NewChain([]configParser.FilterRule{{Expr: "status == 200", Action: "drop"}}, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := flushBatch(buf, nil, nil, nil, fc); !ok || n != 1 {
		t.Fatalf("flushBatch = (%d, %v), want (1, true)", n, ok)
	}
	if buf.Len() != 0 {
		t.Fatalf("buffer Len() = %d, want 0", buf.Len())
	}
	if prepared.token != "" || len(prepared.entries) != 0 || prepared.parseErrs != 0 {
		t.Fatalf("prepared = %+v, want empty", prepared)
	}
}

// Disk buffers default checkpoints into their own directory; memory buffers need no store.
func TestOpenCheckpointDefaultsForDiskBuffer(t *testing.T) {
	diskPath := t.TempDir()
	cfg := &configParser.Config{}
	cfg.Settings.Buffer.Type = "disk"
	cfg.Settings.Buffer.DiskPath = diskPath
	cfg.Settings.LogPath = filepath.Join(diskPath, "access.log")
	store, pos := openCheckpoint(cfg, cfg.Settings.LogPath)
	if store == nil || !pos.IsZero() {
		t.Fatalf("openCheckpoint() = (%v, %+v), want store and zero position", store, pos)
	}
	want := checkpoint.Position{File: "file-id", Head: 3, Offset: 9, Seq: 12, ModTime: 34}
	if err := store.Save(want); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(diskPath, "checkpoint.json")); err != nil {
		t.Fatalf("default checkpoint missing: %v", err)
	}
	cfg.Settings.Buffer.Type = "memory"
	if store, pos := openCheckpoint(cfg, cfg.Settings.LogPath); store != nil || !pos.IsZero() {
		t.Fatalf("memory openCheckpoint() = (%v, %+v), want nil and zero", store, pos)
	}
}

func TestRunParse(t *testing.T) {
	cfg := &configParser.Config{}
	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr "$request" $status`
	cfg.ClickHouse.Columns = map[string]string{
		"RemoteAddr":  "remote_addr",
		"Status":      "status",
		"StatusClass": "_status_class",
	}
	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	fc, err := filter.NewChain([]configParser.FilterRule{
		{Expr: "status == 200", Action: "drop"},
	}, []string{"remote_addr", "status"})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}

	input := "10.0.0.1 \"GET / HTTP/1.1\" 200\n\n10.0.0.2 \"GET /x HTTP/1.1\" 503\n"
	var out bytes.Buffer
	if ok := runParse(cfg, parser, fc, strings.NewReader(input), &out); !ok {
		t.Fatalf("runParse reported failure; output:\n%s", out.String())
	}

	var results []parseResult
	dec := json.NewDecoder(&out)
	for dec.More() {
		var r parseResult
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("decode: %v", err)
		}
		results = append(results, r)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 results (blank line skipped), got %d", len(results))
	}
	if results[1].Line != 3 {
		t.Errorf("expected second result on line 3, got %d", results[1].Line)
	}
	if results[0].Columns["StatusClass"] != "2xx" || results[0].Filter.Kept {
		t.Errorf("line 1: got columns %v filter %+v", results[0].Columns, results[0].Filter)
	}
	if results[1].Columns["Status"] != float64(503) || !results[1].Filter.Kept {
		t.Errorf("line 3: got columns %v filter %+v", results[1].Columns, results[1].Filter)
	}
}

func TestRunParseFailures(t *testing.T) {
	cfg := &configParser.Config{}
	cfg.ClickHouse.Columns = map[string]string{
		"Status":   "status",
		"Upstream": "upstream_response_time",
	}

	tests := []struct {
		name  string
		input string
		check func(parseResult) bool
	}{
		{"invalid line", "{bad\n", func(r parseResult) bool { return r.Error != "" && r.Raw == "{bad" }},
		{"missing field", `{"status":200}` + "\n", func(r parseResult) bool {
			return len(r.Missing) == 1 && r.Missing[0] == "upstream_response_time"
		}},
		{"invalid value", `{"status":"abc","upstream_response_time":"-"}` + "\n", func(r parseResult) bool {
			return len(r.Missing) == 0 && len(r.Invalid) == 1 && r.Invalid[0] == "status"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if ok := runParse(cfg, nil, nil, strings.NewReader(tt.input), &out); ok {
				t.Error("expected runParse to report failure")
			}
			var r parseResult
			if err := json.Unmarshal(out.Bytes(), &r); err != nil {
				t.Fatalf("unmarshal %q: %v", out.String(), err)
			}
			if !tt.check(r) {
				t.Errorf("unexpected result: %+v", r)
			}
			if r.Filter != nil {
				t.Errorf("expected no filter decision without a chain, got %+v", r.Filter)
			}
		})
	}
}

func TestRunParseFilterError(t *testing.T) {
	fc, err := filter.NewChain([]configParser.FilterRule{{Expr: "int(request) > 5", Action: "drop"}}, []string{"request"})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	var out bytes.Buffer
	if runParse(&configParser.Config{}, nil, fc, strings.NewReader(`{"request":"GET /"}`), &out) {
		t.Errorf("runParse reported success; output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `"errors":[`) {
		t.Errorf("output has no filter error:\n%s", out.String())
	}
}

// A line over the 1 MB limit stops the scan, which must not look like success.
func TestRunParseLineTooLong(t *testing.T) {
	line := `{"request":"` + strings.Repeat("a", 2<<20) + `"}`
	if runParse(&configParser.Config{}, nil, nil, strings.NewReader(line), io.Discard) {
		t.Error("runParse reported success for a line it could not read")
	}
}
