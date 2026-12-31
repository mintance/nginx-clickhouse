# CLAUDE.md

## Project Overview

nginx-clickhouse is a Go microservice that tails NGINX access logs and batch-inserts parsed entries into ClickHouse using the native TCP protocol. It supports both traditional text log formats and JSON access logs (`log_format escape=json`), and provides log enrichment (auto-hostname, environment, service tags, status class, referrer domain, URL extension, bot detection, browser/OS/device via user-agent parsing). It features retry with exponential backoff, optional disk buffering for crash recovery, circuit breaker, optional server-side batching via ClickHouse async inserts, structured JSON logging, and Prometheus metrics.

## Architecture

```
main.go                    → Entry point: tail, buffer, flush loop, graceful shutdown, /healthz, /livez, -check, -parse (offline line preview)
config/config.go           → YAML config + env var overrides (structured types)
nginx/nginx.go             → Parses NGINX log lines using gonx (configurable log format)
nginx/json.go              → Parses NGINX JSON access logs (log_format escape=json) and applies enrichments
filter/filter.go           → Expression-based filtering and sampling (expr-lang/expr)
clickhouse/clickhouse.go   → Client struct: connection mgmt, retry-wrapped Save, health check, async inserts, derived enrichments (referrer domain, URL extension, UA parsing via go-ua-parser)
clickhouse/convert.go      → Destination-type conversion and scratch-column row validation before appending to a ClickHouse batch
retry/retry.go             → Exponential backoff with full jitter
buffer/buffer.go           → Buffer interface + MemoryBuffer
buffer/disk.go             → DiskBuffer: segment-file append, rotation, crash recovery replay
buffer/lock_unix.go        → Lock that keeps a buffer directory to one process (no-op in lock_other.go)
tail/tail.go               → Tails the log file through rotation, finds rotated files on startup, reports line positions
checkpoint/checkpoint.go   → JSON store for the log read position (resume after restart)
circuitbreaker/circuitbreaker.go → Circuit breaker (closed/open/half-open states)
skills/                    → Agent skills for users of the tool; update them when flags, config keys or behavior change
```

Flow: open disk buffer and checkpoint → replay recovered lines → tail log (resume from saved position, find rotated file if needed) → buffer lines (memory or disk; pause reading in tail mode when full) → periodic flush (or buffer-full trigger) → parse → filter/sample → retry-wrapped batch insert with dedup token → commit batch (save position, then remove from buffer) → graceful shutdown on SIGTERM.

## Build & Run

```bash
make build                # Static Linux binary (CGO_ENABLED=0)
make docker               # Docker image (multi-stage, scratch-based)
make test                 # Unit tests with race detector
make test-integration     # Integration tests (requires ClickHouse on :9000)
make test-e2e             # End-to-end tests with the built binary (requires ClickHouse)
make coverage             # Combined coverage of all three suites (requires ClickHouse)
make lint                 # gofmt + go vet
go run main.go            # Run locally (reads config/config.yml by default)
```

## Configuration

- YAML config: see `config-sample.yml` for full reference
- Default ClickHouse port: 9000 (native TCP protocol)
- All settings overridable via env vars (see README for full table)
- Key config sections: settings (interval, buffer, checkpoint_path, retry, circuit_breaker), clickhouse (connection, columns mapping, server-side batching), nginx (log format)

## Dependencies

- Go 1.26 (as declared in go.mod)
- `ClickHouse/clickhouse-go/v2` — ClickHouse native TCP client
- `satyrius/gonx` — NGINX log format parsing
- `sirupsen/logrus` — structured JSON logging
- `prometheus/client_golang` — Prometheus metrics
- `expr-lang/expr` — Expression evaluation for log filtering
- `motiv8-team/go-ua-parser` — User-agent parsing and bot detection
- `gopkg.in/yaml.v2` — YAML config parsing
- No external deps for retry, buffer, or circuit breaker (pure Go stdlib)

## Pre-Push Checklist

Always run before committing or pushing:

```bash
gofmt -w .                              # Format all files
test -z "$(gofmt -l . | grep -v '^vendor/')"  # Verify no unformatted files
go vet ./...                            # Static analysis
go test ./... -race                     # All tests with race detector
```

CI will reject PRs that fail any of these checks.

## Git Conventions

- Branch from `master`
- Commit format: `type: description` (e.g., `fix:`, `chore:`, `feat:`)
- PRs merged to `master` trigger deployment

## Code Conventions

- Standard Go formatting (`gofmt`), verified by `go vet`
- Google Go Style Guide: doc comments on all exports, `errors.Is`, lowercase error strings, import grouping (stdlib, third-party, project)
- Naming: initialisms ALL_CAPS (`DB`), no `Get` prefix, short receiver names
- Error handling: `logrus.Fatal` for startup, `logrus.WithError(err).Error()` for runtime, `fmt.Errorf("context: %w", err)` for wrapping
- Logging: JSON formatter, `WithFields` for structured context
- Concurrency: `sync.Mutex` in buffer, clickhouse client, circuit breaker; `flushMu` in main lets one flush run at a time and guards the line totals
- Modern Go: `maps.Keys`, `slices.Collect`, `slices.Sort`, `any`, `errors.Is`, `math/rand/v2`

## Testing

```bash
go test ./... -v -race              # 218 unit tests across 10 packages
go test ./clickhouse/ -v -tags integration  # Integration tests (requires ClickHouse)
```

Packages with tests: main (17 unit + 19 e2e), tail (26), checkpoint (11), retry (7), buffer (35), circuitbreaker (5), clickhouse (30 unit + 19 integration), config (34), filter (26), nginx (27).

## CI/CD

- `.github/workflows/test.yml` — lint (gofmt + vet), unit tests, integration tests with ClickHouse service container, combined coverage upload to Codecov. Runs on PRs and pushes to master.
- `.github/workflows/release.yml` — auto version bump, GitHub release with binary, multi-arch Docker push to Docker Hub + GitHub Container Registry. Runs on PR merge to master.
