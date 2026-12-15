package ingester

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/util/constants"
)

// Where a read replica starts consuming its partition from, for
// startOffsetSource.
const (
	startOffsetFromCheckpoint = "checkpoint"
	startOffsetFromTime       = "time"
	startOffsetFromEnd        = "end"
)

// Why a read replica removes a chunk file it found at startup, for
// orphanChunkFilesRemoved.
const (
	orphanChunkFileTmp     = "tmp"
	orphanChunkFileCorrupt = "corrupt"
)

type readReplicaMetrics struct {
	chunksClosed            *prometheus.CounterVec
	chunksEvicted           prometheus.Counter
	chunksSpilled           prometheus.Counter
	chunkSpillFailures      prometheus.Counter
	chunkSpillDuration      prometheus.Histogram
	spillQueueLength        prometheus.Gauge
	diskChunks              prometheus.Gauge
	diskChunkBytes          prometheus.Gauge
	oldestChunkAge          prometheus.Gauge
	orphanChunkFilesRemoved *prometheus.CounterVec
	diskFull                prometheus.Gauge
	behindAfterDiskFull     prometheus.Gauge
	sweepDuration           prometheus.Histogram
	startOffsetSource       *prometheus.CounterVec
	checkpointDuration      prometheus.Histogram
	checkpointFailures      prometheus.Counter
	checkpointReadFailures  prometheus.Counter
	checkpointSize          prometheus.Gauge
	lastCheckpoint          prometheus.Gauge
	partitionOwner          prometheus.Gauge
}

func newReadReplicaMetrics(r prometheus.Registerer) *readReplicaMetrics {
	return &readReplicaMetrics{
		chunksClosed: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_chunks_closed_total",
			Help:      "Total number of chunks the read replica saw closed, by reason: full, idle or max_age.",
		}, []string{"reason"}),
		chunksEvicted: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_chunks_evicted_total",
			Help:      "Total number of chunks the read replica evicted because they were cut more than the retain period ago.",
		}),
		chunksSpilled: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_chunks_spilled_total",
			Help:      "Total number of closed chunks the read replica moved from memory to a chunk file.",
		}),
		chunkSpillFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_chunk_spill_failures_total",
			Help:      "Total number of times the read replica failed to move a closed chunk to a chunk file. The chunk stays in memory, and the next sweep retries.",
		}),
		chunkSpillDuration: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_chunk_spill_duration_seconds",
			Help:      "How long the read replica takes to write a closed chunk to a chunk file and sync it to disk.",
			Buckets:   prometheus.ExponentialBuckets(0.001, 4, 8),
		}),
		spillQueueLength: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_spill_queue_length",
			Help:      "Number of streams whose closed chunks wait for a spill worker to move them to chunk files.",
		}),
		diskChunks: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_disk_chunks",
			Help:      "Number of chunks the read replica keeps in chunk files, as of its last sweep.",
		}),
		diskChunkBytes: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_disk_chunk_bytes",
			Help:      "Size of the chunk files the read replica keeps, as of its last sweep.",
		}),
		oldestChunkAge: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_oldest_chunk_age_seconds",
			Help:      "How long ago the oldest closed chunk the read replica keeps was cut, as of its last sweep. It stays below the retain period and a sweep interval while eviction works.",
		}),
		orphanChunkFilesRemoved: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_orphan_chunk_files_removed_total",
			Help:      "Total number of files the read replica removed from its chunks directory at startup, by reason: tmp, a file a crash left half written, or corrupt.",
		}, []string{"reason"}),
		diskFull: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_disk_full",
			Help:      "1 while the read replica's directory is fuller than the disk full threshold, which pauses consumption, and 0 otherwise.",
		}),
		behindAfterDiskFull: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_behind_after_disk_full",
			Help:      "1 while a read replica in the rings catches up with what it didn't consume while its disk was full, during which it answers queries with Unavailable, and 0 otherwise.",
		}),
		sweepDuration: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_sweep_duration_seconds",
			Help:      "How long the read replica takes to close and evict the chunks of all its streams.",
			Buckets:   prometheus.ExponentialBuckets(0.01, 4, 8),
		}),
		startOffsetSource: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_start_offset_source_total",
			Help:      "Total number of times the read replica started consuming its partition, by what decided the offset: checkpoint, its latest checkpoint; time, the first record of the retain period and its margin; or end, the partition's end.",
		}, []string{"source"}),
		checkpointDuration: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_checkpoint_duration_seconds",
			Help:      "How long the read replica takes to write a checkpoint.",
			Buckets:   prometheus.ExponentialBuckets(0.1, 2, 12),
		}),
		checkpointFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_checkpoint_failures_total",
			Help:      "Total number of checkpoints the read replica failed to write.",
		}),
		checkpointReadFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_checkpoint_read_failures_total",
			Help:      "Total number of checkpoints the read replica skipped at startup because they were corrupt or of another partition.",
		}),
		checkpointSize: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_checkpoint_size_bytes",
			Help:      "Size of the read replica's latest checkpoint.",
		}),
		lastCheckpoint: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_last_checkpoint_timestamp_seconds",
			Help:      "When the read replica last wrote a checkpoint, as a Unix timestamp.",
		}),
		partitionOwner: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_partition_owner",
			Help:      "1 while the read replica is an owner of its partition in the ingesters' partition ring, which makes queriers query it, and 0 otherwise.",
		}),
	}
}
