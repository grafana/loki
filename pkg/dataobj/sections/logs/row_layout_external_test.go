package logs_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
)

const testTenant = "tenant"

func TestNewRowLayout(t *testing.T) {
	t.Run("returns a layout that places a stream in both logs sections it spans", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1").Entry(2, "{}", "a2")
		rows.ForStream(`{app="b"}`).Entry(1, "{}", "b1")
		rows.ForStream(`{app="c"}`).Entry(1, "{}", "c1").Entry(2, "{}", "c2").Entry(3, "{}", "c3")
		records := rows.Logs()
		slices.SortStableFunc(records, func(a, b logs.Record) int { return cmp.Compare(a.StreamID, b.StreamID) })

		sections := openLogsSections(t,
			fixtures.LogsSection(t, testTenant, records[:4]),
			fixtures.LogsSection(t, testTenant, records[4:]),
		)
		streamRowSpans := []logs.StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 2}, {StreamID: 2, StartRow: 2, Rows: 1}, {StreamID: 3, StartRow: 3, Rows: 3}}

		layout, err := logs.NewRowLayout(sections, streamRowSpans)
		require.NoError(t, err)

		first, err := layout.StreamRowRanges(0, []int64{2, 3})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 2, SectionStartRow: 2, SectionEndRow: 3}, {StreamID: 3, SectionStartRow: 3, SectionEndRow: 4}}, first)

		second, err := layout.StreamRowRanges(1, []int64{3})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 3, SectionStartRow: 0, SectionEndRow: 2}}, second)
	})

	t.Run("returns an error for a logs section that is sorted by timestamp", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1")
		sortedByTimestamp := fixtures.WithBuilderOptions(&logs.BuilderOptions{PageSizeHint: 1024 * 1024, PageMaxRowCount: 10000, SortOrder: logs.SortTimestampDESC})

		sections := openLogsSections(t, fixtures.LogsSection(t, testTenant, rows.Logs(), sortedByTimestamp))

		_, err := logs.NewRowLayout(sections, nil)
		require.EqualError(t, err, "logs section 0 is not sorted by stream ID")
	})

	t.Run("returns an error when a logs section skips a stream after the section before it", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1")
		rows.ForStream(`{app="b"}`).Entry(1, "{}", "b1")
		rows.ForStream(`{app="c"}`).Entry(1, "{}", "c1")
		records := rows.Logs()
		slices.SortStableFunc(records, func(a, b logs.Record) int { return cmp.Compare(a.StreamID, b.StreamID) })

		sections := openLogsSections(t,
			fixtures.LogsSection(t, testTenant, records[:1]),
			fixtures.LogsSection(t, testTenant, records[2:]),
		)

		_, err := logs.NewRowLayout(sections, nil)
		require.EqualError(t, err, "logs section 1 starts at stream 3, but the section before it ends at stream 1")
	})

	t.Run("returns an error when the streams are not sorted by ID", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1")
		rows.ForStream(`{app="b"}`).Entry(1, "{}", "b1")
		records := rows.Logs()
		slices.SortStableFunc(records, func(a, b logs.Record) int { return cmp.Compare(a.StreamID, b.StreamID) })

		sections := openLogsSections(t, fixtures.LogsSection(t, testTenant, records))
		streamRowSpans := []logs.StreamRowSpan{{StreamID: 2, StartRow: 1, Rows: 1}, {StreamID: 1, StartRow: 0, Rows: 1}}

		_, err := logs.NewRowLayout(sections, streamRowSpans)
		require.EqualError(t, err, "the streams are not sorted by ID: stream 1 follows stream 2")
	})
}

// openLogsSections writes the logs sections to a data object, and returns them opened, in order.
func openLogsSections(t *testing.T, builders ...dataobj.SectionBuilder) []*logs.Section {
	t.Helper()

	obj, closer := fixtures.DataObject(t, builders...)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	var opened []*logs.Section
	for _, section := range obj.Sections().Filter(logs.CheckSection) {
		logsSection, err := logs.Open(t.Context(), section)
		require.NoError(t, err)
		opened = append(opened, logsSection)
	}
	return opened
}
