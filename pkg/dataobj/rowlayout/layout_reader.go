package rowlayout

import (
	"context"
	"errors"
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// LayoutReader reads the [Layout] of a data object.
type LayoutReader struct {
	streamsSection *streams.Section
	logsSections   []*logs.Section
}

// NewLayoutReader creates a LayoutReader for the data object that holds streamsSection and
// logsSections. All sections belong to one tenant. logsSections must hold all the logs sections of
// the tenant in section order, so element i is logs section i. The rows of a section start after
// the rows of all earlier sections.
func NewLayoutReader(streamsSection *streams.Section, logsSections []*logs.Section) *LayoutReader {
	return &LayoutReader{streamsSection: streamsSection, logsSections: logsSections}
}

// ReadLayout returns the layout of the data object.
//
// It reads the metadata of the logs sections, and the stream-ID and rows columns of the streams
// section. It reads no row of the logs sections.
//
// It returns an error when a check fails, or when it cannot read a section. These are the checks:
//   - Each logs section is sorted by stream ID in ascending order.
//   - Each logs section has rows and stream-ID statistics in its metadata.
//   - The first and last stream of each logs section exist in the streams section.
//   - Each logs section starts in the last stream of the section before it, or in the next stream.
//   - The streams section numbers the streams 1, 2, 3 and so on, and records a stream layout.
//   - The logs sections and the streams section hold the same number of rows.
//   - The first row of a logs section is in its first stream, and the last row is in its last
//     stream.
//
// The checks do not find wrong row counts of two streams in one logs section when the errors
// cancel out and the total stays right.
func (r *LayoutReader) ReadLayout(ctx context.Context) (*Layout, error) {
	bounds, err := r.readSectionBounds()
	if err != nil {
		return nil, err
	}

	// Only a recorded stream layout guarantees that the logs sections sort their rows by the stream
	// IDs of the streams section.
	_, hasLayout, err := r.streamsSection.Layout()
	if err != nil {
		return nil, fmt.Errorf("reading the layout of the streams section: %w", err)
	}
	if !hasLayout {
		return nil, errors.New("the streams section records no layout")
	}

	offsets, err := streams.NewOffsetsReader(r.streamsSection).ReadOffsets(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the row offsets of the streams section: %w", err)
	}

	layout := &Layout{logsSections: bounds, offsets: offsets}
	if err := layout.validate(); err != nil {
		return nil, err
	}
	return layout, nil
}

// readSectionBounds returns the bounds of each logs section, in section order. It returns an error
// when a logs section is not sorted by stream ID, has no readable sort order, or has no stream ID
// range.
func (r *LayoutReader) readSectionBounds() ([]sectionBounds, error) {
	var (
		bounds = make([]sectionBounds, 0, len(r.logsSections))
		start  int64
	)
	for idx, section := range r.logsSections {
		column, direction, err := section.PrimarySortOrder()
		if err != nil {
			return nil, fmt.Errorf("logs section %d: reading the sort order: %w", idx, err)
		}
		if column != logs.ColumnTypeStreamID || direction != logs.SortDirectionAscending {
			return nil, fmt.Errorf("logs section %d is not sorted by stream ID", idx)
		}
		info, err := section.StreamIDInfo()
		if err != nil {
			return nil, fmt.Errorf("logs section %d: %w", idx, err)
		}

		bounds = append(bounds, sectionBounds{start: start, rows: info.Rows, firstStream: info.Min, lastStream: info.Max})
		start += info.Rows
	}
	return bounds, nil
}
