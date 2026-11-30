# pkg/chunkbuilder/

The chunk-builder is an experimental target. Each instance consumes one partition of a Kafka topic, builds Loki chunks from its streams and uploads them to object storage, the way partition ingesters do. It indexes the uploaded chunks in an in-memory TSDB head and stages the head's files in object storage, as ingesters build their index. Checkpoints make what it consumed durable: each one stages the head's files, snapshots the open and unflushed chunks, and records the offset with a conditional write, which is the commit point. Nothing publishes the staged files yet, so queries cannot see the chunks.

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

  - TSDB index and checkpoints:

    | Flag | Default | Notes |
    |---|---|---|
    | `-chunk-builder.tsdb-staging-path-prefix` | `chunk-builder-staging/` (`DefaultTSDBStagingPathPrefix`) | The prefix of the staged files, in each period's object store. |
    | `-chunk-builder.checkpoint-interval` | 15m | Each checkpoint rotates the TSDB head, so this is the ingester's rotation period, which ingesters do not expose as a flag. At least 1s, since file names hold seconds. |
    | `-chunk-builder.checkpoint-max-consumed-bytes` | 4GB (`flagext.ByteSize`) | A checkpoint comes early once the records consumed since the last one hold this many bytes, so a crash re-reads at most about this much. 0 disables it. |
    | `-chunk-builder.checkpoint-store` | required | An object store type or a named store, from `storage_config.object_store`, as `-compactor.delete-request-store` names its store. It is required so a new schema period never moves the checkpoints. |
    | `-chunk-builder.checkpoint-path-prefix` | `chunk-builder-checkpoints/` (`DefaultCheckpointPathPrefix`) | The prefix of the checkpoints and snapshots, in the checkpoint store. |

    `-chunk-builder.flush-op-timeout` also bounds the build and upload of each staged file.

  `Validate` checks every field, parses the encoding, checks the staging and checkpoint prefixes with `config.ValidatePathPrefix`, and that neither holds the other. Loki calls it only when the chunk-builder is enabled, because the topic and the checkpoint store have no default.
- `New(kafkaCfg, cfg, schemaCfg, chunkClients, indexClients, checkpointBucket, partitionRing, reg, logger)` (`service.go`) validates the configs, takes the partition from the instance ID, and builds the builder, the flusher, the indexer, the checkpointer, the consumer factory, the partition ring lifecycler with its KV client (or `cfg.PartitionRing.KVStore.Mock`) and the owned streams checks, which read `partitionRing`.
  - It opens no Kafka client: `starting` opens one for the partition check, the offset lag and the commits, and the reader opens its own.
  - `chunkClients` needs a chunk client and `indexClients` an object client for every schema period, keyed by the start of the period. `checkpointBucket` is an `objstore.Bucket`, since `client.ObjectClient` has no conditional writes. The service stops the clients and closes the bucket.
  - `New` fails if the staging or the checkpoint prefix equals, holds or is held by the `path_prefix` or `sharded_path_prefix` of any period, since a directory under a live prefix would be listed as a live table. It fails if the bucket does not list `objstore.IfNotExists` in `SupportedObjectUploadOptions()`.
  - It gives the process a run ID, a ULID, which names its staged files and marks its checkpoints.
  - It returns a `*Service`, which is a dskit service. Its `PrepareShutdownHandler` and `PreparePartitionDownscaleHandler` are the operator endpoints.
- `PartitionRingName` (`chunk-builder-partitions`) and `PartitionRingKey` (`chunk-builder-partitions-key`) (`ring.go`) name the chunk-builders' partition ring, for its watchers and, from PR 07, the replay writer.
- Loki wiring is in `pkg/loki`. The `chunk-builder` target is a `UserInvisibleTargetableModule` that depends on `Server`, `MemberlistKV` and `chunk-builder-partition-ring`.
  - `chunk-builder-partition-ring` is a `UserInvisibleModule` (deps `MemberlistKV`, `Server`), as the ingesters' `partition-ring`. Unless the chunk-builder is enabled it is nil; otherwise it watches the ring with a `ring.PartitionRingWatcher` and serves its page at `/chunk-builder/partition-ring`.
  - `initChunkBuilder` routes `/chunk-builder/prepare_shutdown` and `/chunk-builder/prepare_partition_downscale` (GET, POST, DELETE), as the ingester's routes, and defaults the shutdown marker path to `common.path_prefix`, warning if both are empty.
  - `initMemberlistKV` gives the ring's KV store the memberlist KV. When the common ring config is set, the config wrapper applies its `kvstore` to `chunk_builder.partition_ring` and its `instance_id` to `chunk_builder.instance_id`, as it does for the ingester partition ring and lifecycler ID. `common.instance_addr` counts as a common ring config, whose kvstore defaults to consul, so a config with it and memberlist sets the ring's kvstore explicitly, as for the ingester partition ring. An explicit setting always wins.
  - For every schema period, `initChunkBuilder` creates a chunk client with `storage.NewChunkClient`, and an object client with `storage.NewObjectClient`, the client that the period's TSDB index store uploads with. Unlike compactor workers, it does not skip periods whose index is not on object storage, since the chunk-builder builds chunks for any period its entries fall in. So a period whose clients cannot be created fails the start. It also fails when the target is selected without `-chunk-builder.enabled`. It loads `-schema-config-file` itself, since the `Store` module, which loads it for other targets, is not a dependency.
  - `getChunkBuilderCheckpointBucket` builds the checkpoint bucket with `bucket.NewClient` from `storage_config.object_store`, resolving a named store, as `getDataObjBucket` does for the dataobj-builder. It does so whatever `use_thanos_objstore` says, so the store needs its config in `object_store`.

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
                                │                                                 │ uploaded
                                │                                                 ▼
                                │                                        head.append: one tsdb.Builder per daily table,
                                │                                        series labels + __loki_tenant__
                                │                                                 │ swap, in the cut of each checkpoint
                                │                                                 ▼
                                │                                        stager: BuildInMemory, gzip, PutObject to
                                │                                        <staging-prefix><table>/<ts>-chunk-builder-<N>-<run>.tsdb.gz
                                │
checkpointer, every checkpoint-interval or checkpoint-max-consumed-bytes:
  cut (consumers and flush steps paused): views of every chunk + labelsByFP at offset next, head swap
  ──► stage the swapped head ──► snapshot parts ──► create checkpoints/<seq>.json if absent ──► commit next-1 to Kafka
                                │
partition ring ──► owned streams checks, every owned-streams-check-interval
(chunk-builder-partitions-key)  ▲
       ▲                        └── ring.PartitionRingWatcher (chunk-builder-partition-ring module)
       └── ring.PartitionInstanceLifecycler: owner = instance ID, partition = its ordinal suffix
```

It follows the partition ingester's design, without limits, WAL or reads.

- **Partition and Kafka clients.**
  - The partition is `partitionring.ExtractPartitionID(-chunk-builder.instance-id)`, as partition ingesters take theirs from their lifecycler ID: the `-N` ordinal suffix, so `chunk-builder-3` consumes partition 3. As for ingesters, an ID that contains `local` or ends in `.lan` consumes partition 0, and an ID without a suffix fails `New`. The instance ID defaults to the hostname.
  - Unlike for ingesters, an ID whose ordinal suffix is not its partition fails `New`. That is an ID with `local` and a suffix, such as `chunk-builder-local-3`: it maps to partition 0, and so would every other replica of its StatefulSet (invariant 2).
  - The reader gets the shared `kafka_config` with `chunk_builder.topic`, `chunk_builder.consumer_group` and no commit interval, so its committer never commits: checkpoints do (invariant 1). `New` validates that config itself, because Loki validates `kafka_config` only for ingesters.
  - With `-kafka.auto-create-topic-enabled`, as for partition ingesters, every Kafka client sets the cluster's default partition count and asks the brokers to create a missing topic.
- **Partition check.** Before the reader exists, `checkPartition` sends a metadata request that allows auto-creation when it is enabled, through the Kafka client that then polls the offset lag. It fails the start if the topic is missing with auto-creation off, or if the topic has no partition N. It retries for about a minute while a topic is being created. Without it, the reader of a missing topic or partition would wait forever. The reader is created only after the check, since the clients of a reader that never starts are never closed.
- **Reader.** `partition.ReaderService`, as for partition ingesters, unchanged. It resumes from the consumer group's committed offset plus one, or from the start of the partition, so the start first commits the offset of the latest checkpoint (see Checkpoints). With `-kafka.max-consumer-lag-at-startup`, it consumes in `starting` until the lag is under it. It logs fetch errors and keeps polling, and sends each fetch as one batch on an unbuffered channel.
- **Offset lag** (`offsets.go`). Every 10s, from the restore on so it shows the catch-up too, the chunk-builder sets `offset_lag` to the end offset of its partition minus the next offset to consume. It fetches the offsets with `partition.KafkaOffsetManager`, as the partition reader does when it catches up, through one Kafka client that lives as long as the service and also commits the checkpoints' offsets. The restore sets the next offset to the checkpoint's, and the consumers advance it after each batch. A failed poll is logged at a limited rate, counted in `offset_lag_fetch_failures_total` and leaves the gauge as it was, so a stale lag can be told from a lag of 0. The gauge is 0 until the first poll. Unlike `consumption_lag_seconds`, it grows while consumption stalls. The reader service itself only logs the offset lag while it catches up, so ingesters are unchanged.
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
  - **Position.** The consumer holds the position's lock for each whole batch, until it has advanced the next offset and the consumed bytes, so a checkpoint's cut never lands in a batch. After each batch it calls the checkpointer, which wakes its loop once the cap is passed.
  - **Offsets.** A batch's records before the next offset are dropped: a checkpoint holds them, and the reader returns them if the consumer group's offset fell behind the checkpoint. A missing offset fails the service, and the consumer drops every later record. Loki's topics have no compaction or transactions, so a gap means lost records. For example, `KafkaReader.Poll` drops the records of a fetch that also returns an error, such as franz-go's `ErrDataLoss` after retention. The restart then consumes again from the checkpoint.
  - The groups are keyed by the label string of the records, but streams by fingerprint. So the records of one stream whose labels are spelled two ways run in two groups, and their order is not kept. Distributors normalize the labels they write, so their records never do this.
- **Decoding.** `kafka.Decoder.Decode` reads both record formats and parses the labels. A record without a tenant, in neither format, with labels that do not parse, or without labels is counted in `decode_failures_total`, logged at a limited rate and skipped. The decoder reuses its entries, so `push` appends them before the worker decodes again.
- **Locks** (`builder.go`), as the ingester's:
  - `tenantsMtx` guards the tenants, as `Ingester.instancesMtx`;
  - a tenant's `consistencyMtx` guards its streams, `labelsByFP` and so the mapper. It is read-locked to look a stream up and write-locked to create or remove one, as the ingester's `streamsMap`. `FpMapper.MapFP` runs only under the write lock;
  - a stream's `chunkMtx` guards its chunks. A push holds it for the whole record, as the ingester's `chunkMtx`.

  A stream is locked while `consistencyMtx` is held, and removed only under both locks and only without chunks, so a push never races its removal. Nothing holds `chunkMtx` while it encodes or uploads.
- **Tenants and streams.** A tenant has its streams, keyed by fingerprint, and an `ingester.FpMapper` that resolves fingerprint collisions, as in ingesters.
  - The fingerprint is `HashWithoutLabels` of the stream labels, mapped by the mapper. Keying by fingerprint rather than by the record's label string means two spellings of the same labels never open two chunks. Tests replace the hash (`builder.hash`) to make collisions.
  - `labelsByFP` holds the labels of every stream the tenant had. It outlives the streams, so a stream that was removed gets the same fingerprint when it comes back. It never drops an entry, which lets a snapshot rebuild the mapper.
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
  - A worker encodes each finalized chunk of the stream, uploads it, then indexes and drops it in one step. It read-locks `cutMtx` for the encode, which closes the chunk, and for the index, `observe` and drop. A checkpoint's cut write-locks it, so it never sees a chunk mid-encode, nor a chunk that is both in the head and in its stream. It never holds it across the upload. Encoding runs on the worker, off the consume path: `Close`, the bounds rounded to milliseconds, the stream labels plus `__name__="logs"`, and `IngestedAt`, the newest Kafka record timestamp of the chunk, only for `__backfill__` streams in schema periods that store it, as in ingesters. `EncodeTo` decodes the chunk again; like ingesters, the chunk-builder uploads a chunk that fails that check and counts it. The encoded chunk is kept, so a retry uploads the same bytes.
  - A failed flush is retried with the flush op backoff, each attempt with the flush op timeout. Once the retries run out, the op is dropped and counted, and the next sweep queues the stream again, as in ingesters.
  - A rate limiter spreads the flushes over the flush check period, as the ingester's: after each sweep, `setFlushRate` sets the rate to the queued flushes of all the queues divided by the period, times 1.05 to finish a little early, and at least 100 per period. Workers wait for it before each flush. It is unlimited until the first sweep, as in ingesters.
  - Unlike ingesters, the chunk-builder queues a chunk as soon as it is finalized instead of at the next sweep. So `enqueue` also raises the rate, never lowers it, when the queued flushes outgrow it: a burst, such as the catch-up after a sweep with empty queues, flushes over one flush check period instead of at the floor until the next sweep. Only the sweep lowers the rate. Under a steady stream of finalized chunks, the queues still hold up to about one flush check period of flushes, as the limiter spreads them over the period.
  - Immediate flushes are the flush on shutdown, as in ingesters: they skip the rate limiter, and one that fails goes back to its queue with its priority 1s later (`flushBackoff`) instead of being dropped, so it retries until it succeeds. Since the chunk-builder queues a stream as soon as it finalizes a chunk, queueing an immediate flush of a stream that is already queued makes the queued flush immediate, where the ingester would drop it as a duplicate.
  - The chunk-builder has no synchronous flush jobs.
  - The sweep removes streams without chunks.
- **Upload** (`writer.go`). `periodWriter` picks the client of each chunk by `chunk.From`, with a binary search over the periods. A chunk's key depends only on its contents, so uploading it twice is safe. No Store: the chunk-builder only puts chunk objects and staged files.
- **TSDB head** (`head.go`). The ingester's `HeadManager` and `tsdbManager.buildFromHead`, without the WAL, the postings and the reads, in the shape of the block-builder's `TsdbCreator`.
  - The flush worker indexes a chunk right after `PutChunks` succeeds, in the step that drops the chunk, as the ingester's store writes the index after the chunk. So the index never points at a missing chunk, and a retry never indexes a chunk twice, since a flushed chunk is not flushed again. The entry is `chunkMeta`, as the TSDB index store's `IndexChunk` builds it: checksum, bounds, `IngestedAt`, KB and entries. The labels are the stream's, without `__name__`.
  - The head holds one `tsdb.Builder` per daily table, so a rotation only builds and uploads. `append` adds `__loki_tenant__` to the labels and adds the chunk to every table it spans (`TableRanges.IndexTablesFor`), so a chunk across midnight is in two tables, as in ingesters. The series fingerprint is the stream's, without the tenant label. Each table's builder uses the TSDB format of its period (`PeriodConfig.TSDBFormat`: V3 for v13, V4 for v14), computed once in `newHead`, since `TSDBFormat` memoizes the schema version and is not safe for concurrent use. A chunk in no TSDB table, which only a non-TSDB period can cause, is logged at a limited rate and not indexed.
  - One mutex guards the head. An append holds it while it adds its chunk, and `rotate` while it swaps in an empty head. So every chunk lands in exactly one head, and appends wait only for the swap, never for the build or the upload. `TestIndexer_StagesEveryChunkOnceWhileAppendsAndRotationsRun` checks it with `-race`.
- **Rotation and staging** (`staging.go`). Each checkpoint rotates the head, as the ingester's `HeadManager.rotateAndBuild`, and the checkpointer serializes the rotations:
  - `swap(now)` runs in the cut: it swaps in an empty head and makes the old one pending. `stagePending(ctx)` stages the pending head and returns the files it staged, also when it fails on a later one. A checkpoint first stages a head whose staging failed, and does not cut while it fails. So at most one rotated head waits, and the head keeps growing meanwhile, as in ingesters.
  - `due(now)` reports that a new checkpoint period started since the head's start, on the wall clock (`now/period > start/period`), so with 15m the heads end at :00, :15, :30 and :45, as in ingesters.
  - A new head starts at the rotation's time, or a second after the previous start if it falls in the same second, as `HeadManager.Rotate` does.
  - The stager builds each table's file in memory (`Builder.BuildInMemory`, as the block-builder did), so nothing touches the local disk. It gzips it, as the index shipper uploads files, and uploads it with the object client of the table's period, wrapped with the staging prefix. Each table is dropped from the rotated head once it is staged, so a retry uploads only the others. A head without chunks stages nothing, as in ingesters. The build and upload of each file is bounded by `-chunk-builder.flush-op-timeout`, as each flush attempt is, so an upload that stalls fails and the next checkpoint tries again, instead of blocking every later checkpoint. Uploads also end when the service stops, since they use the checkpoint's context.
  - The key is `<staging-prefix><table>/<unix-seconds>-chunk-builder-<partition>-<run>.tsdb.gz`: the ingester's `MultitenantTSDBIdentifier` with the head's start, below the table, as ingesters upload below the index path prefix. The run ID in the node name keeps the files of two processes apart, so neither a second owner of the partition nor a clock that stepped back across a restart overwrites a file that a checkpoint lists. Table names are unique across periods, so one prefix serves them all. Within a run, every head starts at least a second after the one before, so its names never repeat.
  - The upload body is a `bytes.Reader`, which can seek, as for chunks, since the S3 client does not retry a body that cannot.
- **Checkpoints** (`checkpoint.go`, `checkpointstore.go`, `snapshot.go`). A checkpoint is the commit point: every record before its `next_offset` is either in a chunk of its snapshot, or in a chunk that a staged file of this or an earlier checkpoint indexes. One goroutine runs every attempt, under the checkpointer's mutex.
  - **Triggers.** The loop checks every minute, or every interval if it is shorter, as the ingester's `defaultRotationCheckPeriod`. A checkpoint is due once a new interval started since the head's start, once the bytes consumed since the last checkpoint's cut pass the cap, and at every check after a failure. The cap also wakes the loop, through a channel of one, but not after a failure: then it waits for the next check, so a failing store does not get an attempt per batch. A checkpoint that would change nothing, with the same next offset, an empty head and no file left to list, is skipped, but the offset commit of step 6 still runs: it checks for a takeover, and commits again if the last commit failed.
  - **Cycle.** An attempt:
    1. writes a checkpoint whose outcome is still unknown, then stages a head whose staging failed; if either fails, it stops there;
    2. cuts: under the position's lock and `cutMtx`, it takes a `chunkenc.MemChunk.CheckpointView` of every chunk, stream by stream under its lock, with each stream's last entry and highest timestamp, and the labels by fingerprint of each tenant, then swaps the head. A view copies the head block and the symbols but shares the cut blocks, which never change. So the pause copies at most about a block per chunk, and the views stay valid while the chunk-builder goes on, the chunk's later appends, close and encode included. `checkpoint_pause_seconds` measures the pause;
    3. stages the swapped head, adding its files to those that the next checkpoint lists;
    4. writes the snapshot from the views (see Snapshots);
    5. creates `checkpoints/<seq>.json` if absent, with `seq` one more than the last checkpoint, listing every file staged since it;
    6. records it, deletes the snapshots that no later checkpoint can use, checks for a takeover (see Outcomes), and commits `next_offset - 1` to the consumer group, unless it is negative or already committed. A failed commit, or a failed check that skips a commit, is logged and counted in `offset_commit_failures_total`; the next checkpoint commits again.
  - **Outcomes.** Each attempt has its own attempt ID, a ULID, in its checkpoint and in the directory of its snapshot. A checkpoint is written with `objstore.WithIfNotExists`, and the body is a `bytes.Reader`, since S3 sends the condition only with a single PUT. A conflict, which `IsConditionNotMetErr` or `bucket.IsConditionalWriteConflict` reports, is read back:
    - our attempt ID: the write landed and its response was lost, since the SDKs retry PUTs;
    - another one: another chunk-builder wrote it, so this one is fenced. It fails the service, and never writes or commits again. The restart restores the latest checkpoint.

    Each offset commit first checks that the checkpoint after the last one does not exist, and fences the chunk-builder if it does. Only another chunk-builder writes it, since a pending checkpoint is resolved first. So a chunk-builder that resolves a lost response after another one claimed the next sequence number does not move the consumer group's offset, and an idle one, which writes no checkpoint, is fenced at its next due check.

    A failed read-back, as after S3's 409 for a write in progress, or another error, leaves the checkpoint pending: the next attempt writes the same checkpoint again until the outcome is known, and cuts nothing before.
  - **Layout.** Under `<checkpoint-prefix><topic>/<partition>/` of the checkpoint store:
    - `checkpoints/<seq, 20 digits>.json`, immutable. JSON with `version: 1`, so operators can read it as a TSDB block's `meta.json`, and fields can be added, since readers ignore unknown ones: `topic`, `partition`, `seq`, `run`, `attempt`, `next_offset`, `snapshot` (codec, parts with key, size and sha256, and the series, stream and chunk counts), `staged` (key and table of each file) and `created`. `latest` lists the directory and reads the highest sequence number.
    - `snapshots/<seq>-<attempt>/<n>`, the parts of each snapshot.
    - `probe`, which `starting` writes create-only, and which must then exist, so a store that silently ignores the condition fails the start.
  - **Snapshots** (`snapshot.go`, `checkpointpb/checkpoint.proto`). A snapshot is a snappy stream of length-prefixed gogo protobuf `Record`s:
    1. a `Header` with the version, topic, partition and next offset;
    2. a `Series` for each entry of the labels by fingerprint;
    3. a `Stream` for each stream, empty ones included, since their last entry decides whether the next entry is a duplicate. It holds its last entry, highest timestamp and number of chunks. A `Chunk` record for each of its chunks follows it, finalized first, each as `SerializeForCheckpointTo` writes it, the ingester's WAL checkpoint form, with its bounds, newest record time, counts, and `closed` and `reason`. A chunk has a record of its own, so no record grows with a stream's backlog, as when its uploads keep failing, and a restore accepts records of up to 4GiB;
    4. a `Trailer` with the counts.

    The stream goes to parts of 64MiB, each uploaded with a known size, with its size and sha256 in the checkpoint.
  - **Restore.** `MemchunkFromCheckpoint` restores a chunk that deep-equals the original, so it keeps growing byte-identically under the same keys (invariant 5). `TestSnapshot_RestoresTheBuilder` checks it for open, finalized and encoded chunks, with structured metadata.
    - A restore streams the parts, checking each one's size and checksum, then the header, the trailer and its counts, each stream's number of chunk records and shape, and each chunk's format.
    - It rebuilds the mapper from the labels by fingerprint. A fingerprint maps its stream if it differs from the raw one, or if the raw one is in the mapper's reserved range (up to `1<<20`). Mapped fingerprints are handed out in increasing order, so the mapped streams are mapped again in that order, and each result must equal the stored fingerprint. `pkg/ingester` is untouched.
    - Restored chunks get the restore time as their last update, so downtime does not count as idleness. The finalized ones are queued at once.
    - It never falls back to an older checkpoint: the latest one's listed files would then index records that it re-reads.
  - **Snapshot GC.** After its own claim or checkpoint at seq M, the chunk-builder deletes every snapshot part whose seq is at most M, except those of M. A writer that took over writes higher sequence numbers, so its snapshots in progress are never deleted. The chunk-builder never deletes a checkpoint.
- **Metrics.** All are `loki_chunk_builder_*`. The reader service and the Kafka clients register the metrics of partition ingesters, which the chunk-builder prefixes too, so an ingester in the same process can register them: `loki_chunk_builder_loki_kafka_client_*`. The chunk-builder's own are:
  - consumption: `records_total`, `received_bytes_total`, `decode_failures_total`, `last_offset`, `consumption_lag_seconds`, `offset_lag`, `offset_lag_fetch_failures_total`;
  - chunks: `chunks_finalized_total{reason}`, `open_chunks`, `open_bytes`, `open_entries`, `late_entries_total`, `discarded_entries_total{reason}`, `structured_metadata_dropped_entries_total`, `append_failures_total`;
  - flushes: `unflushed_chunks`, `unflushed_bytes`, `flush_queue_length`, `chunk_size_bytes`, `chunk_utilization`, `chunk_entries`, `chunk_decode_failures_total`, `chunks_uploaded_total`, `uploaded_bytes_total`, `flush_failures_total`, `flush_retries_total`, `flush_ops_dropped_total`;
  - ring: `not_owned_streams`, `streams_ownership_check_duration_seconds`, `shutdown_marker`, as `loki_ingester_not_owned_streams`, `_streams_ownership_check_duration_ms` and `_shutdown_marker`;
  - TSDB index: `tsdb_head_chunks`, `tsdb_pending_chunks` (of a rotated head whose files are not all staged), `tsdb_head_rotations_total`, `tsdb_staged_files_total`, `tsdb_staged_bytes_total`, `tsdb_staging_failures_total`, `tsdb_last_staged_timestamp_seconds` (as the ingester's `loki_tsdb_build_last_success_timestamp_seconds`);
  - checkpoints: `checkpoints_total` (the claim of each start included), `checkpoint_failures_total`, `checkpoint_duration_seconds`, `checkpoint_pause_seconds`, `checkpoint_snapshot_bytes`, `checkpoint_snapshot_chunks`, `last_checkpoint_next_offset`, `last_checkpoint_timestamp_seconds` (alert when it stops advancing), `checkpoint_restore_duration_seconds` and `offset_commit_failures_total`.

  The ring's lifecycler and watcher register dskit's metrics with `name="chunk-builder-partitions"`, so they never collide with the ingesters' ring: `loki_partition_ring_partitions`, `loki_partition_ring_lifecycler_reconciles_total` and the KV client's, with `kv_name="chunk-builder-partitions-lifecycler"` or `-watcher`.

  `consumption_lag_seconds` is the lag of the last consumed batch, so it cannot show a stall; `offset_lag` does. The reader's fetch errors are `loki_chunk_builder_loki_kafka_client_partition_reader_fetch_errors_total`.

## Lifecycle

- `starting`, in the partition ingester's order:
  1. checks the partition;
  2. prepares the shutdown if the shutdown marker exists, as ingesters do;
  3. restores (`Service.restore`):
     1. probes the checkpoint store;
     2. reads the latest checkpoint, the consumer group's offset and the partition's bounds;
     3. claims the checkpoints: it writes seq+1, a copy of the latest checkpoint with the new run and nothing staged, or the first checkpoint of a new lineage at the partition's start, with an empty snapshot. Once the claim exists, an older owner can never checkpoint again, and nothing deletes the snapshot it restores. A conflict fails the start;
     4. checks the bounds and reconciles the consumer group (see invariant 11);
     5. restores the builder from the snapshot, and sets the next offset;
  4. starts the offset lag polls and creates the reader;
  5. starts the TSDB head and the checkpoints, then the flush workers, which queue the restored finalized chunks, and the sweep, before the reader, as in ingesters, so the catch-up uploads and checkpoints too;
  6. starts the reader, which catches up first;
  7. starts the owned streams checks;
  8. starts the partition ring lifecycler, which registers the owner, and creates the partition in the PENDING state if it is missing and the shutdown is not prepared. With the shutdown prepared and the partition missing, it waits for the partition, as for ingesters.

  If a step fails, it undoes the steps before it.
- `running` waits for the context, for the reader or the lifecycler to fail, as the ingester watches both, or for a fatal error: a gap in the consumed offsets, or a checkpoint that another chunk-builder wrote. The reader logs fetch errors and keeps polling, the owned streams checks log theirs, the builder and flushers skip or retry what fails, as in ingesters, and the checkpointer retries at the next check. Panics are not recovered, as in ingesters.
- `stopping` stops the reader first, so nothing pushes or enqueues, then the owned streams checks and the lifecycler, which keeps the owner unless the shutdown is prepared, as the partition ingester's. Then it closes the watcher (draining an unread failure, since `FailureWatcher.Close` waits for its listener), and stops the sweep and the checkpoint loop, so the last checkpoints never run alongside an attempt of the loop.
  - Without prepare-shutdown, it stops the flush workers, since a closed queue panics on enqueue, which ends the uploads in progress: their chunks stay unflushed in their streams. Then it makes one last checkpoint attempt, which snapshots the open and unflushed chunks instead of flushing them, and stages the head. If it fails, as when the grace period ends first, the next start restores the previous checkpoint. Then it drops what is in memory (invariant 7).
  - With prepare-shutdown, it flushes everything, as the ingester's flush on shutdown: it finalizes every open chunk as `forced`, queues every stream with finalized chunks as an immediate flush, closes the queues with `Close` so the workers empty them, and waits for the workers. Then it checkpoints, trying again every second until a checkpoint commits, each staged file within the flush op timeout, as the ingester builds and ships its head on stop: the chunk-builder is not expected to run again, so no later checkpoint would list the files of the chunks it flushed. A fenced checkpointer stops trying. Then, unless the reader, the lifecycler or the checkpoint failed, it removes the shutdown marker and returns `modules.ErrStopProcess`, which stops Loki and which the module manager logs as a stop, as the ingester does.
  - If the lifecycler failed, with or without prepare-shutdown, the stop fails with its failure rather than look clean, since the owner may still be in the ring, and the marker stays for the next start. So does a prepared stop whose last checkpoint failed.
  - The lifecycler logs a failure to remove the owner but stops cleanly. So a prepared stop reads the ring itself, and fails the same way if the owner is still there or the read fails.

  Then it stops the offset lag polls, closes their Kafka client, stops the chunk and index clients and closes the checkpoint bucket.
- **Prepare-shutdown** (`shutdown.go`, `/chunk-builder/prepare_shutdown`), as the ingester's `PrepareShutdown`: POST writes the shutdown marker, `chunk-builder-shutdown-requested.txt`, under `-chunk-builder.shutdown-marker-path`, so the preparation survives a restart, and prepares the shutdown: the flush on shutdown and the stop of Loki above, `SetRemoveOwnerOnShutdown(true)` and `SetCreatePartitionOnStartup(false)` on the lifecycler, and `shutdown_marker` 1. DELETE removes the marker and undoes all of it; unlike the ingester's, it also restores the lifecycler's settings. GET answers `set` or `unset`. Without a marker path, every method answers 500. The marker's name differs from the ingester's `shutdown-requested.txt`, since both default to `common.path_prefix`, so preparing one never prepares the other when they run in one process.
- **Prepare partition downscale** (`/chunk-builder/prepare_partition_downscale`), with the ingester's implementation, `partitionring.HandlePrepareDownscale`: 503 unless running; POST switches the partition to INACTIVE and answers its timestamp, or 409 while it is PENDING; DELETE switches an INACTIVE partition back to ACTIVE; GET answers the timestamp of an INACTIVE partition, or 0.
- **Downscale.** As for partition ingesters:
  1. POST `prepare_partition_downscale`. The partition becomes INACTIVE, so the replay writer stops writing to it, and every stream becomes not owned at the next owned streams check, so the next sweep finalizes the open chunks.
  2. Wait until `offset_lag` is 0 while `offset_lag_fetch_failures_total` does not grow, so the chunk-builder has consumed what the partition holds.
  3. POST `prepare_shutdown`, then stop it. The stop flushes what is left, checkpoints until a checkpoint lists its last files, and removes the owner. The partition is deleted after `delete_inactive_partition_after`.

  The records that are still unconsumed when the chunk-builder stops are never built.

## Invariants

These must never be broken. Breaking one loses data, builds it twice, or makes chunks depend on more than the data.

### 1. Nothing commits until the records' chunks and index are durable

A checkpoint is the commit point. It is written only once its snapshot and every file it lists are in object storage, and the Kafka offset is committed only after it. Committing earlier would mark records as consumed while no indexed chunk or snapshot holds them, so a restart would skip them for good. The reader's committer never commits on its own, and `TestService_ConsumesAndDecodesRecords` checks that the consumer group has no offset before a checkpoint.

### 2. Exactly one chunk-builder per partition

The instance ID picks a partition's owner, as for partition ingesters, not a consumer-group rebalance, since moving a partition would split its streams' chunks. Two owners would build the same chunks twice and race on the checkpoint. So the partition must exist, an instance ID whose ordinal suffix is not its partition fails the start, and the ring never assigns partitions: it only publishes their owners and which partitions are active, so the replicas follow the partitions that receive data, not the topic's partition count.

The ring does not enforce one owner, but the checkpoints fence a second one. Each checkpoint is created only if its sequence number is free, so one lineage advances. A start claims the next sequence number, so the older owner fails at its next checkpoint, idle or not, before it lists anything, and before it commits an offset, since each commit checks for a claim first. Its staged files and snapshot carry its own run and attempt IDs, so they never overwrite the winner's. `TestCheckpointer_OnlyOneLineageAdvances` checks it.

### 3. No limits, no WAL, no reads

The write path enforced the limits when it accepted the data, so a limit here would drop accepted data. Kafka is the log, so a restart replays instead of reading a WAL. Queriers read what the chunk-builder uploads. Each of these would tie it to the ingester's operational model, which it exists to avoid.

### 4. Exactly one open chunk per stream

Every entry of a stream goes into the stream's one open chunk. A finalized chunk waits for its flush in the stream, and is never appended to again. A second open chunk would hold overlapping entries of the same series that compete for the same time range, and chunks would get smaller. `TestBuilder_HasOneOpenChunkPerStream` checks it after every record.

### 5. Cuts depend only on the data; only the sweep reads the clock and the ring

The full, max_age and schema_period rules use chunk size, the data time of the entries and the schema period, and every stream's records keep their offset order with any number of workers, as long as their labels are spelled one way. So the same records build byte-identical chunks under identical keys as long as no chunk goes idle between them: `TestBuilder_IsDeterministic` checks it for the same entries split into other records, and `TestConsumer_BuildsTheSameChunksWithAnyNumberOfWorkers` for 1 and 8 workers. Idleness uses the wall clock and ownership the partition ring, as in ingesters, so a restart that consumes the same records again can cut a chunk elsewhere and upload it under another key. So can a prepared stop, which finalizes the open chunks where it stops. Queriers dedupe identical entries, as they do across ingester replicas.

### 6. Late entries are kept, never dropped

The chunk-builder enforces no limits, so an entry beyond the out-of-order bound is appended and counted, not rejected. It can cost a small chunk, never the entry.

### 7. Stopping snapshots the open and unflushed chunks instead of flushing them, unless the shutdown is prepared

Flushing on stop would cut chunks where the stop happened, which a run to the end never does, so their keys would depend on the stop. A stop checkpoints instead: the snapshot holds the chunks as they are, the restart restores them, and they keep growing as if nothing stopped. That checkpoint stages the TSDB head too; staged files already split at checkpoints, and the compactor merges them. If it fails, the start restores the previous checkpoint and consumes the records after it again.

After prepare-shutdown, the chunk-builder is not expected to run again, so a stop flushes them as the ingester's does, although their keys depend on where it stopped, then checkpoints until a checkpoint lists the files of their head, as the ingester builds and ships its head on stop.

### 8. No Store dependency

The chunk-builder uses chunk clients and object clients only. The `Store` module brings a TSDB head with a WAL, index downloads and the index write of `PutOne`, none of which the chunk-builder wants. Its index is its own: a TSDB head without a WAL, rotated into staged files.

### 9. Index files are staged, reference only uploaded chunks, and only the listed ones may be published

A chunk enters the head only once its upload succeeded, so a staged file never points at a missing chunk. Staged files go only to the staging prefix, never to the live tables, and `New` checks that the prefix does not overlap the index path prefix of any period. Queriers must not see replayed data before the chunk-builders-compactor (06) publishes it, after it applies the processed deletes and bumps the cache generations.

The compactor may publish only the files that a checkpoint lists. A file staged by an attempt that never committed indexes chunks whose records a restart builds again, from the snapshot or by re-reading them, into files that a later checkpoint lists. Publishing it would index them twice.

### 10. Every chunk is in the head or in the snapshot of a cut, never both or neither

The cut of a checkpoint pauses the consumers, with the position's lock, and the flush steps that change what it sees, with `cutMtx`. A flushed chunk is indexed and dropped from its stream in one step under `cutMtx`, so at the cut every chunk is either in the head that the cut swaps out, or still in a stream, where the snapshot holds it, and the snapshot holds exactly the records before the next offset. An upload in progress finishes after the cut, so its chunk is in the snapshot and in the next head. If the checkpoint of that cut is the one restored, the restore flushes it again under the same key. So every offset is indexed exactly once by the files of the committed lineage. `TestCheckpointer_IndexesEveryOffsetOnceWhereverItCrashes` stops a chunk-builder at every step of the cycle, mid-staging and mid-snapshot included, restarts another one from what the stop left, and checks it.

### 11. The checkpoint is the source of truth; the consumer group's offset follows it

A start trusts only the latest checkpoint:
- **The consumer group's offset differs from the checkpoint's.** It fell behind after a crash between the checkpoint and the commit, or moved ahead outside the chunk-builder. The start commits the checkpoint's offset, so the reader resumes right after it.
- **A committed offset but no checkpoint.** The checkpoints were lost or moved, for example to another prefix or store, so the start fails: resuming would lose the open chunks that the last checkpoint held.
- **A checkpoint's next offset below the partition's start.** Retention deleted records that were never consumed, so the start fails instead of skipping them.
- **A checkpoint's next offset beyond the partition's end.** The topic was recreated, so the start fails too.

The consumers also drop the records before the next offset, which covers a commit that lands late.

### 12. Checkpoints are never deleted without a floor

A checkpoint's sequence number is fenced only while the checkpoint exists. If one were deleted, an older owner could create it again and commit a fork. The chunk-builder never deletes checkpoints, and the compactor (06) must keep the latest one, and fence the ones it deletes, for example with a floor that writers check.

## Design rules for upcoming code

- **Follow the partition ingester** for consumption, flushing and errors, unless an invariant says otherwise, and keep the ingester's flag defaults.
- **Cuts at append time depend only on the data** (invariant 5). Only the sweep reads the clock and the ring.
- **The writer routes as the ownership checks do.** The replay writer (PR 07) must pick a stream's partition with `ActivePartitionForKey(TokenFor(tenant, labels.String()))` over all the active partitions of the chunk-builders' ring, with no shuffle sharding. Otherwise the checks flag streams that still arrive, and the sweep cuts their chunks at every flush check.
- **Chunks stay open across checkpoints.** A checkpoint snapshots the open and unflushed chunks instead of cutting them, so the checkpoint interval does not cap chunk size.
- **Each checkpoint rotates the TSDB head into one multi-tenant file per daily table.** The files use the ingester's naming, `<unix-seconds>-<node>.tsdb.gz`, with the partition and the run in the node name, and go to a staging prefix. A separate compactor later splits them per tenant and publishes them.
- **The compactor (06) publishes only what checkpoints list** (invariant 9). It walks the checkpoints of each partition in sequence order, publishes the files that they list, and keeps checkpoints as invariant 12 says. Files, chunks and snapshots that no checkpoint references are orphans of attempts that never committed. It deletes them after a grace period, and deletes a chunk only if no listed file references its key, since a re-read can build the same chunk again.
- **Checkpoint fields are additive.** New fields of the checkpoint JSON and of the snapshot protobuf must be optional for readers, so older readers keep working. A breaking change raises `checkpointVersion`, which readers check. The per-stream visibility offsets of a future live-topic mode would be such fields.

### Why not offset-range jobs

Loki once had a block-builder that built chunks from jobs, each covering a range of offsets. It was added in #14621 and removed in #19234. Each job ended by cutting a partial chunk for every stream it touched, so a stream got at least one chunk per job, and chunks got smaller as jobs did. The chunk-builder owns its partition continuously and keeps one open chunk per stream instead. Its stream code is a slimmed-down version of the block-builder's (`pkg/blockbuilder` before #19234).

## Known gaps

- Nothing publishes the staged files until the chunk-builders-compactor lands (06), so queries cannot see the chunks yet. Until then, checkpoints accumulate, one per interval and partition, and so do the orphans of attempts that never committed: staged files, chunks and snapshots of a crash in the middle of a checkpoint.
- A staging failure that persists blocks the checkpoints, as in ingesters, so the head keeps growing, and so does what a crash re-reads. Alert on `last_checkpoint_timestamp_seconds` and `tsdb_last_staged_timestamp_seconds`.
- The head's memory follows the chunks uploaded per checkpoint, with the labels of each series once per table. Nothing caps it.
- The cut copies every head block and the symbols of every chunk while it pauses the consumers and the flush steps, so the pause and its memory follow the open data: up to about one block size per chunk. The snapshot is written after the pause, but its views keep the blocks of chunks that are flushed meanwhile in memory until it is written.
- Every snapshot holds all the open and unflushed chunks, so with a short interval or a low cap, a partition with much open data writes much more than it consumes. Keep the cap several times `checkpoint_snapshot_bytes`.
- Checkpoints align to the wall clock, as the ingester's head rotations, so every partition pauses and writes its snapshot at the same time.
- Which of two colliding streams the mapper sees first can depend on the workers' scheduling.
- `labelsByFP` keeps the labels of every stream the chunk-builder has seen, removed ones included, for as long as it runs, and every snapshot holds them. So its memory and the snapshot follow the number of streams in the partition over time, not only the active ones, and grow with stream churn.
- The checkpoint store must support conditional writes: GCS, S3 (and S3-compatible stores that honor `If-None-Match`, which the probe checks), Azure or the filesystem. Swift, Alibaba OSS, BOS and COS cannot hold checkpoints, and the store needs its config in `storage_config.object_store` even with `use_thanos_objstore: false`.
- Two owners of a partition fence each other rather than coexist: each start claims the checkpoints, so the other fails at its next checkpoint and restarts, which can repeat until one of them goes.
- The check for a takeover and the offset commit are not atomic, since Kafka cannot commit on a condition of the object store. So an owner that stalls between them while another one claims the partition and checkpoints can move the consumer group's offset back, until the new owner's next commit. The offset only serves the lag and tools, since a start trusts the checkpoint.
- A gap in the consumed offsets fails the service, and the restart re-reads from the checkpoint. So a topic whose offsets legitimately skip, as with compaction or transactions, makes the chunk-builder restart forever.
- A stop's last checkpoint must finish within the termination grace period, which the snapshot's size decides; otherwise the start restores the previous one and re-reads up to one interval or cap.
- Unflushed chunks have no memory cap or backpressure, as in ingesters: if uploads keep failing, they pile up. Alert on `unflushed_bytes`.
- Each entry beyond the out-of-order bound costs up to two finalizes, so input with many of them gets much smaller chunks.
- Determinism is tested with gzip only; zstd's is not verified.
- With `-kafka.max-consumer-lag-at-startup`, `starting` lasts until the reader caught up from the latest checkpoint.
- With auto-creation, each Kafka client sets the cluster-wide default partition count, as for partition ingesters.
- The reader reads the committed offset once at start, with no retry, as for partition ingesters. So a start on a broker whose group coordinator is not ready yet fails with `COORDINATOR_NOT_AVAILABLE` and relies on the orchestrator to restart it.
- A not owned stream that keeps receiving records, because the chunk-builder lags behind a change of the ring, is finalized at every sweep, so its chunks stay small for as long as the lag lasts.
- The owned streams checks fail open, as in ingesters: with no active partition, no stream is flushed as `not_owned`, so a downscale to zero relies on the flush of the prepared stop.
- A downscale must wait until `offset_lag` is 0 before the stop; nothing waits for it, and the rollout-operator waits only for a fixed delay. The records left in the partition are never built.
- As for ingesters, an instance ID that contains `local` or ends in `.lan` and has no ordinal suffix, such as a laptop's hostname, consumes partition 0. So several chunk-builders on such a host without instance IDs consume partition 0 together.
- The ring does not enforce one owner per partition, only the checkpoints do (invariant 2), and an owner whose instance ID changed stays in the ring, as with ingesters.
- The shutdown marker survives a restart only on a persistent path.
- A prepared stop with a failing store retries its flushes and the staging of its head until it is killed, as with ingesters.

## Stack status

The chunk-builders land as a stack of PRs. Every PR in the stack updates this file in the same change, so it always describes the code. Each new package in the stack, such as the chunk-builders-compactor, gets its own `AGENTS.md` and `CLAUDE.md` symlink the same way.

| PR | Status | Adds |
|----|--------|------|
| 01 scaffolding | merged | The `chunk-builder` target. It consumes and decodes one partition and commits no offsets. |
| 02 chunks | merged | Consumption, workers, flushing and errors as in partition ingesters. One open chunk per stream, finalized when full, at the max chunk age, at a schema period boundary or when the sweep finds it idle. Flush queues upload finalized chunks with a chunk client per schema period. |
| 03 partition ring | merged | Each chunk-builder registers its partition, which its instance ID names as for partition ingesters, in a partition ring of its own, so the replicas follow the active partitions. Streams that the ring routes to another partition are flushed as `not_owned`. Adds the downscale and prepare-shutdown endpoints, and the flush on a prepared shutdown. |
| 04 TSDB head | in review | Adds the refs of uploaded chunks to an in-memory TSDB head, as ingesters do, without a WAL. Every 15m, as ingesters, the head rotates into one multi-tenant file per daily table, which goes to a staging prefix with the object client of the table's period. |
| 05 checkpoints | this code | Each checkpoint snapshots the open and unflushed chunks and the labels by fingerprint, rotates the TSDB head, and creates the checkpoint (offset, snapshot, staged files) only if its sequence number is free, as the commit point, then commits the Kafka offset. Checkpoints run every `checkpoint-interval`, which replaces the rotation period, or once `checkpoint-max-consumed-bytes` is consumed. A start claims the checkpoints, which fences an older owner, restores the latest one and resumes after it. A stop checkpoints instead of discarding. |
| 06 compactor | planned | Adds a chunk-builders-compactor target. It merges staged files per tenant and table, publishes per-tenant files into the live tables, applies processed deletes and bumps cache generations. |
| 07 replay writer | planned | The distributor writes replayed data to the replay topic, picking partitions from the chunk-builders' partition ring as for the ingest topic, but over all the active partitions, as the ownership checks expect. |
| follow-up: replay-done marker | optional | An in-band control record for a tenant and a stream selector. It finalizes the open chunks of the matching streams, so the last chunks of a replay flush without waiting for the idle period. |
