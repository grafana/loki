---
title: Read replicas (Experimental)
menuTitle: Read replicas
description: Describes how a Grafana Loki read replica serves the recent logs of a Kafka partition from its local disk, and how to size, deploy, and monitor it.
weight:
keywords:
  - kafka
  - read replica
  - read path
---
# Read replicas (Experimental)

{{< admonition type="warning" >}}
Read replicas are an [experimental feature](https://grafana.com/docs/release-life-cycle/). Engineering and on-call support is not available. No SLA is provided. Configuration options and metric names may change in a future release.
{{< /admonition >}}

A read replica (`-target=read-replica`) consumes one partition of the Kafka topic, as a partition ingester does, and answers the ingester query API from what it consumed. Unlike an ingester, it never writes chunks to object storage or to the index, and it has no write-ahead log (WAL). It keeps each chunk on its local disk for a retain period after the chunk was cut, then drops it.

Read replicas require [Kafka-based ingestion](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/kafka/).

## When to use read replicas

Queriers query the ingesters for the recent logs that the store doesn't have yet. With Kafka-based ingestion, each partition has an owner in each ingester zone, and queriers pick one zone for each partition. Every ingester zone builds, flushes, and indexes the same chunks.

A read replica can answer those queries in place of an ingester zone, without writing anything to object storage. You can run read replicas:

- Alongside your ingesters, without them being queried, to measure what they need.
- As an additional zone that queriers query as they query the ingester zones.
- In place of all but one ingester zone, so that only that zone flushes and indexes chunks.

## How it works

A read replica reads the partition whose number is the trailing number of its instance ID, `-read-replica.instance-id`. For example, `read-replica-zone-c-3` reads partition 3.

It commits its offsets to its own consumer group, `-read-replica.kafka.consumer-group`, so that you can monitor its lag. The consumer group must differ from the ingesters' ones, so that the read replica never moves their offsets. The read replica never resumes from its commits.

A read replica stores every entry it consumes. It doesn't share the ingesters' limits, so it may return entries that the ingesters rejected because of their stream or rate limits.

### Chunks

A read replica builds chunks as the ingesters do, with the `ingester` configuration block: `chunk_target_size`, `chunk_block_size`, `chunk_encoding`, `chunk_idle_period`, and `max_chunk_age`.

Every `-read-replica.sweep-interval`, it does the following:

1. It closes the chunks that are idle or past their max age.
1. It queues the streams with closed chunks still in memory, for the spill workers to move the chunks to files in the `chunks` subdirectory of `-read-replica.directory`.
1. It evicts the chunks that it cut more than `-read-replica.retain-period` ago.

`-read-replica.concurrent-spills` workers move the queued chunks to files at the same time, each stream's oldest first, so that a sweep doesn't wait on the disk. Each file is synced to disk before the read replica drops the chunk from memory. With `-read-replica.concurrent-spills=0`, each sweep moves the closed chunks itself, one at a time.

A chunk is cut when it's full or past its max age. An idle chunk counts as cut one idle period after its newest Kafka record. This keeps the cut time the same when the read replica rebuilds a chunk from Kafka after a restart.

### Checkpoints and restarts

Every `-read-replica.checkpoint-interval`, and when it stops, the read replica writes a checkpoint to the `checkpoints` subdirectory of its directory. The checkpoint holds the chunks still in memory and where each stream resumes. The read replica keeps its last two checkpoints.

When the read replica starts, it does the following:

1. It restores the streams of its chunk files, and removes the files that a crash left half written or whose header is corrupt. It reads only the headers, so it keeps a file whose chunk data is corrupt.
1. It restores its latest valid checkpoint, or the previous one if the latest is corrupt.
1. It evicts the chunks that are past the retain period.
1. It consumes its partition from the offset of the checkpoint. Each stream skips the entries it already holds, so no entry is stored twice.

Without a checkpoint, or if the checkpoint is older than the retain period, the read replica consumes the records of the last retain period and 15 minutes again. With `-read-replica.start-from-end`, it starts at the end of its partition instead, and holds less than the retain period until it has run that long. That suits a read replica that only measures its disk usage, so it can't be combined with `-read-replica.ring.enabled`.

If the filesystem of its directory goes over `-read-replica.disk-full-threshold`, the read replica stops consuming its partition until eviction frees space. A read replica in the rings then answers queries with an `Unavailable` error, so that queriers ask another zone. It answers queries again once it caught up with what it didn't consume: once it reached the end that its partition had at a previous sweep.

### Rings

By default, a read replica doesn't join any ring, and queriers don't query it.

With `-read-replica.ring.enabled`, it joins the ingesters' rings in its own zone, `-read-replica.ring.zone`, using the ingesters' ring key-value stores:

- It joins the instance ring as ACTIVE, without tokens, so that distributors never write to it.
- It joins the owners of its partition in the partition ring, so that queriers query it as they query an ingester zone.

The read replica joins the rings only once it caught up with its partition, within `-kafka.max-consumer-lag-at-startup`. It owns its partition while the partition is ACTIVE, and until the partition has been INACTIVE for the retain period. It never owns a PENDING partition. It leaves both rings whenever it stops, so that queriers stop querying it right away.

A read replica that crashed can't leave the rings, and queriers use its entries until its heartbeat times out. So when it starts, the read replica first leaves the owners of its partition. Until it caught up, it answers the queries that reach it anyway with an `Unavailable` error, so that queriers ask another zone instead of getting part of the answer.

The read replica answers `POST` and `DELETE` requests to `/read-replica/prepare_shutdown`, so that a [rollout-operator](https://github.com/grafana/rollout-operator) downscale hook succeeds, but it has nothing to prepare.

## Differences from ingesters

When a read replica answers in place of an ingester zone, the answers differ in the following ways:

- **Chunk IDs**: The read replica returns no chunk IDs, because it never flushes chunks. Queriers find the flushed chunks through the index, which the ingesters write. This is safe because the read replica joins the rings only once it caught up, and its retain period covers what queriers ask the ingesters for.
- **Stats and volume**: The read replica only counts the chunks still in memory, as an ingester only counts the chunks it hasn't flushed. A chunk leaves its memory when it's closed, which can be before the ingesters flush it and the index shows it, so stats and volume can undercount the most recent chunks.
- **Limits**: The read replica returns the entries that the ingesters rejected because of their limits.
- **Detected fields**: The read replica doesn't implement the detected fields API.

## Configure read replicas

The following example configures a read replica that joins the ingesters' rings as `zone-c`:

```yaml
target: read-replica

read_replica:
  instance_id: read-replica-zone-c-0
  directory: /data/read-replica
  retain_period: 3h
  ring:
    enabled: true
    zone: zone-c
```

The read replica uses the `kafka_config` and `ingester` configuration blocks of the ingesters. Keep them the same as the ingesters', so that the read replica reads the same topic, builds the same chunks, and joins the same rings.

When the ring is enabled, Loki checks that `-read-replica.retain-period` covers `-querier.query-ingesters-within`. If queriers query the ingesters for every time range, the retain period must cover the time until the store has the chunks.

For the full list of options, refer to the `read_replica` block in the [configuration reference](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/#supported-contents-and-default-values-of-lokiyaml).

## Size and scale read replicas

Run each read replica with its own persistent volume, so that a restarted read replica serves its chunks without consuming them again. Size the volume for the following:

- The chunks of the retain period: the retain period times the compressed ingest rate of the partition.
- Two checkpoints, each about the size of the chunks the read replica holds in memory.
- Headroom below `-read-replica.disk-full-threshold`.

A read replica holds in memory the chunks that aren't closed yet, as an ingester does.

Read replicas must cover the same partitions as the ingesters to replace an ingester zone. If you run them with Kubernetes and the rollout-operator, scale them with the ingesters' first zone, as the ingesters' other zones do, and give them their own rollout group. A read replica for a partition that isn't in the partition ring consumes it, but doesn't join its owners.

## Failure modes

- **Restart**: The read replica consumes again what it consumed since its latest checkpoint.
- **Lost volume**: The read replica consumes the whole retain period again. It joins the rings only once it caught up.
- **Crash**: The read replica consumes again what it consumed since its latest checkpoint, as for a restart. Queries that reach it before it caught up fail, and queriers ask another zone.
- **Corrupt chunk file**: The read replica skips the file in its answers, and counts it in `loki_ingester_chunk_file_read_failures_total`. A restart removes the file if its header is corrupt. Otherwise the file stays, and every query that reads it counts a failure, until the chunk is past the retain period and evicted.
- **Full disk**: The read replica stops consuming its partition until eviction frees space. In the rings, it answers queries with an `Unavailable` error until it caught up afterwards, and queriers ask another zone. Out of the rings, its answers miss the most recent logs meanwhile.

## Monitor read replicas

Read replicas expose the following metrics, among the ingester and Kafka partition reader metrics:

| Metric | Description |
|---|---|
| `loki_read_replica_disk_chunks`, `loki_read_replica_disk_chunk_bytes` | The chunks the read replica keeps in files. |
| `loki_read_replica_oldest_chunk_age_seconds` | How long ago the oldest chunk was cut. It stays below the retain period and a sweep interval while eviction works. |
| `loki_read_replica_chunks_spilled_total`, `loki_read_replica_chunk_spill_failures_total` | The closed chunks the read replica moved to files, and its failures to. |
| `loki_read_replica_spill_queue_length`, `loki_read_replica_chunk_spill_duration_seconds` | The streams whose closed chunks wait for a spill worker, and how long writing and syncing each chunk file takes. A queue that keeps growing means the disk can't keep up. |
| `loki_read_replica_chunks_closed_total`, `loki_read_replica_chunks_evicted_total` | The chunks the read replica closed, by reason, and evicted. |
| `loki_ingester_chunk_file_read_failures_total` | The chunk files the read replica skipped in its answers, by reason. |
| `loki_ingester_chunk_file_read_duration_seconds`, `loki_ingester_chunk_file_read_bytes_total` | How long queries take to read each chunk file from disk, and how many bytes they read. The page cache serves some of these reads, so compare the bytes with the container's block device reads, `container_fs_reads_bytes_total`. |
| `loki_read_replica_disk_full` | 1 while the read replica stopped consuming because its disk is full. |
| `loki_read_replica_behind_after_disk_full` | 1 while a read replica in the rings catches up after its disk was full, during which it answers queries with `Unavailable`. |
| `loki_read_replica_checkpoint_duration_seconds`, `loki_read_replica_checkpoint_size_bytes`, `loki_read_replica_last_checkpoint_timestamp_seconds`, `loki_read_replica_checkpoint_failures_total` | The read replica's checkpoints. |
| `loki_read_replica_start_offset_source_total` | Where the read replica started consuming from: `checkpoint`, `time`, or `end`. |
| `loki_read_replica_partition_owner` | 1 while the read replica owns its partition in the partition ring. |

The Loki mixin has alerts for read replicas. Set `_config.read_replica.enabled` to include them, and `_config.read_replica.selector` to select the read replicas' series.
