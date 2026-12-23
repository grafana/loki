---
title: Experimental paged chunks
description: Configure and validate the experimental v5 chunk storage format.
---

# Experimental paged chunks

The experimental v5 format separates timestamps, line lengths, sample identity,
structured metadata and log bodies into independently compressed sections. Loki
still fetches the entire chunk object. Eligible queries avoid decompressing bodies;
this format does not add range GETs or change the TSDB index schema.

## Body-aligned column pages

Each newly encoded body frame has one matching column page. A page contains
three independently compressed sections: timestamp deltas and line lengths,
per-row sample identities, and structured-metadata references. These sections
cover exactly the same rows as the body frame. The metadata string dictionary
is shared by the chunk. The directory retains section offsets, compressed and
uncompressed lengths, row counts, time bounds, and row-to-body mappings.

Pages are no longer cut at 1,024 rows. For example, a body frame containing 1,482
rows has one 1,482-row column page. A body-reading scan opens one page iterator
and decompresses that frame once. Count and metadata-only projections continue
to skip body decompression. This does not change object GETs, source body-frame
boundaries, or TSDB size accounting. Narrow time ranges can still require a
whole intersecting frame; the format does not promise lower cost for every query.

Header byte 5 uses bit 0 (`0x01`) to permit variable page row counts. The directory
encoding is unchanged. Unknown feature bits and nonzero reserved bytes 6–7 are
rejected. Readers retain the original 1,024-row validation for v5 objects without
the feature bit. Variable pages remain subject to the existing raw-section size
limits, including the eight-byte identity value for every row.

Existing v1–v4 and original v5 objects remain readable by this build. Restoring
an original v5 checkpoint preserves its compressed frames, including a partial
final page; newly appended body frames get aligned pages. Existing stored chunks
are not repacked by this change.

**Upgrade readers before writers, including readers from earlier v5 trial
builds.** Earlier v5 binaries reject the new feature bit. Upgrade queriers and
any other components that read these chunks, including applicable maintenance
and ruler processes, before ingesters start writing aligned pages. Rolling back
to an earlier v5 build cannot read aligned objects or native-v5 checkpoints;
stopping shadow writes does not remove already-stored aligned chunks.

## Release-branch dual-write experiment

This release branch offers an opt-in flush-time experiment for a single tenant.
It is disabled by default. Set the source tenant in the ingester configuration:

```yaml
ingester:
  v5_shadow_tenant: example-tenant
```

The equivalent CLI flag is `-ingester.v5-shadow-tenant=example-tenant`.
Existing ingesters keep this tenant's chunks in v4 and write the normal chunk and
TSDB index under the source tenant. At flush, they also convert the same closed
chunk to v5 and write it under `<source-tenant>-v5`, using the existing storage
configuration. Reserve that derived tenant exclusively for the experiment; it
must not contain unrelated customer data. No parallel
ingesters, Kafka consumer group, replica follower, bucket prefix or future schema
activation is required for these shadow writes. A previously built native-v5
image does not contain this dual-write path; build a new image from this branch.

The conversion retains the source compression codec, raw entries and metadata,
physical occurrences, block boundaries, stream labels, fingerprint, time bounds
and backfill ingestion timestamp. The shadow has its own checksum and TSDB
metadata calculated from the v5 chunk. It is never an in-memory ingestion stream.
Both the chunk identity and storage context use the shadow tenant.

The shadow preserves one source chunk as one v5 chunk even if v5 is larger than
v4 or exceeds `chunk_target_size`. Conversion uses the paged builder directly,
without ingestion size checks or chunk rotation; sealing internal pages does not
finish the chunk. This preserves matching entry sets and boundaries for the trial,
at the cost of potentially larger shadow objects and transient conversion memory.

Only v4 chunks from the configured source tenant are mirrored. Its explicit v5 schema selection is
overridden to v4 for new resident chunks. Historical v2/v3 chunks and recovered
native-v5 chunks flush in their original format without mirroring; recovered v5
heads rotate before new rows are appended. Other tenants retain ordinary format
selection. Already-flushed history is not backfilled, and a rolling rollout only
mirrors flushes performed by upgraded ingesters. Empty v4 chunks have no rows to
mirror and are skipped, since v5 requires at least one row.

All primary writes in a stream's flush batch complete before shadow writes begin.
The primary pass and shadow pass each receive one `ingester.flush_op_timeout`
budget. The shadow budget starts after the primary pass, so shadow storage or
slot waiting cannot consume the time reserved for later primary chunks in that
batch. Both budgets remain bounded by caller cancellation and deadlines. A
two-pass attempt has up to twice the configured timeout in phase budgets;
the existing retry/backoff policy still applies. Other tenants have only
the primary pass.

The chunk is marked flushed only after the shadow object and index write also
succeed. During a shadow retry, a transient flag skips the already-successful
primary write. That flag is not checkpointed: recovery retries both deterministic writes using the existing at-least-once
storage semantics. This does not make the pair an atomic transaction; one tenant
can temporarily contain data missing from the other.

The shadow pass reconstructs one source envelope at a time from closed compressed
frames, instead of retaining encoded source objects for the whole batch. This
adds source serialization and read-back validation work; it does not decompress
log bodies or recut the resident v4 chunk. Encoding counters include those actual serialization operations.

Conversion decodes one source block at a time using pooled decompression buffers.
A process-wide limit of two conversions, held through the shadow upload, bounds
the number of transient v5 copies. Source chunks remain v4 throughout. Shadow
failures still retain unflushed v4 chunks, consume flush-worker capacity and can
increase memory or delay recovery; the concurrency limit does not bound that
backlog. Deadline isolation protects primary progress within a batch; it does not
provide a separate worker queue or isolate primary writes from shadow backlog
across streams. This trial measures stored-v5 behavior, not native-v5 ingestion
memory or chunk-cutting behavior.

The separate metrics are `loki_ingester_shadow_v5_flushes_total` (statuses
`success`, `error`, `skipped_non_v4`, `skipped_empty`),
`loki_ingester_shadow_v5_flush_duration_seconds`,
`loki_ingester_shadow_v5_bytes_total` and `loki_ingester_shadow_v5_in_flight`.
Duration excludes source-envelope preparation and waiting for a conversion slot.
Existing primary chunk size and compression statistics exclude shadow writes.

### Paired size and resource telemetry

`loki_ingester_shadow_v5_paired_stored_bytes_total` records **both** v4 and v5
encoded object sizes only after the shadow object and index write succeeds.
Sizes include the outer storage envelope. A failed shadow attempt contributes
neither side; its eventual successful retry contributes one pair. Counters measure
paired flush observations, not distinct bucket objects: replicas and recovery can
repeat writes, and failed pairs do not appear in the size comparison. Inspect
failures and backlog alongside the ratio to avoid survivor bias.

For the byte-weighted v5/v4 storage ratio, use the same deployment selection on
both sides:

```promql
sum(rate(loki_ingester_shadow_v5_paired_stored_bytes_total{format="v5",dimension="all",bucket="all"}[15m]))
/
sum(rate(loki_ingester_shadow_v5_paired_stored_bytes_total{format="v4",dimension="all",bucket="all"}[15m]))
```

Each completed pair is observed in `all/all` and once in each of four independent
dimensions. **Select exactly one dimension when aggregating**; summing every
dimension counts the same bytes five times. These are marginal groupings, not
joint filters. Labels contain only fixed bucket names and the compression codec;
they contain no tenant IDs, fingerprints or stream labels.

| Dimension | Buckets | Definition |
|---|---|---|
| `source_size` | `lt_4k`, `4k_64k`, `64k_256k`, `256k_1m`, `ge_1m` | Primary encoded object bytes; k/m mean KiB/MiB. |
| `avg_line_size` | `lt_128`, `128_1024`, `ge_1024` | Total body bytes divided by entry count. |
| `metadata_share` | `none`, `lt_10pct`, `10_50pct`, `ge_50pct` | Expanded metadata name/value bytes divided by body plus expanded metadata bytes; every occurrence counts. |
| `timestamps` | `insufficient`, `ties`, `regular`, `irregular` | No within-block pairs; any equal timestamps; otherwise all within-block deltas equal; otherwise varying deltas. Block-boundary gaps are excluded. |

`loki_ingester_shadow_v5_size_ratio` records a histogram of per-pair v5/v4 object
ratios with the same groupings. Its `_count` gives the number of completed pairs
in that grouping. It weights chunks equally, unlike the byte-total ratio above.
For example, the approximate p99 per-chunk ratio by codec is:

```promql
histogram_quantile(0.99,
  sum by (le, codec) (
    rate(loki_ingester_shadow_v5_size_ratio_bucket{dimension="all",bucket="all"}[15m])
  )
)
```

`loki_ingester_shadow_v5_phase_duration_seconds{phase,status}` measures wall time
for `prepare`, `wait`, `decode`, `convert`, `encode` and `store`, including failed
attempts. The `prepare` phase reconstructs the source envelope for the shadow
pass and is covered by the shadow CPU profile label. The `encode` phase includes
the outer encoder's read-back validation; `store` includes the object and index
write. The existing overall flush duration excludes
preparation and slot waiting. These timers are **not CPU measurements**. CPU
profiles can filter on the pprof label `loki_operation=v5_shadow_flush`; the label does not enable or
export profiles. Use process CPU/RSS/heap/GC metrics and profiles to assess resource
consumption; concurrent process-wide deltas cannot reliably attribute allocations
or CPU to a single conversion, and shared GC cost is not fully captured by labels.

`loki_ingester_shadow_v5_waiting` counts attempts waiting for a slot.
`loki_ingester_shadow_v5_pending_chunks` counts resident chunks with a successful
primary write and an unfinished shadow write; recovery rebuilds it as writes are
retried. These complement the existing flush queue and resident chunk metrics.
`loki_ingester_shadow_v5_encoded_bytes_in_flight{format}` counts encoded v4 input
and v5 output object bytes retained by attempts holding slots. It excludes raw
blocks, builder frames, decompression pools, source objects waiting for a slot and
other heap usage. The v4 input is reconstructed for the shadow pass. It is not a
peak-memory measurement.

### TSDB size accounting

TSDB `ChunkMeta.KB` remains `round(UncompressedSize / 1024)` for both formats.
Logical uncompressed size counts body bytes, eight bytes per metadata reference
pair, and distinct dictionary string bytes. It excludes encoded timestamps,
fingerprints, directories and compression framing. Therefore a larger v5 object
does **not** imply a larger indexed size. Both formats use the same convention;
each stored chunk supplies its own size, so removal of unused dictionary strings
can legitimately change it.

`loki_ingester_shadow_v5_paired_uncompressed_bytes_total{codec,format}` reports
unrounded logical sizes for completed pairs.
`loki_ingester_shadow_v5_paired_indexed_uncompressed_bytes_total{codec,format}`
reports the corresponding rounded index bytes. Rounding occurs separately for
each chunk before summation, including the existing zero-KiB result for chunks
below 512 logical bytes. Neither counter replaces the paired compressed-byte
counter used to compare storage consumption. The index schema is unchanged.

The shadow tenant needs v5-capable readers and maintenance components. Its
retention, deletion, authorization and query-limit policies are independent of
the source tenant; source-tenant overrides do not automatically transfer. In particular,
a compactor sharing the store can discover its index even if old queriers never
query it. For the comparison querier, set
`-querier.v5-shadow-tenant=example-tenant-v5` (YAML:
`querier.v5_shadow_tenant: example-tenant-v5`). This is the exact tenant to query;
unlike the ingester flag, no suffix is added. A nonempty value enables v5 sample
identity negotiation and eligible projection optimizations only for that tenant,
overriding schema-based enablement. Other tenants retain legacy sample identity,
including when a schema period selects v5. An empty value restores normal
schema-based enablement. The flag does not rewrite tenant IDs, change storage
routing or limits, enable store-only queries, or prevent decoding either format.
No schema override is needed for this shadow-query experiment. Old-ingester
negotiation fallback and full-body reads for incompatible query pipelines remain
in place. Shadow queries cover stored data only. This setting requires a build
containing the querier flag; no deployment is changed automatically.

Clear `v5_shadow_tenant` and restart to stop shadow writing. The setting is not
persisted in checkpoints, so recovery follows the current configuration. Keep it
unchanged while recovering pending pairs if complete shadow coverage is needed.
Clearing it does not remove already-written shadow objects or indexes, and v5
readers remain necessary for that data. Monitor the shadow error counter as well
as flush queues and resident memory; the primary flush-failure counter does not
include shadow failures.

## Select the write format by schema period

Set `chunk_format: v5` on a future schema period using `store: tsdb` and schema
`v13` or later. Omission retains the existing schema-derived format. An explicit
`chunk_format: v4` selects the previous format for a later period.

For example, choose an activation date appropriate for your rollout:

```yaml
schema_config:
  configs:
    - from: 2020-10-24
      store: tsdb
      object_store: s3
      schema: v13
      index:
        prefix: index_
        period: 24h
    - from: 2027-01-01
      store: tsdb
      object_store: s3
      schema: v13
      chunk_format: v5
      index:
        prefix: index_
        period: 24h
```

Format selection follows each entry's timestamp. A stream that remains active
across the boundary cuts a new chunk. Late entries belonging to an earlier period
use that period's format. The setting controls writing; reading always detects the
format from the chunk bytes. The new build continues to read v1–v4 independently
of the configured write format and can query old and new chunks together.

V5 encodes its sections during native block creation. Normal flush serialization
assembles encoded sections and the directory; it does not transcode v4 chunks.
Out-of-order chunks retain the existing close-time reorder semantics, operating
on native v5 data. Checkpoints preserve native encoded blocks and the unfinished
head so recovery does not silently switch the eventual write format.

## Query compatibility

Skipping bodies requires a sample identity computable from the stored body
fingerprint. The original identity remains the default for existing callers.
By default, when a schema contains v5, the querier explicitly negotiates the new
identity with ingesters and uses the same choice for stored data. The experimental
`querier.v5_shadow_tenant` setting overrides this decision per tenant as described
above. An ingester must
acknowledge the request before samples can be merged. If an old ingester does
not acknowledge it, the querier retries all sources using the original identity;
v5 readers then decode bodies as needed for compatibility.

Old clients calling the new ingester continue to receive original sample hashes.
Log entry results do not use this negotiation. Request-local decoded-block caches
retain complete blocks so later time windows can reuse them correctly.

Projection is recomputed at the reader from the query. Unknown operations,
deletion filters and active opaque pipeline or access-control wrappers retain
full-body input. Structured metadata remains available for labels and errors.
Body-plus-metadata filters currently decode bodies for selected time ranges;
metadata-driven body-block pruning is not implemented.

Deletion and partial-retention rewrites support v5 and preserve original metadata
names in retained rows. Rewriting removes strings used only by deleted rows from
the new dictionary.

## Parallel deployment and rollback

Upgrade every component that may read v5 objects before enabling v5 writes.
The new build reads old data; an unchanged old build cannot read v5 objects.
A future date does not isolate storage: a parallel deployment writing into shared
TSDB tables can expose v5 references to the existing deployment. Use independent
write/index namespaces for an isolated trial, or ensure all readers of those
tables support v5.

Disabling v5 writes does not convert existing v5 objects or checkpoints. Keep
capable readers and recovery binaries until those objects expire or are rewritten.
Do not downgrade an ingester binary while it retains v5 checkpoints.

## Validation

Before testing in a cell, validate its configuration with the new binary:

```sh
loki -config.file=loki.yaml -verify-config=true
```

Exercise queries spanning the schema boundary, live/store overlaps, replicas,
checkpoint/WAL recovery, upload retries, deletion and retention. Compare query
outputs against the existing deployment. Measure native ingestion and flush CPU,
peak memory, query CPU, allocations, latency and object requests separately.
Prototype benchmark ratios are not a substitute for measuring the integrated
native writer and deployment workload.
