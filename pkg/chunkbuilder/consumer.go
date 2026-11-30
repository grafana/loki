package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/concurrency"
	dslog "github.com/grafana/dskit/log"
	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"
)

var (
	// errNoTenant means a record has no key, which holds the tenant.
	errNoTenant = errors.New("the record has no tenant")
	// errNoLabels means the stream of a record has no labels. An empty record
	// decodes to such a stream.
	errNoLabels = errors.New("the stream of the record has no labels")
)

// A position is how far the chunk-builder consumed its partition. The
// consumers advance it, and checkpoints cut at it.
type position struct {
	// mtx is held by a consumer while it applies a batch and advances next,
	// and by the cut of a checkpoint, so the cut sees the builder after
	// exactly the records before next.
	mtx sync.Mutex
	// next is the next offset to consume. The offset lag polls read it
	// without mtx.
	next atomic.Int64
	// consumed is the bytes of the records consumed since the start.
	consumed atomic.Int64
	// notify is called after each batch, so a checkpoint can start once the
	// bytes consumed since the last one pass the cap.
	notify func()
}

func newPosition(next int64) *position {
	p := &position{notify: func() {}}
	p.next.Store(next)
	return p
}

// A worker holds what one consumer worker needs, since a decoder is not safe
// for concurrent use.
type worker struct {
	decoder *kafka.Decoder
	// buf is the buffer that hashes the labels of streams.
	buf []byte
}

// newConsumerFactory returns the factory of the consumers of the reader
// service, which calls it once to catch up at startup and once to run. Both
// consumers share the workers, since their phases never overlap. After each
// batch, they advance pos past its last record. They never call the
// committer: checkpoints commit. fail reports a gap in the offsets.
func newConsumerFactory(b *builder, workers int, pos *position, fail func(error), metrics *metrics, logger log.Logger) partition.ConsumerFactory {
	pool := make(chan *worker, workers)
	for range workers {
		decoder, err := kafka.NewDecoder()
		if err != nil {
			// NewDecoder fails only if the size of its label cache is not
			// positive.
			panic(err)
		}
		pool <- &worker{decoder: decoder, buf: make([]byte, 0, 1024)}
	}
	failureLogger := dslog.NewRateLimitedLogger(logger, failureLogsPerSecond, failureLogsBurst, nil)
	return func(_ partition.Committer, logger log.Logger) (partition.Consumer, error) {
		return &consumer{
			builder:       b,
			workers:       workers,
			pool:          pool,
			pos:           pos,
			fail:          fail,
			metrics:       metrics,
			logger:        logger,
			failureLogger: failureLogger,
		}, nil
	}
}

// A consumer applies the batches of records of the reader service to the
// builder, as the ingester's kafkaConsumer: it groups each batch by stream and
// applies the groups with up to workers goroutines, so each stream's records
// keep their offset order.
type consumer struct {
	builder *builder
	workers int
	pool    chan *worker
	pos     *position
	// fail reports a gap in the offsets, after which the consumer drops
	// every record.
	fail    func(error)
	failed  bool
	metrics *metrics
	logger  log.Logger
	// failureLogger logs decode failures at a limited rate.
	failureLogger log.Logger
}

// Start implements partition.Consumer.
func (c *consumer) Start(ctx context.Context, records <-chan []partition.Record) func() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				drain(records)
				return
			case batch, ok := <-records:
				if !ok {
					return
				}
				if ctx.Err() != nil {
					drain(records)
					return
				}
				c.consume(ctx, batch, time.Now())
			}
		}
	}()
	return wg.Wait
}

// drain drops the batches of records until the reader closes it, which it does
// once it sees its context end. The service is stopping, so it discards their
// chunks anyway.
func drain(records <-chan []partition.Record) {
	for range records { // Drop the batch.
	}
}

// consume applies batch, which the reader fetched at now. It holds the
// position's lock, so a checkpoint never cuts in the middle of a batch.
func (c *consumer) consume(ctx context.Context, batch []partition.Record, now time.Time) {
	c.pos.mtx.Lock()
	defer c.pos.mtx.Unlock()
	if c.failed {
		return
	}
	batch, err := fromOffset(batch, c.pos.next.Load())
	if err != nil {
		c.failed = true
		c.fail(err)
		return
	}
	if len(batch) == 0 {
		return
	}
	var size int
	for i := range batch {
		size += len(batch[i].Content)
	}
	c.metrics.records.Add(float64(len(batch)))
	c.metrics.receivedBytes.Add(float64(size))

	groups := partition.GroupByStream(batch)
	// context.WithoutCancel applies the whole batch, as ingesters do.
	_ = concurrency.ForEachJob(context.WithoutCancel(ctx), len(groups), c.workers, func(_ context.Context, idx int) error {
		w := <-c.pool
		defer func() { c.pool <- w }()
		for _, i := range groups[idx].Indexes {
			c.apply(w, &batch[i], now)
		}
		return nil
	})

	last := batch[len(batch)-1]
	c.pos.next.Store(last.Offset + 1)
	c.pos.consumed.Add(int64(size))
	c.metrics.lastOffset.Set(float64(last.Offset))
	c.metrics.consumptionLag.Set(now.Sub(last.Timestamp).Seconds())
	c.pos.notify()
}

// fromOffset returns the records of batch from next on. A checkpoint already
// holds the records before next, which the reader returns if the consumer
// group's offset fell behind the checkpoint. It returns an error if an offset
// is missing, since Loki's topics have no compaction or transactions, so a gap
// means records were lost: for example the reader drops the records of a fetch
// that also returns an error, and retention can delete records before they are
// consumed. A restart then consumes again from the last checkpoint.
func fromOffset(batch []partition.Record, next int64) ([]partition.Record, error) {
	i := 0
	for i < len(batch) && batch[i].Offset < next {
		i++
	}
	batch = batch[i:]
	for j := range batch {
		if want := next + int64(j); batch[j].Offset != want {
			return nil, fmt.Errorf("the partition reader returned offset %d where offset %d was next, so records are missing", batch[j].Offset, want)
		}
	}
	return batch, nil
}

// apply decodes rec and pushes its entries. It skips a record that fails to
// decode, since reading the record again cannot fix it.
func (c *consumer) apply(w *worker, rec *partition.Record, now time.Time) {
	stream, ls, err := decode(w.decoder, rec)
	if err != nil {
		c.metrics.decodeFailures.Inc()
		level.Warn(c.failureLogger).Log("msg", "skipping a record that failed to decode", "offset", rec.Offset, "err", err)
		return
	}
	c.builder.push(rec.TenantID, stream.Entries, ls, rec.Timestamp, now, &w.buf)
}

// decode decodes the stream in rec, in either record encoding, and parses its
// labels. The entries of the stream are only valid until the decoder decodes
// again.
func decode(decoder *kafka.Decoder, rec *partition.Record) (logproto.Stream, labels.Labels, error) {
	if rec.TenantID == "" {
		return logproto.Stream{}, labels.EmptyLabels(), errNoTenant
	}
	stream, ls, err := decoder.Decode(rec.Content)
	if err != nil {
		return logproto.Stream{}, labels.EmptyLabels(), err
	}
	if ls.IsEmpty() {
		return logproto.Stream{}, labels.EmptyLabels(), errNoLabels
	}
	return stream, ls, nil
}
