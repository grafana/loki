package ingester

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/validation"
)

const (
	checkpointFilePrefix = "checkpoint-"
	// checkpointsKept is how many checkpoints the replica keeps, so that it
	// can restore the previous one if the latest is corrupt.
	checkpointsKept = 2
)

// checkpointsDir returns the directory of the checkpoints.
func (cfg *ReadReplicaConfig) checkpointsDir() string {
	return filepath.Join(cfg.Directory, "checkpoints")
}

func checkpointName(seq uint64) string {
	return fmt.Sprintf("%s%020d", checkpointFilePrefix, seq)
}

// trackApplied wraps the consumer's committer, to learn which records the
// replica applied: the consumer enqueues the offset of a batch's last record
// once it applied every record up to it.
func (r *ReadReplica) trackApplied(factory partition.ConsumerFactory) partition.ConsumerFactory {
	return func(committer partition.Committer, logger log.Logger) (partition.Consumer, error) {
		return factory(&appliedTracker{Committer: committer, r: r}, logger)
	}
}

type appliedTracker struct {
	partition.Committer
	r *ReadReplica
}

func (t *appliedTracker) EnqueueOffset(offset int64) {
	t.r.nextOffset.Store(offset + 1)
	t.Committer.EnqueueOffset(offset)
}

func (r *ReadReplica) checkpointLoop(ctx context.Context) {
	defer close(r.checkpointDone)
	ticker := time.NewTicker(r.cfg.CheckpointInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.checkpoint()
		}
	}
}

// checkpoint writes the chunks in memory, and the position of every stream,
// to a new checkpoint, and removes the checkpoints before the last ones.
// Consumption goes on meanwhile: each stream is checkpointed under its lock,
// and the checkpoint resumes from an offset every stream had applied when it
// started, so replaying from it only adds the entries of each stream after
// its position. It's never called concurrently.
func (r *ReadReplica) checkpoint() error {
	start := time.Now()
	size, streams, chunks, err := r.writeCheckpoint()
	if err != nil {
		r.replicaMetrics.checkpointFailures.Inc()
		level.Error(r.logger).Log("msg", "failed to checkpoint", "err", err)
		return err
	}
	elapsed := time.Since(start)
	r.replicaMetrics.checkpointDuration.Observe(elapsed.Seconds())
	r.replicaMetrics.checkpointSize.Set(float64(size))
	r.replicaMetrics.lastCheckpoint.SetToCurrentTime()
	level.Info(r.logger).Log("msg", "checkpointed", "seq", r.checkpointSeq, "streams", streams, "chunks", chunks, "bytes", size, "duration", elapsed)
	r.removeOldCheckpoints()
	return nil
}

func (r *ReadReplica) writeCheckpoint() (size int64, streams, chunks int, err error) {
	dir := r.cfg.checkpointsDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, 0, 0, err
	}
	// Take the offset before reading any stream, so that each stream holds
	// at least the records before it.
	header := checkpointHeader{partition: r.partitionID, nextOffset: r.nextOffset.Load(), createdAt: time.Now()}
	seq := r.checkpointSeq + 1
	w, err := createCheckpoint(filepath.Join(dir, checkpointName(seq)))
	if err != nil {
		return 0, 0, 0, err
	}

	enc := &checkpointStreamEncoder{}
	header.encode(&enc.e)
	if err := w.writeRecord(enc.e.Get()); err != nil {
		w.abort()
		return 0, 0, 0, err
	}
	for _, inst := range r.getInstances() {
		err = inst.streams.ForEach(func(s *stream) (bool, error) {
			n, err := encodeCheckpointStream(enc, s)
			if err != nil {
				return false, fmt.Errorf("checkpointing the stream %s of the tenant %s: %w", s.labelsString, s.tenant, err)
			}
			if err := enc.writeTo(w); err != nil {
				return false, err
			}
			streams++
			chunks += n
			return true, nil
		})
		if err != nil {
			w.abort()
			return 0, 0, 0, err
		}
	}
	enc.reset()
	trailer := checkpointTrailer{streams: streams, chunks: chunks}
	trailer.encode(&enc.e)
	if err := w.writeRecord(enc.e.Get()); err != nil {
		w.abort()
		return 0, 0, 0, err
	}
	if err := w.finish(); err != nil {
		return 0, 0, 0, err
	}
	r.checkpointSeq = seq
	return w.size, streams, chunks, nil
}

// encodeCheckpointStream encodes the records of s and of its chunks in
// memory with enc, under the stream's lock, and returns how many chunks it
// encoded. Chunks without entries have nothing to restore.
func encodeCheckpointStream(enc *checkpointStreamEncoder, s *stream) (int, error) {
	s.chunkMtx.RLock()
	defer s.chunkMtx.RUnlock()

	enc.reset()
	n := 0
	for _, c := range s.chunks {
		if c.inMemory() && c.hasStart {
			n++
		}
	}
	cs := checkpointStream{
		tenant:    s.tenant,
		labels:    s.labelsString,
		policy:    s.policy,
		next:      s.next,
		highestTs: s.highestTs,
		chunks:    n,
	}
	cs.encode(&enc.e)
	enc.endRecord()
	for _, c := range s.chunks {
		if !c.inMemory() || !c.hasStart {
			continue
		}
		enc.data.Reset()
		enc.head.Reset()
		if err := c.chunk.SerializeForCheckpointTo(&enc.data, &enc.head); err != nil {
			return 0, err
		}
		cc := checkpointChunk{
			data:        enc.data.Bytes(),
			head:        enc.head.Bytes(),
			start:       c.start,
			end:         c.end,
			closed:      c.closed,
			cutAt:       c.cutAt,
			ingestedAt:  c.ingestedAt,
			lastUpdated: c.lastUpdated,
		}
		cc.encode(&enc.e)
		enc.endRecord()
	}
	return n, nil
}

// checkpointFiles returns the sequence numbers of the checkpoints in the
// checkpoints directory, latest first. It removes the checkpoints a crash
// left half written.
func (r *ReadReplica) checkpointFiles() ([]uint64, error) {
	dirEntries, err := os.ReadDir(r.cfg.checkpointsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var seqs []uint64
	for _, e := range dirEntries {
		name := e.Name()
		if !strings.HasPrefix(name, checkpointFilePrefix) {
			continue
		}
		if strings.HasSuffix(name, ".tmp") {
			path := filepath.Join(r.cfg.checkpointsDir(), name)
			level.Info(r.logger).Log("msg", "removing a checkpoint a crash left half written", "path", path)
			if err := os.Remove(path); err != nil {
				level.Warn(r.logger).Log("msg", "failed to remove a checkpoint", "path", path, "err", err)
			}
			continue
		}
		seq, err := strconv.ParseUint(strings.TrimPrefix(name, checkpointFilePrefix), 10, 64)
		if err != nil {
			continue
		}
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	slices.Reverse(seqs)
	return seqs, nil
}

// removeOldCheckpoints removes the checkpoints before the last ones.
func (r *ReadReplica) removeOldCheckpoints() {
	seqs, err := r.checkpointFiles()
	if err != nil {
		level.Warn(r.logger).Log("msg", "failed to list the checkpoints", "err", err)
		return
	}
	for _, seq := range seqs[min(checkpointsKept, len(seqs)):] {
		path := filepath.Join(r.cfg.checkpointsDir(), checkpointName(seq))
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			level.Warn(r.logger).Log("msg", "failed to remove a checkpoint", "path", path, "err", err)
		}
	}
}

// restoreCheckpoint restores the latest valid checkpoint, after the chunk
// files, and returns the offset it resumes from. It skips a checkpoint that
// is corrupt or of another partition. It drops the chunks of the checkpoint
// that moved to a file after it was written.
func (r *ReadReplica) restoreCheckpoint() (offset int64, ok bool, err error) {
	seqs, err := r.checkpointFiles()
	if err != nil {
		return 0, false, err
	}
	if len(seqs) > 0 {
		r.checkpointSeq = seqs[0]
	}
	for _, seq := range seqs {
		path := filepath.Join(r.cfg.checkpointsDir(), checkpointName(seq))
		// Check it first, so that a corrupt checkpoint restores nothing.
		h, err := readCheckpoint(path, nil)
		if err == nil && h.partition != r.partitionID {
			err = fmt.Errorf("the checkpoint is of the partition %d", h.partition)
		}
		if err != nil {
			r.replicaMetrics.checkpointReadFailures.Inc()
			level.Warn(r.logger).Log("msg", "skipping a checkpoint that can't be restored", "path", path, "err", err)
			continue
		}

		var streams, chunks, superseded int
		if _, err := readCheckpoint(path, func(cs checkpointStream, chks []checkpointChunk) error {
			restored, err := r.restoreCheckpointStream(cs, chks)
			if err != nil {
				return err
			}
			streams++
			chunks += restored
			superseded += len(chks) - restored
			return nil
		}); err != nil {
			return 0, false, fmt.Errorf("restoring the checkpoint %s: %w", path, err)
		}
		level.Info(r.logger).Log("msg", "restored the checkpoint", "path", path, "next_offset", h.nextOffset, "created_at", h.createdAt, "streams", streams, "chunks", chunks, "chunks_in_files", superseded)
		return h.nextOffset, true, nil
	}
	return 0, false, nil
}

// restoreCheckpointStream restores the chunks of a checkpointed stream, but
// those that moved to a file after the checkpoint, and makes the stream
// resume after the entries it applied. It returns how many chunks it
// restored.
func (r *ReadReplica) restoreCheckpointStream(cs checkpointStream, chks []checkpointChunk) (int, error) {
	inst, err := r.getOrCreateInstance(cs.tenant)
	if err != nil {
		return 0, err
	}
	ctx := context.Background()
	if cs.policy != "" {
		ctx = validation.InjectIngestionPolicyContext(ctx, cs.policy)
	}
	s, err := inst.getOrCreateStream(ctx, logproto.Stream{Labels: cs.labels}, nil, "loki")
	if err != nil {
		return 0, fmt.Errorf("creating the stream %s of the tenant %s: %w", cs.labels, cs.tenant, err)
	}

	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	restored := 0
	for _, cc := range chks {
		// A chunk starts where it started in the checkpoint once it's in a
		// file, and its file holds at least what the checkpoint does.
		if slices.ContainsFunc(s.chunks, func(c *chunkDesc) bool { return c.hasStart && c.start == cc.start }) {
			continue
		}
		mc, err := chunkenc.MemchunkFromCheckpoint(cc.data, cc.head, s.chunkHeadBlockFormat, s.cfg.BlockSize, s.cfg.TargetChunkSize)
		if err != nil {
			return 0, fmt.Errorf("restoring a chunk of the stream %s of the tenant %s: %w", cs.labels, cs.tenant, err)
		}
		c := &chunkDesc{
			chunk:       mc,
			closed:      cc.closed,
			cutAt:       cc.cutAt,
			ingestedAt:  cc.ingestedAt,
			lastUpdated: cc.lastUpdated,
			start:       cc.start,
			end:         cc.end,
			hasStart:    true,
		}
		i := slices.IndexFunc(s.chunks, func(o *chunkDesc) bool { return cc.start.before(o.start) })
		if i < 0 {
			i = len(s.chunks)
		}
		s.chunks = slices.Insert(s.chunks, i, c)
		r.metrics.memoryChunks.Inc()
		restored++
	}
	if s.next.before(cs.next) {
		s.next = cs.next
	}
	s.resume = s.next
	if s.highestTs.Before(cs.highestTs) {
		s.highestTs = cs.highestTs
	}
	return restored, nil
}

// pickStartOffset returns where the replica starts consuming: from the
// checkpoint, unless it's older than the retain period and its margin.
func pickStartOffset(checkpointOffset int64, hasCheckpoint bool, timeOffset int64) (int64, string) {
	if hasCheckpoint && checkpointOffset >= timeOffset {
		return checkpointOffset, startOffsetFromCheckpoint
	}
	return timeOffset, startOffsetFromTime
}
