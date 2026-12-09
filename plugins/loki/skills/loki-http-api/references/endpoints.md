# Loki HTTP endpoints (summary)

From `docs/sources/reference/loki-http-api.md`:

## Ingest

- `POST /loki/api/v1/push`
- `POST /otlp/v1/logs`

## Query

- `GET /loki/api/v1/query`
- `GET /loki/api/v1/query_range`
- `GET /loki/api/v1/labels`
- `GET /loki/api/v1/label/<name>/values`
- `GET /loki/api/v1/series`
- `GET /loki/api/v1/index/stats`
- `GET /loki/api/v1/index/volume`
- `GET /loki/api/v1/index/volume_range`
- `GET /loki/api/v1/patterns`
- `GET /loki/api/v1/tail`

## Status

- `GET /ready`
- `GET /log_level`
- `GET /metrics`
- `GET /config`
- `GET /loki/api/v1/exposed-config`
- `GET /services`
- `GET /loki/api/v1/status/buildinfo`

Multi-tenant header: `X-Scope-OrgID`.
