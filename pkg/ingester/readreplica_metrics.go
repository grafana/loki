package ingester

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/util/constants"
)

// Where a read replica starts consuming its partition from, for
// startOffsetSource.
const (
	startOffsetFromTime = "time"
)

type readReplicaMetrics struct {
	chunksClosed      *prometheus.CounterVec
	chunksEvicted     prometheus.Counter
	sweepDuration     prometheus.Histogram
	startOffsetSource *prometheus.CounterVec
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
		sweepDuration: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_sweep_duration_seconds",
			Help:      "How long the read replica takes to close and evict the chunks of all its streams.",
			Buckets:   prometheus.ExponentialBuckets(0.01, 4, 8),
		}),
		startOffsetSource: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "read_replica_start_offset_source_total",
			Help:      "Total number of times the read replica started consuming its partition, by what decided the offset: time, the first record of the retain period.",
		}, []string{"source"}),
	}
}
