package logs

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/rangeset"
)

// StreamRowSpan holds where the rows of one stream sit in the row sequence of a data object, as a
// start row and a number of rows. The streams section records both values.
type StreamRowSpan struct {
	StreamID int64

	// StartRow is the first row of the stream in the row sequence of all logs sections of the
	// object, not in the rows of one logs section.
	StartRow int64

	Rows int64
}

// StreamRowRange is the half-open range [SectionStartRow, SectionEndRow) of rows that belong to one
// stream. The range counts rows from the start of one logs section.
type StreamRowRange struct {
	StreamID                       int64
	SectionStartRow, SectionEndRow int64
}

// StreamRowRanges is a list of [StreamRowRange] values. A valid list is sorted by row, and its
// ranges do not overlap.
type StreamRowRanges []StreamRowRange

// ToRangeSet returns the rows of the ranges as a set of dataset row numbers.
func (r StreamRowRanges) ToRangeSet() rangeset.Set {
	rows := make([]rangeset.Range, len(r))
	for i, rng := range r {
		rows[i] = rangeset.Range{Start: uint64(rng.SectionStartRow), End: uint64(rng.SectionEndRow)}
	}
	return rangeset.From(rows...)
}

// ToValuedRowRanges returns the ranges as dataset ranges that hold the stream ID as value.
func (r StreamRowRanges) ToValuedRowRanges() []dataset.ValuedRowRange {
	values := make([]dataset.ValuedRowRange, len(r))
	for i, rng := range r {
		values[i] = dataset.ValuedRowRange{Start: rng.SectionStartRow, End: rng.SectionEndRow, Value: rng.StreamID}
	}
	return values
}

// sectionBounds holds where one logs section starts in the row sequence of the object, and how many
// rows it has. It also holds the smallest and largest stream ID in the section. A RowLayout has one
// for each logs section.
type sectionBounds struct {
	startRow      int64 // First row of the section in the row sequence.
	rows          int64 // Number of rows in the section.
	firstStreamID int64 // Smallest stream ID in the section. It is the stream of the first row.
	lastStreamID  int64 // Largest stream ID in the section. It is the stream of the last row.
}

// RowLayout locates the logs sections and some streams in the row sequence of one tenant in a data
// object. The row sequence holds the rows of all logs sections, in section order. A RowLayout is
// immutable, so it is safe for concurrent use.
type RowLayout struct {
	// Element i is logs section i. The row sequence is sorted by stream ID, and each logs section
	// is a consecutive slice of it. The streams section records a stream layout, which means the
	// logs sections sort their rows by the stream IDs of the streams section.
	logsSections []sectionBounds

	// totalRows is the number of rows in all logs sections.
	totalRows int64

	// streamRowSpans holds the row span of each stream that the layout locates, sorted by stream ID
	// in ascending order. The rows of a stream start after the rows of all streams with a smaller
	// ID.
	streamRowSpans []StreamRowSpan
}

// NewRowLayout returns the layout of the data object that holds logsSections, with the rows of the
// streams in streamRowSpans. All sections belong to one tenant. logsSections must hold all the logs
// sections of the tenant in section order, so element i is logs section i. The rows of a section
// start after the rows of all earlier sections.
//
// The layout keeps streamRowSpans, so the caller must not change it.
//
// It reads the metadata of the logs sections only. It returns an error when one of these does not
// hold:
//   - Each logs section is sorted by stream ID in ascending order.
//   - Each logs section has rows and stream-ID statistics in its metadata.
//   - Each logs section has a smallest stream ID of at least 1, and not above its largest ID.
//   - Each logs section starts in the last stream of the section before it, or in the next stream.
//   - streamRowSpans is sorted by stream ID, and holds each stream once.
//   - Each stream holds rows inside the row sequence, and starts after the last row of the stream
//     before it.
//
// NewRowLayout does not check which logs sections hold the rows of a stream.
// [RowLayout.StreamRowRanges] does.
func NewRowLayout(logsSections []*Section, streamRowSpans []StreamRowSpan) (*RowLayout, error) {
	var (
		bounds    = make([]sectionBounds, 0, len(logsSections))
		totalRows int64
	)
	for idx, section := range logsSections {
		column, direction, err := section.PrimarySortOrder()
		if err != nil {
			return nil, fmt.Errorf("logs section %d: reading the sort order: %w", idx, err)
		}
		if column != ColumnTypeStreamID || direction != SortDirectionAscending {
			return nil, fmt.Errorf("logs section %d is not sorted by stream ID", idx)
		}
		info, err := section.StreamIDInfo()
		if err != nil {
			return nil, fmt.Errorf("logs section %d: %w", idx, err)
		}

		bounds = append(bounds, sectionBounds{startRow: totalRows, rows: info.Rows, firstStreamID: info.Min, lastStreamID: info.Max})
		totalRows += info.Rows
	}

	layout := &RowLayout{logsSections: bounds, totalRows: totalRows, streamRowSpans: streamRowSpans}
	if err := layout.validate(); err != nil {
		return nil, err
	}
	return layout, nil
}

// validate returns an error for the first check that fails. It does not check the sort order of the
// logs sections. [NewRowLayout] checks it.
func (l *RowLayout) validate() error {
	for i, logsSection := range l.logsSections {
		if logsSection.firstStreamID < 1 || logsSection.firstStreamID > logsSection.lastStreamID {
			return fmt.Errorf("logs section %d holds the streams %d to %d", i, logsSection.firstStreamID, logsSection.lastStreamID)
		}
		// A stream has at least one row, so a section starts in the last stream of the section
		// before it, or in the stream after that stream.
		if i > 0 {
			previousLast := l.logsSections[i-1].lastStreamID
			if logsSection.firstStreamID != previousLast && logsSection.firstStreamID != previousLast+1 {
				return fmt.Errorf("logs section %d starts at stream %d, but the section before it ends at stream %d", i, logsSection.firstStreamID, previousLast)
			}
		}
	}

	for i, span := range l.streamRowSpans {
		// Compare Rows with the rows after StartRow, so the check cannot overflow.
		if span.StartRow < 0 || span.Rows < 0 || span.Rows > l.totalRows-span.StartRow {
			return fmt.Errorf("stream %d holds %d rows from row %d, but the logs sections hold %d rows", span.StreamID, span.Rows, span.StartRow, l.totalRows)
		}
		if i == 0 {
			continue
		}

		previous := l.streamRowSpans[i-1]
		if span.StreamID <= previous.StreamID {
			return fmt.Errorf("the streams are not sorted by ID: stream %d follows stream %d", span.StreamID, previous.StreamID)
		}
		if previousEnd := previous.StartRow + previous.Rows; span.StartRow < previousEnd {
			return fmt.Errorf("stream %d starts at row %d, but stream %d holds the rows up to row %d", span.StreamID, span.StartRow, previous.StreamID, previousEnd)
		}
	}
	return nil
}

// StreamRowRanges returns the row range of each stream in streamIDs, clipped to logs section
// sectionIdx. A range counts rows from the start of the section. The ranges follow the order of
// streamIDs, which must ascend strictly. They are sorted by row and do not overlap.
//
// An empty streamIDs gives an empty result that is not nil.
func (l *RowLayout) StreamRowRanges(sectionIdx int, streamIDs []int64) (StreamRowRanges, error) {
	if sectionIdx < 0 || sectionIdx >= len(l.logsSections) {
		return nil, fmt.Errorf("the layout holds no logs section %d", sectionIdx)
	}
	logsSection := l.logsSections[sectionIdx]
	sectionEnd := logsSection.startRow + logsSection.rows

	ranges := make(StreamRowRanges, 0, len(streamIDs))
	if len(streamIDs) == 0 {
		return ranges, nil
	}

	// Both lists ascend, so one binary search finds the first stream and a walk finds the others.
	next, _ := slices.BinarySearchFunc(l.streamRowSpans, streamIDs[0], func(streamRowSpan StreamRowSpan, id int64) int {
		return cmp.Compare(streamRowSpan.StreamID, id)
	})
	for i, id := range streamIDs {
		if i > 0 && id <= streamIDs[i-1] {
			return nil, fmt.Errorf("the streams to read are not in ascending order: stream %d follows stream %d", id, streamIDs[i-1])
		}
		for next < len(l.streamRowSpans) && l.streamRowSpans[next].StreamID < id {
			next++
		}
		if next == len(l.streamRowSpans) || l.streamRowSpans[next].StreamID != id {
			return nil, fmt.Errorf("the layout holds no rows for stream %d", id)
		}
		streamRowSpan := l.streamRowSpans[next]
		streamEnd := streamRowSpan.StartRow + streamRowSpan.Rows

		// Clip the stream to the section, and count its rows from the start of the section. A stream
		// with no rows in the section is an error, not a skip. A skip would hide a mismatch between
		// streamIDs and the object.
		start := max(streamRowSpan.StartRow, logsSection.startRow)
		end := min(streamEnd, sectionEnd)
		if end <= start {
			return nil, fmt.Errorf("stream %d has no rows in the section", id)
		}

		// Check the rows against the statistics of the logs section. The section is sorted by
		// stream ID, so its first row belongs to its first stream and its last row to its last
		// stream. Any other stream starts after the first row and ends before the last row. A
		// start row that moves a stream outside the section, or past one of its edges, breaks one of
		// these rules. A small shift of a stream inside the section does not.
		switch {
		case id < logsSection.firstStreamID || id > logsSection.lastStreamID:
			return nil, fmt.Errorf("stream %d has rows in the section, but the section holds the streams %d to %d", id, logsSection.firstStreamID, logsSection.lastStreamID)
		case id != logsSection.firstStreamID && streamRowSpan.StartRow <= logsSection.startRow:
			return nil, fmt.Errorf("stream %d starts at the start of the section or before it, but the first stream of the section is stream %d", id, logsSection.firstStreamID)
		case id == logsSection.firstStreamID && streamRowSpan.StartRow > logsSection.startRow:
			return nil, fmt.Errorf("stream %d is the first stream of the section, but it starts after the start of the section", id)
		case id != logsSection.lastStreamID && streamEnd >= sectionEnd:
			return nil, fmt.Errorf("stream %d ends at the end of the section or after it, but the last stream of the section is stream %d", id, logsSection.lastStreamID)
		case id == logsSection.lastStreamID && streamEnd < sectionEnd:
			return nil, fmt.Errorf("stream %d is the last stream of the section, but it ends before the end of the section", id)
		}

		ranges = append(ranges, StreamRowRange{StreamID: id, SectionStartRow: start - logsSection.startRow, SectionEndRow: end - logsSection.startRow})
	}
	return ranges, nil
}
