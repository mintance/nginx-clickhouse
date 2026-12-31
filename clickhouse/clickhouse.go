// Package clickhouse handles batch-inserting parsed NGINX log entries into
// ClickHouse using the native TCP protocol.
package clickhouse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	uax "github.com/motiv8-team/go-ua-parser"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sirupsen/logrus"

	"github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/nginx"
	"github.com/mintance/nginx-clickhouse/retry"
)

var (
	uaParseDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "nginx_clickhouse_ua_parse_duration_seconds",
		Help:    "Time spent parsing a user-agent string (cache misses only)",
		Buckets: []float64{0.000001, 0.000005, 0.00001, 0.00005, 0.0001, 0.0005, 0.001},
	})
	uaBotTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_ua_bot_total",
		Help: "Total user-agent strings detected as bots",
	})
	uaCacheHits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_ua_cache_hits_total",
		Help: "Total UA parser cache hits",
	})
	uaCacheMisses = promauto.NewCounter(prometheus.CounterOpts{
		Name: "nginx_clickhouse_ua_cache_misses_total",
		Help: "Total UA parser cache misses",
	})
)

// uaParser is the shared, cached user-agent parser instance, initialized
// lazily on first use. This avoids allocating memory for the bot
// signatures when no UA enrichment fields are configured.
var (
	uaParser      *uax.ShardedCache
	uaParserOnce  sync.Once
	uaLastStats   uax.CacheStats
	uaLastStatsMu sync.Mutex
)

// getUAParser returns the shared UA parser, initializing it on first call.
func getUAParser() *uax.ShardedCache {
	uaParserOnce.Do(func() {
		p, err := uax.NewParser(
			uax.WithPostParseHook(func(_ uax.Input, result uax.Result, d time.Duration) {
				uaParseDuration.Observe(d.Seconds())
				if result.IsBot {
					uaBotTotal.Inc()
				}
			}),
		)
		if err != nil {
			logrus.WithError(err).Fatal("initialize UA parser")
		}
		uaParser = uax.NewShardedCache(p, 16, 256)
	})
	return uaParser
}

// updateUACacheMetrics syncs the sharded cache stats to Prometheus counters.
// Called after each batch to avoid per-parse lock overhead.
func updateUACacheMetrics() {
	if uaParser == nil {
		return
	}
	stats := uaParser.Stats()
	uaLastStatsMu.Lock()
	if delta := stats.Hits - uaLastStats.Hits; delta > 0 {
		uaCacheHits.Add(float64(delta))
	}
	if delta := stats.Misses - uaLastStats.Misses; delta > 0 {
		uaCacheMisses.Add(float64(delta))
	}
	uaLastStats = stats
	uaLastStatsMu.Unlock()
}

// maxRejectedRowLogs caps how many rejected rows are logged individually per
// Save, so a misconfigured column cannot flood the log.
const maxRejectedRowLogs = 5

// Client manages the ClickHouse connection with automatic reconnection
// and retry logic. healthy holds the last known reachability result so
// probes can answer without waiting on mu.
type Client struct {
	cfg     *config.Config
	conn    driver.Conn
	mu      sync.Mutex
	healthy atomic.Bool
}

// NewClient creates a Client for the given configuration. The actual
// connection to ClickHouse is established lazily on the first call to Save.
func NewClient(cfg *config.Config) *Client {
	return &Client{cfg: cfg}
}

// Save is SaveBatch without a deduplication token.
func (c *Client) Save(entries []nginx.LogEntry) (rejected int, err error) {
	return c.SaveBatch(entries, "")
}

// SaveBatch batch-inserts valid parsed log entries into ClickHouse. Rows that
// fail type conversion or validation are skipped and counted as rejected.
// Transient insert failures are retried using the retry configuration in cfg.
// A successful insert marks the client healthy; a final connection or insert
// failure marks it unhealthy. An empty input does not change that state.
//
// A failed insert may have been stored if only the reply was lost. If token is
// set, tables with a deduplication window ignore a repeated insert with the same
// token.
func (c *Client) SaveBatch(entries []nginx.LogEntry, token string) (rejected int, err error) {
	if len(entries) == 0 || len(c.cfg.ClickHouse.Columns) == 0 {
		return 0, nil
	}

	maxRetries := c.cfg.Settings.Retry.MaxRetries
	if maxRetries == 0 {
		maxRetries = 3
	}
	initial := time.Duration(c.cfg.Settings.Retry.BackoffInitialSecs) * time.Second
	if initial == 0 {
		initial = 1 * time.Second
	}
	maxDelay := time.Duration(c.cfg.Settings.Retry.BackoffMaxSecs) * time.Second
	if maxDelay == 0 {
		maxDelay = 30 * time.Second
	}

	err = retry.Do(maxRetries, initial, maxDelay, func() error {
		c.mu.Lock()
		defer c.mu.Unlock()

		if err := c.connect(context.Background()); err != nil {
			c.resetConn()
			return err
		}

		columns := slices.Collect(maps.Keys(c.cfg.ClickHouse.Columns))
		slices.Sort(columns)
		table := fmt.Sprintf("`%s`.`%s`", c.cfg.ClickHouse.DB, c.cfg.ClickHouse.Table)
		quoted := make([]string, len(columns))
		for i, col := range columns {
			quoted[i] = "`" + col + "`"
		}
		query := fmt.Sprintf("INSERT INTO %s (%s)", table, strings.Join(quoted, ", "))

		// Since ClickHouse 26.2, async inserts are on by default, so turn them off
		// explicitly.
		settings := clickhouse.Settings{"async_insert": 0}
		if c.cfg.ClickHouse.UseServerSideBatching {
			// Enable ClickHouse async inserts with wait=true so the server
			// confirms the data has been flushed to disk before returning,
			// preserving at-least-once delivery guarantees.
			settings = clickhouse.Settings{
				"async_insert":                 1,
				"wait_for_async_insert":        1,
				"async_insert_busy_timeout_ms": 200,
			}
		}
		if token != "" {
			settings["insert_deduplication_token"] = token
			if c.cfg.ClickHouse.UseServerSideBatching {
				// Off by default before ClickHouse 26.2.
				settings["async_insert_deduplicate"] = 1
			}
		}
		ctx := clickhouse.Context(context.Background(), clickhouse.WithSettings(settings))

		batch, err := c.conn.PrepareBatch(ctx, query)
		if err != nil {
			c.resetConn()
			return fmt.Errorf("prepare batch: %w", err)
		}
		defer batch.Close()
		attemptRejected := 0
		columnTypes := make(map[string]string, len(batch.Columns()))
		for _, col := range batch.Columns() {
			columnTypes[col.Name()] = string(col.Type())
		}
		validator := newRowValidator(batch.Columns())

		for _, entry := range entries {
			values := buildRow(columns, c.cfg.ClickHouse.Columns, entry, &c.cfg.Settings.Enrichments)
			row, badColumn, rowErr := convertRow(columns, c.cfg.ClickHouse.Columns, columnTypes, entry, values)
			if rowErr == nil {
				badColumn, rowErr = validator.validate(columns, row)
			}
			if rowErr != nil {
				attemptRejected++
				if attemptRejected <= maxRejectedRowLogs {
					logrus.WithFields(logrus.Fields{"column": badColumn, "table": table}).WithError(rowErr).Error("rejecting row")
				}
				continue
			}
			if err := batch.Append(row...); err != nil {
				_ = batch.Close()
				c.resetConn()
				return fmt.Errorf("append validated row: %w", err)
			}
		}
		rejected = attemptRejected
		if attemptRejected > 0 {
			logrus.WithFields(logrus.Fields{"rejected": attemptRejected, "table": table}).Error("rows rejected during save")
		}
		if batch.Rows() == 0 {
			if err := batch.Abort(); err != nil {
				c.resetConn()
				return fmt.Errorf("abort empty batch: %w", err)
			}
			updateUACacheMetrics()
			return nil
		}

		if err := batch.Send(); err != nil {
			c.resetConn()
			return fmt.Errorf("send batch: %w", err)
		}
		c.healthy.Store(true)
		updateUACacheMetrics()
		return nil
	})
	if err != nil {
		c.healthy.Store(false)
	}
	return rejected, err
}

// dialTimeout caps the driver's TCP dial. The dial ignores the caller's
// context, so without this a hung Healthy probe can block for 30s.
const dialTimeout = 10 * time.Second

// healthTimeout limits how long Healthy waits for ClickHouse.
const healthTimeout = 5 * time.Second

// Healthy reports whether the client can reach ClickHouse. It connects if there
// is no connection yet, for example because nothing was logged so far.
// If the connection mutex is already held (an insert or another probe), it
// returns the last known result instead of waiting.
func (c *Client) Healthy() bool {
	if !c.mu.TryLock() {
		return c.healthy.Load()
	}
	defer c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), healthTimeout)
	defer cancel()
	var ok bool
	if c.conn == nil {
		ok = c.connect(ctx) == nil
	} else {
		ok = c.conn.Ping(ctx) == nil
	}
	c.healthy.Store(ok)
	return ok
}

// Close closes the underlying ClickHouse connection if one is open.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}

// connect opens a new ClickHouse connection if one does not already exist.
// The caller must hold c.mu.
func (c *Client) connect(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}

	port, err := strconv.Atoi(c.cfg.ClickHouse.Port)
	if err != nil {
		return fmt.Errorf("invalid port %q: %w", c.cfg.ClickHouse.Port, err)
	}

	opts := &clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%d", c.cfg.ClickHouse.Host, port)},
		Auth: clickhouse.Auth{
			Database: c.cfg.ClickHouse.DB,
			Username: c.cfg.ClickHouse.Credentials.User,
			Password: c.cfg.ClickHouse.Credentials.Password,
		},
		DialTimeout: dialTimeout,
	}

	if c.cfg.ClickHouse.TLS {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: c.cfg.ClickHouse.TLSInsecureSkipVerify,
		}
		if c.cfg.ClickHouse.CACert != "" {
			caCert, err := os.ReadFile(c.cfg.ClickHouse.CACert)
			if err != nil {
				return fmt.Errorf("read CA cert %q: %w", c.cfg.ClickHouse.CACert, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caCert) {
				return fmt.Errorf("invalid CA cert in %q", c.cfg.ClickHouse.CACert)
			}
			tlsCfg.RootCAs = pool
		}
		if c.cfg.ClickHouse.TLSCertPath != "" && c.cfg.ClickHouse.TLSKeyPath != "" {
			cert, err := tls.LoadX509KeyPair(c.cfg.ClickHouse.TLSCertPath, c.cfg.ClickHouse.TLSKeyPath)
			if err != nil {
				return fmt.Errorf("load client certificate: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		opts.TLS = tlsCfg
	}

	conn, err := clickhouse.Open(opts)
	if err != nil {
		return fmt.Errorf("open connection: %w", err)
	}

	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return fmt.Errorf("ping: %w", err)
	}

	c.conn = conn
	return nil
}

// resetConn closes the current connection and sets it to nil so the next
// call to connect will establish a fresh connection. The caller must hold c.mu.
func (c *Client) resetConn() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

// convertRow returns a copy of row adapted to the destination column types. Some
// types get the text as logged, see keepsText. In String columns, this keeps
// details such as the individual times of a multi-valued upstream field. On
// failure it returns the name of the offending column.
func convertRow(keys []string, columns, columnTypes map[string]string, entry nginx.LogEntry, row []any) (converted []any, badColumn string, err error) {
	converted = make([]any, len(row))
	for i, col := range keys {
		field, value := columns[col], row[i]
		if keepsText(columnTypes[col]) && !strings.HasPrefix(field, "_") && field != "time_local" {
			if raw, err := entry.Field(field); err == nil {
				value = raw
			}
		}
		converted[i], err = convertValue(field, value, columnTypes[col])
		if err != nil {
			return nil, col, err
		}
	}
	return converted, "", nil
}

// buildRow converts a single parsed log entry into a slice of values ordered
// by the given column keys. Fields prefixed with "_" are resolved from
// enrichment configuration rather than from the log entry. Fields missing from
// the entry are nil.
func buildRow(keys []string, columns map[string]string, entry nginx.LogEntry, enrichments *config.EnrichmentConfig) []any {
	row := make([]any, 0, len(keys))
	for _, col := range keys {
		field := columns[col]

		if strings.HasPrefix(field, "_") {
			row = append(row, resolveEnrichment(field, entry, enrichments))
			continue
		}

		value, err := entry.Field(field)
		if err != nil {
			logrus.WithField("field", field).WithError(err).Error("read field")
			row = append(row, nil)
			continue
		}
		row = append(row, nginx.ParseField(field, value))
	}
	return row
}

// RowPreview describes the row Save would build for a log entry.
type RowPreview struct {
	// Columns holds the values keyed by ClickHouse column name. A nil value is
	// stored as NULL in nullable columns and as the zero value in others.
	Columns map[string]any
	// Missing lists the sorted mapped log fields absent from the entry.
	Missing []string
	// Invalid lists the sorted mapped log fields whose value can't be
	// converted, such as text in a numeric field.
	Invalid []string
}

// Preview returns the row Save would build for entry without connecting to
// ClickHouse. Checks that depend on the table's column types, such as integer
// ranges or IPv6 addresses in an IPv4 column, are not covered.
func Preview(cfg *config.Config, entry nginx.LogEntry) RowPreview {
	p := RowPreview{Columns: make(map[string]any, len(cfg.ClickHouse.Columns))}
	for col, field := range cfg.ClickHouse.Columns {
		if strings.HasPrefix(field, "_") {
			p.Columns[col] = resolveEnrichment(field, entry, &cfg.Settings.Enrichments)
			continue
		}

		raw, err := entry.Field(field)
		if err != nil {
			p.Missing = append(p.Missing, field)
			p.Columns[col] = nil
			continue
		}
		value, err := nginx.ConvertField(field, raw)
		if err != nil {
			p.Invalid = append(p.Invalid, field)
			value = raw
		}
		p.Columns[col] = value
	}
	slices.Sort(p.Missing)
	slices.Sort(p.Invalid)
	p.Missing = slices.Compact(p.Missing)
	p.Invalid = slices.Compact(p.Invalid)
	return p
}

// resolveEnrichment returns the value for a special "_" prefixed field name.
// Supported fields:
//   - _hostname: from EnrichmentConfig.Hostname
//   - _environment: from EnrichmentConfig.Environment
//   - _service: from EnrichmentConfig.Service
//   - _status_class: derived from the entry's "status" field (e.g. "200" -> "2xx")
//   - _referrer_domain: domain extracted from the entry's "http_referer" field
//   - _url_extension: file extension extracted from the request URL (e.g. "html", "js")
//   - _is_bot: "1" if the user agent is a bot/crawler, "0" otherwise
//   - _bot_name: name of the detected bot (e.g. "Googlebot"), empty if not a bot
//   - _bot_class: bot category (e.g. "search", "social", "ai", "seo-tool", "monitor", "scraper")
//   - _browser: browser name (e.g. "Chrome", "Firefox", "Safari")
//   - _browser_version: browser major version (e.g. "120")
//   - _os: operating system name (e.g. "Windows", "Linux", "macOS")
//   - _device_type: device class (e.g. "desktop", "mobile", "tablet")
//   - _extra.<key>: from EnrichmentConfig.Extra map
func resolveEnrichment(field string, entry nginx.LogEntry, e *config.EnrichmentConfig) any {
	switch field {
	case "_hostname":
		return e.Hostname
	case "_environment":
		return e.Environment
	case "_service":
		return e.Service
	case "_status_class":
		status, err := entry.Field("status")
		if err != nil || len(status) == 0 {
			return ""
		}
		if status[0] < '1' || status[0] > '5' {
			return ""
		}
		return string(status[0]) + "xx"
	case "_referrer_domain":
		return extractReferrerDomain(entry)
	case "_url_extension":
		return extractURLExtension(entry)
	case "_is_bot":
		r := parseUA(entry)
		if r.IsBot {
			return "1"
		}
		return "0"
	case "_bot_name":
		r := parseUA(entry)
		return r.Bot.Name
	case "_bot_class":
		r := parseUA(entry)
		return string(r.Bot.Class)
	case "_browser":
		r := parseUA(entry)
		return r.Browser.Name
	case "_browser_version":
		r := parseUA(entry)
		return r.Browser.Major
	case "_os":
		r := parseUA(entry)
		return r.OS.Name
	case "_device_type":
		r := parseUA(entry)
		return r.DeviceClass()
	default:
		if strings.HasPrefix(field, "_extra.") {
			key := strings.TrimPrefix(field, "_extra.")
			if e.Extra != nil {
				return e.Extra[key]
			}
			return ""
		}
		return ""
	}
}

// parseUA parses the http_user_agent field using the UA parser.
func parseUA(entry nginx.LogEntry) uax.Result {
	ua, err := entry.Field("http_user_agent")
	if err != nil || ua == "" || ua == "-" {
		return uax.Result{}
	}
	return getUAParser().ParseString(ua)
}

// extractReferrerDomain parses the http_referer field and returns its hostname.
// Returns "" for missing, empty, or "-" referers.
func extractReferrerDomain(entry nginx.LogEntry) string {
	referer, err := entry.Field("http_referer")
	if err != nil || referer == "" || referer == "-" {
		return ""
	}
	u, err := url.Parse(referer)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

// extractURLExtension extracts the file extension from the request URL.
// It expects the "request" field in the format "METHOD /path HTTP/version".
// Returns the extension without the dot (e.g. "html", "js"), or "" if none.
func extractURLExtension(entry nginx.LogEntry) string {
	request, err := entry.Field("request")
	if err != nil || request == "" {
		return ""
	}
	// Extract the path from "GET /path?query HTTP/1.1".
	parts := strings.SplitN(request, " ", 3)
	if len(parts) < 2 {
		return ""
	}
	urlPath := parts[1]
	// Strip query string and fragment.
	if i := strings.IndexAny(urlPath, "?#"); i >= 0 {
		urlPath = urlPath[:i]
	}
	ext := path.Ext(urlPath)
	if ext == "" {
		return ""
	}
	return strings.ToLower(ext[1:]) // strip leading dot, normalize case
}
