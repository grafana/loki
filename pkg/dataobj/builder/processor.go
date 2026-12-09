package builder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

type multiBuilder interface {
	// Append appends the lines of a record. After an error that does not wrap
	// errUnrecoverable, the caller skips the record and treats it as processed,
	// also if Append added part of it. After an error that wraps errUnrecoverable,
	// the caller must stop and read the record again.
	Append(ctx context.Context, tenant string, stream logproto.Stream, recTime time.Time, offset int64) (AppendResult, error)
	GetEstimatedSize() int
	// IsEmpty reports whether no builder holds a record.
	IsEmpty() bool
	IsFull() bool
	// Reset drops the builders. It must not change them, because a flush can
	// still use the builders that getBuilders returned. flushOffset is the offset
	// that the flush of these builders raises the ToC watermarks to.
	Reset(flushOffset int64)
	getBuilders() []*tocScopedBuilders
}

// A logsBuilder allows mocking of [logsobj.Builder] in tests.
type logsBuilder interface {
	Append(stream logproto.Stream, recTime time.Time) error
	GetEstimatedSize() int
	IsFull() bool
	FlushAndSort(ctx context.Context) (*dataobj.Object, io.Closer, error)
	TimeRange() dataobj.TimeRange
	GetEarliestRecordTime() time.Time
}

// flushReasonDroppedRecords is the reason of a flush that has no builders and
// only commits the offset of dropped records. A record is dropped if the ToC
// already holds it, or if its tenant has the dataobj-builder disabled.
const flushReasonDroppedRecords = "dropped_records"

// A flushCommitter allows mocking of flushes in tests.
type flushCommitter interface {
	Flush(ctx context.Context, scopedBuilders []*tocScopedBuilders, reason string, offset int64) error
}

// A processor receives records and builds data objects from them.
type processor struct {
	*services.BasicService
	builder         multiBuilder
	decoder         *kafka.Decoder
	records         chan *kgo.Record
	flushCommitter  flushCommitter
	tenantOverrides TenantOverrides

	// droppedRecordsCommitInterval is how long the processor holds the offset of
	// dropped records before it commits it, while it buffers no record. Zero
	// turns it off.
	droppedRecordsCommitInterval time.Duration

	// lastOffset contains the offset of the last record processed (appended or
	// dropped). A flush commits it and raises the ToC watermarks to it.
	lastOffset int64

	// endOffset is the last offset of a backfill run. Nil for a normal builder.
	// The processor flushes and stops at the first record above it.
	endOffset *int64

	// rangeFinished is true after the processor read a record above endOffset
	// and enqueued its last flush.
	rangeFinished bool

	// idleFlushTimeout is the maximum amount of time to wait for more data. If no
	// records are received within this timeout, the current data object builder
	// is flushed. Most of the time, this timeout occurs when a partition is
	// marked as inactive in preparation for a scale down. After a replay that
	// dropped every record, the flush has no builders and only commits the offset.
	idleFlushTimeout time.Duration

	// maxBuilderAge is the maximum age a data object builder can reach before it
	// must be flushed. This happens if a partition does not receive enough data
	// to reach the target size within the allocated time. We would rather flush
	// a small data object and compact it later then wait for more data to arrive
	// and delay querying.
	maxBuilderAge time.Duration

	// firstRecordProcessedAt tracks the wall clock time of the first record that
	// the processor appended or dropped. It starts the maximum builder age and the
	// dropped records commit interval. It must be reset after each flush.
	firstRecordProcessedAt time.Time

	// lastRecordProcessedAt tracks the wall clock time of the last record that
	// the processor appended or dropped. It is used to know if the processor has
	// exceeded the idle timeout. It must be reset after each flush.
	lastRecordProcessedAt time.Time

	// flushes sends flush requests to the flush loop. It has no buffer, so a
	// send blocks while the loop runs the previous flush. The processor then
	// holds the builders of at most two flushes: the one that runs and the one
	// that waits.
	flushes chan flushRequest

	// flushFailed receives the error of the first flush that fails before a
	// shutdown. The flush loop stops after it sends the error.
	flushFailed chan error

	// The flush loop closes flushLoopDone when it stops.
	flushLoopDone chan struct{}

	// expiredByTenant counts the expired entries of each tenant since the last
	// flush. The flush logs and clears it. It is a log and not a metric label,
	// so a tenant that stops sending lines leaves no series behind.
	expiredByTenant map[string]int

	metrics *metrics
	logger  log.Logger
}

// A flushRequest asks the flush loop to flush builders and commit offset.
type flushRequest struct {
	builders []*tocScopedBuilders
	reason   string
	// offset is the offset of the last record that the processor processed. The
	// flush commits it and raises the ToC watermarks to it. The builders can be
	// empty.
	offset int64
}

func newProcessor(
	builder multiBuilder,
	records chan *kgo.Record,
	flushCommitter flushCommitter,
	tenantOverrides TenantOverrides,
	idleFlushTimeout time.Duration,
	maxBuilderAge time.Duration,
	droppedRecordsCommitInterval time.Duration,
	logger log.Logger,
	reg prometheus.Registerer,
) *processor {
	decoder, err := kafka.NewDecoder()
	if err != nil {
		panic(err)
	}
	p := &processor{
		builder:          builder,
		decoder:          decoder,
		records:          records,
		flushCommitter:   flushCommitter,
		tenantOverrides:  tenantOverrides,
		idleFlushTimeout: idleFlushTimeout,
		maxBuilderAge:    maxBuilderAge,
		flushes:          make(chan flushRequest),
		flushFailed:      make(chan error, 1),
		flushLoopDone:    make(chan struct{}),
		expiredByTenant:  make(map[string]int),
		metrics:          newMetrics(reg),
		logger:           logger,

		droppedRecordsCommitInterval: droppedRecordsCommitInterval,
	}
	p.BasicService = services.NewBasicService(p.starting, p.running, p.stopping).WithName("dataobj-builder-processor")
	return p
}

// starting implements [services.StartingFn].
func (p *processor) starting(_ context.Context) error {
	return nil
}

// running implements [services.RunningFn].
func (p *processor) running(ctx context.Context) error {
	return p.Run(ctx)
}

// stopping implements [services.StoppingFn].
func (p *processor) stopping(_ error) error {
	return nil
}

// errStopProcessing means that the flush loop stopped or ctx is canceled, so
// the processor cannot flush anymore. Run stops on it. stopFlushLoop returns
// the error of a failed flush, if any.
var errStopProcessing = errors.New("processor must stop")

// errUnrecoverable means a record failed in a way that the processor must not
// skip, because later commits would lose the record. The processor stops and
// the service fails, so that the builder restarts and reads the record again.
var errUnrecoverable = errors.New("unrecoverable record failure")

func (p *processor) Run(ctx context.Context) error {
	defer level.Info(p.logger).Log("msg", "stopped partition processor")
	level.Info(p.logger).Log("msg", "started partition processor")

	// The flush loop must not outlive the processor. It uses ctx, so it stops
	// soon after a shutdown cancels ctx. Run returns the error of a failed
	// flush, which only stopFlushLoop reads.
	p.startFlushLoop(ctx)

	runErr := p.runUntilStopped(ctx)

	if err := p.stopFlushLoop(); err != nil {
		// The error fails the service. The builder restarts and reads the
		// records again from the last commit.
		level.Error(p.logger).Log("msg", "terminating after failed flush", "err", err)
		return err
	}

	if runErr != nil {
		level.Error(p.logger).Log("msg", "terminating after failed record", "err", runErr)
		return runErr
	}

	// A canceled ctx can stop the flush loop before the last flush commits, and
	// the loop reports no error then. The range is not finished in that case.
	if p.rangeFinished && ctx.Err() == nil {
		level.Info(p.logger).Log("msg", "backfill range finished", "end_offset", *p.endOffset, "last_offset", p.lastOffset)
		p.metrics.backfillFinished.Set(1)
	}

	// Run returns nil after the range of a backfill finished or after a
	// shutdown cancels ctx. Returning ctx.Err() would fail the service while it
	// stops.
	return nil
}

// runUntilStopped processes records until ctx is canceled, the records channel
// closes, the flush loop stops, or a backfill run reads a record above its end
// offset. It returns an error if a record failed in a
// way that the processor must not skip.
func (p *processor) runUntilStopped(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			level.Info(p.logger).Log("msg", "context canceled")
			return nil
		case <-p.flushLoopDone:
			// The processor stops now, not at the next flush, so it does not
			// append records that it can never commit.
			return nil
		case rec, ok := <-p.records:
			if !ok {
				level.Info(p.logger).Log("msg", "channel closed")
				return nil
			}
			if err := p.processRecord(ctx, rec); err != nil {
				// This record will be reprocessed on the restart, so it's not lost.
				if errors.Is(err, errStopProcessing) {
					return nil
				}
				// The record is above the range, so the run does not process it.
				if errors.Is(err, errBackfillFinished) {
					return nil
				}
				if errors.Is(err, errUnrecoverable) {
					// A shutdown can cancel the work of the record. The record is read
					// again after the restart.
					if ctx.Err() != nil {
						return nil
					}
					return err
				}
				level.Error(p.logger).Log("msg", "failed to process record", "err", err)
				p.observeRecordErr(rec)
			}
		case <-time.After(p.idleFlushTimeout):
			// This partition is idle, flush any buffered data.
			p.metrics.setConsumptionLag(0)

			if p.endOffset != nil && !p.rangeFinished {
				level.Info(p.logger).Log("msg", "backfill waits for a record above the end offset", "end_offset", *p.endOffset, "last_offset", p.lastOffset)
			}

			if !p.needsIdleFlush() {
				continue
			}

			enqueued := p.enqueueFlush(ctx, flushReasonIdle)
			if !enqueued {
				return nil
			}
		}
	}
}

// stopAfterOffset makes the processor flush and stop without an error when it
// reads a record above offset.
func (p *processor) stopAfterOffset(offset int64) {
	p.endOffset = &offset
}

// finishRange enqueues the last flush of a backfill run and returns
// errBackfillFinished. The flush commits the offset of the last processed
// record, which is at or below the end offset. It returns errStopProcessing if
// the flush loop stopped or ctx is canceled.
func (p *processor) finishRange(ctx context.Context) error {
	// The processor holds no record if it read none, or if it flushed every
	// record already.
	if !p.firstRecordProcessedAt.IsZero() {
		if !p.enqueueFlush(ctx, flushReasonBackfillEnd) {
			return errStopProcessing
		}
	}
	p.rangeFinished = true
	return errBackfillFinished
}

func (p *processor) processRecord(ctx context.Context, rec *kgo.Record) error {
	if p.endOffset != nil && rec.Offset > *p.endOffset {
		return p.finishRange(ctx)
	}

	// We use the current time to calculate a number of metrics, such as
	// consumption lag, the age of the data object builder, etc.
	now := time.Now()
	p.observeRecord(rec, now)

	if err := p.maybeFlushAndCommit(ctx, now); err != nil {
		return err
	}

	// Check the setting before the decode, so a disabled tenant costs no decode,
	// ToC read or append. Do not cache the lookup, because a cache would delay a
	// change of the limit.
	tenant := string(rec.Key)
	if !p.tenantOverrides.DataObjBuilderEnabled(tenant) {
		// A disabled record counts as processed, so the next flush commits its offset.
		p.metrics.disabledTenantRecords.Inc()
		p.markProcessed(rec, now)
		return nil
	}

	// Try to decode the stream in the record.
	stream, err := p.decoder.DecodeWithoutLabels(rec.Value)
	if err != nil {
		// Retries cannot fix a decode failure, so the processor skips the record.
		p.markProcessed(rec, now)
		return fmt.Errorf("failed to decode stream: %w", err)
	}

	res, err := p.builder.Append(ctx, tenant, stream, rec.Timestamp, rec.Offset)
	p.metrics.droppedRecords.Add(float64(res.Dropped))
	p.metrics.expiredEntries.Add(float64(res.Expired))
	if res.Expired > 0 {
		p.expiredByTenant[tenant] += res.Expired
	}
	if err != nil {
		// The processor skips a failed record, so the record counts as processed. If
		// part of it is in the builders already, the next flush raises the ToC
		// watermark over these lines, so a restart does not append them again. An
		// unrecoverable error stops the processor, and a restart reads the record
		// again.
		if !errors.Is(err, errUnrecoverable) {
			p.markProcessed(rec, now)
		}
		return fmt.Errorf("failed to append stream: %w", err)
	}
	p.metrics.sizeEstimate.Set(float64(p.builder.GetEstimatedSize()))
	p.markProcessed(rec, now)

	return nil
}

func (p *processor) maybeFlushAndCommit(ctx context.Context, now time.Time) error {
	if p.shouldCommitDroppedRecords(now) {
		// No builder holds a record, so the flush writes nothing and only commits the offset.
		if enqueued := p.enqueueFlush(ctx, flushReasonDroppedRecords); !enqueued {
			return errStopProcessing
		}
	}

	if p.shouldFlushDueToMaxAge() {
		if enqueued := p.enqueueFlush(ctx, flushReasonMaxAge); !enqueued {
			return errStopProcessing
		}
	}

	if p.builder.IsFull() {
		if enqueued := p.enqueueFlush(ctx, flushReasonBuilderFull); !enqueued {
			return errStopProcessing
		}
	}

	return nil
}

// markProcessed counts rec as processed. The processor also counts a skipped
// record, so that a flush can raise the ToC watermark over it.
func (p *processor) markProcessed(rec *kgo.Record, now time.Time) {
	if p.firstRecordProcessedAt.IsZero() {
		p.firstRecordProcessedAt = now
	}
	p.lastRecordProcessedAt = now
	p.lastOffset = rec.Offset
}

func (p *processor) shouldFlushDueToMaxAge() bool {
	return p.maxBuilderAge > 0 &&
		!p.firstRecordProcessedAt.IsZero() &&
		time.Since(p.firstRecordProcessedAt) > p.maxBuilderAge
}

// shouldCommitDroppedRecords reports whether the dropped records commit interval
// passed since the first processed record of this flush cycle. The builders
// must be empty, so that the commit cannot pass a buffered record.
func (p *processor) shouldCommitDroppedRecords(now time.Time) bool {
	return p.droppedRecordsCommitInterval > 0 &&
		!p.firstRecordProcessedAt.IsZero() &&
		now.Sub(p.firstRecordProcessedAt) > p.droppedRecordsCommitInterval &&
		p.builder.IsEmpty()
}

func (p *processor) needsIdleFlush() bool {
	if p.lastRecordProcessedAt.IsZero() {
		return false
	}
	return time.Since(p.lastRecordProcessedAt) > p.idleFlushTimeout
}

// enqueueFlush sends the builders to the flush loop as a flush request. The loop
// flushes them, raises the ToC watermarks and commits the offset of the last
// processed record, while the processor keeps appending records to new builders.
//
// enqueueFlush waits while the loop runs the previous flush. It returns false
// if the flush loop stopped or ctx is canceled. The builders are then lost, so
// the caller must stop processing.
func (p *processor) enqueueFlush(ctx context.Context, reason string) bool {
	req := flushRequest{
		builders: p.builder.getBuilders(),
		reason:   reason,
		offset:   p.lastOffset,
	}

	// Reset the state to prepare for building the next data objects. Reset
	// drops the builders from p.builder, and the flush request keeps them.
	p.firstRecordProcessedAt = time.Time{}
	p.lastRecordProcessedAt = time.Time{}
	p.builder.Reset(p.lastOffset)
	p.logExpiredEntries()

	// The size estimate includes these builders until the flush loop takes
	// them.
	defer p.metrics.sizeEstimate.Set(0)

	waitStart := time.Now()
	select {
	case p.flushes <- req:
		p.metrics.flushWaitSeconds.Add(time.Since(waitStart).Seconds())
		return true
	case <-p.flushLoopDone:
		return false
	case <-ctx.Done():
		return false
	}
}

// logExpiredEntries logs the expired entries of each tenant since the last flush,
// and clears the counts.
func (p *processor) logExpiredEntries() {
	for tenant, entries := range p.expiredByTenant {
		level.Warn(p.logger).Log("msg", "dropped log entries past the retention period of the tenant", "tenant", tenant, "entries", entries)
	}
	clear(p.expiredByTenant)
}

// startFlushLoop starts the goroutine that runs the flushes from p.flushes,
// one at a time and in order. The goroutine stops at the first failure, or
// after a flush once ctx is canceled. After it stops it runs no more flushes,
// so no commit passes a failed or canceled flush. A restart reads those
// records again from the last commit.
func (p *processor) startFlushLoop(ctx context.Context) {
	go func() {
		defer close(p.flushLoopDone)
		for req := range p.flushes {
			err := p.flushCommitter.Flush(ctx, req.builders, req.reason, req.offset)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				// The builders are already reset, so the processor cannot flush
				// them again. A restart reads the records again from Kafka.
				p.flushFailed <- fmt.Errorf("%s flush up to offset %d: %w", req.reason, req.offset, err)
				return
			}
			if len(req.builders) == 0 {
				level.Info(p.logger).Log("msg", "committed offset without data objects", "reason", req.reason, "offset", req.offset)
			}
		}
	}()
}

// stopFlushLoop waits for the flush in progress and stops the flush loop. It
// returns the error of a failed flush, or nil. The processor must not call
// enqueueFlush after stopFlushLoop.
func (p *processor) stopFlushLoop() error {
	close(p.flushes)
	<-p.flushLoopDone
	select {
	case err := <-p.flushFailed:
		return err
	default:
		return nil
	}
}

func (p *processor) observeRecord(rec *kgo.Record, now time.Time) {
	p.metrics.records.Inc()
	p.metrics.receivedBytes.Add(float64(len(rec.Value)))
	p.metrics.setLastOffset(rec.Offset)
	p.metrics.setConsumptionLag(now.Sub(rec.Timestamp))
}

func (p *processor) observeRecordErr(rec *kgo.Record) {
	p.metrics.recordFailures.Inc()
	p.metrics.discardedBytes.Add(float64(len(rec.Value)))
}
