---
name: nginx-clickhouse
description: Set up, test, run and troubleshoot nginx-clickhouse, the command-line tool that ships NGINX access logs to ClickHouse. Use when writing or changing its config (log_format, column mapping, enrichments, filters), importing old log files, or finding out why log lines are missing, rejected or duplicated in ClickHouse.
license: Apache-2.0
compatibility: Needs the nginx-clickhouse binary or Docker image (the -parse mode needs v1.0.21 or later). Everything except -parse also needs access to ClickHouse over its native port.
---

# nginx-clickhouse

Reads NGINX access logs, maps fields to columns, and inserts batches into ClickHouse. It only writes. To query the logs, use the `nginx-clickhouse-query` skill.

Full reference: https://github.com/mintance/nginx-clickhouse#readme

## Modes

| Command | What it does | Writes data |
|---|---|---|
| `nginx-clickhouse -parse < lines.log` | Prints what each line becomes, as JSON. Doesn't connect to ClickHouse | No |
| `nginx-clickhouse -check` | Tests the config, connection, table and column names | No |
| `nginx-clickhouse -once` | Imports the whole file at `log_path`, then exits | **Yes** |
| `nginx-clickhouse -stdin` | Imports lines from stdin until it closes | **Yes** |
| `nginx-clickhouse` | Follows `log_path` until stopped | **Yes** |

Add `-config_path=FILE` to any of them; the default is `config/config.yml`. Logs go to stderr as JSON, and `-parse` and `-check` print results to stdout.

## Rules

- Get the user's approval before running a mode that writes, creating or altering tables, or restarting the service. Say which host, database and table it affects. The `-parse` and `-check` modes are safe to run freely.
- Never import the same lines twice. There is no deduplication, so each import adds the rows again.
- Don't print passwords from the config or environment.
- Misspelled or wrongly indented config keys are ignored without a warning. If every line fails with `line does not match log_format`, first check that `nginx.log_format` is spelled and indented correctly.
- Environment variables override the config file. If a setting seems to be ignored, look for `CLICKHOUSE_*`, `LOG_PATH`, `NGINX_LOG_*` and `FILTER_RULES`. The README lists them all.

## Set up or change a config

1. Find the `log_format` that the site's `access_log` directive uses. Copy it into `nginx.log_format` exactly. For `escape=json` formats, set `nginx.log_format_type: json` instead; `log_format` isn't needed.

   In text formats, `$upstream_*` variables must be in quotes, in NGINX too: `"$upstream_response_time"`. They can hold several values, such as `0.900, 0.400`. Without quotes, only the first is read, and no error is shown.
2. Map columns under `clickhouse.columns` as `ColumnName: nginx_variable`, without the `$`. Names that start with `_` are enrichments, such as `_hostname`, `_status_class` or `_is_bot`.

   ```yaml
   settings:
     interval: 5
     log_path: /var/log/nginx/access.log
   clickhouse:
     db: metrics
     table: nginx
     host: localhost
     port: 9000            # native port, not HTTP 8123
     credentials: {user: default, password: ""}
     columns:
       TimeLocal: time_local
       RemoteAddr: remote_addr
       Request: request
       Status: status
       IsBot: _is_bot
   nginx:
     log_type: main
     log_format: '$remote_addr - $remote_user [$time_local] "$request" $status $bytes_sent "$http_referer" "$http_user_agent"'
   ```

3. Preview real lines, and fix the config until this exits with 0:

   ```sh
   tail -n 50 /var/log/nginx/access.log | nginx-clickhouse -parse -config_path=config.yml
   ```

4. Create the table if needed. The README has a recommended schema.
5. Run `-check`. It compares column names, not types, so a passing check doesn't prove that rows will be accepted.
6. Compare the time zone of the log lines with the one nginx-clickhouse runs in. If they differ, stored times will be wrong. See [Time zones](#time-zones).
7. Start it, then confirm that rows arrive with the right time.

## Read `-parse` output

One JSON object per line:

| Key | Meaning |
|---|---|
| `error` | The line doesn't match `log_format`, or isn't a JSON object |
| `missing` | Mapped fields the line doesn't have. `log_format` and `columns` disagree |
| `invalid` | Values that can't be converted, such as text in a numeric field |
| `columns` | The value for each column. `null` means there is no value. It is stored as NULL in nullable columns and as 0 in other numeric columns. `String` columns get the text from the log, such as `-`. Date and time columns that aren't nullable reject the row |
| `filter` | `kept: false` means a filter drops the line. `expr` is the rule, and `errors` lists rules that failed. For rules listed in `sampled`, the result is random in real use; `-parse` assumes the rule applies. With a rule that drops 90% of matching lines, `kept: false` means "probably dropped" |

The exit code is 1 if any line has `error`, `missing`, `invalid` or a filter error. A line dropped by a filter is not a failure.

`-parse` doesn't know the column types. It can't show that an IPv6 address won't fit an `IPv4` column.

## Import old logs

```sh
zcat access.log.2.gz | nginx-clickhouse -stdin -config_path=config.yml
```

- **Don't trust the exit code.** `-once` and `-stdin` exit with 0 even when nothing was saved. Look for `can't save logs` in the output, add up `entries` from the `saved log entries` messages, and check for `rejected`.
- **Only one instance per host.** Every writing mode needs port 2112 for metrics and stops with `metrics server failed` if the service already uses it. Import from another host or a container with its own network, or stop the service first.
- **Avoid overlap.** Import only files the running service hasn't read.

## Time zones

The time in `$time_local` is stored without its offset: `10:00:00 +0200` is read as 10:00 in the time zone nginx-clickhouse runs in. The Docker image runs in UTC. If NGINX logs in another time zone, stored times are shifted. Set both to the same zone, preferably UTC, and compare a new row with its log line. Map `$time_local` to `DateTime` columns; `$time_iso8601` values are rejected.

## Rows are missing

Work through these in order. The metrics are at `http://HOST:2112/metrics`, all prefixed `nginx_clickhouse_`.

| Check | Likely cause |
|---|---|
| `lines_read_total` isn't growing | Wrong `log_path`, no read permission, or no traffic |
| `parse_errors_total` grows | `log_format` doesn't match. Run `-parse` on recent lines |
| `lines_filtered_total` grows | Filters drop them. Look at `filter` in `-parse` |
| `clickhouse_up` is 0, or the log says `can't save logs` | Connection, credentials, or a column missing from the table. Run `-check` |
| The log says `rejecting row` | The value doesn't fit the column type. The message names the column |
| All counters look fine | Look at the right database and table, and check for shifted times |

`lines_not_processed_total` counts a line again on every failed attempt, so it can be higher than the number of lines lost.

**Duplicates after a restart:** the service reads the file from the start each time it starts. Set `settings.seek_from_end: true` to avoid that. Lines written while it was down are then skipped.
