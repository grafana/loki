package chunkbuilder

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Reasons to finalize a chunk. The first three depend only on the consumed
// data; idle depends on the wall clock and not_owned on the partition ring, as
// in ingesters.
const (
	finalizeFull         = "full"
	finalizeMaxAge       = "max_age"
	finalizeSchemaPeriod = "schema_period"
	finalizeIdle         = "idle"
	finalizeNotOwned     = "not_owned"
	// finalizeForced is the reason of the open chunks that a stop after
	// prepare-shutdown flushes, as the ingester's flushReasonForced.
	finalizeForced = "forced"
)

// Reasons to discard an entry.
const (
	discardBeforeFirstPeriod = "before_first_schema_period"
	discardDuplicate         = "duplicate"
)

type metrics struct {
	// Consumption.
	records        prometheus.Counter
	receivedBytes  prometheus.Counter
	decodeFailures prometheus.Counter
	lastOffset     prometheus.Gauge
	consumptionLag prometheus.Gauge
	offsetLag      prometheus.Gauge
	offsetLagFails prometheus.Counter

	// Chunk building.
	chunksFinalized           *prometheus.CounterVec
	chunkSize                 prometheus.Histogram
	chunkUtilization          prometheus.Histogram
	chunkEntries              prometheus.Histogram
	chunkDecodeFailures       prometheus.Counter
	openChunks                prometheus.Gauge
	openBytes                 prometheus.Gauge
	openEntries               prometheus.Gauge
	lateEntries               prometheus.Counter
	discardedEntries          *prometheus.CounterVec
	structuredMetadataDropped prometheus.Counter
	appendFailures            prometheus.Counter

	// Ownership.
	notOwnedStreams        prometheus.Gauge
	ownershipCheckDuration prometheus.Histogram

	// shutdownMarker is 1 after prepare-shutdown.
	shutdownMarker prometheus.Gauge

	// Flushing.
	unflushedChunks  prometheus.Gauge
	unflushedBytes   prometheus.Gauge
	flushQueueLength prometheus.Gauge
	chunksUploaded   prometheus.Counter
	uploadedBytes    prometheus.Counter
	flushFailures    prometheus.Counter
	flushRetries     prometheus.Counter
	flushOpsDropped  prometheus.Counter

	// TSDB head and staging.
	tsdbHeadChunks      prometheus.Gauge
	tsdbPendingChunks   prometheus.Gauge
	tsdbHeadRotations   prometheus.Counter
	tsdbStagedFiles     prometheus.Counter
	tsdbStagedBytes     prometheus.Counter
	tsdbStagingFailures prometheus.Counter
	tsdbLastStaged      prometheus.Gauge

	// Checkpoints.
	checkpoints              prometheus.Counter
	checkpointFailures       prometheus.Counter
	checkpointDuration       prometheus.Histogram
	checkpointPause          prometheus.Histogram
	checkpointSnapshotBytes  prometheus.Gauge
	checkpointSnapshotChunks prometheus.Gauge
	lastCheckpointOffset     prometheus.Gauge
	lastCheckpoint           prometheus.Gauge
	restoreDuration          prometheus.Gauge
	offsetCommitFailures     prometheus.Counter
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		records: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_records_total",
			Help: "Total number of Kafka records that the chunk-builder consumed.",
		}),
		receivedBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_received_bytes_total",
			Help: "Total size in bytes of the values of the Kafka records that the chunk-builder consumed.",
		}),
		decodeFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_decode_failures_total",
			Help: "Total number of consumed Kafka records that failed to decode. The chunk-builder skips them.",
		}),
		lastOffset: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_last_offset",
			Help: "The offset of the last Kafka record that the chunk-builder consumed.",
		}),
		offsetLag: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_offset_lag",
			Help: "The number of records of the partition that the chunk-builder has not consumed yet: the end offset of the partition minus the next offset to consume. Unlike consumption_lag_seconds, it grows while consumption stalls. It is fetched every 10s, and keeps its last value while fetches fail, which loki_chunk_builder_offset_lag_fetch_failures_total counts. It is 0 until the first fetch.",
		}),
		offsetLagFails: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_offset_lag_fetch_failures_total",
			Help: "Total number of failed fetches of the offset lag. While they fail, loki_chunk_builder_offset_lag keeps its last value.",
		}),
		consumptionLag: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_consumption_lag_seconds",
			Help: "The time in seconds between the Kafka timestamp of the last consumed record and when the chunk-builder consumed it. It does not change while no records arrive, so it does not grow when consumption stalls; loki_chunk_builder_offset_lag does.",
		}),

		chunksFinalized: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunks_finalized_total",
			Help: "Total number of chunks that the chunk-builder finalized, by reason: full, max_age (the next entry would exceed the max chunk age), schema_period (the next entry is in another schema period) or idle (the chunk had no entry for the chunk idle period).",
		}, []string{"reason"}),
		chunkSize: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_size_bytes",
			Help:    "The encoded size in bytes of flushed chunks.",
			Buckets: prometheus.ExponentialBuckets(20000, 2, 10), // The largest bucket is about 10MB.
		}),
		chunkUtilization: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_utilization",
			Help:    "The utilization of flushed chunks, from their compressed size and the target chunk size.",
			Buckets: prometheus.LinearBuckets(0, 0.2, 6),
		}),
		chunkEntries: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_entries",
			Help:    "The number of entries in flushed chunks.",
			Buckets: prometheus.ExponentialBuckets(200, 2, 9), // The largest bucket is 51200.
		}),
		chunkDecodeFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunk_decode_failures_total",
			Help: "Total number of encoded chunks that failed to decode again. The chunk-builder uploads them anyway, as ingesters do.",
		}),
		openChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_open_chunks",
			Help: "The number of open chunks, at most one per stream, that receive the stream's entries.",
		}),
		openBytes: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_open_bytes",
			Help: "The uncompressed size in bytes of the open chunks.",
		}),
		openEntries: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_open_entries",
			Help: "The number of entries in the open chunks.",
		}),
		lateEntries: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_late_entries_total",
			Help: "Total number of entries older than the newest entry of their stream minus half of the max chunk age. Ingesters would reject them; the chunk-builder keeps them.",
		}),
		discardedEntries: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_chunk_builder_discarded_entries_total",
			Help: "Total number of entries that the chunk-builder discarded, by reason: before_first_schema_period or duplicate (equal to the entry before it in its stream).",
		}, []string{"reason"}),
		structuredMetadataDropped: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_structured_metadata_dropped_entries_total",
			Help: "Total number of entries whose structured metadata was dropped, because their schema period stores chunks in a format without structured metadata.",
		}),
		appendFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_append_failures_total",
			Help: "Total number of entries that failed to append to a chunk. The chunk-builder skips them, as ingesters skip a push that fails.",
		}),

		unflushedChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_unflushed_chunks",
			Help: "The number of finalized chunks that are not uploaded yet.",
		}),
		unflushedBytes: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_unflushed_bytes",
			Help: "The uncompressed size in bytes of the finalized chunks that are not uploaded yet.",
		}),
		flushQueueLength: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_flush_queue_length",
			Help: "The number of streams waiting in the flush queues.",
		}),
		chunksUploaded: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunks_uploaded_total",
			Help: "Total number of chunks that the chunk-builder uploaded.",
		}),
		uploadedBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_uploaded_bytes_total",
			Help: "Total encoded size in bytes of the chunks that the chunk-builder uploaded.",
		}),
		flushFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_flush_failures_total",
			Help: "Total number of failed attempts to flush the finalized chunks of a stream.",
		}),
		flushRetries: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_flush_retries_total",
			Help: "Total number of attempts to flush the finalized chunks of a stream again after a failure.",
		}),
		flushOpsDropped: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_flush_ops_dropped_total",
			Help: "Total number of flushes that failed after all their retries. The next flush check enqueues their chunks again.",
		}),
		notOwnedStreams: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_not_owned_streams",
			Help: "The number of streams in memory that the partition ring routes to another partition, as loki_ingester_not_owned_streams.",
		}),
		ownershipCheckDuration: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_streams_ownership_check_duration_seconds",
			Help:    "How long it takes to check which streams the partition ring routes to another partition, once the active partitions change.",
			Buckets: prometheus.DefBuckets,
		}),
		shutdownMarker: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_shutdown_marker",
			Help: "1 if prepare shutdown has been called, 0 otherwise, as loki_ingester_shutdown_marker.",
		}),

		tsdbHeadChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_tsdb_head_chunks",
			Help: "The number of uploaded chunks in the TSDB head, which the next checkpoint stages.",
		}),
		tsdbPendingChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_tsdb_pending_chunks",
			Help: "The number of chunks of a rotated TSDB head whose files are not all staged. The next checkpoint stages them again before it rotates the head.",
		}),
		tsdbHeadRotations: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_head_rotations_total",
			Help: "Total number of rotations of the TSDB head, one for each checkpoint attempt that cuts.",
		}),
		tsdbStagedFiles: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_staged_files_total",
			Help: "Total number of TSDB files that the chunk-builder uploaded to the staging prefix.",
		}),
		tsdbStagedBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_staged_bytes_total",
			Help: "Total size in bytes of the compressed TSDB files that the chunk-builder uploaded to the staging prefix.",
		}),
		tsdbStagingFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_staging_failures_total",
			Help: "Total number of failed attempts to build or upload the TSDB files of a rotated head.",
		}),
		tsdbLastStaged: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_tsdb_last_staged_timestamp_seconds",
			Help: "The time at which the files of a rotated TSDB head were last all staged, as the ingester's loki_tsdb_build_last_success_timestamp_seconds.",
		}),

		checkpoints: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_checkpoints_total",
			Help: "Total number of checkpoints that the chunk-builder wrote, the claim of each start included.",
		}),
		checkpointFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_checkpoint_failures_total",
			Help: "Total number of checkpoint attempts that failed. The next check tries again.",
		}),
		checkpointDuration: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_checkpoint_duration_seconds",
			Help:    "How long a checkpoint takes, from its cut to its commit.",
			Buckets: prometheus.ExponentialBuckets(0.1, 2, 12),
		}),
		checkpointPause: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_checkpoint_pause_seconds",
			Help:    "How long the cut of a checkpoint stops consumption and flushes.",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 14),
		}),
		checkpointSnapshotBytes: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_checkpoint_snapshot_bytes",
			Help: "The compressed size in bytes of the snapshot of the last checkpoint.",
		}),
		checkpointSnapshotChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_checkpoint_snapshot_chunks",
			Help: "The number of open and unflushed chunks in the snapshot of the last checkpoint.",
		}),
		lastCheckpointOffset: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_last_checkpoint_next_offset",
			Help: "The first offset that the last checkpoint does not hold.",
		}),
		lastCheckpoint: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_last_checkpoint_timestamp_seconds",
			Help: "The time of the last checkpoint. Alert when it stops advancing.",
		}),
		restoreDuration: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_checkpoint_restore_duration_seconds",
			Help: "How long the start took to restore the snapshot of the latest checkpoint.",
		}),
		offsetCommitFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_offset_commit_failures_total",
			Help: "Total number of failures to commit the offset of a checkpoint to the consumer group. The checkpoint holds the offset, so the next one commits again.",
		}),
	}
	// Export every reason from the start, so rates work before the first one.
	for _, reason := range []string{finalizeFull, finalizeMaxAge, finalizeSchemaPeriod, finalizeIdle, finalizeNotOwned, finalizeForced} {
		m.chunksFinalized.WithLabelValues(reason)
	}
	for _, reason := range []string{discardBeforeFirstPeriod, discardDuplicate} {
		m.discardedEntries.WithLabelValues(reason)
	}
	return m
}
