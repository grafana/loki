package parquet

import (
	"encoding/binary"
	"math"

	"github.com/parquet-go/bitpack/unsafecast"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/plain"
	"github.com/parquet-go/parquet-go/format"
)

type ColumnIndex interface {
	// NumPages returns the number of paged in the column index.
	NumPages() int

	// Returns the number of null values in the page at the given index.
	NullCount(int) int64

	// Tells whether the page at the given index contains null values only.
	NullPage(int) bool

	// PageIndex return min/max bounds for the page at the given index in the
	// column.
	MinValue(int) Value
	MaxValue(int) Value

	// IsAscending returns true if the column index min/max values are sorted
	// in ascending order (based on the ordering rules of the column's logical
	// type).
	IsAscending() bool

	// IsDescending returns true if the column index min/max values are sorted
	// in descending order (based on the ordering rules of the column's logical
	// type).
	IsDescending() bool
}

type columnIndexNullCounts interface {
	hasNullCount(int) bool
}

// NewColumnIndex constructs a ColumnIndex instance from the given parquet
// format column index. The kind argument configures the type of values
func NewColumnIndex(kind Kind, index *format.ColumnIndex) ColumnIndex {
	return &formatColumnIndex{
		kind:      kind,
		index:     index,
		nanBounds: floatingPageBoundsAreNaN(kind, index),
	}
}

type formatColumnIndex struct {
	kind      Kind
	index     *format.ColumnIndex
	nanBounds bool
}

func (f *formatColumnIndex) NumPages() int {
	return len(f.index.MinValues)
}

func (f *formatColumnIndex) NullCount(i int) int64 {
	if len(f.index.NullCounts) > 0 {
		return f.index.NullCounts[i]
	}
	return 0
}

func (f *formatColumnIndex) hasNullCount(int) bool {
	return len(f.index.NullCounts) > 0
}

func (f *formatColumnIndex) NullPage(i int) bool {
	return len(f.index.NullPages) > 0 && f.index.NullPages[i]
}

func (f *formatColumnIndex) MinValue(i int) Value {
	if f.NullPage(i) {
		return Value{}
	}
	return f.kind.Value(f.index.MinValues[i])
}

func (f *formatColumnIndex) MaxValue(i int) Value {
	if f.NullPage(i) {
		return Value{}
	}
	return f.kind.Value(f.index.MaxValues[i])
}

func (f *formatColumnIndex) IsAscending() bool {
	return f.index.BoundaryOrder == format.Ascending
}

func (f *formatColumnIndex) IsDescending() bool {
	return f.index.BoundaryOrder == format.Descending
}

func (f *formatColumnIndex) hasNaNBounds() bool { return f.nanBounds }

type FileColumnIndex struct {
	index               *format.ColumnIndex
	kind                Kind
	nanBounds           bool
	int96TimestampOrder bool
	ieee754TotalOrder   bool
}

func (c *FileColumnChunk) makeColumnIndex(index *format.ColumnIndex) (FileColumnIndex, bool) {
	if !c.column.usesIEEE754TotalOrder() {
		return makeFileColumnIndex(index, c.column)
	}
	// A page index has no value counts. Require the NaN counts to agree
	// with the footer and a numeric interval on every non-null page.
	n := len(index.NullPages)
	remaining, ok := c.ieee754NaNCount()
	if !ok || n == 0 || len(index.MinValues) != n || len(index.MaxValues) != n ||
		len(index.NaNCounts) != n || (len(index.NullCounts) != 0 && len(index.NullCounts) != n) {
		return FileColumnIndex{}, false
	}
	nulls := c.chunk.MetaData.Statistics.NullCount
	// Each non-null page must account for at least one numeric value.
	numeric := c.NumValues() - nulls - remaining
	var prevMin, prevMax Value
	for i, null := range index.NullPages {
		count := index.NaNCounts[i]
		if count < 0 || count > remaining {
			return FileColumnIndex{}, false
		}
		if len(index.NullCounts) != 0 {
			if index.NullCounts[i] < 0 || index.NullCounts[i] > nulls {
				return FileColumnIndex{}, false
			}
			nulls -= index.NullCounts[i]
		}
		remaining -= count
		if null {
			if count != 0 || len(index.MinValues[i]) != 0 || len(index.MaxValues[i]) != 0 {
				return FileColumnIndex{}, false
			}
			continue
		}
		numeric--
		min, max, valid := ieee754NumericBounds(c.Type(), index.MinValues[i], index.MaxValues[i])
		if !valid {
			return FileColumnIndex{}, false
		}
		if !prevMin.IsNull() && index.BoundaryOrder != format.Unordered {
			a, b := compareIEEE754Numbers(prevMin, min), compareIEEE754Numbers(prevMax, max)
			if (index.BoundaryOrder == format.Ascending && (a > 0 || b > 0)) ||
				(index.BoundaryOrder == format.Descending && (a < 0 || b < 0)) {
				return FileColumnIndex{}, false
			}
		}
		prevMin, prevMax = min, max
	}
	if remaining != 0 || (len(index.NullCounts) != 0 && nulls != 0) || prevMin.IsNull() || numeric < 0 {
		return FileColumnIndex{}, false
	}
	return FileColumnIndex{index: index, kind: c.Type().Kind(), ieee754TotalOrder: true}, true
}

func makeFileColumnIndex(index *format.ColumnIndex, col *Column) (FileColumnIndex, bool) {
	typ := col.Type()
	kind := typ.Kind()
	timestampOrder := col.usesInt96TimestampOrder()
	if timestampOrder {
		n := len(index.NullPages)
		if len(index.MinValues) != n || len(index.MaxValues) != n ||
			(len(index.NullCounts) != 0 && len(index.NullCounts) != n) {
			return FileColumnIndex{}, false
		}
		for i, isNull := range index.NullPages {
			if !isNull && !validInt96TimestampBounds(index.MinValues[i], index.MaxValues[i]) {
				return FileColumnIndex{}, false
			}
		}
	}
	return FileColumnIndex{
		index:               index,
		kind:                kind,
		nanBounds:           floatingPageBoundsAreNaN(kind, index) || float16FormatIndexHasNaN(typ, index),
		int96TimestampOrder: timestampOrder,
	}, true
}

func (i *FileColumnIndex) NumPages() int {
	return len(i.index.NullPages)
}

func (i *FileColumnIndex) NullCount(j int) int64 {
	if len(i.index.NullCounts) > 0 {
		return i.index.NullCounts[j]
	}
	return 0
}

func (i *FileColumnIndex) hasNullCount(int) bool {
	return len(i.index.NullCounts) > 0
}

func (i *FileColumnIndex) NullPage(j int) bool {
	return isNullPage(j, i.index)
}

func (i *FileColumnIndex) MinValue(j int) Value {
	if i.NullPage(j) {
		return Value{}
	}
	return i.makeValue(i.index.MinValues[j])
}

func (i *FileColumnIndex) MaxValue(j int) Value {
	if i.NullPage(j) {
		return Value{}
	}
	return i.makeValue(i.index.MaxValues[j])
}

func (i *FileColumnIndex) IsAscending() bool {
	return i.index.BoundaryOrder == format.Ascending
}

func (i *FileColumnIndex) IsDescending() bool {
	return i.index.BoundaryOrder == format.Descending
}

// columnIndexUsesNonDefaultOrder reports whether this index cannot be
// used with the type-defined comparison used by row sorting.
func columnIndexUsesNonDefaultOrder(index ColumnIndex) bool {
	idx, ok := index.(*FileColumnIndex)
	return ok && (idx.int96TimestampOrder || idx.ieee754TotalOrder)
}

func (i *FileColumnIndex) hasNaNBounds() bool { return i.nanBounds }

func (i *FileColumnIndex) makeValue(b []byte) Value {
	return i.kind.Value(b)
}

func isNullPage(j int, index *format.ColumnIndex) bool {
	return len(index.NullPages) > 0 && index.NullPages[j]
}

// columnIndexNaNBounds is implemented by column indexes that know whether any
// non-null page stores a NaN FLOAT or DOUBLE endpoint. FLOAT16 indexes report
// the same fact from their own type, because their physical kind is shared
// with every other fixed-length byte array.
type columnIndexNaNBounds interface {
	hasNaNBounds() bool
}

func columnIndexHasNaNBounds(index ColumnIndex) bool {
	if n, ok := index.(columnIndexNaNBounds); ok {
		return n.hasNaNBounds()
	}
	for i := range index.NumPages() {
		if index.NullPage(i) {
			continue
		}
		if valueIsNaN(index.MinValue(i)) || valueIsNaN(index.MaxValue(i)) {
			return true
		}
	}
	return false
}

func valueIsNaN(v Value) bool {
	switch v.Kind() {
	case Float:
		return math.IsNaN(float64(v.float()))
	case Double:
		return math.IsNaN(v.double())
	default:
		return false
	}
}

// floatingPageBoundsAreNaN reports whether a type-defined FLOAT or DOUBLE
// column index has a NaN endpoint on a page whose null_pages flag is false.
// Those endpoints are not valid bounds: readers ignore them instead of
// ordering on them.
func floatingPageBoundsAreNaN(kind Kind, index *format.ColumnIndex) bool {
	if index == nil || (kind != Float && kind != Double) {
		return false
	}
	n := len(index.MinValues)
	if m := len(index.MaxValues); m > n {
		n = m
	}
	if m := len(index.NullPages); m > n {
		n = m
	}
	for i := range n {
		if i < len(index.NullPages) && index.NullPages[i] {
			continue
		}
		if i < len(index.MinValues) && encodedFloatIsNaN(kind, index.MinValues[i]) {
			return true
		}
		if i < len(index.MaxValues) && encodedFloatIsNaN(kind, index.MaxValues[i]) {
			return true
		}
	}
	return false
}

func encodedFloatIsNaN(kind Kind, b []byte) bool {
	switch kind {
	case Float:
		if len(b) != 4 {
			return false
		}
		return math.IsNaN(float64(math.Float32frombits(binary.LittleEndian.Uint32(b))))
	case Double:
		if len(b) != 8 {
			return false
		}
		return math.IsNaN(math.Float64frombits(binary.LittleEndian.Uint64(b)))
	default:
		return false
	}
}

type emptyColumnIndex struct{}

func (emptyColumnIndex) NumPages() int       { return 0 }
func (emptyColumnIndex) NullCount(int) int64 { return 0 }
func (emptyColumnIndex) NullPage(int) bool   { return false }
func (emptyColumnIndex) MinValue(int) Value  { return Value{} }
func (emptyColumnIndex) MaxValue(int) Value  { return Value{} }
func (emptyColumnIndex) IsAscending() bool   { return false }
func (emptyColumnIndex) IsDescending() bool  { return false }

type booleanColumnIndex struct{ page *booleanPage }

func (i booleanColumnIndex) NumPages() int       { return 1 }
func (i booleanColumnIndex) NullCount(int) int64 { return 0 }
func (i booleanColumnIndex) NullPage(int) bool   { return false }
func (i booleanColumnIndex) MinValue(int) Value  { return makeValueBoolean(i.page.min()) }
func (i booleanColumnIndex) MaxValue(int) Value  { return makeValueBoolean(i.page.max()) }
func (i booleanColumnIndex) IsAscending() bool   { return false }
func (i booleanColumnIndex) IsDescending() bool  { return false }

type int32ColumnIndex struct{ page *int32Page }

func (i int32ColumnIndex) NumPages() int       { return 1 }
func (i int32ColumnIndex) NullCount(int) int64 { return 0 }
func (i int32ColumnIndex) NullPage(int) bool   { return false }
func (i int32ColumnIndex) MinValue(int) Value  { return makeValueInt32(i.page.min()) }
func (i int32ColumnIndex) MaxValue(int) Value  { return makeValueInt32(i.page.max()) }
func (i int32ColumnIndex) IsAscending() bool   { return false }
func (i int32ColumnIndex) IsDescending() bool  { return false }

type int64ColumnIndex struct{ page *int64Page }

func (i int64ColumnIndex) NumPages() int       { return 1 }
func (i int64ColumnIndex) NullCount(int) int64 { return 0 }
func (i int64ColumnIndex) NullPage(int) bool   { return false }
func (i int64ColumnIndex) MinValue(int) Value  { return makeValueInt64(i.page.min()) }
func (i int64ColumnIndex) MaxValue(int) Value  { return makeValueInt64(i.page.max()) }
func (i int64ColumnIndex) IsAscending() bool   { return false }
func (i int64ColumnIndex) IsDescending() bool  { return false }

type int96ColumnIndex struct{ page *int96Page }

func (i int96ColumnIndex) NumPages() int       { return 1 }
func (i int96ColumnIndex) NullCount(int) int64 { return 0 }
func (i int96ColumnIndex) NullPage(int) bool   { return false }
func (i int96ColumnIndex) MinValue(int) Value  { return makeValueInt96(i.page.min()) }
func (i int96ColumnIndex) MaxValue(int) Value  { return makeValueInt96(i.page.max()) }
func (i int96ColumnIndex) IsAscending() bool   { return false }
func (i int96ColumnIndex) IsDescending() bool  { return false }

type floatColumnIndex struct{ page *floatPage }

func (i floatColumnIndex) NumPages() int       { return 1 }
func (i floatColumnIndex) NullCount(int) int64 { return 0 }
func (i floatColumnIndex) NullPage(int) bool   { return false }
func (i floatColumnIndex) MinValue(int) Value  { return makeValueFloat(i.page.min()) }
func (i floatColumnIndex) MaxValue(int) Value  { return makeValueFloat(i.page.max()) }
func (i floatColumnIndex) IsAscending() bool   { return false }
func (i floatColumnIndex) IsDescending() bool  { return false }

type doubleColumnIndex struct{ page *doublePage }

func (i doubleColumnIndex) NumPages() int       { return 1 }
func (i doubleColumnIndex) NullCount(int) int64 { return 0 }
func (i doubleColumnIndex) NullPage(int) bool   { return false }
func (i doubleColumnIndex) MinValue(int) Value  { return makeValueDouble(i.page.min()) }
func (i doubleColumnIndex) MaxValue(int) Value  { return makeValueDouble(i.page.max()) }
func (i doubleColumnIndex) IsAscending() bool   { return false }
func (i doubleColumnIndex) IsDescending() bool  { return false }

type byteArrayColumnIndex struct{ page *byteArrayPage }

func (i byteArrayColumnIndex) NumPages() int       { return 1 }
func (i byteArrayColumnIndex) NullCount(int) int64 { return 0 }
func (i byteArrayColumnIndex) NullPage(int) bool   { return false }
func (i byteArrayColumnIndex) MinValue(int) Value  { return makeValueBytes(ByteArray, i.page.min()) }
func (i byteArrayColumnIndex) MaxValue(int) Value  { return makeValueBytes(ByteArray, i.page.max()) }
func (i byteArrayColumnIndex) IsAscending() bool   { return false }
func (i byteArrayColumnIndex) IsDescending() bool  { return false }

type fixedLenByteArrayColumnIndex struct{ page *fixedLenByteArrayPage }

func (i fixedLenByteArrayColumnIndex) NumPages() int       { return 1 }
func (i fixedLenByteArrayColumnIndex) NullCount(int) int64 { return 0 }
func (i fixedLenByteArrayColumnIndex) NullPage(int) bool   { return false }
func (i fixedLenByteArrayColumnIndex) MinValue(int) Value {
	return makeValueBytes(FixedLenByteArray, i.page.min())
}
func (i fixedLenByteArrayColumnIndex) MaxValue(int) Value {
	return makeValueBytes(FixedLenByteArray, i.page.max())
}
func (i fixedLenByteArrayColumnIndex) IsAscending() bool  { return false }
func (i fixedLenByteArrayColumnIndex) IsDescending() bool { return false }

type uint32ColumnIndex struct{ page *uint32Page }

func (i uint32ColumnIndex) NumPages() int       { return 1 }
func (i uint32ColumnIndex) NullCount(int) int64 { return 0 }
func (i uint32ColumnIndex) NullPage(int) bool   { return false }
func (i uint32ColumnIndex) MinValue(int) Value  { return makeValueUint32(i.page.min()) }
func (i uint32ColumnIndex) MaxValue(int) Value  { return makeValueUint32(i.page.max()) }
func (i uint32ColumnIndex) IsAscending() bool   { return false }
func (i uint32ColumnIndex) IsDescending() bool  { return false }

type uint64ColumnIndex struct{ page *uint64Page }

func (i uint64ColumnIndex) NumPages() int       { return 1 }
func (i uint64ColumnIndex) NullCount(int) int64 { return 0 }
func (i uint64ColumnIndex) NullPage(int) bool   { return false }
func (i uint64ColumnIndex) MinValue(int) Value  { return makeValueUint64(i.page.min()) }
func (i uint64ColumnIndex) MaxValue(int) Value  { return makeValueUint64(i.page.max()) }
func (i uint64ColumnIndex) IsAscending() bool   { return false }
func (i uint64ColumnIndex) IsDescending() bool  { return false }

type be128ColumnIndex struct{ page *be128Page }

func (i be128ColumnIndex) NumPages() int       { return 1 }
func (i be128ColumnIndex) NullCount(int) int64 { return 0 }
func (i be128ColumnIndex) NullPage(int) bool   { return false }
func (i be128ColumnIndex) MinValue(int) Value  { return makeValueBytes(FixedLenByteArray, i.page.min()) }
func (i be128ColumnIndex) MaxValue(int) Value  { return makeValueBytes(FixedLenByteArray, i.page.max()) }
func (i be128ColumnIndex) IsAscending() bool   { return false }
func (i be128ColumnIndex) IsDescending() bool  { return false }

// The ColumnIndexer interface is implemented by types that support generating
// parquet column indexes.
//
// The package does not export any types that implement this interface, programs
// must call NewColumnIndexer on a Type instance to construct column indexers.
type ColumnIndexer interface {
	// Resets the column indexer state.
	Reset()

	// Add a page to the column indexer.
	IndexPage(numValues, numNulls int64, min, max Value)

	// Generates a format.ColumnIndex value from the current state of the
	// column indexer.
	//
	// The returned value may reference internal buffers, in which case the
	// values remain valid until the next call to IndexPage or Reset on the
	// column indexer.
	ColumnIndex() format.ColumnIndex
}

type baseColumnIndexer struct {
	nullPages  []bool
	nullCounts []int64

	// missingBounds records that a non-null page was indexed without min and max.
	// The format requires both bounds on every page that is not a null page.
	// Storing the zero value instead would publish a real bound ("" for
	// BYTE_ARRAY, 0 for integers), so the column index carries no page entries.
	missingBounds bool
}

func (i *baseColumnIndexer) reset() {
	i.nullPages = i.nullPages[:0]
	i.nullCounts = i.nullCounts[:0]
	i.missingBounds = false
}

func (i *baseColumnIndexer) observe(numValues, numNulls int64) {
	i.nullPages = append(i.nullPages, numValues == numNulls)
	i.nullCounts = append(i.nullCounts, numNulls)
}

// observeBounds records a page and reports whether it has usable bounds.
// A null page has no bounds. A non-null page without bounds marks the column
// index to be dropped: an empty or zero stand-in would be read as a real bound.
func (i *baseColumnIndexer) observeBounds(numValues, numNulls int64, min, max Value) bool {
	i.observe(numValues, numNulls)
	if numValues == numNulls {
		return false
	}
	if min.IsNull() || max.IsNull() {
		i.missingBounds = true
		return false
	}
	return true
}

// fixedSizeColumnIndex formats the bounds of a fixed-size byte array column.
// Null pages hold byte[0] as the format requires, and only the other pages
// take part in the boundary order.
func (i *baseColumnIndexer) fixedSizeColumnIndex(minValues, maxValues [][]byte) format.ColumnIndex {
	minBounded := make([][]byte, 0, len(minValues))
	maxBounded := make([][]byte, 0, len(maxValues))
	for j, nullPage := range i.nullPages {
		if nullPage {
			minValues[j], maxValues[j] = []byte{}, []byte{}
			continue
		}
		minBounded = append(minBounded, minValues[j])
		maxBounded = append(maxBounded, maxValues[j])
	}
	return i.columnIndex(minValues, maxValues, orderOfBytes(minBounded), orderOfBytes(maxBounded))
}

func (i *baseColumnIndexer) columnIndex(minValues, maxValues [][]byte, minOrder, maxOrder int) format.ColumnIndex {
	nullPages := make([]bool, len(i.nullPages))
	copy(nullPages, i.nullPages)
	nullCounts := make([]int64, len(i.nullCounts))
	copy(nullCounts, i.nullCounts)
	// Most indexers keep only non-null bounds so their typed order checks
	// ignore null pages. Reinsert those pages as byte[0] for serialization.
	if len(minValues) != len(nullPages) {
		mins := make([][]byte, len(nullPages))
		maxs := make([][]byte, len(nullPages))
		for page, bound := 0, 0; page < len(nullPages); page++ {
			if nullPages[page] {
				mins[page], maxs[page] = []byte{}, []byte{}
			} else {
				mins[page], maxs[page] = minValues[bound], maxValues[bound]
				bound++
			}
		}
		minValues, maxValues = mins, maxs
	}
	// Truncation reslices a buffer that still holds the untruncated page
	// bounds. The column index is retained until the file is closed, so
	// each committed row group would otherwise pin every page's full min
	// and max. Publish a copy that keeps only the truncated bytes.
	minValues = clipTruncatedBytes(minValues)
	maxValues = clipTruncatedBytes(maxValues)
	return format.ColumnIndex{
		NullPages:     nullPages,
		NullCounts:    nullCounts,
		MinValues:     minValues,
		MaxValues:     maxValues,
		BoundaryOrder: boundaryOrderOf(minOrder, maxOrder),
	}
}

// clipTruncatedBytes copies values into a buffer of exactly sum(len) bytes
// when any slice can see past its length. Slices that already stop at len
// are returned unchanged. Empty values keep their nil or non-nil identity
// and do not pin the new buffer.
func clipTruncatedBytes(values [][]byte) [][]byte {
	n := 0
	oversized := false
	for _, v := range values {
		n += len(v)
		if cap(v) > len(v) {
			oversized = true
		}
	}
	if !oversized {
		return values
	}
	buf := make([]byte, n)
	off := 0
	for i, v := range values {
		switch {
		case len(v) == 0 && v == nil:
			values[i] = nil
		case len(v) == 0:
			values[i] = []byte{}
		default:
			end := off + len(v)
			copy(buf[off:end], v)
			values[i] = buf[off:end:end]
			off = end
		}
	}
	return values
}

type booleanColumnIndexer struct {
	baseColumnIndexer
	minValues []bool
	maxValues []bool
}

func newBooleanColumnIndexer() *booleanColumnIndexer {
	return new(booleanColumnIndexer)
}

func (i *booleanColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *booleanColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.boolean())
	i.maxValues = append(i.maxValues, max.boolean())
}

func (i *booleanColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(unsafecast.Slice[byte](i.minValues), 1),
		splitFixedLenByteArrays(unsafecast.Slice[byte](i.maxValues), 1),
		orderOfBool(i.minValues),
		orderOfBool(i.maxValues),
	)
}

type int32ColumnIndexer struct {
	baseColumnIndexer
	minValues []int32
	maxValues []int32
}

func newInt32ColumnIndexer() *int32ColumnIndexer {
	return new(int32ColumnIndexer)
}

func (i *int32ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *int32ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.int32())
	i.maxValues = append(i.maxValues, max.int32())
}

func (i *int32ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexInt32Values(i.minValues), 4),
		splitFixedLenByteArrays(columnIndexInt32Values(i.maxValues), 4),
		orderOfInt32(i.minValues),
		orderOfInt32(i.maxValues),
	)
}

type int64ColumnIndexer struct {
	baseColumnIndexer
	minValues []int64
	maxValues []int64
}

func newInt64ColumnIndexer() *int64ColumnIndexer {
	return new(int64ColumnIndexer)
}

func (i *int64ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *int64ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.int64())
	i.maxValues = append(i.maxValues, max.int64())
}

func (i *int64ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexInt64Values(i.minValues), 8),
		splitFixedLenByteArrays(columnIndexInt64Values(i.maxValues), 8),
		orderOfInt64(i.minValues),
		orderOfInt64(i.maxValues),
	)
}

type int96ColumnIndexer struct {
	baseColumnIndexer
	minValues []deprecated.Int96
	maxValues []deprecated.Int96
}

func newInt96ColumnIndexer() *int96ColumnIndexer {
	return new(int96ColumnIndexer)
}

func (i *int96ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *int96ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.Int96())
	i.maxValues = append(i.maxValues, max.Int96())
}

func (i *int96ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexInt96Values(i.minValues), 12),
		splitFixedLenByteArrays(columnIndexInt96Values(i.maxValues), 12),
		deprecated.OrderOfInt96(i.minValues),
		deprecated.OrderOfInt96(i.maxValues),
	)
}

type floatColumnIndexer struct {
	baseColumnIndexer
	minValues []float32
	maxValues []float32
}

func newFloatColumnIndexer() *floatColumnIndexer {
	return new(floatColumnIndexer)
}

func (i *floatColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *floatColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.float())
	i.maxValues = append(i.maxValues, max.float())
}

func (i *floatColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexFloatValues(i.minValues), 4),
		splitFixedLenByteArrays(columnIndexFloatValues(i.maxValues), 4),
		orderOfFloat32(i.minValues),
		orderOfFloat32(i.maxValues),
	)
}

type doubleColumnIndexer struct {
	baseColumnIndexer
	minValues []float64
	maxValues []float64
}

func newDoubleColumnIndexer() *doubleColumnIndexer {
	return new(doubleColumnIndexer)
}

func (i *doubleColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *doubleColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.double())
	i.maxValues = append(i.maxValues, max.double())
}

func (i *doubleColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexDoubleValues(i.minValues), 8),
		splitFixedLenByteArrays(columnIndexDoubleValues(i.maxValues), 8),
		orderOfFloat64(i.minValues),
		orderOfFloat64(i.maxValues),
	)
}

type byteArrayColumnIndexer struct {
	baseColumnIndexer
	sizeLimit int
	minValues []byte
	maxValues []byte
}

func newByteArrayColumnIndexer(sizeLimit int) *byteArrayColumnIndexer {
	return &byteArrayColumnIndexer{sizeLimit: sizeLimit}
}

func (i *byteArrayColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *byteArrayColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = plain.AppendByteArray(i.minValues, min.byteArray())
	i.maxValues = plain.AppendByteArray(i.maxValues, max.byteArray())
}

func (i *byteArrayColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	minValues := splitByteArrays(i.minValues)
	maxValues := splitByteArrays(i.maxValues)
	if sizeLimit := i.sizeLimit; sizeLimit > 0 {
		for i, v := range minValues {
			minValues[i] = truncateLargeMinByteArrayValue(v, sizeLimit)
		}
		for i, v := range maxValues {
			maxValues[i] = truncateLargeMaxByteArrayValue(v, sizeLimit)
		}
	}
	return i.columnIndex(
		minValues,
		maxValues,
		orderOfBytes(minValues),
		orderOfBytes(maxValues),
	)
}

type fixedLenByteArrayColumnIndexer struct {
	baseColumnIndexer
	size      int
	minValues []byte
	maxValues []byte
}

func newFixedLenByteArrayColumnIndexer(size int) *fixedLenByteArrayColumnIndexer {
	return &fixedLenByteArrayColumnIndexer{size: size}
}

func (i *fixedLenByteArrayColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *fixedLenByteArrayColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.byteArray()...)
	i.maxValues = append(i.maxValues, max.byteArray()...)
}

func (i *fixedLenByteArrayColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	// A non-null bound must be a valid FIXED_LEN_BYTE_ARRAY of the declared width.
	minValues := splitFixedLenByteArrays(i.minValues, i.size)
	maxValues := splitFixedLenByteArrays(i.maxValues, i.size)
	return i.columnIndex(minValues, maxValues, orderOfBytes(minValues), orderOfBytes(maxValues))
}

type uint32ColumnIndexer struct {
	baseColumnIndexer
	minValues []uint32
	maxValues []uint32
}

func newUint32ColumnIndexer() *uint32ColumnIndexer {
	return new(uint32ColumnIndexer)
}

func (i *uint32ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *uint32ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.uint32())
	i.maxValues = append(i.maxValues, max.uint32())
}

func (i *uint32ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexUint32Values(i.minValues), 4),
		splitFixedLenByteArrays(columnIndexUint32Values(i.maxValues), 4),
		orderOfUint32(i.minValues),
		orderOfUint32(i.maxValues),
	)
}

type uint64ColumnIndexer struct {
	baseColumnIndexer
	minValues []uint64
	maxValues []uint64
}

func newUint64ColumnIndexer() *uint64ColumnIndexer {
	return new(uint64ColumnIndexer)
}

func (i *uint64ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *uint64ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	if !i.observeBounds(numValues, numNulls, min, max) {
		return
	}
	i.minValues = append(i.minValues, min.uint64())
	i.maxValues = append(i.maxValues, max.uint64())
}

func (i *uint64ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(
		splitFixedLenByteArrays(columnIndexUint64Values(i.minValues), 8),
		splitFixedLenByteArrays(columnIndexUint64Values(i.maxValues), 8),
		orderOfUint64(i.minValues),
		orderOfUint64(i.maxValues),
	)
}

type be128ColumnIndexer struct {
	baseColumnIndexer
	minValues [][16]byte
	maxValues [][16]byte
}

func newBE128ColumnIndexer() *be128ColumnIndexer {
	return new(be128ColumnIndexer)
}

func (i *be128ColumnIndexer) Reset() {
	i.reset()
	i.minValues = i.minValues[:0]
	i.maxValues = i.maxValues[:0]
}

func (i *be128ColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	var minValue, maxValue [16]byte
	if i.observeBounds(numValues, numNulls, min, max) {
		minValue = *(*[16]byte)(min.byteArray())
		maxValue = *(*[16]byte)(max.byteArray())
	}
	i.minValues = append(i.minValues, minValue)
	i.maxValues = append(i.maxValues, maxValue)
}

func (i *be128ColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	minValues := splitFixedLenByteArrays(unsafecast.Slice[byte](i.minValues), 16)
	maxValues := splitFixedLenByteArrays(unsafecast.Slice[byte](i.maxValues), 16)
	return i.fixedSizeColumnIndex(minValues, maxValues)
}

func truncateLargeMinByteArrayValue(value []byte, sizeLimit int) []byte {
	if len(value) > sizeLimit {
		value = value[:sizeLimit]
	}
	return value
}

// truncateLargeMaxByteArrayValue truncates value to sizeLimit and increments
// the prefix so the result remains an upper bound.
//
// When every byte of the prefix is 0xFF, the increment overflows. The
// original value is kept, matching parquet-java where BinaryTruncator.increment
// returns null. An empty prefix, from a size limit of zero, stays empty.
func truncateLargeMaxByteArrayValue(value []byte, sizeLimit int) []byte {
	if len(value) <= sizeLimit {
		return value
	}
	prefix := value[:sizeLimit]
	for _, b := range prefix {
		if b != 0xFF {
			incrementByteArrayInplace(prefix)
			return prefix
		}
	}
	if len(prefix) == 0 {
		return prefix
	}
	return value
}

// incrementByteArray increments the given byte array by 1.
// Reference: https://github.com/apache/parquet-java/blob/master/parquet-column/src/main/java/org/apache/parquet/internal/column/columnindex/BinaryTruncator.java#L124
func incrementByteArrayInplace(value []byte) {
	for i := len(value) - 1; i >= 0; i-- {
		value[i]++
		if value[i] != 0 { // Did not overflow: 0xFF -> 0x00
			return
		}
	}
	// Fully overflowed, so restore all to 0xFF
	for i := range value {
		value[i] = 0xFF
	}
}

func splitByteArrays(data []byte) [][]byte {
	length := 0
	// data is produced by plain.AppendByteArray in IndexPage. The callback
	// does not fail, and ColumnIndex has no error to report if the buffer
	// were somehow corrupt.
	_ = plain.RangeByteArray(data, func([]byte) error {
		length++
		return nil
	})
	buffer := make([]byte, 0, len(data)-(4*length))
	values := make([][]byte, 0, length)
	_ = plain.RangeByteArray(data, func(value []byte) error {
		offset := len(buffer)
		buffer = append(buffer, value...)
		values = append(values, buffer[offset:])
		return nil
	})
	return values
}

func splitFixedLenByteArrays(data []byte, size int) [][]byte {
	data = copyBytes(data)
	values := make([][]byte, len(data)/size)
	for i := range values {
		j := (i + 0) * size
		k := (i + 1) * size
		values[i] = data[j:k:k]
	}
	return values
}

func boundaryOrderOf(minOrder, maxOrder int) format.BoundaryOrder {
	if minOrder == maxOrder {
		switch {
		case minOrder > 0:
			return format.Ascending
		case minOrder < 0:
			return format.Descending
		}
	}
	return format.Unordered
}

type nullColumnIndexer struct {
	baseColumnIndexer
}

func newNullColumnIndexer() *nullColumnIndexer {
	return new(nullColumnIndexer)
}

func (i *nullColumnIndexer) Reset() {
	i.reset()
}

func (i *nullColumnIndexer) IndexPage(numValues, numNulls int64, min, max Value) {
	if i.missingBounds {
		return
	}
	i.observeBounds(numValues, numNulls, min, max)
}

func (i *nullColumnIndexer) ColumnIndex() format.ColumnIndex {
	if i.missingBounds {
		return format.ColumnIndex{}
	}
	return i.columnIndex(nil, nil, 0, 0)
}
