package chunkbuilder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/chunkbuilder/checkpointpb"
	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"

	"github.com/grafana/loki/pkg/push"
)

// maxMappedFP is the highest fingerprint that the ingester's FpMapper hands
// out for a collision, as ingester.maxMappedFP. The mapper treats every raw
// fingerprint up to it as a collision.
const maxMappedFP = 1 << 20

// maxSnapshotRecord is the largest record that a restore reads, so a corrupt
// length cannot make it allocate without bound. The largest records hold one
// chunk each. Tests lower it.
var maxSnapshotRecord uint64 = 4 << 30

// A cut is the state of the builder at a checkpoint, taken while nothing
// consumes, encodes or indexes: the labels by fingerprint and the streams of
// every tenant, with a view of each chunk. It shares only what never changes,
// so a snapshot can be written from it while the chunk-builder goes on.
type cut struct {
	tenants                 []tenantCut
	series, streams, chunks int64
}

type tenantCut struct {
	id      string
	series  []seriesCut
	streams []streamCut
}

type seriesCut struct {
	fp     model.Fingerprint
	labels labels.Labels
}

type streamCut struct {
	fp      model.Fingerprint
	hasLast bool
	last    lastEntry
	highest time.Time
	chunks  []chunkCut
}

type chunkCut struct {
	view                        *chunkenc.CheckpointView
	from, through, newestRecord time.Time
	entries, bytes              int
	closed                      bool
	reason                      string
}

// cut returns the state of b for a checkpoint. It must be called while nothing
// pushes, encodes a chunk or drops a flushed one, so every chunk is in the cut
// exactly when it is not in the TSDB head. The sweep and the ownership checks
// can run, since they take the stream's lock.
func (b *builder) cut() (*cut, error) {
	c := &cut{}
	for _, t := range b.tenantList() {
		tc := tenantCut{id: t.id}
		// Copy what consistencyMtx guards first, so no lock below nests in it.
		t.consistencyMtx.RLock()
		tc.series = make([]seriesCut, 0, len(t.labelsByFP))
		for fp, ls := range t.labelsByFP {
			tc.series = append(tc.series, seriesCut{fp: fp, labels: ls})
		}
		streams := make([]*stream, 0, len(t.streams))
		for _, s := range t.streams {
			streams = append(streams, s)
		}
		t.consistencyMtx.RUnlock()

		tc.streams = make([]streamCut, 0, len(streams))
		for _, s := range streams {
			sc, err := cutStream(s)
			if err != nil {
				return nil, fmt.Errorf("failed to cut stream %s of tenant %s: %w", s.labels, t.id, err)
			}
			c.chunks += int64(len(sc.chunks))
			tc.streams = append(tc.streams, sc)
		}
		c.series += int64(len(tc.series))
		c.streams += int64(len(tc.streams))
		c.tenants = append(c.tenants, tc)
	}
	return c, nil
}

func cutStream(s *stream) (streamCut, error) {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	sc := streamCut{
		fp:      s.fp,
		hasLast: !s.highest.IsZero(),
		last: lastEntry{
			ts:       s.last.ts,
			line:     s.last.line,
			metadata: slices.Clone(s.last.metadata),
		},
		highest: s.highest,
		chunks:  make([]chunkCut, 0, len(s.chunks)),
	}
	for _, c := range s.chunks {
		view, err := c.mc.CheckpointView()
		if err != nil {
			return streamCut{}, err
		}
		sc.chunks = append(sc.chunks, chunkCut{
			view:         view,
			from:         c.from,
			through:      c.through,
			newestRecord: c.newestRecord,
			entries:      c.entries,
			bytes:        c.bytes,
			closed:       c.closed,
			reason:       c.reason,
		})
	}
	return sc, nil
}

// writeSnapshot writes c to the parts under dir of store, as a snappy stream
// of length-prefixed records: a header, the series of every tenant, each
// stream followed by a record for each of its chunks, then a trailer with the
// counts. A chunk has a record of its own, so neither the records nor the
// memory to write them grow with the backlog of a stream. The cut holds
// views, so it can run while the chunk-builder consumes and flushes.
func writeSnapshot(ctx context.Context, store *checkpointStore, dir, topic string, partition int32, nextOffset int64, c *cut) (snapshotRef, error) {
	parts := &partWriter{ctx: ctx, store: store, dir: dir}
	pool := compression.GetWriterPool(compression.Snappy)
	zw := pool.GetWriter(parts)
	defer pool.PutWriter(zw)
	rw := &recordWriter{w: zw}

	rw.write(&checkpointpb.Record{Header: &checkpointpb.Header{
		Version:    checkpointVersion,
		Topic:      topic,
		Partition:  partition,
		NextOffset: nextOffset,
	}})
	// The order is fixed, so the same state writes the same snapshot.
	slices.SortFunc(c.tenants, func(a, b tenantCut) int { return cmpString(a.id, b.id) })
	for _, t := range c.tenants {
		slices.SortFunc(t.series, func(a, b seriesCut) int { return cmpFP(a.fp, b.fp) })
		for _, s := range t.series {
			rw.write(&checkpointpb.Record{Series: &checkpointpb.Series{
				Tenant:      t.id,
				Fingerprint: uint64(s.fp),
				Labels:      labelPairs(s.labels),
			}})
		}
	}
	var buf bytes.Buffer
	for _, t := range c.tenants {
		slices.SortFunc(t.streams, func(a, b streamCut) int { return cmpFP(a.fp, b.fp) })
		for _, s := range t.streams {
			rw.write(&checkpointpb.Record{Stream: &checkpointpb.Stream{
				Tenant:                 t.id,
				Fingerprint:            uint64(s.fp),
				Chunks:                 int64(len(s.chunks)),
				HasLast:                s.hasLast,
				LastTimestamp:          s.last.ts,
				LastLine:               s.last.line,
				LastStructuredMetadata: metadataPairs(s.last.metadata),
				Highest:                s.highest,
			}})
			for _, ch := range s.chunks {
				buf.Reset()
				if _, err := ch.view.WriteTo(&buf); err != nil {
					return snapshotRef{}, fmt.Errorf("failed to write a chunk of stream %d of tenant %s: %w", s.fp, t.id, err)
				}
				// The record is encoded at once, so it can share buf.
				rw.write(&checkpointpb.Record{Chunk: &checkpointpb.Chunk{
					Data:              buf.Bytes(),
					Head:              ch.view.Head(),
					From:              ch.from,
					Through:           ch.through,
					NewestRecord:      ch.newestRecord,
					Entries:           int64(ch.entries),
					UncompressedBytes: int64(ch.bytes),
					Closed:            ch.closed,
					Reason:            ch.reason,
				}})
			}
		}
	}
	rw.write(&checkpointpb.Record{Trailer: &checkpointpb.Trailer{
		Series:  c.series,
		Streams: c.streams,
		Chunks:  c.chunks,
	}})
	if rw.err != nil {
		return snapshotRef{}, rw.err
	}
	if err := zw.Close(); err != nil {
		return snapshotRef{}, fmt.Errorf("failed to compress the snapshot: %w", err)
	}
	if err := parts.flush(); err != nil {
		return snapshotRef{}, err
	}
	return snapshotRef{
		Codec:   snapshotCodec,
		Parts:   parts.parts,
		Series:  c.series,
		Streams: c.streams,
		Chunks:  c.chunks,
	}, nil
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpFP(a, b model.Fingerprint) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func labelPairs(ls labels.Labels) []checkpointpb.LabelPair {
	out := make([]checkpointpb.LabelPair, 0, ls.Len())
	ls.Range(func(l labels.Label) {
		out = append(out, checkpointpb.LabelPair{Name: l.Name, Value: l.Value})
	})
	return out
}

func metadataPairs(md push.LabelsAdapter) []checkpointpb.LabelPair {
	out := make([]checkpointpb.LabelPair, 0, len(md))
	for _, l := range md {
		out = append(out, checkpointpb.LabelPair{Name: l.Name, Value: l.Value})
	}
	return out
}

// A recordWriter writes length-prefixed records, and keeps the first error.
type recordWriter struct {
	w   io.Writer
	buf []byte
	err error
}

func (rw *recordWriter) write(rec *checkpointpb.Record) {
	if rw.err != nil {
		return
	}
	size := rec.Size()
	rw.buf = binary.AppendUvarint(rw.buf[:0], uint64(size))
	n := len(rw.buf)
	rw.buf = slices.Grow(rw.buf, size)[:n+size]
	if _, err := rec.MarshalToSizedBuffer(rw.buf[n:]); err != nil {
		rw.err = fmt.Errorf("failed to encode a snapshot record: %w", err)
		return
	}
	if _, err := rw.w.Write(rw.buf); err != nil {
		rw.err = fmt.Errorf("failed to write the snapshot: %w", err)
	}
}

// A partWriter uploads what it is written in parts of snapshotPartSize, and
// the rest in a last part.
type partWriter struct {
	ctx   context.Context
	store *checkpointStore
	dir   string
	buf   bytes.Buffer
	parts []snapshotPart
}

func (pw *partWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), snapshotPartSize-pw.buf.Len())
		pw.buf.Write(p[:n])
		p, written = p[n:], written+n
		if pw.buf.Len() == snapshotPartSize {
			if err := pw.flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// flush uploads the buffered bytes as the next part.
func (pw *partWriter) flush() error {
	if pw.buf.Len() == 0 && len(pw.parts) > 0 {
		return nil
	}
	part, err := pw.store.putPart(pw.ctx, fmt.Sprintf("%s%06d", pw.dir, len(pw.parts)), pw.buf.Bytes())
	if err != nil {
		return err
	}
	pw.parts = append(pw.parts, part)
	pw.buf.Reset()
	return nil
}

// restoreStats counts what a restore rebuilt.
type restoreStats struct {
	series, streams, open, unflushed int64
}

// restore rebuilds the builder from the snapshot of cp, which r reads. It
// checks that the snapshot is whole and belongs to cp. now is the last update
// of every restored chunk, so the time the chunk-builder was down does not
// count as idleness. It must be called before anything pushes or flushes.
func (b *builder) restore(r io.Reader, cp *checkpoint, now time.Time) (restoreStats, error) {
	var stats restoreStats
	pool := compression.GetReaderPool(compression.Snappy)
	zr, err := pool.GetReader(r)
	if err != nil {
		return stats, fmt.Errorf("failed to decompress the snapshot: %w", err)
	}
	defer pool.PutReader(zr)
	rr := &recordReader{r: bufio.NewReaderSize(zr, 1<<20)}

	rec, err := rr.next()
	if err != nil {
		return stats, err
	}
	h := rec.Header
	switch {
	case h == nil:
		return stats, errors.New("the snapshot does not start with a header")
	case h.Version != checkpointVersion:
		return stats, fmt.Errorf("the snapshot has version %d, but this chunk-builder reads version %d", h.Version, checkpointVersion)
	case h.Topic != cp.Topic || h.Partition != cp.Partition || h.NextOffset != cp.NextOffset:
		return stats, fmt.Errorf("the snapshot is of topic %s, partition %d at offset %d, but its checkpoint is of topic %s, partition %d at offset %d", h.Topic, h.Partition, h.NextOffset, cp.Topic, cp.Partition, cp.NextOffset)
	}

	series := map[string][]seriesCut{}
	fingerprintsRestored := false
	var buf []byte
	// cur is the stream of the last stream record, whose chunk records follow
	// it, and want the number of them.
	var (
		cur  *stream
		want int64
	)
	// endStream checks that the stream before the next stream record or the
	// trailer got every chunk record its stream record said.
	endStream := func() error {
		if cur != nil && int64(len(cur.chunks)) != want {
			return fmt.Errorf("stream %d of tenant %s has %d chunk records, but its stream record says %d", cur.fp, cur.tenant.id, len(cur.chunks), want)
		}
		return nil
	}
	for {
		rec, err := rr.next()
		if errors.Is(err, io.EOF) {
			// A cut on a record boundary decodes cleanly.
			return stats, fmt.Errorf("failed to read a snapshot record: the snapshot ends before its trailer: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return stats, err
		}
		switch {
		case rec.Series != nil:
			if fingerprintsRestored {
				return stats, errors.New("the snapshot has a series after a stream")
			}
			s := rec.Series
			series[s.Tenant] = append(series[s.Tenant], seriesCut{fp: model.Fingerprint(s.Fingerprint), labels: pairsToLabels(s.Labels)})
			stats.series++
		case rec.Stream != nil:
			if err := endStream(); err != nil {
				return stats, err
			}
			if !fingerprintsRestored {
				if err := b.restoreFingerprints(series, &buf); err != nil {
					return stats, err
				}
				fingerprintsRestored = true
			}
			if cur, err = b.restoreStream(rec.Stream); err != nil {
				return stats, fmt.Errorf("failed to restore stream %d of tenant %s: %w", rec.Stream.Fingerprint, rec.Stream.Tenant, err)
			}
			want = rec.Stream.Chunks
			stats.streams++
		case rec.Chunk != nil:
			if cur == nil || int64(len(cur.chunks)) == want {
				return stats, errors.New("the snapshot has a chunk record that no stream record announced")
			}
			c, err := b.restoreChunk(cur, rec.Chunk, now)
			if err != nil {
				return stats, fmt.Errorf("failed to restore chunk %d of stream %d of tenant %s: %w", len(cur.chunks), cur.fp, cur.tenant.id, err)
			}
			if c.closed {
				stats.unflushed++
			} else {
				stats.open++
			}
		case rec.Trailer != nil:
			if err := endStream(); err != nil {
				return stats, err
			}
			if !fingerprintsRestored {
				if err := b.restoreFingerprints(series, &buf); err != nil {
					return stats, err
				}
			}
			t := rec.Trailer
			chunks := stats.open + stats.unflushed
			if t.Series != stats.series || t.Streams != stats.streams || t.Chunks != chunks {
				return stats, fmt.Errorf("the snapshot holds %d series, %d streams and %d chunks, but its trailer says %d, %d and %d", stats.series, stats.streams, chunks, t.Series, t.Streams, t.Chunks)
			}
			if t.Series != cp.Snapshot.Series || t.Streams != cp.Snapshot.Streams || t.Chunks != cp.Snapshot.Chunks {
				return stats, fmt.Errorf("the snapshot holds %d series, %d streams and %d chunks, but its checkpoint says %d, %d and %d", t.Series, t.Streams, t.Chunks, cp.Snapshot.Series, cp.Snapshot.Streams, cp.Snapshot.Chunks)
			}
			if _, err := rr.next(); !errors.Is(err, io.EOF) {
				return stats, fmt.Errorf("the snapshot goes on after its trailer: %w", err)
			}
			return stats, nil
		default:
			return stats, errors.New("the snapshot has an empty record")
		}
	}
}

func pairsToLabels(pairs []checkpointpb.LabelPair) labels.Labels {
	b := labels.NewScratchBuilder(len(pairs))
	for _, p := range pairs {
		b.Add(p.Name, p.Value)
	}
	b.Sort()
	return b.Labels()
}

// restoreFingerprints rebuilds the labels by fingerprint and the mapper of
// each tenant. The mapper keeps no state of its own that the labels by
// fingerprint do not hold: a fingerprint maps a stream if it differs from the
// stream's raw fingerprint, or if the raw one is in the mapper's reserved
// range. Mapped fingerprints are handed out in increasing order, and
// labelsByFP never drops one, so mapping the streams again in that order
// rebuilds the same mappings. buf is a hash buffer.
func (b *builder) restoreFingerprints(series map[string][]seriesCut, buf *[]byte) error {
	for id, all := range series {
		t := b.tenant(id)
		var mapped []seriesCut
		for _, s := range all {
			if _, ok := t.labelsByFP[s.fp]; ok {
				return fmt.Errorf("the snapshot has fingerprint %d of tenant %s twice", s.fp, id)
			}
			var raw uint64
			raw, *buf = b.hash(s.labels, *buf)
			if model.Fingerprint(raw) == s.fp && raw > maxMappedFP {
				t.labelsByFP[s.fp] = s.labels
				continue
			}
			mapped = append(mapped, s)
		}
		slices.SortFunc(mapped, func(a, b seriesCut) int { return cmpFP(a.fp, b.fp) })
		for _, s := range mapped {
			var raw uint64
			raw, *buf = b.hash(s.labels, *buf)
			if got := t.mapper.MapFP(model.Fingerprint(raw), s.labels); got != s.fp {
				return fmt.Errorf("the mapper gives stream %s of tenant %s fingerprint %d, but the snapshot has %d", s.labels, id, got, s.fp)
			}
			t.labelsByFP[s.fp] = s.labels
		}
	}
	return nil
}

// restoreStream adds the stream of rec to its tenant, without chunks: the
// chunk records that follow it add them.
func (b *builder) restoreStream(rec *checkpointpb.Stream) (*stream, error) {
	t := b.tenant(rec.Tenant)
	fp := model.Fingerprint(rec.Fingerprint)
	ls, ok := t.labelsByFP[fp]
	if !ok {
		return nil, errors.New("the snapshot has no series for the stream")
	}
	if _, ok := t.streams[fp]; ok {
		return nil, errors.New("the snapshot has the stream twice")
	}
	if rec.Chunks < 0 {
		return nil, fmt.Errorf("the stream record says %d chunks", rec.Chunks)
	}
	s := newStream(t, fp, ls)
	if rec.HasLast {
		s.last.ts, s.last.line = rec.LastTimestamp, rec.LastLine
		for _, p := range rec.LastStructuredMetadata {
			s.last.metadata = append(s.last.metadata, push.LabelAdapter{Name: p.Name, Value: p.Value})
		}
		s.highest = rec.Highest
	}
	t.streams[fp] = s
	return s, nil
}

// restoreChunk adds the chunk of rc to s, after its other chunks.
func (b *builder) restoreChunk(s *stream, rc *checkpointpb.Chunk, now time.Time) (*chunkDesc, error) {
	// Finalized chunks come first, then at most one open chunk.
	if n := len(s.chunks); n > 0 && !s.chunks[n-1].closed {
		return nil, errors.New("the stream has a chunk after its open chunk")
	}
	period, err := b.schemaCfg.SchemaForTime(model.TimeFromUnixNano(rc.From.UnixNano()))
	if err != nil {
		return nil, fmt.Errorf("no schema period holds the chunk: %w", err)
	}
	format, headFmt, err := period.ChunkFormat()
	if err != nil {
		return nil, err
	}
	// The format byte follows the 4-byte magic number.
	if len(rc.Data) < 5 || rc.Data[4] != format {
		return nil, fmt.Errorf("the chunk is not in format %d of its schema period from %s", format, period.From)
	}
	mc, err := chunkenc.MemchunkFromCheckpoint(rc.Data, rc.Head, headFmt, b.cfg.BlockSize, b.cfg.TargetChunkSize)
	if err != nil {
		return nil, fmt.Errorf("failed to decode the chunk: %w", err)
	}
	if mc.Size() != int(rc.Entries) {
		return nil, fmt.Errorf("the chunk has %d entries, but the snapshot says %d", mc.Size(), rc.Entries)
	}
	c := &chunkDesc{
		mc:           mc,
		period:       period.From,
		format:       format,
		from:         rc.From,
		through:      rc.Through,
		newestRecord: rc.NewestRecord,
		lastUpdated:  now,
		entries:      int(rc.Entries),
		bytes:        int(rc.UncompressedBytes),
		closed:       rc.Closed,
		reason:       rc.Reason,
	}
	s.chunks = append(s.chunks, c)
	if c.closed {
		b.metrics.unflushedChunks.Inc()
		b.metrics.unflushedBytes.Add(float64(c.bytes))
	} else {
		b.metrics.openChunks.Inc()
		b.metrics.openEntries.Add(float64(c.entries))
		b.metrics.openBytes.Add(float64(c.bytes))
	}
	return c, nil
}

// A recordReader reads length-prefixed records.
type recordReader struct {
	r   *bufio.Reader
	buf []byte
}

// next returns the next record, or io.EOF at the end of a whole record.
func (rr *recordReader) next() (*checkpointpb.Record, error) {
	size, err := binary.ReadUvarint(rr.r)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("failed to read a snapshot record: %w", err)
	}
	if size > maxSnapshotRecord {
		return nil, fmt.Errorf("a snapshot record has %d bytes, more than %d", size, maxSnapshotRecord)
	}
	rr.buf = slices.Grow(rr.buf[:0], int(size))[:size]
	if _, err := io.ReadFull(rr.r, rr.buf); err != nil {
		return nil, fmt.Errorf("failed to read a snapshot record: %w", io.ErrUnexpectedEOF)
	}
	var rec checkpointpb.Record
	if err := rec.Unmarshal(rr.buf); err != nil {
		return nil, fmt.Errorf("failed to decode a snapshot record: %w", err)
	}
	return &rec, nil
}
