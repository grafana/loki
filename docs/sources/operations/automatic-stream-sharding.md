---
title: Manage large volume log streams with automatic stream sharding
menuTitle: Automatic stream sharding
description: Describes how to control issues around the per-stream rate limit using automatic stream sharding.
weight: 
---

# Manage large volume log streams with automatic stream sharding

Automatic stream sharding can keep streams under a `desired_rate` by adding new labels and values to
existing streams. When properly tuned, this can eliminate issues where log producers are rate limited due to the
per-stream rate limit.

Automatic stream sharding is enabled by default (`shard_streams.enabled` defaults to `true`). To tune it or confirm it's on:

1. Check or set the global [`limits_config`](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/#limits_config) in the Loki configuration file:

   ```yaml
   limits_config:
     shard_streams:
       enabled: true
   ```

1. Optionally lower the `desired_rate` in bytes if you find that the system is still hitting the `per_stream_rate_limit`:

   ```yaml
   limits_config:
     shard_streams:
       enabled: true
       desired_rate: 2MiB
   ```

   The `desired_rate` defaults to `1536KB` (1.5MB), which is below the default `per_stream_rate_limit` of `3MB`. This gives Loki some headroom to shard a stream before it hits the per-stream rate limit. For more detail on tuning `per_stream_rate_limit` itself, refer to [Understanding Loki configuration limits](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/loki-limits/#per_stream_rate_limit).

1. Optionally set `max_shard_count` to cap the number of shards Loki can create for a single stream:

   ```yaml
   limits_config:
     shard_streams:
       enabled: true
       max_shard_count: 64
   ```

   `max_shard_count` defaults to `0`, which means unlimited. Set it to protect against runaway shard counts for extremely high-volume streams. When a stream's shard count is capped, Loki increments the `loki_distributor_rate_store_max_shards_limited_total` metric.

1. Optionally enable `time_sharding_enabled` if you need to ingest old, out-of-order logs, for example during a backfill:

   ```yaml
   limits_config:
     shard_streams:
       enabled: true
       time_sharding_enabled: true
       time_sharding_ignore_recent: 40m
   ```

   Time-based sharding adds a `__time_shard__` label to streams, splitting log entries into buckets based on their timestamp. Log entries with a timestamp newer than `time_sharding_ignore_recent` (40 minutes by default) are still ingested, but Loki does not add the `__time_shard__` label to them. This lets very old logs be ingested without triggering out-of-order errors. Refer to [How automatic stream sharding works](#how-automatic-stream-sharding-works) for more detail.

1. Optionally enable `logging_enabled` for debugging stream sharding.
  {{< admonition type="note" >}}
  This may affect the ingestion performance of Loki.
  {{< /admonition >}}

   ```yaml
   limits_config:
     shard_streams:
       enabled: true
       logging_enabled: true
   ```

## When to use automatic stream sharding

Large log streams present several problems for Loki, namely increased and uneven resource usage on Ingesters and
Distributors. The general recommendation is to explore existing log streams for additional label values that are both
useful for querying and sufficiently low cardinality. There are many cases, however, where no more labels can
be extracted, or cardinality for a label is dangerously large. To protect against this volume causing operational failures, Loki implements per-stream rate limits;
but the result is that some data is lost. The per-stream limit also needs human intervention to change, which is not ideal when log volumes increase and decrease.

Loki uses automatic stream sharding to avoid rate limiting and large streams for any log stream by ensuring it is close
to a configured `desired_rate`.

### Considerations for monolithic deployments

In [monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#monolithic-mode) with a single ingester, rate-based sharding can't spread a high-volume stream across ingesters, because there is only one ingester to receive all shards.
Each shard is still a separate stream in that ingester, with its own chunks in memory.
As a result, sharding a burst of high-volume streams multiplies the number of in-memory streams and increases ingester memory usage.
The only remaining benefit is that sharded streams avoid the per-stream rate limit.

Such bursts are common when a log collector starts on a node for the first time and reads existing log files from the beginning, or during a backfill.
In these cases the ingestion rate can be many times higher than the steady-state rate, and the number of streams can grow by several times in a few minutes.

To keep memory usage predictable in a single-ingester deployment:

- Monitor `loki_ingester_memory_streams` and `loki_ingester_memory_stream_shards` to see how many in-memory streams sharding creates.
- Set `max_shard_count` to cap the number of shards for each stream.
- If you don't need sharding to avoid the per-stream rate limit, disable it and size the per-stream rate limit for your expected peak instead:

  ```yaml
  limits_config:
    shard_streams:
      enabled: false
    per_stream_rate_limit: 8MB
    per_stream_rate_limit_burst: 32MB
  ```

  If you later scale out to multiple ingesters, re-enable automatic stream sharding so that Loki can distribute high-volume streams across them.

## How automatic stream sharding works

Loki supports two independent sharding mechanisms, rate-based sharding and time-based sharding. You can enable either one on its own, or enable both together.

### Rate-based sharding

Rate-based sharding works by adding a new label, `__stream_shard__`, to streams and incrementing its value to try
and keep all streams below a configured `desired_rate`.

The feature uses an API on Ingesters that reports the size of all existing log streams. Approximately once per second
(controlled by the `stream_rate_update_interval` setting), Distributors query the API to get a picture of all stream
rates in the system. Distributors use the existing stream-rate data and a configured `desired_rate` to determine how
many shards a given stream should have. The desired number of new log streams are created with the label
`__stream_shard__` and logs are divided evenly among the streams.

The query interval is a Distributor setting, not a `shard_streams` limit. Use the `-distributor.rate-store.stream-rate-update-interval` flag, or the equivalent `rate_store` block in the Distributor configuration, to change how often Distributors refresh their view of stream rates.

Because rate-based sharding is reactive and relies on successive calls to Ingesters, the view of current rates is
always somewhat behind. As a result, the actual size of sharded streams will always be higher than the `desired_rate`.
In practice, this is still sufficient to keep log producers from being rate limited by per-stream rate limits.

#### Limit the number of shards used by each push

The experimental `distributor.pack_streams` setting defaults to `false` and applies to all tenants. Without packing, Loki spreads each push across all shards, even if that produces many small outputs. Packing groups consecutive entries into fewer outputs when their byte size allows it, reducing number of sharded push requests sent to downstream components.

The **packing target** is the amount of data Loki aims to put in each output shard for one push. It starts at the byte value of the effective `desired_rate`, including tenant and policy overrides. For example, `desired_rate: 128KB` gives a packing target of 128 KB per output shard. A zero `desired_rate` disables packing.

[Rate-based sharding](#rate-based-sharding) determines how many shards the stream needs from its ingestion rate. If set, `max_shard_count` caps that number. Packing can use fewer shards for an individual push, but cannot exceed this calculated count. Successive pushes rotate across the available shard numbers to distribute the load.

Since, Loki does not split log lines across shards, outputs can exceed the packing target when an entry is larger than the target or when the available shards cannot hold the push at that size. For example, a 512 KB push with only two available shards needs outputs averaging 256 KB, even if the initial target is 128 KB. Loki increases the target for that push and chooses entry boundaries that balance the remaining data.

Exceeding the packing target does not itself reject entries or require corrective action; other ingestion limits still apply. If you see `per_stream_rate_limit` rejections, refer to [rate-limit troubleshooting](../request-validation-rate-limits/#per_stream_rate_limit) and [sharding metrics](#automatic-stream-sharding-metrics).

### Time-based sharding

Time-based sharding works by adding a different label, `__time_shard__`, to streams. Loki calculates the value of this label from each log entry's timestamp, divided into buckets of `max_chunk_age`/2. This lets Loki accept out-of-order log entries that are older than would normally be allowed, because each time bucket becomes its own stream instead of extending an existing one.

Loki does not apply time-based sharding to log entries with a timestamp newer than the configured `time_sharding_ignore_recent` value. Those entries are still ingested, but they keep their original labels, so that recent logs are not needlessly split into extra streams.

If you enable both rate-based sharding and time-based sharding, Loki applies time-based sharding first, and then applies rate-based sharding to each of the resulting time-sharded streams.

## Automatic stream sharding metrics

Use these metrics to help tune Loki so that it is sharding streams aggressively enough to avoid the per-stream rate
limit:

- `loki_rate_store_refresh_failures_total`: The total number of failed attempts to refresh the distributor's view of
  stream rates. Labeled by `source`, which is either `ring` for a ring lookup failure, or the address of the specific
  ingester that failed to respond.
- `loki_rate_store_streams`: The number of unique streams reported by all Ingesters. Sharded streams are reported as if
  they were unsharded.
- `loki_rate_store_active_streams`: The number of non-expired streams per tenant known to the rate store. Sharded
  streams are combined.
- `loki_rate_store_expired_streams_total`: The total number of streams that have been expired from the rate store.
- `loki_rate_store_max_stream_shards`: The maximum shard count of any single stream across all tenants, as reported
  during a sync operation.
- `loki_rate_store_stream_shards`: A histogram of the distribution of shard counts across all streams.
- `loki_rate_store_max_stream_rate_bytes`: The maximum stream size in bytes/second for any tenant of the system. Sharded
  streams are reported as if they are unsharded.
- `loki_rate_store_max_unique_stream_rate_bytes`: The maximum size of any stream across all tenants. Stream shards are
  individually reported.
- `loki_rate_store_stream_rate_bytes`: A histogram of the distribution of stream sizes across all tenants in
  bytes/second.
- `loki_rate_store_refresh_duration_seconds`: A histogram of the time spent refreshing the distributor's view of
  stream rates.
- `loki_distributor_rate_store_max_shards_limited_total`: The total number of times a tenant's shard count was capped
  by the configured `max_shard_count`.
- `loki_stream_sharding_count`: The total number of times that streams have been sharded. Useful for calculating the
  sharding rate.
