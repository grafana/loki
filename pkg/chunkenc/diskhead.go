package chunkenc

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"slices"
	"sort"

	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

// A HeadStore is a BlockStore that also holds the entries of a chunk's
// unordered head off the heap, in an area of its own, such as a part of a
// memory-mapped file. A MemChunk whose store is a HeadStore keeps its head
// there (see SetBlockStore).
type HeadStore interface {
	BlockStore
	// GrowHead returns the head area with at least n bytes that the head may
	// write to, or an error if the store cannot hold them. The area keeps its
	// backing for as long as the chunk lives, so what the head wrote stays
	// where it was until ResetHead.
	GrowHead(n int) ([]byte, error)
	// ResetHead tells the store that the head's entries were cut into a
	// block, so it may drop the area's contents. The head calls GrowHead
	// again before it writes to the area.
	ResetHead()
}

// errHeadFull means a diskHeadBlock's store cannot hold the next entry, so
// the chunk moves its head to the heap.
var errHeadFull = errors.New("the head store cannot hold the entry")

// A diskEntry locates an entry of a diskHeadBlock in its area.
type diskEntry struct {
	ts     int64
	off, n uint32
}

// A diskHeadBlock is an unordered head block whose entries are in a
// HeadStore's area instead of the heap, which keeps only 16 bytes per entry.
// Each entry is in the area in the encoding of a block, as
// unorderedHeadBlock.Serialise writes it, so a head whose entries arrived in
// order is cut by compressing the area as it is. It behaves exactly as an
// unorderedHeadBlock of its format: it drops the same duplicates, counts the
// same sizes and bounds, and serializes and checkpoints to the same bytes.
type diskHeadBlock struct {
	format     HeadBlockFmt
	symbolizer *symbolizer
	store      HeadStore

	// area is the store's head area, or nil until the next append asks for
	// it, and used the bytes of it that the entries take.
	area []byte
	used int
	// idx locates the entries, by timestamp, and in append order for equal
	// timestamps, as the range tree of an unorderedHeadBlock iterates them.
	idx []diskEntry
	// ordered means every entry was appended after the others, and inside
	// the timestamps that iteration covers, so the area holds the entries
	// in the order that serializing them writes.
	ordered bool

	lines      int   // number of entries
	size       int   // size of uncompressed bytes.
	mint, maxt int64 // upper and lower bounds
}

var _ HeadBlock = (*diskHeadBlock)(nil)

func newDiskHeadBlock(format HeadBlockFmt, symbolizer *symbolizer, store HeadStore) *diskHeadBlock {
	return &diskHeadBlock{format: format, symbolizer: symbolizer, store: store, ordered: true}
}

// diskHeadFrom returns a diskHeadBlock in store with the entries and the
// counters of h, an unorderedHeadBlock, such as one restored from a
// checkpoint, or nil if store cannot hold them.
func diskHeadFrom(h *unorderedHeadBlock, store HeadStore) *diskHeadBlock {
	d := newDiskHeadBlock(h.format, h.symbolizer, store)
	var err error
	for _, e := range h.rt.Query(interval{mint: math.MinInt64, maxt: math.MaxInt64}) {
		es := e.(*nsEntries)
		for _, ne := range es.entries {
			if err = d.add(es.ts, ne.line, ne.structuredMetadataSymbols, len(ne.structuredMetadataSymbols)); err != nil {
				// The head stays on the heap, so the store frees what it
				// held for it.
				store.ResetHead()
				return nil
			}
		}
	}
	d.lines, d.size, d.mint, d.maxt = h.lines, h.size, h.mint, h.maxt
	return d
}

func (hb *diskHeadBlock) Format() HeadBlockFmt { return hb.format }

// IsEmpty implements HeadBlock, as unorderedHeadBlock.IsEmpty.
func (hb *diskHeadBlock) IsEmpty() bool { return hb.lines == 0 }

func (hb *diskHeadBlock) Bounds() (int64, int64) { return hb.mint, hb.maxt }

func (hb *diskHeadBlock) Entries() int { return hb.lines }

func (hb *diskHeadBlock) UncompressedSize() int { return hb.size }

// Reset implements HeadBlock. The store may drop the area's contents.
func (hb *diskHeadBlock) Reset() {
	hb.area, hb.used, hb.idx, hb.ordered = nil, 0, hb.idx[:0], true
	hb.lines, hb.size, hb.mint, hb.maxt = 0, 0, 0, 0
	hb.store.ResetHead()
}

// Append implements HeadBlock, as unorderedHeadBlock.Append. It returns
// errHeadFull, having changed nothing, if the store cannot hold the entry.
func (hb *diskHeadBlock) Append(ts int64, line string, structuredMetadata labels.Labels) (bool, error) {
	if hb.format < UnorderedWithStructuredMetadataHeadBlockFmt {
		// structuredMetadata must be ignored for the previous head block formats
		structuredMetadata = labels.EmptyLabels()
	}
	if err := hb.grow(maxDiskEntrySize(hb.format, len(line), structuredMetadata.Len())); err != nil {
		return false, err
	}
	symbols, err := hb.symbolizer.Add(structuredMetadata)
	if err != nil {
		return false, err
	}
	if err := hb.add(ts, line, symbols, structuredMetadata.Len()); err != nil {
		if errors.Is(err, errDuplicate) {
			return true, nil
		}
		return false, err
	}
	// Update hb metdata
	if hb.lines == 0 || hb.mint > ts {
		hb.mint = ts
	}
	if hb.maxt < ts {
		hb.maxt = ts
	}
	hb.size += len(line)
	hb.size += structuredMetadata.Len() * 2 * 4 // 4 bytes per label and value pair as structuredMetadataSymbols
	hb.lines++
	return false, nil
}

// errDuplicate means add found an equal entry, and dropped the new one.
var errDuplicate = errors.New("a duplicate entry")

// add encodes an entry at the end of the area, which grow made room for, and
// indexes it, unless an entry with the same timestamp has the same bytes,
// which is the same line and structured metadata: then it returns
// errDuplicate. pairs bounds the entry's size, as grow did.
func (hb *diskHeadBlock) add(ts int64, line string, symbols symbols, pairs int) error {
	if err := hb.grow(maxDiskEntrySize(hb.format, len(line), pairs)); err != nil {
		return err
	}
	e := hb.area[hb.used:hb.used]
	e = binary.AppendVarint(e, ts)
	e = binary.AppendUvarint(e, uint64(len(line)))
	e = append(e, line...)
	if hb.format >= UnorderedWithStructuredMetadataHeadBlockFmt {
		section := uvarintSize(uint64(len(symbols)))
		for _, s := range symbols {
			section += uvarintSize(uint64(s.Name)) + uvarintSize(uint64(s.Value))
		}
		e = binary.AppendUvarint(e, uint64(section))
		e = binary.AppendUvarint(e, uint64(len(symbols)))
		for _, s := range symbols {
			e = binary.AppendUvarint(e, uint64(s.Name))
			e = binary.AppendUvarint(e, uint64(s.Value))
		}
	}

	// The position after every entry with the same timestamp, as the range
	// tree appends an entry to those of its timestamp.
	n := len(hb.idx)
	pos, same := n, n
	switch {
	case n == 0 || ts > hb.idx[n-1].ts:
	case ts == hb.idx[n-1].ts:
		for same > 0 && hb.idx[same-1].ts == ts {
			same--
		}
	default:
		pos = sort.Search(n, func(i int) bool { return hb.idx[i].ts > ts })
		same = sort.Search(pos, func(i int) bool { return hb.idx[i].ts >= ts })
	}
	for _, d := range hb.idx[same:pos] {
		if bytes.Equal(hb.area[d.off:d.off+d.n], e) {
			return errDuplicate
		}
	}
	hb.idx = slices.Insert(hb.idx, pos, diskEntry{ts: ts, off: uint32(hb.used), n: uint32(len(e))})
	hb.used += len(e)
	if pos != n || ts < 0 || ts == math.MaxInt64 {
		hb.ordered = false
	}
	return nil
}

// grow makes room in the area for n more bytes.
func (hb *diskHeadBlock) grow(n int) error {
	need := hb.used + n
	if need <= len(hb.area) {
		return nil
	}
	if uint64(need) > math.MaxUint32 {
		return errHeadFull
	}
	area, err := hb.store.GrowHead(need)
	if err != nil || len(area) < need {
		return errHeadFull
	}
	hb.area = area
	return nil
}

// maxDiskEntrySize bounds the bytes of an entry with a line of lineLen bytes
// and pairs pairs of structured metadata in a head of format.
func maxDiskEntrySize(format HeadBlockFmt, lineLen, pairs int) int {
	n := 2*binary.MaxVarintLen64 + lineLen
	if format >= UnorderedWithStructuredMetadataHeadBlockFmt {
		n += 2*binary.MaxVarintLen64 + pairs*2*binary.MaxVarintLen32
	}
	return n
}

func uvarintSize(x uint64) int {
	n := 1
	for x >= 0x80 {
		x >>= 7
		n++
	}
	return n
}

// forEntries calls fn with the bytes of every entry, in the order of the
// range tree's iteration over the timestamps that unorderedHeadBlock
// iterates when it serializes or checkpoints: none if the head is empty, and
// only those from 0 to math.MaxInt64 - 1.
func (hb *diskHeadBlock) forEntries(fn func(e []byte)) {
	if hb.IsEmpty() {
		return
	}
	for _, d := range hb.idx {
		if d.ts < 0 || d.ts == math.MaxInt64 {
			continue
		}
		fn(hb.area[d.off : d.off+d.n])
	}
}

// Serialise implements HeadBlock: it writes the same compressed block as
// unorderedHeadBlock.Serialise, from the same uncompressed entries, in one
// write as it does.
func (hb *diskHeadBlock) Serialise(pool compression.WriterPool) ([]byte, error) {
	outBuf := &bytes.Buffer{}
	compressedWriter := pool.GetWriter(outBuf)
	defer pool.PutWriter(compressedWriter)

	var in []byte
	switch {
	case hb.IsEmpty():
	case hb.ordered:
		in = hb.area[:hb.used]
	default:
		inBuf := serializeBytesBufferPool.Get().(*bytes.Buffer)
		defer func() {
			inBuf.Reset()
			serializeBytesBufferPool.Put(inBuf)
		}()
		hb.forEntries(func(e []byte) { inBuf.Write(e) })
		in = inBuf.Bytes()
	}
	if _, err := compressedWriter.Write(in); err != nil {
		return nil, errors.Wrap(err, "appending entry")
	}
	if err := compressedWriter.Close(); err != nil {
		return nil, errors.Wrap(err, "flushing pending compress buffer")
	}
	return outBuf.Bytes(), nil
}

// CheckpointSize implements HeadBlock, as unorderedHeadBlock.CheckpointSize.
func (hb *diskHeadBlock) CheckpointSize() int {
	size := 1                                                          // version
	size += binary.MaxVarintLen32 * 2                                  // total entries + total size
	size += binary.MaxVarintLen64 * 2                                  // mint,maxt
	size += (binary.MaxVarintLen64 + binary.MaxVarintLen32) * hb.lines // ts + len of log line.
	if hb.format >= UnorderedWithStructuredMetadataHeadBlockFmt {
		// number of labels of structured metadata stored for each log entry
		size += binary.MaxVarintLen32 * hb.lines
	}
	size += hb.size // uncompressed bytes of lines
	return size
}

// CheckpointBytes implements HeadBlock.
func (hb *diskHeadBlock) CheckpointBytes(b []byte) ([]byte, error) {
	buf := bytes.NewBuffer(b[:0])
	err := hb.CheckpointTo(buf)
	return buf.Bytes(), err
}

// CheckpointTo implements HeadBlock: it writes the same bytes as
// unorderedHeadBlock.CheckpointTo. An entry there is its encoding in the area
// without the length of its structured metadata section.
func (hb *diskHeadBlock) CheckpointTo(w io.Writer) error {
	var hdr [1 + binary.MaxVarintLen64]byte
	hdr[0] = byte(hb.Format())
	n := 1 + binary.PutUvarint(hdr[1:], uint64(hb.lines))
	if _, err := w.Write(hdr[:n]); err != nil {
		return errors.Wrap(err, "write headBlock metas")
	}
	var err error
	hb.forEntries(func(e []byte) {
		if err != nil {
			return
		}
		if hb.format < UnorderedWithStructuredMetadataHeadBlockFmt {
			_, err = w.Write(e)
			return
		}
		// The section length follows the timestamp, the line's length and
		// the line.
		_, k := binary.Varint(e)
		lineLen, l := binary.Uvarint(e[k:])
		k += l + int(lineLen)
		_, l = binary.Uvarint(e[k:])
		if _, err = w.Write(e[:k]); err == nil {
			_, err = w.Write(e[k+l:])
		}
	})
	return errors.Wrap(err, "write headBlock entry")
}

// LoadBytes implements HeadBlock, as unorderedHeadBlock.LoadBytes.
func (hb *diskHeadBlock) LoadBytes(b []byte) error {
	h := newUnorderedHeadBlock(hb.format, hb.symbolizer)
	if err := h.LoadBytes(b); err != nil {
		return err
	}
	hb.Reset()
	d := diskHeadFrom(h, hb.store)
	if d == nil {
		return errHeadFull
	}
	*hb = *d
	return nil
}

// toHeap returns an unorderedHeadBlock with the entries and the counters of
// hb, which reads nothing from hb's area afterwards.
func (hb *diskHeadBlock) toHeap() *unorderedHeadBlock {
	h := newUnorderedHeadBlock(hb.format, hb.symbolizer)
	var cur *nsEntries
	for _, d := range hb.idx {
		line, symbols := hb.decode(hb.area[d.off : d.off+d.n])
		if cur == nil || cur.ts != d.ts {
			cur = &nsEntries{ts: d.ts}
			h.rt.Add(cur)
		}
		cur.entries = append(cur.entries, nsEntry{line: line, structuredMetadataSymbols: symbols})
	}
	h.lines, h.size, h.mint, h.maxt = hb.lines, hb.size, hb.mint, hb.maxt
	return h
}

// decode returns the line and the structured metadata symbols of an entry, a
// copy of its bytes in the area.
func (hb *diskHeadBlock) decode(e []byte) (string, symbols) {
	_, k := binary.Varint(e)
	lineLen, l := binary.Uvarint(e[k:])
	k += l
	line := string(e[k : k+int(lineLen)])
	k += int(lineLen)
	if hb.format < UnorderedWithStructuredMetadataHeadBlockFmt {
		return line, nil
	}
	_, l = binary.Uvarint(e[k:])
	k += l
	pairs, l := binary.Uvarint(e[k:])
	k += l
	if pairs == 0 {
		return line, nil
	}
	syms := make(symbols, pairs)
	for i := range syms {
		name, l := binary.Uvarint(e[k:])
		k += l
		value, l := binary.Uvarint(e[k:])
		k += l
		syms[i] = symbol{Name: uint32(name), Value: uint32(value)}
	}
	return line, syms
}

// Convert implements HeadBlock.
func (hb *diskHeadBlock) Convert(version HeadBlockFmt, symbolizer *symbolizer) (HeadBlock, error) {
	if hb.format == version {
		return hb, nil
	}
	return hb.toHeap().Convert(version, symbolizer)
}

// Iterator implements HeadBlock. Queries never read a chunk that is being
// built, so it reads the entries through an unorderedHeadBlock.
func (hb *diskHeadBlock) Iterator(ctx context.Context, direction logproto.Direction, mint, maxt int64, pipeline log.StreamPipeline) iter.EntryIterator {
	return hb.toHeap().Iterator(ctx, direction, mint, maxt, pipeline)
}

// SampleIterator implements HeadBlock, as Iterator.
func (hb *diskHeadBlock) SampleIterator(ctx context.Context, mint, maxt int64, extractor log.StreamSampleExtractor) iter.SampleIterator {
	return hb.toHeap().SampleIterator(ctx, mint, maxt, extractor)
}
