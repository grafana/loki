// Package rle implements the hybrid RLE/Bit-Packed encoding employed in
// repetition and definition levels, dictionary indexed data pages, and
// boolean values in the PLAIN encoding.
//
// https://github.com/apache/parquet-format/blob/master/Encodings.md#run-length-encoding--bit-packing-hybrid-rle--3
package rle

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"unsafe"

	"golang.org/x/sys/cpu"

	"github.com/parquet-go/bitpack"
	"github.com/parquet-go/bitpack/unsafecast"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/bytealg"
)

const (
	// This limit prevents unbounded memory allocations when decoding runs.
	// It is set to the largest run length the Parquet specification permits in an RLE header.
	maxSupportedValueCount = math.MaxInt32
)

type Encoding struct {
	encoding.NotSupported
	BitWidth int
}

func (e *Encoding) String() string {
	return "RLE"
}

func (e *Encoding) Encoding() format.Encoding {
	return format.RLE
}

func (e *Encoding) EncodeLevels(dst []byte, src []uint8) ([]byte, error) {
	dst, err := encodeBytes(dst[:0], src, uint(e.BitWidth))
	return dst, e.wrap(err)
}

func (e *Encoding) EncodeBoolean(dst []byte, src []byte) ([]byte, error) {
	// In the case of encoding a boolean values, the 4 bytes length of the
	// output is expected by the parquet format. We add the bytes as placeholder
	// before appending the encoded data.
	dst = append(dst[:0], 0, 0, 0, 0)
	dst, err := encodeBits(dst, src)
	binary.LittleEndian.PutUint32(dst, uint32(len(dst))-4)
	return dst, e.wrap(err)
}

func (e *Encoding) EncodeInt32(dst []byte, src []int32) ([]byte, error) {
	dst, err := encodeInt32(dst[:0], src, uint(e.BitWidth))
	return dst, e.wrap(err)
}

func (e *Encoding) DecodeLevels(dst []uint8, src []byte) ([]uint8, error) {
	dst, err := decodeBytes(dst[:0], src, uint(e.BitWidth))
	return dst, e.wrap(err)
}

func (e *Encoding) DecodeBoolean(dst []byte, src []byte) ([]byte, error) {
	n := 0
	if len(src) >= 4 {
		n = int(binary.LittleEndian.Uint32(src))
	}
	// A length that does not fit in the bytes after the prefix is truncated
	// input. On a 32-bit platform a uint32 of 1<<31 or more overflows int and
	// is negative; comparing that negative value with len(src) passes, and
	// slicing with it panics.
	length, ok := booleanRunLength(len(src), n)
	if !ok {
		if len(src) < 4 {
			return dst[:0], fmt.Errorf("input shorter than 4 bytes: %w", io.ErrUnexpectedEOF)
		}
		return dst[:0], fmt.Errorf("input shorter than length prefix: %d < %d: %w", len(src)-4, n, io.ErrUnexpectedEOF)
	}
	if length == 0 {
		return dst[:0], nil
	}
	dst, err := decodeBits(dst[:0], src[4:4+length])
	return dst, e.wrap(err)
}

// booleanRunLength is the payload length of an RLE boolean page of dataLen
// bytes. The page starts with a 4-byte little-endian length, and n is that
// length converted to int. A negative n does not fit: that is what a uint32
// length of 1<<31 or more becomes on a 32-bit platform. The fit check
// compares the length as uint64 so the result is the same on 32-bit and
// 64-bit platforms.
func booleanRunLength(dataLen, n int) (int, bool) {
	if dataLen < 4 || n < 0 || uint64(n) > uint64(dataLen-4) {
		return 0, false
	}
	return n, true
}

const (
	runHeaderOK = iota
	runHeaderShort
	runHeaderOverflow
	runHeaderTooBig
)

// readHeaderFast parses a one- or two-byte hybrid RLE header. ok is false
// when the header is longer, so the caller falls back to readRunHeader.
// A two-byte header holds at most 8191 values, under MaxInt32, so the
// value-count limit is left to that fallback.
func readHeaderFast(src []byte, i int) (count uint64, bitpacked bool, next int, ok bool) {
	b0 := src[i]
	if b0 < 0x80 {
		return uint64(b0) >> 1, b0&1 != 0, i + 1, true
	}
	if i+1 < len(src) && src[i+1] < 0x80 {
		u := uint64(b0&0x7f) | uint64(src[i+1])<<7
		return u >> 1, u&1 != 0, i + 2, true
	}
	return 0, false, i, false
}

// readRunHeader consumes one hybrid RLE header at src[i]. count is the
// header's run length: repeated values for an RLE run, or groups of eight
// values for a bit-packed run. next is the index of the first payload byte.
// status is runHeaderOK or one of the runHeader* failures; the error text
// is built by runHeaderError so this function stays small enough to inline
// into the decode loops.
//
// The count is kept as a uint64. Converting the uvarint to uint first
// truncates it on a 32-bit platform, and a truncated count can pass the
// MaxInt32 limit and then overflow when multiplied by the bit width.
func readRunHeader(src []byte, i int) (count uint64, bitpacked bool, next, status int) {
	u, n := binary.Uvarint(src[i:])
	if n == 0 {
		return 0, false, i, runHeaderShort
	}
	if n < 0 {
		return 0, false, i, runHeaderOverflow
	}
	next = i + n
	count, bitpacked = u>>1, (u&1) != 0
	if count > uint64(maxSupportedValueCount) {
		return count, bitpacked, next, runHeaderTooBig
	}
	return count, bitpacked, next, runHeaderOK
}

func runHeaderError(src []byte, i, status int) error {
	switch status {
	case runHeaderShort:
		return fmt.Errorf("decoding run-length block header: %w", io.ErrUnexpectedEOF)
	case runHeaderOverflow:
		_, n := binary.Uvarint(src[i:])
		return fmt.Errorf("overflow after decoding %d/%d bytes of run-length block header", -n+i, len(src))
	default:
		return errTooManyValues()
	}
}

func errBitPackedShort(values uint64) error {
	return fmt.Errorf("decoding bit-packed block of %d values: %w", values, io.ErrUnexpectedEOF)
}

func errRunShort(count uint64) error {
	return fmt.Errorf("decoding run-length block of %d values: %w", count, io.ErrUnexpectedEOF)
}

func errRunShortNoByte(count uint64) error {
	return fmt.Errorf("decoding run-length block of %d values: no value byte: %w", count, io.ErrUnexpectedEOF)
}

func errTooManyValues() error {
	return fmt.Errorf("decoded run-length block cannot have more than %d values", maxSupportedValueCount)
}

// bitPackedRunLen is the number of payload bytes in a bit-packed run of
// count groups of eight values at bitWidth, when that many bytes remain in
// src at i.
//
// The product is computed with bits.Mul64. Multiplying in uint wraps on a
// 32-bit platform, and int of the wrapped product is a short length. Slicing
// with it panics, or, when cap(src) extends past len(src), reads bytes past
// the end of the input. A product that does not fit in the bytes remaining
// after i — including one that does not fit in an int — is rejected.
func bitPackedRunLen(src []byte, i int, count, bitWidth uint64) (int, bool) {
	if i < 0 || i > len(src) {
		return 0, false
	}
	hi, n := bits.Mul64(count, bitWidth)
	if hi != 0 || n > uint64(len(src)-i) {
		return 0, false
	}
	return int(n), true
}

// mulFit is offset plus count*stride when the sum fits in an int. A wrapped
// product on a 32-bit platform would otherwise become the size passed to the
// output buffer.
func mulFit(offset int, count, stride uint64) (int, bool) {
	hi, n := bits.Mul64(count, stride)
	if hi != 0 || n > uint64(math.MaxInt-offset) {
		return 0, false
	}
	return offset + int(n), true
}

func (e *Encoding) DecodeInt32(dst []int32, src []byte) ([]int32, error) {
	buf := unsafecast.Slice[byte](dst)
	buf, err := decodeInt32(buf[:0], src, uint(e.BitWidth))
	return unsafecast.Slice[int32](buf), e.wrap(err)
}

func (e *Encoding) wrap(err error) error {
	if err != nil {
		err = encoding.Error(e, err)
	}
	return err
}

func encodeBits(dst, src []byte) ([]byte, error) {
	if len(src) == 0 || isZero(src) || isOnes(src) {
		dst = appendUvarint(dst, uint64(8*len(src))<<1)
		if len(src) > 0 {
			// A repeated boolean is 0 or 1. The bitmap byte 0xFF is eight true bits.
			dst = append(dst, src[0]&1)
		}
		return dst, nil
	}

	for i := 0; i < len(src); {
		j := i + 1

		// Look for contiguous sections of 8 bits, all zeros or ones; these
		// are run-length encoded as it only takes 2 or 3 bytes to store these
		// sequences.
		if src[i] == 0 || src[i] == 0xFF {
			for j < len(src) && src[i] == src[j] {
				j++
			}

			if n := j - i; n > 1 {
				dst = appendRunLengthBits(dst, 8*n, src[i]&1)
				i = j
				continue
			}
		}

		// Sequences of bits that are neither all zeroes or ones are bit-packed,
		// which is a simple copy of the input to the output preceded with the
		// bit-pack header.
		for j < len(src) && (src[j-1] != src[j] || (src[j] != 0 && src[j] == 0xFF)) {
			j++
		}

		if (j-i) > 1 && j < len(src) {
			j--
		}

		dst = appendBitPackedBits(dst, src[i:j])
		i = j
	}
	return dst, nil
}

func encodeBytes(dst, src []byte, bitWidth uint) ([]byte, error) {
	if bitWidth > 8 {
		return dst, errEncodeInvalidBitWidth("INT8", bitWidth)
	}
	if bitWidth == 0 {
		if !isZero(src) {
			return dst, errEncodeInvalidBitWidth("INT8", bitWidth)
		}
		return appendUvarint(dst, uint64(len(src))<<1), nil
	}

	if len(src) >= 8 {
		words := unsafecast.Slice[uint64](src)
		if cpu.IsBigEndian {
			srcLen := (len(src) / 8)
			idx := 0
			for k := range srcLen {
				words[k] = binary.LittleEndian.Uint64((src)[idx:(8 + idx)])
				idx += 8
			}
		} else {
			words = unsafe.Slice((*uint64)(unsafe.Pointer(&src[0])), len(src)/8)
		}

		for i := 0; i < len(words); {
			j := i
			pattern := broadcast8x1(words[i])

			for j < len(words) && words[j] == pattern {
				j++
			}

			if i < j {
				dst = appendRunLengthBytes(dst, 8*(j-i), byte(pattern))
			} else {
				j++

				for j < len(words) && words[j] != broadcast8x1(words[j-1]) {
					j++
				}

				dst = appendBitPackedBytes(dst, words[i:j], bitWidth)
			}

			i = j
		}
	}

	for i := (len(src) / 8) * 8; i < len(src); {
		j := i + 1

		for j < len(src) && src[i] == src[j] {
			j++
		}

		dst = appendRunLengthBytes(dst, j-i, src[i])
		i = j
	}

	return dst, nil
}

func encodeInt32(dst []byte, src []int32, bitWidth uint) ([]byte, error) {
	if bitWidth > 32 {
		return dst, errEncodeInvalidBitWidth("INT32", bitWidth)
	}
	if bitWidth == 0 {
		if !isZero(unsafecast.Slice[byte](src)) {
			return dst, errEncodeInvalidBitWidth("INT32", bitWidth)
		}
		return appendUvarint(dst, uint64(len(src))<<1), nil
	}

	if len(src) >= 8 {
		words := unsafecast.Slice[[8]int32](src)

		for i := 0; i < len(words); {
			j := i
			pattern := broadcast8x4(words[i][0])

			for j < len(words) && words[j] == pattern {
				j++
			}

			if i < j {
				dst = appendRunLengthInt32(dst, 8*(j-i), pattern[0], bitWidth)
			} else {
				j += 1
				j += encodeInt32IndexEqual8Contiguous(words[j:])
				dst = appendBitPackedInt32(dst, words[i:j], bitWidth)
			}

			i = j
		}
	}

	for i := (len(src) / 8) * 8; i < len(src); {
		j := i + 1

		for j < len(src) && src[i] == src[j] {
			j++
		}

		dst = appendRunLengthInt32(dst, j-i, src[i], bitWidth)
		i = j
	}

	return dst, nil
}

func decodeBits(dst, src []byte) ([]byte, error) {
	var nbits int
	for i := 0; i < len(src); {
		count, bitpacked, next, ok := readHeaderFast(src, i)
		if !ok {
			var status int
			count, bitpacked, next, status = readRunHeader(src, i)
			if status != runHeaderOK {
				return dst, runHeaderError(src, i, status)
			}
		}
		i = next
		if count == 0 {
			continue
		}
		if bitpacked {
			// Each group is eight bits, so the payload is count bytes.
			// Comparing that length with the remainder avoids i+count
			// overflowing int on a 32-bit platform.
			nbytes, ok := bitPackedRunLen(src, i, count, 1)
			if !ok {
				return dst, errBitPackedShort(count * 8)
			}
			j := i + nbytes

			dst = appendBooleanPacked(dst, nbits, src[i:j])
			nbits += nbytes * 8
			i = j
		} else {
			if i >= len(src) {
				return dst, errRunShortNoByte(count)
			}
			word := src[i]
			i++

			// appendBooleanRun sizes the bitmap from nbits+count+7. That sum
			// has to fit in an int. On a 32-bit platform a count near MaxInt
			// wraps, and the negative length panics in the slice.
			if count > uint64(math.MaxInt-7-nbits) {
				return dst, errTooManyValues()
			}
			// Any non-zero byte is true, so a spec value of 1 and the 0xFF
			// this encoder used to write both fill the run.
			dst = appendBooleanRun(dst, nbits, int(count), word != 0)
			nbits += int(count)
		}
	}
	if nbits == 0 {
		return dst[:0], nil
	}
	return dst[:(nbits+7)/8], nil
}

func appendBooleanRun(dst []byte, nbits, count int, ones bool) []byte {
	if count <= 0 {
		return dst
	}
	end := nbits + count
	nbytes := (end + 7) / 8
	old := len(dst)
	dst = resize(dst, nbytes)
	// A run of ones that ends on a byte boundary overwrites every new byte.
	// The tail byte of a run that ends mid-byte is only partly written, and a
	// run of zeros writes nothing, so those bytes still have to be cleared.
	if nbytes > old && !(ones && end%8 == 0) {
		if ones {
			dst[nbytes-1] = 0
		} else {
			clear(dst[old:])
		}
	}
	if ones {
		setBooleanBits(dst, nbits, count)
	}
	return dst
}

func setBooleanBits(dst []byte, off, count int) {
	end := off + count
	i := off
	for i < end && i%8 != 0 {
		dst[i/8] |= 1 << uint(i%8)
		i++
	}
	if full := (end - i) / 8; full > 0 {
		bytealg.Broadcast(dst[i/8:i/8+full], 0xFF)
		i += full * 8
	}
	for i < end {
		dst[i/8] |= 1 << uint(i%8)
		i++
	}
}

func appendBooleanPacked(dst []byte, nbits int, src []byte) []byte {
	if len(src) == 0 {
		return dst
	}
	end := nbits + len(src)*8
	nbytes := (end + 7) / 8
	old := len(dst)
	dst = resize(dst, nbytes)
	if nbits%8 == 0 {
		copy(dst[nbits/8:], src)
		return dst
	}
	if nbytes > old {
		clear(dst[old:])
	}
	shift := uint(nbits % 8)
	di := nbits / 8
	for _, b := range src {
		dst[di] |= b << shift
		dst[di+1] |= b >> (8 - shift)
		di++
	}
	return dst
}

func decodeBytes(dst, src []byte, bitWidth uint) ([]byte, error) {
	if bitWidth > 8 {
		return dst, errDecodeInvalidBitWidth("INT8", bitWidth)
	}

	for i := 0; i < len(src); {
		count, bitpacked, next, ok := readHeaderFast(src, i)
		if !ok {
			var status int
			count, bitpacked, next, status = readRunHeader(src, i)
			if status != runHeaderOK {
				return dst, runHeaderError(src, i, status)
			}
		}
		i = next
		if count == 0 {
			continue
		}
		if bitpacked {
			// count is groups of eight. Each group occupies bitWidth bytes.
			length, ok := bitPackedRunLen(src, i, count, uint64(bitWidth))
			if !ok {
				return dst, errBitPackedShort(count * 8)
			}
			offset := len(dst)
			size, ok := mulFit(offset, count, 8)
			if !ok {
				return dst, errTooManyValues()
			}
			j := i + length
			dst = resize(dst, size)
			// The pure Go, BMI2, and simd kernels read this slice and do not
			// re-check it. Rejecting a short run here is what keeps them
			// inside the input.
			decodeBytesBitpack(dst[offset:], src[i:j], uint(size-offset), bitWidth)
			i = j
		} else {
			if bitWidth != 0 && i >= len(src) {
				return dst, errRunShort(count)
			}

			word := byte(0)
			if bitWidth != 0 {
				word = src[i]
				i++
			}

			offset := len(dst)
			size, ok := mulFit(offset, count, 1)
			if !ok {
				return dst, errTooManyValues()
			}
			dst = resize(dst, size)
			bytealg.Broadcast(dst[offset:], word)
		}
	}

	return dst, nil
}

func decodeInt32(dst, src []byte, bitWidth uint) ([]byte, error) {
	if bitWidth > 32 {
		return dst, errDecodeInvalidBitWidth("INT32", bitWidth)
	}

	buf := make([]byte, 2*bitpack.PaddingInt32)

	for i := 0; i < len(src); {
		count, bitpacked, next, ok := readHeaderFast(src, i)
		if !ok {
			var status int
			count, bitpacked, next, status = readRunHeader(src, i)
			if status != runHeaderOK {
				return dst, runHeaderError(src, i, status)
			}
		}
		i = next
		if count == 0 {
			continue
		}
		if bitpacked {
			// length is the payload size. It has to fit in len(src), not
			// merely in cap(src): the slice below is happy to extend into
			// spare capacity, and Unpack then returns whatever bytes it finds
			// there. Padding past the payload is applied only after this
			// check, and only to satisfy Unpack.
			length, ok := bitPackedRunLen(src, i, count, uint64(bitWidth))
			if !ok {
				return dst, errBitPackedShort(count * 8)
			}
			offset := len(dst)
			size, ok := mulFit(offset, count, 32)
			if !ok {
				return dst, errTooManyValues()
			}
			dst = resize(dst, size)

			// The bitpack.UnpackInt32 function requires the input to be padded
			// or the function panics. If there is enough room in the input
			// buffer we can use it, otherwise we have to copy it to a larger
			// location (which should rarely happen).
			in := src[i : i+length]
			if (cap(in) - len(in)) >= bitpack.PaddingInt32 {
				in = in[:cap(in)]
			} else {
				buf = resize(buf, len(in)+bitpack.PaddingInt32)
				copy(buf, in)
				in = buf
			}

			out := unsafecast.Slice[int32](dst[offset:])
			bitpack.Unpack(out, in, bitWidth)
			i += length
		} else {
			width := bitpack.ByteCount(bitWidth)
			if width > len(src)-i {
				return dst, errRunShort(count)
			}
			j := i + width

			value := [4]byte{}
			copy(value[:], src[i:j])

			//swap the bytes in the "value" array to take care of big endian arch
			if cpu.IsBigEndian {
				for m, n := 0, 3; m < n; m, n = m+1, n-1 {
					value[m], value[n] = value[n], value[m]
				}
			}
			if _, ok := mulFit(len(dst), count, uint64(len(value))); !ok {
				return dst, errTooManyValues()
			}
			dst = appendRepeat(dst, value[:], uint(count))
			i = j
		}
	}

	return dst, nil
}

func errEncodeInvalidBitWidth(typ string, bitWidth uint) error {
	return errInvalidBitWidth("encode", typ, bitWidth)
}

func errDecodeInvalidBitWidth(typ string, bitWidth uint) error {
	return errInvalidBitWidth("decode", typ, bitWidth)
}

func errInvalidBitWidth(op, typ string, bitWidth uint) error {
	return fmt.Errorf("cannot %s %s with invalid bit-width=%d", op, typ, bitWidth)
}

func appendRepeat(dst, pattern []byte, count uint) []byte {
	offset := len(dst)
	length := int(count) * len(pattern)
	dst = resize(dst, offset+length)
	i := offset + copy(dst[offset:], pattern)
	for i < len(dst) {
		i += copy(dst[i:], dst[offset:i])
	}
	return dst
}

func appendUvarint(dst []byte, u uint64) []byte {
	var b [binary.MaxVarintLen64]byte
	var n = binary.PutUvarint(b[:], u)
	return append(dst, b[:n]...)
}

func appendRunLengthBits(dst []byte, count int, value byte) []byte {
	return appendRunLengthBytes(dst, count, value)
}

func appendBitPackedBits(dst []byte, words []byte) []byte {
	n := len(dst)
	dst = resize(dst, n+binary.MaxVarintLen64+len(words))
	n += binary.PutUvarint(dst[n:], uint64(len(words)<<1)|1)
	n += copy(dst[n:], words)
	return dst[:n]
}

func appendRunLengthBytes(dst []byte, count int, value byte) []byte {
	n := len(dst)
	dst = resize(dst, n+binary.MaxVarintLen64+1)
	n += binary.PutUvarint(dst[n:], uint64(count)<<1)
	dst[n] = value
	return dst[:n+1]
}

func appendBitPackedBytes(dst []byte, words []uint64, bitWidth uint) []byte {
	n := len(dst)
	dst = resize(dst, n+binary.MaxVarintLen64+(len(words)*int(bitWidth))+8)
	n += binary.PutUvarint(dst[n:], uint64(len(words)<<1)|1)
	n += encodeBytesBitpack(dst[n:], words, bitWidth)
	return dst[:n]
}

func appendRunLengthInt32(dst []byte, count int, value int32, bitWidth uint) []byte {
	n := len(dst)
	dst = resize(dst, n+binary.MaxVarintLen64+4)
	n += binary.PutUvarint(dst[n:], uint64(count)<<1)
	binary.LittleEndian.PutUint32(dst[n:], uint32(value))
	return dst[:n+bitpack.ByteCount(bitWidth)]
}

func appendBitPackedInt32(dst []byte, words [][8]int32, bitWidth uint) []byte {
	n := len(dst)
	dst = resize(dst, n+binary.MaxVarintLen64+(len(words)*int(bitWidth))+32)
	n += binary.PutUvarint(dst[n:], uint64(len(words))<<1|1)
	n += encodeInt32Bitpack(dst[n:], words, bitWidth)
	return dst[:n]
}

func broadcast8x1(v uint64) uint64 {
	return (v & 0xFF) * 0x0101010101010101
}

func broadcast8x4(v int32) [8]int32 {
	return [8]int32{v, v, v, v, v, v, v, v}
}

func isZero(data []byte) bool {
	return bytealg.Count(data, 0x00) == len(data)
}

func isOnes(data []byte) bool {
	return bytealg.Count(data, 0xFF) == len(data)
}

func resize(buf []byte, size int) []byte {
	if cap(buf) < size {
		return grow(buf, size)
	}
	return buf[:size]
}

func grow(buf []byte, size int) []byte {
	newCap := max(2*cap(buf), size)
	newBuf := make([]byte, size, newCap)
	copy(newBuf, buf)
	return newBuf
}

func encodeInt32BitpackDefault(dst []byte, src [][8]int32, bitWidth uint) int {
	bits := unsafecast.Slice[int32](src)
	bitpack.Pack(dst, bits, bitWidth)
	return bitpack.ByteCount(uint(len(src)*8) * bitWidth)
}

func encodeBytesBitpackDefault(dst []byte, src []uint64, bitWidth uint) int {
	bitMask := uint64(1<<bitWidth) - 1
	n := 0

	for _, word := range src {
		word = (word & bitMask) |
			(((word >> 8) & bitMask) << (1 * bitWidth)) |
			(((word >> 16) & bitMask) << (2 * bitWidth)) |
			(((word >> 24) & bitMask) << (3 * bitWidth)) |
			(((word >> 32) & bitMask) << (4 * bitWidth)) |
			(((word >> 40) & bitMask) << (5 * bitWidth)) |
			(((word >> 48) & bitMask) << (6 * bitWidth)) |
			(((word >> 56) & bitMask) << (7 * bitWidth))
		binary.LittleEndian.PutUint64(dst[n:], word)
		n += int(bitWidth)
	}

	return n
}

func decodeBytesBitpackDefault(dst, src []byte, count, bitWidth uint) {
	dst = dst[:0]

	bitMask := uint64(1<<bitWidth) - 1
	byteCount := bitpack.ByteCount(8 * bitWidth)

	for i := 0; count > 0; count -= 8 {
		j := i + byteCount

		bits := [8]byte{}
		copy(bits[:], src[i:j])
		word := binary.LittleEndian.Uint64(bits[:])

		dst = append(dst,
			byte((word>>(0*bitWidth))&bitMask),
			byte((word>>(1*bitWidth))&bitMask),
			byte((word>>(2*bitWidth))&bitMask),
			byte((word>>(3*bitWidth))&bitMask),
			byte((word>>(4*bitWidth))&bitMask),
			byte((word>>(5*bitWidth))&bitMask),
			byte((word>>(6*bitWidth))&bitMask),
			byte((word>>(7*bitWidth))&bitMask),
		)

		i = j
	}
}
