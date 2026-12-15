package dataobjread

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// Stream 1 holds rows [0, 4), stream 2 holds [4, 10) and stream 3 holds [10, 15). Section 0 holds
// rows [0, 8) and section 1 holds [8, 15), so stream 2 spans both.
var testSpans = map[int64]streams.RowSpan{
	1: {Start: 0, Rows: 4},
	2: {Start: 4, Rows: 6},
	3: {Start: 10, Rows: 5},
}

func TestPlaceSections(t *testing.T) {
	t.Run("it rejects a section that starts below the last stream of the section before it", func(t *testing.T) {
		_, _, outcome := placeSections([]sectionScan{newScan(0, 8, 1, 3), newScan(1, 7, 2, 3)})

		require.Equal(t, rangesSectionOrder, outcome)
	})
}

func TestCheckLayout(t *testing.T) {
	places := map[int]sectionPlace{0: {start: 0, rows: 8}, 1: {start: 8, rows: 7}}

	t.Run("it rejects a section that starts outside its first stream", func(t *testing.T) {
		scans := []sectionScan{newScan(0, 8, 1, 2), newScan(1, 7, 3, 3)}

		require.Equal(t, rangesSectionBounds, checkLayout(scans, places, testSpans, 15, 15))
	})

	t.Run("it rejects a section that ends outside its last stream", func(t *testing.T) {
		scans := []sectionScan{newScan(0, 8, 1, 2), newScan(1, 7, 2, 2)}

		require.Equal(t, rangesSectionBounds, checkLayout(scans, places, testSpans, 15, 15))
	})
}

func TestRowLayout_rangesFor(t *testing.T) {
	layout := &rowLayout{
		places: map[int]sectionPlace{0: {start: 0, rows: 8}, 1: {start: 8, rows: 7}},
		spans:  testSpans,
	}

	t.Run("it clips a stream that spans sections to each section", func(t *testing.T) {
		first, outcome := layout.rangesFor(0, []int64{2, 1})
		require.Equal(t, rangesUsed, outcome)
		require.Equal(t, []logs.StreamRowRange{{StreamID: 1, Start: 0, End: 4}, {StreamID: 2, Start: 4, End: 8}}, first)

		second, outcome := layout.rangesFor(1, []int64{2, 3})
		require.Equal(t, rangesUsed, outcome)
		require.Equal(t, []logs.StreamRowRange{{StreamID: 2, Start: 0, End: 2}, {StreamID: 3, Start: 2, End: 7}}, second)
	})

	t.Run("it rejects a stream to read that has no rows in the section", func(t *testing.T) {
		_, outcome := layout.rangesFor(0, []int64{1, 3})

		require.Equal(t, rangesStreamNoRows, outcome)
	})

	t.Run("it rejects a stream to read that ends where the section starts", func(t *testing.T) {
		touching := &rowLayout{places: map[int]sectionPlace{0: {start: 10, rows: 5}}, spans: testSpans}

		_, outcome := touching.rangesFor(0, []int64{2})

		require.Equal(t, rangesStreamNoRows, outcome)
	})
}

// newScan returns the scan of a logs section that is sorted by stream ID.
func newScan(idx int, rows, minID, maxID int64) sectionScan {
	return sectionScan{
		idx:            idx,
		sortedByStream: true,
		hasStreamIDs:   true,
		streamIDs:      logs.StreamIDInfo{Rows: rows, Min: minID, Max: maxID},
	}
}
