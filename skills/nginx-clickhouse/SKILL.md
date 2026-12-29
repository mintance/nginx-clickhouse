---
name: nginx-clickhouse
description: Set up, test, run and troubleshoot nginx-clickhouse, the command-line tool that ships NGINX access logs to ClickHouse. Use when writing or changing its config (log_format, column mapping, enrichments, filters), importing old log files, or finding out why log lines are missing, rejected or duplicated in ClickHouse.
license: Apache-2.0
compatibility: Needs the nginx-clickhouse binary or Docker image (the -parse mode needs v1.0.21 or later). Everything except -parse also needs access to ClickHouse over its native port.
---

# nginx-clickhouse

Reads NGINX access logs, maps fields to columns, and inserts batches into ClickHouse. To query the logs, use the `nginx-clickhouse-query` skill.

The [README](https://github.com/mintance/nginx-clickhouse#readme) documents every mode, setting and environment variable, and has a recommended table schema. Read it before you write a config. This skill covers what is easy to get wrong.

## Rules

- `-parse` and `-check` never write data, so run them freely. `-once`, `-stdin` and running without a mode **do write**. Get the user's approval before you run those, create or alter a table, or restart the service. Say which host, database and table it affects.
- Never import the same lines twice. There is no deduplication.
- Don't print passwords from the config or environment.
- Test every config change on real lines, and fix the config until this exits with 0:

  ```sh
  tail -n 50 /var/log/nginx/access.log | nginx-clickhouse -parse -config_path=config.yml
  ```

## Traps

**Config**
- Misspelled or wrongly indented keys are ignored without a warning.
- Environment variables override the file: `CLICKHOUSE_*`, `LOG_PATH`, `NGINX_LOG_*`, `FILTER_RULES`.
- `clickhouse.port` is the native port (9000, or 9440 with TLS), not HTTP 8123.
- `nginx.log_format` must match the format that the site's `access_log` uses, character for character.
- In text formats, put `$upstream_*` variables in quotes, in NGINX too: `"$upstream_response_time"`. They can hold several values, such as `0.900, 0.400`. Without quotes only the first is read, and no error is shown.
- Map `$time_local` to a `DateTime` column. `$time_iso8601` values are rejected.

**Time zones**
- The offset in `$time_local` is ignored: `10:00:00 +0200` is read as 10:00 in the time zone nginx-clickhouse runs in, which is UTC in the Docker image. Run both in the same zone, preferably UTC, and compare a new row with its log line.

**What the checks can't show**
- `-parse` doesn't know the column types, so it can't show that an IPv6 address won't fit an `IPv4` column. For filter rules listed in `sampled`, it assumes that the rule applies; in real use the result is random.
- `-check` compares column names, not types.

**Imports and restarts**
- `-once` and `-stdin` exit with 0 even when nothing was saved. Look for `can't save logs` and `rejected` in the output, and add up `entries` from the `saved log entries` messages.
- They need port 2112, so they stop with `metrics server failed` if the service runs on the same host.
- The service reads the file from the start each time it starts, which duplicates rows. `settings.seek_from_end: true` avoids that, but skips lines written while it was down.

## Rows are missing

Work through these in order. The metrics are at `http://HOST:2112/metrics`, all prefixed `nginx_clickhouse_`.

| Check | Likely cause |
|---|---|
| `lines_read_total` isn't growing | Wrong `log_path`, no read permission, or no traffic |
| `parse_errors_total` grows | `log_format` doesn't match. Run `-parse` on recent lines |
| `lines_filtered_total` grows | Filters drop them. Look at `filter` in the `-parse` output |
| `clickhouse_up` is 0, or the log says `can't save logs` | Connection, credentials, or a column missing from the table. Run `-check` |
| The log says `rejecting row` | The value doesn't fit the column type. The message names the column |
| All counters look fine | Look at the right database and table, and check for shifted times |

`lines_not_processed_total` counts a line again on every failed attempt, so it can be higher than the number of lines lost.
