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
- Delivery is at-least-once. There is no client-side deduplication: avoid importing the same lines twice. Retries of one batch carry an `insert_deduplication_token`, which ClickHouse uses only if the table has a deduplication window (ReplicatedMergeTree by default; plain MergeTree needs `non_replicated_deduplication_window = 100`). The token does not survive a restart.
- Don't print passwords from the config or environment.
- Test every config change on real lines, and fix the config until this exits with 0:

  ```sh
  tail -n 50 /var/log/nginx/access.log | nginx-clickhouse -parse -config_path=config.yml
  ```

## Traps

**Config**
- Misspelled or wrongly indented keys are ignored. The tool logs a warning for each, and `-check` fails. Before v1.0.23 there was no warning.
- Environment variables override the file: `CLICKHOUSE_*`, `LOG_PATH`, `CHECKPOINT_PATH`, `NGINX_LOG_*`, `FILTER_RULES`.
- `clickhouse.port` is the native port (9000, or 9440 with TLS), not HTTP 8123.
- `nginx.log_format` must match the format that the site's `access_log` uses, character for character.
- In text formats, put `$upstream_*` variables in quotes, in NGINX too: `"$upstream_response_time"`. They can hold several values, such as `0.900, 0.400`. Without quotes only the first is read, and no error is shown.
- Map `$time_local` or `$time_iso8601` to a `DateTime` column. Before v1.0.23, `$time_iso8601` values were rejected there.
- Numbers can also go to `Decimal`, `$msec` to `DateTime64(3)`, `$https` to `Bool`, and `$status` to an `Enum` with elements named `'200'`, `'404'` and so on. `-` and empty values become `NULL` in nullable `IPv4`, `IPv6` and `UUID` columns. Before v1.0.25, such rows were rejected.

**Time zones**
- Times are stored as the exact moment, using the offset in the log. ClickHouse shows it in the time zone of the column or the server.
- Before v1.0.23 the offset was ignored, and the time was read in the time zone nginx-clickhouse ran in (UTC in the Docker image). Rows stored by an older version can be shifted.

**What the checks can't show**
- `-parse` doesn't know the column types, so it can't show that an IPv6 address won't fit an `IPv4` column. For filter rules listed in `sampled`, it assumes that the rule applies; in real use the result is random.
- `-check` compares column names, not types.

**Imports and restarts**
- `-once` and `-stdin` end with an `import finished` message that counts saved, rejected, unparseable (`parse_errors`), filtered and unsaved lines. The exit code is 1 if lines are unsaved, the import stopped early, or no line was usable. A few rejected lines still give 0, so read the counts.
- After a failed import, don't just run it again: if `saved` isn't 0, those rows are added twice. With a disk buffer, the next run saves the unsaved lines.
- A disk buffer directory belongs to one process. To import while the service runs, set `BUFFER_TYPE=memory` or another `BUFFER_DISK_PATH`.
- Before v1.0.23 the exit code was always 0, there was no summary, and an import stopped with `metrics server failed` if the service ran on the same host.
- In tail mode the read position is saved after each batch (`settings.checkpoint_path`; with a disk buffer it defaults to `<disk_path>/checkpoint.json`) and a restart continues there. Without a checkpoint (memory buffer and no `checkpoint_path`), a restart reads the file from the start, which duplicates rows; `seek_from_end: true` avoids that but skips lines written while it was down. `seek_from_end` only matters when there is no saved position. `-once` and `-stdin` don't use the checkpoint. Before v1.0.24 there was no checkpoint.
- After rotation while the service was down, it finds the old file next to the log by content (e.g. `access.log.1`) and finishes it before the current file. Files in between are read too, if they have names like `access.log.1` or `access-20261230.log`. Compressed ones are skipped with a warning: use logrotate `delaycompress`, and import them with `-stdin`. If the file read before is gone, it continues with the oldest file written after it.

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
