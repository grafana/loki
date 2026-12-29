---
title: Upgrade Loki
menuTitle:  Upgrade
description: Upgrading Grafana Loki
aliases:
  - ../upgrading/
weight: 400
---

# Upgrade Loki

Every attempt is made to keep Grafana Loki backwards compatible, such that upgrades should be low risk and low friction.

Unfortunately Loki is software and software is hard and sometimes we are forced to make decisions between ease of use and ease of maintenance.

If we have any expectation of difficulty upgrading, we will document it here.

## General considerations before upgrading to a new major Loki release

A major release can contain breaking changes that minor releases avoid. Before you upgrade:

1. Upgrade to the latest release of the previous major version first, and run it before you move to the new major version.
1. Read the upgrade notes for every release between your current version and the target version. Do the same for changes to the Helm chart or other deployment tooling you use.
1. Check your configuration against the target version:
   - Run the target version with `-verify-config` to find settings that Loki no longer accepts.
   - Run the `deprecated-config-checker` tool to find deprecated and removed settings in the configuration file and the runtime configuration file.
   - Compare the effective configuration of both versions. Refer to [Checking for config changes](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/upgrade-3.x/#checking-for-config-changes).
1. Review recording rules, alerting rules, dashboards, and LogQL queries that depend on metrics, labels, or query behavior that the release changes.
1. Check whether the release changes a storage or on-disk format. Older versions may not be able to read data written in a new format, so a rollback can need extra steps.
1. Test the upgrade in a non-production environment with a copy of your production configuration.

To check your configuration against the new major version:

1. Copy your configuration into a file named `loki-config.yaml` in an empty directory.
1. Verify the configuration. Run this command from that directory:
   ```bash
   docker run --rm -t -v "${PWD}":/config grafana/loki:4.0.0 -config.file=/config/loki-config.yaml -verify-config=true
   ```
1. Check for deprecated and removed settings. Run this command from the root of the Loki repository. Omit `-runtime-config.file` if you don't use a runtime configuration file.
   ```bash
   go run tools/deprecated-config-checker/main.go \
     -config.file loki-config.yaml \
     -runtime-config.file runtime-config.yaml
   ```

## Specific considerations before upgrading to Loki 4.0

{{< admonition type="caution" >}}
Loki 4.0 removes support for several storage backends and for Simple Scalable Deployment (SSD) mode. Loki fails to start if your configuration still uses them. Before you upgrade:

- If you use BoltDB, Google BigTable, Apache Cassandra, Amazon DynamoDB, or the gRPC store, [migrate to TSDB](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/migrate-to-tsdb/).
- If you run Loki in SSD mode, migrate to [distributed mode](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-distributed/) or [HA monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-ha-monolithic/).
{{< /admonition >}}

The breaking changes are listed first in the [4.0.0](#400) section. These are the changes most deployments encounter:

- Removed storage backends and the `table_manager` configuration. Refer to [Removal of deprecated storage backends](#breaking-change-removal-of-deprecated-storage-backends).
- Removed `write`, `read`, and `backend` targets and the `-legacy-read-mode` option. Refer to [Fully remove Simple Scalable Deployment (SSD) mode](#breaking-change-fully-remove-simple-scalable-deployment-ssd-mode).
- Thanos-based object storage clients are used by default. Convert your storage configuration or set `storage_config.use_thanos_objstore` to `false`. Refer to [Thanos storage clients are used by default](#breaking-change-thanos-storage-clients-are-used-by-default).
- Removed configuration options, including `row_shards`, `-compactor.allow-deletes`, `unordered_writes`, and the single ruler remote-write `client`. Refer to [Removal of various deprecated configuration options](#breaking-change-removal-of-various-deprecated-configuration-options), [Removal of the `row_shards` schema setting](#breaking-change-removal-of-the-row_shards-schema-setting), and [Configure deletes on compactor](#breaking-change-configure-deletes-on-compactor).
- Renamed and removed metrics. Update dashboards and alerts. Refer to [Compactor and retention metrics are renamed](#breaking-change-compactor-and-retention-metrics-are-renamed) and [Rename and remove metrics](#breaking-change-rename-and-remove-metrics).
- The ruler deletes its remote-write WAL on startup. Refer to [Ruler always wipes its remote-write WAL on startup](#breaking-change-ruler-always-wipes-its-remote-write-wal-on-startup).
- Changed LogQL behavior for errored samples in metric queries, and removed `variants()` queries. Refer to [Errored samples in metric queries now follow the query's grouping and `__error__` filter](#breaking-change-errored-samples-in-metric-queries-now-follow-the-querys-grouping-and-__error__-filter) and [Removal of LogQL `variants()` queries](#breaking-change-removal-of-logql-variants-queries).

The following changes affect rolling back to Loki 3.x:

- The ingester writes the TSDB head WAL in a new format that Loki 3.7.x and earlier can't read. Refer to [TSDB head WAL chunk records use a new binary format](#tsdb-head-wal-chunk-records-use-a-new-binary-format).
- If you configure the experimental TSDB schema v14, earlier versions can't read the index. Refer to [TSDB schema v14](#tsdb-schema-v14).
- If you enable `distributor.otlp_config.defer_attribute_expansion`, consumers of Kafka records must run Loki 4.0 or later. Refer to [Optional deferred OTLP attribute expansion](#optional-deferred-otlp-attribute-expansion).

## Main / Unreleased

### Breaking change: The operational configuration moves into `limits_config`

The `operational_config` block in the Loki configuration file and the `configs` key in the runtime configuration file are removed. Loki rejects a configuration file that contains `operational_config`, and a runtime configuration file that contains `configs`.

The options of both are now part of `limits_config`. You can override them per tenant under `overrides` in the runtime configuration file, like any other limit:

- `log_stream_creation`
- `log_push_request`
- `log_hash_of_labels`
- `log_push_request_streams`
- `filter_push_request_streams_ips`
- `log_service_name_discovery`
- `log_duplicate_metrics`
- `log_duplicate_stream_info`
- `log_otlp_attribute_expansion`
- `limited_log_push_errors`

The command line flags keep their names, for example `-operation-config.log-push-request`.

To upgrade:

1. Move the options from `operational_config` to `limits_config` in the Loki configuration file.
1. Move each tenant entry from `configs` to the entry of the same tenant under `overrides` in the runtime configuration file.
1. Remove `operational_config` and `configs`.

For example, this configuration:

```yaml
# Loki configuration file
operational_config:
  log_push_request: true

# Runtime configuration file
configs:
  tenant-a:
    log_push_request_streams: true
```

becomes:

```yaml
# Loki configuration file
limits_config:
  log_push_request: true

# Runtime configuration file
overrides:
  tenant-a:
    log_push_request_streams: true
```

A tenant entry now inherits the options that it doesn't set from `limits_config`. Before, an option that a `configs` entry left out was `false`, regardless of the `operational_config` value or the flag default. Check your tenant entries for the following cases:

- `limited_log_push_errors` defaults to `true`. A tenant entry that doesn't set it now logs push errors with the rate limited logger. Set `limited_log_push_errors: false` for the tenant to keep the old behavior.
- An option that you enable for all tenants in `limits_config` is now also enabled for a tenant entry that doesn't set it. Set the option to `false` for the tenant to keep the old behavior.

### Simple-mode index gateways wait for index preload by default

Simple-mode index gateways now wait for runtime configuration to load and preload the configured indexes before reporting ready. This can increase the time new replicas take to become ready during a rollout. To use the previous startup behavior, set `index_gateway.wait_for_index_preload` to `false`.

### Experimental per-push stream packing

The new `distributor.pack_streams` setting defaults to `false`. Enabling it changes rate-shard assignments and packs each push toward the byte value of `shard_streams.desired_rate`. See [automatic stream sharding](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/automatic-stream-sharding/#limit-the-number-of-shards-used-by-each-push) for sizing and ordering considerations.

### A `logfmt` expression no longer replaces a value from an earlier parser with an empty one

A `logfmt` parser with label extraction expressions, for example `| logfmt foo, bar`, sets an empty label for a name that the log line does not contain. Loki used to set the empty label even when an earlier stage extracting or setting labels, for example `| json`, had already extracted a value with that name, so the empty value replaced the extracted value. Loki now keeps the value of the earlier stage.

### The `unpack` parser keeps the first of two keys with the same name

A packed entry can hold the same key twice, for example `{"a":"1","a":"2","_entry":"msg"}`. The `unpack` parser used to keep the last value, while the `json`, `logfmt`, `regexp`, and `pattern` parsers keep the first. The `unpack` parser now keeps the first value, as the [log queries documentation](https://grafana.com/docs/loki/<LOKI_VERSION>/query/log_queries/#parser-expression) describes. This also applies when a key and a colliding key that Loki renames to the same `_extracted` name are in one packed entry. A label filter after `unpack` now judges the final value, so it no longer drops a line that the final value keeps.

### A `json` expression no longer replaces a value that is already written with a renamed key

A `json` parser with label extraction expressions, for example `| json foo, foo_extracted`, renames a key to `<name>_extracted` when the stream or the structured metadata already has a label with the name `<name>`. Loki used to let the renamed key overwrite a value that an earlier stage, or an earlier key of the same expression, had already written under `<name>_extracted`. The result then depended on the order of the keys in the log line. Loki now keeps the value that is already written. A literal key that the expression lists, such as `foo_extracted` in this example, wins over a renamed key in any order. A `drop` stage does not free the name: after `| json | drop foo_extracted`, a later `| json foo` does not write `foo_extracted` again. The line parsers and the `logfmt` expression already behave this way.

### `ip()` label filters no longer keep lines with an `__error__` label

An `ip()` label filter used to keep every log line that already carried an `__error__` label, without checking the address. It now compares the line like a numeric, duration, or bytes filter does. A line that failed in an earlier stage, such as `json`, usually has no value for the label, so the filter drops it. For example, `| json | addr = ip("10.0.0.0/8")` no longer returns the lines that failed to parse, and a metric query with this filter no longer fails on them. To keep those lines, combine the filter with an `__error__` filter, for example `| addr = ip("10.0.0.0/8") or __error__ != ""`.

### `GET` on `/flush` and `/ingester/shutdown` can be turned off

The ingester's `/flush` and `/ingester/shutdown` endpoints change its state, but they also accept `GET` requests, so a crawler or a read-only client can flush or shut down an ingester.
The new option `-ingester.get-request-for-flush-and-shutdown-enabled` (`ingester.get_request_for_flush_and_shutdown_enabled`) controls whether these endpoints accept `GET`.
It defaults to `true`, so the behavior doesn't change.
Set it to `false` to accept only `POST`.
Kubernetes `httpGet` lifecycle hooks send `GET` requests, so keep the option enabled if a `preStop` hook calls `/ingester/shutdown`.

### `max_query_bytes_read` counts the data that split metric queries read again

The query-frontend splits a metric range query by time. Each split of a range aggregation, for example `count_over_time({app="foo"}[1h])`, also reads the range vector interval before it, so the splits read some data more than once. The `max_query_bytes_read` estimate now includes this data, also for the full query range that a client sends in the `X-Loki-Query-Limits-Context` header. Metric queries with a long range vector, for example `[1h]` or `[6h]`, can now exceed the limit when they did not before.

### `max_query_bytes_read` counts the chunks that Logline lets a log query read

When the Logline Full-Text Index narrows a log query, `max_query_bytes_read` now counts only the chunks that the queriers read instead of every chunk in the time range, so the query can pass the limit when it did not before. A query with the `X-Loki-Query-Limits-Context` header can still be rejected based on every chunk in its time range.

### `max_query_bytes_read` estimates use 8-hour index stats splits

The query size estimate that Loki checks against `max_query_bytes_read` now comes from index stats split into 8-hour intervals instead of 24-hour intervals. When a query covers only part of an interval, Loki estimates its size as if log volume were constant across that interval. Log volume usually follows a daily pattern, so estimating from a full day underestimated busy hours and overestimated quiet hours. Estimating from 8 hours gives more accurate estimates for queries over part of a day. As a result, a short query over a busy period can now exceed `max_query_bytes_read` when it did not before, and a query over a quiet period can pass when it did not before.

### Kafka client upgraded to franz-go 1.22

Loki uses the franz-go library as its Kafka client. This release upgrades franz-go from v1.21.7 to v1.22.2. franz-go 1.22 changes some defaults, and Loki overrides them so that its Kafka clients behave as before. You don't need to change your configuration.

#### ApiVersions request version

When a Kafka client connects to a broker, it first sends an ApiVersions request to find out which requests the broker supports. franz-go 1.21 sent version 4 of this request. franz-go 1.22 sends version 5. Some Kafka-compatible backends, such as WarpStream, close the connection when they receive version 5, instead of replying with an error that lets the client retry with version 4.

To avoid this, Loki caps the ApiVersions request at version 4 by default.

| Setting | Default | Valid values |
|---|---|---|
| `-kafka.api-versions-max-version` (`kafka_config.api_versions_max_version`) | `4` | `0` to `4` |

- `1` to `4`: the highest ApiVersions version Loki sends.
- `0`: no cap. franz-go 1.22.2 sends version 5. Use `0` only if your Kafka backend supports ApiVersions version 5.

#### Maximum decompressed batch size

Kafka stores records in compressed batches, and the Kafka client decompresses each batch it reads. franz-go 1.21 allowed a batch to decompress to up to 2147483647 bytes (2 GiB minus 1 byte). franz-go 1.22 lowers this limit to 1073741824 bytes (1 GiB). When a batch is bigger than the limit, the client stops reading that partition. The partition stays stuck until its offset is moved past that batch.

To keep the franz-go 1.21 limit, this release adds a new setting.

| Setting | Default | Valid values |
|---|---|---|
| `-kafka.max-decompress-batch-bytes` (`kafka_config.max_decompress_batch_bytes`) | `2147483647` (2 GiB minus 1 byte) | `0` to `2147483647` |

- `1` to `2147483647`: the largest size, in bytes, that one batch may decompress to. `2147483647` is the highest value franz-go accepts.
- `0`: use the franz-go 1.22 default of 1073741824 bytes (1 GiB).

#### Reading after data loss

Data loss means that, while a Kafka consumer is reading a partition, records it hasn't read yet no longer exist, for example because retention deleted them first. franz-go 1.21 then continued right after the missing records. franz-go 1.22 continues from the consumer's reset offset instead. Its default reset offset goes back one minute before the last record read, and re-reads that minute.

Loki sets the reset offset for each consumer in code. You can't change it with a configuration option.

| Consumer | After data loss, before this release | After data loss, with this release |
|---|---|---|
| Ingesters, data object builder, logline builder | Continue right after the missing records | Same: continue right after the missing records |
| Ingest limits | Continue right after the missing records | Go back to when the pod started, minus `-ingest-limits.active-window` (default `2h`). On a pod that has run for a long time, this re-reads many records. |
| Pattern ingester | Continue right after the missing records | Jump to the end of the topic, which skips the records it hasn't read |

## 4.0.0

### Loki 4.0.0

#### Breaking change: Removal of deprecated storage backends

We deprecated legacy storage backends in Loki 3.0 and now they are subsequently removed:
- Google BigTable (for chunks and indexes)
- Apache Cassandra (for chunks and indexes)
- Amazon DynamoDB (for indexes)
- gRPC Store (for chunks and indexes)
- BoltDB (for indexes)

Loki will fail to start if a deprecated and removed storage backend is referenced in the schema or storage configuration. You must not upgrade if you still use one of the above mentioned backends.

Please refer to [Storage schema](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/schema/) for more information about how to evolve your schema.

If the latest entry of your schema config is older than retention period of your data, then it is safe to remove any old entries from the `schema_config.configs` when upgrading.

With the legacy backends removed, also the `table-manager` target and `table_manager` configuration block are removed, as they are not needed any more. If you have a `table_manager` configuration block in your `config.yaml` you can safely remove it completely.

#### Breaking change: Fully remove Simple Scalable Deployment (SSD) mode

Simple Scalable Deployment (SSD) mode is being deprecated and removed in Loki 4.0. The targets `write`, `read`, and `backend`, as well as the configuration option `-legacy-read-mode` are not available any more and Loki will fail to start if used.

For the best possible experience in production, we recommend deploying Loki in distributed mode. Please refer to the [Migrating from SSD to distributed](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-distributed/) guide for instructions how to migrate your deployment to distributed mode.

A second option for smaller scale deployments that still need high availability, is to migrate to HA Monolithic, which reduces the complexity of the deployment. Please refer to the [Migrate from SSD to HA Monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-ha-monolithic/) guide for instructions how to migrate your deployment.

#### Breaking change: Thanos storage clients are used by default

The default value of `storage_config.use_thanos_objstore` changed from `false` to `true`, enabling the Thanos-based object store clients by default if not otherwise explicitly specified.

Please refer to [Migrate to Thanos storage clients](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/migrate-storage-clients/) for how to migrate your configuration.

#### Breaking change: Removal of various deprecated configuration options

- The per-tenant ruler remote write settings have been removed in favor of `limits_config.ruler_remote_write_config`:
  - `limits_config.ruler_remote_write_url`
  - `limits_config.ruler_remote_write_timeout`
  - `limits_config.ruler_remote_write_headers`
  - `limits_config.ruler_remote_write_relabel_configs`
  - `limits_config.ruler_remote_write_queue_capacity`
  - `limits_config.ruler_remote_write_queue_min_shards`
  - `limits_config.ruler_remote_write_queue_max_shards`
  - `limits_config.ruler_remote_write_queue_max_samples_per_send`
  - `limits_config.ruler_remote_write_queue_batch_send_deadline`
  - `limits_config.ruler_remote_write_queue_min_backoff`
  - `limits_config.ruler_remote_write_queue_max_backoff`
  - `limits_config.ruler_remote_write_queue_retry_on_ratelimit`
  - `limits_config.ruler_remote_write_sigv4_config`
- The single remote-write `client` setting (`ruler.remote_write.client` in the yaml file) has been removed in favor of the `clients` map (`ruler.remote_write.clients`), which allows configuring one or more remote-write clients keyed by an id. When upgrading, move your existing `client` configuration under `clients` with a chosen key.
- The settings `-limits.per-user-override-config` (`limits_config.per_tenant_override_config`) and `-limits.per-user-override-period` (`limits_config.per_tenant_override_period`) have been removed in favor of `-runtime-config.file` (`runtime_config.file`) and `-runtime-config.reload-period` (`runtime_config.period`) respectively.
- The per-tenant setting `unordered_writes` has been removed. Loki now always allows unordered writes.
- The setting `-store.index-cache-write` (`chunk_store_config.write_dedupe_cache_config` block in the yaml file) has been removed as it was only used for legacy storage backends that have been removed as well.
- The setting `-store.index-cache-read` (`storage_config.index_queries_cache_config` block in the yaml file) has been removed as it was only used for legacy storage backends (`boltdb-shipper`) that have been removed as well.
- The setting `-store.index-cache-validity` (`storage_config.index_cache_validity` block in the yaml file) has been removed as it was only used in combination with the removed `-store.index-cache-read` setting.
- The setting `-store.cache-lookups-older-than` (`chunk_store_config.cache_lookups_older_than` in the yaml file) has been removed as it was only used to cache index entries for legacy storage backends that have been removed as well.
- The setting `-store.disable-broad-index-queries` (`storage_config.disable_broad_index_queries` in the yaml file) has been removed as it was only used for legacy storage backends that have been removed as well.
- The `chunks` block (`chunks:` under a `schema_config` `period_config` in the yaml file) has been removed as it only configured chunk tables for legacy storage backends that have been removed as well. TSDB stores chunks directly in object storage. Remove the `chunks` block from every `period_config`.
- The `tags` setting (`tags:` under the `index` block of a `schema_config` `period_config` in the yaml file) has been removed as it only applied to managed tables of legacy storage backends that have been removed as well. Remove the `tags` setting from every `period_config`.
- The setting `-store.query-chunk-limit` (`limits_config.max_chunks_per_query` in the yaml file) has been removed, because it stems from the pre-TSDB era and hasn't been used with TSDB.

Use the `deprecated-config-checker` tool to validate your `config.yaml`.

#### Breaking change: Compactor and retention metrics are renamed 

A number of legacy Prometheus metrics prefixed with `loki_boltdb_shipper_*` are renamed to `loki_tsdb_shipper_*`.
These metrics have already been exposing values from TSDB Shipper and do not change their semantics.

```
loki_boltdb_shipper_compactor_running
loki_boltdb_shipper_compact_tables_operation_*
loki_boltdb_shipper_retention_*
```

To upgrade, check rules and dashboard queries and replace any occurrences of these metrics with their new counterpart with the `loki_tsdb_shipper_*` prefix.

#### Breaking change: Rename and remove metrics

- The deprecated metric `loki_log_messages_total` is removed in favor of `loki_internal_log_messages_total`.
- The metric `loki_log_flushes` is renamed to `loki_internal_log_flushes` to be consistent with `loki_internal_log_messages_total`.
- The second label of the `loki_mutated_samples_total` and `loki_mutated_bytes_total` metrics is renamed from `truncated` to `tenant`. The label always held the tenant ID (not a boolean), so the new name reflects its actual value and is consistent with the `tenant` label on the `loki_discarded_samples_total` / `loki_discarded_bytes_total` metrics. If you have dashboards or alerts that aggregate these metrics by the `truncated` label, update them to use `tenant`.

#### Breaking change: Drop support for non-TSDB stores in jsonnet lib 

With the removal of deprecated storage backends, the Loki jsonnet library is also cleaned up to reflect these changes. Affected configuration flags are:

- `$._config.using_shipper_store` - any usages defaulted to `true`
- `$._config.using_boltdb_shipper` - any usages defaulted to `false`
- `$._config.using_tsdb_shipper` - any usages defaulted to `true`

This change may update both command line arguments and the Loki config. If you've been using or overriding one of the three aforementioned configuration options, please remove them and replace them with the new defaults.

#### Breaking change: Ruler always wipes its remote-write WAL on startup

The ruler now deletes (wipes) its remote-write write-ahead log (WAL) directory on startup and starts each tenant with a fresh, empty WAL. WAL data left over from a previous run is no longer replayed, so any samples that had not yet been flushed to remote storage before a restart are discarded. For recording rules this is generally safe, since rules are re-evaluated and re-sent after startup.

As a result, the following have been removed:

- The `-ruler.enable-wal-replay` flag and its per-tenant equivalent `ruler_enable_wal_replay` (in `limits_config`). The ruler no longer replays the WAL, so these settings no longer have any effect. Remove them from your configuration; the `deprecated-config-checker` tool will flag them.
- The ruler WAL metrics that only ever reported replay or repair activity: `loki_ruler_wal_corruptions_total`, `loki_ruler_wal_corruptions_repair_failed_total`, `loki_ruler_wal_corruptions_repair_succeeded_total`, and `loki_ruler_wal_replay_duration`. Remove any dashboards or alerts that reference them.

#### Breaking change: Errored samples in metric queries now follow the query's grouping and `__error__` filter

Metric queries report errored log lines in a more consistent way now.

Previously, an errored line's sample kept every stream label and every structured metadata key, ignoring the query's `by (...)` or `without (...)` grouping. Lines from the same stream that differed only in a label the grouping didn't name could form separate series. Now an errored sample reports the same labels a successful line would report for that grouping, plus `__error__` and `__error_details__`. `sum()` and `count()` totals are unchanged, but `first_over_time()`, `last_over_time()`, `quantile_over_time()`, and other range aggregations that accept a grouping can report fewer series, or different values, once errored lines collapse into the group they belong to. A failing query's `pipeline error` message now names the grouped labels instead of the whole label set; remove the grouping to identify the affected stream.

Separately, whether a metric query fails on an errored sample, or returns it, now depends only on whether a `__error__` label filter in the pipeline asks to keep it (for example `| __error__ != ""`). It no longer depends on how the query is grouped: previously, `sum by (pod) (count_over_time({app="a"} | json | __error__!="" [1m]))` could return errored samples while the same pipeline written with `max`, `without (...)`, or no grouping instead failed the query.

For the full set of rules, see [Pipeline Errors in Metric Queries](https://grafana.com/docs/loki/<LOKI_VERSION>/query/query_reference/#pipeline-errors-in-metric-queries).

#### Breaking change: Removal of LogQL `variants()` queries

The experimental `variants()` LogQL expression is no longer supported.

The per-tenant setting `enable_multi_variant_queries` (`-limits.enable-multi-variant-queries`) that gated it has been removed. A leftover `enable_multi_variant_queries:` key in `limits_config` or in a runtime overrides file is ignored, so it does not block an upgrade, but you should remove it; the `deprecated-config-checker` tool will flag it. The `-limits.enable-multi-variant-queries` command line flag no longer exists and Loki fails to start if it is passed.

#### Breaking change: Limit allowed S3 storage classes

Loki now rejects S3 storage classes such as `GLACIER`, `DEEP_ARCHIVE`, `ONEZONE_IA`, and others.
Only `STANDARD`, `STANDARD_IA`, `GLACIER_IR`, `INTELLIGENT_TIERING`, and `REDUCED_REDUNDANCY` are supported.
If you have been using any other class, you must switch to a supported class before upgrading.

`REDUCED_REDUNDANCY` is only intended for use with MinIO.

{{< admonition type="note" >}}
Grafana Labs has only tested Loki with the `STANDARD` and `STANDARD_IA` storage classes.
`GLACIER_IR` and `INTELLIGENT_TIERING` are accepted but untested, so use them at your own risk.
{{< /admonition >}}

`GLACIER_IR` (Glacier Instant Retrieval) and `INTELLIGENT_TIERING` provide millisecond access, like `STANDARD_IA`.
If you use `INTELLIGENT_TIERING`, don't enable the optional asynchronous Archive Access or Deep Archive Access tiers on the bucket, because Loki can't read objects in those tiers.

#### Breaking change: Removal of the `row_shards` schema setting

The `row_shards` setting on a `schema_config` `period_config` has been removed. It configured a static query shard factor for legacy (non-TSDB) index types. TSDB, the only supported index type, resolves log and metric query sharding dynamically from index statistics and ignores `row_shards`; series queries continue to use the previous default factor of 16. Because schema config is parsed strictly, a leftover `row_shards:` key now fails config load. Remove the `row_shards` setting from every `period_config`; the `deprecated-config-checker` tool will flag it.

#### Breaking change: Configure deletes on compactor

The configuration option `-compactor.allow-deletes` has been removed. Instead, use the per-tenant `deletion_mode` option.
This is configured in the `limits_config` and can be one of `disabled`, `filter-only`, or `filter-and-delete`.
When set to `filter-only` or `filter-and-delete`, and `retention_enabled` is set to true, then the log entry deletion API endpoints are available.

#### Bloom filters are deprecated

Query acceleration using bloom filters is deprecated and will be removed in a future release.
This covers the Bloom Planner, Bloom Builder, and Bloom Gateway components and the following settings:

- The `bloom_build` and `bloom_gateway` configuration blocks.
- The `storage_config.bloom_shipper` configuration block.
- The per-tenant `bloom_*` settings in `limits_config`, for example `bloom_creation_enabled` and `bloom_gateway_enable_filtering`.

The components and settings still work. Each bloom component logs a deprecation warning on startup.
The `deprecated-config-checker` tool flags the deprecated settings.

#### Stream limit delegation is configurable per tenant

Delegating stream count limits to the ingest-limits service is now a per-tenant limit: `limits_config.delegate_stream_limits_enabled` (`-limits.delegate-stream-limits-enabled`). This is only applicable when running Loki ingestion with Kafka.

The ingester-wide setting `ingester.delegate_stream_limits_enabled` (`-ingester.delegate-stream-limits-enabled`) still works and is deprecated. It provides the default of the per-tenant limit, so existing configurations keep their behavior.

#### Optional deferred OTLP attribute expansion

By default, Loki copies OTLP resource and scope attributes configured as structured metadata into each log entry during parsing.

To defer expansion, set `distributor.otlp_config.defer_attribute_expansion` to `true` (`-distributor.otlp.defer-attribute-expansion`). This keeps those attributes shared during distributor processing and Kafka writes until downstream components need them expanded, reducing repeated copying. The option defaults to `false`.

Enabling this option also changes the Kafka record format. Before enabling it, ensure all deployed services consuming log records from Kafka (`partition-ingester`, `dataobj-builder`, and `logline-index-builder`) are running Loki 4.0 or later.

Disabling this option restores expansion during parsing and the previous format for new Kafka writes. Consumers must remain on Loki 4.0 or later for as long as records written while the option was enabled remain in Kafka.

#### Stricter JSON payload validation

Both `/loki/api/v1/push` and the deprecated legacy `/api/prom/push` endpoint now return HTTP 400 if a JSON push payload contains a field name that the endpoint's schema does not recognize. For example, sending the legacy `labels`/`entries` payload shape to `/loki/api/v1/push`, or the regular `stream`/`values` payload shape to `/api/prom/push`, now fails with an error containing `found unknown field: <field>`.

#### Optional index gateway client request limits

Index gateway clients support two experimental limits that are disabled by default, preserving the existing request limits.

Set `-tsdb.shipper.index-gateway-client.max-retries` to a non-negative value to limit the number of further instances a failed request is retried against. The default of `-1` preserves up to two retries for `GetShards` and retries across all candidate instances for other requests. A value of `0` disables retries. Non-negative values apply to all requests, including `GetShards`. Each candidate instance is tried at most once. Enabling a retry limit bounds how long a request can occupy a goroutine when many instances are slow or unreachable.

The candidate instances are the healthy instances the ring or DNS reports, so an instance that already failed its heartbeat is not counted against the budget. If you leave `-index-gateway.shard-size` at its default of `0`, a request can choose from the whole index gateway fleet.

Set `-tsdb.shipper.index-gateway-client.max-in-flight-requests` to a positive value to limit in-flight requests. The default of `0` disables this limit. Requests that arrive when the limit is reached fail immediately with an HTTP 503 status, so the query-frontend retries them. The limit applies per client: Loki builds one client for each `schema_config` period, so the process-wide limit is this value multiplied by the number of clients.

#### `frontend.encoding` default changed to `protobuf`

The default value of `-frontend.encoding` / `frontend.encoding` changed from `json` to `protobuf`. This only affects the internal request/response encoding between the query-frontend, query-scheduler, and querier. Client-facing APIs are unchanged, and no persisted state uses this setting, so no data migration is required.

Schedulers and queriers already accept both encodings, so mixed frontends during a rolling upgrade are safe. To keep the previous behavior, set `frontend.encoding: json` explicitly.

#### LogQL rejects numeric, duration, bytes, and `ip()` comparisons against `__error__` and `__error_details__`

A query such as `| __error__ > 0`, `| __error__ != 1s`, `| __error_details__ == 1MB`, or `| __error__ = ip("1.2.3.4")` now fails to parse. These two labels always hold a string (or are unset), so a numeric, duration, bytes, or IP comparison against them could never find a match; such a query used to parse successfully and then silently return no results. This also applies after `| unwrap`. Use a string comparison instead, for example `| __error__ != ""` or `| __error__=""`.

#### `frontend.compress_responses` default changed to `true`

The default value of `frontend.compress_responses` changed to `true`. A bug in Loki 3.4.0 unintentionally switched it to `false`. If you don't want the query-frontend to compress HTTP responses, set `frontend.compress_responses` to `false` explicitly.

#### TSDB head WAL chunk records use a new binary format

The ingester writes chunk records to the TSDB head write-ahead log (WAL) in a new format that stores each chunk's ingestion timestamp to support [TSDB schema v14](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/#tsdb-schema-v14).
Upgrading needs no action, because Loki still reads the old format.
Once upgraded, previously released Loki versions (3.7.x and earlier) cannot read the new format:
The WAL replay fails with `error recovering head from TSDB WAL: unknown record type`, Loki does not treat this as WAL corruption, and the ingester fails to start.

To roll back after the new format was written, remove the WAL data before you start the older binary:

1. Stop each ingester gracefully. A successful shutdown flushes chunks, builds the in-memory head into index files, and truncates the head WAL, so the older binary starts with an empty WAL directory.
1. If an ingester crashed or was killed before finishing that work, delete its head WAL directory, the `wal` subdirectory of `storage_config.tsdb_shipper.active_index_directory`.

Deleting the WAL discards index entries for chunks flushed since the ingester last built an index from its head, which can cover up to one index period.
Those chunks stay in object storage but no index references them, so their logs are not queryable.
Index entries from the other replicas still cover the same log data, unless you delete the WAL on every replica.

#### TSDB schema v14

Loki now supports the experimental TSDB storage schema `v14`. Schema v14 uses the
same chunk format as v13 and changes only the TSDB index format, which adds a
per-chunk ingestion timestamp used by ingestion-time retention features.

**v13 remains the recommended schema.** To opt in to v14, add a new `period_config`
with a future `from` date and `schema: v14`; existing v13 periods are unaffected.
It is not advised to update to v14, unless you explicitly know what you are doing.

Before configuring any v14 period, upgrade all components to a version that can
read the v14 index format. Rolling back after v14 data has been written requires
stopping new v14 writes first, because earlier binaries cannot read v14 indexes.

#### Distributor Max Receive Limits for uncompressed bytes

Loki 4.0 introduces a new configuration option (i.e. `-distributor.max-recv-msg-size`) for the distributors to control the max receive size of uncompressed stream data. The new options's default value is set to `100MB`.

Supported clients should check the configuration options for max send message size if applicable.

#### Ruler WAL directory now honors `common.path_prefix`

The default `-ruler.wal.dir` (`ruler-wal`) is now composed against `common.path_prefix` when one is set, matching the behavior of the other path-bearing defaults already rewritten by Loki: `-ruler.rule-path`, `-ingester.wal-dir`, `-compactor.working-directory`, and `-bloom.shipper.working-directory`. Previously the ruler WAL stayed at the cwd-relative `ruler-wal`, which fails on `mkdir` in read-only-rootfs containers (#7377).

Deployments that set `common.path_prefix` but did not explicitly set `-ruler.wal.dir` will see the ruler create a new WAL directory at `<path_prefix>/ruler-wal` after the upgrade. The previous cwd-relative `ruler-wal` directory is not migrated; any un-remote-written recording-rule samples buffered there are dropped on first restart.

To preserve the previous location, set `-ruler.wal.dir` explicitly to the old path (e.g. `ruler-wal` or its absolute equivalent) in your config before upgrading. Deployments that already set `-ruler.wal.dir` explicitly are unaffected.

#### New Kafka configuration parameter: `sasl_mechanism`

The Kafka configuration block has a new optional parameter `sasl_mechanism` to control which SASL authentication mechanism is used when connecting to Kafka brokers.

Supported values: `PLAIN` (default), `SCRAM-SHA-256`, `SCRAM-SHA-512`.

The default value is `PLAIN`, preserving backward compatibility with existing deployments. No action is required unless your broker requires SCRAM-SHA-256 or SCRAM-SHA-512.

```yaml
kafka:
  sasl_username: my-user
  sasl_password: ${KAFKA_PASSWORD}
  sasl_mechanism: SCRAM-SHA-256  # or SCRAM-SHA-512; defaults to PLAIN
```

Equivalently, use the CLI flag `-kafka.sasl-mechanism`.

The logline index builder inherits the SASL mechanism from the root `kafka_config`. To override it for the builder, use `-logline-builder.kafka.sasl-mechanism`. If neither configuration specifies a mechanism, the builder uses `PLAIN`.

## Further reading

To upgrade from one of the versions of Loki 3.x, refer to [Upgrade Loki 3.x versions](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/upgrade-3.x/).

To upgrade from one of the versions of Loki 2.x, refer to [Upgrade Loki 2.x versions](https://grafana.com/docs/loki/v3.7.x/setup/upgrade/upgrade-2.x/).

To upgrade from one of the versions of Loki 1.x, refer to [Upgrade Loki 1.x versions](https://grafana.com/docs/loki/v3.7.x/setup/upgrade/upgrade-1.x/).
