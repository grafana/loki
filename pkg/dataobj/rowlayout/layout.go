// Package rowlayout finds the rows of each stream in the logs sections of one tenant in a data
// object. It reads only the streams section and the metadata of the logs sections.
package rowlayout

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
)

// sectionBounds holds where one logs section starts in the row sequence of the object, and how many
// rows it has. It also holds the streams of its first and last row. A Layout has one for each logs
// section.
type sectionBounds struct {
	start       int64 // First row of the section in the row sequence.
	rows        int64 // Number of rows in the section.
	firstStream int64 // Stream of the first row of the section.
	lastStream  int64 // Stream of the last row of the section.
}

// Layout locates the logs sections and the streams in the row sequence of one tenant in a data
// object. The row sequence holds the rows of all logs sections, in section order. A Layout is
// immutable, so it is safe for concurrent use.
type Layout struct {
	// Element i is logs section i. The row sequence is sorted by stream ID, and each logs section
	// is a consecutive slice of it. The streams section records a stream layout, which means the
	// logs sections sort their rows by the stream IDs of the streams section.
	logsSections []sectionBounds

	// Where each stream starts, then the total number of rows. The rows of a stream start after
	// the rows of all streams with a smaller ID. The streams section holds the row count of each
	// stream.
	offsets []int64
}

// validate returns an error for the first check that fails. It does not check the sort order of the
// logs sections or the stream layout. [LayoutReader.ReadLayout] checks those.
func (l *Layout) validate() error {
	var sectionRows int64
	for i, logsSection := range l.logsSections {
		if logsSection.firstStream < 1 || logsSection.firstStream > logsSection.lastStream || logsSection.lastStream >= int64(len(l.offsets)) {
			return fmt.Errorf("logs section %d holds streams %d to %d, but the streams section holds streams 1 to %d", i, logsSection.firstStream, logsSection.lastStream, len(l.offsets)-1)
		}
		// A stream has at least one row, so a section starts in the last stream of the section
		// before it, or in the stream after that stream.
		if i > 0 {
			previousLast := l.logsSections[i-1].lastStream
			if logsSection.firstStream != previousLast && logsSection.firstStream != previousLast+1 {
				return fmt.Errorf("logs section %d starts at stream %d, but the section before it ends at stream %d", i, logsSection.firstStream, previousLast)
			}
		}
		sectionRows += logsSection.rows
	}

	// Objects from builders that counted a dropped duplicate in the streams section fail this check,
	// because the streams section then counts more rows than the logs sections hold.
	if streamRows := l.offsets[len(l.offsets)-1]; sectionRows != streamRows {
		return fmt.Errorf("the logs sections hold %d rows and the streams section counts %d", sectionRows, streamRows)
	}

	for i, logsSection := range l.logsSections {
		firstStart, firstEnd := l.offsets[logsSection.firstStream-1], l.offsets[logsSection.firstStream]
		lastStart, lastEnd := l.offsets[logsSection.lastStream-1], l.offsets[logsSection.lastStream]

		// The first stream of a section must hold its first row, and the last stream its last row.
		end := logsSection.start + logsSection.rows
		if logsSection.start < firstStart || logsSection.start >= firstEnd || end <= lastStart || end > lastEnd {
			return fmt.Errorf("logs section %d does not start in stream %d or does not end in stream %d", i, logsSection.firstStream, logsSection.lastStream)
		}
	}
	return nil
}

// StreamRowRanges returns the row range of each stream in streamIDs, clipped to logs section
// sectionIdx. A range counts rows from the start of the section. The ranges follow the order of
// streamIDs.
//
// The IDs in streamIDs must strictly ascend. StreamRowRanges returns an error when sectionIdx is
// not a logs section of the layout, when the IDs do not strictly ascend, when the streams section
// has no such stream, or when a stream has no rows in the section. An empty streamIDs gives an
// empty result.
func (l *Layout) StreamRowRanges(sectionIdx int, streamIDs []int64) (logs.StreamRowRanges, error) {
	if sectionIdx < 0 || sectionIdx >= len(l.logsSections) {
		return nil, fmt.Errorf("the layout holds no logs section %d", sectionIdx)
	}
	logsSection := l.logsSections[sectionIdx]

	ranges := make(logs.StreamRowRanges, 0, len(streamIDs))
	for i, id := range streamIDs {
		if i > 0 && id <= streamIDs[i-1] {
			return nil, fmt.Errorf("the streams to read do not strictly ascend: stream %d follows stream %d", id, streamIDs[i-1])
		}
		if id < 1 || id >= int64(len(l.offsets)) {
			return nil, fmt.Errorf("the streams section has no stream %d", id)
		}
		// Clip the stream to the section, and count its rows from the start of the section. A stream
		// with no rows in the section is an error, not a skip. A skip would hide a mismatch between
		// streamIDs and the object.
		start := max(l.offsets[id-1], logsSection.start) - logsSection.start
		end := min(l.offsets[id], logsSection.start+logsSection.rows) - logsSection.start
		if end <= start {
			return nil, fmt.Errorf("stream %d has no rows in the section", id)
		}
		ranges = append(ranges, logs.StreamRowRange{StreamID: id, Start: start, End: end})
	}
	return ranges, nil
}
