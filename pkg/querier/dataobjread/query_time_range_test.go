package dataobjread

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestNewQueryTimeRange(t *testing.T) {
	t.Run("returns a time range without hints when the request has no hint list", func(t *testing.T) {
		timeRange := NewQueryTimeRange(at(0), at(100), nil)

		require.False(t, timeRange.hasHints())
	})

	t.Run("returns a time range without hints when the request has an empty hint list", func(t *testing.T) {
		timeRange := NewQueryTimeRange(at(0), at(100), []logproto.HintTimeRange{})

		require.False(t, timeRange.hasHints())
	})

	t.Run("returns a time range with hints when every hint range lies outside the window", func(t *testing.T) {
		timeRange := NewQueryTimeRange(at(0), at(100), []logproto.HintTimeRange{hintRange(200, 300)})

		require.True(t, timeRange.hasHints())
	})

	t.Run("clips the hint ranges to the window", func(t *testing.T) {
		timeRange := NewQueryTimeRange(at(20), at(50), []logproto.HintTimeRange{hintRange(0, 100)})

		start, end, ok := timeRange.window()
		require.True(t, ok)
		requireSameInstant(t, at(20), start)
		requireSameInstant(t, at(50), end)
		require.Equal(t, logs.NewTimeRangesRowPredicate([]logs.TimeRange{{Start: at(20), End: at(50)}}), timeRange.predicate)
	})

	t.Run("sets the half-open window of the query as the predicate without hints", func(t *testing.T) {
		timeRange := NewQueryTimeRange(at(1), at(5), nil)

		require.Equal(t, logs.TimeRangeRowPredicate{
			StartTime:    at(1),
			EndTime:      at(5),
			IncludeStart: true,
			IncludeEnd:   false,
		}, timeRange.predicate)
	})

	t.Run("sets the hint ranges as the predicate in place of the window", func(t *testing.T) {
		timeRange := newTestTimeRange(hintRange(60, 70), hintRange(10, 20))

		require.Equal(t, logs.NewTimeRangesRowPredicate([]logs.TimeRange{
			{Start: at(10), End: at(20)},
			{Start: at(60), End: at(70)},
		}), timeRange.predicate)
	})
}

func TestQueryTimeRange_window(t *testing.T) {
	t.Run("returns the query window without hints", func(t *testing.T) {
		start, end, ok := newTestTimeRange().window()

		require.True(t, ok)
		requireSameInstant(t, at(0), start)
		requireSameInstant(t, at(100), end)
	})

	t.Run("returns the bounds of the hint ranges", func(t *testing.T) {
		start, end, ok := newTestTimeRange(hintRange(40, 50), hintRange(10, 20)).window()

		require.True(t, ok)
		requireSameInstant(t, at(10), start)
		requireSameInstant(t, at(50), end)
	})

	t.Run("reports no window when no hint range lies inside the query window", func(t *testing.T) {
		_, _, ok := newTestTimeRange(hintRange(200, 300)).window()

		require.False(t, ok)
	})

	t.Run("reports no window when every hint range is empty", func(t *testing.T) {
		_, _, ok := newTestTimeRange(hintRange(5, 5), hintRange(7, 6)).window()

		require.False(t, ok)
	})
}

func TestQueryTimeRange_admitsSection(t *testing.T) {
	timeRange := newTestTimeRange(hintRange(10, 20), hintRange(40, 50))

	for _, tc := range []struct {
		name       string
		start, end int
		want       bool
	}{
		{"keeps a section inside a range", 12, 15, true},
		{"keeps a section that spans two ranges", 5, 60, true},
		{"keeps a section that ends exactly at the start of a range", 0, 10, true},
		{"skips a section that starts exactly at the end of a range", 20, 30, false},
		{"skips a section between two ranges", 25, 35, false},
		{"skips a section before every range", 1, 5, false},
		{"skips a section after every range", 60, 70, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, timeRange.admitsSection(&metastore.DataobjSectionDescriptor{Start: at(tc.start), End: at(tc.end)}))
		})
	}

	t.Run("keeps a section with an unknown time range", func(t *testing.T) {
		require.True(t, timeRange.admitsSection(&metastore.DataobjSectionDescriptor{Start: epoch, End: epoch}))
	})

	t.Run("keeps a section with a known start and an unknown end", func(t *testing.T) {
		require.True(t, timeRange.admitsSection(&metastore.DataobjSectionDescriptor{Start: at(5), End: epoch}))
	})

	t.Run("skips a section with an unknown start and a known end that no range overlaps", func(t *testing.T) {
		require.False(t, timeRange.admitsSection(&metastore.DataobjSectionDescriptor{Start: epoch, End: at(5)}))
	})

	t.Run("keeps every section without hints", func(t *testing.T) {
		require.True(t, newTestTimeRange().admitsSection(&metastore.DataobjSectionDescriptor{Start: at(1), End: at(2)}))
	})
}

func TestQueryTimeRange_admittedSections(t *testing.T) {
	section := func(idx int64, start, end int) *metastore.DataobjSectionDescriptor {
		return &metastore.DataobjSectionDescriptor{
			SectionKey: metastore.SectionKey{ObjectPath: "object", SectionIdx: idx},
			Start:      at(start),
			End:        at(end),
		}
	}
	batch := metastore.DataobjSectionDescriptors{section(0, 0, 5), section(1, 12, 15), section(2, 25, 35), section(3, 45, 55)}

	t.Run("returns the sections that a hint range overlaps in their order", func(t *testing.T) {
		got := newTestTimeRange(hintRange(10, 20), hintRange(40, 50)).admittedSections(batch)

		require.Equal(t, metastore.DataobjSectionDescriptors{batch[1], batch[3]}, got)
	})

	t.Run("returns no section when no hint range overlaps one", func(t *testing.T) {
		require.Empty(t, newTestTimeRange(hintRange(60, 70)).admittedSections(batch))
	})

	t.Run("returns every section without hints", func(t *testing.T) {
		require.Equal(t, batch, newTestTimeRange().admittedSections(batch))
	})
}
