package metastore

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestRowGroups_Merge(t *testing.T) {
	sectionA := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}
	sectionB := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1}

	t.Run("merges the groups of postings sections that have the same matcher, logs section and time range", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 1)))
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 70)))

		require.Equal(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1, 70}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("keeps the groups of postings sections apart when their time ranges differ", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 1)))
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 21, 2)))

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 21, matchingStreams: []int64{2}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("keeps the groups of different matchers apart", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 1)))
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 1, 10, 20, 2)))

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionA, matcherIndex: 1, minNS: 10, maxNS: 20, matchingStreams: []int64{2}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("keeps the groups of different logs sections apart", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 1)))
		groups.merge(postingsSectionOf(false, matchingRow(sectionB, 0, 10, 20, 2)))

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionB, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{2}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("keeps the groups of different matchers and logs sections of one postings section apart", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false,
			matchingRow(sectionA, 0, 10, 20, 1),
			matchingRow(sectionA, 1, 10, 20, 2),
			matchingRow(sectionB, 0, 10, 20, 3),
		))

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionA, matcherIndex: 1, minNS: 10, maxNS: 20, matchingStreams: []int64{2}},
			{section: sectionB, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{3}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("gives a group the time range that spans its rows in one postings section", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false,
			matchingRow(sectionA, 0, 10, 20, 1),
			matchingRow(sectionA, 0, 15, 30, 2),
		))
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 30, 3)))

		require.Equal(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 30, matchingStreams: []int64{1, 2, 3}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("merges the streams of all rows and the streams of the matching rows of a filter", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(true,
			matchingRow(sectionA, 0, 10, 20, 1),
			failingRow(sectionA, 0, 10, 20, 2),
		))
		groups.merge(postingsSectionOf(true,
			failingRow(sectionA, 0, 10, 20, 3),
			matchingRow(sectionA, 0, 10, 20, 4),
		))

		require.Equal(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1, 4}, allStreams: []int64{1, 2, 3, 4}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("keeps the groups of postings sections apart when their start times differ", func(t *testing.T) {
		var groups rowGroups
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 11, 20, 1)))
		groups.merge(postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 2)))

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 11, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{2}},
		}, summarizeGroups(groups.groups()))
	})

	t.Run("empties the postings section so that reusing it does not change the merged groups", func(t *testing.T) {
		var groups rowGroups
		postingsSection := postingsSectionOf(false, matchingRow(sectionA, 0, 10, 20, 1))
		groups.merge(postingsSection)
		postingsSection.add(rowIn(sectionA, 30, 40, 2), 0, true)
		groups.merge(postingsSection)

		require.ElementsMatch(t, []groupSummary{
			{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}},
			{section: sectionA, matcherIndex: 0, minNS: 30, maxNS: 40, matchingStreams: []int64{2}},
		}, summarizeGroups(groups.groups()))
	})
}

func TestSelectorRowScan(t *testing.T) {
	section := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}

	t.Run("panics when matcher rows are merged after the matchers were accumulated", func(t *testing.T) {
		rs := newSelectorRowScan(1, newSelectorFilters(nil))
		rs.mergeMatcherRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 1)))
		require.True(t, rs.matchersSelectAnySection())

		require.PanicsWithValue(t, "matcher rows merged after accumulateMatchers cached its result", func() {
			rs.mergeMatcherRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 2)))
		})
	})

	t.Run("merges filter rows after the matchers were accumulated", func(t *testing.T) {
		filter, err := postings.CompileMatcher(labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))
		require.NoError(t, err)
		rs := newSelectorRowScan(1, newSelectorFilters([]postings.CompiledMatcher{filter}))
		rs.mergeMatcherRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 1, 2)))
		require.True(t, rs.matchersSelectAnySection())

		rs.mergeFilterRows(postingsSectionOf(true,
			failingRow(section, 0, 10, 20, 1),
			matchingRow(section, 0, 10, 20, 2),
		))

		matches := rs.selectorMatches()
		require.Len(t, matches, 1)
		require.Equal(t, []int64{2}, streamIDsOfBitmap(matches[0].streams))
	})

	t.Run("accepts matcher rows merged after selectorMatches took the accumulators", func(t *testing.T) {
		rs := newSelectorRowScanOf(t, 1, 0)
		rs.mergeMatcherRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 1)))
		require.Len(t, rs.selectorMatches(), 1)

		rs.mergeMatcherRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 2)))
		matches := rs.selectorMatches()

		require.Len(t, matches, 1)
		require.Equal(t, []int64{1, 2}, streamIDsOfBitmap(matches[0].streams))
	})

	t.Run("panics when filter rows are merged from groups that do not keep the streams of all their label rows", func(t *testing.T) {
		rs := newSelectorRowScanOf(t, 1, 1)

		require.PanicsWithValue(t, "filter rows merged from groups that do not keep the streams of all their label rows", func() {
			rs.mergeFilterRows(postingsSectionOf(false, matchingRow(section, 0, 10, 20, 1)))
		})
	})
}

func TestSelectorRowScan_SelectorMatches(t *testing.T) {
	sectionA := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}
	sectionB := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1}
	sectionC := postings.SectionRef{ObjectPath: "obj-b", SectionIndex: 0}

	for _, test := range []struct {
		name            string
		matcherCount    int
		filterCount     int
		matcherSections [][]addedRow
		filterSections  [][]addedRow
		want            []matchSummary
	}{
		{
			name:         "returns no match when there are no matchers",
			matcherCount: 0,
		},
		{
			name:         "returns a match with the streams of the matcher for each logs section",
			matcherCount: 1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2),
				matchingRow(sectionB, 0, 15, 25, 3),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1, 2}, terms: []termSummary{{minNS: 10, maxNS: 20, keepsAllStreams: true}}},
				{section: sectionB, streams: []int64{3}, terms: []termSummary{{minNS: 15, maxNS: 25, keepsAllStreams: true}}},
			},
		},
		{
			name:         "sorts the matches by object path and section index",
			matcherCount: 1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionC, 0, 10, 20, 1),
				matchingRow(sectionB, 0, 10, 20, 2),
				matchingRow(sectionA, 0, 10, 20, 3),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{3}, terms: []termSummary{{minNS: 10, maxNS: 20, keepsAllStreams: true}}},
				{section: sectionB, streams: []int64{2}, terms: []termSummary{{minNS: 10, maxNS: 20, keepsAllStreams: true}}},
				{section: sectionC, streams: []int64{1}, terms: []termSummary{{minNS: 10, maxNS: 20, keepsAllStreams: true}}},
			},
		},
		{
			name:         "intersects the streams of all the matchers in a logs section",
			matcherCount: 2,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2, 3),
				matchingRow(sectionA, 1, 10, 20, 2, 3, 4),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{2, 3}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
				}},
			},
		},
		{
			name:         "drops a logs section where a matcher has no row",
			matcherCount: 2,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1),
				matchingRow(sectionA, 1, 10, 20, 1),
				matchingRow(sectionB, 0, 10, 20, 1),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
				}},
			},
		},
		{
			name:         "drops a logs section whose matchers share no stream",
			matcherCount: 2,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1),
				matchingRow(sectionA, 1, 10, 20, 2),
			}},
		},
		{
			name:         "gives a time term only the streams that it keeps when it keeps fewer than the section",
			matcherCount: 1,
			matcherSections: [][]addedRow{
				{matchingRow(sectionA, 0, 10, 20, 1, 2)},
				{matchingRow(sectionA, 0, 30, 40, 2)},
			},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1, 2}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40, keptStreams: []int64{2}},
				}},
			},
		},
		{
			name:         "gives a time term no streams when none of its streams is in the section",
			matcherCount: 2,
			matcherSections: [][]addedRow{
				{
					matchingRow(sectionA, 0, 10, 20, 1, 2),
					matchingRow(sectionA, 1, 10, 20, 2),
				},
				{matchingRow(sectionA, 0, 30, 40, 1)},
			},
			want: []matchSummary{
				{section: sectionA, streams: []int64{2}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40},
				}},
			},
		},
		{
			name:         "keeps a stream that lacks the label of a filter",
			matcherCount: 1,
			filterCount:  1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2),
			}},
			filterSections: [][]addedRow{{
				matchingRow(sectionA, 0, 30, 40, 1),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1, 2}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40, keptStreams: []int64{1}},
				}},
			},
		},
		{
			name:         "drops a stream whose label value fails a filter",
			matcherCount: 1,
			filterCount:  1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2),
			}},
			filterSections: [][]addedRow{{
				failingRow(sectionA, 0, 30, 40, 1),
				matchingRow(sectionA, 0, 30, 40, 2),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{2}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40, keepsAllStreams: true},
				}},
			},
		},
		{
			name:         "keeps every stream of a logs section that has no row for the filter",
			matcherCount: 1,
			filterCount:  1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2),
				matchingRow(sectionB, 0, 10, 20, 3, 4),
			}},
			filterSections: [][]addedRow{{
				failingRow(sectionB, 0, 30, 40, 3),
				matchingRow(sectionB, 0, 30, 40, 4),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1, 2}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
				}},
				{section: sectionB, streams: []int64{4}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40, keepsAllStreams: true},
				}},
			},
		},
		{
			name:         "ignores the filter rows of a logs section that the matchers did not select",
			matcherCount: 1,
			filterCount:  1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1),
			}},
			filterSections: [][]addedRow{{
				failingRow(sectionB, 0, 30, 40, 1),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{1}, terms: []termSummary{{minNS: 10, maxNS: 20, keepsAllStreams: true}}},
			},
		},
		{
			name:         "drops a logs section when a filter fails all its streams",
			matcherCount: 1,
			filterCount:  1,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2),
			}},
			filterSections: [][]addedRow{{
				failingRow(sectionA, 0, 30, 40, 1, 2),
			}},
		},
		{
			name:         "applies every filter",
			matcherCount: 1,
			filterCount:  2,
			matcherSections: [][]addedRow{{
				matchingRow(sectionA, 0, 10, 20, 1, 2, 3),
			}},
			filterSections: [][]addedRow{{
				failingRow(sectionA, 0, 30, 40, 1),
				matchingRow(sectionA, 0, 30, 40, 2, 3),
				matchingRow(sectionA, 1, 50, 60, 1, 3),
				failingRow(sectionA, 1, 50, 60, 2),
			}},
			want: []matchSummary{
				{section: sectionA, streams: []int64{3}, terms: []termSummary{
					{minNS: 10, maxNS: 20, keepsAllStreams: true},
					{minNS: 30, maxNS: 40, keepsAllStreams: true},
					{minNS: 50, maxNS: 60, keepsAllStreams: true},
				}},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rs := newSelectorRowScanOf(t, test.matcherCount, test.filterCount)
			for _, rows := range test.matcherSections {
				rs.mergeMatcherRows(postingsSectionOf(false, rows...))
			}
			for _, rows := range test.filterSections {
				rs.mergeFilterRows(postingsSectionOf(true, rows...))
			}

			require.Equal(t, test.want, summarizeMatches(rs.selectorMatches()))
		})
	}
}

func TestSelectorFilters_AddRow(t *testing.T) {
	section := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}
	envNotDev := labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")
	envOrEmpty := labels.MustNewMatcher(labels.MatchRegexp, "env", "p.*|")
	teamNotX := labels.MustNewMatcher(labels.MatchNotEqual, "team", "x")

	for _, test := range []struct {
		name    string
		filters []*labels.Matcher
		row     postings.LabelRow
		want    []groupSummary
	}{
		{
			name:    "adds a row only to the filter with its label name",
			filters: []*labels.Matcher{envNotDev, teamNotX},
			row:     labelRowOf(section, "team", "y", 1),
			want: []groupSummary{
				{section: section, matcherIndex: 1, minNS: 10, maxNS: 20, matchingStreams: []int64{1}, allStreams: []int64{1}},
			},
		},
		{
			name:    "adds a row to every filter with its label name",
			filters: []*labels.Matcher{envNotDev, teamNotX, envOrEmpty},
			row:     labelRowOf(section, "env", "prod", 1),
			want: []groupSummary{
				{section: section, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}, allStreams: []int64{1}},
				{section: section, matcherIndex: 2, minNS: 10, maxNS: 20, matchingStreams: []int64{1}, allStreams: []int64{1}},
			},
		},
		{
			name:    "keeps the streams of a row whose label value fails the filter out of the matching streams",
			filters: []*labels.Matcher{envNotDev, envOrEmpty},
			row:     labelRowOf(section, "env", "dev", 1),
			want: []groupSummary{
				{section: section, matcherIndex: 0, minNS: 10, maxNS: 20, allStreams: []int64{1}},
				{section: section, matcherIndex: 1, minNS: 10, maxNS: 20, allStreams: []int64{1}},
			},
		},
		{
			name:    "adds a row to no filter when its label name is not the name of a filter",
			filters: []*labels.Matcher{envNotDev},
			row:     labelRowOf(section, "team", "x", 1),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			filters := newSelectorFiltersOf(t, test.filters...)
			rows := newPostingsSectionGroups(true)

			filters.addRow(rows, test.row)

			require.ElementsMatch(t, test.want, summarizeGroups(slices.Collect(maps.Values(rows.groups))))
		})
	}
}

type groupSummary struct {
	section         postings.SectionRef
	matcherIndex    int
	minNS, maxNS    int64
	matchingStreams []int64
	allStreams      []int64
}

// addedRow is a label row, and the matcher or filter that the scan adds it to.
type addedRow struct {
	row          postings.LabelRow
	matcherIndex int
	matches      bool
}

// matchingRow returns a row whose label value satisfies the matcher or filter at matcherIndex.
func matchingRow(section postings.SectionRef, matcherIndex int, minNS, maxNS int64, streams ...int64) addedRow {
	return addedRow{row: rowIn(section, minNS, maxNS, streams...), matcherIndex: matcherIndex, matches: true}
}

// failingRow returns a row whose label value fails the filter at matcherIndex.
func failingRow(section postings.SectionRef, matcherIndex int, minNS, maxNS int64, streams ...int64) addedRow {
	return addedRow{row: rowIn(section, minNS, maxNS, streams...), matcherIndex: matcherIndex, matches: false}
}

// postingsSectionOf returns the groups of a postings section that holds rows.
func postingsSectionOf(trackPresent bool, rows ...addedRow) *postingsSectionGroups {
	groups := newPostingsSectionGroups(trackPresent)
	for _, r := range rows {
		groups.add(r.row, r.matcherIndex, r.matches)
	}
	return groups
}

func rowIn(section postings.SectionRef, minNS, maxNS int64, streams ...int64) postings.LabelRow {
	return postings.LabelRow{Section: section, Name: "app", Value: "loki", StreamIDBitmap: bitmapOfStreams(streams...), MinNS: minNS, MaxNS: maxNS}
}

func summarizeGroups(groups []*rowGroup) []groupSummary {
	summaries := make([]groupSummary, 0, len(groups))
	for _, group := range groups {
		summaries = append(summaries, groupSummary{
			section:         group.section,
			matcherIndex:    group.matcherIndex,
			minNS:           group.minNS,
			maxNS:           group.maxNS,
			matchingStreams: streamIDsOfBitmap(group.matchingStreamIDBitmap),
			allStreams:      streamIDsOfBitmap(group.presentStreamIDBitmap),
		})
	}
	return summaries
}

type matchSummary struct {
	section postings.SectionRef
	streams []int64
	terms   []termSummary
}

type termSummary struct {
	minNS, maxNS    int64
	keepsAllStreams bool
	keptStreams     []int64
}

func labelRowOf(section postings.SectionRef, name, value string, streams ...int64) postings.LabelRow {
	return postings.LabelRow{Section: section, Name: name, Value: value, StreamIDBitmap: bitmapOfStreams(streams...), MinNS: 10, MaxNS: 20}
}

func newSelectorFiltersOf(t *testing.T, filters ...*labels.Matcher) selectorFilters {
	t.Helper()

	compiled, err := compileAll(filters)
	require.NoError(t, err)
	return newSelectorFilters(compiled)
}

// newSelectorRowScanOf returns an empty scan for matcherCount matchers and filterCount filters. The
// scan reads the filters by index only, so their label names do not matter.
func newSelectorRowScanOf(t *testing.T, matcherCount, filterCount int) *selectorRowScan {
	t.Helper()

	filters := make([]*labels.Matcher, filterCount)
	for i := range filters {
		filters[i] = labels.MustNewMatcher(labels.MatchNotEqual, fmt.Sprintf("filter%d", i), "x")
	}
	compiled, err := compileAll(filters)
	require.NoError(t, err)
	return newSelectorRowScan(matcherCount, newSelectorFilters(compiled))
}

// summarizeMatches returns the matches in order, with the time terms of each match sorted by time
// range. The scan builds the terms in no defined order.
func summarizeMatches(matches selectorSectionMatches) []matchSummary {
	var summaries []matchSummary
	for _, match := range matches {
		summary := matchSummary{section: match.section, streams: streamIDsOfBitmap(match.streams)}
		for _, term := range match.timeTerms {
			summary.terms = append(summary.terms, termSummary{
				minNS:           term.minNS,
				maxNS:           term.maxNS,
				keepsAllStreams: term.keepsAllStreams,
				keptStreams:     streamIDsOfBitmap(term.keptStreams),
			})
		}
		slices.SortFunc(summary.terms, func(a, b termSummary) int {
			return cmp.Or(cmp.Compare(a.minNS, b.minNS), cmp.Compare(a.maxNS, b.maxNS))
		})
		summaries = append(summaries, summary)
	}
	return summaries
}

func streamIDsOfBitmap(bitmap memory.Bitmap) []int64 {
	var streams []int64
	for stream := range bitmap.IterValues(true) {
		streams = append(streams, int64(stream))
	}
	return streams
}
