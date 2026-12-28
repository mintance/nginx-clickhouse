# Agent Skills

Instructions that teach AI coding agents to work with nginx-clickhouse. They use the open [Agent Skills](https://agentskills.io) format, which Claude Code, Codex, Cursor and others support.

| Skill | Use it to |
|---|---|
| [`nginx-clickhouse`](nginx-clickhouse/SKILL.md) | Write and test a config, import old logs, and find out why rows are missing |
| [`nginx-clickhouse-query`](nginx-clickhouse-query/SKILL.md) | Answer questions about your traffic from the logs in ClickHouse |

## Install

With the [skills CLI](https://github.com/vercel-labs/skills), which finds the agents you have installed:

```sh
npx skills add mintance/nginx-clickhouse
```

Or copy the folders yourself. For Claude Code, for all your projects:

```sh
git clone --depth 1 https://github.com/mintance/nginx-clickhouse.git
mkdir -p ~/.claude/skills
cp -r nginx-clickhouse/skills/nginx-clickhouse* ~/.claude/skills/
```

Then ask your agent something like "preview my NGINX config with nginx-clickhouse" or "which endpoints returned the most 5xx errors today?". For traffic questions, [connect the agent to ClickHouse](../docs/querying-with-ai.md) first.
