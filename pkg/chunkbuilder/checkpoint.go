package chunkbuilder

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"slices"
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
	// blocks is the block store, whose blocks the checkpoints reference, or
	// nil.
	blocks checkpointBlocks
}

// checkpointBlocks is what a checkpointer needs of the block store, so the
// blocks that its checkpoints reference stay until no kept checkpoint does.
type checkpointBlocks interface {
	beginCheckpoint(seq uint64)
	sync() error
	checkpointDone(seq uint64)
	cool()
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
	c.metrics.checkpointStoredBlockBytes.Set(float64(stats.storedBytes))
	c.metrics.lastCheckpoint.Set(float64(now.Unix()))
	level.Info(c.logger).Log("msg", "checkpointed", "seq", c.seq, "next_offset", next, "chunks", chunks, "bytes", size, "duration", time.Since(start))
	if c.blocks != nil {
		c.blocks.checkpointDone(c.seq)
		// The checkpoint may have read blocks, which makes their pages
		// recently used again.
		c.blocks.cool()
	}
	if err := removeCheckpoints(c.dir, checkpointsKept); err != nil {
		level.Warn(c.logger).Log("msg", "failed to remove old checkpoints", "err", err)
	}
	return nil
}

func (c *checkpointer) write(h checkpointHeader, shipped uint64) (size int64, chunks int, stats checkpointStats, err error) {
	if c.blocks != nil {
		c.blocks.beginCheckpoint(c.seq + 1)
	}
	w, err := createCheckpoint(c.dir, c.seq+1, h)
	if err != nil {
		return 0, 0, stats, fmt.Errorf("failed to create the checkpoint: %w", err)
	}
	if err := c.builder.writeCheckpoint(w, shipped); err != nil {
		w.abort()
		return 0, 0, stats, fmt.Errorf("failed to write the checkpoint: %w", err)
	}
	if c.blocks != nil {
		// The checkpoint references blocks, which must be durable before
		// it is.
		if err := c.blocks.sync(); err != nil {
			w.abort()
			return 0, 0, stats, fmt.Errorf("failed to sync the block store: %w", err)
		}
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
	if err := removeCheckpoints(c.dir, 0); err != nil {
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
			cs, err := s.snapshot(shipped)
			if err != nil {
				return fmt.Errorf("the stream %s of the tenant %s: %w", s.labels, t.id, err)
			}
			if err := w.stream(&cs); err != nil {
				return err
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

// snapshot returns s as a checkpoint holds it, under its lock. It copies the
// chunks' data, so the checkpoint is written after the lock is released.
func (s *stream) snapshot(shipped uint64) (checkpointStream, error) {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	durable, _, _ := s.durable(shipped)
	cs := checkpointStream{
		tenant:  s.tenant.id,
		labels:  s.labels.String(),
		fp:      uint64(s.fp),
		next:    s.next,
		durable: durable,
		last:    lastEntry{ts: s.last.ts, line: s.last.line, metadata: slices.Clone(s.last.metadata)},
		pending: slices.Clone(s.pending),
		chunks:  make([]checkpointChunk, 0, len(s.chunks)),
	}
	for _, c := range s.chunks {
		cc, err := c.snapshot()
		if err != nil {
			return checkpointStream{}, err
		}
		cs.chunks = append(cs.chunks, cc)
	}
	return cs, nil
}

// snapshot returns c as a checkpoint holds it. Its stream must be locked, so
// no push appends to it. A finalized chunk may be encoding on a flush worker,
// which closes it, so it also holds the chunk's encodeMtx.
func (c *chunkDesc) snapshot() (checkpointChunk, error) {
	if c.closed {
		c.encodeMtx.Lock()
		defer c.encodeMtx.Unlock()
	}
	// The head's checkpoint ignores write errors, so it writes to buffers,
	// which never fail. The cut blocks are written apart: the checkpoint
	// references those of the block store, and holds the others. A block's
	// bytes never change, so they are written after the lock is released.
	var data, head bytes.Buffer
	infos, err := c.mc.SerializeForCheckpointWithoutBlocksTo(&data, &head)
	if err != nil {
		return checkpointChunk{}, fmt.Errorf("failed to serialize a chunk: %w", err)
	}
	blocks := make([]checkpointBlock, len(infos))
	for i, b := range infos {
		blocks[i] = checkpointBlock{ref: b.Ref, n: len(b.Bytes), numEntries: b.NumEntries, minT: b.MinT, maxT: b.MaxT, uncompressedSize: b.UncompressedSize}
		if b.Ref == 0 {
			blocks[i].data = b.Bytes
		}
	}
	return checkpointChunk{
		period:       int64(c.period.Time),
		format:       c.format,
		from:         c.from,
		through:      c.through,
		newestRecord: c.newestRecord,
		startRecord:  c.startRecord,
		start:        c.start,
		closed:       c.closed,
		reason:       c.reason,
		data:         data.Bytes(),
		head:         head.Bytes(),
		blocks:       blocks,
	}, nil
}
