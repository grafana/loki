package chunkbuilder

import (
	"encoding/binary"
	"time"

	"github.com/cespare/xxhash/v2"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

// A position is where an entry is in the partition: the offset of its record
// and its index among the entries of the record's stream. Distributors write
// one stream per record, and the full rule cuts chunks within a record, so an
// offset alone cannot tell where a chunk starts. The index counts every entry
// of the record, discarded ones included, so it is the same whenever the
// record is read again.
type position struct {
	offset int64
	index  int
}

// before reports whether p comes before q.
func (p position) before(q position) bool {
	return p.offset < q.offset || (p.offset == q.offset && p.index < q.index)
}

// recordEnd returns the position after the n entries of the record at offset.
func recordEnd(offset int64, n int) position {
	return position{offset: offset, index: n}
}

// streamKey returns the key of the stream of tenant whose labels hash to raw,
// its fingerprint before the mapper. It names a stream in the positions,
// across processes, since two processes can map colliding streams to other
// fingerprints. Streams with the same key keep the lower position, so a
// collision only builds more again.
func streamKey(tenant string, raw uint64) uint64 {
	h := xxhash.New()
	_, _ = h.WriteString(tenant)
	// 0xff never occurs in UTF-8, so it ends the tenant.
	var b [9]byte
	b[0] = 0xff
	binary.LittleEndian.PutUint64(b[1:], raw)
	_, _ = h.Write(b[:])
	return h.Sum64()
}

// A pendingRef is a flushed chunk whose ref is in a TSDB head that has not
// shipped yet. Its stream keeps it, so the chunk still holds back the low
// watermark, while its data leaves memory.
type pendingRef struct {
	// start is the position of the chunk's first entry, and startRecord the
	// time of that entry's record.
	start       position
	startRecord time.Time
	// gen is the generation of the TSDB head that holds the ref, and meta the
	// ref, so a restore can index the chunk again if that head never shipped.
	gen  uint64
	meta index.ChunkMeta
}

// The states of what holds back the low watermark.
const (
	// pinOpen is an open chunk.
	pinOpen = "open"
	// pinUnflushed is a finalized chunk that is not uploaded yet.
	pinUnflushed = "unflushed"
	// pinUnshipped is an uploaded chunk whose TSDB head has not shipped yet.
	pinUnshipped = "unshipped"
)

// pinStates are the states of what holds back the low watermark.
var pinStates = []string{pinOpen, pinUnflushed, pinUnshipped}

// A watermark is what a walk over the streams found.
type watermark struct {
	// next is N, the next offset to consume when the walk started.
	next int64
	// offset is the low watermark W. Every entry of the records before it is
	// in chunks that are uploaded and whose TSDB heads shipped, and so is
	// every entry of a stream before its position in positions. So a restart
	// that starts at W and skips each stream's entries before its position
	// builds again every entry that is not durable.
	offset int64
	// recordTime is the time of the record that holds the oldest entry that
	// is not durable, and pin the state of its chunk. Both are zero if no
	// entry before next is not durable, so W is next.
	recordTime time.Time
	pin        string
	// positions holds the durable position of every stream whose position is
	// after the start of the record at W, by stream key.
	positions map[uint64]position
}

// addPosition sets the position of key in positions to p, unless it holds a
// lower one, which a collision of keys keeps.
func addPosition(positions map[uint64]position, key uint64, p position) {
	if q, ok := positions[key]; !ok || p.before(q) {
		positions[key] = p
	}
}

// earlierPosition returns the earlier of a and b.
func earlierPosition(a, b position) position {
	if b.before(a) {
		return b
	}
	return a
}

// durable returns the durable position of s, which must be locked, at shipped,
// the newest generation of the TSDB head that shipped: the position of its
// oldest entry that is not durable, with the time of its record and the state
// of its chunk. With none, it is the position after the stream's last entry,
// with no time and no state. Durability is a prefix of a stream: one worker
// flushes a stream, oldest chunk first, stopping at the first failure, and the
// heads ship in the order of their generations.
//
// It drops the pending refs whose head shipped.
func (s *stream) durable(shipped uint64) (position, time.Time, string) {
	n := 0
	for n < len(s.pending) && s.pending[n].gen <= shipped {
		n++
	}
	if n > 0 {
		s.pending = append(s.pending[:0], s.pending[n:]...)
	}
	if len(s.pending) > 0 {
		return s.pending[0].start, s.pending[0].startRecord, pinUnshipped
	}
	if len(s.chunks) > 0 {
		c := s.chunks[0]
		if c.closed {
			return c.start, c.startRecord, pinUnflushed
		}
		return c.start, c.startRecord, pinOpen
	}
	return s.next, time.Time{}, ""
}

// watermark walks every stream and returns the low watermark, with next the
// next offset to consume and shipped the newest generation of the TSDB head
// that shipped. It visits each stream under its own lock, with no global
// pause: durable positions only move forward, so what the walk reads stays
// true until it ends. A stream that the walk misses, because it was created or
// removed meanwhile, has no position, so a restart builds it again from W,
// which costs duplicates, never data. It prunes the retired streams that W
// passed.
//
// No position is after the start of the record at next: a stream that the
// walk visits late may have seen records that were consumed after the walk
// read next, while a stream that the walk missed, created by one of them, may
// share its key, whose position would then skip the missed stream's entries.
func (b *builder) watermark(next int64, shipped uint64) watermark {
	wm := watermark{next: next, offset: next, positions: map[uint64]position{}}
	ceiling := position{offset: next}
	// seen holds the keys of the streams of this run, live or retired.
	seen := map[uint64]struct{}{}
	for _, t := range b.tenantList() {
		for _, s := range t.streamList() {
			s.chunkMtx.Lock()
			p, recordTime, pin := s.durable(shipped)
			key := s.key
			s.chunkMtx.Unlock()
			addPosition(wm.positions, key, earlierPosition(p, ceiling))
			seen[key] = struct{}{}
			if pin != "" && p.offset < wm.offset {
				wm.offset, wm.recordTime, wm.pin = p.offset, recordTime, pin
			}
		}
	}

	b.retiredMtx.Lock()
	for key, end := range b.retired {
		if end.offset < wm.offset {
			// A restart starts after the stream's last record.
			delete(b.retired, key)
			continue
		}
		addPosition(wm.positions, key, earlierPosition(end, ceiling))
		seen[key] = struct{}{}
	}
	retired := len(b.retired)
	b.retiredMtx.Unlock()
	b.metrics.retiredStreams.Set(float64(retired))

	// The positions that the start resumed with stay until W passes them, so
	// a second restart skips the entries of the streams that this run did not
	// see again yet. A stream that this run saw has its own position, which is
	// never lower: it started at its position. Keeping the start's position
	// instead would build the stream again from W once W passes it, so a
	// second restart would index its durable entries twice.
	if skips := b.skips.Load(); skips != nil {
		if skips.max < wm.offset {
			b.skips.CompareAndSwap(skips, nil)
		} else {
			for key, p := range skips.positions {
				if _, ok := seen[key]; !ok {
					wm.positions[key] = p
				}
			}
		}
	}

	// A restart starts at the start of the record at W, so it needs no
	// position at or before it.
	floor := position{offset: wm.offset}
	for key, p := range wm.positions {
		if !floor.before(p) {
			delete(wm.positions, key)
		}
	}
	return wm
}
