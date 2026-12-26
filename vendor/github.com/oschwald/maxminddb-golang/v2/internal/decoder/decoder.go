// Package decoder provides low-level decoding utilities for MaxMind DB data.
package decoder

import (
	"fmt"
	"iter"
	"strings"
	"sync"

	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

// Decoder allows decoding of a single value stored at a specific offset
// in the database.
type Decoder struct {
	// cursorDecoder remains valid if a cursor outlives a pooled Decoder.
	cursorDecoder *DataDecoder
	d             *DataDecoder
	ownedData     DataDecoder
	offset        uint
	nextOffset    uint
	hasNextOffset bool
}

var decoderPool = sync.Pool{New: func() any { return new(Decoder) }}

type decoderOptions struct {
	stringCache bool
}

// DecoderOption configures a Decoder.
type DecoderOption func(*decoderOptions)

// NewDecoder creates a new Decoder with the given DataDecoder, offset, and options.
func NewDecoder(d DataDecoder, offset uint, options ...DecoderOption) *Decoder {
	if len(options) > 0 {
		var opts decoderOptions
		for _, option := range options {
			option(&opts)
		}
		if opts.stringCache && d.stringCache == nil {
			d.stringCache = newStringCache()
		}
	}

	decoder := &Decoder{ownedData: d, offset: offset}
	decoder.d = &decoder.ownedData
	decoder.cursorDecoder = decoder.d
	return decoder
}

// WithStringCache enables string caching without replacing an existing cache.
func WithStringCache() DecoderOption {
	return func(options *decoderOptions) {
		options.stringCache = true
	}
}

func acquireDecoder(d *DataDecoder, offset uint) *Decoder {
	decoder := decoderPool.Get().(*Decoder)
	*decoder = Decoder{d: d, cursorDecoder: d, offset: offset}
	return decoder
}

func releaseDecoder(decoder *Decoder) {
	*decoder = Decoder{}
	decoderPool.Put(decoder)
}

// ReadBool reads the value pointed by the decoder as a bool.
//
// Returns an error if the database is malformed or if the pointed value is not a bool.
func (d *Decoder) ReadBool() (bool, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindBool)
	if err != nil {
		return false, d.wrapError(err)
	}

	value, newOffset, err := d.d.decodeBool(size, offset)
	if err != nil {
		return false, d.wrapError(err)
	}
	d.setNextOffset(newOffset)
	return value, nil
}

// ReadString reads the value pointed by the decoder as a string.
//
// Returns an error if the database is malformed or if the pointed value is not a string.
func (d *Decoder) ReadString() (string, error) {
	value, newOffset, err := d.dataDecoder().decodeStringValue(d.offset)
	if err != nil {
		return "", d.wrapError(err)
	}
	d.setNextOffset(newOffset)
	return value, nil
}

// ReadBytes reads the value pointed by the decoder as bytes. The returned bytes
// alias the decoder input and must not be modified. Copy them before retaining
// them.
//
// Returns an error if the database is malformed or if the pointed value is not bytes.
func (d *Decoder) ReadBytes() ([]byte, error) {
	val, err := d.readBytes(KindBytes)
	if err != nil {
		return nil, d.wrapError(err)
	}
	return val, nil
}

// ReadFloat32 reads the value pointed by the decoder as a float32.
//
// Returns an error if the database is malformed or if the pointed value is not a float.
func (d *Decoder) ReadFloat32() (float32, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindFloat32)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeFloat32(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadFloat64 reads the value pointed by the decoder as a float64.
//
// Returns an error if the database is malformed or if the pointed value is not a double.
func (d *Decoder) ReadFloat64() (float64, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindFloat64)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeFloat64(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadInt32 reads the value pointed by the decoder as an int32.
//
// Returns an error if the database is malformed or if the pointed value is not an int32.
func (d *Decoder) ReadInt32() (int32, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindInt32)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeInt32(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadUint16 reads the value pointed by the decoder as a uint16.
//
// Returns an error if the database is malformed or if the pointed value is not a uint16.
func (d *Decoder) ReadUint16() (uint16, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindUint16)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeUint16(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadUint32 reads the value pointed by the decoder as a uint32.
//
// Returns an error if the database is malformed or if the pointed value is not a uint32.
func (d *Decoder) ReadUint32() (uint32, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindUint32)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeUint32(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadUint64 reads the value pointed by the decoder as a uint64.
//
// Returns an error if the database is malformed or if the pointed value is not a uint64.
func (d *Decoder) ReadUint64() (uint64, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindUint64)
	if err != nil {
		return 0, d.wrapError(err)
	}

	value, nextOffset, err := d.d.decodeUint64(size, offset)
	if err != nil {
		return 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return value, nil
}

// ReadUint128 reads the value pointed by the decoder as a uint128.
//
// Returns an error if the database is malformed or if the pointed value is not a uint128.
func (d *Decoder) ReadUint128() (hi, lo uint64, err error) {
	size, offset, err := d.decodeCtrlDataAndFollow(KindUint128)
	if err != nil {
		return 0, 0, d.wrapError(err)
	}

	hi, lo, nextOffset, err := d.d.decodeUint128(size, offset)
	if err != nil {
		return 0, 0, d.wrapError(err)
	}

	d.setNextOffset(nextOffset)
	return hi, lo, nil
}

// ReadMap returns an iterator to read the map along with the map size. The
// size can be used to pre-allocate a map with the correct capacity for better
// performance. The first value from the iterator is the key. Please note that
// this byte slice is only valid during the iteration. This is done to avoid
// an unnecessary allocation. You must make a copy of it if you are storing it
// for later use. The second value is an error indicating that the database is
// malformed or that the pointed value is not a map.
//
// When the iteration ends or the caller stops it, the Decoder is directly
// after the map. If a pointer led to the map, the Decoder is directly after
// that pointer. Each range of the iterator starts at the first entry and
// leaves the Decoder at this same position. The position of the Decoder when
// the range starts has no effect.
//
// When the iterator yields an error, the range ends and the position of the
// Decoder is not defined.
//
// When the caller stops the range early and no pointer led to the map, the
// iterator skips the rest of the map and cannot report an error from that
// skip. If the skip fails, the position of the Decoder is not defined.
func (d *Decoder) ReadMap() (iter.Seq2[[]byte, error], uint, error) {
	size, _, err := d.decodeCtrlDataAndFollow(KindMap)
	if err != nil {
		return nil, 0, d.wrapError(err)
	}

	origin := d.offset

	iterator := func(yield func([]byte, error) bool) {
		// The iterator captures only d and origin, and resolves origin again
		// on each range. It reads no other Decoder state, so each range ends
		// at the same position. outerEnd is the end of the pointer that led
		// to the map. It is 0 when the map is inline. The size here shadows
		// the size from ReadMap, which keeps that size out of the closure.
		_, size, currentOffset, outerEnd, err := d.d.resolveCtrlData(origin)
		if err != nil {
			yield(nil, mmdberrors.WrapWithContext(err, origin))
			return
		}

		for i := range size {
			key, keyEndOffset, err := d.d.decodeKey(currentOffset)
			if err != nil {
				yield(nil, mmdberrors.WrapWithContext(err, currentOffset))
				return
			}

			// Position decoder to read value after yielding key
			d.reset(keyEndOffset)

			ok := yield(key, nil)
			if !ok {
				if outerEnd != 0 {
					d.reset(outerEnd)
					return
				}
				d.finishMapAfterStop(keyEndOffset, size-i-1)
				return
			}

			// Skip the value to get to next key-value pair
			valueEndOffset, err := d.d.nextValueOffset(keyEndOffset, 1)
			if err != nil {
				yield(nil, d.wrapError(err))
				return
			}
			currentOffset = valueEndOffset
		}

		// Set the final offset after map iteration
		if outerEnd != 0 {
			currentOffset = outerEnd
		}
		d.reset(currentOffset)
	}

	return iterator, size, nil
}

// ReadSlice returns an iterator over the values of the slice along with the
// slice size. The size can be used to pre-allocate a slice with the correct
// capacity for better performance. The iterator returns an error if the
// database is malformed or if the pointed value is not a slice.
//
// When the iteration ends or the caller stops it, the Decoder is directly
// after the slice. If a pointer led to the slice, the Decoder is directly
// after that pointer. Each range of the iterator starts at the first value
// and leaves the Decoder at this same position. The position of the Decoder
// when the range starts has no effect.
//
// When the iterator yields an error, the range ends and the position of the
// Decoder is not defined.
//
// When the caller stops the range early and no pointer led to the slice, the
// iterator skips the rest of the slice and cannot report an error from that
// skip. If the skip fails, the position of the Decoder is not defined.
func (d *Decoder) ReadSlice() (iter.Seq[error], uint, error) {
	size, _, err := d.decodeCtrlDataAndFollow(KindSlice)
	if err != nil {
		return nil, 0, d.wrapError(err)
	}

	origin := d.offset

	iterator := func(yield func(error) bool) {
		// The iterator captures only d and origin, and resolves origin again
		// on each range. It reads no other Decoder state, so each range ends
		// at the same position. outerEnd is the end of the pointer that led
		// to the slice. It is 0 when the slice is inline. The size here
		// shadows the size from ReadSlice, which keeps that size out of the
		// closure.
		_, size, currentOffset, outerEnd, err := d.d.resolveCtrlData(origin)
		if err != nil {
			yield(mmdberrors.WrapWithContext(err, origin))
			return
		}

		for i := range size {
			// Position decoder to read current element
			d.reset(currentOffset)

			ok := yield(nil)
			if !ok {
				if outerEnd != 0 {
					d.reset(outerEnd)
					return
				}
				d.finishSliceAfterStop(currentOffset, size-i)
				return
			}

			// Advance to next element
			nextOffset, err := d.d.nextValueOffset(currentOffset, 1)
			if err != nil {
				yield(d.wrapError(err))
				return
			}
			currentOffset = nextOffset
		}

		// Set final offset after slice iteration
		if outerEnd != 0 {
			currentOffset = outerEnd
		}
		d.reset(currentOffset)
	}

	return iterator, size, nil
}

// SkipValue skips over the current value without decoding it.
// This is useful in custom decoders when encountering unknown fields.
// The decoder will be positioned after the skipped value.
func (d *Decoder) SkipValue() error {
	// We can reuse the existing nextValueOffset logic by jumping to the next value
	nextOffset, err := d.dataDecoder().nextValueOffset(d.offset, 1)
	if err != nil {
		return d.wrapError(err)
	}
	d.reset(nextOffset)
	return nil
}

// PeekKind returns the kind of the current value without consuming it.
// This allows for look-ahead parsing similar to jsontext.Decoder.PeekKind().
func (d *Decoder) PeekKind() (Kind, error) {
	//nolint:dogsled // only the resolved kind matters here
	kindNum, _, _, _, err := d.dataDecoder().resolveCtrlData(
		d.offset,
	)
	if err != nil {
		return 0, d.wrapError(err)
	}
	return kindNum, nil
}

// Offset returns the current offset position in the database.
// If the current position points to a pointer, this method resolves one
// pointer and returns the offset of the actual data. This ensures
// that multiple pointers to the same data return the same offset, which
// is important for caching purposes.
// If resolution fails, it returns the original offset. Use Cursor.Offset to
// retrieve resolution errors.
func (d *Decoder) Offset() uint {
	dataDecoder := d.dataDecoder()
	// This intentionally does not use resolveCtrlData: Offset must return the
	// resolved value's control-byte offset, not the post-control-byte payload
	// offset used by read methods.
	kindNum, size, ctrlEndOffset, err := dataDecoder.decodeCtrlData(d.offset)
	if err != nil || kindNum != KindPointer {
		return d.offset
	}

	pointer, _, err := dataDecoder.decodePointer(size, ctrlEndOffset)
	if err != nil {
		// Return original offset to avoid breaking the public API.
		// The caller will encounter the same error when they try to read.
		return d.offset
	}
	kindNum, _, _, err = dataDecoder.decodeCtrlData(pointer)
	if err != nil || kindNum == KindPointer {
		return d.offset
	}
	return pointer
}

func (d *Decoder) dataDecoder() *DataDecoder {
	if d.d == nil {
		d.d = &d.ownedData
		d.cursorDecoder = d.d
	}
	return d.d
}

func (d *Decoder) finishMapAfterStop(keyEndOffset, remainingPairs uint) {
	valueEndOffset, err := d.valueEndOffsetAfterYield(keyEndOffset)
	if err != nil {
		return
	}

	remainingValues := remainingPairs * 2
	if remainingValues == 0 {
		d.reset(valueEndOffset)
		return
	}

	endOffset, err := d.d.nextValueOffset(valueEndOffset, remainingValues)
	if err == nil {
		d.reset(endOffset)
	}
}

func (d *Decoder) finishSliceAfterStop(currentOffset, remainingValues uint) {
	endOffset := currentOffset
	if d.hasNextOffset {
		endOffset = d.nextOffset
		remainingValues--
	}
	if remainingValues == 0 {
		d.reset(endOffset)
		return
	}

	endOffset, err := d.d.nextValueOffset(endOffset, remainingValues)
	if err == nil {
		d.reset(endOffset)
	}
}

func (d *Decoder) valueEndOffsetAfterYield(valueOffset uint) (uint, error) {
	if d.hasNextOffset {
		return d.nextOffset, nil
	}
	return d.d.nextValueOffset(valueOffset, 1)
}

func (d *Decoder) reset(offset uint) {
	d.offset = offset
	d.hasNextOffset = false
	d.nextOffset = 0
}

func (d *Decoder) setNextOffset(offset uint) {
	if !d.hasNextOffset {
		d.hasNextOffset = true
		d.nextOffset = offset
	}
}

// UnexpectedKindError reports that a decoder operation encountered a different
// MMDB kind than the operation accepts.
type UnexpectedKindError struct {
	// Actual is the kind encountered in the MMDB data.
	Actual Kind
	// Expected contains every kind accepted by the failed operation.
	Expected KindSet
}

func (e UnexpectedKindError) Error() string {
	return fmt.Sprintf("unexpected kind %s, expected %s", e.Actual, e.Expected)
}

// KindSet is an immutable set of MMDB kinds.
type KindSet uint64

// NewKindSet returns a set containing kinds.
func NewKindSet(kinds ...Kind) KindSet {
	var set KindSet
	for _, kind := range kinds {
		if kind >= 0 && kind < 64 {
			set |= 1 << uint(kind)
		}
	}
	return set
}

// Contains reports whether kind belongs to the set.
func (s KindSet) Contains(kind Kind) bool {
	return kind >= 0 && kind < 64 && s&(1<<uint(kind)) != 0
}

// String returns the accepted kinds separated by "or".
func (s KindSet) String() string {
	if s == 0 {
		return "none"
	}
	names := make([]string, 0, 4)
	for value := range 64 {
		kind := Kind(value)
		if s.Contains(kind) {
			names = append(names, kind.String())
		}
	}
	return strings.Join(names, " or ")
}

func unexpectedKindErr(expectedKind, actualKind Kind) error {
	return unexpectedKindsErr(NewKindSet(expectedKind), actualKind)
}

func unexpectedKindsErr(expectedKinds KindSet, actualKind Kind) error {
	return UnexpectedKindError{Actual: actualKind, Expected: expectedKinds}
}

func (d *Decoder) decodeCtrlDataAndFollow(expectedKind Kind) (uint, uint, error) {
	kindNum, size, dataOffset, nextOffset, err := d.dataDecoder().resolveCtrlData(d.offset)
	if err != nil {
		return 0, 0, err // Don't wrap here, let caller wrap
	}
	if nextOffset != 0 {
		d.setNextOffset(nextOffset)
	}
	if kindNum != expectedKind {
		return 0, 0, unexpectedKindErr(expectedKind, kindNum)
	}
	return size, dataOffset, nil
}

// resolveCtrlData resolves at most one pointer starting at offset and returns
// the control data for the non-pointer value. Unlike decodeCtrlData, which
// reads exactly one control record, this helper also reports the pointer's end
// offset so callers can preserve the decoder's sequential "next value" position
// after resolving indirection. Pointer-to-pointer data is invalid.
//
// nextOffset is 0 when offset already pointed at a non-pointer value (no
// indirection was followed). Callers must check this before calling
// setNextOffset; passing 0 would clobber the sequential position. A genuine
// pointer-end offset is always >= 2 because a pointer occupies a control byte
// plus at least one payload byte.
func (d *DataDecoder) resolveCtrlData(
	offset uint,
) (kind Kind, size, dataOffset, nextOffset uint, err error) {
	kind, size, dataOffset, err = d.decodeCtrlData(offset)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if kind != KindPointer {
		return kind, size, dataOffset, 0, nil
	}

	var pointerEndOffset uint
	dataOffset, pointerEndOffset, err = d.decodePointer(size, dataOffset)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	nextOffset = pointerEndOffset

	kind, size, dataOffset, err = d.decodeCtrlData(dataOffset)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if kind == KindPointer {
		return 0, 0, 0, 0, mmdberrors.NewInvalidDatabaseError("pointer-to-pointer chain detected")
	}

	return kind, size, dataOffset, nextOffset, nil
}

func (d *Decoder) readBytes(kind Kind) ([]byte, error) {
	size, offset, err := d.decodeCtrlDataAndFollow(kind)
	if err != nil {
		return nil, err // Return unwrapped - caller will wrap
	}

	if offset+size > uint(len(d.d.getBuffer())) {
		return nil, mmdberrors.NewInvalidDatabaseError(
			"the MaxMind DB file's data section contains bad data (offset+size %d exceeds buffer length %d)",
			offset+size,
			len(d.d.getBuffer()),
		)
	}
	d.setNextOffset(offset + size)
	return d.d.getBuffer()[offset : offset+size], nil
}
