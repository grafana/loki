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

// sweep closes the chunks that are idle or past their max age, and evicts the
// chunks past the retain period, in every stream.
func (r *ReadReplica) sweep(now time.Time) {
	start := time.Now()
	for _, inst := range r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			r.sweepStream(inst, s, now)
			return true, nil
		})
	}
	r.replicaMetrics.sweepDuration.Observe(time.Since(start).Seconds())
	level.Debug(r.logger).Log("msg", "swept the streams", "duration", time.Since(start))
}

func (r *ReadReplica) sweepStream(inst *instance, s *stream, now time.Time) {
	idle := r.chunkIdlePeriod(inst.instanceID, s)

	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	for reason, n := range closeChunks(s, idle, r.ingesterCfg.MaxChunkAge, now) {
		r.replicaMetrics.chunksClosed.WithLabelValues(reason).Add(float64(n))
	}
	evicted := evictChunks(s, r.cfg.RetainPeriod, now)
	if len(evicted) > 0 {
		r.replicaMetrics.chunksEvicted.Add(float64(len(evicted)))
		inMemory := 0
		for _, c := range evicted {
			if c.inMemory() {
				inMemory++
			}
		}
		r.metrics.memoryChunks.Sub(float64(inMemory))
	}

	if len(s.chunks) == 0 {
		// Lock the streams map first, as pushes do, so that no push loads
		// the stream while it's removed.
		s.chunkMtx.Unlock()
		inst.streams.WithLock(func() {
			s.chunkMtx.Lock()
			if len(s.chunks) == 0 {
				inst.removeStream(s)
			}
		})
	}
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
