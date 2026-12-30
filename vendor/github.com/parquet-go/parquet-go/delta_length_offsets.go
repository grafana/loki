package parquet

import (
	"fmt"
	"unsafe"

	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/encoding/plain"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/deltalength"
)

// byteArrayOffsets allocates an offset buffer for a byte array page or
// dictionary. The size is the smaller of numValues and the number of values
// data can decode under enc. A header can name a huge NumValues on a tiny
// payload, and a delta stream can name more values than the header. Bounding
// both ways keeps this pre-allocation small until Decode runs, and exact for
// a valid page. Decode grows the buffer when the header is shorter than the
// stream.
func byteArrayOffsets(enc format.Encoding, numValues int, data []byte, pooled bool) (*buffer[uint32], []uint32, error) {
	var n int
	var ok bool
	var err error
	switch enc {
	case format.Plain:
		n = min(numValues, len(data)/plain.ByteArrayLengthSize)
		ok = true
	case format.DeltaLengthByteArray:
		n, ok, err = deltalength.ValueCount(data)
	case format.DeltaByteArray:
		n, ok, err = deltalength.ByteArrayValueCount(data)
	default:
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", err, ErrCorrupted)
	}
	if !ok {
		return nil, nil, nil
	}
	// Data pages pass the non-null count (V2 has already subtracted NumNulls).
	// Dictionary pages pass NumValues. A valid stream is no longer than that.
	n = min(numValues, n)
	count, err := byteArrayOffsetCount(n)
	if err != nil {
		return nil, nil, err
	}
	return allocByteArrayOffsets(count, pooled)
}

func byteArrayOffsetCount(numValues int) (int, error) {
	count, ok := deltalength.OffsetLen(numValues)
	if !ok {
		return 0, fmt.Errorf("byte array offset count for %d values overflows: %w", numValues, ErrCorrupted)
	}
	return count, nil
}

func allocByteArrayOffsets(count int, pooled bool) (*buffer[uint32], []uint32, error) {
	if pooled {
		buf, err := offsets.get(count)
		if err != nil {
			return nil, nil, fmt.Errorf("allocating byte array offsets: %w: %w", err, ErrCorrupted)
		}
		return buf, buf.data.Slice(), nil
	}
	return nil, make([]uint32, count), nil
}

func pageOffsetsOf(values encoding.Values) []uint32 {
	_, offsets := values.ByteArray()
	return offsets
}

func sameUint32Backing(a, b []uint32) bool {
	if cap(a) == 0 || cap(b) == 0 {
		return false
	}
	return unsafe.SliceData(a) == unsafe.SliceData(b)
}
