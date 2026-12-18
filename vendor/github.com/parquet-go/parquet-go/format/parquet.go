package format

import (
	"fmt"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding/thrift"
)

// Types supported by Parquet. These types are intended to be used in combination
// with the encodings to control the on disk storage format. For example INT16
// is not included as a type since a good encoding of INT32 would handle this.
type Type int32

const (
	Boolean           Type = 0
	Int32             Type = 1
	Int64             Type = 2
	Int96             Type = 3 // deprecated, only used by legacy implementations.
	Float             Type = 4
	Double            Type = 5
	ByteArray         Type = 6
	FixedLenByteArray Type = 7
)

func (t Type) String() string {
	switch t {
	case Boolean:
		return "BOOLEAN"
	case Int32:
		return "INT32"
	case Int64:
		return "INT64"
	case Int96:
		return "INT96"
	case Float:
		return "FLOAT"
	case Double:
		return "DOUBLE"
	case ByteArray:
		return "BYTE_ARRAY"
	case FixedLenByteArray:
		return "FIXED_LEN_BYTE_ARRAY"
	default:
		return "Type(?)"
	}
}

// Representation of Schemas.
type FieldRepetitionType int32

const (
	// The field is required (can not be null) and each record has exactly 1 value.
	Required FieldRepetitionType = 0
	// The field is optional (can be null) and each record has 0 or 1 values.
	Optional FieldRepetitionType = 1
	// The field is repeated and can contain 0 or more values.
	Repeated FieldRepetitionType = 2
)

func (t FieldRepetitionType) String() string {
	switch t {
	case Required:
		return "REQUIRED"
	case Optional:
		return "OPTIONAL"
	case Repeated:
		return "REPEATED"
	default:
		return "FieldRepeationaType(?)"
	}
}

// A structure for capturing metadata for estimating the unencoded,
// uncompressed size of data written. This is useful for readers to estimate
// how much memory is needed to reconstruct data in their memory model and for
// fine grained filter pushdown on nested structures (the histograms contained
// in this structure can help determine the number of nulls at a particular
// nesting level and maximum length of lists).
type SizeStatistics struct {
	// The number of physical bytes stored for BYTE_ARRAY data values assuming
	// no encoding. This is exclusive of the bytes needed to store the length of
	// each byte array. In other words, this field is equivalent to the `(size
	// of PLAIN-ENCODING the byte array values) - (4 bytes * number of values
	// written)`. To determine unencoded sizes of other types readers can use
	// schema information multiplied by the number of non-null and null values.
	// The number of null/non-null values can be inferred from the histograms
	// below.
	//
	// For example, if a column chunk is dictionary-encoded with dictionary
	// ["a", "bc", "cde"], and a data page contains the indices [0, 0, 1, 2],
	// then this value for that data page should be 7 (1 + 1 + 2 + 3).
	//
	// This field should only be set for types that use BYTE_ARRAY as their
	// physical type.
	UnencodedByteArrayDataBytes int64 `thrift:"1,optional"`

	// When present, there is expected to be one element corresponding to each
	// repetition (i.e. size=max repetition_level+1) where each element
	// represents the number of times the repetition level was observed in the
	// data.
	//
	// This field may be omitted if max_repetition_level is 0 without loss
	// of information.
	RepetitionLevelHistogram thrift.Slice[int64] `thrift:"2,optional"`

	// Same as repetition_level_histogram except for definition levels.
	//
	// This field may be omitted if max_definition_level is 0 or 1 without
	// loss of information.
	DefinitionLevelHistogram thrift.Slice[int64] `thrift:"3,optional"`
}

// Bounding box for GEOMETRY or GEOGRAPHY type in the representation of min/max
// value pair of coordinates from each axis.
type BoundingBox struct {
	XMin float64              `thrift:"1,required"`
	XMax float64              `thrift:"2,required"`
	YMin float64              `thrift:"3,required"`
	YMax float64              `thrift:"4,required"`
	ZMin thrift.Null[float64] `thrift:"5,optional"`
	ZMax thrift.Null[float64] `thrift:"6,optional"`
	MMin thrift.Null[float64] `thrift:"7,optional"`
	MMax thrift.Null[float64] `thrift:"8,optional"`
}

// Statistics specific to Geometry and Geography logical types
type GeospatialStatistics struct {
	// A bounding box of geospatial instances
	BBox BoundingBox `thrift:"1,optional"`
	// Geospatial type codes of all instances, or an empty list if not known
	GeoSpatialTypes thrift.Slice[int32] `thrift:"2,optional"`
}

// Statistics per row group and per page.
// All fields are optional.
type Statistics struct {
	// DEPRECATED: min and max value of the column. Use min_value and max_value.
	//
	// Values are encoded using PLAIN encoding, except that variable-length byte
	// arrays do not include a length prefix.
	//
	// These fields encode min and max values determined by signed comparison
	// only. New files should use the correct order for a column's logical type
	// and store the values in the min_value and max_value fields.
	//
	// To support older readers, these may be set when the column order is
	// signed.
	Max []byte `thrift:"1"`
	Min []byte `thrift:"2"`
	// Count of null value in the column.
	// The writezero tag satisfies spec:
	// "Writers SHOULD always write this field even if it is zero (i.e. no null value) or the column is not nullable."
	// https://github.com/apache/parquet-format/blob/apache-parquet-format-2.12.0/src/main/thrift/parquet.thrift#L283-L291
	NullCount int64 `thrift:"3,writezero"`
	// Count of distinct values occurring.
	DistinctCount int64 `thrift:"4"`
	// Min and max values for the column, determined by its ColumnOrder.
	//
	// Values are encoded using PLAIN encoding, except that variable-length byte
	// arrays do not include a length prefix.
	MaxValue []byte `thrift:"5"`
	MinValue []byte `thrift:"6"`

	// IsMaxValueExact is true when MaxValue is an actual value in the column,
	// and false when MaxValue is a truncated bound. Unset (Valid == false) is
	// a different state from false: older files and writers that omit the
	// field must not be read as either exact or inexact.
	//
	// https://github.com/apache/parquet-format/blob/68cd231f6049546839e2a61093968e1d8d652a82/src/main/thrift/parquet.thrift#L306-L311
	IsMaxValueExact thrift.Null[bool] `thrift:"7,optional"`

	// IsMinValueExact is true when MinValue is an actual value in the column,
	// and false when MinValue is a truncated bound. Unset is distinct from
	// false, same as IsMaxValueExact.
	IsMinValueExact thrift.Null[bool] `thrift:"8,optional"`

	// Number of NaN values in a floating-point column. An unset count is
	// unknown, not zero.
	NaNCount thrift.Null[int64] `thrift:"9,optional"`
}

// Empty structs to use as logical type annotations.
type StringType struct{}  // allowed for BINARY, must be encoded with UTF-8
type UUIDType struct{}    // allowed for FIXED[16], must encode raw UUID bytes
type MapType struct{}     // see LogicalTypes.md
type ListType struct{}    // see LogicalTypes.md
type EnumType struct{}    // allowed for BINARY, must be encoded with UTF-8
type DateType struct{}    // allowed for INT32
type Float16Type struct{} // allowed for FIXED[2], must encoded raw FLOAT16 bytes

func (*StringType) String() string  { return "STRING" }
func (*UUIDType) String() string    { return "UUID" }
func (*MapType) String() string     { return "MAP" }
func (*ListType) String() string    { return "LIST" }
func (*EnumType) String() string    { return "ENUM" }
func (*DateType) String() string    { return "DATE" }
func (*Float16Type) String() string { return "FLOAT16" }

func (*StringType) FieldID() int16  { return 1 }
func (*MapType) FieldID() int16     { return 2 }
func (*ListType) FieldID() int16    { return 3 }
func (*EnumType) FieldID() int16    { return 4 }
func (*DateType) FieldID() int16    { return 6 }
func (*UUIDType) FieldID() int16    { return 14 }
func (*Float16Type) FieldID() int16 { return 15 }

// Logical type to annotate a column that is always null.
//
// Sometimes when discovering the schema of existing data, values are always
// null and the physical type can't be determined. This annotation signals
// the case where the physical type was guessed from all null values.
type NullType struct{}

func (*NullType) String() string { return "NULL" }
func (*NullType) FieldID() int16 { return 11 }

// Decimal logical type annotation
//
// To maintain forward-compatibility in v1, implementations using this logical
// type must also set scale and precision on the annotated SchemaElement.
//
// Allowed for physical types: INT32, INT64, FIXED, and BINARY
type DecimalType struct {
	Scale     int32 `thrift:"1,required"`
	Precision int32 `thrift:"2,required"`
}

func (t *DecimalType) String() string {
	// Matching parquet-cli's decimal string format: https://github.com/apache/parquet-java/blob/d057b39d93014fe40f5067ee4a33621e65c91552/parquet-column/src/test/java/org/apache/parquet/parser/TestParquetParser.java#L249-L265
	return fmt.Sprintf("DECIMAL(%d,%d)", t.Precision, t.Scale)
}

func (*DecimalType) FieldID() int16 { return 5 }

// Time units for logical types.
type MilliSeconds struct{}
type MicroSeconds struct{}
type NanoSeconds struct{}

func (*MilliSeconds) String() string { return "MILLIS" }
func (*MicroSeconds) String() string { return "MICROS" }
func (*NanoSeconds) String() string  { return "NANOS" }

func (*MilliSeconds) FieldID() int16 { return 1 }
func (*MicroSeconds) FieldID() int16 { return 2 }
func (*NanoSeconds) FieldID() int16  { return 3 }

// Duration returns the precision of the time unit. It is the length of one
// step, so a value stored in this unit is that many of these durations since
// the epoch or midnight.
func (*MilliSeconds) Duration() time.Duration { return time.Millisecond }
func (*MicroSeconds) Duration() time.Duration { return time.Microsecond }
func (*NanoSeconds) Duration() time.Duration  { return time.Nanosecond }

// TimeUnitValue is the set of time units a TimeUnit union may hold. Duration is
// intrinsic to a unit (like its name) and closes the interface: types that are
// not time units, though they satisfy thrift.UnionMember and String, do not
// have a Duration and so cannot be mistaken for a member here.
type TimeUnitValue interface {
	thrift.UnionMember
	String() string
	Duration() time.Duration
}

var timeUnitMembers = []thrift.UnionMember{
	(*MilliSeconds)(nil),
	(*MicroSeconds)(nil),
	(*NanoSeconds)(nil),
}

type TimeUnit struct { // union
	Value TimeUnitValue
}

func (*TimeUnit) UnionMembers() []thrift.UnionMember { return timeUnitMembers }

func (u *TimeUnit) String() string {
	if u.Value == nil {
		return ""
	}
	return u.Value.String()
}

// Timestamp logical type annotation
//
// Allowed for physical types: INT64
type TimestampType struct {
	IsAdjustedToUTC bool     `thrift:"1,required"`
	Unit            TimeUnit `thrift:"2,required"`
}

func (t *TimestampType) String() string {
	return fmt.Sprintf("TIMESTAMP(isAdjustedToUTC=%t,unit=%s)", t.IsAdjustedToUTC, &t.Unit)
}

func (*TimestampType) FieldID() int16 { return 8 }

// Time logical type annotation
//
// Allowed for physical types: INT32 (millis), INT64 (micros, nanos)
type TimeType struct {
	IsAdjustedToUTC bool     `thrift:"1,required"`
	Unit            TimeUnit `thrift:"2,required"`
}

func (t *TimeType) String() string {
	return fmt.Sprintf("TIME(isAdjustedToUTC=%t,unit=%s)", t.IsAdjustedToUTC, &t.Unit)
}

func (*TimeType) FieldID() int16 { return 7 }

// Integer logical type annotation
//
// bitWidth must be 8, 16, 32, or 64.
//
// Allowed for physical types: INT32, INT64
type IntType struct {
	BitWidth int8 `thrift:"1,required"`
	IsSigned bool `thrift:"2,required"`
}

func (t *IntType) String() string {
	return fmt.Sprintf("INT(%d,%t)", t.BitWidth, t.IsSigned)
}

func (*IntType) FieldID() int16 { return 10 }

// Embedded JSON logical type annotation
//
// Allowed for physical types: BINARY
type JsonType struct{}

func (t *JsonType) String() string { return "JSON" }

func (*JsonType) FieldID() int16 { return 12 }

// Embedded BSON logical type annotation
//
// Allowed for physical types: BINARY
type BsonType struct{}

func (t *BsonType) String() string { return "BSON" }

func (*BsonType) FieldID() int16 { return 13 }

// Embedded Variant logical type annotation
//
// Allowed for physical types: BYTE_ARRAY (with embedded Variant binary).
//
// The canonical parquet-format thrift IDL declares an optional
// `specification_version` (i8) field on VariantType. Upstream parquet-go
// v0.29.0 modeled this as an empty struct, which works for *reading* (the
// unknown field id is silently skipped) but means the value is dropped on
// round-trip. By declaring the field explicitly we (a) decode it into a
// typed Go value, (b) preserve compatibility on round-trip writes, and
// (c) eliminate one source of "unknown thrift field" warnings when reading
// files written by newer parquet-cpp / parquet-mr / Arrow toolchains.
type VariantType struct {
	// SpecificationVersion records the version of the variant specification
	// the value was written with. Optional; absent in older files.
	SpecificationVersion int8 `thrift:"1,optional"`
}

func (*VariantType) String() string { return "VARIANT" }

func (*VariantType) FieldID() int16 { return 16 }

// Edge interpolation algorithm for Geography logical type
type EdgeInterpolationAlgorithm int32

const (
	Spherical EdgeInterpolationAlgorithm = 0
	Vincenty  EdgeInterpolationAlgorithm = 1
	Thomas    EdgeInterpolationAlgorithm = 2
	Andoyer   EdgeInterpolationAlgorithm = 3
	Karney    EdgeInterpolationAlgorithm = 4
)

const (
	SphericalName = "SPHERICAL"
	VincentyName  = "VINCENTY"
	ThomasName    = "THOMAS"
	AndoyerName   = "ANDOYER"
	KarneyName    = "KARNEY"
)

func (e EdgeInterpolationAlgorithm) String() string {
	switch e {
	case Spherical:
		return SphericalName
	case Vincenty:
		return VincentyName
	case Thomas:
		return ThomasName
	case Andoyer:
		return AndoyerName
	case Karney:
		return KarneyName
	default:
		return "EdgeInterpolationAlgorithm(?)"
	}
}

func (e *EdgeInterpolationAlgorithm) FromString(s string) error {
	switch strings.ToUpper(s) {
	case SphericalName:
		*e = Spherical
	case VincentyName:
		*e = Vincenty
	case ThomasName:
		*e = Thomas
	case AndoyerName:
		*e = Andoyer
	case KarneyName:
		*e = Karney
	default:
		return fmt.Errorf("invalid EdgeInterpolationAlgorithm: %q", s)
	}
	return nil
}

const (
	defaultCRS         = "OGC:CRS84"
	GeometryDefaultCRS = defaultCRS
)

// Embedded Geometry logical type annotation
//
// Geospatial features in the Well-Known Binary (WKB) format and edges interpolation
// is always linear/planar.
//
// A custom CRS can be set by the crs field. If unset, it defaults to "OGC:CRS84",
// which means that the geometries must be stored in longitude, latitude based on
// the WGS84 datum.
//
// Allowed for physical type: BYTE_ARRAY.
//
// See Geospatial.md for details.
type GeometryType struct {
	CRS string `thrift:"1,optional"`
}

func (t *GeometryType) String() string {
	crs := t.CRS
	if crs == "" {
		crs = GeometryDefaultCRS
	}
	return fmt.Sprintf("GEOMETRY(%q)", crs)
}

func (*GeometryType) FieldID() int16 { return 17 }

const GeographyDefaultCRS = defaultCRS

// Embedded Geography logical type annotation
//
// Geospatial features in the WKB format with an explicit (non-linear/non-planar)
// edges interpolation algorithm.
//
// A custom geographic CRS can be set by the crs field, where longitudes are
// bound by [-180, 180] and latitudes are bound by [-90, 90]. If unset, the CRS
// defaults to "OGC:CRS84".
//
// An optional algorithm can be set to correctly interpret edges interpolation
// of the geometries. If unset, the algorithm defaults to SPHERICAL.
//
// Allowed for physical type: BYTE_ARRAY.
//
// See Geospatial.md for details.
type GeographyType struct {
	CRS       string                     `thrift:"1,optional"`
	Algorithm EdgeInterpolationAlgorithm `thrift:"2,optional"`
}

func (t *GeographyType) String() string {
	crs := t.CRS
	if crs == "" {
		crs = GeographyDefaultCRS
	}
	return fmt.Sprintf("GEOGRAPHY(%q, %s)", crs, t.Algorithm)
}

func (*GeographyType) FieldID() int16 { return 18 }

// LogicalType annotations to replace ConvertedType.
//
// To maintain compatibility, implementations using LogicalType for a
// SchemaElement must also set the corresponding ConvertedType (if any)
// from the following table.
// LogicalTypeValue is the set of annotations a LogicalType union may hold. The
// FieldID method carries each member's thrift field id; see the member list in
// logicalTypeMembers for the full id mapping.
type LogicalTypeValue interface {
	thrift.UnionMember
	String() string
}

var logicalTypeMembers = []thrift.UnionMember{
	(*StringType)(nil),    // 1: use ConvertedType UTF8
	(*MapType)(nil),       // 2: use ConvertedType Map
	(*ListType)(nil),      // 3: use ConvertedType List
	(*EnumType)(nil),      // 4: use ConvertedType Enum
	(*DecimalType)(nil),   // 5: use ConvertedType Decimal + SchemaElement.{Scale, Precision}
	(*DateType)(nil),      // 6: use ConvertedType Date
	(*TimeType)(nil),      // 7: use ConvertedType TimeMicros or TimeMillis
	(*TimestampType)(nil), // 8: use ConvertedType TimestampMicros or TimestampMillis
	// 9: reserved for Interval
	(*IntType)(nil),       // 10: use ConvertedType Int* or Uint*
	(*NullType)(nil),      // 11: no compatible ConvertedType
	(*JsonType)(nil),      // 12: use ConvertedType JSON
	(*BsonType)(nil),      // 13: use ConvertedType BSON
	(*UUIDType)(nil),      // 14: no compatible ConvertedType
	(*Float16Type)(nil),   // 15: no compatible ConvertedType
	(*VariantType)(nil),   // 16: no compatible ConvertedType
	(*GeometryType)(nil),  // 17: no compatible ConvertedType
	(*GeographyType)(nil), // 18: no compatible ConvertedType
}

type LogicalType struct { // union
	Value LogicalTypeValue
}

func (*LogicalType) UnionMembers() []thrift.UnionMember { return logicalTypeMembers }

func (t *LogicalType) String() string {
	if t.Value == nil {
		return ""
	}
	return t.Value.String()
}

// Represents a element inside a schema definition.
//
//   - if it is a group (inner node) then type is undefined and num_children is
//     defined
//
//   - if it is a primitive type (leaf) then type is defined and num_children is
//     undefined
//
// The nodes are listed in depth first traversal order.
type SchemaElement struct {
	// Data type for this field. Not set if the current element is a non-leaf node.
	Type thrift.Null[Type] `thrift:"1,optional"`

	// If type is FixedLenByteArray, this is the byte length of the values.
	// Otherwise, if specified, this is the maximum bit length to store any of the values.
	// (e.g. a low cardinality INT col could have this set to 3).  Note that this is
	// in the schema, and therefore fixed for the entire file.
	TypeLength thrift.Null[int32] `thrift:"2,optional"`

	// repetition of the field. The root of the schema does not have a repetition_type.
	// All other nodes must have one.
	RepetitionType thrift.Null[FieldRepetitionType] `thrift:"3,optional"`

	// Name of the field in the schema.
	Name string `thrift:"4,required"`

	// Nested fields.  Since thrift does not support nested fields,
	// the nesting is flattened to a single list by a depth-first traversal.
	// The children count is used to construct the nested relationship.
	// This field is not set when the element is a primitive type
	NumChildren thrift.Null[int32] `thrift:"5,optional"`

	// DEPRECATED: When the schema is the result of a conversion from another model.
	// Used to record the original type to help with cross conversion.
	//
	// This is superseded by logicalType.
	ConvertedType thrift.Null[deprecated.ConvertedType] `thrift:"6,optional"`

	// DEPRECATED: Used when this column contains decimal data.
	// See the DECIMAL converted type for more details.
	//
	// This is superseded by using the DecimalType annotation in logicalType.
	Scale     thrift.Null[int32] `thrift:"7,optional"`
	Precision thrift.Null[int32] `thrift:"8,optional"`

	// When the original schema supports field ids, this will save the
	// original field id in the parquet schema.
	FieldID int32 `thrift:"9,optional"`

	// The logical type of this SchemaElement
	//
	// LogicalType replaces ConvertedType, but ConvertedType is still required
	// for some logical types to ensure forward-compatibility in format v1.
	LogicalType LogicalType `thrift:"10,optional"`
}

// Encodings supported by Parquet. Not all encodings are valid for all types.
// These enums are also used to specify the encoding of definition and
// repetition levels. See the accompanying doc for the details of the more
// complicated encodings.
type Encoding int32

const (
	// Default encoding.
	// Boolean - 1 bit per value. 0 is false; 1 is true.
	// Int32 - 4 bytes per value. Stored as little-endian.
	// Int64 - 8 bytes per value. Stored as little-endian.
	// Float - 4 bytes per value. IEEE. Stored as little-endian.
	// Double - 8 bytes per value. IEEE. Stored as little-endian.
	// ByteArray - 4 byte length stored as little endian, followed by bytes.
	// FixedLenByteArray - Just the bytes.
	Plain Encoding = 0

	// Group VarInt encoding for Int32/Int64.
	// This encoding is deprecated. It was never used.
	// GroupVarInt Encoding = 1

	// Deprecated: Dictionary encoding. The values in the dictionary are encoded
	// in the plain type.
	// In a data page use RLEDictionary instead.
	// In a Dictionary page use Plain instead.
	PlainDictionary Encoding = 2

	// Group packed run length encoding. Usable for definition/repetition levels
	// encoding and Booleans (on one bit: 0 is false 1 is true.)
	RLE Encoding = 3

	// Bit packed encoding. This can only be used if the data has a known max
	// width. Usable for definition/repetition levels encoding.
	BitPacked Encoding = 4

	// Delta encoding for integers. This can be used for int columns and works best
	// on sorted data.
	DeltaBinaryPacked Encoding = 5

	// Encoding for byte arrays to separate the length values and the data.
	// The lengths are encoded using DeltaBinaryPacked.
	DeltaLengthByteArray Encoding = 6

	// Incremental-encoded byte array. Prefix lengths are encoded using DELTA_BINARY_PACKED.
	// Suffixes are stored as delta length byte arrays.
	DeltaByteArray Encoding = 7

	// Dictionary encoding: the ids are encoded using the RLE encoding
	RLEDictionary Encoding = 8

	// Encoding for floating-point data.
	// K byte-streams are created where K is the size in bytes of the data type.
	// The individual bytes of an FP value are scattered to the corresponding stream and
	// the streams are concatenated.
	// This itself does not reduce the size of the data but can lead to better compression
	// afterwards.
	ByteStreamSplit Encoding = 9

	// Adaptive Lossless floating-Point encoding for FLOAT and DOUBLE.
	ALP Encoding = 10
)

func (e Encoding) String() string {
	switch e {
	case Plain:
		return "PLAIN"
	case PlainDictionary:
		return "PLAIN_DICTIONARY"
	case RLE:
		return "RLE"
	case BitPacked:
		return "BIT_PACKED"
	case DeltaBinaryPacked:
		return "DELTA_BINARY_PACKED"
	case DeltaLengthByteArray:
		return "DELTA_LENGTH_BYTE_ARRAY"
	case DeltaByteArray:
		return "DELTA_BYTE_ARRAY"
	case RLEDictionary:
		return "RLE_DICTIONARY"
	case ByteStreamSplit:
		return "BYTE_STREAM_SPLIT"
	case ALP:
		return "ALP"
	default:
		return "Encoding(?)"
	}
}

// Supported compression algorithms.
//
// Codecs added in format version X.Y can be read by readers based on X.Y and later.
// Codec support may vary between readers based on the format version and
// libraries available at runtime.
//
// See Compression.md for a detailed specification of these algorithms.
type CompressionCodec int32

const (
	Uncompressed CompressionCodec = 0
	Snappy       CompressionCodec = 1
	Gzip         CompressionCodec = 2
	LZO          CompressionCodec = 3
	Brotli       CompressionCodec = 4 // Added in 2.4
	Lz4          CompressionCodec = 5 // DEPRECATED (Added in 2.4)
	Zstd         CompressionCodec = 6 // Added in 2.4
	Lz4Raw       CompressionCodec = 7 // Added in 2.9
)

func (c CompressionCodec) String() string {
	switch c {
	case Uncompressed:
		return "UNCOMPRESSED"
	case Snappy:
		return "SNAPPY"
	case Gzip:
		return "GZIP"
	case LZO:
		return "LZO"
	case Brotli:
		return "BROTLI"
	case Lz4:
		return "LZ4"
	case Zstd:
		return "ZSTD"
	case Lz4Raw:
		return "LZ4_RAW"
	default:
		return "CompressionCodec(?)"
	}
}

type PageType int32

const (
	DataPage       PageType = 0
	IndexPage      PageType = 1
	DictionaryPage PageType = 2
	// Version 2 is indicated in the PageHeader and the use of DataPageHeaderV2,
	// and allows you to read repetition and definition level data without
	// decompressing the Page.
	DataPageV2 PageType = 3
)

func (p PageType) String() string {
	switch p {
	case DataPage:
		return "DATA_PAGE"
	case IndexPage:
		return "INDEX_PAGE"
	case DictionaryPage:
		return "DICTIONARY_PAGE"
	case DataPageV2:
		return "DATA_PAGE_V2"
	default:
		return "PageType(?)"
	}
}

// Enum to annotate whether lists of min/max elements inside ColumnIndex
// are ordered and if so, in which direction.
type BoundaryOrder int32

const (
	Unordered  BoundaryOrder = 0
	Ascending  BoundaryOrder = 1
	Descending BoundaryOrder = 2
)

func (b BoundaryOrder) String() string {
	switch b {
	case Unordered:
		return "UNORDERED"
	case Ascending:
		return "ASCENDING"
	case Descending:
		return "DESCENDING"
	default:
		return "BoundaryOrder(?)"
	}
}

// Data page header.
type DataPageHeader struct {
	// Number of values, including NULLs, in this data page.
	NumValues int32 `thrift:"1,required"`

	// Encoding used for this data page.
	Encoding Encoding `thrift:"2,required"`

	// Encoding used for definition levels.
	DefinitionLevelEncoding Encoding `thrift:"3,required"`

	// Encoding used for repetition levels.
	RepetitionLevelEncoding Encoding `thrift:"4,required"`

	// Optional statistics for the data in this page.
	// The writezero tag supports writezero fields of Statistics.
	Statistics Statistics `thrift:"5,optional,writezero"`
}

type IndexPageHeader struct {
	// TODO
}

// The dictionary page must be placed at the first position of the column chunk
// if it is partly or completely dictionary encoded. At most one dictionary page
// can be placed in a column chunk.
type DictionaryPageHeader struct {
	// Number of values in the dictionary.
	NumValues int32 `thrift:"1,required"`

	// Encoding using this dictionary page.
	Encoding Encoding `thrift:"2,required"`

	// If true, the entries in the dictionary are sorted in ascending order.
	IsSorted bool `thrift:"3,optional"`
}

// New page format allowing reading levels without decompressing the data
// Repetition and definition levels are uncompressed
// The remaining section containing the data is compressed if is_compressed is
// true.
type DataPageHeaderV2 struct {
	// Number of values, including NULLs, in this data page.
	NumValues int32 `thrift:"1,required"`
	// Number of NULL values, in this data page.
	// Number of non-null = num_values - num_nulls which is also the number of
	// values in the data section.
	NumNulls int32 `thrift:"2,required"`
	// Number of rows in this data page. which means pages change on record boundaries (r = 0).
	NumRows int32 `thrift:"3,required"`
	// Encoding used for data in this page.
	Encoding Encoding `thrift:"4,required"`

	// Repetition levels and definition levels are always using RLE (without size in it).

	// Length of the definition levels.
	DefinitionLevelsByteLength int32 `thrift:"5,required"`
	// Length of the repetition levels.
	RepetitionLevelsByteLength int32 `thrift:"6,required"`

	// Whether the values are compressed.
	// Which means the section of the page between
	// definition_levels_byte_length + repetition_levels_byte_length + 1 and compressed_page_size (included)
	// is compressed with the compression_codec.
	// If missing it is considered compressed.
	IsCompressed thrift.Null[bool] `thrift:"7,optional"`

	// Optional statistics for the data in this page.
	// The writezero tag supports writezero fields of Statistics.
	Statistics Statistics `thrift:"8,optional,writezero"`
}

// Block-based algorithm type annotation.
type SplitBlockAlgorithm struct{}

func (*SplitBlockAlgorithm) FieldID() int16 { return 1 }

// BloomFilterAlgorithmValue is the set of algorithms a BloomFilterAlgorithm
// union may hold.
type BloomFilterAlgorithmValue interface {
	thrift.UnionMember
}

var bloomFilterAlgorithmMembers = []thrift.UnionMember{
	(*SplitBlockAlgorithm)(nil), // 1
}

// The algorithm used in Bloom filter.
type BloomFilterAlgorithm struct { // union
	Value BloomFilterAlgorithmValue
}

func (*BloomFilterAlgorithm) UnionMembers() []thrift.UnionMember {
	return bloomFilterAlgorithmMembers
}

// Hash strategy type annotation. xxHash is an extremely fast non-cryptographic
// hash algorithm. It uses 64 bits version of xxHash.
type XxHash struct{}

func (*XxHash) FieldID() int16 { return 1 }

// BloomFilterHashValue is the set of hash functions a BloomFilterHash union may
// hold.
type BloomFilterHashValue interface {
	thrift.UnionMember
}

var bloomFilterHashMembers = []thrift.UnionMember{
	(*XxHash)(nil), // 1
}

// The hash function used in Bloom filter. This function takes the hash of a
// column value using plain encoding.
type BloomFilterHash struct { // union
	Value BloomFilterHashValue
}

func (*BloomFilterHash) UnionMembers() []thrift.UnionMember { return bloomFilterHashMembers }

// The compression used in the Bloom filter.
type BloomFilterUncompressed struct{}
type BloomFilterGzip struct{}

func (*BloomFilterUncompressed) FieldID() int16 { return 1 }
func (*BloomFilterGzip) FieldID() int16         { return 2 }

// BloomFilterCompressionValue is the set of compressions a
// BloomFilterCompression union may hold.
type BloomFilterCompressionValue interface {
	thrift.UnionMember
}

var bloomFilterCompressionMembers = []thrift.UnionMember{
	(*BloomFilterUncompressed)(nil), // 1
	(*BloomFilterGzip)(nil),         // 2
}

type BloomFilterCompression struct { // union
	Value BloomFilterCompressionValue
}

func (*BloomFilterCompression) UnionMembers() []thrift.UnionMember {
	return bloomFilterCompressionMembers
}

// Bloom filter header is stored at beginning of Bloom filter data of each column
// and followed by its bitset.
type BloomFilterHeader struct {
	// The size of bitset in bytes.
	NumBytes int32 `thrift:"1,required"`
	// The algorithm for setting bits.
	Algorithm BloomFilterAlgorithm `thrift:"2,required"`
	// The hash function used for Bloom filter.
	Hash BloomFilterHash `thrift:"3,required"`
	// The compression used in the Bloom filter.
	Compression BloomFilterCompression `thrift:"4,required"`
}

type PageHeader struct {
	// The type of the page indicates which of the *Header fields below is set.
	Type PageType `thrift:"1,required"`

	// Uncompressed page size in bytes (not including this header).
	UncompressedPageSize int32 `thrift:"2,required"`

	// Compressed (and potentially encrypted) page size in bytes, not including
	// this header.
	CompressedPageSize int32 `thrift:"3,required"`

	// The 32bit CRC for the page, to be be calculated as follows:
	// - Using the standard CRC32 algorithm
	// - On the data only, i.e. this header should not be included. 'Data'
	//   hereby refers to the concatenation of the repetition levels, the
	//   definition levels and the column value, in this exact order.
	// - On the encoded versions of the repetition levels, definition levels and
	//   column values.
	// - On the compressed versions of the repetition levels, definition levels
	//   and column values where possible;
	//   - For v1 data pages, the repetition levels, definition levels and column
	//     values are always compressed together. If a compression scheme is
	//     specified, the CRC shall be calculated on the compressed version of
	//     this concatenation. If no compression scheme is specified, the CRC
	//     shall be calculated on the uncompressed version of this concatenation.
	//   - For v2 data pages, the repetition levels and definition levels are
	//     handled separately from the data and are never compressed (only
	//     encoded). If a compression scheme is specified, the CRC shall be
	//     calculated on the concatenation of the uncompressed repetition levels,
	//     uncompressed definition levels and the compressed column values.
	//     If no compression scheme is specified, the CRC shall be calculated on
	//     the uncompressed concatenation.
	// - In encrypted columns, CRC is calculated after page encryption; the
	//   encryption itself is performed after page compression (if compressed)
	// If enabled, this allows for disabling checksumming in HDFS if only a few
	// pages need to be read.
	CRC int32 `thrift:"4,optional"`

	// Headers for page specific data. One only will be set.
	DataPageHeader       thrift.Null[DataPageHeader]       `thrift:"5,optional"`
	IndexPageHeader      thrift.Null[IndexPageHeader]      `thrift:"6,optional"`
	DictionaryPageHeader thrift.Null[DictionaryPageHeader] `thrift:"7,optional"`
	DataPageHeaderV2     thrift.Null[DataPageHeaderV2]     `thrift:"8,optional"`
}

// Wrapper struct to store key values.
type KeyValue struct {
	Key string `thrift:"1,required"`
	// value is optional in the format. The writezero tag keeps field 2 in
	// files we write when the string is empty: readers that require the
	// field (parquet-go before this change) reject a missing one. An omitted
	// value decodes as the empty string because this field is a string. The
	// key is still present.
	// https://github.com/apache/parquet-format/blob/5cc18cae643835b19f869d3cffb085cd3c04eb15/src/main/thrift/parquet.thrift#L883-L886
	Value string `thrift:"2,writezero"`
}

// Wrapper struct to specify sort order.
type SortingColumn struct {
	// The column index (in this row group)
	ColumnIdx int32 `thrift:"1,required"`

	// If true, indicates this column is sorted in descending order.
	Descending bool `thrift:"2,required"`

	// If true, nulls will come before non-null values, otherwise,
	// nulls go at the end.
	NullsFirst bool `thrift:"3,required"`
}

// Statistics of a given page type and encoding.
type PageEncodingStats struct {
	// The page type (data/dic/...).
	PageType PageType `thrift:"1,required"`

	// Encoding of the page.
	Encoding Encoding `thrift:"2,required"`

	// Number of pages of this type with this encoding.
	Count int32 `thrift:"3,required"`
}

// Description for column metadata.
type ColumnMetaData struct {
	// Type of this column.
	Type Type `thrift:"1,required"`

	// Set of all encodings used for this column. The purpose is to validate
	// whether we can decode those pages.
	Encoding thrift.Slice[Encoding] `thrift:"2,required"`

	// Path in schema.
	PathInSchema thrift.Slice[string] `thrift:"3,required"`

	// Compression codec.
	Codec CompressionCodec `thrift:"4,required"`

	// Number of values in this column.
	NumValues int64 `thrift:"5,required"`

	// Total byte size of all uncompressed pages in this column chunk (including the headers).
	TotalUncompressedSize int64 `thrift:"6,required"`

	// Total byte size of all compressed, and potentially encrypted, pages
	// in this column chunk (including the headers).
	TotalCompressedSize int64 `thrift:"7,required"`

	// Optional key/value metadata.
	KeyValueMetadata thrift.Slice[KeyValue] `thrift:"8,optional"`

	// Byte offset from beginning of file to first data page.
	DataPageOffset int64 `thrift:"9,required"`

	// Byte offset from beginning of file to root index page.
	IndexPageOffset int64 `thrift:"10,optional"`

	// Byte offset from the beginning of file to first (only) dictionary page.
	DictionaryPageOffset int64 `thrift:"11,optional"`

	// optional statistics for this column chunk.
	// The writezero tag supports writezero fields of Statistics.
	Statistics Statistics `thrift:"12,optional,writezero"`

	// Set of all encodings used for pages in this column chunk.
	// This information can be used to determine if all data pages are
	// dictionary encoded for example.
	EncodingStats thrift.Slice[PageEncodingStats] `thrift:"13,optional"`

	// Byte offset from beginning of file to Bloom filter data.
	BloomFilterOffset int64 `thrift:"14,optional"`

	// Size of Bloom filter data including the serialized header, in bytes.
	// Added in 2.10 so readers may not read this field from old files and
	// it can be obtained after the BloomFilterHeader has been deserialized.
	// Writers should write this field so readers can read the bloom filter
	// in a single I/O.
	BloomFilterLength int32 `thrift:"15,optional"`

	// Optional statistics to help estimate total memory when converted to in-memory
	// representations. The histograms contained in these statistics can
	// also be useful in some cases for more fine-grained nullability/list length
	// filter pushdown.
	SizeStatistics SizeStatistics `thrift:"16,optional"`

	// Optional statistics specific for Geometry and Geography logical types
	GeospatialStatistics GeospatialStatistics `thrift:"17,optional"`
}

type EncryptionWithFooterKey struct{}

type EncryptionWithColumnKey struct {
	// Column path in schema.
	PathInSchema thrift.Slice[string] `thrift:"1,required"`

	// Retrieval metadata of column encryption key.
	KeyMetadata []byte `thrift:"2,optional"`
}

func (*EncryptionWithFooterKey) FieldID() int16 { return 1 }
func (*EncryptionWithColumnKey) FieldID() int16 { return 2 }

// ColumnCryptoMetaDataValue is the set of key references a
// ColumnCryptoMetaData union may hold.
type ColumnCryptoMetaDataValue interface {
	thrift.UnionMember
}

var columnCryptoMetaDataMembers = []thrift.UnionMember{
	(*EncryptionWithFooterKey)(nil), // 1
	(*EncryptionWithColumnKey)(nil), // 2
}

type ColumnCryptoMetaData struct { // union
	Value ColumnCryptoMetaDataValue
}

func (*ColumnCryptoMetaData) UnionMembers() []thrift.UnionMember {
	return columnCryptoMetaDataMembers
}

type ColumnChunk struct {
	// File where column data is stored.  If not set, assumed to be same file as
	// metadata.  This path is relative to the current file.
	FilePath string `thrift:"1,optional"`

	// Byte offset in file_path to the ColumnMetaData.
	FileOffset int64 `thrift:"2,required"`

	// Column metadata for this chunk. This is the same content as what is at
	// file_path/file_offset. Having it here has it replicated in the file
	// metadata.
	MetaData ColumnMetaData `thrift:"3,optional"`

	// File offset of ColumnChunk's OffsetIndex.
	OffsetIndexOffset int64 `thrift:"4,optional"`

	// Size of ColumnChunk's OffsetIndex, in bytes.
	OffsetIndexLength int32 `thrift:"5,optional"`

	// File offset of ColumnChunk's ColumnIndex.
	ColumnIndexOffset int64 `thrift:"6,optional"`

	// Size of ColumnChunk's ColumnIndex, in bytes.
	ColumnIndexLength int32 `thrift:"7,optional"`

	// Crypto metadata of encrypted columns.
	CryptoMetadata ColumnCryptoMetaData `thrift:"8,optional"`

	// Encrypted column metadata for this chunk.
	EncryptedColumnMetadata []byte `thrift:"9,optional"`
}

type RowGroup struct {
	// Metadata for each column chunk in this row group.
	// This list must have the same order as the SchemaElement list in FileMetaData.
	Columns thrift.Slice[ColumnChunk] `thrift:"1,required"`

	// Total byte size of all the uncompressed column data in this row group.
	TotalByteSize int64 `thrift:"2,required"`

	// Number of rows in this row group.
	NumRows int64 `thrift:"3,required"`

	// If set, specifies a sort ordering of the rows in this RowGroup.
	// The sorting columns can be a subset of all the columns.
	SortingColumns thrift.Slice[SortingColumn] `thrift:"4,optional"`

	// Byte offset from beginning of file to first page (data or dictionary)
	// in this row group
	FileOffset int64 `thrift:"5,optional"`

	// Total byte size of all compressed (and potentially encrypted) column data
	// in this row group.
	TotalCompressedSize int64 `thrift:"6,optional"`

	// Row group ordinal in the file.
	// The writezero tag ensures ordinal 0 is serialized; without it, Ordinal=0
	// would be omitted while Ordinal=1,2,... would be written, which breaks
	// readers with strict validation for row group ordinals.
	Ordinal int16 `thrift:"7,optional,writezero"`
}

// Reset clears r in place, retaining allocated capacity for reuse. Elements
// of the retained slices are recursively cleared so that values from a
// previous thrift decode cannot leak into the next one (the decoder only
// writes fields present in its input).
func (r *RowGroup) Reset() {
	for i := range r.Columns {
		r.Columns[i].Reset()
	}
	r.Columns = r.Columns[:0]
	r.TotalByteSize = 0
	r.NumRows = 0
	clear(r.SortingColumns)
	r.SortingColumns = r.SortingColumns[:0]
	r.FileOffset = 0
	r.TotalCompressedSize = 0
	r.Ordinal = 0
}

// Empty struct to signal the order defined by the physical or logical type.
type TypeDefinedOrder struct{}

func (*TypeDefinedOrder) FieldID() int16 { return 1 }

// IEEE754TotalOrder indicates IEEE 754 total order for floating-point values.
type IEEE754TotalOrder struct{}

func (*IEEE754TotalOrder) FieldID() int16 { return 2 }

// Int96TimestampOrder indicates chronological order for INT96 timestamps.
type Int96TimestampOrder struct{}

func (*Int96TimestampOrder) FieldID() int16 { return 3 }

// ColumnOrderValue is the set of orderings a ColumnOrder union may hold.
type ColumnOrderValue interface {
	thrift.UnionMember
}

var columnOrderMembers = []thrift.UnionMember{
	(*TypeDefinedOrder)(nil),    // 1
	(*IEEE754TotalOrder)(nil),   // 2
	(*Int96TimestampOrder)(nil), // 3
}

// Union to specify the order used for the min_value and max_value fields for a
// column. This union takes the role of an enhanced enum that allows rich
// elements (which will be needed for a collation-based ordering in the future).
//
// Possible values are:
//
//	TypeDefinedOrder - the column uses the order defined by its logical or
//	                   physical type (if there is no logical type).
//	IEEE754TotalOrder - the floating-point column uses IEEE 754 total order.
//	Int96TimestampOrder - the INT96 column uses chronological timestamp order.
//
// If the reader does not support the value of this union, min and max stats
// for this column should be ignored.
type ColumnOrder struct { // union
	// The sort orders for logical types are:
	//   UTF8 - unsigned byte-wise comparison
	//   INT8 - signed comparison
	//   INT16 - signed comparison
	//   INT32 - signed comparison
	//   INT64 - signed comparison
	//   UINT8 - unsigned comparison
	//   UINT16 - unsigned comparison
	//   UINT32 - unsigned comparison
	//   UINT64 - unsigned comparison
	//   DECIMAL - signed comparison of the represented value
	//   DATE - signed comparison
	//   TIME_MILLIS - signed comparison
	//   TIME_MICROS - signed comparison
	//   TIMESTAMP_MILLIS - signed comparison
	//   TIMESTAMP_MICROS - signed comparison
	//   INTERVAL - unsigned comparison
	//   JSON - unsigned byte-wise comparison
	//   BSON - unsigned byte-wise comparison
	//   ENUM - unsigned byte-wise comparison
	//   LIST - undefined
	//   MAP - undefined
	//   VARIANT - undefined
	//   GEOMETRY - undefined
	//   GEOGRAPHY - undefined
	//
	// In the absence of logical types, the sort order is determined by the physical type:
	//   BOOLEAN - false, true
	//   INT32 - signed comparison
	//   INT64 - signed comparison
	//   INT96 (only used for legacy timestamps) - undefined
	//   FLOAT - signed comparison of the represented value (*)
	//   DOUBLE - signed comparison of the represented value (*)
	//   BYTE_ARRAY - unsigned byte-wise comparison
	//   FIXED_LEN_BYTE_ARRAY - unsigned byte-wise comparison
	//
	// (*) Because the sorting order is not specified properly for floating
	//     point values (relations vs. total ordering) the following
	//     compatibility rules should be applied when reading statistics:
	//     - If the min is a NaN, it should be ignored.
	//     - If the max is a NaN, it should be ignored.
	//     - If the min is +0, the row group may contain -0 values as well.
	//     - If the max is -0, the row group may contain +0 values as well.
	//     - When looking for NaN values, min and max should be ignored.
	Value ColumnOrderValue
}

func (*ColumnOrder) UnionMembers() []thrift.UnionMember { return columnOrderMembers }

type PageLocation struct {
	// Offset of the page in the file.
	Offset int64 `thrift:"1,required"`

	// Size of the page, including header. Sum of compressed_page_size and
	// header length.
	CompressedPageSize int32 `thrift:"2,required"`

	// Index within the RowGroup of the first row of the page; this means
	// pages change on record boundaries (r = 0).
	FirstRowIndex int64 `thrift:"3,required"`
}

type OffsetIndex struct {
	// PageLocations, ordered by increasing PageLocation.offset. It is required
	// that page_locations[i].first_row_index < page_locations[i+1].first_row_index.
	PageLocations thrift.Slice[PageLocation] `thrift:"1,required"`

	// Unencoded/uncompressed size for BYTE_ARRAY types.
	//
	// See documention for unencoded_byte_array_data_bytes in SizeStatistics for
	// more details on this field.
	UnencodedByteArrayDataBytes thrift.Slice[int64] `thrift:"2,optional"`
}

func (o *OffsetIndex) Reset() {
	for k := range o.PageLocations {
		o.PageLocations[k].Offset = 0
		o.PageLocations[k].CompressedPageSize = 0
		o.PageLocations[k].FirstRowIndex = 0
	}
	o.PageLocations = o.PageLocations[:0]
	o.UnencodedByteArrayDataBytes = o.UnencodedByteArrayDataBytes[:0]
}

// Description for ColumnIndex.
// Each <array-field>[i] refers to the page at OffsetIndex.PageLocations[i]
type ColumnIndex struct {
	// A list of Boolean values to determine the validity of the corresponding
	// min and max values. If true, a page contains only null values, and writers
	// have to set the corresponding entries in min_values and max_values to
	// byte[0], so that all lists have the same length. If false, the
	// corresponding entries in min_values and max_values must be valid.
	NullPages thrift.Slice[bool] `thrift:"1,required"`

	// Two lists containing lower and upper bounds for the values of each page
	// determined by the ColumnOrder of the column. These may be the actual
	// minimum and maximum values found on a page, but can also be (more compact)
	// values that do not exist on a page. For example, instead of storing ""Blart
	// Versenwald III", a writer may set min_values[i]="B", max_values[i]="C".
	// Such more compact values must still be valid values within the column's
	// logical type. Readers must make sure that list entries are populated before
	// using them by inspecting null_pages.
	MinValues thrift.Slice[[]byte] `thrift:"2,required"`
	MaxValues thrift.Slice[[]byte] `thrift:"3,required"`

	// Stores whether both min_values and max_values are ordered and if so, in
	// which direction. This allows readers to perform binary searches in both
	// lists. Readers cannot assume that max_values[i] <= min_values[i+1], even
	// if the lists are ordered.
	BoundaryOrder BoundaryOrder `thrift:"4,required"`

	// A list containing the number of null values for each page.
	// The writezero tag satisfies spec:
	// "Writers SHOULD always write this field even if no null values are present or the column is not nullable."
	// https://github.com/apache/parquet-format/blob/apache-parquet-format-2.12.0/src/main/thrift/parquet.thrift#L1197-L1198
	NullCounts thrift.Slice[int64] `thrift:"5,optional,writezero"`

	// Contains repetition level histograms for each page
	// concatenated together.  The repetition_level_histogram field on
	// SizeStatistics contains more details.
	//
	// When present the length should always be (number of pages *
	// (max_repetition_level + 1)) elements.
	//
	// Element 0 is the first element of the histogram for the first page.
	// Element (max_repetition_level + 1) is the first element of the histogram
	// for the second page.
	RepetitionLevelHistogram thrift.Slice[int64] `thrift:"6,optional"`

	// Same as repetition_level_histograms except for definitions levels.
	DefinitionLevelHistogram thrift.Slice[int64] `thrift:"7,optional"`

	// NaNCounts[i] counts NaN values on page i. If the list is absent,
	// the number of NaNs on each page is unknown.
	NaNCounts thrift.Slice[int64] `thrift:"8,optional"`
}

func (c *ColumnIndex) Reset() {
	c.DefinitionLevelHistogram = c.DefinitionLevelHistogram[:0]
	c.RepetitionLevelHistogram = c.RepetitionLevelHistogram[:0]
	c.NullCounts = c.NullCounts[:0]
	c.NaNCounts = c.NaNCounts[:0]
	c.NullPages = c.NullPages[:0]
	c.BoundaryOrder = 0
	for k := range c.MaxValues {
		c.MaxValues[k] = c.MaxValues[k][:0]
	}
	c.MaxValues = c.MaxValues[:0]
	for k := range c.MinValues {
		c.MinValues[k] = c.MinValues[k][:0]
	}
	c.MinValues = c.MinValues[:0]
}

type AesGcmV1 struct {
	// AAD prefix.
	AadPrefix []byte `thrift:"1,optional"`

	// Unique file identifier part of AAD suffix.
	AadFileUnique []byte `thrift:"2,optional"`

	// In files encrypted with AAD prefix without storing it,
	// readers must supply the prefix.
	SupplyAadPrefix bool `thrift:"3,optional"`
}

type AesGcmCtrV1 struct {
	// AAD prefix.
	AadPrefix []byte `thrift:"1,optional"`

	// Unique file identifier part of AAD suffix.
	AadFileUnique []byte `thrift:"2,optional"`

	// In files encrypted with AAD prefix without storing it,
	// readers must supply the prefix.
	SupplyAadPrefix bool `thrift:"3,optional"`
}

func (*AesGcmV1) FieldID() int16    { return 1 }
func (*AesGcmCtrV1) FieldID() int16 { return 2 }

// EncryptionAlgorithmValue is the set of algorithms an EncryptionAlgorithm
// union may hold.
type EncryptionAlgorithmValue interface {
	thrift.UnionMember
}

var encryptionAlgorithmMembers = []thrift.UnionMember{
	(*AesGcmV1)(nil),    // 1
	(*AesGcmCtrV1)(nil), // 2
}

type EncryptionAlgorithm struct { // union
	Value EncryptionAlgorithmValue
}

func (*EncryptionAlgorithm) UnionMembers() []thrift.UnionMember {
	return encryptionAlgorithmMembers
}

// Description for file metadata.
type FileMetaData struct {
	// Version of this file.
	Version int32 `thrift:"1,required"`

	// Parquet schema for this file.  This schema contains metadata for all the columns.
	// The schema is represented as a tree with a single root.  The nodes of the tree
	// are flattened to a list by doing a depth-first traversal.
	// The column metadata contains the path in the schema for that column which can be
	// used to map columns to nodes in the schema.
	// The first element is the root.
	Schema thrift.Slice[SchemaElement] `thrift:"2,required"`

	// Number of rows in this file.
	NumRows int64 `thrift:"3,required"`

	// Row groups in this file.
	RowGroups thrift.Slice[RowGroup] `thrift:"4,required"`

	// Optional key/value metadata.
	KeyValueMetadata thrift.Slice[KeyValue] `thrift:"5,optional"`

	// String for application that wrote this file.  This should be in the format
	// <Application> version <App Version> (build <App Build Hash>).
	// e.g. impala version 1.0 (build 6cf94d29b2b7115df4de2c06e2ab4326d721eb55)
	CreatedBy string `thrift:"6,optional"`

	// Sort order used for the min_value and max_value fields in the Statistics
	// objects and the min_values and max_values fields in the ColumnIndex
	// objects of each column in this file. Sort orders are listed in the order
	// matching the columns in the schema. The indexes are not necessary the same
	// though, because only leaf nodes of the schema are represented in the list
	// of sort orders.
	//
	// Without column_orders, the meaning of the min_value and max_value fields
	// in the Statistics object and the ColumnIndex object is undefined. To ensure
	// well-defined behavior, if these fields are written to a Parquet file,
	// column_orders must be written as well.
	//
	// The obsolete min and max fields in the Statistics object are always sorted
	// by signed comparison regardless of column_orders.
	ColumnOrders thrift.Slice[ColumnOrder] `thrift:"7,optional"`

	// Encryption algorithm. This field is set only in encrypted files
	// with plaintext footer. Files with encrypted footer store algorithm id
	// in FileCryptoMetaData structure.
	EncryptionAlgorithm EncryptionAlgorithm `thrift:"8,optional"`

	// Retrieval metadata of key used for signing the footer.
	// Used only in encrypted files with plaintext footer.
	FooterSigningKeyMetadata []byte `thrift:"9,optional"`
}

// Crypto metadata for files with encrypted footer.
type FileCryptoMetaData struct {
	// Encryption algorithm. This field is only used for files
	// with encrypted footer. Files with plaintext footer store algorithm id
	// inside footer (FileMetaData structure).
	EncryptionAlgorithm EncryptionAlgorithm `thrift:"1,required"`

	// Retrieval metadata of key used for encryption of footer,
	// and (possibly) columns.
	KeyMetadata []byte `thrift:"2,optional"`
}
