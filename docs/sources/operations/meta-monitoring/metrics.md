---
title: Key metrics for monitoring Loki
menuTitle: Key Metrics
description: Describes the most important Loki metrics for detecting negative trends and abnormal behavior.
weight: 500
---

# Key metrics for monitoring Loki

Loki exposes many metrics, and each component behaves differently under load. This page focuses on the highest-signal metrics for detecting negative trends early.

{{< admonition type="note" >}}
The example queries on this page are PromQL. Run them against the Prometheus-compatible data source where your Loki metrics are stored (for example, Prometheus, Mimir, or Grafana Cloud Metrics).
{{< /admonition >}}

For setup and prebuilt dashboards and alerts, refer to:

- [Deploy Loki meta-monitoring](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/meta-monitoring/deploy/)
- [Install dashboards, alerts, and recording rules](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/meta-monitoring/mixins/)

## Request error rate

Watch request failures first. A sustained increase in 5xx responses is usually the earliest sign of user-visible impact.

Key metric:

- `loki_request_duration_seconds`, a histogram with the labels `method`, `route`, `status_code`, and `ws`. Use the `_count` and `_bucket` suffixes to derive request rate and latency percentiles.

{{< admonition type="note" >}}
`cluster`, `namespace`, and `job` in the example queries on this page come from your Prometheus scrape configuration, not from Loki itself. They are not labels on the metric.
{{< /admonition >}}

Example query:

```promql
100 * sum(rate(loki_request_duration_seconds_count{status_code=~"5.."}[2m])) by (cluster, namespace, job, route)
/
sum(rate(loki_request_duration_seconds_count[2m])) by (cluster, namespace, job, route)
```

Abnormal behavior:

- Any sustained increase in 5xx ratio.
- The Loki mixin alert `LokiRequestErrors` fires when this ratio is greater than 10% for 15 minutes.

## Request latency (p99)

Latency degradation can appear before hard failures. Track p99 for read and write routes.

Key metric:

- `loki_request_duration_seconds_bucket` (histogram buckets of the same metric described in [Request error rate](#request-error-rate))

Example query:

```promql
histogram_quantile(0.99, sum(rate(loki_request_duration_seconds_bucket[1m])) by (le, cluster, namespace, job, route))
```

Abnormal behavior:

- Rising p99 over time, especially in query-frontend and distributor paths.
- The Loki mixin alert `LokiRequestLatency` fires when p99 exceeds 1 second for 15 minutes. This alert excludes tail and scheduler routes, so the example query above can show a higher p99 than the alert reacts to.

## Panics

Panics are high-severity faults and should stay at zero.

Key metric:

- `loki_panic_total`

Example query:

```promql
sum(increase(loki_panic_total[10m])) by (cluster, namespace, job)
```

Abnormal behavior:

- Any value above zero. The Loki mixin alert `LokiRequestPanics` treats this as critical.

## Discarded samples

Discarded samples indicate data that Loki rejected or dropped. This is one of the most important ingestion-quality signals.

Key metric:

- `loki_discarded_samples_total` (counter with labels including `tenant` and `reason`, plus `retention_hours`, `policy`, and `format`)

Example query:

```promql
topk(10, sum by (tenant, reason) (rate(loki_discarded_samples_total{cluster="$cluster", namespace="$namespace"}[$__rate_interval])))
```

Abnormal behavior:

- Increasing discard rate.
- New or growing `reason` values (for example, tenant limits or stream limits).

## Compaction health

Compaction issues can silently degrade read performance and retention behavior over time.

{{< admonition type="note" >}}
Prior to Loki 4.0 the compaction and retention metrics used a `loki_boltdb_shipper_` prefix for historical reasons.
The compactor emitted these metrics regardless of which index type you use, including TSDB.
After removing the legacy BoltDB Shipper index, the prefix has been renamed to `loki_tsdb_shipper_`.
{{< /admonition >}}

Key metrics:

- `loki_tsdb_shipper_compactor_running`
- `loki_tsdb_shipper_compact_tables_operation_last_successful_run_timestamp_seconds`
- `loki_tsdb_shipper_compact_tables_operation_total`
- `loki_tsdb_shipper_compact_tables_operation_duration_seconds`

Example queries:

```promql
sum(loki_tsdb_shipper_compactor_running) by (cluster, namespace)
```

```promql
time() - (loki_tsdb_shipper_compact_tables_operation_last_successful_run_timestamp_seconds > 0)
```

Abnormal behavior:

- More than one compactor running. Only one compactor instance should run at a time. Running more than one can lead to data loss. The Loki mixin alert `LokiTooManyCompactorsRunning` fires when more than one compactor runs for 5 minutes.
- No successful compaction for multiple hours. The mixin alert `LokiCompactorHasNotSuccessfullyRunCompaction` triggers when the last successful run is more than 3 hours old, and fires after that condition holds for 1 additional hour, so it takes about 4 hours in total to alert.

## Ingester health and flush behavior

Ingester pressure often appears as memory growth, poor chunk utilization, or flush backlog.

Key metrics:

- `loki_ingester_memory_streams`
- `loki_ingester_memory_stream_shards`
- `loki_ingester_memory_chunks`
- `loki_ingester_flush_queue_length`
- `loki_ingester_chunk_utilization`
- `loki_ingester_chunks_flushed_total`

Example queries:

```promql
sum(loki_ingester_memory_streams{cluster="$cluster", namespace="$namespace"})
```

The share of in-memory streams that were created by stream sharding in the distributors:

```promql
sum(loki_ingester_memory_stream_shards{cluster="$cluster", namespace="$namespace"})
/
sum(loki_ingester_memory_streams{cluster="$cluster", namespace="$namespace"})
```

```promql
sum(loki_ingester_flush_queue_length{cluster="$cluster", namespace="$namespace"})
```

Abnormal behavior:

- Persistent growth in in-memory streams or chunks.
- Increasing flush queue length.
- Low chunk utilization for long periods.

## Distributor throughput

Throughput changes help identify upstream sender issues, sudden traffic shifts, or ingestion bottlenecks.

Key metrics:

- `loki_distributor_bytes_received_total`
- `loki_distributor_lines_received_total`

Example queries:

```promql
sum(rate(loki_distributor_bytes_received_total{cluster="$cluster", namespace="$namespace"}[$__rate_interval]))
```

```promql
sum(rate(loki_distributor_lines_received_total{cluster="$cluster", namespace="$namespace"}[$__rate_interval]))
```

Abnormal behavior:

- Sharp drops (possible data path interruption).
- Unexpected spikes (possible overload or noisy tenants).

## Ingestion by stream label (experimental)

To measure how much data each cluster and team sends to a shared tenant, set these limits in `limits_config` or in a tenant's runtime overrides.

```yaml
limits_config:
  usage_tracker_labels: [cluster, team]
  usage_tracker_max_cardinality: 100
```

Tracking is off by default. Set `usage_tracker_labels: []` to disable it for a tenant.
Use stream label names, including the normalized names of OTLP attributes promoted to index labels.
Loki prefixes each configured name with `label_` to keep it distinct from scrape labels.
Missing labels have an empty value.

The first 100 distinct combinations in this example get their own counters on each process.
Other combinations share one group with `overflow="true"` and empty label values.
Both counters share the same groups, so each process exposes at most 202 series for this tenant on `/metrics`.
A scrape removes groups that have been idle for more than 15 minutes.
Changing the labels or the limit resets that tenant's counters.

- `loki_usage_tracker_bytes_received_total` counts log lines and structured metadata during parsing, before validation. Retries count again. OTLP resource and scope metadata count once under the resource labels. Each record's line and metadata count under its final stream labels.
- `loki_usage_tracker_bytes_discarded_total` counts bytes reported by distributor and ingester discard checks. Ingester replicas can each report a discard. Use these counters separately when estimating traffic and diagnosing rejections.

Include the overflow group when summing per-tenant rates.

```promql
sum by (tenant, label_cluster, label_team, overflow) (
  rate(loki_usage_tracker_bytes_received_total[5m])
)
```

## Kafka-based ingestion (experimental)

{{< admonition type="note" >}}
These metrics only apply if you've enabled [Kafka-based ingestion](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/kafka/), an experimental write-path feature.
{{< /admonition >}}

**Key metrics:**

- `loki_kafka_client_partition_reader_consumption_lag_seconds`: the single most important Kafka health signal. Growing lag means ingesters can't keep up with the rate at which the distributor produces records.
- `loki_distributor_kafka_appends_total` (label `status`): produce success and failure rate. A rising failure rate means writes aren't reaching Kafka.
- `loki_distributor_kafka_latency_seconds`: produce latency. A sustained increase points to Kafka broker pressure or network issues.
- `loki_kafka_client_partition_reader_fetch_errors_total`: errors fetching records from Kafka brokers. This should stay near zero.

**Example queries:**

```promql
# Consumption lag p99 by partition state
histogram_quantile(0.99, sum(rate(loki_kafka_client_partition_reader_consumption_lag_seconds_bucket{phase="running", cluster="$cluster", namespace="$namespace"}[$__rate_interval])) by (le, cluster, namespace))
```

```promql
# Kafka produce error rate
sum(rate(loki_distributor_kafka_appends_total{status="fail", cluster="$cluster", namespace="$namespace"}[$__rate_interval])) by (cluster, namespace)
```

**Abnormal behavior:**

- Consumption lag growing over time (ingesters can't keep up with the produce rate).
- Any sustained produce failures.
- Rising produce latency (broker pressure, network issues, or too few partitions).
- Fetch errors (broker unavailability or a protocol version mismatch).

For a complete list of Kafka metrics, refer to [Kafka-based ingestion](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/kafka/#monitoring-kafka-ingestion).

## Object store operations

Object store latency and failures directly impact query and retention workflows.

Key metrics:

- `loki_objstore_bucket_operations_total`
- `loki_objstore_bucket_operation_failures_total`
- `loki_objstore_bucket_operation_duration_seconds`

Example queries:

```promql
sum by (operation) (rate(loki_objstore_bucket_operation_failures_total{cluster="$cluster", namespace="$namespace"}[$__rate_interval]))
```

```promql
histogram_quantile(0.99, sum(rate(loki_objstore_bucket_operation_duration_seconds_bucket{cluster="$cluster", namespace="$namespace"}[$__rate_interval])) by (le, operation))
```

Abnormal behavior:

- Growing failure rates by operation.
- Increasing p99 latency for `get`, `get_range`, or `upload`.

Connection-level metrics (all object storage backends):

- `net_conntrack_dialer_conn_attempted_total`
- `net_conntrack_dialer_conn_established_total`
- `net_conntrack_dialer_conn_failed_total`
- `net_conntrack_dialer_conn_closed_total`

These metrics come from the HTTP transport Loki uses to talk to object storage, and apply to every supported backend (S3, GCS, Azure Blob Storage, and others), not only S3. Filter by the label `dialer_name="objstore"` to isolate object store connections from any other connection-tracking metrics in the same process.

Abnormal behavior:

- Non-zero rate of failed connections.
- High rate of closed connections under ordinary load.

## Resource and runtime health

Resource pressure can explain or predict service degradation before alert thresholds are crossed.

Common signals to track:

- Container CPU usage
- Container memory working set
- Go heap in use
- Disk read and write rates
- Container restarts

Abnormal behavior:

- Repeated restart spikes.
- Sustained CPU saturation.
- Memory growth without recovery.

## Loki Canary (end-to-end data verification)

If you run Loki Canary, use it as an end-to-end correctness signal, not only a performance signal.

Key metrics:

- `loki_canary_missing_entries_total`
- `loki_canary_spot_check_missing_entries_total`
- `loki_canary_response_latency_seconds_bucket`

Example query:

```promql
sum(increase(loki_canary_missing_entries_total{cluster=~"$cluster", namespace=~"$namespace"}[$__range]))
/
sum(increase(loki_canary_entries_total{cluster=~"$cluster", namespace=~"$namespace"}[$__range]))
* 100
```

Abnormal behavior:

- Any non-zero missing rate sustained over time.

## Internal error log rate

Internal logs provide fast context when metrics indicate degradation.

Key metric:

- `loki_internal_log_messages_total`

Use this metric with component logs to correlate where failures begin.

## Retention and sweeper progress

Retention and sweeper lag can cause storage growth and delayed data lifecycle actions.

Key metrics:

- `loki_compactor_apply_retention_last_successful_run_timestamp_seconds`
- `loki_tsdb_shipper_retention_sweeper_marker_file_processing_current_time`
- `loki_tsdb_shipper_retention_sweeper_chunk_deleted_duration_seconds_count`

Example query:

```promql
time() - (loki_tsdb_shipper_retention_sweeper_marker_file_processing_current_time{cluster="$cluster", namespace="$namespace"} > 0)
```

Abnormal behavior:

- Increasing sweeper lag.
- Falling delete throughput or sustained delete failures.

## Version tracking

During a rollout, it helps to know which Loki version each component is running, and to catch a rollout that gets stuck partway through.

Key metric:

- `loki_build_info`: a gauge that is always `1`, with `version`, `revision`, `branch`, and `goversion` labels identifying the build.

Example query:

```promql
count by (version) (loki_build_info{cluster="$cluster", namespace="$namespace"})
```

Abnormal behavior:

- More than one `version` value present outside of an active rollout window usually means a rollout is stuck or a component failed to update.

## Next steps

- Install and keep the latest Loki mixin dashboards and alerts.
- Build component-specific alerts on top of these baseline signals.
- Pair metrics with Loki component logs, including `metrics.go`, during incident response.
