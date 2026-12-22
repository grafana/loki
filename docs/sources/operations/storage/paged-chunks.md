---
title: Experimental paged chunks
description: Configure and validate the experimental v5 chunk storage format.
---

# Experimental paged chunks

The experimental v5 format separates timestamps, line lengths, sample identity,
structured metadata and log bodies into independently compressed sections. Loki
still fetches the entire chunk object. Eligible queries avoid decompressing bodies;
this format does not add range GETs or change the TSDB index schema.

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
