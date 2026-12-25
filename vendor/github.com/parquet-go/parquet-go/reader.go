package parquet

import (
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/parquet-go/parquet-go/format"
)

// GenericReader is similar to a Reader but uses a type parameter to define the
// Go type representing the schema of rows being read.
//
// See GenericWriter for details about the benefits over the classic Reader API.
type GenericReader[T any] struct {
	base Reader
	read readFunc[T]
	// iterHold retains rows Iter has already pulled and not yet yielded.
	// It is nil unless an iteration stopped in the middle of a batch.
	iterHold *iterHold[T]
}

// NewGenericReader is like NewReader but returns GenericReader[T] suited to write
// rows of Go type T.
//
// The type parameter T should be a map, struct, or any. Any other types will
// cause a panic at runtime. Type checking is a lot more effective when the
// generic parameter is a struct type, using map and interface types is somewhat
// similar to using a Writer.
//
// If the option list may explicitly declare a schema, it must be compatible
// with the schema generated from T.
func NewGenericReader[T any](input io.ReaderAt, options ...ReaderOption) *GenericReader[T] {
	c, err := NewReaderConfig(options...)
	if err != nil {
		panic(err)
	}

	f, err := openFile(input)
	if err != nil {
		return &GenericReader[T]{base: Reader{openErr: err}}
	}

	rowGroup := fileRowGroupOf(f)

	t := typeOf[T]()
	if c.Schema == nil {
		if t == nil {
			c.Schema = rowGroup.Schema()
		} else {
			c.Schema = schemaOf(dereference(t), c.SchemaConfig.StructTags...)
		}
	}

	r := &GenericReader[T]{
		base: Reader{
			file: reader{
				file:     f,
				schema:   c.Schema,
				rowGroup: rowGroup,
			},
		},
	}

	if !EqualNodes(c.Schema, f.schema) {
		r.base.file.rowGroup = convertRowGroupTo(r.base.file.rowGroup, c.Schema)
	}

	r.base.read.init(r.base.file.schema, r.base.file.rowGroup)
	r.read = readFuncOf[T](t, canPoolReader(r.base.file.schema, r.base.file.rowGroup))
	return r
}

func NewGenericRowGroupReader[T any](rowGroup RowGroup, options ...ReaderOption) *GenericReader[T] {
	c, err := NewReaderConfig(options...)
	if err != nil {
		panic(err)
	}

	t := typeOf[T]()
	if c.Schema == nil {
		if t == nil {
			c.Schema = rowGroup.Schema()
		} else {
			c.Schema = schemaOf(dereference(t), c.SchemaConfig.StructTags...)
		}
	}

	r := &GenericReader[T]{
		base: Reader{
			file: reader{
				schema:   c.Schema,
				rowGroup: rowGroup,
			},
		},
	}

	if !EqualNodes(c.Schema, rowGroup.Schema()) {
		r.base.file.rowGroup = convertRowGroupTo(r.base.file.rowGroup, c.Schema)
	}

	r.base.read.init(r.base.file.schema, r.base.file.rowGroup)
	r.read = readFuncOf[T](t, canPoolReader(r.base.file.schema, r.base.file.rowGroup))
	return r
}

func (r *GenericReader[T]) Reset() {
	r.iterHold = nil
	r.base.Reset()
}

// Read reads the next rows from the reader into the given rows slice up to len(rows).
//
// The returned values are safe to reuse across Read calls and do not share
// memory with the reader's underlying page buffers.
//
// The method returns the number of rows read and io.EOF when no more rows
// can be read from the reader.
//
// Rows buffered by an interrupted Iter are returned before any further read.
func (r *GenericReader[T]) Read(rows []T) (int, error) {
	if r.base.openErr != nil {
		return 0, r.base.openErr
	}
	if r.iterHold == nil {
		return r.read(r, rows)
	}
	return r.readWithHold(rows)
}

// ReadRows reads raw rows from the underlying row reader.
//
// Rows buffered by an interrupted Iter are not visible here. ReadRows returns
// an error until those rows are consumed by Read or Iter, or discarded by
// SeekToRow, Reset, or Close.
func (r *GenericReader[T]) ReadRows(rows []Row) (int, error) {
	if r.base.openErr != nil {
		return 0, r.base.openErr
	}
	if r.iterHold != nil {
		return 0, errIterRowsBuffered
	}
	return r.base.ReadRows(rows)
}

func (r *GenericReader[T]) Schema() *Schema {
	return r.base.Schema()
}

func (r *GenericReader[T]) NumRows() int64 {
	return r.base.NumRows()
}

func (r *GenericReader[T]) SeekToRow(rowIndex int64) error {
	if err := r.base.SeekToRow(rowIndex); err != nil {
		return err
	}
	// The caller chose a new position. Drop rows buffered at the old one
	// only after the seek succeeds, so a failed seek leaves them readable.
	r.iterHold = nil
	return nil
}

func (r *GenericReader[T]) Close() error {
	r.iterHold = nil
	return r.base.Close()
}

// File returns a FileView of the underlying parquet file.
func (r *GenericReader[T]) File() FileView {
	return r.base.File()
}

// readRows reads the next rows from the reader into the given rows slice up to len(rows).
//
// The returned values are safe to reuse across readRows calls and do not share
// memory with the reader's underlying page buffers.
//
// The method returns the number of rows read and io.EOF when no more rows
// can be read from the reader.
func (r *GenericReader[T]) readRows(rows []T) (int, error) {
	nRequest := len(rows)
	if cap(r.base.rowbuf) < nRequest {
		r.base.rowbuf = make([]Row, nRequest)
	} else {
		r.base.rowbuf = r.base.rowbuf[:nRequest]
	}

	var n, nTotal int
	var err error
	for {
		// ReadRows reads the minimum remaining rows in a column page across all columns
		// of the underlying reader, unless the length of the slice passed to it is smaller.
		// In that case, ReadRows will read the number of rows equal to the length of the
		// given slice argument. We limit that length to never be more than requested
		// because sequential reads can cross page boundaries.
		n, err = r.base.ReadRows(r.base.rowbuf[:nRequest-nTotal])
		if n > 0 {
			schema := r.base.Schema()

			for i, row := range r.base.rowbuf[:n] {
				if err2 := schema.Reconstruct(&rows[nTotal+i], row); err2 != nil {
					return nTotal + i, err2
				}
			}
		}
		nTotal += n
		if n == 0 || nTotal == nRequest || err != nil {
			break
		}
	}

	return nTotal, err
}

func (r *GenericReader[T]) readRowsPooled(rows []T) (int, error) {
	nRequest := len(rows)
	if cap(r.base.rowbuf) < nRequest {
		r.base.rowbuf = make([]Row, nRequest)
	} else {
		r.base.rowbuf = r.base.rowbuf[:nRequest]
	}

	var n, nTotal int
	var err error
	for {
		batch := r.base.rowbuf[:nRequest-nTotal]
		if err = r.base.file.SeekToRow(r.base.rowIndex); err != nil {
			return nTotal, err
		}
		if !r.base.file.pooled {
			r.base.file.setPooled(true)
		}
		n, err = r.base.file.ReadRows(batch)
		r.base.rowIndex += int64(n)
		if n > 0 {
			schema := r.base.Schema()

			for i, row := range batch[:n] {
				if err2 := schema.Reconstruct(&rows[nTotal+i], row); err2 != nil {
					n, err = i, err2
					break
				}
			}
		}
		clearPooledRows(batch)
		r.base.file.releaseDeferred()
		nTotal += n
		if n == 0 || nTotal == nRequest || err != nil {
			break
		}
	}

	return nTotal, err
}

var (
	_ Rows                = (*GenericReader[any])(nil)
	_ RowReaderWithSchema = (*Reader)(nil)

	_ Rows                = (*GenericReader[struct{}])(nil)
	_ RowReaderWithSchema = (*GenericReader[struct{}])(nil)

	_ Rows                = (*GenericReader[map[struct{}]struct{}])(nil)
	_ RowReaderWithSchema = (*GenericReader[map[struct{}]struct{}])(nil)
)

type readFunc[T any] func(*GenericReader[T], []T) (int, error)

func readFuncOf[T any](t reflect.Type, pooled bool) readFunc[T] {
	fn := (*GenericReader[T]).readRows
	if pooled {
		fn = (*GenericReader[T]).readRowsPooled
	}
	if t == nil {
		return fn
	}
	switch t.Kind() {
	case reflect.Interface, reflect.Map:
		return fn

	case reflect.Struct:
		return fn

	case reflect.Pointer:
		if e := t.Elem(); e.Kind() == reflect.Struct {
			return fn
		}
	}
	panic("cannot create reader for values of type " + t.String())
}

// Deprecated: A Reader reads Go values from parquet files.
//
// This example showcases a typical use of parquet readers:
//
//	reader := parquet.NewReader(file)
//	rows := []RowType{}
//	for {
//		row := RowType{}
//		err := reader.Read(&row)
//		if err != nil {
//			if err == io.EOF {
//				break
//			}
//			...
//		}
//		rows = append(rows, row)
//	}
//	if err := reader.Close(); err != nil {
//		...
//	}
//
// For programs building with Go 1.18 or later, the GenericReader[T] type
// supersedes this one.
type Reader struct {
	seen     reflect.Type
	file     reader
	read     reader
	rowIndex int64
	rowbuf   []Row
	// We don't error when creating a reader on malformed input,
	// but carry the error here so the first read call can fail instead
	openErr error
}

// NewReader constructs a parquet reader reading rows from the given
// io.ReaderAt.
//
// In order to read parquet rows, the io.ReaderAt must be converted to a
// parquet.File. If r is already a parquet.File it is used directly; otherwise,
// the io.ReaderAt value is expected to either have a `Size() int64` method or
// implement io.Seeker in order to determine its size.
//
// The function panics if the reader configuration is invalid. Programs that
// cannot guarantee the validity of the options passed to NewReader should
// construct the reader configuration independently prior to calling this
// function:
//
//	config, err := parquet.NewReaderConfig(options...)
//	if err != nil {
//		// handle the configuration error
//		...
//	} else {
//		// this call to create a reader is guaranteed not to panic
//		reader := parquet.NewReader(input, config)
//		...
//	}
func NewReader(input io.ReaderAt, options ...ReaderOption) *Reader {
	c, err := NewReaderConfig(options...)
	if err != nil {
		panic(err)
	}

	f, err := openFile(input)
	if err != nil {
		return &Reader{openErr: err}
	}

	r := &Reader{
		file: reader{
			file:     f,
			schema:   f.schema,
			rowGroup: fileRowGroupOf(f),
		},
	}

	if c.Schema != nil {
		r.file.schema = c.Schema
		r.file.rowGroup = convertRowGroupTo(r.file.rowGroup, c.Schema)
	}

	r.read.init(r.file.schema, r.file.rowGroup)
	r.read.pooled = canPoolReader(r.read.schema, r.read.rowGroup)
	return r
}

func openFile(input io.ReaderAt) (*File, error) {
	f, _ := input.(*File)
	if f != nil {
		return f, nil
	}
	n, err := sizeOf(input)
	if err != nil {
		panic(err)
	}
	return OpenFile(input, n)
}

func fileRowGroupOf(f *File) RowGroup {
	switch rowGroups := f.RowGroups(); len(rowGroups) {
	case 0:
		return newEmptyRowGroup(f.Schema())
	case 1:
		return rowGroups[0]
	default:
		// TODO: should we attempt to merge the row groups via MergeRowGroups
		// to preserve the global order of sorting columns within the file?
		return MultiRowGroup(rowGroups...)
	}
}

// NewRowGroupReader constructs a new Reader which reads rows from the RowGroup
// passed as argument.
func NewRowGroupReader(rowGroup RowGroup, options ...ReaderOption) *Reader {
	c, err := NewReaderConfig(options...)
	if err != nil {
		panic(err)
	}

	if c.Schema != nil {
		rowGroup = convertRowGroupTo(rowGroup, c.Schema)
	}

	r := &Reader{
		file: reader{
			schema:   rowGroup.Schema(),
			rowGroup: rowGroup,
		},
	}

	r.read.init(r.file.schema, r.file.rowGroup)
	r.read.pooled = canPoolReader(r.read.schema, r.read.rowGroup)
	return r
}

func convertRowGroupTo(rowGroup RowGroup, schema *Schema) RowGroup {
	if rowGroupSchema := rowGroup.Schema(); !EqualNodes(schema, rowGroupSchema) {
		conv, err := Convert(schema, rowGroupSchema)
		if err != nil {
			// TODO: this looks like something we should not be panicking on,
			// but the current NewReader API does not offer a mechanism to
			// report errors.
			panic(err)
		}
		rowGroup = ConvertRowGroup(rowGroup, conv)
	}
	return rowGroup
}

func sizeOf(r io.ReaderAt) (int64, error) {
	switch f := r.(type) {
	case interface{ Size() int64 }:
		return f.Size(), nil
	case io.Seeker:
		off, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return 0, err
		}
		end, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return 0, err
		}
		_, err = f.Seek(off, io.SeekStart)
		return end, err
	default:
		return 0, fmt.Errorf("cannot determine length of %T", r)
	}
}

// Reset repositions the reader at the beginning of the underlying parquet file.
func (r *Reader) Reset() {
	r.clearRowBuf()
	r.file.Reset()
	r.read.Reset()
	r.rowIndex = 0
}

// Read reads the next row from r. The type of the row must match the schema
// of the underlying parquet file or an error will be returned.
//
// The method returns io.EOF when no more rows can be read from r.
func (r *Reader) Read(row any) error {
	if r.openErr != nil {
		return r.openErr
	}
	if rowType := dereference(reflect.TypeOf(row)); rowType.Kind() == reflect.Struct {
		if r.seen != rowType {
			if err := r.updateReadSchema(rowType); err != nil {
				return fmt.Errorf("cannot read parquet row into go value of type %T: %w", row, err)
			}
		}
	}

	if r.read.pooled {
		return r.readPooled(row)
	}

	if err := r.read.SeekToRow(r.rowIndex); err != nil {
		if errors.Is(err, io.ErrClosedPipe) {
			return io.EOF
		}
		return fmt.Errorf("seeking reader to row %d: %w", r.rowIndex, err)
	}

	if cap(r.rowbuf) == 0 {
		r.rowbuf = make([]Row, 1)
	} else {
		r.rowbuf = r.rowbuf[:1]
	}

	n, err := r.read.ReadRows(r.rowbuf[:])
	if n == 0 {
		return err
	}

	r.rowIndex++
	return r.read.schema.Reconstruct(row, r.rowbuf[0])
}

func (r *Reader) readPooled(row any) error {
	if r.read.deferred != nil && r.rowIndex != r.read.rowIndex {
		clearPooledRows(r.rowbuf)
	}
	if err := r.read.SeekToRow(r.rowIndex); err != nil {
		if r.read.deferred != nil {
			r.finishPooledRow()
		}
		if errors.Is(err, io.ErrClosedPipe) {
			return io.EOF
		}
		return fmt.Errorf("seeking reader to row %d: %w", r.rowIndex, err)
	}

	if cap(r.rowbuf) == 0 {
		r.rowbuf = make([]Row, 1)
	} else {
		r.rowbuf = r.rowbuf[:1]
	}

	n, err := r.read.ReadRows(r.rowbuf[:])
	if n == 0 {
		if r.read.deferred != nil {
			r.finishPooledRow()
		}
		return err
	}

	r.rowIndex++
	if r.read.deferred == nil {
		return r.read.schema.Reconstruct(row, r.rowbuf[0])
	}
	err = r.read.schema.Reconstruct(row, r.rowbuf[0])
	if err != nil || len(*r.read.deferred) > 0 {
		r.finishPooledRow()
	}
	return err
}

func (r *Reader) finishPooledRow() {
	clearPooledRows(r.rowbuf)
	r.read.releaseDeferred()
}

func clearPooledRows(rows []Row) {
	for i, values := range rows {
		clear(values[:cap(values)])
		if len(values) > 0 && cap(values) > 64 && cap(values) > len(values)*4 {
			rows[i] = nil
		} else {
			rows[i] = values[:0]
		}
	}
}

func (r *Reader) clearRowBuf() {
	if r.file.pooled || r.read.pooled {
		clearPooledRows(r.rowbuf)
	} else {
		clearRows(r.rowbuf)
	}
}

func (r *Reader) updateReadSchema(rowType reflect.Type) error {
	schema := schemaOf(rowType)
	r.clearRowBuf()

	if EqualNodes(schema, r.file.schema) {
		r.read.init(schema, r.file.rowGroup)
	} else {
		conv, err := Convert(schema, r.file.schema)
		if err != nil {
			return err
		}
		r.read.init(schema, ConvertRowGroup(r.file.rowGroup, conv))
	}

	r.seen = rowType
	pooled := canPoolRowGroup(r.file.rowGroup) && canPoolReader(r.read.schema, r.read.rowGroup)
	if r.read.pooled != pooled {
		r.read.setPooled(pooled)
	}
	return nil
}

// ReadRows reads the next rows from r into the given Row buffer.
//
// The returned values are laid out in the order expected by the
// parquet.(*Schema).Reconstruct method.
//
// The method returns io.EOF when no more rows can be read from r.
func (r *Reader) ReadRows(rows []Row) (int, error) {
	if r.openErr != nil {
		return 0, r.openErr
	}
	if err := r.file.SeekToRow(r.rowIndex); err != nil {
		return 0, err
	}
	if r.file.pooled {
		r.file.setPooled(false)
	}
	n, err := r.file.ReadRows(rows)
	r.rowIndex += int64(n)
	return n, err
}

// Schema returns the schema of rows read by r.
func (r *Reader) Schema() *Schema {
	r.panicOnOpenErr()
	return r.file.schema
}

// NumRows returns the number of rows that can be read from r.
func (r *Reader) NumRows() int64 {
	r.panicOnOpenErr()
	return r.file.rowGroup.NumRows()
}

// panicOnOpenErr panics with the deferred open error for methods that cannot
// return an error.
func (r *Reader) panicOnOpenErr() {
	if r.openErr != nil {
		panic(r.openErr)
	}
}

// SeekToRow positions r at the given row index.
func (r *Reader) SeekToRow(rowIndex int64) error {
	if r.openErr != nil {
		return r.openErr
	}
	r.clearRowBuf()
	if err := r.file.SeekToRow(rowIndex); err != nil {
		return err
	}
	r.rowIndex = rowIndex
	return nil
}

// Close closes the reader, preventing more rows from being read.
func (r *Reader) Close() error {
	r.clearRowBuf()
	if err := r.read.Close(); err != nil {
		return err
	}
	if err := r.file.Close(); err != nil {
		return err
	}
	return nil
}

// reader is a subtype used in the implementation of Reader to support the two
// use cases of either reading rows calling the ReadRow method (where full rows
// are read from the underlying parquet file), or calling the Read method to
// read rows into Go values, potentially doing partial reads on a subset of the
// columns due to using a converted row group view.
type reader struct {
	file     *File
	schema   *Schema
	rowGroup RowGroup
	rows     Rows
	deferred *[]Page
	pooled   bool
	rowIndex int64
}

func (r *reader) init(schema *Schema, rowGroup RowGroup) {
	r.schema = schema
	r.rowGroup = rowGroup
	r.Reset()
}

func (r *reader) Reset() {
	r.rowIndex = 0

	if rows, ok := r.rows.(interface{ Reset() }); ok {
		// This optimization works for the common case where the underlying type
		// of the Rows instance is rowGroupRows, which should be true in most
		// cases since even external implementations of the RowGroup interface
		// can construct values of this type via the NewRowGroupRowReader
		// function.
		//
		// Foreign implementations of the Rows interface may also define a Reset
		// method in order to participate in this optimization.
		rows.Reset()
		return
	}

	if r.rows != nil {
		r.rows.Close()
		r.rows = nil
		r.deferred = nil
	}
}

func (r *reader) setPooled(pooled bool) {
	r.pooled = pooled
	if pr, ok := r.rows.(pooledRows); ok {
		r.deferred = pr.setPooled(pooled)
	} else {
		r.deferred = nil
	}
}

func (r *reader) releaseDeferred() {
	if r.deferred == nil || len(*r.deferred) == 0 {
		return
	}
	if pr, ok := r.rows.(pooledRows); ok {
		pr.releaseDeferred()
	}
}

func (r *reader) openRows() error {
	r.rows = r.rowGroup.Rows()
	if r.pooled {
		r.setPooled(true)
	}
	if r.rowIndex > 0 {
		if err := r.rows.SeekToRow(r.rowIndex); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) ReadRows(rows []Row) (int, error) {
	if r.rowGroup == nil {
		return 0, io.EOF
	}
	if r.rows == nil {
		if err := r.openRows(); err != nil {
			return 0, err
		}
	}
	n, err := r.rows.ReadRows(rows)
	r.rowIndex += int64(n)
	return n, err
}

func canPoolRowGroup(rg RowGroup) bool {
	switch g := rg.(type) {
	case *FileRowGroup, *multiRowGroup, *rowRangeRowGroup, *rowGroup:
		return true
	case *convertedRowGroup:
		return canPoolConversion(g.conv) && nodeCopiesAssignedValues(g.rowGroup.Schema()) && canPoolRowGroup(g.rowGroup)
	default:
		return false
	}
}

func canPoolReader(schema *Schema, rowGroup RowGroup) bool {
	if rowGroup != nil && !canPoolRowGroup(rowGroup) {
		return false
	}
	copies, hasBytes := nodePoolInfo(schema)
	if !copies {
		return false
	}
	if rowGroup != nil {
		if rgSchema := rowGroup.Schema(); rgSchema != schema {
			rgCopies, rgHasBytes := nodePoolInfo(rgSchema)
			if !rgCopies {
				return false
			}
			hasBytes = hasBytes || rgHasBytes
		}
	}
	return hasBytes
}

// nodeCopiesAssignedValues reports whether reconstructing and converting rows
// with node uses only built-in types that copy ByteArray and FixedLenByteArray
// values out of page buffers. Any custom Type keeps detachment enabled.
func nodeCopiesAssignedValues(node Node) bool {
	copies, _ := nodePoolInfo(node)
	return copies
}

func nodePoolInfo(node Node) (copies, hasBytes bool) {
	if node == nil {
		return false, false
	}
	if node.Leaf() {
		t := node.Type()
		if !typeCopiesAssignedValues(t) {
			return false, false
		}
		kind := t.Kind()
		return true, kind == ByteArray
	}
	for _, field := range node.Fields() {
		fc, fb := nodePoolInfo(field)
		if !fc {
			return false, false
		}
		hasBytes = hasBytes || fb
	}
	return true, hasBytes
}

func typeCopiesAssignedValues(t Type) bool {
	switch t := t.(type) {
	case booleanType,
		int32Type, uint32Type,
		int64Type, uint64Type,
		int96Type,
		floatType, doubleType,
		*dateType, *timeType, *timestampType, *intType, *nullType,
		byteArrayType,
		*stringType, *enumType, *bsonType, *jsonType,
		*geometryType, *geographyType,
		fixedLenByteArrayType, be128Type, *uuidType, *intervalType, float16Type:
		return true
	case *decimalType:
		return typeCopiesAssignedValues(t.Type)
	default:
		return false
	}
}

func (r *reader) SeekToRow(rowIndex int64) error {
	if r.rowGroup == nil {
		return io.ErrClosedPipe
	}
	if rowIndex != r.rowIndex {
		if r.rows != nil {
			if err := r.rows.SeekToRow(rowIndex); err != nil {
				return err
			}
		}
		r.rowIndex = rowIndex
	}
	return nil
}

func (r *reader) Close() (err error) {
	r.rowGroup = nil
	r.deferred = nil
	if r.rows != nil {
		err = r.rows.Close()
	}
	return err
}

var (
	_ Rows                = (*Reader)(nil)
	_ RowReaderWithSchema = (*Reader)(nil)

	_ RowReader = (*reader)(nil)
	_ RowSeeker = (*reader)(nil)
)

type readerFileView struct {
	reader *reader
	schema *Schema
}

// File returns a FileView of the parquet file being read.
// Only available if Reader was created with a File.
func (r *Reader) File() FileView {
	r.panicOnOpenErr()
	if r.file.schema == nil || r.file.file == nil {
		return nil
	}
	return &readerFileView{
		&r.file,
		r.file.schema,
	}
}

func (r *readerFileView) Metadata() *format.FileMetaData {
	if r.reader.file != nil {
		return r.reader.file.Metadata()
	}
	return nil
}

func (r *readerFileView) Schema() *Schema {
	return r.schema
}

func (r *readerFileView) NumRows() int64 {
	return r.reader.rowGroup.NumRows()
}

func (r *readerFileView) Lookup(key string) (string, bool) {
	if meta := r.Metadata(); meta != nil {
		return lookupKeyValueMetadata(meta.KeyValueMetadata, key)
	}
	return "", false
}

func (r *readerFileView) Size() int64 {
	if r.reader.file != nil {
		return r.reader.file.Size()
	}
	return 0
}

func (r *readerFileView) ColumnIndexes() []format.ColumnIndex {
	if r.reader.file != nil {
		return r.reader.file.ColumnIndexes()
	}
	return nil
}

func (r *readerFileView) OffsetIndexes() []format.OffsetIndex {
	if r.reader.file != nil {
		return r.reader.file.OffsetIndexes()
	}
	return nil
}

func (r *readerFileView) Root() *Column {
	if meta := r.Metadata(); meta != nil {
		codecs := r.reader.file.compressionCodecs()
		root, _ := openColumnsWithCodecs(nil, codecs, meta, r.ColumnIndexes(), r.OffsetIndexes())
		return root
	}
	return nil
}

func (r *readerFileView) RowGroups() []RowGroup {
	file := r.reader.file
	if file == nil {
		return nil
	}
	columns := makeLeafColumns(r.Root())
	fileRowGroups, err := makeFileRowGroups(file, columns)
	if err != nil {
		return nil
	}
	return makeRowGroups(fileRowGroups)
}

func makeLeafColumns(root *Column) []*Column {
	columns := make([]*Column, 0, numLeafColumnsOf(root))
	root.forEachLeaf(func(c *Column) { columns = append(columns, c) })
	return columns
}

func makeFileRowGroups(file *File, columns []*Column) ([]FileRowGroup, error) {
	rowGroups := file.metadata.RowGroups

	if err := validateRowGroupOrdinals(rowGroups); err != nil {
		return nil, err
	}
	if err := validateRowCounts(file.metadata.NumRows, rowGroups); err != nil {
		return nil, err
	}

	fileRowGroups := make([]FileRowGroup, len(rowGroups))
	for i := range fileRowGroups {
		if err := fileRowGroups[i].init(file, columns, &rowGroups[i]); err != nil {
			return nil, err
		}
	}
	return fileRowGroups, nil
}

func makeRowGroups(fileRowGroups []FileRowGroup) []RowGroup {
	rowGroups := make([]RowGroup, len(fileRowGroups))
	for i := range fileRowGroups {
		rowGroups[i] = &fileRowGroups[i]
	}
	return rowGroups
}

func validateRowGroupOrdinals(rowGroups []format.RowGroup) error {
	allZero := true
	for _, rg := range rowGroups {
		if rg.Ordinal != 0 {
			allZero = false
			break
		}
	}

	// If all ordinals are zero, the writer omitted the optional Ordinal field
	// (or there is a single row group at index 0).  Back-fill sequential values
	// so callers — including AAD construction for encryption — can rely on
	// rg.Ordinal == slice index.
	if allZero {
		for i := range rowGroups {
			rowGroups[i].Ordinal = int16(i)
		}
		return nil
	}

	// Otherwise the file embeds explicit ordinals; require them to match the
	// slice index.  The Parquet spec defines RowGroup.Ordinal as the row group
	// position, and downstream code (page-index lookup, AAD) assumes that
	// equality.  Files with non-sequential or out-of-order ordinals would
	// silently produce wrong AADs or out-of-range index lookups.
	for i, rg := range rowGroups {
		if int(rg.Ordinal) != i {
			return fmt.Errorf("row group ordinal %d at index %d does not match its position", rg.Ordinal, i)
		}
	}
	return nil
}

// validateRowCounts rejects negative row counts in the file footer and row groups
// prevent panics later on that would reach for an invalid slice index
func validateRowCounts(fileNumRows int64, rowGroups []format.RowGroup) error {
	if fileNumRows < 0 {
		return fmt.Errorf("invalid file metadata: num_rows=%d is negative", fileNumRows)
	}
	for i := range rowGroups {
		if n := rowGroups[i].NumRows; n < 0 {
			return fmt.Errorf("invalid file metadata: row group %d num_rows=%d is negative", i, n)
		}
	}
	return nil
}
