package nginx

import (
	"testing"
	"time"

	"github.com/mintance/nginx-clickhouse/config"
)

func TestNewParser(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent"`

	parser, err := NewParser(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parser == nil {
		t.Fatal("expected non-nil parser")
	}
}

func TestNewParserInvalidLogType(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nginx.LogType = "nonexistent"
	cfg.Nginx.LogFormat = `$remote_addr`

	_, err := NewParser(cfg)
	if err == nil {
		t.Fatal("expected error for nonexistent log type")
	}
}

func TestParseFieldTimeLocal(t *testing.T) {
	result := ParseField("time_local", "04/Nov/2018:12:30:45 +0000")
	expected := time.Date(2018, time.November, 4, 12, 30, 45, 0, time.UTC)
	got, ok := result.(time.Time)
	if !ok || !got.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, result)
	}
}

func TestConvertFieldTimeISO8601(t *testing.T) {
	result, err := ConvertField("time_iso8601", "2018-11-04T12:30:45+02:00")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := result.(time.Time)
	if want := time.Date(2018, time.November, 4, 10, 30, 45, 0, time.UTC); !ok || !got.Equal(want) {
		t.Errorf("got %v, want %v", result, want)
	}
}

func TestConvertFieldTimeLocalKeepsOffset(t *testing.T) {
	result, err := ConvertField("time_local", "04/Nov/2018:12:30:45 +0200")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := result.(time.Time)
	if !ok {
		t.Fatalf("got %T, want time.Time", result)
	}
	if got.Format(time.RFC3339) != "2018-11-04T12:30:45+02:00" || got.UTC().Format(time.RFC3339) != "2018-11-04T10:30:45Z" {
		t.Errorf("got %s (%s UTC)", got.Format(time.RFC3339), got.UTC().Format(time.RFC3339))
	}
}

func TestParseFieldTimeLocalInvalid(t *testing.T) {
	result := ParseField("time_local", "invalid-time")
	if result != "invalid-time" {
		t.Errorf("expected raw value for invalid time, got %q", result)
	}
}

func TestParseFieldStringTypes(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{"remote_addr", "192.168.1.1"},
		{"remote_user", "admin"},
		{"request", "GET /index.html HTTP/1.1"},
		{"http_referer", "https://example.com"},
		{"http_user_agent", "Mozilla/5.0"},
		{"request_method", "POST"},
		{"https", "on"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			result := ParseField(tt.key, tt.value)
			if result != tt.value {
				t.Errorf("expected %q, got %q", tt.value, result)
			}
		})
	}
}

func TestParseFieldIntTypes(t *testing.T) {
	tests := []struct {
		key      string
		value    string
		expected int64
	}{
		{"bytes_sent", "1024", 1024},
		{"status", "200", 200},
		{"connection", "42", 42},
		{"request_length", "512", 512},
		{"body_bytes_sent", "2048", 2048},
		{"connections_waiting", "10", 10},
		{"connections_active", "5", 5},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			result := ParseField(tt.key, tt.value)
			intResult, ok := result.(int64)
			if !ok {
				t.Fatalf("expected int64, got %T", result)
			}
			if intResult != tt.expected {
				t.Errorf("expected %d, got %d", tt.expected, intResult)
			}
		})
	}
}

func TestParseFieldFloatTypes(t *testing.T) {
	tests := []struct {
		key      string
		value    string
		expected float64
	}{
		{"request_time", "0.123", 0.123},
		{"upstream_connect_time", "0.001", 0.001},
		{"upstream_header_time", "0.045", 0.045},
		{"upstream_response_time", "0.200", 0.200},
		{"upstream_response_time", "0.001, 0.002", 0.003},
		{"request_time", "0", 0},
		{"msec", "12345.678", 12345.678},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			result := ParseField(tt.key, tt.value)
			floatResult, ok := result.(float64)
			if !ok {
				t.Fatalf("expected float64, got %T", result)
			}
			diff := floatResult - tt.expected
			if diff < -0.01 || diff > 0.01 {
				t.Errorf("expected ~%f, got %f", tt.expected, floatResult)
			}
		})
	}
}

func TestParseNumber(t *testing.T) {
	tests := []struct {
		field, value string
		want         any
		wantErr      bool
	}{
		{"status", " 42 ", int64(42), false}, {"request_time", "0.25", float64(.25), false},
		{"status", "-", nil, false}, {"status", "  ", nil, false},
		{"upstream_response_time", "0.010, -, 0.002", float64(.012), false},
		{"upstream_status", "502, 200", int64(200), false},
		{"upstream_status", "-, :", nil, false}, {"status", "NaN", nil, true},
		{"status", "Inf", nil, true}, {"status", "bad", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.field+"/"+tt.value, func(t *testing.T) {
			got, err := ParseNumber(tt.field, tt.value)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error=%v, wantErr=%v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %#v (%T), want %#v (%T)", got, got, tt.want, tt.want)
			}
		})
	}
}

func TestParseFieldNoNumericValue(t *testing.T) {
	for _, key := range []string{"status", "request_time", "upstream_response_time"} {
		for _, value := range []string{"-", ""} {
			if got := ParseField(key, value); got != nil {
				t.Errorf("ParseField(%q, %q) = %#v, want nil", key, value, got)
			}
		}
	}
}

func TestParseFieldUnknownKey(t *testing.T) {
	result := ParseField("unknown_field", "some_value")
	if result != "some_value" {
		t.Errorf("expected raw value for unknown field, got %q", result)
	}
}

func TestParseLogs(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent`

	parser, err := NewParser(cfg)
	if err != nil {
		t.Fatalf("unexpected error creating parser: %v", err)
	}

	logLines := []string{
		`192.168.1.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /index.html HTTP/1.0" 200 2326`,
		`10.0.0.1 - - [10/Oct/2000:13:55:37 -0700] "POST /form HTTP/1.1" 301 512`,
	}

	entries := ParseLogs(parser, logLines)

	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	addrs := make(map[string]bool)
	for _, entry := range entries {
		addr, err := entry.Field("remote_addr")
		if err != nil {
			t.Fatalf("unexpected error getting field: %v", err)
		}
		addrs[addr] = true
	}

	if !addrs["192.168.1.1"] {
		t.Error("expected to find remote_addr=192.168.1.1")
	}
	if !addrs["10.0.0.1"] {
		t.Error("expected to find remote_addr=10.0.0.1")
	}
}

func TestParseLogsEmpty(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent`

	parser, err := NewParser(cfg)
	if err != nil {
		t.Fatalf("unexpected error creating parser: %v", err)
	}

	entries := ParseLogs(parser, []string{})
	if len(entries) != 0 {
		t.Errorf("expected 0 entries for empty input, got %d", len(entries))
	}
}

func TestParseLineText(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nginx.LogType = "main"
	cfg.Nginx.LogFormat = `$remote_addr "$request" $status`
	parser, err := NewParser(cfg)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}

	entry, err := ParseLine(parser, `10.0.0.1 "GET / HTTP/1.1" 200`)
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	fields := EntryFields(entry)
	if fields["remote_addr"] != "10.0.0.1" || fields["status"] != "200" {
		t.Errorf("unexpected fields: %v", fields)
	}

	if _, err := ParseLine(parser, "not a log line"); err == nil {
		t.Error("expected error for non-matching line")
	}
}

func TestParseLineJSON(t *testing.T) {
	entry, err := ParseLine(nil, `{"remote_addr":"10.0.0.1","status":200}`)
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	fields := EntryFields(entry)
	if fields["remote_addr"] != "10.0.0.1" || fields["status"] != "200" {
		t.Errorf("unexpected fields: %v", fields)
	}

	entry, err = ParseLine(nil, "{bad")
	if err == nil {
		t.Error("expected error for invalid JSON")
	}
	if entry != nil {
		t.Errorf("expected nil entry on error, got %#v", entry)
	}
}

func TestParseJSONLineRejectsNonObjects(t *testing.T) {
	for _, line := range []string{"null", "[]", `"text"`, "1", ""} {
		if entry, err := ParseJSONLine(line); err == nil {
			t.Errorf("%q: got entry %v, want an error", line, entry.Fields())
		}
	}
}

func TestConvertFieldRejectsBadNumbers(t *testing.T) {
	for _, f := range [][2]string{{"status", "abc"}, {"status", "200.5"}, {"request_time", "fast"}, {"time_local", "yesterday"}, {"time_iso8601", "2026-11-03 10:00:00"}} {
		if v, err := ConvertField(f[0], f[1]); err == nil {
			t.Errorf("%s=%q: got %#v, want an error", f[0], f[1], v)
		}
	}
}
