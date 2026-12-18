package chunkbuilder

import (
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"go.uber.org/atomic"
)

// checkpointsKept is how many checkpoints a chunk-builder keeps, so a start
// can use the previous one if the newest is corrupt.
const checkpointsKept = 2

// A checkpointer writes checkpoints of the builder's state to a local
// directory. It never commits anything: a start uses a checkpoint only if the
// positions topic agrees with it, and otherwise resumes from the low
// watermark (see restoreCheckpoint).
type checkpointer struct {
	dir     string
	builder *builder
	// header is the header of every checkpoint, without its offset and time.
	header  checkpointHeader
	next    *atomic.Int64
	shipped func() uint64
	// seq is the sequence number of the newest checkpoint in dir.
	seq     uint64
	metrics *metrics
	logger  log.Logger
	// beforeCheckpoint runs before each checkpoint, and afterCheckpoint after
	// each one that succeeded, or are nil.
	beforeCheckpoint func()
	afterCheckpoint  func()
	// restored is the checkpoint that the start restored, or 0, which the
	// checkpointer keeps until recorded reports that this run produced a
	// positions record (see keepRestored).
	restored uint64
	recorded func() bool
}

// newCheckpointer returns a checkpointer that writes to dir, which it creates,
// after the newest checkpoint there. next is the next offset to consume, and
// shipped the newest generation of the TSDB head that shipped.
func newCheckpointer(dir string, header checkpointHeader, b *builder, next *atomic.Int64, shipped func() uint64, m *metrics, logger log.Logger) (*checkpointer, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create the checkpoint directory: %w", err)
	}
	seqs, err := checkpointFiles(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to list the checkpoints: %w", err)
	}
	c := &checkpointer{dir: dir, builder: b, header: header, next: next, shipped: shipped, metrics: m, logger: logger}
	if len(seqs) > 0 {
		c.seq = seqs[0]
	}
	return c, nil
}

// checkpoint writes a checkpoint of the builder's state at now, then removes
// the checkpoints before the newest kept. It reads the next offset C first,
// then the shipped generation, then each stream, as a walk does, so the
// checkpoint holds every entry of the records before C that is not durable.
// It is never called concurrently.
func (c *checkpointer) checkpoint(now time.Time) error {
	start := time.Now()
	next := c.next.Load()
	if next < 0 {
		// Nothing was restored or consumed yet.
		return nil
	}
	if c.beforeCheckpoint != nil {
		c.beforeCheckpoint()
	}
	shipped := c.shipped()
	h := c.header
	h.next, h.created = next, now
	size, chunks, stats, err := c.write(h, shipped)
	if err != nil {
		c.metrics.checkpointFailures.Inc()
		return err
	}
	c.metrics.checkpointDuration.Observe(time.Since(start).Seconds())
	c.metrics.checkpointBytes.Set(float64(size))
	c.metrics.checkpointChunks.Set(float64(chunks))
	c.metrics.checkpointDataBytes.Set(float64(stats.dataBytes))
	c.metrics.checkpointHeadBytes.Set(float64(stats.headBytes))
	c.metrics.checkpointHeadEntries.Set(float64(stats.headEntries))
	c.metrics.lastCheckpoint.Set(float64(now.Unix()))
	level.Info(c.logger).Log("msg", "checkpointed", "seq", c.seq, "next_offset", next, "chunks", chunks, "bytes", size, "duration", time.Since(start))
	if c.afterCheckpoint != nil {
		c.afterCheckpoint()
	}
	if c.restored != 0 && c.recorded != nil && c.recorded() {
		c.restored = 0
	}
	if err := removeCheckpoints(c.dir, checkpointsKept, c.restored); err != nil {
		level.Warn(c.logger).Log("msg", "failed to remove old checkpoints", "err", err)
	}
	return nil
}

// keepRestored keeps seq, the checkpoint that the start restored, besides the
// newest ones, until recorded reports that this run produced a positions
// record. A start uses a checkpoint only with a record of its run, so until
// then no checkpoint of this run can be restored, and seq may be the only
// one that a start could use: the newest ones may be this run's and others
// that the start ignored, such as a corrupt one.
func (c *checkpointer) keepRestored(seq uint64, recorded func() bool) {
	c.restored, c.recorded = seq, recorded
}

func (c *checkpointer) write(h checkpointHeader, shipped uint64) (size int64, chunks int, stats checkpointStats, err error) {
	w, err := createCheckpoint(c.dir, c.seq+1, h)
	if err != nil {
		return 0, 0, stats, fmt.Errorf("failed to create the checkpoint: %w", err)
	}
	if err := c.builder.writeCheckpoint(w, shipped); err != nil {
		w.abort()
		return 0, 0, stats, fmt.Errorf("failed to write the checkpoint: %w", err)
	}
	chunks, stats = w.trailer.chunks, w.stats
	if size, err = w.finish(); err != nil {
		return 0, 0, stats, fmt.Errorf("failed to finish the checkpoint: %w", err)
	}
	c.seq++
	return size, chunks, stats, nil
}

// remove removes every checkpoint, as a stop does once everything is durable,
// so no later start of this directory resumes from a checkpoint that another
// owner of the partition may have overtaken.
func (c *checkpointer) remove() {
	if err := removeCheckpoints(c.dir, 0, 0); err != nil {
		level.Warn(c.logger).Log("msg", "failed to remove the checkpoints", "err", err)
	}
}

// writeCheckpoint writes the builder's state to w: each stream under its own
// lock, with no global pause, then the retired positions and the carried
// skips, as a walk visits them. As the walk, it carries the skips of the
// streams that this run has not seen only: a stream that it saw has its own
// position. The caller read the next offset, then shipped, before calling it.
func (b *builder) writeCheckpoint(w *checkpointWriter, shipped uint64) error {
	seen := map[uint64]struct{}{}
	for _, t := range b.tenantList() {
		for _, s := range t.streamList() {
			if err := s.writeCheckpoint(w, shipped); err != nil {
				return fmt.Errorf("the stream %s of the tenant %s: %w", s.labels, t.id, err)
			}
			seen[s.key] = struct{}{}
		}
	}
	b.retiredMtx.Lock()
	retired := maps.Clone(b.retired)
	b.retiredMtx.Unlock()
	for key, p := range retired {
		if err := w.retired(key, p); err != nil {
			return err
		}
		seen[key] = struct{}{}
	}
	if skips := b.skips.Load(); skips != nil {
		for key, p := range skips.positions {
			if _, ok := seen[key]; ok {
				continue
			}
			if err := w.skip(key, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeCheckpoint writes s to w as a checkpoint holds it, with its chunks and
// pending refs, under its lock. It writes the chunks' blocks straight from
// where they are, the block store's mappings or the heap, so nothing of them
// is copied or kept once the lock is released; only the chunks' forms and
// heads go through w's buffers, which it reuses.
func (s *stream) writeCheckpoint(w *checkpointWriter, shipped uint64) error {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	durable, _, _ := s.durable(shipped)
	cs := checkpointStream{
		tenant:  s.tenant.id,
		labels:  s.labels.String(),
		fp:      uint64(s.fp),
		next:    s.next,
		durable: durable,
		last:    s.last,
	}
	if err := w.stream(&cs, len(s.chunks), len(s.pending)); err != nil {
		return err
	}
	for _, c := range s.chunks {
		if err := c.writeCheckpoint(w); err != nil {
			return err
		}
	}
	for i := range s.pending {
		if err := w.pending(&s.pending[i]); err != nil {
			return err
		}
	}
	return nil
}

// writeCheckpoint writes c to w as a checkpoint holds it. Its stream must be
// locked, so no push appends to it. A finalized chunk may be encoding on a
// flush worker, which closes it, so it also holds the chunk's encodeMtx.
func (c *chunkDesc) writeCheckpoint(w *checkpointWriter) error {
	if c.closed {
		c.encodeMtx.Lock()
		defer c.encodeMtx.Unlock()
	}
	// A checkpoint never holds blocks that a chunk file lost, which a
	// restore would build into a chunk.
	if c.store != nil {
		if err := c.store.verify(false); err != nil {
			return err
		}
	}
	// The head's checkpoint ignores write errors, so it writes to buffers,
	// which never fail.
	w.form.Reset()
	w.head.Reset()
	infos, err := c.mc.SerializeForCheckpointWithoutBlocksTo(&w.form, &w.head)
	if err != nil {
		return fmt.Errorf("failed to serialize a chunk: %w", err)
	}
	blocks := w.blocks[:0]
	for _, b := range infos {
		blocks = append(blocks, checkpointBlock{n: len(b.Bytes), data: b.Bytes, numEntries: b.NumEntries, minT: b.MinT, maxT: b.MaxT, uncompressedSize: b.UncompressedSize})
	}
	w.blocks = blocks
	return w.chunk(&checkpointChunk{
		period:       int64(c.period.Time),
		format:       c.format,
		from:         c.from,
		through:      c.through,
		newestRecord: c.newestRecord,
		startRecord:  c.startRecord,
		start:        c.start,
		closed:       c.closed,
		reason:       c.reason,
		data:         w.form.Bytes(),
		head:         w.head.Bytes(),
		blocks:       blocks,
	})
}
