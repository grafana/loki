package parquet

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
)

const (
	defaultRowBufferSize = 42
)

// Row represents a parquet row as a slice of values.
//
// Each value should embed a column index, repetition level, and definition
// level allowing the program to determine how to reconstruct the original
// object from the row.
type Row []Value

// MakeRow constructs a Row from a list of column values.
//
// The function panics if the column indexes of values in each column do not
// match their position in the argument list.
func MakeRow(columns ...[]Value) Row { return AppendRow(nil, columns...) }

// AppendRow appends to row the given list of column values.
//
// AppendRow can be used to construct a Row value from columns, while retaining
// the underlying memory buffer to avoid reallocation; for example:
//
// The function panics if the column indexes of values in each column do not
// match their position in the argument list.
func AppendRow(row Row, columns ...[]Value) Row {
	numValues := 0

	for expectedColumnIndex, column := range columns {
		numValues += len(column)

		for _, value := range column {
			if value.columnIndex != ^uint16(expectedColumnIndex) {
				panic(fmt.Sprintf("value of column %d has column index %d", expectedColumnIndex, value.Column()))
			}
		}
	}

	if capacity := cap(row) - len(row); capacity < numValues {
		row = append(make(Row, 0, len(row)+numValues), row...)
	}

	return appendRow(row, columns)
}

func appendRow(row Row, columns [][]Value) Row {
	for _, column := range columns {
		row = append(row, column...)
	}
	return row
}

// Clone creates a copy of the row which shares no pointers.
//
// This method is useful to capture rows after a call to RowReader.ReadRows when
// values need to be retained before the next call to ReadRows or after the lifespan
// of the reader.
func (row Row) Clone() Row {
	clone := make(Row, len(row))
	for i := range row {
		clone[i] = row[i].Clone()
	}
	return clone
}

// Equal returns true if row and other contain the same sequence of values.
func (row Row) Equal(other Row) bool {
	if len(row) != len(other) {
		return false
	}
	for i := range row {
		if !Equal(row[i], other[i]) {
			return false
		}
		if row[i].repetitionLevel != other[i].repetitionLevel {
			return false
		}
		if row[i].definitionLevel != other[i].definitionLevel {
			return false
		}
		if row[i].columnIndex != other[i].columnIndex {
			return false
		}
	}
	return true
}

// Range calls f for each column of row.
func (row Row) Range(f func(columnIndex int, columnValues []Value) bool) {
	columnIndex := 0

	for i := 0; i < len(row); {
		j := i + 1

		for j < len(row) && row[j].columnIndex == ^uint16(columnIndex) {
			j++
		}

		if !f(columnIndex, row[i:j:j]) {
			break
		}

		columnIndex++
		i = j
	}
}

// RowSeeker is an interface implemented by readers of parquet rows which can be
// positioned at a specific row index.
type RowSeeker interface {
	// Positions the stream on the given row index.
	//
	// Some implementations of the interface may only allow seeking forward.
	//
	// The method returns io.ErrClosedPipe if the stream had already been closed.
	SeekToRow(int64) error
}

// RowReader reads a sequence of parquet rows.
type RowReader interface {
	// ReadRows reads rows from the reader, returning the number of rows read
	// into the buffer, and any error that occurred.
	//
	// When all rows have been read, the reader returns io.EOF to indicate the
	// end of the sequence. It is valid for the reader to return both a non-zero
	// number of rows and a non-nil error (including io.EOF).
	//
	// The buffer of rows passed as argument will be used to store values of
	// each row read from the reader. If the rows are not nil, the backing array
	// of the slices will be used as an optimization to avoid re-allocating new
	// arrays.
	//
	// The application is expected to handle the case where ReadRows returns
	// less rows than requested and no error, by looking at the first returned
	// value from ReadRows, which is the number of rows that were read.
	ReadRows([]Row) (int, error)
}

// RowReaderFrom reads parquet rows from reader.
type RowReaderFrom interface {
	ReadRowsFrom(RowReader) (int64, error)
}

// RowReaderWithSchema is an extension of the RowReader interface which
// advertises the schema of rows returned by ReadRow calls.
type RowReaderWithSchema interface {
	RowReader
	Schema() *Schema
}

// RowReadSeeker is an interface implemented by row readers which support
// seeking to arbitrary row positions.
type RowReadSeeker interface {
	RowReader
	RowSeeker
}

// RowReadCloser is an interface implemented by row readers which require
// closing when done.
type RowReadCloser interface {
	RowReader
	io.Closer
}

// RowReadSeekCloser is an interface implemented by row readers which support
// seeking to arbitrary row positions and required closing the reader when done.
type RowReadSeekCloser interface {
	RowReader
	RowSeeker
	io.Closer
}

// RowWriter writes parquet rows to an underlying medium.
type RowWriter interface {
	// Writes rows to the writer, returning the number of rows written and any
	// error that occurred.
	//
	// Because columnar operations operate on independent columns of values,
	// writes of rows may not be atomic operations, and could result in some
	// rows being partially written. The method returns the number of rows that
	// were successfully written, but if an error occurs, values of the row(s)
	// that failed to be written may have been partially committed to their
	// columns. For that reason, applications should consider a write error as
	// fatal and assume that they need to discard the state, they cannot retry
	// the write nor recover the underlying file.
	WriteRows([]Row) (int, error)
}

// RowWriterTo writes parquet rows to a writer.
type RowWriterTo interface {
	WriteRowsTo(RowWriter) (int64, error)
}

// RowWriterWithSchema is an extension of the RowWriter interface which
// advertises the schema of rows expected to be passed to WriteRow calls.
type RowWriterWithSchema interface {
	RowWriter
	Schema() *Schema
}

// RowReaderFunc is a function type implementing the RowReader interface.
type RowReaderFunc func([]Row) (int, error)

func (f RowReaderFunc) ReadRows(rows []Row) (int, error) { return f(rows) }

// RowWriterFunc is a function type implementing the RowWriter interface.
type RowWriterFunc func([]Row) (int, error)

func (f RowWriterFunc) WriteRows(rows []Row) (int, error) { return f(rows) }

// MultiRowWriter constructs a RowWriter which dispatches writes to all the
// writers passed as arguments.
//
// When writing rows, if any of the writers returns an error, the operation is
// aborted and the error returned. If one of the writers did not error, but did
// not write all the rows, the operation is aborted and io.ErrShortWrite is
// returned.
//
// Rows are written sequentially to each writer in the order they are given to
// this function.
func MultiRowWriter(writers ...RowWriter) RowWriter {
	m := &multiRowWriter{writers: make([]RowWriter, len(writers))}
	copy(m.writers, writers)
	return m
}

type multiRowWriter struct{ writers []RowWriter }

func (m *multiRowWriter) WriteRows(rows []Row) (int, error) {
	for _, w := range m.writers {
		n, err := w.WriteRows(rows)
		if err != nil {
			return n, err
		}
		if n != len(rows) {
			return n, io.ErrShortWrite
		}
	}
	return len(rows), nil
}

type forwardRowSeeker struct {
	rows  RowReader
	seek  int64
	index int64
}

func (r *forwardRowSeeker) ReadRows(rows []Row) (int, error) {
	for {
		n, err := r.rows.ReadRows(rows)
		if n <= 0 {
			return n, err
		}

		// n rows were taken from the source. Count them before applying a
		// pending seek so index stays on the next row, including when some
		// of the batch is skipped and when err != nil.
		skip := int64(0)
		if r.index < r.seek {
			skip = r.seek - r.index
		}
		r.index += int64(n)

		if skip == 0 {
			return n, err
		}
		if skip >= int64(n) {
			// The whole batch is before the seek target. Surface an error
			// with the batch already counted; otherwise keep skipping.
			if err != nil {
				return 0, err
			}
			continue
		}

		for i, j := 0, int(skip); j < n; i, j = i+1, j+1 {
			rows[i] = append(rows[i][:0], rows[j]...)
		}
		return n - int(skip), err
	}
}

func (r *forwardRowSeeker) SeekToRow(rowIndex int64) error {
	if rowIndex >= r.index {
		r.seek = rowIndex
		return nil
	}
	return fmt.Errorf(
		"SeekToRow: %T does not implement parquet.RowSeeker: cannot seek backward from row %d to %d",
		r.rows,
		r.index,
		rowIndex,
	)
}

// CopyRows copies rows from src to dst.
//
// The underlying types of src and dst are tested to determine if they expose
// information about the schema of rows that are read and expected to be
// written. If the schema information are available but do not match, the
// function will attempt to automatically convert the rows from the source
// schema to the destination.
//
// As an optimization, the src argument may implement RowWriterTo to bypass
// the default row copy logic and provide its own. The dst argument may also
// implement RowReaderFrom for the same purpose.
//
// The function returns the number of rows written, or any error encountered
// other than io.EOF.
func CopyRows(dst RowWriter, src RowReader) (int64, error) {
	return copyRows(dst, src, nil)
}

func copyRows(dst RowWriter, src RowReader, buf []Row) (written int64, err error) {
	targetSchema := targetSchemaOf(dst)
	sourceSchema := sourceSchemaOf(src)

	if targetSchema != nil && sourceSchema != nil {
		if !EqualNodes(targetSchema, sourceSchema) {
			conv, err := Convert(targetSchema, sourceSchema)
			if err != nil {
				return 0, err
			}
			// The conversion effectively disables a potential optimization
			// if the source reader implemented RowWriterTo. It is a trade off
			// we are making to optimize for safety rather than performance.
			//
			// Entering this code path should not be the common case tho, it is
			// most often used when parquet schemas are evolving, but we expect
			// that the majority of files of an application to be sharing a
			// common schema.
			src = ConvertRowReader(src, conv)
		}
	}

	if wt, ok := src.(RowWriterTo); ok {
		return wt.WriteRowsTo(dst)
	}

	if rf, ok := dst.(RowReaderFrom); ok {
		return rf.ReadRowsFrom(src)
	}

	if len(buf) == 0 {
		buf = make([]Row, defaultRowBufferSize)
	}

	defer clearRows(buf)

	for {
		rn, err := src.ReadRows(buf)

		if rn > 0 {
			wn, err := dst.WriteRows(buf[:rn])
			if err != nil {
				return written, err
			}

			written += int64(wn)
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return written, err
		}

		if rn == 0 {
			return written, io.ErrNoProgress
		}
	}
}

func makeRows(n int) []Row {
	buf := make([]Value, n)
	row := make([]Row, n)
	for i := range row {
		row[i] = buf[i : i : i+1]
	}
	return row
}

func clearRows(rows []Row) {
	for i, values := range rows {
		clearValues(values)
		rows[i] = values[:0]
	}
}

func sourceSchemaOf(r RowReader) *Schema {
	if rrs, ok := r.(RowReaderWithSchema); ok {
		return rrs.Schema()
	}
	return nil
}

func targetSchemaOf(w RowWriter) *Schema {
	if rws, ok := w.(RowWriterWithSchema); ok {
		return rws.Schema()
	}
	return nil
}

// =============================================================================
// Functions returning closures are marked with "go:noinline" below to prevent
// losing naming information of the closure in stack traces.
//
// Because some of the functions are very short (simply return a closure), the
// compiler inlines when at their call site, which result in the closure being
// named something like parquet.deconstructFuncOf.func2 instead of the original
// parquet.deconstructFuncOfLeaf.func1; the latter being much more meaningful
// when reading CPU or memory profiles.
// =============================================================================

// deconstructFunc accepts a row, the current levels, the value to deserialize
// the current column onto, and returns the row minus the deserialied value(s)
// It recurses until it hits a leaf node, then deserializes that value
// individually as the base case.
type deconstructFunc func([][]Value, columnLevels, reflect.Value)

func deconstructFuncOf(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	switch {
	case node.Optional():
		return deconstructFuncOfOptional(columnIndex, node)
	case node.Repeated():
		return deconstructFuncOfRepeated(columnIndex, Required(node))
	case isList(node):
		return deconstructFuncOfList(columnIndex, node)
	case isMap(node):
		return deconstructFuncOfMap(columnIndex, node)
	case isVariant(node):
		return deconstructFuncOfVariant(columnIndex, node)
	default:
		return deconstructFuncOfRequired(columnIndex, node)
	}
}

//go:noinline
func deconstructFuncOfOptional(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	columnIndex, deconstruct := deconstructFuncOf(columnIndex, Required(node))
	return columnIndex, func(columns [][]Value, levels columnLevels, value reflect.Value) {
		if value.IsValid() {
			if isNullValue(value) {
				value = reflect.Value{}
			} else {
				if value.Kind() == reflect.Pointer {
					value = value.Elem()
				}
				levels.definitionLevel++
			}
		}
		deconstruct(columns, levels, value)
	}
}

//go:noinline
func deconstructFuncOfRepeated(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	columnIndex, deconstruct := deconstructFuncOf(columnIndex, node)
	return columnIndex, func(columns [][]Value, levels columnLevels, value reflect.Value) {
		// An interface field can hold the slice or a pointer to it. A nil
		// pointer has no elements. Len on the pointer itself panics.
		for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
			if value.IsNil() {
				value = reflect.Value{}
				break
			}
			value = value.Elem()
		}

		if !value.IsValid() || value.Len() == 0 {
			deconstruct(columns, levels, reflect.Value{})
			return
		}

		levels.repetitionDepth++
		levels.definitionLevel++

		for i, n := 0, value.Len(); i < n; i++ {
			deconstruct(columns, levels, value.Index(i))
			levels.repetitionLevel = levels.repetitionDepth
		}
	}
}

func deconstructFuncOfRequired(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	switch {
	case node.Leaf():
		return deconstructFuncOfLeaf(columnIndex, node)
	default:
		return deconstructFuncOfGroup(columnIndex, node)
	}
}

func deconstructFuncOfList(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	elem := listElementOf(node)
	// An optional element is passed as is, since Repeated would hide it and
	// its definition level would not be counted.
	var next uint16
	var deconstruct deconstructFunc
	if elem.Optional() {
		next, deconstruct = deconstructFuncOfRepeated(columnIndex, elem)
	} else {
		next, deconstruct = deconstructFuncOf(columnIndex, Repeated(elem))
	}
	_, deconstructGroup := deconstructFuncOfGroup(columnIndex, node)
	return next, func(columns [][]Value, levels columnLevels, value reflect.Value) {
		// A LIST node's Go type is a struct with one repeated field, and each
		// element is itself a struct. Map entries that keep the original LIST
		// node still receive that struct from schema-shaped values. Deconstruct
		// it as the LIST group. A slice keeps the list deconstructor.
		if listValueIsStruct(value) {
			deconstructGroup(columns, levels, value)
			return
		}
		deconstruct(columns, levels, value)
	}
}

// listValueIsStruct reports whether value is the schema Go type of a LIST:
// a struct with one slice field, or a pointer or interface holding one.
// Other structs, including *jsonlite.Value, are left to the slice writer.
func listValueIsStruct(value reflect.Value) bool {
	for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
		if value.IsNil() {
			return false
		}
		value = value.Elem()
	}
	return listSchemaStruct(value)
}

// listSchemaStruct reports whether value is a LIST schema struct: one field
// whose type is a slice.
func listSchemaStruct(value reflect.Value) bool {
	return value.IsValid() && value.Kind() == reflect.Struct && value.NumField() == 1 && value.Field(0).Kind() == reflect.Slice
}

// makeKeyValueType returns a key-value struct type for use with actual map
// key/value types. If the schema's synthetic value type is already convertible
// to actualVal, keyValueElem is returned unchanged, except when the key is a
// time.Time that does not convert to the leaf's Go type.
//
// A DATE leaf's Go type is int32 and a TIMESTAMP leaf's is int64. A string
// value still matches, so the key would stay that integer and reflect.Set of
// the time.Time would panic. The time.Time is kept so the logical type can
// convert it. Other keys stay on the schema type: an int32 key read as a
// string is decimal text, not a time.
//
// A value type that cannot convert to the schema value, such as an optional
// column read into a non-pointer, keeps the destination key when that key is
// JSON, a struct, or a pointer. Those assignments decode into the destination.
// A plain string, bool, integer, or float destination keeps the schema key
// instead, unless the column is JSON. The key is converted after it is read,
// which returns an error when the Go type cannot hold it and avoids
// reflect.Set panicking inside AssignValue.
func makeKeyValueType(keyValueElem reflect.Type, actualKey, actualVal reflect.Type, plainSchemaKey bool) reflect.Type {
	schemaKey := keyValueElem.Field(0).Type
	schemaVal := keyValueElem.Field(1).Type
	if actualVal == schemaVal || actualVal.ConvertibleTo(schemaVal) {
		if !temporalMapKeyDestination(actualKey, schemaKey) {
			return keyValueElem
		}
		return reflect.StructOf([]reflect.StructField{
			{Name: keyValueElem.Field(0).Name, Type: actualKey, Tag: keyValueElem.Field(0).Tag},
			{Name: keyValueElem.Field(1).Name, Type: schemaVal, Tag: keyValueElem.Field(1).Tag},
		})
	}
	keyType := actualKey
	if plainSchemaKey && plainMapKeyKind(actualKey) {
		keyType = schemaKey
	}
	return reflect.StructOf([]reflect.StructField{
		{Name: keyValueElem.Field(0).Name, Type: keyType, Tag: keyValueElem.Field(0).Tag},
		{Name: keyValueElem.Field(1).Name, Type: actualVal, Tag: keyValueElem.Field(1).Tag},
	})
}

// plainMapKeyKind reports whether a destination map key is a plain comparable
// type. AssignValue of a different physical key into one of these panics.
// Structs, pointers, and arrays are filled by AssignValue or by group
// reconstruction, so they stay on the destination type.
func plainMapKeyKind(key reflect.Type) bool {
	switch key.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

// temporalMapKeyDestination reports whether a value type that already matches
// the schema must still use the destination key. time.Time is that case: the
// logical type converts the stored integer only when the field is a time.Time.
func temporalMapKeyDestination(actualKey, schemaKey reflect.Type) bool {
	return actualKey == reflect.TypeFor[time.Time]() && !actualKey.ConvertibleTo(schemaKey)
}

// temporalMapLeaf reports whether node is a DATE or TIMESTAMP leaf.
// Optional leaves count. Repeated groups do not: a slice of timestamps is
// not one value, and its entry shape is handled with the Go type.
//
// Those leaves' Go types are int32 and int64, so schemaOf on the key/value
// group drops the annotation.
func temporalMapLeaf(node Node) bool {
	if node == nil || !node.Leaf() || node.Repeated() {
		return false
	}
	lt := node.Type().LogicalType()
	return logicalTypeIs[*format.DateType](lt) || logicalTypeIs[*format.TimestampType](lt)
}

// mapEntryHasCollection reports whether the key or value contains a LIST or
// MAP. Those entries already read from the original nodes.
func mapEntryHasCollection(keyValue Node) bool {
	has := false
	for _, name := range []string{"key", "value"} {
		child := fieldByName(keyValue, name)
		if child == nil {
			continue
		}
		forEachNodeOf(name, child, func(_ string, n Node) {
			if isList(n) || isMap(n) {
				has = true
			}
		})
	}
	return has
}

// mapEntryKeepsSchema reports whether one flat map entry must use the schema
// node. schemaOf stores a time.Time as Unix nanoseconds and panics on read,
// setting the physical integer into the time.Time. A JSON leaf's Go type is
// []byte, so the same rebuild drops the annotation and then tries to assign
// that byte array to the map's value type. A NULL leaf's Go type is any, and
// schemaOf turns an interface field into an empty group.
func mapEntryKeepsSchema(keyValue Node) bool {
	if mapEntryHasCollection(keyValue) {
		return false
	}
	key := fieldByName(keyValue, "key")
	value := fieldByName(keyValue, "value")
	if nodeHasNull(key) || nodeHasNull(value) {
		return true
	}
	return temporalMapLeaf(key) || temporalMapLeaf(value) || jsonLeaf(key) || jsonLeaf(value)
}

// nodeHasNull reports whether node is or contains a NULL leaf.
// schemaOf turns a NULL leaf's Go type, any, into an empty group, so a map
// entry that contains one has to keep the original schema node.
// Repeated NULL leaves count: schemaOf turns []any into an empty group too.
func nodeHasNull(node Node) bool {
	if node == nil {
		return false
	}
	has := false
	forEachNodeOf("", node, func(_ string, n Node) {
		if nullTypeLeaf(n) {
			has = true
		}
	})
	return has
}

// nullTypeLeaf reports whether node is a NULL leaf, including a repeated one.
func nullTypeLeaf(node Node) bool {
	if node == nil || !node.Leaf() {
		return false
	}
	return logicalTypeIs[*format.NullType](node.Type().LogicalType())
}

// nodeHasCollection reports whether node is or contains a LIST or MAP.
func nodeHasCollection(node Node) bool {
	if node == nil {
		return false
	}
	has := false
	forEachNodeOf("", node, func(_ string, n Node) {
		if isList(n) || isMap(n) {
			has = true
		}
	})
	return has
}

// nullLeaf reports whether node is a NULL leaf. Optional leaves count.
// Repeated groups do not.
func nullLeaf(node Node) bool {
	if node == nil || !node.Leaf() || node.Repeated() {
		return false
	}
	return logicalTypeIs[*format.NullType](node.Type().LogicalType())
}

// jsonLeaf reports whether node is a JSON leaf. Optional leaves count.
// Repeated groups do not.
func jsonLeaf(node Node) bool {
	if node == nil || !node.Leaf() || node.Repeated() {
		return false
	}
	return logicalTypeIs[*format.JsonType](node.Type().LogicalType())
}

// mapEntryNode is the node used to read and write one map entry.
func mapEntryNode(keyValue Node) Node {
	if mapEntryKeepsSchema(keyValue) || nodeHasNull(fieldByName(keyValue, "key")) || nodeHasNull(fieldByName(keyValue, "value")) {
		// A collection entry is rebuilt with schemaOf on the read path only
		// when the key and value have no NULL leaf. schemaOf turns a NULL
		// leaf's Go type, any, into an empty group and drops that column.
		return Required(keyValue)
	}
	return schemaOf(keyValue.GoType().Elem())
}

//go:noinline
func deconstructFuncOfMap(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	keyValue, keyOnly, ok := mapKeyValue(node)
	if !ok {
		// Reconstruct loads the deconstructor and the reconstructor together.
		// Building this function must not panic; calling it still does, which
		// is the write path for a MAP group with an invalid shape.
		return columnIndex + numLeafColumnsOf(node), func([][]Value, columnLevels, reflect.Value) {
			panic(invalidMapShape)
		}
	}
	if keyOnly {
		return deconstructFuncOfRepeated(columnIndex, fieldByName(keyValue, "key"))
	}
	keyValueElem := keyValue.GoType().Elem()
	// DATE and TIMESTAMP leaves report Go types int32 and int64, and a JSON
	// leaf reports []byte. schemaOf on that synthetic struct drops the
	// annotation: a time.Time is stored as Unix nanoseconds, or a JSON struct
	// is assigned as a plain byte array. Keep the schema node so the logical
	// type is still visible.
	nextColumnIndex, deconstruct := deconstructFuncOf(columnIndex, mapEntryNode(keyValue))
	return nextColumnIndex, func(columns [][]Value, levels columnLevels, mapValue reflect.Value) {
		// A map stored in an interface (a map[string]any field, or a value
		// passed through map[string]any) has no Len until it is unwrapped.
		for mapValue.Kind() == reflect.Interface || mapValue.Kind() == reflect.Pointer {
			if !mapValue.IsValid() || mapValue.IsNil() {
				mapValue = reflect.Value{}
				break
			}
			mapValue = mapValue.Elem()
		}
		if !mapValue.IsValid() || mapValue.Kind() != reflect.Map || mapValue.Len() == 0 {
			deconstruct(columns, levels, reflect.Value{})
			return
		}

		levels.repetitionDepth++
		levels.definitionLevel++

		kvType := makeKeyValueType(keyValueElem, mapValue.Type().Key(), mapValue.Type().Elem(), false)
		// Values made from arrays point into the struct they are read from, so
		// entries cannot share one.
		entries := reflect.MakeSlice(reflect.SliceOf(kvType), mapValue.Len(), mapValue.Len())

		for i, key := range mapValue.MapKeys() {
			elem := entries.Index(i)
			k := elem.Field(0)
			v := elem.Field(1)
			// The stand-in struct may use the map's own key and value types
			// when they differ from the schema types. Convert into that field,
			// then let the column deconstruct read the Go value back out.
			k.Set(mapValueForDeconstruct(mapKeyForDeconstruct(key), k.Type()))
			v.Set(mapValueForDeconstruct(mapValue.MapIndex(key), v.Type()))
			deconstruct(columns, levels, elem)
			levels.repetitionLevel = levels.repetitionDepth
		}
	}
}

func mapKeyForDeconstruct(key reflect.Value) reflect.Value {
	if key.Kind() == reflect.Interface && key.IsValid() && !key.IsNil() {
		return key.Elem()
	}
	return key
}

// mapValueForDeconstruct unwraps interface and pointer values so a
// map[string]any can fill a concrete map value column. A nil stays the zero
// of the column type: nil *int32 for an optional value, int32(0) for a
// required one.
func mapValueForDeconstruct(mv reflect.Value, valueType reflect.Type) reflect.Value {
	if mv.Kind() == reflect.Interface {
		if !mv.IsValid() || mv.IsNil() {
			return reflect.Zero(valueType)
		}
		mv = mv.Elem()
	}
	if mv.Kind() == reflect.Pointer {
		if !mv.IsValid() || mv.IsNil() {
			return reflect.Zero(valueType)
		}
		if !mv.Type().AssignableTo(valueType) && !mv.Type().ConvertibleTo(valueType) {
			mv = mv.Elem()
		}
	}
	if !mv.IsValid() {
		return reflect.Zero(valueType)
	}
	if mv.Type().AssignableTo(valueType) {
		return mv
	}
	return mv.Convert(valueType)
}

//go:noinline
func deconstructFuncOfGroup(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	fields := node.Fields()
	funcs := make([]deconstructFunc, len(fields))
	for i, field := range fields {
		columnIndex, funcs[i] = deconstructFuncOf(columnIndex, field)
	}
	var wrap *singleFieldGroup
	if len(fields) == 1 {
		wrap = &singleFieldGroup{field: fields[0]}
	}
	return columnIndex, func(columns [][]Value, levels columnLevels, value reflect.Value) {
		if !value.IsValid() {
			for _, f := range funcs {
				f(columns, levels, value)
			}
			return
		}
		switch value.Kind() {
		case reflect.Struct, reflect.Map:
			for i, f := range funcs {
				f(columns, levels, fields[i].Value(value))
			}
			return
		case reflect.Pointer, reflect.Interface:
			// A nil pointer element of a repeated group has no definition
			// level of its own. Write it as the zero struct.
			value = unwrapGroupValue(value)
			if value.Kind() == reflect.Struct || value.Kind() == reflect.Map {
				for i, f := range funcs {
					f(columns, levels, fields[i].Value(value))
				}
				return
			}
			if !value.IsValid() {
				for _, f := range funcs {
					f(columns, levels, value)
				}
				return
			}
		}
		// List(Repeated(T)) is a list whose element group has one repeated
		// field. A Go slice is not that struct; place the slice (or one
		// scalar element) into the field instead of failing in MapIndex.
		if wrapped := wrap.wrap(value); wrapped.IsValid() {
			for i, f := range funcs {
				f(columns, levels, fields[i].Value(wrapped))
			}
			return
		}
		for i, f := range funcs {
			f(columns, levels, fields[i].Value(value))
		}
	}
}

// unwrapGroupValue exposes the struct or map a group is stored in. A nil
// pointer becomes the zero value: a repeated group has no definition level of
// its own for a nil element, so the element is written as zeros.
func unwrapGroupValue(value reflect.Value) reflect.Value {
	for value.IsValid() {
		switch value.Kind() {
		case reflect.Pointer:
			if value.IsNil() {
				return reflect.Zero(value.Type().Elem())
			}
			value = value.Elem()
		case reflect.Interface:
			if value.IsNil() {
				return reflect.Value{}
			}
			value = value.Elem()
		default:
			return value
		}
	}
	return value
}

// singleFieldGroup builds a one-field struct around a value that belongs in
// that field. The struct type is created on first use so schemas that only
// deconstruct structs never pay for it. A nil *singleFieldGroup wraps nothing.
type singleFieldGroup struct {
	field      Field
	once       sync.Once
	fieldType  reflect.Type
	structType reflect.Type
}

func (g *singleFieldGroup) wrap(value reflect.Value) reflect.Value {
	if g == nil || !value.IsValid() {
		return reflect.Value{}
	}
	g.once.Do(func() {
		g.fieldType = g.field.GoType()
		g.structType = reflect.StructOf([]reflect.StructField{{
			Name: exportedStructFieldName(g.field.Name()),
			Type: g.fieldType,
			Tag:  reflect.StructTag("parquet:" + strconv.Quote(g.field.Name())),
		}})
	})
	fieldValue, ok := adaptSingleFieldValue(g.fieldType, value)
	if !ok {
		return reflect.Value{}
	}
	wrapped := reflect.New(g.structType).Elem()
	wrapped.Field(0).Set(fieldValue)
	return wrapped
}

// adaptSingleFieldValue returns value shaped as fieldType. A scalar is placed
// in a one-element slice when the field itself is repeated.
func adaptSingleFieldValue(fieldType reflect.Type, value reflect.Value) (reflect.Value, bool) {
	if fieldType == nil || !value.IsValid() {
		return reflect.Value{}, false
	}
	switch {
	case value.Type().AssignableTo(fieldType):
		return value, true
	case value.Type().ConvertibleTo(fieldType):
		return value.Convert(fieldType), true
	case fieldType.Kind() == reflect.Slice && value.Type().AssignableTo(fieldType.Elem()):
		s := reflect.MakeSlice(fieldType, 1, 1)
		s.Index(0).Set(value)
		return s, true
	case fieldType.Kind() == reflect.Slice && value.Type().ConvertibleTo(fieldType.Elem()):
		s := reflect.MakeSlice(fieldType, 1, 1)
		s.Index(0).Set(value.Convert(fieldType.Elem()))
		return s, true
	default:
		return reflect.Value{}, false
	}
}

// repeatedColumn reports whether node is a repeated leaf whose repetition was
// hidden by Required. A Go slice of pointers, such as []*int32, is stored as
// one repeated column. The pointer distinguishes nil from a present value in
// Go, but the parquet column has only the repetition's definition level.
func repeatedColumn(node Node) bool {
	for {
		req, ok := node.(*requiredNode)
		if !ok {
			return node.Repeated()
		}
		node = req.Node
	}
}

//go:noinline
func deconstructFuncOfLeaf(columnIndex uint16, node Node) (uint16, deconstructFunc) {
	if columnIndex > MaxColumnIndex {
		panic("row cannot be deconstructed because it has too many columns")
	}
	typ := node.Type()
	kind := typ.Kind()
	lt := typ.LogicalType()
	valueColumnIndex := ^columnIndex
	// A nil pointer in a repeated fixed-length column has nowhere to record a
	// separate null, except by stepping the definition level back down. That
	// keeps a nil []*uuid.UUID element distinct from a pointer to the zero
	// UUID. Other repeated leaves have no such distinction: a nil element is
	// written as the zero value, same as GenericWriter.
	repeatedFixed := repeatedColumn(node) && kind == FixedLenByteArray
	return columnIndex + 1, func(columns [][]Value, levels columnLevels, value reflect.Value) {
		v := Value{}

		if value.IsValid() {
			for value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer {
				if value.Kind() == reflect.Interface {
					if value.IsNil() {
						value = reflect.Value{}
						break
					}
					value = value.Elem()
					continue
				}
				if !value.IsNil() {
					value = value.Elem()
					continue
				}
				if repeatedFixed && levels.definitionLevel > 0 {
					levels.definitionLevel--
					value = reflect.Value{}
					break
				}
				value = reflect.Zero(value.Type().Elem())
				break
			}
		}
		if value.IsValid() {
			v = makeValue(kind, lt, value)
		}

		v.repetitionLevel = levels.repetitionLevel
		v.definitionLevel = levels.definitionLevel
		v.columnIndex = valueColumnIndex

		columns[columnIndex] = append(columns[columnIndex], v)
	}
}

// "reconstructX" turns a Go value into a Go representation of a Parquet series
// of values

type reconstructFunc func(reflect.Value, columnLevels, [][]Value) error

// name stays with the physical node when repetition wrappers hide Field.Name.
func reconstructFuncOf(columnIndex uint16, node Node, name string) (uint16, reconstructFunc) {
	switch {
	case node.Optional():
		return reconstructFuncOfOptional(columnIndex, node, name)
	case node.Repeated():
		return reconstructFuncOfRepeated(columnIndex, Required(node), name)
	case isList(node):
		return reconstructFuncOfList(columnIndex, node, name)
	case isMap(node):
		return reconstructFuncOfMap(columnIndex, node)
	case isVariant(node):
		return reconstructFuncOfVariant(columnIndex, node)
	default:
		return reconstructFuncOfRequired(columnIndex, node)
	}
}

//go:noinline
func reconstructFuncOfOptional(columnIndex uint16, node Node, name string) (uint16, reconstructFunc) {
	nextColumnIndex, reconstruct := reconstructFuncOf(columnIndex, Required(node), name)

	return nextColumnIndex, func(value reflect.Value, levels columnLevels, columns [][]Value) error {
		levels.definitionLevel++

		// For empty groups (no columns), we can't check definition levels.
		// Treat them as always present (non-null).
		if len(columns) > 0 && len(columns[0]) > 0 {
			if columns[0][0].definitionLevel < levels.definitionLevel {
				value.SetZero()
				return nil
			}
		}

		if value.Kind() == reflect.Pointer {
			// Always allocate a fresh pointer. Reusing the caller's
			// previous-call allocation would let downstream AssignValue
			// mutate bytes behind any pointer the caller has retained from
			// an earlier Read (issue #522).
			value.Set(reflect.New(value.Type().Elem()))
			value = value.Elem()
		}

		return reconstruct(value, levels, columns)
	}
}

func setMakeSlice(v reflect.Value, n int) reflect.Value {
	t := v.Type()
	if t.Kind() == reflect.Interface {
		t = reflect.TypeFor[[]any]()
	}
	s := reflect.MakeSlice(t, n, n)
	v.Set(s)
	return s
}

func setNullSlice(v reflect.Value) reflect.Value {
	t := v.Type()
	if t.Kind() == reflect.Interface {
		t = reflect.TypeFor[[]any]()
	}
	s := reflect.Zero(t)
	v.Set(s)
	return s
}

//go:noinline
func reconstructFuncOfRepeated(columnIndex uint16, node Node, name string) (uint16, reconstructFunc) {
	nextColumnIndex, reconstruct := reconstructFuncOf(columnIndex, node, name)
	return nextColumnIndex, func(value reflect.Value, levels columnLevels, columns [][]Value) error {
		levels.repetitionDepth++
		levels.definitionLevel++

		// Handle empty groups (no columns)
		if len(columns) == 0 || len(columns[0]) == 0 {
			setMakeSlice(value, 0)
			return nil
		}

		// A single value below this definition level is an empty list. More than
		// one value means the list is present and starts with a null element
		// (a nil pointer in a repeated fixed-length column). Those elements
		// belong to this row; dropping them loses every value after the null.
		if columns[0][0].definitionLevel < levels.definitionLevel && len(columns[0]) == 1 {
			setMakeSlice(value, 0)
			return nil
		}

		b := acquireValuesSliceBuffer()
		values := b.reserve(len(columns))
		column := columns[0]
		n := 0

		for i, column := range columns {
			values[i] = column[0:0:len(column)]
		}

		for i := 0; i < len(column); {
			i++
			n++

			for i < len(column) && column[i].repetitionLevel > levels.repetitionDepth {
				i++
			}
		}

		value = setMakeSlice(value, n)

		for i := range n {
			for j, column := range values {
				column = column[:cap(column)]
				if len(column) == 0 {
					continue
				}

				k := 1
				for k < len(column) && column[k].repetitionLevel > levels.repetitionDepth {
					k++
				}

				values[j] = column[:k]
			}

			if err := reconstruct(value.Index(i), levels, values); err != nil {
				b.release()
				return err
			}

			for j, column := range values {
				values[j] = column[len(column):len(column):cap(column)]
			}

			levels.repetitionLevel = levels.repetitionDepth
		}

		b.release()
		return nil
	}
}

func reconstructFuncOfRequired(columnIndex uint16, node Node) (uint16, reconstructFunc) {
	switch {
	case node.Leaf():
		return reconstructFuncOfLeaf(columnIndex, node)
	default:
		return reconstructFuncOfGroup(columnIndex, node)
	}
}

func reconstructFuncOfList(columnIndex uint16, node Node, name string) (uint16, reconstructFunc) {
	elem, elemName, ok := listLogicalElement(node, name)
	if !ok {
		panic("node with logical type LIST does not match a supported list shape")
	}
	next, reconstruct := reconstructFuncOfRepeated(columnIndex, elem, elemName)
	_, reconstructGroup := reconstructFuncOfGroup(columnIndex, node)
	return next, func(value reflect.Value, levels columnLevels, columns [][]Value) error {
		// The schema Go type of a LIST is a struct. Reconstructing that
		// struct as a repeated slice calls MakeSlice on a non-slice.
		if listDestIsStruct(value) {
			return reconstructGroup(value, levels, columns)
		}
		return reconstruct(value, levels, columns)
	}
}

// listDestIsStruct reports whether a LIST is being reconstructed into its
// schema Go type, a one-field struct, including a pointer to that struct.
func listDestIsStruct(value reflect.Value) bool {
	for value.IsValid() && value.Kind() == reflect.Pointer {
		if value.IsNil() {
			if !value.CanSet() {
				return false
			}
			value.Set(reflect.New(value.Type().Elem()))
		}
		value = value.Elem()
	}
	return listSchemaStruct(value)
}

//go:noinline
func reconstructFuncOfMap(columnIndex uint16, node Node) (uint16, reconstructFunc) {
	keyValue, keyOnly, ok := mapEntryForRead(node)
	if !ok {
		// The shape is rejected when a row is reconstructed. Building the
		// reconstructor must not panic; OpenFile and ReadRows never reach here.
		return columnIndex + numLeafColumnsOf(node), func(reflect.Value, columnLevels, [][]Value) error {
			return errInvalidMapShape
		}
	}
	if keyOnly {
		// A key-only map is a list of keys. Interfaces and slices already read
		// that list. A Go map has nowhere to put a missing value, and
		// reflect.MakeSlice panics on it.
		nextColumnIndex, reconstruct := reconstructFuncOfRepeated(columnIndex, fieldByName(keyValue, "key"), "key")
		return nextColumnIndex, func(value reflect.Value, levels columnLevels, columns [][]Value) error {
			if value.Kind() == reflect.Map {
				return fmt.Errorf("%w (%s)", errKeyOnlyMap, value.Type())
			}
			return reconstruct(value, levels, columns)
		}
	}
	keyValueElem := keyValue.GoType().Elem()
	keyInteger, keyUnsigned, keyBits := mapKeyIntegerFormat(fieldByName(keyValue, "key"))
	// GoType of a UINT_64 leaf is int64, so schemaOf below rebuilds it as
	// INT64. Remember the annotation for untyped destinations.
	valueNode := fieldByName(keyValue, "value")
	valueUint64 := unsignedInt64Value(valueNode)
	// Empty-interface assignment preserves required STRING values as strings.
	// Keep the original entry type for typed destinations and other values.
	var untypedEntryType reflect.Type
	if logicalTypeIs[*format.StringType](valueNode.Type().LogicalType()) && keyValueElem.Field(1).Type == reflect.TypeFor[[]byte]() {
		untypedEntryType = makeKeyValueType(keyValueElem, keyValueElem.Field(0).Type, reflect.TypeFor[any](), false)
	}
	// Optional NULL values have Go type *any. Reconstructing into that pointer
	// and converting to any boxes (*any)(nil) or a pointer to a nil interface.
	// An empty interface destination keeps the NULL as a nil interface.
	if nullLeaf(valueNode) {
		untypedEntryType = makeKeyValueType(keyValueElem, keyValueElem.Field(0).Type, reflect.TypeFor[any](), false)
	}
	keyNode := fieldByName(keyValue, "key")
	keyType := keyValueElem.Field(0).Type
	// A LIST or MAP reconstructs as a slice or a map, but the schema Go type
	// of that node is a struct. LIST reconstruction then calls MakeSlice on
	// the struct. That includes a group key that contains a LIST or MAP.
	// Group keys without collections still reconstruct into their struct type.
	keyFitsSchema := !nodeHasCollection(keyNode)
	// Same case as deconstruct. The synthetic int32 or int64 schema makes
	// AssignValue call reflect.Set of that integer into a time.Time.
	if keyFitsSchema && mapEntryKeepsSchema(keyValue) {
		nextColumnIndex, reconstruct := reconstructFuncOf(columnIndex, Required(keyValue), "")
		return nextColumnIndex, installMapRead(node, mapReconstructFunc(&mapReconstructor{
			entryType:        keyValueElem,
			untypedEntryType: untypedEntryType,
			reconstructEntry: reconstruct,
			keyInteger:       keyInteger,
			keyUnsigned:      keyUnsigned,
			keyBits:          keyBits,
			keyJSON:          jsonLeaf(fieldByName(keyValue, "key")),
			valueUint64:      valueUint64,
		}))
	}
	var hasCollections bool
	var invalidValueList bool
	var invalidKeyList bool
	checkValueList := func(name string, child Node) {
		hasCollections = hasCollections || isList(child) || isMap(child)
		if isList(child) {
			_, _, ok := listLogicalElement(child, name)
			invalidValueList = invalidValueList || !ok
		}
	}
	checkKeyList := func(name string, child Node) {
		hasCollections = hasCollections || isList(child) || isMap(child)
		if isList(child) {
			_, _, ok := listLogicalElement(child, name)
			invalidKeyList = invalidKeyList || !ok
		}
	}
	forEachNodeOf("key", keyNode, checkKeyList)
	forEachNodeOf("value", valueNode, checkValueList)
	if invalidValueList {
		return columnIndex + numLeafColumnsOf(node), func(reflect.Value, columnLevels, [][]Value) error {
			return fmt.Errorf("map value contains a node with logical type LIST that does not match a supported list shape")
		}
	}
	if keyFitsSchema {
		keyValueSchema := schemaOf(keyValueElem)
		if !hasCollections || EqualNodes(Required(keyValue), keyValueSchema) {
			nextColumnIndex, reconstruct := reconstructFuncOf(columnIndex, keyValueSchema, "")
			return nextColumnIndex, installMapRead(node, mapReconstructFunc(&mapReconstructor{
				entryType:        keyValueElem,
				untypedEntryType: untypedEntryType,
				reconstructEntry: reconstruct,
				keyInteger:       keyInteger,
				keyUnsigned:      keyUnsigned,
				keyBits:          keyBits,
				keyJSON:          jsonLeaf(fieldByName(keyValue, "key")),
				valueUint64:      valueUint64,
			}))
		}
	}

	var valueColumnIndex uint16
	var reconstructKey reconstructFunc
	if invalidKeyList {
		// An empty map never reconstructs a key. Main read those maps, so the
		// shape error is returned only when a key is present.
		valueColumnIndex = columnIndex + numLeafColumnsOf(keyNode)
		reconstructKey = func(reflect.Value, columnLevels, [][]Value) error {
			return errInvalidMapKeyList
		}
	} else {
		valueColumnIndex, reconstructKey = reconstructFuncOf(columnIndex, keyNode, "key")
	}
	nextColumnIndex, reconstructValue := reconstructFuncOf(valueColumnIndex, valueNode, "value")
	return nextColumnIndex, installMapRead(node, (&collectionMapReconstructor{
		keyType:          reconstructMapKeyType(keyNode, keyType),
		keyColumns:       int(valueColumnIndex - columnIndex),
		reconstructKey:   reconstructKey,
		reconstructValue: reconstructValue,
		keyInteger:       keyInteger,
		keyUnsigned:      keyUnsigned,
		keyBits:          keyBits,
	}).reconstruct)
}

// reconstructMapKeyType is the Go type used to rebuild one map key. A LIST or
// MAP key's schema Go type is a struct that holds a slice, and reconstructing
// a LIST into that struct calls reflect.MakeSlice on a non-slice. any accepts
// the reconstructed list or map, and convertReconstructedMapKey then rejects
// it as a map key.
func reconstructMapKeyType(key Node, keyType reflect.Type) reflect.Type {
	if nodeHasCollection(key) {
		return reflect.TypeFor[any]()
	}
	if keyType != nil {
		return keyType
	}
	return reflect.TypeFor[any]()
}

type collectionMapReconstructor struct {
	keyType          reflect.Type
	keyColumns       int
	reconstructKey   reconstructFunc
	reconstructValue reconstructFunc
	keyInteger       bool
	keyUnsigned      bool
	keyBits          uint
}

func (r *collectionMapReconstructor) reconstruct(value reflect.Value, levels columnLevels, columns [][]Value) error {
	levels.repetitionDepth++
	levels.definitionLevel++

	t := value.Type()
	if t.Kind() == reflect.Interface {
		t = reflect.TypeFor[map[string]any]()
	}
	if columns[0][0].definitionLevel < levels.definitionLevel {
		value.Set(reflect.MakeMap(t))
		return nil
	}

	b := acquireValuesSliceBuffer()
	values := b.reserve(len(columns))
	for i, column := range columns {
		values[i] = column[0:0:len(column)]
	}

	n := 0
	for i := 0; i < len(columns[0]); {
		i++
		n++
		for i < len(columns[0]) && columns[0][i].repetitionLevel > levels.repetitionDepth {
			i++
		}
	}

	// The key keeps its source type until conversion. Values use the actual
	// destination type, without constructing a combined entry type per row.
	key := reflect.New(r.keyType).Elem()
	elem := reflect.New(t.Elem()).Elem()
	m := reflect.MakeMapWithSize(t, n)
	value.Set(m)
	for range n {
		for j, column := range values {
			column = column[:cap(column)]
			k := 1
			for k < len(column) && column[k].repetitionLevel > levels.repetitionDepth {
				k++
			}
			values[j] = column[:k]
		}

		if err := r.reconstructKey(key, levels, values[:r.keyColumns:r.keyColumns]); err != nil {
			key.SetZero()
			elem.SetZero()
			b.release()
			return fmt.Errorf("key → %w", err)
		}
		if err := r.reconstructValue(elem, levels, values[r.keyColumns:len(values):len(values)]); err != nil {
			key.SetZero()
			elem.SetZero()
			b.release()
			return fmt.Errorf("value → %w", err)
		}

		for j, column := range values {
			values[j] = column[len(column):len(column):cap(column)]
		}

		mapKey := key
		if mapKey.Type() != t.Key() {
			var err error
			mapKey, err = convertReconstructedMapKey(mapKey, t.Key(), r.keyInteger, r.keyUnsigned, r.keyBits)
			if err != nil {
				key.SetZero()
				elem.SetZero()
				b.release()
				return fmt.Errorf("key → %w", err)
			}
		}
		if r.keyType.Kind() == reflect.Interface && !hashableMapKey(mapKey) {
			key.SetZero()
			elem.SetZero()
			b.release()
			return fmt.Errorf("key → %w", mapKeyConvertError(key, t.Key()))
		}
		m.SetMapIndex(mapKey, elem)
		key.SetZero()
		elem.SetZero()
		levels.repetitionLevel = levels.repetitionDepth
	}

	b.release()
	return nil
}

type mapReconstructor struct {
	entryType        reflect.Type
	untypedEntryType reflect.Type
	reconstructEntry reconstructFunc
	keyInteger       bool
	keyUnsigned      bool
	keyBits          uint
	// keyJSON is set when the key column is JSON. A mismatched value still
	// assigns that key into the destination type so numbers and bools decode.
	keyJSON bool
	// valueUint64 is set when the value column is UINT_64. Untyped map
	// values otherwise use the physical int64 Go type.
	valueUint64 bool
}

func (r *mapReconstructor) reconstruct(value reflect.Value, levels columnLevels, columns [][]Value) error {
	levels.repetitionDepth++
	levels.definitionLevel++

	if columns[0][0].definitionLevel < levels.definitionLevel {
		valueType := value.Type()
		if valueType.Kind() == reflect.Interface {
			value.Set(reflect.ValueOf(map[string]any{}))
		} else {
			value.Set(reflect.MakeMap(valueType))
		}
		return nil
	}

	b := acquireValuesSliceBuffer()
	values := b.reserve(len(columns))
	column := columns[0]
	t := value.Type()
	if t.Kind() == reflect.Interface {
		t = reflect.TypeFor[map[string]any]()
	}
	k := t.Key()
	v := t.Elem()
	n := 0

	for i, column := range columns {
		values[i] = column[0:0:len(column)]
	}

	for i := 0; i < len(column); {
		i++
		n++

		for i < len(column) && column[i].repetitionLevel > levels.repetitionDepth {
			i++
		}
	}

	// Do not modify maps retained from earlier reads.
	m := reflect.MakeMapWithSize(t, n)
	value.Set(m)
	value = m // track map instead of any for read[any]()

	entryType := r.entryType
	actualVal := v
	if v.Kind() == reflect.Interface {
		if r.untypedEntryType != nil {
			entryType = r.untypedEntryType
		}
		actualVal = entryType.Field(1).Type
	}
	elemType := makeKeyValueType(entryType, k, actualVal, !r.keyJSON)
	elem := b.mapEntry
	if !elem.IsValid() || elem.Type() != elemType {
		elem = reflect.New(elemType).Elem()
		b.mapEntry = elem
	}
	for range n {
		for j, column := range values {
			column = column[:cap(column)]
			k := 1

			for k < len(column) && column[k].repetitionLevel > levels.repetitionDepth {
				k++
			}

			values[j] = column[:k]
		}

		if err := r.reconstructEntry(elem, levels, values); err != nil {
			elem.SetZero()
			b.release()
			return err
		}

		for j, column := range values {
			values[j] = column[len(column):len(column):cap(column)]
		}

		mapKey := elem.Field(0)
		if mapKey.Type() != k {
			var err error
			mapKey, err = convertReconstructedMapKey(mapKey, k, r.keyInteger, r.keyUnsigned, r.keyBits)
			if err != nil {
				elem.SetZero()
				b.release()
				return fmt.Errorf("key → %w", err)
			}
		}
		mapValue := elem.Field(1)

		if mapValue.Type() != v {
			if !mapValue.CanConvert(v) {
				elem.SetZero()
				b.release()
				return fmt.Errorf("value → %w (%s to %s)", errAssign, mapValue.Type(), v)
			}
			mapValue = mapValue.Convert(v)
		}

		value.SetMapIndex(mapKey, mapValue)
		elem.SetZero()
		levels.repetitionLevel = levels.repetitionDepth
	}

	b.release()
	return nil
}

// reconstructPromotingUint64 runs reconstruct, then boxes UINT_64 values as
// uint64 when the map's value type is an empty interface. Typed destinations
// take reconstruct directly so this pass is not on that path.
func (r *mapReconstructor) reconstructPromotingUint64(value reflect.Value, levels columnLevels, columns [][]Value) error {
	if err := r.reconstruct(value, levels, columns); err != nil {
		return err
	}
	elem := value.Type()
	if elem.Kind() == reflect.Interface {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
		elem = value.Type()
	}
	if value.Kind() != reflect.Map || elem.Kind() != reflect.Map {
		return nil
	}
	valType := elem.Elem()
	if valType.Kind() != reflect.Interface || valType.NumMethod() != 0 {
		return nil
	}
	promoteUint64Map(value, valType)
	return nil
}

// mapReconstructFunc returns the typed map reconstructor, or the UINT_64
// promotion wrapper when the value column is unsigned. The wrapper is a
// different function so typed maps do not pay for it.
func mapReconstructFunc(r *mapReconstructor) reconstructFunc {
	if r.valueUint64 {
		return r.reconstructPromotingUint64
	}
	return r.reconstruct
}

// promoteUint64Map rewrites UINT_64 entries that were boxed as int64, or as
// a pointer to int64 when the value is optional. Scalar columns already box
// uint64 in uint64Type.AssignValue.
//
//go:noinline
func promoteUint64Map(m reflect.Value, elem reflect.Type) {
	for _, key := range m.MapKeys() {
		m.SetMapIndex(key, uint64ValueForInterface(m.MapIndex(key), elem))
	}
}

// unsignedInt64Value reports whether node is a UINT_64 column. Optional
// columns count: the logical type is on the inner node.
func unsignedInt64Value(node Node) bool {
	if node == nil {
		return false
	}
	t, ok := node.Type().(*intType)
	return ok && t != nil && !t.IsSigned && t.BitWidth == 64
}

// uint64ValueForInterface reinterprets a reconstructed UINT_64 map value as
// uint64 for an empty-interface destination. A nil pointer, which is how an
// optional value is reconstructed, becomes a nil interface. The bit pattern
// is preserved, including values at or above 2^63.
//
//go:noinline
func uint64ValueForInterface(src reflect.Value, dst reflect.Type) reflect.Value {
	v := src
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		if v.IsNil() {
			return reflect.Zero(dst)
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return reflect.Zero(dst)
	}
	switch v.Kind() {
	case reflect.Int64:
		return reflect.ValueOf(uint64(v.Int())).Convert(dst)
	case reflect.Uint64:
		return reflect.ValueOf(v.Uint()).Convert(dst)
	default:
		return src
	}
}

// mapKeyIntegerFormat reports whether key is an integer column. Unsigned
// logical types also return the bit width of the stored value. Other columns
// keep reflect.Value.Convert, including string keys.
func mapKeyIntegerFormat(key Node) (integer, unsigned bool, bits uint) {
	if key == nil {
		return false, false, 0
	}
	switch t := key.Type().(type) {
	case *intType:
		if t == nil {
			return false, false, 0
		}
		if !t.IsSigned && t.BitWidth > 0 && t.BitWidth <= 64 {
			return true, true, uint(t.BitWidth)
		}
		return true, false, 0
	case int32Type, int64Type:
		return true, false, 0
	default:
		return false, false, 0
	}
}

// errInvalidMapKeyList is returned when a MAP key contains a LIST whose shape
// is not supported. An empty map does not reconstruct the key and still reads.
var errInvalidMapKeyList = errors.New("map key contains a node with logical type LIST that does not match a supported list shape")

// errMapKeyString is returned when a reconstructed map key has no string form.
// Boolean, floating-point, integer, byte-array, fixed-length byte-array, and
// INT96 keys do. A group does not: reflect.Value.Convert panics, and a lossy
// formatting would drop entries.
var errMapKeyString = errors.New("cannot convert map key to a string")

// errMapKeyType is returned when the destination Go type cannot hold the
// reconstructed map key. reflect.Value.Convert panics on that conversion.
var errMapKeyType = errors.New("cannot convert map key")

// errKeyOnlyMap is returned when a key-only MAP is read into a Go map.
// The column is a list of keys. reflect.MakeSlice panics on a map type.
var errKeyOnlyMap = errors.New("cannot read a key-only map into a Go map")

// errMapDest is returned when a MAP is read into a Go value that is not a map.
// reflect.MakeMap and reflect.Type.Key panic on that type.
var errMapDest = errors.New("cannot read a map into a Go value")

// errRepeatedDest is returned when a list is read into a Go value that is not
// a slice. reflect.MakeSlice panics on that type.
var errRepeatedDest = errors.New("cannot read a repeated value into a Go value")

// errAssign is returned when a parquet value cannot be stored with
// reflect.Value.Set.
var errAssign = errors.New("cannot assign parquet value")

// installMapRead returns base unchanged for a map node built from a Go type.
// That function is what a schema created from the destination calls, so a
// matching read does no extra work. A file schema does not know the
// destination until the value is passed in. The wrapper rejects only a
// destination kind the column cannot hold, then calls base. It does not
// recover from panics and it does not lock.
func installMapRead(node Node, base reconstructFunc) reconstructFunc {
	if fastGoMap(node) || !mapValueIsCollection(node) {
		// A scalar value has no kind check that is both precise and free.
		// Leaving base in place keeps a file-schema map[string]int32 read on
		// the same function main calls.
		return base
	}
	return func(value reflect.Value, levels columnLevels, columns [][]Value) error {
		if err := rejectMapShape(node, value.Type()); err != nil {
			if value.Kind() == reflect.Map && mapPlaceholderEmpty(levels, columns) {
				value.Set(reflect.MakeMap(value.Type()))
				return nil
			}
			return err
		}
		return base(value, levels, columns)
	}
}

func mapValueIsCollection(node Node) bool {
	keyValue, _, ok := mapEntryForRead(node)
	if !ok {
		return false
	}
	valueNode := fieldByName(keyValue, "value")
	return valueNode != nil && (isList(valueNode) || valueNode.Repeated() || isMap(valueNode))
}

// rejectMapShape reports a file-schema map whose destination kind cannot hold
// the column. A list requires a slice and a nested map requires a map.
// Anything finer depends on the reconstructed key, not the stored one, and is
// left to base.
func rejectMapShape(node Node, dest reflect.Type) error {
	if dest.Kind() == reflect.Interface {
		return nil
	}
	if dest.Kind() != reflect.Map {
		return fmt.Errorf("%w (%s)", errMapDest, dest)
	}
	keyValue, _, ok := mapEntryForRead(node)
	if !ok {
		return nil
	}
	valueNode := fieldByName(keyValue, "value")
	if valueNode == nil {
		return nil
	}
	elem := dest.Elem()
	if elem.Kind() == reflect.Interface {
		return nil
	}
	if isList(valueNode) || valueNode.Repeated() {
		if elem.Kind() != reflect.Slice {
			return fmt.Errorf("%w (%s)", errRepeatedDest, elem)
		}
		return nil
	}
	if isMap(valueNode) {
		if elem.Kind() != reflect.Map {
			return fmt.Errorf("%w (%s)", errMapDest, elem)
		}
	}
	return nil
}

// mapPlaceholderEmpty reports a null map or list. The column still holds one
// value, and its definition level is below the repeated group.
func mapPlaceholderEmpty(levels columnLevels, columns [][]Value) bool {
	if len(columns) == 0 || len(columns[0]) == 0 {
		return false
	}
	return columns[0][0].definitionLevel < levels.definitionLevel+1
}

func fastGoMap(node Node) bool {
	g, ok := unwrapGoNode(node).(*goNode)
	return ok && g.gotype != nil && g.gotype.Kind() == reflect.Map
}

func unwrapGoNode(node Node) Node {
	for i := 0; i < 6 && node != nil; i++ {
		switch n := node.(type) {
		case *goNode:
			return n
		case *structField:
			node = n.Node
		case *groupField:
			node = n.Node
		case *requiredNode:
			node = n.Node
		case *optionalNode:
			node = n.Node
		case *repeatedNode:
			node = n.Node
		default:
			return node
		}
	}
	return node
}

// convertReconstructedMapKey converts a reconstructed map key to dst.
// Integer keys destined for a string are decimal text. Go's conversion of an
// integer to a string yields a rune, so 1114112 and 1114113 would both become
// "\uFFFD" and one map entry would be lost. Boolean and floating-point keys
// use the same text as Value.String. INT96 keys use that decimal text too.
// Fixed-length byte arrays, including UUID, FLOAT16, INTERVAL, and DECIMAL
// stored as FIXED_LEN_BYTE_ARRAY, use the raw bytes as a string, the same
// conversion BYTE_ARRAY keys already get. Other convertible keys, including
// byte arrays and DATE, keep reflect.Value.Convert. A key the destination
// cannot hold returns an error instead of panicking.
func convertReconstructedMapKey(key reflect.Value, dst reflect.Type, integer, unsigned bool, bits uint) (reflect.Value, error) {
	if dst.Kind() == reflect.String {
		if integer {
			if text, ok := formatIntegerMapKey(key, unsigned, bits); ok {
				return stringMapKey(text, dst), nil
			}
		}
		switch key.Kind() {
		case reflect.Bool:
			return stringMapKey(strconv.FormatBool(key.Bool()), dst), nil
		case reflect.Float32:
			return stringMapKey(strconv.FormatFloat(key.Float(), 'g', -1, 32), dst), nil
		case reflect.Float64:
			return stringMapKey(strconv.FormatFloat(key.Float(), 'g', -1, 64), dst), nil
		case reflect.Array:
			if text, ok := formatArrayMapKey(key); ok {
				return stringMapKey(text, dst), nil
			}
		case reflect.Struct:
			return reflect.Value{}, fmt.Errorf("%w (%s)", errMapKeyString, key.Type())
		}
	}
	// Slice-to-array conversion is legal as a type and panics when the slice
	// is shorter than the array. CanConvert sees that length.
	if !key.CanConvert(dst) {
		return reflect.Value{}, mapKeyConvertError(key, dst)
	}
	return key.Convert(dst), nil
}

func mapKeyConvertError(key reflect.Value, dst reflect.Type) error {
	if dst.Kind() == reflect.String {
		return fmt.Errorf("%w (%s)", errMapKeyString, key.Type())
	}
	return fmt.Errorf("%w (%s to %s)", errMapKeyType, key.Type(), dst)
}

// hashableMapKey reports whether key can be stored in a Go map.
// Interface values are hashable only when the value they hold is hashable.
// A nil interface is a valid key. LIST, MAP, and slice keys are not.
func hashableMapKey(key reflect.Value) bool {
	for key.IsValid() && key.Kind() == reflect.Interface {
		if key.IsNil() {
			return true
		}
		key = key.Elem()
	}
	return key.IsValid() && key.Comparable()
}

// formatArrayMapKey returns the string form of an array key.
// INT96 uses the decimal text of Value.String. A byte array uses its raw
// bytes, matching []byte keys. Any other array has no string form.
func formatArrayMapKey(key reflect.Value) (string, bool) {
	if key.Type() == reflect.TypeFor[deprecated.Int96]() {
		return key.Interface().(deprecated.Int96).String(), true
	}
	if key.Type().Elem().Kind() != reflect.Uint8 {
		return "", false
	}
	buf := make([]byte, key.Len())
	for i := range buf {
		buf[i] = byte(key.Index(i).Uint())
	}
	return string(buf), true
}

func stringMapKey(text string, dst reflect.Type) reflect.Value {
	if dst.Name() == "" {
		return reflect.ValueOf(text)
	}
	return reflect.ValueOf(text).Convert(dst)
}

func formatIntegerMapKey(key reflect.Value, unsigned bool, bits uint) (string, bool) {
	switch key.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(key.Uint(), 10), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value := key.Int()
		if !unsigned {
			return strconv.FormatInt(value, 10), true
		}
		if bits == 0 || bits > 64 {
			bits = 64
		}
		return strconv.FormatUint(unsignedLowBits(value, bits), 10), true
	default:
		return "", false
	}
}

// unsignedLowBits reinterprets the low bits of a signed Go value as unsigned.
// key.Int sign-extends, so an INT32 bit pattern of 0xFFFFFFFF is -1 until it
// is masked back to 32 bits.
func unsignedLowBits(value int64, bits uint) uint64 {
	u := uint64(value)
	if bits >= 64 {
		return u
	}
	return u & ((uint64(1) << bits) - 1)
}

//go:noinline
func reconstructFuncOfGroup(columnIndex uint16, node Node) (uint16, reconstructFunc) {
	fields := node.Fields()
	funcs := make([]reconstructFunc, len(fields))
	columnOffsets := make([]uint16, len(fields))
	firstColumnIndex := columnIndex

	for i, field := range fields {
		columnIndex, funcs[i] = reconstructFuncOf(columnIndex, field, field.Name())
		columnOffsets[i] = columnIndex - firstColumnIndex
	}

	return columnIndex, func(value reflect.Value, levels columnLevels, columns [][]Value) error {
		if value.Kind() == reflect.Interface {
			value.Set(reflect.MakeMap(reflect.TypeFor[map[string]any]()))
			value = value.Elem()
		}

		if value.Kind() == reflect.Map {
			elemType := value.Type().Elem()
			name := reflect.New(reflect.TypeFor[string]()).Elem()
			elem := reflect.New(elemType).Elem()

			// A nil map needs storage only when the group has a field to assign.
			// An empty group leaves a nil map nil. A map that already has
			// entries is replaced so a value retained from an earlier read
			// is not updated in place.
			if (value.IsNil() && len(funcs) > 0) || value.Len() > 0 {
				value.Set(reflect.MakeMap(value.Type()))
			}

			off := uint16(0)

			for i, f := range funcs {
				name.SetString(fields[i].Name())
				end := columnOffsets[i]
				err := f(elem, levels, columns[off:end:end])
				if err != nil {
					return fmt.Errorf("%s → %w", name, err)
				}
				off = end
				value.SetMapIndex(name, elem)
				elem.SetZero()
			}
		} else {
			off := uint16(0)

			for i, f := range funcs {
				end := columnOffsets[i]
				err := f(fields[i].Value(value), levels, columns[off:end:end])
				if err != nil {
					return fmt.Errorf("%s → %w", fields[i].Name(), err)
				}
				off = end
			}
		}

		return nil
	}
}

//go:noinline
func reconstructFuncOfLeaf(columnIndex uint16, node Node) (uint16, reconstructFunc) {
	typ := node.Type()
	return columnIndex + 1, func(value reflect.Value, _ columnLevels, columns [][]Value) error {
		column := columns[0]
		if len(column) == 0 {
			return fmt.Errorf("no values found in parquet row for column %d", columnIndex)
		}
		return typ.AssignValue(value, column[0])
	}
}
