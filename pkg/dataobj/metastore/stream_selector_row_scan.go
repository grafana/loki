package metastore

import (
	"context"
	"fmt"
	"sort"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

// labelRowScanner reads the label rows of one postings section. [postings.Scanner] implements it.
type labelRowScanner interface {
	// ForEachMatchingLabelRow calls fn for each label row that satisfies a matcher, with the
	// position of the matcher. It stops at the first error of fn and returns it.
	ForEachMatchingLabelRow(ctx context.Context, fn func(row postings.LabelRow, matcherIndex int) error) error

	// ForEachLabelRow calls fn for each label row that has the label name of a filter. It stops at
	// the first error of fn and returns it.
	ForEachLabelRow(ctx context.Context, fn func(row postings.LabelRow) error) error
}

// rowScan reads the label rows of the postings sections of a stream selector into row groups.
type rowScan interface {
	// scanMatcherRows reads the label rows of the matchers that one postings section holds.
	// matchersSelectAnySection and scanFilterRows see only the rows that scanMatcherRows has read
	// so far.
	scanMatcherRows(ctx context.Context, scanner labelRowScanner) error

	// scanFilterRows reads the label rows that have the label name of a filter in one postings
	// section. It skips a row when the matchers do not select its logs section. It decides this from
	// the rows that scanMatcherRows has read so far.
	scanFilterRows(ctx context.Context, scanner labelRowScanner) error

	// matchersSelectAnySection reports whether some logs section has a stream that every matcher
	// matches. It uses the label rows that the scan has read so far.
	matchersSelectAnySection() bool
}

// rowGroupAdder adds label rows to row groups.
type rowGroupAdder interface {
	// add adds a label row to the row group of the matcher or filter at matcherIndex. matches
	// tells whether the label value of the row satisfies it. It returns an error when the label
	// row is invalid, and adds nothing then.
	add(row postings.LabelRow, matcherIndex int, matches bool) error
}

// selectorRowScan holds what the label rows of the matchers and the filters say about the streams
// of each logs section. It does not depend on the time window of a request.
type selectorRowScan struct {
	// matcherCount is the number of matchers.
	matcherCount int
	filters      selectorFilters

	// A label row of a matcher always matches the matcher. A label row of a filter has the label
	// name of the filter, and its value can fail the filter.
	matcherGroups rowGroups
	filterGroups  rowGroups

	// matcherAccumulators caches the result of accumulateMatchers. It is nil before the first
	// call and after selectorMatches takes it.
	matcherAccumulators map[postings.SectionRef]*sectionAccumulator
}

// newSelectorRowScan returns an empty scan for matcherCount matchers and the filters.
func newSelectorRowScan(matcherCount int, filters selectorFilters) *selectorRowScan {
	return &selectorRowScan{
		matcherCount: matcherCount,
		filters:      filters,
	}
}

// scanMatcherRows reads the label rows of the matchers that one postings section holds into the
// groups of the matchers.
func (rs *selectorRowScan) scanMatcherRows(ctx context.Context, scanner labelRowScanner) error {
	rows := newPostingsSectionGroups(false)
	err := scanner.ForEachMatchingLabelRow(ctx, func(row postings.LabelRow, matcherIndex int) error {
		return rows.add(row, matcherIndex, true)
	})
	if err != nil {
		return err
	}
	rs.mergeMatcherRows(rows)
	return nil
}

// scanFilterRows reads the label rows with the label name of a filter in one postings section. It
// adds them to the groups of the filters. It skips the rows of a logs section that has no stream
// that every matcher matches.
func (rs *selectorRowScan) scanFilterRows(ctx context.Context, scanner labelRowScanner) error {
	rows := newPostingsSectionGroups(true)
	err := scanner.ForEachLabelRow(ctx, func(row postings.LabelRow) error {
		// A row of a logs section that has no stream that every matcher matches adds nothing.
		// Skipping it keeps the groups of that section out of the memory of the scan.
		if !rs.matchersSelectSection(row.Section) {
			return nil
		}
		return rs.filters.addRow(rows, row)
	})
	if err != nil {
		return err
	}
	rs.mergeFilterRows(rows)
	return nil
}

// mergeMatcherRows merges the groups of a postings section into the groups of the matchers. It
// panics when accumulateMatchers has cached its result, because that result would miss the new rows.
func (rs *selectorRowScan) mergeMatcherRows(p *postingsSectionGroups) {
	if rs.matcherAccumulators != nil {
		panic("matcher rows merged after accumulateMatchers cached its result")
	}
	rs.matcherGroups.merge(p)
}

// mergeFilterRows merges the groups of a postings section into the groups of the filters. It
// panics when the groups do not keep the streams of all their label rows, because a filter needs
// them.
//
// It may run after accumulateMatchers, because selectorMatches reads the groups of the filters each
// time and nothing caches them.
func (rs *selectorRowScan) mergeFilterRows(p *postingsSectionGroups) {
	if !p.trackPresent {
		panic("filter rows merged from groups that do not keep the streams of all their label rows")
	}
	rs.filterGroups.merge(p)
}

// matchersSelectAnySection reports whether some logs section has a stream that every matcher
// matches. The scan selects nothing when it returns false, whatever the label rows of the filters
// say. A filter only narrows the sections that the matchers found.
func (rs *selectorRowScan) matchersSelectAnySection() bool {
	return len(rs.accumulateMatchers()) > 0
}

// matchersSelectSection reports whether the logs section has a stream that every matcher matches.
func (rs *selectorRowScan) matchersSelectSection(section postings.SectionRef) bool {
	_, ok := rs.accumulateMatchers()[section]
	return ok
}

// accumulateMatchers returns one accumulator for each logs section that has a stream that
// every matcher matches.
func (rs *selectorRowScan) accumulateMatchers() map[postings.SectionRef]*sectionAccumulator {
	// Building the accumulators copies the bitmap of every group, so the first call keeps its result.
	if rs.matcherAccumulators != nil {
		return rs.matcherAccumulators
	}

	// The streams of a section are the streams that every matcher matches. The time range
	// of each group of label rows becomes a time term of the section.
	accumulators := map[postings.SectionRef]*sectionAccumulator{}
	for _, group := range rs.matcherGroups.groups() {
		acc, ok := accumulators[group.section]
		if !ok {
			acc = newSectionAccumulator(rs.matcherCount)
			accumulators[group.section] = acc
		}
		acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minNS, group.maxNS, group.matchingStreamIDBitmap})
		acc.matchedByMatcher[group.matcherIndex].Or(group.matchingStreamIDBitmap)
	}
	for section, acc := range accumulators {
		// The first matcher gives up its bitmap, which the intersections below write into.
		acc.matchingStreams = acc.matchedByMatcher[0]
		for _, matched := range acc.matchedByMatcher[1:] {
			acc.matchingStreams.And(matched)
		}
		if acc.matchingStreams.SetCount() == 0 {
			delete(accumulators, section)
		}
	}
	rs.matcherAccumulators = accumulators
	return accumulators
}

// selectorMatches returns the sections whose streams match the stream selector, from the row groups
// that the scan merged. The sections are in the order of their object path and section index.
func (rs *selectorRowScan) selectorMatches() selectorSectionMatches {
	return rs.selectorMatchesWithPresence(nil)
}

// selectorMatchesWithPresence is like selectorMatches, with one change. It reads two things from
// crossBucketPresence. The first is the streams that have the label of a filter. The second is the
// streams whose label value satisfies the filter. The row groups of the filters in the scan then
// supply only the time terms. A nil crossBucketPresence means that they also supply those two sets.
//
// crossBucketPresence must combine the label rows of the filters in every shard bucket.
func (rs *selectorRowScan) selectorMatchesWithPresence(crossBucketPresence filterPresenceGroups) selectorSectionMatches {
	var matches selectorSectionMatches
	if rs.matcherCount == 0 {
		return matches
	}

	// The filters below change the accumulators, so this method takes them. A later call
	// builds new ones from the row groups.
	accumulators := rs.accumulateMatchers()
	rs.matcherAccumulators = nil

	// Filters. They only narrow the sections that the matchers found. A stream that lacks the
	// label of a filter passes it.
	if len(rs.filters.names) > 0 {
		addFilterStreams := func(acc *sectionAccumulator, matcherIndex int, present, matching memory.Bitmap) {
			if acc.passingByFilter == nil {
				acc.initFilters(len(rs.filters.names))
			}
			acc.presentByFilter[matcherIndex].Or(present)
			acc.passingByFilter[matcherIndex].Or(matching)
		}

		// A shard bucket sees only the label rows that cover it. A label row of the bucket can list a
		// stream of another bucket. The other label rows of that stream can lie only in the other
		// bucket. The stream then looks as if it lacks the label, and env!="dev" would keep it. So
		// crossBucketPresence tells which streams have the label.
		if crossBucketPresence != nil {
			for groupKey, crossBucket := range crossBucketPresence {
				if acc, ok := accumulators[groupKey.section]; ok {
					addFilterStreams(acc, groupKey.matcherIndex, crossBucket.presentStreamIDBitmap, crossBucket.matchingStreamIDBitmap)
				}
			}
		} else {
			for _, group := range rs.filterGroups.groups() {
				if acc, ok := accumulators[group.section]; ok {
					addFilterStreams(acc, group.matcherIndex, group.presentStreamIDBitmap, group.matchingStreamIDBitmap)
				}
			}
		}
		// The time terms of a shard bucket come only from the label rows that cover it.
		for _, group := range rs.filterGroups.groups() {
			if acc, ok := accumulators[group.section]; ok {
				acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minNS, group.maxNS, group.presentStreamIDBitmap})
			}
		}
		for i := range rs.filters.names {
			for section, acc := range accumulators {
				// A logs section with no label row for any filter keeps all its streams, because
				// they all lack the labels of the filters.
				if acc.passingByFilter != nil {
					lacksLabel := acc.matchingStreams.Clone(nil)
					lacksLabel.AndNot(acc.presentByFilter[i])
					acc.passingByFilter[i].Or(*lacksLabel)
					acc.matchingStreams.And(acc.passingByFilter[i])
				}
				if acc.matchingStreams.SetCount() == 0 {
					delete(accumulators, section)
				}
			}
		}
	}

	for section, acc := range accumulators {
		match := selectorSectionMatch{
			section: section,
			streams: acc.matchingStreams,
		}

		// A term keeps the streams that it shares with the section. A term that keeps every
		// stream of the section stores no streams.
		streamCount := acc.matchingStreams.SetCount()
		for _, raw := range acc.timeTerms {
			kept := raw.rowStreams.Clone(nil)
			kept.And(acc.matchingStreams)
			term := matcherTimeTerm{minNS: raw.minNS, maxNS: raw.maxNS}
			if kept.SetCount() == streamCount {
				term.keepsAllStreams = true
			} else {
				term.keptStreams = *kept
			}
			match.timeTerms = append(match.timeTerms, term)
		}
		matches = append(matches, match)
	}

	sort.Slice(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		if a.section.ObjectPath != b.section.ObjectPath {
			return a.section.ObjectPath < b.section.ObjectPath
		}
		return a.section.SectionIndex < b.section.SectionIndex
	})
	return matches
}

// selectorFilters are the filters of a stream selector. A filter is a selector that matches the
// empty value, such as env!="dev", so it also matches the streams that lack its label. A match-all
// selector is not a filter. The type indexes the filters by label name, to find the filters that a
// label row concerns.
type selectorFilters struct {
	// filters holds the filters, and names holds their label names, by filter index.
	filters []*labels.Matcher
	names   []string

	// byName holds the filter indexes of each label name.
	byName map[string][]int
}

func newSelectorFilters(compiledFilters []postings.CompiledMatcher) selectorFilters {
	f := selectorFilters{
		filters: make([]*labels.Matcher, len(compiledFilters)),
		names:   make([]string, len(compiledFilters)),
		byName:  make(map[string][]int, len(compiledFilters)),
	}
	for i, cm := range compiledFilters {
		f.filters[i] = cm.Matcher()
		f.names[i] = cm.Matcher().Name
		f.byName[f.names[i]] = append(f.byName[f.names[i]], i)
	}
	return f
}

// addRow adds a label row that has the label name of a filter to rows. It adds the row once for
// each filter with that name. It returns the first error of rows.
func (f selectorFilters) addRow(rows rowGroupAdder, row postings.LabelRow) error {
	for _, matcherIndex := range f.byName[row.Name] {
		if err := rows.add(row, matcherIndex, f.filters[matcherIndex].Matches(row.Value)); err != nil {
			return err
		}
	}
	return nil
}

// rawMatcherTimeTerm is a time term before it is cut to the streams of the section.
type rawMatcherTimeTerm struct {
	minNS, maxNS int64
	rowStreams   memory.Bitmap
}

// sectionAccumulator collects what the label rows of one section say about which streams the
// stream selector matches.
//
// The bitmaps hold one bit for each stream ID. Bitmaps of different length combine as if the
// shorter one had unset bits at the end.
type sectionAccumulator struct {
	// matchingStreams are the streams that match every matcher and filter evaluated so far.
	matchingStreams memory.Bitmap

	timeTerms []rawMatcherTimeTerm

	matchedByMatcher []memory.Bitmap // by matcher
	presentByFilter  []memory.Bitmap // by filter: streams that have the label

	// passingByFilter holds, by filter, the streams whose value matches. Once the filters are
	// applied, it also holds the streams that lack the label. It stays nil until a label row of a
	// filter reaches the section.
	passingByFilter []memory.Bitmap
}

func newSectionAccumulator(matcherCount int) *sectionAccumulator {
	return &sectionAccumulator{matchedByMatcher: make([]memory.Bitmap, matcherCount)}
}

// initFilters allocates the bitmaps of count filters.
func (acc *sectionAccumulator) initFilters(count int) {
	acc.presentByFilter = make([]memory.Bitmap, count)
	acc.passingByFilter = make([]memory.Bitmap, count)
}

// filterPresence are the streams that the label rows of one filter list in one logs section.
type filterPresence struct {
	// presentStreamIDBitmap holds the streams of all the label rows of the filter, whether their
	// label value satisfies it or not.
	presentStreamIDBitmap memory.Bitmap

	// matchingStreamIDBitmap holds the streams of the label rows whose label value satisfies the
	// filter.
	matchingStreamIDBitmap memory.Bitmap
}

// filterPresenceGroups holds, for each logs section and filter, two sets of streams. One set has the
// streams with the label of the filter. The other has the streams whose label value satisfies the
// filter. The key holds the position of the filter in matcherIndex.
type filterPresenceGroups map[rowGroupKey]*filterPresence

// newFilterPresenceGroups returns the filterPresenceGroups that combines the label rows of the filters in the
// scans of all shard buckets. A label row that covers several shard buckets sits in each of their
// scans. Combining it more than once changes nothing.
//
// The result holds copies of the bitmaps, so it does not share memory with the scans.
func newFilterPresenceGroups(scans []*selectorRowScan) filterPresenceGroups {
	presence := filterPresenceGroups{}
	for _, scan := range scans {
		if scan == nil {
			continue
		}
		for _, group := range scan.filterGroups.groups() {
			key := rowGroupKey{group.section, group.matcherIndex}
			streams := presence[key]
			if streams == nil {
				streams = &filterPresence{}
				presence[key] = streams
			}
			streams.presentStreamIDBitmap.Or(group.presentStreamIDBitmap)
			streams.matchingStreamIDBitmap.Or(group.matchingStreamIDBitmap)
		}
	}
	return presence
}

// rowGroup is the union of the label rows of one matcher or filter in one logs section. Its rows
// come from one postings section, or from several whose groups share one time range. All its rows
// lie in the time range from minNS to maxNS.
type rowGroup struct {
	section      postings.SectionRef
	matcherIndex int
	minNS, maxNS int64

	// presentStreamIDBitmap is the union of the stream ID bitmaps of all the label rows of the
	// group, whether their label value matches or not. It is only set for filters.
	presentStreamIDBitmap memory.Bitmap

	// matchingStreamIDBitmap is the union of the stream ID bitmaps of the label rows whose label
	// value matches the matcher or the filter.
	matchingStreamIDBitmap memory.Bitmap
}

// rowGroupKey identifies a group of one postings section.
type rowGroupKey struct {
	section      postings.SectionRef
	matcherIndex int
}

// rowGroupRangeKey identifies a merged group. Groups with the same key count the same way for any
// time window, so merging them does not change what a window keeps.
type rowGroupRangeKey struct {
	section      postings.SectionRef
	matcherIndex int
	minNS, maxNS int64
}

// rowGroups holds the groups of the postings sections that the scan has read. Groups with the same
// matcher or filter, logs section and time range are one group. So the memory follows the number of
// distinct time ranges, not the number of postings sections. The zero value is ready to use.
type rowGroups struct {
	byRange map[rowGroupRangeKey]*rowGroup

	// list holds the groups of byRange in no defined order.
	list []*rowGroup
}

// merge adds the groups of one postings section that the scan has read in full, so their time
// ranges are final. It empties p, because rowGroups keeps the groups of p that have a new time
// range.
func (g *rowGroups) merge(p *postingsSectionGroups) {
	for _, group := range p.groups {
		key := rowGroupRangeKey{group.section, group.matcherIndex, group.minNS, group.maxNS}
		merged, ok := g.byRange[key]
		if !ok {
			if g.byRange == nil {
				g.byRange = map[rowGroupRangeKey]*rowGroup{}
			}
			g.byRange[key] = group
			g.list = append(g.list, group)
			continue
		}

		merged.presentStreamIDBitmap.Or(group.presentStreamIDBitmap)
		merged.matchingStreamIDBitmap.Or(group.matchingStreamIDBitmap)
	}
	clear(p.groups)
}

// groups returns the merged groups, one for each matcher or filter, logs section and time range.
func (g *rowGroups) groups() []*rowGroup {
	return g.list
}

// postingsSectionGroups holds the groups of the label rows of one postings section, one for each
// matcher or filter in each logs section. The time range of a group spans its rows. The range is
// final only when the scan has read the whole postings section.
type postingsSectionGroups struct {
	// trackPresent makes each group also keep the streams of all its label rows, whether their
	// value matches or not.
	trackPresent bool

	groups map[rowGroupKey]*rowGroup
}

func newPostingsSectionGroups(trackPresent bool) *postingsSectionGroups {
	return &postingsSectionGroups{trackPresent: trackPresent, groups: map[rowGroupKey]*rowGroup{}}
}

// add adds a label row of the postings section to the group of the matcher or filter at
// matcherIndex. matches tells whether the label value of the row satisfies it.
//
// It always returns nil. The result lets the type implement [rowGroupAdder].
func (p *postingsSectionGroups) add(row postings.LabelRow, matcherIndex int, matches bool) error {
	// A group keeps the union of its label rows, not the rows. So the memory follows the number of
	// groups and the size of their bitmaps, not the number of label rows.
	key := rowGroupKey{row.Section, matcherIndex}
	group, ok := p.groups[key]
	if !ok {
		group = &rowGroup{section: row.Section, matcherIndex: matcherIndex, minNS: row.MinNS, maxNS: row.MaxNS}
		p.groups[key] = group
	}

	group.minNS = min(group.minNS, row.MinNS)
	group.maxNS = max(group.maxNS, row.MaxNS)

	// The bitmap of a label row ends at its last stream, so the bitmaps of two rows can have
	// different lengths. The group only reads the bitmap of the row, which is a view of the memory
	// of the row.
	if p.trackPresent {
		group.presentStreamIDBitmap.Or(row.StreamIDBitmap)
	}
	if matches {
		group.matchingStreamIDBitmap.Or(row.StreamIDBitmap)
	}
	return nil
}

// bucketedPostingsSectionGroups holds the row groups of one postings section for each shard bucket.
// A label row goes to every shard bucket that its shard bucket span covers.
type bucketedPostingsSectionGroups struct {
	layout       streams.ShardLayout
	trackPresent bool

	// groupsByBucket holds the row groups of each shard bucket that has a label row.
	groupsByBucket map[uint32]*postingsSectionGroups
}

func newBucketedPostingsSectionGroups(layout streams.ShardLayout, trackPresent bool) *bucketedPostingsSectionGroups {
	return &bucketedPostingsSectionGroups{
		layout:         layout,
		trackPresent:   trackPresent,
		groupsByBucket: map[uint32]*postingsSectionGroups{},
	}
}

// add adds a label row to the row group of the matcher or filter at matcherIndex. It does so in
// every shard bucket that the span of the row covers. A span that does not fit the layout returns
// an error that wraps [ErrCorruptIndex].
func (g *bucketedPostingsSectionGroups) add(row postings.LabelRow, matcherIndex int, matches bool) error {
	if err := validateShardBucketSpan(g.layout, row); err != nil {
		return err
	}

	for bucket := row.MinShardBucket; bucket <= row.MaxShardBucket; bucket++ {
		groups := g.groupsByBucket[bucket]
		if groups == nil {
			groups = newPostingsSectionGroups(g.trackPresent)
			g.groupsByBucket[bucket] = groups
		}
		if err := groups.add(row, matcherIndex, matches); err != nil {
			return err
		}
	}
	return nil
}

// validateShardBucketSpan returns an error that wraps [ErrCorruptIndex] when the shard bucket span
// of row does not fit layout.
//
// The span of a label row runs from the first to the last shard bucket of its streams. It does not
// fit when the first bucket is after the last one, or when the last one is outside the layout.
func validateShardBucketSpan(layout streams.ShardLayout, row postings.LabelRow) error {
	if row.MinShardBucket > row.MaxShardBucket || row.MaxShardBucket >= layout.Buckets() {
		return fmt.Errorf("%w: label row for the label name %q in %s section %d has shard bucket span [%d, %d], which does not fit the %d buckets of the layout",
			ErrCorruptIndex, row.Name, row.Section.ObjectPath, row.Section.SectionIndex, row.MinShardBucket, row.MaxShardBucket, layout.Buckets())
	}
	return nil
}

// bucketedSelectorRowScan reads the label rows of a stream selector into one selectorRowScan for
// each shard bucket. It expects label rows that no shard bucket range pruned. Its result then covers
// every hash range.
type bucketedSelectorRowScan struct {
	layout       streams.ShardLayout
	matcherCount int
	filters      selectorFilters

	// byBucket holds a scan for each shard bucket that has at least one label row. The other
	// elements are nil, and so are all of them after selectorMatches finalized the scan.
	byBucket []*selectorRowScan

	// finalized is true after selectorMatches built the matches. selectorMatches also drops the scans
	// of the shard buckets, so a finalized scan holds no rows. A later matchersSelectAnySection call
	// would give a wrong answer and no error. A later scanMatcherRows or scanFilterRows call that
	// reads a row would also give a wrong answer and no error. These calls panic instead.
	finalized bool
}

func newBucketedSelectorRowScan(layout streams.ShardLayout, matcherCount int, filters selectorFilters) *bucketedSelectorRowScan {
	return &bucketedSelectorRowScan{
		layout:       layout,
		matcherCount: matcherCount,
		filters:      filters,
		byBucket:     make([]*selectorRowScan, layout.Buckets()),
	}
}

// scanMatcherRows reads the label rows of the matchers that one postings section holds. It adds each
// row to the scan of every shard bucket that the row covers.
func (s *bucketedSelectorRowScan) scanMatcherRows(ctx context.Context, scanner labelRowScanner) error {
	rows := newBucketedPostingsSectionGroups(s.layout, false)
	err := scanner.ForEachMatchingLabelRow(ctx, func(row postings.LabelRow, matcherIndex int) error {
		return rows.add(row, matcherIndex, true)
	})
	if err != nil {
		return err
	}
	for bucket, groups := range rows.groupsByBucket {
		s.selectorRowScanOf(bucket).mergeMatcherRows(groups)
	}
	return nil
}

// scanFilterRows reads the label rows that have the label name of a filter in one postings section.
// It adds each row to the scan of every shard bucket that the row covers.
//
// It skips a row when the matchers select its logs section in no shard bucket that the row covers.
// It returns [ErrCorruptIndex] for a row with an invalid span, whether or not the matchers select
// its logs section.
func (s *bucketedSelectorRowScan) scanFilterRows(ctx context.Context, scanner labelRowScanner) error {
	rows := newBucketedPostingsSectionGroups(s.layout, true)
	err := scanner.ForEachLabelRow(ctx, func(row postings.LabelRow) error {
		// The span check comes first. The skip below loops over the span, and a corrupt row must
		// fail whatever its logs section.
		if err := validateShardBucketSpan(s.layout, row); err != nil {
			return err
		}

		// A row adds nothing when the matchers select its logs section in no bucket of its span.
		// A stream that a bucket selects is also selected in the bucket of the stream. Every row
		// that lists the stream covers that bucket. So the skipped rows hold no stream that matters.
		// Skipping them keeps the groups of that section out of the memory of the scan.
		if !s.matchersSelectSectionInShardBucketSpan(row.Section, row.MinShardBucket, row.MaxShardBucket) {
			return nil
		}
		return s.filters.addRow(rows, row)
	})
	if err != nil {
		return err
	}
	for bucket, groups := range rows.groupsByBucket {
		s.selectorRowScanOf(bucket).mergeFilterRows(groups)
	}
	return nil
}

func (s *bucketedSelectorRowScan) selectorRowScanOf(bucket uint32) *selectorRowScan {
	s.assertNotFinalized()

	scan := s.byBucket[bucket]
	if scan == nil {
		scan = newSelectorRowScan(s.matcherCount, s.filters)
		s.byBucket[bucket] = scan
	}
	return scan
}

// matchersSelectSectionInShardBucketSpan reports whether the matchers select the logs section in some
// shard bucket from minShardBucket to maxShardBucket. Both must fit the layout.
func (s *bucketedSelectorRowScan) matchersSelectSectionInShardBucketSpan(section postings.SectionRef, minShardBucket, maxShardBucket uint32) bool {
	s.assertNotFinalized()

	for bucket := minShardBucket; bucket <= maxShardBucket; bucket++ {
		if scan := s.byBucket[bucket]; scan != nil && scan.matchersSelectSection(section) {
			return true
		}
	}
	return false
}

// matchersSelectAnySection reports whether some logs section has a stream that every matcher
// matches in some shard bucket.
func (s *bucketedSelectorRowScan) matchersSelectAnySection() bool {
	s.assertNotFinalized()

	for _, scan := range s.byBucket {
		if scan != nil && scan.matchersSelectAnySection() {
			return true
		}
	}
	return false
}

// assertNotFinalized panics when selectorMatches already finalized the scan. A finalized scan has
// no rows. A later call would give a wrong answer without an error.
func (s *bucketedSelectorRowScan) assertNotFinalized() {
	if s.finalized {
		panic("the bucketed scan was used after it built its matches")
	}
}

// selectorMatches returns the matches of every shard bucket. It finalizes the scan, so it panics
// when it runs a second time.
func (s *bucketedSelectorRowScan) selectorMatches() *bucketedSelectorSectionMatches {
	if s.finalized {
		panic("the bucketed scan built its matches twice")
	}
	s.finalized = true

	// Each shard bucket scan reads the combination to tell whether a stream has the label of a
	// filter. It is built before the loop below, which drops the scans one by one.
	var crossBucketPresence filterPresenceGroups
	if len(s.filters.names) > 0 {
		crossBucketPresence = newFilterPresenceGroups(s.byBucket)
	}

	matches := &bucketedSelectorSectionMatches{
		layout:   s.layout,
		byBucket: make([]selectorSectionMatches, len(s.byBucket)),
	}
	for bucket, scan := range s.byBucket {
		if scan == nil {
			continue
		}
		matches.byBucket[bucket] = scan.selectorMatchesWithPresence(crossBucketPresence)
		s.byBucket[bucket] = nil
	}
	return matches
}
