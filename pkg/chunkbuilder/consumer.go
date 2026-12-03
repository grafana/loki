package chunkbuilder

import (
	"context"
	"errors"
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
// batch, they set next to the offset after its last record. They never call
// the committer: nothing commits until checkpoints exist.
func newConsumerFactory(b *builder, workers int, next *atomic.Int64, metrics *metrics, logger log.Logger) partition.ConsumerFactory {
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
			next:          next,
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
	// next is the next offset to consume.
	next    *atomic.Int64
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

// consume applies batch, which the reader fetched at now.
func (c *consumer) consume(ctx context.Context, batch []partition.Record, now time.Time) {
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
	c.next.Store(last.Offset + 1)
	c.metrics.lastOffset.Set(float64(last.Offset))
	c.metrics.consumptionLag.Set(now.Sub(last.Timestamp).Seconds())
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
	c.builder.push(rec.TenantID, stream.Entries, ls, rec.Offset, rec.Timestamp, now, &w.buf)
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
