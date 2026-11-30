# pkg/chunkbuilder/

The chunk-builder is an experimental target. Each instance consumes one partition of a Kafka topic, builds Loki chunks from its streams and uploads them to object storage, the way partition ingesters do. It does not index them yet, so queries cannot see them.

## Public API

- `Config` (`config.go`):
  - Kafka: `-chunk-builder.enabled` (default false), `-chunk-builder.topic` (required), `-chunk-builder.instance-id` (default the hostname; its ordinal suffix is the partition) and `-chunk-builder.consumer-group` (default `chunk-builder`, `DefaultConsumerGroup`). Everything else comes from the shared `kafka_config`, as for partition ingesters: the reader address and client ID, `-kafka.max-consumer-workers`, `-kafka.max-consumer-lag-at-startup` and topic auto-creation.
  - Chunks and flushes, each with the default of its ingester flag:

    | Flag | Ingester flag | Default |
    |---|---|---|
    | `-chunk-builder.chunk-block-size` | `-ingester.chunks-block-size` | 256KB |
    | `-chunk-builder.chunk-target-size` | `-ingester.chunk-target-size` | 1572864 |
    | `-chunk-builder.chunk-encoding` | `-ingester.chunk-encoding` | gzip |
    | `-chunk-builder.max-chunk-age` | `-ingester.max-chunk-age` | 2h |
    | `-chunk-builder.chunk-idle-period` | `-ingester.chunks-idle-period` | 30m |
    | `-chunk-builder.flush-check-period` | `-ingester.flush-check-period` | 30s |
    | `-chunk-builder.concurrent-flushes` | `-ingester.concurrent-flushes` | 32 |
    | `-chunk-builder.flush-op-backoff-{min,max}-period`, `-retries` | `-ingester.flush-op-backoff-*` | 10s, 1m, 10 |
    | `-chunk-builder.flush-op-timeout` | `-ingester.flush-op-timeout` | 10m |

  - Partition ring, each with the default of its ingester flag:

    | Flag | Ingester flag | Default |
    |---|---|---|
    | `-chunk-builder.partition-ring.*` (`partitionring.Config`) | `-ingester.partition-ring.*` | memberlist; 1 owner for 10s before ACTIVE (`Validate` requires a count of 1, since a partition has one chunk-builder); INACTIVE partitions without owners deleted after 13h |
    | `-chunk-builder.owned-streams-check-interval` | `-ingester.owned-streams-check-interval` | 30s |
    | `-chunk-builder.shutdown-marker-path` | `-ingester.shutdown-marker-path` | `common.path_prefix`, set by Loki |

  `Validate` checks every field and parses the encoding. Loki calls it only when the chunk-builder is enabled, because the topic has no default.
- `New(kafkaCfg, cfg, schemaCfg, chunkClients, partitionRing, reg, logger)` (`service.go`) validates the configs, takes the partition from the instance ID, and builds the builder, the flusher, the consumer factory, the partition ring lifecycler with its KV client (or `cfg.PartitionRing.KVStore.Mock`) and the owned streams checks, which read `partitionRing`. It opens no Kafka client: `starting` opens one for the partition check and the offset lag, and the reader opens its own. `chunkClients` needs a client for every schema period, keyed by the start of the period. The service stops the clients. It returns a `*Service`, which is a dskit service. Its `PrepareShutdownHandler` and `PreparePartitionDownscaleHandler` are the operator endpoints.
- `PartitionRingName` (`chunk-builder-partitions`) and `PartitionRingKey` (`chunk-builder-partitions-key`) (`ring.go`) name the chunk-builders' partition ring, for its watchers and, from PR 07, the replay writer.
- Loki wiring is in `pkg/loki`. The `chunk-builder` target is a `UserInvisibleTargetableModule` that depends on `Server`, `MemberlistKV` and `chunk-builder-partition-ring`.
  - `chunk-builder-partition-ring` is a `UserInvisibleModule` (deps `MemberlistKV`, `Server`), as the ingesters' `partition-ring`. Unless the chunk-builder is enabled it is nil; otherwise it watches the ring with a `ring.PartitionRingWatcher` and serves its page at `/chunk-builder/partition-ring`.
  - `initChunkBuilder` routes `/chunk-builder/prepare_shutdown` and `/chunk-builder/prepare_partition_downscale` (GET, POST, DELETE), as the ingester's routes, and defaults the shutdown marker path to `common.path_prefix`, warning if both are empty.
  - `initMemberlistKV` gives the ring's KV store the memberlist KV. When the common ring config is set, the config wrapper applies its `kvstore` to `chunk_builder.partition_ring` and its `instance_id` to `chunk_builder.instance_id`, as it does for the ingester partition ring and lifecycler ID. `common.instance_addr` counts as a common ring config, whose kvstore defaults to consul, so a config with it and memberlist sets the ring's kvstore explicitly, as for the ingester partition ring. An explicit setting always wins.
  - `initChunkBuilder` creates a chunk client for every schema period with `storage.NewChunkClient`. Unlike compactor workers, it does not skip periods whose index is not on object storage, since the chunk-builder builds chunks for any period its entries fall in. So a period whose client cannot be created fails the start. It also fails when the target is selected without `-chunk-builder.enabled`. It loads `-schema-config-file` itself, since the `Store` module, which loads it for other targets, is not a dependency.

## Architecture

```
partition N ──► partition.ReaderService ──batches──► consumer.consume ──► builder.push ──► open chunk per stream
                (as partition ingesters)  (unbuffered) GroupByStream,       append, and the
                                                       max-consumer-workers  full / max_age /
                                                                             schema_period cuts
                                                                                  │ finalize
                                                                                  ▼
                       sweep, every flush-check-period ── idle, not_owned ──►  flush queues (fp % concurrent-flushes)
                       (also queues failed flushes again)                        │ one worker each
                                ▲                                                 ▼
                                │ flags not owned streams                encode, periodWriter.PutChunks
partition ring ──► owned streams checks, every owned-streams-check-interval
(chunk-builder-partitions-key)  ▲
       ▲                        └── ring.PartitionRingWatcher (chunk-builder-partition-ring module)
       └── ring.PartitionInstanceLifecycler: owner = instance ID, partition = its ordinal suffix
```

It follows the partition ingester's design, without limits, WAL or reads.

- **Partition and Kafka clients.**
  - The partition is `partitionring.ExtractPartitionID(-chunk-builder.instance-id)`, as partition ingesters take theirs from their lifecycler ID: the `-N` ordinal suffix, so `chunk-builder-3` consumes partition 3. As for ingesters, an ID that contains `local` or ends in `.lan` consumes partition 0, and an ID without a suffix fails `New`. The instance ID defaults to the hostname.
  - Unlike for ingesters, an ID whose ordinal suffix is not its partition fails `New`. That is an ID with `local` and a suffix, such as `chunk-builder-local-3`: it maps to partition 0, and so would every other replica of its StatefulSet (invariant 2).
  - The reader gets the shared `kafka_config` with `chunk_builder.topic`, `chunk_builder.consumer_group` and no commit interval, so its committer commits nothing (invariant 1). `New` validates that config itself, because Loki validates `kafka_config` only for ingesters.
  - With `-kafka.auto-create-topic-enabled`, as for partition ingesters, every Kafka client sets the cluster's default partition count and asks the brokers to create a missing topic.
- **Partition check.** Before the reader exists, `checkPartition` sends a metadata request that allows auto-creation when it is enabled, through the Kafka client that then polls the offset lag. It fails the start if the topic is missing with auto-creation off, or if the topic has no partition N. It retries for about a minute while a topic is being created. Without it, the reader of a missing topic or partition would wait forever. The reader is created only after the check, since the clients of a reader that never starts are never closed.
- **Reader.** `partition.ReaderService`, as for partition ingesters. It resumes from the consumer group's committed offset plus one, or from the start of the partition. With `-kafka.max-consumer-lag-at-startup`, it consumes in `starting` until the lag is under it. It logs fetch errors and keeps polling, and sends each fetch as one batch on an unbuffered channel.
- **Offset lag** (`offsets.go`). Every 10s, from the start of `starting` so it shows the catch-up too, the chunk-builder sets `offset_lag` to the end offset of its partition minus the next offset to consume. It fetches the offsets with `partition.KafkaOffsetManager`, as the partition reader does when it catches up, through one Kafka client that lives as long as the service. The consumers set the next offset after each batch; before the first one, it is the committed offset plus one, or the start of the partition. A failed poll is logged at a limited rate, counted in `offset_lag_fetch_failures_total` and leaves the gauge as it was, so a stale lag can be told from a lag of 0. The gauge is 0 until the first poll. Unlike `consumption_lag_seconds`, it grows while consumption stalls. The reader service itself only logs the offset lag while it catches up, so ingesters are unchanged.
- **Partition ring** (`ring.go`). Each chunk-builder registers as the owner of its partition in the chunk-builders' partition ring, under its own key, `chunk-builder-partitions-key`, so it never mixes with the ingesters' ring. It uses the partition ingester's `ring.PartitionInstanceLifecycler`, with the owner ID the instance ID and the ingester's defaults:
  - On start, the lifecycler creates the partition in the PENDING state if it is missing, and adds the owner. After `min_partition_owners_count` owners for `min_partition_owners_duration`, the partition becomes ACTIVE.
  - The lifecycler is the reader's partition state provider, so the reader's metrics and logs show the partition state, as for ingesters.
  - The ring publishes which partitions are active. It never assigns them: the instance ID does (invariant 2). The replay writer (PR 07) will write only to active partitions.
  - An INACTIVE partition without owners is deleted after `delete_inactive_partition_after`, by any chunk-builder's lifecycler.
- **Ownership** (`ownership.go`). Every `owned-streams-check-interval`, the owned streams checks look for changes of the active partitions of the ring, as the ingester's `recalculateOwnedStreamsSvc` with its partition strategy. When they changed, each stream is checked again under the read lock of its tenant's streams:
  - A stream is owned if `ActivePartitionForKey(TokenFor(tenant, labels.String()))` over the whole ring is this partition. That is the key that distributors route a stream by; the label string of the decoded record includes `__stream_shard__`. There is no shuffle sharding by tenant, since the chunk-builder enforces no limits, and unlike ingesters no `use_owned_stream_count` limit gates the checks (invariant 3).
  - The flag is `stream.notOwned`, under the stream's `chunkMtx`. The sweep finalizes the open chunk of a not owned stream as `not_owned`, after the idle rule, as ingesters flush not owned streams. A new stream counts as owned until the next change, as in ingesters.
  - It fails open, as the ingester's `updateOwnedStreams`: the flags of a tenant are cleared first, and an error, such as a ring without active partitions, leaves the streams it did not reach owned. An empty ring is not a change.
  - The checks start once the reader caught up, as in ingesters, so the streams of the catch-up are not flushed as not owned.
  - Unlike the ingester's, the checks wait while the chunk-builder's own partition is missing from the ring or PENDING, without recording the active partitions. The ring routes no stream to such a partition, so every stream would count as not owned and lose its open chunk early, for example while the ring is recreated after every chunk-builder restarted. The switch of the partition to ACTIVE is then a change, and the streams are checked.
- **Workers** (`consumer.go`). Each batch is grouped by stream with `partition.GroupByStream`, the ingester's grouping, and the groups run on up to `-kafka.max-consumer-workers` goroutines with `concurrency.ForEachJob`; 0 means the number of CPUs, as the flag intends. A stream's records stay in offset order. Each worker has its own `kafka.Decoder` and hash buffer, since a decoder is not safe for concurrent use. Records that arrive after the reader's context ends are dropped.
  - The groups are keyed by the label string of the records, but streams by fingerprint. So the records of one stream whose labels are spelled two ways run in two groups, and their order is not kept. Distributors normalize the labels they write, so their records never do this.
- **Decoding.** `kafka.Decoder.Decode` reads both record formats and parses the labels. A record without a tenant, in neither format, with labels that do not parse, or without labels is counted in `decode_failures_total`, logged at a limited rate and skipped. The decoder reuses its entries, so `push` appends them before the worker decodes again.
- **Locks** (`builder.go`), as the ingester's:
  - `tenantsMtx` guards the tenants, as `Ingester.instancesMtx`;
  - a tenant's `consistencyMtx` guards its streams, `labelsByFP` and so the mapper. It is read-locked to look a stream up and write-locked to create or remove one, as the ingester's `streamsMap`. `FpMapper.MapFP` runs only under the write lock;
  - a stream's `chunkMtx` guards its chunks. A push holds it for the whole record, as the ingester's `chunkMtx`.

  A stream is locked while `consistencyMtx` is held, and removed only under both locks and only without chunks, so a push never races its removal. Nothing holds `chunkMtx` while it encodes or uploads.
- **Tenants and streams.** A tenant has its streams, keyed by fingerprint, and an `ingester.FpMapper` that resolves fingerprint collisions, as in ingesters.
  - The fingerprint is `HashWithoutLabels` of the stream labels, mapped by the mapper. Keying by fingerprint rather than by the record's label string means two spellings of the same labels never open two chunks.
  - `labelsByFP` holds the labels of every stream the tenant had. It outlives the streams, so a stream that was removed gets the same fingerprint when it comes back.
- **Chunks** (`chunk.go`). A stream holds `[]*chunkDesc`: its finalized chunks that wait to be flushed, oldest first, then at most one open chunk. Pointers keep a flush worker's chunk valid while pushes change the slice.
  - The head block is unordered and accepts out-of-order entries. `Close` orders the chunk. Consecutive chunks of a stream can overlap in time by up to the out-of-order bound, as ingester chunks do.
  - The format of a chunk comes from the schema period of its first entry (`PeriodConfig.ChunkFormat`): V4 from v13. Older formats drop structured metadata; `structured_metadata_dropped_entries_total` counts the entries that lose it.
- **Entries that are skipped or counted.**
  - An entry before the first schema period is discarded (`discarded_entries_total{reason="before_first_schema_period"}`), since no store can hold it.
  - An entry equal to the last one appended to its stream is discarded (`reason="duplicate"`), as ingesters do. So is an entry that the head block already holds.
  - An entry that fails to append, for example because no chunk can be created for its schema period, is logged at a limited rate, counted in `append_failures_total` and skipped, as ingesters skip a push that fails.
  - Replayed data is out of order by at most 1h per stream. An entry older than its stream's newest entry minus half of `max-chunk-age` would be rejected by an ingester. The chunk-builder keeps it and counts it in `late_entries_total`. It usually triggers the max-age finalize below twice: before the late entry, and again at the next entry, which leaves the late entry in a chunk of its own. So it costs small chunks, not data.
- **Finalize rules.** Five rules finalize a chunk. The first three apply when the next entry of the stream arrives, and depend only on the data:
  1. `full`: the entry does not fit (`!SpaceFor`);
  2. `max_age`: the entry would make the chunk span more than `max-chunk-age` of data time;
  3. `schema_period`: the entry belongs to another schema period, so a chunk never spans two periods.

  The fourth and fifth are the sweep's, as in ingesters: every `flush-check-period`, after an initial delay of up to 0.8x the period and with +/- 20% jitter, `sweep` finalizes:

  4. `idle`: every open chunk without an append for more than `chunk-idle-period` of wall-clock time. So the last chunks of a replay are flushed once they go idle;
  5. `not_owned`: every other open chunk of a stream that the ring routes to another partition (see Ownership).

  A stop after prepare-shutdown finalizes the remaining open chunks as `forced`, as the ingester's flush on shutdown.

  A finalized chunk is queued for flushing at once, rather than at the next sweep as in ingesters, so it leaves memory sooner. There is no memory cap, as in partition ingesters. There is no sync-period rule either; it aligns replicas, and a partition has one chunk-builder.
- **Flushes** (`flush.go`), as the ingester's: `concurrent-flushes` `util.PriorityQueue`s, a stream always in queue `fp % concurrent-flushes`, one worker each, oldest chunks first. A queued stream is not queued again.
  - A worker encodes each finalized chunk of the stream, uploads it and drops it. Encoding runs on the worker, off the consume path: `Close`, the bounds rounded to milliseconds, the stream labels plus `__name__="logs"`, and `IngestedAt`, the newest Kafka record timestamp of the chunk, only for `__backfill__` streams in schema periods that store it, as in ingesters. `EncodeTo` decodes the chunk again; like ingesters, the chunk-builder uploads a chunk that fails that check and counts it. The encoded chunk is kept, so a retry uploads the same bytes.
  - A failed flush is retried with the flush op backoff, each attempt with the flush op timeout. Once the retries run out, the op is dropped and counted, and the next sweep queues the stream again, as in ingesters.
  - A rate limiter spreads the flushes over the flush check period, as the ingester's: after each sweep, `setFlushRate` sets the rate to the queued flushes of all the queues divided by the period, times 1.05 to finish a little early, and at least 100 per period. Workers wait for it before each flush. It is unlimited until the first sweep, as in ingesters.
  - Unlike ingesters, the chunk-builder queues a chunk as soon as it is finalized instead of at the next sweep. So `enqueue` also raises the rate, never lowers it, when the queued flushes outgrow it: a burst, such as the catch-up after a sweep with empty queues, flushes over one flush check period instead of at the floor until the next sweep. Only the sweep lowers the rate. Under a steady stream of finalized chunks, the queues still hold up to about one flush check period of flushes, as the limiter spreads them over the period.
  - Immediate flushes are the flush on shutdown, as in ingesters: they skip the rate limiter, and one that fails goes back to its queue with its priority 1s later (`flushBackoff`) instead of being dropped, so it retries until it succeeds. Since the chunk-builder queues a stream as soon as it finalizes a chunk, queueing an immediate flush of a stream that is already queued makes the queued flush immediate, where the ingester would drop it as a duplicate.
  - The chunk-builder has no synchronous flush jobs.
  - The sweep removes streams without chunks.
- **Upload** (`writer.go`). `periodWriter` picks the client of each chunk by `chunk.From`, with a binary search over the periods. A chunk's key depends only on its contents, so uploading it twice is safe. No Store: the chunk-builder only puts chunk objects.
- **Metrics.** All are `loki_chunk_builder_*`. The reader service and the Kafka clients register the metrics of partition ingesters, which the chunk-builder prefixes too, so an ingester in the same process can register them: `loki_chunk_builder_loki_kafka_client_*`. The chunk-builder's own are:
  - consumption: `records_total`, `received_bytes_total`, `decode_failures_total`, `last_offset`, `consumption_lag_seconds`, `offset_lag`, `offset_lag_fetch_failures_total`;
  - chunks: `chunks_finalized_total{reason}`, `open_chunks`, `open_bytes`, `open_entries`, `late_entries_total`, `discarded_entries_total{reason}`, `structured_metadata_dropped_entries_total`, `append_failures_total`;
  - flushes: `unflushed_chunks`, `unflushed_bytes`, `flush_queue_length`, `chunk_size_bytes`, `chunk_utilization`, `chunk_entries`, `chunk_decode_failures_total`, `chunks_uploaded_total`, `uploaded_bytes_total`, `flush_failures_total`, `flush_retries_total`, `flush_ops_dropped_total`;
  - ring: `not_owned_streams`, `streams_ownership_check_duration_seconds`, `shutdown_marker`, as `loki_ingester_not_owned_streams`, `_streams_ownership_check_duration_ms` and `_shutdown_marker`.

  The ring's lifecycler and watcher register dskit's metrics with `name="chunk-builder-partitions"`, so they never collide with the ingesters' ring: `loki_partition_ring_partitions`, `loki_partition_ring_lifecycler_reconciles_total` and the KV client's, with `kv_name="chunk-builder-partitions-lifecycler"` or `-watcher`.

  `consumption_lag_seconds` is the lag of the last consumed batch, so it cannot show a stall; `offset_lag` does. The reader's fetch errors are `loki_chunk_builder_loki_kafka_client_partition_reader_fetch_errors_total`.

## Lifecycle

- `starting`, in the partition ingester's order:
  1. checks the partition;
  2. prepares the shutdown if the shutdown marker exists, as ingesters do;
  3. starts the offset lag polls and creates the reader;
  4. starts the flush workers and the sweep, before the reader, as in ingesters, so the catch-up uploads too;
  5. starts the reader, which catches up first;
  6. starts the owned streams checks;
  7. starts the partition ring lifecycler, which registers the owner, and creates the partition in the PENDING state if it is missing and the shutdown is not prepared. With the shutdown prepared and the partition missing, it waits for the partition, as for ingesters.

  If a step fails, it undoes the steps before it.
- `running` waits for the context or for the reader or the lifecycler to fail, as the ingester watches both. The reader logs fetch errors and keeps polling, the owned streams checks log theirs, and the builder and flushers skip or retry what fails, as in ingesters, so only a failed reader or lifecycler fails the service. Panics are not recovered, as in ingesters.
- `stopping` stops the reader first, so nothing pushes or enqueues, then the owned streams checks and the lifecycler, which keeps the owner unless the shutdown is prepared, as the partition ingester's. Then it closes the watcher (draining an unread failure, since `FailureWatcher.Close` waits for its listener) and stops the sweep.
  - Without prepare-shutdown, it stops the flush workers, since a closed queue panics on enqueue, and discards the open and unflushed chunks (invariant 7).
  - With prepare-shutdown, it flushes everything, as the ingester's flush on shutdown: it finalizes every open chunk as `forced`, queues every stream with finalized chunks as an immediate flush, closes the queues with `Close` so the workers empty them, and waits for the workers. Then, unless the reader or the lifecycler failed, it removes the shutdown marker and returns `modules.ErrStopProcess`, which stops Loki and which the module manager logs as a stop, as the ingester does.
  - If the lifecycler failed, with or without prepare-shutdown, the stop fails with its failure rather than look clean, since the owner may still be in the ring, and the marker stays for the next start.
  - The lifecycler logs a failure to remove the owner but stops cleanly. So a prepared stop reads the ring itself, and fails the same way if the owner is still there or the read fails.

  Then it stops the offset lag polls, closes their Kafka client and stops the chunk clients.
- **Prepare-shutdown** (`shutdown.go`, `/chunk-builder/prepare_shutdown`), as the ingester's `PrepareShutdown`: POST writes the shutdown marker, `chunk-builder-shutdown-requested.txt`, under `-chunk-builder.shutdown-marker-path`, so the preparation survives a restart, and prepares the shutdown: the flush on shutdown and the stop of Loki above, `SetRemoveOwnerOnShutdown(true)` and `SetCreatePartitionOnStartup(false)` on the lifecycler, and `shutdown_marker` 1. DELETE removes the marker and undoes all of it; unlike the ingester's, it also restores the lifecycler's settings. GET answers `set` or `unset`. Without a marker path, every method answers 500. The marker's name differs from the ingester's `shutdown-requested.txt`, since both default to `common.path_prefix`, so preparing one never prepares the other when they run in one process.
- **Prepare partition downscale** (`/chunk-builder/prepare_partition_downscale`), with the ingester's implementation, `partitionring.HandlePrepareDownscale`: 503 unless running; POST switches the partition to INACTIVE and answers its timestamp, or 409 while it is PENDING; DELETE switches an INACTIVE partition back to ACTIVE; GET answers the timestamp of an INACTIVE partition, or 0.
- **Downscale.** As for partition ingesters:
  1. POST `prepare_partition_downscale`. The partition becomes INACTIVE, so the replay writer stops writing to it, and every stream becomes not owned at the next owned streams check, so the next sweep finalizes the open chunks.
  2. Wait until `offset_lag` is 0 while `offset_lag_fetch_failures_total` does not grow, so the chunk-builder has consumed what the partition holds.
  3. POST `prepare_shutdown`, then stop it. The stop flushes what is left, and removes the owner. The partition is deleted after `delete_inactive_partition_after`.

  The records that are still unconsumed when the chunk-builder stops are never built.

## Invariants

These must never be broken. Breaking one loses data, builds it twice, or makes chunks depend on more than the data.

### 1. No offset commit until the records' chunks and index are durable

The committed offset is where the next start resumes. Committing an offset before the chunks and index of its records are in object storage marks those records as consumed while no indexed chunk holds them, so a restart skips them for good. The commit point will be a checkpoint written with compare-and-set; it holds the offset, a snapshot of the open and unflushed chunks and the staged index paths. Until then, nothing is committed (a test asserts it), and every start consumes the partition from the start.

### 2. Exactly one chunk-builder per partition

The instance ID picks a partition's owner, as for partition ingesters, not a consumer-group rebalance, since moving a partition would split its streams' chunks. Two owners would build the same chunks twice and race on the checkpoint. So the partition must exist, an instance ID whose ordinal suffix is not its partition fails the start, and the ring never assigns partitions: it only publishes their owners and which partitions are active, so the replicas follow the partitions that receive data, not the topic's partition count. Nothing enforces one owner yet: two chunk-builders whose instance IDs map to one partition both consume it, and both show as its owners on the ring page.

### 3. No limits, no WAL, no reads

The write path enforced the limits when it accepted the data, so a limit here would drop accepted data. Kafka is the log, so a restart replays instead of reading a WAL. Queriers read what the chunk-builder uploads. Each of these would tie it to the ingester's operational model, which it exists to avoid.

### 4. Exactly one open chunk per stream

Every entry of a stream goes into the stream's one open chunk. A finalized chunk waits for its flush in the stream, and is never appended to again. A second open chunk would hold overlapping entries of the same series that compete for the same time range, and chunks would get smaller. `TestBuilder_HasOneOpenChunkPerStream` checks it after every record.

### 5. Cuts depend only on the data; only the sweep reads the clock and the ring

The full, max_age and schema_period rules use chunk size, the data time of the entries and the schema period, and every stream's records keep their offset order with any number of workers, as long as their labels are spelled one way. So the same records build byte-identical chunks under identical keys as long as no chunk goes idle between them: `TestBuilder_IsDeterministic` checks it for the same entries split into other records, and `TestConsumer_BuildsTheSameChunksWithAnyNumberOfWorkers` for 1 and 8 workers. Idleness uses the wall clock and ownership the partition ring, as in ingesters, so a restart that consumes the same records again can cut a chunk elsewhere and upload it under another key. So can a prepared stop, which finalizes the open chunks where it stops. Queriers dedupe identical entries, as they do across ingester replicas.

### 6. Late entries are kept, never dropped

The chunk-builder enforces no limits, so an entry beyond the out-of-order bound is appended and counted, not rejected. It can cost a small chunk, never the entry.

### 7. Stopping discards the open and unflushed chunks, unless the shutdown is prepared

Nothing commits offsets yet, so the next start consumes their entries again. Uploading them on stop would add objects that a run to the end never produces, with keys that depend on where it stopped. Once checkpoints exist, they go into the checkpoint's snapshot instead.

After prepare-shutdown, the chunk-builder is not expected to run again, so a stop flushes them as the ingester's does, although their keys depend on where it stopped.

### 8. No Store dependency

The chunk-builder uses chunk clients only. The `Store` module brings a TSDB head with a WAL, index downloads and the index write of `PutOne`, none of which the chunk-builder wants. Its index will be its own: a TSDB head rotated into staged files.

## Design rules for upcoming code

- **Follow the partition ingester** for consumption, flushing and errors, unless an invariant says otherwise, and keep the ingester's flag defaults.
- **Cuts at append time depend only on the data** (invariant 5). Only the sweep reads the clock and the ring.
- **The writer routes as the ownership checks do.** The replay writer (PR 07) must pick a stream's partition with `ActivePartitionForKey(TokenFor(tenant, labels.String()))` over all the active partitions of the chunk-builders' ring, with no shuffle sharding. Otherwise the checks flag streams that still arrive, and the sweep cuts their chunks at every flush check.
- **Chunks stay open across checkpoints.** A checkpoint snapshots the open and unflushed chunks instead of cutting them, so the checkpoint interval does not cap chunk size.
- **Each checkpoint rotates the TSDB head into one multi-tenant file per daily table.** The files use the ingester's naming, `<unix-seconds>-<node>.tsdb.gz`, and go to a staging prefix. A separate compactor later splits them per tenant and publishes them.

### Why not offset-range jobs

Loki once had a block-builder that built chunks from jobs, each covering a range of offsets. It was added in #14621 and removed in #19234. Each job ended by cutting a partial chunk for every stream it touched, so a stream got at least one chunk per job, and chunks got smaller as jobs did. The chunk-builder owns its partition continuously and keeps one open chunk per stream instead. Its stream code is a slimmed-down version of the block-builder's (`pkg/blockbuilder` before #19234).

## Known gaps

- The chunks are not indexed until the TSDB head lands, so queries cannot see them yet.
- The mapper and `labelsByFP` are not persisted until checkpoints snapshot them. A restart that consumes from a later offset could map colliding streams to other fingerprints. Which of two colliding streams the mapper sees first can also depend on the workers' scheduling.
- `labelsByFP` keeps the labels of every stream the chunk-builder has seen, removed ones included, for as long as it runs. So its memory follows the number of streams in the partition over time, not only the active ones, and grows with stream churn.
- Unflushed chunks have no memory cap or backpressure, as in ingesters: if uploads keep failing, they pile up. Alert on `unflushed_bytes`.
- Each entry beyond the out-of-order bound costs up to two finalizes, so input with many of them gets much smaller chunks.
- Determinism is tested with gzip only; zstd's is not verified.
- With `-kafka.max-consumer-lag-at-startup`, `starting` lasts until the reader caught up, and without commits it catches up from the start of the partition.
- With auto-creation, each Kafka client sets the cluster-wide default partition count, as for partition ingesters.
- The reader reads the committed offset once at start, with no retry, as for partition ingesters. So a start on a broker whose group coordinator is not ready yet fails with `COORDINATOR_NOT_AVAILABLE` and relies on the orchestrator to restart it.
- Without commits, every restart consumes the whole partition again.
- A not owned stream that keeps receiving records, because the chunk-builder lags behind a change of the ring, is finalized at every sweep, so its chunks stay small for as long as the lag lasts.
- The owned streams checks fail open, as in ingesters: with no active partition, no stream is flushed as `not_owned`, so a downscale to zero relies on the flush of the prepared stop.
- A downscale must wait until `offset_lag` is 0 before the stop; nothing waits for it, and the rollout-operator waits only for a fixed delay. The records left in the partition are never built.
- As for ingesters, an instance ID that contains `local` or ends in `.lan` and has no ordinal suffix, such as a laptop's hostname, consumes partition 0. So several chunk-builders on such a host without instance IDs consume partition 0 together.
- The ring does not enforce one owner per partition (invariant 2), and an owner whose instance ID changed stays in the ring, as with ingesters.
- The shutdown marker survives a restart only on a persistent path.
- A prepared stop with a failing store retries until it is killed, as with ingesters.

## Stack status

The chunk-builders land as a stack of PRs. Every PR in the stack updates this file in the same change, so it always describes the code. Each new package in the stack, such as the chunk-builders-compactor, gets its own `AGENTS.md` and `CLAUDE.md` symlink the same way.

| PR | Status | Adds |
|----|--------|------|
| 01 scaffolding | merged | The `chunk-builder` target. It consumes and decodes one partition and commits no offsets. |
| 02 chunks | merged | Consumption, workers, flushing and errors as in partition ingesters. One open chunk per stream, finalized when full, at the max chunk age, at a schema period boundary or when the sweep finds it idle. Flush queues upload finalized chunks with a chunk client per schema period. |
| 03 partition ring | this code | Each chunk-builder registers its partition, which its instance ID names as for partition ingesters, in a partition ring of its own, so the replicas follow the active partitions. Streams that the ring routes to another partition are flushed as `not_owned`. Adds the downscale and prepare-shutdown endpoints, and the flush on a prepared shutdown. |
| 04 TSDB head | planned | Adds flushed chunk refs to an in-memory TSDB head. Each checkpoint rotates the head into one multi-tenant file per daily table and uploads it to a staging prefix. |
| 05 checkpoints | planned | Snapshots the open and unflushed chunks, the mapper and the labels by fingerprint, and writes the checkpoint (offset, snapshot, staged paths) with compare-and-set as the commit point, then commits the Kafka offset. |
| 06 compactor | planned | Adds a chunk-builders-compactor target. It merges staged files per tenant and table, publishes per-tenant files into the live tables, applies processed deletes and bumps cache generations. |
| 07 replay writer | planned | The distributor writes replayed data to the replay topic, picking partitions from the chunk-builders' partition ring as for the ingest topic, but over all the active partitions, as the ownership checks expect. |
| follow-up: replay-done marker | optional | An in-band control record for a tenant and a stream selector. It finalizes the open chunks of the matching streams, so the last chunks of a replay flush without waiting for the idle period. |
