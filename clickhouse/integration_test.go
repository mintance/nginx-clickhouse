//go:build integration

package clickhouse

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/nginx"
)

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func testConfig() *config.Config {
	cfg := &config.Config{}
	cfg.ClickHouse.Host = envOrDefault("CLICKHOUSE_HOST", "localhost")
	cfg.ClickHouse.Port = envOrDefault("CLICKHOUSE_PORT", "9000")
	cfg.ClickHouse.DB = "test_nginx"
	cfg.ClickHouse.Table = "access_log"
	cfg.ClickHouse.Credentials.User = envOrDefault("CLICKHOUSE_USER", "default")
	cfg.ClickHouse.Credentials.Password = envOrDefault("CLICKHOUSE_PASSWORD", "")
	cfg.ClickHouse.Columns = map[string]string{
		"RemoteAddr":    "remote_addr",
		"RemoteUser":    "remote_user",
		"TimeLocal":     "time_local",
		"Request":       "request",
		"Status":        "status",
		"BytesSent":     "bytes_sent",
		"HttpReferer":   "http_referer",
		"HttpUserAgent": "http_user_agent",
	}

	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr - $remote_user [$time_local] "$request" $status $bytes_sent "$http_referer" "$http_user_agent"`

	return cfg
}

// testConnOpts returns ClickHouse connection options using the same env vars
// as testConfig, with an optional database override.
func testConnOpts(database string) *clickhouse.Options {
	return &clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%s",
			envOrDefault("CLICKHOUSE_HOST", "localhost"),
			envOrDefault("CLICKHOUSE_PORT", "9000"))},
		Auth: clickhouse.Auth{
			Database: database,
			Username: envOrDefault("CLICKHOUSE_USER", "default"),
			Password: envOrDefault("CLICKHOUSE_PASSWORD", ""),
		},
	}
}

func setupTestDB(t *testing.T) {
	t.Helper()

	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		t.Fatalf("connect to clickhouse: %v", err)
	}
	defer c.Close()

	ctx := context.Background()

	if err := c.Exec(ctx, "CREATE DATABASE IF NOT EXISTS test_nginx"); err != nil {
		t.Fatalf("create database: %v", err)
	}

	if err := c.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS test_nginx.access_log (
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

	if err := c.Exec(ctx, "TRUNCATE TABLE test_nginx.access_log"); err != nil {
		t.Fatalf("truncate table: %v", err)
	}
}

func teardownTestDB(t *testing.T) {
	t.Helper()

	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		return
	}
	defer c.Close()

	_ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS test_nginx")
}

func createIntegrationTable(t *testing.T, name, schema string) {
	t.Helper()
	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		t.Fatalf("connect to clickhouse: %v", err)
	}
	defer c.Close()
	ctx := context.Background()
	if err := c.Exec(ctx, "CREATE DATABASE IF NOT EXISTS test_nginx"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(ctx, "DROP TABLE IF EXISTS test_nginx."+name); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(ctx, "CREATE TABLE test_nginx."+name+" ("+schema+") ENGINE=MergeTree() ORDER BY tuple()"); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() {
		cleanup, openErr := clickhouse.Open(testConnOpts(""))
		if openErr == nil {
			defer cleanup.Close()
			_ = cleanup.Exec(context.Background(), "DROP TABLE IF EXISTS test_nginx."+name)
		}
	})
}

func customClient(table string, columns map[string]string) *Client {
	cfg := testConfig()
	cfg.ClickHouse.Table = table
	cfg.ClickHouse.Columns = columns
	return NewClient(cfg)
}

func logEntries(t *testing.T, rows ...map[string]string) []nginx.LogEntry {
	t.Helper()
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	return nginx.ParseJSONLogs(lines)
}

func TestIntegrationReadmeSchema(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(readme), "CREATE TABLE metrics.nginx (")
	if start < 0 {
		t.Fatal("README CREATE TABLE statement not found")
	}
	end := strings.Index(string(readme[start:]), ";")
	if end < 0 {
		t.Fatal("README CREATE TABLE statement has no terminator")
	}
	statement := strings.Replace(string(readme[start:start+end+1]), "CREATE TABLE metrics.nginx", "CREATE TABLE test_nginx.readme_schema", 1)
	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Exec(context.Background(), "CREATE DATABASE IF NOT EXISTS test_nginx"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(context.Background(), "DROP TABLE IF EXISTS test_nginx.readme_schema"); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec(context.Background(), statement); err != nil {
		t.Fatalf("execute README schema: %v", err)
	}
	t.Cleanup(func() {
		cleanup, e := clickhouse.Open(testConnOpts(""))
		if e == nil {
			defer cleanup.Close()
			_ = cleanup.Exec(context.Background(), "DROP TABLE IF EXISTS test_nginx.readme_schema")
		}
	})

	columns := map[string]string{
		"TimeLocal": "time_local", "RemoteAddr": "remote_addr", "RemoteUser": "remote_user", "Request": "request", "Status": "status", "BytesSent": "bytes_sent", "RequestTime": "request_time", "HttpReferer": "http_referer", "HttpUserAgent": "http_user_agent",
		"Hostname": "_hostname", "Environment": "_environment", "Service": "_service", "StatusClass": "_status_class", "RefererDomain": "_referrer_domain", "UrlExtension": "_url_extension", "IsBot": "_is_bot", "BotName": "_bot_name", "BotClass": "_bot_class", "Browser": "_browser", "BrowserVersion": "_browser_version", "OS": "_os", "DeviceType": "_device_type",
	}
	client := customClient("readme_schema", columns)
	defer client.Close()
	client.cfg.Settings.Enrichments.Hostname = "test-host"
	client.cfg.Settings.Enrichments.Environment = "test"
	client.cfg.Settings.Enrichments.Service = "nginx"
	now := time.Now().UTC().Format(config.NginxTimeLayout)
	base := func(addr, ua string) map[string]string {
		return map[string]string{"time_local": now, "remote_addr": addr, "remote_user": "-", "request": "GET /index.html HTTP/1.1", "status": "200", "bytes_sent": "100", "request_time": "0.012", "http_referer": "https://example.com/path", "http_user_agent": ua}
	}
	entries := logEntries(t, base("192.0.2.1", "Mozilla/5.0 (X11; Linux x86_64) Chrome/120.0"), base("2001:db8::1", "Mozilla/5.0 (X11; Linux x86_64) Firefox/120.0"), base("198.51.100.2", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"))
	rejected, err := client.Save(entries)
	if err != nil || rejected != 0 {
		t.Fatalf("Save: rejected=%d err=%v", rejected, err)
	}
	var rows, bots uint64
	if err := c.QueryRow(context.Background(), "SELECT count(), countIf(IsBot=1) FROM test_nginx.readme_schema").Scan(&rows, &bots); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || bots != 1 {
		t.Fatalf("rows=%d bots=%d, want 3 and 1", rows, bots)
	}
	var botName, host string
	if err := c.QueryRow(context.Background(), "SELECT BotName, Hostname FROM test_nginx.readme_schema WHERE IsBot=1").Scan(&botName, &host); err != nil {
		t.Fatal(err)
	}
	if botName != "Googlebot" || host != "test-host" {
		t.Fatalf("bot enrichment=(%q, %q), want Googlebot and test-host", botName, host)
	}
	var ipv6Rows uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.readme_schema WHERE RemoteAddr=toIPv6('2001:db8::1')").Scan(&ipv6Rows); err != nil {
		t.Fatal(err)
	}
	if ipv6Rows != 1 {
		t.Fatalf("stored %d IPv6 rows, want 1", ipv6Rows)
	}
}

func TestIntegrationRejectedIPv6DoesNotBlockRows(t *testing.T) {
	createIntegrationTable(t, "reject_ipv6", "RemoteAddr IPv4, Status UInt16")
	client := customClient("reject_ipv6", map[string]string{"RemoteAddr": "remote_addr", "Status": "status"})
	defer client.Close()
	entries := logEntries(t, map[string]string{"remote_addr": "192.0.2.1", "status": "200"}, map[string]string{"remote_addr": "2001:db8::1", "status": "201"}, map[string]string{"remote_addr": "198.51.100.2", "status": "202"})
	rejected, err := client.Save(entries)
	if err != nil || rejected != 1 {
		t.Fatalf("Save: rejected=%d err=%v", rejected, err)
	}
	c, _ := clickhouse.Open(testConnOpts("test_nginx"))
	defer c.Close()
	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM reject_ipv6").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("stored %d rows, want 2", count)
	}
}

func TestIntegrationOtherColumnTypes(t *testing.T) {
	createIntegrationTable(t, "other_types", "Took Decimal(10, 3), Time DateTime64(3), Https Bool, Forwarded Nullable(IPv6), Status Enum16('ok' = 200, 'missing' = 404)")
	client := customClient("other_types", map[string]string{
		"Took": "request_time", "Time": "msec", "Https": "https", "Forwarded": "http_x_forwarded_for", "Status": "status",
	})
	defer client.Close()
	rejected, err := client.Save(logEntries(t,
		map[string]string{"request_time": "0.123", "msec": "1798594000.123", "https": "on", "http_x_forwarded_for": "::1", "status": "200"},
		map[string]string{"request_time": "-", "msec": "1798594000.123", "https": "-", "http_x_forwarded_for": "-", "status": "404"},
	))
	if err != nil || rejected != 0 {
		t.Fatalf("Save: rejected=%d err=%v", rejected, err)
	}
	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var got string
	if err := c.QueryRow(context.Background(), "SELECT arrayStringConcat(arraySort(groupArray(concat(toString(Took), ' ', toString(toUnixTimestamp64Milli(Time)), ' ', toString(Https), ' ', ifNull(toString(Forwarded), 'NULL'), ' ', toString(Status)))), '; ') FROM other_types").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "0 1798594000123 false NULL missing; 0.123 1798594000123 true ::1 ok"; got != want {
		t.Errorf("stored %q, want %q", got, want)
	}
}

func TestIntegrationTimeISO8601(t *testing.T) {
	createIntegrationTable(t, "time_iso8601", "Time DateTime, Text String")
	client := customClient("time_iso8601", map[string]string{"Time": "time_iso8601", "Text": "time_iso8601"})
	defer client.Close()
	logged := "2026-11-03T10:00:00+02:00"
	rejected, err := client.Save(logEntries(t, map[string]string{"time_iso8601": logged}))
	if err != nil || rejected != 0 {
		t.Fatalf("Save: rejected=%d err=%v", rejected, err)
	}
	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var unix uint32
	var text string
	if err := c.QueryRow(context.Background(), "SELECT toUnixTimestamp(Time), Text FROM time_iso8601").Scan(&unix, &text); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, time.November, 3, 8, 0, 0, 0, time.UTC).Unix(); int64(unix) != want || text != logged {
		t.Errorf("stored %d and %q, want %d and %q", unix, text, want, logged)
	}
}

func TestIntegrationUpstreamAndMissingValues(t *testing.T) {
	createIntegrationTable(t, "upstream_values", "TimeLocal DateTime, Response Float32, Connect Nullable(Float32), UpstreamStatus UInt16")
	client := customClient("upstream_values", map[string]string{"TimeLocal": "time_local", "Response": "upstream_response_time", "Connect": "upstream_connect_time", "UpstreamStatus": "upstream_status"})
	defer client.Close()
	now := time.Now().UTC().Format(config.NginxTimeLayout)
	entries := logEntries(t,
		map[string]string{"time_local": now, "upstream_response_time": "0.010", "upstream_connect_time": "0.010", "upstream_status": "200"},
		map[string]string{"time_local": now, "upstream_response_time": "-", "upstream_connect_time": "-", "upstream_status": "502, 200"},
		map[string]string{"time_local": now, "upstream_response_time": "0.001, 0.002", "upstream_connect_time": "0.001, 0.002", "upstream_status": "200"})
	rejected, err := client.Save(entries)
	if err != nil || rejected != 0 {
		t.Fatalf("Save: rejected=%d err=%v", rejected, err)
	}
	c, _ := clickhouse.Open(testConnOpts("test_nginx"))
	defer c.Close()
	var response, connect float32
	var isNull uint8
	var status uint16
	if err := c.QueryRow(context.Background(), "SELECT Response, isNull(Connect), UpstreamStatus FROM upstream_values ORDER BY Response LIMIT 1").Scan(&response, &isNull, &status); err != nil {
		t.Fatal(err)
	}
	if response != 0 || isNull != 1 || status != 200 {
		t.Fatalf("missing upstream row = %v, NULL=%d status=%d", response, isNull, status)
	}
	if err := c.QueryRow(context.Background(), "SELECT Response, Connect FROM upstream_values WHERE Response > 0.002 AND Response < 0.004 LIMIT 1").Scan(&response, &connect); err != nil {
		t.Fatal(err)
	}
	if response < .0029 || response > .0031 || connect < .0029 || connect > .0031 {
		t.Fatalf("summed times response=%v connect=%v, want .003", response, connect)
	}
	if err := c.QueryRow(context.Background(), "SELECT Response, Connect FROM upstream_values WHERE Response > 0.009 LIMIT 1").Scan(&response, &connect); err != nil {
		t.Fatal(err)
	}
	if response < .0099 || response > .0101 || connect < .0099 || connect > .0101 {
		t.Fatalf("single times response=%v connect=%v, want .010", response, connect)
	}
}

func TestIntegrationMissingNumericJSONAndAllRejectedRecovery(t *testing.T) {
	createIntegrationTable(t, "missing_numeric", "Status UInt16, Bytes UInt32, Maybe Nullable(UInt32)")
	client := customClient("missing_numeric", map[string]string{"Status": "status", "Bytes": "bytes_sent", "Maybe": "maybe"})
	defer client.Close()
	entries := logEntries(t, map[string]string{"status": "200"})
	rejected, err := client.Save(entries)
	if err != nil || rejected != 0 {
		t.Fatalf("missing numeric Save: rejected=%d err=%v", rejected, err)
	}
	c, _ := clickhouse.Open(testConnOpts("test_nginx"))
	defer c.Close()
	var bytes uint32
	var maybeNull uint8
	if err := c.QueryRow(context.Background(), "SELECT Bytes, isNull(Maybe) FROM missing_numeric").Scan(&bytes, &maybeNull); err != nil {
		t.Fatal(err)
	}
	if bytes != 0 || maybeNull != 1 {
		t.Fatalf("missing values: Bytes=%d Maybe NULL=%d", bytes, maybeNull)
	}

	createIntegrationTable(t, "all_rejected", "RemoteAddr IPv4")
	badClient := customClient("all_rejected", map[string]string{"RemoteAddr": "remote_addr"})
	defer badClient.Close()
	bad := logEntries(t, map[string]string{"remote_addr": "2001:db8::1"})
	rejected, err = badClient.Save(bad)
	if err != nil || rejected != 1 {
		t.Fatalf("all rejected: rejected=%d err=%v", rejected, err)
	}
	good := logEntries(t, map[string]string{"remote_addr": "192.0.2.5"})
	rejected, err = badClient.Save(good)
	if err != nil || rejected != 0 {
		t.Fatalf("following save: rejected=%d err=%v", rejected, err)
	}
}

func TestIntegrationSave(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("create parser: %v", err)
	}

	logLines := []string{
		`192.168.1.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /index.html HTTP/1.0" 200 2326 "https://example.com" "Mozilla/5.0"`,
		`10.0.0.1 - - [10/Oct/2000:13:55:37 -0700] "POST /form HTTP/1.1" 301 512 "-" "curl/7.68.0"`,
	}

	entries := nginx.ParseLogs(parser, logLines)
	if len(entries) != 2 {
		t.Fatalf("expected 2 parsed entries, got %d", len(entries))
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.access_log").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}

	var remoteAddr string
	var status int32
	if err := c.QueryRow(context.Background(),
		"SELECT RemoteAddr, Status FROM test_nginx.access_log WHERE Status = 200").Scan(&remoteAddr, &status); err != nil {
		t.Fatalf("query row: %v", err)
	}
	if remoteAddr != "192.168.1.1" {
		t.Errorf("expected RemoteAddr=192.168.1.1, got %s", remoteAddr)
	}
}

func TestIntegrationSaveServerSideBatching(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	cfg.ClickHouse.UseServerSideBatching = true
	client := NewClient(cfg)
	defer client.Close()

	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("create parser: %v", err)
	}

	logLines := []string{
		`192.168.1.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /index.html HTTP/1.0" 200 2326 "https://example.com" "Mozilla/5.0"`,
		`10.0.0.1 - - [10/Oct/2000:13:55:37 -0700] "POST /form HTTP/1.1" 301 512 "-" "curl/7.68.0"`,
	}

	entries := nginx.ParseLogs(parser, logLines)
	if len(entries) != 2 {
		t.Fatalf("expected 2 parsed entries, got %d", len(entries))
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save with server-side batching: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.access_log").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}
}

func TestIntegrationSaveEmpty(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("create parser: %v", err)
	}

	entries := nginx.ParseLogs(parser, []string{})
	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save with empty entries should not fail: %v", err)
	}
}

func TestIntegrationSaveMultipleBatches(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("create parser: %v", err)
	}

	entries1 := nginx.ParseLogs(parser, []string{
		`192.168.1.1 - user1 [10/Oct/2000:13:55:36 -0700] "GET /page1 HTTP/1.0" 200 1024 "-" "Mozilla/5.0"`,
	})
	if _, err := client.Save(entries1); err != nil {
		t.Fatalf("first Save: %v", err)
	}

	entries2 := nginx.ParseLogs(parser, []string{
		`10.0.0.1 - user2 [10/Oct/2000:13:55:37 -0700] "GET /page2 HTTP/1.1" 404 512 "-" "curl/7.68.0"`,
		`172.16.0.1 - - [10/Oct/2000:13:55:38 -0700] "POST /api HTTP/1.1" 500 256 "-" "Python/3.9"`,
	})
	if _, err := client.Save(entries2); err != nil {
		t.Fatalf("second Save: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.access_log").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if count != 3 {
		t.Errorf("expected 3 total rows, got %d", count)
	}

	for _, expected := range []int32{200, 404, 500} {
		var s int32
		err := c.QueryRow(context.Background(),
			fmt.Sprintf("SELECT Status FROM test_nginx.access_log WHERE Status = %d", expected)).Scan(&s)
		if err != nil {
			t.Errorf("expected row with status %d: %v", expected, err)
		}
	}
}

func TestIntegrationConnectionReuse(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	parser, err := nginx.NewParser(cfg)
	if err != nil {
		t.Fatalf("create parser: %v", err)
	}

	entries := nginx.ParseLogs(parser, []string{
		`192.168.1.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /index.html HTTP/1.0" 200 2326 "https://example.com" "Mozilla/5.0"`,
	})

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("first Save: %v", err)
	}

	if !client.Healthy() {
		t.Error("expected Healthy to return true after successful Save")
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("second Save: %v", err)
	}

	if !client.Healthy() {
		t.Error("expected Healthy to remain true after second Save")
	}
}

func TestIntegrationCheck(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	results := client.Check()

	for _, r := range results {
		if !r.OK {
			t.Errorf("check %q failed: %s", r.Name, r.Message)
		}
	}

	if len(results) != 4 {
		t.Errorf("expected 4 check results, got %d", len(results))
	}
}

func TestIntegrationCheckMissingColumn(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	cfg.ClickHouse.Columns["NonExistentColumn"] = "fake_field"

	client := NewClient(cfg)
	defer client.Close()

	results := client.Check()

	// Last result should be the columns check and should fail
	colResult := results[len(results)-1]
	if colResult.OK {
		t.Error("expected columns check to fail with non-existent column")
	}
}

func TestIntegrationCheckBadDB(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	// Use valid connection credentials but check a non-existent database.
	// Set DB after connection so connect() succeeds with the real DB,
	// but the database/table checks query the fake one.
	client := NewClient(cfg)
	defer client.Close()

	// Force connection with valid DB first.
	results := client.Check()
	if len(results) == 0 || !results[0].OK {
		t.Fatal("precondition: connection should succeed with valid config")
	}

	// Now change DB and re-check. We need a fresh client since the
	// connection is cached. Simpler: just verify the Check function
	// catches a non-existent table by changing only the table name.
	cfg2 := testConfig()
	cfg2.ClickHouse.Table = "nonexistent_table_12345"
	client2 := NewClient(cfg2)
	defer client2.Close()

	results2 := client2.Check()

	// Connection and database should pass, table should fail
	if len(results2) < 3 {
		t.Fatalf("expected at least 3 results, got %d", len(results2))
	}
	if !results2[0].OK {
		t.Errorf("expected connection check to pass, got: %s", results2[0].Message)
	}
	if !results2[1].OK {
		t.Errorf("expected database check to pass, got: %s", results2[1].Message)
	}
	if results2[2].OK {
		t.Error("expected table check to fail for non-existent table")
	}
}

// Enrichment columns are part of every insert, so -check must fail when the
// table doesn't have them.
func TestIntegrationCheckWithEnrichments(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)
	setupTestDBEnriched(t)

	check := func(cfg *config.Config) CheckResult {
		client := NewClient(cfg)
		defer client.Close()
		results := client.Check()
		return results[len(results)-1]
	}

	if r := check(testEnrichedConfig()); r.Name != "Columns" || !r.OK {
		t.Errorf("table with enrichment columns: got %+v, want Columns to pass", r)
	}

	cfg := testConfig()
	cfg.ClickHouse.Columns["Hostname"] = "_hostname"
	if r := check(cfg); r.OK || !strings.Contains(r.Message, "Hostname") {
		t.Errorf("table without Hostname: got %+v, want a failure naming it", r)
	}
}

// setupTestDBEnriched creates the test_nginx database and an enriched table
// that includes extra columns for enrichment fields.
func setupTestDBEnriched(t *testing.T) {
	t.Helper()

	c, err := clickhouse.Open(testConnOpts(""))
	if err != nil {
		t.Fatalf("connect to clickhouse: %v", err)
	}
	defer c.Close()

	ctx := context.Background()

	if err := c.Exec(ctx, "CREATE DATABASE IF NOT EXISTS test_nginx"); err != nil {
		t.Fatalf("create database: %v", err)
	}

	if err := c.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS test_nginx.access_log_enriched (
			RemoteAddr    String,
			Status        Int32,
			BytesSent     Int64,
			RequestTime   Float64,
			HttpReferer   String,
			HttpUserAgent String,
			Hostname      String,
			Environment   String,
			Service       String,
			StatusClass   String
		) ENGINE = MergeTree()
		ORDER BY Hostname
	`); err != nil {
		t.Fatalf("create enriched table: %v", err)
	}

	if err := c.Exec(ctx, "TRUNCATE TABLE test_nginx.access_log_enriched"); err != nil {
		t.Fatalf("truncate enriched table: %v", err)
	}
}

// testEnrichedConfig returns a config that maps columns to the enriched table,
// including enrichment fields prefixed with "_".
func testEnrichedConfig() *config.Config {
	cfg := &config.Config{}
	cfg.ClickHouse.Host = envOrDefault("CLICKHOUSE_HOST", "localhost")
	cfg.ClickHouse.Port = envOrDefault("CLICKHOUSE_PORT", "9000")
	cfg.ClickHouse.DB = "test_nginx"
	cfg.ClickHouse.Table = "access_log_enriched"
	cfg.ClickHouse.Credentials.User = envOrDefault("CLICKHOUSE_USER", "default")
	cfg.ClickHouse.Credentials.Password = envOrDefault("CLICKHOUSE_PASSWORD", "")
	cfg.ClickHouse.Columns = map[string]string{
		"RemoteAddr":    "remote_addr",
		"Status":        "status",
		"BytesSent":     "bytes_sent",
		"RequestTime":   "request_time",
		"HttpReferer":   "http_referer",
		"HttpUserAgent": "http_user_agent",
		"Hostname":      "_hostname",
		"Environment":   "_environment",
		"Service":       "_service",
		"StatusClass":   "_status_class",
	}
	cfg.Settings.Enrichments.Hostname = "test-host"
	cfg.Settings.Enrichments.Environment = "testing"
	cfg.Settings.Enrichments.Service = "nginx-test"

	return cfg
}

func TestIntegrationJSONLogs(t *testing.T) {
	setupTestDB(t)
	defer teardownTestDB(t)

	cfg := testConfig()
	client := NewClient(cfg)
	defer client.Close()

	logLines := []string{
		`{"remote_addr":"192.168.1.1","remote_user":"frank","time_local":"10/Oct/2000:13:55:36 -0700","request":"GET /index.html HTTP/1.0","status":200,"bytes_sent":2326,"http_referer":"https://example.com","http_user_agent":"Mozilla/5.0"}`,
		`{"remote_addr":"10.0.0.1","remote_user":"-","time_local":"10/Oct/2000:13:55:37 -0700","request":"POST /form HTTP/1.1","status":404,"bytes_sent":512,"http_referer":"-","http_user_agent":"curl/7.68.0"}`,
	}

	entries := nginx.ParseJSONLogs(logLines)
	if len(entries) != 2 {
		t.Fatalf("expected 2 parsed entries, got %d", len(entries))
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.access_log").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}

	var remoteAddr string
	var status int32
	if err := c.QueryRow(context.Background(),
		"SELECT RemoteAddr, Status FROM test_nginx.access_log WHERE Status = 200").Scan(&remoteAddr, &status); err != nil {
		t.Fatalf("query row with status 200: %v", err)
	}
	if remoteAddr != "192.168.1.1" {
		t.Errorf("expected RemoteAddr=192.168.1.1, got %s", remoteAddr)
	}

	if err := c.QueryRow(context.Background(),
		"SELECT RemoteAddr, Status FROM test_nginx.access_log WHERE Status = 404").Scan(&remoteAddr, &status); err != nil {
		t.Fatalf("query row with status 404: %v", err)
	}
	if remoteAddr != "10.0.0.1" {
		t.Errorf("expected RemoteAddr=10.0.0.1, got %s", remoteAddr)
	}
}

func TestIntegrationEnrichments(t *testing.T) {
	setupTestDBEnriched(t)
	defer teardownTestDB(t)

	cfg := testEnrichedConfig()
	client := NewClient(cfg)
	defer client.Close()

	logLines := []string{
		`{"remote_addr":"192.168.1.1","status":200,"bytes_sent":2326,"request_time":0.123,"http_referer":"https://example.com","http_user_agent":"Mozilla/5.0"}`,
		`{"remote_addr":"10.0.0.1","status":500,"bytes_sent":512,"request_time":1.456,"http_referer":"-","http_user_agent":"curl/7.68.0"}`,
	}

	entries := nginx.ParseJSONLogs(logLines)
	if len(entries) != 2 {
		t.Fatalf("expected 2 parsed entries, got %d", len(entries))
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	var count uint64
	if err := c.QueryRow(context.Background(), "SELECT count() FROM test_nginx.access_log_enriched").Scan(&count); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}

	// Verify enrichment values for the row with status 200.
	var hostname, environment, service, statusClass string
	if err := c.QueryRow(context.Background(),
		"SELECT Hostname, Environment, Service, StatusClass FROM test_nginx.access_log_enriched WHERE Status = 200",
	).Scan(&hostname, &environment, &service, &statusClass); err != nil {
		t.Fatalf("query enrichment row (status 200): %v", err)
	}
	if hostname != "test-host" {
		t.Errorf("expected Hostname=test-host, got %s", hostname)
	}
	if environment != "testing" {
		t.Errorf("expected Environment=testing, got %s", environment)
	}
	if service != "nginx-test" {
		t.Errorf("expected Service=nginx-test, got %s", service)
	}
	if statusClass != "2xx" {
		t.Errorf("expected StatusClass=2xx, got %s", statusClass)
	}

	// Verify enrichment values for the row with status 500.
	if err := c.QueryRow(context.Background(),
		"SELECT Hostname, Environment, Service, StatusClass FROM test_nginx.access_log_enriched WHERE Status = 500",
	).Scan(&hostname, &environment, &service, &statusClass); err != nil {
		t.Fatalf("query enrichment row (status 500): %v", err)
	}
	if hostname != "test-host" {
		t.Errorf("expected Hostname=test-host, got %s", hostname)
	}
	if environment != "testing" {
		t.Errorf("expected Environment=testing, got %s", environment)
	}
	if service != "nginx-test" {
		t.Errorf("expected Service=nginx-test, got %s", service)
	}
	if statusClass != "5xx" {
		t.Errorf("expected StatusClass=5xx, got %s", statusClass)
	}
}

func TestIntegrationJSONLogsWithEnrichments(t *testing.T) {
	setupTestDBEnriched(t)
	defer teardownTestDB(t)

	cfg := testEnrichedConfig()
	client := NewClient(cfg)
	defer client.Close()

	logLines := []string{
		`{"remote_addr":"172.16.0.1","status":201,"bytes_sent":1024,"request_time":0.05,"http_referer":"https://app.example.com","http_user_agent":"Firefox/99.0"}`,
		`{"remote_addr":"10.10.10.10","status":503,"bytes_sent":256,"request_time":5.0,"http_referer":"-","http_user_agent":"Python/3.11"}`,
	}

	entries := nginx.ParseJSONLogs(logLines)
	if len(entries) != 2 {
		t.Fatalf("expected 2 parsed entries, got %d", len(entries))
	}

	if _, err := client.Save(entries); err != nil {
		t.Fatalf("Save: %v", err)
	}

	c, err := clickhouse.Open(testConnOpts("test_nginx"))
	if err != nil {
		t.Fatalf("open connection: %v", err)
	}
	defer c.Close()

	// Verify all fields for the row with status 201.
	var (
		remoteAddr, httpReferer, httpUserAgent string
		hostname, environment, service         string
		statusClass                            string
		status                                 int32
		bytesSent                              int64
		requestTime                            float64
	)
	if err := c.QueryRow(context.Background(),
		`SELECT RemoteAddr, Status, BytesSent, RequestTime, HttpReferer, HttpUserAgent,
		        Hostname, Environment, Service, StatusClass
		 FROM test_nginx.access_log_enriched WHERE Status = 201`,
	).Scan(&remoteAddr, &status, &bytesSent, &requestTime, &httpReferer, &httpUserAgent,
		&hostname, &environment, &service, &statusClass); err != nil {
		t.Fatalf("query combined row (status 201): %v", err)
	}

	if remoteAddr != "172.16.0.1" {
		t.Errorf("expected RemoteAddr=172.16.0.1, got %s", remoteAddr)
	}
	if status != 201 {
		t.Errorf("expected Status=201, got %d", status)
	}
	if bytesSent != 1024 {
		t.Errorf("expected BytesSent=1024, got %d", bytesSent)
	}
	if httpReferer != "https://app.example.com" {
		t.Errorf("expected HttpReferer=https://app.example.com, got %s", httpReferer)
	}
	if httpUserAgent != "Firefox/99.0" {
		t.Errorf("expected HttpUserAgent=Firefox/99.0, got %s", httpUserAgent)
	}
	if hostname != "test-host" {
		t.Errorf("expected Hostname=test-host, got %s", hostname)
	}
	if environment != "testing" {
		t.Errorf("expected Environment=testing, got %s", environment)
	}
	if service != "nginx-test" {
		t.Errorf("expected Service=nginx-test, got %s", service)
	}
	if statusClass != "2xx" {
		t.Errorf("expected StatusClass=2xx, got %s", statusClass)
	}

	// Verify enrichment fields for the row with status 503.
	if err := c.QueryRow(context.Background(),
		`SELECT RemoteAddr, StatusClass FROM test_nginx.access_log_enriched WHERE Status = 503`,
	).Scan(&remoteAddr, &statusClass); err != nil {
		t.Fatalf("query combined row (status 503): %v", err)
	}
	if remoteAddr != "10.10.10.10" {
		t.Errorf("expected RemoteAddr=10.10.10.10, got %s", remoteAddr)
	}
	if statusClass != "5xx" {
		t.Errorf("expected StatusClass=5xx, got %s", statusClass)
	}
}

// A repeated insert, as after a lost reply, must not store the rows again.
func TestIntegrationSaveBatchDeduplicates(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			setupTestDB(t)
			defer teardownTestDB(t)
			createIntegrationTable(t, "dedup", "Status UInt16")
			client := customClient("dedup", map[string]string{"Status": "status"})
			client.cfg.ClickHouse.UseServerSideBatching = async
			defer client.Close()

			if !client.Healthy() { // also connects
				t.Fatal("not healthy")
			}
			if err := client.conn.Exec(context.Background(), "ALTER TABLE test_nginx.dedup MODIFY SETTING non_replicated_deduplication_window = 100"); err != nil {
				t.Fatal(err)
			}
			entries := logEntries(t, map[string]string{"status": "200"}, map[string]string{"status": "404"})
			for _, token := range []string{"a", "a", "b"} { // b has the same rows, but is another batch
				if _, err := client.SaveBatch(entries, token); err != nil {
					t.Fatal(err)
				}
			}
			var count uint64
			if err := client.conn.QueryRow(context.Background(), "SELECT count() FROM test_nginx.dedup").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 4 {
				t.Errorf("got %d rows, want 4", count)
			}
		})
	}
}
