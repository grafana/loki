---
name: logql
description: Write and explain Grafana Loki LogQL queries. Use when building log stream selectors, log pipelines, parsers, filters, or metric queries such as rate and count_over_time, or when helping users query Loki in Grafana, LogCLI, or the HTTP API.
---

# LogQL

LogQL is Loki's query language. Official reference:
[Query Loki](https://grafana.com/docs/loki/latest/query/).

Loki indexes timestamps and labels, not full log text. Queries therefore start
with a **log stream selector** and may append a **log pipeline**.

```logql
{ log stream selector } | log pipeline
```

## Stream selector

Label matchers inside `{}`:

- `=` exactly equal
- `!=` not equal
- `=~` regex match (fully anchored)
- `!~` regex does not match

Examples:

```logql
{service_name="nginx", status="500"}
{name =~ "mysql.+"}
{name !~ `mysql-\d+`}
```

Prefer low-cardinality labels for stream selection. High-cardinality fields
belong in structured metadata or parsed labels—see
[Understand labels](https://grafana.com/docs/loki/latest/get-started/labels/).

## Log pipeline

Stages run left to right. Useful building blocks from the docs:

**Line filters**

- `|=` contains string
- `!=` does not contain
- `|~` regex contains
- `!~` regex does not contain

**Parsers** (extract labels from the line)

- `| logfmt`
- `| json`
- `| pattern "<pattern>"`
- `| regexp "<regex>"`
- `| unpack`

**Label filters** after parsing, for example `duration > 10s`.

**Formatters** such as `| line_format` and `| label_format`.

Full example from the docs:

```logql
{container="query-frontend",namespace="loki-dev"} |= "metrics.go" | logfmt | duration > 10s and throughput_mb < 500
```

Use backticks for regex literals to avoid double-escaping, for example `` `\w+` ``.

## Metric queries

Wrap a log range in a function to derive metrics. Common range aggregations:

- `rate(log-range)` — entries per second
- `count_over_time(log-range)` — entry count in range
- `bytes_rate(log-range)` — bytes per second
- `bytes_over_time(log-range)` — bytes in range
- `absent_over_time(log-range)` — alert when a stream is missing

Examples:

```logql
count_over_time({job="mysql"}[5m])
rate({job="mysql"} |= "error" != "timeout" | json | duration > 10s [1m])
```

Unwrapped range aggregations and Prometheus-style aggregations (`sum`,
`avg`, `topk`, …) are documented in
[Metric queries](https://grafana.com/docs/loki/latest/query/metric_queries/).

## How to run a query

- Grafana Explore / Logs Drilldown
- [LogCLI](https://grafana.com/docs/loki/latest/query/logcli/) (`logcli` skill)
- HTTP APIs `/loki/api/v1/query` and `/loki/api/v1/query_range` (`loki-http-api` skill)

Validate syntax with `logcli fmt '<query>'` when LogCLI is available.

See [references/query-patterns.md](references/query-patterns.md) for short
copy-paste patterns. Do not invent LogQL functions or operators that are absent
from the published docs.
