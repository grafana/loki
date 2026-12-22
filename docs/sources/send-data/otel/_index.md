---
title: Ingesting logs to Loki using OpenTelemetry Collector
menuTitle:  OpenTelemetry
description: Configuring the OpenTelemetry Collector to send logs to Loki.
aliases: 
- ../clients/k6/
weight: 200
---

[//]: # 'Shared content for configuring the OTEL collector to import logs to Loki'
[//]: # 'This content is located in /loki/docs/sources/shared/otel.md'

# Ingesting logs to Loki using OpenTelemetry Collector

{{< docs/shared source="loki" lookup="otel.md" version="<LOKI_VERSION>">}}

Here are some example configs to change the default mapping of OTLP to Loki format:

#### Example 1

```yaml
limits_config:
  otlp_config:
    resource_attributes:
      attributes_config:
        - action: index_label
          attributes:
            - service.group
```

With the example config, here is how various kinds of Attributes would be stored:

* Store all 18 Resource Attributes mentioned earlier and `service.group` Resource Attribute as index labels.
* Store remaining Resource Attributes as Structured Metadata.
* Store all the Scope and Log Attributes as Structured Metadata.

#### Example 2

```yaml
limits_config:
  otlp_config:
    resource_attributes:
      ignore_defaults: true
      attributes_config:
        - action: index_label
          regex: service.group
```

With the example config, here is how various kinds of Attributes would be stored:

* **Only** store `service.group` Resource Attribute as index labels.
* Store remaining Resource Attributes as Structured Metadata.
* Store all the Scope and Log Attributes as Structured Metadata.

#### Example 3

```yaml
limits_config:
  otlp_config:
    resource_attributes:
      attributes_config:
        - action: index_label
          regex: service.group
    scope_attributes:
      - action: drop
        attributes:
          - method.name
    log_attributes:
      - action: structured_metadata
        attributes:
          - user.id
      - action: drop
        regex: .*
```

With the example config, here is how various kinds of Attributes would be stored:

* Store all 18 Resource Attributes mentioned earlier and `service.group` Resource Attribute as index labels.
* Store remaining Resource Attributes as Structured Metadata.
* Drop Scope Attribute named `method.name` and store all other Scope Attributes as Structured Metadata.
* Store Log Attribute named `user.id` as Structured Metadata and drop all other Log Attributes.

## Handle large attributes such as stack traces

By default, Loki stores OpenTelemetry log attributes as [structured metadata](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/structured-metadata/). Two per-line limits apply to them:

- `max_structured_metadata_size`: the total size of structured metadata per log line, 64KB by default.
- `max_structured_metadata_entries_count`: the number of structured metadata entries per log line, 128 by default.

A large log attribute — for example `exception.stacktrace`, which some OpenTelemetry SDK log integrations attach when a log records an exception — can push a log line over these limits. The distributor rejects such entries with an HTTP 400 (non-retryable) response and counts them in the `loki_discarded_samples_total` metric with reason `structured_metadata_too_large` or `structured_metadata_too_many`; other valid entries in the same push request may still be ingested. For the exact error messages, refer to [Troubleshoot ingestion errors](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/troubleshooting/troubleshoot-ingest/#error-structured-metadata-too-large).

If your stack traces are being rejected, use one of the following mitigations.

### Move the stack trace into the log body

Use the OpenTelemetry Collector [transform processor](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/processor/transformprocessor) to append the stack trace to the log body and delete the attribute:

```yaml
processors:
  transform/stacktrace:
    log_statements:
      - context: log
        statements:
          - set(body, Concat([body, attributes["exception.stacktrace"]], "\n")) where attributes["exception.stacktrace"] != nil
          - delete_key(attributes, "exception.stacktrace") where attributes["exception.stacktrace"] != nil
service:
  pipelines:
    logs:
      processors: [transform/stacktrace] # append to your existing processors list
```

The `set` statement must come before `delete_key`. The stack trace then counts against the log line size limit instead: `max_line_size`, 256KB by default, with `max_line_size_truncate` available to truncate rather than reject oversized lines. If you collect logs with Grafana Alloy, the [otelcol.processor.transform](https://grafana.com/docs/alloy/latest/reference/components/otelcol/otelcol.processor.transform/) component applies the same statements.

### Drop the attribute or adjust the limits

- If you don't need stack traces in Loki, drop the attribute at ingest with a `log_attributes` rule using `action: drop` under `limits_config.otlp_config` (Example 3 above shows the pattern). Rules are applied first-match-wins, so place the specific attribute before any catch-all regex.
- On self-managed Loki, you can raise `max_structured_metadata_size` or `max_structured_metadata_entries_count` for a tenant through runtime overrides.
- On Grafana Cloud, contact support to discuss limit adjustments.

## Index and query `trace_id` and `span_id`

In the [OpenTelemetry Logs Data Model](https://opentelemetry.io/docs/specs/otel/logs/data-model/), `TraceId` and `SpanId` are top-level `LogRecord` fields (core metadata), not resource, scope, or log attributes. Because they are core `LogRecord` fields rather than attributes, Loki handles them differently from OTLP attributes:

- **Always stored as structured metadata:** When `LogRecord.TraceId` or `LogRecord.SpanId` is non-empty, Loki encodes it as a lowercase hexadecimal string and attaches it to the log entry as [structured metadata](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/structured-metadata/) under `trace_id` (32 hex characters) or `span_id` (16 hex characters).
- **Unaffected by `otlp_config` attribute rules:** Rules under `limits_config.otlp_config` (`resource_attributes`, `scope_attributes`, and `log_attributes`) apply only to attributes, not to the core `LogRecord.TraceId` and `LogRecord.SpanId` fields. Unlike `severity_text` (which has `severity_text_as_label`), `trace_id` and `span_id` cannot be promoted to stream index labels or dropped via `otlp_config`. (If your logs also send `trace_id` or `span_id` inside `LogRecord.Attributes`, `log_attributes` rules affect only those log attributes.)
- **Not indexed as stream labels:** Loki does not store `trace_id` or `span_id` in the TSDB stream index because every trace or span produces a unique ID, which would create unbounded stream cardinality.

### Search logs by `trace_id` and `span_id`

Because `trace_id` and `span_id` are structured metadata rather than stream index labels, you cannot use them inside a stream selector (for example, `{trace_id="..."}` is not valid because a stream selector requires at least one indexed label matcher). Instead, select one or more indexed stream labels first, then filter on `trace_id` or `span_id` using a [label filter expression](https://grafana.com/docs/loki/<LOKI_VERSION>/query/log_queries/#label-filter-expression):

```logql
{service_name="my-service"} | trace_id="3c0e3dcd33e74f4d8cbb8ebf4975e1a2"
```

```logql
{service_name="my-service"} | span_id="1223ad1223ad1223"
```

Because Loki attaches structured metadata to returned log entries, metric queries over filtered logs can exceed the per-query series limit (`max_query_series`). Use [`keep` or `drop`](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/structured-metadata/#querying-structured-metadata) stages to retain only the labels needed for the metric:

```logql
count_over_time({service_name="my-service"} | trace_id="3c0e3dcd33e74f4d8cbb8ebf4975e1a2" | keep service_name [5m])
```

### Indexing and query acceleration

Without a secondary index, Loki executes a `trace_id` or `span_id` query by loading all chunks matching the stream selector (`{...}`) in the query time range and scanning each entry's structured metadata.

To speed up lookups for a specific `trace_id` or `span_id` across large log volumes:

- **[Full-Text Index (Experimental)](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/full-text-index/):** In Kafka-based microservices deployments, the Full-Text Index indexes structured metadata values and narrows candidate time ranges for equality filters such as `{service_name="my-service"} | trace_id="3c0e3dcd33e74f4d8cbb8ebf4975e1a2"`.
- **[Bloom filters (Deprecated)](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/bloom-filters/):** If bloom filtering is enabled, place `| trace_id="..."` or `| span_id="..."` before any parser, label-format, `drop`, or `keep` stage so Loki can skip chunks that do not contain the target value. Refer to [Query acceleration](https://grafana.com/docs/loki/<LOKI_VERSION>/query/query_acceleration/) for supported query patterns.
