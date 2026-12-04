package metastore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/xcap"
)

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
type streamSelector struct {
	// selectors are the filters and the matchers of the stream selector.
	selectors []*labels.Matcher
	// equalNonEmptyPredicates holds the equality predicates of the request that can
	// prune a section.
	equalNonEmptyPredicates []*labels.Matcher

	// bucketRange prunes the label rows to read. A nil range does not filter by bucket range.
	bucketRange *postings.ShardBucketRange

	compiledMatchers []postings.CompiledMatcher
	compiledFilters  []postings.CompiledMatcher
	scanners         []*postings.Scanner
	stats            *statsTracker
	opened           bool
}

func newStreamSelector(selectors, predicates []*labels.Matcher, bucketRange *postings.ShardBucketRange) *streamSelector {
	return &streamSelector{selectors: selectors, equalNonEmptyPredicates: equalNonEmptyPredicates(predicates), bucketRange: bucketRange}
}

func (s *streamSelector) open(ctx context.Context, sections []*postings.Section, maxConcurrency int) error {
	if s.opened {
		return nil
	}
	if len(s.selectors) == 0 {
		s.opened = true
		return nil
	}

	filters, matchers := s.splitFiltersAndMatchers()
	if len(matchers) == 0 {
		return fmt.Errorf("stream selector requires at least one non-filter matcher")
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

	s.stats = newStatsTracker(len(sections))
	s.scanners = make([]*postings.Scanner, len(sections))

	labelStats := make([]*sectionStatsTracker, len(sections))
	bloomStats := make([]*sectionStatsTracker, len(sections))
	for i := range sections {
		labelStats[i] = s.stats.SectionLabelTracker(i)
		bloomStats[i] = s.stats.SectionBloomTracker(i)
	}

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
			)
			if err != nil {
				return fmt.Errorf("creating postings scanner readers: %w", err)
			}
			if err := readers.Open(groupCtx); err != nil {
				return fmt.Errorf("opening postings scanner readers: %w", err)
			}
			s.scanners[i] = postings.NewScanner(section, readers)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		_ = s.close()
		return err
	}

	s.opened = true
	return nil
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
	return errors.Join(errs...)
}

// selectStreams returns one SectionStreams for each logs section. A section needs at least one
// stream that matches the stream selector between start and end. It also drops the sections that
// the equality predicates exclude. The sections are in the order of their object path and section
// index. The caller owns opening and closing the stream selector.
func (s *streamSelector) selectStreams(ctx context.Context, start, end time.Time) ([]SectionStreams, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if len(s.selectors) == 0 {
		return nil, nil
	}

	defer s.stats.Report(ctx)

	rs, err := s.scanRows(ctx)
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

// scanRows reads the label rows of the matchers and the filters of the stream selector. It does not
// depend on the time window or on the equality predicates.
func (s *streamSelector) scanRows(ctx context.Context) (*selectorRowScan, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}

	// The scanner calls fn for each label row. The scan adds each row to the groups of its postings
	// section and keeps none of the rows.
	filters := newSelectorFilters(s.compiledFilters)
	rs := newSelectorRowScan(len(s.compiledMatchers), filters)
	if len(s.compiledMatchers) == 0 {
		return rs, nil
	}

	for _, scanner := range s.scanners {
		rows := newPostingsSectionGroups(false)
		err := scanner.ForEachMatchingLabelRow(ctx, func(row postings.LabelRow, matcherIndex int) {
			rows.add(row, matcherIndex, true)
		})
		if err != nil {
			return nil, err
		}
		rs.mergeMatcherRows(rows)
	}

	// A filter only narrows the sections that the matchers found. Its label rows add nothing when
	// no section has a stream that every matcher matches.
	if len(s.compiledFilters) == 0 || !rs.matchersSelectAnySection() {
		return rs, nil
	}
	for _, scanner := range s.scanners {
		rows := newPostingsSectionGroups(true)
		err := scanner.ForEachLabelRow(ctx, func(row postings.LabelRow) {
			// A row of a logs section that has no stream that every matcher matches adds nothing.
			// Skipping it keeps the groups of that section out of the memory of the scan.
			if rs.matchersSelectSection(row.Section) {
				filters.addRow(rows, row)
			}
		})
		if err != nil {
			return nil, err
		}
		rs.mergeFilterRows(rows)
	}
	return rs, nil
}

// scanPredicateAdmissions reads the answer of the postings sections to each equality predicate of
// the request. It does not depend on the selectors or on the time window.
func (s *streamSelector) scanPredicateAdmissions(ctx context.Context) (predicateAdmissions, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if len(s.equalNonEmptyPredicates) == 0 {
		return nil, nil
	}

	predicateBloomHits := make([]map[postings.SectionRef]map[postings.PredicateValue]struct{}, len(s.scanners))
	predicateLabelNameHits := make([]map[postings.SectionRef]map[string]struct{}, len(s.scanners))
	g, groupCtx := errgroup.WithContext(ctx)
	for i := range s.scanners {
		g.Go(func() (err error) {
			if predicateBloomHits[i], err = s.scanners[i].PredicateBloomHits(groupCtx); err != nil {
				return err
			}
			predicateLabelNameHits[i], err = s.scanners[i].PredicateLabelNameHits(groupCtx)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return newPredicateAdmissions(s.equalNonEmptyPredicates, predicateBloomHits, predicateLabelNameHits), nil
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
	bySectionBloomReads map[int]*sectionStatsTracker
}

func newStatsTracker(sectionsCount int) *statsTracker {
	return &statsTracker{
		bySectionLabelReads: make(map[int]*sectionStatsTracker, sectionsCount),
		bySectionBloomReads: make(map[int]*sectionStatsTracker, sectionsCount),
	}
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
}

func (st *sectionStatsTracker) OnColumnPredicateBuilt(c dataset.Column, pages dataset.ColumnReadPageStats) {
	if c.ColumnDesc().Type.Logical != postings.ColumnTypeColumnName.String() {
		return
	}
	st.columnNamePages.Total = pages.Total
	st.columnNamePages.Relevant += pages.Relevant
}

func (st *sectionStatsTracker) OnPagesDownloaded(int64, int64) {}
