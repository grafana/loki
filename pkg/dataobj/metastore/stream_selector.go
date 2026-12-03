package metastore

import (
	"bytes"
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
// equality predicates, via postings.Scanner. It does not depend on the time range of a request:
// [streamSelector.selectStreams] takes the time range.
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

// accum holds the per-logs-section state. result is the running intersection of
// every matcher's hit; timeOverlap is the streams whose rows fall within the
// query window. The timestamp envelope spans the overlapping rows.
type accum struct {
	result       *memory.Bitmap
	timeOverlap  *memory.Bitmap
	minTS, maxTS int64
	hasTS        bool
}

// selectStreams returns one SectionStreams for each logs section. A section needs at least one
// stream that matches the stream selector between start and end. It also drops the sections that
// the equality predicates exclude. The caller owns opening and closing the stream selector.
func (s *streamSelector) selectStreams(ctx context.Context, start, end time.Time) ([]SectionStreams, error) {
	if !s.opened {
		return nil, fmt.Errorf("stream selector not opened")
	}
	if len(s.selectors) == 0 {
		return nil, nil
	}

	defer s.stats.Report(ctx)

	startNanos, endNanos := start.UnixNano(), end.UnixNano()

	accums, err := s.eval(ctx, s.compiledMatchers, s.compiledFilters, startNanos, endNanos)
	if err != nil {
		return nil, err
	}

	survivors, err := s.admitSections(ctx, accums)
	if err != nil {
		return nil, err
	}

	var out []SectionStreams
	for ref, acc := range accums {
		if survivors != nil {
			if _, ok := survivors[ref]; !ok {
				continue
			}
		}
		if result, ok := s.finalize(ref, acc, startNanos, endNanos); ok {
			out = append(out, result)
		}
	}
	return out, nil
}

// eval evaluates the matchers against every physical section and returns the
// surviving accumulators keyed by logs SectionRef.
func (s *streamSelector) eval(
	ctx context.Context,
	matchers []postings.CompiledMatcher,
	filters []postings.CompiledMatcher,
	startNanos, endNanos int64,
) (map[postings.SectionRef]*accum, error) {
	accums := make(map[postings.SectionRef]*accum)

	if len(matchers) > 0 {
		if err := s.matchMatchers(ctx, matchers, accums, startNanos, endNanos); err != nil {
			return nil, err
		}
		if len(accums) == 0 {
			return nil, nil
		}
	}

	if len(filters) > 0 {
		if err := s.matchFilters(ctx, filters, accums, startNanos, endNanos); err != nil {
			return nil, err
		}
		if len(accums) == 0 {
			return nil, nil
		}
	}

	return accums, nil
}

// matchMatchers scans every physical section once for all value-selecting
// matchers (name AND value), attributing each row to every matcher it satisfies,
// then intersects the per-matcher hit bitmaps within each ref. Refs that fail any
// matcher are pruned from accums.
func (s *streamSelector) matchMatchers(
	ctx context.Context,
	cms []postings.CompiledMatcher,
	accums map[postings.SectionRef]*accum,
	startNanos, endNanos int64,
) error {
	perMatcherHits := make([]map[postings.SectionRef]*memory.Bitmap, len(cms))
	for i := range perMatcherHits {
		perMatcherHits[i] = make(map[postings.SectionRef]*memory.Bitmap)
	}

	for _, scanner := range s.scanners {
		matches, err := scanner.MatchLabels(ctx, nil, cms)
		if err != nil {
			return err
		}
		for ref, perMatcher := range matches {
			acc := accumFor(accums, ref)
			for i := range cms {
				ms := perMatcher[i]
				foldTimeOverlap(acc, ms.Matched, ms.MinNS, ms.MaxNS, ms.Has, startNanos, endNanos)
				perMatcherHits[i][ref] = unionBitmaps(perMatcherHits[i][ref], ms.Matched)
			}
		}
	}

	for i := range cms {
		combine(accums, perMatcherHits[i], i == 0)
		if len(accums) == 0 {
			return nil
		}
	}
	return nil
}

// matchFilters scans every physical section once for all filter matchers' names
// (no value pushdown), gathering the present and matched bitmaps per
// (ref, matcher). Because a filter also matches streams lacking the label, it
// then intersects each filter's hit (matched streams plus streams lacking the
// label) into the running result sequentially. Refs that fail any filter are
// pruned from accums.
func (s *streamSelector) matchFilters(
	ctx context.Context,
	cms []postings.CompiledMatcher,
	accums map[postings.SectionRef]*accum,
	startNanos, endNanos int64,
) error {
	present := make([]map[postings.SectionRef]*memory.Bitmap, len(cms))
	matched := make([]map[postings.SectionRef]*memory.Bitmap, len(cms))
	for i := range cms {
		present[i] = make(map[postings.SectionRef]*memory.Bitmap)
		matched[i] = make(map[postings.SectionRef]*memory.Bitmap)
	}

	for _, scanner := range s.scanners {
		streams, err := scanner.LabelStreams(ctx, nil, cms)
		if err != nil {
			return err
		}
		for ref, perMatcher := range streams {
			if _, tracked := accums[ref]; !tracked {
				continue
			}
			acc := accums[ref]
			for i := range cms {
				ls := perMatcher[i]
				foldTimeOverlap(acc, ls.Present, ls.MinNS, ls.MaxNS, ls.Has, startNanos, endNanos)
				present[i][ref] = unionBitmaps(present[i][ref], ls.Present)
				matched[i][ref] = unionBitmaps(matched[i][ref], ls.Matched)
			}
		}
	}

	for i := range cms {
		hits := make(map[postings.SectionRef]*memory.Bitmap, len(accums))
		for ref, acc := range accums {
			missing := differenceBitmaps(acc.result, present[i][ref])
			hits[ref] = unionBitmaps(matched[i][ref], missing)
		}
		combine(accums, hits, false)
		if len(accums) == 0 {
			return nil
		}
	}
	return nil
}

// accumFor returns ref's accumulator, creating it on first use.
func accumFor(accums map[postings.SectionRef]*accum, ref postings.SectionRef) *accum {
	acc, ok := accums[ref]
	if !ok {
		acc = &accum{}
		accums[ref] = acc
	}
	return acc
}

// combine intersects each ref's running result with this round's hits, pruning
// refs that drop to empty. Deleting from accums mid-range is safe and the
// pruning is intentional (dead ref).
func combine(accums map[postings.SectionRef]*accum, hits map[postings.SectionRef]*memory.Bitmap, first bool) {
	for ref, acc := range accums {
		hit := hits[ref]
		if hit == nil || hit.SetCount() == 0 {
			delete(accums, ref)
			continue
		}
		if first {
			acc.result = hit
			continue
		}
		if acc.result == nil {
			delete(accums, ref)
			continue
		}
		acc.result = intersectBitmaps(acc.result, hit)
		if acc.result.SetCount() == 0 {
			delete(accums, ref)
		}
	}
}

// foldTimeOverlap folds overlap into acc's time-overlap bitmap, and the scanned
// rows' [min,max] bounds into acc's bounds, when that aggregated envelope
// overlaps the query window. has reports whether the scan visited any row.
func foldTimeOverlap(acc *accum, overlap *memory.Bitmap, minNS, maxNS int64, has bool, startNanos, endNanos int64) {
	if !has {
		return
	}
	if maxNS < startNanos || minNS > endNanos {
		return
	}
	acc.timeOverlap = unionBitmaps(acc.timeOverlap, overlap)
	if !acc.hasTS {
		acc.minTS, acc.maxTS, acc.hasTS = minNS, maxNS, true
		return
	}
	if minNS < acc.minTS {
		acc.minTS = minNS
	}
	if maxNS > acc.maxTS {
		acc.maxTS = maxNS
	}
}

// finalize applies time pruning and emits the SectionStreams for one section.
func (s *streamSelector) finalize(ref postings.SectionRef, acc *accum, startNanos, endNanos int64) (SectionStreams, bool) {
	result := acc.result
	if result == nil || result.SetCount() == 0 {
		return SectionStreams{}, false
	}
	if startNanos > 0 || endNanos > 0 {
		if acc.timeOverlap == nil {
			return SectionStreams{}, false
		}
		result = intersectBitmaps(result, acc.timeOverlap)
		if result.SetCount() == 0 {
			return SectionStreams{}, false
		}
	}
	data, _ := result.BytesTrimmed()
	return SectionStreams{
		Section:      ref,
		StreamBitmap: memory.BitmapFrom(bytes.Clone(data), len(data)*8, 0),
		MinTimestamp: acc.minTS,
		MaxTimestamp: acc.maxTS,
	}, true
}

// admitSections returns the sections that can satisfy every equality predicate.
// It returns nil when there is no equality predicate. A nil result admits every
// section.
func (s *streamSelector) admitSections(ctx context.Context, accums map[postings.SectionRef]*accum) (map[postings.SectionRef]struct{}, error) {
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

	predicateBloomHitsByRef := make(map[postings.SectionRef]map[postings.PredicateValue]struct{})
	for _, hits := range predicateBloomHits {
		for ref, values := range hits {
			dst := predicateBloomHitsByRef[ref]
			if dst == nil {
				dst = make(map[postings.PredicateValue]struct{})
				predicateBloomHitsByRef[ref] = dst
			}
			for pv := range values {
				dst[pv] = struct{}{}
			}
		}
	}

	predicateLabelNamesByRef := make(map[postings.SectionRef]map[string]struct{})
	for _, hits := range predicateLabelNameHits {
		for ref, names := range hits {
			dst := predicateLabelNamesByRef[ref]
			if dst == nil {
				dst = make(map[string]struct{})
				predicateLabelNamesByRef[ref] = dst
			}
			for name := range names {
				dst[name] = struct{}{}
			}
		}
	}

	keep := make(map[postings.SectionRef]struct{})
	for ref := range accums {
		if s.refAdmitsPredicates(predicateLabelNamesByRef[ref], predicateBloomHitsByRef[ref]) {
			keep[ref] = struct{}{}
		}
	}
	return keep, nil
}

// refAdmitsPredicates reports whether a logs section can hold a line that
// satisfies every equality predicate. It returns false only when the section
// cannot hold such a line.
//
// predicateLabelNames holds the predicate names that have a label row for the
// section. predicateBloomHits holds the (name, value) pairs of the predicates
// that hit the bloom of their name in the section. A nil map holds nothing.
func (s *streamSelector) refAdmitsPredicates(predicateLabelNames map[string]struct{}, predicateBloomHits map[postings.PredicateValue]struct{}) bool {
	// A line must satisfy every predicate, so one predicate that fails rules the
	// section out.
	//
	// A name with a label row is a stream label of the section. Its predicate
	// passes without a bloom hit. A bloom holds only structured metadata, so it
	// cannot judge a stream label. The check ignores the label value.
	//
	// The writer adds a label row for every label of every stream with a record in
	// the section. So a name without a label row can only be structured metadata.
	// The bloom of that name holds every value of the name in the section.
	// A bloom has no false negatives. So with no bloom hit, no line has the pair,
	// and the predicate fails.
	//
	// A bloom hit means that a line may have the pair, so the predicate passes.
	// A bloom hit is not a proof, because a bloom has false positives.
	for _, p := range s.equalNonEmptyPredicates {
		if _, isStreamLabel := predicateLabelNames[p.Name]; isStreamLabel {
			continue
		}
		if _, hit := predicateBloomHits[postings.PredicateValue{Name: p.Name, Value: p.Value}]; !hit {
			return false
		}
	}
	return true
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
