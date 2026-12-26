package decoder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/oschwald/maxminddb-golang/v2/internal/maxminddbtag"
	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

// Unmarshaler is implemented by types that can unmarshal MaxMind DB data.
// This is used internally for reflection-based decoding.
type Unmarshaler interface {
	UnmarshalMaxMindDB(d *Decoder) error
}

// CursorUnmarshaler is implemented by decoders that can decode directly from
// an immutable cursor and return its successor without acquiring a stateful
// Decoder. Implementations must consume and validate the complete value.
// Successor checks verify decoder identity and recorded origin. A successor from
// MapReader.End relies on the implementation having completed that reader's
// counted traversal.
type CursorUnmarshaler interface {
	UnmarshalMaxMindDBCursor(cursor Cursor) (Cursor, error)
}

var (
	unmarshalerType       = reflect.TypeFor[Unmarshaler]()
	cursorUnmarshalerType = reflect.TypeFor[CursorUnmarshaler]()
	stringType            = reflect.TypeFor[string]()
)

// The method names of Unmarshaler and CursorUnmarshaler. They are constants
// so that the search for a promoted method can pass a constant name to
// reflect.Type.MethodByName.
const (
	unmarshalMethod       = "UnmarshalMaxMindDB"
	cursorUnmarshalMethod = "UnmarshalMaxMindDBCursor"
)

// maxPointerIndirection is the number of pointers that the decoder follows
// or allocates to reach one destination value. The limit ends the decode of a
// destination whose pointers form a cycle, such as "type P *P". A finite
// chain of more pointers gets the same error.
const maxPointerIndirection = 100

// ReflectionDecoder is a decoder for the MMDB data section.
type ReflectionDecoder struct { //nolint:govet // Keep the embedded decoder before regular fields.
	DataDecoder

	callbackDecoder *DataDecoder

	// budgetRemaining uses 0 for inactive limits, 1 for exhausted child slots,
	// and N for N-1 child slots remaining. Limits activate at the first map or
	// slice, or at a dynamically typed entry point.
	budgetRemaining  uint32
	payloadRemaining uint32
}

// New creates a [ReflectionDecoder].
func New(buffer []byte) ReflectionDecoder {
	return ReflectionDecoder{
		DataDecoder: NewDataDecoder(buffer),
	}
}

// NewWithoutStringCache creates a ReflectionDecoder without a string cache.
// It is intended for one-shot decoding such as database metadata parsing.
func NewWithoutStringCache(buffer []byte) ReflectionDecoder {
	return ReflectionDecoder{
		DataDecoder: NewDataDecoderWithoutStringCache(buffer),
	}
}

// IsEmptyValueAt checks if the value at the given offset is an empty map or array.
// Returns true if the value is a map or array with size 0.
func (d *ReflectionDecoder) IsEmptyValueAt(offset uint) (bool, error) {
	kindNum, size, _, _, err := d.decodeCtrlDataThroughPointer(offset)
	if err != nil {
		return false, err
	}

	return (kindNum == KindMap || kindNum == KindSlice) && size == 0, nil
}

// Decode decodes the data value at offset and stores it in the value
// pointed at by v.
func (d *ReflectionDecoder) Decode(offset uint, v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return errors.New("result param must be a pointer")
	}

	switch unmarshaler := v.(type) {
	case CursorUnmarshaler:
		pointer, target := prepareRootReceiver(rv)
		_, err := (Cursor{
			decoder: d.callbackDataDecoder(),
			offset:  offset,
		}).UnmarshalCursor(unmarshaler)
		if err != nil {
			resetRootReceiver(pointer, target)
		}
		return err
	case Unmarshaler:
		pointer, target := prepareRootReceiver(rv)
		decoder := acquireDecoder(d.callbackDataDecoder(), offset)
		err := unmarshaler.UnmarshalMaxMindDB(decoder)
		releaseDecoder(decoder)
		if err != nil {
			resetRootReceiver(pointer, target)
		}
		return err
	case *any:
		result := addressableValue{Value: rv.Elem()}
		err := d.decodeAnyWithBudget(offset, result, 0)
		if err != nil {
			return wrapRootDecodeError(err, offset)
		}
		return nil
	case *string:
		result := addressableValue{Value: rv.Elem()}
		if d.tryFastDecodeUnbudgetedString(offset, result) {
			return nil
		}
	case *[]byte:
		result := addressableValue{Value: rv.Elem()}
		if d.tryFastDecodeUnbudgetedBytes(offset, result) {
			return nil
		}
	case *bool, *int32, *uint, *uint16, *uint32, *uint64, *float32, *float64:
		result := addressableValue{Value: rv.Elem()}
		if _, ok := d.tryFastDecodeTyped(offset, result, 0); ok {
			return nil
		}
	default:
	}

	return d.decodeRootValue(offset, addressableValue{Value: rv.Elem()})
}

// prepareRootReceiver sets a nil embedded pointer of the unnamed struct that
// rv points to when the unmarshaler of the struct comes through that
// pointer. Without it, Decode calls the method on a nil receiver. It returns
// the pointer that it set and the new target, so that Decode can reset the
// pointer when the method fails. In every other case it changes nothing and
// returns no pointer, and Decode calls the method as it did before. That
// includes a pointer that reflection cannot set, and a struct with several
// embedded fields that have the method, when the search cannot tell which
// of them Go takes. The caller must set the pointer in those cases.
func prepareRootReceiver(rv reflect.Value) (reflect.Value, unsafe.Pointer) {
	// Named types are the common case, so find them at low cost.
	v := rv.Elem()
	if v.Kind() != reflect.Struct || v.Type().PkgPath() != "" {
		return reflect.Value{}, nil
	}
	return prepareUnnamedRootReceiver(v)
}

// prepareUnnamedRootReceiver is the slow part of prepareRootReceiver. Unlike
// prepareUnnamedReceiver, it keeps the pointer that it set when a pointer
// below it is nil. Decode calls the method in any case, and the type of the
// first pointer may declare the method itself.
func prepareUnnamedRootReceiver(v reflect.Value) (reflect.Value, unsafe.Pointer) {
	// The first field of path is on the way even when the search gave up
	// below it.
	info := unmarshalerPromotion(v.Type())
	if len(info.path) == 0 {
		return reflect.Value{}, nil
	}
	field := v.Field(info.path[0])
	if field.Kind() != reflect.Pointer || !field.IsNil() || !field.CanSet() {
		return reflect.Value{}, nil
	}
	field.Set(reflect.New(field.Type().Elem()))
	return field, field.UnsafePointer()
}

// resetRootReceiver sets pointer, which prepareRootReceiver set to target,
// back to nil. The unmarshaler can replace the pointer before it returns an
// error, and the replacement stays. The check compares addresses, so a
// replacement with the same address does not stay. Values of no size can
// share an address.
func resetRootReceiver(pointer reflect.Value, target unsafe.Pointer) {
	if pointer.IsValid() && pointer.UnsafePointer() == target {
		pointer.SetZero()
	}
}

// DecodeWithBudget supplies a fresh expansion budget for destinations that use
// reflection's bounded container or dynamic decoding paths. Exact scalar fast
// paths remain unbudgeted. Reader metadata uses this cold-path entry point
// because it is decoded without a string cache and may own copied payloads.
func (d *ReflectionDecoder) DecodeWithBudget(offset uint, v any) error {
	bounded := newBudgetedDecoder(d)
	return bounded.Decode(offset, v)
}

// DecodePath decodes the data value at offset and stores the value associated
// with the path in the value pointed at by v.
func (d *ReflectionDecoder) DecodePath(
	offset uint,
	path []any,
	v any,
) error {
	if len(path) != 0 && d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		return bounded.decodePath(offset, path, v)
	}
	return d.decodePath(offset, path, v)
}

// PrepareForConcurrentUse initializes immutable callback state after a decoder
// reaches stable storage and before it is published for concurrent use.
func (d *ReflectionDecoder) PrepareForConcurrentUse() {
	d.callbackDecoder = &d.DataDecoder
}

// RejectRepeatedMetadataKeys returns an error if the metadata map at the start
// of the buffer, or its description map, repeats a key. For a repeated scalar
// field such as node_count, the decoder keeps the last value, but other
// readers can keep the first, so the two would read the same file
// differently. descriptionLen is the length of the decoded description map.
// Call this method only after DecodeWithBudget decodes the metadata without
// an error. That decode bounds the size of the maps and checks their types.
func (d *ReflectionDecoder) RejectRepeatedMetadataKeys(descriptionLen int) error {
	bounded := newBudgetedDecoder(d)
	return bounded.rejectRepeatedKeys(0, "metadata", descriptionLen)
}

// rejectRepeatedKeys checks the map at offset. mapName names the map in the
// error. If descriptionLen is not negative, the map is the metadata map, and
// the method also checks the map in the description key.
func (d *ReflectionDecoder) rejectRepeatedKeys(
	offset uint,
	mapName string,
	descriptionLen int,
) error {
	kind, size, offset, _, err := d.resolveCtrlData(offset)
	if err != nil {
		return err
	}
	if kind != KindMap {
		return unexpectedKindErr(KindMap, kind)
	}
	// The keys alias the buffer. A valid metadata map has few keys, so they
	// fit in the array.
	var array [16][]byte
	keys := array[:0]
	for range size {
		var key []byte
		key, offset, err = d.decodeKey(offset)
		if err != nil {
			return err
		}
		// Keys can share bytes through pointers. The budget bounds the bytes
		// that the check compares.
		err = d.reserveExactPayload(uint(len(key)))
		if err != nil {
			return err
		}
		keys = append(keys, key)
		if descriptionLen >= 0 && string(key) == "description" {
			err = d.rejectRepeatedDescriptionKeys(offset, descriptionLen)
			if err != nil {
				return err
			}
		}
		offset, err = d.nextValueOffset(offset, 1)
		if err != nil {
			return err
		}
	}
	// MaxMind writers store the keys of a map in sorted order, and keys
	// in ascending order have no repeat. Open runs this check every time,
	// so do not sort such keys.
	if strictlyAscending(keys) {
		return nil
	}
	// Sort so that the check is not quadratic for a large hostile map.
	slices.SortFunc(keys, bytes.Compare)
	for i := 1; i < len(keys); i++ {
		if bytes.Equal(keys[i-1], keys[i]) {
			return newRepeatedKeyError(keys[i], mapName)
		}
	}
	return nil
}

// rejectRepeatedDescriptionKeys checks the description map at offset. The
// decoded map has one entry for each distinct key. If the encoded map has
// decodedLen entries and the metadata map has one description key, the
// description keys are distinct, and the method does not read them.
func (d *ReflectionDecoder) rejectRepeatedDescriptionKeys(offset uint, decodedLen int) error {
	//nolint:dogsled // only the map size matters here
	_, size, _, _, err := d.resolveCtrlData(offset)
	if err != nil {
		return err
	}
	if size == uint(decodedLen) {
		return nil
	}
	return d.rejectRepeatedKeys(offset, "metadata description", -1)
}

// strictlyAscending reports whether each key is greater than the key
// before it.
func strictlyAscending(keys [][]byte) bool {
	for i := 1; i < len(keys); i++ {
		if bytes.Compare(keys[i-1], keys[i]) >= 0 {
			return false
		}
	}
	return true
}

func newRepeatedKeyError(key []byte, mapName string) error {
	const maxPrintedKeyLen = 64
	if len(key) > maxPrintedKeyLen {
		return mmdberrors.NewInvalidDatabaseError(
			"repeated key of %d bytes that starts with %q in the %s map",
			len(key),
			key[:maxPrintedKeyLen],
			mapName,
		)
	}
	return mmdberrors.NewInvalidDatabaseError("repeated key %q in the %s map", key, mapName)
}

func (d *ReflectionDecoder) decodeRootValue(offset uint, result addressableValue) error {
	var (
		ok  bool
		err error
	)
	if result.Kind() == reflect.Struct && result.Type() != bigIntType {
		if fields := cachedFields(result.Value); !fields.customUnmarshaler {
			ok, err = d.tryDecodeRootStruct(offset, result, fields)
		}
	}
	if !ok {
		_, err = d.decodeValue(offset, result, 0)
	}
	if err != nil {
		return wrapRootDecodeError(err, offset)
	}
	return nil
}

func (d *ReflectionDecoder) tryDecodeRootStruct(
	offset uint,
	result addressableValue,
	fields *fieldsType,
) (bool, error) {
	if d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		_, ok, err := bounded.tryDecodeStructWithFields(offset, result, 0, fields)
		return ok, err
	}
	_, ok, err := d.tryDecodeStructWithFields(offset, result, 0, fields)
	return ok, err
}

func newBudgetedDecoder(d *ReflectionDecoder) ReflectionDecoder {
	return ReflectionDecoder{
		DataDecoder:      d.DataDecoder,
		callbackDecoder:  d.callbackDecoder,
		budgetRemaining:  (decodeExpansionBudgetBytes >> decodeBudgetUnitShift) + 1,
		payloadRemaining: decodePayloadBudgetBytes,
	}
}

func (d *ReflectionDecoder) decodeAnyWithBudget(
	offset uint,
	result addressableValue,
	depth int,
) error {
	if d.budgetRemaining != 0 {
		return d.decodeAny(offset, result, depth)
	}
	bounded := newBudgetedDecoder(d)
	return bounded.decodeAny(offset, result, depth)
}

func (d *ReflectionDecoder) callbackDataDecoder() *DataDecoder {
	// A callback may retain a cursor after its per-call ReflectionDecoder
	// returns. Lazily allocate one stable descriptor for operation-local
	// decoders. Reader initializes this field before publishing the decoder.
	if d.callbackDecoder == nil {
		d.callbackDecoder = new(DataDecoder)
		*d.callbackDecoder = d.DataDecoder
	}
	return d.callbackDecoder
}

func (d *ReflectionDecoder) reserveActiveContainer(kind Kind, size uint) error {
	if kind == KindMap {
		if size >= uint((d.budgetRemaining+1)/2) {
			return errDecodedRecordTooLarge
		}
		d.budgetRemaining -= uint32(size * 2)
		return nil
	}
	if size >= uint(d.budgetRemaining) {
		return errDecodedRecordTooLarge
	}
	d.budgetRemaining -= uint32(size)
	return nil
}

func (d *ReflectionDecoder) reserveExactPayload(size uint) error {
	if d.budgetRemaining == 0 {
		return nil
	}
	if size > uint(d.payloadRemaining) {
		return errDecodedRecordTooLarge
	}
	d.payloadRemaining -= uint32(size)
	return nil
}

// nextValueOffsetBudgeted skips values without following pointer targets while
// reserving every inline container it must traverse. Parent containers already
// reserved the skipped values themselves; only containers discovered inside
// those values add work here. Skipped scalar payload is never materialized and
// therefore does not consume the payload allowance.
//
// A skip does not check the size of a scalar against its kind, at any depth.
// It checks only that the payload is inside the buffer. DataDecoder.nextValueOffset
// follows the same rule, so reflection and generated decoders agree on scalar
// sizes. They differ on unknown kinds: this skip rejects them at every
// depth, and nextValueOffset does not.
func (d *ReflectionDecoder) nextValueOffsetBudgeted(
	offset uint,
	numberToSkip uint,
) (uint, error) {
	if numberToSkip == 1 && offset < uint(len(d.buffer)) {
		ctrlByte := d.buffer[offset]
		kind := Kind(ctrlByte >> 5)
		size := uint(ctrlByte & 0x1f)
		// The size conditions do not change the result, because the slow
		// path accepts the other sizes too. A switch without them measured
		// up to 5% slower in BenchmarkUintptrOffset.
		switch kind {
		case KindPointer, KindString, KindBytes:
			return d.nextValueOffset(offset, 1)
		case KindFloat64:
			if size == 8 {
				return d.nextValueOffset(offset, 1)
			}
		case KindUint16:
			if size <= 2 {
				return d.nextValueOffset(offset, 1)
			}
		case KindUint32:
			if size <= 4 {
				return d.nextValueOffset(offset, 1)
			}
		default:
		}
	}
	if d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		return bounded.nextValueOffsetBudgetedSlow(offset, numberToSkip)
	}
	return d.nextValueOffsetBudgetedSlow(offset, numberToSkip)
}

func (d *ReflectionDecoder) structFieldValueIsInlineContainer(offset uint) bool {
	if offset < uint(len(d.buffer)) {
		ctrlByte := d.buffer[offset]
		if ctrlByte>>5 == byte(KindMap) ||
			(ctrlByte>>5 == byte(KindExtended) && offset+1 < uint(len(d.buffer)) &&
				// Extended type byte 0 is not a valid type, but the
				// budgeted skip rejects it, while nextValueOffset would
				// skip it as a scalar.
				(d.buffer[offset+1] == 0 ||
					d.buffer[offset+1] == byte(KindSlice-7))) {
			return true
		}
	}
	return false
}

//go:noinline
func (d *ReflectionDecoder) nextValueOffsetBudgetedSlow(
	offset uint,
	numberToSkip uint,
) (uint, error) {
	bufferLen := uint(len(d.buffer))
	for numberToSkip > 0 {
		if offset >= bufferLen {
			return 0, mmdberrors.NewOffsetError()
		}
		// Read compact headers inline; extended kinds and sizes still use
		// the general parser. Pointer size bits describe the token width.
		ctrlByte := d.buffer[offset]
		kind, size, newOffset := Kind(ctrlByte>>5), uint(ctrlByte&0x1f), offset+1
		if kind == KindExtended || (kind != KindPointer && size >= 29) {
			var err error
			kind, size, newOffset, err = d.decodeCtrlData(offset)
			if err != nil {
				return 0, err
			}
		}

		switch kind {
		case KindPointer:
			pointerSize := ((size >> 3) & 0x3) + 1
			if !hasBufferRange(bufferLen, newOffset, pointerSize) {
				return 0, mmdberrors.NewOffsetError()
			}
			newOffset += pointerSize
		case KindMap:
			if err := d.reserveActiveContainer(KindMap, size); err != nil {
				return 0, err
			}
			if size > (^uint(0)-numberToSkip)/2 {
				return 0, mmdberrors.NewInvalidDatabaseError("container size overflow")
			}
			numberToSkip += 2 * size
		case KindSlice:
			if err := d.reserveActiveContainer(KindSlice, size); err != nil {
				return 0, err
			}
			if size > ^uint(0)-numberToSkip {
				return 0, mmdberrors.NewInvalidDatabaseError("container size overflow")
			}
			numberToSkip += size
		case KindBool:
			// The size bits hold the value. A bool has no payload.
		case KindFloat64, KindFloat32, KindInt32, KindUint32, KindUint16,
			KindUint64, KindUint128, KindString, KindBytes:
			if !hasBufferRange(bufferLen, newOffset, size) {
				return 0, mmdberrors.NewOffsetError()
			}
			newOffset += size
		default:
			return 0, mmdberrors.NewInvalidDatabaseError("unknown type: %d", kind)
		}

		offset = newOffset
		numberToSkip--
	}
	return offset, nil
}

func wrapRootDecodeError(err error, offset uint) error {
	// Check if error already has context (including path), if so just add offset if missing
	//nolint:errorlint // Only a direct ContextualError is changed, to preserve wrappers.
	if contextErr, ok := err.(mmdberrors.ContextualError); ok {
		if contextErr.Offset == 0 && offset != 0 {
			contextErr.Offset = offset
			return contextErr
		}
		return err
	}
	if _, ok := errors.AsType[mmdberrors.ContextualError](err); ok {
		return err
	}

	// Plain error, add offset
	return mmdberrors.WrapWithContext(err, offset)
}

func (d *ReflectionDecoder) decodePath(
	offset uint,
	path []any,
	v any,
) error {
	result := reflect.ValueOf(v)
	if result.Kind() != reflect.Pointer || result.IsNil() {
		return errors.New("result param must be a pointer")
	}

PATH:
	for i, v := range path {
		var (
			typeNum Kind
			size    uint
			err     error
		)
		var valueOffset uint
		typeNum, size, offset, valueOffset, err = d.decodeCtrlDataThroughPointer(offset)
		if err != nil {
			return mmdberrors.WrapWithContext(err, valueOffset)
		}
		if typeNum.IsContainer() {
			if err := d.reserveActiveContainer(typeNum, size); err != nil {
				return mmdberrors.WrapWithContext(err, valueOffset)
			}
		}

		switch v := v.(type) {
		case string:
			// We are expecting a map
			if typeNum != KindMap {
				return mmdberrors.WrapWithContext(
					fmt.Errorf("expected a map for %s but found %s", v, typeNum.String()),
					valueOffset,
				)
			}
			for range size {
				var key []byte
				key, offset, err = d.decodePathKey(offset)
				if err != nil {
					return mmdberrors.WrapWithContext(err, valueOffset)
				}
				if string(key) == v {
					continue PATH
				}
				offset, err = d.nextValueOffsetBudgeted(offset, 1)
				if err != nil {
					return mmdberrors.WrapWithContext(err, valueOffset)
				}
			}
			// Not found. Maybe return a boolean?
			return nil
		case int:
			// We are expecting an array
			if typeNum != KindSlice {
				return mmdberrors.WrapWithContext(
					fmt.Errorf("expected a slice for %d but found %s", v, typeNum.String()),
					valueOffset,
				)
			}
			var i uint
			if v < 0 {
				if size < uint(-v) {
					// Slice is smaller than negative index, not found
					return nil
				}
				i = size - uint(-v)
			} else {
				if size <= uint(v) {
					// Slice is smaller than index, not found
					return nil
				}
				i = uint(v)
			}
			offset, err = d.nextValueOffsetBudgeted(offset, i)
			if err != nil {
				return mmdberrors.WrapWithContext(err, valueOffset)
			}
		default:
			return fmt.Errorf("unexpected path element at index %d (%v): %T", i, v, v)
		}
	}
	resultValue := addressableValue{Value: result.Elem()}
	// Let decodeValue report excessive depth before any fast path can succeed.
	if len(path) <= maximumDataStructureDepth {
		switch v.(type) {
		case *any:
			err := d.decodeAnyWithBudget(offset, resultValue, len(path))
			if err != nil {
				return wrapRootDecodeError(err, offset)
			}
			return nil
		case *string, *[]byte:
			if d.tryFastDecodePathPayload(offset, resultValue, len(path)) {
				return nil
			}
		case *bool, *int32, *uint, *uint16, *uint32, *uint64, *float32, *float64:
			if _, ok := d.tryFastDecodeTyped(offset, resultValue, len(path)); ok {
				return nil
			}
		default:
		}
	}
	_, err := d.decodeValue(
		offset,
		resultValue,
		len(path),
	)
	if err != nil {
		return wrapRootDecodeError(err, offset)
	}
	return nil
}

func (d *ReflectionDecoder) tryFastDecodePathPayload(
	offset uint,
	result addressableValue,
	depth int,
) bool {
	if d.budgetRemaining == 0 {
		if result.Type() == stringType {
			return d.tryFastDecodeUnbudgetedString(offset, result)
		}
		return d.tryFastDecodeUnbudgetedBytes(offset, result)
	}
	_, ok := d.tryFastDecodeTyped(offset, result, depth)
	return ok
}

// decodeCtrlDataThroughPointer decodes the control data at offset and follows
// at most 1 pointer. valueOffset is the offset of the value that the returned
// control data describes. If err is not nil, valueOffset is the offset of the
// value that caused the error.
func (d *ReflectionDecoder) decodeCtrlDataThroughPointer(
	offset uint,
) (kind Kind, size, dataOffset, valueOffset uint, err error) {
	kind, size, dataOffset, err = d.decodeCtrlData(offset)
	if err != nil || kind != KindPointer {
		return kind, size, dataOffset, offset, err
	}

	pointer, _, err := d.decodePointer(size, dataOffset)
	if err != nil {
		return 0, 0, 0, offset, err
	}
	kind, size, dataOffset, err = d.decodeCtrlData(pointer)
	if err != nil {
		return 0, 0, 0, pointer, err
	}
	if kind == KindPointer {
		return 0, 0, 0, offset, mmdberrors.NewInvalidDatabaseError(
			"invalid pointer to pointer at offset %d",
			pointer,
		)
	}
	return kind, size, dataOffset, pointer, nil
}

func (d *ReflectionDecoder) decodePathKey(offset uint) ([]byte, uint, error) {
	key, nextOffset, err := d.decodeKey(offset)
	if err != nil {
		return nil, 0, err
	}
	if err := d.reserveExactPayload(uint(len(key))); err != nil {
		return nil, 0, err
	}
	return key, nextOffset, nil
}

func (d *ReflectionDecoder) decodeValue(
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	return d.decodeValueImpl(offset, result, depth, true)
}

// decodeValueSkipUnmarshaler decodes a destination that was preclassified as
// implementing neither CursorUnmarshaler nor Unmarshaler. Struct fields and
// map and slice elements use it to skip both reflective type assertions that
// decodeValue would otherwise perform.
func (d *ReflectionDecoder) decodeValueSkipUnmarshaler(
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	return d.decodeValueImpl(offset, result, depth, false)
}

func (d *ReflectionDecoder) decodeValueImpl(
	offset uint,
	result addressableValue,
	depth int,
	checkUnmarshaler bool,
) (uint, error) {
	if depth > maximumDataStructureDepth {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"exceeded maximum data structure depth; database is likely corrupt",
		)
	}

	var allocated allocatedPointers
	indirections := 0

	// Apply the original indirect logic to handle pointers and interfaces properly
	for {
		// Load value from interface, but only if the result will be
		// usefully addressable.
		if result.Kind() == reflect.Interface && !result.IsNil() {
			e := result.Elem()
			if e.Kind() == reflect.Pointer && !e.IsNil() {
				result = addressableValue{Value: e}
				continue
			}
		}

		if result.Kind() != reflect.Pointer {
			break
		}

		// A destination that refers to itself, such as "type P *P" or an
		// interface that holds a pointer to itself, never reaches a value.
		if indirections == maxPointerIndirection {
			allocated.rollback()
			return 0, fmt.Errorf(
				"cannot decode into %s: more than %d levels of pointer indirection",
				result.Type(),
				maxPointerIndirection,
			)
		}
		indirections++

		if result.IsNil() {
			// Only an embedded pointer to an unexported struct with a
			// name tag reaches this point and cannot be set.
			if !result.CanSet() {
				return 0, unsettableEmbeddedPointerError(result.Type().Elem())
			}
			result.Set(reflect.New(result.Type().Elem()))
			allocated.record(result.Value)
		}

		result = addressableValue{
			Value: result.Elem(),
		} // dereferenced pointer is always addressable
	}

	// Try custom unmarshaler dispatch only when the type might actually
	// implement one of the interfaces. Struct decoding passes
	// checkUnmarshaler=false when the per-field precomputation established the
	// destination cannot match, avoiding reflective type assertions entirely.
	var resultType reflect.Type
	named := false
	check := checkUnmarshaler && result.CanAddr()
	if check {
		resultType = result.Type()
		check = !hasNoUnmarshaler(resultType, result.Kind())
	}
	if check {
		named = resultType.PkgPath() != ""
		check = mayImplementUnmarshalerNamed(resultType, result.Kind(), named)
	}
	if check {
		next, handled, err := d.tryCustomUnmarshalField(
			offset, result.Value, resultType, named, &allocated,
		)
		if handled {
			if err != nil {
				allocated.rollback()
			}
			return next, err
		}
	}

	typeNum, size, newOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		allocated.rollback()
		return 0, err
	}

	if typeNum != KindPointer && result.Kind() == reflect.Uintptr {
		next, err := d.nextValueOffsetBudgeted(offset, 1)
		// A single return keeps this path as fast as before the check.
		if err == nil {
			result.SetUint(uint64(offset))
		} else {
			allocated.rollback()
		}
		return next, err
	}
	next, err := d.decodeFromType(typeNum, size, newOffset, result, depth+1)
	if err != nil {
		allocated.rollback()
	}
	return next, err
}

// tryCustomUnmarshalField is tryCustomUnmarshal for the addressable value
// result of type t. named tells whether t is a named type. The caller passes
// only a type for which mayImplementUnmarshalerNamed returns true. The
// function prepares an unnamed struct with prepareUnnamedReceiver, and it
// reports handled as false when the struct must be decoded by its fields.
func (d *ReflectionDecoder) tryCustomUnmarshalField(
	offset uint,
	result reflect.Value,
	t reflect.Type,
	named bool,
	allocated *allocatedPointers,
) (uint, bool, error) {
	// A named field from an unexported embedded struct can be set through its
	// exported fields, but a pointer to it cannot be converted to an
	// interface, so its unmarshaler cannot be called.
	if !result.CanInterface() {
		// An unnamed struct falls back to decoding by its fields, which can
		// still set its exported fields, as before.
		if !named {
			return 0, false, nil
		}
		return 0, true, fmt.Errorf(
			"cannot decode into unexported embedded field of type %s: its type has a custom unmarshaler",
			t,
		)
	}
	if !named && result.Kind() == reflect.Struct &&
		!prepareUnnamedReceiver(result, t, allocated) {
		return 0, false, nil
	}
	return d.tryCustomUnmarshal(offset, result.Addr())
}

func (d *ReflectionDecoder) tryCustomUnmarshal(
	offset uint,
	result reflect.Value,
) (uint, bool, error) {
	if unmarshaler, ok := reflect.TypeAssert[CursorUnmarshaler](result); ok {
		next, err := (Cursor{
			decoder: d.callbackDataDecoder(),
			offset:  offset,
		}).UnmarshalCursor(unmarshaler)
		if err != nil {
			return 0, true, err
		}
		return next.offset, true, nil
	}
	if unmarshaler, ok := reflect.TypeAssert[Unmarshaler](result); ok {
		decoder := acquireDecoder(d.callbackDataDecoder(), offset)
		err := unmarshaler.UnmarshalMaxMindDB(decoder)
		releaseDecoder(decoder)
		if err != nil {
			return 0, true, err
		}
		next, err := d.nextValueOffset(offset, 1)
		return next, true, err
	}
	return 0, false, nil
}

func (d *ReflectionDecoder) decodeFromType(
	dtype Kind,
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	// For these types, size has a special meaning
	switch dtype {
	case KindBool:
		return d.unmarshalBool(size, offset, result)
	case KindMap:
		return d.unmarshalMap(size, offset, result, depth)
	case KindPointer:
		return d.unmarshalPointer(size, offset, result, depth)
	case KindSlice:
		return d.unmarshalSlice(size, offset, result, depth)
	case KindBytes:
		return d.unmarshalBytes(size, offset, result)
	case KindFloat32:
		return d.unmarshalFloat32(size, offset, result)
	case KindFloat64:
		return d.unmarshalFloat64(size, offset, result)
	case KindInt32:
		return d.unmarshalInt32(size, offset, result)
	case KindUint16:
		return d.unmarshalUint(size, offset, result, 16)
	case KindUint32:
		return d.unmarshalUint(size, offset, result, 32)
	case KindUint64:
		return d.unmarshalUint(size, offset, result, 64)
	case KindString:
		return d.unmarshalString(size, offset, result)
	case KindUint128:
		return d.unmarshalUint128(size, offset, result)
	default:
		return 0, mmdberrors.NewInvalidDatabaseError("unknown type: %d", dtype)
	}
}

func (d *ReflectionDecoder) unmarshalBool(
	size, offset uint,
	result addressableValue,
) (uint, error) {
	value, newOffset, err := d.decodeBool(size, offset)
	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Bool:
		result.SetBool(value)
		return newOffset, nil
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

var sliceType = reflect.TypeFor[[]byte]()

func (d *ReflectionDecoder) unmarshalBytes(
	size, offset uint,
	result addressableValue,
) (uint, error) {
	if d.budgetRemaining != 0 && hasBufferRange(uint(len(d.buffer)), offset, size) {
		if err := d.reserveExactPayload(size); err != nil {
			return 0, err
		}
	}
	value, newOffset, err := d.decodeBytes(size, offset)
	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Slice:
		if result.Type() == sliceType {
			result.SetBytes(value)
			return newOffset, nil
		}
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

func (d *ReflectionDecoder) unmarshalFloat32(
	size, offset uint, result addressableValue,
) (uint, error) {
	value, newOffset, err := d.decodeFloat32(size, offset)
	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Float32, reflect.Float64:
		result.SetFloat(float64(value))
		return newOffset, nil
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

func (d *ReflectionDecoder) unmarshalFloat64(
	size, offset uint, result addressableValue,
) (uint, error) {
	value, newOffset, err := d.decodeFloat64(size, offset)
	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Float32, reflect.Float64:
		if result.OverflowFloat(value) {
			return 0, mmdberrors.NewUnmarshalTypeError(value, result.Type())
		}
		result.SetFloat(value)
		return newOffset, nil
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

func (d *ReflectionDecoder) unmarshalInt32(
	size, offset uint,
	result addressableValue,
) (uint, error) {
	value, newOffset, err := d.decodeInt32(size, offset)
	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := int64(value)
		if !result.OverflowInt(n) {
			result.SetInt(n)
			return newOffset, nil
		}
	case reflect.Uint,
		reflect.Uint8,
		reflect.Uint16,
		reflect.Uint32,
		reflect.Uint64,
		reflect.Uintptr:
		if value < 0 {
			break
		}
		n := uint64(value)
		if !result.OverflowUint(n) {
			result.SetUint(n)
			return newOffset, nil
		}
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

func (d *ReflectionDecoder) unmarshalMap(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	// A scalar decoded by itself cannot fan out. The first container activates
	// one operation-wide budget regardless of the destination's Go shape.
	if d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		return bounded.unmarshalMap(size, offset, result, depth)
	}
	if err := d.reserveActiveContainer(KindMap, size); err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Struct:
		return d.decodeStruct(size, offset, result, depth)
	case reflect.Map:
		if err := d.validateContainerSize(KindMap, size, offset, depth); err != nil {
			return 0, err
		}
		return d.decodeMap(size, offset, result, depth)
	case reflect.Interface:
		if result.NumMethod() == 0 {
			if err := d.validateContainerSize(KindMap, size, offset, depth); err != nil {
				return 0, err
			}
			// Create the map directly. A map value does not need to be addressable.
			mapVal := reflect.ValueOf(make(map[string]any, size))
			rv := addressableValue{Value: mapVal}
			newOffset, err := d.decodeMap(size, offset, rv, depth)
			result.Set(rv.Value)
			return newOffset, err
		}
		return 0, mmdberrors.NewUnmarshalTypeStrError("map", result.Type())
	default:
		return 0, mmdberrors.NewUnmarshalTypeStrError("map", result.Type())
	}
}

func (d *ReflectionDecoder) unmarshalPointer(
	size, offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	pointer, newOffset, err := d.decodePointer(size, offset)
	if err != nil {
		return 0, err
	}
	if pointer >= uint(len(d.buffer)) {
		_, err = d.decodeValue(pointer, result, depth)
		return newOffset, err
	}

	// Check for pointer-to-pointer by looking at what we're about to decode
	// This is done efficiently by checking the control byte at the pointer location
	// An extended type cannot encode a pointer, so only the control byte can.
	controlByte := d.buffer[pointer]
	if Kind(controlByte>>5) == KindPointer {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"invalid pointer to pointer at offset %d",
			pointer,
		)
	}
	// The destination has already passed unmarshaler dispatch. Decode
	// compact strings without repeating reflection on the pointer target,
	// while preserving the target's depth and payload checks.
	size = uint(controlByte & 0x1f)
	dataOffset := pointer + 1
	if Kind(controlByte>>5) == KindString && result.Kind() == reflect.String &&
		depth <= maximumDataStructureDepth &&
		size < 29 && size <= uint(len(d.buffer))-dataOffset {
		if err := d.reserveExactPayload(size); err != nil {
			return newOffset, err
		}
		result.SetString(d.decodeCompactString(size, dataOffset))
		return newOffset, nil
	}

	_, err = d.decodeValue(pointer, result, depth)
	return newOffset, err
}

func (d *ReflectionDecoder) unmarshalSlice(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	// Reserve declared children before validation can expose an allocation hint.
	if d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		return bounded.unmarshalSlice(size, offset, result, depth)
	}
	if err := d.reserveAndValidateSlice(size, offset, result, depth); err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Slice:
		return d.decodeSlice(size, offset, result, depth)
	case reflect.Interface:
		if result.NumMethod() == 0 {
			a := []any{}
			// Decode into the addressable slice directly.
			sliceVal := reflect.ValueOf(&a).Elem()
			rv := addressableValue{Value: sliceVal}
			newOffset, err := d.decodeSlice(size, offset, rv, depth)
			result.Set(rv.Value)
			return newOffset, err
		}
	default:
		// Fall through to error return
	}
	return 0, mmdberrors.NewUnmarshalTypeStrError("array", result.Type())
}

func (d *ReflectionDecoder) reserveAndValidateSlice(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) error {
	if err := d.reserveActiveContainer(KindSlice, size); err != nil {
		return err
	}
	if (result.Kind() != reflect.Slice || result.IsNil() || result.Cap() < int(size)) && size > 0 {
		return d.validateContainerSize(KindSlice, size, offset, depth)
	}
	return nil
}

func (d *ReflectionDecoder) validateContainerSize(
	kind Kind,
	size, offset uint,
	depth int,
) error {
	if err := d.validateContainerBounds(kind, size, offset); err != nil {
		return err
	}

	valueCount := size
	if kind == KindMap {
		valueCount = size * 2
	}

	// Large allocations are uncommon in MMDB records. Validate their complete
	// encoded structure first, while keeping ordinary records single-pass.
	if valueCount >= containerPreflightValueCount {
		validator := newAllocationValidator(&d.DataDecoder, kind, size)
		_, err := validator.validateContainerContents(kind, size, offset, depth)
		return err
	}
	return nil
}

func (d *ReflectionDecoder) validateContainerBounds(kind Kind, size, offset uint) error {
	return validateContainerBounds(uint(len(d.buffer)), kind, size, offset)
}

func validateContainerBounds(bufferLen uint, kind Kind, size, offset uint) error {
	if offset > bufferLen {
		return mmdberrors.NewOffsetError()
	}

	valueCount := size
	if kind == KindMap {
		if size > ^uint(0)/2 {
			return mmdberrors.NewInvalidDatabaseError("container size overflow")
		}
		valueCount = size * 2
	}

	// Every encoded value occupies at least one byte. Reject impossible counts
	// before using an attacker-controlled size as an allocation hint.
	if valueCount > bufferLen-offset {
		return mmdberrors.NewOffsetError()
	}
	return nil
}

// structuralValidator bounds allocation-free validation work for large
// allocation hints and cursor sizing. Pointer targets are visited every time
// they are referenced, so compact fan-out and cycles cannot make this walk
// effectively unbounded.
type structuralValidator struct {
	decoder   *DataDecoder
	remaining uint32
	// inlineFree is true while a cursor preflight has followed no pointer since
	// it started at its container. A pointer that led the cursor to that
	// container does not count. While it is true, the walk visits each byte one
	// time, so the input length already bounds that work. validateValue clears
	// inlineFree while it walks a pointer target, so that target and the
	// containers nested in it are charged.
	inlineFree bool
	// largeNesting is the count of large inline containers, below the container
	// that the cursor opened, that enclose the current position of the walk.
	largeNesting uint8
}

// maxLargeInlineNesting is how deep a cursor preflight lets large inline
// containers nest below the container that the cursor opened. A large
// container has containerPreflightValueCount or more values. A caller that
// opens one runs a new preflight over bytes that the outer preflight already
// walked, so this limit keeps the repeated walks to 33 times the input.
const maxLargeInlineNesting = 32

func newStructuralValidator(d *DataDecoder) structuralValidator {
	return structuralValidator{
		decoder:   d,
		remaining: decodeExpansionBudgetBytes >> decodeBudgetUnitShift,
	}
}

// newAllocationValidator gives a large concrete destination's direct children
// a free pass: the ordinary bounds check already proves that their count is no
// larger than the input. The fixed allowance then bounds only recursively
// expanded containers during the pre-allocation walk. Payloads are not charged
// because this validator protects structural work rather than dynamic output.
func newAllocationValidator(d *DataDecoder, kind Kind, size uint) structuralValidator {
	validator := newStructuralValidator(d)
	validator.remaining += containerCost(kind, size)
	return validator
}

func (v *structuralValidator) reserve(cost uint32) error {
	if cost > v.remaining {
		return errDecodedRecordTooLarge
	}
	v.remaining -= cost
	return nil
}

func (v *structuralValidator) reserveContainer(kind Kind, size uint) error {
	return v.reserve(containerCost(kind, size))
}

func containerCost(kind Kind, size uint) uint32 {
	cost := uint32(size)
	if kind == KindMap {
		cost *= 2
	}
	return cost
}

//nolint:nestif // Keeping compact values inline avoids a call for every entry.
func (v *structuralValidator) validateContainerContents(
	kind Kind,
	size uint,
	offset uint,
	depth int,
) (uint, error) {
	bufferLen := uint(len(v.decoder.buffer))
	if err := validateContainerBounds(bufferLen, kind, size, offset); err != nil {
		return 0, err
	}
	large := false
	if !v.inlineFree {
		if err := v.reserveContainer(kind, size); err != nil {
			return 0, err
		}
	} else if depth > 0 && containerCost(kind, size) >= containerPreflightValueCount {
		if v.largeNesting == maxLargeInlineNesting {
			return 0, errDecodedRecordTooLarge
		}
		v.largeNesting++
		large = true
	}
	for range size {
		if kind == KindMap {
			// Map keys are ordinarily directly encoded short strings. Validate
			// that form inline and leave pointers and extended sizes to the
			// complete validator below.
			ctrlByte := byte(0)
			if offset < bufferLen {
				ctrlByte = v.decoder.buffer[offset]
			}
			keySize := uint(ctrlByte & 0x1f)
			if offset >= bufferLen || Kind(ctrlByte>>5) != KindString || keySize >= 29 ||
				!hasBufferRange(bufferLen, offset+1, keySize) {
				var err error
				offset, err = v.validateValue(offset, depth, true)
				if err != nil {
					return 0, err
				}
			} else {
				offset += 1 + keySize
			}
		}

		// Booleans have a fixed two-byte encoding and no payload. They are
		// common in large generated containers.
		if offset+1 < bufferLen && v.decoder.buffer[offset] <= 1 &&
			v.decoder.buffer[offset+1] == 7 {
			offset += 2
			continue
		}

		// Direct strings and compact integers can be validated without the
		// full control-data dispatch. This is especially valuable at the large
		// container threshold, where every child is preflighted before allocation.
		if offset < bufferLen {
			ctrlByte := v.decoder.buffer[offset]
			valueSize := uint(ctrlByte & 0x1f)
			valid := false
			switch Kind(ctrlByte >> 5) {
			case KindString:
				valid = valueSize < 29
			case KindUint16:
				valid = valueSize <= 2
			case KindUint32:
				valid = valueSize <= 4
			default:
				// Use the complete validator below.
			}
			if valid && hasBufferRange(bufferLen, offset+1, valueSize) {
				offset += 1 + valueSize
				continue
			}
		}

		var err error
		offset, err = v.validateValue(offset, depth, false)
		if err != nil {
			return 0, err
		}
	}
	if large {
		v.largeNesting--
	}
	return offset, nil
}

func (v *structuralValidator) validateValue(
	offset uint,
	depth int,
	requireString bool,
) (uint, error) {
	if depth > maximumDataStructureDepth {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"exceeded maximum data structure depth; database is likely corrupt",
		)
	}

	kind, size, dataOffset, err := v.decoder.decodeCtrlData(offset)
	if err != nil {
		return 0, err
	}
	if kind == KindPointer {
		pointer, nextOffset, err := v.decoder.decodePointer(size, dataOffset)
		if err != nil {
			return 0, err
		}
		targetKind, _, _, err := v.decoder.decodeCtrlData(pointer)
		if err != nil {
			return 0, err
		}
		if targetKind == KindPointer {
			return 0, mmdberrors.NewInvalidDatabaseError(
				"invalid pointer to pointer at offset %d",
				pointer,
			)
		}
		inlineFree := v.inlineFree
		v.inlineFree = false
		_, err = v.validateValue(pointer, depth+1, requireString)
		v.inlineFree = inlineFree
		return nextOffset, err
	}

	if requireString && kind != KindString {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"unexpected map key type: %s",
			kind.String(),
		)
	}

	bufferLen := uint(len(v.decoder.buffer))
	switch kind {
	case KindMap, KindSlice:
		return v.validateContainerContents(kind, size, dataOffset, depth+1)
	default:
		return v.validateScalar(kind, size, dataOffset, bufferLen)
	}
}

func (*structuralValidator) validateScalar(
	kind Kind,
	size uint,
	dataOffset uint,
	bufferLen uint,
) (uint, error) {
	switch kind {
	case KindString, KindBytes:
		if !hasBufferRange(bufferLen, dataOffset, size) {
			return 0, mmdberrors.NewOffsetError()
		}
		return dataOffset + size, nil
	case KindFloat64:
		return validateFixedSize(kind, size, dataOffset, bufferLen, 8)
	case KindFloat32:
		return validateFixedSize(kind, size, dataOffset, bufferLen, 4)
	case KindInt32, KindUint32:
		return validateMaximumSize(kind, size, dataOffset, bufferLen, 4)
	case KindUint16:
		return validateMaximumSize(kind, size, dataOffset, bufferLen, 2)
	case KindUint64:
		return validateMaximumSize(kind, size, dataOffset, bufferLen, 8)
	case KindUint128:
		return validateMaximumSize(kind, size, dataOffset, bufferLen, 16)
	case KindBool:
		if size > 1 {
			return 0, mmdberrors.NewInvalidDatabaseError("invalid bool size: %d", size)
		}
		return dataOffset, nil
	default:
		return 0, mmdberrors.NewInvalidDatabaseError("unknown type: %d", kind)
	}
}

func validateFixedSize(kind Kind, size, offset, bufferLen, expected uint) (uint, error) {
	if size != expected {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"invalid %s size: %d",
			kind.String(),
			size,
		)
	}
	return validateMaximumSize(kind, size, offset, bufferLen, expected)
}

func validateMaximumSize(kind Kind, size, offset, bufferLen, maximum uint) (uint, error) {
	if size > maximum {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"invalid %s size: %d",
			kind.String(),
			size,
		)
	}
	if !hasBufferRange(bufferLen, offset, size) {
		return 0, mmdberrors.NewOffsetError()
	}
	return offset + size, nil
}

//nolint:nestif // Keep compact bounded decoding inline on this hot path.
func (d *ReflectionDecoder) unmarshalString(
	size, offset uint,
	result addressableValue,
) (uint, error) {
	var value string
	var newOffset uint
	if d.budgetRemaining != 0 && size < 29 && offset > 0 &&
		hasBufferRange(uint(len(d.buffer)), offset, size) {
		if err := d.reserveExactPayload(size); err != nil {
			return 0, err
		}
		value = d.decodeCompactString(size, offset)
		newOffset = offset + size
	} else {
		if d.budgetRemaining != 0 && hasBufferRange(uint(len(d.buffer)), offset, size) {
			if err := d.reserveExactPayload(size); err != nil {
				return 0, err
			}
		}
		var err error
		value, newOffset, err = d.decodeString(size, offset)
		if err != nil {
			return 0, err
		}
	}

	switch result.Kind() {
	case reflect.String:
		result.SetString(value)
		return newOffset, nil
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

func (d *ReflectionDecoder) unmarshalUint(
	size, offset uint,
	result addressableValue,
	uintType uint,
) (uint, error) {
	// Use the appropriate DataDecoder method based on uint type
	var value uint64
	var newOffset uint
	var err error

	switch uintType {
	case 16:
		v16, off, e := d.decodeUint16(size, offset)
		value, newOffset, err = uint64(v16), off, e
	case 32:
		v32, off, e := d.decodeUint32(size, offset)
		value, newOffset, err = uint64(v32), off, e
	case 64:
		value, newOffset, err = d.decodeUint64(size, offset)
	default:
		return 0, mmdberrors.NewInvalidDatabaseError(
			"unsupported uint type: %d", uintType,
		)
	}

	if err != nil {
		return 0, err
	}

	switch result.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// A value above math.MaxInt64 would wrap to a negative int64.
		n := int64(value)
		if value <= math.MaxInt64 && !result.OverflowInt(n) {
			result.SetInt(n)
			return newOffset, nil
		}
	case reflect.Uint,
		reflect.Uint8,
		reflect.Uint16,
		reflect.Uint32,
		reflect.Uint64,
		reflect.Uintptr:
		if !result.OverflowUint(value) {
			result.SetUint(value)
			return newOffset, nil
		}
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

var bigIntType = reflect.TypeFor[big.Int]()

func (d *ReflectionDecoder) unmarshalUint128(
	size, offset uint, result addressableValue,
) (uint, error) {
	hi, lo, newOffset, err := d.decodeUint128(size, offset)
	if err != nil {
		return 0, err
	}

	// Convert hi/lo representation to big.Int
	value := new(big.Int)
	if hi == 0 {
		value.SetUint64(lo)
	} else {
		value.SetUint64(hi)
		value.Lsh(value, 64)                        // Shift high part left by 64 bits
		value.Or(value, new(big.Int).SetUint64(lo)) // OR with low part
	}

	switch result.Kind() {
	case reflect.Struct:
		if result.Type() == bigIntType {
			// An unexported embedded field can be an alias of big.Int.
			// Reflection cannot set it as a whole.
			if !result.CanSet() {
				return 0, fmt.Errorf(
					"cannot set unexported embedded field of type %s",
					result.Type(),
				)
			}
			result.Set(reflect.ValueOf(*value))
			return newOffset, nil
		}
	case reflect.Interface:
		if result.NumMethod() == 0 {
			result.Set(reflect.ValueOf(value))
			return newOffset, nil
		}
	default:
		// Fall through to error return
	}
	return newOffset, mmdberrors.NewUnmarshalTypeError(value, result.Type())
}

//nolint:nestif // Keeping the type-specialized hot paths inline avoids per-entry calls.
func (d *ReflectionDecoder) decodeMap(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	mapType := result.Type()
	keyType := mapType.Key()
	keyKind := keyType.Kind()
	customKey, budgetPointerKey := classifyMapKey(keyType, keyKind, size, depth)
	// An unnamed struct key may get its unmarshaler from an embedded field.
	preparedKey := keyKind == reflect.Struct && keyType.PkgPath() == ""
	plainStringKey := keyKind == reflect.String && !customKey
	elemType := mapType.Elem()
	if result.IsNil() {
		result.Set(reflect.MakeMapWithSize(mapType, int(size)))
	}
	// Pre-allocated values for efficient reuse
	keyVal := reflect.New(keyType).Elem()
	keyValue := addressableValue{Value: keyVal}
	elemMayUnmarshal := typeMayImplementUnmarshaler(elemType)
	elemFast := !elemMayUnmarshal && isFastDecodeType(elemType)
	var elemValue addressableValue
	// Pre-allocate element value to reduce allocations
	elemVal := reflect.New(elemType).Elem()
	elemValue = addressableValue{Value: elemVal}
	for range size {
		var err error

		// Reuse keyValue by zeroing it
		keyValue.SetZero()
		keyOffset := offset
		var rawKey []byte
		if plainStringKey {
			var key string
			if d.budgetRemaining == 0 {
				key, offset, err = d.decodeStringKey(offset)
			} else {
				key, offset, err = d.decodeBudgetedStringKey(offset)
			}
			if err != nil {
				return 0, err
			}
			keyValue.SetString(key)
		} else {
			rawKey, offset, err = d.decodeKey(offset)
			if err != nil {
				return 0, err
			}
			switch {
			case customKey && (!preparedKey ||
				prepareUnnamedReceiver(keyValue.Value, keyType, nil)):
				// Custom callbacks bypass reflection's payload accounting.
				// The fallback below charges the key itself.
				if d.budgetRemaining != 0 {
					if err := d.reserveExactPayload(uint(len(rawKey))); err != nil {
						return 0, err
					}
				}
				err = d.unmarshalValidatedMapKey(keyOffset, keyValue.Addr())
			case budgetPointerKey && d.keyExceedsPayload(rawKey):
				// Reject the key before decodeValue can pass it to an
				// unmarshaler. Like the error for a plain string key over
				// the allowance, this one does not copy the key into the
				// error path.
				return 0, errDecodedRecordTooLarge
			default:
				payloadBefore := d.payloadRemaining
				// Preserve destination-type errors after decodeKey has validated
				// the database's key encoding.
				_, err = d.decodeValue(keyOffset, keyValue, depth)
				// An unchanged allowance shows, without a type lookup for
				// each key, that decodeValue accepted a pointer key and did
				// not charge it. This is so when the target type has an
				// unmarshaler.
				if budgetPointerKey && err == nil && d.payloadRemaining == payloadBefore {
					err = d.reserveExactPayload(uint(len(rawKey)))
				}
			}
			if err != nil {
				return 0, prependMapKey(err, rawKey)
			}
		}

		// Reuse elemValue by zeroing it
		elemValue.SetZero()

		decoded := false
		if elemFast {
			if fastOffset, ok := d.tryFastDecodeTyped(offset, elemValue, depth); ok {
				offset = fastOffset
				decoded = true
			}
		}
		if !decoded {
			if elemMayUnmarshal {
				offset, err = d.decodeValue(offset, elemValue, depth)
			} else {
				offset, err = d.decodeValueSkipUnmarshaler(offset, elemValue, depth)
			}
			if err != nil {
				// Report the database key. Only a plain string key is sure
				// to hold the same text.
				if plainStringKey {
					return 0, prependMapKey(err, keyValue.String())
				}
				return 0, prependMapKey(err, rawKey)
			}
		}

		// A key unmarshaler can store a value that cannot be hashed in an
		// interface field of the key. SetMapIndex panics for such a key.
		// The check is here because the unmarshaler of the map value can
		// change a key that it has a pointer to.
		if customKey && !keyValue.Comparable() {
			return 0, prependMapKey(
				fmt.Errorf("map key of type %s cannot be hashed", keyType),
				rawKey,
			)
		}
		result.SetMapIndex(keyValue.Value, elemValue.Value)
	}
	return offset, nil
}

// classifyMapKey reports how decodeMap handles a key of keyType.
//
// customKey means that decodeMap charges the key and calls the unmarshaler
// of the key type directly. The cheap kind tests come first, so a string key
// pays for no reflect or cache lookup. budgetPointerKey
// means that decodeMap checks a pointer key against the payload allowance
// before decodeValue, and charges the key after it.
func classifyMapKey(
	keyType reflect.Type,
	keyKind reflect.Kind,
	size uint,
	depth int,
) (customKey, budgetPointerKey bool) {
	switch {
	case keyType == stringType, keyKind == reflect.Interface:
		return false, false
	case keyKind == reflect.Pointer:
		return false, budgetsPointerKey(keyType, size, depth)
	default:
		// Past the depth limit, the decoder returns the depth error before
		// it calls the unmarshaler. A key of a string kind gets the error
		// from the map value, after decodeMap validates and charges the
		// key as a plain string. Any other key gets it from decodeValue.
		return depth <= maximumDataStructureDepth &&
			reflect.PointerTo(keyType).NumMethod() != 0 &&
			mayImplementUnmarshaler(keyType), false
	}
}

func (d *ReflectionDecoder) decodeBudgetedStringKey(offset uint) (string, uint, error) {
	key, cacheOffset, nextOffset, err := d.decodeKeyAt(offset)
	if err != nil {
		return "", 0, err
	}
	if err := d.reserveExactPayload(uint(len(key))); err != nil {
		return "", 0, err
	}
	return d.decodeStringBytes(cacheOffset, key), nextOffset, nil
}

// unmarshalValidatedMapKey invokes a custom map-key decoder after decodeKey
// has already validated the raw key and found the map value's offset. The
// cursor callback must still return a valid successor, but neither callback's
// successor needs to be recomputed here.
func (d *ReflectionDecoder) unmarshalValidatedMapKey(
	offset uint,
	result reflect.Value,
) error {
	if unmarshaler, ok := reflect.TypeAssert[CursorUnmarshaler](result); ok {
		_, err := (Cursor{
			decoder: d.callbackDataDecoder(),
			offset:  offset,
		}).UnmarshalCursor(unmarshaler)
		return err
	}

	unmarshaler, _ := reflect.TypeAssert[Unmarshaler](result)
	decoder := acquireDecoder(d.callbackDataDecoder(), offset)
	err := unmarshaler.UnmarshalMaxMindDB(decoder)
	releaseDecoder(decoder)
	return err
}

// budgetsPointerKey reports whether decodeMap applies the payload allowance
// to a pointer map key itself: it rejects a key over the allowance before
// decodeValue runs, and charges a key that decodeValue did not charge.
//
// Past the depth limit it reports false, because decodeValue returns the
// depth error. At the depth limit, decodeValue returns the depth error for a
// key that the database stores as a pointer, unless the target type has an
// unmarshaler. At that depth it reports true only for a target type with an
// unmarshaler. decodeValue charges every other key or returns its error,
// except a *uintptr key.
//
// A *uintptr key stores an offset, not the key bytes. Decoding does not charge
// it at any depth, as it never charges a uintptr key.
func budgetsPointerKey(keyType reflect.Type, size uint, depth int) bool {
	if depth != maximumDataStructureDepth {
		return depth < maximumDataStructureDepth && !storesOffsetOnly(keyType)
	}
	// An empty map has no key to check, so it skips the lookup.
	return size != 0 && pointerKeyTargetUnmarshals(keyType)
}

// storesOffsetOnly reports whether keyType is a uintptr type with no
// unmarshaler, or a pointer to one through at most maxPointerIndirection
// layers. The decoder stores the database offset in such a key and does not
// charge the key bytes.
func storesOffsetOnly(keyType reflect.Type) bool {
	t := unwrapPtrType(keyType)
	return t.Kind() == reflect.Uintptr && !mayImplementUnmarshaler(t)
}

// pointerKeyTargetUnmarshals reports whether the type that keyType points to,
// through all of its pointer layers, has an unmarshaler. A pointer type that
// points back to itself, such as `type P *P`, has no such type, so it reports
// false instead of following the pointers forever.
func pointerKeyTargetUnmarshals(keyType reflect.Type) bool {
	var seen []reflect.Type
	t := keyType
	for t.Kind() == reflect.Pointer {
		if slices.Contains(seen, t) {
			return false
		}
		seen = append(seen, t)
		t = t.Elem()
	}
	return mayImplementUnmarshaler(t)
}

// keyExceedsPayload reports whether a map key is over the payload allowance.
func (d *ReflectionDecoder) keyExceedsPayload(rawKey []byte) bool {
	return d.budgetRemaining != 0 && uint(len(rawKey)) > uint(d.payloadRemaining)
}

// prependMapKey adds a map key to the path of err. The path holds a copy of
// the key, and the payload allowance does not cover that copy for every key
// type, so the path holds a long key in its short form.
func prependMapKey[K string | []byte](err error, key K) error {
	return mmdberrors.PrependPath(err, mmdberrors.ShortenText(key))
}

func (d *ReflectionDecoder) decodeSlice(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	elemInfo := cachedSliceElemInfo(result.Type().Elem())
	return d.decodeSliceElements(
		size,
		offset,
		result,
		depth,
		elemInfo.dispatch,
		elemInfo.structFields,
	)
}

func (d *ReflectionDecoder) decodeSliceElements(
	size uint,
	dataOffset uint,
	result addressableValue,
	decodeDepth int,
	elemDispatch fieldDispatch,
	elemStructFields *fieldsType,
) (uint, error) {
	prepareSlice(result, int(size))

	// Select scalar dispatch once to avoid a type switch for each element.
	if elemDispatch == dispatchFast {
		for i := range size {
			elemValue := addressableValue{Value: result.Index(int(i))}
			if fastOffset, ok := d.tryFastDecodeTyped(dataOffset, elemValue, decodeDepth); ok {
				dataOffset = fastOffset
				continue
			}
			var err error
			dataOffset, err = d.decodeValueSkipUnmarshaler(dataOffset, elemValue, decodeDepth)
			if err != nil {
				return 0, mmdberrors.PrependIndex(err, int(i))
			}
		}
		return dataOffset, nil
	}

	for i := range size {
		var err error
		elemValue := addressableValue{Value: result.Index(int(i))}
		switch elemDispatch {
		case dispatchString:
			if fastOffset, ok := d.tryFastDecodeString(dataOffset, elemValue, decodeDepth); ok {
				dataOffset = fastOffset
				continue
			}
			dataOffset, err = d.decodeValueSkipUnmarshaler(dataOffset, elemValue, decodeDepth)
		case dispatchStruct:
			var ok bool
			if fastPathDepthOK(decodeDepth, true) {
				dataOffset, ok, err = d.tryDecodeStructWithFields(
					dataOffset,
					elemValue,
					decodeDepth,
					elemStructFields,
				)
			}
			if !ok {
				dataOffset, err = d.decodeValueSkipUnmarshaler(dataOffset, elemValue, decodeDepth)
			}
		case dispatchPointerStruct:
			var ok bool
			if fastPathDepthOK(decodeDepth, true) {
				dataOffset, ok, err = d.tryDecodePointerStructWithFields(
					dataOffset,
					elemValue,
					decodeDepth,
					elemStructFields,
				)
			}
			if !ok {
				dataOffset, err = d.decodeValueSkipUnmarshaler(dataOffset, elemValue, decodeDepth)
			}
		case dispatchUnmarshaler:
			dataOffset, err = d.decodeValue(dataOffset, elemValue, decodeDepth)
		default:
			dataOffset, err = d.decodeValueSkipUnmarshaler(dataOffset, elemValue, decodeDepth)
		}
		if err != nil {
			return 0, mmdberrors.PrependIndex(err, int(i))
		}
	}
	return dataOffset, nil
}

func prepareSlice(result addressableValue, sliceLen int) {
	switch {
	case result.IsNil() || result.Cap() < sliceLen:
		if sliceLen == 0 {
			result.Set(reflect.MakeSlice(result.Type(), 0, 0))
			return
		}
		if !result.IsNil() {
			result.SetZero()
		}
		result.Grow(sliceLen)
		result.SetLen(sliceLen)
		result.SetCap(sliceLen)
	case result.Len() > sliceLen:
		// Clear [0:oldLen] before shrinking so both the active prefix and the
		// now-hidden tail (sliceLen:oldLen] are zeroed without allocating a
		// temporary sub-slice Value.
		result.Clear()
		result.SetLen(sliceLen)
	default:
		result.SetLen(sliceLen)
		result.Clear()
	}
}

func (d *ReflectionDecoder) decodeStruct(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
) (uint, error) {
	fields := cachedFields(result.Value)
	return d.decodeStructWithFields(size, offset, result, depth, fields)
}

func (d *ReflectionDecoder) decodeStructWithFields(
	size uint,
	offset uint,
	result addressableValue,
	depth int,
	fields *fieldsType,
) (uint, error) {
	if fields.validationErr != nil {
		return 0, fields.validationErr
	}
	if len(fields.namedFields) == 0 {
		return d.skipStructFields(size, offset)
	}

	// Single-phase processing: decode only the dominant fields
	for range size {
		var (
			err error
			key []byte
		)
		var keyOffset uint
		key, keyOffset, offset, err = d.decodeKeyAt(offset)
		if err != nil {
			return 0, err
		}
		// The string() does not create a copy due to this compiler
		// optimization: https://github.com/golang/go/issues/3512
		entry := &fields.offsetFields[keyOffset&(fieldOffsetCacheSlots-1)]
		fieldInfo := entry.Load()
		ok := fieldInfo != nil && fieldInfo.matchesKey(key)
		if !ok {
			fieldInfo, ok = fields.fieldForKey(key)
			if ok && entry.Load() == nil {
				entry.CompareAndSwap(nil, fieldInfo)
			}
		}
		if !ok {
			offset, err = d.skipStructFieldValue(offset)
			if err != nil {
				return 0, err
			}
			continue
		}

		fieldValue := addressableValue{
			Value: result.Field(fieldInfo.index0),
		}
		// The outermost embedded pointer that this field allocated, and the
		// value that the decoder allocated for it.
		var newEmbedded reflect.Value
		var newEmbeddedTarget unsafe.Pointer
		if len(fieldInfo.index) != 0 {
			fieldValue, newEmbedded, err = d.resolveEmbeddedStructField(
				offset,
				fieldValue,
				fieldInfo,
				key,
			)
			if err != nil {
				return 0, err
			}
			newEmbeddedTarget = pointerTarget(newEmbedded)
		}

		// Dispatch on the precomputed strategy. Embedded fields (len(index) > 0)
		// have already had their pointer chain resolved above.
		switch fieldInfo.dispatch {
		case dispatchString:
			// Inline string dispatch avoids a call for each string field.
			// Keep this copy in sync with tryFastDecodeString.
			if fastPathDepthOK(depth, true) {
				if value, cacheOffset, nextOffset, keyErr := d.decodeKeyAt(offset); keyErr == nil &&
					uint(len(value)) <= uint(d.payloadRemaining) {
					d.payloadRemaining -= uint32(len(value))
					fieldValue.SetString(d.decodeStringBytes(cacheOffset, value))
					offset = nextOffset
					continue
				}
			}
			offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
		case dispatchFast:
			if fastOffset, ok := d.tryFastDecodeTyped(offset, fieldValue, depth); ok {
				offset = fastOffset
				continue
			}
			offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
		case dispatchUnmarshaler:
			offset, err = d.decodeValue(offset, fieldValue, depth)
		case dispatchStruct:
			var ok bool
			offset, ok, err = d.tryDecodeStructWithFields(
				offset,
				fieldValue,
				depth,
				fieldInfo.structFields,
			)
			if !ok {
				offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
			}
		case dispatchPointerStruct:
			var ok bool
			offset, ok, err = d.tryDecodePointerStructWithFields(
				offset,
				fieldValue,
				depth,
				fieldInfo.structFields,
			)
			if !ok {
				offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
			}
		case dispatchSlice:
			var ok bool
			offset, ok, err = d.tryDecodeSliceWithInfo(
				offset,
				fieldValue,
				depth,
				fieldInfo,
			)
			if !ok {
				offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
			}
		case dispatchMaxSize:
			offset, err = d.decodeValueMaxSize(
				offset,
				fieldValue,
				depth,
				fieldInfo.maxSizeKinds,
				fieldInfo.maxSize,
				fieldInfo.maxSizeCustom,
			)
		default: // dispatchPlain
			offset, err = d.decodeValueSkipUnmarshaler(offset, fieldValue, depth)
		}
		if err != nil {
			// Reset an embedded pointer that this field allocated. A custom
			// unmarshaler can replace that pointer before it returns the
			// error, and the replacement stays. A replacement of a pointer
			// inside the allocated struct does not, and neither does a
			// replacement with the same address. Values of no size can share
			// an address.
			if pointerTarget(newEmbedded) == newEmbeddedTarget {
				resetPointer(newEmbedded)
			}
			return 0, mmdberrors.PrependPath(err, string(key))
		}
	}
	return offset, nil
}

// resolveEmbeddedStructField returns the outermost embedded pointer that it
// allocated, so the caller can reset the pointer if the field decode fails.
// That value is invalid if resolveEmbeddedStructField allocated no pointer.
func (d *ReflectionDecoder) resolveEmbeddedStructField(
	offset uint,
	fieldValue addressableValue,
	fieldInfo *fieldInfo,
	key []byte,
) (addressableValue, reflect.Value, error) {
	var newEmbedded reflect.Value
	// Defer uncommon embedded-pointer initialization until the field is
	// actually needed. For maxsize fields, validate before that allocation.
	embedded := fieldValue
	fieldValue = fieldValue.fieldByIndexSlow(fieldInfo.index, false)
	if !fieldValue.IsValid() {
		if fieldInfo.dispatch == dispatchMaxSize {
			err := (Cursor{
				decoder: &d.DataDecoder,
				offset:  offset,
			}).CheckMaxSize(fieldInfo.maxSizeKinds, fieldInfo.maxSize)
			if err != nil {
				return addressableValue{}, reflect.Value{}, mmdberrors.PrependPath(err, string(key))
			}
		}
		fieldValue, newEmbedded = embedded.fieldByIndexAlloc(fieldInfo.index)
	}
	if !fieldValue.IsValid() {
		// The only pointer that fieldByIndexAlloc cannot allocate is an
		// embedded pointer to an unexported struct. It is the first nil pointer
		// that remains on the path.
		pointer := embedded.Value
		for _, i := range fieldInfo.index {
			if pointer.Kind() == reflect.Pointer {
				if pointer.IsNil() {
					break
				}
				pointer = pointer.Elem()
			}
			pointer = pointer.Field(i)
		}
		err := unsettableEmbeddedPointerError(pointer.Type().Elem())
		// Reset the exported pointers that fieldByIndexAlloc allocated above
		// it.
		if newEmbedded.IsValid() {
			newEmbedded.SetZero()
		}
		return addressableValue{}, reflect.Value{}, mmdberrors.PrependPath(err, string(key))
	}
	return fieldValue, newEmbedded, nil
}

// unsettableEmbeddedPointerError returns the error for a nil embedded pointer
// that reflection cannot set, because the embedded field is unexported. The
// name of the field is the name of its type or of an alias. The struct type
// itself can be exported, as for an unexported alias of big.Int, so the
// message does not call the type unexported.
func unsettableEmbeddedPointerError(structType reflect.Type) error {
	return fmt.Errorf("cannot set unexported embedded pointer to struct type %s", structType)
}

// pointerTarget returns the value that pointer points to, or nil for an
// invalid pointer.
func pointerTarget(pointer reflect.Value) unsafe.Pointer {
	if !pointer.IsValid() {
		return nil
	}
	return pointer.UnsafePointer()
}

// resetPointer sets pointer to nil, unless pointer is invalid.
func resetPointer(pointer reflect.Value) {
	if pointer.IsValid() {
		pointer.SetZero()
	}
}

func (d *ReflectionDecoder) skipStructFieldValue(offset uint) (uint, error) {
	if d.structFieldValueIsInlineContainer(offset) {
		return d.nextValueOffsetBudgetedSlow(offset, 1)
	}
	// Scalars consume work proportional to their inline encoding, and
	// pointer tokens are skipped without expanding their targets.
	return d.nextValueOffset(offset, 1)
}

func (d *ReflectionDecoder) skipStructFields(size, offset uint) (uint, error) {
	for range size {
		var err error
		_, offset, err = d.decodeKey(offset)
		if err != nil {
			return 0, err
		}
		offset, err = d.skipStructFieldValue(offset)
		if err != nil {
			return 0, err
		}
	}
	return offset, nil
}

//nolint:nestif // Fast string decoding and generic fallback deliberately share this dispatch.
func (d *ReflectionDecoder) decodeValueMaxSize(
	offset uint,
	result addressableValue,
	depth int,
	expected KindSet,
	maximum uint64,
	customUnmarshaler bool,
) (uint, error) {
	if result.Kind() == reflect.Pointer ||
		(result.CanAddr() && customUnmarshaler) {
		return d.checkMaxSizeThenDecode(offset, result, depth, expected, maximum)
	}
	if depth > maximumDataStructureDepth {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"exceeded maximum data structure depth; database is likely corrupt",
		)
	}
	// Leave the depth boundary to the general decoder, as tryFastDecodeString
	// does. The string read follows a database pointer without a depth check.
	if result.Kind() == reflect.String && expected == NewKindSet(KindString) &&
		fastPathDepthOK(depth, true) {
		cursor := Cursor{
			decoder: &d.DataDecoder,
			offset:  offset,
		}
		if d.budgetRemaining != 0 && uint64(d.payloadRemaining) < maximum {
			// Preserve maxsize error precedence when both the schema and
			// operation limits reject the value. These checks only run after
			// earlier payloads have brought the remaining allowance below the
			// field limit, leaving the ordinary bounded-string path unchanged.
			if err := cursor.CheckMaxSize(expected, maximum); err != nil {
				return 0, err
			}
			if err := cursor.CheckMaxSize(expected, uint64(d.payloadRemaining)); err != nil {
				return 0, errDecodedRecordTooLarge
			}
		}
		value, next, err := cursor.ReadStringMaxSize(maximum)
		if err != nil {
			if _, ok := errors.AsType[UnexpectedKindError](err); ok {
				return d.decodeValueSkipUnmarshaler(offset, result, depth)
			}
			return 0, err
		}
		if d.budgetRemaining != 0 {
			size := uint(len(value))
			if size > uint(d.payloadRemaining) {
				return 0, errDecodedRecordTooLarge
			}
			d.payloadRemaining -= uint32(size)
		}
		result.SetString(value)
		return next.offset, nil
	}
	typeNum, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, err
	}
	if typeNum == KindPointer {
		return d.checkMaxSizeThenDecode(offset, result, depth, expected, maximum)
	}
	if expected.Contains(typeNum) && uint64(size) > maximum {
		return 0, mmdberrors.WrapWithContext(mmdberrors.NewInvalidDatabaseError(
			"%s size %d exceeds maxsize %d",
			typeNum,
			size,
			maximum,
		), offset)
	}
	return d.decodeFromType(typeNum, size, dataOffset, result, depth+1)
}

func (d *ReflectionDecoder) checkMaxSizeThenDecode(
	offset uint,
	result addressableValue,
	depth int,
	expected KindSet,
	maximum uint64,
) (uint, error) {
	err := (Cursor{
		decoder: &d.DataDecoder,
		offset:  offset,
	}).CheckMaxSize(expected, maximum)
	if err != nil {
		return 0, err
	}
	return d.decodeValue(offset, result, depth)
}

// tryDecodeStructWithFields returns the input offset when ok is false so its
// caller can retry the field with the general decoder.
func (d *ReflectionDecoder) tryDecodeStructWithFields(
	offset uint,
	result addressableValue,
	depth int,
	fields *fieldsType,
) (newOffset uint, ok bool, err error) {
	typeNum, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, true, err
	}

	switch typeNum {
	case KindMap:
		if err := checkNestedDepth(depth); err != nil {
			return 0, true, err
		}
		if err := d.reserveActiveContainer(KindMap, size); err != nil {
			return 0, true, err
		}
		newOffset, err = d.decodeStructWithFields(size, dataOffset, result, depth+1, fields)
		return newOffset, true, err
	case KindPointer:
		pointer, pointerEndOffset, err := d.decodePointer(size, dataOffset)
		if err != nil {
			return 0, true, err
		}
		if err := checkNestedDepth(depth); err != nil {
			return 0, true, err
		}
		typeNum, size, dataOffset, err = d.decodeCtrlData(pointer)
		if err != nil {
			return 0, true, err
		}
		if typeNum == KindPointer {
			return 0, true, mmdberrors.NewInvalidDatabaseError(
				"invalid pointer to pointer at offset %d",
				pointer,
			)
		}
		if typeNum != KindMap {
			return offset, false, nil
		}
		if err := d.reserveActiveContainer(KindMap, size); err != nil {
			return 0, true, err
		}
		_, err = d.decodeStructWithFields(size, dataOffset, result, depth+2, fields)
		return pointerEndOffset, true, err
	default:
		return offset, false, nil
	}
}

// tryDecodePointerStructWithFields returns the input offset when ok is false so
// its caller can retry the field with the general decoder.
func (d *ReflectionDecoder) tryDecodePointerStructWithFields(
	offset uint,
	result addressableValue,
	depth int,
	fields *fieldsType,
) (newOffset uint, ok bool, err error) {
	typeNum, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, true, err
	}

	var pointerEndOffset uint
	decodeDepth := depth + 1
	switch typeNum {
	case KindMap:
		if err := checkNestedDepth(depth); err != nil {
			return 0, true, err
		}
		// Use the map control record we already decoded.
	case KindPointer:
		var pointer uint
		pointer, pointerEndOffset, err = d.decodePointer(size, dataOffset)
		if err != nil {
			return 0, true, err
		}
		if err := checkNestedDepth(depth); err != nil {
			return 0, true, err
		}
		typeNum, size, dataOffset, err = d.decodeCtrlData(pointer)
		if err != nil {
			return 0, true, err
		}
		if typeNum == KindPointer {
			return 0, true, mmdberrors.NewInvalidDatabaseError(
				"invalid pointer to pointer at offset %d",
				pointer,
			)
		}
		if typeNum != KindMap {
			return offset, false, nil
		}
		decodeDepth = depth + 2
	default:
		return offset, false, nil
	}

	if err := d.reserveActiveContainer(KindMap, size); err != nil {
		return 0, true, err
	}
	return d.decodePointerStructWithFields(
		size,
		dataOffset,
		pointerEndOffset,
		result,
		decodeDepth,
		fields,
	)
}

func (d *ReflectionDecoder) decodePointerStructWithFields(
	size uint,
	dataOffset uint,
	pointerEndOffset uint,
	result addressableValue,
	decodeDepth int,
	fields *fieldsType,
) (newOffset uint, ok bool, err error) {
	var allocated allocatedPointers
	for result.Kind() == reflect.Pointer {
		if result.IsNil() {
			result.Set(reflect.New(result.Type().Elem()))
			allocated.record(result.Value)
		}
		result = addressableValue{Value: result.Elem()}
	}

	if result.Kind() != reflect.Struct {
		allocated.rollback()
		return 0, false, nil
	}
	newOffset, err = d.decodeStructWithFields(size, dataOffset, result, decodeDepth, fields)
	if err != nil {
		allocated.rollback()
		return 0, true, err
	}
	if pointerEndOffset != 0 {
		return pointerEndOffset, true, nil
	}
	return newOffset, true, nil
}

// tryDecodeSliceWithInfo returns the input offset when ok is false so its
// caller can retry the field with the general decoder.
func (d *ReflectionDecoder) tryDecodeSliceWithInfo(
	offset uint,
	result addressableValue,
	depth int,
	info *fieldInfo,
) (newOffset uint, ok bool, err error) {
	if !fastPathDepthOK(depth, true) {
		return offset, false, nil
	}
	if d.budgetRemaining == 0 {
		bounded := newBudgetedDecoder(d)
		return bounded.tryDecodeSliceWithInfo(offset, result, depth, info)
	}
	typeNum, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, true, err
	}

	var pointerEndOffset uint
	decodeDepth := depth + 1
	switch typeNum {
	case KindSlice:
		// Use the slice control record we already decoded.
	case KindPointer:
		var pointer uint
		pointer, pointerEndOffset, err = d.decodePointer(size, dataOffset)
		if err != nil {
			return 0, true, err
		}
		typeNum, size, dataOffset, err = d.decodeCtrlData(pointer)
		if err != nil {
			return 0, true, err
		}
		if typeNum == KindPointer {
			return 0, true, mmdberrors.NewInvalidDatabaseError(
				"invalid pointer to pointer at offset %d",
				pointer,
			)
		}
		if typeNum != KindSlice {
			return offset, false, nil
		}
		decodeDepth = depth + 2
	default:
		return offset, false, nil
	}

	if err := d.reserveAndValidateSlice(size, dataOffset, result, decodeDepth); err != nil {
		return 0, true, err
	}
	dataOffset, err = d.decodeSliceElements(
		size,
		dataOffset,
		result,
		decodeDepth,
		info.elemDispatch,
		info.structFields,
	)
	if err != nil {
		return 0, true, err
	}
	if pointerEndOffset != 0 {
		return pointerEndOffset, true, nil
	}
	return dataOffset, true, nil
}

func checkNestedDepth(depth int) error {
	if fastPathDepthOK(depth, true) {
		return nil
	}
	return mmdberrors.NewInvalidDatabaseError(
		"exceeded maximum data structure depth; database is likely corrupt",
	)
}

func fastPathDepthOK(depth int, viaPointer bool) bool {
	if viaPointer {
		return depth < maximumDataStructureDepth
	}
	return depth <= maximumDataStructureDepth
}

type allocatedPointers struct {
	first  reflect.Value
	second reflect.Value
	more   []reflect.Value
	count  int
}

func (a *allocatedPointers) record(v reflect.Value) {
	switch a.count {
	case 0:
		a.first = v
	case 1:
		a.second = v
	default:
		a.more = append(a.more, v)
	}
	a.count++
}

func (a *allocatedPointers) rollback() {
	switch a.count {
	case 0:
		// no-op
	case 1:
		a.first.SetZero()
	case 2:
		a.second.SetZero()
		a.first.SetZero()
	default:
		for _, pointer := range slices.Backward(a.more) {
			pointer.SetZero()
		}
		a.second.SetZero()
		a.first.SetZero()
	}
}

// fieldDispatch encodes the decode strategy for a struct field, computed
// once at struct-cache build time. Encoding the choice as a
// single enum (rather than non-orthogonal booleans) makes illegal
// combinations like "fast path AND custom unmarshaler" unrepresentable.
type fieldDispatch uint8

const (
	// dispatchFast: field type satisfies isFastDecodeType and its unwrapped type
	// does not implement a custom unmarshaler. The fast
	// path is attempted; on type-num mismatch it falls back to
	// decodeValueSkipUnmarshaler (which is sound: the field type cannot
	// implement either custom interface by construction).
	dispatchFast fieldDispatch = iota
	// dispatchString decodes strings, including database pointers, without
	// repeating destination-type dispatch. Custom unmarshalers take precedence.
	dispatchString
	// dispatchUnmarshaler: field's unwrapped type is an interface, or its pointer
	// type implements CursorUnmarshaler or Unmarshaler through methods declared
	// on either a value or pointer receiver. Goes through decodeValue, which
	// performs cursor-first type assertions.
	dispatchUnmarshaler
	// dispatchStruct: field is a nested struct whose field set is
	// precomputed and can be decoded without consulting the field cache.
	dispatchStruct
	// dispatchPointerStruct: field is a pointer to a nested struct whose
	// field set is precomputed and whose pointer chain may need allocation.
	dispatchPointerStruct
	// dispatchSlice: field is a non-[]byte slice whose element dispatch and
	// optional struct fields are precomputed.
	dispatchSlice
	// dispatchMaxSize checks a field's schema limit before invoking the general
	// decoder. It is kept out of every unconstrained dispatch path so maxsize
	// support adds no per-field branch to existing schemas.
	dispatchMaxSize
	// dispatchPlain: fallback for fields not selected for custom-unmarshaler,
	// primitive fast, or cached nested-struct dispatch. Uses
	// decodeValueSkipUnmarshaler.
	dispatchPlain
)

type fieldInfo struct {
	structFields *fieldsType
	name         string
	index        []int
	nameFirst    uint64
	nameLast     uint64
	nameMid      uint64
	index0       int
	depth        int
	maxSize      uint64
	maxSizeKinds KindSet
	dispatch     fieldDispatch
	elemDispatch fieldDispatch
	nameLen      int8
	hasTag       bool
	// maxSizeCustom caches whether maxsize must precede custom unmarshaler
	// dispatch. Computing this from reflect.Type consults a sync.Map, so doing
	// it while decoding every tagged field would turn a schema property into a
	// recurring runtime cost.
	maxSizeCustom bool
}

func (f *fieldInfo) initKeyMatcher() {
	b := []byte(f.name)
	n := len(b)
	switch {
	case n >= 8 && n <= 24:
		f.nameLen = int8(n)
		f.nameFirst = binary.LittleEndian.Uint64(b)
		f.nameLast = binary.LittleEndian.Uint64(b[n-8:])
		f.nameMid = binary.LittleEndian.Uint64(b[n>>1-4:])
	case n >= 4 && n < 8:
		f.nameLen = int8(n)
		f.nameFirst = uint64(binary.LittleEndian.Uint32(b))
		f.nameLast = uint64(binary.LittleEndian.Uint32(b[n-4:]))
	default:
		f.nameLen = 0
	}
}

func (f *fieldInfo) matchesKey(key []byte) bool {
	n := len(key)
	if n < 4 || n != int(f.nameLen) {
		return string(key) == f.name
	}
	if n >= 8 {
		return binary.LittleEndian.Uint64(key) == f.nameFirst &&
			binary.LittleEndian.Uint64(key[n-8:]) == f.nameLast &&
			binary.LittleEndian.Uint64(key[n>>1-4:]) == f.nameMid
	}
	return binary.LittleEndian.Uint32(key) == uint32(f.nameFirst) &&
		binary.LittleEndian.Uint32(key[n-4:]) == uint32(f.nameLast)
}

const fieldOffsetCacheSlots = 64

type fieldsType struct {
	validationErr error
	namedFields   map[string]*fieldInfo // Map from field name to field info
	// These fill-once hints avoid fingerprint lookup for recurring key offsets
	// without writes on collisions. Schemas are shared across databases, so
	// callers must compare the complete key with the cached field's name.
	offsetFields      [fieldOffsetCacheSlots]atomic.Pointer[fieldInfo]
	fingerprintFields []fingerprintField
	customUnmarshaler bool
}

type fingerprintField struct {
	field       *fieldInfo
	fingerprint uint64
}

func (fs *fieldsType) fieldForKey(key []byte) (*fieldInfo, bool) {
	field, ok := fs.fieldForFingerprint(fieldKeyFingerprint(key))
	if ok && (field == nil || !field.matchesKey(key)) {
		field, ok = fs.namedFields[string(key)]
	}
	return field, ok
}

func (fs *fieldsType) fieldForFingerprint(fingerprint uint64) (*fieldInfo, bool) {
	mask := uint64(len(fs.fingerprintFields) - 1)
	index := (fingerprint ^ (fingerprint >> 16) ^ (fingerprint >> 32)) & mask
	for {
		entry := fs.fingerprintFields[index]
		if entry.fingerprint == 0 {
			return nil, false
		}
		if entry.fingerprint == fingerprint {
			return entry.field, true
		}
		index = (index + 1) & mask
	}
}

func fieldKeyFingerprint(key []byte) uint64 {
	// Length plus the first and last two bytes distinguish ordinary MMDB
	// field names cheaply. Collisions fall back to the full string map.
	n := len(key)
	// Add one to the length so the explicitly supported empty name does not
	// collide with the zero value used to mark an unoccupied table entry.
	fingerprint := uint64(n+1) << 32
	if n > 0 {
		fingerprint |= uint64(key[0]) << 24
		fingerprint |= uint64(key[n-1]) << 16
	}
	if n > 1 {
		fingerprint |= uint64(key[1]) << 8
		fingerprint |= uint64(key[n-2])
	}
	return fingerprint
}

func makeFingerprintFields(namedFields map[string]*fieldInfo) []fingerprintField {
	tableSize := 1
	for tableSize < len(namedFields)*2 {
		tableSize *= 2
	}
	fingerprintFields := make([]fingerprintField, tableSize)
	mask := uint64(tableSize - 1)
	for _, field := range namedFields {
		fingerprint := fieldKeyFingerprint([]byte(field.name))
		index := (fingerprint ^ (fingerprint >> 16) ^ (fingerprint >> 32)) & mask
		for fingerprintFields[index].fingerprint != 0 &&
			fingerprintFields[index].fingerprint != fingerprint {
			index = (index + 1) & mask
		}
		entry := &fingerprintFields[index]
		if entry.fingerprint != 0 {
			entry.field = nil
			continue
		}
		*entry = fingerprintField{fingerprint: fingerprint, field: field}
	}
	return fingerprintFields
}

type queueEntry struct {
	typ   reflect.Type
	index []int // Field index path
	depth int   // Embedding depth
}

func parseFieldTag(field reflect.StructField, tag string) (maxminddbtag.Options, error) {
	options, err := maxminddbtag.Parse(tag)
	if err != nil {
		return options, fmt.Errorf("invalid maxminddb struct tag on field %q: %w", field.Name, err)
	}
	return options, nil
}

// getEmbeddedStructType returns the struct type for embedded fields.
// Returns nil if the field is not an embeddable struct type.
func getEmbeddedStructType(fieldType reflect.Type) reflect.Type {
	if fieldType.Kind() == reflect.Struct {
		return fieldType
	}
	if fieldType.Kind() == reflect.Pointer && fieldType.Elem().Kind() == reflect.Struct {
		return fieldType.Elem()
	}
	return nil
}

// handleEmbeddedField processes an embedded field and returns true if the
// field should not also be added as a named field.
//
// An untagged embedded struct, or pointer to a struct, is queued so that its
// fields are promoted. As in encoding/json, an embedded field with a name tag
// is only a named field. Its fields are not promoted.
func handleEmbeddedField(
	field reflect.StructField,
	hasTag bool,
	queue *[]queueEntry,
	seen *map[reflect.Type]bool,
	fieldIndex []int,
	depth int,
) bool {
	if hasTag {
		return false
	}

	embeddedType := getEmbeddedStructType(field.Type)
	if embeddedType == nil {
		return false
	}

	if !(*seen)[embeddedType] {
		*queue = append(*queue, queueEntry{embeddedType, fieldIndex, depth + 1})
		(*seen)[embeddedType] = true
	}

	return true
}

type sliceElemInfo struct {
	structFields *fieldsType
	dispatch     fieldDispatch
}

// predeclaredTypes maps the kind of each predeclared boolean, numeric and
// string type that a database value can decode into to that type. The other
// entries are nil.
var predeclaredTypes = [...]reflect.Type{
	reflect.Bool:    reflect.TypeFor[bool](),
	reflect.Int:     reflect.TypeFor[int](),
	reflect.Int8:    reflect.TypeFor[int8](),
	reflect.Int16:   reflect.TypeFor[int16](),
	reflect.Int32:   reflect.TypeFor[int32](),
	reflect.Int64:   reflect.TypeFor[int64](),
	reflect.Uint:    reflect.TypeFor[uint](),
	reflect.Uint8:   reflect.TypeFor[uint8](),
	reflect.Uint16:  reflect.TypeFor[uint16](),
	reflect.Uint32:  reflect.TypeFor[uint32](),
	reflect.Uint64:  reflect.TypeFor[uint64](),
	reflect.Uintptr: reflect.TypeFor[uintptr](),
	reflect.Float32: reflect.TypeFor[float32](),
	reflect.Float64: reflect.TypeFor[float64](),
	reflect.String:  reflect.TypeFor[string](),
}

var (
	fieldsMap        sync.Map
	sliceElemMap     sync.Map
	unmarshalerCache sync.Map
	// unmarshalerPathCache maps a promotionKey to the result of
	// promotionFor.
	unmarshalerPathCache sync.Map
	// unmarshalerPromotionCache maps an unnamed struct type to the result of
	// unmarshalerPromotion.
	unmarshalerPromotionCache sync.Map
)

// hasNoUnmarshaler reports whether t, a type of the given kind, is an
// interface type or one of the types in predeclaredTypes. The decoder looks
// for an unmarshaler on a pointer to the destination, and a pointer to either
// has no methods. The result holds only for a pointer to t: an interface type
// can itself implement an unmarshaler interface. The decode path asks this
// first because the test costs less than the PkgPath call that
// mayImplementUnmarshalerNamed needs. A false result does not mean that t has
// an unmarshaler.
func hasNoUnmarshaler(t reflect.Type, kind reflect.Kind) bool {
	return kind == reflect.Interface || isPredeclared(t, kind)
}

// isPredeclared reports whether t, a type of the given kind, is one of the
// types in predeclaredTypes, such as uint64 or string.
func isPredeclared(t reflect.Type, kind reflect.Kind) bool {
	return kind < reflect.Kind(len(predeclaredTypes)) && predeclaredTypes[kind] == t
}

func mayImplementUnmarshaler(t reflect.Type) bool {
	return mayImplementUnmarshalerOfKind(t, t.Kind())
}

// mayImplementUnmarshalerOfKind is mayImplementUnmarshaler for a caller that
// already has t.Kind().
func mayImplementUnmarshalerOfKind(t reflect.Type, kind reflect.Kind) bool {
	return mayImplementUnmarshalerNamed(t, kind, t.PkgPath() != "")
}

// mayImplementUnmarshalerNamed is mayImplementUnmarshalerOfKind for a caller
// that already knows whether t is a named type.
func mayImplementUnmarshalerNamed(t reflect.Type, kind reflect.Kind, named bool) bool {
	// A pointer to an unnamed struct can implement an unmarshaler through an
	// embedded field. A pointer to another unnamed type cannot.
	if !named {
		if kind != reflect.Struct {
			return false
		}
	} else if kind == reflect.Interface {
		return false
	}

	if cached, ok := unmarshalerCache.Load(t); ok {
		return cached.(bool)
	}

	pointer := reflect.PointerTo(t)
	implements := pointer.Implements(cursorUnmarshalerType) || pointer.Implements(unmarshalerType)
	unmarshalerCache.Store(t, implements)
	return implements
}

// prepareUnnamedReceiver readies v, a value of the unnamed struct type t,
// before the decoder calls an unmarshaler that the struct gets from an
// embedded field. Go runs such a method on the embedded field that declares
// it, so a nil embedded pointer or interface on the way to that field would be
// a nil receiver. Decode does not use the function for the value passed to
// it. Decode calls such a method in any case, and prepareRootReceiver sets
// the first pointer for it. Named types are left as they are, so callers
// check for one first.
//
// When no embedded pointer or interface that could be on the way is nil, the
// function changes nothing and returns true. Otherwise, when it knows the way
// and the only nil field on it is an embedded pointer of v itself, it sets
// that pointer to a new value, records it in allocated, if allocated is not
// nil, and returns true. It returns false, with nothing allocated, when the
// way goes through a nil interface, a nil pointer that it cannot set, or a nil
// pointer inside an embedded named type, or when it does not know the way.
// The caller then decodes the struct by its fields, as it did before the
// decoder called promoted unmarshalers on unnamed structs.
//
// A named type on the way may both declare the method and embed a field that
// has it. reflect cannot tell that apart from a type that only promotes the
// method, so the function never sets a pointer inside a named type, which
// could change what the method sees.
func prepareUnnamedReceiver(
	v reflect.Value,
	t reflect.Type,
	allocated *allocatedPointers,
) bool {
	info := unmarshalerPromotion(t)
	if info.complete && !anyNilOnPaths(v, info.risky, info.name, 0) {
		return true
	}
	if !info.known {
		return false
	}
	var set []reflect.Value
	for k, i := range info.path {
		field := v.Field(i)
		switch field.Kind() {
		case reflect.Pointer:
			if field.IsNil() {
				// Only the first field of path is certainly on the way. A
				// named type below it may declare the method itself, so a nil
				// pointer there may not be on the way, and setting it could
				// change what the method sees.
				if k > 0 || !field.CanSet() {
					undoPointers(set)
					return false
				}
				field.Set(reflect.New(field.Type().Elem()))
				set = append(set, field)
			}
			field = field.Elem()
		case reflect.Interface:
			if nilReceiverInterface(field, info.name, 0) {
				undoPointers(set)
				return false
			}
		default:
		}
		v = field
	}
	if allocated != nil {
		for _, pointer := range set {
			allocated.record(pointer)
		}
	}
	return true
}

// undoPointers sets the pointers in set back to nil, in reverse order.
func undoPointers(set []reflect.Value) {
	for _, pointer := range slices.Backward(set) {
		pointer.SetZero()
	}
}

// nilReceiverInterface reports whether calling the method name through the
// embedded interface value v could have a nil receiver: v holds nothing, holds
// a nil pointer, or holds a struct that could get the method through a nil
// embedded pointer or interface. depth bounds the search through structs that
// embed interfaces.
func nilReceiverInterface(v reflect.Value, name string, depth int) bool {
	if v.IsNil() {
		return true
	}
	e := v.Elem()
	if e.Kind() == reflect.Pointer {
		if e.IsNil() {
			return true
		}
		e = e.Elem()
	}
	if e.Kind() != reflect.Struct {
		return false
	}
	if depth >= maxPromotionDepth {
		return true
	}
	info := promotionFor(e.Type(), name)
	return !info.complete || anyNilOnPaths(e, info.risky, name, depth+1)
}

// anyNilOnPaths reports whether an embedded pointer or interface at the end of
// any of paths, or a pointer on the way to one, is nil in v. An interface also
// counts when nilReceiverInterface reports it.
func anyNilOnPaths(v reflect.Value, paths [][]int, name string, depth int) bool {
	for _, path := range paths {
		current := v
		for _, i := range path {
			field := current.Field(i)
			switch field.Kind() {
			case reflect.Pointer:
				if field.IsNil() {
					return true
				}
				field = field.Elem()
			case reflect.Interface:
				if nilReceiverInterface(field, name, depth) {
					return true
				}
			default:
			}
			current = field
		}
	}
	return false
}

// promotionInfo describes how an unnamed struct gets its unmarshaler method.
type promotionInfo struct {
	// name is the name of the method.
	name string
	// path holds the field indexes to the embedded field whose type declares
	// the method, when known is true. The way to the method may stop at an
	// earlier field of path, whose type declares the method too. When known
	// is false, path holds the fields that the search found before it gave
	// up. The way to the method still goes through the first of them.
	path []int
	// risky holds the paths to every embedded pointer or interface field that
	// the method could come through. It is complete only when the search
	// covered every such field.
	risky    [][]int
	known    bool
	complete bool
}

// promotionKey is the key of unmarshalerPathCache.
type promotionKey struct {
	t    reflect.Type
	name string
}

const (
	// maxPromotionDepth bounds the search in unmarshalerPromotion. It also
	// stops the search on types that embed themselves through a pointer.
	maxPromotionDepth = 32
	// maxPromotionFields bounds the number of fields the search visits.
	maxPromotionFields = 256
)

// unmarshalerPromotion returns how the unnamed struct t gets the unmarshaler
// method that the decoder would call on a pointer to t. The result is cached.
//
// The reflect package does not say whether a named struct type declares a
// method or gets it from one of its own embedded fields. methodDeclaringType
// is sure that a type declares the method only when none of its embedded
// fields has it. For a type it is not sure about, the search covers both its
// own declaration and its embedded fields.
//
// For risky, the search visits every embedded field that has the method,
// level by level, and goes into each one that does not surely declare it.
// Every way to the method goes through those fields.
//
// For path, the search goes down one struct at a time. At each level, every
// way to the method goes through the embedded fields that have it. With one
// such field, the method comes through it: the search stops there if the
// field's type surely declares the method, and goes into the field otherwise.
// With several, Go takes the one that declares the method at this level,
// which is unique because Implements reported no ambiguity, so the search
// stops at a field that surely declares it and gives up otherwise. When the
// search did not give up, the way to the method is a prefix of path that
// always includes its first field. When it gave up, only the first field of
// path, if there is one, is sure to be on the way.
func unmarshalerPromotion(t reflect.Type) promotionInfo {
	if cached, ok := unmarshalerPromotionCache.Load(t); ok {
		return cached.(promotionInfo)
	}
	// tryCustomUnmarshal prefers CursorUnmarshaler, so the search must look
	// for its method when t has it.
	name := unmarshalMethod
	if reflect.PointerTo(t).Implements(cursorUnmarshalerType) {
		name = cursorUnmarshalMethod
	}
	actual, _ := unmarshalerPromotionCache.LoadOrStore(t, promotionFor(t, name))
	return actual.(promotionInfo)
}

// promotionFor is unmarshalerPromotion for the method name of the struct type
// t, which may be named.
func promotionFor(t reflect.Type, name string) promotionInfo {
	key := promotionKey{t: t, name: name}
	if cached, ok := unmarshalerPathCache.Load(key); ok {
		return cached.(promotionInfo)
	}
	info := promotionInfo{name: name}
	info.path, info.known = knownPromotionPath(t, name)
	info.risky, info.complete = riskyPromotionFields(t, name)
	actual, _ := unmarshalerPathCache.LoadOrStore(key, info)
	return actual.(promotionInfo)
}

func knownPromotionPath(t reflect.Type, name string) ([]int, bool) {
	var path []int
	current := t
	for range maxPromotionDepth {
		var candidates, declaring []int
		var inner reflect.Type
		for i := range current.NumField() {
			field := current.Field(i)
			if !field.Anonymous || !typeHasMethod(field.Type, name) {
				continue
			}
			candidates = append(candidates, i)
			fieldType, declares := methodDeclaringType(field.Type, name)
			if declares {
				declaring = append(declaring, i)
			}
			inner = fieldType
		}
		switch {
		case len(declaring) == 1:
			path = append(path, declaring[0])
			return path, true
		case len(candidates) == 1 && len(declaring) == 0:
			// The method comes through this field, but its type may declare
			// the method itself, so the way may stop here.
			path = append(path, candidates[0])
			current = inner
		default:
			return path, false
		}
	}
	return path, false
}

func riskyPromotionFields(t reflect.Type, name string) ([][]int, bool) {
	type node struct {
		t    reflect.Type
		path []int
	}
	var risky [][]int
	visited := 0
	level := []node{{t: t}}
	for range maxPromotionDepth {
		if len(level) == 0 {
			return risky, true
		}
		var next []node
		for _, n := range level {
			for i := range n.t.NumField() {
				field := n.t.Field(i)
				if !field.Anonymous || !typeHasMethod(field.Type, name) {
					continue
				}
				visited++
				if visited > maxPromotionFields {
					return nil, false
				}
				path := append(slices.Clip(n.path), i)
				if kind := field.Type.Kind(); kind == reflect.Pointer || kind == reflect.Interface {
					risky = append(risky, path)
				}
				if inner, declares := methodDeclaringType(field.Type, name); !declares {
					next = append(next, node{t: inner, path: path})
				}
			}
		}
		level = next
	}
	return risky, len(level) == 0
}

// typeHasMethod reports whether an addressable embedded field of type t gives
// its parent the method name, which must be unmarshalMethod or
// cursorUnmarshalMethod.
func typeHasMethod(t reflect.Type, name string) bool {
	if kind := t.Kind(); kind != reflect.Pointer && kind != reflect.Interface {
		t = reflect.PointerTo(t)
	}
	// Each call takes a constant name. For a MethodByName call with a
	// variable name, or any reflect.Type.Method call, the linker keeps every
	// exported method of every type in the program.
	var ok bool
	switch name {
	case cursorUnmarshalMethod:
		_, ok = t.MethodByName(cursorUnmarshalMethod)
	case unmarshalMethod:
		_, ok = t.MethodByName(unmarshalMethod)
	default:
		panic("typeHasMethod: unknown method name " + name)
	}
	return ok
}

// methodDeclaringType reports whether the embedded field type t declares the
// method name itself, as unmarshalerPromotion decides it. When it does
// not, it returns the struct type to search next.
func methodDeclaringType(t reflect.Type, name string) (reflect.Type, bool) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return t, true
	}
	for field := range t.Fields() {
		if field.Anonymous && typeHasMethod(field.Type, name) {
			return t, false
		}
	}
	return t, true
}

func cachedFields(result reflect.Value) *fieldsType {
	return cachedFieldsForType(result.Type())
}

func cachedFieldsForType(resultType reflect.Type) *fieldsType {
	return cachedFieldsForTypeWithStack(resultType, nil)
}

func cachedFieldsForTypeWithStack(
	resultType reflect.Type,
	stack map[reflect.Type]bool,
) *fieldsType {
	if fields, ok := fieldsMap.Load(resultType); ok {
		return fields.(*fieldsType)
	}

	if stack != nil && stack[resultType] {
		return nil
	}

	nextStack := make(map[reflect.Type]bool, len(stack)+1)
	for typ := range stack {
		nextStack[typ] = true
	}
	nextStack[resultType] = true

	fields := makeStructFieldsWithStack(resultType, nextStack)
	actual, _ := fieldsMap.LoadOrStore(resultType, fields)

	return actual.(*fieldsType)
}

// makeStructFields implements json/v2 style field precedence rules.
func makeStructFields(rootType reflect.Type) *fieldsType {
	return makeStructFieldsWithStack(rootType, map[reflect.Type]bool{rootType: true})
}

func makeStructFieldsWithStack(
	rootType reflect.Type,
	stack map[reflect.Type]bool,
) *fieldsType {
	// Breadth-first traversal to collect all fields with depth information

	queue := []queueEntry{{rootType, nil, 0}}
	var allFields []fieldInfo
	var validationErr error
	seen := make(map[reflect.Type]bool)
	seen[rootType] = true

	// Collect all reachable fields using breadth-first search
	for len(queue) > 0 {
		entry := queue[0]
		queue = queue[1:]

		for i := range entry.typ.NumField() {
			field := entry.typ.Field(i)

			// Skip unexported fields (except embedded structs and embedded
			// pointers to structs, which can have exported fields)
			if !field.IsExported() &&
				(!field.Anonymous || getEmbeddedStructType(field.Type) == nil) {
				continue
			}

			// Build field index path
			fieldIndex := make([]int, len(entry.index)+1)
			copy(fieldIndex, entry.index)
			fieldIndex[len(entry.index)] = i

			// Parse maxminddb tag
			fieldName := field.Name
			hasTag := false
			var tagOptions maxminddbtag.Options
			tag, ok, err := maxminddbtag.Lookup(string(field.Tag))
			if validationErr == nil && err != nil {
				validationErr = fmt.Errorf(
					"invalid maxminddb struct tag on field %q: %w",
					field.Name,
					err,
				)
			}
			if ok {
				tagOptions, err = parseFieldTag(field, tag)
				if validationErr == nil && err != nil {
					validationErr = err
				}

				if tagOptions.Ignored {
					continue // Skip ignored fields
				}
				if tagOptions.HasName {
					fieldName = tagOptions.Name
					hasTag = true
				}
			}

			// Validate maxsize before embedded fields can be flattened away.
			// A field with more than maxPointerIndirection pointer layers is
			// not a tag error. Decoding into the field returns the error.
			if tagOptions.HasMaxSize && validationErr == nil &&
				unwrapPtrType(field.Type).Kind() != reflect.Pointer {
				if _, supported := maxSizeKindsForType(field.Type); !supported {
					validationErr = fmt.Errorf(
						"invalid maxminddb struct tag on field %q: maxsize is only supported for maps, slices, strings, and bytes",
						field.Name,
					)
				}
			}

			// Handle embedded structs and embedded pointers to structs
			if field.Anonymous && handleEmbeddedField(
				field, hasTag, &queue, &seen, fieldIndex, entry.depth,
			) {
				continue
			}

			info := classifyField(field, tagOptions, stack)
			info.index = fieldIndex // Will be reindexed later for optimization
			info.name = fieldName
			info.hasTag = hasTag
			info.depth = entry.depth
			allFields = append(allFields, info)
		}
	}

	namedFields := dominantFields(allFields)

	fields := &fieldsType{
		namedFields:       namedFields,
		fingerprintFields: makeFingerprintFields(namedFields),
		validationErr:     validationErr,
		customUnmarshaler: mayImplementUnmarshaler(rootType),
	}

	// Reindex all fields for optimized access
	fields.reindex()

	return fields
}

// classifyField resolves the dispatch strategy once per field. Custom
// unmarshaler possibility takes precedence over fast-path eligibility so a
// named primitive type with a custom pointer receiver takes the slow path.
// The switch is exhaustive because dispatchPlain is the fallback.
//
// The caller must set index, name, hasTag and depth in the result.
func classifyField(
	field reflect.StructField,
	tagOptions maxminddbtag.Options,
	stack map[reflect.Type]bool,
) fieldInfo {
	fieldType := field.Type
	unwrappedFieldType := unwrapPtrType(fieldType)
	var dispatch fieldDispatch
	var elemDispatch fieldDispatch
	var structFields *fieldsType
	maxSizeCustom := mayImplementUnmarshaler(unwrappedFieldType)
	maxSizeKinds, maxSizeSupported := maxSizeKindsForField(
		fieldType,
		maxSizeCustom,
	)
	switch {
	case field.Anonymous && !field.IsExported() && fieldType.Kind() == reflect.Pointer:
		// Reflection cannot set an embedded pointer to an unexported
		// struct. Only decodeValueImpl checks for that.
		dispatch = dispatchPlain
		if maxSizeCustom {
			dispatch = dispatchUnmarshaler
		}
	case tagOptions.HasMaxSize && maxSizeSupported:
		dispatch = dispatchMaxSize
	case !maxSizeCustom && fieldType.Kind() == reflect.Slice && fieldType != sliceType:
		dispatch = dispatchSlice
		elemDispatch, structFields = classifyValueType(fieldType.Elem(), stack)
	default:
		dispatch, structFields = classifyValueTypeWithUnwrapped(
			fieldType,
			unwrappedFieldType,
			maxSizeCustom,
			stack,
		)
	}
	return fieldInfo{
		structFields:  structFields,
		dispatch:      dispatch,
		elemDispatch:  elemDispatch,
		maxSize:       tagOptions.MaxSize,
		maxSizeKinds:  maxSizeKinds,
		maxSizeCustom: maxSizeCustom,
	}
}

// dominantFields applies the precedence rules to fields with the same name
// and returns the field that wins for each name.
func dominantFields(allFields []fieldInfo) map[string]*fieldInfo {
	// Pre-size the map based on field count for better memory efficiency
	namedFields := make(map[string]*fieldInfo, len(allFields))
	fieldsByName := make(map[string][]fieldInfo, len(allFields))

	// Group fields by name
	for _, field := range allFields {
		fieldsByName[field.name] = append(fieldsByName[field.name], field)
	}

	// Apply precedence rules for each field name
	// Store results in a flattened slice to allow pointer references
	flatFields := make([]fieldInfo, 0, len(fieldsByName))

	for name, fields := range fieldsByName {
		if len(fields) == 1 {
			// No conflict, use the field
			flatFields = append(flatFields, fields[0])
			namedFields[name] = &flatFields[len(flatFields)-1]
			continue
		}

		// Find the dominant field using json/v2 precedence rules:
		// 1. Shallowest depth wins
		// 2. Among same depth, explicitly tagged field wins
		// 3. Among same depth with same tag status, first declared wins

		dominant := fields[0]
		for i := 1; i < len(fields); i++ {
			candidate := fields[i]

			// Shallowest depth wins
			if candidate.depth < dominant.depth {
				dominant = candidate
				continue
			}
			if candidate.depth > dominant.depth {
				continue
			}

			// Same depth: explicitly tagged field wins
			if candidate.hasTag && !dominant.hasTag {
				dominant = candidate
				continue
			}
			if !candidate.hasTag && dominant.hasTag {
				continue
			}

			// Same depth and tag status: first declared wins (keep current dominant)
		}

		flatFields = append(flatFields, dominant)
		namedFields[name] = &flatFields[len(flatFields)-1]
	}

	return namedFields
}

func cachedSliceElemInfo(elemType reflect.Type) sliceElemInfo {
	if info, ok := sliceElemMap.Load(elemType); ok {
		return info.(sliceElemInfo)
	}
	dispatch, structFields := classifyValueType(elemType, nil)
	info := sliceElemInfo{
		structFields: structFields,
		dispatch:     dispatch,
	}
	actual, _ := sliceElemMap.LoadOrStore(elemType, info)
	return actual.(sliceElemInfo)
}

func classifyValueType(
	t reflect.Type,
	stack map[reflect.Type]bool,
) (fieldDispatch, *fieldsType) {
	unwrapped := unwrapPtrType(t)
	return classifyValueTypeWithUnwrapped(
		t,
		unwrapped,
		mayImplementUnmarshaler(unwrapped),
		stack,
	)
}

func classifyValueTypeWithUnwrapped(
	t reflect.Type,
	unwrapped reflect.Type,
	mayUnmarshal bool,
	stack map[reflect.Type]bool,
) (fieldDispatch, *fieldsType) {
	switch {
	case mayUnmarshal || unwrapped.Kind() == reflect.Interface:
		return dispatchUnmarshaler, nil
	case t.Kind() == reflect.String:
		return dispatchString, nil
	case isFastDecodeType(t):
		return dispatchFast, nil
	case unwrapped.Kind() == reflect.Struct &&
		unwrapped != bigIntType &&
		!stack[unwrapped]:
		structFields := cachedFieldsForTypeWithStack(unwrapped, stack)
		if t.Kind() == reflect.Pointer {
			return dispatchPointerStruct, structFields
		}
		return dispatchStruct, structFields
	default:
		return dispatchPlain, nil
	}
}

// reindex optimizes field indices to avoid bounds checks during runtime.
// This follows the json/v2 pattern of splitting the first index from the remainder.
func (fs *fieldsType) reindex() {
	for _, field := range fs.namedFields {
		field.initKeyMatcher()
		if len(field.index) > 0 {
			field.index0 = field.index[0]
			field.index = field.index[1:]
			if len(field.index) == 0 {
				field.index = nil // avoid pinning the backing slice
			}
		}
	}
}

// addressableValue wraps a reflect.Value that decoding can set, to optimize
// field access and embedded pointer handling. The value is addressable, with
// 2 exceptions: a map, and a pointer that decodeValueImpl loads from an
// interface.
type addressableValue struct {
	reflect.Value
}

// isFastDecodeType determines if a field type can use optimized decode paths.
func isFastDecodeType(t reflect.Type) bool {
	if t == sliceType {
		return true
	}

	switch t.Kind() {
	case reflect.String,
		reflect.Bool,
		reflect.Int32,
		reflect.Uint,
		reflect.Uint16,
		reflect.Uint32,
		reflect.Uint64,
		reflect.Float32,
		reflect.Float64:
		return true
	case reflect.Pointer:
		t = unwrapPtrType(t)
		return t.Kind() != reflect.Pointer && isFastDecodeType(t)
	default:
		return false
	}
}

func typeMayImplementUnmarshaler(t reflect.Type) bool {
	unwrapped := unwrapPtrType(t)
	kind := unwrapped.Kind()
	return kind == reflect.Interface || mayImplementUnmarshalerOfKind(unwrapped, kind)
}

// unwrapPtrType strips all pointer indirection from t and returns the
// underlying element type. Used to find the addressable receiver type that
// mayImplementUnmarshaler should check for either custom interface, since
// decoding allocates and dereferences as many *T layers as the field declares.
//
// It strips at most maxPointerIndirection layers, so the result is still a
// pointer type for a type that refers to itself, such as "type P *P".
// Decoding into that result returns an error.
func unwrapPtrType(t reflect.Type) reflect.Type {
	for range maxPointerIndirection {
		if t.Kind() != reflect.Pointer {
			break
		}
		t = t.Elem()
	}
	return t
}

func maxSizeKindsForType(t reflect.Type) (KindSet, bool) {
	t = unwrapPtrType(t)
	switch t.Kind() {
	case reflect.Map:
		return NewKindSet(KindMap), true
	case reflect.Slice:
		if t == sliceType {
			return NewKindSet(KindBytes, KindSlice), true
		}
		return NewKindSet(KindSlice), true
	case reflect.String:
		return NewKindSet(KindString), true
	default:
		return 0, false
	}
}

func maxSizeKindsForField(t reflect.Type, customUnmarshaler bool) (KindSet, bool) {
	kinds, supported := maxSizeKindsForType(t)
	if supported && customUnmarshaler {
		// A custom callback may accept any MMDB encoding regardless of its Go
		// type's underlying shape. Apply the schema limit to every size-bearing
		// kind before transferring control to it.
		return supportedMaxSizeKinds, true
	}
	return kinds, supported
}

func (d *ReflectionDecoder) decodeAny(
	offset uint,
	result addressableValue,
	depth int,
) error {
	if !result.IsNil() {
		existing := result.Elem()
		if existing.Kind() == reflect.Pointer && !existing.IsNil() {
			_, err := d.decodeValue(offset, result, depth)
			return err
		}
	}
	kind, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return err
	}
	// The destination is an empty interface, and a retained pointer has
	// already been handled above. Avoid repeating destination and integer
	// width dispatch for directly encoded unsigned scalars.
	switch kind {
	case KindUint16:
		value, _, err := d.decodeUint16(size, dataOffset)
		if err != nil {
			return err
		}
		result.Set(reflect.ValueOf(uint64(value)))
		return nil
	case KindUint32:
		value, _, err := d.decodeUint32(size, dataOffset)
		if err != nil {
			return err
		}
		result.Set(reflect.ValueOf(uint64(value)))
		return nil
	case KindUint64:
		value, _, err := d.decodeUint64(size, dataOffset)
		if err != nil {
			return err
		}
		result.Set(reflect.ValueOf(value))
		return nil
	}
	_, err = d.decodeFromType(kind, size, dataOffset, result, depth+1)
	return err
}

func (av addressableValue) fieldByIndexSlow(
	remainingIndex []int,
	mayAlloc bool,
) addressableValue {
	for _, i := range remainingIndex {
		av = av.indirect(mayAlloc)
		if !av.IsValid() {
			return av
		}
		av = addressableValue{Value: av.Field(i)}
	}
	return av
}

// fieldByIndexAlloc walks the same path as fieldByIndexSlow and initializes
// nil embedded pointers. It also returns the first pointer that it
// initialized, or an invalid value if it initialized none.
func (av addressableValue) fieldByIndexAlloc(
	remainingIndex []int,
) (addressableValue, reflect.Value) {
	var first reflect.Value
	for _, i := range remainingIndex {
		if !first.IsValid() && av.Kind() == reflect.Pointer && av.IsNil() && av.CanSet() {
			first = av.Value
		}
		av = av.indirect(true)
		if !av.IsValid() {
			return av, first
		}
		av = addressableValue{Value: av.Field(i)}
	}
	return av, first
}

// indirect handles pointer dereferencing and initialization.
func (av addressableValue) indirect(mayAlloc bool) addressableValue {
	if av.Kind() == reflect.Pointer {
		if av.IsNil() {
			if !mayAlloc || !av.CanSet() {
				return addressableValue{} // Return invalid value
			}
			av.Set(reflect.New(av.Type().Elem()))
		}
		av = addressableValue{Value: av.Elem()}
	}
	return av
}

// tryFastDecodeString uses the key decoder to validate either an inline string
// or one database pointer to a string. Failures fall back to value decoding so
// type errors describe a value, not a map key. Callers must have an active budget.
// Keep this in sync with dispatchString in decodeStructWithFields.
func (d *ReflectionDecoder) tryFastDecodeString(
	offset uint,
	result addressableValue,
	depth int,
) (uint, bool) {
	// Leave the depth boundary to the general decoder. Following a database
	// pointer adds one level, even though its target is a scalar.
	if !fastPathDepthOK(depth, true) {
		return 0, false
	}
	value, cacheOffset, nextOffset, err := d.decodeKeyAt(offset)
	if err != nil || uint(len(value)) > uint(d.payloadRemaining) {
		return 0, false
	}
	d.payloadRemaining -= uint32(len(value))
	result.SetString(d.decodeStringBytes(cacheOffset, value))
	return nextOffset, true
}

// tryFastDecodeTyped returns (newOffset, true) on success and (0, false)
// on any failure: a malformed buffer, a DB-type/Go-kind mismatch, or an
// inner decode error. Callers surface failures by re-decoding from the same
// offset via the slow path, which re-encounters the underlying error and
// propagates it with proper context. The fast path itself never logs or wraps.
// String and []byte callers must have an active operation budget; standalone
// payload entry points use their unbudgeted fast paths instead.
// Keep the scalar cases in sync with tryFastDecodePointer.
//
//nolint:gocyclo // Separate scalar and pointer dispatch keeps scalar decoding fast.
func (d *ReflectionDecoder) tryFastDecodeTyped(
	offset uint,
	result addressableValue,
	depth int,
) (uint, bool) {
	if !fastPathDepthOK(depth, false) {
		return 0, false
	}
	typeNum, size, newOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, false
	}

	var pointerEndOffset uint
	if typeNum == KindPointer {
		if !fastPathDepthOK(depth, true) {
			return 0, false
		}
		var pointer uint
		pointer, pointerEndOffset, err = d.decodePointer(size, newOffset)
		if err != nil {
			return 0, false
		}
		typeNum, size, newOffset, err = d.decodeCtrlData(pointer)
		if err != nil || typeNum == KindPointer {
			return 0, false
		}
	}

	var finalOffset uint
	switch result.Kind() {
	case reflect.Slice:
		if result.Type() != sliceType || typeNum != KindBytes || size > uint(d.payloadRemaining) {
			return 0, false
		}
		var value []byte
		value, finalOffset, err = d.decodeBytes(size, newOffset)
		if err != nil {
			return 0, false
		}
		d.payloadRemaining -= uint32(size)
		result.SetBytes(value)
	case reflect.String:
		if typeNum != KindString || size > uint(d.payloadRemaining) {
			return 0, false
		}
		var value string
		value, finalOffset, err = d.decodeString(size, newOffset)
		if err != nil {
			return 0, false
		}
		d.payloadRemaining -= uint32(size)
		result.SetString(value)
	case reflect.Uint:
		var value uint64
		switch typeNum {
		case KindUint16:
			var v uint16
			v, finalOffset, err = d.decodeUint16(size, newOffset)
			if err != nil {
				return 0, false
			}
			value = uint64(v)
		case KindUint32:
			var v uint32
			v, finalOffset, err = d.decodeUint32(size, newOffset)
			if err != nil {
				return 0, false
			}
			value = uint64(v)
		case KindUint64:
			value, finalOffset, err = d.decodeUint64(size, newOffset)
			if err != nil || uint64(uint(value)) != value {
				return 0, false
			}
		default:
			return 0, false
		}
		result.SetUint(value)
	case reflect.Uint32:
		if typeNum != KindUint32 {
			return 0, false
		}
		var value uint32
		value, finalOffset, err = d.decodeUint32(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetUint(uint64(value))
	case reflect.Uint16:
		if typeNum != KindUint16 {
			return 0, false
		}
		var value uint16
		value, finalOffset, err = d.decodeUint16(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetUint(uint64(value))
	case reflect.Uint64:
		if typeNum != KindUint64 {
			return 0, false
		}
		var value uint64
		value, finalOffset, err = d.decodeUint64(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetUint(value)
	case reflect.Bool:
		if typeNum != KindBool {
			return 0, false
		}
		var value bool
		value, finalOffset, err = d.decodeBool(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetBool(value)
	case reflect.Int32:
		if typeNum != KindInt32 {
			return 0, false
		}
		var value int32
		value, finalOffset, err = d.decodeInt32(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetInt(int64(value))
	case reflect.Float32:
		if typeNum != KindFloat32 {
			return 0, false
		}
		var value float32
		value, finalOffset, err = d.decodeFloat32(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetFloat(float64(value))
	case reflect.Float64:
		if typeNum != KindFloat64 {
			return 0, false
		}
		var value float64
		value, finalOffset, err = d.decodeFloat64(size, newOffset)
		if err != nil {
			return 0, false
		}
		result.SetFloat(value)
	case reflect.Pointer:
		return d.tryFastDecodePointer(typeNum, size, newOffset, pointerEndOffset, result)
	default:
		return 0, false
	}

	if pointerEndOffset != 0 {
		return pointerEndOffset, true
	}
	return finalOffset, true
}

// Keep the scalar cases in sync with tryFastDecodeTyped.
//
//nolint:gocyclo,maintidx // Flat type dispatch for pointer-wrapped scalar fields.
func (d *ReflectionDecoder) tryFastDecodePointer(
	typeNum Kind,
	size uint,
	newOffset uint,
	pointerEndOffset uint,
	result addressableValue,
) (uint, bool) {
	for result.Kind() == reflect.Pointer && !result.IsNil() {
		result = addressableValue{Value: result.Elem()}
	}
	kind := result.Kind()
	isNilPtr := kind == reflect.Pointer
	var elemType reflect.Type
	if isNilPtr {
		elemType = unwrapPtrType(result.Type())
		kind = elemType.Kind()
	}

	var (
		finalOffset uint
		err         error
	)
	switch kind {
	case reflect.Slice:
		if isNilPtr {
			if elemType != sliceType {
				return 0, false
			}
		} else if result.Type() != sliceType {
			return 0, false
		}
		if typeNum != KindBytes || size > uint(d.payloadRemaining) {
			return 0, false
		}
		var value []byte
		value, finalOffset, err = d.decodeBytes(size, newOffset)
		if err != nil {
			return 0, false
		}
		d.payloadRemaining -= uint32(size)
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetBytes(value)
	case reflect.String:
		if typeNum != KindString || size > uint(d.payloadRemaining) {
			return 0, false
		}
		var value string
		value, finalOffset, err = d.decodeString(size, newOffset)
		if err != nil {
			return 0, false
		}
		d.payloadRemaining -= uint32(size)
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetString(value)
	case reflect.Uint:
		var value uint64
		switch typeNum {
		case KindUint16:
			var v uint16
			v, finalOffset, err = d.decodeUint16(size, newOffset)
			if err != nil {
				return 0, false
			}
			value = uint64(v)
		case KindUint32:
			var v uint32
			v, finalOffset, err = d.decodeUint32(size, newOffset)
			if err != nil {
				return 0, false
			}
			value = uint64(v)
		case KindUint64:
			value, finalOffset, err = d.decodeUint64(size, newOffset)
			if err != nil || uint64(uint(value)) != value {
				return 0, false
			}
		default:
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetUint(value)
	case reflect.Uint32:
		if typeNum != KindUint32 {
			return 0, false
		}
		var value uint32
		value, finalOffset, err = d.decodeUint32(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetUint(uint64(value))
	case reflect.Uint16:
		if typeNum != KindUint16 {
			return 0, false
		}
		var value uint16
		value, finalOffset, err = d.decodeUint16(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetUint(uint64(value))
	case reflect.Uint64:
		if typeNum != KindUint64 {
			return 0, false
		}
		var value uint64
		value, finalOffset, err = d.decodeUint64(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetUint(value)
	case reflect.Bool:
		if typeNum != KindBool {
			return 0, false
		}
		var value bool
		value, finalOffset, err = d.decodeBool(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetBool(value)
	case reflect.Int32:
		if typeNum != KindInt32 {
			return 0, false
		}
		var value int32
		value, finalOffset, err = d.decodeInt32(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetInt(int64(value))
	case reflect.Float32:
		if typeNum != KindFloat32 {
			return 0, false
		}
		var value float32
		value, finalOffset, err = d.decodeFloat32(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetFloat(float64(value))
	case reflect.Float64:
		if typeNum != KindFloat64 {
			return 0, false
		}
		var value float64
		value, finalOffset, err = d.decodeFloat64(size, newOffset)
		if err != nil {
			return 0, false
		}
		if isNilPtr {
			result = derefAllocPointers(result)
		}
		result.SetFloat(value)
	default:
		return 0, false
	}

	if pointerEndOffset != 0 {
		return pointerEndOffset, true
	}
	return finalOffset, true
}

func derefAllocPointers(result addressableValue) addressableValue {
	for result.Kind() == reflect.Pointer {
		if result.IsNil() {
			result.Set(reflect.New(result.Type().Elem()))
		}
		result = addressableValue{Value: result.Elem()}
	}
	return result
}

func (d *ReflectionDecoder) tryFastDecodeUnbudgetedString(
	offset uint,
	result addressableValue,
) bool {
	bufferLen := uint(len(d.buffer))
	if offset < bufferLen {
		ctrlByte := d.buffer[offset]
		size := uint(ctrlByte & 0x1f)
		dataOffset := offset + 1
		if Kind(ctrlByte>>5) == KindString && size < 29 &&
			hasBufferRange(bufferLen, dataOffset, size) {
			result.SetString(d.decodeCompactString(size, dataOffset))
			return true
		}
	}
	typeNum, size, newOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return false
	}
	if typeNum == KindString {
		value, _, err := d.decodeString(size, newOffset)
		if err != nil {
			return false
		}
		result.SetString(value)
		return true
	}
	return false
}

func (d *ReflectionDecoder) tryFastDecodeUnbudgetedBytes(
	offset uint,
	result addressableValue,
) bool {
	typeNum, size, newOffset, err := d.decodeCtrlData(offset)
	if err != nil || typeNum != KindBytes {
		return false
	}
	value, _, err := d.decodeBytes(size, newOffset)
	if err != nil {
		return false
	}
	result.SetBytes(value)
	return true
}
