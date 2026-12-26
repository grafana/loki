package mmdbdata

import "github.com/oschwald/maxminddb-golang/v2/internal/decoder"

// Kind represents MMDB data kinds. String names the kind. IsContainer
// reports whether the kind is KindMap or KindSlice, and IsScalar whether it
// is a scalar kind.
//
//	func (Kind) String() string
//	func (Kind) IsContainer() bool
//	func (Kind) IsScalar() bool
type Kind = decoder.Kind

// KindSet is an immutable set of MMDB kinds. Contains reports membership and
// String returns a stable human-readable representation.
//
//	func (KindSet) Contains(Kind) bool
//	func (KindSet) String() string
type KindSet = decoder.KindSet

// Decoder provides stateful methods for decoding MMDB data:
//
//	func (*Decoder) Cursor() Cursor
//	func (*Decoder) CursorAt(uint) Cursor
//	func (*Decoder) Advance(Cursor) error
//	func (*Decoder) ReadBool() (bool, error)
//	func (*Decoder) ReadString() (string, error)
//	func (*Decoder) ReadBytes() ([]byte, error)
//	func (*Decoder) ReadFloat32() (float32, error)
//	func (*Decoder) ReadFloat64() (float64, error)
//	func (*Decoder) ReadInt32() (int32, error)
//	func (*Decoder) ReadUint16() (uint16, error)
//	func (*Decoder) ReadUint32() (uint32, error)
//	func (*Decoder) ReadUint64() (uint64, error)
//	func (*Decoder) ReadUint128() (high uint64, low uint64, err error)
//	func (*Decoder) ReadMap() (iter.Seq2[[]byte, error], uint, error)
//	func (*Decoder) ReadSlice() (iter.Seq[error], uint, error)
//	func (*Decoder) SkipValue() error
//	func (*Decoder) PeekKind() (Kind, error)
//	func (*Decoder) Offset() uint
//
// A scalar read leaves the decoder at the value that it read, so a second
// read returns the same value. To move to the next value, call SkipValue, or
// pass the cursor that a Cursor read returned to Advance. In a range over an
// iterator from ReadMap or ReadSlice, read the current value with the
// decoder. The iterator moves to the next entry. Offset returns the offset
// of the current value. If a pointer there cannot be resolved, it returns
// the offset of the pointer. Use Cursor.Offset to get that error.
//
// Cursor returns a cursor at the decoder's current value. CursorAt returns a
// cursor at an offset in the same input buffer without changing that position.
// The cursors share the decoder's cache and validate their offsets when read.
// Independent cursors can be read concurrently while the buffer remains valid
// and unchanged. Advance checks decoder identity and the successor's recorded
// origin. Successors from MapReader.End rely on correct caller-counted traversal.
// Cursor.Map tracks the outer traversal but still relies on correct successors
// from nested MapReader traversal.
//
// ReadBytes and keys yielded by ReadMap are read-only slices that alias the
// decoder input; copy their contents before retaining or modifying them.
//
// After a range of an iterator from ReadMap or ReadSlice, the decoder is
// directly after the map or slice, or after the pointer that led to it. Each
// range of the same iterator starts at the first entry and ends at this
// position, unless the iterator yields an error. After such an error, the
// position of the decoder is not defined.
//
// When a range stops early and no pointer led to the map or slice, the
// iterator skips the rest of the map or slice. The rest includes the current
// value if the caller did not read it. The iterator has no way to report an
// error from that skip. If the skip fails, as for a truncated map or slice,
// the position of the decoder is also not defined. To detect such data, range
// to the end.
type Decoder = decoder.Decoder

// Cursor identifies a value in MMDB data. Its zero value is invalid.
// Successful scalar reads, Skip, and Unmarshal return the successor of the
// complete input value. UnmarshalCursor checks its callback's returned decoder
// identity and recorded origin. Container iterators check these properties for
// each value successor without rescanning the value. ReadMapKey instead returns
// a cursor positioned at the corresponding map value. Obtain an initial cursor from
// Decoder.Cursor or Decoder.CursorAt. MapReader.End records the map origin but
// relies on the caller to supply its correct end cursor.
//
// Cursors obtained during maxminddb.Reader decoding remain backed by that
// Reader. This includes cursors passed to CursorUnmarshaler or returned by
// Decoder.Cursor during legacy Unmarshaler callbacks, as well as successor
// cursors and MapReader, MapCursor, and SliceCursor handles derived from them.
// None may be used after or concurrently with the Reader's Close method.
// Cursors obtained from NewDecoder are backed by its caller-provided buffer.
//
// Cursor traversal is caller-managed. This includes cursors supplied to custom
// unmarshalers during Reader decoding and cursors obtained from NewDecoder.
// Code that drives a cursor over an untrusted database is responsible for
// sharing one aggregate per-record work budget across nested traversal. It
// should bound recursion, iteration, repeated pointer targets, allocation, and
// produced string or byte payloads.
//
// A cursor applies two limits of its own to a large map or slice, which is one
// with 1,024 or more values, counting each map key and each map value. Map,
// MapReader.Size and SliceCursor.Size walk the contents of a large container
// before they report its size. They return an error if pointers make the walk
// visit more than 32,768 container values, or if more than 32 large maps or
// slices are nested in each other, with no pointer between them, inside the
// container. A smaller map or slice between two of them does not reset the
// count. A container that the walk reaches through a pointer, and each
// container inside it, count toward the 32,768-value allowance instead. The
// pointer that leads to the checked container is not part of the walk.
//
// Cursor provides these operations:
//
//	func (Cursor) Offset() (uint, error)
//	func (Cursor) Kind() (Kind, error)
//	func (Cursor) Skip() (Cursor, error)
//
//	func (Cursor) ReadBool() (bool, Cursor, error)
//	func (Cursor) ReadString() (string, Cursor, error)
//	func (Cursor) ReadStringMaxSize(uint64) (string, Cursor, error)
//	func (Cursor) ReadBytes() ([]byte, Cursor, error)
//	func (Cursor) ReadFloat32() (float32, Cursor, error)
//	func (Cursor) ReadFloat64() (float64, Cursor, error)
//	func (Cursor) ReadFloat() (float64, Cursor, error)
//	func (Cursor) ReadInt32() (int32, Cursor, error)
//	func (Cursor) ReadUint() (uint64, Cursor, error)
//	func (Cursor) ReadInteger() (value uint64, signed bool, next Cursor, err error)
//	func (Cursor) ReadUint128() (high uint64, low uint64, next Cursor, err error)
//
//	func (Cursor) Map() (MapCursor, error)
//	func (Cursor) MapReader() (MapReader, error)
//	func (Cursor) Slice() (SliceCursor, error)
//	func (Cursor) SliceMaxSize(uint64) (SliceCursor, error)
//	func (Cursor) CheckMaxSize(expected KindSet, maximum uint64) error
//	func (Cursor) ReadMapKey() ([]byte, Cursor, error)
//
//	func (Cursor) Unmarshal(Unmarshaler) (Cursor, error)
//	func (Cursor) UnmarshalCursor(CursorUnmarshaler) (Cursor, error)
//
// Offset returns the current value's control-byte offset without consuming it.
// It resolves one pointer so callers can cache values by offset within one
// database. It returns an error for a zero cursor, a truncated header, or a
// pointer that cannot be resolved, including a pointer-to-pointer chain.
// Success does not validate the kind or the payload of the value.
//
// Kind resolves a valid pointer and reports its target kind without consuming
// the cursor.
//
// ReadFloat accepts either MMDB floating-point kind. ReadUint accepts the
// Uint16, Uint32, and Uint64 kinds. ReadInteger additionally accepts Int32 and
// reports signed values as the uint64 bit pattern of their int64 value.
// ReadUint128 returns high and low 64-bit words.
//
// ReadBytes and ReadMapKey return slices that alias the decoder's input buffer.
// They must not be modified and should be copied before being retained. Other
// scalar results do not alias the input. ReadStringMaxSize and SliceMaxSize
// combine a size check with their corresponding operation. CheckMaxSize
// supports maps, slices, strings, and bytes; expected must include every kind
// accepted by the immediately following decode. Kinds not in expected are left
// unchecked so the subsequent typed read can report its usual mismatch. For
// example, a []byte decoder that accepts both Bytes and Slice must include both.
// Unmarshal and UnmarshalCursor reject nil implementations.
// UnmarshalCursor validates its callback's returned successor; legacy
// Unmarshal derives a successor by rescanning the value.
type Cursor = decoder.Cursor

// MapReader provides counted map traversal. Its zero value is invalid.
//
//	func (MapReader) Len() uint
//	func (MapReader) Size() (uint, error)
//	func (MapReader) SizeForAllocation() (size uint, ok bool)
//	func (MapReader) First() Cursor
//	func (MapReader) End(Cursor) (Cursor, error)
//
// Len is the declared entry count for traversal. Before using that count as an
// allocation hint, call SizeForAllocation; if it returns false, call Size to
// perform the complete allocation preflight or retrieve a reader error.
//
// Start at First, call Cursor.ReadMapKey and decode its value exactly Len times,
// using each value's successor as the next key cursor. Pass the final cursor to
// End; for an empty map, pass First directly. The caller is responsible for
// supplying the cursor after exactly Len entries. End checks decoder identity
// and that nonempty traversal produced a read successor, but it cannot verify
// map membership or the iteration count. Cursor.Map tracks the outer traversal
// but still relies on correct successors from nested MapReader traversal.
type MapReader = decoder.MapReader

// MapCursor incrementally reads a map and tracks its remaining entries. Its
// zero value is invalid; obtain one by calling Cursor.Map.
//
//	func (*MapCursor) Size() uint
//	func (*MapCursor) Next(Cursor) ([]byte, Cursor, bool)
//	func (*MapCursor) Err() error
//	func (*MapCursor) End() (Cursor, error)
//
// Pass a zero Cursor to the first Next call and the decoded value's successor
// to each later call. Each returned key aliases the decoder input and follows
// the same ownership rules as Cursor.ReadMapKey. After Next returns false, call
// End to report iteration errors and obtain the map successor. Size returns the
// entry count validated when the map was opened. Next checks each successor's
// decoder identity and recorded origin. It cannot verify nested caller-counted
// MapReader traversal, and End relies on the supplied value successors.
type MapCursor = decoder.MapCursor

// SliceCursor incrementally reads a slice and tracks its remaining elements.
// Its zero value is invalid; obtain one by calling Cursor.Slice.
//
//	func (*SliceCursor) Size() (uint, error)
//	func (*SliceCursor) SizeForCapacity(int) (size uint, ok bool)
//	func (*SliceCursor) Next(Cursor) (uint, Cursor, bool)
//	func (*SliceCursor) Err() error
//	func (*SliceCursor) End() (Cursor, error)
//
// Size validates the declared element count. SizeForCapacity is an allocation
// fast path: when it returns false, call Size to validate the size before
// allocation or retrieve the iterator error. Pass a zero Cursor to the first
// Next call and the decoded element's successor to each later call. After Next
// returns false, call End to report iteration errors and obtain the slice
// successor. Next checks each successor's decoder identity and recorded origin.
// It cannot verify nested caller-counted MapReader traversal, and End relies on
// the supplied value successors.
type SliceCursor = decoder.SliceCursor

// UnexpectedKindError is returned when a decoder operation encounters an MMDB
// kind that it does not accept. Its Expected set contains every kind accepted
// by the failed operation. It has these fields:
//
//	Actual Kind      // kind encountered in the MMDB data
//	Expected KindSet // kinds accepted by the failed operation
//
// UnexpectedKindError implements error through Error.
type UnexpectedKindError = decoder.UnexpectedKindError

// DecoderOption configures a Decoder.
type DecoderOption = decoder.DecoderOption

// NewDecoder creates a new Decoder with the given buffer, offset, and options.
// The buffer holds encoded MMDB values, and offsets start at its first byte.
// Error messages include contextual offset information.
//
// By default, the decoder does not cache strings. Repeated string reads may
// allocate new strings. Use WithStringCache for a decoder that repeatedly reads
// the same strings. Cursors supplied by maxminddb.Reader share the Reader's
// caching policy.
//
// This low-level decoder is caller-managed. Unlike reflection decoding into a
// dynamically shaped result, it does not apply an expansion budget. Code that
// drives it over untrusted data is responsible for bounding recursion,
// iteration, and allocation.
func NewDecoder(buffer []byte, offset uint, options ...DecoderOption) *Decoder {
	d := decoder.NewDataDecoderWithoutStringCache(buffer)
	return decoder.NewDecoder(d, offset, options...)
}

// WithStringCache enables a string cache shared by the decoder and its cursors,
// including those returned by CursorAt. Separate NewDecoder calls do not share
// caches. The input buffer must remain unchanged while the decoder or any of
// its cursors are in use because cache keys identify offsets in that buffer.
//
// Strings from 2 through 100 bytes are eligible. On 64-bit systems, the table
// allocates 72 KiB on the first eligible string read. Cached strings retain
// additional memory. This can reduce allocations for repeated reads, but
// increases setup cost for short-lived decoders.
func WithStringCache() DecoderOption {
	return decoder.WithStringCache()
}

// NewKindSet returns a set containing kinds.
func NewKindSet(kinds ...Kind) KindSet {
	return decoder.NewKindSet(kinds...)
}

// Kind constants for MMDB data.
const (
	KindExtended  = decoder.KindExtended
	KindPointer   = decoder.KindPointer
	KindString    = decoder.KindString
	KindFloat64   = decoder.KindFloat64
	KindBytes     = decoder.KindBytes
	KindUint16    = decoder.KindUint16
	KindUint32    = decoder.KindUint32
	KindMap       = decoder.KindMap
	KindInt32     = decoder.KindInt32
	KindUint64    = decoder.KindUint64
	KindUint128   = decoder.KindUint128
	KindSlice     = decoder.KindSlice
	KindContainer = decoder.KindContainer
	KindEndMarker = decoder.KindEndMarker
	KindBool      = decoder.KindBool
	KindFloat32   = decoder.KindFloat32
)
