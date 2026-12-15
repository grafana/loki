package parquet

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"

	"github.com/parquet-go/bitpack"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/encoding/rle"
)

// rejectOversizedRepeatedRuns reports an error when a hybrid RLE payload's
// repeated runs sum to more values than the page declared. Bit-packed runs
// with a positive bit width are skipped: their size is bounded by the input,
// and a final group may extend past the declared count. A bit width of zero
// has no payload bytes, so a bit-packed header is counted as count*8 values.
//
// Writers round a repeated run up to a multiple of eight and the page keeps
// the declared prefix, so the scan allows that padding. A declared count of
// zero allows nothing. The scan does not allocate the run. Decode runs only
// after this returns nil.
func rejectOversizedRepeatedRuns(src []byte, bitWidth, valueBytes, numValues int) error {
	if numValues < 0 {
		numValues = 0
	}
	var sum uint64
	for i := 0; i < len(src); {
		count, bitpacked, next, err := hybridRunHeader(src, i)
		if err != nil {
			return err
		}
		i = next
		if count == 0 {
			continue
		}
		if bitpacked {
			if bitWidth == 0 {
				hi, n := bits.Mul64(count, 8)
				if hi != 0 {
					return errRepeatedRun(count, numValues)
				}
				sum, err = addRepeated(sum, n, numValues)
				if err != nil {
					return err
				}
				continue
			}
			hi, n := bits.Mul64(count, uint64(bitWidth))
			if hi != 0 || i > len(src) || n > uint64(len(src)-i) {
				return fmt.Errorf("decoding bit-packed block of %d values: %w", count*8, io.ErrUnexpectedEOF)
			}
			i += int(n)
			continue
		}
		sum, err = addRepeated(sum, count, numValues)
		if err != nil {
			return err
		}
		if valueBytes > 0 {
			if valueBytes > len(src)-i {
				return fmt.Errorf("decoding run-length block of %d values: %w", count, io.ErrUnexpectedEOF)
			}
			i += valueBytes
		}
	}
	return nil
}

// repeatedLimit is the most values a repeated run may expand to. Writers
// round the last hybrid run up to a multiple of eight, and the page keeps
// the declared prefix. A declared count of zero stays zero.
func repeatedLimit(numValues int) uint64 {
	if numValues <= 0 {
		return 0
	}
	n := uint64(numValues)
	return (n + 7) &^ 7
}

func addRepeated(sum, count uint64, numValues int) (uint64, error) {
	max := repeatedLimit(numValues)
	if count > max || sum > max-count {
		return 0, errRepeatedRun(count, numValues)
	}
	return sum + count, nil
}

func errRepeatedRun(count uint64, numValues int) error {
	return fmt.Errorf("repeated run of %d values exceeds declared count %d: %w", count, numValues, ErrCorrupted)
}

func hybridRunHeader(src []byte, i int) (count uint64, bitpacked bool, next int, err error) {
	if i >= len(src) {
		return 0, false, i, fmt.Errorf("decoding run-length block header: %w", io.ErrUnexpectedEOF)
	}
	u, n := binary.Uvarint(src[i:])
	if n == 0 {
		return 0, false, i, fmt.Errorf("decoding run-length block header: %w", io.ErrUnexpectedEOF)
	}
	if n < 0 {
		return 0, false, i, fmt.Errorf("overflow decoding run-length block header: %w", ErrCorrupted)
	}
	return u >> 1, u&1 != 0, i + n, nil
}

func rejectLevelRuns(enc encoding.Encoding, numValues int, data []byte) error {
	e, ok := enc.(*rle.Encoding)
	if !ok {
		return nil
	}
	valueBytes := 0
	if e.BitWidth != 0 {
		valueBytes = 1
	}
	return rejectOversizedRepeatedRuns(data, e.BitWidth, valueBytes, numValues)
}

func rejectDataPageRuns(enc encoding.Encoding, kind Kind, numValues int, data []byte) error {
	switch e := enc.(type) {
	case *rle.Encoding:
		switch kind {
		case Boolean:
			return rejectBooleanRuns(data, numValues)
		case Int32:
			return rejectInt32Runs(data, e.BitWidth, numValues)
		default:
			return nil
		}
	case *rle.DictionaryEncoding:
		return rejectDictIndexRuns(data, numValues)
	default:
		return nil
	}
}

func rejectDictionaryPageRuns(enc encoding.Encoding, kind Kind, numValues int, data []byte) error {
	return rejectDataPageRuns(enc, kind, numValues, data)
}

func rejectBooleanRuns(data []byte, numValues int) error {
	if len(data) < 4 {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(data))
	if n < 0 || uint64(n) > uint64(len(data)-4) {
		return nil
	}
	return rejectOversizedRepeatedRuns(data[4:4+n], 1, 1, numValues)
}

func rejectInt32Runs(data []byte, bitWidth, numValues int) error {
	if bitWidth < 0 || bitWidth > 32 {
		return nil
	}
	return rejectOversizedRepeatedRuns(data, bitWidth, bitpack.ByteCount(uint(bitWidth)), numValues)
}

func rejectDictIndexRuns(data []byte, numValues int) error {
	if len(data) == 0 {
		return nil
	}
	bitWidth := int(data[0])
	if bitWidth > 32 {
		return nil
	}
	return rejectInt32Runs(data[1:], bitWidth, numValues)
}
