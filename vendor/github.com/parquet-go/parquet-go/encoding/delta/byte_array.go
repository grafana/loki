package delta

import (
	"bytes"
	"math/bits"
	"sort"

	"github.com/parquet-go/bitpack/unsafecast"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/deltalength"
	"golang.org/x/sys/cpu"
)

type ByteArrayEncoding struct {
	encoding.NotSupported
}

func (e *ByteArrayEncoding) String() string {
	return "DELTA_BYTE_ARRAY"
}

func (e *ByteArrayEncoding) Encoding() format.Encoding {
	return format.DeltaByteArray
}

func (e *ByteArrayEncoding) EncodeByteArray(dst []byte, src []byte, offsets []uint32) ([]byte, error) {
	prefix := getInt32Buffer()
	defer putInt32Buffer(prefix)

	length := getInt32Buffer()
	defer putInt32Buffer(length)

	totalSize := 0
	if len(offsets) > 0 {
		lastValue := ([]byte)(nil)
		baseOffset := offsets[0]

		for _, endOffset := range offsets[1:] {
			v := src[baseOffset:endOffset:endOffset]
			n := int(endOffset - baseOffset)
			p := 0
			baseOffset = endOffset

			p = searchPrefixLength(lastValue, v)

			prefix.values = append(prefix.values, int32(p))
			length.values = append(length.values, int32(n-p))
			lastValue = v
			totalSize += n - p
		}
	}

	dst = dst[:0]
	dst = encodeInt32(dst, prefix.values)
	dst = encodeInt32(dst, length.values)
	dst = resize(dst, len(dst)+totalSize)

	if len(offsets) > 1 {
		b := dst[len(dst)-totalSize:]
		i := int(offsets[0])
		j := 0

		prefixValues := prefix.values
		lengthValues := length.values[:len(prefixValues)]

		// Amortize the assembly call over a batch of short suffixes.
		if len(prefixValues) >= 32 && cpu.X86.HasAVX2 && totalSize > 128 && lengthValues[0] <= 128 {
			copyByteArraySuffixes(b, src, prefixValues, lengthValues, i)
		} else {
			for k, p := range prefixValues {
				n := p + lengthValues[k]
				j += copy(b[j:], src[i+int(p):i+int(n)])
				i += int(n)
			}
		}
	}

	return dst, nil
}

func copyByteArraySuffixes(dst, src []byte, prefix, suffix []int32, start int) {
	i, j, k := encodeByteArraySuffixes(dst, src, prefix, suffix, start)
	prefix = prefix[k:]
	suffix = suffix[k:][:len(prefix)]
	for k, p := range prefix {
		n := p + suffix[k]
		j += copy(dst[j:], src[i+int(p):i+int(n)])
		i += int(n)
	}
}

func (e *ByteArrayEncoding) EncodeFixedLenByteArray(dst []byte, src []byte, size int) ([]byte, error) {
	// The parquet specs say that this encoding is only supported for BYTE_ARRAY
	// values, but the reference Java implementation appears to support
	// FIXED_LEN_BYTE_ARRAY as well:
	// https://github.com/apache/parquet-java/blob/5608695f5777de1eb0899d9075ec9411cfdf31d3/parquet-column/src/main/java/org/apache/parquet/column/Encoding.java#L211
	if size < 0 || size > encoding.MaxFixedLenByteArraySize {
		return dst[:0], encoding.Error(e, encoding.ErrInvalidArgument)
	}
	if (len(src) % size) != 0 {
		return dst[:0], encoding.ErrEncodeInvalidInputSize(e, "FIXED_LEN_BYTE_ARRAY", len(src))
	}

	prefix := getInt32Buffer()
	defer putInt32Buffer(prefix)

	length := getInt32Buffer()
	defer putInt32Buffer(length)

	totalSize := 0
	lastValue := ([]byte)(nil)

	for i := size; i <= len(src); i += size {
		v := src[i-size : i : i]
		p := searchPrefixLength(lastValue, v)
		n := size - p
		prefix.values = append(prefix.values, int32(p))
		length.values = append(length.values, int32(n))
		lastValue = v
		totalSize += n
	}

	dst = dst[:0]
	dst = encodeInt32(dst, prefix.values)
	dst = encodeInt32(dst, length.values)
	dst = resize(dst, len(dst)+totalSize)

	b := dst[len(dst)-totalSize:]
	i := 0
	j := 0

	for _, p := range prefix.values {
		j += copy(b[j:], src[i+int(p):i+size])
		i += size
	}

	return dst, nil
}

func (e *ByteArrayEncoding) DecodeByteArray(dst []byte, src []byte, offsets []uint32) ([]byte, []uint32, error) {
	dst, offsets = dst[:0], offsets[:0]

	if _, _, err := deltalength.ValueCount(src); err != nil {
		return dst, offsets, e.wrap(err)
	}

	prefix := getInt32Buffer()
	defer putInt32Buffer(prefix)

	suffix := getInt32Buffer()
	defer putInt32Buffer(suffix)

	var err error
	src, err = prefix.decode(src)
	if err != nil {
		return dst, offsets, e.wrapf("decoding prefix lengths: %w", err)
	}
	if _, _, err := deltalength.ValueCount(src); err != nil {
		return dst, offsets, e.wrap(err)
	}
	src, err = suffix.decode(src)
	if err != nil {
		return dst, offsets, e.wrapf("decoding suffix lengths: %w", err)
	}
	if len(prefix.values) != len(suffix.values) {
		return dst, offsets, e.wrap(errPrefixAndSuffixLengthMismatch(len(prefix.values), len(suffix.values)))
	}
	return decodeByteArray(dst, src, prefix.values, suffix.values, offsets)
}

func (e *ByteArrayEncoding) DecodeFixedLenByteArray(dst []byte, src []byte, size int) ([]byte, error) {
	dst = dst[:0]

	if size < 0 || size > encoding.MaxFixedLenByteArraySize {
		return dst, e.wrap(encoding.ErrInvalidArgument)
	}

	prefix := getInt32Buffer()
	defer putInt32Buffer(prefix)

	suffix := getInt32Buffer()
	defer putInt32Buffer(suffix)

	var err error
	src, err = prefix.decode(src)
	if err != nil {
		return dst, e.wrapf("decoding prefix lengths: %w", err)
	}
	src, err = suffix.decode(src)
	if err != nil {
		return dst, e.wrapf("decoding suffix lengths: %w", err)
	}
	if len(prefix.values) != len(suffix.values) {
		return dst, e.wrap(errPrefixAndSuffixLengthMismatch(len(prefix.values), len(suffix.values)))
	}
	return decodeFixedLenByteArray(dst[:0], src, size, prefix.values, suffix.values)
}

func (e *ByteArrayEncoding) EstimateDecodeByteArraySize(src []byte) int {
	if _, _, err := deltalength.ValueCount(src); err != nil {
		return 0
	}
	prefix := getInt32Buffer()
	defer putInt32Buffer(prefix)
	rest, err := prefix.decode(src)
	if err != nil {
		return 0
	}
	if _, _, err := deltalength.ValueCount(rest); err != nil {
		return 0
	}
	suffix := getInt32Buffer()
	defer putInt32Buffer(suffix)
	// The bytes left after both length lists are the suffix payload. Decode
	// bounds suffix lengths against that, not against the whole page.
	payload, err := suffix.decode(rest)
	if err != nil {
		return 0
	}
	return reconstructedByteArraySize(prefix.values, suffix.values, len(payload))
}

func (e *ByteArrayEncoding) wrap(err error) error {
	if err != nil {
		err = encoding.Error(e, err)
	}
	return err
}

func (e *ByteArrayEncoding) wrapf(msg string, args ...any) error {
	return encoding.Errorf(e, msg, args...)
}

func linearSearchPrefixLength(base, data []byte) (n int) {
	for n < len(base) && n < len(data) && base[n] == data[n] {
		n++
	}
	return n
}

// wordSearchPrefixLength returns the length of the longest common prefix of
// base and data, comparing 8 bytes at a time and locating the first mismatch
// with a zero count of the xored words.
func wordSearchPrefixLength(base, data []byte) int {
	n := min(len(base), len(data))
	nw := n / 8
	bw := unsafecast.Slice[uint64](base)[:nw]
	dw := unsafecast.Slice[uint64](data)[:nw]

	for i := range bw {
		if x := bw[i] ^ dw[i]; x != 0 {
			if cpu.IsBigEndian {
				return i*8 + bits.LeadingZeros64(x)/8
			}
			return i*8 + bits.TrailingZeros64(x)/8
		}
	}

	i := nw * 8
	for ; i < n; i++ {
		if base[i] != data[i] {
			break
		}
	}
	return i
}

func binarySearchPrefixLength(base, data []byte) int {
	n := min(len(base), len(data))
	return sort.Search(n, func(i int) bool {
		return !bytes.Equal(base[:i+1], data[:i+1])
	})
}
