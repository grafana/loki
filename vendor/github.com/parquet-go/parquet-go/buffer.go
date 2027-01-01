package parquet

import (
	"log"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/parquet-go/parquet-go/internal/debug"
	"github.com/parquet-go/parquet-go/internal/memory"
)

// GenericBuffer is similar to a Buffer but uses a type parameter to define the
// Go type representing the schema of rows in the buffer.
//
// See GenericWriter for details about the benefits over the classic Buffer API.
type GenericBuffer[T any] struct {
	base  Buffer
	write bufferFunc[T]
}

// NewGenericBuffer is like NewBuffer but returns a GenericBuffer[T] suited to write
// rows of Go type T.
//
// The type parameter T should be a map, struct, or any. Any other types will
// cause a panic at runtime. Type checking is a lot more effective when the
// generic parameter is a struct type, using map and interface types is somewhat
// similar to using a Writer.  If using an interface type for the type parameter,
// then providing a schema at instantiation is required.
//
// If the option list may explicitly declare a schema, it must be compatible
// with the schema generated from T.
func NewGenericBuffer[T any](options ...RowGroupOption) *GenericBuffer[T] {
	config, err := NewRowGroupConfig(options...)
	if err != nil {
		panic(err)
	}

	t := typeOf[T]()
	if config.Schema == nil && t != nil {
		config.Schema = schemaOf(dereference(t))
	}

	if config.Schema == nil {
		panic("generic buffer must be instantiated with schema or concrete type.")
	}

	buf := &GenericBuffer[T]{
		base: Buffer{config: config},
	}
	buf.base.configure(config.Schema)
	buf.write = bufferFuncOf[T](t, config.Schema)
	return buf
}

func typeOf[T any]() reflect.Type {
	var v T
	return reflect.TypeOf(v)
}

type bufferFunc[T any] func(*GenericBuffer[T], []T) (int, error)

func bufferFuncOf[T any](t reflect.Type, schema *Schema) bufferFunc[T] {
	if t == nil {
		return (*GenericBuffer[T]).writeRows
	}
	switch t.Kind() {
	case reflect.Interface, reflect.Map:
		return (*GenericBuffer[T]).writeRows

	case reflect.Struct:
		return makeBufferFunc[T](t, schema)

	case reflect.Pointer:
		if e := t.Elem(); e.Kind() == reflect.Struct {
			return makeBufferFunc[T](t, schema)
		}
	}
	panic("cannot create buffer for values of type " + t.String())
}

func makeBufferFunc[T any](t reflect.Type, schema *Schema) bufferFunc[T] {
	writeRows := writeRowsFuncOf(t, schema, nil, nil)
	return func(buf *GenericBuffer[T], rows []T) (n int, err error) {
		writeRows(buf.base.columns, columnLevels{}, makeArrayFromSlice(rows))
		return len(rows), nil
	}
}

func (buf *GenericBuffer[T]) Size() int64 {
	return buf.base.Size()
}

func (buf *GenericBuffer[T]) NumRows() int64 {
	return buf.base.NumRows()
}

func (buf *GenericBuffer[T]) ColumnChunks() []ColumnChunk {
	return buf.base.ColumnChunks()
}

func (buf *GenericBuffer[T]) ColumnBuffers() []ColumnBuffer {
	return buf.base.ColumnBuffers()
}

// SortingColumns returns the sorting columns that the buffer's rows are ordered
// by. See Buffer.SortingColumns.
func (buf *GenericBuffer[T]) SortingColumns() []SortingColumn {
	return buf.base.SortingColumns()
}

func (buf *GenericBuffer[T]) Len() int {
	return buf.base.Len()
}

func (buf *GenericBuffer[T]) Less(i, j int) bool {
	return buf.base.Less(i, j)
}

func (buf *GenericBuffer[T]) Swap(i, j int) {
	buf.base.Swap(i, j)
}

func (buf *GenericBuffer[T]) Reset() {
	buf.base.Reset()
}

func (buf *GenericBuffer[T]) Write(rows []T) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	n, err := buf.write(buf, rows)
	if err != nil {
		buf.base.order.invalidate()
		return n, err
	}
	if n > 0 && buf.base.order.checked {
		buf.base.order.invalidate()
	}
	return n, nil
}

func (buf *GenericBuffer[T]) WriteRows(rows []Row) (int, error) {
	return buf.base.WriteRows(rows)
}

func (buf *GenericBuffer[T]) WriteRowGroup(rowGroup RowGroup) (int64, error) {
	return buf.base.WriteRowGroup(rowGroup)
}

func (buf *GenericBuffer[T]) Rows() Rows {
	return buf.base.Rows()
}

// chunkTransparentRowGroup marks GenericBuffer as safe for the chunk-level
// write fast paths, for the same reasons as Buffer.
func (buf *GenericBuffer[T]) chunkTransparentRowGroup() {}

func (buf *GenericBuffer[T]) Schema() *Schema {
	return buf.base.Schema()
}

func (buf *GenericBuffer[T]) writeRows(rows []T) (int, error) {
	if cap(buf.base.rowbuf) < len(rows) {
		buf.base.rowbuf = make([]Row, len(rows))
	} else {
		buf.base.rowbuf = buf.base.rowbuf[:len(rows)]
	}
	defer clearRows(buf.base.rowbuf)

	schema := buf.base.Schema()
	for i := range rows {
		buf.base.rowbuf[i] = schema.Deconstruct(buf.base.rowbuf[i], &rows[i])
	}

	return buf.base.WriteRows(buf.base.rowbuf)
}

var (
	_ RowGroup       = (*GenericBuffer[any])(nil)
	_ RowGroupWriter = (*GenericBuffer[any])(nil)
	_ sort.Interface = (*GenericBuffer[any])(nil)

	_ RowGroup       = (*GenericBuffer[struct{}])(nil)
	_ RowGroupWriter = (*GenericBuffer[struct{}])(nil)
	_ sort.Interface = (*GenericBuffer[struct{}])(nil)

	_ RowGroup       = (*GenericBuffer[map[struct{}]struct{}])(nil)
	_ RowGroupWriter = (*GenericBuffer[map[struct{}]struct{}])(nil)
	_ sort.Interface = (*GenericBuffer[map[struct{}]struct{}])(nil)
)

// Buffer represents an in-memory group of parquet rows.
//
// The main purpose of the Buffer type is to provide a way to sort rows before
// writing them to a parquet file. Buffer implements sort.Interface as a way
// to support reordering the rows that have been written to it.
type Buffer struct {
	config  *RowGroupConfig
	schema  *Schema
	rowbuf  []Row
	colbuf  [][]Value
	chunks  []ColumnChunk
	columns []ColumnBuffer
	sorted  []ColumnBuffer
	order   rowOrder
}

// NewBuffer constructs a new buffer, using the given list of buffer options
// to configure the buffer returned by the function.
//
// The function panics if the buffer configuration is invalid. Programs that
// cannot guarantee the validity of the options passed to NewBuffer should
// construct the buffer configuration independently prior to calling this
// function:
//
//	config, err := parquet.NewRowGroupConfig(options...)
//	if err != nil {
//		// handle the configuration error
//		...
//	} else {
//		// this call to create a buffer is guaranteed not to panic
//		buffer := parquet.NewBuffer(config)
//		...
//	}
func NewBuffer(options ...RowGroupOption) *Buffer {
	config, err := NewRowGroupConfig(options...)
	if err != nil {
		panic(err)
	}
	buf := &Buffer{
		config: config,
	}
	if config.Schema != nil {
		buf.configure(config.Schema)
	}
	return buf
}

// configure sets up the buffer's columns based on the provided schema.
// It also prepares the internal sorting logic by using only the requested sorting columns
// (from buf.config.Sorting.SortingColumns) that are actually found within the schema,
// preserving the requested order but ignoring missing columns.
func (buf *Buffer) configure(schema *Schema) {
	if schema == nil {
		return
	}
	sortingColumns := buf.config.Sorting.SortingColumns
	buf.sorted = make([]ColumnBuffer, len(sortingColumns))

	forEachLeafColumnOf(schema, func(leaf leafColumn) {
		nullOrdering := nullsGoLast
		columnIndex := int(leaf.columnIndex)
		columnType := leaf.node.Type()
		bufferCap := buf.config.ColumnBufferCapacity
		dictionary := (Dictionary)(nil)
		encoding := encodingOf(leaf.node, nil)

		if isDictionaryEncoding(encoding) {
			estimatedDictBufferSize := columnType.EstimateSize(bufferCap)
			dictBuffer := columnType.NewValues(
				make([]byte, 0, estimatedDictBufferSize),
				nil,
			)
			dictionary = columnType.NewDictionary(columnIndex, 0, dictBuffer)
			columnType = dictionary.Type()
		}

		sortingIndex := searchSortingColumn(sortingColumns, leaf.path)
		if sortingIndex < len(sortingColumns) {
			sortingColumn := sortingColumns[sortingIndex]
			// reversedColumnBuffer inverts Less for optional and repeated
			// leaves, which also flips null ordering. Compensate first so
			// Descending keeps the configured NullsFirst placement.
			if sortingColumn.NullsFirst() != sortingColumn.Descending() {
				nullOrdering = nullsGoFirst
			}
		}

		column := columnType.NewColumnBuffer(columnIndex, bufferCap)
		switch {
		case leaf.maxRepetitionLevel > 0:
			column = newRepeatedColumnBuffer(column, leaf.maxRepetitionLevel, leaf.maxDefinitionLevel, nullOrdering)
		case leaf.maxDefinitionLevel > 0:
			column = newOptionalColumnBuffer(column, leaf.maxDefinitionLevel, nullOrdering)
		}
		buf.columns = append(buf.columns, column)

		if sortingIndex < len(sortingColumns) {
			if sortingColumns[sortingIndex].Descending() {
				column = &reversedColumnBuffer{column}
			}
			buf.sorted[sortingIndex] = column
		}
	})

	buf.sorted = slices.DeleteFunc(buf.sorted, func(cb ColumnBuffer) bool { return cb == nil })

	buf.schema = schema
	buf.rowbuf = make([]Row, 0, 1)
	buf.colbuf = make([][]Value, len(buf.columns))
	buf.chunks = make([]ColumnChunk, len(buf.columns))

	for i, column := range buf.columns {
		buf.chunks[i] = column
	}
}

// Size returns the estimated size of the buffer in memory (in bytes).
func (buf *Buffer) Size() int64 {
	size := int64(0)
	for _, col := range buf.columns {
		size += col.Size()
	}
	return size
}

// NumRows returns the number of rows written to the buffer.
func (buf *Buffer) NumRows() int64 { return int64(buf.Len()) }

// ColumnChunks returns the buffer columns.
func (buf *Buffer) ColumnChunks() []ColumnChunk { return buf.chunks }

// ColumnBuffers returns the buffer columns.
//
// This method is similar to ColumnChunks, but returns a list of ColumnBuffer
// instead of a list of ColumnChunk (the latter being read-only); calling
// ColumnBuffers or ColumnChunks with the same index returns the same underlying
// objects, but with different types, which removes the need for making a type
// assertion if the program needed to write directly to the column buffers.
// The presence of the ColumnChunks method is still required to satisfy the
// RowGroup interface.
func (buf *Buffer) ColumnBuffers() []ColumnBuffer { return buf.columns }

// Schema returns the schema of the buffer.
//
// The schema is either configured by passing a Schema in the option list when
// constructing the buffer, or lazily discovered when the first row is written.
func (buf *Buffer) Schema() *Schema { return buf.schema }

// SortingColumns returns the sorting columns that the rows in the buffer are
// ordered by.
//
// The order is configured with SortingColumns when the buffer is created. The
// configured columns are reported when the buffer is empty, holds a single
// row, or its rows are in that order, including when they were written that
// way and when sort.Sort or sort.Stable ordered them. The check runs on the
// first call after a mutation and is remembered until the buffer changes.
// Rows that are not in the configured order produce no sorting columns, so
// writers and merges do not describe them as sorted. Values written through
// ColumnBuffers are not tracked.
func (buf *Buffer) SortingColumns() []SortingColumn {
	cols := buf.config.Sorting.SortingColumns
	if len(cols) == 0 {
		return nil
	}
	if buf.length() <= 1 {
		return cols
	}
	if !buf.order.observe(buf) {
		return nil
	}
	return cols
}

// Len returns the number of rows written to the buffer.
func (buf *Buffer) Len() int { return buf.length() }

func (buf *Buffer) length() int {
	if len(buf.columns) == 0 {
		return 0
	}
	// All columns have the same number of rows.
	return buf.columns[0].Len()
}

// Less returns true if row[i] < row[j] in the buffer.
func (buf *Buffer) Less(i, j int) bool {
	for _, col := range buf.sorted {
		switch {
		case col.Less(i, j):
			return true
		case col.Less(j, i):
			return false
		}
	}
	return false
}

// Swap exchanges the rows at indexes i and j.
func (buf *Buffer) Swap(i, j int) {
	if i != j && buf.order.checked {
		buf.order.invalidate()
	}
	for _, col := range buf.columns {
		col.Swap(i, j)
	}
}

// Reset clears the content of the buffer, allowing it to be reused.
func (buf *Buffer) Reset() {
	for _, col := range buf.columns {
		col.Reset()
	}
	buf.order.invalidate()
}

// Write writes a row held in a Go value to the buffer.
func (buf *Buffer) Write(row any) error {
	if buf.schema == nil {
		buf.configure(SchemaOf(row))
	}

	buf.rowbuf = buf.rowbuf[:1]
	defer clearRows(buf.rowbuf)

	buf.rowbuf[0] = buf.schema.Deconstruct(buf.rowbuf[0], row)
	_, err := buf.WriteRows(buf.rowbuf)
	return err
}

// WriteRows writes parquet rows to the buffer.
func (buf *Buffer) WriteRows(rows []Row) (int, error) {
	defer func() {
		for i, colbuf := range buf.colbuf {
			clearValues(colbuf)
			buf.colbuf[i] = colbuf[:0]
		}
	}()

	if buf.schema == nil {
		return 0, ErrRowGroupSchemaMissing
	}

	for _, row := range rows {
		for _, value := range row {
			columnIndex := value.Column()
			buf.colbuf[columnIndex] = append(buf.colbuf[columnIndex], value)
		}
	}

	for columnIndex, values := range buf.colbuf {
		if _, err := buf.columns[columnIndex].WriteValues(values); err != nil {
			// TODO: an error at this stage will leave the buffer in an invalid
			// state since the row was partially written. Applications are not
			// expected to continue using the buffer after getting an error,
			// maybe we can enforce it?
			buf.order.invalidate()
			return 0, err
		}
	}

	if len(rows) > 0 && buf.order.checked {
		buf.order.invalidate()
	}
	return len(rows), nil
}

// WriteRowGroup satisfies the RowGroupWriter interface.
func (buf *Buffer) WriteRowGroup(rowGroup RowGroup) (int64, error) {
	rowGroupSchema := rowGroup.Schema()
	switch {
	case rowGroupSchema == nil:
		return 0, ErrRowGroupSchemaMissing
	case buf.schema == nil:
		buf.configure(rowGroupSchema)
	case !EqualNodes(buf.schema, rowGroupSchema):
		return 0, ErrRowGroupSchemaMismatch
	}
	// The buffer keeps its configured columns even when SortingColumns withholds
	// them because the rows are not in order yet. The source still has to be
	// sorted by at least those columns.
	configured := buf.config.Sorting.SortingColumns
	if !sortingColumnsHavePrefix(rowGroup.SortingColumns(), configured) {
		return 0, ErrRowGroupSortingColumnsMismatch
	}
	n := buf.NumRows()
	r := rowGroup.Rows()
	defer r.Close()
	_, err := CopyRows(bufferWriter{buf}, r)
	// A copy that writes nothing, including a failed one, does not change
	// the rows or their order.
	if buf.NumRows() == n {
		return 0, err
	}
	// Do not trust the source's sorting columns. The next SortingColumns
	// call checks the rows that were actually copied.
	buf.order.invalidate()
	return buf.NumRows() - n, err
}

// Rows returns a reader exposing the current content of the buffer.
//
// The buffer and the returned reader share memory. Mutating the buffer
// concurrently to reading rows may result in non-deterministic behavior.
func (buf *Buffer) Rows() Rows { return NewRowGroupRowReader(buf) }

// chunkTransparentRowGroup marks Buffer as safe for the chunk-level write fast
// paths: its Rows() reads the column buffers in order, and sorting reorders all
// columns together, so column-wise reads preserve row order.
func (buf *Buffer) chunkTransparentRowGroup() {}

// bufferWriter is an adapter for Buffer which implements both RowWriter and
// PageWriter to enable optimizations in CopyRows for types that support writing
// rows by copying whole pages instead of calling WriteRow repeatedly.
type bufferWriter struct{ buf *Buffer }

func (w bufferWriter) WriteRows(rows []Row) (int, error) {
	return w.buf.WriteRows(rows)
}

func (w bufferWriter) WriteValues(values []Value) (int, error) {
	return w.buf.columns[values[0].Column()].WriteValues(values)
}

func (w bufferWriter) WritePage(page Page) (int64, error) {
	return CopyValues(w.buf.columns[page.Column()], page.Values())
}

var (
	_ RowGroup       = (*Buffer)(nil)
	_ RowGroupWriter = (*Buffer)(nil)
	_ sort.Interface = (*Buffer)(nil)

	_ RowWriter   = (*bufferWriter)(nil)
	_ PageWriter  = (*bufferWriter)(nil)
	_ ValueWriter = (*bufferWriter)(nil)
)

// rowOrder caches whether a buffer's rows follow its configured sorting
// columns. Empty and single-row buffers are ordered without this flag.
//
// checked is false after a mutation, and observe fills it with one
// sort.IsSorted pass. Later reads reuse that answer until the next mutation.
type rowOrder struct {
	checked bool
	sorted  bool
}

func (o *rowOrder) invalidate() {
	if o.checked || o.sorted {
		o.checked = false
		o.sorted = false
	}
}

func (o *rowOrder) observe(data sort.Interface) bool {
	if !o.checked {
		o.sorted = sort.IsSorted(data)
		o.checked = true
	}
	return o.sorted
}

type buffer[T memory.Datum] struct {
	data     memory.SliceBuffer[T]
	refc     atomic.Int32
	detached atomic.Bool
	pool     *bufferPool[T]
	stack    []byte
	id       uint64
}

func newBuffer[T memory.Datum](data []T) *buffer[T] {
	b := &buffer[T]{data: memory.SliceBufferFrom(data)}
	b.refc.Store(1)
	return b
}

func (b *buffer[T]) reset() {
	b.data.Resize(0)
}

func (b *buffer[T]) ref() {
	if b.refc.Add(1) <= 1 {
		panic("BUG: buffer reference count overflow")
	}
}

func (b *buffer[T]) unref() {
	switch refc := b.refc.Add(-1); {
	case refc < 0:
		panic("BUG: buffer reference count underflow")
	case refc == 0:
		if b.detached.Load() {
			return
		}
		b.data.Reset()
		if b.pool != nil {
			b.pool.put(b)
		}
	}
}

func monitorBufferRelease[T memory.Datum](b *buffer[T]) {
	if rc := b.refc.Load(); rc != 0 {
		log.Printf("PARQUETGODEBUG: buffer[%d] garbage collected with non-zero reference count (rc=%d)\n%s", b.id, rc, string(b.stack))
	}
}

type bufferPool[T memory.Datum] struct {
	pool memory.Pool[buffer[T]]
}

var bufferIDCounter atomic.Uint64

func (p *bufferPool[T]) get(size int) (*buffer[T], error) {
	b := p.pool.Get(
		func() *buffer[T] {
			b := &buffer[T]{pool: p}
			if debug.TRACEBUF > 0 {
				b.stack = make([]byte, 4096)
				runtime.SetFinalizer(b, monitorBufferRelease[T])
			}
			return b
		},
		func(*buffer[T]) {},
	)

	if debug.TRACEBUF > 0 {
		b.id = bufferIDCounter.Add(1)
		b.stack = b.stack[:runtime.Stack(b.stack[:cap(b.stack)], false)]
	}

	if err := b.data.TryResize(size); err != nil {
		// The buffer was never handed out. Return it so a rejected size does
		// not leak the wrapper, and do not slice with a wrapped length.
		p.put(b)
		return nil, err
	}
	b.refc.Store(1)
	return b, nil
}

func (p *bufferPool[T]) put(b *buffer[T]) {
	if b.pool != p {
		panic("BUG: buffer returned to a different pool than the one it was allocated from")
	}
	if b.detached.Load() {
		panic("BUG: detached buffer returned to pool")
	}
	if b.refc.Load() != 0 {
		panic("BUG: buffer returned to pool with a non-zero reference count")
	}
	p.pool.Put(b)
}

var (
	buffers bufferPool[byte]
	indexes bufferPool[int32]
	offsets bufferPool[uint32]
)

type bufferedPage struct {
	Page
	offsets          *buffer[uint32]
	values           *buffer[byte]
	dictOffsets      *buffer[uint32]
	dictValues       *buffer[byte]
	repetitionLevels *buffer[byte]
	definitionLevels *buffer[byte]
}

func newBufferedPage(page Page, offsets *buffer[uint32], values *buffer[byte], definitionLevels, repetitionLevels *buffer[byte]) *bufferedPage {
	p := &bufferedPage{
		Page:             page,
		offsets:          offsets,
		values:           values,
		definitionLevels: definitionLevels,
		repetitionLevels: repetitionLevels,
	}
	bufferRef(offsets)
	bufferRef(values)
	bufferRef(definitionLevels)
	bufferRef(repetitionLevels)
	return p
}

func (p *bufferedPage) retainDictionary(offsets *buffer[uint32], values *buffer[byte]) {
	p.dictOffsets = offsets
	p.dictValues = values
	bufferRef(offsets)
	bufferRef(values)
}

func (p *bufferedPage) detachDictionaryValues() {
	if p.dictValues != nil {
		switch p.Page.Type().Kind() {
		case ByteArray, FixedLenByteArray:
			bufferDetach(p.dictValues)
		}
	}
}

func (p *bufferedPage) Type() Type {
	bufferDetach(p.dictValues)
	bufferDetach(p.dictOffsets)
	return p.Page.Type()
}

func (p *bufferedPage) Dictionary() Dictionary {
	bufferDetach(p.dictValues)
	bufferDetach(p.dictOffsets)
	return p.Page.Dictionary()
}

func (p *bufferedPage) Bounds() (min, max Value, ok bool) {
	p.detachDictionaryValues()
	return p.Page.Bounds()
}

func (p *bufferedPage) Values() ValueReader {
	p.detachDictionaryValues()
	return p.Page.Values()
}

func (p *bufferedPage) Slice(i, j int64) Page {
	s := newBufferedPage(
		p.Page.Slice(i, j),
		p.offsets,
		p.values,
		p.definitionLevels,
		p.repetitionLevels,
	)
	s.retainDictionary(p.dictOffsets, p.dictValues)
	return s
}

func (p *bufferedPage) Retain() {
	Retain(p.Page)
	bufferRef(p.offsets)
	bufferRef(p.values)
	bufferRef(p.dictOffsets)
	bufferRef(p.dictValues)
	bufferRef(p.definitionLevels)
	bufferRef(p.repetitionLevels)
}

func (p *bufferedPage) Release() {
	Release(p.Page)
	bufferUnref(p.offsets)
	bufferUnref(p.values)
	bufferUnref(p.dictOffsets)
	bufferUnref(p.dictValues)
	bufferUnref(p.definitionLevels)
	bufferUnref(p.repetitionLevels)
}

// ReleaseAndDetachValues releases all underlying buffers except those backing byte-array contents. This
// allows row and values read from the buffer to continue to be valid, instead relying
// on the garbage collector after it is no longer needed.
func (p *bufferedPage) ReleaseAndDetachValues() {
	if p.Page.Dictionary() != nil {
		// On dictionary-encoded pages, p.values holds only int32 indexes while
		// returned byte-array values point into p.dictValues.
		bufferDetach(p.dictValues)
	} else {
		bufferDetach(p.values)
	}
	p.Release()
}

func bufferDetach[T memory.Datum](buf *buffer[T]) {
	if buf != nil && !buf.detached.Load() {
		buf.detached.Store(true)
	}
}

func bufferRef[T memory.Datum](buf *buffer[T]) {
	if buf != nil {
		buf.ref()
	}
}

func bufferUnref[T memory.Datum](buf *buffer[T]) {
	if buf != nil {
		buf.unref()
	}
}

// Retain is a helper function to increment the reference counter of pages
// backed by memory which can be granularly managed by the application.
//
// Usage of this function is optional and with Release, is intended to allow
// finer grain memory management in the application. Most programs should be
// able to rely on automated memory management provided by the Go garbage
// collector instead.
//
// The function should be called when a page lifetime is about to be shared
// between multiple goroutines or layers of an application, and the program
// wants to express "sharing ownership" of the page.
//
// Calling this function on pages that do not embed a reference counter does
// nothing.
func Retain(page Page) {
	if p, _ := page.(retainable); p != nil {
		p.Retain()
	}
}

// Release is a helper function to decrement the reference counter of pages
// backed by memory which can be granularly managed by the application.
//
// Usage of this is optional and with Retain, is intended to allow finer grained
// memory management in the application, at the expense of potentially causing
// panics if the page is used after its reference count has reached zero. Most
// programs should be able to rely on automated memory management provided by
// the Go garbage collector instead.
//
// The function should be called to return a page to the internal buffer pool,
// when a goroutine "releases ownership" it acquired either by being the single
// owner (e.g. capturing the return value from a ReadPage call) or having gotten
// shared ownership by calling Retain.
//
// Calling this function on pages that do not embed a reference counter does
// nothing.
func Release(page Page) {
	if p, _ := page.(releasable); p != nil {
		p.Release()
	}
}

// releaseAndDetachValues is an optional granular memory management method like Release,
// that releases ownership of the page and potentially allows its underlying buffers
// to be reused for new pages acquired from ReadPage.  However this method makes the
// additional guarantee that string and byte array values read from the page will
// continue to be valid past the page lifetime.  Page-specific implementations do this
// by reusing what buffers they can, while not invaliding the string and byte array values.
// Those are relinquished to the garbage collector and cleaned up when no longer referenced
// by the calling application.
//
// Usage of this is optional and follows the guidelines as Release.
//
// Calling this function on pages that do not embed a reference counter does nothing.
func releaseAndDetachValues(page Page) {
	if p, _ := page.(detachable); p != nil {
		p.ReleaseAndDetachValues()
	}
}

// pageValues returns a ValueReader for page without detaching pooled
// dictionary buffers. Callers must ensure no returned Value outlives the
// page's Release.
func pageValues(page Page) ValueReader {
	switch p := page.(type) {
	case *bufferedPage:
		return p.Page.Values()
	case *convertedPage:
		return &convertedValueReader{
			reader:            pageValues(p.page),
			targetColumnIndex: p.targetColumnIndex,
		}
	default:
		return page.Values()
	}
}

func pageDictionary(page Page) Dictionary {
	for {
		switch p := page.(type) {
		case *bufferedPage:
			return p.Page.Dictionary()
		case *convertedPage:
			page = p.page
		default:
			return page.Dictionary()
		}
	}
}

type retainable interface {
	Retain()
}

type releasable interface {
	Release()
}

type detachable interface {
	ReleaseAndDetachValues()
}

var (
	_ retainable = (*bufferedPage)(nil)
	_ releasable = (*bufferedPage)(nil)
	_ detachable = (*bufferedPage)(nil)
)
