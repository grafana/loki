package metastore

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"

	utillog "github.com/grafana/loki/v3/pkg/util/log"
)

// Values of the outcome label of the bloom sections metric.
const (
	sectionOutcomeCandidate = "candidate"
	sectionOutcomePruned    = "pruned"
)

// Values of the kind label of the admission sections metric.
const (
	admissionKindBloomRow     = "bloom_row"
	admissionKindBloomHit     = "bloom_hit"
	admissionKindLabelNameHit = "label_name_hit"
)

// Values of the reader label of the index downloaded bytes metric.
const (
	readerLabelNames = "label_names"
	readerBloom      = "bloom"
)

// bloomLookupMetrics reports what the bloom lookup of the metastore gateway measures. It has two
// sets of metrics.
//
// The run lookup metrics describe one call of [ObjectMetastore.SectionsFromIndexRun] with at least
// one equality predicate. They have a mode label. Its value is the bloom lookup mode of the
// request: current, skip or lazy.
//
// The admission load metrics describe one load of a predicate admission. A load happens when the
// sections resolver cache has no admission for the index run and the predicate, or when the cache
// is off. They have a mode label too. Its value is the mode of the request that started the load,
// which is current or lazy. The skip mode loads no admission. The histograms of the layout of the
// index objects have no label.
type bloomLookupMetrics struct {
	runLookups        *prometheus.CounterVec
	sections          *prometheus.CounterVec
	predicateOutcomes *prometheus.CounterVec
	runLookupSeconds  *prometheus.HistogramVec

	admissionLoads    *prometheus.CounterVec
	admissionSections *prometheus.CounterVec
	downloadedBytes   *prometheus.CounterVec
	phaseSeconds      *prometheus.HistogramVec

	indexObjects      prometheus.Histogram
	bloomSectionBytes prometheus.Histogram
	bloomFilterPages  prometheus.Histogram
	bloomNamePages    prometheus.Histogram
}

func newBloomLookupMetrics() *bloomLookupMetrics {
	nativeHistogram := func(name, help string) prometheus.Histogram {
		return prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            name,
			Help:                            help,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		})
	}

	metrics := &bloomLookupMetrics{
		runLookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_bloom_run_lookups_total",
			Help: "Calls of SectionsFromIndexRun with an equality predicate that return no error. pruned=true counts the calls where the bloom lookup removed a logs section that the time window alone would keep.",
		}, []string{"mode", "pruned"}),
		sections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_bloom_sections_total",
			Help: "Logs sections of the calls of SectionsFromIndexRun with an equality predicate that return no error. A logs section counts once for each call. A candidate is a logs section that passes the stream matchers in the shard buckets of the request. A pruned logs section is a candidate that the bloom lookup removes and that the time window alone would keep.",
		}, []string{"mode", "outcome"}),
		predicateOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_bloom_predicate_outcomes_total",
			Help: "Outcome of each equality predicate for each candidate logs section, in the calls of SectionsFromIndexRun that return no error. stream_label: the name is a stream label of the logs section, so no filter judges it. pass: the filter may hold the value. fail: the logs section has no filter that may hold the value, and the admission cannot tell why. no_row: the logs section has no bloom row for the column. filter_negative: the filter rejects the value. no_row and filter_negative need an admission that a load in the lazy mode made. skipped (mode=skip only): the mode loads no admission.",
		}, []string{"mode", "outcome"}),
		runLookupSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "loki_metastore_bloom_run_lookup_seconds",
			Help:                            "Time of the calls of SectionsFromIndexRun with an equality predicate that return no error. The time includes the wait for the sections resolver cache.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"mode"}),

		admissionLoads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_bloom_admission_loads_total",
			Help: "Loads of a predicate admission that end with no error. A load reads the bloom rows and the label names of one equality predicate in the index objects of one index run.",
		}, []string{"mode"}),
		admissionSections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_bloom_admission_sections_total",
			Help: "Logs sections in the predicate admissions that the loads made, by kind. bloom_hit: the filter of the logs section may hold the value. label_name_hit: the name is a stream label of the logs section. bloom_row (mode=lazy only): the logs section has a bloom row for the name, whatever the result of the test.",
		}, []string{"mode", "kind"}),
		downloadedBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_index_downloaded_bytes_total",
			Help: "Stored bytes of the pages that the loads of predicate admissions download from the index objects. reader=label_names counts the label names reader, which lists the predicate names that are stream labels. reader=bloom counts the bloom reader.",
		}, []string{"mode", "reader"}),
		phaseSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "loki_metastore_bloom_phase_seconds",
			Help:                            "Time of each phase of a load of a predicate admission. open_index opens the index objects and their postings sections. open_label_names holds the longest time that one postings section took to open its label names reader. open_bloom holds the longest time that one section took to open its bloom reader. In mode=current the bloom reader downloads its pages in open_bloom. In mode=lazy it downloads them in scan. scan reads the bloom rows and the label names.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"mode", "phase"}),

		indexObjects:      nativeHistogram("loki_metastore_bloom_index_objects", "Number of index objects that a load of a predicate admission opens. The histogram has one observation for each load."),
		bloomSectionBytes: nativeHistogram("loki_metastore_bloom_section_bytes", "Stored size of the filter column of a postings section with bloom rows. A load of a predicate admission observes it for each such section of the index objects that it opens. The column uses no page compression."),
		bloomFilterPages:  nativeHistogram("loki_metastore_bloom_filter_pages", "Number of pages of the filter column of a postings section with bloom rows. A load of a predicate admission observes it for each such section of the index objects that it opens."),
		bloomNamePages:    nativeHistogram("loki_metastore_bloom_name_pages", "Number of pages of the name column of a postings section with bloom rows. A load of a predicate admission observes it for each such section of the index objects that it opens. A section with few name pages prunes its bloom rows by name coarsely."),
	}

	// Report every series from the start, so that a rate reads as zero and not as a missing series.
	for mode := range bloomLookupModeCount {
		name := mode.String()
		for _, pruned := range []bool{false, true} {
			metrics.runLookups.WithLabelValues(name, strconv.FormatBool(pruned))
		}
		for _, outcome := range []string{sectionOutcomeCandidate, sectionOutcomePruned} {
			metrics.sections.WithLabelValues(name, outcome)
		}
		for outcome := range predicateOutcomeCount {
			metrics.predicateOutcomes.WithLabelValues(name, outcome.String())
		}
		metrics.runLookupSeconds.WithLabelValues(name)

		// The skip mode loads no admission.
		if mode == bloomLookupSkip {
			continue
		}
		metrics.admissionLoads.WithLabelValues(name)
		for _, kind := range []string{admissionKindBloomRow, admissionKindBloomHit, admissionKindLabelNameHit} {
			metrics.admissionSections.WithLabelValues(name, kind)
		}
		for _, reader := range []string{readerLabelNames, readerBloom} {
			metrics.downloadedBytes.WithLabelValues(name, reader)
		}
		for phase := range bloomPhaseCount {
			metrics.phaseSeconds.WithLabelValues(name, phase.String())
		}
	}
	return metrics
}

func (m *bloomLookupMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.runLookups,
		m.sections,
		m.predicateOutcomes,
		m.runLookupSeconds,
		m.admissionLoads,
		m.admissionSections,
		m.downloadedBytes,
		m.phaseSeconds,
		m.indexObjects,
		m.bloomSectionBytes,
		m.bloomFilterPages,
		m.bloomNamePages,
	}
}

// observeRunLookup reports the stats of the lookup of one index run. It ignores stats with no
// equality predicate.
func (m *bloomLookupMetrics) observeRunLookup(mode bloomLookupMode, stats *runLookupStats, duration time.Duration) {
	if stats.equalPredicates == 0 {
		return
	}
	name := mode.String()

	m.runLookups.WithLabelValues(name, strconv.FormatBool(stats.prunedSections() > 0)).Inc()
	m.runLookupSeconds.WithLabelValues(name).Observe(duration.Seconds())

	m.sections.WithLabelValues(name, sectionOutcomeCandidate).Add(float64(stats.candidateSections))
	m.sections.WithLabelValues(name, sectionOutcomePruned).Add(float64(stats.prunedSections()))
	for outcome := range predicateOutcomeCount {
		m.predicateOutcomes.WithLabelValues(name, outcome.String()).Add(float64(stats.outcomes[outcome]))
	}
}

// observeAdmissionLoad reports the stats of one load of a predicate admission.
func (m *bloomLookupMetrics) observeAdmissionLoad(stats *admissionLoadStats) {
	name := stats.mode.String()

	m.admissionLoads.WithLabelValues(name).Inc()
	m.admissionSections.WithLabelValues(name, admissionKindBloomHit).Add(float64(stats.bloomHitSections))
	m.admissionSections.WithLabelValues(name, admissionKindLabelNameHit).Add(float64(stats.labelNameHitSections))
	m.admissionSections.WithLabelValues(name, admissionKindBloomRow).Add(float64(stats.bloomRowSections))

	m.downloadedBytes.WithLabelValues(name, readerLabelNames).Add(float64(stats.labelNamesBytes))
	m.downloadedBytes.WithLabelValues(name, readerBloom).Add(float64(stats.bloomBytes))

	for phase := range bloomPhaseCount {
		m.phaseSeconds.WithLabelValues(name, phase.String()).Observe(stats.phases[phase].Seconds())
	}

	m.indexObjects.Observe(float64(stats.indexObjects))
	for _, section := range stats.bloomSections {
		m.bloomSectionBytes.Observe(float64(section.FilterBytes))
		m.bloomFilterPages.Observe(float64(section.FilterPages))
		m.bloomNamePages.Observe(float64(section.NamePages))
	}
}

// reportRunLookup reports the bloom lookup of one call of [ObjectMetastore.SectionsFromIndexRun]
// that returned no error. It reports to the metrics, and to the log when the request has a
// bloom-mode tag. It reports nothing for a request with no equality predicate.
//
// matches and admissions are what the call read. admissions holds one admission for each equality
// predicate, or none in the skip mode.
//
// It reports nothing and writes an error line when the stats break an invariant. A bug in the code
// that fills the stats must not fail a request.
func (m *ObjectMetastore) reportRunLookup(ctx context.Context, lookup bloomLookupRequest, req SectionsRequest, matches *bucketedSelectorSectionMatches, admissions predicateAdmissions, duration time.Duration) {
	predicates := equalNonEmptyPredicates(req.Predicates)
	if len(predicates) == 0 {
		return
	}

	logger := utillog.WithContext(ctx, m.logger)
	stats := matches.measureLookup(lookup.mode, admissions, len(predicates), req.StreamHashRange, newRequestTimeWindow(req.Start, req.End))
	if err := stats.validate(lookup.mode); err != nil {
		level.Error(logger).Log("msg", "the bloom run lookup stats are inconsistent, so the call does not report them", "mode", lookup.mode, "err", err)
		return
	}
	m.metrics.bloomLookup.observeRunLookup(lookup.mode, &stats, duration)

	if lookup.tagged {
		logRunLookup(logger, lookup, &stats, equalityPredicateNames(predicates), duration)
	}
}

// reportAdmissionLoad reports one load of a predicate admission that ended with no error. It
// reports to the metrics, and to the log when the request that started the load has a bloom-mode
// tag.
//
// It reports nothing and writes an error line when the stats break an invariant.
func (m *ObjectMetastore) reportAdmissionLoad(ctx context.Context, lookup bloomLookupRequest, predicate *labels.Matcher, stats *admissionLoadStats) {
	logger := utillog.WithContext(ctx, m.logger)
	if err := stats.validate(); err != nil {
		level.Error(logger).Log("msg", "the bloom admission load stats are inconsistent, so the load does not report them", "mode", stats.mode, "err", err)
		return
	}
	m.metrics.bloomLookup.observeAdmissionLoad(stats)

	if lookup.tagged {
		logAdmissionLoad(logger, lookup, stats, predicate.Name)
	}
}

// logRunLookup writes one line with the stats of the lookup of one index run.
//
// The line holds the names of the predicates and no value of a predicate or of a matcher. It also
// carries the fields of logger.
func logRunLookup(logger log.Logger, lookup bloomLookupRequest, stats *runLookupStats, predicateNames []string, duration time.Duration) {
	keyvals := []any{
		"msg", "bloom run lookup stats",
		"mode", lookup.mode.String(),
		"query_tags", lookup.queryTags,
		"predicates", strings.Join(predicateNames, ","),
		"duration", duration,
		"candidate_sections", stats.candidateSections,
		"kept_sections", stats.keptSections,
		"pruned_sections", stats.prunedSections(),
	}
	for outcome := range predicateOutcomeCount {
		keyvals = append(keyvals, "outcome_"+outcome.String(), stats.outcomes[outcome])
	}
	_ = level.Info(logger).Log(keyvals...)
}

// logAdmissionLoad writes one line with the stats of one load of a predicate admission.
//
// The line holds the name of the predicate and no value of it. It carries the fields of logger.
// The query tags are the tags of the request that started the load. The other requests that wait
// for the load share its result.
//
// Only the lazy mode fills bloom_rows, bloom_filter_bytes, max_filter_bytes and bloom_row_sections.
// They stay at zero in the current mode.
func logAdmissionLoad(logger log.Logger, lookup bloomLookupRequest, stats *admissionLoadStats, predicateName string) {
	var sectionBytes, filterPages, namePages int64
	for _, section := range stats.bloomSections {
		sectionBytes += section.FilterBytes
		filterPages += section.FilterPages
		namePages += section.NamePages
	}

	keyvals := []any{
		"msg", "bloom admission load stats",
		"mode", stats.mode.String(),
		"query_tags", lookup.queryTags,
		"predicate", predicateName,
		"index_objects", stats.indexObjects,
		"postings_sections", stats.postingsSections,
		"bloom_sections", len(stats.bloomSections),
		"bloom_section_bytes", sectionBytes,
		"bloom_filter_pages", filterPages,
		"bloom_name_pages", namePages,
		"index_label_names_bytes", stats.labelNamesBytes,
		"index_bloom_bytes", stats.bloomBytes,
		"bloom_rows", stats.bloomRows,
		"bloom_filter_bytes", stats.filterBytes,
		"max_filter_bytes", stats.maxFilterBytes,
		"bloom_hit_sections", stats.bloomHitSections,
		"label_name_hit_sections", stats.labelNameHitSections,
		"bloom_row_sections", stats.bloomRowSections,
	}
	for phase := range bloomPhaseCount {
		keyvals = append(keyvals, "phase_"+phase.String(), stats.phases[phase])
	}
	_ = level.Info(logger).Log(keyvals...)
}
