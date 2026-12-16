package rowlayout

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

const testTenant = "tenant"

func TestLayoutReader_ReadLayout(t *testing.T) {
	t.Run("returns a layout that places a stream in both logs sections it spans", func(t *testing.T) {
		rows := newTestRows(t)
		records := rows.Logs()
		slices.SortStableFunc(records, func(a, b logs.Record) int { return cmp.Compare(a.StreamID, b.StreamID) })

		layout, err := newTestLayoutReader(t, rows.Streams(), nil,
			fixtures.LogsSection(t, testTenant, records[:4]),
			fixtures.LogsSection(t, testTenant, records[4:]),
		).ReadLayout(t.Context())
		require.NoError(t, err)

		first, err := layout.StreamRowRanges(0, []int64{2, 3})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 2, Start: 2, End: 3}, {StreamID: 3, Start: 3, End: 4}}, first)

		second, err := layout.StreamRowRanges(1, []int64{3})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 3, Start: 0, End: 2}}, second)
	})

	for _, tc := range []struct {
		name        string
		streamsOpts []fixtures.StreamsSectionOpt
		logsOpts    []fixtures.LogSectionOpt
		editStreams func([]streams.Stream)
		wantErr     string
	}{
		{
			name:     "returns an error for a logs section that is sorted by timestamp",
			logsOpts: []fixtures.LogSectionOpt{fixtures.WithBuilderOptions(&logs.BuilderOptions{PageSizeHint: 1024 * 1024, PageMaxRowCount: 10000, SortOrder: logs.SortTimestampDESC})},
			wantErr:  "logs section 0 is not sorted by stream ID",
		},
		{
			name:        "returns an error when the streams section counts a row the logs section lacks",
			editStreams: func(list []streams.Stream) { list[0].Rows++ },
			wantErr:     "the logs sections hold 6 rows and the streams section counts 7",
		},
		{
			name:        "returns an error when the stream IDs of the streams section are not 1, 2, 3 and so on",
			editStreams: func(list []streams.Stream) { list[2].ID = 4 },
			wantErr:     "reading the row offsets of the streams section: stream ID 4 where 3 is next",
		},
		{
			name:        "returns an error when the streams section records no layout",
			streamsOpts: []fixtures.StreamsSectionOpt{fixtures.WithoutStreamsLayout()},
			wantErr:     "the streams section records no layout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := newTestRows(t)
			streamList := rows.Streams()
			if tc.editStreams != nil {
				tc.editStreams(streamList)
			}

			reader := newTestLayoutReader(t, streamList, tc.streamsOpts, fixtures.LogsSection(t, testTenant, rows.Logs(), tc.logsOpts...))

			_, err := reader.ReadLayout(t.Context())
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

// newTestRows returns rows for three streams. The streams hold two, one and three rows.
func newTestRows(t *testing.T) *fixtures.LogFixtureBuilder {
	t.Helper()

	rows := fixtures.NewLogsFixtureBuilder(t)
	rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1").Entry(2, "{}", "a2")
	rows.ForStream(`{app="b"}`).Entry(1, "{}", "b1")
	rows.ForStream(`{app="c"}`).Entry(1, "{}", "c1").Entry(2, "{}", "c2").Entry(3, "{}", "c3")
	return rows
}

// newTestLayoutReader writes one streams section and the given logs sections to a data object, and
// returns a reader for the sections of the object.
func newTestLayoutReader(t *testing.T, streamList []streams.Stream, streamsOpts []fixtures.StreamsSectionOpt, logsSections ...dataobj.SectionBuilder) *LayoutReader {
	t.Helper()

	builders := append([]dataobj.SectionBuilder{fixtures.StreamsSection(t, testTenant, streamList, streamsOpts...)}, logsSections...)
	obj, closer := fixtures.DataObject(t, builders...)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	var streamsSection *streams.Section
	for _, section := range obj.Sections().Filter(streams.CheckSection) {
		opened, err := streams.Open(t.Context(), section)
		require.NoError(t, err)
		streamsSection = opened
	}

	var opened []*logs.Section
	for _, section := range obj.Sections().Filter(logs.CheckSection) {
		logsSection, err := logs.Open(t.Context(), section)
		require.NoError(t, err)
		opened = append(opened, logsSection)
	}
	return NewLayoutReader(streamsSection, opened)
}
