# pkg/chunkbuilder/

The chunk-builder is an experimental target for the backfill path. Replay workers push to a separate deployment of distributors, which write a backfill topic. Each chunk-builder consumes one partition of that topic, builds Loki chunks from its streams and uploads them to object storage, the way partition ingesters do, but with no WAL and no reads. It indexes the uploaded chunks in an in-memory TSDB head and ships the head's files into the live index tables, as ingesters do, so the compactor and queriers treat them as the ingesters' files. It commits through a positions topic: every minute, a record holds the low watermark W, the oldest record with an entry that is not durable yet, and each stream's durable position. Once the record is acknowledged, the consumer group's offset moves to W − 1. A start resumes at W and skips each stream's entries before its position, so it builds again only what is not durable. There is no WAL, no snapshot and nothing on local disk.

## Public API

- `Config` (`config.go`):
  - Kafka: `-chunk-builder.enabled` (default false), `-chunk-builder.topic` (required), `-chunk-builder.instance-id` (default the hostname; its ordinal suffix is the partition) and `-chunk-builder.consumer-group` (default `chunk-builder`, `DefaultConsumerGroup`). Everything else comes from the shared `kafka_config`, as for partition ingesters: the reader address and client ID, `-kafka.max-consumer-workers`, `-kafka.max-consumer-lag-at-startup` and topic auto-creation.
  - Chunks and flushes, each with the default of its ingester flag, except the idle period:

    | Flag | Ingester flag | Default |
    |---|---|---|
    | `-chunk-builder.chunk-block-size` | `-ingester.chunks-block-size` | 256KB |
    | `-chunk-builder.chunk-target-size` | `-ingester.chunk-target-size` | 1572864 |
    | `-chunk-builder.chunk-encoding` | `-ingester.chunk-encoding` | gzip |
    | `-chunk-builder.max-chunk-age` | `-ingester.max-chunk-age` | 2h |
    | `-chunk-builder.chunk-idle-period` | `-ingester.chunks-idle-period` | 20m, shorter than the ingester's 30m: replays send a stream's entries much faster than it logged them, so a stream that goes quiet has usually ended |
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

  - TSDB index:

    | Flag | Default | Notes |
    |---|---|---|
    | `-chunk-builder.tsdb-rotation-period` | 15m | The ingester's rotation period, which ingesters do not expose as a flag. At least 1s, since file names hold seconds. |
    | `-chunk-builder.positions-interval` | 1m | How often the walk computes each stream's durable position and the low watermark (see Durable positions), produces them and commits. Positive. |
    | `-chunk-builder.positions-topic` | the topic with `.positions` (`positionsTopic`) | Partition N holds the records of partition N. It must differ from the topic. |
    | `-chunk-builder.positions-max-bytes` | 15MB (`flagext.ByteSize`) | The largest record before compression, from 1KB to the produce batch max less 64KB. A larger record drops the positions nearest W. |
    | `-chunk-builder.positions-topic-create` | true | Creates the topic if it is missing, compacted, and grows it to the topic's partition count. |
    | `-chunk-builder.positions-topic-retention` | 6h | The retention of a topic created when the cluster refuses a compacted one. Positive. |
    | `-chunk-builder.start-from-end` | false | A start with neither a committed offset nor a usable record resumes at the end of the partition instead of its start, so the records that the partition already holds are never built. For a chunk-builder whose chunks nothing needs, such as one that shadows the ingesters. |

    `-chunk-builder.flush-op-timeout` also bounds the build and upload of each shipped file.

  `Validate` checks every field and parses the encoding. Loki calls it only when the chunk-builder is enabled, because the topic has no default.
- `New(kafkaCfg, cfg, schemaCfg, chunkClients, indexClients, partitionRing, reg, logger)` (`service.go`) validates the configs, takes the partition from the instance ID, and builds the builder, the flusher, the indexer, the consumer factory, the partition ring lifecycler with its KV client (or `cfg.PartitionRing.KVStore.Mock`) and the owned streams checks, which read `partitionRing`. It opens no Kafka client: `starting` opens one for the partition check, the offset lag and the commits, one that writes the positions records, and briefly one that reads the newest record, and the reader opens its own. `chunkClients` needs a chunk client and `indexClients` an object client for every schema period, keyed by the start of the period. The service stops the clients. It returns a `*Service`, which is a dskit service. Its `PrepareShutdownHandler` and `PreparePartitionDownscaleHandler` are the operator endpoints.
- `PartitionRingName` (`chunk-builder-partitions`) and `PartitionRingKey` (`chunk-builder-partitions-key`) (`ring.go`) name the chunk-builders' partition ring, for its watchers and for the distributors of the backfill topic, which pick partitions from it with `-distributor.kafka-partition-ring=chunk-builder`.
- Loki wiring is in `pkg/loki`. The `chunk-builder` target is a `UserInvisibleTargetableModule` that depends on `Server`, `MemberlistKV` and `chunk-builder-partition-ring`.
  - `chunk-builder-partition-ring` is a `UserInvisibleModule` (deps `MemberlistKV`, `Server`), as the ingesters' `partition-ring`, and the `distributor` module depends on it too. It is nil unless the chunk-builder is enabled or the distributor picks partitions from the ring (`-distributor.kafka-partition-ring=chunk-builder`); otherwise it watches the ring with a `ring.PartitionRingWatcher` and serves its page at `/chunk-builder/partition-ring`.
  - `initChunkBuilder` routes `/chunk-builder/prepare_shutdown` and `/chunk-builder/prepare_partition_downscale` (GET, POST, DELETE), as the ingester's routes, and defaults the shutdown marker path to `common.path_prefix`, warning if both are empty.
  - `initMemberlistKV` gives the ring's KV store the memberlist KV. When the common ring config is set, the config wrapper applies its `kvstore` to `chunk_builder.partition_ring` and its `instance_id` to `chunk_builder.instance_id`, as it does for the ingester partition ring and lifecycler ID. `common.instance_addr` counts as a common ring config, whose kvstore defaults to consul, so a config with it and memberlist sets the ring's kvstore explicitly, as for the ingester partition ring. An explicit setting always wins.
  - For every schema period, `initChunkBuilder` creates a chunk client with `storage.NewChunkClient`, and an object client with `storage.NewObjectClient`, the client that the period's TSDB index store uploads with. Unlike compactor workers, it does not skip periods whose index is not on object storage, since the chunk-builder builds chunks for any period its entries fall in. So a period whose clients cannot be created fails the start. It also fails when the target is selected without `-chunk-builder.enabled`. It loads `-schema-config-file` itself, since the `Store` module, which loads it for other targets, is not a dependency.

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
                                │                                                 │ rotate, every tsdb-rotation-period
                                │                                                 ▼
                                │                                        shipper: BuildInMemory, gzip, PutObject to
                                │                                        <index path_prefix><table>/<ts>-chunk-builder-<N>-<run>.tsdb.gz
partition ring ──► owned streams checks, every owned-streams-check-interval
(chunk-builder-partitions-key)  ▲
       ▲                        └── ring.PartitionRingWatcher (chunk-builder-partition-ring module)
       └── ring.PartitionInstanceLifecycler: owner = instance ID, partition = its ordinal suffix
```

It follows the partition ingester's design, without limits, WAL or reads.

- **Partition and Kafka clients.**
  - The partition is `partitionring.ExtractPartitionID(-chunk-builder.instance-id)`, as partition ingesters take theirs from their lifecycler ID: the `-N` ordinal suffix, so `chunk-builder-3` consumes partition 3. As for ingesters, an ID that contains `local` or ends in `.lan` consumes partition 0, and an ID without a suffix fails `New`. The instance ID defaults to the hostname.
  - Unlike for ingesters, an ID whose ordinal suffix is not its partition fails `New`. That is an ID with `local` and a suffix, such as `chunk-builder-local-3`: it maps to partition 0, and so would every other replica of its StatefulSet (invariant 2).
  - The reader gets the shared `kafka_config` with `chunk_builder.topic`, `chunk_builder.consumer_group` and no commit interval, so its committer commits nothing: the committer commits the low watermark (invariant 1). `New` validates that config itself, because Loki validates `kafka_config` only for ingesters.
  - With `-kafka.auto-create-topic-enabled`, as for partition ingesters, every Kafka client sets the cluster's default partition count and asks the brokers to create a missing topic.
- **Partition check.** Before the reader exists, `checkPartition` sends a metadata request that allows auto-creation when it is enabled, through the Kafka client that then polls the offset lag. It fails the start if the topic is missing with auto-creation off, or if the topic has no partition N. It retries for about a minute while a topic is being created. Without it, the reader of a missing topic or partition would wait forever. The reader is created only after the check, since the clients of a reader that never starts are never closed.
- **Reader.** `partition.ReaderService`, as for partition ingesters, unchanged. It resumes from the consumer group's committed offset plus one, or from the start of the partition, so the start first commits where it resumes (see Positions commit). Its client resets an offset out of range to the end of the partition, which would skip records, so a start never leaves one. With `-kafka.max-consumer-lag-at-startup`, it consumes in `starting` until the lag is under it. It logs fetch errors and keeps polling, and sends each fetch as one batch on an unbuffered channel.
- **Offset lag** (`offsets.go`). Every 10s, from the start of `starting` so it shows the catch-up too, the chunk-builder sets `offset_lag` to the end offset of its partition minus the next offset to consume. It fetches the offsets with `partition.KafkaOffsetManager`, as the partition reader does when it catches up, through one Kafka client that lives as long as the service. The consumers set the next offset after each batch; before the first one, it is the committed offset plus one, or the start of the partition. A failed poll is logged at a limited rate, counted in `offset_lag_fetch_failures_total` and leaves the gauge as it was, so a stale lag can be told from a lag of 0. The gauge is 0 until the first poll. Unlike `consumption_lag_seconds`, it grows while consumption stalls. The reader service itself only logs the offset lag while it catches up, so ingesters are unchanged.
- **Partition ring** (`ring.go`). Each chunk-builder registers as the owner of its partition in the chunk-builders' partition ring, under its own key, `chunk-builder-partitions-key`, so it never mixes with the ingesters' ring. It uses the partition ingester's `ring.PartitionInstanceLifecycler`, with the owner ID the instance ID and the ingester's defaults:
  - On start, the lifecycler creates the partition in the PENDING state if it is missing, and adds the owner. After `min_partition_owners_count` owners for `min_partition_owners_duration`, the partition becomes ACTIVE.
  - The lifecycler is the reader's partition state provider, so the reader's metrics and logs show the partition state, as for ingesters.
  - The ring publishes which partitions are active. It never assigns them: the instance ID does (invariant 2). The distributors of the backfill topic will write only to active partitions, as they do to the ingesters' ring.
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
  - a tenant's `consistencyMtx` guards its streams, and so the mapper, which reads them. It is read-locked to look a stream up and write-locked to create or remove one, as the ingester's `streamsMap`. `FpMapper.MapFP` runs only under the write lock;
  - a stream's `chunkMtx` guards its chunks. A push holds it for the whole record, as the ingester's `chunkMtx`;
  - a chunk's `encodeMtx` guards its encoded form, and its `MemChunk` while the flush worker encodes it outside `chunkMtx`, since encoding closes it. Anything else that reads a finalized chunk's `MemChunk` holds it too.

  A stream is locked while `consistencyMtx` is held, and removed only under both locks and only without chunks, so a push never races its removal. Nothing holds `chunkMtx` while it encodes or uploads.
- **Tenants and streams.** A tenant has its streams, keyed by fingerprint, and an `ingester.FpMapper` that resolves fingerprint collisions, as in ingesters.
  - The fingerprint is `HashWithoutLabels` of the stream labels, mapped by the mapper. Keying by fingerprint rather than by the record's label string means two spellings of the same labels never open two chunks.
  - The mapper reads only the streams in memory, as the ingester's `getLabelsFromFingerprint`, and nothing keeps the labels of a removed stream. Replays create a stream per `__backfill_shard__`, so memory follows the streams of the replays in progress, not every stream that a partition ever had. Without a collision, a removed stream gets the same fingerprint when it comes back, since that is the hash of its labels.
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
  - The sweep removes the streams whose chunks are all durable, and retires them (see Durable positions).
- **Upload** (`writer.go`). `periodWriter` picks the client of each chunk by `chunk.From`, with a binary search over the periods. A chunk's key depends only on its contents, so uploading it twice is safe. No Store: the chunk-builder only puts chunk objects and index files.
- **TSDB head** (`head.go`). The ingester's `HeadManager` and `tsdbManager.buildFromHead`, without the WAL, the postings and the reads, in the shape of the block-builder's `TsdbCreator`.
  - The flush worker indexes a chunk right after `PutChunks` succeeds and before it drops the chunk, as the ingester's store writes the index after the chunk. So the index never points at a missing chunk, and a retry never indexes a chunk twice, since a flushed chunk is not flushed again. The entry is `chunkMeta`, as the TSDB index store's `IndexChunk` builds it: checksum, bounds, `IngestedAt`, KB and entries. The labels are the stream's, without `__name__`.
  - The head holds one `tsdb.Builder` per daily table, so a rotation only builds and uploads. `append` adds `__loki_tenant__` to the labels and adds the chunk to every table it spans (`TableRanges.IndexTablesFor`), so a chunk across midnight is in two tables, as in ingesters. The series fingerprint is the stream's, without the tenant label. Each table's builder uses the TSDB format of its period (`PeriodConfig.TSDBFormat`: V3 for v13, V4 for v14), computed once in `newHead`, since `TSDBFormat` memoizes the schema version and is not safe for concurrent use. A chunk in no TSDB table, which only a non-TSDB period can cause, is logged at a limited rate and not indexed.
  - One mutex guards the head. An append holds it while it adds its chunk, and `rotate` while it swaps in an empty head. So every chunk lands in exactly one head, and appends wait only for the swap, never for the build or the upload. `TestIndexer_ShipsEveryChunkOnceWhileAppendsAndRotationsRun` checks it with `-race`.
  - Each head has a generation, from 1, which every rotation bumps. `append` returns the generation of the head that holds the ref, under the same lock, so the flush worker knows which head must ship before the chunk is durable.
- **Rotation and shipping** (`shipping.go`). The indexer follows the ingester's `HeadManager.rotateAndBuild` and index shipper:
  - The loop checks every minute, or every period if it is shorter, as the ingester's `defaultRotationCheckPeriod`. A rotation is due once a new period started since the head's start, on the wall clock (`now/period > start/period`), so with 15m the heads end at :00, :15, :30 and :45. Errors are logged and the next check tries again.
  - `rotate(ctx, now, force)` is serialized by its own mutex, so another goroutine, such as the prepared stop, can call it with `force`. It returns the object keys it shipped. It first ships the files of an earlier rotation whose shipping failed, and does not rotate while they fail. So at most one rotated head waits, and the head keeps growing meanwhile, as in ingesters.
  - A new head starts at the rotation's time, or a second after the previous start if it falls in the same second, as `HeadManager.Rotate` does.
  - The shipper builds each table's file in memory (`Builder.BuildInMemory`, as the block-builder did), so nothing touches the local disk. It gzips it, as the index shipper uploads files, and uploads it with the object client of the table's period, below the period's `path_prefix`, where the period's TSDB index shipper uploads, not the sharded prefix. Each table is dropped from the rotated head once it is shipped, so a retry uploads only the others. A head without chunks ships nothing, as in ingesters. The build and upload of each file is bounded by `-chunk-builder.flush-op-timeout`, as each flush attempt is, so an upload that stalls fails and is tried again instead of blocking every later rotation. Uploads also end when the service stops, since they use the loop's context.
  - The key is `<path_prefix><table>/<unix-seconds>-chunk-builder-<partition>-<run>.tsdb.gz`: the ingester's `MultitenantTSDBIdentifier` with the head's start, at the root of the table, as the ingester's index shipper names its multi-tenant files (`indexSet.buildFileName`). So the compactor merges the files with the ingesters' and the tenants' compacted files, and queriers and index gateways read them before compaction, which `chunk_builder_files_test.go` in `pkg/storage/stores/shipper/indexshipper/tsdb` checks. The run is a ULID that `New` draws, so the names of two processes never meet, and within a run every head starts at least a second after the one before. A name is never reused for other contents, which the live index needs: readers never download a name that they know again, and the compactor deletes the files that it compacted by name.
  - The upload body is a `bytes.Reader`, which can seek, as for chunks, since the S3 client does not retry a body that cannot.
  - Once every file of a rotated head is uploaded, the indexer's `shipped` becomes the head's generation. At most one rotated head waits, so heads ship in the order of their generations, and `shipped` only grows. `TestIndexer_MarksAHeadShippedOnceAllItsFilesShipped` checks that a head with a file that failed does not count as shipped.
- **Durable positions** (`positions.go`). A chunk is durable once it is uploaded and the TSDB head that holds its ref shipped. The positions say where a restart must start to build again every entry that is not durable, so the commit can follow them (see Positions commit):
  - A `position` is `(offset, index)`: the offset of an entry's record and its index among the entries of the record's stream. Distributors write one stream per record, and the full rule cuts chunks within a record, so an offset alone cannot tell where a chunk starts. The index counts every entry of the record, discarded ones included, so it is the same whenever the record is read again. Timestamps never serve, since a late entry goes into the newest chunk of its stream.
  - A chunk records `start`, the position of its first entry, and `startRecord`, the Kafka timestamp of its record. A stream records `next`, the position after the last entry it saw.
  - The flush worker gets the generation of the head from `append`, and `flushed` drops the chunk and keeps a `pendingRef` with its start, its record time, the generation and its ref (`index.ChunkMeta`), so the chunk still holds back the low watermark while its data leaves memory, and a restore can index it again if its head never shipped.
  - Durability is a prefix of a stream: one worker flushes a stream, oldest chunk first, stopping at the first failure, and the heads ship in order. So a stream's durable position is the start of its oldest pending ref whose head has not shipped, else of its oldest chunk, else `next`. `durable` drops the pending refs whose head shipped.
  - The sweep removes a stream only once it is all durable, so a stream stays up to a rotation period after its last flush. A removed stream leaves a retired position, `next`, by its key, until the low watermark passes it, so a restart skips its records too. A stream that comes back drops its retired position.
  - The key of a stream is `xxhash64` of its tenant, `0xff` and the hash of its labels before the mapper, so it is the same in every process. Two streams with one key keep the lower position (`addPosition`), which only builds more again.
  - Every `positions-interval`, the walk (`builder.watermark`) reads N, the next offset to consume, and the shipped generation, then visits each stream under its own lock, with no global pause, then the retired streams. The low watermark W is the lowest durable position offset of the streams that are not all durable, or N. A restart at W that skips each stream's entries before its position, when that position is after the start of the record at W, builds again every entry that is not durable. Durable positions only move forward, so what the walk reads stays true until it ends, and a stream that it misses has no position, so a restart builds it again from W: duplicates, never data. The walk prunes the retired positions that W passed.
  - `TestWatermark_EveryEntryBeforeItIsShipped` pushes records while chunks fill, go idle, upload and ship, and walks concurrently. At every walk, it checks that every entry that a restart would skip is in a chunk that a shipped file references. Making `durable` ignore the pending refs makes it fail.
  - The walk carries the positions that the start resumed with, its skips, for the streams that this run has not seen, live or retired, until W passes them, so a second restart skips their entries too. A stream that this run saw has its own position, which is never lower, since it started at its position: keeping the start's lower one would build the stream again from W once W passes it, and index its durable entries twice.
- **Positions commit** (`commit.go`, `positions_record.go`). The committer turns each walk into the commit point:
  - **The record.** A `positionsRecord` holds the topic, the topic ID, the partition and the run, W, N, the time of the record at W, its own time, and the positions after the start of the record at W, by stream key. It is a magic, a version, the header, the positions sorted by offset, with their offsets as deltas from W and their keys as 8 bytes, and a CRC32, compressed with snappy, about 12 bytes per position. Past `positions-max-bytes`, it drops the positions nearest W, whose streams a restart builds again from W, which costs duplicates. The record has no protobuf, so it needs no generated code; a format change raises the version, and a start ignores a record of another version.
  - **The topic.** Partition N of the positions topic holds the records of partition N, keyed by N, and one chunk-builder writes it, so the newest record is the last one, compacted or not. `ensure` creates the topic, compacted, with `segment.ms` of an hour and `max.message.bytes` above the max record, or with the retention if the cluster refuses compaction, and grows it to the topic's partitions. `latest` reads the record at the end offset minus one, if the partition holds any. The positions client never lets the brokers auto-create the topic, even with `-kafka.auto-create-topic-enabled`, since an auto-created topic has the cluster's defaults: the metadata request of `ensure` would create it uncompacted, with a small max message size, before `ensure` could. A produce that finds the topic deleted, or deleted and created again, fails, and the client would keep the old topic's ID and fail every later one, so `put` purges the topic from the client and, with `positions-topic-create`, ensures it again: the next interval produces and commits. Each produce, and an ensure it makes, takes at most 30s (`positionsPutTimeout`).
  - **The cycle.** Every positions interval, the committer walks, encodes the record, produces it with `acks=all`, and once it is acknowledged, commits W − 1 if it is higher than the last commit, so a commit never moves back. A failed produce commits nothing; a failed commit leaves the record, which a start uses anyway. Both are counted and retried at the next interval. Two owners of a partition need no fencing: a record only says what object storage holds, so it is true whoever wrote it, and a second owner costs duplicates.
  - **The start** (`resolveRestore`, `resolveStart`). It reads the committed offset, the bounds of the partition and the newest record. A record of another topic, topic ID or partition, of another version, corrupt, or with a W past the end of the partition is ignored and counted. The start is the higher of the committed offset plus one and the record's W, or the partition's start without either, or its end with `-chunk-builder.start-from-end`. A start below the partition's start counts the records that retention deleted before they were durable in `lost_offsets_total`, and moves up: failing would not bring them back. A committed offset past the end of the partition, as after the topic was recreated, fails the start, since the reader would skip every record. The start commits its offset minus one if it is higher than the commit, sets the next offset, and keeps the record's positions after the start as the builder's skips. A start without a usable record skips nothing, which costs duplicates, never data, since the commit is W − 1.
  - **The skip.** The consumers drop the records before the next offset, as when a commit lands late, and skip each stream's entries before its position in the skips, after they decode the record and before they create the stream. So a stream's first chunk starts where its oldest chunk that was not durable started, holds the same entries, and is cut at the same entries, so its key is the same, as long as its cuts depend only on the data. A position is `(offset, index)`, so a record is skipped in part when a chunk started within it.
  - **The stop.** Without prepare-shutdown, the stop ships the head once, within `stopShipTimeout` (1m), so its chunks are durable, then makes the last commit. With prepare-shutdown, everything is flushed and shipped first, so the last record's W is N.
  - `TestPositions_NoEntryIsLostWhereverTheChunkBuilderCrashes` runs random steps over 160 records: consume, sweep, flush with failed uploads, ship with failed files, commit with failed produces and commits, and crash, which keeps only the chunks, the files, the records and the commit. After every commit it checks that every entry before it is shipped, at every start that every entry it skips is, and at the end that every entry is. With cuts that depend only on the data, it checks that no entry is in two indexed chunks. Committing N − 1 instead of W − 1, or keeping the start's lower positions, makes it fail.
- **Checkpoints** (`checkpoint_file.go`). A checkpoint is an optional local file of the state that a restart cannot rebuild without consuming Kafka again: the open and unflushed chunks, and the uploaded chunks whose head has not shipped. It never commits anything; the positions topic stays the source of truth (see Positions commit).
  - **The file.** `checkpoint-<seq>`, written to `<name>.tmp`, synced and renamed, so a crash leaves only a temporary file, which the listing removes. It is a magic, a version, then records, each a length, the record and a CRC32: a header, then each stream followed by its chunks and its pending refs, then the retired positions and the carried skips, then a trailer that counts them. No protobuf, as for the positions record.
  - **The header** names the topic, its ID, the partition and the run, and holds C, the next offset to consume when the checkpoint started, and the settings that shape chunks: block size, target size, max chunk age, codec, and a hash of the schema periods.
  - **A stream** holds its tenant, labels, fingerprint after the mapper, `next`, durable position and last entry. A chunk holds the `MemChunk` checkpoint form of its data and head, its period and format, its bounds, newest record time, start and its record time, and whether it is finalized and why. A pending ref holds its start, its record time and its `index.ChunkMeta`.
  - **Reading** checks every CRC, that the header comes first, that each stream is followed by the chunks and pending refs it counts, that the trailer's counts match, and that nothing follows it. Any failure is `errCorruptCheckpoint`.
- **Metrics.** All are `loki_chunk_builder_*`. The reader service and the Kafka clients register the metrics of partition ingesters, which the chunk-builder prefixes too, so an ingester in the same process can register them: `loki_chunk_builder_loki_kafka_client_*`. The chunk-builder's own are:
  - consumption: `records_total`, `received_bytes_total`, `decode_failures_total`, `last_offset`, `consumption_lag_seconds`, `offset_lag`, `offset_lag_fetch_failures_total`;
  - chunks: `chunks_finalized_total{reason}`, `open_chunks`, `open_bytes`, `open_entries`, `late_entries_total`, `discarded_entries_total{reason}`, `structured_metadata_dropped_entries_total`, `append_failures_total`;
  - flushes: `unflushed_chunks`, `unflushed_bytes`, `flush_queue_length`, `chunk_size_bytes`, `chunk_utilization`, `chunk_entries`, `chunk_decode_failures_total`, `chunks_uploaded_total`, `uploaded_bytes_total`, `flush_failures_total`, `flush_retries_total`, `flush_ops_dropped_total`;
  - ring: `not_owned_streams`, `streams_ownership_check_duration_seconds`, `shutdown_marker`, as `loki_ingester_not_owned_streams`, `_streams_ownership_check_duration_ms` and `_shutdown_marker`;
  - low watermark: `low_watermark_offset`, `low_watermark_lag_offsets` (N − W), `low_watermark_lag_seconds` (the age of the record at W, or 0), `low_watermark_pinned_by{state=open|unflushed|unshipped}`, `position_streams` (streams with a position after W) and `retired_streams`;
  - positions commit: `positions_records_total`, `positions_record_failures_total`, `positions_record_bytes`, `positions_dropped_streams_total`, `committed_offset`, `offset_commit_failures_total`;
  - starts: `starts_total{path=record|committed|partition_start|partition_end}`, `positions_records_ignored_total{reason}`, `start_offset`, `start_replayed_offsets`, `replay_skipped_records_total`, `replay_skipped_entries_total` and `lost_offsets_total`;
  - TSDB index: `tsdb_head_chunks`, `tsdb_pending_chunks` (of a rotated head whose files are not all shipped), `tsdb_head_rotations_total`, `tsdb_shipped_files_total`, `tsdb_shipped_bytes_total`, `tsdb_ship_failures_total`, `tsdb_last_shipped_timestamp_seconds` (as the ingester's `loki_tsdb_build_last_success_timestamp_seconds`).

  The ring's lifecycler and watcher register dskit's metrics with `name="chunk-builder-partitions"`, so they never collide with the ingesters' ring: `loki_partition_ring_partitions`, `loki_partition_ring_lifecycler_reconciles_total` and the KV client's, with `kv_name="chunk-builder-partitions-lifecycler"` or `-watcher`.

  `consumption_lag_seconds` is the lag of the last consumed batch, so it cannot show a stall; `offset_lag` does. The reader's fetch errors are `loki_chunk_builder_loki_kafka_client_partition_reader_fetch_errors_total`.

## Lifecycle

- `starting`, in the partition ingester's order:
  1. checks the partition;
  2. prepares the shutdown if the shutdown marker exists, as ingesters do;
  3. restores the partition's positions (see Positions commit): ensures the positions topic, resolves the start, commits it, and sets the skips and the next offset;
  4. starts the offset lag polls and creates the reader;
  5. starts the TSDB head and its rotations, then the flush workers, the sweep and the walks, which commit, before the reader, as in ingesters, so the catch-up uploads too;
  6. starts the reader, which catches up first;
  7. starts the owned streams checks;
  8. starts the partition ring lifecycler, which registers the owner, and creates the partition in the PENDING state if it is missing and the shutdown is not prepared. With the shutdown prepared and the partition missing, it waits for the partition, as for ingesters.

  If a step fails, it undoes the steps before it.
- `running` waits for the context or for the reader or the lifecycler to fail, as the ingester watches both. The reader logs fetch errors and keeps polling, the owned streams checks log theirs, and the builder and flushers skip or retry what fails, as in ingesters, so only a failed reader or lifecycler fails the service. Panics are not recovered, as in ingesters.
- `stopping` stops the reader first, so nothing pushes or enqueues, then the owned streams checks and the lifecycler, which keeps the owner unless the shutdown is prepared, as the partition ingester's. Then it closes the watcher (draining an unread failure, since `FailureWatcher.Close` waits for its listener) and stops the sweep and the walks.
  - Without prepare-shutdown, it stops the flush workers, since a closed queue panics on enqueue, which ends the uploads in progress, then the rotations, and ships the head once, within a minute, so the chunks that uploaded are durable. Then it makes the last commit and discards the open and unflushed chunks (invariant 7).
  - With prepare-shutdown, it flushes everything, as the ingester's flush on shutdown: it finalizes every open chunk as `forced` and queues every stream with finalized chunks as an immediate flush. Like the ingester's sweep for it, it queues no other flush: a worker could take a normal flush before it became immediate, and drop it if the store fails. It closes the queues with `Close` so the workers empty them, and waits for the workers. Then it stops the rotations, and rotates the head and ships its files and those of an earlier rotation whose shipping failed, trying again every second until it succeeds, each attempt within the flush op timeout, as the ingester builds and ships its head on stop (`rotateUntilShipped`): the chunk-builder is not expected to run again, so nothing else would index the chunks it flushed. Then, unless the reader or the lifecycler failed, it removes the shutdown marker and returns `modules.ErrStopProcess`, which stops Loki and which the module manager logs as a stop, as the ingester does.
  - If the lifecycler failed, with or without prepare-shutdown, the stop fails with its failure rather than look clean, since the owner may still be in the ring, and the marker stays for the next start.
  - The lifecycler logs a failure to remove the owner but stops cleanly. So a prepared stop reads the ring itself, and fails the same way if the owner is still there or the read fails.

  Then it stops the offset lag polls, closes their Kafka client and stops the chunk and index clients.
- **Prepare-shutdown** (`shutdown.go`, `/chunk-builder/prepare_shutdown`), as the ingester's `PrepareShutdown`: POST writes the shutdown marker, `chunk-builder-shutdown-requested.txt`, under `-chunk-builder.shutdown-marker-path`, so the preparation survives a restart, and prepares the shutdown: the flush on shutdown and the stop of Loki above, `SetRemoveOwnerOnShutdown(true)` and `SetCreatePartitionOnStartup(false)` on the lifecycler, and `shutdown_marker` 1. DELETE removes the marker and undoes all of it; unlike the ingester's, it also restores the lifecycler's settings. GET answers `set` or `unset`. Without a marker path, every method answers 500. The marker's name differs from the ingester's `shutdown-requested.txt`, since both default to `common.path_prefix`, so preparing one never prepares the other when they run in one process.
- **Prepare partition downscale** (`/chunk-builder/prepare_partition_downscale`), with the ingester's implementation, `partitionring.HandlePrepareDownscale`: 503 unless running; POST switches the partition to INACTIVE and answers its timestamp, or 409 while it is PENDING; DELETE switches an INACTIVE partition back to ACTIVE; GET answers the timestamp of an INACTIVE partition, or 0.
- **Downscale.** As for partition ingesters:
  1. POST `prepare_partition_downscale`. The partition becomes INACTIVE, so the distributors stop writing to it, and every stream becomes not owned at the next owned streams check, so the next sweep finalizes the open chunks.
  2. Wait until `offset_lag` is 0 while `offset_lag_fetch_failures_total` does not grow, so the chunk-builder has consumed what the partition holds.
  3. POST `prepare_shutdown`, then stop it. The stop flushes what is left, and removes the owner. The partition is deleted after `delete_inactive_partition_after`.

  The records that are still unconsumed when the chunk-builder stops are never built.

## Invariants

These must never be broken. Breaking one loses data, builds it twice, or makes chunks depend on more than the data.

### 1. No offset commit until the records' chunks and index are durable

The committed offset is where the next start resumes. Committing an offset before the chunks and index of its records are in object storage marks those records as consumed while no indexed chunk holds them, so a restart skips them for good. The commit point is the low watermark W, which the walk computes (see Durable positions): the oldest record that holds an entry of a chunk that is not uploaded yet, or whose head is not shipped yet, over every stream. The committer commits W − 1 only once the positions record of W is acknowledged, and a start resumes no later than the newest record's W, skipping only positions that the record holds.

### 2. Exactly one chunk-builder per partition

The instance ID picks a partition's owner, as for partition ingesters, not a consumer-group rebalance, since moving a partition would split its streams' chunks. Two owners would build the same chunks twice. So the partition must exist, an instance ID whose ordinal suffix is not its partition fails the start, and the ring never assigns partitions: it only publishes their owners and which partitions are active, so the replicas follow the partitions that receive data, not the topic's partition count. Nothing enforces one owner: two chunk-builders whose instance IDs map to one partition both consume it, and both show as its owners on the ring page. Each one's records only say what object storage holds, so they stay true, and the second owner costs duplicates, never data.

### 3. No limits, no WAL, no reads

The write path enforced the limits when it accepted the data, so a limit here would drop accepted data. Kafka is the log, so a restart replays instead of reading a WAL. Queriers read what the chunk-builder uploads. Each of these would tie it to the ingester's operational model, which it exists to avoid.

### 4. Exactly one open chunk per stream

Every entry of a stream goes into the stream's one open chunk. A finalized chunk waits for its flush in the stream, and is never appended to again. A second open chunk would hold overlapping entries of the same series that compete for the same time range, and chunks would get smaller. `TestBuilder_HasOneOpenChunkPerStream` checks it after every record.

### 5. Cuts depend only on the data; only the sweep reads the clock and the ring

The full, max_age and schema_period rules use chunk size, the data time of the entries and the schema period, and every stream's records keep their offset order with any number of workers, as long as their labels are spelled one way. So the same records build byte-identical chunks under identical keys as long as no chunk goes idle between them: `TestBuilder_IsDeterministic` checks it for the same entries split into other records, and `TestConsumer_BuildsTheSameChunksWithAnyNumberOfWorkers` for 1 and 8 workers. Idleness uses the wall clock and ownership the partition ring, as in ingesters, so a restart that consumes the same records again can cut a chunk elsewhere and upload it under another key. So can a prepared stop, which finalizes the open chunks where it stops. Queriers dedupe identical entries, as they do across ingester replicas.

### 6. Late entries are kept, never dropped

The chunk-builder enforces no limits, so an entry beyond the out-of-order bound is appended and counted, not rejected. It can cost a small chunk, never the entry.

### 7. Stopping discards the open and unflushed chunks, unless the shutdown is prepared

The next start resumes at W and builds them again from each stream's durable position, as the same chunks. Flushing them on stop would cut chunks where the stop happened, which a run to the end never does, so their keys would depend on the stop. The stop ships the head instead, which only indexes chunks that are uploaded already, and makes the last commit, so the next start consumes less again. If either fails, the start resumes from the last commit or record.

After prepare-shutdown, the chunk-builder is not expected to run again, so a stop flushes them as the ingester's does, although their keys depend on where it stopped, and ships the TSDB head, as the ingester builds and ships its head on stop, so the flushed chunks are indexed.

### 8. No Store dependency

The chunk-builder uses chunk clients and object clients only. The `Store` module brings a TSDB head with a WAL, index downloads and the index write of `PutOne`, none of which the chunk-builder wants. Its index is its own: a TSDB head without a WAL, rotated into files that it ships itself.

### 9. Index files reference only uploaded chunks, and never reuse a name

A chunk enters the head only once its upload succeeded, so a shipped file never points at a missing chunk. Files ship into the live day tables, as the ingesters' do, so queriers see a chunk once its head ships and the index gateways sync. A file name holds the partition and the run, so no name is ever reused for other contents: readers never download a name that they know again, and the compactor deletes the files that it compacted by name, so a reused name would hide or lose refs.

### 10. A durable position never passes an entry that is not durable

Every entry that a restart at W skips, before W or before its stream's position, is in a chunk that is uploaded and whose head shipped. So a chunk is durable only once `shipped` reached the generation that `append` returned for it, a stream is removed only once it is all durable, and positions are never timestamps. `TestWatermark_EveryEntryBeforeItIsShipped` checks it.

## Design rules for upcoming code

- **Follow the partition ingester** for consumption, flushing and errors, unless an invariant says otherwise, and keep the ingester's flag defaults, unless replays need another one, as for the idle period.
- **Cuts at append time depend only on the data** (invariant 5). Only the sweep reads the clock and the ring.
- **Distributors route as the ownership checks do.** The distributors of the backfill topic must pick a stream's partition with `ActivePartitionForKey(TokenFor(tenant, labels.String()))` over all the active partitions of the chunk-builders' ring, with no shuffle sharding, as `-distributor.kafka-partition-ring=chunk-builder` does. Otherwise the checks flag streams that still arrive, and the sweep cuts their chunks at every flush check.
- **Chunks stay open across commits.** A commit records durable positions and never cuts a chunk, so the commit interval does not cap chunk size.
- **The TSDB head rotates every `tsdb-rotation-period` into one multi-tenant file per daily table,** with the ingester's naming, `<unix-seconds>-<node>.tsdb.gz`, and ships it into the live day tables, as ingesters ship theirs, with a node name unique to each process, so the regular compactor merges it with the ingesters' files.
- **Commit only what object storage holds.** A stream's durable position is the start of its first chunk that is not uploaded, or whose head is not shipped. The commit is W − 1, the lowest durable position over the streams that hold data that is not durable, minus one. A restart starts at W and skips each stream's entries before its position. Positions are `(offset, entry index)`, never timestamps, since a late entry goes into the newest chunk of its stream.
- **A lost positions record costs duplicates, never data.** The commit is W − 1, so a restart without the record rebuilds every stream from W.

### Why not offset-range jobs

Loki once had a block-builder that built chunks from jobs, each covering a range of offsets. It was added in #14621 and removed in #19234. Each job ended by cutting a partial chunk for every stream it touched, so a stream got at least one chunk per job, and chunks got smaller as jobs did. The chunk-builder owns its partition continuously and keeps one open chunk per stream instead. Its stream code is a slimmed-down version of the block-builder's (`pkg/blockbuilder` before #19234).

## Known gaps

- A restart consumes again from W, which an idle stream holds back for the idle period plus up to a rotation period. A chunk that it builds again is the same chunk when its cuts depend only on the data. One that was cut by the idle or not_owned rules, or on a prepared stop, and was uploaded but whose head did not ship, is built again with other entries under another key: the old object is never indexed, so it only costs storage.
- Positions dropped by the size cap, a lost or ignored record, or a key collision make their streams start again from W. Their chunks then overlap chunks that are durable: queriers dedupe the entries, as across ingester replicas, and index stats and volume count them twice.
- A shipping failure that persists blocks the rotations, as in ingesters, so the head keeps growing. Alert on `tsdb_last_shipped_timestamp_seconds`.
- The head's memory follows the chunks uploaded per rotation period, with the labels of each series once per table. Nothing caps it.
- The mapper reads only the streams in memory, as in ingesters. So the fingerprint of a colliding stream can change once the other stream is removed, across restarts, and with the workers' scheduling. The TSDB builder keeps the first fingerprint it sees for a series, as for ingester replicas.
- Unflushed chunks have no memory cap or backpressure, as in ingesters: if uploads keep failing, they pile up. Alert on `unflushed_bytes`.
- A stream stays in memory until the head of its last chunk ships, up to a rotation period after its last flush, and a retired position stays until W passes it. Both are small next to the chunks, but follow the streams of the last rotation period.
- An idle stream pins W for the idle period plus up to a rotation period, and a stream that keeps a chunk open, such as a replay slower than real time, pins it for up to the max chunk age. Alert on `low_watermark_lag_seconds`, well below the retention of the topic.
- Each entry beyond the out-of-order bound costs up to two finalizes, so input with many of them gets much smaller chunks.
- Determinism is tested with gzip only; zstd's is not verified.
- With `-kafka.max-consumer-lag-at-startup`, `starting` lasts until the reader caught up from W.
- With auto-creation, each Kafka client sets the cluster-wide default partition count, as for partition ingesters.
- The reader reads the committed offset once at start, with no retry, as for partition ingesters. So a start on a broker whose group coordinator is not ready yet fails with `COORDINATOR_NOT_AVAILABLE` and relies on the orchestrator to restart it.
- Kafka retention must cover W: a start below the partition's start loses the records in between, and counts them in `lost_offsets_total`. Alert on `low_watermark_lag_seconds` well below the retention.
- A recreated topic fails the start until the consumer group's offset is deleted, since the reader would skip every record.
- Whether a cluster compacts the positions topic is up to the cluster; without compaction the topic keeps its retention of records, and a record that retention deleted makes a start skip nothing.
- The last commit on stop must finish within the termination grace period, or the next start consumes from the previous commit.
- A not owned stream that keeps receiving records, because the chunk-builder lags behind a change of the ring, is finalized at every sweep, so its chunks stay small for as long as the lag lasts.
- The owned streams checks fail open, as in ingesters: with no active partition, no stream is flushed as `not_owned`, so a downscale to zero relies on the flush of the prepared stop.
- A downscale must wait until `offset_lag` is 0 before the stop; nothing waits for it, and the rollout-operator waits only for a fixed delay. The records left in the partition are never built.
- As for ingesters, an instance ID that contains `local` or ends in `.lan` and has no ordinal suffix, such as a laptop's hostname, consumes partition 0. So several chunk-builders on such a host without instance IDs consume partition 0 together.
- The ring does not enforce one owner per partition (invariant 2), and an owner whose instance ID changed stays in the ring, as with ingesters.
- The shutdown marker survives a restart only on a persistent path.
- A prepared stop with a failing store retries its flushes and the shipping of its head until it is killed, as with ingesters.

## Stack status

The chunk-builders land as a stack of PRs. Every PR in the stack updates this file in the same change, so it always describes the code. Each new package in the stack gets its own `AGENTS.md` and `CLAUDE.md` symlink the same way.

| PR | Status | Adds |
|----|--------|------|
| 01 scaffolding | merged | The `chunk-builder` target. It consumes and decodes one partition and commits no offsets. |
| 02 chunks | merged | Consumption, workers, flushing and errors as in partition ingesters. One open chunk per stream, finalized when full, at the max chunk age, at a schema period boundary or when the sweep finds it idle. Flush queues upload finalized chunks with a chunk client per schema period. |
| 03 partition ring | merged | Each chunk-builder registers its partition, which its instance ID names as for partition ingesters, in a partition ring of its own, so the replicas follow the active partitions. Streams that the ring routes to another partition are flushed as `not_owned`. Adds the downscale and prepare-shutdown endpoints, and the flush on a prepared shutdown. |
| 04 TSDB head | merged | Adds the refs of uploaded chunks to an in-memory TSDB head, as ingesters do, without a WAL. Every `tsdb-rotation-period` (15m, as ingesters), the head rotates into one multi-tenant file per daily table, which goes to a staging prefix with the object client of the table's period. |
| backfill scope | in review | Scopes the chunk-builder to the backfill path. The idle period defaults to 20m, and the mapper reads only the streams in memory, as the ingester's, so memory follows the replays in progress. |
| live index | in review | The TSDB heads ship into the live day tables, as ingesters ship theirs, with the run in the node name, instead of a staging prefix. The regular compactor merges them with the ingesters' files, and queriers read them as soon as they ship. |
| durable positions | in review | Each chunk records the position of its first entry, and the uploaded chunks wait for their head to ship. The low watermark W is the lowest durable position over the streams that hold data that is not durable. Metrics only; nothing commits yet. |
| positions commit | in review | Every minute, one record per partition goes to a positions topic, with W and each stream's durable position, and the consumer group's offset moves to W − 1. A start resumes at W and skips each stream's entries before its position. A stop ships the head and commits. |
| distributor ring | this code | With `-distributor.kafka-partition-ring=chunk-builder`, a distributor writes to the backfill topic only, picking partitions from the chunk-builders' partition ring as for the ingest topic, but over all the active partitions with no shuffle shard, as the ownership checks expect. |
| follow-up: replay-done marker | optional | An in-band control record for a tenant and a stream selector. It finalizes the open chunks of the matching streams, so the last chunks of a replay flush without waiting for the idle period. |
