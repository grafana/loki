package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand" //#nosec G404 -- The sweep's jitter is not security-sensitive. -- nosemgrep: math-random-used
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util"
)

// minFlushes is the lowest number of flushes per flush check period that the
// rate limiter allows, so tiny queues do not flush very slowly. It matches the
// ingester's.
const minFlushes = 100

// flushBackoff delays an immediate flush that failed in its queue, so the
// other streams go first, as the ingester's. It counts only for the position
// in the queue, not wall-clock time.
const flushBackoff = time.Second

// A flushOp asks a flush worker to upload the finalized chunks of a stream, as
// the ingester's flushOp. The oldest chunks go first.
type flushOp struct {
	from   model.Time
	tenant string
	fp     model.Fingerprint
	// immediate marks a flush on shutdown, as in ingesters. It skips the rate
	// limiter and, if it fails, goes back to its queue until it succeeds.
	immediate bool
}

// Key implements util.Op. A stream is queued at most once.
func (o *flushOp) Key() string {
	return fmt.Sprintf("%s-%s", o.tenant, o.fp)
}

// Priority implements util.Op.
func (o *flushOp) Priority() int64 {
	return -int64(o.from)
}

// A flusher uploads the finalized chunks of the builder's streams, with
// concurrent-flushes queues and one worker each, as ingesters do. A stream
// always goes to the same queue, so its flushes never run concurrently.
type flusher struct {
	cfg     Config
	builder *builder
	writer  chunkWriter
	// index adds the ref of each uploaded chunk to the TSDB head. The service
	// sets it to the head's.
	index   indexFunc
	metrics *metrics
	logger  log.Logger

	queues []*util.PriorityQueue
	// queued is the number of flushes in the queues.
	queued *atomic.Int64
	// onLost, if set, learns of a chunk whose file lost what was written to
	// it, which no retry recovers: the service then stops, so a restart
	// builds the chunk again from Kafka.
	onLost func(error)
	// limiter spreads the flushes over the flush check period, as the
	// ingester's flushRateLimiter. setFlushRate sets its rate after each
	// sweep, and enqueue raises it when the queues outgrow it.
	limiter *rate.Limiter
	// ctx ends the flushes in progress when the flusher stops.
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func newFlusher(cfg Config, b *builder, writer chunkWriter, metrics *metrics, logger log.Logger) *flusher {
	f := &flusher{
		cfg:     cfg,
		builder: b,
		writer:  writer,
		index:   func(string, labels.Labels, model.Fingerprint, index.ChunkMeta) uint64 { return 0 },
		metrics: metrics,
		logger:  logger,
		queues:  make([]*util.PriorityQueue, cfg.ConcurrentFlushes),
		queued:  atomic.NewInt64(0),
		// Unlimited until the first sweep sets the rate, as in ingesters.
		limiter: rate.NewLimiter(rate.Inf, 1),
	}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	for i := range f.queues {
		f.queues[i] = util.NewPriorityQueue(metrics.flushQueueLength)
	}
	return f
}

// start starts the flush workers.
func (f *flusher) start() {
	f.workers.Add(len(f.queues))
	for i := range f.queues {
		go f.flushLoop(i)
	}
}

// stop discards the queued flushes, ends the flushes in progress and waits
// for the workers. Nothing may enqueue after it starts, since a closed queue
// panics on enqueue.
func (f *flusher) stop() {
	f.cancel()
	for _, q := range f.queues {
		q.DiscardAndClose()
	}
	f.workers.Wait()
	// DiscardAndClose drops the queued flushes without updating the gauge.
	f.metrics.flushQueueLength.Set(0)
	f.queued.Store(0)
}

// drain flushes every queued stream, as the ingester's flush on shutdown, and
// then stops the workers. It closes the queues, so each worker returns once
// its queue is empty, and an immediate flush that fails goes back to its
// queue, so drain returns only once the immediate flushes succeed. Nothing
// but the workers may enqueue after it starts.
func (f *flusher) drain() {
	for _, q := range f.queues {
		q.Close()
	}
	f.workers.Wait()
	f.cancel()
}

// enqueue implements enqueueFunc. Unlike in ingesters, a chunk is queued as
// soon as it is finalized rather than by the next sweep, so enqueue raises
// the rate when the queues outgrow it: a burst then flushes over one flush
// check period rather than at the rate of the last sweep. Only the sweep
// lowers it.
func (f *flusher) enqueue(tenant string, fp model.Fingerprint, from model.Time) {
	if !f.queues[f.queueIndex(fp)].Enqueue(&flushOp{from: from, tenant: tenant, fp: fp}) {
		return // The stream is already queued.
	}
	if want := flushRate(int(f.queued.Inc()), f.cfg.FlushCheckPeriod); want > f.limiter.Limit() {
		f.limiter.SetLimit(want)
	}
}

// enqueueImmediate implements enqueueFunc for a flush on shutdown. A stream
// that is already queued becomes immediate, since the chunk-builder queues a
// stream as soon as it finalizes a chunk. Immediate flushes skip the rate
// limiter, so it leaves the rate alone.
func (f *flusher) enqueueImmediate(tenant string, fp model.Fingerprint, from model.Time) {
	added := f.queues[f.queueIndex(fp)].EnqueueOrMerge(&flushOp{from: from, tenant: tenant, fp: fp, immediate: true}, func(queued util.Op) {
		queued.(*flushOp).immediate = true
	})
	if added {
		f.queued.Inc()
	}
}

// queueIndex returns the queue of the stream with fp.
func (f *flusher) queueIndex(fp model.Fingerprint) uint64 {
	return uint64(fp) % uint64(len(f.queues))
}

// setFlushRate sets the rate of flushes so that the queued flushes spread over
// nearly the whole flush check period, as the ingester's setFlushRate: with 600
// queued flushes and a period of 1m, 10.5 per second. If the store cannot keep
// up, the rate makes no difference.
func (f *flusher) setFlushRate() {
	queued := 0
	for _, q := range f.queues {
		queued += q.Length()
	}
	f.limiter.SetLimit(flushRate(queued, f.cfg.FlushCheckPeriod))
}

// flushRate returns the rate that flushes queued flushes over nearly all of
// period, and at least minFlushes per period.
func flushRate(queued int, period time.Duration) rate.Limit {
	const jitter = 1.05 // Aim to finish a little before the end of the period.
	perSecond := float64(queued) / period.Seconds() * jitter
	if perSecond*period.Seconds() < minFlushes {
		perSecond = minFlushes / period.Seconds()
	}
	return rate.Limit(perSecond)
}

func (f *flusher) flushLoop(i int) {
	defer f.workers.Done()
	logger := log.With(f.logger, "loop", i)
	for {
		o := f.queues[i].Dequeue()
		if o == nil {
			return
		}
		f.queued.Dec()
		op := o.(*flushOp)
		if !op.immediate {
			if err := f.limiter.Wait(f.ctx); err != nil {
				// The flusher is stopping.
				continue
			}
		}
		if err := f.doFlushOp(op); err != nil {
			if f.ctx.Err() != nil {
				// The flusher is stopping.
				continue
			}
			if errors.Is(err, errCorruptChunkFile) {
				// No retry recovers it, so even a flush on shutdown is
				// dropped, and the stream's chunks hold back the low
				// watermark, so a restart builds them again.
				f.metrics.flushOpsDropped.Inc()
				level.Error(logger).Log("msg", "a chunk's file lost what was written to it, so its stream is not flushed", "tenant", op.tenant, "fp", op.fp, "err", err)
				if f.onLost != nil {
					f.onLost(err)
				}
				continue
			}
			if op.immediate {
				// A flush on shutdown goes back to its queue, so the store has
				// time to recover, as in ingesters.
				level.Error(logger).Log("msg", "failed to flush on shutdown, queueing the stream again", "tenant", op.tenant, "fp", op.fp, "err", err)
				op.from = op.from.Add(flushBackoff)
				if f.queues[i].Enqueue(op) {
					f.queued.Inc()
				}
				continue
			}
			f.metrics.flushOpsDropped.Inc()
			level.Error(logger).Log("msg", "failed to flush, the next flush check queues the stream again", "tenant", op.tenant, "fp", op.fp, "err", err)
		}
	}
}

// doFlushOp flushes the finalized chunks of a stream, retrying with the flush
// op backoff, as the ingester's doFlushOp.
func (f *flusher) doFlushOp(op *flushOp) error {
	b := backoff.New(f.ctx, f.cfg.FlushOpBackoff)
	for b.Ongoing() {
		if b.NumRetries() > 0 {
			f.metrics.flushRetries.Inc()
		}
		ctx, cancel := context.WithTimeout(f.ctx, f.cfg.FlushOpTimeout)
		err := f.flushStream(ctx, op)
		cancel()
		if err == nil {
			return nil
		}
		if f.ctx.Err() != nil {
			// The flusher is stopping, which ended the flush.
			return err
		}
		f.metrics.flushFailures.Inc()
		if errors.Is(err, errCorruptChunkFile) {
			return err
		}
		level.Warn(f.logger).Log("msg", "failed to flush", "tenant", op.tenant, "fp", op.fp, "retries", b.NumRetries(), "err", err)
		b.Wait()
	}
	return b.ErrCause()
}

// flushStream encodes and uploads the finalized chunks of a stream, oldest
// first, and drops each once it is uploaded. A chunk's key depends only on its
// contents, so uploading one again after a failure is safe.
func (f *flusher) flushStream(ctx context.Context, op *flushOp) error {
	s := f.builder.streamFor(op.tenant, op.fp)
	if s == nil {
		// A stream is removed only once it has no chunks.
		return nil
	}
	for _, c := range f.builder.unflushed(s) {
		gen, err := f.flushChunk(ctx, op.tenant, s, c)
		if err != nil {
			return err
		}
		f.builder.flushed(s, c, gen)
	}
	return nil
}

// flushChunk encodes and uploads c, a finalized chunk of s, and indexes it. It
// returns the generation of the TSDB head that holds its ref. It needs no
// stream lock, since no append touches a finalized chunk and only this worker
// flushes s. It holds the chunk's encodeMtx while it encodes, since encoding
// changes the chunk.
func (f *flusher) flushChunk(ctx context.Context, tenant string, s *stream, c *chunkDesc) (uint64, error) {
	encoded, err := f.encodeOnce(tenant, s, c)
	if err != nil {
		return 0, err
	}
	// An encoded chunk in a chunk file can lose its bytes to a failed write
	// to disk while it waits for an upload, so every attempt checks them.
	if err := verifyEncoded(encoded); err != nil {
		f.metrics.blockStoreCorruptChunks.Inc()
		level.Error(f.logger).Log("msg", "an encoded chunk does not match its checksum, so it is encoded again", "err", err)
		c.encodeMtx.Lock()
		c.encoded = nil
		c.encodeMtx.Unlock()
		return 0, err
	}
	if err := f.writer.PutChunks(ctx, []chunk.Chunk{*encoded}); err != nil {
		return 0, err
	}
	// Index the chunk only once it is uploaded, as the ingester's store writes
	// the index after the chunk, so the index never points at a missing chunk.
	// head.append drops __name__, as ingesters do, since TSDB does not need it.
	gen := f.index(tenant, s.labels, s.fp, c.meta)
	f.observe(c)
	return gen, nil
}

// verifyEncoded checks that the bytes of ch are those it was encoded to,
// whose CRC32C its checksum holds.
func verifyEncoded(ch *chunk.Chunk) error {
	b, err := ch.Encoded()
	if err != nil {
		return err
	}
	if crc32.Checksum(b, blockCRCTable) != ch.Checksum {
		return errCorruptEncoded
	}
	return nil
}

// encodeOnce returns c encoded, encoding it the first time. It reads the index
// entry and the utilization of the chunk then, since a checkpoint can change
// mc once the lock is released.
func (f *flusher) encodeOnce(tenant string, s *stream, c *chunkDesc) (*chunk.Chunk, error) {
	c.encodeMtx.Lock()
	defer c.encodeMtx.Unlock()
	if c.encoded == nil {
		ch, decodeFailed, err := c.encode(tenant, s, f.cfg, f.builder.schemaCfg, f.logger)
		if err != nil {
			return nil, err
		}
		if decodeFailed {
			f.metrics.chunkDecodeFailures.Inc()
		}
		c.encoded, c.meta, c.utilization = &ch, chunkMeta(&ch), ch.Data.Utilization()
	}
	return c.encoded, nil
}

// observe counts c, which encodeOnce encoded, as uploaded.
func (f *flusher) observe(c *chunkDesc) {
	f.metrics.chunksUploaded.Inc()
	f.metrics.chunkUtilization.Observe(c.utilization)
	f.metrics.chunkEntries.Observe(float64(c.meta.Entries))
	encoded, err := c.encoded.Encoded()
	if err != nil {
		level.Warn(f.logger).Log("msg", "failed to get the encoded chunk", "err", err)
		return
	}
	f.metrics.chunkSize.Observe(float64(len(encoded)))
	f.metrics.uploadedBytes.Add(float64(len(encoded)))
}

// sweepLoop runs sweep every flush check period until ctx ends, as the
// ingester's loop: the first sweep waits up to 0.8x the period and each period
// has +/- 20% of jitter, so chunk-builders that start together do not flush
// together.
func sweepLoop(ctx context.Context, sweep func(now time.Time), period time.Duration, logger log.Logger) {
	jitter := time.Duration(rand.Int63n(int64(float64(period.Nanoseconds()) * 0.8))) // #nosec G404 -- Jitter does not require a CSPRNG. -- nosemgrep: math-random-used
	initialDelay := time.NewTimer(jitter)
	defer initialDelay.Stop()
	level.Info(logger).Log("msg", "sleeping for initial delay before starting periodic flushing", "delay", jitter)
	select {
	case <-initialDelay.C:
	case <-ctx.Done():
		return
	}

	ticker := util.NewTickerWithJitter(period, period/5)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			sweep(time.Now())
		case <-ctx.Done():
			return
		}
	}
}
