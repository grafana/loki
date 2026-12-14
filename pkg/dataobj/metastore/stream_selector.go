package metastore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// errNoNonFilterMatcher is the error of a stream selector that holds only filters. A filter also
// matches the streams that lack its label, and the postings cannot list those streams.
var errNoNonFilterMatcher = errors.New("stream selector requires at least one non-filter matcher")

// SectionStreams holds the matching streams within one logs section
type SectionStreams struct {
	Section      postings.SectionRef
	StreamBitmap memory.Bitmap // bit i set => stream i matches
	MinTimestamp int64         // unix nanos; 0 means unknown
	MaxTimestamp int64         // unix nanos; 0 means unknown
}

// streamSelector evaluates a LogQL stream selector against one or more postings sections.
//
// A stream selector is a list of selectors, which are label matchers. As LogQL does, the code
// splits them into filters and matchers. A filter matches the empty value, so it also matches the
// streams that lack its label: env!="dev" is a filter. A matcher is any other selector. It selects
// the streams that have its label with a matching value. A filter is not a LogQL label filter.
//
// The streamSelector reads the label rows of the matchers and the filters, and the answers to the
// equality predicates, via postings.Scanner. It does not depend on the time window of a request:
// [streamSelector.selectStreams] takes the time window.
//
// A streamSelector works in one of two modes:
//
//   - An unbucketed stream selector reads the label rows that overlap an optional shard bucket
//     range. [streamSelector.scanUnbucketedRows] accepts only it.
//   - A bucketed stream selector reads every label row with its shard bucket span.
//     [streamSelector.scanBucketedRows] accepts only it.
//
// A stream selector with no selectors reads no label row. It still reads the answers to its
// equality predicates. [newPredicateAdmissionsStreamSelector] returns one that reads nothing else.
// [streamSelector.selectStreams], [streamSelector.scanUnbucketedRows] and
// [streamSelector.scanBucketedRows] return an error on it.
//
// Each scan reads the label rows or the predicate admissions once. A second scan returns an error.
// A scan with nothing to read is the exception. That is the label row scan without selectors, and
// the admission scan without equality predicates. Close and open the stream selector to scan again.
type streamSelector struct {
	// selectors are the filters and the matchers of the stream selector.
	selectors []*labels.Matcher
	// equalNonEmptyPredicates holds the equality predicates of the request that can
	// prune a section.
	equalNonEmptyPredicates []*labels.Matcher

	// bucketRange prunes the label rows to read. A nil range reads every label row. A bucketed
	// stream selector has no shard bucket range.
	bucketRange *postings.ShardBucketRange

	// bucketed selects the bucketed mode. The readers then read the shard bucket span of the label
	// rows.
	bucketed bool

	// admissionsOnly selects a stream selector that reads the predicate admissions and nothing
	// else. Every scan of the label rows returns an error on it.
	admissionsOnly bool

	// bloomRead selects how the readers read the bloom rows. Set it before open. The zero value is
	// [postings.BloomReadEager].
	bloomRead postings.BloomReadMode

	compiledMatchers []postings.CompiledMatcher
	compiledFilters  []postings.CompiledMatcher
	scanners         []*postings.Scanner
	stats            *statsTracker
	opened           bool

	// rowsScanned is true after a scan of the label rows starts. admissionsScanned is the same for
	// the predicate admissions. Each stays true when its scan fails. A scan consumes the readers of
	// the scanners, so a second scan would give an incomplete answer and no error. close resets both.
	rowsScanned, admissionsScanned bool

	// measured holds what the readers and the scan of the predicate admissions measured. It is
	// complete after scanPredicateAdmissions.
	measured admissionScanStats
}

// newUnbucketedStreamSelector returns an unbucketed streamSelector. A nil bucketRange reads every
// label row. [streamSelector.scanUnbucketedRows] accepts only such a stream selector.
func newUnbucketedStreamSelector(selectors, predicates []*labels.Matcher, bucketRange *postings.ShardBucketRange) *streamSelector {
	return &streamSelector{selectors: selectors, equalNonEmptyPredicates: equalNonEmptyPredicates(predicates), bucketRange: bucketRange}
}

// newBucketedStreamSelector returns a bucketed streamSelector. It has no shard bucket range, and its
// readers project the shard bucket span of the label rows. [streamSelector.scanBucketedRows]
// accepts only such a stream selector.
func newBucketedStreamSelector(selectors, predicates []*labels.Matcher) *streamSelector {
	return &streamSelector{selectors: selectors, equalNonEmptyPredicates: equalNonEmptyPredicates(predicates), bucketed: true}
}

// newPredicateAdmissionsStreamSelector returns a stream selector without selectors. It reads only
// the answer of the postings sections to predicate, so only
// [streamSelector.scanPredicateAdmissions] returns something. The other scans return an error. The
// function panics when predicate is not an equality predicate with a non-empty value.
func newPredicateAdmissionsStreamSelector(predicate *labels.Matcher) *streamSelector {
	predicates := equalNonEmptyPredicates([]*labels.Matcher{predicate})
	if len(predicates) == 0 {
		panic(fmt.Sprintf("predicate admissions stream selector needs an equality predicate with a non-empty value, got %s", predicate))
	}
	return &streamSelector{equalNonEmptyPredicates: predicates, admissionsOnly: true}
}

// open creates and opens the readers of each postings section. It does nothing when the stream
// selector is open already. A stream selector with no selectors and no equality predicate opens no
// reader.
//
// It returns an error for a postings section with an invalid shard bucket span column. A span
// column is invalid when it is missing. It is also invalid when it does not hold one value for each
// label row. A section without label rows is always valid.
//
// A bucketed stream selector reads the span columns. An unbucketed one reads them when it has a
// shard bucket range. A stream selector that does not read them accepts any section.
func (s *streamSelector) open(ctx context.Context, sections []*postings.Section, maxConcurrency int) error {
	if s.opened {
		return nil
	}
	if len(s.selectors) == 0 && len(s.equalNonEmptyPredicates) == 0 {
		s.opened = true
		return nil
	}

	if len(s.selectors) > 0 {
		filters, matchers := s.splitFiltersAndMatchers()
		if len(matchers) == 0 {
			return errNoNonFilterMatcher
		}

		var err error
		s.compiledMatchers, err = compileAll(matchers)
		if err != nil {
			return err
		}
		s.compiledFilters, err = compileAll(filters)
		if err != nil {
			return err
		}
	}

	s.stats = newStatsTracker(len(sections))
	s.scanners = make([]*postings.Scanner, len(sections))

	labelStats := make([]*sectionStatsTracker, len(sections))
	namesStats := make([]*sectionStatsTracker, len(sections))
	bloomStats := make([]*sectionStatsTracker, len(sections))
	for i := range sections {
		labelStats[i] = s.stats.SectionLabelTracker(i)
		namesStats[i] = s.stats.SectionNamesTracker(i)
		bloomStats[i] = s.stats.SectionBloomTracker(i)
	}

	// Each goroutine writes the open durations of its own section, so they need no lock.
	otherOpen := make([]time.Duration, len(sections))
	bloomOpen := make([]time.Duration, len(sections))

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrency) // Each ScannerReader opens 4 readers, so share the concurrent limit
	for i, section := range sections {
		g.Go(func() error {
			readers, err := postings.NewScannerReaders(
				section,
				s.compiledMatchers,
				s.compiledFilters,
				s.equalNonEmptyPredicates,
				labelStats[i],
				bloomStats[i],
				s.bucketRange,
				s.bucketed,
				postings.WithBloomReadMode(s.bloomRead),
				postings.WithLabelNamesStats(namesStats[i]),
			)
			if err != nil {
				return wrapErrWithPostingsSection(fmt.Errorf("creating scanner readers: %w", err), section.Ref())
			}

			start := time.Now()
			if err := readers.Open(groupCtx); err != nil {
				return wrapErrWithPostingsSection(fmt.Errorf("opening scanner readers: %w", err), section.Ref())
			}
			bloomOpen[i] = readers.BloomOpenDuration()
			otherOpen[i] = max(0, time.Since(start)-bloomOpen[i])

			s.scanners[i] = postings.NewScanner(section, readers)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		_ = s.close()
		return err
	}

	s.measured.openOtherReaders = longest(otherOpen)
	s.measured.openBloomReader = longest(bloomOpen)
	s.opened = true
	return nil
}

// longest returns the largest duration, or zero when durations is empty.
func longest(durations []time.Duration) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	return slices.Max(durations)
}

func (s *streamSelector) close() error {
	var errs []error
	for _, scanner := range s.scanners {
		if scanner != nil {
			errs = append(errs, scanner.Close())
		}
	}
	s.scanners = nil
	s.opened = false
	s.rowsScanned, s.admissionsScanned = false, false
	return errors.Join(errs...)
}

// selectStreams returns one SectionStreams for each logs section. A section needs at least one
// stream that matches the stream selector between start and end. It also drops the sections that
// the equality predicates exclude. The sections are in the order of their object path and section
// index. The caller owns opening and closing the stream selector.
//
// It returns no section when the stream selector has no selectors. It returns an error when the
// stream selector comes from [newPredicateAdmissionsStreamSelector].
func (s *streamSelector) selectStreams(ctx context.Context, start, end time.Time) ([]SectionStreams, error) {
	// The span only times the selection. The statistics use ctx, not the context of the span, so
	// they go to the region of ctx.
	_, sp := xcap.StartSpan(ctx, tracer, "metastore.streamSelector.selectStreams")
	defer sp.End()

	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if s.admissionsOnly {
		return nil, fmt.Errorf("stream selector not built for an unbucketed scan")
	}
	if len(s.selectors) == 0 {
		return nil, nil
	}

	defer s.stats.Report(ctx)

	rs, err := s.scanUnbucketedRows(ctx)
	if err != nil {
		return nil, err
	}
	admissions, err := s.scanPredicateAdmissions(ctx)
	if err != nil {
		return nil, err
	}

	result := newSelectorResult(rs.selectorMatches(), admissions)
	return result.sectionStreamsInTimeWindow(newRequestTimeWindow(start, end)), nil
}

// scanUnbucketedRows reads the label rows of the matchers and the filters of the stream selector. It
// does not depend on the time window or on the equality predicates.
//
// It returns an error when the stream selector comes from [newBucketedStreamSelector] or from
// [newPredicateAdmissionsStreamSelector]. It returns an error when the stream selector already
// scanned the label rows, even when that scan failed.
func (s *streamSelector) scanUnbucketedRows(ctx context.Context) (*selectorRowScan, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if s.bucketed || s.admissionsOnly {
		return nil, fmt.Errorf("stream selector not built for an unbucketed scan")
	}

	rs := newSelectorRowScan(len(s.compiledMatchers), newSelectorFilters(s.compiledFilters))
	if err := s.scanRows(ctx, rs); err != nil {
		return nil, err
	}
	return rs, nil
}

// scanBucketedRows reads the label rows of the matchers and the filters of the stream selector. It
// returns what they match in each shard bucket of layout.
//
// It returns an error when the stream selector does not come from [newBucketedStreamSelector]. It
// returns an error when the stream selector already scanned the label rows, even when that scan
// failed. It returns [ErrCorruptIndex] when a label row has an invalid shard bucket span.
//
// The layout must be the shard layout of the index objects. With another layout, a hash range
// selects the wrong shard buckets. The scan detects this only when a span does not fit the layout.
func (s *streamSelector) scanBucketedRows(ctx context.Context, layout streams.ShardLayout) (*bucketedSelectorSectionMatches, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if !s.bucketed {
		return nil, fmt.Errorf("stream selector not built for a bucketed scan")
	}

	rs := newBucketedSelectorRowScan(layout, len(s.compiledMatchers), newSelectorFilters(s.compiledFilters))
	if err := s.scanRows(ctx, rs); err != nil {
		return nil, err
	}
	return rs.selectorMatches(), nil
}

// scanRows reads the label rows of the matchers and the filters of the stream selector into rs. It
// does not depend on the time window or on the equality predicates.
func (s *streamSelector) scanRows(ctx context.Context, rs rowScan) error {
	if len(s.compiledMatchers) == 0 {
		return nil
	}
	if s.rowsScanned {
		return fmt.Errorf("stream selector already scanned the label rows")
	}
	s.rowsScanned = true

	for _, scanner := range s.scanners {
		if err := rs.scanMatcherRows(ctx, scanner); err != nil {
			return wrapErrWithPostingsSection(err, scanner.SectionRef())
		}
	}

	// A filter only narrows the sections that the matchers found. Its label rows add nothing when
	// no section has a stream that every matcher matches.
	if len(s.compiledFilters) == 0 || !rs.matchersSelectAnySection() {
		return nil
	}
	for _, scanner := range s.scanners {
		if err := rs.scanFilterRows(ctx, scanner); err != nil {
			return wrapErrWithPostingsSection(err, scanner.SectionRef())
		}
	}
	return nil
}

// wrapErrWithPostingsSection adds the index object and the position in it of the postings section
// with the reference ref to err. The sections that [streamSelector.open] received must have a
// reference.
func wrapErrWithPostingsSection(err error, ref postings.SectionRef) error {
	return fmt.Errorf("index object %s section %d: %w", ref.ObjectPath, ref.SectionIndex, err)
}

// scanPredicateAdmissions reads the answer of the postings sections to each equality predicate of
// the request. It does not depend on the selectors or on the time window.
//
// It returns an error when the stream selector already scanned the predicate admissions, even when
// that scan failed.
func (s *streamSelector) scanPredicateAdmissions(ctx context.Context) (predicateAdmissions, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if len(s.equalNonEmptyPredicates) == 0 {
		return nil, nil
	}
	if s.admissionsScanned {
		return nil, fmt.Errorf("stream selector already scanned the predicate admissions")
	}
	s.admissionsScanned = true

	bloomScans := make([]postings.BloomHitsResult, len(s.scanners))
	predicateLabelNameHits := make([]map[postings.SectionRef]map[string]struct{}, len(s.scanners))
	g, groupCtx := errgroup.WithContext(ctx)
	for i := range s.scanners {
		g.Go(func() (err error) {
			if bloomScans[i], err = s.scanners[i].ScanBloomHits(groupCtx); err != nil {
				return err
			}
			predicateLabelNameHits[i], err = s.scanners[i].PredicateLabelNameHits(groupCtx)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	predicateBloomHits := make([]map[postings.SectionRef]map[postings.PredicateValue]struct{}, len(bloomScans))
	for i, scan := range bloomScans {
		predicateBloomHits[i] = scan.Hits
		s.measured.addBloomScan(scan)
	}
	s.measured.namesBytes, s.measured.bloomBytes = s.stats.downloadedBytes()

	admissions := newPredicateAdmissions(s.equalNonEmptyPredicates, predicateBloomHits, predicateLabelNameHits)
	if s.bloomRead == postings.BloomReadLazy {
		for _, admission := range admissions {
			admission.bloomRowSections = s.measured.rowSectionsOf(admission.predicate.Name)
		}
	}
	return admissions, nil
}

// splitFiltersAndMatchers splits the selectors into filters (they match the empty value, so they
// also match the streams that lack the label) and matchers (they select the streams that have the
// label with a matching value, and seed the result). It mirrors LogQL's
// syntax.SplitFiltersAndMatchers, except that it keeps a `.*` regex as a matcher, where LogQL
// drops it.
func (s *streamSelector) splitFiltersAndMatchers() (filters, matchers []*labels.Matcher) {
	for _, m := range s.selectors {
		if m == nil {
			continue
		}
		if isFilter(m) {
			filters = append(filters, m)
		} else {
			matchers = append(matchers, m)
		}
	}
	return filters, matchers
}

// isFilter reports whether a selector is a filter: one that also matches the streams that lack its
// label name. Like syntax.SplitFiltersAndMatchers, it calls a selector that matches "" a filter.
// The exception is a `.*` regex, which selects every stream and counts as a matcher.
func isFilter(m *labels.Matcher) bool {
	if m.Type == labels.MatchRegexp && m.Value == ".*" {
		return false
	}
	return m.Matches("")
}

// compileAll compiles every selector once for reuse across sections.
func compileAll(matchers []*labels.Matcher) ([]postings.CompiledMatcher, error) {
	out := make([]postings.CompiledMatcher, 0, len(matchers))
	for _, m := range matchers {
		cm, err := postings.CompileMatcher(m)
		if err != nil {
			return nil, err
		}
		out = append(out, cm)
	}
	return out, nil
}

type statsTracker struct {
	bySectionLabelReads map[int]*sectionStatsTracker
	bySectionNamesReads map[int]*sectionStatsTracker
	bySectionBloomReads map[int]*sectionStatsTracker
}

func newStatsTracker(sectionsCount int) *statsTracker {
	return &statsTracker{
		bySectionLabelReads: make(map[int]*sectionStatsTracker, sectionsCount),
		bySectionNamesReads: make(map[int]*sectionStatsTracker, sectionsCount),
		bySectionBloomReads: make(map[int]*sectionStatsTracker, sectionsCount),
	}
}

// SectionNamesTracker returns the tracker of the reader that lists the predicate names that are
// stream labels. Report does not read it, so the xcap statistics of the label readers stay the same.
func (s *statsTracker) SectionNamesTracker(sID int) *sectionStatsTracker {
	st, ok := s.bySectionNamesReads[sID]
	if !ok {
		st = &sectionStatsTracker{}
		s.bySectionNamesReads[sID] = st
	}
	return st
}

func (s *statsTracker) SectionLabelTracker(sID int) *sectionStatsTracker {
	st, ok := s.bySectionLabelReads[sID]
	if !ok {
		st = &sectionStatsTracker{}
		s.bySectionLabelReads[sID] = st
	}
	return st
}

func (s *statsTracker) SectionBloomTracker(sID int) *sectionStatsTracker {
	st, ok := s.bySectionBloomReads[sID]
	if !ok {
		st = &sectionStatsTracker{}
		s.bySectionBloomReads[sID] = st
	}
	return st
}

// downloadedBytes returns the stored page bytes that the readers of the label names and the bloom
// readers downloaded.
func (s *statsTracker) downloadedBytes() (labelNames, bloom int64) {
	for _, st := range s.bySectionNamesReads {
		labelNames += st.downloadedBytes.Load()
	}
	for _, st := range s.bySectionBloomReads {
		bloom += st.downloadedBytes.Load()
	}
	return labelNames, bloom
}

func (s *statsTracker) Report(ctx context.Context) {
	region := xcap.RegionFromContext(ctx)

	// "column_name" column stats
	var (
		labelColumnNameTotalPages    = uint64(0)
		labelColumnNameRelevantPages = uint64(0)
		bloomColumnNameTotalPages    = uint64(0)
		bloomColumnNameRelevantPages = uint64(0)
	)

	for _, st := range s.bySectionLabelReads {
		labelColumnNameTotalPages += st.columnNamePages.Total
		labelColumnNameRelevantPages += st.columnNamePages.Relevant
	}

	for _, st := range s.bySectionBloomReads {
		bloomColumnNameTotalPages += st.columnNamePages.Total
		bloomColumnNameRelevantPages += st.columnNamePages.Relevant
	}

	region.Record(StatPostingsLabelColumnNameTotalPages.Observe(int64(labelColumnNameTotalPages)))
	region.Record(StatPostingsLabelColumnNameRelevantPages.Observe(int64(labelColumnNameRelevantPages)))
	region.Record(StatPostingsBloomColumnNameTotalPages.Observe(int64(bloomColumnNameTotalPages)))
	region.Record(StatPostingsBloomColumnNameRelevantPages.Observe(int64(bloomColumnNameRelevantPages)))
}

type sectionStatsTracker struct {
	columnNamePages dataset.ColumnReadPageStats

	// downloadedBytes is the stored size of the pages that the readers of the tracker downloaded.
	// A reader can download pages from the goroutine that opens it or from the one that reads it.
	downloadedBytes atomic.Int64
}

func (st *sectionStatsTracker) OnColumnPredicateBuilt(c dataset.Column, pages dataset.ColumnReadPageStats) {
	if c.ColumnDesc().Type.Logical != postings.ColumnTypeColumnName.String() {
		return
	}
	st.columnNamePages.Total = pages.Total
	st.columnNamePages.Relevant += pages.Relevant
}

func (st *sectionStatsTracker) OnPagesDownloaded(compressedBytes, _ int64) {
	st.downloadedBytes.Add(compressedBytes)
}
