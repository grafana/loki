---
name: loki-http-api
description: Call the Grafana Loki HTTP API for log ingest, LogQL queries, label discovery, tailing, and component status. Use when writing clients, curl examples, Alloy/OTLP push paths, multi-tenant X-Scope-OrgID headers, or debugging /ready and /metrics endpoints.
---

# Loki HTTP API

Canonical reference: [Loki HTTP API](https://grafana.com/docs/loki/latest/reference/loki-http-api/)
(also linked from the README as the API documentation).

Authentication is not part of the Loki API itself. Typical patterns from the docs:

- Single-tenant self-hosted: often no auth; put a reverse proxy in front if needed.
- Multi-tenant self-hosted: send `X-Scope-OrgID` on every request.
- Grafana Enterprise Logs: HTTP basic auth (tenant as username, access policy token as password).
- Grafana Cloud: HTTP basic auth with instance ID and Cloud Access Policy token.

## Ingest

Exposed by `distributor`, `write`, and `all` components:

- `POST /loki/api/v1/push` — Loki push API
- `POST /otlp/v1/logs` — OTLP HTTP logs (`endpoint` should be `http://<LOKI_ADDR>/otlp` for the OpenTelemetry Collector)

Default push encoding is Snappy-compressed protobuf with
`Content-Type: application/x-protobuf`. JSON push uses
`Content-Type: application/json` with `streams[].stream` labels and
`values` entries `[timestamp_ns, line]` (optional structured-metadata object
as a third element). Unknown JSON fields are rejected with HTTP 400.

Clients that push logs include Grafana Alloy and other integrations under
[Send data](https://grafana.com/docs/loki/latest/send-data/). Prefer Alloy for
new collection pipelines (Promtail is feature-complete).

## Query

Exposed by `querier`, `query-frontend`, `read`, and `all`. Requests must use
valid LogQL:

| Method | Path | Use |
| --- | --- | --- |
| `GET` | `/loki/api/v1/query` | Instant query |
| `GET` | `/loki/api/v1/query_range` | Range query |
| `GET` | `/loki/api/v1/labels` | Label names |
| `GET` | `/loki/api/v1/label/<name>/values` | Label values |
| `GET` | `/loki/api/v1/series` | Streams matching selectors |
| `GET` | `/loki/api/v1/index/stats` | Index stats |
| `GET` | `/loki/api/v1/index/volume` | Volume |
| `GET` | `/loki/api/v1/index/volume_range` | Volume over time |
| `GET` | `/loki/api/v1/patterns` | Pattern detection |
| `GET` | `/loki/api/v1/tail` | WebSocket near-real-time tail |

Common query parameters include `query`, `limit`, `start`, `end`, `step`, and
`direction`. Prefer `query_range` for complete historical retrieval; `tail` is
for near-real-time observation and is not a substitute for full history.

Example range query from the docs:

```bash
curl -G -s "http://localhost:3100/loki/api/v1/query_range" \
  --data-urlencode 'query={job="varlogs"}' \
  --data-urlencode 'limit=100'
```

Grafana Cloud-style instant query:

```bash
curl -u "<LOKI_INSTANCE_ID>:<CLOUD_ACCESS_POLICY_TOKEN>" \
  -G -s "<LOKI_URL>/loki/api/v1/query" \
  --data-urlencode 'query=sum(rate({job="varlogs"}[10m])) by (level)' | jq
```

## Status and ops

Available on components as documented:

- `GET /ready` — readiness
- `GET /metrics` — Prometheus metrics
- `GET /config` — current config
- `GET /loki/api/v1/status/buildinfo` — build info
- `GET /log_level`, `GET /services`, ring endpoints under `/distributor/ring`,
  `/compactor/ring`, and related paths
- Flush/shutdown endpoints such as `POST /flush` on ingester/`write`/`all`

See [references/endpoints.md](references/endpoints.md) for a compact list.

When writing client code, read the API doc section for request/response
schemas, deprecated paths, and microservices vs single-binary exposure. Do not
invent endpoints or headers beyond what that reference documents.
