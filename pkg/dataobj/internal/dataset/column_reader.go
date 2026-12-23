package dataset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/rangeset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/sliceclear"
	"github.com/grafana/loki/v3/pkg/memory"
)

// columnReader is not safe for concurrent use.
type columnReader struct {
	column      Column
	initialized bool // Whether the column reader has been initialized.

	pages     []Page
	pageIndex int // Current index into pages.
	canSelect bool
	filters   []filterPreparer // Registry probes of the distinct encodings that can filter.

	ranges []rangeset.Range // Ranges of each page.

	reader *pageReader

	nextRow int64
}

// newColumnReader creates a new column reader for the given column.
func newColumnReader(column Column) *columnReader {
	var cr columnReader
	cr.Reset(column)
	return &cr
}

// Read returns an array of up to the next count values from the column. At the
// end of the column, Read returns nil, io.EOF.
//
// If there was an error reading the column, Read returns the error with no
// array.
func (cr *columnReader) Read(ctx context.Context, alloc *memory.Allocator, count int) (columnar.Array, error) {
	if !cr.initialized {
		err := cr.init(ctx)
		if err != nil {
			return nil, err
		}
	}

	// Create a temporary allocator for intermediate arrays.
	tempAlloc := memory.NewAllocator(alloc)
	defer tempAlloc.Free()

	var arrs []columnar.Array
	buildResult := func() (columnar.Array, error) {
		if len(arrs) == 0 {
			return nil, nil
		}
		return columnar.Concat(alloc, arrs)
	}

	var totalRead int
	for totalRead < count {
		arr, err := cr.readPage(ctx, tempAlloc, count-totalRead, nil)
		if arr != nil {
			arrs = append(arrs, arr)
			totalRead += arr.Len()
		}
		if err != nil {
			res, _ := buildResult()
			return res, err
		}
	}

	return buildResult()
}

// ReadEach is like [columnReader.Read], but it passes the values to visit instead of returning
// them. It reads up to the next count values from the column, without joining the pages it
// touches. It calls visit once for each page, in order, with the values that it read from that
// page. It returns the first error of visit and stops.
//
// The values that visit receives come from alloc and stay valid until the caller reclaims
// alloc.
//
// If the column ends before count values, ReadEach visits the values that remain and returns
// [io.EOF].
func (cr *columnReader) ReadEach(ctx context.Context, alloc *memory.Allocator, count int, visit func(columnar.Array) error) error {
	if !cr.initialized {
		err := cr.init(ctx)
		if err != nil {
			return err
		}
	}

	var totalRead int
	for totalRead < count {
		arr, err := cr.readPage(ctx, alloc, count-totalRead, nil)
		if arr != nil {
			totalRead += arr.Len()
			if visitErr := visit(arr); visitErr != nil {
				return visitErr
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readPage returns values or exact match bits from the page that holds the next row.
// The column advances past every row read, including rows absent from a compact result.
//
// readPage returns [io.EOF] when the next row is past the last page. It hides the [io.EOF] of a
// page with no rows left: the next call finds the next page.
func (cr *columnReader) readPage(ctx context.Context, alloc *memory.Allocator, count int, op pageOperation) (columnar.Array, error) {
	// Make sure our reader is initialized to the right page for the row we
	// wish to read.
	//
	// If the next row is out of range of all pages, we return io.EOF here.
	if cr.pageIndex == -1 || !cr.ranges[cr.pageIndex].Contains(uint64(cr.nextRow)) {
		page, pageIndex, err := cr.nextPage()
		if err != nil {
			return nil, err
		}

		switch cr.reader {
		case nil:
			cr.reader = newPageReader(page, cr.column.ColumnDesc().Type.Physical, cr.column.ColumnDesc().Compression)
		default:
			cr.reader.Reset(page, cr.column.ColumnDesc().Type.Physical, cr.column.ColumnDesc().Compression)
		}

		cr.pageIndex = pageIndex
	}

	// Ensure that our page reader is set to the correct row within the page.
	//
	// This seek is likely a no-op when the previous call read the same page, but
	// we call it each time anyway for safety.
	pageRow := cr.nextRow - int64(cr.ranges[cr.pageIndex].Start)
	if _, err := cr.reader.Seek(pageRow, io.SeekStart); err != nil {
		// This should only return an error if pageRow < 0, shouldn't happen:
		// cr.nextRow will always be >= cr.ranges[cr.pageIndex].Start.
		return nil, err
	}

	// TODO(rfratto): read new pages to completion.
	//
	// Because count shrinks with every iteration of the caller's loop (one
	// iteration per page), we end up only partially reading into the final
	// page on the final iteration.
	//
	// This is less efficient than reading the entire page due to
	// re-entering the page reader + decoder, especially since we typically
	// end up reading the rest of the page later on anyway.
	arr, err := cr.reader.read(ctx, alloc, count, op)
	if arr != nil {
		cr.nextRow += cr.reader.nextRow - pageRow
	}

	// We ignore io.EOF errors from the page. The next call finds that the next
	// row is past the page, and [columnReader.nextPage] reports io.EOF there.
	if err != nil && !errors.Is(err, io.EOF) {
		return arr, err
	}

	// An io.EOF before the last row of the page is an error. The next call
	// would find the same page and read it again, without end.
	//
	// The page reader reports a page with a different number of rows than its
	// descriptor declares as [io.ErrUnexpectedEOF]. So this io.EOF comes from
	// loading the page.
	if page := cr.ranges[cr.pageIndex]; err != nil && page.Contains(uint64(cr.nextRow)) {
		return arr, fmt.Errorf("page ended at row %d of %d: %w (%v)", uint64(cr.nextRow)-page.Start, page.End-page.Start, io.ErrUnexpectedEOF, err)
	}
	return arr, nil
}

// PageRanges returns the row range of each page of the column, in order. The
// ranges are contiguous and start at row 0. The first call after a Reset lists
// the pages, which can read from the object store. The returned slice belongs to
// the reader and stays valid until the next call of [columnReader.Reset]. The
// caller must not modify it.
func (cr *columnReader) PageRanges(ctx context.Context) ([]rangeset.Range, error) {
	if !cr.initialized {
		if err := cr.init(ctx); err != nil {
			return nil, err
		}
	}
	return cr.ranges, nil
}

// nextPage returns the page where cr.nextRow is contained. If cr.nextRow is
// beyond the boundaries of the column, nextPage returns nil, -1, io.EOF.
func (cr *columnReader) nextPage() (Page, int, error) {
	i := sort.Search(len(cr.ranges), func(i int) bool {
		return cr.ranges[i].End > uint64(cr.nextRow)
	})
	if i < len(cr.pages) && cr.ranges[i].Contains(uint64(cr.nextRow)) {
		return cr.pages[i], i, nil
	}
	return nil, -1, io.EOF
}

// init initializes the set of pages and page row ranges.
func (cr *columnReader) init(ctx context.Context) error {
	var startRow uint64
	physical := cr.column.ColumnDesc().Type.Physical

	for result := range cr.column.ListPages(ctx) {
		page, err := result.Value()
		if err != nil {
			return err
		}

		endRow := startRow + uint64(page.PageDesc().RowCount)
		if entry, ok := registry[registryKey{Physical: physical, Encoding: page.PageDesc().Encoding}]; ok {
			if entry.filter != nil && !slices.Contains(cr.filters, entry.filter) {
				cr.filters = append(cr.filters, entry.filter)
			}
			cr.canSelect = cr.canSelect || entry.selective
		}

		// TODO(rfratto): including page count in the column info metadata would
		// allow us to set the capacity of cr.pages and cr.ranges more precisely.
		cr.pages = append(cr.pages, page)
		cr.ranges = append(cr.ranges, rangeset.Range{Start: startRow, End: endRow})

		startRow = endRow
	}

	cr.initialized = true
	return nil
}

// Seek sets the row offset for the next Read call, interpreted according to
// whence:
//
//   - [io.SeekStart] seeks relative to the start of the column,
//   - [io.SeekCurrent] seeks relative to the current offset, and
//   - [io.SeekEnd] seeks relative to the end (for example, offset = -2 specifies the penultimate row of the column).
//
// Seek returns the new offset relative to the start of the column or an error,
// if any.
//
// To retrieve the current offset without modification, call Seek with 0 and
// [io.SeekCurrent].
//
// Seeking to an offset before the start of the column is an error. Seeking to
// beyond the end of the column will cause the next Read to return io.EOF.
func (cr *columnReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		if offset < 0 {
			return 0, errors.New("invalid offset")
		}
		cr.nextRow = offset

	case io.SeekCurrent:
		if cr.nextRow+offset < 0 {
			return 0, errors.New("invalid offset")
		}
		cr.nextRow += offset

	case io.SeekEnd:
		lastRow := int64(cr.column.ColumnDesc().RowsCount)
		if lastRow+offset < 0 {
			return 0, errors.New("invalid offset")
		}
		cr.nextRow = lastRow + offset

	default:
		return 0, fmt.Errorf("invalid whence value %d", whence)
	}

	return cr.nextRow, nil
}

// Reset resets the column reader to read from the start of the provided
// column. This permits reusing a column reader rather than allocating a new
// one.
func (cr *columnReader) Reset(column Column) {
	cr.column = column
	cr.initialized = false

	cr.pages = sliceclear.Clear(cr.pages)
	cr.pageIndex = -1
	cr.filters = cr.filters[:0]
	cr.canSelect = false

	cr.ranges = sliceclear.Clear(cr.ranges)

	if cr.reader != nil {
		// Resetting takes the place of calling Close here.
		cr.reader.Reset(nil, column.ColumnDesc().Type.Physical, column.ColumnDesc().Compression)
	}

	cr.nextRow = 0
}

// canFilter reports whether a page encoding of the column can test predicate
// on encoded values.
func (cr *columnReader) canFilter(predicate valuePredicate) bool {
	for _, filter := range cr.filters {
		if filter.supportsFilter(predicate) {
			return true
		}
	}
	return false
}

// Close closes the columnReader. Closed columnReaders can be reused by calling
// [columnReader.Reset].
func (cr *columnReader) Close() error {
	if cr.reader != nil {
		return cr.reader.Close()
	}
	return nil
}
