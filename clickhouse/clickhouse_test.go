package clickhouse

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/satyrius/gonx"

	"github.com/mintance/nginx-clickhouse/config"
	"github.com/mintance/nginx-clickhouse/nginx"
)

func TestNewClient(t *testing.T) {
	cfg := &config.Config{}
	client := NewClient(cfg)
	if client == nil {
		t.Fatal("expected non-nil client")
	}
	if client.conn != nil {
		t.Error("expected conn to be nil on new client")
	}
}

func TestSaveEmptyLogs(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClickHouse.Columns = map[string]string{"RemoteAddr": "remote_addr"}
	client := NewClient(cfg)

	_, err := client.Save(nil)
	if err != nil {
		t.Errorf("Save with nil logs should return nil, got %v", err)
	}
}

func TestSaveEmptyColumns(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClickHouse.Columns = map[string]string{}
	client := NewClient(cfg)

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	_, err := client.Save([]nginx.LogEntry{entry})
	if err != nil {
		t.Errorf("Save with empty columns should return nil, got %v", err)
	}
}

func TestHealthyNoConnection(t *testing.T) {
	cfg := &config.Config{}
	client := NewClient(cfg)

	if client.Healthy() {
		t.Error("expected Healthy to return false when conn is nil")
	}
}

func TestHealthyReturnsCachedWhenLocked(t *testing.T) {
	for _, want := range []bool{true, false} {
		name := "false"
		if want {
			name = "true"
		}
		t.Run(name, func(t *testing.T) {
			client := NewClient(&config.Config{})
			client.healthy.Store(want)
			client.mu.Lock()
			defer client.mu.Unlock()

			done := make(chan bool, 1)
			go func() { done <- client.Healthy() }()
			select {
			case got := <-done:
				if got != want {
					t.Errorf("got %v, want cached %v", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("Healthy blocked while mutex held")
			}
		})
	}
}

// Healthy calls must not pile up behind one that waits for a server that accepts
// connections and never answers.
func TestHealthyConcurrentAgainstSilentListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	release := make(chan struct{}) // ends the one real probe before its timeout
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				<-release
				conn.Close()
			}()
		}
	}()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.ClickHouse.Host = "127.0.0.1"
	cfg.ClickHouse.Port = portStr
	client := NewClient(cfg)

	const n = 8
	done := make(chan bool, n)
	for range n {
		go func() { done <- client.Healthy() }()
	}

	// All but one should return the cached value without waiting on the probe.
	quickDeadline := time.After(2 * time.Second)
	quick := 0
	var results []bool
	for quick < n-1 {
		select {
		case got := <-done:
			results = append(results, got)
			quick++
		case <-quickDeadline:
			t.Fatalf("only %d of %d Healthy calls returned quickly", quick, n)
		}
	}
	close(release)

	select {
	case got := <-done:
		results = append(results, got)
	case <-time.After(3 * time.Second):
		t.Fatal("last Healthy did not finish")
	}

	for i, got := range results {
		if got {
			t.Errorf("result[%d]: expected false", i)
		}
	}
}

func TestSaveBatchSetsHealthyFalseOnFailure(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClickHouse.Host = "127.0.0.1"
	cfg.ClickHouse.Port = "1"
	cfg.ClickHouse.Columns = map[string]string{"RemoteAddr": "remote_addr"}
	cfg.Settings.Retry.MaxRetries = 1

	client := NewClient(cfg)
	client.healthy.Store(true)

	parser := gonx.NewParser(`$remote_addr`)
	entry, err := parser.ParseString(`192.168.1.1`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.SaveBatch([]nginx.LogEntry{entry}, "")
	if err == nil {
		t.Fatal("expected SaveBatch to fail")
	}
	if client.healthy.Load() {
		t.Error("expected healthy to be false after failed SaveBatch")
	}
}

func TestCloseNoConnection(t *testing.T) {
	cfg := &config.Config{}
	client := NewClient(cfg)

	err := client.Close()
	if err != nil {
		t.Errorf("Close with nil conn should return nil, got %v", err)
	}
}

func TestBuildRow(t *testing.T) {
	columns := map[string]string{
		"RemoteAddr": "remote_addr",
		"Status":     "status",
	}
	keys := []string{"RemoteAddr", "Status"}

	parser := gonx.NewParser(`$remote_addr $status`)
	entry, err := parser.ParseString(`192.168.1.1 200`)
	if err != nil {
		t.Fatalf("unexpected error parsing log: %v", err)
	}

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

	if len(row) != 2 {
		t.Fatalf("expected 2 fields in row, got %d", len(row))
	}

	foundAddr := false
	foundStatus := false
	for _, val := range row {
		switch v := val.(type) {
		case string:
			if v == "192.168.1.1" {
				foundAddr = true
			}
		case int64:
			if v == 200 {
				foundStatus = true
			}
		}
	}

	if !foundAddr {
		t.Error("expected to find remote_addr=192.168.1.1 in row")
	}
	if !foundStatus {
		t.Error("expected to find status=200 in row")
	}
}

func TestBuildRowMissingField(t *testing.T) {
	columns := map[string]string{
		"RemoteAddr": "remote_addr",
		"Status":     "nonexistent_field",
	}
	keys := []string{"RemoteAddr", "Status"}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

	if len(row) != 2 {
		t.Fatalf("expected 2 fields (with fallback), got %d", len(row))
	}
	if row[1] != nil {
		t.Errorf("missing field should be nil, got %#v", row[1])
	}
}

func TestBuildRowEmpty(t *testing.T) {
	columns := map[string]string{}
	keys := []string{}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

	if len(row) != 0 {
		t.Errorf("expected 0 fields for empty columns, got %d", len(row))
	}
}

func TestBuildRowEnrichment(t *testing.T) {
	columns := map[string]string{
		"Hostname": "_hostname",
	}
	keys := []string{"Hostname"}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	enrichments := &config.EnrichmentConfig{Hostname: "web-01"}
	row := buildRow(keys, columns, entry, enrichments)

	if len(row) != 1 {
		t.Fatalf("expected 1 field, got %d", len(row))
	}
	if row[0] != "web-01" {
		t.Errorf("expected Hostname=web-01, got %v", row[0])
	}
}

func TestBuildRowStatusClass(t *testing.T) {
	columns := map[string]string{
		"StatusClass": "_status_class",
	}
	keys := []string{"StatusClass"}

	parser := gonx.NewParser(`$status`)
	entry, _ := parser.ParseString(`200`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

	if len(row) != 1 {
		t.Fatalf("expected 1 field, got %d", len(row))
	}
	if row[0] != "2xx" {
		t.Errorf("expected StatusClass=2xx, got %v", row[0])
	}
}

func TestBuildRowStatusClassVariants(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		expected string
	}{
		{"success", "200", "2xx"},
		{"redirect", "301", "3xx"},
		{"client error", "404", "4xx"},
		{"server error", "500", "5xx"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			columns := map[string]string{"StatusClass": "_status_class"}
			keys := []string{"StatusClass"}

			parser := gonx.NewParser(`$status`)
			entry, _ := parser.ParseString(tt.status)

			row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

			if len(row) != 1 {
				t.Fatalf("expected 1 field, got %d", len(row))
			}
			if row[0] != tt.expected {
				t.Errorf("expected StatusClass=%s, got %v", tt.expected, row[0])
			}
		})
	}
}

func TestBuildRowStatusClassInvalid(t *testing.T) {
	tests := []struct {
		name   string
		status string
	}{
		{"non-numeric", "OK"},
		{"zero prefix", "099"},
		{"six prefix", "600"},
		{"empty", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			columns := map[string]string{"StatusClass": "_status_class"}
			keys := []string{"StatusClass"}

			parser := gonx.NewParser(`$status`)
			entry, _ := parser.ParseString(tt.status)

			row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})

			if len(row) != 1 {
				t.Fatalf("expected 1 field, got %d", len(row))
			}
			if row[0] != "" {
				t.Errorf("expected empty string for invalid status %q, got %v", tt.status, row[0])
			}
		})
	}
}

func TestBuildRowExtraEnrichment(t *testing.T) {
	columns := map[string]string{
		"MyTag": "_extra.my_tag",
	}
	keys := []string{"MyTag"}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	enrichments := &config.EnrichmentConfig{
		Extra: map[string]string{"my_tag": "us-east-1"},
	}
	row := buildRow(keys, columns, entry, enrichments)

	if len(row) != 1 {
		t.Fatalf("expected 1 field, got %d", len(row))
	}
	if row[0] != "us-east-1" {
		t.Errorf("expected MyTag=us-east-1, got %v", row[0])
	}
}

func TestBuildRowExtraEnrichmentMissingKey(t *testing.T) {
	columns := map[string]string{
		"MyTag": "_extra.nonexistent",
	}
	keys := []string{"MyTag"}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`192.168.1.1`)

	enrichments := &config.EnrichmentConfig{
		Extra: map[string]string{"my_tag": "value"},
	}
	row := buildRow(keys, columns, entry, enrichments)

	if len(row) != 1 {
		t.Fatalf("expected 1 field, got %d", len(row))
	}
	if row[0] != "" {
		t.Errorf("expected empty string for missing extra key, got %v", row[0])
	}
}

func TestBuildRowReferrerDomain(t *testing.T) {
	tests := []struct {
		name     string
		referer  string
		expected string
	}{
		{"full url", "https://example.com/page?q=1", "example.com"},
		{"with port", "https://example.com:8080/page", "example.com"},
		{"http", "http://sub.domain.org/path", "sub.domain.org"},
		{"dash", "-", ""},
		{"empty", "", ""},
		{"bare path", "/local/path", ""},
		{"invalid url", "://bad", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			columns := map[string]string{"RefDomain": "_referrer_domain"}
			keys := []string{"RefDomain"}

			parser := gonx.NewParser(`$http_referer`)
			entry, _ := parser.ParseString(tt.referer)

			row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
			if len(row) != 1 {
				t.Fatalf("expected 1 field, got %d", len(row))
			}
			if row[0] != tt.expected {
				t.Errorf("expected %q, got %v", tt.expected, row[0])
			}
		})
	}
}

func TestBuildRowURLExtension(t *testing.T) {
	tests := []struct {
		name     string
		request  string
		expected string
	}{
		{"html", "GET /index.html HTTP/1.1", "html"},
		{"js with query", "GET /app.js?v=123 HTTP/1.1", "js"},
		{"css with fragment", "GET /style.css#section HTTP/1.1", "css"},
		{"no extension", "GET /api/users HTTP/1.1", ""},
		{"root", "GET / HTTP/1.1", ""},
		{"image", "GET /logo.png HTTP/2.0", "png"},
		{"dotfile", "GET /.env HTTP/1.1", "env"},
		{"empty", "", ""},
		{"method only", "GET", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			columns := map[string]string{"Ext": "_url_extension"}
			keys := []string{"Ext"}

			parser := gonx.NewParser(`"$request"`)
			input := `"` + tt.request + `"`
			if tt.request == "" {
				input = `""`
			}
			entry, _ := parser.ParseString(input)

			row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
			if len(row) != 1 {
				t.Fatalf("expected 1 field, got %d", len(row))
			}
			if row[0] != tt.expected {
				t.Errorf("expected %q, got %v", tt.expected, row[0])
			}
		})
	}
}

func TestBuildRowIsBot(t *testing.T) {
	tests := []struct {
		name     string
		ua       string
		expected string
	}{
		{"googlebot", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", "1"},
		{"bingbot", "Mozilla/5.0 (compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm)", "1"},
		{"curl", "curl/7.68.0", "1"},
		{"wget", "Wget/1.20.3", "1"},
		{"chrome", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "0"},
		{"firefox", "Mozilla/5.0 (Windows NT 10.0; rv:121.0) Gecko/20100101 Firefox/121.0", "0"},
		{"empty", "", "0"},
		{"dash", "-", "0"},
		{"ahrefsbot", "Mozilla/5.0 (compatible; AhrefsBot/7.0; +http://ahrefs.com/robot/)", "1"},
		{"gptbot", "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.0; +https://openai.com/gptbot)", "1"},
		{"claudebot", "ClaudeBot/1.0", "1"},
		{"semrush", "Mozilla/5.0 (compatible; SemrushBot/7; +http://www.semrush.com/bot.html)", "1"},
		{"facebookbot", "facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", "1"},
		{"whatsapp", "WhatsApp/2.23.20.0", "1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			columns := map[string]string{"Bot": "_is_bot"}
			keys := []string{"Bot"}

			parser := gonx.NewParser(`"$http_user_agent"`)
			input := `"` + tt.ua + `"`
			if tt.ua == "" {
				input = `""`
			}
			entry, _ := parser.ParseString(input)

			row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
			if len(row) != 1 {
				t.Fatalf("expected 1 field, got %d", len(row))
			}
			if row[0] != tt.expected {
				t.Errorf("expected %q, got %v", tt.expected, row[0])
			}
		})
	}
}

func TestBuildRowBotNameAndClass(t *testing.T) {
	columns := map[string]string{
		"BotName":  "_bot_name",
		"BotClass": "_bot_class",
	}
	keys := []string{"BotClass", "BotName"}

	parser := gonx.NewParser(`"$http_user_agent"`)
	entry, _ := parser.ParseString(`"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
	if len(row) != 2 {
		t.Fatalf("expected 2 fields, got %d", len(row))
	}
	if row[0] == "" {
		t.Error("expected non-empty bot class for Googlebot")
	}
	if row[1] == "" {
		t.Error("expected non-empty bot name for Googlebot")
	}
}

func TestBuildRowBrowserAndOS(t *testing.T) {
	columns := map[string]string{
		"Browser":        "_browser",
		"BrowserVersion": "_browser_version",
		"OS":             "_os",
		"DeviceType":     "_device_type",
	}
	keys := []string{"Browser", "BrowserVersion", "DeviceType", "OS"}

	parser := gonx.NewParser(`"$http_user_agent"`)
	entry, _ := parser.ParseString(`"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
	if len(row) != 4 {
		t.Fatalf("expected 4 fields, got %d", len(row))
	}

	browser, _ := row[0].(string)
	version, _ := row[1].(string)
	deviceType, _ := row[2].(string)
	os, _ := row[3].(string)

	if browser == "" {
		t.Error("expected non-empty browser name")
	}
	if version == "" {
		t.Error("expected non-empty browser version")
	}
	if deviceType == "" {
		t.Error("expected non-empty device type")
	}
	if os == "" {
		t.Error("expected non-empty OS name")
	}
}

func TestBuildRowUAFieldsEmpty(t *testing.T) {
	columns := map[string]string{
		"Bot":     "_is_bot",
		"Browser": "_browser",
	}
	keys := []string{"Bot", "Browser"}

	parser := gonx.NewParser(`"$http_user_agent"`)
	entry, _ := parser.ParseString(`""`)

	row := buildRow(keys, columns, entry, &config.EnrichmentConfig{})
	if row[0] != "0" {
		t.Errorf("expected is_bot=0 for empty UA, got %v", row[0])
	}
	if row[1] != "" {
		t.Errorf("expected empty browser for empty UA, got %v", row[1])
	}
}

func TestBuildRowAllEnrichments(t *testing.T) {
	columns := map[string]string{
		"Hostname":    "_hostname",
		"Environment": "_environment",
		"Service":     "_service",
		"RemoteAddr":  "remote_addr",
	}
	keys := []string{"Environment", "Hostname", "RemoteAddr", "Service"}

	parser := gonx.NewParser(`$remote_addr`)
	entry, _ := parser.ParseString(`10.0.0.1`)

	enrichments := &config.EnrichmentConfig{
		Hostname:    "web-02",
		Environment: "production",
		Service:     "api-gateway",
	}
	row := buildRow(keys, columns, entry, enrichments)

	if len(row) != 4 {
		t.Fatalf("expected 4 fields, got %d", len(row))
	}

	expected := map[int]any{
		0: "production",
		1: "web-02",
		2: "10.0.0.1",
		3: "api-gateway",
	}
	for i, want := range expected {
		if row[i] != want {
			t.Errorf("row[%d]: expected %v, got %v", i, want, row[i])
		}
	}
}

// Setup mistakes must be reported before any connection is attempted, and name
// the file or value to fix.
func TestConnectReportsSetupErrors(t *testing.T) {
	notPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		cfg  config.ClickHouseConfig
		want string
	}{
		{"port", config.ClickHouseConfig{Port: "http"}, `invalid port "http"`},
		{"missing CA file", config.ClickHouseConfig{Port: "9440", TLS: true, CACert: "/nonexistent/ca.pem"}, "read CA cert"},
		{"CA file without certificates", config.ClickHouseConfig{Port: "9440", TLS: true, CACert: notPEM}, "invalid CA cert"},
		{"missing client certificate", config.ClickHouseConfig{Port: "9440", TLS: true, TLSCertPath: "/nonexistent/c.crt", TLSKeyPath: "/nonexistent/c.key"}, "load client certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewClient(&config.Config{ClickHouse: tt.cfg}).connect(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestPreview(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClickHouse.Columns = map[string]string{
		"RemoteAddr":  "remote_addr",
		"Status":      "status",
		"StatusClass": "_status_class",
		"Hostname":    "_hostname",
		"Upstream":    "upstream_response_time",
		"Upstream2":   "upstream_response_time",
		"RequestTime": "request_time",
		"BytesSent":   "bytes_sent",
	}
	cfg.Settings.Enrichments.Hostname = "web-1"

	parser := gonx.NewParser(`$remote_addr $status $request_time $bytes_sent`)
	entry, err := parser.ParseString(`192.168.1.1 404 fast -`)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}

	p := Preview(cfg, entry)

	want := map[string]any{
		"RemoteAddr":  "192.168.1.1",
		"Status":      int64(404),
		"StatusClass": "4xx",
		"Hostname":    "web-1",
		"Upstream":    nil,
		"Upstream2":   nil,
		"RequestTime": "fast",
		"BytesSent":   nil,
	}
	for col, v := range want {
		if got, ok := p.Columns[col]; !ok || got != v {
			t.Errorf("%s: got %#v, want %#v", col, got, v)
		}
	}
	if !slices.Equal(p.Missing, []string{"upstream_response_time"}) {
		t.Errorf("got missing %v, want [upstream_response_time]", p.Missing)
	}
	if !slices.Equal(p.Invalid, []string{"request_time"}) {
		t.Errorf("got invalid %v, want [request_time]", p.Invalid)
	}
}
