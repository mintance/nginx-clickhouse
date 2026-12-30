# Querying NGINX Logs with an AI Assistant

nginx-clickhouse only writes data, and querying is ClickHouse's job. To ask an AI assistant (Claude Code, Claude Desktop, or any MCP client) questions like *"which endpoints started returning 5xx in the last hour?"*, connect it to ClickHouse using the official [ClickHouse MCP server](https://github.com/ClickHouse/mcp-clickhouse). Then install the query skill so it writes correct queries for this table.

## 1. Create a Read-Only User

Use a dedicated user that can only read the logs table. The user's grants are the real security boundary; the MCP server's own read-only mode is a second layer.

```sql
CREATE USER ai_reader IDENTIFIED BY 'change-me'
    SETTINGS max_execution_time = 30, max_result_rows = 10000, result_overflow_mode = 'break';

GRANT SELECT ON metrics.nginx TO ai_reader;
```

The settings cap runaway queries: 30s per query, and results are truncated at 10,000 rows.

## 2. Connect the MCP Server

> **Port gotcha:** nginx-clickhouse writes over the **native TCP** protocol (port `9000` / `9440`), but the ClickHouse MCP server speaks the **HTTP** interface (port `8123`, or `8443` with TLS). Make sure the HTTP port is reachable from wherever the assistant runs. Pointing the MCP server at `9000` fails with `Port 9000 is for clickhouse-client program`.

The server runs with [uv](https://docs.astral.sh/uv/) and is read-only by default (`CLICKHOUSE_ALLOW_WRITE_ACCESS=false`).

**Claude Code:**

```sh
claude mcp add clickhouse \
  -e CLICKHOUSE_HOST=clickhouse.internal \
  -e CLICKHOUSE_PORT=8123 \
  -e CLICKHOUSE_SECURE=false \
  -e CLICKHOUSE_USER=ai_reader \
  -e CLICKHOUSE_PASSWORD=change-me \
  -e CLICKHOUSE_DATABASE=metrics \
  -- uv run --with mcp-clickhouse --python 3.12 mcp-clickhouse
```

**Claude Desktop** (`~/Library/Application Support/Claude/claude_desktop_config.json`), or any client that uses the `mcpServers` format:

```json
{
  "mcpServers": {
    "clickhouse": {
      "command": "uv",
      "args": ["run", "--with", "mcp-clickhouse", "--python", "3.12", "mcp-clickhouse"],
      "env": {
        "CLICKHOUSE_HOST": "clickhouse.internal",
        "CLICKHOUSE_PORT": "8123",
        "CLICKHOUSE_SECURE": "false",
        "CLICKHOUSE_USER": "ai_reader",
        "CLICKHOUSE_PASSWORD": "change-me",
        "CLICKHOUSE_DATABASE": "metrics"
      }
    }
  }
}
```

With TLS, set `CLICKHOUSE_SECURE=true` and `CLICKHOUSE_PORT=8443`, plus `CLICKHOUSE_CA_CERT` for a private CA. See the [mcp-clickhouse README](https://github.com/ClickHouse/mcp-clickhouse) for every option, including running it as a shared HTTP server.

## 3. Install the Query Skill

The assistant can find the column names by itself, but not what they mean. The [`nginx-clickhouse-query`](../skills/nginx-clickhouse-query/SKILL.md) skill explains the columns, how to write fast queries for this table, and what to watch out for. It comes with [example queries](../skills/nginx-clickhouse-query/references/queries.md). See [skills/README.md](../skills/README.md) to install it.

If your assistant doesn't support skills, paste the text of `SKILL.md` into its instructions.

Either way, tell the assistant about your setup in the project's `CLAUDE.md` or `AGENTS.md`. For example:

```markdown
NGINX logs are in the ClickHouse table `metrics.nginx`. Query them through the `clickhouse` MCP server.
Health checks are not stored, and only 10% of 2xx requests are, so multiply 2xx counts by 10.
```

The sampling line matters most. If your `filters` drop or sample traffic, plain counts and error rates are wrong, and the assistant can't see that in the data.
