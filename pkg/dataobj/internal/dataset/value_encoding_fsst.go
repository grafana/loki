package dataset

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/axiomhq/fsst"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/streamio"
	"github.com/grafana/loki/v3/pkg/memory"
)

func init() {
	registerValueEncoding(
		datasetmd.PHYSICAL_TYPE_BINARY,
		datasetmd.ENCODING_TYPE_FSST,
		registryEntry{
			NewEncoder: func(w streamio.Writer) valueEncoder { return newFSSTEncoder(w) },
			NewDecoder: func(encoded []byte) valueDecoder { return newFSSTDecoder(encoded) },
		},
	)
}

// The FSST encoding stores the values of a page as follows:
//
//	uvarint  value count n
//	table    FSST symbol table, in the serialized form of [fsst.Table]
//	offsets  n+1 little-endian uint32 offsets of each value in codes
//	lengths  n little-endian uint32 decoded lengths of each value
//	codes    FSST codes of all values
//
// The first offset is 0 and the last offset is the length of codes. A page
// with no values stores only the count, or no bytes at all.
//
// Fixed-width offsets let readers skip values in constant time.
// The lengths give the exact output size before decoding.
const (
	fsstDirectoryEntrySize = 4

	// fsstMaxSymbolSize is the largest number of bytes that one FSST code
	// decodes to.
	fsstMaxSymbolSize = 8
)

// fsstDirectorySize returns the size of the offsets and lengths of n values.
func fsstDirectorySize(n int) int {
	return fsstDirectoryEntrySize * (2*n + 1)
}

// fsstEncoder encodes byte array values with FSST. It trains the symbol table
// on all values of a page, so it holds the values until Flush.
type fsstEncoder struct {
	w streamio.Writer

	values []byte // Bytes of the held values, back to back.
	ends   []int  // End offset in values of each held value.

	// Scratch buffers for Flush, kept to reuse their memory across pages.
	inputs      [][]byte
	codes       []byte
	codeOffsets []int
	directory   []byte
}

var _ valueEncoder = (*fsstEncoder)(nil)

// newFSSTEncoder creates an fsstEncoder that writes encoded values to w.
func newFSSTEncoder(w streamio.Writer) *fsstEncoder {
	return &fsstEncoder{w: w}
}

// PhysicalType returns [datasetmd.PHYSICAL_TYPE_BINARY].
func (enc *fsstEncoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns [datasetmd.ENCODING_TYPE_FSST].
func (enc *fsstEncoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_FSST
}

// Encode copies v into the encoder. Encode writes nothing until Flush.
func (enc *fsstEncoder) Encode(v Value) error {
	if v.Type() != datasetmd.PHYSICAL_TYPE_BINARY {
		return fmt.Errorf("fsst: invalid value type %v", v.Type())
	}
	enc.values = append(enc.values, v.Binary()...)
	enc.ends = append(enc.ends, len(enc.values))
	return nil
}

// BufferedSize implements [valueEncoder].
//
// It counts the held values at their decoded size, like the plain encoding,
// so an FSST page holds about as many values as a plain page. It ignores
// the symbol table of up to 2 KiB, because the codes of the values are usually
// much smaller than the values.
func (enc *fsstEncoder) BufferedSize() int {
	n := len(enc.ends)
	if n == 0 {
		return 0
	}
	return streamio.UvarintSize(uint64(n)) + fsstDirectorySize(n) + len(enc.values)
}

// Flush trains a symbol table on the held values, writes the encoded values,
// and discards the held values.
func (enc *fsstEncoder) Flush() error {
	n := len(enc.ends)
	if n == 0 {
		return nil
	}
	defer enc.discardValues()

	// The columnar output uses signed 32-bit offsets.
	if len(enc.values) > math.MaxInt32 {
		return fmt.Errorf("fsst: %d bytes of values exceed the page limit", len(enc.values))
	}

	enc.inputs = enc.inputs[:0]
	start := 0
	for _, end := range enc.ends {
		enc.inputs = append(enc.inputs, enc.values[start:end])
		start = end
	}

	table := fsst.Train(enc.inputs)
	enc.codes, enc.codeOffsets = table.EncodeBatch(enc.codes, enc.codeOffsets, enc.inputs)
	if uint64(len(enc.codes))+fsstDirectoryEntrySize*(2*uint64(n)+1) > math.MaxInt32 {
		return fmt.Errorf("fsst: %d bytes of codes exceed the page limit", len(enc.codes))
	}

	enc.directory = enc.directory[:0]
	for _, off := range enc.codeOffsets {
		enc.directory = binary.LittleEndian.AppendUint32(enc.directory, uint32(off))
	}
	for _, input := range enc.inputs {
		enc.directory = binary.LittleEndian.AppendUint32(enc.directory, uint32(len(input)))
	}

	if err := streamio.WriteUvarint(enc.w, uint64(n)); err != nil {
		return fmt.Errorf("fsst: writing value count: %w", err)
	}
	if _, err := table.WriteTo(enc.w); err != nil {
		return fmt.Errorf("fsst: writing symbol table: %w", err)
	}
	for _, part := range [][]byte{enc.directory, enc.codes} {
		written, err := enc.w.Write(part)
		if err != nil {
			return fmt.Errorf("fsst: writing page: %w", err)
		}
		if written != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (enc *fsstEncoder) discardValues() {
	enc.values = enc.values[:0]
	enc.ends = enc.ends[:0]
	clear(enc.inputs)
	enc.inputs = enc.inputs[:0]
}

// Reset implements [valueEncoder]. It discards the held values and resets the
// encoder to write to w.
func (enc *fsstEncoder) Reset(w streamio.Writer) {
	enc.w = w
	enc.discardValues()
}

// fsstPage is the parsed form of the values of an FSST page. In a valid
// fsstPage:
//
//   - the offsets start at 0, never decrease, and end at len(codes).
//   - the decoded length of each value is at most fsstMaxSymbolSize times the
//     size of its codes.
type fsstPage struct {
	count   int
	table   *fsst.Table
	offsets []byte // count+1 little-endian uint32 offsets in codes.
	lengths []byte // count little-endian uint32 decoded lengths.
	codes   []byte
}

// The returned page borrows the encoded bytes and the table until Reset.
func parseFSSTPage(encoded []byte, table *fsst.Table) (fsstPage, error) {
	if len(encoded) == 0 {
		return fsstPage{}, nil
	}

	count, n := binary.Uvarint(encoded)
	if n <= 0 {
		return fsstPage{}, errors.New("fsst: malformed value count")
	} else if count == 0 && n != len(encoded) {
		return fsstPage{}, errors.New("fsst: extra bytes after empty page")
	} else if count == 0 {
		return fsstPage{}, nil
	}
	rest := encoded[n:]

	// Check the count against the data size before it sizes anything. The
	// directory alone takes more than 8 bytes per value.
	if count > uint64(len(rest))/(2*fsstDirectoryEntrySize) {
		return fsstPage{}, fmt.Errorf("fsst: value count %d exceeds the page size", count)
	}

	r := bytes.NewReader(rest)
	if _, err := table.ReadFrom(r); err != nil {
		return fsstPage{}, fmt.Errorf("fsst: reading symbol table: %w", withoutEOF(err))
	}
	rest = rest[len(rest)-r.Len():]
	if len(rest) > math.MaxInt32 || fsstDirectoryEntrySize*(2*count+1) > uint64(len(rest)) {
		return fsstPage{}, fmt.Errorf("fsst: invalid directory size for %d values", count)
	}

	page := fsstPage{count: int(count), table: table}
	directorySize := fsstDirectorySize(page.count)
	offsetsSize := fsstDirectoryEntrySize * (page.count + 1)
	page.offsets = rest[:offsetsSize]
	page.lengths = rest[offsetsSize:directorySize]
	page.codes = rest[directorySize:]

	if off := page.codeOffset(0); off != 0 {
		return fsstPage{}, fmt.Errorf("fsst: first offset %d is not 0", off)
	}
	prev := 0
	for i := range page.count {
		off := page.codeOffset(i + 1)
		if off < prev || off > len(page.codes) {
			return fsstPage{}, fmt.Errorf("fsst: invalid offset %d of value %d", off, i+1)
		}
		// The bound keeps a corrupt length from sizing a huge allocation
		// before the decode can find the corruption.
		if length := page.decodedLen(i); length > fsstMaxSymbolSize*uint64(off-prev) {
			return fsstPage{}, fmt.Errorf("fsst: decoded length %d of value %d exceeds its %d bytes of codes", length, i, off-prev)
		}
		prev = off
	}
	if prev != len(page.codes) {
		return fsstPage{}, fmt.Errorf("fsst: last offset %d is not the codes size %d", prev, len(page.codes))
	}
	return page, nil
}

// codeOffset returns the offset in codes of value i, for i in [0, count].
func (p *fsstPage) codeOffset(i int) int {
	return int(binary.LittleEndian.Uint32(p.offsets[fsstDirectoryEntrySize*i:]))
}

// decodedLen returns the decoded length of value i, for i in [0, count). It
// returns a uint64, because the length can exceed the int range of 32-bit
// platforms.
func (p *fsstPage) decodedLen(i int) uint64 {
	return uint64(binary.LittleEndian.Uint32(p.lengths[fsstDirectoryEntrySize*i:]))
}

func (p *fsstPage) messageSize(row int) uint64 { return p.decodedLen(row) }

// decodeSlack returns 0, because DecodeIntoExact never writes past the value.
func (p *fsstPage) decodeSlack() int { return 0 }

// decodeValue decodes value row into dst. parseFSSTPage checked the offsets.
// DecodeIntoExact checks each code and rejects a length mismatch before it can
// affect the next value.
func (p *fsstPage) decodeValue(dst []byte, row int) error {
	if row < 0 || row >= p.count {
		return fmt.Errorf("fsst: invalid row %d", row)
	}
	codes := p.codes[p.codeOffset(row):p.codeOffset(row+1)]
	if _, err := p.table.DecodeIntoExact(dst, codes, len(dst)); err != nil {
		return fmt.Errorf("fsst: decoding value %d: %w", row, err)
	}
	return nil
}

// fsstDecoder decodes FSST-encoded byte arrays. It decodes only the values
// that Decode asks for, and Skip moves past values without decoding them.
type fsstDecoder struct {
	encoded []byte
	page    fsstPage
	row     int // Index of the next value to read or skip.

	// Reuse the symbol table across pages. Allocate it only on the first read.
	table *fsst.Table
}

var (
	_ selectiveDecoder = (*fsstDecoder)(nil)
	_ cursorDecoder    = (*fsstDecoder)(nil)
)

func newFSSTDecoder(encoded []byte) *fsstDecoder {
	return &fsstDecoder{encoded: encoded}
}

// PhysicalType returns [datasetmd.PHYSICAL_TYPE_BINARY].
func (dec *fsstDecoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns [datasetmd.ENCODING_TYPE_FSST].
func (dec *fsstDecoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_FSST
}

// parse parses the page on first use, because Reset cannot return an error.
func (dec *fsstDecoder) parse() error {
	if len(dec.encoded) == 0 {
		return nil
	}
	if dec.table == nil {
		dec.table = new(fsst.Table)
	}
	page, err := parseFSSTPage(dec.encoded, dec.table)
	if err != nil {
		return err
	}
	dec.page = page
	dec.encoded = nil
	return nil
}

// Decode decodes up to count values using the provided allocator to store the
// values. At the end of the stream, Decode returns nil, [io.EOF].
//
// If the data ends before count values, Decode returns the values that exist
// together with [io.EOF]. If the data is malformed, Decode returns an error and
// no values.
//
// The return value is a [columnar.UTF8].
func (dec *fsstDecoder) Decode(alloc *memory.Allocator, count int) (columnar.Array, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	page := &dec.page

	remaining := page.count - dec.row
	if remaining == 0 {
		return nil, io.EOF
	}
	n := min(max(count, 0), remaining)

	first := dec.row
	var totalSize uint64
	for i := range n {
		totalSize += page.decodedLen(first + i)
	}
	if totalSize > math.MaxInt32 {
		return nil, fmt.Errorf("fsst: decoded size %d of %d values exceeds the array limit", totalSize, n)
	}
	total := int(totalSize)

	values := memory.NewBuffer[byte](alloc, total)
	offsets := memory.NewBuffer[int32](alloc, n+1)
	offsets.Push(0)
	for i := range n {
		if err := page.decodeValue(values.Next(int(page.decodedLen(first+i))), first+i); err != nil {
			return nil, err
		}
		offsets.Push(int32(values.Len()))
	}

	dec.row += n

	arr := columnar.NewUTF8(values.Data(), offsets.Data(), memory.Bitmap{})
	if n < count {
		return arr, io.EOF
	}
	return arr, nil
}

// Skip implements [valueDecoder]. It returns an error if the data is
// malformed.
func (dec *fsstDecoder) Skip(count int) (int, error) {
	if count <= 0 {
		return 0, nil
	}
	if err := dec.parse(); err != nil {
		return 0, err
	}
	n := min(count, dec.page.count-dec.row)
	dec.row += n
	return n, nil
}

func (dec *fsstDecoder) decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection) (columnar.Array, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	return decodeSelectedMessages(output, scratch, presence, selected, dec.row, dec.page.count, &dec.page)
}

// Reset releases the previous page and keeps the symbol table for reuse.
func (dec *fsstDecoder) Reset(encoded []byte) {
	dec.encoded = encoded
	dec.page = fsstPage{}
	dec.row = 0
}

func (dec *fsstDecoder) valuePosition() int { return dec.row }

func (dec *fsstDecoder) setValuePosition(row int) { dec.row = row }
