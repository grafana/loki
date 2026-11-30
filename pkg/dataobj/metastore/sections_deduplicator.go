package metastore

import (
	"context"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	dslog "github.com/grafana/dskit/log"

	utillog "github.com/grafana/loki/v3/pkg/util/log"
)

const (
	// duplicatesLogsPerSecond and duplicatesLogsBurst set the rate limit of the duplicate
	// sections logger.
	duplicatesLogsPerSecond = 1
	duplicatesLogsBurst     = 5
)

// sectionsDeduplicator keeps the first descriptor of each section, unchanged, and drops the later
// copies.
//
// Two index objects can describe the same section, for example when the builder indexes one log
// object twice after a failed flush. Both index the same log object, so they must agree on the
// section. The deduplicator returns an error when a later copy disagrees with the first one.
//
// A copy from the cache of the resolver component and a copy from a read without the cache can list
// different streams for one section, and both are correct. The cache evaluates each shard bucket
// alone, so it can list fewer streams. A read without the cache evaluates the rows of the whole
// range together.
//
// So two copies agree when exactly one comes from the cache and its streams are a subset of the
// streams of the other copy. Two copies of the same kind must list the same streams.
//
// The deduplicator keeps the first copy. It counts each accepted pair that lists different streams,
// and logs it within the rate limit. A real gap in the index object behind the copy from the cache
// looks the same as the valid difference, so the query can miss a stream when that copy comes first.
// The counter and the log are the only signal.
//
// A sectionsDeduplicator is not safe for concurrent use.
type sectionsDeduplicator struct {
	logger  log.Logger
	metrics *ObjectMetastoreMetrics

	// duplicatesLogger limits the logs of the copies that the deduplicator drops, identical or nested.
	// One query can find thousands of them. The limit covers one deduplicator, so one resolution.
	duplicatesLogger log.Logger

	seen map[SectionKey]DataobjSectionDescriptorWithIndex
}

func newSectionsDeduplicator(logger log.Logger, metrics *ObjectMetastoreMetrics) *sectionsDeduplicator {
	return &sectionsDeduplicator{
		logger:           logger,
		duplicatesLogger: dslog.NewRateLimitedLogger(logger, duplicatesLogsPerSecond, duplicatesLogsBurst, nil),
		metrics:          metrics,
		seen:             make(map[SectionKey]DataobjSectionDescriptorWithIndex),
	}
}

// deduplicate returns the sections that the deduplicator has not seen yet, in input order, and
// records them as seen. It returns a new slice that holds the same descriptors.
//
// Each section carries the description of the index run that listed it. deduplicate uses it in log
// lines.
//
// A diverged copy makes deduplicate return an error and no sections. deduplicate has already
// recorded the sections before that copy, so the caller must not call it again after an error.
func (d *sectionsDeduplicator) deduplicate(ctx context.Context, sections []DataobjSectionDescriptorWithIndex) ([]*DataobjSectionDescriptor, error) {
	kept := make([]*DataobjSectionDescriptor, 0, len(sections))

	for _, section := range sections {
		first, ok := d.seen[section.SectionKey]
		if !ok {
			d.seen[section.SectionKey] = section
			kept = append(kept, section.DataobjSectionDescriptor)
			continue
		}

		if !d.agree(first, section) {
			d.metrics.duplicateSectionsTotal.WithLabelValues(divergedTrue).Inc()

			// This log carries the details the error lacks. It does not use duplicatesLogger,
			// because each failed query logs once and the limit could drop it.
			level.Error(utillog.WithContext(ctx, d.logger)).Log(
				"msg", errDifferentSectionStatistics.Error(),
				"object", first.ObjectPath,
				"section", first.SectionIdx,
				"first_index", first.IndexRun,
				"second_index", section.IndexRun,
			)
			return nil, errDifferentSectionStatistics
		}

		if !first.sameStreamAndStatistics(section.DataobjSectionDescriptor) {
			// The copies list different streams, and agree accepted that. This is the only place where
			// the deduplicator hides a difference, so it leaves a trace.
			d.metrics.nestedDuplicateSectionsTotal.Inc()
			level.Warn(utillog.WithContext(ctx, d.duplicatesLogger)).Log(
				"msg", "the copies of a section list different streams, and one lists a subset of the other, deduplicating it",
				"object", first.ObjectPath,
				"section", first.SectionIdx,
				"kept_index", first.IndexRun,
				"kept_streams", len(first.StreamIDs),
				"kept_from_cache", first.bucketed,
				"dropped_index", section.IndexRun,
				"dropped_streams", len(section.StreamIDs),
			)
		}

		level.Info(utillog.WithContext(ctx, d.duplicatesLogger)).Log(
			"msg", "the same section was found in multiple index objects, deduplicating it",
			"object", first.ObjectPath,
			"section", first.SectionIdx,
			"kept_index", first.IndexRun,
			"dropped_index", section.IndexRun,
		)
		d.metrics.duplicateSectionsTotal.WithLabelValues(divergedFalse).Inc()
	}

	return kept, nil
}

// agree reports whether other describes the same section as first, the first copy. Two copies agree
// when they list the same streams. They also agree when exactly one copy came from the cache of the
// resolver component, and the streams of that copy are a subset of the streams of the other. In both
// cases the row counts and the sizes must not differ, and a zero value matches any value.
func (d *sectionsDeduplicator) agree(first, other DataobjSectionDescriptorWithIndex) bool {
	if first.sameStreamAndStatistics(other.DataobjSectionDescriptor) {
		return true
	}
	if first.bucketed == other.bucketed {
		return false
	}

	// The postings flow reports no row count and no size, so it skips a zero value.
	if (first.RowCount != 0 && other.RowCount != 0 && first.RowCount != other.RowCount) ||
		(first.Size != 0 && other.Size != 0 && first.Size != other.Size) {
		return false
	}

	cached, local := first, other
	if other.bucketed {
		cached, local = other, first
	}
	return isSubsetOf(sortedIDs(cached.StreamIDs), sortedIDs(local.StreamIDs))
}

// isSubsetOf reports whether every ID of subset is in set. Both slices must be in ascending order.
func isSubsetOf(subset, set []int64) bool {
	i := 0
	for _, id := range subset {
		for i < len(set) && set[i] < id {
			i++
		}
		if i == len(set) || set[i] != id {
			return false
		}
	}
	return true
}
