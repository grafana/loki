package dataset

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"unsafe"

	"github.com/axiomhq/onpair"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/streamio"
	"github.com/grafana/loki/v3/pkg/memory"
)

func init() {
	registerValueEncoding(
		datasetmd.PHYSICAL_TYPE_BINARY,
		datasetmd.ENCODING_TYPE_ONPAIR,
		registryEntry{
			NewEncoder: func(w streamio.Writer) valueEncoder { return newOnPairEncoder(w) },
			NewDecoder: func(encoded []byte) valueDecoder { return newOnPairDecoder(encoded) },
		},
	)
}

// The OnPair encoding stores the values of a page as follows:
//
//	uvarint  value count n
//	uvarint  token count t
//	lengths  t token lengths, one uvarint each
//	tokens   the bytes of the t tokens, back to back
//	counts   n pairs of uvarints: the code count and the decoded length of
//	         each value
//	codes    little-endian uint16 token IDs of all values
//
// A page with no values stores only the count, or no bytes at all.
//
// The reader turns the counts into offsets when it parses the page, so it can
// skip values and decode a range of values without the values before it. The
// decoded lengths let it size the output and decode in one pass over the
// codes. Both counts take one or two bytes for most values, where fixed-width
// offsets would take eight; log lines of 100 bytes encode to about 25 bytes of
// codes.
const (
	onPairCodeSize = 2

	// onPairMaxTokenLength caps the length of a token. Longer tokens hold
	// whole repeated phrases of log lines, which roughly halves the codes
	// compared to the OnPair16 variant of 16 bytes. A cap keeps training
	// fast: an unlimited length trains several times slower for no gain.
	//
	// The decoder copies onPairMaxTokenLength bytes for every token, so the
	// cap is also the decode slack.
	onPairMaxTokenLength = 32
)

// onPairEncoder encodes byte array values with OnPair. It trains the token
// dictionary on the values of a page, so it holds the values until Flush.
type onPairEncoder struct {
	w       streamio.Writer
	encoder *onpair.Encoder

	values []byte // Bytes of the held values, back to back.
	ends   []int  // End offset in values of each held value.

	// Scratch buffers for Flush, kept to reuse their memory across pages.
	inputs []string
	buf    []byte
}

var _ valueEncoder = (*onPairEncoder)(nil)

// newOnPairEncoder creates an onPairEncoder that writes encoded values to w.
func newOnPairEncoder(w streamio.Writer) *onPairEncoder {
	return &onPairEncoder{
		w:       w,
		encoder: onpair.NewEncoder(onpair.WithMaxTokenLength(onPairMaxTokenLength)),
	}
}

// PhysicalType returns [datasetmd.PHYSICAL_TYPE_BINARY].
func (enc *onPairEncoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns [datasetmd.ENCODING_TYPE_ONPAIR].
func (enc *onPairEncoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_ONPAIR
}

// Encode copies v into the encoder. Encode writes nothing until Flush.
func (enc *onPairEncoder) Encode(v Value) error {
	if v.Type() != datasetmd.PHYSICAL_TYPE_BINARY {
		return fmt.Errorf("onpair: invalid value type %v", v.Type())
	}
	enc.values = append(enc.values, v.Binary()...)
	enc.ends = append(enc.ends, len(enc.values))
	return nil
}

// BufferedSize implements [valueEncoder].
//
// It counts the held values at their decoded size, like the plain encoding,
// so an OnPair page holds about as many values as a plain page. It ignores
// the token dictionary, because the codes of the values are usually much
// smaller than the values.
func (enc *onPairEncoder) BufferedSize() int {
	n := len(enc.ends)
	if n == 0 {
		return 0
	}
	return streamio.UvarintSize(uint64(n)) + 2*n + len(enc.values)
}

// Flush trains a token dictionary on the held values, writes the encoded
// values, and discards the held values.
func (enc *onPairEncoder) Flush() error {
	n := len(enc.ends)
	if n == 0 {
		return nil
	}
	defer enc.discardValues()
	if len(enc.values) > math.MaxInt32-onPairMaxTokenLength {
		return fmt.Errorf("onpair: %d bytes of values exceed the page limit", len(enc.values))
	}

	// The strings alias enc.values, which stays unchanged until
	// discardValues. Encode copies them into its own buffer.
	enc.inputs = enc.inputs[:0]
	start := 0
	for _, end := range enc.ends {
		enc.inputs = append(enc.inputs, unsafe.String(unsafe.SliceData(enc.values[start:end]), end-start))
		start = end
	}

	archive, err := enc.encoder.Encode(enc.inputs)
	if err != nil {
		return fmt.Errorf("onpair: encoding values: %w", err)
	}
	if len(archive.StringBoundaries) != n+1 || len(archive.TokenBoundaries) < 2 {
		return fmt.Errorf("onpair: archive of %d values does not match the %d held values", len(archive.StringBoundaries)-1, n)
	}

	bounds := archive.TokenBoundaries
	tokens := len(bounds) - 1
	if tokens > 1<<16 || uint64(bounds[tokens]) > uint64(len(archive.Dictionary)) {
		return errors.New("onpair: invalid dictionary bounds")
	}
	buf := binary.AppendUvarint(enc.buf[:0], uint64(n))
	buf = binary.AppendUvarint(buf, uint64(tokens))
	for i := range tokens {
		buf = binary.AppendUvarint(buf, uint64(bounds[i+1]-bounds[i]))
	}
	// The dictionary of an archive ends with read padding past the last token.
	buf = append(buf, archive.Dictionary[:bounds[tokens]]...)
	start = 0
	for i, end := range enc.ends {
		buf = binary.AppendUvarint(buf, uint64(archive.StringBoundaries[i+1]-archive.StringBoundaries[i]))
		buf = binary.AppendUvarint(buf, uint64(end-start))
		start = end
	}
	for _, code := range archive.CompressedData {
		buf = binary.LittleEndian.AppendUint16(buf, code)
	}
	enc.buf = buf

	if written, err := enc.w.Write(buf); err != nil {
		return fmt.Errorf("onpair: writing page: %w", err)
	} else if written != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

func (enc *onPairEncoder) discardValues() {
	enc.values = enc.values[:0]
	enc.ends = enc.ends[:0]
	clear(enc.inputs)
	enc.inputs = enc.inputs[:0]
}

// Reset implements [valueEncoder]. It discards the held values and resets the
// encoder to write to w.
func (enc *onPairEncoder) Reset(w streamio.Writer) {
	enc.w = w
	enc.discardValues()
}

// onPairPage is the parsed form of the values of an OnPair page. In a valid
// onPairPage:
//
//   - tokenBounds has t+1 entries that start at 0 and never decrease, and
//     each token is at most onPairMaxTokenLength bytes long.
//   - dict holds the t tokens, followed by onPairMaxTokenLength zero bytes.
//   - codeOffsets and valueOffsets have count+1 entries that start at 0 and
//     never decrease. codeOffsets ends at the number of codes.
//
// parse does not check the codes against the dictionary or the decoded
// lengths, because that reads every code of the page. The decoder checks the
// codes of each value that it decodes, so a reader that decodes a few values
// reads only their codes.
type onPairPage struct {
	count        int
	tokenBounds  []uint32 // Start of each token in dict, and the end of the last.
	dict         []byte
	codeOffsets  []int32 // Offset of the codes of each value, in codes.
	valueOffsets []int32 // Offset of each decoded value, in all decoded values.
	codes        []byte  // Little-endian uint16 codes; refers to the page data.

	// Only a substring search needs the codes in native byte order.
	searcher *onpair.Searcher
	codes16  []uint16
}

// reset drops the page references and keeps the directory buffers for reuse.
func (p *onPairPage) reset() {
	*p = onPairPage{
		tokenBounds:  p.tokenBounds[:0],
		dict:         p.dict[:0],
		codeOffsets:  p.codeOffsets[:0],
		valueOffsets: p.valueOffsets[:0],
		codes16:      p.codes16[:0],
	}
}

// parse reuses the directory buffers. The code stream borrows the page bytes.
func (p *onPairPage) parse(encoded []byte) error {
	p.reset()
	if len(encoded) == 0 {
		return nil
	}

	count, n := binary.Uvarint(encoded)
	if n <= 0 {
		return errors.New("onpair: malformed value count")
	} else if count == 0 && n != len(encoded) {
		return errors.New("onpair: extra bytes after empty page")
	} else if count == 0 {
		return nil
	}
	off := n
	tokens, n := binary.Uvarint(encoded[off:])
	if n <= 0 {
		return errors.New("onpair: malformed token count")
	}
	off += n

	// Check the counts against the data size before they size anything. Each
	// value takes two counts of at least 1 byte, and each token a length of 1
	// byte.
	switch {
	case count > uint64(len(encoded)-off)/2:
		return fmt.Errorf("onpair: value count %d exceeds the page size", count)
	case tokens == 0 || tokens > uint64(len(encoded)-off) || tokens > 1<<16:
		return fmt.Errorf("onpair: invalid token count %d", tokens)
	case len(encoded) > math.MaxInt32:
		return fmt.Errorf("onpair: page of %d bytes exceeds the offset limit", len(encoded))
	}
	p.count = int(count)

	p.tokenBounds = append(p.tokenBounds, 0)
	var dictSize uint32
	for range tokens {
		length, n := binary.Uvarint(encoded[off:])
		if n <= 0 || length == 0 || length > onPairMaxTokenLength {
			return fmt.Errorf("onpair: malformed token length at offset %d", off)
		}
		off += n
		dictSize += uint32(length)
		p.tokenBounds = append(p.tokenBounds, dictSize)
	}
	if int(dictSize) > len(encoded)-off {
		return fmt.Errorf("onpair: dictionary of %d bytes runs past the end of the data", dictSize)
	}
	// The padding lets the decoder copy onPairMaxTokenLength bytes for every
	// token.
	p.dict = append(p.dict, encoded[off:off+int(dictSize)]...)
	p.dict = append(p.dict, make([]byte, onPairMaxTokenLength)...)
	off += int(dictSize)
	if count > uint64(len(encoded)-off)/2 {
		return errors.New("onpair: incomplete value directory")
	}

	p.codeOffsets = slices.Grow(p.codeOffsets, p.count+1)[:p.count+1]
	p.valueOffsets = slices.Grow(p.valueOffsets, p.count+1)[:p.count+1]
	p.codeOffsets[0], p.valueOffsets[0] = 0, 0
	for i := range p.count {
		codeCount, n := uvarint(encoded[off:])
		if n <= 0 {
			return fmt.Errorf("onpair: malformed code count of value %d", i)
		}
		off += n
		length, n := uvarint(encoded[off:])
		if n <= 0 {
			return fmt.Errorf("onpair: malformed decoded length of value %d", i)
		}
		off += n

		// A code decodes to at most onPairMaxTokenLength bytes. The bound keeps
		// a corrupt length from sizing a huge allocation before the decode
		// finds the corruption.
		if codeCount > uint64(len(encoded)-off)/onPairCodeSize || length > math.MaxInt32 {
			return fmt.Errorf("onpair: invalid counts of value %d", i)
		}
		codeEnd := uint64(p.codeOffsets[i]) + codeCount
		valueEnd := uint64(p.valueOffsets[i]) + length
		if codeEnd > uint64(len(encoded)-off)/onPairCodeSize || length < codeCount || length > onPairMaxTokenLength*codeCount || valueEnd > math.MaxInt32-onPairMaxTokenLength {
			return fmt.Errorf("onpair: invalid counts of value %d", i)
		}
		p.codeOffsets[i+1], p.valueOffsets[i+1] = int32(codeEnd), int32(valueEnd)
	}

	p.codes = encoded[off:]
	if want := onPairCodeSize * int(p.codeOffsets[p.count]); len(p.codes) != want {
		return fmt.Errorf("onpair: %d bytes of codes, want %d", len(p.codes), want)
	}
	return nil
}

// uvarint is [binary.Uvarint] with an inlined path for a value below 128,
// which takes one byte. Most counts of a page are below 128.
func uvarint(buf []byte) (uint64, int) {
	if len(buf) > 0 && buf[0] < 0x80 {
		return uint64(buf[0]), 1
	}
	return binary.Uvarint(buf)
}

// decodedLen returns the decoded length of value row, for row in [0, count).
func (p *onPairPage) decodedLen(row int) int {
	return int(p.valueOffsets[row+1] - p.valueOffsets[row])
}

// appendValues decodes values [first, last) to dst, and sets offsets[i] to
// the end in dst of value first+i. It returns an error if a code lies outside
// the dictionary, or if a value decodes to another length than the page
// declares.
//
// dst must have capacity for the decoded values and onPairMaxTokenLength
// bytes more, which appendValues writes over. The result keeps the memory of
// dst.
func (p *onPairPage) appendValues(dst []byte, offsets []int32, first, last int) ([]byte, error) {
	if first < 0 || first > last || last > p.count || len(offsets) < last-first {
		return nil, fmt.Errorf("onpair: invalid range [%d, %d) of %d values", first, last, p.count)
	}
	var (
		bounds = p.tokenBounds
		dict   = p.dict
		tokens = len(bounds) - 1
		codes  = p.codes[onPairCodeSize*int(p.codeOffsets[first]) : onPairCodeSize*int(p.codeOffsets[last])]
		buf    = dst[:cap(dst)]
		w      = len(dst)
		pos    = 0 // Offset in codes of the next code.
	)
	for row := first; row < last; row++ {
		rowEnd := w + p.decodedLen(row)
		if rowEnd+onPairMaxTokenLength > len(buf) {
			return dst, fmt.Errorf("onpair: value %d does not fit the output", row)
		}
		codesEnd := onPairCodeSize * int(p.codeOffsets[row+1]-p.codeOffsets[first])
		for ; pos < codesEnd; pos += onPairCodeSize {
			code := int(binary.LittleEndian.Uint16(codes[pos:]))
			if code >= tokens {
				return dst, fmt.Errorf("onpair: value %d has code %d outside the %d tokens", row, code, tokens)
			}
			start, end := int(bounds[code]), int(bounds[code+1])
			if end-start > rowEnd-w {
				return dst, fmt.Errorf("onpair: value %d decodes to more than %d bytes", row, p.decodedLen(row))
			}
			// One fixed-size copy for every token, which compiles to a few
			// wide loads and stores. It writes past the token, and the next
			// token or the slack after the output overwrites the extra bytes.
			*(*[onPairMaxTokenLength]byte)(buf[w:]) = *(*[onPairMaxTokenLength]byte)(dict[start:])
			w += end - start
		}
		if w != rowEnd {
			return dst, fmt.Errorf("onpair: value %d decodes to %d bytes, not %d", row, w-(rowEnd-p.decodedLen(row)), p.decodedLen(row))
		}
		offsets[row-first] = int32(w)
	}
	return buf[:w], nil
}

// Validate the dictionary and code IDs once, only when a filter needs them.
func (p *onPairPage) search() (*onpair.Searcher, error) {
	if p.searcher != nil {
		return p.searcher, nil
	}
	n := len(p.codes) / onPairCodeSize
	p.codes16 = slices.Grow(p.codes16[:0], n)[:n]
	copyUint16sLE(p.codes16, p.codes)
	archive := onpair.Archive{Dictionary: p.dict, TokenBoundaries: p.tokenBounds, CompressedData: p.codes16}
	searcher, err := archive.Searcher()
	if err != nil {
		return nil, fmt.Errorf("onpair: preparing search: %w", err)
	}
	p.searcher = searcher
	return searcher, nil
}

// valueCodes requires a row in [0, count) and a successful search initialization.
// parse checks each code offset against the length of the code stream.
func (p *onPairPage) valueCodes(row int) []uint16 {
	return p.codes16[p.codeOffsets[row]:p.codeOffsets[row+1]]
}

func (p *onPairPage) messageSize(row int) uint64 { return uint64(p.decodedLen(row)) }

// decodeSlack returns onPairMaxTokenLength, because appendValues copies a
// full token at a time, even at the end of the last value.
func (p *onPairPage) decodeSlack() int { return onPairMaxTokenLength }

func (p *onPairPage) decodeValue(dst []byte, row int) error {
	var end [1]int32
	_, err := p.appendValues(dst[:0], end[:], row, row+1)
	return err
}

// nativeLittleEndian reports whether the platform stores integers
// little-endian, so a copy of little-endian bytes fills integers directly.
var nativeLittleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

// copyUint16sLE fills dst from src, which holds len(dst) little-endian
// uint16 values.
func copyUint16sLE(dst []uint16, src []byte) {
	if nativeLittleEndian && len(dst) > 0 {
		// A byte copy avoids a loop of one load and store for each code.
		copy(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(dst))), 2*len(dst)), src)
		return
	}
	for i := range dst {
		dst[i] = binary.LittleEndian.Uint16(src[2*i:])
	}
}

// onPairDecoder decodes OnPair-encoded byte arrays. It decodes only the
// values that Decode asks for, and Skip moves past values without decoding
// them.
type onPairDecoder struct {
	encoded []byte
	page    onPairPage
	row     int // Index of the next value to read or skip.
}

var (
	_ selectiveDecoder = (*onPairDecoder)(nil)
	_ filterPreparer   = (*onPairDecoder)(nil)
	_ cursorDecoder    = (*onPairDecoder)(nil)
)

func newOnPairDecoder(encoded []byte) *onPairDecoder {
	return &onPairDecoder{encoded: encoded}
}

// PhysicalType returns [datasetmd.PHYSICAL_TYPE_BINARY].
func (dec *onPairDecoder) PhysicalType() datasetmd.PhysicalType {
	return datasetmd.PHYSICAL_TYPE_BINARY
}

// EncodingType returns [datasetmd.ENCODING_TYPE_ONPAIR].
func (dec *onPairDecoder) EncodingType() datasetmd.EncodingType {
	return datasetmd.ENCODING_TYPE_ONPAIR
}

// parse parses the page on first use, because Reset cannot return an error.
func (dec *onPairDecoder) parse() error {
	if len(dec.encoded) == 0 {
		return nil
	}
	if err := dec.page.parse(dec.encoded); err != nil {
		return err
	}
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
func (dec *onPairDecoder) Decode(alloc *memory.Allocator, count int) (columnar.Array, error) {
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
	total := int(page.valueOffsets[first+n] - page.valueOffsets[first])

	var (
		valuesBuf  = memory.NewBuffer[byte](alloc, total+onPairMaxTokenLength)
		offsetsBuf = memory.NewBuffer[int32](alloc, n+1)

		values  = valuesBuf.Data()[:total+onPairMaxTokenLength]
		offsets = offsetsBuf.Data()[:n+1]
	)
	offsets[0] = 0
	if _, err := page.appendValues(values[:0], offsets[1:], first, first+n); err != nil {
		return nil, err
	}

	dec.row += n

	arr := columnar.NewUTF8(values[:total], offsets, memory.Bitmap{})
	if n < count {
		return arr, io.EOF
	}
	return arr, nil
}

func (dec *onPairDecoder) decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection) (columnar.Array, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	return decodeSelectedMessages(output, scratch, presence, selected, dec.row, dec.page.count, &dec.page)
}

// Skip implements [valueDecoder]. It returns an error if the data is
// malformed.
func (dec *onPairDecoder) Skip(count int) (int, error) {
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

// Reset releases the page references and keeps the directory buffers for reuse.
func (dec *onPairDecoder) Reset(encoded []byte) {
	dec.encoded = encoded
	dec.row = 0
	dec.page.reset()
}

func (dec *onPairDecoder) valuePosition() int { return dec.row }

func (dec *onPairDecoder) setValuePosition(row int) { dec.row = row }

func (dec *onPairDecoder) prepareFilter(predicate valuePredicate) (preparedFilter, error) {
	literals := onPairLiterals(predicate)
	if len(literals) == 0 {
		return nil, nil
	}
	if err := dec.parse(); err != nil {
		return nil, err
	}
	if dec.page.count == 0 {
		// All-null pages have no dictionary. Use Keep on the nulls.
		return nil, nil
	}
	searcher, err := dec.page.search()
	if err != nil {
		return nil, err
	}
	filter := &onPairFilter{page: &dec.page}
	for _, literal := range literals {
		query, err := searcher.Contains(literal.Pattern)
		if err != nil {
			filter.release()
			return nil, fmt.Errorf("onpair: preparing substring search: %w", err)
		}
		filter.queries = append(filter.queries, onPairQuery{query: query, negate: literal.Negate})
	}
	return filter, nil
}

func onPairLiterals(predicate valuePredicate) []ContainsFilter {
	funcPredicate, ok := predicate.(*compiledFuncPredicate)
	if !ok {
		return nil
	}
	for _, literal := range funcPredicate.contains {
		// OnPair uses 16-bit search states. Use the decoded path for longer patterns.
		if len(literal.Pattern) > math.MaxUint16 {
			return nil
		}
	}
	return funcPredicate.contains
}

// supportsFilter reports whether predicate is a substring search that OnPair
// can run on token codes.
func (dec *onPairDecoder) supportsFilter(predicate valuePredicate) bool {
	return len(onPairLiterals(predicate)) != 0
}

// An onPairFilter evaluates a conjunction of substring searches on token codes.
// It owns query scratch from the page searcher until release.
type onPairFilter struct {
	page    *onPairPage
	queries []onPairQuery
}

func (filter *onPairFilter) release() {
	for _, query := range filter.queries {
		query.query.Release()
	}
	filter.queries = nil
}

func (filter *onPairFilter) matches(codes []uint16) bool {
	for _, query := range filter.queries {
		if query.query.Matches(codes) == query.negate {
			return false
		}
	}
	return true
}

func (filter *onPairFilter) eval(presence memory.Bitmap, valueRow int, rows filterRows, out *memory.Bitmap) (int64, error) {
	page := filter.page
	if err := rows.selected.checkValues(presence, valueRow, page.count); err != nil {
		return 0, fmt.Errorf("onpair: %w", err)
	}
	var size int64
	all := rows.selected.isAllRows()
	nullPasses := filter.matches(nil)
	out.Grow(presence.Len())
	for i := range presence.Len() {
		present := presence.Get(i)
		switch {
		case !all && !rows.selected.bits.Get(i):
			out.AppendUnsafe(false)
		case !present:
			out.AppendUnsafe(nullPasses)
		default:
			if rows.uncounted(i) {
				size += int64(page.decodedLen(valueRow))
			}
			out.AppendUnsafe(filter.matches(page.valueCodes(valueRow)))
		}
		if present {
			valueRow++
		}
	}
	return size, nil
}

type onPairQuery struct {
	query  *onpair.ContainsQuery
	negate bool
}
