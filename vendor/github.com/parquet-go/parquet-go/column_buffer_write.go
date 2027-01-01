package parquet

import (
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/parquet-go/jsonlite"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/memory"
	"github.com/parquet-go/parquet-go/sparse"
	"google.golang.org/protobuf/types/known/structpb"
)

// writeRowsFunc is the type of functions that apply rows to a set of column
// buffers.
//
// - columns is the array of column buffer where the rows are written.
//
// - rows is the array of Go values to write to the column buffers.
//
//   - levels is used to track the column index, repetition and definition levels
//     of values when writing optional or repeated columns.
type writeRowsFunc func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array)

// writeRowsFuncOf generates a writeRowsFunc function for the given Go type and
// parquet schema. The column path indicates the column that the function is
// being generated for in the parquet schema.
func writeRowsFuncOf(t reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption) writeRowsFunc {
	if leaf, exists := schema.Lookup(path...); exists {
		logicalType := leaf.Node.Type().LogicalType()
		if logicalTypeIs[*format.JsonType](logicalType) {
			return writeRowsFuncOfJSON(t, schema, path)
		}
	}

	switch t {
	case reflect.TypeFor[time.Duration]():
		return writeRowsFuncOfDuration(t, schema, path)
	case reflect.TypeFor[deprecated.Int96]():
		return writeRowsFuncOfRequired(t, schema, path)
	case reflect.TypeFor[time.Time]():
		return writeRowsFuncOfTime(t, schema, path, tagReplacements, false)
	case reflect.TypeFor[json.RawMessage]():
		return writeRowsFuncFor[json.RawMessage](schema, path)
	case reflect.TypeFor[json.Number]():
		return writeRowsFuncFor[json.Number](schema, path)
	case reflect.TypeFor[*structpb.Struct]():
		return writeRowsFuncFor[*structpb.Struct](schema, path)
	case reflect.TypeFor[*jsonlite.Value]():
		return writeRowsFuncFor[*jsonlite.Value](schema, path)
	}

	switch t.Kind() {
	case reflect.Int, reflect.Uint,
		reflect.Int32, reflect.Uint32,
		reflect.Int64, reflect.Uint64:
		return writeRowsFuncOfInt(t, schema, path)
	case reflect.Bool,
		reflect.Float32,
		reflect.Float64:
		return writeRowsFuncOfRequired(t, schema, path)
	case reflect.String:
		return writeRowsFuncOfString(t, schema, path)
	case reflect.Int8, reflect.Int16, reflect.Uint8, reflect.Uint16:
		return writeRowsFuncOfSmallInt(t, schema, path)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			// When the column physical type is FIXED_LEN_BYTE_ARRAY (e.g. the
			// field carries a decimal(...) tag), the optimized direct-memory
			// path would read the slice header bytes instead of the slice
			// contents. Dispatch to a dedicated writer that indirects through
			// the slice header. See issue #508.
			column := schema.lazyLoadState().mapping.lookup(path)
			if column.node.Type().Kind() == FixedLenByteArray {
				return writeRowsFuncOfByteSlice(t, schema, path)
			}
			return writeRowsFuncOfRequired(t, schema, path)
		} else {
			return writeRowsFuncOfSlice(t, schema, path, tagReplacements)
		}
	case reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return writeRowsFuncOfArray(t, schema, path)
		}
	case reflect.Pointer:
		return writeRowsFuncOfPointer(t, schema, path, tagReplacements)
	case reflect.Struct:
		return writeRowsFuncOfStruct(t, schema, path, tagReplacements)
	case reflect.Map:
		return writeRowsFuncOfMap(t, schema, path, tagReplacements)
	case reflect.Interface:
		return writeRowsFuncOfInterface(t, schema, path)
	}
	panic("cannot convert Go values of type " + typeNameOf(t) + " to parquet value")
}

func writeRowsFuncOfRequired(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	columnIndex := column.columnIndex
	if columnIndex == math.MaxUint16 {
		panic("parquet: column not found: " + path.String())
	}
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		columns[columnIndex].writeValues(levels, rows)
	}
}

// writeRowsFuncOfString writes Go strings. A string tagged as uuid maps to a
// FIXED_LEN_BYTE_ARRAY(16) column, where the text has to be parsed: the direct
// memory path would copy the string header instead.
func writeRowsFuncOfString(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	if column.node == nil || !logicalTypeIs[*format.UUIDType](column.node.Type().LogicalType()) {
		return writeRowsFuncOfRequired(t, schema, path)
	}

	columnIndex := column.columnIndex
	size := column.node.Type().Length()
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		n := rows.Len()
		if n == 0 {
			columns[columnIndex].writeValues(levels, rows)
			return
		}

		buf := byteSliceBufPool.Get(
			func() *byteSliceBuf { return new(byteSliceBuf) },
			func(b *byteSliceBuf) { b.values = b.values[:0] },
		)
		buf.values = slices.Grow(buf.values, n*size)[:n*size]
		clear(buf.values)
		defer byteSliceBufPool.Put(buf)

		stringArray := rows.StringArray()
		for i := range n {
			// An empty string is the Go zero value, including the one written
			// for a nil pointer or a null row, and stays the zero UUID.
			s := stringArray.Index(i)
			if s == "" {
				continue
			}
			u, err := uuid.Parse(s)
			if err != nil {
				panic(fmt.Errorf("cannot parse string %q as UUID: %w", s, err))
			}
			copy(buf.values[i*size:], u[:])
		}

		flatArray := sparse.UnsafeArray(unsafe.Pointer(&buf.values[0]), n, uintptr(size))
		columns[columnIndex].writeValues(levels, flatArray)
	}
}

func writeRowsFuncOfSmallInt(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	columnIndex := column.columnIndex
	if columnIndex == math.MaxUint16 {
		panic("parquet: column not found: " + path.String())
	}

	kind := t.Kind()
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		n := rows.Len()
		if n == 0 {
			columns[columnIndex].writeValues(levels, rows)
			return
		}

		buf := smallIntBufPool.Get(
			func() *smallIntBuf { return new(smallIntBuf) },
			func(b *smallIntBuf) { b.values = b.values[:0] },
		)
		buf.values = slices.Grow(buf.values, n)[:n]
		defer smallIntBufPool.Put(buf)

		switch kind {
		case reflect.Int8:
			a := rows.Int8Array()
			for i := range n {
				buf.values[i] = int32(a.Index(i))
			}
		case reflect.Int16:
			a := rows.Int16Array()
			for i := range n {
				buf.values[i] = int32(a.Index(i))
			}
		case reflect.Uint8:
			a := rows.Uint8Array()
			for i := range n {
				buf.values[i] = int32(a.Index(i))
			}
		case reflect.Uint16:
			a := rows.Uint16Array()
			for i := range n {
				buf.values[i] = int32(a.Index(i))
			}
		}

		widenedArray := sparse.MakeInt32Array(buf.values).UnsafeArray()
		columns[columnIndex].writeValues(levels, widenedArray)
	}
}

type smallIntBuf struct{ values []int32 }

var smallIntBufPool memory.Pool[smallIntBuf]

type wideIntBuf struct{ values []int64 }

var wideIntBufPool memory.Pool[wideIntBuf]

func writeRowsFuncOfInt(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	columnIndex := column.columnIndex
	if columnIndex == math.MaxUint16 {
		panic("parquet: column not found: " + path.String())
	}

	goSize := t.Size()
	colKind := column.node.Type().Kind()

	// When the Go type size doesn't match the column's physical type size,
	// we need to convert values element-by-element. This happens when tags
	// like int(32) or uint(32) override the default column bit width.
	// For example: uint64 with int(32) tag, or int with int(32) on 64-bit.
	if goSize > 4 && colKind == Int32 {
		// 8-byte Go type → 4-byte column: narrow
		signed := t.Kind() == reflect.Int || t.Kind() == reflect.Int64
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			n := rows.Len()
			if n == 0 {
				columns[columnIndex].writeValues(levels, rows)
				return
			}

			buf := smallIntBufPool.Get(
				func() *smallIntBuf { return new(smallIntBuf) },
				func(b *smallIntBuf) { b.values = b.values[:0] },
			)
			buf.values = slices.Grow(buf.values, n)[:n]
			defer smallIntBufPool.Put(buf)

			if signed {
				a := rows.Int64Array()
				for i := range n {
					buf.values[i] = int32(a.Index(i))
				}
			} else {
				a := rows.Uint64Array()
				for i := range n {
					buf.values[i] = int32(uint32(a.Index(i)))
				}
			}

			narrowedArray := sparse.MakeInt32Array(buf.values).UnsafeArray()
			columns[columnIndex].writeValues(levels, narrowedArray)
		}
	}

	if goSize <= 4 && colKind == Int64 {
		// 4-byte Go type → 8-byte column: widen
		signed := t.Kind() == reflect.Int || t.Kind() == reflect.Int32
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			n := rows.Len()
			if n == 0 {
				columns[columnIndex].writeValues(levels, rows)
				return
			}

			buf := wideIntBufPool.Get(
				func() *wideIntBuf { return new(wideIntBuf) },
				func(b *wideIntBuf) { b.values = b.values[:0] },
			)
			buf.values = slices.Grow(buf.values, n)[:n]
			defer wideIntBufPool.Put(buf)

			if signed {
				a := rows.Int32Array()
				for i := range n {
					buf.values[i] = int64(a.Index(i))
				}
			} else {
				a := rows.Uint32Array()
				for i := range n {
					buf.values[i] = int64(a.Index(i))
				}
			}

			widenedArray := sparse.MakeInt64Array(buf.values).UnsafeArray()
			columns[columnIndex].writeValues(levels, widenedArray)
		}
	}

	// Default: Go type size matches column physical type size.
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		columns[columnIndex].writeValues(levels, rows)
	}
}

// writeRowsFuncOfDuration converts time.Duration values to the unit of a TIME
// column in milliseconds or microseconds. Other columns take the integer path,
// and so do map keys and values: reading them ignores the TIME unit and expects
// nanoseconds. Fields of a struct inside a map are converted.
func writeRowsFuncOfDuration(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	if column.node == nil {
		return writeRowsFuncOfInt(t, schema, path)
	}
	timeType, ok := logicalTypeOf[*format.TimeType](column.node.Type().LogicalType())
	if !ok || isNanos(timeType.Unit) {
		return writeRowsFuncOfInt(t, schema, path)
	}
	if n := len(path); n >= 2 && path[n-2] == "key_value" {
		if node := findByPath(schema, path[:n-2]); node != nil && isMap(node) {
			return writeRowsFuncOfInt(t, schema, path)
		}
	}

	columnIndex := column.columnIndex
	millis := isMillis(timeType.Unit)
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		n := rows.Len()
		if n == 0 {
			columns[columnIndex].writeValues(levels, rows)
			return
		}

		durations := rows.Int64Array()
		if millis {
			buf := smallIntBufPool.Get(
				func() *smallIntBuf { return new(smallIntBuf) },
				func(b *smallIntBuf) { b.values = b.values[:0] },
			)
			buf.values = slices.Grow(buf.values, n)[:n]
			defer smallIntBufPool.Put(buf)

			for i := range n {
				buf.values[i] = int32(time.Duration(durations.Index(i)).Milliseconds())
			}
			columns[columnIndex].writeValues(levels, sparse.MakeInt32Array(buf.values).UnsafeArray())
			return
		}

		buf := wideIntBufPool.Get(
			func() *wideIntBuf { return new(wideIntBuf) },
			func(b *wideIntBuf) { b.values = b.values[:0] },
		)
		buf.values = slices.Grow(buf.values, n)[:n]
		defer wideIntBufPool.Put(buf)

		for i := range n {
			buf.values[i] = time.Duration(durations.Index(i)).Microseconds()
		}
		columns[columnIndex].writeValues(levels, sparse.MakeInt64Array(buf.values).UnsafeArray())
	}
}

func writeRowsFuncOfOptional(t reflect.Type, schema *Schema, path columnPath, writeRows writeRowsFunc) writeRowsFunc {
	// For interface types, we just increment the definition level for present
	// values without checking for null indexes.
	// Interface: handled by writeRowsFuncOfInterface which manages levels internally
	writeOptional := func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			writeRows(columns, levels, rows)
			return
		}
		levels.definitionLevel++
		writeRows(columns, levels, rows)
	}

	switch t.Kind() {
	case reflect.Interface:
		return writeOptional
	case reflect.Slice:
		// For slices (nested lists), we need to distinguish between nil slices
		// and empty slices. Nil slices should not increment the definition level
		// (they represent null), while non-nil empty slices should increment it
		// (they represent an empty list).
		if t.Elem().Kind() != reflect.Uint8 {
			type sliceHeader struct {
				base unsafe.Pointer
				len  int
				cap  int
			}
			return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
				if rows.Len() == 0 {
					writeRows(columns, levels, rows)
					return
				}
				// Process each slice individually to check for nil
				for i := range rows.Len() {
					p := (*sliceHeader)(rows.Index(i))
					elemLevels := levels
					// A nil slice has base=nil, while an empty slice has base!=nil but len=0
					// We need to increment definition level for non-nil slices (including empty ones)
					if p.base != nil {
						elemLevels.definitionLevel++
					}
					writeRows(columns, elemLevels, rows.Slice(i, i+1))
				}
			}
		}
	}

	nullIndex := nullIndexFuncOf(t)
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			writeRows(columns, levels, rows)
			return
		}

		nulls := acquireBitmap(rows.Len())
		defer releaseBitmap(nulls)
		nullIndex(nulls.bits, rows)

		nullLevels := levels
		levels.definitionLevel++
		// In this function, we are dealing with optional values which are
		// neither pointers nor slices; for example, a int32 field marked
		// "optional" in its parent struct.
		//
		// We need to find zero values, which should be represented as nulls
		// in the parquet column. In order to minimize the calls to writeRows
		// and maximize throughput, we use the nullIndex and nonNullIndex
		// functions, which are type-specific implementations of the algorithm.
		//
		// Sections of the input that are contiguous nulls or non-nulls can be
		// sent to a single call to writeRows to be written to the underlying
		// buffer since they share the same definition level.
		//
		// This optimization is defeated by inputs alternating null and non-null
		// sequences of single values, we do not expect this condition to be a
		// common case.
		for i := 0; i < rows.Len(); {
			j := 0
			x := i / 64
			y := i % 64

			if y != 0 {
				if b := nulls.bits[x] >> uint(y); b == 0 {
					x++
					y = 0
				} else {
					y += bits.TrailingZeros64(b)
					goto writeNulls
				}
			}

			for x < len(nulls.bits) && nulls.bits[x] == 0 {
				x++
			}

			if x < len(nulls.bits) {
				y = bits.TrailingZeros64(nulls.bits[x]) % 64
			}

		writeNulls:
			if j = x*64 + y; j > rows.Len() {
				j = rows.Len()
			}

			if i < j {
				writeRows(columns, nullLevels, rows.Slice(i, j))
				i = j
			}

			if y != 0 {
				// b is bits[y:] of this word. The next zero bit is the
				// next null, which ends this non-null run. A word with
				// no null left ends at bit 64; the next iteration then
				// scans whole words.
				b := nulls.bits[x] >> uint(y)
				y += bits.TrailingZeros64(^b)
				goto writeNonNulls
			}

			for x < len(nulls.bits) && nulls.bits[x] == ^uint64(0) {
				x++
			}

			if x < len(nulls.bits) {
				y = bits.TrailingZeros64(^nulls.bits[x]) % 64
			}

		writeNonNulls:
			if j = x*64 + y; j > rows.Len() {
				j = rows.Len()
			}

			if i < j {
				writeRows(columns, levels, rows.Slice(i, j))
				i = j
			}
		}

	}
}

func writeRowsFuncOfArray(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	arrayLen := t.Len()
	columnLen := column.node.Type().Length()
	if arrayLen != columnLen {
		panic(fmt.Sprintf("cannot convert Go values of type "+typeNameOf(t)+" to FIXED_LEN_BYTE_ARRAY(%d)", columnLen))
	}
	return writeRowsFuncOfRequired(t, schema, path)
}

type byteSliceBuf struct{ values []byte }

var byteSliceBufPool memory.Pool[byteSliceBuf]

// writeRowsFuncOfByteSlice handles writing []byte Go fields into a
// FIXED_LEN_BYTE_ARRAY column. The optimized path used for other []byte
// columns treats each sparse.Array element as raw bytes, but for a slice
// field that element is a slice header. This function reads each slice via
// rows.StringArray() (string and []byte share the ptr/len header layout),
// copies the referenced bytes into a contiguous scratch buffer, and forwards
// the buffer as a flat sparse.Array so the column buffer's existing write
// path sees real fixed-size elements.
func writeRowsFuncOfByteSlice(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	column := schema.lazyLoadState().mapping.lookup(path)
	columnIndex := column.columnIndex
	if columnIndex == math.MaxUint16 {
		panic("parquet: column not found: " + path.String())
	}
	size := column.node.Type().Length()
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		n := rows.Len()
		if n == 0 {
			columns[columnIndex].writeValues(levels, rows)
			return
		}

		buf := byteSliceBufPool.Get(
			func() *byteSliceBuf { return new(byteSliceBuf) },
			func(b *byteSliceBuf) { b.values = b.values[:0] },
		)
		buf.values = slices.Grow(buf.values, n*size)[:n*size]
		// Zero-fill so empty/nil slice slots emit placeholder bytes; the
		// pooled buffer may otherwise carry stale contents from a previous
		// caller. The optional wrapper upstream marks those rows null via
		// the definition level, matching fixedLenByteArrayColumnBuffer.writeNull.
		clear(buf.values)
		defer byteSliceBufPool.Put(buf)

		stringArray := rows.StringArray()
		for i := range n {
			s := stringArray.Index(i)
			switch len(s) {
			case 0:
			case size:
				copy(buf.values[i*size:], s)
			default:
				panic(fmt.Sprintf("cannot write byte slice of length %d to FIXED_LEN_BYTE_ARRAY(%d) column", len(s), size))
			}
		}

		flatArray := sparse.UnsafeArray(unsafe.Pointer(&buf.values[0]), n, uintptr(size))
		columns[columnIndex].writeValues(levels, flatArray)
	}
}

func writeRowsFuncOfPointer(t reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption) writeRowsFunc {
	elemType := t.Elem()
	// *time.Time already records a nil pointer as null. The time writer must
	// not treat a present zero time as null or add the optional level again.
	// A time.Time value written directly still owns that level, even when a
	// parent list, map, or group has already counted one of its own.
	var writeRows writeRowsFunc
	if elemType == reflect.TypeFor[time.Time]() {
		writeRows = writeRowsFuncOfTime(elemType, schema, path, tagReplacements, true)
	} else {
		writeRows = writeRowsFuncOf(elemType, schema, path, tagReplacements)
	}
	return writeRowsFuncOfPointerValue(elemType, schema, path, writeRows)
}

// writeRowsFuncOfPointerValue writes values of a pointer type. A nil pointer is
// a null; a non-nil pointer writes the value writeRows produces. When the
// schema node is optional, a non-nil pointer increments the definition level.
// A nil pointer on a required leaf (or repeated element) writes a physical
// zero, because a required value cannot be null. An empty path is a pointer to
// the row value, which does not change levels.
func writeRowsFuncOfPointerValue(elemType reflect.Type, schema *Schema, path columnPath, writeRows writeRowsFunc) writeRowsFunc {
	elemSize := uintptr(elemType.Size())

	if len(path) == 0 {
		// This code path is taken when generating a writeRowsFunc for a pointer
		// type. In this case, we do not need to increase the definition level
		// since we are not deailng with an optional field but a pointer to the
		// row type.
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			if rows.Len() == 0 {
				writeRows(columns, levels, rows)
				return
			}

			for i := range rows.Len() {
				p := *(*unsafe.Pointer)(rows.Index(i))
				a := sparse.Array{}
				if p != nil {
					a = makeArray(p, 1, elemSize)
				}
				writeRows(columns, levels, a)
			}
		}
	}

	// Check if the schema node at this path is optional. If not, the pointer
	// is just a Go implementation detail (like proto message types) and we
	// should not increment the definition level.
	node := findByPath(schema, path)
	isOptional := node != nil && node.Optional()
	// Repeated columns interpret a batch as elements of one row, not as
	// separate rows. Keep their repetition-level handling on the scalar path.
	if leaf, ok := schema.Lookup(path...); ok && isOptional && leaf.MaxRepetitionLevel == 0 &&
		elemType != reflect.TypeFor[json.RawMessage]() && elemType != reflect.TypeFor[json.Number]() {
		switch elemType {
		case reflect.TypeFor[time.Time]():
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerTimeBufPool)
		}
		switch elemType.Kind() {
		case reflect.Bool, reflect.Int8, reflect.Uint8:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerInt8BufPool)
		case reflect.Int, reflect.Uint:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerIntBufPool)
		case reflect.Int16, reflect.Uint16:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerInt16BufPool)
		case reflect.Int32, reflect.Uint32, reflect.Float32:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerInt32BufPool)
		case reflect.Int64, reflect.Uint64, reflect.Float64:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerInt64BufPool)
		case reflect.String:
			return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerStringBufPool)
		case reflect.Slice:
			if elemType.Elem().Kind() == reflect.Uint8 && leaf.Node.Type().Kind() == ByteArray {
				// Byte-array writers use only the shared string/slice data and length header.
				return writeRowsFuncOfPointerLeaf(leaf.ColumnIndex, writeRows, &pointerStringBufPool)
			}
		}
	}
	// A legacy repeated fixed-length byte array (for example []*uuid.UUID
	// without a list tag) has a single definition level meaning the element
	// is present. The slice writer has already consumed that level, so a nil
	// pointer must be written one level lower. Otherwise the missing value is
	// read back as a present zero UUID.
	nilDropsDefinitionLevel := node != nil && node.Repeated() && !isOptional &&
		node.Leaf() && node.Type().Kind() == FixedLenByteArray
	// A required leaf or repeated element has no definition level of its own,
	// so a nil pointer cannot be written as null. Write one zero value so both
	// plain and dictionary columns stay aligned with the definition levels.
	// Repeated fixed-length byte arrays keep the definition-level drop above so
	// nil stays distinct from a zero value. The zero lives for the writer and
	// is only read.
	var zero reflect.Value
	if node != nil && !isOptional && !nilDropsDefinitionLevel && (node.Repeated() || node.Leaf()) {
		zero = reflect.New(elemType)
	}

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			writeRows(columns, levels, rows)
			return
		}

		for i := range rows.Len() {
			p := *(*unsafe.Pointer)(rows.Index(i))
			a := sparse.Array{}
			elemLevels := levels
			if p != nil {
				a = makeArray(p, 1, elemSize)
				if isOptional {
					elemLevels.definitionLevel++
				}
			} else if nilDropsDefinitionLevel && elemLevels.definitionLevel > 0 {
				elemLevels.definitionLevel--
			} else if zero.IsValid() {
				a = makeArray(zero.UnsafePointer(), 1, elemSize)
			}
			writeRows(columns, elemLevels, a)
		}

	}
}

// pointerLeafValue limits scratch storage to leaf representations with bounded
// size. The typed array keeps strings, byte slices and time locations visible
// to the garbage collector while the element writer consumes them.
type pointerLeafValue interface {
	bool | int | int8 | int16 | int32 | int64 | uint | uint8 | uint16 | uint32 | uint64 |
		float32 | float64 | string | []byte | time.Time
}

// Pointer-free leaves share raw-bit scratch of the same width. String headers
// and timestamps retain typed storage so their references remain visible to GC.
var (
	pointerIntBufPool    memory.Pool[[256]int]
	pointerInt8BufPool   memory.Pool[[256]int8]
	pointerInt16BufPool  memory.Pool[[256]int16]
	pointerInt32BufPool  memory.Pool[[256]int32]
	pointerInt64BufPool  memory.Pool[[256]int64]
	pointerStringBufPool memory.Pool[[256]string]
	pointerTimeBufPool   memory.Pool[[256]time.Time]
)

func writeRowsFuncOfPointerLeaf[T pointerLeafValue](columnIndex int, writeRows writeRowsFunc, pool *memory.Pool[[256]T]) writeRowsFunc {
	var value T
	elemSize := unsafe.Sizeof(value)
	kind := reflect.TypeFor[T]().Kind()
	// Keep this scalar specialization out of other leaf dispatchers.
	if kind == reflect.String {
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			if rows.Len() == 0 {
				writeRows(columns, levels, rows)
				return
			}
			// Plain byte arrays can use the scalar column API. Dictionaries
			// keep writeValues so levels are published before a failed insert.
			if rows.Len() < 16 {
				if col, ok := columns[columnIndex].(*optionalColumnBuffer); ok {
					if base, ok := col.base.(*byteArrayColumnBuffer); ok && levels.definitionLevel+1 == col.maxDefinitionLevel {
						valueLevels := levels
						valueLevels.definitionLevel++
						for i := range rows.Len() {
							p := *(*unsafe.Pointer)(rows.Index(i))
							if p == nil {
								col.writeNull(levels)
							} else {
								// Reserve metadata so a first scalar append uses the
								// same pooled storage as the batched column API.
								if base.offsets.Len() == base.lengths.Len() {
									base.offsets.Grow(1)
								}
								base.lengths.Grow(1)
								value := *(*string)(p)
								col.writeByteArray(valueLevels, unsafe.Slice(unsafe.StringData(value), len(value)))
							}
						}
						return
					}
				}
				valueLevels := levels
				valueLevels.definitionLevel++
				for i := range rows.Len() {
					p := *(*unsafe.Pointer)(rows.Index(i))
					if p == nil {
						columns[columnIndex].writeNull(levels)
					} else {
						writeRows(columns, valueLevels, makeArray(p, 1, elemSize))
					}
				}
				return
			}

			writePointerLeafBatch(columnIndex, elemSize, writeRows, pool, kind, columns, levels, rows)
		}
	}
	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 1 {
			p := *(*unsafe.Pointer)(rows.Index(0))
			if p == nil {
				columns[columnIndex].writeNull(levels)
			} else {
				levels.definitionLevel++
				writeRows(columns, levels, makeArray(p, 1, elemSize))
			}
			return
		}
		if rows.Len() == 0 {
			writeRows(columns, levels, rows)
			return
		}
		writePointerLeafBatch(columnIndex, elemSize, writeRows, pool, kind, columns, levels, rows)
	}
}

func writePointerLeafBatch[T pointerLeafValue](columnIndex int, elemSize uintptr, writeRows writeRowsFunc, pool *memory.Pool[[256]T], kind reflect.Kind, columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
	var value T
	scratchSize := unsafe.Sizeof(value)
	valueLevels := levels
	valueLevels.definitionLevel++
	transitions := 0
	for i, n := 1, min(rows.Len(), 32); i < n; i++ {
		if (*(*unsafe.Pointer)(rows.Index(i - 1)) == nil) != (*(*unsafe.Pointer)(rows.Index(i)) == nil) {
			transitions++
		}
	}
	if rows.Len() < 16 || transitions > 8 {
		for i := range rows.Len() {
			p := *(*unsafe.Pointer)(rows.Index(i))
			if p == nil {
				columns[columnIndex].writeNull(levels)
			} else {
				writeRows(columns, valueLevels, makeArray(p, 1, elemSize))
			}
		}
		return
	}

	var buf *[256]T
	defer func() {
		if buf != nil {
			clear(buf[:])
			pool.Put(buf)
		}
	}()
	for i := 0; i < rows.Len(); {
		p := *(*unsafe.Pointer)(rows.Index(i))
		j := i + 1
		if p == nil {
			for j < rows.Len() && *(*unsafe.Pointer)(rows.Index(j)) == nil {
				j++
			}
			if j == i+1 {
				columns[columnIndex].writeNull(levels)
			} else {
				// Only the length is consumed at a null definition level.
				columns[columnIndex].writeValues(levels, rows.Slice(i, j))
			}
		} else {
			for j < rows.Len() && *(*unsafe.Pointer)(rows.Index(j)) != nil {
				j++
			}
			run := rows.Slice(i, j)
			batch := run.Len() > 1
			if batch && (kind == reflect.String || kind == reflect.Slice) {
				if dictionary := columns[columnIndex].Dictionary(); dictionary != nil {
					// Unknown dictionary wrappers keep the original dispatch,
					// as do insertions that might exceed the byte limit.
					dict, ok := dictionary.(*byteArrayDictionary)
					batch = ok && pointerBatchFitsByteLimit(run, math.MaxUint32-uint64(dict.values.Len()))
				}
			}
			if !batch {
				for k := range run.Len() {
					p := *(*unsafe.Pointer)(run.Index(k))
					writeRows(columns, valueLevels, makeArray(p, 1, elemSize))
				}
			} else {
				if buf == nil {
					buf = pool.Get(func() *[256]T { return new([256]T) }, func(*[256]T) {})
				}
				for k := 0; k < run.Len(); {
					n := min(run.Len()-k, len(buf))
					for l := range n {
						buf[l] = **(**T)(run.Index(k + l))
					}
					writeRows(columns, valueLevels, makeArray(unsafe.Pointer(&buf[0]), n, scratchSize))
					k += n
				}
			}
		}
		i = j
	}
}

// pointerBatchFitsByteLimit conservatively counts every payload, including
// duplicates. String and byte-slice headers both start with a data pointer and
// length. The caller supplies only non-nil pointers to those two types.
func pointerBatchFitsByteLimit(rows sparse.Array, limit uint64) bool {
	for i := range rows.Len() {
		p := *(*unsafe.Pointer)(rows.Index(i))
		n := uint64(len(*(*string)(p)))
		if n > limit {
			return false
		}
		limit -= n
	}
	return true
}

func writeRowsFuncOfSlice(t reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption) writeRowsFunc {
	elemType := t.Elem()
	elemSize := uintptr(elemType.Size())

	// If the current node is a LIST, we need to drill down to the element
	// to find the schema node for the slice elements.
	if node := findByPath(schema, path); node != nil && isList(node) {
		path = path.append("list", "element")
	}

	writeRows := writeRowsFuncOf(elemType, schema, path, tagReplacements)

	// Check if the element schema node is optional.
	// This handles the case of `parquet-element:",optional"` tag where
	// the list elements themselves are optional (non-pointer basic types).
	// For pointer types (like []*string), the pointer handling already
	// takes care of optionality via writeRowsFuncOfPointer.
	// JSON string and byte elements do the same in writeRowsFuncOfJSON;
	// wrapping them again writes past the column's max definition level.
	// time.Time records its own optional definition level. Wrapping it again
	// writes one level past the column maximum.
	if elemType.Kind() != reflect.Pointer && elemType != reflect.TypeFor[time.Time]() {
		if node := findByPath(schema, path); node != nil && node.Optional() && !isJSONStringOrBytes(elemType, node) {
			writeRows = writeRowsFuncOfOptional(elemType, schema, path, writeRows)
		}
	}

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		type sliceHeader struct {
			base unsafe.Pointer
			len  int
			cap  int
		}

		if rows.Len() == 0 {
			writeRows(columns, levels, rows)
			return
		}

		levels.repetitionDepth++

		for i := range rows.Len() {
			p := (*sliceHeader)(rows.Index(i))
			a := makeArray(p.base, p.len, elemSize)
			b := sparse.Array{}

			elemLevels := levels
			if a.Len() > 0 {
				b = a.Slice(0, 1)
				elemLevels.definitionLevel++
			}

			writeRows(columns, elemLevels, b)

			if a.Len() > 1 {
				elemLevels.repetitionLevel = elemLevels.repetitionDepth

				writeRows(columns, elemLevels, a.Slice(1, a.Len()))
			}
		}

	}
}

func writeRowsFuncOfStruct(t reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption) writeRowsFunc {
	type column struct {
		offset    uintptr
		writeRows writeRowsFunc
	}

	fields := structFieldsOf(path, t, tagReplacements)
	columns := make([]column, len(fields))

	for i, f := range fields {
		columnPath := path.append(f.Name)
		// Check if the schema node at the field path is optional and/or a list
		// Use the schema structure, not the Go struct tags
		node := findByPath(schema, columnPath)
		list := false
		forEachStructTagOption(f, func(_ reflect.Type, option, _ string) {
			switch option {
			case "list":
				list = true
			}
		})
		// writeRowsFuncOfSlice drills into list.element. Drilling here first
		// makes a JSON element look like a plain JSON column while the Go
		// value is still the whole slice, so the slice is stored as one null
		// and reads back empty. Non-JSON lists keep the pre-drilled path.
		if list && !listElementIsJSON(node) {
			columnPath = columnPath.append("list", "element")
		}
		writeRows := writeRowsFuncOf(f.Type, schema, columnPath, tagReplacements)
		// Check if the schema node is optional (from the schema, not the Go struct tag)
		if node.Optional() {
			kind := f.Type.Kind()
			switch {
			case kind == reflect.Pointer:
			case kind == reflect.Interface:
				// Interface types handle their own definition levels through
				// writeRowsFuncOfInterface -> writeValueFuncOf -> writeValueFuncOfOptional
			case kind == reflect.Slice && !list && f.Type.Elem().Kind() != reflect.Uint8:
				// A JSON column stores the slice as one value, so a nil slice is
				// null and an empty slice is present. Otherwise optional applies
				// to the list elements, which the slice writer records.
				if node.Leaf() && logicalTypeIs[*format.JsonType](node.Type().LogicalType()) {
					writeRows = writeRowsFuncOfOptional(f.Type, schema, columnPath, writeRows)
				}
			case f.Type == reflect.TypeFor[json.RawMessage]():
				// json.RawMessage handles its own definition levels through
				// writeRowsFuncFor -> writeValueFuncOf -> writeValueFuncOfOptional,
				// or through writeRowsFuncOfJSON for JSON columns.
			case isJSONStringOrBytes(f.Type, node):
				// Strings and byte slices in JSON columns handle their own
				// definition levels through writeRowsFuncOfJSON.
			case f.Type == reflect.TypeFor[time.Time]():
				// time.Time is a struct but has IsZero() method,
				// so it needs special handling.
				// Don't use writeRowsFuncOfOptional which relies
				// on bitmap batching.
			default:
				writeRows = writeRowsFuncOfOptional(f.Type, schema, columnPath, writeRows)
			}
		}

		columns[i] = column{
			offset:    f.Offset,
			writeRows: writeRows,
		}
	}

	return func(buffers []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			for _, column := range columns {
				column.writeRows(buffers, levels, rows)
			}
		} else {
			for _, column := range columns {
				column.writeRows(buffers, levels, rows.Offset(column.offset))
			}
		}
	}
}

func writeRowsFuncOfInterface(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	node := findByPath(schema, path)
	if node == nil {
		panic("column not found: " + path.String())
	}

	columnIndex := findColumnIndex(schema, node, path)
	if columnIndex == math.MaxUint16 {
		// Empty group node (e.g., from interface{} in map[string]any).
		// Return a no-op function since there are no columns to write.
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			// No-op: nothing to write for empty groups
		}
	}

	// Get the schema-based write function for this node
	_, writeValue := writeValueFuncOf(columnIndex, node)

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		for i := range rows.Len() {
			writeValue(columns, levels, reflect.NewAt(t, rows.Index(i)).Elem())
		}
	}
}

// writeRowsFuncOfMapToGroup handles writing a Go map to a Parquet GROUP schema
// (as opposed to a MAP logical type). This allows map[string]T to be written
// to schemas with named optional fields.
func writeRowsFuncOfMapToGroup(t reflect.Type, schema *Schema, path columnPath, groupNode Node, tagReplacements []StructTagOption) writeRowsFunc {
	if t.Key().Kind() != reflect.String {
		panic("map keys must be strings when writing to GROUP schema")
	}

	type fieldWriter struct {
		fieldName  string
		writeRows  writeRowsFunc // Writes null/empty value
		writeValue writeValueFunc
	}

	fields := groupNode.Fields()
	if len(fields) == 0 {
		// Empty group - return no-op function
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			// No-op: empty group has no fields to write
		}
	}

	writers := make([]fieldWriter, len(fields))
	valueType := t.Elem()
	columnIndex := findColumnIndex(schema, findByPath(schema, path), path)

	for i, field := range fields {
		fieldPath := path.append(field.Name())
		writeRows := writeRowsFuncOf(valueType, schema, fieldPath, tagReplacements)
		// time.Time owns this level. The wrapper would count it a second time.
		if field.Optional() && valueType != reflect.TypeFor[time.Time]() {
			writeRows = writeRowsFuncOfOptional(valueType, schema, fieldPath, writeRows)
		}

		var writeValue writeValueFunc
		columnIndex, writeValue = writeValueFuncOf(columnIndex, field)

		writers[i] = fieldWriter{
			fieldName:  field.Name(),
			writeRows:  writeRows,
			writeValue: writeValue,
		}
	}

	// We make sepcial cases for the common types to avoid paying the cost of
	// reflection in calls like MapIndex which force the returned value to be
	// allocated on the heap.
	var writeMaps writeRowsFunc
	switch {
	case t.ConvertibleTo(reflect.TypeFor[map[string]string]()):
		writeMaps = func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			numRows := rows.Len()
			numValues := len(writers) * numRows
			buffer := stringArrayPool.Get(
				func() *stringArray { return new(stringArray) },
				func(b *stringArray) { b.values = b.values[:0] },
			)
			buffer.values = slices.Grow(buffer.values, numValues)[:numValues]
			defer stringArrayPool.Put(buffer)
			defer clear(buffer.values)

			for i := range numRows {
				m := *(*map[string]string)(reflect.NewAt(t, rows.Index(i)).UnsafePointer())
				for j := range writers {
					buffer.values[j*numRows+i] = m[writers[j].fieldName]
				}
			}

			for j := range writers {
				a := sparse.MakeStringArray(buffer.values[j*numRows : (j+1)*numRows])
				writers[j].writeRows(columns, levels, a.UnsafeArray())
			}
		}

	case t.ConvertibleTo(reflect.TypeFor[map[string]any]()):
		writeMaps = func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			for i := range rows.Len() {
				m := *(*map[string]any)(reflect.NewAt(t, rows.Index(i)).UnsafePointer())

				for j := range writers {
					w := &writers[j]
					v := m[w.fieldName]
					w.writeValue(columns, levels, reflect.ValueOf(v))
				}
			}
		}

	default:
		writeMaps = func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			for i := range rows.Len() {
				m := reflect.NewAt(t, rows.Index(i)).Elem()

				for j := range writers {
					w := &writers[j]
					keyValue := reflect.ValueOf(&w.fieldName).Elem()
					mapValue := m.MapIndex(keyValue)
					w.writeValue(columns, levels, mapValue)
				}
			}
		}
	}

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			for _, w := range writers {
				w.writeRows(columns, levels, sparse.Array{})
			}
		} else {
			writeMaps(columns, levels, rows)
		}
	}
}

type stringArray struct{ values []string }

var stringArrayPool memory.Pool[stringArray]

// findColumnIndex finds the column index for a given node and path.
// For leaf nodes, returns the column index directly.
// For group nodes, recursively finds the first leaf column.
// Returns -1 for empty group nodes (groups with no fields), which can occur
// when using interface{} types in maps (e.g., map[string]any).
func findColumnIndex(schema *Schema, node Node, path columnPath) uint16 {
	col := schema.lazyLoadState().mapping.lookup(path)
	if col.columnIndex <= MaxColumnIndex {
		return col.columnIndex
	}
	if node.Leaf() {
		panic("node is a leaf but has no column index: " + path.String())
	}
	fields := node.Fields()
	if len(fields) == 0 {
		// Empty group nodes can occur with interface{} types (e.g., map[string]any).
		// Return MaxUint16 to indicate there are no columns to write.
		return math.MaxUint16
	}
	firstFieldPath := path.append(fields[0].Name())
	return findColumnIndex(schema, fields[0], firstFieldPath)
}

func writeRowsFuncOfMap(t reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption) writeRowsFunc {
	// Check if the schema at this path is a MAP or a GROUP.
	node := findByPath(schema, path)
	if node != nil && !isMap(node) {
		// The schema is a GROUP (not a MAP), so we need to handle it differently.
		// Instead of using key_value structure, we iterate through the GROUP's fields
		// and look up corresponding map keys.
		return writeRowsFuncOfMapToGroup(t, schema, path, node, tagReplacements)
	}

	// Standard MAP logical type handling
	keyPath := path.append("key_value", "key")
	keyType := t.Key()
	writeKeys := writeRowsFuncOf(keyType, schema, keyPath, tagReplacements)

	valuePath := path.append("key_value", "value")
	valueNode := findByPath(schema, valuePath)
	// If the value is a LIST type, adjust the path to include list/element.
	// JSON elements stay on the list node so the slice writer splits them;
	// see writeRowsFuncOfStruct.
	if valueNode != nil && isList(valueNode) && !listElementIsJSON(valueNode) {
		valuePath = valuePath.append("list", "element")
	}
	valueType := t.Elem()
	writeValues := writeRowsFuncOf(valueType, schema, valuePath, tagReplacements)

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			writeKeys(columns, levels, rows)
			writeValues(columns, levels, rows)
			return
		}

		levels.repetitionDepth++
		makeMap := makeMapFuncOf(t)

		for i := range rows.Len() {
			m := reflect.NewAt(t, rows.Index(i)).Elem()
			n := m.Len()

			if n == 0 {
				empty := sparse.Array{}
				writeKeys(columns, levels, empty)
				writeValues(columns, levels, empty)
				continue
			}

			elemLevels := levels
			elemLevels.definitionLevel++

			keys, values := makeMap(m).entries()
			writeKeys(columns, elemLevels, keys.Slice(0, 1))
			writeValues(columns, elemLevels, values.Slice(0, 1))
			if n > 1 {
				elemLevels.repetitionLevel = elemLevels.repetitionDepth
				writeKeys(columns, elemLevels, keys.Slice(1, n))
				writeValues(columns, elemLevels, values.Slice(1, n))
			}
		}

	}
}

// isJSONStringOrBytes reports whether values of type t written to node take the
// writeRowsFuncOfJSON fast path, which handles optional definition levels itself.
func isJSONStringOrBytes(t reflect.Type, node Node) bool {
	return node != nil && node.Leaf() && logicalTypeIs[*format.JsonType](node.Type().LogicalType()) && isStringOrBytes(t)
}

// listElementIsJSON reports whether node is a LIST whose element is a JSON leaf.
// A non-standard LIST shape returns false so callers keep their previous path.
func listElementIsJSON(node Node) bool {
	if node == nil || node.Leaf() || !isList(node) {
		return false
	}
	fields := node.Fields()
	if len(fields) != 1 || fields[0].Leaf() || !fields[0].Repeated() {
		return false
	}
	elems := fields[0].Fields()
	if len(elems) != 1 || !elems[0].Leaf() {
		return false
	}
	return logicalTypeIs[*format.JsonType](elems[0].Type().LogicalType())
}

func isStringOrBytes(t reflect.Type) bool {
	return t.Kind() == reflect.String || (t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8)
}

func writeRowsFuncOfJSON(t reflect.Type, schema *Schema, path columnPath) writeRowsFunc {
	// Optional *string / *[]byte columns are null only when the pointer is nil.
	// The string fast path below treats a zero string as null and would both
	// drop a non-nil empty string and apply the definition level twice. A
	// required *string stays on the encode path: its column has no definition
	// level, and the JSON text (including "null") is what the reader unmarshals.
	if t.Kind() == reflect.Pointer && isStringOrBytes(t.Elem()) {
		if node := findByPath(schema, path); node != nil && node.Optional() {
			elem := t.Elem()
			return writeRowsFuncOfPointerValue(elem, schema, path, writeRowsFuncOfRequired(elem, schema, path))
		}
	}

	// If this is a string or a byte array, write directly.
	if isStringOrBytes(t) {
		column, _ := schema.Lookup(path...)
		isOptional := column.Node.Optional()

		// This fast-path avoids the optional checks, so check here and wrap the writer
		// if required.
		writer := writeRowsFuncOfRequired(t, schema, path)
		if isOptional {
			writer = writeRowsFuncOfOptional(t, schema, path, writer)
		}
		return writer
	}

	columnIndex := findColumnIndex(schema, schema, path)
	if columnIndex == math.MaxUint16 {
		// Empty group - return no-op function
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			// No-op: empty group has no columns to write
		}
	}

	// Optional pointers to a composite JSON value are null only when the
	// pointer is nil. writeRowsFuncOf selects this function before the pointer
	// writer, and writeRowsFuncOfStruct does not wrap pointer fields because
	// that writer is what normally records the definition level. Without the
	// level here, optionalColumnBuffer treats the encoded bytes as null.
	// A required pointer stays on the loop below: the column has no definition
	// level of its own, and a nil pointer is the JSON text "null".
	// *string and *[]byte already returned above.
	if t.Kind() == reflect.Pointer && !isStringOrBytes(t.Elem()) {
		if node := findByPath(schema, path); node != nil && node.Optional() {
			return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
				if rows.Len() == 0 {
					columns[columnIndex].writeNull(levels)
					return
				}

				b := memory.SliceBuffer[byte]{}
				w := memory.SliceWriter{Buffer: &b}
				defer b.Reset()

				for i := range rows.Len() {
					if *(*unsafe.Pointer)(rows.Index(i)) == nil {
						columns[columnIndex].writeNull(levels)
						continue
					}
					valueLevels := levels
					valueLevels.definitionLevel++

					v := reflect.NewAt(t, rows.Index(i))
					b.Resize(0)

					enc := json.NewEncoder(w)
					enc.SetEscapeHTML(false)

					if err := enc.Encode(v.Interface()); err != nil {
						panic(err)
					}

					data := b.Slice()
					columns[columnIndex].writeByteArray(valueLevels, data[:len(data)-1])
				}
			}
		}
	}

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		if rows.Len() == 0 {
			columns[columnIndex].writeNull(levels)
			return
		}

		b := memory.SliceBuffer[byte]{}
		w := memory.SliceWriter{Buffer: &b}
		defer b.Reset()

		for i := range rows.Len() {
			v := reflect.NewAt(t, rows.Index(i))
			b.Resize(0)

			enc := json.NewEncoder(w)
			enc.SetEscapeHTML(false)

			if err := enc.Encode(v.Interface()); err != nil {
				panic(err)
			}

			data := b.Slice()
			columns[columnIndex].writeByteArray(levels, data[:len(data)-1])
		}
	}
}

func writeRowsFuncOfTime(_ reflect.Type, schema *Schema, path columnPath, tagReplacements []StructTagOption, levelsHandled bool) writeRowsFunc {
	t := reflect.TypeFor[int64]()
	writeRows := writeRowsFuncOf(t, schema, path, tagReplacements)

	col, _ := schema.Lookup(path...)
	unit := Nanosecond.TimeUnit()
	lt := col.Node.Type().LogicalType()
	_, isDate := logicalTypeOf[*format.DateType](lt)
	if ts, ok := logicalTypeOf[*format.TimestampType](lt); ok {
		unit = ts.Unit
	}

	// Check if the column is optional
	isOptional := col.Node.Optional()

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		n := rows.Len()
		if n == 0 {
			writeRows(columns, levels, rows)
			return
		}

		// levelsHandled is set when a pointer writer already counted this
		// optional column. A parent struct, list, or map also has a definition
		// level, and that level belongs to the parent, not to this time value.
		alreadyHandled := levelsHandled

		buf := wideIntBufPool.Get(
			func() *wideIntBuf { return new(wideIntBuf) },
			func(b *wideIntBuf) { b.values = b.values[:0] },
		)
		buf.values = slices.Grow(buf.values, n)[:n]
		defer wideIntBufPool.Put(buf)

		times := rows.TimeArray()
		switch {
		case isDate:
			// DATE is a day count. Nanoseconds since the epoch do not fit in
			// int32, and do not fit in int64 nanoseconds for distant dates.
			for i := range n {
				buf.values[i] = int64(daysSinceUnixEpoch(times.Index(i)))
			}
		default:
			switch unit.Value.(type) {
			case *format.MilliSeconds:
				for i := range n {
					buf.values[i] = times.Index(i).UnixMilli()
				}
			case *format.MicroSeconds:
				for i := range n {
					buf.values[i] = times.Index(i).UnixMicro()
				}
			default:
				for i := range n {
					buf.values[i] = times.Index(i).UnixNano()
				}
			}
		}

		if !isOptional || alreadyHandled {
			writeRows(columns, levels, sparse.MakeInt64Array(buf.values).UnsafeArray())
			return
		}

		i := 0
		empty := sparse.Array{}
		for i < n {
			j := i
			isNull := times.Index(i).IsZero()
			for j < n && times.Index(j).IsZero() == isNull {
				j++
			}

			if isNull {
				for k := i; k < j; k++ {
					writeRows(columns, levels, empty)
				}
			} else {
				elemLevels := levels
				elemLevels.definitionLevel++
				writeRows(columns, elemLevels, sparse.MakeInt64Array(buf.values[i:j]).UnsafeArray())
			}
			i = j
		}
	}
}

// countLeafColumns returns the number of leaf columns in a node
func countLeafColumns(node Node) int16 {
	if node.Leaf() {
		return 1
	}
	count := int16(0)
	for _, field := range node.Fields() {
		count += countLeafColumns(field)
	}
	return count
}

func writeRowsFuncFor[T any](schema *Schema, path columnPath) writeRowsFunc {
	node := findByPath(schema, path)
	if node == nil {
		panic("parquet: column not found: " + path.String())
	}

	columnIndex := findColumnIndex(schema, node, path)
	if columnIndex == math.MaxUint16 {
		// Empty group - return no-op function
		return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
			// No-op: empty group has no columns to write
		}
	}

	_, writeValue := writeValueFuncOf(columnIndex, node)

	return func(columns []ColumnBuffer, levels columnLevels, rows sparse.Array) {
		for i := range rows.Len() {
			p := rows.Index(i)
			v := reflect.ValueOf((*T)(p)).Elem()
			writeValue(columns, levels, v)
		}
	}
}
