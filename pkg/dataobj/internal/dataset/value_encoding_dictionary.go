package dataset

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/streamio"
	"github.com/grafana/loki/v3/pkg/memory"
)

func init() {
	registerValueEncoding(datasetmd.PHYSICAL_TYPE_BINARY, datasetmd.ENCODING_TYPE_DICTIONARY, registryEntry{
		NewEncoder: func(w streamio.Writer) valueEncoder { return newDictionaryEncoder(w) },
		NewDecoder: func(encoded []byte) valueDecoder { return newDictionaryDecoder(encoded) },
	})
}

// A dictionary page stores the non-null count and the entry count as uvarints.
// Each entry starts with its byte length as a uvarint. Little-endian indices
// follow the entries. An all-null page has no value bytes.
//
// The largest index is one less than the entry count.
func dictionaryIndexWidth(size int) int {
	switch {
	case size <= 1<<8:
		return 1
	case size <= 1<<16:
		return 2
	default:
		return 4
	}
}

// The final dictionary size determines the width of every index. The encoder
// must keep the indices until Flush, even for values it saw before.
type dictionaryEncoder struct {
	w          streamio.Writer
	lookup     map[string]uint32
	entries    []string
	entryBytes int
	indices    []uint32
	scratch    []byte
}

func newDictionaryEncoder(w streamio.Writer) *dictionaryEncoder {
	return &dictionaryEncoder{w: w, lookup: make(map[string]uint32)}
}

// PhysicalType returns the physical type of the dictionary entries.
func (enc *dictionaryEncoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns the page encoding.
func (enc *dictionaryEncoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_DICTIONARY
}

// Encode copies the bytes only for the first occurrence of a value.
func (enc *dictionaryEncoder) Encode(value Value) error {
	if value.Type() != datasetmd.PHYSICAL_TYPE_BINARY {
		return fmt.Errorf("dictionary: invalid value type %v", value.Type())
	}
	raw := value.Binary()
	index, ok := enc.lookup[string(raw)]
	if !ok {
		if uint64(len(enc.entries)) >= math.MaxUint32 {
			return errors.New("dictionary: too many distinct values")
		}
		entry := string(raw)
		index = uint32(len(enc.entries))
		enc.lookup[entry] = index
		enc.entries = append(enc.entries, entry)
		enc.entryBytes += streamio.UvarintSize(uint64(len(entry))) + len(entry)
	}
	enc.indices = append(enc.indices, index)
	return nil
}

// BufferedSize includes length prefixes and accounts for changes in index width.
func (enc *dictionaryEncoder) BufferedSize() int {
	count, size := len(enc.indices), len(enc.entries)
	if count == 0 {
		return 0
	}
	return streamio.UvarintSize(uint64(count)) + streamio.UvarintSize(uint64(size)) +
		enc.entryBytes + count*dictionaryIndexWidth(size)
}

// Flush writes one page and discards its dictionary, even on a write error.
func (enc *dictionaryEncoder) Flush() error {
	if len(enc.indices) == 0 {
		return nil
	}
	defer enc.Reset(enc.w)
	buf := slices.Grow(enc.scratch[:0], enc.BufferedSize())
	buf = binary.AppendUvarint(buf, uint64(len(enc.indices)))
	buf = binary.AppendUvarint(buf, uint64(len(enc.entries)))
	for _, entry := range enc.entries {
		buf = binary.AppendUvarint(buf, uint64(len(entry)))
		buf = append(buf, entry...)
	}
	switch dictionaryIndexWidth(len(enc.entries)) {
	case 1:
		for _, index := range enc.indices {
			buf = append(buf, byte(index))
		}
	case 2:
		for _, index := range enc.indices {
			buf = binary.LittleEndian.AppendUint16(buf, uint16(index))
		}
	case 4:
		for _, index := range enc.indices {
			buf = binary.LittleEndian.AppendUint32(buf, index)
		}
	}
	enc.scratch = buf
	written, err := enc.w.Write(buf)
	if err != nil {
		return fmt.Errorf("dictionary: writing page: %w", err)
	}
	if written != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

// Reset discards pending values and reuses the buffers for the next page.
func (enc *dictionaryEncoder) Reset(w streamio.Writer) {
	enc.w = w
	clear(enc.lookup)
	clear(enc.entries)
	enc.entries = enc.entries[:0]
	enc.entryBytes = 0
	enc.indices = enc.indices[:0]
}

// A dictionaryPage borrows its bytes from the open page. The bounds exclude
// length prefixes so a filter can read an entry without copying it.
type dictionaryPage struct {
	count   int
	size    int
	width   int
	entries []byte
	bounds  [][2]int32
	indices []byte
}

func (page *dictionaryPage) parse(encoded []byte) error {
	*page = dictionaryPage{bounds: page.bounds[:0]}
	if len(encoded) == 0 {
		return nil
	}
	if len(encoded) > math.MaxInt32 {
		return errors.New("dictionary: page exceeds the offset limit")
	}
	count, n := binary.Uvarint(encoded)
	if n <= 0 || count == 0 {
		return errors.New("dictionary: invalid value count")
	}
	size, m := binary.Uvarint(encoded[n:])
	if m <= 0 || size == 0 || size > count {
		return errors.New("dictionary: invalid entry count")
	}
	payload := encoded[n+m:]
	// Each entry and each index take at least one byte. Bound both counts
	// before converting them to int or allocating space for entries.
	if count > uint64(len(payload)) {
		return errors.New("dictionary: counts exceed page size")
	}
	width := dictionaryIndexWidth(int(size))
	if count*uint64(width)+size > uint64(len(payload)) {
		return errors.New("dictionary: missing indices")
	}
	split := len(payload) - int(count)*width
	entries := payload[:split]
	offset := 0
	for range int(size) {
		length, n := binary.Uvarint(entries[offset:])
		if n <= 0 || length > uint64(len(entries)-offset-n) {
			return fmt.Errorf("dictionary: invalid entry at offset %d", offset)
		}
		offset += n
		end := offset + int(length)
		page.bounds = append(page.bounds, [2]int32{int32(offset), int32(end)})
		offset = end
	}
	if offset != len(entries) {
		return errors.New("dictionary: extra bytes after entries")
	}
	page.count, page.size, page.width = int(count), int(size), width
	page.entries, page.indices = entries, payload[split:]
	return nil
}

// index requires a value position in [0, count). The caller checks the
// requested range once per batch. parse checks the size of the index buffer.
func (page *dictionaryPage) index(position int) uint32 {
	switch page.width {
	case 1:
		return uint32(page.indices[position])
	case 2:
		return uint32(binary.LittleEndian.Uint16(page.indices[2*position:]))
	default:
		return binary.LittleEndian.Uint32(page.indices[4*position:])
	}
}

// entry requires an index in [0, size). parse checks the byte bounds.
func (page *dictionaryPage) entry(index uint32) []byte {
	bounds := page.bounds[index]
	return page.entries[bounds[0]:bounds[1]]
}

type dictionaryDecoder struct {
	encoded []byte
	page    dictionaryPage
	row     int // Next non-null value.
}

func newDictionaryDecoder(encoded []byte) *dictionaryDecoder {
	return &dictionaryDecoder{encoded: encoded}
}

// PhysicalType returns the physical type of the dictionary entries.
func (dec *dictionaryDecoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns the page encoding.
func (dec *dictionaryDecoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_DICTIONARY
}

// Parse on the first read or skip because Reset cannot return errors.
func (dec *dictionaryDecoder) parse() error {
	if len(dec.encoded) == 0 {
		return nil
	}
	if err := dec.page.parse(dec.encoded); err != nil {
		return err
	}
	dec.encoded = nil
	return nil
}

// Decode returns up to count values. A short read also returns io.EOF.
// An invalid index leaves the cursor at the start of the read.
func (dec *dictionaryDecoder) Decode(alloc *memory.Allocator, count int) (columnar.Array, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	page := &dec.page
	remaining := page.count - dec.row
	if remaining == 0 {
		return nil, io.EOF
	}
	n := min(max(count, 0), remaining)
	// Validate the indices and size the output before copying any bytes.
	var total uint64
	for i := range n {
		index := page.index(dec.row + i)
		if index >= uint32(page.size) {
			return nil, fmt.Errorf("dictionary: value %d has index %d outside %d entries", dec.row+i, index, page.size)
		}
		total += uint64(len(page.entry(index)))
	}
	if total > math.MaxInt32 {
		return nil, fmt.Errorf("dictionary: decoded size %d exceeds the array limit", total)
	}
	values := memory.NewBuffer[byte](alloc, int(total))
	values.Resize(int(total))
	offsets := memory.NewBuffer[int32](alloc, n+1)
	offsets.Resize(n + 1)
	ends := offsets.Data()
	ends[0] = 0
	end := 0
	for i := range n {
		end += copy(values.Data()[end:], page.entry(page.index(dec.row+i)))
		ends[i+1] = int32(end)
	}
	dec.row += n
	arr := columnar.NewUTF8(values.Data(), ends, memory.Bitmap{})
	if n < count {
		return arr, io.EOF
	}
	return arr, nil
}

// Skip advances without reading the indices of skipped values.
func (dec *dictionaryDecoder) Skip(count int) (int, error) {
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

// Reset releases references to the previous page and keeps the bounds buffer.
func (dec *dictionaryDecoder) Reset(encoded []byte) {
	dec.encoded = encoded
	dec.page = dictionaryPage{bounds: dec.page.bounds[:0]}
	dec.row = 0
}
