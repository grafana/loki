package chunkenc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/prometheus/otlptranslator"
	"github.com/prometheus/prometheus/model/labels"
	bufferpool "github.com/prometheus/prometheus/util/pool"
)

const (
	pcPageRows                  = 1024 // Original v5 page limit; retained when reading that layout.
	pcFlagVariablePageRows byte = 1
	// The mandatory identity column stores eight bytes per row, bounded by the
	// same maximum uncompressed section size as every other column.
	pcMaxPageRows = maxLineLength / 8
)
const (
	pcCore = iota
	pcIdentity
	pcMetadata
	pcBody
	pcDictionary
)

var pcCRC = crc32.MakeTable(crc32.Castagnoli)

// ProjectionPlan is supplied only after conservative query demand analysis.
// Missing context defaults to body+metadata. NeedLength preserves BytesExtractor's
// actual len(line) behavior with a reusable zero slice when the line is unread.
type ProjectionPlan struct{ NeedBody, NeedLength, NeedMetadata bool }
type pcPlanKey struct{}

// ContextWithProjectionPlan carries a conservatively derived field demand to a chunk reader.
func ContextWithProjectionPlan(ctx context.Context, p ProjectionPlan) context.Context {
	return context.WithValue(ctx, pcPlanKey{}, p)
}
func pcPlan(ctx context.Context) ProjectionPlan {
	if p, ok := ctx.Value(pcPlanKey{}).(ProjectionPlan); ok {
		return p
	}
	return ProjectionPlan{NeedBody: true, NeedMetadata: true}
}

// IsPagedChunk recognizes the standard Loki magic and the version-5 wire discriminator.
func IsPagedChunk(b []byte) bool {
	return len(b) >= 5 && binary.BigEndian.Uint32(b[:4]) == magicNumber && b[4] == ChunkFormatV5
}

type pcRef struct{ ID, Off, Len int }
type pcUnit struct {
	Start, N               int
	Min, Max               int64
	Refs                   [3]pcRef
	Body, BodyOff, BodyLen int
	raw                    [3][]byte
}
type pcSection struct{ Kind, Offset, Length, RawLength int }
type pcEncodedSection struct {
	Kind, RawLength int
	Checksum        uint32
	Data            []byte
}
type pcPage struct {
	First, End, N, Offset int
	Min, Max              int64
}

// PagedDecodeStats counts section bytes materialized by all readers of this chunk.
type PagedDecodeStats struct{ CoreBytes, IdentityBytes, MetadataBytes, BodyBytes, DictionaryBytes int64 }

// Small buffers use Loki's existing line-buffer pool. Larger section buffers
// use the same bucketed-pool implementation with a bounded retained size.
// Buffers above 1MiB remain supported but are discarded when returned.
var pcLargeBuffers = bufferpool.New(16<<10, 1<<20, 2, func(n int) any { return make([]byte, 0, n) })

type pcBufferPool interface {
	Get(int) []byte
	Put([]byte)
}

type pcProductionBuffers struct{}

func (pcProductionBuffers) Get(n int) []byte {
	if n <= 8<<10 {
		return BytesBufferPool.Get(n).([]byte)
	}
	return pcLargeBuffers.Get(n).([]byte)
}

func (pcProductionBuffers) Put(b []byte) {
	if b == nil {
		return
	}
	if cap(b) <= 8<<10 {
		BytesBufferPool.Put(b)
	} else {
		pcLargeBuffers.Put(b)
	}
}

// pcResize preserves exclusive ownership: when it grows, the previous buffer is
// returned and the caller becomes owner of the returned replacement.
func pcResize(pool pcBufferPool, b []byte, n int) []byte {
	if cap(b) >= n {
		return b[:n]
	}
	pool.Put(b)
	return pool.Get(n)[:n]
}

// PagedChunk is an immutable paged chunk with independent body and metadata sections.
type PagedChunk struct {
	data                  []byte
	native                []pcEncodedSection
	nativeDirectory       []byte
	nativeSize            int
	serializeOnce         sync.Once
	ordered               bool
	codec                 compression.Codec
	flags                 byte
	sections              []pcSection
	units                 []pcUnit
	pages                 []pcPage
	dictionaryID          int
	entries, uncompressed int
	min, max              int64
	dictOnce              sync.Once
	dict                  []string
	dictErr               error
	namesMu               sync.RWMutex
	names                 map[uint64]string
	buffers               pcBufferPool // Immutable after construction; test-injectable before use.
	decoded               [5]atomic.Int64
}

var _ Chunk = (*PagedChunk)(nil)

func pcU(b []byte, n int) []byte   { return binary.AppendUvarint(b, uint64(n)) }
func pcV(b []byte, n int64) []byte { return binary.AppendVarint(b, n) }

type pcDecoder struct {
	b   []byte
	pos int
	err error
}

// Metadata counts and symbol IDs commonly fit in one byte. Avoid the general
// varint loop for these values, retaining the validated slow path for larger
// values, truncation, overflow and sticky decoder errors.
func (d *pcDecoder) u() int {
	if d.err == nil && d.pos < len(d.b) && d.b[d.pos] < 0x80 {
		v := d.b[d.pos]
		d.pos++
		return int(v)
	}
	return d.uSlow()
}

func (d *pcDecoder) uSlow() int {
	if d.err != nil {
		return 0
	}
	if d.pos >= len(d.b) {
		d.err = io.ErrUnexpectedEOF
		return 0
	}
	v, n := binary.Uvarint(d.b[d.pos:])
	if n <= 0 || v > uint64(^uint(0)>>1) {
		d.err = fmt.Errorf("bad unsigned varint")
		return 0
	}
	d.pos += n
	return int(v)
}
func (d *pcDecoder) v() int64 {
	if d.err == nil && d.pos < len(d.b) && d.b[d.pos] < 0x80 {
		b := d.b[d.pos]
		d.pos++
		v := int64(b >> 1)
		if b&1 != 0 {
			v = ^v
		}
		return v
	}
	return d.vSlow()
}

func (d *pcDecoder) vSlow() int64 {
	if d.err != nil {
		return 0
	}
	if d.pos >= len(d.b) {
		d.err = io.ErrUnexpectedEOF
		return 0
	}
	v, n := binary.Varint(d.b[d.pos:])
	if n <= 0 {
		d.err = fmt.Errorf("bad signed varint")
		return 0
	}
	d.pos += n
	return v
}
func (d *pcDecoder) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || n > len(d.b)-d.pos {
		d.err = io.ErrUnexpectedEOF
		return nil
	}
	b := d.b[d.pos : d.pos+n]
	d.pos += n
	return b
}
func pcCompress(c compression.Codec, b []byte) ([]byte, error) {
	var out bytes.Buffer
	p := compression.GetWriterPool(c)
	w := p.GetWriter(&out)
	_, err := w.Write(b)
	if err == nil {
		err = w.Close()
	}
	p.PutWriter(w)
	return out.Bytes(), err
}

// OpenPagedChunk validates and opens an immutable version-5 chunk. The caller must keep b immutable.
func OpenPagedChunk(b []byte) (*PagedChunk, error) {
	if !IsPagedChunk(b) || len(b) < 29 || b[5] & ^pcFlagVariablePageRows != 0 || b[6] != 0 || b[7] != 0 {
		return nil, fmt.Errorf("invalid paged header")
	}
	off64, n64 := binary.LittleEndian.Uint64(b[9:17]), binary.LittleEndian.Uint64(b[17:25])
	if off64 < 25 || off64 > uint64(len(b)-4) || n64 > uint64(len(b)-4)-off64 || off64+n64+4 != uint64(len(b)) {
		return nil, fmt.Errorf("invalid paged directory bounds")
	}
	off, n := int(off64), int(n64)
	dir := b[off : off+n]
	if crc32.Checksum(dir, pcCRC) != binary.LittleEndian.Uint32(b[off+n:]) {
		return nil, fmt.Errorf("paged directory CRC")
	}
	c := &PagedChunk{data: b, codec: compression.Codec(b[8]), flags: b[5], names: map[uint64]string{}, buffers: pcProductionBuffers{}}
	if !c.codec.IsSupported() {
		return nil, fmt.Errorf("unsupported paged codec")
	}
	d := pcDecoder{b: dir}
	c.entries = d.u()
	c.uncompressed = d.u()
	count := d.u()
	if count > len(dir)/4 || count < 1 {
		return nil, fmt.Errorf("invalid section count")
	}
	c.sections = make([]pcSection, count)
	for i := range c.sections {
		s := pcSection{Kind: d.u(), Offset: d.u(), Length: d.u(), RawLength: d.u()}
		if s.Kind < 0 || s.Kind > pcDictionary || s.Offset < 25 || s.Offset > off-4 || s.Length > off-s.Offset-4 || s.RawLength < 0 {
			return nil, fmt.Errorf("invalid section bounds")
		}
		c.sections[i] = s
	}
	count = d.u()
	if count > len(dir) || count < 1 {
		return nil, fmt.Errorf("invalid unit count")
	}
	c.units = make([]pcUnit, count)
	rows := 0
	for i := range c.units {
		u := pcUnit{Start: d.u(), N: d.u(), Min: d.v(), Max: d.v(), Body: d.u(), BodyOff: d.u(), BodyLen: d.u()}
		if u.Start != rows || u.N <= 0 || u.N > c.pageRowLimit() || u.N > c.entries-rows || u.Min > u.Max || u.Body < 0 || u.Body >= len(c.sections) {
			return nil, fmt.Errorf("invalid unit")
		}
		rows += u.N
		bs := c.sections[u.Body]
		if bs.Kind != pcBody || u.BodyOff > bs.RawLength || u.BodyLen > bs.RawLength-u.BodyOff {
			return nil, fmt.Errorf("invalid body span")
		}
		for k := range u.Refs {
			r := pcRef{ID: d.u(), Off: d.u(), Len: d.u()}
			if r.ID < 0 || r.ID >= len(c.sections) {
				return nil, fmt.Errorf("invalid section reference")
			}
			s := c.sections[r.ID]
			if s.Kind != k || r.Off > s.RawLength || r.Len > s.RawLength-r.Off {
				return nil, fmt.Errorf("invalid raw span")
			}
			u.Refs[k] = r
		}
		c.units[i] = u
	}
	c.dictionaryID = d.u()
	if d.err != nil {
		return nil, d.err
	}
	if d.pos != len(dir) || rows != c.entries || c.dictionaryID >= len(c.sections) || c.sections[c.dictionaryID].Kind != pcDictionary {
		return nil, fmt.Errorf("invalid paged directory")
	}
	if err := c.validateDirectory(off); err != nil {
		return nil, err
	}
	c.initializePages()
	return c, nil
}

// decodeInto always returns the caller-owned buffer, including on error. The
// caller must retain that returned ownership until its single matching Put.
func (c *PagedChunk) decodeInto(id int, dst []byte) ([]byte, error) {
	s := c.sections[id]
	b, checksum := c.sectionBytes(id)
	if crc32.Checksum(b, pcCRC) != checksum {
		return dst, fmt.Errorf("paged section CRC")
	}
	pool := compression.GetReaderPool(c.codec)
	r, err := pool.GetReader(bytes.NewReader(b))
	if err != nil {
		return dst, err
	}
	defer pool.PutReader(r)
	out := pcResize(c.buffers, dst, s.RawLength)
	_, err = io.ReadFull(r, out)
	if err != nil {
		return out, err
	}
	var extra [1]byte
	if n, e := r.Read(extra[:]); n != 0 || e != io.EOF {
		if e == nil {
			e = fmt.Errorf("trailing decoded section bytes")
		}
		return out, e
	}
	c.decoded[s.Kind].Add(int64(len(out)))
	return out, nil
}
func (c *PagedChunk) dictionary() ([]string, error) { return c.dictionaryWithStats(nil) }
func (c *PagedChunk) dictionaryWithStats(st *stats.Context) ([]string, error) {
	c.dictOnce.Do(func() {
		b, err := c.decodeInto(c.dictionaryID, nil)
		if err == nil && st != nil {
			st.AddCompressedBytes(int64(c.sections[c.dictionaryID].Length))
		}
		defer c.buffers.Put(b)
		if err != nil {
			c.dictErr = err
			return
		}
		// One immutable owned copy keeps dictionary slices valid after the
		// decompression buffer returns to its pool, without allocating each symbol.
		owned := string(b)
		d := pcDecoder{b: b}
		n := d.u()
		if n > len(b) {
			c.dictErr = fmt.Errorf("invalid dictionary count")
			return
		}
		c.dict = make([]string, n)
		for i := range c.dict {
			size := d.u()
			start := d.pos
			d.take(size)
			if d.err == nil {
				c.dict[i] = owned[start:d.pos]
			}
		}
		if d.err != nil {
			c.dictErr = d.err
		} else if d.pos != len(b) {
			c.dictErr = fmt.Errorf("dictionary trailing bytes")
		}
	})
	return c.dict, c.dictErr
}
func (c *PagedChunk) normalizedName(id uint64, dict []string) (string, error) {
	c.namesMu.RLock()
	name, ok := c.names[id]
	c.namesMu.RUnlock()
	if ok {
		return name, nil
	}
	if id >= uint64(len(dict)) {
		return "", fmt.Errorf("invalid symbol")
	}
	name = dict[id]
	if name != "" {
		var err error
		name, err = (&otlptranslator.LabelNamer{}).Build(name)
		if err != nil {
			return "", err
		}
	}
	c.namesMu.Lock()
	c.names[id] = name
	c.namesMu.Unlock()
	return name, nil
}
func (c *PagedChunk) DecodeStats() PagedDecodeStats {
	return PagedDecodeStats{c.decoded[0].Load(), c.decoded[1].Load(), c.decoded[2].Load(), c.decoded[3].Load(), c.decoded[4].Load()}
}

func (c *PagedChunk) Bounds() (time.Time, time.Time) {
	return time.Unix(0, c.min), time.Unix(0, c.max)
}
func (c *PagedChunk) SpaceFor(*logproto.Entry) bool { return false }
func (c *PagedChunk) Append(*logproto.Entry) (bool, error) {
	return false, fmt.Errorf("paged chunk is immutable")
}
func (c *PagedChunk) Size() int              { return c.entries }
func (c *PagedChunk) Bytes() ([]byte, error) { return c.serializedBytes(), nil }
func (c *PagedChunk) BytesWith(b []byte) ([]byte, error) {
	return append(b[:0], c.serializedBytes()...), nil
}
func (c *PagedChunk) WriteTo(w io.Writer) (int64, error) {
	if c.native != nil {
		return c.writeNativeTo(w)
	}
	n, e := w.Write(c.serializedBytes())
	return int64(n), e
}
func (c *PagedChunk) BlockCount() int       { return len(c.pages) }
func (c *PagedChunk) Utilization() float64  { return 1 }
func (c *PagedChunk) UncompressedSize() int { return c.uncompressed }
func (c *PagedChunk) CompressedSize() int {
	if c.native != nil {
		return c.nativeSize
	}
	return len(c.data)
}
func (c *PagedChunk) Close() error                { return nil }
func (c *PagedChunk) Encoding() compression.Codec { return c.codec }

func (c *PagedChunk) Blocks(from, through time.Time) []Block {
	var out []Block
	lo, hi := from.UnixNano(), through.UnixNano()
	for i, p := range c.pages {
		if p.Max < lo || p.Min > hi {
			continue
		}
		out = append(out, pcBlock{c: c, page: i})
	}
	return out
}
func (c *PagedChunk) SampleIterator(ctx context.Context, from, through time.Time, ex log.StreamSampleExtractor) iter.SampleIterator {
	if ex == nil {
		return iter.NoopSampleIterator
	}
	blocks := c.Blocks(from, through)
	its := make([]iter.SampleIterator, 0, len(blocks))
	for _, b := range blocks {
		its = append(its, b.(pcBlock).SampleIteratorForRange(ctx, from, through, ex))
	}
	var combined iter.SampleIterator
	if c.ordered {
		combined = iter.NewChainedSampleIterator(its)
	} else {
		combined = iter.NewTimestampFirstSortSampleIterator(its)
	}
	return iter.NewTimeRangedSampleIterator(combined, from.UnixNano(), through.UnixNano())
}
func (c *PagedChunk) Iterator(ctx context.Context, from, through time.Time, direction logproto.Direction, pipeline log.StreamPipeline) (iter.EntryIterator, error) {
	blocks := c.Blocks(from, through)
	its := make([]iter.EntryIterator, 0, len(blocks))
	if direction == logproto.BACKWARD {
		for i, j := 0, len(blocks)-1; i < j; i, j = i+1, j-1 {
			blocks[i], blocks[j] = blocks[j], blocks[i]
		}
	}
	for _, b := range blocks {
		it := iter.NewTimeRangedIterator(b.(pcBlock).IteratorForRange(ctx, from, through, pipeline), from, through)
		if direction == logproto.BACKWARD {
			var err error
			it, err = iter.NewEntryReversedIter(it)
			if err != nil {
				return nil, err
			}
		}
		its = append(its, it)
	}
	if !c.ordered {
		return iter.NewSortEntryIterator(its, direction), nil
	}
	return iter.NewChainedIterator(its), nil
}

type pcBlock struct {
	c    *PagedChunk
	page int
}

func (b pcBlock) MinTime() int64 { return b.c.pages[b.page].Min }
func (b pcBlock) MaxTime() int64 { return b.c.pages[b.page].Max }
func (b pcBlock) Offset() int    { return b.c.pages[b.page].Offset }
func (b pcBlock) Entries() int   { return b.c.pages[b.page].N }
func (b pcBlock) SampleIterator(ctx context.Context, ex log.StreamSampleExtractor) iter.SampleIterator {
	if ex == nil {
		return iter.NoopSampleIterator
	}
	p := pcPlan(ctx)
	if util.SampleHashVersionFromContext(ctx) != util.SampleHashV2 {
		p.NeedBody = true
	}
	return &pcSampleIterator{raw: pcNewRaw(ctx, b, p), extractor: ex, hasher: util.NewSampleHasher(ctx), hashV2: util.SampleHashVersionFromContext(ctx) == util.SampleHashV2}
}
func (b pcBlock) Iterator(ctx context.Context, pipeline log.StreamPipeline) iter.EntryIterator {
	return &pcEntryIterator{raw: pcNewRaw(ctx, b, ProjectionPlan{NeedBody: true, NeedMetadata: true}), pipeline: pipeline}
}

type pcReadRange struct{ from, through int64 }

// Match the existing wrappers: lower bound is inclusive, even for equal bounds.
func (b pcReadRange) overlaps(u pcUnit) bool {
	return u.Max >= b.from && (u.Min < b.through || (u.Min <= b.from && u.Max >= b.from))
}

func (b pcBlock) SampleIteratorForRange(ctx context.Context, from, through time.Time, ex log.StreamSampleExtractor) iter.SampleIterator {
	if ex == nil {
		return iter.NoopSampleIterator
	}
	p := pcPlan(ctx)
	if util.SampleHashVersionFromContext(ctx) != util.SampleHashV2 {
		p.NeedBody = true
	}
	r := pcNewRaw(ctx, b, p)
	r.bounds = &pcReadRange{from.UnixNano(), through.UnixNano()}
	return &pcSampleIterator{raw: r, extractor: ex, hasher: util.NewSampleHasher(ctx), hashV2: util.SampleHashVersionFromContext(ctx) == util.SampleHashV2}
}
func (b pcBlock) IteratorForRange(ctx context.Context, from, through time.Time, pipeline log.StreamPipeline) iter.EntryIterator {
	r := pcNewRaw(ctx, b, ProjectionPlan{NeedBody: true, NeedMetadata: true})
	r.bounds = &pcReadRange{from.UnixNano(), through.UnixNano()}
	return &pcEntryIterator{raw: r, pipeline: pipeline}
}

type pcRawIterator struct {
	retainMetadata                                    bool
	originalMetadata                                  []logproto.LabelAdapter
	bounds                                            *pcReadRange
	nameCache                                         map[uint64]string
	metaShape                                         pcMetadataShape
	ctx                                               context.Context
	c                                                 *PagedChunk
	page                                              pcPage
	plan                                              ProjectionPlan
	stats                                             *stats.Context
	initialized, closed                               bool
	err                                               error
	unitIndex, rowInUnit                              int
	lastBodyID                                        int
	unit                                              pcUnit
	core, metadata                                    pcDecoder
	identities                                        []byte
	corePage, identityPage, metadataPage, body, zeros []byte
	dictionary                                        []string
	scratch                                           labels.ScratchBuilder
	ts                                                int64
	line                                              []byte
	labels                                            labels.Labels
	bodyHash                                          uint64
	lineLength, bodyPosition                          int
}

func pcNewRaw(ctx context.Context, b pcBlock, p ProjectionPlan) *pcRawIterator {
	return &pcRawIterator{ctx: ctx, c: b.c, page: b.c.pages[b.page], plan: p, stats: stats.FromContext(ctx), unitIndex: b.c.pages[b.page].First, lastBodyID: -1, scratch: labels.NewScratchBuilder(16)}
}
func (r *pcRawIterator) initialize() bool {
	if r.initialized {
		return true
	}
	r.initialized = true
	if err := r.ctx.Err(); err != nil {
		r.err = err
		return false
	}
	if !r.skipOutsideUnits() {
		return false
	}
	first := r.c.units[r.page.First]
	var err error
	r.corePage, err = r.c.decodeInto(first.Refs[pcCore].ID, r.corePage)
	if err != nil {
		r.err = err
		return false
	}
	r.stats.AddCompressedBytes(int64(r.c.sections[first.Refs[pcCore].ID].Length))
	r.identityPage, err = r.c.decodeInto(first.Refs[pcIdentity].ID, r.identityPage)
	if err != nil {
		r.err = err
		return false
	}
	r.stats.AddCompressedBytes(int64(r.c.sections[first.Refs[pcIdentity].ID].Length))
	if r.plan.NeedMetadata {
		r.metadataPage, err = r.c.decodeInto(first.Refs[pcMetadata].ID, r.metadataPage)
		if err != nil {
			r.err = err
			return false
		}
		r.stats.AddCompressedBytes(int64(r.c.sections[first.Refs[pcMetadata].ID].Length))
		r.dictionary, err = r.c.dictionaryWithStats(r.stats)
		if err != nil {
			r.err = err
			return false
		}
	}
	r.rowInUnit = -1
	return true
}
func (r *pcRawIterator) skipOutsideUnits() bool {
	for r.unitIndex < r.page.End {
		if r.bounds == nil || r.bounds.overlaps(r.c.units[r.unitIndex]) {
			return true
		}
		r.unitIndex++
	}
	return false
}
func (r *pcRawIterator) loadUnit() bool {
	if err := r.ctx.Err(); err != nil {
		r.err = err
		return false
	}
	if !r.skipOutsideUnits() {
		return false
	}
	r.unit = r.c.units[r.unitIndex]
	r.unitIndex++
	u := r.unit
	a := u.Refs[pcCore]
	r.core = pcDecoder{b: r.corePage[a.Off : a.Off+a.Len]}
	a = u.Refs[pcIdentity]
	r.identities = r.identityPage[a.Off : a.Off+a.Len]
	if len(r.identities) != u.N*8 {
		r.err = fmt.Errorf("invalid identity section length")
		return false
	}
	if r.plan.NeedMetadata {
		a = u.Refs[pcMetadata]
		r.metadata = pcDecoder{b: r.metadataPage[a.Off : a.Off+a.Len]}
	}
	if r.plan.NeedBody && r.lastBodyID != u.Body {
		var err error
		r.line = nil // The previous row is invalid after Next; do not retain an alias while resizing.
		r.body, err = r.c.decodeInto(u.Body, r.body)
		if err != nil {
			r.err = err
			return false
		}
		r.stats.AddCompressedBytes(int64(r.c.sections[u.Body].Length))
		r.lastBodyID = u.Body
	}
	r.ts = 0
	r.bodyPosition = u.BodyOff
	r.rowInUnit = 0
	return true
}
func (r *pcRawIterator) Next() bool {
	if !r.next() {
		_ = r.Close() // Also releases partially initialized buffers on every error path.
		return false
	}
	return true
}

func (r *pcRawIterator) next() bool {
	for {
		if r.closed || r.err != nil {
			return false
		}
		if !r.initialize() {
			return false
		}
		if r.rowInUnit < 0 || r.rowInUnit >= r.unit.N {
			if r.rowInUnit >= 0 {
				if r.core.err != nil {
					r.err = r.core.err
					return false
				}
				if r.core.pos != len(r.core.b) || r.bodyPosition != r.unit.BodyOff+r.unit.BodyLen {
					r.err = fmt.Errorf("paged unit byte mismatch")
					return false
				}
				if r.plan.NeedMetadata && (r.metadata.err != nil || r.metadata.pos != len(r.metadata.b)) {
					r.err = fmt.Errorf("paged metadata unit mismatch")
					return false
				}
			}
			if !r.loadUnit() {
				return false
			}
		}
		// Body-aligned units may exceed the original 1024-row limit. Keep
		// cancellation responsive within a unit as well as between frames.
		if r.rowInUnit%pcPageRows == 0 {
			if err := r.ctx.Err(); err != nil {
				r.err = err
				return false
			}
		}
		previous := r.ts
		delta := r.core.v()
		r.ts += delta
		if r.rowInUnit > 0 && r.ts < previous {
			r.err = fmt.Errorf("unordered timestamp")
			return false
		}
		r.lineLength = r.core.u()
		if r.core.err != nil {
			r.err = r.core.err
			return false
		}
		if r.lineLength > maxLineLength {
			r.err = fmt.Errorf("line exceeds maximum size")
			return false
		}
		if r.lineLength > r.unit.BodyLen-(r.bodyPosition-r.unit.BodyOff) {
			r.err = fmt.Errorf("invalid unit line length")
			return false
		}
		if r.ts < r.unit.Min || r.ts > r.unit.Max {
			r.err = fmt.Errorf("timestamp outside unit bounds")
			return false
		}
		r.bodyHash = binary.LittleEndian.Uint64(r.identities[r.rowInUnit*8:])
		r.rowInUnit++
		if r.bounds != nil && r.ts >= r.bounds.from && r.ts >= r.bounds.through && r.ts != r.bounds.from {
			return false
		}
		skipRow := r.bounds != nil && r.ts < r.bounds.from
		r.labels = labels.EmptyLabels()
		r.originalMetadata = r.originalMetadata[:0]
		metaCount := 0
		if r.plan.NeedMetadata {
			var err error
			metaCount, err = r.readMetadata(skipRow)
			if err != nil {
				r.err = err
				return false
			}
		}

		if r.plan.NeedBody && !skipRow {
			if r.bodyPosition > len(r.body) || r.lineLength > len(r.body)-r.bodyPosition {
				r.err = fmt.Errorf("invalid body row bounds")
				return false
			}
			r.line = r.body[r.bodyPosition : r.bodyPosition+r.lineLength]
		} else if r.plan.NeedLength && !skipRow {
			if cap(r.zeros) < r.lineLength {
				r.zeros = pcResize(r.c.buffers, r.zeros, r.lineLength)
				// Later rows can grow within this capacity without another borrow.
				clear(r.zeros[:cap(r.zeros)])
			}
			r.line = r.zeros[:r.lineLength]
		} else {
			r.line = nil
		}
		r.bodyPosition += r.lineLength
		// Match v4 logical scan accounting; DecodeStats separately reports actual
		// materialized section bytes (these are different quantities).
		r.stats.AddDecompressedLines(1)
		logicalSM := int64(10 + metaCount*20)
		r.stats.AddDecompressedStructuredMetadataBytes(logicalSM)
		r.stats.AddDecompressedBytes(int64(20+r.lineLength) + logicalSM)
		if skipRow {
			continue
		}
		return true
	}
}
func (r *pcRawIterator) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	// Clear aliases before returning their backing buffers. Each buffer is owned
	// by this iterator only; another iterator on the same chunk cannot reference it.
	r.line = nil
	r.identities = nil
	r.core = pcDecoder{}
	r.metadata = pcDecoder{}
	for _, b := range [][]byte{r.corePage, r.identityPage, r.metadataPage, r.body, r.zeros} {
		r.c.buffers.Put(b)
	}
	r.corePage = nil
	r.identityPage = nil
	r.metadataPage = nil
	r.body = nil
	r.zeros = nil
	r.line = nil
	r.dictionary = nil
	r.nameCache = nil
	r.originalMetadata = nil
	r.metaShape = pcMetadataShape{}
	r.labels = labels.EmptyLabels()
	return nil
}

type pcSampleIterator struct {
	raw           *pcRawIterator
	extractor     log.StreamSampleExtractor
	hasher        util.SampleHasher
	hashV2        bool
	current       logproto.Sample
	currentLabels log.LabelsResult
}

func (i *pcSampleIterator) Next() bool {
	for i.raw.Next() {
		sample, ok := i.extractor.Process(i.raw.ts, log.UnsafeBytes{UnsafeData: i.raw.line}, i.raw.labels)
		if !ok {
			continue
		}
		i.raw.stats.AddPostFilterLines(1)
		i.currentLabels = sample.Labels
		hash := uint64(0)
		if i.hashV2 {
			hash = i.hasher.HashFromBodyHash(sample.Labels.String(), i.raw.bodyHash)
		} else {
			hash = i.hasher.Hash(sample.Labels.String(), i.raw.line)
		}
		i.current = logproto.Sample{Timestamp: i.raw.ts, Value: sample.Value, Hash: hash}
		return true
	}
	return false
}
func (i *pcSampleIterator) At() logproto.Sample { return i.current }
func (i *pcSampleIterator) Labels() string {
	if i.currentLabels == nil {
		return ""
	}
	return i.currentLabels.String()
}
func (i *pcSampleIterator) StreamHash() uint64 { return i.extractor.BaseLabels().Hash() }
func (i *pcSampleIterator) Err() error         { return i.raw.err }
func (i *pcSampleIterator) Close() error {
	if i.extractor.ReferencedStructuredMetadata() {
		i.raw.stats.SetQueryReferencedStructuredMetadata()
	}
	return i.raw.Close()
}

type pcEntryIterator struct {
	raw           *pcRawIterator
	pipeline      log.StreamPipeline
	current       logproto.Entry
	currentLabels log.LabelsResult
}

func (i *pcEntryIterator) Next() bool {
	for i.raw.Next() {
		line, lbs, ok := i.pipeline.Process(i.raw.ts, log.UnsafeBytes{UnsafeData: i.raw.line}, i.raw.labels)
		if !ok {
			continue
		}
		i.raw.stats.AddPostFilterLines(1)
		i.currentLabels = lbs
		i.current = logproto.Entry{Timestamp: time.Unix(0, i.raw.ts), Line: line.SafeCopyString(), StructuredMetadata: logproto.FromLabelsToLabelAdapters(lbs.StructuredMetadata()), Parsed: logproto.FromLabelsToLabelAdapters(lbs.Parsed())}
		return true
	}
	return false
}
func (i *pcEntryIterator) At() logproto.Entry { return i.current }
func (i *pcEntryIterator) Labels() string {
	if i.currentLabels == nil {
		return ""
	}
	return i.currentLabels.String()
}
func (i *pcEntryIterator) StreamHash() uint64 { return i.pipeline.BaseLabels().Hash() }
func (i *pcEntryIterator) Err() error         { return i.raw.err }
func (i *pcEntryIterator) Close() error {
	if i.pipeline.ReferencedStructuredMetadata() {
		i.raw.stats.SetQueryReferencedStructuredMetadata()
	}
	return i.raw.Close()
}

// pageRowLimit preserves the original format's validation while allowing pages
// sized to body frames when the feature flag is present.
func (c *PagedChunk) pageRowLimit() int {
	if c.flags&pcFlagVariablePageRows != 0 {
		return pcMaxPageRows
	}
	return pcPageRows
}
