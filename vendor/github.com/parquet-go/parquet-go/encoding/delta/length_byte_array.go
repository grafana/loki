package delta

import (
	"math"

	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/format"
)

type LengthByteArrayEncoding struct {
	encoding.NotSupported
}

func (e *LengthByteArrayEncoding) String() string {
	return "DELTA_LENGTH_BYTE_ARRAY"
}

func (e *LengthByteArrayEncoding) Encoding() format.Encoding {
	return format.DeltaLengthByteArray
}

func (e *LengthByteArrayEncoding) EncodeByteArray(dst []byte, src []byte, offsets []uint32) ([]byte, error) {
	if len(offsets) == 0 {
		return dst[:0], nil
	}

	length := getInt32Buffer()
	defer putInt32Buffer(length)

	length.resize(len(offsets) - 1)
	encodeByteArrayLengths(length.values, offsets)

	dst = dst[:0]
	dst = encodeInt32(dst, length.values)
	dst = append(dst, src[offsets[0]:offsets[len(offsets)-1]]...)
	return dst, nil
}

func (e *LengthByteArrayEncoding) DecodeByteArray(dst []byte, src []byte, offsets []uint32) ([]byte, []uint32, error) {
	dst, offsets = dst[:0], offsets[:0]

	length := getInt32Buffer()
	defer putInt32Buffer(length)

	src, err := length.decode(src)
	if err != nil {
		return dst, offsets, e.wrap(err)
	}

	if size := len(length.values) + 1; cap(offsets) < size {
		offsets = make([]uint32, size, 2*size)
	} else {
		offsets = offsets[:size]
	}

	lastOffset, invalidLength, large := decodeByteArrayLengths(offsets, length.values)
	if invalidLength != 0 {
		return dst, offsets[:0], e.wrap(errInvalidNegativeValueLength(int(invalidLength)))
	}
	// Lengths are less than 2^31, so the uint32 prefix sum cannot wrap around
	// without one of the sums reaching 2^31 first. Only then is it necessary to
	// compute the exact total.
	total := uint64(lastOffset)
	if large {
		total = 0
		for _, n := range length.values {
			total += uint64(n)
		}
	}
	if total > uint64(len(src)) || total > math.MaxUint32 {
		return dst, offsets[:0], e.wrap(errValueLengthOutOfBounds(total, len(src)))
	}

	return append(dst, src[:lastOffset]...), offsets, nil
}

func (e *LengthByteArrayEncoding) EstimateDecodeByteArraySize(src []byte) int {
	length := getInt32Buffer()
	defer putInt32Buffer(length)
	payload, err := length.decode(src)
	if err != nil {
		return 0
	}
	// Values are the payload after the length list. A sum that fits in the
	// whole page can still be larger than those bytes.
	return sumNonNegative(length.values, len(payload))
}

func (e *LengthByteArrayEncoding) CanDecodeInPlace() bool {
	return true
}

func (e *LengthByteArrayEncoding) wrap(err error) error {
	if err != nil {
		err = encoding.Error(e, err)
	}
	return err
}
