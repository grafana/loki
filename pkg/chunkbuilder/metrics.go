package chunkbuilder

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Reasons to finalize a chunk. Each depends only on the consumed data.
const (
	finalizeFull         = "full"
	finalizeMaxAge       = "max_age"
	finalizeSchemaPeriod = "schema_period"
	finalizeIdle         = "idle"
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

	// Upload.
	chunksUploaded prometheus.Counter
	uploadedBytes  prometheus.Counter
	uploadFailures prometheus.Counter
	uploadRetries  prometheus.Counter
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
		consumptionLag: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_consumption_lag_seconds",
			Help: "The time in seconds between the Kafka timestamp of the last consumed record and when the chunk-builder consumed it. It does not change while no records arrive, so it does not grow when consumption stalls; alert on loki_chunk_builder_single_partition_consumer_fetch_errors_total for that.",
		}),

		chunksFinalized: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunks_finalized_total",
			Help: "Total number of chunks that the chunk-builder finalized, by reason: full, max_age (the next entry would exceed the max chunk age), schema_period (the next entry is in another schema period) or idle (the stream had no entry for the idle bytes).",
		}, []string{"reason"}),
		chunkSize: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_size_bytes",
			Help:    "The encoded size in bytes of finalized chunks.",
			Buckets: prometheus.ExponentialBuckets(20000, 2, 10), // The largest bucket is about 10MB.
		}),
		chunkUtilization: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_utilization",
			Help:    "The utilization of finalized chunks, from their compressed size and the target chunk size.",
			Buckets: prometheus.LinearBuckets(0, 0.2, 6),
		}),
		chunkEntries: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Name:    "loki_chunk_builder_chunk_entries",
			Help:    "The number of entries in finalized chunks.",
			Buckets: prometheus.ExponentialBuckets(200, 2, 9), // The largest bucket is 51200.
		}),
		chunkDecodeFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunk_decode_failures_total",
			Help: "Total number of encoded chunks that failed to decode again. The chunk-builder uploads them anyway, as ingesters do.",
		}),
		openChunks: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_chunk_builder_open_chunks",
			Help: "The number of open chunks, one per stream with entries that are not finalized yet.",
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

		chunksUploaded: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_chunks_uploaded_total",
			Help: "Total number of chunks that the chunk-builder uploaded.",
		}),
		uploadedBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_uploaded_bytes_total",
			Help: "Total encoded size in bytes of the chunks that the chunk-builder uploaded.",
		}),
		uploadFailures: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_upload_failures_total",
			Help: "Total number of failed attempts to upload chunks.",
		}),
		uploadRetries: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Name: "loki_chunk_builder_upload_retries_total",
			Help: "Total number of attempts to upload chunks again after a failure.",
		}),
	}
	// Export every reason from the start, so rates work before the first one.
	for _, reason := range []string{finalizeFull, finalizeMaxAge, finalizeSchemaPeriod, finalizeIdle} {
		m.chunksFinalized.WithLabelValues(reason)
	}
	for _, reason := range []string{discardBeforeFirstPeriod, discardDuplicate} {
		m.discardedEntries.WithLabelValues(reason)
	}
	return m
}
