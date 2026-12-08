package dataset

import (
	"context"
	"fmt"
	"sort"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/rangeset"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// An equalityPageTracker counts the pages of a metadata column that an
// equality predicate on that column evaluates, and the pages where it keeps a
// row.
//
// A page that the predicate evaluates but where it keeps no row is a page that
// an index from values to pages could skip. The difference between the two
// counts is an upper bound of that saving, because a page can hold the value
// in a row that an earlier predicate dropped.
//
// The tracker counts each page once per open of the reader, so a retry of a
// record batch does not count its pages twice.
type equalityPageTracker struct {
	pageRanges []rangeset.Range // Row range of each page of the column.
	pageBytes  []int64          // Compressed size of each page of the column.
	evaluated  []bool           // Pages where the predicate evaluated a row.
	matched    []bool           // Pages where the predicate kept a row.
}

// metadataEqualityColumn returns the column of p if p is an EqualPredicate or
// an InPredicate on a metadata column.
func metadataEqualityColumn(p Predicate) (Column, bool) {
	var column Column
	switch p := p.(type) {
	case EqualPredicate:
		column = p.Column
	case InPredicate:
		column = p.Column
	default:
		return nil, false
	}
	return column, column.ColumnDesc().Type.Logical == format.LogsColumnMetadata
}

// newEqualityPageTracker returns a tracker for the pages of column. Pass the
// column that the reader reads, so that listing its pages uses the page cache
// of the reader.
func newEqualityPageTracker(ctx context.Context, column Column) (*equalityPageTracker, error) {
	var (
		tracker equalityPageTracker
		start   uint64
	)
	for result := range column.ListPages(ctx) {
		page, err := result.Value()
		if err != nil {
			return nil, fmt.Errorf("listing pages of column %q: %w", column.ColumnDesc().Tag, err)
		}
		desc := page.PageDesc()
		end := start + uint64(desc.RowCount)
		tracker.pageRanges = append(tracker.pageRanges, rangeset.Range{Start: start, End: end})
		tracker.pageBytes = append(tracker.pageBytes, int64(desc.CompressedSize))
		start = end
	}
	tracker.evaluated = make([]bool, len(tracker.pageRanges))
	tracker.matched = make([]bool, len(tracker.pageRanges))
	return &tracker, nil
}

// observe records the pages of the record batch rows [row, row+evaluated.n)
// where the predicate evaluated a row and where it kept a row. evaluated and
// kept are selections of the same rows.
func (t *equalityPageTracker) observe(region *xcap.Region, row int64, evaluated, kept selection) {
	var (
		start = uint64(row)
		end   = start + uint64(evaluated.n)
		first = sort.Search(len(t.pageRanges), func(i int) bool { return t.pageRanges[i].End > start })
	)
	for page := first; page < len(t.pageRanges) && t.pageRanges[page].Start < end; page++ {
		var (
			segmentStart = int(max(t.pageRanges[page].Start, start) - start)
			segmentEnd   = int(min(t.pageRanges[page].End, end) - start)
		)
		if !t.evaluated[page] && !evaluated.slice(segmentStart, segmentEnd).empty() {
			t.evaluated[page] = true
			region.Record(dataobj.StatDatasetEqualityPagesEvaluated.Observe(1))
			region.Record(dataobj.StatDatasetEqualityPagesEvaluatedBytes.Observe(t.pageBytes[page]))
		}
		if !t.matched[page] && !kept.slice(segmentStart, segmentEnd).empty() {
			t.matched[page] = true
			region.Record(dataobj.StatDatasetEqualityPagesMatched.Observe(1))
			region.Record(dataobj.StatDatasetEqualityPagesMatchedBytes.Observe(t.pageBytes[page]))
		}
	}
}
