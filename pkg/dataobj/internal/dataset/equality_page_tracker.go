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

// A pageTrackingPredicate is a compiled equality on a metadata column that
// counts the pages of the column where it tests a row and where it keeps a
// row.
//
// A page where the predicate tests rows but keeps none holds the value in no
// tested row. An index from values to pages could skip such a page. The
// difference between the two counts is an upper bound of the pages that the
// index could skip, because a page can hold the value in a row that an
// earlier predicate dropped.
//
// evalRow does not count pages, so only [RowReader.ReadRecordBatch] counts
// them. Each page counts once per open of the reader, so a retry of a record
// batch does not count it twice.
type pageTrackingPredicate struct {
	compiledPredicate
	pages []trackedPage // The pages of the column, in row order.
}

// A trackedPage is a page of the column of a [pageTrackingPredicate].
type trackedPage struct {
	rows            rangeset.Range // Rows of the dataset that the page holds.
	compressedBytes int64
	evaluated       bool // Whether the predicate tested a row of the page.
	matched         bool // Whether the predicate kept a row of the page.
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

// newPageTrackingPredicate wraps inner to count the pages of column where
// inner tests a row, and the pages where it keeps a row. inner must read only
// column. column must be the downloader column, so that listing its pages
// uses the page cache of the reader.
func newPageTrackingPredicate(ctx context.Context, inner compiledPredicate, column Column) (*pageTrackingPredicate, error) {
	p := pageTrackingPredicate{compiledPredicate: inner}

	var start uint64
	for result := range column.ListPages(ctx) {
		page, err := result.Value()
		if err != nil {
			return nil, fmt.Errorf("listing pages of column %q: %w", column.ColumnDesc().Tag, err)
		}
		desc := page.PageDesc()
		end := start + uint64(desc.RowCount)
		p.pages = append(p.pages, trackedPage{
			rows:            rangeset.Range{Start: start, End: end},
			compressedBytes: int64(desc.CompressedSize),
		})
		start = end
	}
	return &p, nil
}

func (p *pageTrackingPredicate) evalRecordBatch(ctx context.Context, rb *recordBatch, sel selection) (selection, error) {
	kept, err := p.compiledPredicate.evalRecordBatch(ctx, rb, sel)
	if err != nil {
		return kept, err
	}
	p.observe(xcap.RegionFromContext(ctx), rb.row, sel, kept)
	return kept, nil
}

// observe records each page of the dataset rows [row, row+evaluated.n) where
// evaluated selects a row and each page where kept selects a row. It panics
// if evaluated and kept select from a different number of rows.
func (p *pageTrackingPredicate) observe(region *xcap.Region, row int64, evaluated, kept selection) {
	evaluated.checkRows(kept)

	var (
		start = uint64(row)
		end   = start + uint64(evaluated.n)
		first = sort.Search(len(p.pages), func(i int) bool { return p.pages[i].rows.End > start })
	)
	for i := first; i < len(p.pages) && p.pages[i].rows.Start < end; i++ {
		var (
			page         = &p.pages[i]
			segmentStart = int(max(page.rows.Start, start) - start)
			segmentEnd   = int(min(page.rows.End, end) - start)
		)
		if !page.evaluated && !evaluated.slice(segmentStart, segmentEnd).empty() {
			page.evaluated = true
			region.Record(dataobj.StatDatasetEqualityPagesEvaluated.Observe(1))
			region.Record(dataobj.StatDatasetEqualityPagesEvaluatedBytes.Observe(page.compressedBytes))
		}
		if !page.matched && !kept.slice(segmentStart, segmentEnd).empty() {
			page.matched = true
			region.Record(dataobj.StatDatasetEqualityPagesMatched.Observe(1))
			region.Record(dataobj.StatDatasetEqualityPagesMatchedBytes.Observe(page.compressedBytes))
		}
	}
}
