package parquet

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"

	"github.com/parquet-go/bitpack/unsafecast"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/memory"
)

// Column represents a column in a parquet file.
//
// Methods of Column values are safe to call concurrently from multiple
// goroutines.
//
// Column instances satisfy the Node interface.
type Column struct {
	typ         Type
	file        *File
	schema      *format.SchemaElement
	order       *format.ColumnOrder
	path        columnPath
	fields      []Field
	columns     []*Column
	chunks      []*format.ColumnChunk
	columnIndex []*format.ColumnIndex
	offsetIndex []*format.OffsetIndex
	encoding    encoding.Encoding
	compression compress.Codec

	depth              byte
	maxRepetitionLevel byte
	maxDefinitionLevel byte
	index              uint16
	ignoreOrder        bool // not safe for type-defined row sorting or copying to a writer
}

// Type returns the type of the column.
//
// The returned value is unspecified if c is not a leaf column.
func (c *Column) Type() Type { return c.typ }

func (c *Column) usesInt96TimestampOrder() bool {
	if c.order == nil {
		return false
	}
	_, ok := c.order.Value.(*format.Int96TimestampOrder)
	return ok
}

func (c *Column) usesIEEE754TotalOrder() bool {
	if c.order == nil {
		return false
	}
	_, ok := c.order.Value.(*format.IEEE754TotalOrder)
	return ok
}

func (c *Column) supportsBounds() bool {
	return !c.ignoreOrder || c.usesInt96TimestampOrder() || c.usesIEEE754TotalOrder()
}

// Optional returns true if the column is optional.
func (c *Column) Optional() bool { return schemaRepetitionTypeOf(c.schema) == format.Optional }

// Repeated returns true if the column may repeat.
func (c *Column) Repeated() bool { return schemaRepetitionTypeOf(c.schema) == format.Repeated }

// Required returns true if the column is required.
func (c *Column) Required() bool { return schemaRepetitionTypeOf(c.schema) == format.Required }

// Leaf returns true if c is a leaf column.
func (c *Column) Leaf() bool { return isLeafSchemaElement(c.schema) }

// Fields returns the list of fields on the column.
func (c *Column) Fields() []Field { return c.fields }

// Encoding returns the encodings used by this column.
func (c *Column) Encoding() encoding.Encoding { return c.encoding }

// Compression returns the compression codecs used by this column.
func (c *Column) Compression() compress.Codec { return c.compression }

// Path of the column in the parquet schema.
func (c *Column) Path() []string { return c.path[1:] }

// Name returns the column name.
func (c *Column) Name() string { return c.schema.Name }

// ID returns column field id
func (c *Column) ID() int { return int(c.schema.FieldID) }

// Columns returns the list of child columns.
//
// The method returns the same slice across multiple calls, the program must
// treat it as a read-only value.
func (c *Column) Columns() []*Column { return c.columns }

// Column returns the child column matching the given name.
func (c *Column) Column(name string) *Column {
	for _, child := range c.columns {
		if child.Name() == name {
			return child
		}
	}
	return nil
}

// Pages returns a reader exposing all pages in this column, across row groups.
func (c *Column) Pages() Pages {
	if c.file == nil {
		return emptyPages{}
	}
	return c.PagesFrom(c.file.reader)
}

func (c *Column) PagesFrom(reader io.ReaderAt) Pages {
	if c.index == math.MaxUint16 || c.file == nil {
		return emptyPages{}
	}
	r := &columnPages{
		pages: make([]FilePages, len(c.file.rowGroups)),
	}
	for i := range r.pages {
		r.pages[i].init(c.file.rowGroups[i].(*FileRowGroup).columns[c.index].(*FileColumnChunk), reader)
	}
	return r
}

type columnPages struct {
	pages []FilePages
	index int
}

func (c *columnPages) ReadPage() (Page, error) {
	for {
		if c.index >= len(c.pages) {
			return nil, io.EOF
		}
		p, err := c.pages[c.index].ReadPage()
		if err == nil || err != io.EOF {
			return p, err
		}
		c.index++
	}
}

func (c *columnPages) SeekToRow(rowIndex int64) error {
	c.index = 0

	for c.index < len(c.pages) && c.pages[c.index].chunk.rowGroup.NumRows < rowIndex {
		rowIndex -= c.pages[c.index].chunk.rowGroup.NumRows
		c.index++
	}

	if c.index < len(c.pages) {
		if err := c.pages[c.index].SeekToRow(rowIndex); err != nil {
			return err
		}
		for i := c.index + 1; i < len(c.pages); i++ {
			p := &c.pages[i]
			if err := p.SeekToRow(0); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *columnPages) Close() error {
	var lastErr error

	for i := range c.pages {
		if err := c.pages[i].Close(); err != nil {
			lastErr = err
		}
	}

	c.pages = nil
	c.index = 0
	return lastErr
}

// Depth returns the position of the column relative to the root.
func (c *Column) Depth() int { return int(c.depth) }

// MaxRepetitionLevel returns the maximum value of repetition levels on this
// column.
func (c *Column) MaxRepetitionLevel() int { return int(c.maxRepetitionLevel) }

// MaxDefinitionLevel returns the maximum value of definition levels on this
// column.
func (c *Column) MaxDefinitionLevel() int { return int(c.maxDefinitionLevel) }

// Index returns the position of the column in a row. Only leaf columns have a
// column index, the method returns -1 when called on non-leaf columns.
func (c *Column) Index() int {
	if c.index == math.MaxUint16 {
		return -1
	}
	return int(c.index)
}

// GoType returns the Go type that best represents the parquet column.
func (c *Column) GoType() reflect.Type { return goTypeOf(c) }

// Value returns the sub-value in base for the child column at the given
// index.
func (c *Column) Value(base reflect.Value) reflect.Value {
	if base.Kind() != reflect.Map {
		field := groupField{name: c.schema.Name}
		return field.Value(base)
	}
	return base.MapIndex(reflect.ValueOf(&c.schema.Name).Elem())
}

// String returns a human-readable string representation of the column.
func (c *Column) String() string { return c.path.String() + ": " + sprint(c.Name(), c) }

func (c *Column) forEachLeaf(do func(*Column)) {
	if isLeafSchemaElement(c.schema) {
		do(c)
	} else {
		for _, child := range c.columns {
			child.forEachLeaf(do)
		}
	}
}

func openColumns(file *File, metadata *format.FileMetaData, columnIndexes []format.ColumnIndex, offsetIndexes []format.OffsetIndex) (*Column, error) {
	return openColumnsWithCodecs(file, file.compressionCodecs(), metadata, columnIndexes, offsetIndexes)
}

// openColumnsWithCodecs is openColumns with the codecs the leaf columns are
// given: each replaces the default codec of its kind (see
// FileCompressionCodecs). It lets a column tree opened without its file
// still use the file's codecs.
func openColumnsWithCodecs(file *File, codecs []compress.Codec, metadata *format.FileMetaData, columnIndexes []format.ColumnIndex, offsetIndexes []format.OffsetIndex) (*Column, error) {
	cl := columnLoader{codecs: codecs}
	if err := cl.reserve(metadata, columnIndexes, offsetIndexes); err != nil {
		return nil, err
	}

	c, err := cl.open(file, metadata, columnIndexes, offsetIndexes, nil)
	if err != nil {
		return nil, err
	}

	// Validate that there aren't extra entries in the row group columns,
	// which would otherwise indicate that there are dangling data pages
	// in the file.
	for index, rowGroup := range metadata.RowGroups {
		if cl.rowGroupColumnIndex != len(rowGroup.Columns) {
			return nil, fmt.Errorf("row group at index %d contains %d columns but %d were referenced by the column schemas",
				index, len(rowGroup.Columns), cl.rowGroupColumnIndex)
		}
	}

	_, err = c.setLevels(0, 0, 0, 0)
	return c, err
}

func (c *Column) setLevels(depth, repetition, definition, index int) (int, error) {
	if depth > MaxColumnDepth {
		return -1, fmt.Errorf("cannot represent parquet columns with more than %d nested levels: %s", MaxColumnDepth, c.path)
	}
	if index > MaxColumnIndex {
		return -1, fmt.Errorf("cannot represent parquet rows with more than %d columns: %s", MaxColumnIndex, c.path)
	}
	if repetition > MaxRepetitionLevel {
		return -1, fmt.Errorf("cannot represent parquet columns with more than %d repetition levels: %s", MaxRepetitionLevel, c.path)
	}
	if definition > MaxDefinitionLevel {
		return -1, fmt.Errorf("cannot represent parquet columns with more than %d definition levels: %s", MaxDefinitionLevel, c.path)
	}

	// Only non-root columns have a well defined repetition_type
	if depth > 0 {
		switch schemaRepetitionTypeOf(c.schema) {
		case format.Optional:
			definition++
		case format.Repeated:
			repetition++
			definition++
		}
	}

	c.depth = byte(depth)
	c.maxRepetitionLevel = byte(repetition)
	c.maxDefinitionLevel = byte(definition)
	depth++

	// Only leaf columns get a column index.
	if isLeafSchemaElement(c.schema) {
		c.index = uint16(index)
		index++
	} else {
		// Groups (including empty groups) don't get a column index
		c.index = math.MaxUint16
	}

	var err error
	for _, child := range c.columns {
		if index, err = child.setLevels(depth, repetition, definition, index); err != nil {
			return -1, err
		}
	}
	return index, nil
}

type columnLoader struct {
	schemaIndex         int
	columnOrderIndex    int
	rowGroupColumnIndex int

	// codecs replace the default compression codecs of their kinds.
	codecs []compress.Codec

	// The shape of the column tree is fully determined by the schema, so its
	// parts are allocated once here and handed out in slices as the tree is
	// built. A file with C schema elements, L of them leaves, and R row groups
	// used to cost C + 2*(C-1) + 3*L allocations; it now costs six.
	columns     []Column
	children    []*Column
	fields      []Field
	chunks      []*format.ColumnChunk
	columnIndex []*format.ColumnIndex
	offsetIndex []*format.OffsetIndex
	// paths backs every column's path. A column's path is its parent's path
	// plus its own name, so the segments across the whole tree sum to a size
	// the schema determines up front.
	paths []string
}

func (cl *columnLoader) reserve(metadata *format.FileMetaData, columnIndexes []format.ColumnIndex, offsetIndexes []format.OffsetIndex) error {
	numColumns := len(metadata.Schema)
	if numColumns == 0 {
		return nil
	}
	// Walk the schema in its depth-first order to count leaves and to sum the
	// path lengths: a node at depth d has a path of d+1 names, and remaining
	// tracks how many children are still open at each ancestor level, so its
	// length is the current depth.
	numLeaves := 0
	pathSegments := 0
	// remaining tracks the open-children counts per ancestor level; its cap
	// keeps the common shallow schema on the stack, a deeper one grows to heap.
	remaining := make([]int32, 0, 16)
	for i := range metadata.Schema {
		// remaining's length is the current depth, matching setLevels. A linear
		// chain of depth D sums D*(D+1)/2 path segments, so rejecting here
		// keeps a too-deep schema from allocating that quadratic slab.
		if len(remaining) > MaxColumnDepth {
			return fmt.Errorf("cannot represent parquet columns with more than %d nested levels: %s", MaxColumnDepth, metadata.Schema[i].Name)
		}
		pathSegments += len(remaining) + 1
		if isLeafSchemaElement(&metadata.Schema[i]) {
			numLeaves++
			if numLeaves > MaxColumnIndex+1 {
				return fmt.Errorf("cannot represent parquet rows with more than %d columns: %s", MaxColumnIndex, metadata.Schema[i].Name)
			}
		}
		if n := metadata.Schema[i].NumChildren; n.Valid && n.V > 0 {
			remaining = append(remaining, n.V)
		} else {
			// A leaf closes itself and any ancestors whose last child it was.
			for len(remaining) > 0 {
				remaining[len(remaining)-1]--
				if remaining[len(remaining)-1] > 0 {
					break
				}
				remaining = remaining[:len(remaining)-1]
			}
		}
	}
	numRowGroups := len(metadata.RowGroups)
	if numLeaves > 0 && numRowGroups > math.MaxInt/numLeaves {
		return fmt.Errorf("cannot reserve column chunks for %d leaves across %d row groups", numLeaves, numRowGroups)
	}

	cl.columns = make([]Column, numColumns)
	// Every column but the root is a child of exactly one group, and appears
	// once in that group's fields.
	cl.children = make([]*Column, numColumns-1)
	cl.fields = make([]Field, numColumns-1)
	cl.paths = make([]string, pathSegments)

	if n := numLeaves * numRowGroups; n > 0 {
		cl.chunks = make([]*format.ColumnChunk, n)
		if len(columnIndexes) > 0 {
			cl.columnIndex = make([]*format.ColumnIndex, n)
		}
		if len(offsetIndexes) > 0 {
			cl.offsetIndex = make([]*format.OffsetIndex, n)
		}
	}
	return nil
}

// allocate cuts the first n elements off the front of the slab and returns them
// with their capacity clamped, so that appending to the result cannot reach into
// the rest of the slab.
//
// The caller must have reserved room for n, and n must not be negative: a
// negative n or a slab shorter than n panics. Every slab is sized from the
// schema, and the only value the schema does not bound is a group's
// NumChildren, which open rejects when it is negative or larger than the
// children slab before allocating from it.
func allocate[T any](slab *[]T, n int) []T {
	taken := (*slab)[:n:n]
	*slab = (*slab)[n:]
	return taken
}

func (cl *columnLoader) open(file *File, metadata *format.FileMetaData, columnIndexes []format.ColumnIndex, offsetIndexes []format.OffsetIndex, path []string) (*Column, error) {
	if cl.schemaIndex >= len(cl.columns) {
		return nil, fmt.Errorf("column schema index %d is out of range: %d >= %d",
			cl.schemaIndex, cl.schemaIndex, len(cl.columns))
	}
	c := &cl.columns[cl.schemaIndex]
	c.file = file
	c.schema = &metadata.Schema[cl.schemaIndex]

	// A column's path is its parent's path plus its own name, cut from the
	// shared slab rather than concatenated into a fresh slice per column.
	p := allocate(&cl.paths, len(path)+1)
	copy(p, path)
	p[len(path)] = c.schema.Name
	c.path = columnPath(p)

	cl.schemaIndex++
	numChildren := 0
	if c.schema.NumChildren.Valid {
		numChildren = int(c.schema.NumChildren.V)
	}

	if isLeafSchemaElement(c.schema) {
		var err error
		c.typ, c.ignoreOrder, err = schemaElementTypeOf(c.schema)
		if err != nil {
			return nil, err
		}

		if cl.columnOrderIndex < len(metadata.ColumnOrders) {
			order := &metadata.ColumnOrders[cl.columnOrderIndex]
			switch order.Value.(type) {
			case *format.TypeDefinedOrder:
				if !c.ignoreOrder {
					c.order = order
				}
			case *format.IEEE754TotalOrder:
				if !c.ignoreOrder {
					c.order = order
				}
				// Total-order bounds cannot be used for row sorting.
				c.ignoreOrder = true
			case *format.Int96TimestampOrder:
				if !c.ignoreOrder && c.typ.Kind() == Int96 {
					c.order = order
				}
				// Readers can use timestamp bounds, but writers still use
				// TYPE_ORDER and row sorting still relies on Type.Compare.
				c.ignoreOrder = true
			default:
				c.ignoreOrder = true
			}
			cl.columnOrderIndex++
		}

		rowGroups := metadata.RowGroups
		rowGroupColumnIndex := cl.rowGroupColumnIndex
		cl.rowGroupColumnIndex++

		c.chunks = allocate(&cl.chunks, len(rowGroups))

		for i, rowGroup := range rowGroups {
			if rowGroupColumnIndex >= len(rowGroup.Columns) {
				return nil, fmt.Errorf("row group at index %d does not have enough columns", i)
			}
			c.chunks[i] = &rowGroup.Columns[rowGroupColumnIndex]
		}

		if len(columnIndexes) > 0 {
			c.columnIndex = allocate(&cl.columnIndex, len(rowGroups))
			for i := range rowGroups {
				if rowGroupColumnIndex >= len(columnIndexes) {
					return nil, fmt.Errorf("row group at index %d does not have enough column index pages", i)
				}
				c.columnIndex[i] = &columnIndexes[rowGroupColumnIndex]
			}
		}

		if len(offsetIndexes) > 0 {
			c.offsetIndex = allocate(&cl.offsetIndex, len(rowGroups))
			for i := range rowGroups {
				if rowGroupColumnIndex >= len(offsetIndexes) {
					return nil, fmt.Errorf("row group at index %d does not have enough offset index pages", i)
				}
				c.offsetIndex[i] = &offsetIndexes[rowGroupColumnIndex]
			}
		}

		if len(c.chunks) > 0 {
			// Pick the encoding and compression codec of the first chunk.
			//
			// Technically each column chunk may use a different compression
			// codec, and each page of the column chunk might have a different
			// encoding. Exposing these details does not provide a lot of value
			// to the end user.
			//
			// Programs that wish to determine the encoding and compression of
			// each page of the column should iterate through the pages and read
			// the page headers to determine which compression and encodings are
			// applied.
			for _, encoding := range c.chunks[0].MetaData.Encoding {
				// BIT_PACKED appears in the encodings list when the
				// deprecated bit-packed encoding was used for repetition
				// or definition levels. Encodings.md: "Note that the
				// BIT_PACKED encoding method is only supported for
				// encoding repetition and definition levels." It is never
				// a data page encoding, so it must not be reported as the
				// column encoding (it would make schemas derived from
				// this file unwritable).
				//
				// Same for anything canEncode rejects for this type. RLE is
				// also listed for levels, but only counts for BOOLEAN
				// (canEncode accepts it for INT32 for dictionary indexes).
				// ALP can't encode but is still the column encoding.
				kind := c.typ.Kind()
				if (encoding == format.RLE && kind != Boolean) ||
					(encoding != format.ALP && !canEncode(LookupEncoding(encoding), kind)) {
					continue
				}
				if c.encoding == nil {
					c.encoding = LookupEncoding(encoding)
				}
				if encoding != format.Plain && encoding != format.RLE {
					c.encoding = LookupEncoding(encoding)
					break
				}
			}
			c.compression = lookupCompressionCodec(cl.codecs, c.chunks[0].MetaData.Codec)
		}

		return c, nil
	}

	c.typ = &groupType{}
	switch c.schema.LogicalType.Value.(type) {
	case *format.MapType:
		c.typ = &mapType{}
	case *format.ListType:
		c.typ = &listType{}
	case *format.VariantType:
		c.typ = &variantType{}
	default:
		// Fall back on the deprecated converted type when the schema element
		// carries no logical type annotation we recognize.
		if ct := c.schema.ConvertedType; ct.Valid {
			switch ct.V {
			case deprecated.Map:
				c.typ = &mapType{}
			case deprecated.List:
				c.typ = &listType{}
			}
		}
	}
	// NumChildren is read from the file. A negative count panics in allocate,
	// and a count past the children slab would cut past the memory reserved
	// for this schema. Reject both before slicing.
	//
	// The slab, rather than the schema elements that remain, is the upper
	// bound. Only the slab bounds the total across every group: a schema
	// where each group's claim fits the elements after it can still claim
	// more children in total than the schema has to give.
	if numChildren < 0 {
		return nil, fmt.Errorf("column %q declares a negative number of children: %d",
			c.schema.Name, numChildren)
	}
	if numChildren > len(cl.children) {
		return nil, fmt.Errorf("column %q declares %d children but only %d schema elements are left to be children",
			c.schema.Name, numChildren, len(cl.children))
	}

	// Reserve this group's children before recursing, so that a child's own
	// children are cut from the slab after ours rather than overlapping them.
	c.columns = allocate(&cl.children, numChildren)

	for i := range c.columns {
		if cl.schemaIndex >= len(metadata.Schema) {
			return nil, fmt.Errorf("column %q has more children than there are schemas in the file: %d > %d",
				c.schema.Name, cl.schemaIndex+1, len(metadata.Schema))
		}

		var err error
		c.columns[i], err = cl.open(file, metadata, columnIndexes, offsetIndexes, c.path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.schema.Name, err)
		}
	}

	c.fields = allocate(&cl.fields, len(c.columns))
	for i, column := range c.columns {
		c.fields[i] = column
	}
	return c, nil
}

// isLeafSchemaElement returns true if the schema element represents a leaf node
// (a column with actual data). According to the Parquet specification, the Type
// field is set for leaf nodes and not set (nil) for group nodes.
//
// This is the authoritative way to distinguish between:
//   - Leaf nodes: Type != nil (has column data)
//   - Group nodes: Type == nil (including empty groups with NumChildren == 0)
func isLeafSchemaElement(element *format.SchemaElement) bool {
	return element.Type.Valid
}

// schemaElementTypeOf returns the leaf type and whether the file's column
// order must be ignored because the annotation is unsupported.
//
// A FIXED_LEN_BYTE_ARRAY annotation that names its own width (UUID, INTERVAL,
// FLOAT16) is kept when the schema element omits type_length. An annotation
// that does not determine a width, on a FIXED_LEN_BYTE_ARRAY element that also
// omits type_length, is rejected: the physical type cannot be reconstructed,
// and reporting it as NULL would drop the column's values.
func schemaElementTypeOf(s *format.SchemaElement) (Type, bool, error) {
	if t := annotatedSchemaElementType(s); t != nil {
		// UNKNOWN represents an all-null column regardless of physical type.
		if _, ok := t.(*nullType); ok {
			return t, false, nil
		}
		if physical := t.PhysicalType(); physical != nil && *physical == s.Type.V {
			if *physical != format.FixedLenByteArray || fixedLenByteArrayAnnotationAccepted(s, t) {
				return t, false, nil
			}
		}
	}
	phys := physicalSchemaElementType(s)
	ignore := s.LogicalType.Value != nil || s.ConvertedType.Valid
	if ignore && s.Type.Valid && s.Type.V == format.FixedLenByteArray && !s.TypeLength.Valid {
		if _, isNull := phys.(*nullType); isNull {
			return nil, false, fmt.Errorf("FIXED_LEN_BYTE_ARRAY column %q is missing type_length: %w", s.Name, ErrCorrupted)
		}
	}
	return phys, ignore, nil
}

// fixedLenByteArrayAnnotationAccepted reports whether an annotation whose
// physical type is FIXED_LEN_BYTE_ARRAY agrees with the schema element. A
// missing type_length is accepted when the annotation itself fixes the width.
func fixedLenByteArrayAnnotationAccepted(s *format.SchemaElement, t Type) bool {
	if s.TypeLength.Valid {
		return t.Length() == int(s.TypeLength.V)
	}
	return t.Length() > 0
}

func annotatedSchemaElementType(s *format.SchemaElement) Type {
	// A logical type exists, the Type interface implementations in this
	// package are all based on the logical parquet types declared in the
	// format sub-package so we can return them directly via a pointer type
	// conversion.
	switch lt := s.LogicalType.Value.(type) {
	case *format.StringType:
		return (*stringType)(lt)
	case *format.MapType:
		return (*mapType)(lt)
	case *format.ListType:
		return (*listType)(lt)
	case *format.EnumType:
		return (*enumType)(lt)
	case *format.DecimalType:
		// A parquet decimal can be one of several different physical types.
		if s.Type.Valid {
			var typ Type
			switch kind := Kind(s.Type.V); kind {
			case Int32:
				typ = Int32Type
			case Int64:
				typ = Int64Type
			case ByteArray:
				typ = ByteArrayType
			case FixedLenByteArray:
				if !s.TypeLength.Valid {
					return nil
				}
				typ = FixedLenByteArrayType(int(s.TypeLength.V))
			default:
				return nil
			}
			return &decimalType{
				decimal: *lt,
				Type:    typ,
			}
		}
	case *format.DateType:
		return (*dateType)(lt)
	case *format.TimeType:
		return canonicalTimeType(lt)
	case *format.TimestampType:
		return canonicalTimestampType(lt)
	case *format.IntType:
		return canonicalIntType(lt)
	case *format.NullType:
		return (*nullType)(lt)
	case *format.JsonType:
		return (*jsonType)(lt)
	case *format.BsonType:
		return (*bsonType)(lt)
	case *format.UUIDType:
		return (*uuidType)(lt)
	case *format.Float16Type:
		return float16Type{}
	case *format.GeometryType:
		return (*geometryType)(lt)
	case *format.GeographyType:
		return (*geographyType)(lt)
	}

	if s.ConvertedType.Valid {
		ct := s.ConvertedType.V
		// This column contains no logical type but has a converted type, it
		// was likely created by an older parquet writer. Convert the legacy
		// type representation to the equivalent logical parquet type.
		switch ct {
		case deprecated.UTF8:
			return &stringType{}
		case deprecated.Map:
			return &mapType{}
		case deprecated.MapKeyValue:
			return &groupType{}
		case deprecated.List:
			return &listType{}
		case deprecated.Enum:
			return &enumType{}
		case deprecated.Decimal:
			if s.Scale.Valid && s.Precision.Valid {
				// A parquet decimal can be one of several different physical types.
				if s.Type.Valid {
					var typ Type
					switch kind := Kind(s.Type.V); kind {
					case Int32:
						typ = Int32Type
					case Int64:
						typ = Int64Type
					case FixedLenByteArray:
						if !s.TypeLength.Valid {
							return nil
						}
						typ = FixedLenByteArrayType(int(s.TypeLength.V))
					case ByteArray:
						typ = ByteArrayType
					default:
						return nil
					}
					return &decimalType{
						decimal: format.DecimalType{
							Scale:     s.Scale.V,
							Precision: s.Precision.V,
						},
						Type: typ,
					}
				}
			}
		case deprecated.Date:
			return &dateType{}
		case deprecated.TimeMillis:
			return &timeType{IsAdjustedToUTC: true, Unit: Millisecond.TimeUnit()}
		case deprecated.TimeMicros:
			return &timeType{IsAdjustedToUTC: true, Unit: Microsecond.TimeUnit()}
		case deprecated.TimestampMillis:
			return &timestampType{IsAdjustedToUTC: true, Unit: Millisecond.TimeUnit()}
		case deprecated.TimestampMicros:
			return &timestampType{IsAdjustedToUTC: true, Unit: Microsecond.TimeUnit()}
		case deprecated.Uint8:
			return &unsignedIntTypes[0]
		case deprecated.Uint16:
			return &unsignedIntTypes[1]
		case deprecated.Uint32:
			return &unsignedIntTypes[2]
		case deprecated.Uint64:
			return &unsignedIntTypes[3]
		case deprecated.Int8:
			return &signedIntTypes[0]
		case deprecated.Int16:
			return &signedIntTypes[1]
		case deprecated.Int32:
			return &signedIntTypes[2]
		case deprecated.Int64:
			return &signedIntTypes[3]
		case deprecated.Json:
			return &jsonType{}
		case deprecated.Bson:
			return &bsonType{}
		case deprecated.Interval:
			return &intervalType{}
		}
	}

	return nil
}

func physicalSchemaElementType(s *format.SchemaElement) Type {
	if s.Type.Valid {
		// The column only has a physical type, convert it to one of the
		// primitive types supported by this package.
		switch kind := Kind(s.Type.V); kind {
		case Boolean:
			return BooleanType
		case Int32:
			return Int32Type
		case Int64:
			return Int64Type
		case Int96:
			return Int96Type
		case Float:
			return FloatType
		case Double:
			return DoubleType
		case ByteArray:
			return ByteArrayType
		case FixedLenByteArray:
			if s.TypeLength.Valid {
				return FixedLenByteArrayType(int(s.TypeLength.V))
			}
		}
	}

	// If we reach this point, we are likely reading a parquet column that was
	// written with a non-standard type or is in a newer version of the format
	// than this package supports.
	return &nullType{}
}

func schemaRepetitionTypeOf(s *format.SchemaElement) format.FieldRepetitionType {
	if s.RepetitionType.Valid {
		return s.RepetitionType.V
	}
	return format.Required
}

func (c *Column) decompress(codec compress.Codec, compressedPageData []byte, uncompressedPageSize int32) (page *buffer[byte], err error) {
	if uncompressedPageSize < 0 {
		// DecodeDataPageV1, DecodeDataPageV2, and DecodeDictionary pass -1
		// because those APIs do not receive uncompressed_page_size. Keep the
		// grow-on-demand Decode path for that case.
		decoded, err := codec.Decode(nil, compressedPageData)
		if err != nil {
			return nil, err
		}
		return newBuffer(decoded), nil
	}

	page, err = buffers.get(int(uncompressedPageSize))
	if err != nil {
		return nil, fmt.Errorf("allocating decompressed page: %w", err)
	}
	decoded, err := decodeCodecLimit(codec, page.data.Slice(), compressedPageData, int(uncompressedPageSize))
	switch {
	case err != nil:
		page.unref()
		page = nil
	case len(decoded) > int(uncompressedPageSize):
		page.unref()
		page = nil
		err = fmt.Errorf("decompressed page size %d exceeds uncompressed_page_size %d: %w", len(decoded), uncompressedPageSize, ErrCorrupted)
	default:
		buf := page.data.Slice()
		if len(decoded) == 0 {
			page.data.Resize(0)
		} else if len(buf) == 0 || &decoded[0] != &buf[0] {
			page.data = memory.SliceBufferFrom(decoded)
		} else if len(decoded) < int(uncompressedPageSize) {
			page.data.Resize(len(decoded))
		}
	}
	return page, err
}

// DecodeDataPageV1 decodes a data page from the header, compressed data, and
// optional dictionary passed as arguments.
func (c *Column) DecodeDataPageV1(header DataPageHeaderV1, page []byte, dict Dictionary) (Page, error) {
	return c.decodeDataPageV1(c.compression, header, newBuffer(page), dict, nil, -1)
}

func (c *Column) decodeDataPageV1(codec compress.Codec, header DataPageHeaderV1, page *buffer[byte], dict Dictionary, dictType *indexedType, size int32) (Page, error) {
	numValues := int(header.NumValues())
	if numValues < 0 {
		return nil, fmt.Errorf("page header declares negative value count %d: %w", numValues, ErrCorrupted)
	}

	var (
		pageData = page.data.Slice()
		err      error
	)

	if isCompressed(codec) {
		if page, err = c.decompress(codec, pageData, size); err != nil {
			return nil, fmt.Errorf("decompressing data page v1: %w", err)
		}
		defer page.unref()
		pageData = page.data.Slice()
	}

	var (
		repetitionLevels *buffer[byte]
		definitionLevels *buffer[byte]
	)

	if c.maxRepetitionLevel > 0 {
		encoding := lookupLevelEncoding(header.RepetitionLevelEncoding(), c.maxRepetitionLevel)
		repetitionLevels, pageData, err = decodeLevelsV1(encoding, numValues, pageData)
		if err != nil {
			return nil, fmt.Errorf("decoding repetition levels of data page v1: %w", err)
		}
		defer repetitionLevels.unref()
	}

	if c.maxDefinitionLevel > 0 {
		encoding := lookupLevelEncoding(header.DefinitionLevelEncoding(), c.maxDefinitionLevel)
		definitionLevels, pageData, err = decodeLevelsV1(encoding, numValues, pageData)
		if err != nil {
			return nil, fmt.Errorf("decoding definition levels of data page v1: %w", err)
		}
		defer definitionLevels.unref()

		// Data pages v1 did not embed the number of null values,
		// so we have to compute it from the definition levels.
		numValues -= countLevelsNotEqual(definitionLevels.data.Slice(), c.maxDefinitionLevel)
	}

	return c.decodeDataPage(header.Encoding(), numValues, repetitionLevels, definitionLevels, page, pageData, dict, dictType)
}

// DecodeDataPageV2 decodes a data page from the header, compressed data, and
// optional dictionary passed as arguments.
func (c *Column) DecodeDataPageV2(header DataPageHeaderV2, page []byte, dict Dictionary) (Page, error) {
	return c.decodeDataPageV2(c.compression, header, newBuffer(page), dict, nil, -1)
}

func (c *Column) decodeDataPageV2(codec compress.Codec, header DataPageHeaderV2, page *buffer[byte], dict Dictionary, dictType *indexedType, size int32) (Page, error) {
	numValues := int(header.NumValues())
	if numValues < 0 {
		return nil, fmt.Errorf("page header declares negative value count %d: %w", numValues, ErrCorrupted)
	}
	numNulls := int(header.NumNulls())
	if numNulls < 0 {
		return nil, fmt.Errorf("page header declares negative null count %d: %w", numNulls, ErrCorrupted)
	}
	if numNulls > numValues {
		return nil, fmt.Errorf("page header declares more nulls (%d) than values (%d): %w", numNulls, numValues, ErrCorrupted)
	}
	pageData := page.data.Slice()
	var err error

	var repetitionLevels *buffer[byte]
	var definitionLevels *buffer[byte]

	// A page without values has no level data, but it still needs the (empty)
	// level buffers when the column is repeated or optional.
	if length := header.RepetitionLevelsByteLength(); length > 0 || c.maxRepetitionLevel > 0 {
		if c.maxRepetitionLevel == 0 {
			// In some cases we've observed files which have a non-zero
			// repetition level despite the column not being repeated
			// (nor nested within a repeated column).
			//
			// See https://github.com/apache/parquet-testing/pull/24
			pageData, err = skipLevelsV2(pageData, length)
		} else {
			encoding := lookupLevelEncoding(header.RepetitionLevelEncoding(), c.maxRepetitionLevel)
			repetitionLevels, pageData, err = decodeLevelsV2(encoding, numValues, pageData, length)
		}
		if err != nil {
			return nil, fmt.Errorf("decoding repetition levels of data page v2: %w", io.ErrUnexpectedEOF)
		}
		if repetitionLevels != nil {
			defer repetitionLevels.unref()

			repLevels := repetitionLevels.data.Slice()
			if len(repLevels) != 0 && repLevels[0] != 0 {
				return nil, fmt.Errorf("%w: first repetition level for column %d (%s) is %d instead of zero, indicating that the page contains trailing values from the previous page (this is forbidden for data pages v2)",
					ErrMalformedRepetitionLevel, c.Index(), c.Name(), repLevels[0])
			}
		}
	}

	if length := header.DefinitionLevelsByteLength(); length > 0 || c.maxDefinitionLevel > 0 {
		if c.maxDefinitionLevel == 0 {
			pageData, err = skipLevelsV2(pageData, length)
		} else {
			encoding := lookupLevelEncoding(header.DefinitionLevelEncoding(), c.maxDefinitionLevel)
			definitionLevels, pageData, err = decodeLevelsV2(encoding, numValues, pageData, length)
		}
		if err != nil {
			return nil, fmt.Errorf("decoding definition levels of data page v2: %w", io.ErrUnexpectedEOF)
		}
		if definitionLevels != nil {
			defer definitionLevels.unref()
		}
	}

	if isCompressed(codec) && header.IsCompressed() {
		if page, err = c.decompress(codec, pageData, size); err != nil {
			return nil, fmt.Errorf("decompressing data page v2: %w", err)
		}
		defer page.unref()
		pageData = page.data.Slice()
	}

	// num_nulls counts values omitted from the page payload. Subtracting
	// them is valid only when definition levels exist (maxDefinitionLevel > 0):
	// optionalPage and repeatedPage reinsert those entries from the levels.
	// A required column (maxDefinitionLevel == 0) has no definition levels,
	// so the declared num_values is the page value count.
	if c.maxDefinitionLevel > 0 {
		numValues -= numNulls
	}
	return c.decodeDataPage(header.Encoding(), numValues, repetitionLevels, definitionLevels, page, pageData, dict, dictType)
}

func (c *Column) decodeDataPage(enc format.Encoding, numValues int, repetitionLevels, definitionLevels, page *buffer[byte], data []byte, dict Dictionary, dictType *indexedType) (Page, error) {
	pageEncoding := LookupEncoding(enc)
	pageType := c.Type()
	pageKind := pageType.Kind()

	if isDictionaryEncoding(pageEncoding) {
		if _, isNull := logicalTypeOf[*format.NullType](pageType.LogicalType()); isNull {
			// A NULL column stores no values. The page header may still name
			// a dictionary encoding, but the payload is not indexes into a
			// dictionary. Decoding it as indexes rejects the page or yields
			// lookups instead of the null rows. The value count is numValues.
			pageEncoding = &Plain
		} else {
			// In some legacy configurations, the PLAIN_DICTIONARY encoding is used
			// on data page headers to indicate that the page contains indexes into
			// the dictionary page, but the page is still encoded using the RLE
			// encoding in this case, so we convert it to RLE_DICTIONARY.
			pageEncoding = &RLEDictionary
			if dictType == nil {
				dictType = newIndexedType(pageType, dict)
			}
			pageType = indexedPageType{dictType}
		}
	}

	var obuf *buffer[uint32]
	var vbuf *buffer[byte]
	var pageOffsets []uint32
	var pageValues []byte

	// Page offsets are not needed when the values are dictionary indexes.
	if pageKind == ByteArray && !isDictionaryEncoding(pageEncoding) {
		var offErr error
		obuf, pageOffsets, offErr = byteArrayOffsets(enc, numValues, data, true)
		if offErr != nil {
			return nil, offErr
		}
		if obuf != nil {
			defer obuf.unref()
		}
	}

	switch {
	case pageEncoding.CanDecodeInPlace():
		vbuf = page
		pageValues = data
	default:
		var getErr error
		vbuf, getErr = buffers.get(pageType.EstimateDecodeSize(numValues, data, pageEncoding))
		if getErr != nil {
			return nil, fmt.Errorf("allocating decoded page: %w", getErr)
		}
		defer vbuf.unref()
		pageValues = vbuf.data.Slice()
	}

	values := pageType.NewValues(pageValues, pageOffsets)
	if err := rejectDataPageRuns(pageEncoding, pageKind, numValues, data); err != nil {
		return nil, err
	}
	values, err := pageType.Decode(values, data, pageEncoding)
	if err != nil {
		return nil, err
	}
	if obuf != nil && !sameUint32Backing(pageOffsetsOf(values), obuf.data.Slice()) {
		// The decoder allocated its own offsets. Drop the unused buffer; the
		// deferred unref returns it to the pool.
		obuf = nil
	}

	if isDictionaryEncoding(pageEncoding) {
		// Dictionary.Lookup panics on an index outside [0, dict.Len()). A
		// corrupted page has to be rejected here, before those indexes are read.
		if dict == nil {
			return nil, fmt.Errorf("decoding dictionary-encoded data page: no dictionary found: %w", ErrCorrupted)
		}
		if err := checkDictionaryIndexBounds(values.Int32(), numValues, dict.Len()); err != nil {
			return nil, fmt.Errorf("decoding indexes of dictionary-encoded data page: %w", err)
		}
	} else if err := checkPageDataCapacity(pageKind, c.Type().Length(), numValues, values); err != nil {
		return nil, err
	}

	newPage := pageType.NewPage(c.Index(), numValues, values)
	switch {
	case c.maxRepetitionLevel > 0:
		newPage = newRepeatedPage(
			newPage,
			c.maxRepetitionLevel,
			c.maxDefinitionLevel,
			repetitionLevels.data.Slice(),
			definitionLevels.data.Slice(),
		)
	case c.maxDefinitionLevel > 0:
		newPage = newOptionalPage(
			newPage,
			c.maxDefinitionLevel,
			definitionLevels.data.Slice(),
		)
	}

	return newBufferedPage(newPage, obuf, vbuf, definitionLevels, repetitionLevels), nil
}

func decodeLevelsV1(enc encoding.Encoding, numValues int, data []byte) (*buffer[byte], []byte, error) {
	n := 0
	if len(data) >= 4 {
		n = int(binary.LittleEndian.Uint32(data))
	}
	// A length that does not fit in the bytes after the prefix is truncated
	// input. On a 32-bit platform a uint32 of 1<<31 or more overflows int and
	// is negative; comparing that negative value with len(data) passes, and
	// slicing with it panics.
	j, ok := levelBlockEnd(len(data), n)
	if !ok {
		return nil, data, io.ErrUnexpectedEOF
	}
	levels, err := decodeLevels(enc, numValues, data[4:j])
	return levels, data[j:], err
}

// levelBlockEnd is the index just past a data page v1 level block of length n
// in a buffer of dataLen bytes. The block is a 4-byte little-endian length
// followed by that many payload bytes.
//
// n is that length converted to int. A negative n does not fit in the buffer:
// that is what a uint32 length of 1<<31 or more becomes on a 32-bit platform.
// The fit check itself compares the length as uint64, so an in-range int that
// is still larger than the buffer is rejected on 32-bit and 64-bit platforms.
func levelBlockEnd(dataLen, n int) (int, bool) {
	if dataLen < 4 || n < 0 || uint64(n) > uint64(dataLen-4) {
		return 0, false
	}
	return 4 + n, true
}

func decodeLevelsV2(enc encoding.Encoding, numValues int, data []byte, length int64) (*buffer[byte], []byte, error) {
	if length < 0 || length > int64(len(data)) {
		return nil, data, io.ErrUnexpectedEOF
	}
	levels, err := decodeLevels(enc, numValues, data[:length])
	return levels, data[length:], err
}

func decodeLevels(enc encoding.Encoding, numValues int, data []byte) (levels *buffer[byte], err error) {
	if err := rejectLevelRuns(enc, numValues, data); err != nil {
		return nil, err
	}
	levels, err = buffers.get(numValues)
	if err != nil {
		return nil, fmt.Errorf("allocating level buffer: %w", err)
	}
	decoded, err := enc.DecodeLevels(levels.data.Slice(), data)
	if err != nil {
		levels.unref()
		levels = nil
	} else {
		levels.data.Resize(0)
		levels.data.Append(decoded...)
		switch {
		case levels.data.Len() < numValues:
			err = fmt.Errorf("decoding level expected %d values but got only %d", numValues, levels.data.Len())
			levels.unref()
			levels = nil
		case levels.data.Len() > numValues:
			levels.data.Resize(numValues)
		}
	}
	return levels, err
}

func skipLevelsV2(data []byte, length int64) ([]byte, error) {
	if length < 0 || length >= int64(len(data)) {
		return data, io.ErrUnexpectedEOF
	}
	return data[length:], nil
}

// DecodeDictionary decodes a data page from the header and compressed data
// passed as arguments.
func (c *Column) DecodeDictionary(header DictionaryPageHeader, page []byte) (Dictionary, error) {
	return c.decodeDictionary(c.compression, header, newBuffer(page), -1)
}

func (c *Column) decodeDictionary(codec compress.Codec, header DictionaryPageHeader, page *buffer[byte], size int32) (Dictionary, error) {
	dict, _, _, err := c.decodeDictionaryBuffers(codec, header, page, size, false)
	return dict, err
}

func (c *Column) decodeDictionaryBuffers(codec compress.Codec, header DictionaryPageHeader, page *buffer[byte], size int32, pooled bool) (Dictionary, *buffer[byte], *buffer[uint32], error) {
	numValues := int(header.NumValues())
	if numValues < 0 {
		return nil, nil, nil, fmt.Errorf("dictionary page header declares negative value count %d: %w", numValues, ErrCorrupted)
	}
	pageData := page.data.Slice()

	if isCompressed(codec) {
		var err error
		if page, err = c.decompress(codec, pageData, size); err != nil {
			return nil, nil, nil, fmt.Errorf("decompressing dictionary page: %w", err)
		}
		defer page.unref()
		pageData = page.data.Slice()
	}

	pageType := c.Type()
	pageEncoding := header.Encoding()
	if pageEncoding == format.PlainDictionary {
		pageEncoding = format.Plain
	}

	pageEnc := LookupEncoding(pageEncoding)
	if err := rejectDictionaryPageRuns(pageEnc, pageType.Kind(), numValues, pageData); err != nil {
		return nil, nil, nil, err
	}

	var (
		vbuf        *buffer[byte]
		obuf        *buffer[uint32]
		dictValues  []byte
		dictOffsets []uint32
		err         error
	)

	if pageType.Kind() == ByteArray {
		obuf, dictOffsets, err = byteArrayOffsets(pageEncoding, numValues, pageData, pooled)
		if err != nil {
			return nil, nil, nil, err
		}
		if obuf != nil {
			defer obuf.unref()
		}
	}

	switch {
	case !pooled:
		dictValues = make([]byte, 0, pageType.EstimateDecodeSize(numValues, pageData, pageEnc))
	case pageEnc.CanDecodeInPlace():
		vbuf = page
		dictValues = pageData
	default:
		vbuf, err = buffers.get(pageType.EstimateDecodeSize(numValues, pageData, pageEnc))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("allocating dictionary values: %w", err)
		}
		defer vbuf.unref()
		dictValues = vbuf.data.Slice()
	}

	values := pageType.NewValues(dictValues, dictOffsets)
	values, err = pageType.Decode(values, pageData, pageEnc)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := checkPageDataCapacity(pageType.Kind(), pageType.Length(), numValues, values); err != nil {
		return nil, nil, nil, err
	}
	if pooled {
		data, offs := values.Data()
		values = pageType.NewValues(slices.Clip(data), slices.Clip(offs))
	}
	if obuf != nil && !sameUint32Backing(pageOffsetsOf(values), obuf.data.Slice()) {
		obuf = nil
	}

	dict := pageType.NewDictionary(int(c.index), numValues, values)
	bufferRef(vbuf)
	bufferRef(obuf)
	return dict, vbuf, obuf, nil
}

// checkDictionaryIndexBounds reports an error when an index the page keeps is
// outside [0, dictLen).
//
// newIndexedPage keeps the first numValues decoded indexes and drops the
// tail. When the decoded slice is shorter, it fills the rest with zeros (the
// truncated all-zero RLE case). Those zeros are indexes the page will look
// up, so an empty dictionary is still rejected. An out-of-range value that
// the page drops is not.
func checkDictionaryIndexBounds(decoded []int32, numValues, dictLen int) error {
	if numValues <= 0 {
		return nil
	}
	n := numValues
	if n > len(decoded) {
		if dictLen <= 0 {
			return dictionaryIndexOutOfBounds(0, dictLen)
		}
		n = len(decoded)
	}
	if n == 0 {
		return nil
	}
	index, bad := dictionaryIndexOutOfRange(decoded[:n], dictLen)
	if !bad {
		return nil
	}
	return dictionaryIndexOutOfBounds(index, dictLen)
}

func dictionaryIndexOutOfBounds(index int32, dictLen int) error {
	return fmt.Errorf("dictionary index %d is out of bounds [0,%d): %w", index, dictLen, ErrCorrupted)
}

// dictionaryIndexOutOfRange returns the first index outside [0, dictLen).
//
// Valid pages take a single unsigned max over the indexes. A negative index
// is a uint32 at or above 1<<31, so it compares out of range for every
// dictionary an int32 index can address (dictLen <= MaxInt32). A longer
// dictionary can only reject a negative index.
func dictionaryIndexOutOfRange(indexes []int32, dictLen int) (int32, bool) {
	if dictLen <= 0 {
		if len(indexes) == 0 {
			return 0, false
		}
		return indexes[0], true
	}
	if dictLen > math.MaxInt32 {
		for _, index := range indexes {
			if index < 0 {
				return index, true
			}
		}
		return 0, false
	}
	limit := uint32(dictLen)
	if maxUint32(unsafecast.Slice[uint32](indexes)) < limit {
		return 0, false
	}
	// The max is out of range. Name the first such index. If the walk finds
	// none, every kept index is inside the dictionary.
	for _, index := range indexes {
		if uint32(index) >= limit {
			return index, true
		}
	}
	return 0, false
}

// checkPageDataCapacity reports whether the decoded values contain enough
// bytes for numValues. Length is the number of bytes the decoder wrote.
// Capacity is often larger: the buffer comes from a pool sized for the
// declared count, and bytes past the decoded length still hold an earlier
// page. Slicing up to numValues would read those bytes back.
func checkPageDataCapacity(kind Kind, typeLength, numValues int, values encoding.Values) error {
	n := int64(numValues)
	var need int64
	switch kind {
	case Boolean: // bit packed
		need = (n + 7) / 8
	case Int32, Float:
		need = 4 * n
	case Int64, Double:
		need = 8 * n
	case Int96:
		need = 12 * n
	case FixedLenByteArray:
		need = int64(typeLength) * n
	default:
		return nil
	}
	data, _ := values.Data()
	if int64(len(data)) < need {
		return fmt.Errorf("page header declares %d values requiring %d bytes but decoded buffer holds only %d: %w", numValues, need, len(data), ErrCorrupted)
	}
	return nil
}

var _ Node = (*Column)(nil)
