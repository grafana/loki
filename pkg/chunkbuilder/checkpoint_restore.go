package chunkbuilder

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

// Why a start ignores a checkpoint.
const (
	// The file is truncated, fails a checksum, or cannot be read.
	checkpointIgnoredCorrupt = "corrupt"
	// Another topic, topic ID or partition.
	checkpointIgnoredTopic = "topic"
	// Other settings that shape chunks.
	checkpointIgnoredSettings = "settings"
	// The newest positions record is of another run, or there is none.
	checkpointIgnoredRun = "run"
	// The checkpoint's next offset is past the end of the partition.
	checkpointIgnoredPastEnd = "past_end"
	// The consumer group's commit is past the record's W.
	checkpointIgnoredCommitted = "committed"
	// It references a block of a block store instead of holding it.
	checkpointIgnoredBlocks = "blocks"
)

var checkpointIgnoredReasons = []string{checkpointIgnoredCorrupt, checkpointIgnoredTopic, checkpointIgnoredSettings, checkpointIgnoredRun, checkpointIgnoredPastEnd, checkpointIgnoredCommitted, checkpointIgnoredBlocks}

// errUnusableCheckpoint ends the read of a checkpoint that a start cannot use.
var errUnusableCheckpoint = errors.New("the start cannot use the checkpoint")

// A checkpointLoader finds and rebuilds the checkpoint that a start restores.
type checkpointLoader struct {
	dir string
	// want holds the topic, its ID, the partition and the settings that a
	// checkpoint must have.
	want checkpointHeader
	// now is the time of the restored chunks' last append, so the sweep
	// measures their idle period from the start.
	now func() time.Time
}

// A restoredCheckpoint is a checkpoint that a start rebuilt, before its streams
// join the builder.
type restoredCheckpoint struct {
	header  checkpointHeader
	seq     uint64
	streams []restoredStream
	// positions are the durable positions that the consumers skip each
	// stream's entries before: those of the newer of the record and the
	// checkpoint, the retired positions and carried skips of the checkpoint
	// otherwise. A restored stream skips the entries it holds itself.
	positions map[uint64]position
	// chunks and pending count the restored chunks and pending refs, and
	// dropped the streams whose every entry was durable.
	chunks, pending, dropped int
}

// A restoredStream is a stream of a checkpoint, whose labels hash to raw.
type restoredStream struct {
	s   *stream
	raw uint64
}

// load returns the newest checkpoint that a start can restore with rec, the
// newest usable positions record, and committed, the consumer group's
// committed offset, rebuilt, or nil. It tries each checkpoint,
// newest first, and counts each one it ignores. A start uses a checkpoint only
// if its header matches, and rec is of its run: then rec's positions fall on
// the checkpoint's chunk boundaries, since the run's chunks only grow after
// the checkpoint, so a chunk that starts before a durable position is durable
// as a whole.
func (l *checkpointLoader) load(b *builder, rec *positionsRecord, committed, partitionEnd int64, logger log.Logger) *restoredCheckpoint {
	seqs, err := checkpointFiles(l.dir)
	if err != nil {
		level.Warn(logger).Log("msg", "failed to list the checkpoints, so the start restores none", "dir", l.dir, "err", err)
		return nil
	}
	for _, seq := range seqs {
		k, reason, err := l.read(seq, b, rec, committed, partitionEnd)
		if reason == "" {
			return k
		}
		b.metrics.checkpointsIgnored.WithLabelValues(reason).Inc()
		level.Warn(logger).Log("msg", "ignoring a checkpoint", "seq", seq, "reason", reason, "err", err)
	}
	return nil
}

// read rebuilds the checkpoint seq, or returns why a start ignores it.
func (l *checkpointLoader) read(seq uint64, b *builder, rec *positionsRecord, committed, partitionEnd int64) (*restoredCheckpoint, string, error) {
	k := &restoredCheckpoint{seq: seq, positions: map[uint64]position{}}
	reason := ""
	type streamID struct {
		tenant string
		fp     uint64
	}
	ids := map[streamID]struct{}{}
	now := l.now()
	var buf []byte
	_, err := readCheckpoint(filepath.Join(l.dir, checkpointName(seq)), checkpointVisitor{
		header: func(h checkpointHeader) error {
			if reason = l.unusable(h, rec, committed, partitionEnd); reason != "" {
				return errUnusableCheckpoint
			}
			k.header = h
			return nil
		},
		stream: func(cs checkpointStream) error {
			id := streamID{tenant: cs.tenant, fp: cs.fp}
			if _, ok := ids[id]; ok {
				return fmt.Errorf("%w: two streams of the tenant %s with the fingerprint %d", errCorruptCheckpoint, cs.tenant, cs.fp)
			}
			ids[id] = struct{}{}
			return k.restoreStream(b, cs, rec, now, &buf)
		},
		retired: func(key uint64, p position) { addPosition(k.positions, key, p) },
		skip:    func(key uint64, p position) { addPosition(k.positions, key, p) },
	})
	switch {
	case reason != "":
		k.release()
		return nil, reason, nil
	case errors.Is(err, errBadBlock):
		k.release()
		return nil, checkpointIgnoredBlocks, err
	case err != nil:
		k.release()
		return nil, checkpointIgnoredCorrupt, err
	}
	// Both are of one run, whose durable positions only move forward, so the
	// newer one knows every position that the older one does, or W passed
	// it. A stream's position in the older one is lower, and starting from it
	// would build again chunks that the run made durable since, under other
	// keys if the start is past their first entry. Taking one source, rather
	// than the higher position of the two, keeps a key collision safe: each
	// source keeps the lower position of colliding streams.
	if recordIsNewer(rec, k.header) {
		k.positions = maps.Clone(rec.positions)
	}
	return k, "", nil
}

// recordIsNewer reports whether rec, a positions record of the run of the
// checkpoint with header h, is newer than the checkpoint: written later, or
// at the same time after more records.
func recordIsNewer(rec *positionsRecord, h checkpointHeader) bool {
	if !rec.created.Equal(h.created) {
		return rec.created.After(h.created)
	}
	return rec.next > h.next
}

// unusable returns why a start with rec, the newest usable positions record,
// and committed, the consumer group's committed offset, cannot use a
// checkpoint with header h, or "".
func (l *checkpointLoader) unusable(h checkpointHeader, rec *positionsRecord, committed, partitionEnd int64) string {
	switch {
	case h.topic != l.want.topic || h.topicID != l.want.topicID || h.partition != l.want.partition:
		return checkpointIgnoredTopic
	case h.settings != l.want.settings:
		return checkpointIgnoredSettings
	case rec == nil || rec.run != h.run:
		// Another run wrote positions since the checkpoint, so its chunks
		// may start elsewhere than the checkpoint's.
		return checkpointIgnoredRun
	case h.next > partitionEnd:
		return checkpointIgnoredPastEnd
	case committed+1 > rec.low:
		// A commit follows a record, so only a start moves it past the
		// newest record's W: one from the end of the partition, or one
		// after retention deleted records. The partition resumes after the
		// commit, so the checkpoint's chunks would miss the records between
		// its C and the commit.
		return checkpointIgnoredCommitted
	}
	return ""
}

// release releases the chunks of the restored streams, for a checkpoint that
// the start does not install: it closes their files.
func (k *restoredCheckpoint) release() {
	for _, rs := range k.streams {
		for _, c := range rs.s.chunks {
			c.release()
		}
	}
	k.streams = nil
}

// restoreStream rebuilds cs, a stream of the checkpoint, without what rec, the
// newest record of the checkpoint's run, says is durable: every entry before
// the record's W, and before the stream's position in it. The checkpoint and
// the record are of one run, so a chunk or a pending ref that starts before
// that is durable as a whole. A stream whose every entry is durable is dropped,
// and the start skips its entries before its position in the record.
//
// Each chunk moves to a file of its own as soon as it is rebuilt, with its
// blocks, head and symbols, so nothing references the checkpoint records it
// was read from once the stream is restored. So the heap holds one stream's
// records at a time, not the whole checkpoint, which may be larger than the
// heap of a running chunk-builder. A failure releases the stream's chunks.
func (k *restoredCheckpoint) restoreStream(b *builder, cs checkpointStream, rec *positionsRecord, now time.Time, buf *[]byte) (err error) {
	ls, err := syntax.ParseLabels(cs.labels)
	if err != nil {
		return fmt.Errorf("%w: the labels %s: %v", errCorruptCheckpoint, cs.labels, err)
	}
	var raw uint64
	raw, *buf = ls.HashWithoutLabels(*buf)
	// install moves the stream to the builder's tenant.
	s := newStream(&tenant{id: cs.tenant}, model.Fingerprint(cs.fp), raw, ls)

	durable := laterPosition(cs.durable, position{offset: rec.low})
	if p, ok := rec.positions[s.key]; ok {
		durable = laterPosition(durable, p)
	}
	if cs.next.before(durable) {
		k.dropped++
		return nil
	}
	s.next, s.held, s.last, s.highest = cs.next, cs.next, cs.last, cs.last.ts
	for _, p := range cs.pending {
		if p.start.before(durable) {
			continue
		}
		// No head holds the ref until install indexes it.
		p.gen = math.MaxUint64
		s.pending = append(s.pending, p)
	}
	defer func() {
		if err != nil {
			for _, c := range s.chunks {
				c.release()
			}
		}
	}()
	for i, cc := range cs.chunks {
		if !cc.closed && i != len(cs.chunks)-1 {
			return fmt.Errorf("%w: an open chunk before the last chunk of the stream %s", errCorruptCheckpoint, cs.labels)
		}
		if cc.start.before(durable) {
			continue
		}
		c, err := restoreChunk(b.cfg, b.schemaCfg, cc, now)
		if err != nil {
			return fmt.Errorf("the stream %s: %w", cs.labels, err)
		}
		c.setStore(b.blockStores, s.key)
		s.chunks = append(s.chunks, c)
		if c.through.After(s.highest) {
			s.highest = c.through
		}
	}
	k.chunks += len(s.chunks)
	k.pending += len(s.pending)
	k.streams = append(k.streams, restoredStream{s: s, raw: raw})
	return nil
}

// restoreChunk rebuilds cc, a chunk of a checkpoint, as appended to last at
// now, with its blocks on the heap.
func restoreChunk(cfg Config, schemaCfg config.SchemaConfig, cc checkpointChunk, now time.Time) (*chunkDesc, error) {
	period, ok := periodStartingAt(schemaCfg, cc.period)
	if !ok {
		return nil, fmt.Errorf("%w: no schema period starts at %d", errCorruptCheckpoint, cc.period)
	}
	format, headFmt, err := period.ChunkFormat()
	if err != nil {
		return nil, err
	}
	if format != cc.format {
		return nil, fmt.Errorf("%w: a chunk of format %d in a period of format %d", errCorruptCheckpoint, cc.format, format)
	}
	mc, err := memchunkFromCheckpoint(cfg, cc, headFmt)
	if err != nil {
		return nil, err
	}
	return &chunkDesc{
		mc:           mc,
		period:       period.From,
		format:       format,
		from:         cc.from,
		through:      cc.through,
		newestRecord: cc.newestRecord,
		start:        cc.start,
		startRecord:  cc.startRecord,
		lastUpdated:  now,
		entries:      mc.Size(),
		bytes:        mc.UncompressedSize(),
		closed:       cc.closed,
		reason:       cc.reason,
	}, nil
}

// memchunkFromCheckpoint rebuilds the MemChunk of cc: from its own form, which
// holds its blocks in version 1, or from its form and its blocks, which the
// checkpoint holds.
func memchunkFromCheckpoint(cfg Config, cc checkpointChunk, headFmt chunkenc.HeadBlockFmt) (*chunkenc.MemChunk, error) {
	if len(cc.blocks) == 0 {
		mc, err := chunkenc.MemchunkFromCheckpoint(cc.data, cc.head, headFmt, cfg.BlockSize, cfg.TargetChunkSize)
		if err != nil {
			return nil, fmt.Errorf("%w: a chunk: %v", errCorruptCheckpoint, err)
		}
		return mc, nil
	}
	blocks := make([]chunkenc.BlockInfo, len(cc.blocks))
	for i, b := range cc.blocks {
		if b.ref != 0 {
			return nil, errBadBlock
		}
		blocks[i] = chunkenc.BlockInfo{Bytes: b.data, NumEntries: b.numEntries, MinT: b.minT, MaxT: b.maxT, UncompressedSize: b.uncompressedSize}
	}
	mc, err := chunkenc.MemchunkFromCheckpointWithoutBlocks(cc.data, cc.head, blocks, headFmt, cfg.BlockSize, cfg.TargetChunkSize, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: a chunk: %v", errCorruptCheckpoint, err)
	}
	return mc, nil
}

// periodStartingAt returns the schema period that starts at from.
func periodStartingAt(schemaCfg config.SchemaConfig, from int64) (config.PeriodConfig, bool) {
	for _, p := range schemaCfg.Configs {
		if int64(p.From.Time) == from {
			return p, true
		}
	}
	return config.PeriodConfig{}, false
}

// install adds the restored streams to b, as streams of this run. It indexes
// their pending refs in h, the TSDB head of this run, so they are durable once
// it ships: the run that uploaded them may never have shipped its head. A ref
// that it did ship after the checkpoint is then in two files, which readers
// dedupe, since it is the same chunk. It queues the flushes of the finalized
// chunks. It must be called before anything consumes, sweeps or flushes.
func (k *restoredCheckpoint) install(b *builder, h *head) {
	m := b.metrics
	for _, rs := range k.streams {
		s := rs.s
		t := b.tenant(s.tenant.id)
		t.consistencyMtx.Lock()
		// A mapped fingerprint stays mapped, so the stream keeps its chunk
		// keys and series.
		t.mapper.Restore(model.Fingerprint(rs.raw), s.labels, s.fp)
		s.tenant = t
		t.streams[s.fp] = s
		t.consistencyMtx.Unlock()

		s.chunkMtx.Lock()
		for i := range s.pending {
			s.pending[i].gen = h.append(t.id, s.labels, s.fp, s.pending[i].meta)
		}
		for _, c := range s.chunks {
			if c.closed {
				m.unflushedChunks.Inc()
				m.unflushedBytes.Add(float64(c.bytes))
				continue
			}
			m.openChunks.Inc()
			m.openEntries.Add(float64(c.entries))
			m.openBytes.Add(float64(c.bytes))
		}
		if s.hasUnflushed() {
			b.enqueue(t.id, s.fp, s.oldestFrom())
		}
		s.chunkMtx.Unlock()
	}
	m.checkpointRestoredChunks.Set(float64(k.chunks + k.pending))
}

// checkpointStart returns where a start that restores k resumes, with
// committed, the consumer group's committed offset, and rec, the newest
// record, of k's run: at the higher of k's next offset C, the committed
// offset plus one and the record's W, so it consumes again only what the
// checkpoint does not hold. It skips each stream's entries before its
// position in k.
func checkpointStart(committed int64, rec *positionsRecord, k *restoredCheckpoint, partitionStart int64) startPlan {
	plan := startPlan{start: max(committed+1, rec.low, k.header.next), path: startFromCheckpoint}
	if plan.start < partitionStart {
		plan.lost = partitionStart - plan.start
		plan.start = partitionStart
	}
	plan.skips = newSkipMap(k.positions, plan.start)
	plan.replayed = max(max(rec.next, k.header.next)-plan.start, 0)
	return plan
}

// laterPosition returns the later of p and q.
func laterPosition(p, q position) position {
	if p.before(q) {
		return q
	}
	return p
}
