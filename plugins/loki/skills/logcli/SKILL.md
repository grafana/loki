---
name: logcli
description: Query Grafana Loki with the LogCLI command-line client. Use when installing or building logcli, authenticating to a Loki address, running LogQL queries, listing labels or series, formatting queries, or estimating volume from the terminal.
---

# LogCLI

LogCLI is a query client for Loki. It cannot ingest logs. Docs:
[LogCLI getting started](https://grafana.com/docs/loki/latest/query/logcli/getting-started/).

## Install

Prefer a release binary matching the Loki version from
[GitHub releases](https://github.com/grafana/loki/releases), or build from this
repo:

```bash
make logcli
# optional
cp cmd/logcli/logcli /usr/local/bin/logcli
```

Shell completion (from the docs):

```bash
eval "$(logcli --completion-script-bash)"   # ~/.bashrc
eval "$(logcli --completion-script-zsh)"    # ~/.zshrc
```

## Connect

Set the server address (flag or env; env wins when both are set):

```bash
export LOKI_ADDR=http://localhost:3100
logcli query '{service_name="website"}'
```

Auth and tenancy flags / env vars documented by LogCLI:

| Flag | Env |
| --- | --- |
| `--addr` | `LOKI_ADDR` (default `http://localhost:3100`) |
| `--username` | `LOKI_USERNAME` |
| `--password` | `LOKI_PASSWORD` |
| `--bearer-token` | `LOKI_BEARER_TOKEN` |
| `--bearer-token-file` | `LOKI_BEARER_TOKEN_FILE` |
| `--org-id` | `LOKI_ORG_ID` (`X-Scope-OrgID`) |
| `--ca-cert` | `LOKI_CA_CERT_PATH` |
| `--cert` / `--key` | `LOKI_CLIENT_CERT_PATH` / `LOKI_CLIENT_KEY_PATH` |
| `--tls-skip-verify` | `LOKI_TLS_SKIP_VERIFY` |

Grafana Cloud example from the docs:

```bash
export LOKI_ADDR=https://logs-us-west1.grafana.net
export LOKI_USERNAME=<username>
export LOKI_PASSWORD=<password>
logcli query '{service_name="website"}'
```

## Commands

Primary commands (from `logcli help` / `cmd/logcli`):

| Command | Purpose |
| --- | --- |
| `query` | Range LogQL query (default lookback via `--since`, default `1h`) |
| `instant-query` | Instant metric query |
| `labels` | Label names or values |
| `series` | Matching streams |
| `fmt` | Format a LogQL query |
| `stats` | Index stats for a query |
| `volume` / `volume_range` | Estimated log volume |
| `detected-fields` | Detected fields for a query |
| `delete create\|list\|cancel` | Log deletion requests |

Useful shared / query flags:

- `-q` / `--quiet` — suppress query metadata
- `--stats` / `--warnings`
- `-o` / `--output` — `default`, `raw`, or `jsonl`
- `-z` / `--timezone` — `Local` or `UTC`
- `--limit` — entry limit (default `30`; `0` fetches all)
- `--since`, `--from`, `--to` — time window
- `--step`, `--interval`, `--batch` — metric / batching controls
- `-t` / `--tail` or `-f` / `--follow` — tail (on `query`)
- `--forward` — scan forwards
- `--stdin` — take log input from stdin (offline pipeline experiments)

Examples:

```bash
logcli query '{job="varlogs"} |= "error" --since=1h --limit=100 -o raw'
logcli labels
logcli labels job
logcli series '{job=~".+"}' --analyze-labels
logcli fmt '{job="varlogs"} |= "error" | logfmt'
logcli instant-query 'rate({job="varlogs"}[5m])'
logcli volume --since=24h '{job="varlogs"}'
```

For parallel downloads, LogCLI documents `--parallel-duration`,
`--parallel-max-workers`, `--part-path-prefix`, `--merge-parts`, and related
flags—read `logcli query --help` before using them.

See [references/commands.md](references/commands.md). Prefer `logcli --help` and
the docs over inventing flags.
