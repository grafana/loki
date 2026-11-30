package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/oklog/ulid/v2"
	"go.uber.org/atomic"
)

// maxCheckpointCheckPeriod is how often the checkpoint loop checks whether a
// checkpoint is due, as the ingester checks whether its TSDB head is due for a
// rotation. A shorter checkpoint interval is checked as often as it lasts.
const maxCheckpointCheckPeriod = time.Minute

// shutdownCheckpointRetryPeriod is how long a stop after prepare-shutdown
// waits to checkpoint again after a failure.
const shutdownCheckpointRetryPeriod = time.Second

// errFenced means another chunk-builder wrote a checkpoint of the partition,
// so this one no longer owns the lineage and must stop.
var errFenced = errors.New("another chunk-builder took over the checkpoints of the partition")

// errNotClaimed means the start did not claim the checkpoints, so there is no
// lineage to add a checkpoint to.
var errNotClaimed = errors.New("the chunk-builder did not claim the checkpoints of the partition")

// Steps of a checkpoint, at which tests stop it as if the chunk-builder
// crashed.
const (
	stepPendingStaged = "pending_staged"
	stepCut           = "cut"
	stepStaged        = "staged"
	stepSnapshot      = "snapshot"
	stepCommitted     = "committed"
	stepOffsetCommit  = "offset_commit"
)

// A checkpointer writes the checkpoints of the partition, the commit points of
// the chunk-builder. Each checkpoint stages the files of the TSDB head and the
// snapshot of the open and unflushed chunks, then writes the checkpoint with a
// conditional write, then commits its offset to the consumer group.
//
// One attempt runs at a time. An attempt that fails leaves what it staged to
// the next one, and an attempt whose checkpoint write has an unknown outcome
// leaves that write pending: the next attempt writes the same checkpoint again
// until it knows the outcome, and cuts nothing before.
type checkpointer struct {
	store     *checkpointStore
	builder   *builder
	flusher   *flusher
	indexer   *indexer
	offsets   partitionOffsets
	pos       *position
	topic     string
	partition int32
	// run identifies this process in its checkpoints.
	run      string
	maxBytes int64
	metrics  *metrics
	logger   log.Logger

	// newID returns the ID of an attempt. Every attempt has its own, so no
	// two attempts share a snapshot, and a read-back tells them apart.
	newID func() string
	// hook is called after each step of a checkpoint. Tests use it.
	hook func(step string)

	// trigger wakes the loop once the consumed bytes pass the cap.
	trigger chan struct{}
	// committedBytes is the position's consumed bytes at the cut of the last
	// checkpoint.
	committedBytes atomic.Int64

	// mtx serializes the attempts and guards the fields below.
	mtx sync.Mutex
	// last is the latest checkpoint of the lineage, which this process
	// wrote.
	last *checkpoint
	// unlisted are the files staged since last.
	unlisted []stagedFile
	// pending is a checkpoint whose write has an unknown outcome, and
	// pendingConsumed the consumed bytes at its cut.
	pending         *checkpoint
	pendingConsumed int64
	// failed reports that the last attempt failed, so the next check retries
	// it, and the cap waits for that check.
	failed bool
	// fenced is set once another chunk-builder wrote a checkpoint.
	fenced error
	// kafkaCommitted is the offset last committed to the consumer group, or
	// a negative offset if none is.
	kafkaCommitted int64
}

func newCheckpointer(store *checkpointStore, b *builder, f *flusher, ix *indexer, offsets partitionOffsets, pos *position, topic string, partition int32, run string, maxBytes int64, metrics *metrics, logger log.Logger) *checkpointer {
	return &checkpointer{
		store:     store,
		builder:   b,
		flusher:   f,
		indexer:   ix,
		offsets:   offsets,
		pos:       pos,
		topic:     topic,
		partition: partition,
		run:       run,
		maxBytes:  maxBytes,
		metrics:   metrics,
		logger:    logger,
		newID:     func() string { return ulid.Make().String() },
		hook:      func(string) {},
		trigger:   make(chan struct{}, 1),
		// The start commits the offset of the claimed checkpoint.
		kafkaCommitted: -1,
	}
}

// consumed implements position.notify. It wakes the loop once the bytes
// consumed since the last checkpoint pass the cap.
func (cp *checkpointer) consumed() {
	if cp.overCap() {
		select {
		case cp.trigger <- struct{}{}:
		default:
		}
	}
}

func (cp *checkpointer) overCap() bool {
	return cp.maxBytes > 0 && cp.pos.consumed.Load()-cp.committedBytes.Load() >= cp.maxBytes
}

// newCheckpoint returns a checkpoint of this process for an attempt.
func (cp *checkpointer) newCheckpoint(seq uint64, attempt string, now time.Time) *checkpoint {
	return &checkpoint{
		Version:   checkpointVersion,
		Topic:     cp.topic,
		Partition: cp.partition,
		Seq:       seq,
		Run:       cp.run,
		Attempt:   attempt,
		Created:   now.UTC(),
	}
}

// claim writes the first checkpoint of this process: a copy of latest, the
// latest checkpoint of the partition, or the first checkpoint of a new lineage
// that starts at startOffset if there is none. Once it exists, a chunk-builder
// that wrote latest cannot write another checkpoint, so it stops at its next
// one, and nothing deletes the snapshot that this process restores. It returns
// the checkpoint to restore.
func (cp *checkpointer) claim(ctx context.Context, latest *checkpoint, startOffset int64, now time.Time) (*checkpoint, error) {
	cp.mtx.Lock()
	defer cp.mtx.Unlock()

	attempt := cp.newID()
	var c *checkpoint
	if latest == nil {
		c = cp.newCheckpoint(1, attempt, now)
		c.NextOffset = startOffset
		ref, err := writeSnapshot(ctx, cp.store, cp.store.snapshotDir(c.Seq, attempt), cp.topic, cp.partition, startOffset, &cut{})
		if err != nil {
			return nil, err
		}
		c.Snapshot = ref
	} else {
		c = cp.newCheckpoint(latest.Seq+1, attempt, now)
		c.NextOffset = latest.NextOffset
		c.Snapshot = latest.Snapshot
	}
	if err := cp.write(ctx, c); err != nil {
		if errors.Is(err, errFenced) {
			return nil, fmt.Errorf("another chunk-builder of the partition wrote checkpoint %d while this one started: %w", c.Seq, err)
		}
		return nil, err
	}
	// The start commits the offset of the claim, once it checked it.
	cp.committed(ctx, c, nil, 0)
	return c, nil
}

// write creates c. If a checkpoint with its sequence number exists, it reads
// it back: the write landed if it is c, as when its response was lost, and
// another chunk-builder wrote it otherwise, which fences this one. It returns
// an error that does not wrap errFenced if the outcome is unknown.
func (cp *checkpointer) write(ctx context.Context, c *checkpoint) error {
	err := cp.store.create(ctx, c)
	if !errors.Is(err, errCheckpointExists) {
		return err
	}
	got, err := cp.store.read(ctx, c.Seq)
	if err != nil {
		// S3 can report a conflict with a write in progress before it lands,
		// so the checkpoint may not be readable yet.
		return fmt.Errorf("checkpoint %d exists, but it cannot be read to tell whether this chunk-builder wrote it: %w", c.Seq, err)
	}
	if got.Attempt != c.Attempt {
		return fmt.Errorf("%w: run %s wrote checkpoint %d", errFenced, got.Run, c.Seq)
	}
	return nil
}

// loop checkpoints until ctx ends: once a checkpoint period starts on the wall
// clock, once the consumed bytes pass the cap, and at every check after a
// failure. It calls fatal and returns once another chunk-builder took over.
func (cp *checkpointer) loop(ctx context.Context, fatal func(error)) {
	ticker := time.NewTicker(min(maxCheckpointCheckPeriod, cp.indexer.period))
	defer ticker.Stop()
	for {
		capped := false
		select {
		case <-ticker.C:
		case <-cp.trigger:
			capped = true
		case <-ctx.Done():
			return
		}
		err := cp.maybeCheckpoint(ctx, time.Now(), capped)
		switch {
		case errors.Is(err, errFenced):
			fatal(err)
			return
		case err != nil && ctx.Err() == nil:
			level.Error(cp.logger).Log("msg", "failed to checkpoint, the next check tries again", "err", err)
		}
	}
}

// maybeCheckpoint checkpoints if a checkpoint is due at now. capped reports
// that the cap woke the loop, which waits for the next check after a failure,
// so a store that keeps failing does not get a checkpoint per batch.
func (cp *checkpointer) maybeCheckpoint(ctx context.Context, now time.Time, capped bool) error {
	cp.mtx.Lock()
	defer cp.mtx.Unlock()
	if capped && cp.failed {
		return nil
	}
	if !cp.failed && !cp.indexer.due(now) && !cp.overCap() {
		return nil
	}
	return cp.checkpoint(ctx, now)
}

// checkpointOnce makes one attempt to checkpoint, whether a checkpoint is due
// or not. A stop without prepare-shutdown calls it once nothing consumes or
// flushes, so the next start consumes little again.
func (cp *checkpointer) checkpointOnce(ctx context.Context) error {
	cp.mtx.Lock()
	defer cp.mtx.Unlock()
	return cp.checkpoint(ctx, time.Now())
}

// checkpointUntilCommitted checkpoints until a checkpoint commits, trying
// again every shutdownCheckpointRetryPeriod, as the flush on shutdown retries
// its flushes. A stop after prepare-shutdown calls it once the flush on
// shutdown drained, so a checkpoint lists the files of the last chunks: the
// chunk-builder is not expected to run again. It stops trying once another
// chunk-builder took over.
func (cp *checkpointer) checkpointUntilCommitted() error {
	for {
		err := cp.checkpointOnce(context.Background())
		if err == nil || errors.Is(err, errFenced) || errors.Is(err, errNotClaimed) {
			return err
		}
		level.Warn(cp.logger).Log("msg", "failed to checkpoint on shutdown, trying again", "err", err)
		time.Sleep(shutdownCheckpointRetryPeriod)
	}
}

// checkpoint runs an attempt at now. It must be called with mtx held.
func (cp *checkpointer) checkpoint(ctx context.Context, now time.Time) (err error) {
	defer func() {
		cp.failed = err != nil
		if err != nil && !errors.Is(err, errFenced) {
			cp.metrics.checkpointFailures.Inc()
		}
	}()
	if cp.fenced != nil {
		return cp.fenced
	}
	if cp.last == nil {
		return errNotClaimed
	}
	start := time.Now()
	if cp.pending != nil {
		if err := cp.resolve(ctx); err != nil {
			return err
		}
	}
	// A head whose staging failed is staged first, so at most one rotated
	// head waits, as in the ingester.
	if err := cp.stagePending(ctx); err != nil {
		return err
	}
	cp.hook(stepPendingStaged)
	if cp.pos.next.Load() == cp.last.NextOffset && cp.indexer.head.chunkCount() == 0 && len(cp.unlisted) == 0 {
		// Nothing was consumed or indexed since the last checkpoint, so a
		// restart from it rebuilds the same state. The offset commit still
		// checks that no other chunk-builder took over, which an idle one
		// learns from nothing else, and commits again if the last commit
		// failed.
		return cp.commitOffset(ctx)
	}

	c, next, consumed, err := cp.cut(now)
	if err != nil {
		return err
	}
	cp.hook(stepCut)
	if err := cp.stagePending(ctx); err != nil {
		return err
	}
	cp.hook(stepStaged)

	seq, attempt := cp.last.Seq+1, cp.newID()
	ref, err := writeSnapshot(ctx, cp.store, cp.store.snapshotDir(seq, attempt), cp.topic, cp.partition, next, c)
	if err != nil {
		return err
	}
	cp.hook(stepSnapshot)

	p := cp.newCheckpoint(seq, attempt, now)
	p.NextOffset = next
	p.Snapshot = ref
	p.Staged = slices.Clone(cp.unlisted)
	cp.pending, cp.pendingConsumed = p, consumed
	if err := cp.resolve(ctx); err != nil {
		return err
	}
	cp.metrics.checkpointDuration.Observe(time.Since(start).Seconds())
	return nil
}

// cut takes the state that the checkpoint holds: the views of the chunks of
// the builder, at the next offset, and the TSDB head, which it swaps for an
// empty one. Nothing consumes, encodes or indexes meanwhile, so every chunk is
// either in the swapped head or in the views. It returns the next offset and
// the consumed bytes at the cut.
func (cp *checkpointer) cut(now time.Time) (*cut, int64, int64, error) {
	start := time.Now()
	defer func() { cp.metrics.checkpointPause.Observe(time.Since(start).Seconds()) }()
	cp.pos.mtx.Lock()
	defer cp.pos.mtx.Unlock()
	cp.flusher.cutMtx.Lock()
	defer cp.flusher.cutMtx.Unlock()
	c, err := cp.builder.cut()
	if err != nil {
		return nil, 0, 0, err
	}
	cp.indexer.swap(now)
	return c, cp.pos.next.Load(), cp.pos.consumed.Load(), nil
}

// stagePending stages the pending head of the indexer, and adds its files to
// the files that the next checkpoint lists.
func (cp *checkpointer) stagePending(ctx context.Context) error {
	staged, err := cp.indexer.stagePending(ctx)
	cp.unlisted = append(cp.unlisted, staged...)
	if err != nil {
		return fmt.Errorf("failed to stage the TSDB head: %w", err)
	}
	return nil
}

// resolve writes the pending checkpoint, and commits it once it knows the
// write landed. It leaves it pending if the outcome is unknown.
func (cp *checkpointer) resolve(ctx context.Context) error {
	p := cp.pending
	if err := cp.write(ctx, p); err != nil {
		if errors.Is(err, errFenced) {
			cp.fenced = err
			return err
		}
		return fmt.Errorf("failed to write checkpoint %d, the next attempt writes it again: %w", p.Seq, err)
	}
	cp.pending = nil
	cp.committed(ctx, p, p.Staged, cp.pendingConsumed)
	return cp.commitOffset(ctx)
}

// committed records c, which this process wrote, as the latest checkpoint. The
// staged files it lists are no longer unlisted, and consumed is the consumed
// bytes at its cut. It then deletes the snapshots that no later checkpoint
// can use.
func (cp *checkpointer) committed(ctx context.Context, c *checkpoint, listed []stagedFile, consumed int64) {
	cp.last = c
	// Nothing is staged while a checkpoint is pending, so it lists every
	// unlisted file.
	cp.unlisted = cp.unlisted[len(listed):]
	cp.committedBytes.Store(consumed)

	var size int64
	for _, p := range c.Snapshot.Parts {
		size += p.Size
	}
	cp.metrics.checkpoints.Inc()
	cp.metrics.checkpointSnapshotBytes.Set(float64(size))
	cp.metrics.checkpointSnapshotChunks.Set(float64(c.Snapshot.Chunks))
	cp.metrics.lastCheckpointOffset.Set(float64(c.NextOffset))
	cp.metrics.lastCheckpoint.SetToCurrentTime()
	level.Info(cp.logger).Log("msg", "checkpointed", "seq", c.Seq, "next_offset", c.NextOffset, "staged", len(listed), "snapshot_bytes", size, "snapshot_chunks", c.Snapshot.Chunks, "snapshot_streams", c.Snapshot.Streams)
	cp.hook(stepCommitted)

	if n, err := cp.store.deleteSnapshots(ctx, c.Seq, c.Snapshot); err != nil {
		level.Warn(cp.logger).Log("msg", "failed to delete the snapshots of earlier checkpoints, the next checkpoint tries again", "deleted", n, "err", err)
	}
}

// commitOffset commits the offset of the last checkpoint to the consumer
// group, unless it is committed, once it checked that the checkpoint after the
// last one does not exist. Only another chunk-builder writes that one, since
// this one resolves its pending checkpoint first. So a chunk-builder that
// resolves a lost response after another took over does not move the group's
// offset, and an idle one, which writes no checkpoint, learns that it is
// fenced. It returns an error that wraps errFenced if another chunk-builder
// took over, and logs other failures, which the next checkpoint retries.
func (cp *checkpointer) commitOffset(ctx context.Context) error {
	// The consumer group's offset is the last offset a checkpoint holds, as
	// the partition reader resumes after it. It only serves the lag and the
	// tools that read it: a start resumes from the checkpoint.
	offset := cp.last.NextOffset - 1
	due := offset >= 0 && offset != cp.kafkaCommitted
	next := cp.last.Seq + 1
	taken, err := cp.store.exists(ctx, next)
	switch {
	case err != nil:
		if due {
			cp.metrics.offsetCommitFailures.Inc()
		}
		level.Warn(cp.logger).Log("msg", "failed to check that no other chunk-builder took over the checkpoints, the next checkpoint checks again before it commits the offset", "offset", offset, "err", err)
		return nil
	case taken:
		cp.fenced = fmt.Errorf("%w: checkpoint %d exists", errFenced, next)
		return cp.fenced
	case !due:
		return nil
	}
	if err := cp.offsets.commit(ctx, offset); err != nil {
		cp.metrics.offsetCommitFailures.Inc()
		level.Warn(cp.logger).Log("msg", "failed to commit the offset of a checkpoint, the next checkpoint commits again", "offset", offset, "err", err)
	} else {
		cp.kafkaCommitted = offset
	}
	cp.hook(stepOffsetCommit)
	return nil
}
