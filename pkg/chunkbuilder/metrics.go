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
	decodeCopies   prometheus.Counter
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

	// TSDB head and shipping.
	tsdbHeadChunks    prometheus.Gauge
	tsdbPendingChunks prometheus.Gauge
	tsdbHeadRotations prometheus.Counter
	tsdbShippedFiles  prometheus.Counter
	tsdbShippedBytes  prometheus.Counter
	tsdbShipFailures  prometheus.Counter
	tsdbLastShipped   prometheus.Gauge

	// Durable positions and the low watermark.
	lowWatermark           prometheus.Gauge
	lowWatermarkLagOffsets prometheus.Gauge
	lowWatermarkLagSeconds prometheus.Gauge
	lowWatermarkPinnedBy   *prometheus.GaugeVec
	positionStreams        prometheus.Gauge
	retiredStreams         prometheus.Gauge

	// The positions record and the commit.
	positionsRecords     prometheus.Counter
	positionsFailures    prometheus.Counter
	positionsBytes       prometheus.Gauge
	positionsDropped     prometheus.Counter
	committedOffset      prometheus.Gauge
	offsetCommitFailures prometheus.Counter

	// Starts.
	restartStarts          *prometheus.CounterVec
	positionsIgnored       *prometheus.CounterVec
	restartReplayedOffsets prometheus.Gauge
	startOffset            prometheus.Gauge
	replaySkippedRecords   prometheus.Counter
	replaySkippedEntries   prometheus.Counter
	lostOffsets            prometheus.Counter

	// Checkpoints.
	checkpointDuration prometheus.Histogram
	checkpointBytes    prometheus.Gauge
	checkpointChunks   prometheus.Gauge
	// checkpointDataBytes, checkpointHeadBytes and checkpointHeadEntries
	// split the chunks of the newest checkpoint.
	checkpointDataBytes   prometheus.Gauge
	checkpointHeadBytes   prometheus.Gauge
	checkpointHeadEntries prometheus.Gauge
	checkpointFailures    prometheus.Counter
	lastCheckpoint        prometheus.Gauge
	// checkpointsIgnored counts the checkpoints that a start ignored, by
	// reason, and checkpointRestoredChunks the chunks and pending refs that
	// the start restored.
	checkpointsIgnored       *prometheus.CounterVec
	checkpointRestoredChunks prometheus.Gauge

	// Block store.
	blockStoreLiveBytes     prometheus.Gauge
	blockStoreFiles         prometheus.Gauge
	blockStoreEncodedBytes  prometheus.Gauge
	blockStoreHeadBytes     prometheus.Gauge
	blockStoreSymbolsBytes  prometheus.Gauge
	blockStoreCorruptChunks prometheus.Counter
	blockStoreFallbacks     *prometheus.CounterVec
	blockStoreBadReleases   prometheus.Counter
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
		decodeCopies: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_decode_copies_total",
			Help: "Total number of consumed Kafka records that the zero-copy decoder did not read, since they are not in the form that distributors write, so the copying decoder decoded them, or failed to.",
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
			Help: "The number of uploaded chunks in the TSDB head, which the next rotation ships.",
		}),
		tsdbPendingChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_tsdb_pending_chunks",
			Help: "The number of chunks of a rotated TSDB head whose files are not all shipped. The next rotation check ships them again before it rotates.",
		}),
		tsdbHeadRotations: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_head_rotations_total",
			Help: "Total number of rotations of the TSDB head.",
		}),
		tsdbShippedFiles: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_shipped_files_total",
			Help: "Total number of TSDB files that the chunk-builder shipped into the live index tables.",
		}),
		tsdbShippedBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_shipped_bytes_total",
			Help: "Total size in bytes of the compressed TSDB files that the chunk-builder shipped into the live index tables.",
		}),
		tsdbShipFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_tsdb_ship_failures_total",
			Help: "Total number of failed attempts to build or upload the TSDB files of a rotated head.",
		}),
		tsdbLastShipped: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_tsdb_last_shipped_timestamp_seconds",
			Help: "The time at which the files of a rotated TSDB head were last all shipped, as the ingester's loki_tsdb_build_last_success_timestamp_seconds.",
		}),

		lowWatermark: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_low_watermark_offset",
			Help: "The low watermark: the offset of the oldest record with an entry that is not durable yet, because its chunk is open, not uploaded or in a TSDB head that has not shipped. It is the next offset to consume if every entry before it is durable. A restart would start there.",
		}),
		lowWatermarkLagOffsets: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_low_watermark_lag_offsets",
			Help: "The number of offsets between the low watermark and the next offset to consume, which a restart would read again.",
		}),
		lowWatermarkLagSeconds: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_low_watermark_lag_seconds",
			Help: "The age of the record at the low watermark, by its Kafka timestamp, or 0 if every entry consumed is durable. It must stay well below the retention of the topic.",
		}),
		lowWatermarkPinnedBy: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_low_watermark_pinned_by",
			Help: "1 for the state of the chunk that holds back the low watermark: open, unflushed (finalized but not uploaded) or unshipped (uploaded, in a TSDB head that has not shipped). All are 0 if nothing does.",
		}, []string{"state"}),
		positionStreams: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_position_streams",
			Help: "The number of streams whose durable position is after the low watermark, so a restart at the low watermark skips some of their entries.",
		}),
		retiredStreams: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_retired_streams",
			Help: "The number of streams removed with all of their chunks durable, whose last entry the low watermark has not passed yet.",
		}),
	}
	m.positionsRecords = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_positions_records_total",
		Help: "Total number of positions records that the chunk-builder produced, each with the low watermark and the durable positions of the streams.",
	})
	m.positionsFailures = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_positions_record_failures_total",
		Help: "Total number of positions records that failed to encode or to produce. The next positions interval tries again, and nothing commits meanwhile.",
	})
	m.positionsBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_positions_record_bytes",
		Help: "The size of the last positions record that the chunk-builder produced, compressed.",
	})
	m.positionsDropped = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_positions_dropped_streams_total",
		Help: "Total number of stream positions that a positions record dropped to fit its max size, nearest the low watermark first. A restart builds those streams again from the low watermark, which costs duplicates.",
	})
	m.committedOffset = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_committed_offset",
		Help: "The offset that the chunk-builder last committed to the consumer group: the low watermark of an acknowledged positions record, minus one.",
	})
	m.offsetCommitFailures = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_offset_commit_failures_total",
		Help: "Total number of offset commits that failed. The next positions interval commits again.",
	})
	m.restartStarts = promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
		Name: "loki_chunk_builder_starts_total",
		Help: "Total number of starts, by what decided where they resume: a positions record, the committed offset without a usable record, the start of the partition, its end with -chunk-builder.start-from-end, or a checkpoint.",
	}, []string{"path"})
	m.positionsIgnored = promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
		Name: "loki_chunk_builder_positions_records_ignored_total",
		Help: "Total number of positions records that a start could not use, by reason: corrupt, version, consumer_group, topic, topic_id, partition or past_end. The start then skips nothing, which costs duplicates.",
	}, []string{"reason"})
	m.restartReplayedOffsets = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_start_replayed_offsets",
		Help: "The number of offsets from where the last start resumed to the next offset of the positions record it used, which it consumes again.",
	})
	m.startOffset = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_start_offset",
		Help: "The offset where the last start resumed: the higher of the committed offset plus one and the low watermark of the newest positions record, or the start of the partition.",
	})
	m.replaySkippedRecords = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_replay_skipped_records_total",
		Help: "Total number of records that a start consumed again but skipped, since every entry of their stream in them is durable.",
	})
	m.replaySkippedEntries = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_replay_skipped_entries_total",
		Help: "Total number of entries that a start consumed again but skipped, since they are durable.",
	})
	m.lostOffsets = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_lost_offsets_total",
		Help: "Total number of offsets that retention deleted before their entries were durable, which a start found below the start of the partition.",
	})
	m.checkpointDuration = promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
		Name:    "loki_chunk_builder_checkpoint_duration_seconds",
		Help:    "How long a checkpoint of the chunks in memory takes to write.",
		Buckets: prometheus.ExponentialBuckets(0.1, 2, 10),
	})
	m.checkpointBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_bytes",
		Help: "The size of the newest checkpoint.",
	})
	m.checkpointChunks = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_chunks",
		Help: "The number of chunks in memory that the newest checkpoint holds.",
	})
	m.checkpointDataBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_data_bytes",
		Help: "The bytes of the chunk data in the newest checkpoint: the compressed blocks, the structured metadata and the block index of every chunk.",
	})
	m.checkpointHeadBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_head_bytes",
		Help: "The bytes of the chunk heads in the newest checkpoint: the raw entries that are not in a compressed block yet.",
	})
	m.checkpointHeadEntries = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_head_entries",
		Help: "The number of entries in the chunk heads of the newest checkpoint.",
	})
	m.checkpointFailures = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_checkpoint_failures_total",
		Help: "Total number of checkpoints that failed. The next checkpoint interval tries again, and a restart resumes from an older checkpoint or the low watermark.",
	})
	m.lastCheckpoint = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_last_checkpoint_timestamp_seconds",
		Help: "When the chunk-builder last wrote a checkpoint, as a Unix timestamp.",
	})
	m.checkpointsIgnored = promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
		Name: "loki_chunk_builder_checkpoints_ignored_total",
		Help: "Total number of checkpoints that a start ignored, by reason: corrupt, topic, settings, run (the newest positions record is of another run, or there is none), past_end, or committed (the commit is past the newest record's W, as after a start from the end). A start that ignores every checkpoint consumes again from the low watermark.",
	}, []string{"reason"})
	m.checkpointRestoredChunks = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_checkpoint_restored_chunks",
		Help: "The number of chunks and uploaded chunks whose index had not shipped that the last start restored from a checkpoint.",
	})
	m.blockStoreLiveBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_block_store_live_bytes",
		Help: "The compressed bytes of the cut blocks of open chunks and of chunks waiting to be flushed, with their headers, that the block store holds on disk instead of in memory.",
	})
	m.blockStoreFiles = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_block_store_files",
		Help: "The number of chunk files of the block store, one for each open chunk or chunk waiting to be flushed that cut a block, each a memory mapping.",
	})
	m.blockStoreEncodedBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_block_store_encoded_bytes",
		Help: "The bytes that the block store holds on disk for encoded chunks, which upload from there, until they are flushed.",
	})
	m.blockStoreHeadBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_block_store_head_bytes",
		Help: "The bytes that the block store reserves on disk for the heads of chunks, which it frees when a head is cut.",
	})
	m.blockStoreSymbolsBytes = promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Name: "loki_chunk_builder_block_store_symbols_bytes",
		Help: "The bytes that the block store reserves on disk for the structured metadata symbols of chunks, which it frees with their files.",
	})
	m.blockStoreCorruptChunks = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_block_store_corrupt_chunks_total",
		Help: "Total number of times that a chunk file did not hold what was written to it, as after a failed write to disk, or an encoded chunk did not match its checksum, so the chunk was neither uploaded nor checkpointed. Its chunk only builds again from Kafka after a restart, and it holds back the low watermark until then.",
	})
	m.blockStoreFallbacks = promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
		Name: "loki_chunk_builder_block_store_fallbacks_total",
		Help: "Total number of cut blocks (kind block), encoded chunks (kind encoded), heads (kind head, until their next cut) and the symbols of chunks (kind symbols, for the rest of the chunk) that stayed in memory instead of the block store, by reason: full (there are -chunk-builder.block-store-max-files files), error (creating, writing or reserving a file failed), too_large (it does not fit its file or area), or closed.",
	}, []string{"kind", "reason"})
	m.blockStoreBadReleases = promauto.With(reg).NewCounter(prometheus.CounterOpts{
		Name: "loki_chunk_builder_block_store_bad_releases_total",
		Help: "Total number of releases of blocks that the block store does not hold, which it ignores. Any is a bug.",
	})
	for _, kind := range blockFallbackKinds {
		for _, reason := range blockFallbackReasons {
			m.blockStoreFallbacks.WithLabelValues(kind, reason)
		}
	}
	for _, reason := range checkpointIgnoredReasons {
		m.checkpointsIgnored.WithLabelValues(reason)
	}
	for _, state := range pinStates {
		m.lowWatermarkPinnedBy.WithLabelValues(state)
	}
	for _, path := range []string{startFromRecord, startFromCommitted, startFromPartitionStart, startFromPartitionEnd, startFromCheckpoint} {
		m.restartStarts.WithLabelValues(path)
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
