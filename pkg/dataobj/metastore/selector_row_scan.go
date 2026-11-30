package metastore

import (
	"slices"
	"sort"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

// selectorRowScan holds what the postings rows of the matchers say about the streams of each logs
// section. It does not depend on the time range of a request.
type selectorRowScan struct {
	// valueMatcherNames and filterMatcherNames are the label names of the matchers, by matcher
	// index. A filter matcher also matches the streams that lack its label.
	valueMatcherNames  []string
	filterMatcherNames []string

	// A row of a value matcher always matches the matcher. A row of a filter matcher has the label
	// name of the matcher, and its value can fail the matcher.
	valueMatcherGroups  rowGroups
	filterMatcherGroups rowGroups

	// valueAccumulators caches the result of accumulateValueMatchers. It is nil before the first
	// call and after selectorMatches takes it.
	valueAccumulators map[postings.SectionRef]*sectionAccumulator
}

// hasSectionMatchingEveryValueMatcher reports whether some logs section has a stream that every
// value matcher matches.
func (rs *selectorRowScan) hasSectionMatchingEveryValueMatcher() bool {
	return len(rs.accumulateValueMatchers()) > 0
}

// accumulateValueMatchers returns one accumulator for each logs section that has a stream that
// every value matcher matches.
func (rs *selectorRowScan) accumulateValueMatchers() map[postings.SectionRef]*sectionAccumulator {
	// The first call keeps its result. A scan with filter matchers calls twice: first to decide
	// whether to read the filter rows, then to evaluate the selector. The second call must not
	// repeat the work.
	if rs.valueAccumulators != nil {
		return rs.valueAccumulators
	}

	// The streams of a section are the streams that every value matcher matches. The time range
	// of each group of rows becomes a time term of the section.
	accumulators := map[postings.SectionRef]*sectionAccumulator{}
	for _, group := range rs.valueMatcherGroups.list {
		acc, ok := accumulators[group.section]
		if !ok {
			acc = newSectionAccumulator(rs.valueMatcherNames)
			accumulators[group.section] = acc
		}
		acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minUnixNanos, group.maxUnixNanos, group.streamsOfMatchingRows})
		acc.matchedByMatcher[group.matcherIndex].union(group.streamsOfMatchingRows)
	}
	for section, acc := range accumulators {
		acc.matchingStreams = acc.matchedByMatcher[0]
		for _, matched := range acc.matchedByMatcher[1:] {
			acc.matchingStreams = intersection(acc.matchingStreams, matched)
		}
		if acc.matchingStreams.count() == 0 {
			delete(accumulators, section)
		}
	}
	rs.valueAccumulators = accumulators
	return accumulators
}

// selectorMatches returns the sections whose streams match the selector, from the rows that the scan
// read.
func (rs *selectorRowScan) selectorMatches() indexSelectorMatches {
	return rs.selectorMatchesWithPresence(nil)
}

// selectorMatchesWithPresence is like selectorMatches, but it takes from filterPresence which streams
// have the label of a filter matcher, and which of them pass the filter. The filter rows of the scan
// then supply only the time terms. filterPresence must hold the filter rows of every shard bucket. A
// nil filterPresence means that the filter rows of the scan do both.
//
// A scan of one shard bucket needs it. The rows of that bucket can list a stream of another bucket,
// and the other rows of that stream are in the other bucket. Without them the stream looks as if it
// lacks the label, so a filter such as env!="dev" would wrongly keep it.
func (rs *selectorRowScan) selectorMatchesWithPresence(filterPresence *rowGroups) indexSelectorMatches {
	var matches indexSelectorMatches
	if len(rs.valueMatcherNames) == 0 {
		return matches
	}

	// The filter matchers below change the accumulators, so this method takes them. A later call
	// builds new ones from the rows.
	accumulators := rs.accumulateValueMatchers()
	rs.valueAccumulators = nil

	// Filter matchers. They only narrow the sections that the value matchers found. A stream that
	// lacks the label of a filter matcher passes it, because a filter such as env!="dev" also
	// matches the absence of the label.
	if len(rs.filterMatcherNames) > 0 {
		presence := &rs.filterMatcherGroups
		if filterPresence != nil {
			presence = filterPresence
		}
		for _, group := range presence.list {
			acc, ok := accumulators[group.section]
			if !ok {
				continue
			}
			if acc.passingByFilter == nil {
				acc.addFilterMatchers(rs.filterMatcherNames)
			}
			if filterPresence == nil {
				acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minUnixNanos, group.maxUnixNanos, group.streamsOfAllRows})
			}
			acc.presentByFilter[group.matcherIndex].union(group.streamsOfAllRows)
			acc.passingByFilter[group.matcherIndex].union(group.streamsOfMatchingRows)
		}
		if filterPresence != nil {
			for _, group := range rs.filterMatcherGroups.list {
				if acc, ok := accumulators[group.section]; ok {
					acc.timeTerms = append(acc.timeTerms, rawMatcherTimeTerm{group.minUnixNanos, group.maxUnixNanos, group.streamsOfAllRows})
				}
			}
		}
		for i := range rs.filterMatcherNames {
			for section, acc := range accumulators {
				if acc.passingByFilter != nil {
					lacksLabel := difference(acc.matchingStreams, acc.presentByFilter[i])
					acc.passingByFilter[i].union(lacksLabel)
					acc.matchingStreams = intersection(acc.matchingStreams, acc.passingByFilter[i])
				}
				if acc.matchingStreams.count() == 0 {
					delete(accumulators, section)
				}
			}
		}
	}

	for section, acc := range accumulators {
		match := sectionSelectorMatch{
			dataObjectPath:    section.ObjectPath,
			logsSectionIndex:  section.SectionIndex,
			streamIDs:         acc.matchingStreams.ids(),
			matcherLabelNames: acc.sortedLabelNames(),
		}

		// A term keeps the streams that it shares with the section. A term that keeps every
		// stream of the section stores no stream IDs.
		streamCount := acc.matchingStreams.count()
		for _, raw := range acc.timeTerms {
			kept := intersection(raw.rowStreams, acc.matchingStreams)
			term := matcherTimeTerm{minUnixNanos: raw.minUnixNanos, maxUnixNanos: raw.maxUnixNanos}
			if kept.count() == streamCount {
				term.keepsAllStreams = true
			} else {
				term.keepsAllStreams = false
				term.keptStreamIDs = kept.ids()
			}
			match.timeTerms = append(match.timeTerms, term)
		}
		matches.sections = append(matches.sections, match)
	}

	sort.Slice(matches.sections, func(i, j int) bool {
		a, b := matches.sections[i], matches.sections[j]
		if a.dataObjectPath != b.dataObjectPath {
			return a.dataObjectPath < b.dataObjectPath
		}
		return a.logsSectionIndex < b.logsSectionIndex
	})
	return matches
}

// rawMatcherTimeTerm is a time term before it is cut to the streams of the section.
type rawMatcherTimeTerm struct {
	minUnixNanos, maxUnixNanos int64
	rowStreams                 streamBitset
}

// sectionAccumulator collects what the rows of one section say about the streams of the selector.
type sectionAccumulator struct {
	// matchingStreams are the streams that match every matcher evaluated so far.
	matchingStreams streamBitset

	labelNames map[string]struct{}
	timeTerms  []rawMatcherTimeTerm

	matchedByMatcher []streamBitset // by value matcher
	presentByFilter  []streamBitset // by filter matcher: streams that have the label

	// passingByFilter holds, by filter matcher, the streams whose value matches. Once the filter
	// matchers are applied, it also holds the streams that lack the label.
	passingByFilter []streamBitset
}

func newSectionAccumulator(valueMatcherNames []string) *sectionAccumulator {
	acc := &sectionAccumulator{
		labelNames:       map[string]struct{}{},
		matchedByMatcher: make([]streamBitset, len(valueMatcherNames)),
	}
	for _, name := range valueMatcherNames {
		acc.labelNames[name] = struct{}{}
	}
	return acc
}

// addFilterMatchers records that the section has a row for a filter matcher. The section then
// reports the label names of every filter matcher.
func (acc *sectionAccumulator) addFilterMatchers(filterMatcherNames []string) {
	acc.presentByFilter = make([]streamBitset, len(filterMatcherNames))
	acc.passingByFilter = make([]streamBitset, len(filterMatcherNames))

	// The admission of a predicate uses the label names of the section to tell a stream label from
	// structured metadata.
	for _, name := range filterMatcherNames {
		acc.labelNames[name] = struct{}{}
	}
}

func (acc *sectionAccumulator) sortedLabelNames() []string {
	names := make([]string, 0, len(acc.labelNames))
	for name := range acc.labelNames {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// rowGroup is the union of the rows of one matcher in one logs section that one postings section
// holds.
type rowGroup struct {
	section      postings.SectionRef
	matcherIndex int

	// streamsOfAllRows are the streams of all the rows of the group, whether their label value
	// matches the matcher or not. It is only set for filter matchers.
	streamsOfAllRows streamBitset

	// streamsOfMatchingRows are the streams of the rows whose label value matches the matcher.
	streamsOfMatchingRows streamBitset

	minUnixNanos, maxUnixNanos int64
}

// rowGroups folds label rows into groups, one for each matcher in each logs section that one
// postings section holds. The zero value is ready to use.
type rowGroups struct {
	// trackPresent makes each group also keep the streams of all its rows, whether their value
	// matches or not.
	trackPresent bool

	// list keeps the groups in the order of their first row.
	list []*rowGroup

	byKey map[rowGroupKey]*rowGroup
}

// rowGroupKey identifies a group. The time terms of a section follow the postings section that held
// the rows, so the key has the postings section as well as the logs section.
type rowGroupKey struct {
	postingsSectionIndex int
	section              postings.SectionRef
	matcherIndex         int
}

// add folds a row that the postings section at postingsSectionIndex held into its group.
func (g *rowGroups) add(postingsSectionIndex int, row postings.LabelRow) {
	// A group keeps the union of its rows and not the rows, so the memory follows the number of
	// groups. A matcher that many label values satisfy has far fewer groups than rows.
	key := rowGroupKey{postingsSectionIndex, row.Section, row.MatcherIndex}
	group, ok := g.byKey[key]
	if !ok {
		group = &rowGroup{section: row.Section, matcherIndex: row.MatcherIndex, minUnixNanos: row.MinNS, maxUnixNanos: row.MaxNS}
		if g.byKey == nil {
			g.byKey = map[rowGroupKey]*rowGroup{}
		}
		g.byKey[key] = group
		g.list = append(g.list, group)
	}

	group.minUnixNanos = min(group.minUnixNanos, row.MinNS)
	group.maxUnixNanos = max(group.maxUnixNanos, row.MaxNS)
	if g.trackPresent {
		group.streamsOfAllRows.union(row.StreamIDBitmap)
	}
	if row.Matches {
		group.streamsOfMatchingRows.union(row.StreamIDBitmap)
	}
}
