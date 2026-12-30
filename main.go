// Command nginx-clickhouse tails NGINX access logs and batch-inserts parsed
// entries into ClickHouse.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/papertrail/go-tail/follower"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"

	"github.com/mintance/nginx-clickhouse/buffer"
	"github.com/mintance/nginx-clickhouse/circuitbreaker"
	"github.com/mintance/nginx-clickhouse/clickhouse"
	configParser "github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/filter"
	"github.com/mintance/nginx-clickhouse/nginx"
)

const defaultMaxBufferSize = 10000

var (
	checkMode bool
	onceMode  bool
	stdinMode bool
	parseMode bool
)

// flushMu lets only one flush run at a time and guards totals. Without it, a
// shutdown could find the buffer empty and exit while another flush still holds
// the lines.
var (
	flushMu sync.Mutex
	totals  lineTotals
)

// lineTotals counts what happened to the lines read. Lines of a failed save go
// back to the buffer, so they are not counted until a later flush settles them.
type lineTotals struct {
	saved, rejected, parseErrors, filtered int
	dropped                                int  // lost because the buffer was full or failing
	readErrors                             int  // the input ended early
	recovered                              int  // lines of a previous run that are counted here too
	bufferFailed                           bool // the last read of the buffer failed
}

// importOK reports whether an import worked, given the lines left in the
// buffer. Some rejected or unparseable lines among good ones are fine: a retry
// would import the good ones twice.
func (t lineTotals) importOK(buffered int) bool {
	if t.bufferFailed || buffered+t.dropped+t.readErrors > 0 {
		return false
	}
	return t.saved+t.filtered > t.recovered || t.rejected+t.parseErrors == 0
}

func init() {
	flag.BoolVar(&checkMode, "check", false, "Validate config and ClickHouse connectivity, then exit.")
	flag.BoolVar(&onceMode, "once", false, "Read the log file from start to end, flush, and exit.")
	flag.BoolVar(&stdinMode, "stdin", false, "Read log lines from stdin instead of a file.")
	flag.BoolVar(&parseMode, "parse", false, "Parse log lines from stdin, print fields, column values, and filter decisions as JSON, then exit. Does not connect to ClickHouse.")
}

var (
	linesProcessed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_lines_processed_total",
		Help: "The total number of processed log lines",
	})
	linesNotProcessed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_lines_not_processed_total",
		Help: "The total number of log lines which were not processed",
	})
	linesRead = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_lines_read_total",
		Help: "Total lines read from the log file",
	})
	parseErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_parse_errors_total",
		Help: "Total lines that failed to parse",
	})

	bufferSize = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "nginx_clickhouse_buffer_size",
		Help: "Current number of lines in the buffer",
	})
	clickhouseUp = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "nginx_clickhouse_clickhouse_up",
		Help: "Whether ClickHouse is reachable (1=up, 0=down)",
	})

	flushDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "nginx_clickhouse_flush_duration_seconds",
		Help:    "Time spent flushing a batch (parse + save)",
		Buckets: prometheus.DefBuckets,
	})
	batchSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "nginx_clickhouse_batch_size",
		Help:    "Number of log entries per flush",
		Buckets: []float64{10, 50, 100, 500, 1000, 5000, 10000},
	})

	cbState = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "nginx_clickhouse_circuit_breaker_state",
		Help: "Circuit breaker state (0=closed, 1=open, 2=half-open)",
	})
	cbRejections = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_circuit_breaker_rejections_total",
		Help: "Total flushes rejected by circuit breaker",
	})

	linesFiltered = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_lines_filtered_total",
		Help: "Total log entries dropped by filter rules",
	})
)

func main() {
	logrus.SetFormatter(&logrus.JSONFormatter{})

	cfg := configParser.Read()
	cfg.SetEnvVariables()

	// Resolve "auto" hostname enrichment.
	if cfg.Settings.Enrichments.Hostname == "auto" {
		h, err := os.Hostname()
		if err != nil {
			logrus.WithError(err).Warn("failed to resolve hostname for enrichment")
		} else {
			cfg.Settings.Enrichments.Hostname = h
		}
	}

	if cfg.Settings.MaxBufferSize == 0 {
		cfg.Settings.MaxBufferSize = defaultMaxBufferSize
	}

	var parser *nginx.Parser
	if cfg.Nginx.LogFormatType != "json" {
		var err error
		parser, err = nginx.NewParser(cfg)
		if err != nil {
			logrus.Fatal("can't parse nginx log format: ", err)
		}
	}

	// Compile filter rules.
	var filterChain *filter.Chain
	if len(cfg.Settings.Filters) > 0 {
		// Collect field names from column mappings (excluding enrichment fields).
		var fields []string
		for _, source := range cfg.ClickHouse.Columns {
			if !strings.HasPrefix(source, "_") {
				fields = append(fields, source)
			}
		}

		var err error
		filterChain, err = filter.NewChain(cfg.Settings.Filters, fields)
		if err != nil {
			logrus.Fatal("invalid filter rules: ", err)
		}
		logrus.WithField("rules", len(cfg.Settings.Filters)).Info("filter rules compiled")
	}

	if parseMode {
		if !runParse(cfg, parser, filterChain, os.Stdin, os.Stdout) {
			os.Exit(1)
		}
		return
	}

	if cfg.ClickHouse.UseServerSideBatching {
		logrus.Info("server-side batching enabled (async_insert=1, wait_for_async_insert=1)")
		if cfg.Settings.Buffer.Type == "disk" {
			logrus.Warn("disk buffer is redundant with server-side batching; ClickHouse handles durability via async inserts")
		}
	}

	client := clickhouse.NewClient(cfg)

	if checkMode {
		runCheck(cfg, parser, client)
		return
	}

	// Without columns, nothing is inserted, but every line would count as saved.
	if len(cfg.ClickHouse.Columns) == 0 {
		logrus.Fatal("no columns configured: clickhouse.columns is empty")
	}

	// Create buffer based on config.
	var buf buffer.Buffer
	switch cfg.Settings.Buffer.Type {
	case "disk":
		diskBuf, err := buffer.NewDiskBuffer(cfg.Settings.Buffer.DiskPath, cfg.Settings.Buffer.MaxDiskBytes)
		if err != nil {
			logrus.WithError(err).Fatal("can't create disk buffer")
		}
		buf = diskBuf
		logrus.WithField("path", cfg.Settings.Buffer.DiskPath).Info("using disk buffer")
	default:
		buf = buffer.NewMemoryBuffer(cfg.Settings.MaxBufferSize)
		logrus.Info("using memory buffer")
	}

	// Create circuit breaker if enabled.
	var cb *circuitbreaker.CircuitBreaker
	if cfg.Settings.CircuitBreaker.Enabled {
		threshold := cfg.Settings.CircuitBreaker.Threshold
		if threshold == 0 {
			threshold = 5
		}
		cooldown := time.Duration(cfg.Settings.CircuitBreaker.CooldownSecs) * time.Second
		if cooldown == 0 {
			cooldown = 60 * time.Second
		}
		cb = circuitbreaker.New(threshold, cooldown)
		logrus.WithFields(logrus.Fields{
			"threshold": threshold,
			"cooldown":  cooldown,
		}).Info("circuit breaker enabled")
	}

	// Bind before serving so a port conflict is handled by the active mode.
	listener, err := net.Listen("tcp", ":2112")
	if err != nil {
		if onceMode || stdinMode {
			logrus.WithError(err).Warn("metrics server unavailable")
		} else {
			logrus.WithError(err).Fatal("metrics server failed")
		}
	} else {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			if client.Healthy() {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("ok"))
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte("clickhouse unreachable"))
			}
		})
		go func() {
			if err := http.Serve(listener, mux); err != nil {
				logrus.WithError(err).Error("metrics server failed")
			}
		}()
	}

	// Determine the line source based on flags.
	// Priority: -stdin > -once > tail (continuous).
	lines := openLineSource(cfg)

	stop := make(chan struct{})
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-sigCh
		logrus.WithField("signal", sig.String()).Info("received shutdown signal")
		close(stop)
	}()

	// Lines left in the disk buffer by a previous run. They don't count for
	// this import: they would hide that none of its own lines were usable.
	if recovered := buf.Len(); recovered > 0 {
		logrus.WithField("lines", recovered).Info("replaying recovered log lines")
		flush(buf, parser, client, cb, filterChain)
		flushMu.Lock()
		totals.saved, totals.rejected, totals.parseErrors, totals.filtered = 0, 0, 0, 0
		// If they could not be saved now, a later flush counts them.
		totals.recovered = buf.Len()
		flushMu.Unlock()
	}

	// Started after the replay, so that it can't take the recovered lines first.
	go flushLoop(cfg, buf, parser, client, cb, filterChain)

	// Read until the input ends or a signal arrives. In tail mode the input
	// never ends. Reading must stop before the last flush, or lines that arrive
	// during that flush would be lost.
	for reading := true; reading; {
		select {
		case <-stop:
			reading = false
			if onceMode && !stdinMode {
				// The rest of the file was not read. Stopping -stdin is normal:
				// it can be an endless stream.
				flushMu.Lock()
				totals.readErrors++
				flushMu.Unlock()
			}
		case line, ok := <-lines:
			if !ok {
				reading = false
				break
			}
			linesRead.Inc()
			line = strings.TrimSpace(line)
			if err := buf.Write(line); err != nil {
				logrus.WithError(err).Warn("buffer write failed, line dropped")
				linesNotProcessed.Inc()
				flushMu.Lock()
				totals.dropped++
				flushMu.Unlock()
				continue
			}
			bufferSize.Set(float64(buf.Len()))
			if buf.Len() >= cfg.Settings.MaxBufferSize {
				flush(buf, parser, client, cb, filterChain)
			}
		}
	}

	// Held until the process exits, so that the periodic flush can't take lines
	// out of the buffer after this one.
	flushMu.Lock()
	flushLocked(buf, parser, client, cb, filterChain)
	exitCode := 0
	if onceMode || stdinMode {
		buffered := buf.Len()
		fields := logrus.Fields{
			"saved":        totals.saved,
			"rejected":     totals.rejected,
			"parse_errors": totals.parseErrors,
			"filtered":     totals.filtered,
			"unsaved":      buffered + totals.dropped,
		}
		if totals.recovered > 0 {
			fields["recovered"] = totals.recovered
		}
		logrus.WithFields(fields).Info("import finished")
		if !totals.importOK(buffered) {
			exitCode = 1
		}
	}
	client.Close()
	if closer, ok := buf.(io.Closer); ok {
		closer.Close()
	}
	logrus.Info("shutdown complete")
	os.Exit(exitCode)
}

// openLineSource returns a channel of log lines based on the active input mode.
func openLineSource(cfg *configParser.Config) <-chan string {
	if stdinMode {
		if onceMode {
			logrus.Warn("-stdin and -once both set; using -stdin")
		}
		logrus.Info("reading from stdin")
		return scanLines(os.Stdin)
	}

	if onceMode {
		logrus.WithField("path", cfg.Settings.LogPath).Info("reading file once")
		f, err := os.Open(cfg.Settings.LogPath)
		if err != nil {
			logrus.Fatal("can't open log file: ", err)
		}
		return scanLines(f)
	}

	// Default: tail mode (continuous).
	logrus.WithField("path", cfg.Settings.LogPath).Info("tailing log file")

	whence := io.SeekStart
	if cfg.Settings.SeekFromEnd {
		whence = io.SeekEnd
	}

	t, err := follower.New(cfg.Settings.LogPath, follower.Config{
		Whence: whence,
		Offset: 0,
		Reopen: true,
	})
	if err != nil {
		logrus.Fatal("can't tail log file: ", err)
	}

	ch := make(chan string)
	go func() {
		defer close(ch)
		for line := range t.Lines() {
			ch <- line.String()
		}
	}()
	return ch
}

// scanLines reads lines from r and sends them on the returned channel.
// The channel is closed when r reaches EOF or encounters an error.
func scanLines(r io.Reader) <-chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		if closer, ok := r.(io.Closer); ok && r != os.Stdin {
			defer closer.Close()
		}
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // max 1MB per line
		for scanner.Scan() {
			ch <- scanner.Text()
		}
		if err := scanner.Err(); err != nil {
			logrus.WithError(err).Error("error reading input")
			flushMu.Lock()
			totals.readErrors++
			flushMu.Unlock()
		}
	}()
	return ch
}

// flushLoop periodically flushes buffered log lines to ClickHouse.
func flushLoop(cfg *configParser.Config, buf buffer.Buffer, parser *nginx.Parser, client *clickhouse.Client, cb *circuitbreaker.CircuitBreaker, fc *filter.Chain) {
	interval := time.Duration(cfg.Settings.Interval) * time.Second
	for {
		time.Sleep(interval)
		flush(buf, parser, client, cb, fc)
	}
}

// flush drains the log buffer and saves entries to ClickHouse.
func flush(buf buffer.Buffer, parser *nginx.Parser, client *clickhouse.Client, cb *circuitbreaker.CircuitBreaker, fc *filter.Chain) {
	flushMu.Lock()
	defer flushMu.Unlock()
	flushLocked(buf, parser, client, cb, fc)
}

// flushLocked is flush for callers that hold flushMu.
func flushLocked(buf buffer.Buffer, parser *nginx.Parser, client *clickhouse.Client, cb *circuitbreaker.CircuitBreaker, fc *filter.Chain) {
	// Circuit breaker check BEFORE draining the buffer to avoid data loss.
	if cb != nil && !cb.Allow() {
		logrus.Warn("circuit breaker open, skipping flush")
		cbRejections.Inc()
		return
	}

	lines, err := buf.ReadAll()
	totals.bufferFailed = err != nil
	if err != nil {
		logrus.WithError(err).Error("buffer read failed")
		return
	}
	if len(lines) == 0 {
		return
	}
	bufferSize.Set(0)

	start := time.Now()

	logrus.WithField("entries", len(lines)).Info("preparing to save log entries")

	var entries []nginx.LogEntry
	if parser != nil {
		entries = nginx.ParseLogs(parser, lines)
	} else {
		entries = nginx.ParseJSONLogs(lines)
	}

	parseErrs := float64(len(lines) - len(entries))
	if parseErrs > 0 {
		parseErrors.Add(parseErrs)
	}

	if fc != nil {
		before := len(entries)
		entries = fc.Apply(entries)
		if dropped := before - len(entries); dropped > 0 {
			linesFiltered.Add(float64(dropped))
			logrus.WithFields(logrus.Fields{
				"before": before,
				"after":  len(entries),
			}).Debug("filter applied")
		}
	}

	batchSize.Observe(float64(len(entries)))

	if len(entries) == 0 {
		totals.parseErrors += int(parseErrs)
		totals.filtered += len(lines) - int(parseErrs)
		logrus.Debug("all entries filtered, skipping save")
		return
	}

	rejected, err := client.Save(entries)
	if rejected > 0 {
		linesNotProcessed.Add(float64(rejected))
	}
	if err != nil {
		logrus.WithError(err).Error("can't save logs")
		linesNotProcessed.Add(float64(len(entries) - rejected))
		clickhouseUp.Set(0)
		if cb != nil {
			cb.RecordFailure()
			updateCBState(cb)
		}

		// Write lines back into the buffer so they can be retried next flush.
		for _, line := range lines {
			if writeErr := buf.Write(line); writeErr != nil {
				logrus.WithError(writeErr).Warn("failed to re-buffer line after save failure")
				totals.dropped++
			}
		}
		bufferSize.Set(float64(buf.Len()))
	} else {
		saved := len(entries) - rejected
		totals.saved += saved
		totals.rejected += rejected
		totals.parseErrors += int(parseErrs)
		totals.filtered += len(lines) - int(parseErrs) - len(entries)
		fields := logrus.Fields{"entries": saved}
		if rejected > 0 {
			fields["rejected"] = rejected
		}
		logrus.WithFields(fields).Info("saved log entries")
		linesProcessed.Add(float64(saved))
		clickhouseUp.Set(1)
		if cb != nil {
			cb.RecordSuccess()
			updateCBState(cb)
		}
	}

	flushDuration.Observe(time.Since(start).Seconds())
}

// updateCBState sets the circuit breaker Prometheus gauge based on the
// current state.
func updateCBState(cb *circuitbreaker.CircuitBreaker) {
	switch cb.State() {
	case circuitbreaker.StateClosed:
		cbState.Set(0)
	case circuitbreaker.StateOpen:
		cbState.Set(1)
	case circuitbreaker.StateHalfOpen:
		cbState.Set(2)
	}
}

// runCheck validates the configuration and ClickHouse connectivity, then exits.
func runCheck(cfg *configParser.Config, parser *nginx.Parser, client *clickhouse.Client) {
	allOK := true

	if len(cfg.Problems) == 0 {
		fmt.Println("✓ Config loaded")
	} else {
		for _, problem := range cfg.Problems {
			fmt.Printf("✗ Config: %s\n", problem)
		}
		allOK = false
	}

	// Log format
	if cfg.Nginx.LogFormatType == "json" {
		fmt.Println("✓ Log format: JSON")
	} else if parser != nil {
		fmt.Println("✓ Log format: text (parseable)")
	} else {
		fmt.Println("✗ Log format: text parser failed to initialize")
		allOK = false
	}

	// Filters
	if len(cfg.Settings.Filters) > 0 {
		var fields []string
		for _, source := range cfg.ClickHouse.Columns {
			if !strings.HasPrefix(source, "_") {
				fields = append(fields, source)
			}
		}
		_, err := filter.NewChain(cfg.Settings.Filters, fields)
		if err != nil {
			fmt.Printf("✗ Filters: %v\n", err)
			allOK = false
		} else {
			fmt.Printf("✓ Filters: %d rules compiled\n", len(cfg.Settings.Filters))
		}
	} else {
		fmt.Println("· Filters: none configured")
	}

	// Log file
	if _, err := os.Stat(cfg.Settings.LogPath); err != nil {
		fmt.Printf("✗ Log file: %s (%v)\n", cfg.Settings.LogPath, err)
		allOK = false
	} else {
		fmt.Printf("✓ Log file: %s\n", cfg.Settings.LogPath)
	}

	if len(cfg.ClickHouse.Columns) == 0 {
		fmt.Println("✗ Columns: clickhouse.columns is empty")
		allOK = false
	}

	// ClickHouse checks
	results := client.Check()
	for _, r := range results {
		if r.OK {
			fmt.Printf("✓ %s: %s\n", r.Name, r.Message)
		} else {
			fmt.Printf("✗ %s: %s\n", r.Name, r.Message)
			allOK = false
		}
	}

	client.Close()

	// Config warnings (non-fatal).
	if cfg.ClickHouse.UseServerSideBatching && cfg.Settings.Buffer.Type == "disk" {
		fmt.Println("WARNING: disk buffer is redundant with server-side batching")
	}

	if allOK {
		fmt.Println("\nAll checks passed.")
	} else {
		fmt.Println("\nSome checks failed.")
		os.Exit(1)
	}
}

// parseResult is the -parse output for a single log line.
type parseResult struct {
	Line    int               `json:"line"`
	Raw     string            `json:"raw,omitempty"`
	Error   string            `json:"error,omitempty"`
	Fields  map[string]string `json:"fields,omitempty"`
	Columns map[string]any    `json:"columns,omitempty"`
	Missing []string          `json:"missing,omitempty"`
	Invalid []string          `json:"invalid,omitempty"`
	Filter  *filter.Decision  `json:"filter,omitempty"`
}

// runParse reads log lines from r and writes one JSON object per non-empty
// line to w, describing the parsed fields, the column values that would be
// inserted, mapped fields that are missing or invalid, and the filter decision.
// It reports false if any line failed to parse, had such fields, or made a
// filter expression fail.
func runParse(cfg *configParser.Config, parser *nginx.Parser, fc *filter.Chain, r io.Reader, w io.Writer) bool {
	allOK := true
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // max 1MB per line
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		res := parseResult{Line: n}
		entry, err := nginx.ParseLine(parser, line)
		if err != nil {
			res.Raw = line
			res.Error = err.Error()
			allOK = false
		} else {
			res.Fields = nginx.EntryFields(entry)
			p := clickhouse.Preview(cfg, entry)
			res.Columns, res.Missing, res.Invalid = p.Columns, p.Missing, p.Invalid
			if len(res.Missing) > 0 || len(res.Invalid) > 0 {
				allOK = false
			}
			if fc != nil {
				d := fc.Explain(entry)
				res.Filter = &d
				if len(d.Errors) > 0 {
					allOK = false
				}
			}
		}

		if err := enc.Encode(res); err != nil {
			logrus.WithError(err).Error("write parse result")
			return false
		}
	}
	if err := scanner.Err(); err != nil {
		logrus.WithError(err).Error("error reading input")
		return false
	}
	return allOK
}
