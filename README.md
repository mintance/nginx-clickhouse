# nginx-clickhouse

[![Share on X](https://img.shields.io/badge/share-000000?logo=x&logoColor=white)](https://x.com/intent/tweet?text=Simple%20NGINX%20logs%20parser%20and%20transporter%20to%20ClickHouse%20database.&url=https://github.com/mintance/nginx-clickhouse&hashtags=nginx,clickhouse,golang)
[![Share on Reddit](https://img.shields.io/badge/share-FF4500?logo=reddit&logoColor=white)](https://www.reddit.com/submit?url=https://github.com/mintance/nginx-clickhouse&title=nginx-clickhouse%20-%20NGINX%20logs%20to%20ClickHouse)

[![Go Reference](https://pkg.go.dev/badge/github.com/mintance/nginx-clickhouse.svg)](https://pkg.go.dev/github.com/mintance/nginx-clickhouse)
[![CI](https://github.com/mintance/nginx-clickhouse/actions/workflows/test.yml/badge.svg)](https://github.com/mintance/nginx-clickhouse/actions/workflows/test.yml)
[![Coverage](https://codecov.io/gh/mintance/nginx-clickhouse/graph/badge.svg)](https://codecov.io/gh/mintance/nginx-clickhouse)
[![License: Apache 2](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](https://github.com/mintance/nginx-clickhouse/blob/master/LICENSE)
[![Docker Pulls](https://img.shields.io/docker/pulls/mintance/nginx-clickhouse.svg)](https://hub.docker.com/r/mintance/nginx-clickhouse/)
[![GitHub issues](https://img.shields.io/github/issues/mintance/nginx-clickhouse.svg)](https://github.com/mintance/nginx-clickhouse/issues)

Simple NGINX access log parser and transporter to ClickHouse database. Uses the native TCP protocol for fast, compressed batch inserts.

## Features

- Tails NGINX access logs in real-time
- Configurable log format parsing via [gonx](https://github.com/satyrius/gonx)
- **JSON access log support** (`log_format escape=json`) alongside traditional text format
- **Log enrichment**: auto-hostname, environment, service tags, status class, referrer domain, URL extension
- **User-agent parsing and bot detection** via [go-ua-parser](https://github.com/motiv8-team/go-ua-parser) — browser, OS, device type, bot name/class
- Batch inserts into ClickHouse using the [official Go client](https://github.com/ClickHouse/clickhouse-go) (native TCP, LZ4 compression)
- **Retry with exponential backoff** and full jitter on ClickHouse failures
- **Automatic connection recovery** — reconnects transparently after outages
- **Optional disk buffer** with segment files for crash recovery (at-least-once delivery)
- **Read position checkpoint** (`checkpoint_path`) — resumes where the service stopped and finishes rotated files
- **Server-side batching** via ClickHouse [async inserts](https://clickhouse.com/docs/en/optimize/asynchronous-inserts) (`async_insert=1, wait_for_async_insert=1`)
- **Circuit breaker** to fast-fail when ClickHouse is persistently down
- **Bulk loading** (`-once`) — read an entire log file and exit
- **Stdin support** (`-stdin`) — pipe or stream logs from other tools
- **Parse preview** (`-parse`) — see what each log line becomes, offline, before deploying a config
- **Graceful shutdown** — flushes buffer on SIGTERM/SIGINT or EOF
- `/livez` and `/healthz` endpoints for Kubernetes liveness and readiness probes
- Prometheus metrics: buffer size, flush latency, parse errors, circuit breaker state
- **Expression-based filtering and sampling** — drop health checks, keep only 5xx, sample 10% of 2xx, etc. via [expr-lang](https://expr-lang.org/)
- Structured JSON logging
- Configuration via YAML file or environment variables
- Minimal Docker image (scratch-based)

## Quick Start

### Using Docker

```sh
docker pull mintance/nginx-clickhouse

docker run --rm --net=host --name nginx-clickhouse \
  -v /var/log/nginx:/logs \
  -v /path/to/config:/config \
  -v /var/lib/nginx-clickhouse:/var/lib/nginx-clickhouse \
  -d mintance/nginx-clickhouse
```

### Build from Source

Requires Go 1.26+.

```sh
go build -o nginx-clickhouse .
./nginx-clickhouse -config_path=config/config.yml
```

### Build Docker Image

No local Go toolchain required -- builds inside Docker using multi-stage build.

```sh
make docker
```

## How It Works

1. On startup, saves any lines left in the disk buffer by a previous run (if disk buffer enabled)
2. Tails the NGINX access log file specified in configuration. In tail mode it resumes from the saved read position (if set) and finishes a rotated file left by a previous run first
3. Buffers incoming log lines in memory or on disk (up to `max_buffer_size`). In tail mode, reading pauses when the buffer is full
4. On a configurable interval (or when the buffer is full), parses the buffered lines using the NGINX log format
5. Batch-inserts parsed entries into ClickHouse via the native TCP protocol, with automatic retry on failure. A failed batch stays in the buffer and is retried unchanged
6. Saves the read position and removes the batch from the buffer only after it is saved
7. On shutdown (SIGTERM/SIGINT), flushes remaining buffer before exiting

## Input Modes

By default, nginx-clickhouse tails a log file continuously. Two additional modes are available:

### Bulk Loading (`-once`)

Read an entire log file from start to end, flush all entries, and exit. Useful for importing historical data.

```sh
./nginx-clickhouse -once -config_path=config/config.yml
```

The file is processed through the normal buffer/flush pipeline, so large files are handled in chunks without loading everything into memory.

When it ends, it logs `import finished` with the number of saved, rejected, unparseable, filtered and unsaved lines. Lines that a previous run left in the disk buffer are saved first and not counted. If ClickHouse is down at that moment, they are counted after all, and `recovered` says how many there are. The exit code is 1 if lines could not be saved, the import was stopped before the end of the input, or no line was usable. A few rejected or unparseable lines among good ones don't change the exit code, because importing the file again would add the good lines twice.

You can run an import while the service is running on the same host. The import then has no `/metrics` endpoint, because the port is in use. If the service uses a [disk buffer](#disk-buffer), give the import its own.

### Stdin (`-stdin`)

Read log lines from standard input instead of a file. Supports both piped input and continuous streaming.

```sh
# Pipe a compressed log file
zcat /var/log/nginx/access.log.1.gz | ./nginx-clickhouse -stdin -config_path=config/config.yml

# Stream from journald
journalctl -f -u nginx --output cat | ./nginx-clickhouse -stdin
```

When stdin reaches EOF (pipe closed), the remaining buffer is flushed and the process exits, with the same summary and exit code as `-once`. SIGTERM/SIGINT still work for early termination, and count as a normal end.

> **Note:** `-stdin` only replaces the log file source. All other configuration (ClickHouse connection, column mapping, log format) is still loaded from the config file.

If both `-stdin` and `-once` are set, `-stdin` takes priority.

## Configuration

Configuration is loaded from a YAML file (default: `config/config.yml`). All values can be overridden with environment variables.

### Environment Variables

| Variable | Description |
|---|---|
| `LOG_PATH` | Path to NGINX access log file |
| `CHECKPOINT_PATH` | JSON file for the saved read position (default with disk buffer: `<disk_path>/checkpoint.json`; tail mode only) |
| `FLUSH_INTERVAL` | Batch flush interval in seconds |
| `MAX_BUFFER_SIZE` | Max log lines to buffer before forcing a flush (default: `10000`) |
| `RETRY_MAX` | Max retry attempts on ClickHouse failure (default: `3`) |
| `RETRY_BACKOFF_INITIAL` | Initial retry backoff in seconds (default: `1`) |
| `RETRY_BACKOFF_MAX` | Maximum retry backoff in seconds (default: `30`) |
| `BUFFER_TYPE` | Buffer type: `memory` (default) or `disk` |
| `BUFFER_DISK_PATH` | Directory for disk buffer segments |
| `BUFFER_MAX_DISK_BYTES` | Max disk usage for buffer in bytes |
| `CIRCUIT_BREAKER_ENABLED` | Enable circuit breaker (`true`/`false`) |
| `CIRCUIT_BREAKER_THRESHOLD` | Consecutive failures before opening (default: `5`) |
| `CIRCUIT_BREAKER_COOLDOWN` | Seconds before half-open probe (default: `60`) |
| `CLICKHOUSE_HOST` | ClickHouse server hostname |
| `CLICKHOUSE_PORT` | ClickHouse native TCP port (default: `9000`) |
| `CLICKHOUSE_DB` | ClickHouse database name |
| `CLICKHOUSE_TABLE` | ClickHouse table name |
| `CLICKHOUSE_USER` | ClickHouse username |
| `CLICKHOUSE_PASSWORD` | ClickHouse password |
| `CLICKHOUSE_TLS` | Enable TLS (`true`/`false`) |
| `CLICKHOUSE_TLS_SKIP_VERIFY` | Skip TLS certificate verification (`true`/`false`) |
| `CLICKHOUSE_CA_CERT` | Path to CA certificate file |
| `CLICKHOUSE_TLS_CERT_PATH` | Path to client TLS certificate (for mTLS) |
| `CLICKHOUSE_TLS_KEY_PATH` | Path to client TLS private key (for mTLS) |
| `CLICKHOUSE_USE_SERVER_SIDE_BATCHING` | Delegate batching to ClickHouse async inserts (`true`/`false`) |
| `NGINX_LOG_TYPE` | NGINX log format name |
| `NGINX_LOG_FORMAT` | NGINX log format string |
| `NGINX_LOG_FORMAT_TYPE` | Log format type: `text` (default) or `json` |
| `ENRICHMENT_HOSTNAME` | Hostname to add to logs (`auto` for os.Hostname) |
| `ENRICHMENT_ENVIRONMENT` | Environment tag (e.g., `production`) |
| `ENRICHMENT_SERVICE` | Service name tag |
| `FILTER_RULES` | Filter rules in compact format: `expr:action[:sample_rate]` separated by `;` (see [Filtering & Sampling](#filtering--sampling)) |
| `ENRICHMENT_<key>` | Any other `ENRICHMENT_` var is added to the extra map (suffix lowercased, e.g. `ENRICHMENT_POD_NAMESPACE=default` sets `extra["pod_namespace"]`) |

### Full Config Example

See [`config-sample.yml`](config-sample.yml) for a ready-to-use template.

```yaml
settings:
  interval: 5                    # flush interval in seconds
  log_path: /var/log/nginx/access.log
  seek_from_end: false           # start reading from the end when there is no saved position
  # checkpoint_path: /var/lib/nginx-clickhouse/checkpoint.json # defaults to <disk_path>/checkpoint.json with disk buffer
  max_buffer_size: 10000         # flush when buffer exceeds this (prevents memory issues)
  retry:
    max_retries: 3
    backoff_initial_secs: 1
    backoff_max_secs: 30
  buffer:
    type: memory                 # "memory" (default) or "disk"
    # disk_path: /var/lib/nginx-clickhouse/buffer
    # max_disk_bytes: 1073741824 # 1GB
  circuit_breaker:
    enabled: false
    threshold: 5
    cooldown_secs: 60

clickhouse:
  db: metrics
  table: nginx
  host: localhost
  port: 9000                     # native TCP port (9440 for TLS)
  # tls: true                    # enable TLS
  # tls_insecure_skip_verify: false
  # ca_cert: /etc/ssl/clickhouse-ca.pem
  # tls_cert_path: /etc/ssl/client.crt  # client cert for mTLS
  # tls_key_path: /etc/ssl/client.key
  # use_server_side_batching: false     # delegate batching to ClickHouse async inserts
  credentials:
    user: default
    password:
  columns:                       # ClickHouse column -> NGINX variable mapping
    RemoteAddr: remote_addr
    RemoteUser: remote_user
    TimeLocal: time_local
    Request: request
    Status: status
    BytesSent: bytes_sent
    RequestTime: request_time
    HttpReferer: http_referer
    HttpUserAgent: http_user_agent
    # RefererDomain: _referrer_domain   # enrichment: domain from http_referer
    # UrlExtension: _url_extension      # enrichment: file extension from URL
    # IsBot: _is_bot                    # enrichment: bot detection (1/0)
    # BotName: _bot_name                # enrichment: bot identifier
    # Browser: _browser                 # enrichment: browser name
    # OS: _os                           # enrichment: operating system

nginx:
  log_type: main
  log_format_type: text        # "text" (default) or "json"
  log_format: '$remote_addr - $remote_user [$time_local] "$request" $status $bytes_sent "$http_referer" "$http_user_agent" $request_time'
```

## NGINX Setup

### 1. Define a Log Format

In `/etc/nginx/nginx.conf`:

```nginx
http {
    log_format main '$remote_addr - $remote_user [$time_local] "$request" $status $bytes_sent "$http_referer" "$http_user_agent" $request_time';
}
```

If you add `$upstream_*` variables, put them in quotes, both here and in the config: `"$upstream_response_time"`. They can hold several values, such as `0.900, 0.400`. Without quotes, only the first is read, and no error is shown.

### 2. Enable Access Log

In your site config (`/etc/nginx/sites-enabled/my-site.conf`):

```nginx
server {
    access_log /var/log/nginx/my-site-access.log main;
}
```

## JSON Access Logs

nginx-clickhouse supports NGINX's native JSON log format (`escape=json`) as an alternative to the traditional text format. JSON logs are more robust — no custom regex parsing, no escaping edge cases.

### 1. Configure NGINX JSON Log Format

In `/etc/nginx/nginx.conf`:

```nginx
log_format json_combined escape=json
'{'
  '"remote_addr":"$remote_addr",'
  '"request_method":"$request_method",'
  '"request_uri":"$request_uri",'
  '"status":$status,'
  '"body_bytes_sent":$body_bytes_sent,'
  '"request_time":$request_time,'
  '"http_referer":"$http_referer",'
  '"http_user_agent":"$http_user_agent",'
  '"time_local":"$time_local"'
'}';
```

### 2. Set Log Format Type in Config

```yaml
nginx:
  log_format_type: json
```

With JSON format, the `log_type` and `log_format` fields are not needed. The JSON keys in the log are mapped directly via the `columns` config.

## ClickHouse Setup

Create a table matching your column mapping. This schema uses compression codecs, monthly partitioning, and a 180-day TTL retention policy.

```sql
CREATE TABLE metrics.nginx (
    TimeLocal     DateTime    CODEC(Delta(4), ZSTD(1)),  -- delta on sequential timestamps
    Date          Date        DEFAULT toDate(TimeLocal),
    RemoteAddr    IPv6,                                   -- IPv4 is stored as ::ffff:a.b.c.d (use IPv4 if you have no IPv6 clients)
    RemoteUser    String      CODEC(ZSTD(1)),
    Request       String      CODEC(ZSTD(1)),
    Status        UInt16,
    BytesSent     UInt64      CODEC(Delta(4), ZSTD(1)),
    RequestTime   Float32     CODEC(Gorilla, ZSTD(1)),    -- Gorilla codec on slowly-varying floats
    HttpReferer   String      CODEC(ZSTD(1)),
    HttpUserAgent String      CODEC(ZSTD(1)),
    Hostname      LowCardinality(String),                 -- few distinct values
    Environment   LowCardinality(String),
    Service       LowCardinality(String),
    StatusClass   LowCardinality(String),
    RefererDomain LowCardinality(String),                -- derived from http_referer
    UrlExtension  LowCardinality(String),                -- file extension from request URL
    IsBot         UInt8         DEFAULT 0,               -- 1 = bot/crawler
    BotName       LowCardinality(String),                -- e.g. "Googlebot"
    BotClass      LowCardinality(String),                -- search, social, ai, seo-tool, etc.
    Browser       LowCardinality(String),                -- e.g. "Chrome"
    BrowserVersion String       CODEC(ZSTD(1)),
    OS            LowCardinality(String),                -- e.g. "Windows"
    DeviceType    LowCardinality(String)                 -- desktop, mobile, tablet
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(Date)
ORDER BY (Status, TimeLocal)
TTL TimeLocal + INTERVAL 180 DAY                          -- adjust retention as needed
SETTINGS ttl_only_drop_parts = 1,                         -- drop whole parts, not row-by-row
         non_replicated_deduplication_window = 100;       -- dedup window for plain MergeTree
```

Plain `MergeTree` needs `non_replicated_deduplication_window` for deduplication. For an existing table, add it with:

```sql
ALTER TABLE metrics.nginx MODIFY SETTING non_replicated_deduplication_window = 100;
```

`ReplicatedMergeTree` has a deduplication window by default. See [At-Least-Once Delivery](#at-least-once-delivery).

Values are converted to the column type. `-` and missing numbers are stored as 0, or as `NULL` in nullable columns. `$msec` can also go to `DateTime64(3)`, and `$https` to `Bool`. When NGINX tries several upstreams, numeric `upstream_*` fields are summed and `upstream_status` keeps the last status; use a `String` column to keep the text as logged. `$time_local` and `$time_iso8601` keep their UTC offset, so times are right even if NGINX, nginx-clickhouse and ClickHouse use different time zones; ClickHouse shows them in the column's or the server's time zone. Rows that can't be stored are skipped, logged, and counted in `nginx_clickhouse_lines_not_processed_total`.

## Prometheus Metrics

Available at `http://localhost:2112/metrics`:

| Metric | Description |
|---|---|
| `nginx_clickhouse_lines_processed_total` | Total log lines successfully saved |
| `nginx_clickhouse_lines_not_processed_total` | Total log lines that failed to save |
| `nginx_clickhouse_lines_read_total` | Total lines read from the log file |
| `nginx_clickhouse_parse_errors_total` | Total lines that failed to parse |
| `nginx_clickhouse_lines_filtered_total` | Total entries dropped by filter rules |
| `nginx_clickhouse_buffer_size` | Current number of lines in the buffer |
| `nginx_clickhouse_clickhouse_up` | Whether ClickHouse is reachable (1/0) |
| `nginx_clickhouse_flush_duration_seconds` | Time spent per flush (histogram) |
| `nginx_clickhouse_batch_size` | Number of entries per flush (histogram) |
| `nginx_clickhouse_circuit_breaker_state` | Circuit breaker state (0=closed, 1=open, 2=half-open) |
| `nginx_clickhouse_circuit_breaker_rejections_total` | Flushes rejected by circuit breaker |
| `nginx_clickhouse_ua_parse_duration_seconds` | Time spent parsing a user-agent string (histogram, cache misses only) |
| `nginx_clickhouse_ua_bot_total` | Total user-agent strings detected as bots |
| `nginx_clickhouse_ua_cache_hits_total` | UA parser cache hits |
| `nginx_clickhouse_ua_cache_misses_total` | UA parser cache misses |

## Reliability

### Retry with Backoff

When a ClickHouse write fails, the client retries with exponential backoff and full jitter. Configure via:

- `max_retries` — number of retry attempts (default: 3, set to 0 to disable)
- `backoff_initial_secs` — initial delay between retries (default: 1s)
- `backoff_max_secs` — maximum delay cap (default: 30s)

The backoff doubles each attempt with random jitter to avoid thundering herd.

A failed batch stays in the buffer and is retried unchanged on the next flush. Retries use the same `insert_deduplication_token`.

### At-Least-Once Delivery

Delivery is at-least-once. A crash between the insert and saving the read position (or removing the batch from the buffer) repeats that one batch.

Each batch is sent with an `insert_deduplication_token`, the same for all retries. If a reply is lost and the insert is repeated, ClickHouse ignores the duplicate when the table has a deduplication window. `ReplicatedMergeTree` has one by default. Plain `MergeTree` needs `non_replicated_deduplication_window = 100` (see [ClickHouse Setup](#clickhouse-setup)).

The token does not survive a restart, so a batch repeated after a restart is not recognized by the token.

### TLS / Secure Connections

For ClickHouse Cloud or any TLS-secured cluster:

```yaml
clickhouse:
  host: your-cluster.clickhouse.cloud
  port: 9440
  tls: true
  # tls_insecure_skip_verify: true    # only for self-signed certs
  # ca_cert: /etc/ssl/custom-ca.pem   # custom CA certificate
  # tls_cert_path: /etc/ssl/client.crt  # client certificate (mTLS)
  # tls_key_path: /etc/ssl/client.key   # client private key (mTLS)
```

The default ClickHouse secure native port is `9440`. Set `tls: true` to enable encrypted connections. For mutual TLS (mTLS), provide both `tls_cert_path` and `tls_key_path`.

### Connection Recovery

If the ClickHouse connection drops, it is automatically reset and re-established on the next retry attempt. No manual intervention needed.

### Graceful Shutdown

On `SIGTERM` or `SIGINT`, the service:
1. Flushes any remaining buffered log lines to ClickHouse
2. Closes the ClickHouse connection
3. Exits cleanly

This ensures no data loss during deployments or container restarts.

### Buffer Limits

The in-memory buffer is capped at `max_buffer_size` (default: 10,000 lines). When the buffer is full, it flushes immediately rather than waiting for the next interval. In tail mode, if the buffer is still full, reading pauses until there is room instead of dropping lines. `-once` and `-stdin` still drop lines when the buffer is full and count them as not processed.

### Disk Buffer

For crash recovery, enable disk-backed buffering:

```yaml
settings:
  buffer:
    type: disk
    disk_path: /var/lib/nginx-clickhouse/buffer
    max_disk_bytes: 1073741824  # 1GB
```

When enabled, log lines are written to append-only segment files on disk. If the process crashes, unprocessed segments are automatically replayed on restart. This provides at-least-once delivery.

Segment files are rotated at 10MB and deleted only after the batch is saved. A crash during a save no longer loses lines; the batch is replayed on restart. A failed batch stays in the buffer and is retried unchanged.

With a disk buffer, the default checkpoint path is `<disk_path>/checkpoint.json`.

Only one process can use a buffer directory at a time; a second one stops with an error. On Kubernetes, use the `Recreate` strategy, because a rolling update starts the new pod before the old one stops. For an import next to a running service, set `BUFFER_TYPE=memory` or another `BUFFER_DISK_PATH`.

### Read Position (Checkpoint)

In tail mode, nginx-clickhouse can save the read position in a JSON file (`settings.checkpoint_path` or `CHECKPOINT_PATH`). The position is saved after each batch is done. A restart continues there. If the position can't be saved, for example because the disk is full, an error is logged and logs are still sent, but a restart would then store the lines since the last saved position again.

With `buffer.type: disk`, the default is `<disk_path>/checkpoint.json`. With a memory buffer, it is off unless `checkpoint_path` is set, and a warning is logged. Without a checkpoint, a restart re-reads the log file from the start (duplicates), or with `seek_from_end` skips lines logged while the service was down.

`seek_from_end` only matters when there is no saved position. Only tail mode uses the checkpoint, not `-once` or `-stdin`.

The directory must be writable and persistent (use a volume in Docker or Kubernetes). To start over, stop the service and delete the file. The first start after upgrading has no saved position, so it follows `seek_from_end` as before.

### Log Rotation

While running, nginx-clickhouse follows the log file through rotation and truncation. If the log was rotated while the service was down, it looks next to the log for the old file by content (names such as `access.log.1` or `access-20261230.log`), finishes it, then reads the current file.

If the log was rotated several times while the service was down or reading was paused, the files in between are read too, oldest first. They need names like `access.log.1` or `access-20261230.log`. Compressed files are skipped with a warning; use logrotate `delaycompress`, and import what was skipped with `-stdin`. If the file read before is gone, reading continues with the oldest file written after it.

If reading fails, for example on a network drive, it is retried with growing pauses of up to 30 seconds, and the log file is opened again at the same position.

### Circuit Breaker

When ClickHouse is down for extended periods, the circuit breaker prevents wasting resources on retries:

```yaml
settings:
  circuit_breaker:
    enabled: true
    threshold: 5        # open after 5 consecutive failures
    cooldown_secs: 60   # wait 60s before probing
```

States:
- **Closed** (normal): all flushes proceed
- **Open**: flushes are skipped and lines stay in the buffer
- **Half-open**: after cooldown, one probe flush is attempted. Success closes the circuit; failure re-opens it.

Monitor via `nginx_clickhouse_circuit_breaker_state` (0=closed, 1=open, 2=half-open) and `nginx_clickhouse_circuit_breaker_rejections_total`.

### Server-Side Batching

By default, nginx-clickhouse batches log lines client-side using its internal buffer. Inserts are sent with `async_insert=0` explicitly, because ClickHouse 26.2+ enables async inserts by default. You can optionally delegate batching to ClickHouse's [async inserts](https://clickhouse.com/docs/en/optimize/asynchronous-inserts):

```yaml
clickhouse:
  use_server_side_batching: true
```

When enabled, each batch insert is sent with `async_insert=1`, `wait_for_async_insert=1` and `async_insert_busy_timeout_ms=200`. ClickHouse buffers the data server-side and flushes based on its own thresholds (`async_insert_max_data_size`, `async_insert_busy_timeout_ms`). The `wait_for_async_insert=1` setting ensures the insert only returns after the server flush completes, preserving at-least-once delivery guarantees.

Client-side buffering (interval-based flush, `max_buffer_size`) still applies — ClickHouse recommends batching even with async inserts for best throughput. The disk buffer is redundant when server-side batching is enabled (a warning is logged if both are active).

## Enrichments

Enrichments let you automatically inject additional fields into every log entry — hostname, environment, service name, and derived status class — without any changes to the NGINX log format.

Configure enrichments in the `settings` block:

```yaml
settings:
  enrichments:
    hostname: auto
    environment: production
    service: my-api

clickhouse:
  columns:
    Hostname: _hostname
    Environment: _environment
    Service: _service
    StatusClass: _status_class
```

Map enrichment fields to ClickHouse columns using the `_` prefix in the column mapping. Available enrichment fields:

| Field | Description |
|---|---|
| `_hostname` | Hostname of the machine running nginx-clickhouse (`auto` resolves via `os.Hostname()`, or set a literal value) |
| `_environment` | Environment tag (e.g., `production`, `staging`) |
| `_service` | Service name tag |
| `_status_class` | HTTP status class derived from the `status` field (e.g., `2xx`, `4xx`, `5xx`) |
| `_referrer_domain` | Domain extracted from the `http_referer` field (e.g., `https://example.com/page` → `example.com`) |
| `_url_extension` | File extension from the request URL (e.g., `GET /app.js?v=1` → `js`) |
| `_is_bot` | `1` if the user agent is a bot/crawler, `0` otherwise |
| `_bot_name` | Bot identifier (e.g., `Googlebot`, `GPTBot`), empty if not a bot |
| `_bot_class` | Bot category: `search`, `social`, `ai`, `seo-tool`, `monitor`, `scraper`, `other` |
| `_browser` | Browser name (e.g., `Chrome`, `Firefox`, `Safari`) |
| `_browser_version` | Browser major version (e.g., `120`) |
| `_os` | Operating system (e.g., `Windows`, `Linux`, `macOS`) |
| `_device_type` | Device class: `desktop`, `mobile`, `tablet`, `smarttv`, `console`, `unknown` |
| `_extra.<key>` | Arbitrary key-value pairs from the `enrichments.extra` map |

User-agent enrichments (`_is_bot`, `_bot_name`, `_bot_class`, `_browser`, `_browser_version`, `_os`, `_device_type`) are powered by [go-ua-parser](https://github.com/motiv8-team/go-ua-parser), which provides 1,150+ named bot signatures with heuristic fallback detection. Results are cached via sharded LRU for high throughput.

## Filtering & Sampling

Filter and sample parsed log entries before they are saved to ClickHouse. Rules use the [expr](https://expr-lang.org/) expression language and are evaluated post-parse against structured log fields.

### Configuration

```yaml
settings:
  filters:
    - expr: 'request contains "/health"'
      action: drop                         # drop health check noise
    - expr: 'status >= 200 && status < 300'
      action: drop
      sample_rate: 0.9                     # drop 90% of 2xx (keep 10%)
    - expr: 'request_time == 0'
      action: drop                         # drop cached responses
    - expr: 'status >= 500'
      action: keep                         # keep only 5xx
```

Each rule has:
- **`expr`** — boolean expression evaluated against log fields
- **`action`** — `drop` (remove matching entries) or `keep` (retain only matching entries)
- **`sample_rate`** (optional, 0-1) — fraction of matches affected by the action. On a `drop` rule, `0.9` means drop 90% of matches (keep 10%). On a `keep` rule, `0.1` means retain 10% of matches (drop the rest along with non-matching entries).

Rules are applied sequentially: drop rules remove entries first, then keep rules narrow the remainder.

### Available Fields

Expressions can reference any NGINX log field from your column mapping. Numeric fields are automatically converted for comparisons:

| Type | Fields |
|---|---|
| **Integer** | `status`, `bytes_sent`, `body_bytes_sent`, `request_length`, `connection`, `connections_active`, `connections_waiting` |
| **Float** | `request_time`, `upstream_response_time`, `upstream_connect_time`, `upstream_header_time`, `msec` |
| **String** | `remote_addr`, `remote_user`, `request`, `http_referer`, `http_user_agent`, and any other field |

### Expression Examples

```yaml
# Numeric comparisons (no type casting needed)
- expr: 'status >= 500'
- expr: 'request_time > 1.0'
- expr: 'bytes_sent == 0'

# String operations
- expr: 'request contains "/api/v2"'
- expr: 'http_user_agent contains "bot"'
- expr: 'request matches "^GET /health"'      # regex

# Combined conditions
- expr: 'status == 200 && request contains "/health"'
- expr: 'status >= 400 || request_time > 5'
```

### Environment Variable

For simple rules, use the `FILTER_RULES` env var with compact `expr:action[:sample_rate]` format, separated by `;`:

```sh
FILTER_RULES="status >= 500:keep;request_time == 0:drop"
```

> **Note:** `FILTER_RULES` uses `:` as a delimiter. Expressions containing `:` (e.g., URLs) should use YAML config instead.

### Validation

Filter expressions are compiled and validated at startup. Invalid expressions cause the service to exit with an error. Use `-check` to validate filters without starting:

```
✓ Filters: 3 rules compiled
```

Monitor `nginx_clickhouse_lines_filtered_total` to track how many entries are being dropped.

### Health Checks

`GET /livez` on port 2112 returns `200 OK` while the process runs.

`GET /healthz` on port 2112 returns:
- `200 OK` — ClickHouse is reachable
- `503 Service Unavailable` — ClickHouse is unreachable

`/healthz` connects to ClickHouse if there is no connection yet, so it does not return 503 before the first insert. While an insert is running, it returns the last known result.

Use `/livez` for the liveness probe and `/healthz` for the readiness probe:

```yaml
livenessProbe:
  httpGet:
    path: /livez
    port: 2112
  initialDelaySeconds: 10
  periodSeconds: 30
readinessProbe:
  httpGet:
    path: /healthz
    port: 2112
  initialDelaySeconds: 5
  periodSeconds: 10
```

### Kubernetes Deployment

Example manifests are provided in [`examples/kubernetes/`](examples/kubernetes/) for two deployment modes:

- **Sidecar**: runs alongside NGINX in the same pod, reads logs from a shared `emptyDir` volume
- **DaemonSet**: one instance per node, reads from a `hostPath` log directory

Both manifests set `CHECKPOINT_PATH` to a writable volume and use `/livez` for liveness and `/healthz` for readiness.

The manifests include Downward API integration for automatic pod metadata enrichment (pod name, namespace, node name, pod IP) via `ENRICHMENT_*` env vars.

See the [Kubernetes examples README](examples/kubernetes/README.md) for full setup instructions.

## Logging

All logs are emitted as structured JSON (via logrus), making them easy to parse, ship, and alert on:

```json
{"entries":150,"level":"info","msg":"saved log entries","time":"2026-03-22T12:00:00Z"}
{"error":"connection refused","level":"error","msg":"can't save logs","time":"2026-03-22T12:00:05Z"}
```

## Grafana Dashboard

A pre-built Grafana dashboard is included in [`grafana/dashboard.json`](grafana/dashboard.json).

**Requirements:** [Official Grafana ClickHouse plugin](https://grafana.com/grafana/plugins/grafana-clickhouse-datasource/) (v4.0+), Grafana 10+.

**Import:** Grafana > Dashboards > Import > Upload JSON file. Set the `Database` and `Table` template variables to match your config.

**Panels (16):**

| Row | Panels |
|---|---|
| **Overview** | Total Requests, RPS, Error Rate %, Avg Response Time, P95, P99 |
| **Traffic** | Requests by Status Class (stacked bar), Requests by Method (donut) |
| **Performance** | Response Time (avg/p95/p99), Error Rate Over Time, Bandwidth, RPS Over Time |
| **Top N** | Top 10 URLs, Top 10 Client IPs, Top 10 User Agents |
| **Logs** | Slow & Error Requests table (status >= 400 or response time > 1s) |

Template variables: `database` (default: `metrics`), `table` (default: `nginx`).

## Config Validation

Run `-check` to validate your configuration without starting the service:

```sh
./nginx-clickhouse -config_path=config/config.yml -check
```

Output:
```
✓ Config loaded
✓ Log format: JSON
✓ Filters: 3 rules compiled
✓ Log file: /var/log/nginx/access.log
✓ ClickHouse connection: OK (localhost:9000)
✓ Database: OK ("metrics" exists)
✓ Table: OK ("metrics.nginx" exists)
✓ Columns: OK (8/8 columns match)

All checks passed.
```

Validates: config syntax, unknown or repeated config keys (the service itself only logs a warning for them), log file existence, ClickHouse connectivity, database/table existence, and column mapping against the actual table schema. Exits with code 1 if any check fails.

## Parse Preview (`-parse`)

`-check` confirms the config loads. `-parse` shows what it does to real lines. It reads log lines from stdin and prints one JSON object per line with the raw parsed fields, the value each ClickHouse column would receive (enrichments included), mapped fields that are missing or invalid, and which filter rule (if any) drops it. Nothing is sent to ClickHouse, and no connection is needed.

```sh
tail -n 20 /var/log/nginx/access.log | ./nginx-clickhouse -config_path=config/config.yml -parse
```

Output (one line per log entry, formatted here for readability):
```json
{
  "line": 1,
  "fields": {"remote_addr": "66.249.66.1", "request": "GET /health HTTP/1.1", "status": "200", "request_time": "0.001", "...": "..."},
  "columns": {"RemoteAddr": "66.249.66.1", "Status": 200, "StatusClass": "2xx", "IsBot": "1", "BotName": "Googlebot", "TimeLocal": "2026-11-03T10:00:00Z", "Upstream": null},
  "missing": ["upstream_response_time"],
  "filter": {"kept": false, "rule": 0, "expr": "request contains \"/health\""}
}
```

- `error` (with `raw`) appears instead when a line doesn't match `log_format` or isn't valid JSON.
- `missing` lists mapped source fields the line doesn't contain. This usually means `log_format` and `columns` disagree.
- `invalid` lists mapped source fields whose value can't be converted, such as text in a numeric field.
- A `null` column value is stored as `NULL` in nullable columns and as `0` or `""` in others. Non-nullable date columns, and `Enum` columns without an element for 0, reject the row instead.
- `filter` appears when filters are configured. `rule` is the index of the dropping rule (`-1` = kept). Sampled rules are assumed to apply their action, and their indices are listed in `sampled`, since the real outcome is random. A rule whose expression fails on the line is listed in `errors` and keeps the line.

`-parse` doesn't see your table, so it can't catch problems that depend on column types, such as an IPv6 client in an `IPv4` column. Rows rejected for those reasons are logged when the service inserts them. It also shows numeric fields as numbers, while a `String` column stores the text as logged.

Exits with code 1 if any line failed to parse, had missing or invalid fields, or made a filter expression fail, or if the config has no columns or has unknown or repeated keys, so it can also gate config changes in CI. Pipe through `jq` to dig in, e.g. `... -parse | jq 'select(.filter.kept == false)'`.

## Working with AI Agents

- **[Agent skills](skills/README.md)** teach Claude Code, Codex, Cursor and other agents to configure and troubleshoot nginx-clickhouse, and to query the logs. Install them with `npx skills add mintance/nginx-clickhouse`.
- **[Querying with an AI assistant](docs/querying-with-ai.md)** explains how to connect an assistant to ClickHouse through the official [ClickHouse MCP server](https://github.com/ClickHouse/mcp-clickhouse) with a read-only user.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, code style, and pull request guidelines.

## License

[Apache License 2.0](LICENSE)
