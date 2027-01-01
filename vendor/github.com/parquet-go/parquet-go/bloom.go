package parquet

import (
	"bytes"
	"fmt"
	"io"
	"sync"

	"github.com/parquet-go/bitpack/unsafecast"
	"github.com/parquet-go/parquet-go/bloom"
	"github.com/parquet-go/parquet-go/bloom/xxhash"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/bytealg"
)

// BloomFilter is an interface allowing applications to test whether a key
// exists in a bloom filter.
type BloomFilter interface {
	// Implement the io.ReaderAt interface as a mechanism to allow reading the
	// raw bits of the filter.
	io.ReaderAt

	// Returns the size of the bloom filter (in bytes).
	Size() int64

	// Tests whether the given value is present in the filter.
	//
	// A non-nil error may be returned if reading the filter failed. This may
	// happen if the filter was lazily loaded from a storage medium during the
	// call to Check for example. Applications that can guarantee that the
	// filter was in memory at the time Check was called can safely ignore the
	// error, which would always be nil in this case.
	Check(value Value) (bool, error)
}

type errorBloomFilter struct{ err error }

func (f *errorBloomFilter) Size() int64                       { return 0 }
func (f *errorBloomFilter) ReadAt([]byte, int64) (int, error) { return 0, f.err }
func (f *errorBloomFilter) Check(Value) (bool, error)         { return false, f.err }

type FileBloomFilter struct {
	io.SectionReader
	hash  bloom.Hash
	check func(io.ReaderAt, int64, uint64) (bool, error)
}

func (f *FileBloomFilter) Check(v Value) (bool, error) {
	return f.check(&f.SectionReader, f.Size(), v.hash(f.hash))
}

func (v Value) hash(h bloom.Hash) uint64 {
	switch v.Kind() {
	case Boolean:
		return h.Sum64Uint8(v.byte())
	case Int32, Float:
		return h.Sum64Uint32(v.uint32())
	case Int64, Double:
		return h.Sum64Uint64(v.uint64())
	default: // Int96, ByteArray, FixedLenByteArray, or null
		return h.Sum64(v.byteArray())
	}
}

// The bloom filter spec only defines one algorithm and one hash function; a
// header carrying anything else comes from a writer we do not understand.
func isSplitBlockAlgorithm(header *format.BloomFilterHeader) bool {
	_, ok := header.Algorithm.Value.(*format.SplitBlockAlgorithm)
	return ok
}

func isXxHash(header *format.BloomFilterHeader) bool {
	_, ok := header.Hash.Value.(*format.XxHash)
	return ok
}

// newBloomFilter reads a split-block bloom filter at offset in file.
//
// fileSize is the size of file. offset is an offset into that same reader.
// A gzip-compressed filter defers its read until Check; NumBytes is checked
// against the bytes remaining at offset before that buffer is allocated.
//
// codecs are the file's compression codecs. A gzip-compressed filter is
// decompressed with the gzip codec from that list, or with the shared gzip
// codec when the list has none.
func newBloomFilter(file io.ReaderAt, offset, fileSize int64, header *format.BloomFilterHeader, codecs []compress.Codec) (*FileBloomFilter, error) {
	if !isSplitBlockAlgorithm(header) || !isXxHash(header) {
		return nil, nil
	}
	switch header.Compression.Value.(type) {
	case *format.BloomFilterUncompressed:
		return &FileBloomFilter{
			SectionReader: *io.NewSectionReader(file, offset, int64(header.NumBytes)),
			hash:          bloom.XXH64{},
			check:         bloom.CheckSplitBlock,
		}, nil
	case *format.BloomFilterGzip:
		// Decompress lazily on the first Check call so that opening a file with
		// PrefetchBloomFilters(false) does not perform any extra I/O at open time.
		codec := lookupCompressionCodec(codecs, format.Gzip)
		compressedSize := int64(header.NumBytes)
		var (
			once         sync.Once
			decompressed []byte
			decompErr    error
		)
		lazyCheck := func(_ io.ReaderAt, _ int64, x uint64) (bool, error) {
			once.Do(func() {
				// NumBytes is an int32 from the bloom header. Check it
				// against the bytes still in the file before make.
				n, err := allocFileRange(offset, fileSize, compressedSize, "bloom filter")
				if err != nil {
					decompErr = fmt.Errorf("reading compressed bloom filter: %w", err)
					return
				}
				buf := make([]byte, n)
				if _, err := file.ReadAt(buf, offset); err != nil {
					decompErr = fmt.Errorf("reading compressed bloom filter: %w", err)
					return
				}
				decompressed, decompErr = decodeCodecLimit(codec, nil, buf, maxBloomFilterDecodedSize)
				if decompErr != nil {
					decompErr = fmt.Errorf("decompressing bloom filter: %w", decompErr)
				}
			})
			if decompErr != nil {
				return false, decompErr
			}
			return bloom.CheckSplitBlock(bytes.NewReader(decompressed), int64(len(decompressed)), x)
		}
		return &FileBloomFilter{
			SectionReader: *io.NewSectionReader(file, offset, compressedSize),
			hash:          bloom.XXH64{},
			check:         lazyCheck,
		}, nil
	default:
		return nil, nil
	}
}

// newBloomFilterFromBytes constructs a FileBloomFilter backed by an in-memory
// byte slice.  Used when the bloom filter was read from an encrypted column and
// the raw bytes were decrypted before constructing the filter.
//
// codecs are the file's compression codecs. A gzip-compressed filter is
// decompressed with the gzip codec from that list, or with the shared gzip
// codec when the list has none.
//
// Bloom filters are an optimization: if the header advertises an algorithm,
// hash, or compression codec we don't support, or if eager decompression
// fails, we return nil so the read silently skips the filter rather than
// failing the whole file open.
func newBloomFilterFromBytes(header *format.BloomFilterHeader, bits []byte, codecs []compress.Codec) *FileBloomFilter {
	if !isSplitBlockAlgorithm(header) || !isXxHash(header) {
		return nil
	}
	switch header.Compression.Value.(type) {
	case *format.BloomFilterUncompressed:
		r := bytes.NewReader(bits)
		return &FileBloomFilter{
			SectionReader: *io.NewSectionReader(r, 0, int64(len(bits))),
			hash:          bloom.XXH64{},
			check:         bloom.CheckSplitBlock,
		}
	case *format.BloomFilterGzip:
		decompressed, err := decodeCodecLimit(lookupCompressionCodec(codecs, format.Gzip), nil, bits, maxBloomFilterDecodedSize)
		if err != nil {
			return nil
		}
		r := bytes.NewReader(decompressed)
		return &FileBloomFilter{
			SectionReader: *io.NewSectionReader(r, 0, int64(len(decompressed))),
			hash:          bloom.XXH64{},
			check:         bloom.CheckSplitBlock,
		}
	default:
		return nil
	}
}

// The BloomFilterColumn interface is a declarative representation of bloom filters
// used when configuring filters on a parquet writer.
type BloomFilterColumn interface {
	// Returns the path of the column that the filter applies to.
	Path() []string

	// Returns the hashing algorithm used when inserting values into a bloom
	// filter.
	Hash() bloom.Hash

	// Returns an encoding which can be used to write columns of values to the
	// filter. It must be the split block encoding.
	//
	// The header records the split block algorithm for every column, and
	// readers probe the bitset with that layout. When the bitset has a
	// different layout, Check returns false for values that were written and
	// readers skip those rows. SplitBlockFilter returns this encoding.
	Encoding() encoding.Encoding

	// Returns the size of the filter needed to encode values in the filter,
	// assuming each value will be encoded with the given number of bits.
	Size(numValues int64) int
}

// SplitBlockFilter constructs a split block bloom filter object for the column
// at the given path, with the given bitsPerValue.
//
// If you are unsure what number of bitsPerValue to use, 10 is a reasonable
// tradeoff between size and error rate for common datasets.
//
// For more information on the tradeoff between size and error rate, consult
// this website: https://hur.st/bloomfilter/?n=4000&p=0.1&m=&k=1
func SplitBlockFilter(bitsPerValue uint, path ...string) BloomFilterColumn {
	return splitBlockFilter{
		bitsPerValue: bitsPerValue,
		path:         path,
	}
}

type splitBlockFilter struct {
	bitsPerValue uint
	path         []string
}

func (f splitBlockFilter) Path() []string              { return f.path }
func (f splitBlockFilter) Hash() bloom.Hash            { return bloom.XXH64{} }
func (f splitBlockFilter) Encoding() encoding.Encoding { return splitBlockEncoding{} }

func (f splitBlockFilter) Size(numValues int64) int {
	return bloom.BlockSize * bloom.NumSplitBlocksOf(numValues, f.bitsPerValue)
}

// Creates a header from the given bloom filter and compression codec.
//
// The split block algorithm is the only one defined by the parquet specs, so
// every filter is written as one.
func bloomFilterHeader(filter BloomFilterColumn, codec compress.Codec) (header format.BloomFilterHeader) {
	header.Algorithm.Value = &format.SplitBlockAlgorithm{}
	switch filter.Hash().(type) {
	case bloom.XXH64:
		header.Hash.Value = &format.XxHash{}
	}
	if codec != nil && codec.CompressionCodec() == format.Gzip {
		header.Compression.Value = &format.BloomFilterGzip{}
	} else {
		header.Compression.Value = &format.BloomFilterUncompressed{}
	}
	return header
}

func searchBloomFilterColumn(filters []BloomFilterColumn, path columnPath) BloomFilterColumn {
	for _, f := range filters {
		if path.equal(f.Path()) {
			return f
		}
	}
	return nil
}

const (
	// maxBloomFilterDecodedSize is the ceiling on gzip bloom-filter output.
	// BloomFilterHeader has no uncompressed-size field, so a fixed internal
	// bound stops a small gzip stream from expanding without limit.
	maxBloomFilterDecodedSize = 128 << 20

	// Size of the stack buffer used to perform bulk operations on bloom filters.
	//
	// This value was determined as being a good default empirically,
	// 128 x uint64 makes a 1KiB buffer which amortizes the cost of calling
	// methods of bloom filters while not causing too much stack growth either.
	filterEncodeBufferSize = 128
)

type splitBlockEncoding struct {
	encoding.NotSupported
}

func (splitBlockEncoding) EncodeBoolean(dst []byte, src []byte) ([]byte, error) {
	// Booleans are bit-packed. Insert each distinct value at most once.
	// Padding bits may add false positives, but cannot cause false negatives.
	hasFalse := bytealg.Count(src, 0xFF) != len(src)
	hasTrue := bytealg.Count(src, 0) != len(src)
	filter := bloom.MakeSplitBlockFilter(dst)
	if hasFalse {
		filter.Insert(xxhash.Sum64Uint8(0))
	}
	if hasTrue {
		filter.Insert(xxhash.Sum64Uint8(1))
	}
	return dst, nil
}

func (splitBlockEncoding) EncodeInt32(dst []byte, src []int32) ([]byte, error) {
	splitBlockEncodeUint32(bloom.MakeSplitBlockFilter(dst), unsafecast.Slice[uint32](src))
	return dst, nil
}

func (splitBlockEncoding) EncodeInt64(dst []byte, src []int64) ([]byte, error) {
	splitBlockEncodeUint64(bloom.MakeSplitBlockFilter(dst), unsafecast.Slice[uint64](src))
	return dst, nil
}

func (e splitBlockEncoding) EncodeInt96(dst []byte, src []deprecated.Int96) ([]byte, error) {
	splitBlockEncodeFixedLenByteArray(bloom.MakeSplitBlockFilter(dst), unsafecastInt96ToBytes(src), 12)
	return dst, nil
}

func (splitBlockEncoding) EncodeFloat(dst []byte, src []float32) ([]byte, error) {
	splitBlockEncodeUint32(bloom.MakeSplitBlockFilter(dst), unsafecast.Slice[uint32](src))
	return dst, nil
}

func (splitBlockEncoding) EncodeDouble(dst []byte, src []float64) ([]byte, error) {
	splitBlockEncodeUint64(bloom.MakeSplitBlockFilter(dst), unsafecast.Slice[uint64](src))
	return dst, nil
}

func (splitBlockEncoding) EncodeByteArray(dst []byte, src []byte, offsets []uint32) ([]byte, error) {
	filter := bloom.MakeSplitBlockFilter(dst)
	buffer := make([]uint64, 0, filterEncodeBufferSize)
	baseOffset := offsets[0]

	for _, endOffset := range offsets[1:] {
		value := src[baseOffset:endOffset:endOffset]
		baseOffset = endOffset

		if len(buffer) == cap(buffer) {
			filter.InsertBulk(buffer)
			buffer = buffer[:0]
		}

		buffer = append(buffer, xxhash.Sum64(value))
	}

	filter.InsertBulk(buffer)
	return dst, nil
}

func (splitBlockEncoding) EncodeFixedLenByteArray(dst []byte, src []byte, size int) ([]byte, error) {
	filter := bloom.MakeSplitBlockFilter(dst)
	if size == 16 {
		splitBlockEncodeUint128(filter, unsafecast.Slice[[16]byte](src))
	} else {
		splitBlockEncodeFixedLenByteArray(filter, src, size)
	}
	return dst, nil
}

func splitBlockEncodeFixedLenByteArray(filter bloom.SplitBlockFilter, data []byte, size int) {
	buffer := make([]uint64, 0, filterEncodeBufferSize)

	for i, j := 0, size; j <= len(data); {
		if len(buffer) == cap(buffer) {
			filter.InsertBulk(buffer)
			buffer = buffer[:0]
		}
		buffer = append(buffer, xxhash.Sum64(data[i:j]))
		i += size
		j += size
	}

	filter.InsertBulk(buffer)
}

func splitBlockEncodeUint32(filter bloom.SplitBlockFilter, values []uint32) {
	buffer := make([]uint64, filterEncodeBufferSize)

	for i := 0; i < len(values); {
		n := xxhash.MultiSum64Uint32(buffer, values[i:])
		filter.InsertBulk(buffer[:n])
		i += n
	}
}

func splitBlockEncodeUint64(filter bloom.SplitBlockFilter, values []uint64) {
	buffer := make([]uint64, filterEncodeBufferSize)

	for i := 0; i < len(values); {
		n := xxhash.MultiSum64Uint64(buffer, values[i:])
		filter.InsertBulk(buffer[:n])
		i += n
	}
}

func splitBlockEncodeUint128(filter bloom.SplitBlockFilter, values [][16]byte) {
	buffer := make([]uint64, filterEncodeBufferSize)

	for i := 0; i < len(values); {
		n := xxhash.MultiSum64Uint128(buffer, values[i:])
		filter.InsertBulk(buffer[:n])
		i += n
	}
}
