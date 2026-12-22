package chunkenc

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"sort"

	"github.com/cespare/xxhash/v2"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// BuildPagedChunk encodes ordered rows using the supplied body-block row counts.
func BuildPagedChunk(entries []logproto.Entry, bodyCounts []int, c compression.Codec) (*PagedChunk, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("empty paged chunk")
	}
	if !c.IsSupported() {
		return nil, fmt.Errorf("unsupported codec")
	}
	cuts := map[int]bool{0: true, len(entries): true}
	starts := make([]int, 1, len(bodyCounts)+1)
	n := 0
	for _, cnt := range bodyCounts {
		if cnt <= 0 {
			return nil, fmt.Errorf("invalid body count")
		}
		if cnt > len(entries)-n {
			return nil, fmt.Errorf("body counts exceed entries")
		}
		n += cnt
		cuts[n] = true
		starts = append(starts, n)
	}
	if n != len(entries) {
		return nil, fmt.Errorf("body counts do not match entries")
	}
	for i := pcPageRows; i < len(entries); i += pcPageRows {
		cuts[i] = true
	}
	ordered := make([]int, 0, len(cuts))
	for x := range cuts {
		ordered = append(ordered, x)
	}
	sort.Ints(ordered)
	prefix := make([]int, len(entries)+1)
	for i, e := range entries {
		if i > 0 && e.Timestamp.Before(entries[i-1].Timestamp) {
			return nil, fmt.Errorf("paged entries must be ordered")
		}
		if len(e.Line) > maxLineLength || len(e.Line) > math.MaxInt-prefix[i] {
			return nil, ErrInvalidSize
		}
		prefix[i+1] = prefix[i] + len(e.Line)
	}
	symbols := map[string]int{}
	var dict []string
	symbol := func(s string) int {
		if id, ok := symbols[s]; ok {
			return id
		}
		id := len(dict)
		symbols[s] = id
		dict = append(dict, s)
		return id
	}
	units := make([]pcUnit, 0, len(ordered)-1)
	body := 0
	uncompressed := prefix[len(entries)]
	for j := 0; j < len(ordered)-1; j++ {
		a, b := ordered[j], ordered[j+1]
		for a >= starts[body+1] {
			body++
		}
		u := pcUnit{Start: a, N: b - a, Min: entries[a].Timestamp.UnixNano(), Max: entries[b-1].Timestamp.UnixNano(), Body: body, BodyOff: prefix[a] - prefix[starts[body]], BodyLen: prefix[b] - prefix[a]}
		u.raw[1] = make([]byte, 0, (b-a)*8)
		last := int64(0)
		for _, e := range entries[a:b] {
			ts := e.Timestamp.UnixNano()
			u.raw[0] = pcV(u.raw[0], ts-last)
			last = ts
			u.raw[0] = pcU(u.raw[0], len(e.Line))
			u.raw[1] = binary.LittleEndian.AppendUint64(u.raw[1], xxhash.Sum64String(e.Line))
			u.raw[2] = pcU(u.raw[2], len(e.StructuredMetadata))
			uncompressed += len(e.StructuredMetadata) * 8
			for _, m := range e.StructuredMetadata {
				u.raw[2] = pcU(u.raw[2], symbol(m.Name))
				u.raw[2] = pcU(u.raw[2], symbol(m.Value))
			}
		}
		units = append(units, u)
	}
	sections := make([]pcEncodedSection, 0, 3*((len(entries)-1)/pcPageRows+1)+len(bodyCounts)+1)
	// Scratch is local to this build and never retained by a section or the
	// returned chunk. Compression finishes before the next reuse. No global pool
	// retains an unusually large body block or dictionary after this build.
	var scratch []byte
	for kind := 0; kind < 3; kind++ {
		for a := 0; a < len(units); {
			b := a + 1
			for b < len(units) && units[b].Start/pcPageRows == units[a].Start/pcPageRows {
				b++
			}
			id := len(sections)
			rawSize := 0
			for j := a; j < b; j++ {
				rawSize += len(units[j].raw[kind])
			}
			scratch = writerScratch(scratch, rawSize)
			raw := scratch[:0]
			for j := a; j < b; j++ {
				units[j].Refs[kind] = pcRef{ID: id, Off: len(raw), Len: len(units[j].raw[kind])}
				raw = append(raw, units[j].raw[kind]...)
				units[j].raw[kind] = nil
			}
			enc, err := pcCompress(c, raw)
			if err != nil {
				return nil, err
			}
			sections = append(sections, pcEncodedSection{Kind: kind, RawLength: len(raw), Data: enc})
			a = b
		}
	}
	bodyBase := len(sections)
	for i, cnt := range bodyCounts {
		a := starts[i]
		scratch = writerScratch(scratch, prefix[a+cnt]-prefix[a])
		raw := scratch[:0]
		for _, e := range entries[a : a+cnt] {
			raw = append(raw, e.Line...)
		}
		enc, err := pcCompress(c, raw)
		if err != nil {
			return nil, err
		}
		sections = append(sections, pcEncodedSection{Kind: pcBody, RawLength: len(raw), Data: enc})
	}
	for i := range units {
		units[i].Body += bodyBase
	}
	dictSize := writerUvarintSize(len(dict))
	for _, s := range dict {
		dictSize += writerUvarintSize(len(s)) + len(s)
	}
	scratch = writerScratch(scratch, dictSize)
	raw := pcU(scratch[:0], len(dict))
	for _, s := range dict {
		raw = pcU(raw, len(s))
		raw = append(raw, s...)
		uncompressed += len(s)
	}
	dictEnc, err := pcCompress(c, raw)
	if err != nil {
		return nil, err
	}
	dictID := len(sections)
	sections = append(sections, pcEncodedSection{Kind: pcDictionary, RawLength: len(raw), Data: dictEnc})
	// Establish offsets before copying compressed sections. This permits one
	// exact final allocation, including the already-encoded directory.
	descs := make([]pcSection, len(sections))
	dataEnd := 25
	for i, s := range sections {
		descs[i] = pcSection{Kind: s.Kind, Offset: dataEnd, Length: len(s.Data), RawLength: s.RawLength}
		dataEnd += len(s.Data) + 4
	}
	dir := pcU(nil, len(entries))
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
	out := make([]byte, 25, dataEnd+len(dir)+4)
	binary.BigEndian.PutUint32(out[:4], magicNumber)
	out[4] = ChunkFormatV5
	out[8] = byte(c)
	for _, s := range sections {
		out = append(out, s.Data...)
		out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(s.Data, pcCRC))
	}
	binary.LittleEndian.PutUint64(out[9:17], uint64(len(out)))
	binary.LittleEndian.PutUint64(out[17:25], uint64(len(dir)))
	out = append(out, dir...)
	out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(dir, pcCRC))
	return OpenPagedChunk(out)
}

// writerScratch grows only as needed to fit the current section. The caller
// owns the sole reusable raw buffer; pcCompress returns independent bytes.
func writerScratch(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, n)
	}
	return b[:n]
}
func writerUvarintSize(n int) int {
	size := 1
	for n >= 128 {
		size++
		n >>= 7
	}
	return size
}
