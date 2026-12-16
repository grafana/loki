package rowlayout

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
)

func TestLayout_validate(t *testing.T) {
	t.Run("it rejects a section that holds a stream the streams section does not hold", func(t *testing.T) {
		layout := newTestLayout(sectionBounds{start: 0, rows: 15, firstStream: 1, lastStream: 4})

		require.EqualError(t, layout.validate(), "logs section 0 holds streams 1 to 4, but the streams section holds streams 1 to 3")
	})

	t.Run("it rejects a section that starts below the last stream of the section before it", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 8, firstStream: 1, lastStream: 3},
			sectionBounds{start: 8, rows: 7, firstStream: 2, lastStream: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 starts at stream 2, but the section before it ends at stream 3")
	})

	t.Run("it rejects a section that skips a stream after the section before it", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 4, firstStream: 1, lastStream: 1},
			sectionBounds{start: 4, rows: 11, firstStream: 3, lastStream: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 starts at stream 3, but the section before it ends at stream 1")
	})

	t.Run("it rejects a section that starts outside its first stream", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 8, firstStream: 1, lastStream: 2},
			sectionBounds{start: 8, rows: 7, firstStream: 3, lastStream: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 does not start in stream 3 or does not end in stream 3")
	})

	t.Run("it rejects a section that starts after the end of its first stream", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 10, firstStream: 1, lastStream: 2},
			sectionBounds{start: 10, rows: 5, firstStream: 2, lastStream: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 does not start in stream 2 or does not end in stream 3")
	})

	t.Run("it rejects a section that ends before the start of its last stream", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 4, firstStream: 1, lastStream: 2},
			sectionBounds{start: 4, rows: 11, firstStream: 3, lastStream: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 0 does not start in stream 1 or does not end in stream 2")
	})

	t.Run("it rejects a section that ends outside its last stream", func(t *testing.T) {
		layout := newTestLayout(
			sectionBounds{start: 0, rows: 8, firstStream: 1, lastStream: 2},
			sectionBounds{start: 8, rows: 7, firstStream: 2, lastStream: 2},
		)

		require.EqualError(t, layout.validate(), "logs section 1 does not start in stream 2 or does not end in stream 2")
	})
}

func TestLayout_StreamRowRanges(t *testing.T) {
	layout := newTestLayout(
		sectionBounds{start: 0, rows: 8, firstStream: 1, lastStream: 2},
		sectionBounds{start: 8, rows: 7, firstStream: 2, lastStream: 3},
	)

	t.Run("it clips a stream that spans sections to each section", func(t *testing.T) {
		first, err := layout.StreamRowRanges(0, []int64{1, 2})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 1, Start: 0, End: 4}, {StreamID: 2, Start: 4, End: 8}}, first)

		second, err := layout.StreamRowRanges(1, []int64{2, 3})
		require.NoError(t, err)
		require.Equal(t, logs.StreamRowRanges{{StreamID: 2, Start: 0, End: 2}, {StreamID: 3, Start: 2, End: 7}}, second)
	})

	t.Run("it rejects a stream to read that has no rows in the section", func(t *testing.T) {
		_, err := layout.StreamRowRanges(0, []int64{1, 3})

		require.EqualError(t, err, "stream 3 has no rows in the section")
	})

	t.Run("it rejects streams to read that do not strictly ascend", func(t *testing.T) {
		_, err := layout.StreamRowRanges(0, []int64{2, 1})
		require.EqualError(t, err, "the streams to read do not strictly ascend: stream 1 follows stream 2")

		_, err = layout.StreamRowRanges(0, []int64{1, 1})
		require.EqualError(t, err, "the streams to read do not strictly ascend: stream 1 follows stream 1")
	})

	t.Run("it rejects a stream to read that the streams section does not hold", func(t *testing.T) {
		_, err := layout.StreamRowRanges(0, []int64{1, 4})
		require.EqualError(t, err, "the streams section has no stream 4")

		_, err = layout.StreamRowRanges(0, []int64{0})
		require.EqualError(t, err, "the streams section has no stream 0")
	})

	t.Run("it rejects a stream to read that ends where the section starts", func(t *testing.T) {
		touching := newTestLayout(sectionBounds{start: 10, rows: 5, firstStream: 3, lastStream: 3})

		_, err := touching.StreamRowRanges(0, []int64{2})

		require.EqualError(t, err, "stream 2 has no rows in the section")
	})
}

// newTestLayout returns a layout of three streams that hold the rows [0, 4), [4, 10) and [10, 15),
// with the given logs sections.
func newTestLayout(sections ...sectionBounds) *Layout {
	return &Layout{logsSections: sections, offsets: []int64{0, 4, 10, 15}}
}
