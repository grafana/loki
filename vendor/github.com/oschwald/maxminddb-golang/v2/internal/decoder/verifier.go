package decoder

import (
	"fmt"
	"reflect"
	"unicode/utf8"

	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

// VerifyMetadata validates the metadata section. The section starts with the
// metadata map. Values that the map points to can follow it, so the rest of
// the section must be a sequence of valid values. All values in the section
// are decoded under one budget, so pointers cannot multiply the work. Each
// pointer must point to the start of a field.
func VerifyMetadata(buffer []byte) error {
	d := NewWithoutStringCache(buffer)
	var metadata any
	rv := addressableValue{Value: reflect.ValueOf(&metadata).Elem()}
	bounded := newBudgetedDecoder(&d)
	offset, err := bounded.decodeValue(0, rv, 0)
	if err != nil {
		return wrapRootDecodeError(err, 0)
	}
	bufferLen := uint(len(buffer))
	for offset < bufferLen {
		var value any
		rv := addressableValue{Value: reflect.ValueOf(&value).Elem()}
		next, err := bounded.decodeValue(offset, rv, 0)
		if err != nil {
			return mmdberrors.NewInvalidDatabaseError(
				"invalid value after the metadata map (%v) at offset of %v",
				withoutUnsetOffset(err),
				offset,
			)
		}
		offset = next
	}
	_, err = d.verifyFields(bufferLen, "metadata")
	return err
}

// requiredMetadataKinds holds each metadata key that the MaxMind DB
// specification requires, with the type that it requires for the value.
var requiredMetadataKinds = [...]struct {
	key  string
	kind Kind
}{
	{"binary_format_major_version", KindUint16},
	{"binary_format_minor_version", KindUint16},
	{"build_epoch", KindUint64},
	{"database_type", KindString},
	{"ip_version", KindUint16},
	{"node_count", KindUint32},
	{"record_size", KindUint16},
}

// VerifyMetadataKeys checks that the metadata map has each key that the
// MaxMind DB specification requires, and that each value has the type that
// the specification requires. A value can be a pointer to that type.
// VerifyMetadata must pass first.
func VerifyMetadataKeys(buffer []byte) error {
	d := NewWithoutStringCache(buffer)
	kind, size, offset, _, err := d.decodeCtrlDataThroughPointer(0)
	if err != nil {
		return newDecodingErrorAt(err, 0)
	}
	if kind != KindMap {
		return mmdberrors.NewInvalidDatabaseError("metadata - Expected: Map Actual: %v", kind)
	}

	var found [len(requiredMetadataKinds)]bool
	for range size {
		key, valueOffset, err := d.decodeKey(offset)
		if err != nil {
			return newDecodingErrorAt(err, offset)
		}
		for i, required := range requiredMetadataKinds {
			if string(key) != required.key {
				continue
			}
			kind, _, _, _, err := d.decodeCtrlDataThroughPointer(valueOffset)
			if err != nil {
				return newDecodingErrorAt(err, valueOffset)
			}
			if kind != required.kind {
				return mmdberrors.NewInvalidDatabaseError(
					"metadata key %v - Expected: %v Actual: %v",
					required.key,
					required.kind,
					kind,
				)
			}
			found[i] = true
		}
		offset, err = d.nextValueOffset(valueOffset, 1)
		if err != nil {
			return newDecodingErrorAt(err, valueOffset)
		}
	}
	for i, required := range requiredMetadataKinds {
		if !found[i] {
			return mmdberrors.NewInvalidDatabaseError(
				"metadata does not have the required key %v",
				required.key,
			)
		}
	}
	return nil
}

// VerifyDataSection verifies the data section against the provided
// offsets from the tree. Each top-level value must be a search-tree target.
// A target can also be the start of a field nested in a top-level value.
// Each record has its own budget. The verifier walks each value once where
// the value is stored. For a pointer, dataVerifier.target walks a target that
// costs more than maxRepeatedCost at most twice, and it charges the recorded
// cost to each record that points to the target. It walks a smaller target
// again for each pointer.
//
// There is one exception. Before the verifier walks a container of
// containerPreflightValueCount values or more, validateContainerSize follows
// each pointer in the container without the recorded targets. This work has
// its own budget for each such container, and the container is at least
// containerPreflightValueCount bytes long.
func (d *ReflectionDecoder) VerifyDataSection(offsets map[uint]struct{}) error {
	_, err := d.verifyDataSection(offsets)
	return err
}

// verifyDataSection is VerifyDataSection. It also returns the number of
// pointer target walks, for tests.
func (d *ReflectionDecoder) verifyDataSection(offsets map[uint]struct{}) (uint, error) {
	pointerCount := len(offsets)
	verifier := dataVerifier{decoder: d, targets: map[uint32]verifiedTarget{}}

	var offset uint
	bufferLen := uint(len(d.buffer))
	for offset < bufferLen {
		newOffset, err := verifier.record(offset)
		if err != nil {
			return 0, d.decodeRecordError(offset, err)
		}
		if newOffset <= offset {
			return 0, mmdberrors.NewInvalidDatabaseError(
				"data section offset unexpectedly went from %v to %v",
				offset,
				newOffset,
			)
		}
		if _, ok := offsets[offset]; !ok {
			// Decode the value to show it in the error.
			var data any
			rv := addressableValue{Value: reflect.ValueOf(&data).Elem()}
			bounded := newBudgetedDecoder(d)
			if _, err := bounded.decodeValue(offset, rv, 0); err != nil {
				return 0, newDecodingErrorAt(withoutUnsetOffset(err), offset)
			}
			// The value comes from the database and can be megabytes long.
			return 0, mmdberrors.NewInvalidDatabaseError(
				"found data (%s) at %v that the search tree does not point to",
				mmdberrors.ShortenText(fmt.Sprint(data)),
				offset,
			)
		}
		offset = newOffset
	}

	if offset != bufferLen {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"unexpected data at the end of the data section (last offset: %v, end: %v)",
			offset,
			bufferLen,
		)
	}

	starts, err := d.verifyFields(bufferLen, "data section")
	if err != nil {
		return 0, err
	}
	// Report the lowest bad target, so that the error is the same on each run.
	var missing int
	bad := bufferLen
	for target := range offsets {
		if target >= bufferLen {
			// Reader.Verify cannot reach this, because resolveDataPointer
			// rejects a target at or past the end of the data section. It
			// guards direct calls.
			missing++
		} else if !starts.has(target) && target < bad {
			bad = target
		}
	}
	if bad != bufferLen {
		record, err := d.recordStart(bad)
		if err != nil {
			return 0, err
		}
		return 0, mmdberrors.NewInvalidDatabaseError(
			"search tree points into the middle of a field in the data record at %v (offset %v)",
			record,
			bad,
		)
	}
	if missing != 0 {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"found %v pointers (of %v) in the search tree that we did not see in the data section",
			missing,
			pointerCount,
		)
	}
	return verifier.walks, nil
}

// maxRepeatedCost is the largest cost, in budget bytes, of a pointer target
// that the verifier walks again for each pointer to it.
const maxRepeatedCost = 1024

// dataVerifier checks data records without decoding them into Go values. It
// accepts a record exactly when the reflection decoder decodes the record
// into an any. The depth and budget rules must match decodeValueImpl,
// unmarshalMap, unmarshalSlice, unmarshalPointer and decodeMap.
type dataVerifier struct {
	decoder *ReflectionDecoder
	// targets has the offset of each recorded pointer target as its key. A
	// pointer holds at most 32 bits.
	targets map[uint32]verifiedTarget
	// children and payload are the parts of the two budgets that remain for
	// the current record.
	children uint32
	payload  uint32
	// maxDepth is the greatest depth of a value that the verifier walked
	// since target last reset it.
	maxDepth int
	// walks is the number of times that target walked a pointer target.
	// Tests use it to check that pointers do not multiply the work.
	walks uint
}

// verifiedTarget is the cost of a pointer target that the verifier walked.
type verifiedTarget struct {
	// payload and children are the parts of the two budgets that the target
	// used.
	payload  uint32
	children uint32
	// height is the depth of the deepest value in the target, relative to
	// the target. The verifier rejects a depth above
	// maximumDataStructureDepth.
	height uint16
	// depth is the greatest depth at which the target is known to be valid.
	depth uint16
}

// record checks the top-level value at offset with a new budget and returns
// the offset after it.
func (v *dataVerifier) record(offset uint) (uint, error) {
	v.children = decodeExpansionBudgetBytes >> decodeBudgetUnitShift
	v.payload = decodePayloadBudgetBytes
	v.maxDepth = 0
	return v.value(offset, 0)
}

// value checks the value at offset and returns the offset after it.
func (v *dataVerifier) value(offset uint, depth int) (uint, error) {
	if depth > maximumDataStructureDepth {
		return 0, mmdberrors.NewInvalidDatabaseError(
			"exceeded maximum data structure depth; database is likely corrupt",
		)
	}
	v.maxDepth = max(v.maxDepth, depth)

	d := &v.decoder.DataDecoder
	kind, size, dataOffset, err := d.decodeCtrlData(offset)
	if err != nil {
		return 0, err
	}
	switch kind {
	case KindPointer:
		pointer, next, err := d.decodePointer(size, dataOffset)
		if err != nil {
			return 0, err
		}
		return next, v.target(pointer, depth+1)
	case KindMap, KindSlice:
		return v.container(kind, size, dataOffset, depth+1)
	default:
		var scalars structuralValidator
		next, err := scalars.validateScalar(kind, size, dataOffset, uint(len(d.buffer)))
		if err != nil {
			return 0, err
		}
		if kind == KindString || kind == KindBytes {
			err = v.reservePayload(size)
		}
		return next, err
	}
}

// target checks the pointer target at offset. If the target is known to be
// valid at this depth, target charges the recorded cost. A budget fails on
// the total that a value uses, so the charge fails exactly when a second
// walk of the target would fail.
func (v *dataVerifier) target(offset uint, depth int) error {
	buffer := v.decoder.buffer
	if offset < uint(len(buffer)) && Kind(buffer[offset]>>5) == KindPointer {
		return mmdberrors.NewInvalidDatabaseError(
			"invalid pointer to pointer at offset %d",
			offset,
		)
	}
	target, ok := v.targets[uint32(offset)]
	if ok && depth <= int(target.depth) {
		if target.children > v.children || target.payload > v.payload {
			return errDecodedRecordTooLarge
		}
		v.children -= target.children
		v.payload -= target.payload
		v.maxDepth = max(v.maxDepth, depth+int(target.height))
		return nil
	}
	children, payload, maxDepth := v.children, v.payload, v.maxDepth
	v.maxDepth = depth
	v.walks++
	if _, err := v.value(offset, depth); err != nil {
		return err
	}
	height := v.maxDepth - depth
	v.maxDepth = max(v.maxDepth, maxDepth)
	target = verifiedTarget{
		payload:  payload - v.payload,
		children: children - v.children,
		height:   uint16(height),
		// The target is also valid at each depth that keeps its deepest
		// value in the limit. Stop one level before the limit, because the
		// preflight of a large container can check the target of a key
		// pointer one level below the deepest value. The verifier walks
		// the target again at a greater depth.
		depth: uint16(max(depth, maximumDataStructureDepth-height-1)),
	}
	if target.children<<decodeBudgetUnitShift+target.payload <= maxRepeatedCost {
		// Do not record a small target. A database has many of them, and
		// to walk one again is cheap.
		return nil
	}
	v.targets[uint32(offset)] = target
	return nil
}

// container checks the entries of a map or an array. offset is the offset of
// the first entry.
func (v *dataVerifier) container(kind Kind, size, offset uint, depth int) (uint, error) {
	cost := containerCost(kind, size)
	if cost > v.children {
		return 0, errDecodedRecordTooLarge
	}
	v.children -= cost
	if err := v.decoder.validateContainerSize(kind, size, offset, depth); err != nil {
		return 0, err
	}
	for range size {
		if kind == KindMap {
			key, _, next, err := v.decoder.decodeKeyAt(offset)
			if err != nil {
				return 0, err
			}
			if err := v.reservePayload(uint(len(key))); err != nil {
				return 0, err
			}
			offset = next
		}
		next, err := v.value(offset, depth)
		if err != nil {
			return 0, err
		}
		offset = next
	}
	return offset, nil
}

func (v *dataVerifier) reservePayload(size uint) error {
	if size > uint(v.payload) {
		return errDecodedRecordTooLarge
	}
	v.payload -= uint32(size)
	return nil
}

// decodeRecordError returns the error for a record that the verifier
// rejected. It decodes the record, because the decoder reports the path of
// the bad value.
func (d *ReflectionDecoder) decodeRecordError(offset uint, verifyErr error) error {
	var data any
	rv := addressableValue{Value: reflect.ValueOf(&data).Elem()}
	bounded := newBudgetedDecoder(d)
	if _, err := bounded.decodeValue(offset, rv, 0); err != nil {
		return newDecodingErrorAt(withoutUnsetOffset(err), offset)
	}
	return newDecodingErrorAt(verifyErr, offset)
}

// recordStart returns the start of the top-level value that contains offset.
// The data section must already be verified. It runs only to report an error.
func (d *DataDecoder) recordStart(offset uint) (uint, error) {
	var start uint
	for {
		next, err := d.nextValueOffset(start, 1)
		if err != nil {
			return 0, newDecodingErrorAt(err, start)
		}
		if next > offset {
			return start, nil
		}
		start = next
	}
}

// fieldStarts is a bitset with one bit for each byte offset.
type fieldStarts []uint64

func (f fieldStarts) set(offset uint) {
	f[offset/64] |= 1 << (offset % 64)
}

func (f fieldStarts) has(offset uint) bool {
	return f[offset/64]&(1<<(offset%64)) != 0
}

// verifyFields returns the start offset of each field in [0, end), validates
// UTF-8 strings, and checks that pointers target field starts. Structural
// validation must run first. section names the section in errors. The first
// pass marks the field starts and checks each backward pointer. The MaxMind
// writers point only to data that they already wrote, so the second pass,
// which checks forward pointers, runs only if the first pass finds one.
func (d *DataDecoder) verifyFields(end uint, section string) (fieldStarts, error) {
	starts := make(fieldStarts, end/64+1)
	var forward bool
	err := d.forEachField(end, func(offset uint, isPointer bool, target uint) error {
		starts.set(offset)
		if !isPointer {
			return nil
		}
		if target > offset {
			forward = true
			return nil
		}
		if !starts.has(target) {
			return newPointerTargetError(section, offset, target)
		}
		return nil
	})
	if err != nil || !forward {
		return starts, err
	}
	err = d.forEachField(end, func(offset uint, isPointer bool, target uint) error {
		if isPointer && target > offset && (target >= end || !starts.has(target)) {
			return newPointerTargetError(section, offset, target)
		}
		return nil
	})
	return starts, err
}

func newPointerTargetError(section string, offset, target uint) error {
	return mmdberrors.NewInvalidDatabaseError(
		"%s pointer at offset %v does not point to the start of a field (offset %v)",
		section,
		offset,
		target,
	)
}

// forEachField calls visit for each field in [0, end), in order. A map or
// array header comes directly before its first child, so the walk also visits
// nested fields. For a pointer, isPointer is true and target is the offset
// that the pointer points to. It validates encoded strings so duplicate keys
// cannot hide invalid values in a decoded map. Structural validation must run
// first. The rules for the next offset must match decodeCtrlData and nextValueOffset.
func (d *DataDecoder) forEachField(
	end uint,
	visit func(offset uint, isPointer bool, target uint) error,
) error {
	for offset := uint(0); offset < end; {
		kind, size, next, err := d.decodeCtrlData(offset)
		if err != nil {
			return newDecodingErrorAt(err, offset)
		}
		var target uint
		switch kind {
		case KindPointer:
			target, next, err = d.decodePointer(size, next)
			if err != nil {
				return newDecodingErrorAt(err, offset)
			}
		case KindMap, KindSlice, KindBool:
			// Children follow the header, and a bool has no payload.
		case KindString:
			if !utf8.Valid(d.buffer[next : next+size]) {
				return mmdberrors.NewInvalidDatabaseError(
					"invalid UTF-8 string at offset %v",
					offset,
				)
			}
			next += size
		default:
			next += size
		}
		if err := visit(offset, kind == KindPointer, target); err != nil {
			return err
		}
		offset = next
	}
	return nil
}

// withoutUnsetOffset formats a decoding error for a message that states the
// offset of the top-level value. An error from a nested value has a path and
// an unset offset, which prints as "at offset 0".
func withoutUnsetOffset(err error) error {
	//nolint:errorlint // Only an error that reflection decoding built has an unset offset.
	if contextErr, ok := err.(mmdberrors.ContextualError); ok && contextErr.Offset == 0 {
		return contextErr.WithoutOffset()
	}
	return err
}

func newDecodingErrorAt(err error, offset uint) error {
	return mmdberrors.NewInvalidDatabaseError(
		"received decoding error (%v) at offset of %v",
		err,
		offset,
	)
}
