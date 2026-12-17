package logs

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRowLayout_validate(t *testing.T) {
	t.Run("it rejects a section that holds no stream with a valid ID", func(t *testing.T) {
		layout := newTestRowLayout(nil, sectionBounds{startRow: 0, rows: 15, firstStreamID: 0, lastStreamID: 3})

		require.EqualError(t, layout.validate(), "logs section 0 holds the streams 0 to 3")
	})

	t.Run("it rejects a section whose smallest stream is above its largest stream", func(t *testing.T) {
		layout := newTestRowLayout(nil, sectionBounds{startRow: 0, rows: 15, firstStreamID: 3, lastStreamID: 2})

		require.EqualError(t, layout.validate(), "logs section 0 holds the streams 3 to 2")
	})

	t.Run("it rejects a section that starts below the last stream of the section before it", func(t *testing.T) {
		layout := newTestRowLayout(nil,
			sectionBounds{startRow: 0, rows: 8, firstStreamID: 1, lastStreamID: 3},
			sectionBounds{startRow: 8, rows: 7, firstStreamID: 2, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 starts at stream 2, but the section before it ends at stream 3")
	})

	t.Run("it rejects a section that skips a stream after the section before it", func(t *testing.T) {
		layout := newTestRowLayout(nil,
			sectionBounds{startRow: 0, rows: 4, firstStreamID: 1, lastStreamID: 1},
			sectionBounds{startRow: 4, rows: 11, firstStreamID: 3, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "logs section 1 starts at stream 3, but the section before it ends at stream 1")
	})

	t.Run("it rejects streams that are not sorted by ID", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 2, StartRow: 4, Rows: 6}, {StreamID: 1, StartRow: 0, Rows: 4}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "the streams are not sorted by ID: stream 1 follows stream 2")
	})

	t.Run("it rejects a stream that appears twice", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 4}, {StreamID: 1, StartRow: 4, Rows: 6}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "the streams are not sorted by ID: stream 1 follows stream 1")
	})

	t.Run("it accepts the sections and the streams of a valid layout", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 4}, {StreamID: 2, StartRow: 4, Rows: 6}, {StreamID: 3, StartRow: 10, Rows: 5}},
			sectionBounds{startRow: 0, rows: 8, firstStreamID: 1, lastStreamID: 2},
			sectionBounds{startRow: 8, rows: 7, firstStreamID: 2, lastStreamID: 3},
		)

		require.NoError(t, layout.validate())
	})

	t.Run("it accepts a section that starts at the stream after the last stream of the section before it", func(t *testing.T) {
		layout := newTestRowLayout(nil,
			sectionBounds{startRow: 0, rows: 4, firstStreamID: 1, lastStreamID: 1},
			sectionBounds{startRow: 4, rows: 11, firstStreamID: 2, lastStreamID: 3},
		)

		require.NoError(t, layout.validate())
	})

	t.Run("it rejects a stream whose rows end after the last row of the logs sections", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 3, StartRow: 10, Rows: 9}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "stream 3 holds 9 rows from row 10, but the logs sections hold 15 rows")
	})

	t.Run("it rejects a stream with a negative start row", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: -1, Rows: 3}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "stream 1 holds 3 rows from row -1, but the logs sections hold 15 rows")
	})

	t.Run("it rejects a stream with a negative number of rows", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 2, Rows: -1}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "stream 1 holds -1 rows from row 2, but the logs sections hold 15 rows")
	})

	t.Run("it rejects a stream whose end row overflows", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: math.MaxInt64, Rows: 5}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		require.EqualError(t, layout.validate(), "stream 1 holds 5 rows from row 9223372036854775807, but the logs sections hold 15 rows")
	})

	t.Run("it rejects a stream that starts before the end of the stream before it", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 10}, {StreamID: 2, StartRow: 5, Rows: 15}},
			sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2},
		)

		require.EqualError(t, layout.validate(), "stream 2 starts at row 5, but stream 1 holds the rows up to row 10")
	})

	t.Run("it rejects a stream that starts before the stream before it", func(t *testing.T) {
		layout := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 10, Rows: 10}, {StreamID: 2, StartRow: 0, Rows: 10}},
			sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2},
		)

		require.EqualError(t, layout.validate(), "stream 2 starts at row 0, but stream 1 holds the rows up to row 20")
	})
}

func TestRowLayout_StreamRowRanges(t *testing.T) {
	// Three streams hold the rows [0, 4), [4, 10) and [10, 15). Stream 2 spans both sections.
	streamRowSpans := []StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 4}, {StreamID: 2, StartRow: 4, Rows: 6}, {StreamID: 3, StartRow: 10, Rows: 5}}
	layout := newTestRowLayout(streamRowSpans,
		sectionBounds{startRow: 0, rows: 8, firstStreamID: 1, lastStreamID: 2},
		sectionBounds{startRow: 8, rows: 7, firstStreamID: 2, lastStreamID: 3},
	)

	t.Run("it clips a stream that spans sections to each section", func(t *testing.T) {
		first, err := layout.StreamRowRanges(0, []int64{1, 2})
		require.NoError(t, err)
		require.Equal(t, StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 4}, {StreamID: 2, SectionStartRow: 4, SectionEndRow: 8}}, first)

		second, err := layout.StreamRowRanges(1, []int64{2, 3})
		require.NoError(t, err)
		require.Equal(t, StreamRowRanges{{StreamID: 2, SectionStartRow: 0, SectionEndRow: 2}, {StreamID: 3, SectionStartRow: 2, SectionEndRow: 7}}, second)
	})

	t.Run("it skips the streams of the layout between the streams to read", func(t *testing.T) {
		single := newTestRowLayout(streamRowSpans, sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3})

		ranges, err := single.StreamRowRanges(0, []int64{1, 3})

		require.NoError(t, err)
		require.Equal(t, StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 4}, {StreamID: 3, SectionStartRow: 10, SectionEndRow: 15}}, ranges)
	})

	t.Run("it finds the first stream to read after the first streams of the layout", func(t *testing.T) {
		ranges, err := layout.StreamRowRanges(1, []int64{3})

		require.NoError(t, err)
		require.Equal(t, StreamRowRanges{{StreamID: 3, SectionStartRow: 2, SectionEndRow: 7}}, ranges)
	})

	t.Run("it returns no range for no stream", func(t *testing.T) {
		ranges, err := layout.StreamRowRanges(0, nil)
		require.NoError(t, err)
		require.NotNil(t, ranges)
		require.Empty(t, ranges)
	})

	t.Run("it rejects a section that the layout does not hold", func(t *testing.T) {
		_, err := layout.StreamRowRanges(2, []int64{1})
		require.EqualError(t, err, "the layout holds no logs section 2")

		_, err = layout.StreamRowRanges(-1, []int64{1})
		require.EqualError(t, err, "the layout holds no logs section -1")
	})

	t.Run("it rejects streams to read that are not in ascending order", func(t *testing.T) {
		_, err := layout.StreamRowRanges(0, []int64{2, 1})
		require.EqualError(t, err, "the streams to read are not in ascending order: stream 1 follows stream 2")

		_, err = layout.StreamRowRanges(0, []int64{1, 1})
		require.EqualError(t, err, "the streams to read are not in ascending order: stream 1 follows stream 1")
	})

	t.Run("it rejects a stream that the layout holds no rows for", func(t *testing.T) {
		gap := newTestRowLayout(
			[]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 4}, {StreamID: 3, StartRow: 10, Rows: 5}},
			sectionBounds{startRow: 0, rows: 15, firstStreamID: 1, lastStreamID: 3},
		)

		_, err := gap.StreamRowRanges(0, []int64{0, 1})
		require.EqualError(t, err, "the layout holds no rows for stream 0")

		_, err = gap.StreamRowRanges(0, []int64{1, 2})
		require.EqualError(t, err, "the layout holds no rows for stream 2")

		_, err = gap.StreamRowRanges(0, []int64{1, 9})
		require.EqualError(t, err, "the layout holds no rows for stream 9")
	})

	t.Run("it rejects a stream that has no rows in the section", func(t *testing.T) {
		_, err := layout.StreamRowRanges(0, []int64{3})

		require.EqualError(t, err, "stream 3 has no rows in the section")
	})

	t.Run("it rejects a stream that ends where the section starts", func(t *testing.T) {
		touching := newTestRowLayout([]StreamRowSpan{{StreamID: 2, StartRow: 4, Rows: 6}},
			sectionBounds{startRow: 0, rows: 10, firstStreamID: 1, lastStreamID: 2},
			sectionBounds{startRow: 10, rows: 5, firstStreamID: 3, lastStreamID: 3},
		)

		_, err := touching.StreamRowRanges(1, []int64{2})

		require.EqualError(t, err, "stream 2 has no rows in the section")
	})

	t.Run("it rejects a stream whose ID is outside the stream ID range of the section", func(t *testing.T) {
		misplaced := newTestRowLayout([]StreamRowSpan{{StreamID: 3, StartRow: 4, Rows: 4}}, layout.logsSections...)

		_, err := misplaced.StreamRowRanges(0, []int64{3})

		require.EqualError(t, err, "stream 3 has rows in the section, but the section holds the streams 1 to 2")
	})

	t.Run("it rejects a stream that starts before the section and is not its first stream", func(t *testing.T) {
		early := newTestRowLayout([]StreamRowSpan{{StreamID: 3, StartRow: 7, Rows: 8}}, layout.logsSections...)

		_, err := early.StreamRowRanges(1, []int64{3})

		require.EqualError(t, err, "stream 3 starts at the start of the section or before it, but the first stream of the section is stream 2")
	})

	t.Run("it rejects a stream that ends after the section and is not its last stream", func(t *testing.T) {
		long := newTestRowLayout([]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 10}}, layout.logsSections...)

		_, err := long.StreamRowRanges(0, []int64{1})

		require.EqualError(t, err, "stream 1 ends at the end of the section or after it, but the last stream of the section is stream 2")
	})

	t.Run("it rejects a stream that starts at the start of the section and is not its first stream", func(t *testing.T) {
		single := newTestRowLayout([]StreamRowSpan{{StreamID: 2, StartRow: 0, Rows: 10}}, sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2})

		_, err := single.StreamRowRanges(0, []int64{2})

		require.EqualError(t, err, "stream 2 starts at the start of the section or before it, but the first stream of the section is stream 1")
	})

	t.Run("it rejects a stream that ends at the end of the section and is not its last stream", func(t *testing.T) {
		single := newTestRowLayout([]StreamRowSpan{{StreamID: 1, StartRow: 0, Rows: 20}}, sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2})

		_, err := single.StreamRowRanges(0, []int64{1})

		require.EqualError(t, err, "stream 1 ends at the end of the section or after it, but the last stream of the section is stream 2")
	})

	t.Run("it rejects the first stream of the section when it starts after the start of the section", func(t *testing.T) {
		single := newTestRowLayout([]StreamRowSpan{{StreamID: 1, StartRow: 3, Rows: 7}}, sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2})

		_, err := single.StreamRowRanges(0, []int64{1})

		require.EqualError(t, err, "stream 1 is the first stream of the section, but it starts after the start of the section")
	})

	t.Run("it rejects the last stream of the section when it ends before the end of the section", func(t *testing.T) {
		single := newTestRowLayout([]StreamRowSpan{{StreamID: 2, StartRow: 10, Rows: 5}}, sectionBounds{startRow: 0, rows: 20, firstStreamID: 1, lastStreamID: 2})

		_, err := single.StreamRowRanges(0, []int64{2})

		require.EqualError(t, err, "stream 2 is the last stream of the section, but it ends before the end of the section")
	})
}

// newTestRowLayout returns a layout of the given logs sections that locates the given streams.
func newTestRowLayout(streamRowSpans []StreamRowSpan, sections ...sectionBounds) *RowLayout {
	var totalRows int64
	for _, section := range sections {
		totalRows += section.rows
	}
	return &RowLayout{logsSections: sections, totalRows: totalRows, streamRowSpans: streamRowSpans}
}
