package builder

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

type metrics struct {
	lastOffset             prometheus.Gauge
	consumptionLag         prometheus.Gauge
	receivedBytes          prometheus.Counter
	discardedBytes         prometheus.Counter
	records                prometheus.Counter
	recordFailures         prometheus.Counter
	droppedRecords         prometheus.Counter
	disabledTenantRecords  prometheus.Counter
	expiredEntries         prometheus.Counter
	compressedSizeEstimate prometheus.Gauge
	bufferedRecords        prometheus.Gauge
	bufferedStreams        prometheus.Gauge

	flushWaitSeconds prometheus.Counter
}

func newMetrics(r prometheus.Registerer) *metrics {
	return &metrics{
		lastOffset: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_last_offset",
			Help: "The last consumed offset.",
		}),
		consumptionLag: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_consumption_lag_seconds",
			Help: "The time difference between the last consumed offset and the current time in seconds.",
		}),
		receivedBytes: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_received_bytes_total",
			Help: "The sum of bytes in all Kafka records.",
		}),
		discardedBytes: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_discarded_bytes_total",
			Help: "The sum of discarded bytes from corrupted or unprocessable Kafka records.",
		}),
		records: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_records_total",
			Help: "Total number of records received.",
		}),
		recordFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_record_failures_total",
			Help: "Total number of records that failed to be processed.",
		}),
		droppedRecords: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_toc_watermark_dropped_records_total",
			Help: "Total number of records that the builder dropped because the ToC of their tenant and window already holds them. A record that spans several windows counts once for each window it dropped.",
		}),
		disabledTenantRecords: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_disabled_tenant_records_total",
			Help: "Total number of records that the builder dropped because their tenant has the dataobj-builder disabled.",
		}),
		expiredEntries: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_expired_entries_total",
			Help: "Total number of log entries that the builder dropped because they are older than the retention period of their tenant plus a buffer of one hour. The builder logs the count of each tenant when it flushes.",
		}),
		compressedSizeEstimate: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_size_estimate_bytes",
			Help: "Current estimated compressed size in bytes of the builders for the next data objects. The gauge drops to zero when the flush loop takes the builders.",
		}),
		bufferedRecords: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_buffered_records",
			Help: "Current number of records that the builders for the next data objects hold and have not encoded. The gauge drops to zero when the flush loop takes the builders.",
		}),
		bufferedStreams: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_buffered_streams",
			Help: "Current number of streams that the builders for the next data objects hold. The gauge drops to zero when the flush loop takes the builders.",
		}),
		flushWaitSeconds: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_flush_wait_seconds_total",
			Help: "Total time in seconds that the processor waited for the previous flush to end before it started the next flush. The processor appends no records while it waits.",
		}),
	}
}

func (m *metrics) setLastOffset(offset int64) {
	m.lastOffset.Set(float64(offset))
}

func (m *metrics) setConsumptionLag(d time.Duration) {
	secs := float64(d.Seconds())
	m.consumptionLag.Set(secs)
}

// requiredReplicasMetrics are the metrics of a requiredReplicasReporter.
type requiredReplicasMetrics struct {
	// requiredReplicas has no labels. It is a vector because a vector exports
	// no series until the first Set, so a restart never exports a false 0.
	requiredReplicas *prometheus.GaugeVec
	lastRefresh      prometheus.Gauge
	refreshDuration  *prometheus.HistogramVec
}

func newRequiredReplicasMetrics(reg prometheus.Registerer) *requiredReplicasMetrics {
	m := &requiredReplicasMetrics{
		requiredReplicas: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_required_replicas",
			Help: "The number of builder replicas needed to consume every partition with unread records: the highest such partition plus 1, or 1 if there is none. The value stays the same while refreshes fail.",
		}, nil),
		lastRefresh: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_builder_required_replicas_last_refresh_timestamp_seconds",
			Help: "The Unix time of the last successful refresh of loki_dataobj_builder_required_replicas.",
		}),
		refreshDuration: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "loki_dataobj_builder_required_replicas_refresh_duration_seconds",
			Help:                            "Time taken to read the offsets of every partition and refresh loki_dataobj_builder_required_replicas.",
			Buckets:                         prometheus.DefBuckets,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}, []string{"result"}),
	}

	// Report the results from the start, so that a rate over failures reads
	// as zero rather than going missing until the first one happens.
	m.refreshDuration.WithLabelValues(resultOK)
	m.refreshDuration.WithLabelValues(resultError)
	m.refreshDuration.WithLabelValues(resultCancelled)
	return m
}
