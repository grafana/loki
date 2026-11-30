# pkg/chunkbuilder/

The chunk-builder is an experimental target. Each instance consumes one partition of a Kafka topic, builds Loki chunks from its streams and uploads them to object storage. It does not index them yet, so queries cannot see them.

## Public API

- `Config` (`config.go`):
  - Kafka: `-chunk-builder.enabled` (default false), `-chunk-builder.topic` (required), `-chunk-builder.partition-id` (default -1, the hostname's ordinal) and `-chunk-builder.consumer-group` (default `chunk-builder`, `DefaultConsumerGroup`).
  - Chunks, with the ingester defaults: `-chunk-builder.chunk-block-size` (256KB), `-chunk-builder.chunk-target-size` (1572864), `-chunk-builder.chunk-encoding` (gzip) and `-chunk-builder.max-chunk-age` (2h).
  - `-chunk-builder.idle-bytes` (1GiB): how much the partition consumes after a stream's last entry before its chunk is finalized.

  `Validate` checks every field and parses the encoding. Loki calls it only when the chunk-builder is enabled, because the topic has no default.
- `New(kafkaCfg, cfg, schemaCfg, chunkClients, reg, logger)` (`service.go`) validates the configs, resolves the partition, and builds the Kafka client, the consumer, the builder and the uploader. `chunkClients` needs a client for every schema period, keyed by the start of the period. The service stops the clients. It returns a `*Service`, which is a dskit service.
- Loki wiring is in `pkg/loki`. The `chunk-builder` target is a `UserInvisibleTargetableModule` that depends only on `Server`. `initChunkBuilder` creates a chunk client for every schema period with `storage.NewChunkClient`. Unlike compactor workers, it does not skip periods whose index is not on object storage, since the chunk-builder builds chunks for any period its entries fall in. So a period whose client cannot be created fails the start. It also fails when the target is selected without `-chunk-builder.enabled`. It loads `-schema-config-file` itself, since the `Store` module, which loads it for other targets, is not a dependency.

## Architecture

```
partition N ──► SinglePartitionConsumer ──records──► Service.running ──► processor.process
                                       (unbuffered)  one goroutine      │
                                                                         ├─ builder.advance  idle finalize
                                                                         ├─ decode
                                                                         ├─ builder.push     append, other finalizes
                                                                         └─ uploader.upload  finalized chunks, retried
```

Everything runs on the service goroutine, without locks. The records channel is unbuffered, so a slow upload slows consumption down instead of piling up chunks.

- **Partition and Kafka client.**
  - `resolvePartitionID` uses `-chunk-builder.partition-id` if it is 0 or more. Otherwise it takes the `-N` ordinal suffix of the hostname, so `chunk-builder-3` consumes partition 3, and a hostname without one fails the start. It does not use `partitionring.ExtractPartitionID`, which maps hostnames that contain `local` to partition 0.
  - `client.NewReaderClient` gets the shared `kafka_config` with `chunk_builder.topic` and with topic auto-creation off, so a mistyped topic fails the start instead of being created. `New` validates that config itself, because Loki validates `kafka_config` only for ingesters.
- **Resume offset.** Before the consumer starts, `initResumeOffset` checks that the topic has the partition, then resumes from the consumer group's committed offset plus one, or from the start of the partition. It retries three times with backoff.
- **Decoding.** `kafka.Decoder.Decode` reads both record formats and parses the labels. A record without a key (the tenant), in neither format, with labels that do not parse, or without labels is counted in `decode_failures_total`, logged at a limited rate and skipped. The decoder reuses its entries, so `push` appends them before the next record is decoded.
- **Tenants and streams** (`builder.go`). A tenant has its streams, keyed by fingerprint, and an `ingester.FpMapper` that resolves fingerprint collisions, as in ingesters.
  - The fingerprint is `HashWithoutLabels` of the stream labels, mapped by the mapper. Keying by fingerprint rather than by the record's label string means two spellings of the same labels never open two chunks.
  - `labelsByFP` holds the labels of every stream the tenant had. It outlives the streams, so a stream that was dropped for being idle gets the same fingerprint when it comes back.
- **One open chunk per stream.** Every entry of a stream goes into its open chunk, as in partition ingesters.
  - The head block is unordered and accepts out-of-order entries. `Close` orders the chunk. Consecutive chunks of a stream can overlap in time by up to the out-of-order bound, as ingester chunks do.
  - The format of a chunk comes from the schema period of its first entry (`PeriodConfig.ChunkFormat`): V3 up to v12, V4 from v13. V3 chunks drop structured metadata; `structured_metadata_dropped_entries_total` counts the entries that lose it.
- **Entries that are skipped or counted.**
  - An entry before the first schema period is discarded (`discarded_entries_total{reason="before_first_schema_period"}`), since no store can hold it.
  - An entry equal to the last one appended to its stream is discarded (`reason="duplicate"`), as ingesters do. So is an entry that the head block already holds.
  - Replayed data is out of order by at most 1h per stream. An entry older than its stream's newest entry minus half of `max-chunk-age` would be rejected by an ingester. The chunk-builder keeps it and counts it in `late_entries_total`. It usually triggers the max-age finalize below twice: before the late entry, and again at the next entry, which leaves the late entry in a chunk of its own. So it costs small chunks, not data.
- **Finalize rules.** Four rules finalize a chunk, and none reads the wall clock. The first three apply when the next entry of the stream arrives:
  1. `full`: the entry does not fit (`!SpaceFor`);
  2. `max_age`: the entry would make the chunk span more than `max-chunk-age` of data time;
  3. `schema_period`: the entry belongs to another schema period, so a chunk never spans two periods;
  4. `idle`: before each record, `advance` finalizes the chunk of every stream whose last append was `idle-bytes` of record values ago. Every record counts, including those that fail to decode. Idle streams are dropped. `byLastAppend` keeps the streams in order of last append, so the check stops at the first stream that is not idle.

  There is no memory cap, as in partition ingesters: memory is one open chunk per active stream, sized by the streams of the partition. There is no sync-period rule either; it aligns replicas, and a partition has one chunk-builder.
- **Encoding** (`chunk.go`). `Close`, then the bounds rounded to milliseconds. The labels are the stream labels plus `__name__="logs"`, as in ingester flushes. `IngestedAt` is the newest Kafka record timestamp of the chunk, and only for `__backfill__` streams in schema periods that store it, as in ingesters. `EncodeTo` decodes the chunk again; like ingesters, the chunk-builder uploads a chunk that fails that check and counts it.
- **Upload** (`writer.go`). `periodWriter` picks the client of each chunk by `chunk.From`, with a binary search over the periods. `uploader` retries with backoff until the upload succeeds or the context ends. A chunk's key depends only on its contents, so uploading it twice is safe. No Store: the chunk-builder only puts chunk objects.
- **Metrics.** All are `loki_chunk_builder_*`:
  - consumption: `records_total`, `received_bytes_total`, `decode_failures_total`, `last_offset`, `consumption_lag_seconds`, and the consumer's `single_partition_consumer_{fetch_errors,polls}_total`;
  - chunks: `chunks_finalized_total{reason}`, `chunk_size_bytes`, `chunk_utilization`, `chunk_entries`, `chunk_decode_failures_total`, `open_chunks`, `open_bytes`, `open_entries`, `late_entries_total`, `discarded_entries_total{reason}`, `structured_metadata_dropped_entries_total`;
  - upload: `chunks_uploaded_total`, `uploaded_bytes_total`, `upload_failures_total`, `upload_retries_total`.

  `consumption_lag_seconds` is the lag of the last consumed record, so it cannot show a stall; alert on fetch errors for that.

## Lifecycle

- `starting` sets the resume offset, then starts the consumer. If either fails, it closes the watcher, the Kafka client and the chunk clients.
- `running` processes each record. The service fails if a chunk fails to build or encode, or if the consumer closes the records channel outside a shutdown (with the watcher's error, which names the consumer, or "the consumer stopped unexpectedly"). An upload that is cut short by the shutdown is not a failure.
- `stopping` stops the consumer unless it already failed, closes the watcher (draining an unread failure, since `FailureWatcher.Close` waits for its listener), closes the Kafka client, stops the chunk clients and discards the open chunks.

## Invariants

These must never be broken. Breaking one loses data, builds it twice, or makes chunks depend on more than the data.

### 1. No offset commit until the records' chunks and index are durable

The committed offset is where the next start resumes. Committing an offset before the chunks and index of its records are in object storage marks those records as consumed while no indexed chunk holds them, so a restart skips them for good. The commit point will be a checkpoint written with compare-and-set; it holds the offset, a snapshot of the open chunks and the staged index paths. Until then, nothing is committed (a test asserts it), and every start consumes the partition from the start.

### 2. Exactly one chunk-builder per partition

Configuration picks a partition's owner, not a consumer-group rebalance, since moving a partition would split its streams' chunks. Two owners would build the same chunks twice and race on the checkpoint; no owner leaves the partition unconsumed. So hostnames have no fallback to partition 0, the partition must exist, and the StatefulSet has as many replicas as the topic has partitions.

### 3. No limits, no WAL, no reads

The write path enforced the limits when it accepted the data, so a limit here would drop accepted data. Kafka is the log, so a restart replays instead of reading a WAL. Queriers read what the chunk-builder uploads. Each of these would tie it to the ingester's operational model, which it exists to avoid.

### 4. Exactly one open chunk per stream

Every entry of a stream goes into the stream's one open chunk, and a finalized chunk is replaced only when the next entry arrives. A second open chunk would hold overlapping entries of the same series that compete for the same time range, and chunks would get smaller. `TestBuilder_HasOneOpenChunkPerStream` checks it after every record.

### 5. Every finalize decision depends only on the data

The four rules use chunk size, the data time of the entries, the schema period and the bytes consumed since the stream's last entry. None reads the wall clock. So the same records build byte-identical chunks under identical keys: a restart that consumes them again overwrites objects rather than adding new ones. `TestBuilder_IsDeterministic` checks it, also for the same entries split into other records. Idleness depends on the records' sizes, which a restart consumes unchanged.

### 6. Late entries are kept, never dropped

The chunk-builder enforces no limits, so an entry beyond the out-of-order bound is appended and counted, not rejected. It can cost a small chunk, never the entry.

### 7. Stopping discards the open chunks

Nothing commits offsets yet, so the next start consumes the entries of the open chunks again. Uploading them on stop would add objects that a run to the end never produces, with keys that depend on where it stopped. Once checkpoints exist, the open chunks go into the checkpoint's snapshot instead.

### 8. No Store dependency

The chunk-builder uses chunk clients only. The `Store` module brings a TSDB head with a WAL, index downloads and the index write of `PutOne`, none of which the chunk-builder wants. Its index will be its own: a TSDB head rotated into staged files.

## Design rules for upcoming code

- **Finalize and cut decisions depend only on the data, never on the wall clock** (invariant 5). A flush can still run on a timer, because it does not change what a chunk holds.
- **Chunks stay open across flushes.** A flush snapshots the open chunks into the checkpoint instead of cutting them, so the flush interval does not cap chunk size.
- **Each flush rotates the TSDB head into one multi-tenant file per daily table.** The files use the ingester's naming, `<unix-seconds>-<node>.tsdb.gz`, and go to a staging prefix. A separate compactor later splits them per tenant and publishes them.

### Why not offset-range jobs

Loki once had a block-builder that built chunks from jobs, each covering a range of offsets. It was added in #14621 and removed in #19234. Each job ended by cutting a partial chunk for every stream it touched, so a stream got at least one chunk per job, and chunks got smaller as jobs did. The chunk-builder owns its partition continuously and keeps one open chunk per stream instead. Its stream code is a slimmed-down version of the block-builder's (`pkg/blockbuilder` before #19234).

## Known gaps

- The chunks are not indexed until the TSDB head lands, so queries cannot see them yet.
- The mapper and `labelsByFP` are not persisted until checkpoints snapshot them. A restart that consumes from a later offset could map colliding streams to other fingerprints.
- `labelsByFP` keeps the labels of every stream the chunk-builder has seen, idle ones included, for as long as it runs. So its memory follows the number of streams in the partition over time, not only the active ones, and grows with stream churn.
- At the end of a replay, each stream's last chunk stays open, since no more records arrive to make it idle, until the replay-done marker lands.
- Each entry beyond the out-of-order bound costs up to two finalizes, so input with many of them gets much smaller chunks.
- Determinism is tested with gzip only; zstd's is not verified.
- The resume offset gets three retries, well under a second in total, so a start on a broker whose group coordinator is not ready yet fails with `COORDINATOR_NOT_AVAILABLE` and relies on the orchestrator to restart it.
- There is no offset-lag metric yet.
- Without commits, every restart consumes the whole partition again.

## Stack status

The chunk-builders land as a stack of PRs. Every PR in the stack updates this file in the same change, so it always describes the code. Each new package in the stack, such as the chunk-builders-compactor, gets its own `AGENTS.md` and `CLAUDE.md` symlink the same way.

| PR | Status | Adds |
|----|--------|------|
| 01 scaffolding | merged | The `chunk-builder` target. It consumes and decodes one partition and commits no offsets. |
| 02 chunks | this code | One open chunk per stream, finalized when full, at the max chunk age, at a schema period boundary or when idle in consumed bytes. Uploads finalized chunks with a chunk client per schema period. |
| 03 TSDB head | planned | Adds finalized chunk refs to an in-memory TSDB head. Each flush rotates the head into one multi-tenant file per daily table and uploads it to a staging prefix. |
| 04 checkpoints | planned | Snapshots the open chunks, the mapper and the labels by fingerprint, and writes the checkpoint (offset, snapshot, staged paths) with compare-and-set as the commit point, then commits the Kafka offset. |
| 05 compactor | planned | Adds a chunk-builders-compactor target. It merges staged files per tenant and table, publishes per-tenant files into the live tables, applies processed deletes and bumps cache generations. |
| 06 replay writer | planned | The distributor writes replayed data to the replay topic with `kafka.EncodeWithTopic`. |
| follow-up: replay-done marker | planned | An in-band control record for a tenant and a stream selector. It finalizes the open chunks of the matching streams, so the last chunk of a replay does not wait. |
