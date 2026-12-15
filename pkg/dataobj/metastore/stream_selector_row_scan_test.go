package metastore

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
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
		require.NoError(t, postingsSection.add(rowIn(sectionA, 30, 40, 2), 0, true))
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
		require.NoError(t, rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{matchingRow(section, 0, 10, 20, 1)}}))
		require.True(t, rs.matchersSelectAnySection())

		require.PanicsWithValue(t, "matcher rows merged after accumulateMatchers cached its result", func() {
			_ = rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{matchingRow(section, 0, 10, 20, 2)}})
		})
	})

	t.Run("merges filter rows after the matchers were accumulated", func(t *testing.T) {
		rs := newSelectorRowScanOf(t, 1, 1)
		require.NoError(t, rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{matchingRow(section, 0, 10, 20, 1, 2)}}))
		require.True(t, rs.matchersSelectAnySection())

		require.NoError(t, rs.scanFilterRows(t.Context(), mockScanner{filterRows: filterRowsOf(
			failingRow(section, 0, 10, 20, 1),
			matchingRow(section, 0, 10, 20, 2),
		)}))

		matches := rs.selectorMatches()
		require.Len(t, matches, 1)
		require.Equal(t, []int64{2}, streamIDsOfBitmap(matches[0].streams))
	})

	t.Run("accepts matcher rows merged after selectorMatches took the accumulators", func(t *testing.T) {
		rs := newSelectorRowScanOf(t, 1, 0)
		require.NoError(t, rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{matchingRow(section, 0, 10, 20, 1)}}))
		require.Len(t, rs.selectorMatches(), 1)

		require.NoError(t, rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{matchingRow(section, 0, 10, 20, 2)}}))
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
				require.NoError(t, rs.scanMatcherRows(t.Context(), mockScanner{matcherRows: rows}))
			}
			for _, rows := range test.filterSections {
				require.NoError(t, rs.scanFilterRows(t.Context(), mockScanner{filterRows: filterRowsOf(rows...)}))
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

			require.NoError(t, filters.addRow(rows, test.row))

			require.ElementsMatch(t, test.want, summarizeGroups(slices.Collect(maps.Values(rows.groups))))
		})
	}
}

func TestBucketedSelectorRowScan(t *testing.T) {
	layout := streams.DefaultShardLayout()
	section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}

	t.Run("panics when selectorMatches runs twice", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		_ = scan.selectorMatches()

		require.PanicsWithValue(t, "the bucketed scan built its matches twice", func() {
			scan.selectorMatches()
		})
	})

	t.Run("panics when the scan is asked whether the matchers select a section after selectorMatches took it", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		_ = scan.selectorMatches()

		require.PanicsWithValue(t, "the bucketed scan was used after it built its matches", func() {
			scan.matchersSelectAnySection()
		})
	})

	t.Run("panics when rows arrive after selectorMatches took the scan", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		_ = scan.selectorMatches()

		require.PanicsWithValue(t, "the bucketed scan was used after it built its matches", func() {
			_ = scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 1, 1)}})
		})
	})

	t.Run("adds a row to every bucket that its span covers", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 2, 4)}}))

		matches := scan.selectorMatches()

		for bucket, sections := range matches.byBucket {
			if bucket >= 2 && bucket <= 4 {
				require.Len(t, sections, 1, "bucket %d", bucket)
			} else {
				require.Empty(t, sections, "bucket %d", bucket)
			}
		}
	})

	t.Run("returns an error when the last bucket of a span is not in the layout", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})

		err := scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 2, 32)}})

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `corrupt index: label row for the label name "app" in obj section 0 has shard bucket span [2, 32], which does not fit the 32 buckets of the layout`)
	})

	t.Run("returns an error when the first bucket of a span is after its last bucket", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})

		err := scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 5, 3)}})

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `corrupt index: label row for the label name "app" in obj section 0 has shard bucket span [5, 3], which does not fit the 32 buckets of the layout`)
	})

	t.Run("keeps the scan empty when a row of the postings section has a span outside the layout", func(t *testing.T) {
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})

		err := scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 3, 3), rowInBuckets(section, 5, 3)}})

		require.Error(t, err)
		require.False(t, scan.matchersSelectAnySection())
	})

	t.Run("returns an error when the first bucket of the span of a filter row is after its last bucket and no matcher selects its logs section", func(t *testing.T) {
		filters := newSelectorFiltersOf(t, labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))
		scan := newBucketedSelectorRowScan(layout, 1, filters)

		err := scan.scanFilterRows(t.Context(), mockScanner{filterRows: []postings.LabelRow{filterRowInBuckets(section, 5, 3, 0)}})

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `corrupt index: label row for the label name "env" in obj section 0 has shard bucket span [5, 3], which does not fit the 32 buckets of the layout`)
	})

	t.Run("returns an error when the last bucket of the span of a filter row is not in the layout and no matcher selects its logs section", func(t *testing.T) {
		filters := newSelectorFiltersOf(t, labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))
		scan := newBucketedSelectorRowScan(layout, 1, filters)

		err := scan.scanFilterRows(t.Context(), mockScanner{filterRows: []postings.LabelRow{filterRowInBuckets(section, 2, 32, 0)}})

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `corrupt index: label row for the label name "env" in obj section 0 has shard bucket span [2, 32], which does not fit the 32 buckets of the layout`)
	})

	t.Run("adds a filter row only when the matchers select its logs section in a bucket that its span covers", func(t *testing.T) {
		sectionA := postings.SectionRef{ObjectPath: "obj", SectionIndex: 1}
		sectionB := postings.SectionRef{ObjectPath: "obj", SectionIndex: 2}
		sectionC := postings.SectionRef{ObjectPath: "obj", SectionIndex: 3}
		filters := newSelectorFiltersOf(t, labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))
		scan := newBucketedSelectorRowScan(layout, 1, filters)
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{
			rowInBuckets(sectionA, 2, 4),
			rowInBuckets(sectionB, 10, 10),
		}}))

		require.NoError(t, scan.scanFilterRows(t.Context(), mockScanner{filterRows: []postings.LabelRow{
			filterRowInBuckets(sectionA, 2, 4, 1),
			filterRowInBuckets(sectionB, 3, 3, 2),
			filterRowInBuckets(sectionB, 9, 11, 3),
			filterRowInBuckets(sectionC, 0, 31, 4),
		}}))

		groupsOfA := []groupSummary{{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}, allStreams: []int64{1}}}
		groupsOfB := []groupSummary{{section: sectionB, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{3}, allStreams: []int64{3}}}
		require.Equal(t, map[int][]groupSummary{
			2: groupsOfA, 3: groupsOfA, 4: groupsOfA,
			9: groupsOfB, 10: groupsOfB, 11: groupsOfB,
		}, filterGroupsByBucket(scan))
	})

	t.Run("uses the filter rows of every bucket to tell which streams have the label of a filter", func(t *testing.T) {
		filters := newSelectorFiltersOf(t, labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))
		scan := newBucketedSelectorRowScan(layout, 1, filters)
		matcherRow := rowIn(section, 10, 50, 1, 2, 3)
		matcherRow.MinShardBucket, matcherRow.MaxShardBucket = 3, 20
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{{row: matcherRow, matcherIndex: 0, matches: true}}}))
		devRow := labelRowOf(section, "env", "dev", 3)
		devRow.MinShardBucket, devRow.MaxShardBucket = 20, 20
		require.NoError(t, scan.scanFilterRows(t.Context(), mockScanner{filterRows: []postings.LabelRow{
			filterRowInBuckets(section, 3, 3, 1),
			devRow,
		}}))

		matches := scan.selectorMatches()

		for bucket := 3; bucket <= 20; bucket++ {
			require.Len(t, matches.byBucket[bucket], 1, "bucket %d", bucket)
			require.Equal(t, []int64{1, 2}, streamIDsOfBitmap(matches.byBucket[bucket][0].streams), "bucket %d", bucket)
		}
	})
}

func TestNewFilterPresenceGroups(t *testing.T) {
	sectionA := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
	sectionB := postings.SectionRef{ObjectPath: "obj", SectionIndex: 1}
	newScan := func(rows ...addedRow) *selectorRowScan {
		scan := newSelectorRowScanOf(t, 1, 2)
		scan.mergeFilterRows(postingsSectionOf(true, rows...))
		return scan
	}

	t.Run("combines the filter rows of all the scans for each logs section and filter", func(t *testing.T) {
		scans := []*selectorRowScan{
			newScan(matchingRow(sectionA, 0, 10, 20, 1), failingRow(sectionA, 0, 10, 20, 2), matchingRow(sectionA, 1, 10, 20, 5)),
			nil,
			newScan(matchingRow(sectionA, 0, 30, 40, 3), failingRow(sectionA, 0, 30, 40, 4), matchingRow(sectionB, 0, 10, 20, 7)),
		}

		presenceGroups := newFilterPresenceGroups(scans)

		require.Equal(t, map[rowGroupKey]filterPresenceSummary{
			{sectionA, 0}: {present: []int64{1, 2, 3, 4}, passing: []int64{1, 3}},
			{sectionA, 1}: {present: []int64{5}, passing: []int64{5}},
			{sectionB, 0}: {present: []int64{7}, passing: []int64{7}},
		}, summarizeFilterPresenceGroups(presenceGroups))
	})

	t.Run("returns no presence when no scan has a filter row", func(t *testing.T) {
		require.Empty(t, newFilterPresenceGroups([]*selectorRowScan{newScan(), nil}))
	})

	t.Run("leaves the row groups of the scans unchanged", func(t *testing.T) {
		first := newScan(matchingRow(sectionA, 0, 10, 20, 2))
		second := newScan(matchingRow(sectionA, 0, 10, 20, 1))

		_ = newFilterPresenceGroups([]*selectorRowScan{first, second})

		require.Equal(t, []groupSummary{{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{2}, allStreams: []int64{2}}}, summarizeGroups(first.filterGroups.groups()))
		require.Equal(t, []groupSummary{{section: sectionA, matcherIndex: 0, minNS: 10, maxNS: 20, matchingStreams: []int64{1}, allStreams: []int64{1}}}, summarizeGroups(second.filterGroups.groups()))
	})
}

type filterPresenceSummary struct {
	present, passing []int64
}

// filterGroupsByBucket returns the summary of the filter row groups of each shard bucket scan that
// has some.
func filterGroupsByBucket(scan *bucketedSelectorRowScan) map[int][]groupSummary {
	byBucket := map[int][]groupSummary{}
	for bucket, bucketScan := range scan.byBucket {
		if bucketScan != nil && len(bucketScan.filterGroups.groups()) > 0 {
			byBucket[bucket] = summarizeGroups(bucketScan.filterGroups.groups())
		}
	}
	return byBucket
}

func summarizeFilterPresenceGroups(presenceGroups filterPresenceGroups) map[rowGroupKey]filterPresenceSummary {
	summaries := map[rowGroupKey]filterPresenceSummary{}
	for key, presence := range presenceGroups {
		summaries[key] = filterPresenceSummary{present: streamIDsOfBitmap(presence.presentStreamIDBitmap), passing: streamIDsOfBitmap(presence.matchingStreamIDBitmap)}
	}
	return summaries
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

// matchingRow returns a row whose label value satisfies the matcher or filter at matcherIndex. The
// filters of newSelectorRowScanOf are filterN!="x", so the value "y" satisfies them.
func matchingRow(section postings.SectionRef, matcherIndex int, minNS, maxNS int64, streams ...int64) addedRow {
	row := rowIn(section, minNS, maxNS, streams...)
	row.Name, row.Value = fmt.Sprintf("filter%d", matcherIndex), "y"
	return addedRow{row: row, matcherIndex: matcherIndex, matches: true}
}

// failingRow returns a row whose label value fails the filter at matcherIndex of
// newSelectorRowScanOf.
func failingRow(section postings.SectionRef, matcherIndex int, minNS, maxNS int64, streams ...int64) addedRow {
	row := rowIn(section, minNS, maxNS, streams...)
	row.Name, row.Value = fmt.Sprintf("filter%d", matcherIndex), "x"
	return addedRow{row: row, matcherIndex: matcherIndex, matches: false}
}

// filterRowsOf returns the label rows of the added rows.
func filterRowsOf(rows ...addedRow) []postings.LabelRow {
	labelRows := make([]postings.LabelRow, len(rows))
	for i, r := range rows {
		labelRows[i] = r.row
	}
	return labelRows
}

// rowInBuckets returns a row of the first matcher whose streams lie in the shard buckets from
// minBucket to maxBucket.
func rowInBuckets(section postings.SectionRef, minBucket, maxBucket uint32) addedRow {
	row := rowIn(section, 1, 2, 0)
	row.MinShardBucket, row.MaxShardBucket = minBucket, maxBucket
	return addedRow{row: row, matcherIndex: 0, matches: true}
}

// filterRowInBuckets returns a row with the label env="prod", which satisfies the filter env!="dev".
// Its streams lie in the shard buckets from minBucket to maxBucket.
func filterRowInBuckets(section postings.SectionRef, minBucket, maxBucket uint32, streams ...int64) postings.LabelRow {
	row := labelRowOf(section, "env", "prod", streams...)
	row.MinShardBucket, row.MaxShardBucket = minBucket, maxBucket
	return row
}

// mockScanner reports the label rows that it holds, as a postings.Scanner does for one postings
// section. It reports the rows as they are, so it does not match names or values.
type mockScanner struct {
	matcherRows []addedRow
	filterRows  []postings.LabelRow
}

func (m mockScanner) ForEachMatchingLabelRow(_ context.Context, fn func(row postings.LabelRow, matcherIndex int) error) error {
	for _, r := range m.matcherRows {
		if err := fn(r.row, r.matcherIndex); err != nil {
			return err
		}
	}
	return nil
}

func (m mockScanner) ForEachLabelRow(_ context.Context, fn func(row postings.LabelRow) error) error {
	for _, row := range m.filterRows {
		if err := fn(row); err != nil {
			return err
		}
	}
	return nil
}

// postingsSectionOf returns the groups of a postings section that holds rows.
func postingsSectionOf(trackPresent bool, rows ...addedRow) *postingsSectionGroups {
	groups := newPostingsSectionGroups(trackPresent)
	for _, r := range rows {
		mustNotFail(groups.add(r.row, r.matcherIndex, r.matches))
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

// newSelectorRowScanOf returns an empty scan for matcherCount matchers and filterCount filters.
// Filter i is filter<i>!="x". A filter row finds its filter by label name, so a row for filter i
// must have the name filter<i>.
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
