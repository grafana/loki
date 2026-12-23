package chunkenc

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// PagedBuilder encodes each sorted head cut exactly once. It has one owner;
// snapshots share immutable compressed frames and may be read concurrently.
type PagedBuilder struct {
	flags                                           byte
	codec                                           compression.Codec
	sections                                        []pcEncodedSection
	units                                           []pcUnit
	dict                                            []string
	symbols                                         map[string]int
	entries, logical, compressed                    int
	dictionaryBytes, dictionaryEstimate, bodyBlocks int
	min, max                                        int64
	snapshot                                        atomic.Pointer[PagedChunk]
	snapshotMu                                      sync.Mutex
}

// NewPagedBuilder creates an incremental version-5 writer.
func NewPagedBuilder(codec compression.Codec) (*PagedBuilder, error) {
	if !codec.IsSupported() {
		return nil, fmt.Errorf("unsupported paged codec")
	}
	return &PagedBuilder{codec: codec, flags: pcFlagVariablePageRows, symbols: map[string]int{}}, nil
}

// AddBlock encodes a sorted head as one body frame and one independently
// restartable column page. Keeping these boundaries aligned prevents separate
// page iterators from decompressing the same body frame. Cuts may overlap in time.
func (b *PagedBuilder) AddBlock(entries []logproto.Entry) (err error) {
	if len(entries) == 0 {
		return nil
	}
	if len(entries) > pcMaxPageRows || len(entries) > math.MaxInt-b.entries {
		return ErrInvalidSize
	}
	bodyBytes := 0
	for i, e := range entries {
		if i > 0 && e.Timestamp.Before(entries[i-1].Timestamp) {
			return ErrOutOfOrder
		}
		if len(e.Line) > maxLineLength-bodyBytes {
			return ErrInvalidSize
		}
		bodyBytes += len(e.Line)
	}
	oldDict := len(b.dict)
	defer func() {
		if err != nil {
			for _, s := range b.dict[oldDict:] {
				delete(b.symbols, s)
			}
			b.dict = b.dict[:oldDict]
		}
	}()
	symbol := func(s string) int {
		if id, ok := b.symbols[s]; ok {
			return id
		}
		id := len(b.dict)
		b.symbols[s] = id
		b.dict = append(b.dict, s)
		return id
	}
	body := make([]byte, 0, bodyBytes)
	for _, e := range entries {
		body = append(body, e.Line...)
	}
	encoded, e := pcCompress(b.codec, body)
	if e != nil {
		return e
	}
	bodyID := len(b.sections)
	sections := []pcEncodedSection{{Kind: pcBody, RawLength: len(body), Data: encoded, Checksum: crc32.Checksum(encoded, pcCRC)}}
	u := pcUnit{Start: b.entries, N: len(entries), Min: entries[0].Timestamp.UnixNano(), Max: entries[len(entries)-1].Timestamp.UnixNano(), Body: bodyID, BodyLen: bodyBytes}
	logical := bodyBytes
	last := int64(0)
	for _, entry := range entries {
		ts := entry.Timestamp.UnixNano()
		u.raw[pcCore] = pcV(u.raw[pcCore], ts-last)
		last = ts
		u.raw[pcCore] = pcU(u.raw[pcCore], len(entry.Line))
		u.raw[pcIdentity] = binary.LittleEndian.AppendUint64(u.raw[pcIdentity], xxhash.Sum64String(entry.Line))
		u.raw[pcMetadata] = pcU(u.raw[pcMetadata], len(entry.StructuredMetadata))
		if len(entry.StructuredMetadata) > (math.MaxInt-logical)/8 {
			return ErrInvalidSize
		}
		logical += len(entry.StructuredMetadata) * 8
		for _, m := range entry.StructuredMetadata {
			u.raw[pcMetadata] = pcU(u.raw[pcMetadata], symbol(m.Name))
			u.raw[pcMetadata] = pcU(u.raw[pcMetadata], symbol(m.Value))
			if len(u.raw[pcMetadata]) > maxLineLength {
				return ErrInvalidSize
			}
		}
		if len(u.raw[pcCore]) > maxLineLength || len(u.raw[pcMetadata]) > maxLineLength {
			return ErrInvalidSize
		}
	}
	frames, completed, e := pcEncodeColumnPage(b.codec, []pcUnit{u}, len(b.sections)+len(sections))
	if e != nil {
		return e
	}
	sections = append(sections, frames...)
	for _, value := range b.dict[oldDict:] {
		if len(value) > math.MaxInt-logical {
			return ErrInvalidSize
		}
		logical += len(value)
	}
	if logical > math.MaxInt-b.logical {
		return ErrInvalidSize
	}
	lo, hi := entries[0].Timestamp.UnixNano(), entries[len(entries)-1].Timestamp.UnixNano()
	if b.entries == 0 || lo < b.min {
		b.min = lo
	}
	if b.entries == 0 || hi > b.max {
		b.max = hi
	}
	for _, frame := range sections {
		b.compressed += len(frame.Data) + 4
	}
	for _, value := range b.dict[oldDict:] {
		b.dictionaryBytes += len(value)
		b.dictionaryEstimate += len(value) + 10
	}
	b.bodyBlocks++
	b.sections = append(b.sections, sections...)
	b.units = append(b.units, completed...)
	b.flags = pcFlagVariablePageRows
	b.entries += len(entries)
	b.logical += logical
	b.snapshot.Store(nil)
	return nil
}

func pcEncodeColumnPage(codec compression.Codec, input []pcUnit, baseID int) ([]pcEncodedSection, []pcUnit, error) {
	units := append([]pcUnit(nil), input...)
	sections := make([]pcEncodedSection, 0, 3)
	for kind := 0; kind < 3; kind++ {
		var raw []byte
		for i := range units {
			u := &units[i]
			u.Refs[kind] = pcRef{ID: baseID + kind, Off: len(raw), Len: len(u.raw[kind])}
			if len(u.raw[kind]) > maxLineLength-len(raw) {
				return nil, nil, ErrInvalidSize
			}
			raw = append(raw, u.raw[kind]...)
			u.raw[kind] = nil
		}
		data, err := pcCompress(codec, raw)
		if err != nil {
			return nil, nil, err
		}
		sections = append(sections, pcEncodedSection{Kind: kind, RawLength: len(raw), Data: data, Checksum: crc32.Checksum(data, pcCRC)})
	}
	return sections, units, nil
}

// Snapshot finalizes the dictionary and directory. All body and column frames
// are already sealed and are shared unchanged with earlier snapshots.
func (b *PagedBuilder) Snapshot() (*PagedChunk, error) {
	b.snapshotMu.Lock()
	defer b.snapshotMu.Unlock()
	if snapshot := b.snapshot.Load(); snapshot != nil {
		return snapshot, nil
	}
	if b.entries == 0 {
		return nil, fmt.Errorf("empty paged builder")
	}
	raw := pcU(nil, len(b.dict))
	for _, s := range b.dict {
		raw = pcU(raw, len(s))
		raw = append(raw, s...)
	}
	encoded, err := pcCompress(b.codec, raw)
	if err != nil {
		return nil, err
	}
	sections := append([]pcEncodedSection(nil), b.sections...)
	units := append([]pcUnit(nil), b.units...)
	dictID := len(sections)
	sections = append(sections, pcEncodedSection{Kind: pcDictionary, RawLength: len(raw), Data: encoded, Checksum: crc32.Checksum(encoded, pcCRC)})
	c := &PagedChunk{codec: b.codec, flags: b.flags, native: sections, units: units, dictionaryID: dictID, entries: b.entries, uncompressed: b.logical, names: map[uint64]string{}, buffers: pcProductionBuffers{}}
	c.sections, c.nativeDirectory, c.nativeSize = pcLayout(c.entries, c.uncompressed, sections, c.units, dictID)
	c.dict = append([]string(nil), b.dict...)
	c.dictOnce.Do(func() {})
	c.initializePages()
	b.snapshot.Store(c)
	return c, nil
}

// RestorePagedBuilder resumes from checkpoint frames, including the original
// fixed-row v5 layout. Only the dictionary is decoded. Every existing page stays
// sealed, even a short legacy tail; subsequent cuts use body-aligned pages.
func RestorePagedBuilder(c *PagedChunk) (*PagedBuilder, error) {
	b, err := NewPagedBuilder(c.codec)
	if err != nil {
		return nil, err
	}
	dict, err := c.dictionary()
	if err != nil {
		return nil, err
	}
	b.dict = append([]string(nil), dict...)
	for i, s := range b.dict {
		b.symbols[s] = i
		b.dictionaryBytes += len(s)
		b.dictionaryEstimate += len(s) + 10
	}
	ids := make([]int, len(c.sections))
	for id, s := range c.sections {
		if id == c.dictionaryID {
			continue
		}
		data, checksum := c.sectionBytes(id)
		ids[id] = len(b.sections)
		b.sections = append(b.sections, pcEncodedSection{Kind: s.Kind, RawLength: s.RawLength, Data: data, Checksum: checksum})
		b.compressed += len(data) + 4
		if s.Kind == pcBody {
			b.bodyBlocks++
		}
	}
	b.units = append([]pcUnit(nil), c.units...)
	for i := range b.units {
		u := &b.units[i]
		u.Body = ids[u.Body]
		for k := range u.Refs {
			u.Refs[k].ID = ids[u.Refs[k].ID]
		}
	}
	b.entries, b.logical, b.min, b.max = c.entries, c.uncompressed, c.min, c.max
	b.flags = c.flags
	// Preserve the exact old checkpoint until another cut is appended.
	b.snapshot.Store(c)
	return b, nil
}

// Size reports the number of encoded entries.
func (b *PagedBuilder) Size() int { return b.entries }

// CompressedSize estimates the current encoded footprint without finalizing the
// dictionary. Like MemChunk's head estimate, dictionary bytes are uncompressed.
func (b *PagedBuilder) CompressedSize() int {
	return 25 + b.compressed + len(b.units)*64 + b.dictionaryEstimate
}

// UncompressedSize follows v4's logical index-size convention: body bytes,
// eight bytes per metadata name/value reference pair, and distinct dictionary
// string bytes. Encoded timestamps, fingerprints and section framing are excluded.
func (b *PagedBuilder) UncompressedSize() int { return b.logical }

// Bounds reports the minimum/maximum timestamp across all cuts.
func (b *PagedBuilder) Bounds() (time.Time, time.Time) {
	return time.Unix(0, b.min), time.Unix(0, b.max)
}

func pcLayout(entries, uncompressed int, sections []pcEncodedSection, units []pcUnit, dictID int) ([]pcSection, []byte, int) {
	descs := make([]pcSection, len(sections))
	end := 25
	for i, s := range sections {
		descs[i] = pcSection{Kind: s.Kind, Offset: end, Length: len(s.Data), RawLength: s.RawLength}
		end += len(s.Data) + 4
	}
	dir := pcU(nil, entries)
	dir = pcU(dir, uncompressed)
	dir = pcU(dir, len(descs))
	for _, s := range descs {
		dir = pcU(dir, s.Kind)
		dir = pcU(dir, s.Offset)
		dir = pcU(dir, s.Length)
		dir = pcU(dir, s.RawLength)
	}
	dir = pcU(dir, len(units))
	for _, u := range units {
		dir = pcU(dir, u.Start)
		dir = pcU(dir, u.N)
		dir = pcV(dir, u.Min)
		dir = pcV(dir, u.Max)
		dir = pcU(dir, u.Body)
		dir = pcU(dir, u.BodyOff)
		dir = pcU(dir, u.BodyLen)
		for _, r := range u.Refs {
			dir = pcU(dir, r.ID)
			dir = pcU(dir, r.Off)
			dir = pcU(dir, r.Len)
		}
	}
	dir = pcU(dir, dictID)
	return descs, dir, end + len(dir) + 4
}
func (c *PagedChunk) sectionBytes(id int) ([]byte, uint32) {
	if c.native != nil {
		data := c.native[id].Data
		return data, c.native[id].Checksum
	}
	s := c.sections[id]
	return c.data[s.Offset : s.Offset+s.Length], binary.LittleEndian.Uint32(c.data[s.Offset+s.Length:])
}
func (c *PagedChunk) serializedBytes() []byte {
	if c.native == nil {
		return c.data
	}
	c.serializeOnce.Do(func() {
		out := make([]byte, 25, c.nativeSize)
		binary.BigEndian.PutUint32(out[:4], magicNumber)
		out[4] = ChunkFormatV5
		out[5] = c.flags
		out[8] = byte(c.codec)
		for _, s := range c.native {
			out = append(out, s.Data...)
			out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(s.Data, pcCRC))
		}
		binary.LittleEndian.PutUint64(out[9:17], uint64(len(out)))
		binary.LittleEndian.PutUint64(out[17:25], uint64(len(c.nativeDirectory)))
		out = append(out, c.nativeDirectory...)
		out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(c.nativeDirectory, pcCRC))
		c.data = out
	})
	return c.data
}

// BlocksAreOrdered reports whether page bounds permit concatenating iterators.
func (c *PagedChunk) BlocksAreOrdered() bool { return c.ordered }
func (c *PagedChunk) initializePages() {
	c.pages = nil
	c.ordered = true
	for start := 0; start < len(c.units); {
		end := start + 1
		id := c.units[start].Refs[pcCore].ID
		for end < len(c.units) && c.units[end].Refs[pcCore].ID == id {
			end++
		}
		p := pcPage{First: start, End: end, Offset: c.sections[id].Offset, Min: c.units[start].Min, Max: c.units[end-1].Max}
		for i := start; i < end; i++ {
			p.N += c.units[i].N
		}
		if len(c.pages) > 0 && p.Min < c.pages[len(c.pages)-1].Max {
			c.ordered = false
		}
		if len(c.pages) == 0 || p.Min < c.min {
			c.min = p.Min
		}
		if len(c.pages) == 0 || p.Max > c.max {
			c.max = p.Max
		}
		c.pages = append(c.pages, p)
		start = end
	}
}

// BlockBounds returns body-block bounds in insertion order, including overlaps.
func (b *PagedBuilder) BlockBounds() [][2]int64 {
	var bounds [][2]int64
	previous := -1
	for _, u := range b.units {
		if u.Body != previous {
			bounds = append(bounds, [2]int64{u.Min, u.Max})
			previous = u.Body
		} else {
			v := &bounds[len(bounds)-1]
			v[0] = min(v[0], u.Min)
			v[1] = max(v[1], u.Max)
		}
	}
	return bounds
}

// BlockCount returns the number of encoded body cuts, not projection pages.
func (b *PagedBuilder) BlockCount() int {
	return b.bodyBlocks
}

// DictionaryBytes reports the raw dictionary string footprint in constant time.
func (b *PagedBuilder) DictionaryBytes() int { return b.dictionaryBytes }
func (c *PagedChunk) writeNativeTo(w io.Writer) (int64, error) {
	var written int64
	write := func(p []byte) error {
		n, err := w.Write(p)
		written += int64(n)
		if err == nil && n != len(p) {
			return io.ErrShortWrite
		}
		return err
	}
	var header [25]byte
	binary.BigEndian.PutUint32(header[:4], magicNumber)
	header[4] = ChunkFormatV5
	header[5] = c.flags
	header[8] = byte(c.codec)
	binary.LittleEndian.PutUint64(header[9:17], uint64(c.nativeSize-len(c.nativeDirectory)-4))
	binary.LittleEndian.PutUint64(header[17:25], uint64(len(c.nativeDirectory)))
	if err := write(header[:]); err != nil {
		return written, err
	}
	var checksum [4]byte
	for _, s := range c.native {
		if err := write(s.Data); err != nil {
			return written, err
		}
		binary.LittleEndian.PutUint32(checksum[:], s.Checksum)
		if err := write(checksum[:]); err != nil {
			return written, err
		}
	}
	if err := write(c.nativeDirectory); err != nil {
		return written, err
	}
	binary.LittleEndian.PutUint32(checksum[:], crc32.Checksum(c.nativeDirectory, pcCRC))
	err := write(checksum[:])
	return written, err
}
