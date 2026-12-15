package ingester

import (
	"context"
	"time"

	"github.com/go-kit/log/level"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// The reasons a read replica closes a chunk, for chunksClosed.
const (
	closeReasonFull   = "full"
	closeReasonIdle   = "idle"
	closeReasonMaxAge = "max_age"
)

func (r *ReadReplica) sweepLoop(ctx context.Context) {
	defer close(r.sweepDone)
	ticker := time.NewTicker(r.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.sweep(time.Now())
		}
	}
}

// A sweepState is what a sweep keeps across streams.
type sweepState struct {
	now time.Time
	// buf holds the data of the chunk being spilled.
	buf []byte

	diskChunks  int
	diskBytes   int64
	oldestCutAt time.Time
}

// observe adds the chunks of s, which must be locked, to the totals.
func (st *sweepState) observe(s *stream) {
	for _, c := range s.chunks {
		if !c.inMemory() {
			st.diskChunks++
			st.diskBytes += c.disk.fileSize
		}
		if !c.cutAt.IsZero() && (st.oldestCutAt.IsZero() || c.cutAt.Before(st.oldestCutAt)) {
			st.oldestCutAt = c.cutAt
		}
	}
}

// sweep closes the chunks that are idle or past their max age, moves the
// closed chunks to files, or queues them for the spill workers, and evicts
// the chunks past the retain period, in every stream. Then it checks whether
// the disk is full.
func (r *ReadReplica) sweep(now time.Time) {
	start := time.Now()
	st := &sweepState{now: now}
	for _, inst := range r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			r.sweepStream(inst, s, st)
			return true, nil
		})
	}
	r.replicaMetrics.diskChunks.Set(float64(st.diskChunks))
	r.replicaMetrics.diskChunkBytes.Set(float64(st.diskBytes))
	var oldest time.Duration
	if !st.oldestCutAt.IsZero() {
		oldest = now.Sub(st.oldestCutAt)
	}
	r.replicaMetrics.oldestChunkAge.Set(oldest.Seconds())
	r.checkDisk()
	r.checkCaughtUpAfterDiskFull()

	r.replicaMetrics.sweepDuration.Observe(time.Since(start).Seconds())
	level.Debug(r.logger).Log("msg", "swept the streams", "duration", time.Since(start), "disk_chunks", st.diskChunks, "disk_chunk_bytes", st.diskBytes)
}

func (r *ReadReplica) sweepStream(inst *instance, s *stream, st *sweepState) {
	idle := r.chunkIdlePeriod(inst.instanceID, s)

	s.chunkMtx.Lock()
	for reason, n := range closeChunks(s, idle, r.ingesterCfg.MaxChunkAge, st.now) {
		r.replicaMetrics.chunksClosed.WithLabelValues(reason).Add(float64(n))
	}
	evicted := evictChunks(s, r.cfg.RetainPeriod, st.now)
	if r.spillQueues != nil {
		r.enqueueSpill(s)
	}
	s.chunkMtx.Unlock()

	r.dropChunks(evicted)
	if r.spillQueues == nil {
		st.buf = r.spillChunks(s, st.buf, st.now)
	}

	s.chunkMtx.Lock()
	st.observe(s)
	empty := len(s.chunks) == 0
	s.chunkMtx.Unlock()
	if !empty {
		return
	}
	// Lock the streams map first, as pushes do, so that no push loads the
	// stream while it's removed.
	inst.streams.WithLock(func() {
		s.chunkMtx.Lock()
		defer s.chunkMtx.Unlock()
		if len(s.chunks) == 0 {
			inst.removeStream(s)
		}
	})
}

// dropChunks accounts for the chunks a sweep evicted, and removes their files.
func (r *ReadReplica) dropChunks(evicted []*chunkDesc) {
	if len(evicted) == 0 {
		return
	}
	r.replicaMetrics.chunksEvicted.Add(float64(len(evicted)))
	inMemory := 0
	for _, c := range evicted {
		if c.inMemory() {
			inMemory++
			continue
		}
		r.removeChunkFile(c.disk.path)
	}
	r.metrics.memoryChunks.Sub(float64(inMemory))
}

// chunkIdlePeriod returns how long a chunk of s may go without new records
// before it's closed: the chunk_idle_period of the stream's policy, or the
// ingesters' idle period.
func (r *ReadReplica) chunkIdlePeriod(tenantID string, s *stream) time.Duration {
	if s.policy != "" {
		if idle, ok := r.limits.PolicyChunkIdlePeriod(tenantID, s.policy); ok {
			return idle
		}
	}
	return r.ingesterCfg.MaxChunkIdle
}

// closeChunks closes the open chunk of s, which must be locked, if it's idle
// or spans more than maxAge, and sets when each newly closed chunk was cut.
// It returns how many chunks it saw closed, by reason.
//
// A chunk is idle once its newest record is older than idle, so a chunk
// rebuilt from old records closes as soon as it was idle in the partition,
// not one idle period after the replay.
func closeChunks(s *stream, idle, maxAge time.Duration, now time.Time) map[string]int {
	var closed map[string]int
	for _, c := range s.chunks {
		if !c.cutAt.IsZero() {
			continue
		}
		reason := closeReasonFull
		if !c.closed {
			if from, through := c.chunk.Bounds(); maxAge > 0 && through.Sub(from) > maxAge {
				reason = closeReasonMaxAge
			} else if now.Sub(c.newestRecord()) > idle {
				reason = closeReasonIdle
			} else {
				continue
			}
			// Cut the head block, so the chunk holds all its data in blocks.
			if err := c.chunk.Close(); err != nil {
				level.Error(util_log.Logger).Log("msg", "failed to close a chunk", "tenant", s.tenant, "stream", s.labelsString, "err", err)
			}
			c.closed = true
			if s.trackPositions {
				c.end = s.next
			}
		}
		c.cutAt = c.cutTime(idle, now)
		if closed == nil {
			closed = map[string]int{}
		}
		closed[reason]++
	}
	return closed
}

// newestRecord returns the time of the chunk's newest Kafka record, or of its
// last append if its records had no time.
func (c *chunkDesc) newestRecord() time.Time {
	if !c.ingestedAt.IsZero() {
		return c.ingestedAt
	}
	return c.lastUpdated
}

// cutTime returns when the chunk counts as cut, closed at now: the earliest of
// now and its newest record plus the idle period, when it would have closed by
// idleness. Unlike now, the latter is the same when the chunk is rebuilt from
// its records after a restart.
//
// The cut time has no monotonic clock reading, so the time since the cut is
// measured on the wall clock, as for the cut times read back from chunk files
// and checkpoints. A monotonic clock stops while the host is suspended, which
// would keep chunks past the retain period.
func (c *chunkDesc) cutTime(idle time.Duration, now time.Time) time.Time {
	if t := c.newestRecord().Add(idle); t.Before(now) {
		return t.Round(0)
	}
	return now.Round(0)
}

// evictChunks removes from s, which must be locked, the chunks cut more than
// retain ago, oldest first, and returns them. It never evicts an open chunk.
func evictChunks(s *stream, retain time.Duration, now time.Time) []*chunkDesc {
	n := 0
	for n < len(s.chunks) {
		c := s.chunks[n]
		if !c.closed || c.cutAt.IsZero() || now.Sub(c.cutAt) <= retain {
			break
		}
		n++
	}
	if n == 0 {
		return nil
	}
	evicted := make([]*chunkDesc, n)
	copy(evicted, s.chunks[:n])
	clear(s.chunks[:n])
	s.chunks = s.chunks[n:]
	return evicted
}
