package metastore

import (
	"context"
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// Values of the diverged label of the duplicate sections metric.
const (
	divergedFalse = "false"
	divergedTrue  = "true"
)

// Values of the result label of the get indexes duration metric.
const (
	resultSuccess          = "success"
	resultError            = "error"
	resultCanceled         = "canceled"
	resultDeadlineExceeded = "deadline_exceeded"
)

func getIndexesResult(err error) string {
	switch {
	case err == nil:
		return resultSuccess
	case errors.Is(err, context.Canceled):
		return resultCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return resultDeadlineExceeded
	default:
		return resultError
	}
}

type ObjectMetastoreMetrics struct {
	getIndexesTotalDuration            *prometheus.HistogramVec
	indexObjectsTotal                  prometheus.Histogram
	streamFilterSections               prometheus.Histogram
	resolvedSectionsTotalDuration      prometheus.Histogram
	resolvedSectionsFirstIndexDuration prometheus.Histogram
	resolvedSectionsTotal              prometheus.Histogram
	resolvedSectionsRatio              prometheus.Histogram

	indexReadRowsPerObject    prometheus.Histogram
	resolvedSectionsPerObject prometheus.Histogram
	skippedIndexObjects       prometheus.Histogram
	duplicateSectionsTotal    *prometheus.CounterVec

	nestedDuplicateSectionsTotal prometheus.Counter
}

func NewObjectMetastoreMetrics(reg prometheus.Registerer) *ObjectMetastoreMetrics {
	metrics := &ObjectMetastoreMetrics{
		getIndexesTotalDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "loki_metastore_get_indexes_duration_seconds",
			Help:                            "Time taken to list the index objects for a Metastore query window in seconds",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}, []string{"result"}),
		indexObjectsTotal: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_index_objects_total",
			Help:                            "Total number of objects to be searched for a Metastore query",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		streamFilterSections: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_stream_filter_sections_total",
			Help:                            "Total number of sections resolved for a Metastore query when listing sections from stream matchers",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		resolvedSectionsTotalDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_resolved_sections_total_duration_seconds",
			Help:                            "Total time taken to resolve sections for a Metastore query, from the start of the resolution to the end of its last index read. It counts only resolutions that succeed and read at least one index object",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		resolvedSectionsFirstIndexDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_resolved_sections_first_index_duration_seconds",
			Help:                            "Time from the start of a section resolution to the sections of its first index object",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		resolvedSectionsTotal: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_resolved_sections_total",
			Help:                            "Total number of sections resolved for a Metastore query",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		resolvedSectionsRatio: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_resolved_sections_ratio",
			Help:                            "Ratio of sections resolved for a Metastore query between stream filters and then intersecting with section estimates",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		indexReadRowsPerObject: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_index_read_rows_per_object",
			Help:                            "Number of index rows read while resolving a single index run. An index object of no run is a run of its own",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		resolvedSectionsPerObject: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_resolved_sections_per_object",
			Help:                            "Number of sections resolved from a single index run. An index object of no run is a run of its own",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		skippedIndexObjects: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_metastore_skipped_index_objects",
			Help:                            "Number of index objects that a Metastore query skips, because their posting key range holds no label that the query reads",
			Buckets:                         nil,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
		duplicateSectionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_duplicate_sections_total",
			Help: "Total number of duplicate sections found when more than one index object describes the same section. A section in N index objects counts N-1 with diverged=false. The copies of a diverged section disagree on the row count or the size, or list different streams that no cache subset explains. That fails the section lookup at the first one, so diverged=true counts at most one for each lookup",
		}, []string{"diverged"}),
		nestedDuplicateSectionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "loki_metastore_nested_duplicate_sections_total",
			Help: "Total number of duplicate sections that the deduplicator accepted although the copies list different streams. The copy from the cache of the resolver component lists a subset of the streams of the other copy. That is correct for a request with a time window, but a real gap in an index object looks the same",
		}),
	}

	// Report both outcomes from the start, so that a rate over diverged duplicates reads as
	// zero rather than going missing until the first one happens.
	metrics.duplicateSectionsTotal.WithLabelValues(divergedFalse)
	metrics.duplicateSectionsTotal.WithLabelValues(divergedTrue)

	for _, result := range []string{resultSuccess, resultError, resultCanceled, resultDeadlineExceeded} {
		metrics.getIndexesTotalDuration.WithLabelValues(result)
	}

	metrics.register(reg)

	return metrics
}

func (p *ObjectMetastoreMetrics) register(reg prometheus.Registerer) {
	if reg == nil {
		return
	}

	collectors := []prometheus.Collector{
		p.getIndexesTotalDuration,
		p.indexObjectsTotal,
		p.streamFilterSections,
		p.resolvedSectionsTotalDuration,
		p.resolvedSectionsFirstIndexDuration,
		p.resolvedSectionsTotal,
		p.resolvedSectionsRatio,
		p.indexReadRowsPerObject,
		p.resolvedSectionsPerObject,
		p.skippedIndexObjects,
		p.duplicateSectionsTotal,
		p.nestedDuplicateSectionsTotal,
	}

	for _, collector := range collectors {
		if err := reg.Register(collector); err != nil {
			if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
				panic(err)
			}
		}
	}
}
