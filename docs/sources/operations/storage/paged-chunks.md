---
title: Experimental paged chunks
description: Configure and validate the experimental v5 chunk storage format.
---

# Experimental paged chunks

The experimental v5 format separates timestamps, line lengths, sample identity,
structured metadata and log bodies into independently compressed sections. Loki
still fetches the entire chunk object. Eligible queries avoid decompressing bodies;
this format does not add range GETs or change the TSDB index schema.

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

Only v4 chunks from the configured source tenant are mirrored. Its explicit v5 schema selection is
overridden to v4 for new resident chunks. Historical v2/v3 chunks and recovered
native-v5 chunks flush in their original format without mirroring; recovered v5
heads rotate before new rows are appended. Other tenants retain ordinary format
selection. Already-flushed history is not backfilled, and a rolling rollout only
mirrors flushes performed by upgraded ingesters. Empty v4 chunks have no rows to
mirror and are skipped, since v5 requires at least one row.

The primary write completes first. The chunk is marked flushed only after the
shadow object and index write also succeed. During a shadow retry, a transient
flag skips the already-successful primary write. That flag is not checkpointed:
recovery retries both deterministic writes using the existing at-least-once
storage semantics. This does not make the pair an atomic transaction; one tenant
can temporarily contain data missing from the other.

Conversion decodes one source block at a time using pooled decompression buffers.
A process-wide limit of two conversions, held through the shadow upload, bounds
the number of transient v5 copies. Source chunks remain v4 throughout. Shadow
failures still retain unflushed v4 chunks, consume flush-worker capacity and can
increase memory or delay recovery; the concurrency limit does not bound that
backlog. This trial measures stored-v5 behavior, not native-v5 ingestion memory
or chunk-cutting behavior.

The separate metrics are `loki_ingester_shadow_v5_flushes_total` (statuses
`success`, `error`, `skipped_non_v4`, `skipped_empty`),
`loki_ingester_shadow_v5_flush_duration_seconds`,
`loki_ingester_shadow_v5_bytes_total` and `loki_ingester_shadow_v5_in_flight`.
Duration excludes waiting for a conversion slot. Existing primary chunk size and
compression statistics exclude shadow writes.

The shadow tenant needs v5-capable readers and maintenance components. Its
retention, deletion, authorization and query-limit policies are independent of
the source tenant; source-tenant overrides do not automatically transfer. In particular,
a compactor sharing the store can discover its index even if old queriers never
query it. Configure the eventual comparison querier to enable v5 sample identity
negotiation as described below; default legacy identity remains correct but can
require decoding bodies. Shadow queries cover stored data only. No deployment or
query configuration is changed by this code.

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
When a schema contains v5, the querier explicitly negotiates the new identity
with ingesters and uses the same choice for stored data. An ingester must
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
