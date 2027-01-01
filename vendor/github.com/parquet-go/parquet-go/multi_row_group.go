package parquet

import (
	"io"
	"slices"
)

// MultiRowGroup wraps multiple row groups to appear as if it was a single
// RowGroup. RowGroups must have the same schema or it will error.
func MultiRowGroup(rowGroups ...RowGroup) RowGroup {
	if len(rowGroups) == 0 {
		return &emptyRowGroup{}
	}
	if len(rowGroups) == 1 {
		return rowGroups[0]
	}
	schema, err := compatibleSchemaOf(rowGroups)
	if err != nil {
		panic(err)
	}
	return concatRowGroups(schema, slices.Clone(rowGroups))
}

// concatRowGroups concatenates row groups. multiRowGroup reads the column
// chunks directly, so it is only used when that gives the same rows as Rows().
func concatRowGroups(schema *Schema, rowGroups []RowGroup) RowGroup {
	m := newMultiRowGroup(schema, nil, rowGroups)
	if slices.ContainsFunc(rowGroups, rowsDifferFromChunks) {
		return &sortedSegmentRowGroup{multiRowGroup: *m, segments: rowGroups}
	}
	return m
}

// rowsDifferFromChunks reports whether Rows() merges, deduplicates or converts
// values on top of the column chunks. Reordered and missing columns are already
// handled by the chunks.
func rowsDifferFromChunks(rowGroup RowGroup) bool {
	switch g := rowGroup.(type) {
	case *mergedRowGroup, *sortedSegmentRowGroup, *dedupRowGroup:
		return true
	case *convertedRowGroup:
		conv, ok := g.conv.(*conversion)
		return !ok || slices.ContainsFunc(conv.columns, func(c conversionColumn) bool {
			return c.rowsOnly
		}) || rowsDifferFromChunks(g.rowGroup)
	default:
		return false
	}
}

func newMultiRowGroup(schema *Schema, sorting []SortingColumn, rowGroups []RowGroup) *multiRowGroup {
	m := new(multiRowGroup)
	m.init(schema, sorting, rowGroups)
	return m
}

func (m *multiRowGroup) init(schema *Schema, sorting []SortingColumn, rowGroups []RowGroup) *multiRowGroup {
	columns := make([]multiColumnChunk, len(schema.Columns()))
	columnChunks := make([][]ColumnChunk, len(rowGroups))

	for i, rowGroup := range rowGroups {
		columnChunks[i] = rowGroup.ColumnChunks()
	}

	for i := range columns {
		columns[i].rowGroup = m
		columns[i].column = i
		// Don't pre-allocate - we need to flatten nested multiColumnChunks
		columns[i].chunks = nil
		columns[i].rowCounts = nil

		for j, chunks := range columnChunks {
			chunk := chunks[i]
			// Flatten nested multiColumnChunks to avoid nesting issues
			// when merging already-merged row groups
			if mcc, ok := chunk.(*multiColumnChunk); ok {
				columns[i].chunks = append(columns[i].chunks, mcc.chunks...)
				// Copy row counts from nested multiColumnChunk if available,
				// otherwise use the nested rowGroup's row counts
				if len(mcc.rowCounts) > 0 {
					columns[i].rowCounts = append(columns[i].rowCounts, mcc.rowCounts...)
				} else {
					// Fall back to computing from the nested rowGroup
					for _, rg := range mcc.rowGroup.rowGroups {
						columns[i].rowCounts = append(columns[i].rowCounts, rg.NumRows())
					}
				}
			} else {
				columns[i].chunks = append(columns[i].chunks, chunk)
				columns[i].rowCounts = append(columns[i].rowCounts, rowGroups[j].NumRows())
			}
		}
	}

	m.schema = schema
	m.sorting = sorting
	m.rowGroups = rowGroups
	m.columns = make([]ColumnChunk, len(columns))

	for i := range columns {
		m.columns[i] = &columns[i]
	}

	return m
}

func compatibleSchemaOf(rowGroups []RowGroup) (*Schema, error) {
	schema := rowGroups[0].Schema()

	// Fast path: Many times all row groups have the exact same schema so a
	// pointer comparison is cheaper.
	samePointer := true
	for _, rowGroup := range rowGroups[1:] {
		if rowGroup.Schema() != schema {
			samePointer = false
			break
		}
	}
	if samePointer {
		return schema, nil
	}

	// Slow path: The schema pointers are not the same, but they still have to
	// be compatible.
	for _, rowGroup := range rowGroups[1:] {
		if !EqualNodes(schema, rowGroup.Schema()) {
			return nil, ErrRowGroupSchemaMismatch
		}
	}

	return schema, nil
}

type multiRowGroup struct {
	schema    *Schema
	rowGroups []RowGroup
	columns   []ColumnChunk
	sorting   []SortingColumn
}

func (m *multiRowGroup) NumRows() (numRows int64) {
	for _, rowGroup := range m.rowGroups {
		numRows += rowGroup.NumRows()
	}
	return numRows
}

func (m *multiRowGroup) ColumnChunks() []ColumnChunk { return m.columns }

func (m *multiRowGroup) SortingColumns() []SortingColumn { return m.sorting }

func (m *multiRowGroup) Schema() *Schema { return m.schema }

func (m *multiRowGroup) Rows() Rows { return NewRowGroupRowReader(m) }

// rowGroupSegments implements orderedRowGroupSegments: a multiRowGroup is the
// in-order concatenation of its row groups, so each may be written independently
// while preserving row order.
func (m *multiRowGroup) rowGroupSegments() []RowGroup { return m.rowGroups }

type multiColumnChunk struct {
	rowGroup  *multiRowGroup
	column    int
	chunks    []ColumnChunk
	rowCounts []int64 // row count for each chunk (used when chunks are flattened)
}

func (c *multiColumnChunk) Type() Type {
	if len(c.chunks) != 0 {
		return c.chunks[0].Type() // all chunks should be of the same type
	}
	return nil
}

func (c *multiColumnChunk) NumValues() int64 {
	n := int64(0)
	for i := range c.chunks {
		n += c.chunks[i].NumValues()
	}
	return n
}

func (c *multiColumnChunk) Column() int {
	return c.column
}

func (c *multiColumnChunk) Pages() Pages {
	return &multiPages{column: c}
}

func (c *multiColumnChunk) ColumnIndex() (ColumnIndex, error) {
	if len(c.chunks) == 0 {
		return emptyColumnIndex{}, nil
	}

	// Collect indexes from all chunks
	indexes := make([]ColumnIndex, len(c.chunks))
	numPages := 0

	for i, chunk := range c.chunks {
		index, err := chunk.ColumnIndex()
		if err != nil {
			return nil, err
		}
		if index == nil {
			return nil, ErrMissingColumnIndex
		}
		// A combined index compares boundaries using the column type. It
		// cannot combine bounds ordered by a different comparator.
		if columnIndexUsesNonDefaultOrder(index) {
			return nil, ErrMissingColumnIndex
		}
		indexes[i] = index
		numPages += index.NumPages()
	}

	// Build cumulative offsets for page index mapping
	offsets := make([]int, len(indexes)+1)
	for i, index := range indexes {
		offsets[i+1] = offsets[i] + index.NumPages()
	}

	return &multiColumnIndex{
		column:   c,
		indexes:  indexes,
		offsets:  offsets,
		numPages: numPages,
		typ:      c.Type(),
	}, nil
}

func (c *multiColumnChunk) OffsetIndex() (OffsetIndex, error) {
	if len(c.chunks) == 0 {
		return emptyOffsetIndex{}, nil
	}

	// Collect indexes from all chunks
	indexes := make([]OffsetIndex, len(c.chunks))
	numPages := 0

	for i, chunk := range c.chunks {
		index, err := chunk.OffsetIndex()
		if err != nil {
			return nil, err
		}
		if index == nil {
			return nil, ErrMissingOffsetIndex
		}
		indexes[i] = index
		numPages += index.NumPages()
	}

	// Build cumulative page offsets
	offsets := make([]int, len(indexes)+1)
	for i, index := range indexes {
		offsets[i+1] = offsets[i] + index.NumPages()
	}

	// Build cumulative row offsets for each chunk. Use rowCounts when
	// available (flattened chunks), otherwise fall back to rowGroups; the
	// chunk count can exceed len(rowGroups) when merging already-merged
	// row groups.
	rowCounts := c.rowCounts
	rowOffsets := make([]int64, len(c.chunks)+1)
	for i := range c.chunks {
		var numRows int64
		if i < len(rowCounts) {
			numRows = rowCounts[i]
		} else {
			numRows = c.rowGroup.rowGroups[i].NumRows()
		}
		rowOffsets[i+1] = rowOffsets[i] + numRows
	}

	return &multiOffsetIndex{
		column:     c,
		indexes:    indexes,
		offsets:    offsets,
		rowOffsets: rowOffsets,
		numPages:   numPages,
	}, nil
}

func (c *multiColumnChunk) BloomFilter() BloomFilter {
	return multiBloomFilter{c}
}

type multiBloomFilter struct{ *multiColumnChunk }

func (f multiBloomFilter) ReadAt(b []byte, off int64) (int, error) {
	i := 0

	for i < len(f.chunks) {
		if r := f.chunks[i].BloomFilter(); r != nil {
			size := r.Size()
			if off < size {
				break
			}
			off -= size
		}
		i++
	}

	if i == len(f.chunks) {
		return 0, io.EOF
	}

	rn := int(0)
	for len(b) > 0 {
		if i >= len(f.chunks) {
			return rn, io.EOF
		}
		if r := f.chunks[i].BloomFilter(); r != nil {
			n, err := r.ReadAt(b, off)
			rn += n
			if err != nil && err != io.EOF {
				return rn, err
			}
			if b = b[n:]; len(b) == 0 {
				return rn, nil
			}
			// When moving to next chunk, reset offset to 0
			off = 0
		}
		i++
	}

	return rn, nil
}

func (f multiBloomFilter) Size() int64 {
	size := int64(0)
	for _, c := range f.chunks {
		if b := c.BloomFilter(); b != nil {
			size += b.Size()
		}
	}
	return size
}

func (f multiBloomFilter) Check(v Value) (bool, error) {
	for _, c := range f.chunks {
		if b := c.BloomFilter(); b != nil {
			if ok, err := b.Check(v); ok || err != nil {
				return ok, err
			}
		} else {
			return true, nil
		}
	}
	return false, nil
}

type multiColumnIndex struct {
	column   *multiColumnChunk
	indexes  []ColumnIndex
	offsets  []int
	numPages int
	typ      Type
}

func (m *multiColumnIndex) NumPages() int {
	return m.numPages
}

func (m *multiColumnIndex) mapPageIndex(pageIndex int) (chunkIndex, localIndex int) {
	for i := range len(m.offsets) - 1 {
		if pageIndex >= m.offsets[i] && pageIndex < m.offsets[i+1] {
			return i, pageIndex - m.offsets[i]
		}
	}
	// Out of bounds - return last valid position
	if len(m.indexes) > 0 {
		lastIndex := len(m.indexes) - 1
		lastNumPages := m.indexes[lastIndex].NumPages()
		if lastNumPages > 0 {
			return lastIndex, lastNumPages - 1
		}
	}
	return 0, 0
}

func (m *multiColumnIndex) NullCount(pageIndex int) int64 {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].NullCount(localIndex)
}

func (m *multiColumnIndex) hasNullCount(pageIndex int) bool {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	if nc, ok := m.indexes[chunkIndex].(columnIndexNullCounts); ok {
		return nc.hasNullCount(localIndex)
	}
	return true
}

func (m *multiColumnIndex) NullPage(pageIndex int) bool {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].NullPage(localIndex)
}

func (m *multiColumnIndex) MinValue(pageIndex int) Value {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].MinValue(localIndex)
}

func (m *multiColumnIndex) MaxValue(pageIndex int) Value {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].MaxValue(localIndex)
}

func (m *multiColumnIndex) hasNaNBounds() bool {
	return slices.ContainsFunc(m.indexes, columnIndexHasNaNBounds)
}

func (m *multiColumnIndex) IsAscending() bool {
	if len(m.indexes) == 0 {
		return false
	}

	// All indexes must be ascending
	for _, index := range m.indexes {
		if !index.IsAscending() {
			return false
		}
	}

	// Additionally, check boundary between chunks:
	// max of chunk[i] must be <= min of chunk[i+1]
	if m.typ == nil {
		return true
	}
	cmp := m.typ.Compare
	for i := range len(m.indexes) - 1 {
		currIndex := m.indexes[i]
		nextIndex := m.indexes[i+1]

		// Find last non-null page in current chunk
		lastPage := currIndex.NumPages() - 1
		for lastPage >= 0 && currIndex.NullPage(lastPage) {
			lastPage--
		}

		// Find first non-null page in next chunk
		firstPage := 0
		numPages := nextIndex.NumPages()
		for firstPage < numPages && nextIndex.NullPage(firstPage) {
			firstPage++
		}

		// If both have valid pages, compare max of current to min of next
		if lastPage >= 0 && firstPage < numPages {
			currMax := currIndex.MaxValue(lastPage)
			nextMin := nextIndex.MinValue(firstPage)
			if cmp(currMax, nextMin) > 0 {
				return false // Not ascending across chunk boundary
			}
		}
	}

	return true
}

func (m *multiColumnIndex) IsDescending() bool {
	if len(m.indexes) == 0 {
		return false
	}

	// All indexes must be descending
	for _, index := range m.indexes {
		if !index.IsDescending() {
			return false
		}
	}

	// Additionally, check boundary between chunks:
	// min of chunk[i] must be >= max of chunk[i+1]
	if m.typ == nil {
		return true
	}
	cmp := m.typ.Compare
	for i := range len(m.indexes) - 1 {
		currIndex := m.indexes[i]
		nextIndex := m.indexes[i+1]

		// Find first non-null page in current chunk
		firstPage := 0
		numPages := currIndex.NumPages()
		for firstPage < numPages && currIndex.NullPage(firstPage) {
			firstPage++
		}

		// Find last non-null page in next chunk
		lastPage := nextIndex.NumPages() - 1
		for lastPage >= 0 && nextIndex.NullPage(lastPage) {
			lastPage--
		}

		// If both have valid pages, compare min of current to max of next
		if firstPage < numPages && lastPage >= 0 {
			currMin := currIndex.MinValue(firstPage)
			nextMax := nextIndex.MaxValue(lastPage)
			if cmp(currMin, nextMax) < 0 {
				return false // Not descending across chunk boundary
			}
		}
	}

	return true
}

type multiOffsetIndex struct {
	column     *multiColumnChunk
	indexes    []OffsetIndex
	offsets    []int
	rowOffsets []int64
	numPages   int
}

func (m *multiOffsetIndex) NumPages() int {
	return m.numPages
}

func (m *multiOffsetIndex) mapPageIndex(pageIndex int) (chunkIndex int, localIndex int) {
	for i := range len(m.offsets) - 1 {
		if pageIndex >= m.offsets[i] && pageIndex < m.offsets[i+1] {
			return i, pageIndex - m.offsets[i]
		}
	}
	// Out of bounds - return last valid position
	if len(m.indexes) > 0 {
		lastIndex := len(m.indexes) - 1
		lastNumPages := m.indexes[lastIndex].NumPages()
		if lastNumPages > 0 {
			return lastIndex, lastNumPages - 1
		}
	}
	return 0, 0
}

func (m *multiOffsetIndex) Offset(pageIndex int) int64 {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].Offset(localIndex)
}

func (m *multiOffsetIndex) CompressedPageSize(pageIndex int) int64 {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	return m.indexes[chunkIndex].CompressedPageSize(localIndex)
}

func (m *multiOffsetIndex) FirstRowIndex(pageIndex int) int64 {
	chunkIndex, localIndex := m.mapPageIndex(pageIndex)
	localRowIndex := m.indexes[chunkIndex].FirstRowIndex(localIndex)
	return m.rowOffsets[chunkIndex] + localRowIndex
}

type multiPages struct {
	pages  Pages
	index  int
	column *multiColumnChunk
}

func (m *multiPages) ReadPage() (Page, error) {
	for {
		if m.pages != nil {
			p, err := m.pages.ReadPage()
			if err == nil || err != io.EOF {
				return p, err
			}
			if err := m.pages.Close(); err != nil {
				return nil, err
			}
			m.pages = nil
		}

		if m.column == nil || m.index == len(m.column.chunks) {
			return nil, io.EOF
		}

		m.pages = m.column.chunks[m.index].Pages()
		m.index++
	}
}

func (m *multiPages) SeekToRow(rowIndex int64) error {
	if m.column == nil {
		return io.ErrClosedPipe
	}

	// Use rowCounts if available (flattened chunks), otherwise use rowGroups
	rowCounts := m.column.rowCounts
	numChunks := len(m.column.chunks)
	target := 0

	for target < numChunks {
		var numRows int64
		if len(rowCounts) > target {
			numRows = rowCounts[target]
		} else {
			// Fall back to rowGroups if rowCounts not populated
			numRows = m.column.rowGroup.rowGroups[target].NumRows()
		}
		if rowIndex < numRows {
			break
		}
		rowIndex -= numRows
		target++
	}

	// Reuse the active chunk's Pages reader when seeking within the same row
	// group so cached pages, read buffers, dictionaries, and async state are
	// preserved instead of torn down and recreated.
	if m.pages != nil && target < numChunks && target == m.index-1 {
		return m.pages.SeekToRow(rowIndex)
	}

	if m.pages != nil {
		err := m.pages.Close()
		m.pages = nil
		if err != nil {
			return err
		}
	}

	if target < numChunks {
		m.pages = m.column.chunks[target].Pages()
		m.index = target + 1
		return m.pages.SeekToRow(rowIndex)
	}
	m.index = numChunks
	return nil
}

func (m *multiPages) Close() (err error) {
	if m.pages != nil {
		err = m.pages.Close()
	}
	m.pages = nil
	m.index = 0
	m.column = nil
	return err
}
