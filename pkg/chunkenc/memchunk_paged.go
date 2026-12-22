package chunkenc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
)

// This is a mutable-ingestion checkpoint envelope, never a storage object.
// Legacy v1-v4 checkpoints retain their existing bytes and decoder.
var pagedCheckpointMagic = []byte{'L', 'K', 'P', 'C', 5, 0, 0, 1}

func (c *MemChunk) cutPaged() error {
	if c.head.IsEmpty() {
		return nil
	}
	head, ok := c.head.(*unorderedHeadBlock)
	if !ok {
		return fmt.Errorf("v5 requires an unordered metadata head")
	}
	entries := make([]logproto.Entry, 0, head.Entries())
	err := head.forEntries(context.Background(), logproto.FORWARD, math.MinInt64, math.MaxInt64,
		func(_ *stats.Context, ts int64, line string, syms symbols) error {
			e := logproto.Entry{Timestamp: time.Unix(0, ts), Line: line}
			for _, sym := range syms {
				e.StructuredMetadata = append(e.StructuredMetadata, logproto.LabelAdapter{Name: c.symbolizer.lookup(sym.Name), Value: c.symbolizer.lookup(sym.Value)})
			}
			entries = append(entries, e)
			return nil
		})
	if err != nil {
		return err
	}
	if len(entries) != head.Entries() {
		return fmt.Errorf("v5 head entry count mismatch")
	}
	if err = c.paged.AddBlock(entries); err != nil {
		return err
	}
	c.head.Reset()
	c.pagedClosed = nil
	return nil
}

func (c *MemChunk) closePaged() error {
	if c.pagedClosed != nil && c.head.IsEmpty() {
		return nil
	}
	if err := c.cutPaged(); err != nil {
		return err
	}
	if c.paged.Size() == 0 {
		return nil
	}
	bounds := c.paged.BlockBounds()
	overlaps := false
	for i := 1; i < len(bounds); i++ {
		if bounds[i][0] < bounds[i-1][1] {
			overlaps = true
			break
		}
	}
	if overlaps {
		// Match the mature close-time reorder, including reappend deduplication.
		// This exceptional path decodes native v5 only, never intermediate v4.
		snapshot, err := c.paged.Snapshot()
		if err != nil {
			return err
		}
		entries, err := snapshot.rawEntries()
		if err != nil {
			return err
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.Before(entries[j].Timestamp) })
		rebuilt := NewMemChunk(ChunkFormatV5, c.encoding, c.headFmt, c.blockSize, c.targetSize)
		for i := range entries {
			if _, err := rebuilt.Append(&entries[i]); err != nil {
				return err
			}
		}
		if err := rebuilt.Close(); err != nil {
			return err
		}
		*c = *rebuilt
		return nil
	}
	var err error
	c.pagedClosed, err = c.paged.Snapshot()
	return err
}

// writePagedTo only assembles sections encoded at cuts/Close. It never encodes
// or decodes a body, and does not build a second compressed representation.
func (c *MemChunk) writePagedTo(w io.Writer) (int64, error) {
	if c.pagedClosed == nil || !c.head.IsEmpty() {
		return 0, fmt.Errorf("v5 chunk must be closed before storage serialization")
	}
	return c.pagedClosed.WriteTo(w)
}

func (c *MemChunk) pendingPagedSymbolBytes() int {
	return max(0, c.symbolizer.UncompressedSize()-c.paged.DictionaryBytes())
}

func (c *MemChunk) pagedBytesSize() int {
	if c.pagedClosed != nil {
		return c.pagedClosed.CompressedSize()
	}
	return c.paged.CompressedSize() + c.pendingPagedSymbolBytes()
}

func (c *MemChunk) pagedBounds() (time.Time, time.Time) {
	if c.paged.Size() == 0 {
		a, b := c.head.Bounds()
		return time.Unix(0, a), time.Unix(0, b)
	}
	a, b := c.paged.Bounds()
	if !c.head.IsEmpty() {
		x, y := c.head.Bounds()
		if x < a.UnixNano() {
			a = time.Unix(0, x)
		}
		if y > b.UnixNano() {
			b = time.Unix(0, y)
		}
	}
	return a, b
}

// BlocksAreOrdered allows storage iterators to merge overlapping native pages.
func (c *MemChunk) BlocksAreOrdered() bool {
	if c.format != ChunkFormatV5 || c.paged.Size() == 0 {
		return true
	}
	snapshot, err := c.paged.Snapshot()
	return err == nil && snapshot.BlocksAreOrdered()
}

func (c *MemChunk) pagedIterator(ctx context.Context, from, through time.Time, direction logproto.Direction, pipeline log.StreamPipeline) (iter.EntryIterator, error) {
	var its []iter.EntryIterator
	if c.paged.Size() > 0 {
		snapshot, err := c.paged.Snapshot()
		if err != nil {
			return nil, err
		}
		it, err := snapshot.Iterator(ctx, from, through, direction, pipeline)
		if err != nil {
			return nil, err
		}
		its = append(its, it)
	}
	if !c.head.IsEmpty() {
		its = append(its, c.head.Iterator(ctx, direction, from.UnixNano(), through.UnixNano(), pipeline))
	}
	return iter.NewTimeRangedIterator(iter.NewSortEntryIterator(its, direction), from, through), nil
}

type pagedSampleError struct {
	iter.SampleIterator
	err error
}

func (i *pagedSampleError) Err() error { return i.err }

func (c *MemChunk) pagedSampleIterator(ctx context.Context, from, through time.Time, extractor log.StreamSampleExtractor) iter.SampleIterator {
	if extractor == nil {
		return iter.NoopSampleIterator
	}
	var its []iter.SampleIterator
	if c.paged.Size() > 0 {
		snapshot, err := c.paged.Snapshot()
		if err != nil {
			return &pagedSampleError{SampleIterator: iter.NoopSampleIterator, err: err}
		}
		its = append(its, snapshot.SampleIterator(ctx, from, through, extractor))
	}
	if !c.head.IsEmpty() {
		its = append(its, c.head.SampleIterator(ctx, from.UnixNano(), through.UnixNano(), extractor))
	}
	return iter.NewTimeRangedSampleIterator(iter.NewTimestampFirstSortSampleIterator(its), from.UnixNano(), through.UnixNano())
}

func (c *MemChunk) pagedCheckpointTo(chk, head io.Writer) error {
	if err := c.head.CheckpointTo(head); err != nil {
		return err
	}
	var symbolsBuf bytes.Buffer
	if _, _, err := c.symbolizer.CheckpointTo(&symbolsBuf); err != nil {
		return err
	}
	var snapshot *PagedChunk
	var nativeSize int
	if c.paged.Size() > 0 {
		var err error
		snapshot, err = c.paged.Snapshot()
		if err != nil {
			return err
		}
		nativeSize = snapshot.CompressedSize()
	}
	header := append([]byte(nil), pagedCheckpointMagic...)
	header = append(header, byte(c.encoding))
	header = binary.LittleEndian.AppendUint64(header, uint64(nativeSize))
	header = binary.LittleEndian.AppendUint64(header, uint64(symbolsBuf.Len()))
	crc := crc32.New(castagnoliTable)
	w := io.MultiWriter(chk, crc)
	if _, err := w.Write(header); err != nil {
		return err
	}
	if snapshot != nil {
		if _, err := snapshot.WriteTo(w); err != nil {
			return err
		}
	}
	if _, err := w.Write(symbolsBuf.Bytes()); err != nil {
		return err
	}
	_, err := chk.Write(binary.LittleEndian.AppendUint32(nil, crc.Sum32()))
	return err
}

func memchunkFromPagedCheckpoint(chk, head []byte, blockSize, targetSize int) (*MemChunk, error) {
	const header = 25
	if len(chk) < header+4 {
		return nil, fmt.Errorf("truncated v5 checkpoint")
	}
	if crc32.Checksum(chk[:len(chk)-4], castagnoliTable) != binary.LittleEndian.Uint32(chk[len(chk)-4:]) {
		return nil, ErrInvalidChecksum
	}
	codec := compression.Codec(chk[8])
	if !codec.IsSupported() {
		return nil, fmt.Errorf("invalid v5 checkpoint codec")
	}
	nativeLen, symbolLen := binary.LittleEndian.Uint64(chk[9:17]), binary.LittleEndian.Uint64(chk[17:25])
	remaining := uint64(len(chk) - header - 4)
	if nativeLen > remaining || symbolLen != remaining-nativeLen {
		return nil, fmt.Errorf("invalid v5 checkpoint lengths")
	}
	end := header + int(nativeLen)
	rawSymbols := chk[end : len(chk)-4]
	// Validate the table before using the legacy checkpoint table constructor.
	d := decbuf{b: rawSymbols}
	count := d.uvarint()
	if count > len(rawSymbols) {
		return nil, fmt.Errorf("invalid checkpoint symbol count")
	}
	for i := 0; i < count; i++ {
		d.bytes(d.uvarint())
	}
	if d.err() != nil || len(d.b) != 0 {
		return nil, fmt.Errorf("invalid checkpoint symbols")
	}
	symbols := symbolizerFromCheckpoint(rawSymbols)
	c := newMemChunkWithSymbolizer(ChunkFormatV5, codec, UnorderedWithStructuredMetadataHeadBlockFmt, blockSize, targetSize, symbols)
	if nativeLen > 0 {
		snapshot, err := OpenPagedChunk(bytes.Clone(chk[header:end]))
		if err != nil {
			return nil, err
		}
		if snapshot.Encoding() != codec {
			return nil, fmt.Errorf("checkpoint encoding mismatch")
		}
		c.paged, err = RestorePagedBuilder(snapshot)
		if err != nil {
			return nil, err
		}
	}
	h, err := headFromCheckpoint(head, UnorderedWithStructuredMetadataHeadBlockFmt, symbols, true)
	if err != nil {
		return nil, err
	}
	c.head = h
	c.headFmt = h.Format()

	return c, nil
}
