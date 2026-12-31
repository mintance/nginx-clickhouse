//go:build e2e

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/mintance/nginx-clickhouse/buffer"
	"github.com/mintance/nginx-clickhouse/checkpoint"
)

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func chHost() string { return envOrDefault("CLICKHOUSE_HOST", "localhost") }
func chPort() string { return envOrDefault("CLICKHOUSE_PORT", "9000") }

func testConnOpts(database string) *clickhouse.Options {
	return &clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%s", chHost(), chPort())},
		Auth: clickhouse.Auth{
			Database: database,
			Username: envOrDefault("CLICKHOUSE_USER", "default"),
			Password: envOrDefault("CLICKHOUSE_PASSWORD", ""),
		},
	}
}

// binDir holds the binary, which is built once for all tests.
var binDir string

func TestMain(m *testing.M) {
	var err error
	if binDir, err = os.MkdirTemp("", "nginx-clickhouse-e2e"); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(binDir)
	os.Exit(code)
}

var buildOnce = sync.OnceValues(func() (string, error) {
	bin := filepath.Join(binDir, "nginx-clickhouse")
	args := []string{"build", "-o", bin}
	// With E2E_COVER_DIR set, the binary records which code each test ran.
	if os.Getenv("E2E_COVER_DIR") != "" {
		args = append(args, "-cover", "-coverpkg=./...")
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Stderr = os.Stderr
	return bin, cmd.Run()
})

// buildBinary compiles the binary on first use and returns its path.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin, err := buildOnce()
	if err != nil {
		t.Fatalf("build binary: %v", err)
	}
	if dir := os.Getenv("E2E_COVER_DIR"); dir != "" {
		t.Setenv("GOCOVERDIR", dir)
	}
	return bin
}

// writeTestConfig writes a config YAML pointing at the test ClickHouse and returns the path.
func writeTestConfig(t *testing.T, logPath string) string {
	t.Helper()
	return writeTestConfigWith(t, logPath, "")
}

// writeTestConfigWith is like writeTestConfig, with extra YAML lines for the
// settings section.
func writeTestConfigWith(t *testing.T, logPath, settings string) string {
	t.Helper()
	cfg := fmt.Sprintf(`settings:
  interval: 1
  log_path: %s
  max_buffer_size: 100
%s
clickhouse:
  db: test_e2e
  table: access_log
  host: %s
  port: "%s"
  credentials:
    user: %s
    password: "%s"
  columns:
    RemoteAddr: remote_addr
    RemoteUser: remote_user
    TimeLocal: time_local
    Request: request
    Status: status
    BytesSent: bytes_sent
    HttpReferer: http_referer
    HttpUserAgent: http_user_agent
nginx:
  log_type: main
  log_format: '$remote_addr - $remote_user [$time_local] "$request" $status $bytes_sent "$http_referer" "$http_user_agent"'
`,
		logPath,
		settings,
		chHost(),
		chPort(),
		envOrDefault("CLICKHOUSE_USER", "default"),
		envOrDefault("CLICKHOUSE_PASSWORD", ""),
	)

	cfgPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func setupTestDB(t *testing.T) {
	t.Helper()
	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()

	ctx := context.Background()
	if err := c.Exec(ctx, "CREATE DATABASE IF NOT EXISTS test_e2e"); err != nil {
		t.Fatalf("create database: %v", err)
	}
	if err := c.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS test_e2e.access_log (
			RemoteAddr    String,
			RemoteUser    String,
			TimeLocal     DateTime,
			Request       String,
			Status        Int32,
			BytesSent     Int64,
			HttpReferer   String,
			HttpUserAgent String
		) ENGINE = MergeTree()
		ORDER BY TimeLocal
	`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := c.Exec(ctx, "TRUNCATE TABLE test_e2e.access_log"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

func teardownTestDB(t *testing.T) {
	t.Helper()
	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS test_e2e")
}

func queryCount(t *testing.T) uint64 {
	t.Helper()
	c, err := clickhouse.Open(testConnOpts("test_e2e"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_e2e.access_log").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	return count
}

var testLogLines = `192.168.1.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /index.html HTTP/1.0" 200 2326 "https://example.com" "Mozilla/5.0"
10.0.0.1 - - [10/Oct/2000:13:55:37 -0700] "POST /form HTTP/1.1" 301 512 "-" "curl/7.68.0"
172.16.0.1 - admin [10/Oct/2000:13:55:38 -0700] "DELETE /api/v1/users HTTP/1.1" 204 0 "-" "Python/3.11"
`

func TestIntegrationOnce(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)

	// Write test log file.
	logFile := filepath.Join(t.TempDir(), "access.log")
	if err := os.WriteFile(logFile, []byte(testLogLines), 0644); err != nil {
		t.Fatal(err)
	}

	cfgPath := writeTestConfig(t, logFile)

	cmd := exec.Command(bin, "-once", "-config_path", cfgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("binary -once exited with error: %v", err)
	}

	count := queryCount(t)
	if count != 3 {
		t.Errorf("expected 3 rows after -once, got %d", count)
	}
}

func TestIntegrationStdin(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	cfgPath := writeTestConfig(t, "/dev/null")

	cmd := exec.Command(bin, "-stdin", "-config_path", cfgPath)
	cmd.Stdin = bytes.NewBufferString(testLogLines)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("binary -stdin exited with error: %v", err)
	}

	count := queryCount(t)
	if count != 3 {
		t.Errorf("expected 3 rows after -stdin, got %d", count)
	}
}

func TestIntegrationCheck(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)

	logFile := filepath.Join(t.TempDir(), "access.log")
	if err := os.WriteFile(logFile, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	cfgPath := writeTestConfig(t, logFile)

	var stdout bytes.Buffer
	cmd := exec.Command(bin, "-check", "-config_path", cfgPath)
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("binary -check exited with error: %v\noutput: %s", err, stdout.String())
	}

	output := stdout.String()
	if !strings.Contains(output, "All checks passed") {
		t.Errorf("expected 'All checks passed' in output, got:\n%s", output)
	}
}

func TestIntegrationCheckBadConfig(t *testing.T) {
	bin := buildBinary(t)

	// Config pointing to a non-existent ClickHouse.
	cfg := `settings:
  interval: 1
  log_path: /dev/null
clickhouse:
  db: nonexistent
  table: nonexistent
  host: 127.0.0.1
  port: "19999"
  credentials:
    user: default
    password: ""
  columns:
    RemoteAddr: remote_addr
nginx:
  log_type: main
  log_format: '$remote_addr'
`
	cfgPath := filepath.Join(t.TempDir(), "bad-config.yml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "-check", "-config_path", cfgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected -check to fail with bad config, but it succeeded")
	}
}

// TestIntegrationTail covers the default mode: follow the log file, flush on
// the interval, serve health and metrics, and stop cleanly on SIGTERM.
func TestIntegrationTail(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	logFile := filepath.Join(t.TempDir(), "access.log")
	if err := os.WriteFile(logFile, []byte(testLogLines), 0644); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeTestConfigWith(t, logFile, `  filters:
    - expr: 'status == 301'
      action: drop
  circuit_breaker:
    enabled: true
    threshold: 5
    cooldown_secs: 1`)

	cmd := exec.Command(bin, "-config_path", cfgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	waitForCount(t, 2) // one of the three lines is filtered out

	// Lines appended while running are picked up too.
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(testLogLines); err != nil {
		t.Fatal(err)
	}
	f.Close()
	waitForCount(t, 4)

	if status, body := httpGet(t, "http://localhost:2112/healthz"); status != http.StatusOK {
		t.Errorf("healthz: got %d %s, want 200", status, body)
	}
	// The counters are updated just after the rows become visible.
	missing := []string{
		"nginx_clickhouse_lines_read_total 6",
		"nginx_clickhouse_lines_processed_total 4",
		"nginx_clickhouse_lines_filtered_total 2",
		"nginx_clickhouse_clickhouse_up 1",
	}
	for deadline := time.Now().Add(5 * time.Second); len(missing) > 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, metrics := httpGet(t, "http://localhost:2112/metrics")
		missing = slices.DeleteFunc(missing, func(want string) bool {
			return strings.Contains(metrics, want+"\n")
		})
	}
	if len(missing) > 0 {
		t.Errorf("missing metrics: %q", missing)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit after SIGTERM: %v", err)
	}
}

// TestIntegrationDiskBufferRecovery checks that lines read while ClickHouse is
// down stay in the disk buffer and are saved by the next run.
func TestIntegrationDiskBufferRecovery(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	settings := fmt.Sprintf(`  retry:
    max_retries: 1
  circuit_breaker:
    enabled: true
    threshold: 1
    cooldown_secs: 60
  buffer:
    type: disk
    disk_path: %s`, t.TempDir())

	run := func(port, input string) error {
		cmd := exec.Command(bin, "-stdin", "-config_path", writeTestConfigWith(t, "/dev/null", settings))
		// The environment overrides the config file, and CI sets this variable.
		cmd.Env = append(os.Environ(), "CLICKHOUSE_PORT="+port)
		cmd.Stdin = strings.NewReader(input)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	// Nothing listens on this port. The second run finds the lines of the first
	// one and must keep them too.
	for _, input := range []string{testLogLines, ""} {
		if err := run("19999", input); err == nil {
			t.Error("exit status 0 although no line was saved")
		}
	}
	if count := queryCount(t); count != 0 {
		t.Fatalf("got %d rows while ClickHouse was unreachable, want 0", count)
	}
	if err := run(chPort(), ""); err != nil {
		t.Errorf("run after recovery: %v", err)
	}
	if count := queryCount(t); count != 3 {
		t.Errorf("got %d rows after recovery, want 3", count)
	}

	// Recovered lines must not hide that nothing in the new input was usable.
	if err := run("19999", testLogLines); err == nil {
		t.Error("exit status 0 although no line was saved")
	}
	if err := run(chPort(), "not a log line\n"); err == nil {
		t.Error("exit status 0 although no line of the input was usable")
	}
	if count := queryCount(t); count != 6 {
		t.Errorf("got %d rows after the second recovery, want 6", count)
	}
}

// startService runs the binary in tail mode. CLICKHOUSE_PORT overrides the config
// file, because CI sets it.
func startService(t *testing.T, cfgPath, port string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(buildBinary(t), "-config_path", cfgPath)
	cmd.Env = append(os.Environ(), "CLICKHOUSE_PORT="+port)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	return cmd
}

func stopService(t *testing.T, cmd *exec.Cmd, sig syscall.Signal) {
	t.Helper()
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil && sig != syscall.SIGKILL {
		t.Errorf("exit after %v: %v", sig, err)
	}
}

func appendLines(t *testing.T, path, lines string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(lines); err != nil {
		t.Fatal(err)
	}
}

// linesOfMinute returns testLogLines with another time. Files are told apart by
// their content, and in real logs the time differs.
func linesOfMinute(minute int) string {
	return strings.ReplaceAll(testLogLines, ":13:55:", fmt.Sprintf(":13:%02d:", minute))
}

// TestIntegrationRestart checks that each line is stored once although the
// service stops, is killed while ClickHouse is down, and misses a log rotation.
func TestIntegrationRestart(t *testing.T) {
	for _, bufferType := range []string{"memory", "disk"} {
		t.Run(bufferType, func(t *testing.T) {
			setupTestDB(t)
			defer teardownTestDB(t)

			logFile := filepath.Join(t.TempDir(), "access.log")
			appendLines(t, logFile, linesOfMinute(1))
			state := t.TempDir()
			settings := "  checkpoint_path: " + filepath.Join(state, "checkpoint.json")
			if bufferType == "disk" { // has a checkpoint by default
				settings = "  buffer:\n    type: disk\n    disk_path: " + state
			}
			cfgPath := writeTestConfigWith(t, logFile, settings)

			cmd := startService(t, cfgPath, chPort())
			waitForCount(t, 3)
			stopService(t, cmd, syscall.SIGTERM)

			// Killed while it retries to save these lines.
			appendLines(t, logFile, linesOfMinute(2))
			cmd = startService(t, cfgPath, "19999")
			time.Sleep(1500 * time.Millisecond)
			stopService(t, cmd, syscall.SIGKILL)

			appendLines(t, logFile, linesOfMinute(3))
			if err := os.Rename(logFile, logFile+".1"); err != nil {
				t.Fatal(err)
			}
			appendLines(t, logFile, linesOfMinute(4))

			cmd = startService(t, cfgPath, chPort())
			waitForCount(t, 12)
			stopService(t, cmd, syscall.SIGTERM)

			// Nothing new: nothing may be stored.
			cmd = startService(t, cfgPath, chPort())
			time.Sleep(1500 * time.Millisecond)
			stopService(t, cmd, syscall.SIGTERM)
			if count := queryCount(t); count != 12 {
				t.Errorf("got %d rows after another restart, want 12", count)
			}
		})
	}
}

// TestIntegrationParseBadConfig checks that -parse fails for a config that the
// service would not start with, although the lines are fine.
func TestIntegrationParseBadConfig(t *testing.T) {
	for old, new := range map[string]string{
		"  columns:":       "  colums:",                // unknown key, so no columns
		"  log_type: main": "  log_type: main\n  x: 1", // only an unknown key
	} {
		cfgPath := writeTestConfig(t, "/dev/null")
		replaceInFile(t, cfgPath, old, new)
		cmd := exec.Command(buildBinary(t), "-parse", "-config_path", cfgPath)
		cmd.Stdin = strings.NewReader(testLogLines)
		if out, err := cmd.Output(); err == nil || strings.Count(string(out), "\n") != 3 {
			t.Errorf("%q: got error %v and output %s, want a failure and 3 lines", new, err, out)
		}
	}
}

// TestIntegrationStopWhilePaused checks that lines are not lost if the service
// stops while its buffer is full and ClickHouse is down.
func TestIntegrationStopWhilePaused(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	logFile := filepath.Join(t.TempDir(), "access.log")
	appendLines(t, logFile, linesOfMinute(1)+linesOfMinute(2))
	cfgPath := writeTestConfigWith(t, logFile, "  checkpoint_path: "+filepath.Join(t.TempDir(), "checkpoint.json")+
		"\n  retry:\n    max_retries: 1")
	replaceInFile(t, cfgPath, "max_buffer_size: 100", "max_buffer_size: 2")

	cmd := startService(t, cfgPath, "19999")
	time.Sleep(1500 * time.Millisecond)
	stopService(t, cmd, syscall.SIGTERM)

	cmd = startService(t, cfgPath, chPort())
	waitForCount(t, 6)
	stopService(t, cmd, syscall.SIGTERM)
	if count := queryCount(t); count != 6 {
		t.Errorf("got %d rows, want 6", count)
	}
}

// TestIntegrationImportFromServiceBuffer checks that an import that saves the
// lines a service left in its buffer also moves the position of the service, and
// that the start position with seek_from_end survives a restart before any save.
func TestIntegrationImportFromServiceBuffer(t *testing.T) {
	for _, mode := range []string{"-stdin", "-once"} {
		t.Run(mode, func(t *testing.T) { testImportFromServiceBuffer(t, mode) })
	}
}

func testImportFromServiceBuffer(t *testing.T, mode string) {
	setupTestDB(t)
	defer teardownTestDB(t)

	dir := t.TempDir()
	logFile := filepath.Join(dir, "access.log")
	appendLines(t, logFile, linesOfMinute(1))
	cfgPath := writeTestConfigWith(t, logFile, "  seek_from_end: true\n  buffer:\n    type: disk\n    disk_path: "+t.TempDir())

	// Nothing to read yet. The lines logged before the next start must be read.
	cmd := startService(t, cfgPath, "19999")
	time.Sleep(time.Second)
	stopService(t, cmd, syscall.SIGKILL)
	appendLines(t, logFile, linesOfMinute(2))

	cmd = startService(t, cfgPath, "19999")
	time.Sleep(1500 * time.Millisecond)
	stopService(t, cmd, syscall.SIGKILL)

	other := filepath.Join(dir, "other")
	appendLines(t, other, linesOfMinute(3))
	importCmd := exec.Command(buildBinary(t), mode, "-config_path", cfgPath)
	input, err := os.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	importCmd.Stdin = input
	importCmd.Env = append(os.Environ(), "CLICKHOUSE_PORT="+chPort())
	if mode == "-once" { // imports a file other than the service's log
		importCmd.Env = append(importCmd.Env, "LOG_PATH="+other)
	}
	if out, err := importCmd.CombinedOutput(); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if count := queryCount(t); count != 6 {
		t.Fatalf("got %d rows after the import, want 6", count)
	}

	appendLines(t, logFile, linesOfMinute(4))
	cmd = startService(t, cfgPath, chPort())
	waitForCount(t, 9)
	time.Sleep(1200 * time.Millisecond)
	stopService(t, cmd, syscall.SIGTERM)
	if count := queryCount(t); count != 9 {
		t.Errorf("got %d rows, want 9", count)
	}
}

// TestIntegrationHealthWithoutTraffic checks that the service is ready before
// the first line arrives, and alive while ClickHouse is down.
func TestIntegrationHealthWithoutTraffic(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	for _, tt := range []struct {
		port string
		want int
	}{{chPort(), http.StatusOK}, {"19999", http.StatusServiceUnavailable}} {
		cmd := startService(t, writeTestConfig(t, "/dev/null"), tt.port)
		var err error
		for range 50 {
			var resp *http.Response
			if resp, err = http.Get("http://localhost:2112/livez"); err == nil {
				resp.Body.Close()
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := httpGet(t, "http://localhost:2112/livez"); status != http.StatusOK {
			t.Errorf("port %s: livez: got %d, want 200", tt.port, status)
		}
		if status, body := httpGet(t, "http://localhost:2112/healthz"); status != tt.want {
			t.Errorf("port %s: healthz: got %d %s, want %d", tt.port, status, body, tt.want)
		}
		stopService(t, cmd, syscall.SIGTERM)
	}
}

// TestIntegrationOnceNextToService checks that an import works while the
// service uses the metrics port, and that stored times don't depend on the time
// zone the import runs in.
func TestIntegrationOnceNextToService(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	logFile := filepath.Join(t.TempDir(), "access.log")
	if err := os.WriteFile(logFile, []byte(testLogLines), 0644); err != nil {
		t.Fatal(err)
	}
	service, err := net.Listen("tcp", ":2112")
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	cmd := exec.Command(bin, "-once", "-config_path", writeTestConfig(t, logFile))
	cmd.Env = append(os.Environ(), "TZ=Asia/Tokyo")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	c, err := clickhouse.Open(testConnOpts("test_e2e"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var rows uint64
	var first uint32
	if err := c.QueryRow(context.Background(), "SELECT count(), toUnixTimestamp(min(TimeLocal)) FROM access_log").Scan(&rows, &first); err != nil {
		t.Fatal(err)
	}
	// 10/Oct/2000:13:55:36 -0700
	if want := uint32(971211336); rows != 3 || first != want {
		t.Errorf("got %d rows starting at %d, want 3 starting at %d", rows, first, want)
	}
}

// TestIntegrationOnceInterrupted stops an import before the end of its input.
// A named pipe that stays open keeps the import waiting for more lines.
func TestIntegrationOnceInterrupted(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	pipe := filepath.Join(t.TempDir(), "access.log")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	// Opened for reading too, so that opening doesn't wait for the import.
	w, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteString(testLogLines); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "-once", "-config_path", writeTestConfig(t, pipe))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitForCount(t, 3)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("got %v, want exit status 1", err)
	}
}

// TestIntegrationImportLosesLines covers imports that save some lines but can't
// keep the others.
func TestIntegrationImportLosesLines(t *testing.T) {
	bin := buildBinary(t)
	firstLine, _, _ := strings.Cut(testLogLines, "\n")
	tests := []struct {
		name, input, buffer, unsaved string
	}{
		// The limit has room for the first line only.
		{"disk buffer full", testLogLines, "    max_disk_bytes: 150", `"unsaved":2`},
		// Lines over 1 MB end the input.
		{"line too long", firstLine + "\n" + strings.Repeat("x", 1<<20+1) + "\n" + testLogLines, "", `"unsaved":0`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupTestDB(t)
			defer teardownTestDB(t)

			settings := fmt.Sprintf("  buffer:\n    type: disk\n    disk_path: %s\n%s", t.TempDir(), tt.buffer)
			cmd := exec.Command(bin, "-stdin", "-config_path", writeTestConfigWith(t, "/dev/null", settings))
			cmd.Stdin = strings.NewReader(tt.input)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() != 1 {
				t.Errorf("got %v, want exit status 1", err)
			}
			for _, want := range []string{"import finished", `"saved":1`, tt.unsaved} {
				if !strings.Contains(string(out), want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
			if count := queryCount(t); count != 1 {
				t.Errorf("got %d rows, want 1", count)
			}
		})
	}
}

// TestIntegrationImportRefused covers setups where an import would lose lines
// or report rows that were never written.
func TestIntegrationImportRefused(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	dir := t.TempDir()
	service, err := buffer.NewDiskBuffer(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if err := service.Write("a line of the service", checkpoint.Position{}); err != nil {
		t.Fatal(err)
	}
	shared := writeTestConfigWith(t, "/dev/null", "  buffer:\n    type: disk\n    disk_path: "+dir)
	noColumns := writeTestConfig(t, "/dev/null")
	replaceInFile(t, noColumns, "  columns:", "  colums:")

	for _, tt := range []struct{ name, cfg, want string }{
		{"disk buffer in use", shared, "another process is using this directory"},
		{"no columns", noColumns, "clickhouse.columns is empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(bin, "-stdin", "-config_path", tt.cfg)
			cmd.Stdin = strings.NewReader(testLogLines)
			out, _ := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), tt.want) {
				t.Errorf("exit status %d, want 1 and %q in:\n%s", cmd.ProcessState.ExitCode(), tt.want, out)
			}
		})
	}
	if batch, err := service.Take(); err != nil || batch == nil || len(batch.Lines) != 1 {
		t.Errorf("service buffer: got %+v, err=%v, want 1 line", batch, err)
	}
}

// TestIntegrationStdinStopped stops a busy stream. That is a normal end, so no
// line that was read may be lost or reported as unsaved.
func TestIntegrationStdinStopped(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cmd := exec.Command(buildBinary(t), "-stdin", "-config_path", writeTestConfig(t, "/dev/null"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	go func() {
		for {
			if _, err := io.WriteString(stdin, testLogLines); err != nil {
				return
			}
		}
	}()
	for deadline := time.Now().Add(20 * time.Second); queryCount(t) < 100; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("rows were not saved in time")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit after SIGTERM: %v", err)
	}
	if !strings.Contains(out.String(), `"unsaved":0`) {
		t.Error("the summary doesn't report 0 unsaved lines")
	}
}

// replaceInFile swaps old for new in a config written by writeTestConfig.
func replaceInFile(t *testing.T, path, old, new string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%q not found in %s", old, path)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), old, new, 1)), 0644); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationJSONAsyncInsert loads a JSON log through ClickHouse async
// inserts, with an enrichment that is resolved at startup.
func TestIntegrationJSONAsyncInsert(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	bin := buildBinary(t)
	logFile := filepath.Join(t.TempDir(), "access.json")
	logs := `{"remote_addr":"192.0.2.1","time_local":"10/Oct/2026:13:55:36 +0000","request":"GET / HTTP/1.1","status":"200","bytes_sent":"10"}
not json
{"remote_addr":"192.0.2.2","time_local":"10/Oct/2026:13:55:37 +0000","request":"GET /x HTTP/1.1","status":"404","bytes_sent":"-"}
`
	if err := os.WriteFile(logFile, []byte(logs), 0644); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeTestConfigWith(t, logFile, "  enrichments:\n    hostname: auto")
	replaceInFile(t, cfgPath, "nginx:\n", "  use_server_side_batching: true\nnginx:\n  log_format_type: json\n")
	replaceInFile(t, cfgPath, "RemoteUser: remote_user", "RemoteUser: _hostname")

	cmd := exec.Command(bin, "-once", "-config_path", cfgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}

	c, err := clickhouse.Open(testConnOpts("test_e2e"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	var rows, onHost, bytesSent uint64
	if err := c.QueryRow(context.Background(), "SELECT count(), countIf(RemoteUser = ?), toUInt64(sum(BytesSent)) FROM access_log", host).Scan(&rows, &onHost, &bytesSent); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || onHost != 2 || bytesSent != 10 {
		t.Errorf("got %d rows, %d with this hostname, %d bytes; want 2, 2, 10", rows, onHost, bytesSent)
	}
}

// TestIntegrationCheckReportsProblems checks that -check names what is wrong
// and exits with an error.
func TestIntegrationCheckReportsProblems(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)
	bin := buildBinary(t)

	tests := []struct {
		name, old, new string
		want           []string
	}{
		{"unknown column", "RemoteAddr: remote_addr", "NoSuchColumn: remote_addr", []string{"NoSuchColumn", "Filters: 1 rules compiled"}},
		{"unknown table", "table: access_log", "table: no_such_table", []string{`table "test_e2e.no_such_table" not found`}},
		{"misspelled key", "max_buffer_size:", "max_bufer_size:", []string{"✗ Config:", "max_bufer_size"}},
		{"missing log file", "log_path: /dev/null", "log_path: /nonexistent/access.log", []string{"✗ Log file: /nonexistent/access.log"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgPath := writeTestConfigWith(t, "/dev/null", "  filters:\n    - expr: 'status == 200'\n      action: drop")
			replaceInFile(t, cfgPath, tt.old, tt.new)

			out, err := exec.Command(bin, "-check", "-config_path", cfgPath).Output()
			if err == nil {
				t.Error("-check succeeded, want an error")
			}
			for _, want := range tt.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
		})
	}
}

// TestIntegrationParse checks the -parse exit code, and that it works without
// ClickHouse.
func TestIntegrationParse(t *testing.T) {
	bin := buildBinary(t)
	cfgPath := writeTestConfig(t, "/dev/null")

	for _, tt := range []struct {
		name, input string
		ok          bool
	}{
		{"valid lines", testLogLines, true},
		{"unparseable line", "garbage\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(bin, "-parse", "-config_path", cfgPath)
			cmd.Env = append(os.Environ(), "CLICKHOUSE_PORT=19999") // nothing listens here
			cmd.Stdin = strings.NewReader(tt.input)
			out, err := cmd.Output()
			if (err == nil) != tt.ok {
				t.Errorf("got error %v, want success=%v", err, tt.ok)
			}
			if got, want := strings.Count(string(out), "\n"), strings.Count(tt.input, "\n"); got != want {
				t.Errorf("got %d output lines, want %d:\n%s", got, want, out)
			}
		})
	}
}

func waitForCount(t *testing.T, want uint64) {
	t.Helper()
	var got uint64
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if got = queryCount(t); got == want {
			return
		}
	}
	t.Fatalf("got %d rows, want %d", got, want)
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}
