package metadata

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Values of the operation label of the errors counter.
const (
	operationFetch = "fetch"
	operationStore = "store"
)

var (
	kinds      = []string{KindLogsCache, KindIndexCache, KindTOCCache}
	operations = []string{operationFetch, operationStore}
)

// CacheMetrics holds the counters that the Caches on one registry share. Each Cache counts under
// its own kind.
type CacheMetrics struct {
	hits   *prometheus.CounterVec
	misses *prometheus.CounterVec
	errors *prometheus.CounterVec
}

// NewCacheMetrics registers the counters of the Caches on reg. reg may be nil. Create it once for
// each registry, because it registers counters.
func NewCacheMetrics(reg prometheus.Registerer) *CacheMetrics {
	m := &CacheMetrics{
		hits: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_metadata_cache_hits_total",
			Help: "Lookups of the metadata cache of data objects that found an entry that the call accepted. Concurrent calls for one key share one lookup. A call that waits for the lookup of another in-flight call for the same key counts nothing.",
		}, []string{"kind"}),
		misses: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_metadata_cache_misses_total",
			Help: "Lookups of the metadata cache of data objects that found no entry, or an entry that the call rejected. Each of these lookups starts a load from object storage. Concurrent calls for one key share one lookup and one load. A call that waits for the lookup of another in-flight call for the same key counts nothing. A cache fetch error counts in the errors metric, not here.",
		}, []string{"kind"}),
		errors: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_metadata_cache_errors_total",
			Help: "Errors of the metadata cache of data objects, by operation (fetch, store). A lookup that exceeds its time limit counts as a fetch error. Concurrent calls for one key share one lookup and one load, so an error counts once.",
		}, []string{"kind", "operation"}),
	}

	// Pre-create the series of every kind and operation so a healthy process still exposes a zero
	// series for each; a metric that only appears on the first error is indistinguishable from a
	// scrape gap.
	for _, kind := range kinds {
		m.hits.WithLabelValues(kind)
		m.misses.WithLabelValues(kind)
		for _, operation := range operations {
			m.errors.WithLabelValues(kind, operation)
		}
	}

	return m
}
