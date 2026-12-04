package metastore

import (
	"sort"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/memory"
)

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
		for _, group := range rs.filterGroups.groups() {
			acc, ok := accumulators[group.section]
			if !ok {
				continue
			}
			if acc.passingByFilter == nil {
				acc.initFilters(len(rs.filters.names))
			}
			acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minNS, group.maxNS, group.presentStreamIDBitmap})
			acc.presentByFilter[group.matcherIndex].Or(group.presentStreamIDBitmap)
			acc.passingByFilter[group.matcherIndex].Or(group.matchingStreamIDBitmap)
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
// empty value, such as env!="dev", so it also matches the streams that lack its label. The type
// indexes the filters by label name, to find the filters that a label row concerns.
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
// each filter with that name.
func (f selectorFilters) addRow(rows *postingsSectionGroups, row postings.LabelRow) {
	for _, matcherIndex := range f.byName[row.Name] {
		rows.add(row, matcherIndex, f.filters[matcherIndex].Matches(row.Value))
	}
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
func (p *postingsSectionGroups) add(row postings.LabelRow, matcherIndex int, matches bool) {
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
}
