package builder

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	dataobj_uploader "github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/scratch"

	"github.com/grafana/loki/pkg/push"
)

var (
	// A builder configuration to be used in tests.
	testBuilderCfg = logsobj.BuilderBaseConfig{
		TargetPageSize:          2048,
		MaxPageRows:             10,
		TargetObjectSize:        1 << 22, // 4 MiB
		TargetSectionSize:       1 << 22, // 4 MiB
		BufferSize:              2048 * 8,
		SectionStripeMergeLimit: 2,
	}
)

func TestProcessor_BuilderMaxAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			ctx            = t.Context()
			reg            = prometheus.NewRegistry()
			m              = newTestMultiBuilder()
			flushCommitter = &mockFlushCommitter{}
			proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
		)
		startTestFlushLoop(ctx, t, proc)

		// Since no records have been pushed, the first append time should be zero,
		// and no flush should have occurred.
		require.True(t, proc.firstRecordProcessedAt.IsZero())
		require.Equal(t, 0, flushCommitter.flushes)

		// Process a record containing some log lines. No flush should occur because
		// the builder has not reached the maximum age.
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant1", time.Now())))

		// The first append time should be set to the current time, but no flush
		// should have occurred.
		require.Equal(t, time.Now(), proc.firstRecordProcessedAt)
		require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
		require.Equal(t, 0, flushCommitter.flushes)

		// Advance time past the maximum age. A flush should occur, and the
		// the log lines from the record should be appended to the next data
		// object, not the one that was just flushed.
		time.Sleep(31 * time.Minute)
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant1", time.Now())))

		// The last flushed time should be updated to the current time, and so should
		// the first append time to reflect the start of the new data object.
		require.Equal(t, time.Now(), proc.firstRecordProcessedAt)
		require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
		require.NotEqual(t, proc.builder.GetEstimatedSize(), 0)
		synctest.Wait()
		require.Equal(t, 1, flushCommitter.flushes)

		// Advance time one last time and push some more logs. No flush should
		// occur because the next builder has not reached the maximum age.
		expectedLastFlushed := time.Now()
		time.Sleep(time.Minute)
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant1", time.Now())))
		require.Equal(t, expectedLastFlushed, proc.firstRecordProcessedAt)
		require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
		require.Equal(t, 1, flushCommitter.flushes)
	})
}

func TestProcessor_FlushesWhenBuilderFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			ctx            = t.Context()
			reg            = prometheus.NewRegistry()
			m              = newTestMultiBuilder()
			flushCommitter = &mockFlushCommitter{}
			proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
		)
		startTestFlushLoop(ctx, t, proc)

		// While the builder is not full, processing a record should append
		// without flushing.
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant", time.Now())))
		require.Equal(t, 0, flushCommitter.flushes)
		require.Equal(t, time.Now(), proc.firstRecordProcessedAt)

		// Mark the builder as full. The next record should trigger a flush
		// before it is appended, starting a new data object.
		m.forceFull = true
		flushedAt := time.Now()
		time.Sleep(time.Minute)
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant", time.Now())))

		// Exactly one flush should have occurred, and the record should still
		// have been appended afterwards, resetting firstRecordProcessedAt to the current
		// time rather than the time of the first append.
		synctest.Wait()
		require.Equal(t, 1, flushCommitter.flushes)
		require.NotEqual(t, flushedAt, proc.firstRecordProcessedAt)
		require.Equal(t, time.Now(), proc.firstRecordProcessedAt)
		require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
	})
}

func TestPartitionProcessor_IdleFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			ctx            = t.Context()
			reg            = prometheus.NewRegistry()
			m              = newTestMultiBuilder()
			flushCommitter = &mockFlushCommitter{}
			proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
		)
		startTestFlushLoop(ctx, t, proc)

		// The idle flush timeout has not been exceeded, no flush should occur.
		require.False(t, proc.needsIdleFlush())
		require.Equal(t, 0, flushCommitter.flushes)

		// Advance time past the idle flush time. No flush should occur because
		// the builder is empty.
		time.Sleep(6 * time.Minute)
		require.False(t, proc.needsIdleFlush())
		require.Equal(t, 0, flushCommitter.flushes)

		// Process a record containing some log lines. No flush should occur because
		// when log lines are appended to the builder it resets the idle timeout.
		require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant1", time.Now())))
		require.False(t, proc.firstRecordProcessedAt.IsZero())
		require.False(t, proc.lastRecordProcessedAt.IsZero())
		require.False(t, proc.needsIdleFlush())
		require.Equal(t, 0, flushCommitter.flushes)

		// Advance time past the idle timeout. A flush should occur.
		time.Sleep(6 * time.Minute)
		require.True(t, proc.needsIdleFlush())
		require.True(t, proc.enqueueFlush(ctx, flushReasonIdle))
		synctest.Wait()
		require.Equal(t, 1, flushCommitter.flushes)
	})
}

// failureFlusher is a special flusher that always fails.
type failureFlusher struct{}

func (f *failureFlusher) Flush(_ context.Context, _ logsBuilder, _ class, _ string) (*dataobj.Object, io.Closer, string, error) {
	return nil, nil, "", errors.New("mock error")
}

type failureFlushCommitter struct{}

func (m *failureFlushCommitter) Flush(_ context.Context, _ []*tocScopedBuilders, _ string, _ int64) error {
	return errors.New("mock error")
}

// fixedErrFlushCommitter always returns the configured error. It is used to
// verify which flush failures stop the processor with an error.
// If waitForCancel is true, Flush returns only after ctx is canceled.
type fixedErrFlushCommitter struct {
	err           error
	waitForCancel bool
}

func (m *fixedErrFlushCommitter) Flush(ctx context.Context, _ []*tocScopedBuilders, _ string, _ int64) error {
	if m.waitForCancel {
		<-ctx.Done()
	}
	return m.err
}

func TestPartitionProcessor_Flush(t *testing.T) {
	t.Run("should succeed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				ctx            = t.Context()
				reg            = prometheus.NewRegistry()
				m              = newTestMultiBuilder()
				flushCommitter = &mockFlushCommitter{}
				proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
			)
			startTestFlushLoop(ctx, t, proc)

			// No flush should have occurred.
			require.Equal(t, 0, flushCommitter.flushes)

			// Process a record containing some log lines. No flush should occur.
			rec1 := newTestRecord(t, "tenant", time.Now())
			require.NoError(t, proc.processRecord(ctx, rec1))
			require.Equal(t, time.Now(), proc.firstRecordProcessedAt)
			require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
			require.Equal(t, rec1.Offset, proc.lastOffset)

			// Advance time and force a flush.
			time.Sleep(time.Second)
			require.True(t, proc.enqueueFlush(ctx, "test"))
			synctest.Wait()
			require.Equal(t, 1, flushCommitter.flushes)

			// enqueueFlush resets these fields when it sends the flush request.
			require.True(t, proc.firstRecordProcessedAt.IsZero())
			require.True(t, proc.lastRecordProcessedAt.IsZero())
		})
	})

	t.Run("should fail", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				ctx            = t.Context()
				reg            = prometheus.NewRegistry()
				m              = newTestMultiBuilder()
				flushCommitter = &failureFlushCommitter{}
				proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
			)
			stop := startTestFlushLoop(ctx, t, proc)

			// Process a record containing some log lines. No flush should occur.
			rec := newTestRecord(t, "tenant", time.Now())
			require.NoError(t, proc.processRecord(ctx, rec))
			require.Equal(t, time.Now(), proc.firstRecordProcessedAt)
			require.Equal(t, time.Now(), proc.lastRecordProcessedAt)
			require.Equal(t, rec.Offset, proc.lastOffset)

			// Advance time and force a flush. The flush runs in the flush loop
			// and fails. The flusher is not re-entrant, so the flush loop stops
			// with the error. The partition processor then restarts and reads
			// the records again from Kafka.
			time.Sleep(time.Second)
			require.True(t, proc.enqueueFlush(ctx, "forced"))
			err := stop()
			require.ErrorContains(t, err, fmt.Sprintf("forced flush up to offset %d: mock error", rec.Offset))

			// enqueueFlush reset these fields when it sent the flush request, before
			// the flush failed.
			require.True(t, proc.firstRecordProcessedAt.IsZero())
			require.True(t, proc.lastRecordProcessedAt.IsZero())
		})
	})

	t.Run("stops the flush loop without an error when a flush fails after shutdown cancels the context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				ctx, cancel    = context.WithCancel(t.Context())
				reg            = prometheus.NewRegistry()
				m              = newTestMultiBuilder()
				flushCommitter = &fixedErrFlushCommitter{err: errors.New("mock error"), waitForCancel: true}
				proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
			)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant", time.Now())))

			require.True(t, proc.enqueueFlush(ctx, "forced"))
			cancel()
			synctest.Wait()

			// The flush loop stopped, so a later flush fails.
			require.NoError(t, proc.processRecord(ctx, newTestRecord(t, "tenant", time.Now())))
			require.False(t, proc.enqueueFlush(ctx, "forced"))
			require.NoError(t, stop())
		})
	})

	t.Run("stops the flush loop with an error when a flush fails with context.Canceled while the context is live", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				ctx            = t.Context()
				reg            = prometheus.NewRegistry()
				m              = newTestMultiBuilder()
				flushCommitter = &fixedErrFlushCommitter{err: context.Canceled}
				proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
			)
			stop := startTestFlushLoop(ctx, t, proc)

			rec := newTestRecord(t, "tenant", time.Now())
			require.NoError(t, proc.processRecord(ctx, rec))

			require.True(t, proc.enqueueFlush(ctx, "forced"))
			err := stop()
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, fmt.Sprintf("forced flush up to offset %d", rec.Offset))
		})
	})
}

func TestPartitionProcessor_FlushSplitsAcrossTenantsAndWindows(t *testing.T) {
	// Records whose entries span multiple tenants and TOC windows must be
	// flushed as one builder per tenant and window, while still committing a
	// single Kafka offset.
	synctest.Test(t, func(t *testing.T) {
		var (
			ctx            = t.Context()
			reg            = prometheus.NewRegistry()
			m              = newTestMultiBuilder()
			flushCommitter = &mockFlushCommitter{}
			proc           = newProcessor(m, nil, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), reg)
		)
		startTestFlushLoop(ctx, t, proc)

		w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
		w2 := w1.Add(metastore.MetastoreWindowSize)
		w3 := w2.Add(metastore.MetastoreWindowSize)
		require.NoError(t, proc.processRecord(ctx, newTestMultiWindowRecord(t, "tenant-a", []time.Time{w1, w2, w3})))
		rec := newTestMultiWindowRecord(t, "tenant-b", []time.Time{w1, w2})
		rec.Offset = 1
		require.NoError(t, proc.processRecord(ctx, rec))

		// Three windows for tenant-a and two for tenant-b.
		require.Len(t, m.getBuilders(), 5)

		require.True(t, proc.enqueueFlush(ctx, "forced"))
		synctest.Wait()
		require.Equal(t, 1, flushCommitter.flushes)
		require.Equal(t, 5, flushCommitter.lastBuilderCount)
		require.Equal(t, rec.Offset, flushCommitter.lastOffset)

		// enqueueFlush resets the multi-builder when it sends the flush request.
		require.Empty(t, m.getBuilders())
		require.Equal(t, 0, m.GetEstimatedSize())
	})
}

func TestProcessor_ConsumeDuringFlush(t *testing.T) {
	newProc := func(records chan *kgo.Record) (*processor, *mockMultiBuilder, *gatedFlushCommitter) {
		m := newTestMultiBuilder()
		flushCommitter := newGatedFlushCommitter()
		proc := newProcessor(m, records, flushCommitter, testOverrides{}, 5*time.Minute, 30*time.Minute, 0, log.NewNopLogger(), prometheus.NewRegistry())
		return proc, m, flushCommitter
	}
	// waitRun fails the test if Run does not return within a minute of fake
	// time. The idle flush timeout is longer, so an idle flush cannot hide a
	// Run that does not return.
	waitRun := func(t *testing.T, ran <-chan error) error {
		select {
		case err := <-ran:
			return err
		case <-time.After(time.Minute):
			t.Fatal("Run did not return")
			return nil
		}
	}
	newRecord := func(t *testing.T, offset int64) *kgo.Record {
		rec := newTestRecord(t, "tenant", time.Now())
		rec.Offset = offset
		return rec
	}

	t.Run("appends records while the previous flush runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			proc, m, flushCommitter := newProc(nil)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newRecord(t, 1)))
			m.forceFull = true
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 2)))
			synctest.Wait()
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())

			m.forceFull = false
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 3)))
			require.Equal(t, int64(3), proc.lastOffset)
			require.Len(t, m.getBuilders(), 1)
			require.Equal(t, time.Now(), proc.firstRecordProcessedAt)

			flushCommitter.results <- nil
			require.NoError(t, stop())
		})
	})

	t.Run("starts the next flush only after the previous flush commits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			proc, m, flushCommitter := newProc(nil)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newRecord(t, 1)))
			m.forceFull = true
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 2)))

			processed := make(chan error)
			go func() { processed <- proc.processRecord(ctx, newRecord(t, 3)) }()
			synctest.Wait()
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())

			flushCommitter.results <- nil
			require.NoError(t, <-processed)
			synctest.Wait()
			require.Equal(t, []int64{1, 2}, flushCommitter.startedOffsets())

			flushCommitter.results <- nil
			require.NoError(t, stop())
		})
	})

	t.Run("reports the time spent waiting for the previous flush and keeps the waiting builders in the size estimate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			proc, m, flushCommitter := newProc(nil)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newRecord(t, 1)))
			m.forceFull = true
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 2)))
			waitingSize := float64(m.GetEstimatedSize())
			require.Equal(t, waitingSize, testutil.ToFloat64(proc.metrics.sizeEstimate))

			processed := make(chan error)
			go func() { processed <- proc.processRecord(ctx, newRecord(t, 3)) }()
			time.Sleep(10 * time.Second)
			require.Equal(t, waitingSize, testutil.ToFloat64(proc.metrics.sizeEstimate))

			flushCommitter.results <- nil
			require.NoError(t, <-processed)
			require.Equal(t, 10.0, testutil.ToFloat64(proc.metrics.flushWaitSeconds))

			flushCommitter.results <- nil
			require.NoError(t, stop())
		})
	})

	t.Run("rejects the next flush after a flush fails and returns the failure from stopFlushLoop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			proc, m, flushCommitter := newProc(nil)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newRecord(t, 1)))
			m.forceFull = true
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 2)))
			flushCommitter.results <- errors.New("mock error")
			synctest.Wait()

			err := proc.processRecord(ctx, newRecord(t, 3))
			require.ErrorIs(t, err, errStopProcessing)
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())

			err = stop()
			require.ErrorContains(t, err, "builder_full flush up to offset 1: mock error")
		})
	})

	t.Run("stops Run when a background flush fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			records := make(chan *kgo.Record)
			proc, m, flushCommitter := newProc(records)

			ran := make(chan error)
			go func() { ran <- proc.Run(t.Context()) }()
			records <- newRecord(t, 1)
			synctest.Wait()
			m.forceFull = true
			records <- newRecord(t, 2)
			synctest.Wait()

			flushCommitter.results <- errors.New("mock error")
			err := waitRun(t, ran)
			require.ErrorContains(t, err, "builder_full flush up to offset 1: mock error")
		})
	})

	t.Run("waits for the background flush before Run returns", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			records := make(chan *kgo.Record)
			proc, m, flushCommitter := newProc(records)

			ran := make(chan error, 1)
			go func() { ran <- proc.Run(t.Context()) }()
			records <- newRecord(t, 1)
			synctest.Wait()
			m.forceFull = true
			records <- newRecord(t, 2)
			synctest.Wait()

			close(records)
			synctest.Wait()
			require.Empty(t, ran)

			flushCommitter.results <- nil
			require.NoError(t, waitRun(t, ran))
		})
	})

	t.Run("keeps the flushing builders apart from the builders that receive new records", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			proc, m, flushCommitter := newProc(nil)
			stop := startTestFlushLoop(ctx, t, proc)

			require.NoError(t, proc.processRecord(ctx, newRecord(t, 1)))
			m.forceFull = true
			require.NoError(t, proc.processRecord(ctx, newRecord(t, 2)))
			m.forceFull = false
			synctest.Wait()

			flushing := flushCommitter.startedBuilders()[0]
			require.Len(t, flushing, 1)
			flushingSize := flushing[0].estimatedSize()

			// The records have the tenant and window of the flushing builder.
			// They must go to a new builder all the same.
			for offset := int64(3); offset < 10; offset++ {
				require.NoError(t, proc.processRecord(ctx, newRecord(t, offset)))
			}
			require.Equal(t, flushingSize, flushing[0].estimatedSize())
			require.Len(t, m.getBuilders(), 1)
			require.NotSame(t, flushing[0].inTime, m.getBuilders()[0].inTime)

			flushCommitter.results <- nil
			require.NoError(t, stop())
		})
	})

	t.Run("stops reading records while the next flush waits for the previous one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			records := make(chan *kgo.Record)
			proc, m, flushCommitter := newProc(records)

			ran := make(chan error, 1)
			go func() { ran <- proc.Run(t.Context()) }()
			records <- newRecord(t, 1)
			synctest.Wait()
			m.forceFull = true
			records <- newRecord(t, 2)
			records <- newRecord(t, 3)
			synctest.Wait()

			select {
			case records <- newRecord(t, 4):
				t.Fatal("Run read a record while the next flush waited for the previous one")
			default:
			}
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())

			m.forceFull = false
			flushCommitter.results <- nil
			records <- newRecord(t, 4)
			synctest.Wait()
			require.Equal(t, []int64{1, 2}, flushCommitter.startedOffsets())
			require.Equal(t, 1, flushCommitter.maxConcurrentFlushes())

			flushCommitter.results <- nil
			close(records)
			require.NoError(t, waitRun(t, ran))
		})
	})

	t.Run("starts an idle flush only after the previous flush commits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			records := make(chan *kgo.Record)
			proc, m, flushCommitter := newProc(records)

			ran := make(chan error, 1)
			go func() { ran <- proc.Run(t.Context()) }()
			records <- newRecord(t, 1)
			synctest.Wait()
			m.forceFull = true
			records <- newRecord(t, 2)
			synctest.Wait()
			m.forceFull = false

			// The idle flush timeout is 5 minutes. The first timer fires at
			// exactly 5 minutes, which is not past the timeout, so the idle
			// flush starts at the second timer.
			time.Sleep(11 * time.Minute)
			synctest.Wait()
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())

			flushCommitter.results <- nil
			synctest.Wait()
			require.Equal(t, []int64{1, 2}, flushCommitter.startedOffsets())
			require.Equal(t, []string{flushReasonBuilderFull, flushReasonIdle}, flushCommitter.startedReasons())

			flushCommitter.results <- nil
			close(records)
			require.NoError(t, waitRun(t, ran))
		})
	})

	t.Run("starts no later flush and counts no failed record when Run stops while a flush waits for the previous one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			records := make(chan *kgo.Record)
			proc, m, flushCommitter := newProc(records)

			ran := make(chan error, 1)
			go func() { ran <- proc.Run(ctx) }()
			records <- newRecord(t, 1)
			synctest.Wait()
			m.forceFull = true
			records <- newRecord(t, 2)
			records <- newRecord(t, 3)
			synctest.Wait()

			cancel()
			require.NoError(t, waitRun(t, ran))
			require.Equal(t, []int64{1}, flushCommitter.startedOffsets())
			require.Zero(t, testutil.ToFloat64(proc.metrics.recordFailures))
		})
	})

	t.Run("builds the same data objects and indexes as a flush that blocks consumption", func(t *testing.T) {
		recordsByFlush := newTestFlushRecords(t, 3, 300)

		wantObjects, wantOffsets := flushSerially(t, recordsByFlush)
		objects, offsets := runWithRealStack(t, recordsByFlush)

		require.NotEmpty(t, wantObjects)
		require.Equal(t, wantOffsets, offsets)
		require.Equal(t, slices.Sorted(maps.Keys(wantObjects)), slices.Sorted(maps.Keys(objects)))
		for name, data := range wantObjects {
			require.Equal(t, data, objects[name], "object %s", name)
		}
	})
}

// newTestFlushRecords returns the records of n flushes, with size records
// for each flush. The offsets increase across flushes. The records belong to
// three tenants and span two ToCs. The entries of each stream are out
// of order, so the sort has work to do.
func newTestFlushRecords(t *testing.T, n, size int) [][]*kgo.Record {
	base := time.Date(2026, time.October, 1, 6, 0, 0, 0, time.UTC)
	var (
		recordsByFlush [][]*kgo.Record
		offset         int64
	)
	for f := range n {
		var records []*kgo.Record
		for i := range size {
			ts := base.Add(time.Duration(f*size+(i*37)%size) * time.Minute)
			stream := logproto.Stream{
				Labels:  fmt.Sprintf(`{app="app-%d", pod="pod-%d"}`, i%4, i%7),
				Entries: []push.Entry{{Timestamp: ts, Line: fmt.Sprintf("level=info flush=%d line=%d", f, i)}},
			}
			value, err := stream.Marshal()
			require.NoError(t, err)
			records = append(records, &kgo.Record{
				Key:       []byte(fmt.Sprintf("tenant-%d", i%3)),
				Value:     value,
				Timestamp: ts,
				Offset:    offset,
			})
			offset++
		}
		recordsByFlush = append(recordsByFlush, records)
	}
	return recordsByFlush
}

// A realStack is the production flush committer, with the production sort,
// upload, index and ToC writer, on an in-memory bucket.
type realStack struct {
	factory        *logsobj.BuilderFactory
	targetSize     int
	flushCommitter *flushCommitterImpl
	watermarks     *watermarkCache
	committer      *mockCommitter
	bucket         *objstore.InMemBucket
}

func newRealStack(t *testing.T) *realStack {
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.LogsobjBuilder.DropDuplicates = true

	var (
		logger       = log.NewNopLogger()
		reg          = prometheus.NewRegistry()
		scratchStore = scratch.NewMemory()
		bucket       = objstore.NewInMemBucket()
		idxBucket    = objstore.NewPrefixedBucket(bucket, "index/")
		committer    = &mockCommitter{}
	)
	factory, err := logsobj.NewBuilderFactory(cfg.LogsobjBuilder, scratchStore, logsobj.NewBuilderMetrics(), logger, logsobj.NoTenantOverrides{})
	require.NoError(t, err)
	indexobjMetrics := indexobj.NewBuilderMetrics(reg)
	indexer, err := index.NewSimpleIndexer(cfg.IndexobjBuilder, scratchStore, logger, idxBucket, index.NewIndexerMetrics(reg), indexobjMetrics, index.NewCalculatorMetrics(reg), fakeTenantOverrides{})
	require.NoError(t, err)
	var (
		uploader  = dataobj_uploader.New(dataobj_uploader.Config{SHAPrefixSize: 2}, bucket, logger)
		flusher   = newFlusher(uploader, logger, reg)
		tocWriter = metastore.NewTableOfContentsWriter(idxBucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, logger, metastore.NewTocWriterMetrics(reg), indexobjMetrics)
	)
	watermarks := newWatermarkCache("test-topic", 0, idxBucket, NewWatermarkMetrics(reg))
	return &realStack{
		factory:        factory,
		targetSize:     int(cfg.LogsobjBuilder.TargetObjectSize),
		watermarks:     watermarks,
		flushCommitter: newFlushCommitter(flusher, committer, indexer, tocWriter, "test-topic", 0, 1, logger, reg),
		committer:      committer,
		bucket:         bucket,
	}
}

// flushSerially appends the records of each flush to a multi-builder, then
// flushes them with a real stack and waits for the flush to end. It uses no
// processor, so no append overlaps a flush. It returns the contents of the
// bucket and the committed offsets.
func flushSerially(t *testing.T, recordsByFlush [][]*kgo.Record) (map[string][]byte, []int64) {
	stack := newRealStack(t)
	decoder, err := kafka.NewDecoder()
	require.NoError(t, err)

	m := NewMultiObjectBuilder(stack.factory, stack.targetSize, stack.watermarks, testOverrides{})
	for _, records := range recordsByFlush {
		for _, rec := range records {
			stream, err := decoder.DecodeWithoutLabels(rec.Value)
			require.NoError(t, err)
			_, err = m.Append(t.Context(), string(rec.Key), stream, rec.Timestamp, rec.Offset)
			require.NoError(t, err)
		}
		require.NoError(t, stack.flushCommitter.Flush(t.Context(), m.getBuilders(), "test", records[len(records)-1].Offset))
		m.Reset(records[len(records)-1].Offset)
	}
	return maps.Clone(stack.bucket.Objects()), stack.committer.offsets
}

// runWithRealStack sends the records of each flush to a running processor
// with a real stack. It returns the contents of the bucket and the committed
// offsets.
//
// The multi-builder reports itself full after the records of one flush, so
// the processor flushes at the same records as flushSerially. One more record
// makes the processor flush the records of the last flush. The processor
// never flushes that record.
func runWithRealStack(t *testing.T, recordsByFlush [][]*kgo.Record) (map[string][]byte, []int64) {
	var (
		stack   = newRealStack(t)
		records = make(chan *kgo.Record)
		m       = &fixedCountMultiBuilder{
			MultiObjectBuilder: NewMultiObjectBuilder(stack.factory, stack.targetSize, stack.watermarks, testOverrides{}),
			fullAfter:          len(recordsByFlush[0]),
		}
		proc = newProcessor(m, records, stack.flushCommitter, testOverrides{}, time.Hour, 0, 0, log.NewNopLogger(), prometheus.NewRegistry())
		ran  = make(chan error, 1)
	)
	go func() { ran <- proc.Run(t.Context()) }()

	last := recordsByFlush[len(recordsByFlush)-1]
	trailer := newTestRecord(t, "tenant-0", last[len(last)-1].Timestamp)
	trailer.Offset = last[len(last)-1].Offset + 1
	go func() {
		for _, flushRecords := range recordsByFlush {
			for _, rec := range flushRecords {
				records <- rec
			}
		}
		records <- trailer
		close(records)
	}()

	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("Run did not return")
	}
	return maps.Clone(stack.bucket.Objects()), stack.committer.offsets
}

// startTestFlushLoop starts the flush loop of proc, for a test that does not
// call Run. The returned function stops the loop and returns its error. A
// second call returns the same error. The loop also stops when the test ends.
func startTestFlushLoop(ctx context.Context, t *testing.T, proc *processor) (stop func() error) {
	proc.startFlushLoop(ctx)
	stop = sync.OnceValue(proc.stopFlushLoop)
	t.Cleanup(func() { _ = stop() })
	return stop
}

// newTestBuilder returns a new logsobj.Builder with registered metrics.
func newTestBuilder(t *testing.T, reg prometheus.Registerer) *logsobj.Builder {
	m := logsobj.NewBuilderMetrics()
	require.NoError(t, m.Register(reg))
	b, err := logsobj.NewBuilder("test", testBuilderCfg, scratch.NewMemory(), m, log.NewNopLogger(), logsobj.NoTenantOverrides{})
	require.NoError(t, err)
	return b
}

// testRecordOffsets gives each record of newTestRecord a higher offset than the
// one before, as in a Kafka partition.
var testRecordOffsets atomic.Int64

// newTestRecord returns a new record containing the stream.
func newTestRecord(t *testing.T, tenant string, now time.Time) *kgo.Record {
	rec := kgo.Record{
		Key:       []byte(tenant),
		Timestamp: now,
		Offset:    testRecordOffsets.Inc(),
	}
	stream := logproto.Stream{
		Labels: `{foo="bar"}`,
		Entries: []push.Entry{{
			Timestamp: now,
			Line:      "baz",
		}},
	}
	var err error
	rec.Value, err = stream.Marshal()
	require.NoError(t, err)
	return &rec
}

// newTestMultiWindowRecord returns a record whose stream contains one entry
// per provided timestamp. It is used to exercise records that span multiple
// TOC windows. The record timestamp is the first window.
func newTestMultiWindowRecord(t *testing.T, tenant string, windows []time.Time) *kgo.Record {
	require.NotEmpty(t, windows)
	rec := kgo.Record{
		Key:       []byte(tenant),
		Timestamp: windows[0],
	}
	stream := logproto.Stream{Labels: `{foo="bar"}`}
	for i, w := range windows {
		stream.Entries = append(stream.Entries, push.Entry{
			Timestamp: w.Add(time.Minute),
			Line:      fmt.Sprintf("line-%d", i),
		})
	}
	var err error
	rec.Value, err = stream.Marshal()
	require.NoError(t, err)
	return &rec
}

// fakeTenantOverrides is a [index.TenantOverrides] that gives each tenant its own
// bloom deny list. A tenant that is not in the map has an empty list.
type fakeTenantOverrides map[string][]string

func (o fakeTenantOverrides) DataObjBloomDenyList(tenant string) []string { return o[tenant] }

func TestProcessor_AppendErrors(t *testing.T) {
	rec := testWindow1.Add(6 * time.Hour)
	newProc := func(factory *testBuilderFactory) *processor {
		m := NewMultiObjectBuilder(factory, math.MaxInt, newTestWatermarks(), constThreshold(testLateThreshold))
		return newProcessor(m, make(chan *kgo.Record), &mockFlushCommitter{}, testOverrides{}, time.Hour, 0, 0, log.NewNopLogger(), prometheus.NewRegistry())
	}
	newRecord := func(t *testing.T, offset int64) *kgo.Record {
		stream := lateAndFreshStream(rec, "1")
		value, err := stream.Marshal()
		require.NoError(t, err)
		return &kgo.Record{Key: []byte("tenant"), Value: value, Timestamp: rec, Offset: offset}
	}

	t.Run("skips the record but counts it as processed when the late builder fails after the in-time builder got its lines", func(t *testing.T) {
		factory := newTestBuilderFactory()
		factory.failAt = 1
		p := newProc(factory)

		err := p.processRecord(t.Context(), newRecord(t, 5))

		require.Error(t, err)
		require.NotErrorIs(t, err, errUnrecoverable)
		require.Equal(t, int64(5), p.lastOffset)
		require.False(t, p.firstRecordProcessedAt.IsZero())
	})

	t.Run("skips the record and counts it as processed when no builder got its lines", func(t *testing.T) {
		factory := newTestBuilderFactory()
		factory.failAt = 0
		p := newProc(factory)

		err := p.processRecord(t.Context(), newRecord(t, 5))

		require.Error(t, err)
		require.NotErrorIs(t, err, errUnrecoverable)
		require.Equal(t, int64(5), p.lastOffset)
	})

	t.Run("does not count the record as processed when the error is unrecoverable", func(t *testing.T) {
		watermarks := newBucketWatermarks(failingBucket{Bucket: objstore.NewInMemBucket(), err: errors.New("boom")})
		m := NewMultiObjectBuilder(newTestBuilderFactory(), math.MaxInt, watermarks, constThreshold(testLateThreshold))
		p := newProcessor(m, make(chan *kgo.Record), &mockFlushCommitter{}, testOverrides{}, time.Hour, 0, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.lastOffset = 3

		err := p.processRecord(t.Context(), newRecord(t, 5))

		require.ErrorIs(t, err, errUnrecoverable)
		require.Equal(t, int64(3), p.lastOffset)
	})

	t.Run("counts a record that fails to decode as processed", func(t *testing.T) {
		p := newProc(newTestBuilderFactory())

		err := p.processRecord(t.Context(), &kgo.Record{Key: []byte("tenant"), Value: []byte("not a stream"), Offset: 7})

		require.Error(t, err)
		require.Equal(t, int64(7), p.lastOffset)
	})
}

const testDroppedRecordsCommitInterval = time.Minute

func TestProcessor_CommitDroppedRecords(t *testing.T) {
	// The ToC of tenant "dropped" holds a watermark of 20, so the builder drops
	// its records up to offset 20. The ToC of tenant "kept" has no watermark.
	newProc := func(t *testing.T, fc flushCommitter, interval time.Duration, records chan *kgo.Record) (*processor, *mockMultiBuilder) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "dropped", testWindow1, 20)
		m := &mockMultiBuilder{MultiObjectBuilder: NewMultiObjectBuilder(newTestBuilderFactory(), int(testBuilderCfg.TargetObjectSize), newBucketWatermarks(bucket), testOverrides{})}
		return newProcessor(m, records, fc, testOverrides{}, 5*time.Minute, time.Hour, interval, log.NewNopLogger(), prometheus.NewRegistry()), m
	}
	feed := func(t *testing.T, p *processor, tenant string, offset int64) error {
		t.Helper()
		rec := newTestRecord(t, tenant, testWindow1.Add(time.Minute))
		rec.Offset = offset
		return p.processRecord(t.Context(), rec)
	}

	t.Run("commits the last dropped offset once the interval passes when every record is dropped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p, _ := newProc(t, fc, testDroppedRecordsCommitInterval, nil)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "dropped", 0))
			time.Sleep(testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 1))
			synctest.Wait()
			require.Zero(t, fc.flushes)

			time.Sleep(time.Second)
			require.NoError(t, feed(t, p, "dropped", 2))
			synctest.Wait()

			require.Equal(t, 1, fc.flushes)
			require.Zero(t, fc.lastBuilderCount)
			require.Equal(t, int64(1), fc.lastOffset)
			require.Equal(t, flushReasonDroppedRecords, fc.lastReason)
		})
	})

	t.Run("never commits dropped records when the interval is zero", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p, _ := newProc(t, fc, 0, nil)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "dropped", 0))
			time.Sleep(10 * testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 1))
			synctest.Wait()

			require.Zero(t, fc.flushes)
		})
	})

	t.Run("commits the last dropped offset at the idle timeout when records stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			records := make(chan *kgo.Record)
			p, _ := newProc(t, fc, 0, records)
			ctx, cancel := context.WithCancel(t.Context())
			ran := make(chan error, 1)
			go func() { ran <- p.Run(ctx) }()

			for offset := range int64(4) {
				rec := newTestRecord(t, "dropped", testWindow1.Add(time.Minute))
				rec.Offset = offset
				records <- rec
			}
			time.Sleep(11 * time.Minute)
			synctest.Wait()
			cancel()

			require.NoError(t, <-ran)
			require.Equal(t, 1, fc.flushes)
			require.Zero(t, fc.lastBuilderCount)
			require.Equal(t, int64(3), fc.lastOffset)
			require.Equal(t, flushReasonIdle, fc.lastReason)
		})
	})

	t.Run("does not commit while a record is buffered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p, m := newProc(t, fc, testDroppedRecordsCommitInterval, nil)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "kept", 0))
			for offset := int64(1); offset <= 5; offset++ {
				time.Sleep(testDroppedRecordsCommitInterval)
				require.NoError(t, feed(t, p, "dropped", offset))
			}
			synctest.Wait()
			require.Zero(t, fc.flushes)
			require.Len(t, m.getBuilders(), 1)

			require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))
			synctest.Wait()
			require.Equal(t, 1, fc.flushes)
			require.Equal(t, 1, fc.lastBuilderCount)
			require.Equal(t, int64(5), fc.lastOffset)
		})
	})

	t.Run("commits dropped records again after the buffered record is flushed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p, _ := newProc(t, fc, testDroppedRecordsCommitInterval, nil)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "kept", 0))
			require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))
			require.NoError(t, feed(t, p, "dropped", 1))
			time.Sleep(2 * testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 2))
			synctest.Wait()

			require.Equal(t, 2, fc.flushes)
			require.Zero(t, fc.lastBuilderCount)
			require.Equal(t, int64(1), fc.lastOffset)
			require.Equal(t, flushReasonDroppedRecords, fc.lastReason)
		})
	})

	t.Run("stops processing when the commit of dropped records fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, _ := newProc(t, &fixedErrFlushCommitter{err: errors.New("mock error")}, testDroppedRecordsCommitInterval, nil)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "dropped", 0))
			time.Sleep(2 * testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 1))
			synctest.Wait()
			require.ErrorContains(t, <-p.flushFailed, "dropped_records flush up to offset 0: mock error")

			time.Sleep(2 * testDroppedRecordsCommitInterval)
			require.ErrorIs(t, feed(t, p, "dropped", 2), errStopProcessing)
		})
	})

	t.Run("logs the reason and the offset of a flush without builders", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf bytes.Buffer
			p, _ := newProc(t, &mockFlushCommitter{}, testDroppedRecordsCommitInterval, nil)
			p.logger = log.NewLogfmtLogger(&buf)
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, feed(t, p, "dropped", 7))
			time.Sleep(2 * testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 8))
			synctest.Wait()

			require.Contains(t, buf.String(), "committed offset without data objects")
			require.Contains(t, buf.String(), "reason=dropped_records")
			require.Contains(t, buf.String(), "offset=7")
		})
	})

	t.Run("commits the last dropped offset and writes no object with the real flush committer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stack := newRealStack(t)
			bucket := objstore.NewInMemBucket()
			writeTestWatermark(t, bucket, "dropped", testWindow1, 20)
			m := NewMultiObjectBuilder(stack.factory, stack.targetSize, newBucketWatermarks(bucket), testOverrides{})
			p := newProcessor(m, nil, stack.flushCommitter, testOverrides{}, 5*time.Minute, time.Hour, testDroppedRecordsCommitInterval, log.NewNopLogger(), prometheus.NewRegistry())
			startTestFlushLoop(t.Context(), t, p)

			for offset := range int64(10) {
				require.NoError(t, feed(t, p, "dropped", offset))
			}
			time.Sleep(2 * testDroppedRecordsCommitInterval)
			require.NoError(t, feed(t, p, "dropped", 10))
			synctest.Wait()

			require.Equal(t, []int64{9}, stack.committer.offsets)
			require.Empty(t, stack.bucket.Objects())
		})
	})
}

// disabledFor returns overrides that turn the builder off for the tenants.
func disabledFor(tenants ...string) testOverrides {
	return testOverrides{enabled: func(tenant string) bool {
		return !slices.Contains(tenants, tenant)
	}}
}

func TestProcessor_ExpiredEntries(t *testing.T) {
	newProc := func(logger log.Logger) (*processor, *MultiObjectBuilder) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), 1<<20, newTestWatermarks(), testOverrides{retention: time.Hour})
		return newProcessor(m, nil, &mockFlushCommitter{}, testOverrides{}, time.Hour, 0, 0, logger, prometheus.NewRegistry()), m
	}
	expiredRecord := func(t *testing.T, tenant string) *kgo.Record {
		return newTestRecord(t, tenant, time.Now().Add(-time.Hour-expiredLineBuffer-time.Minute))
	}

	t.Run("counts the expired entries and marks the record processed", func(t *testing.T) {
		p, m := newProc(log.NewNopLogger())

		rec := expiredRecord(t, "tenant")
		require.NoError(t, p.processRecord(t.Context(), rec))

		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.expiredEntries))
		require.Equal(t, rec.Offset, p.lastOffset)
		require.True(t, m.IsEmpty())
	})

	t.Run("logs the expired entries of each tenant once at the next flush", func(t *testing.T) {
		var logs bytes.Buffer
		p, _ := newProc(log.NewLogfmtLogger(log.NewSyncWriter(&logs)))
		p.startFlushLoop(t.Context())
		for _, tenant := range []string{"a", "a", "b"} {
			require.NoError(t, p.processRecord(t.Context(), expiredRecord(t, tenant)))
		}

		require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))
		require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))
		require.NoError(t, p.stopFlushLoop())

		require.Equal(t, 1, strings.Count(logs.String(), `msg="dropped log entries past the retention period of the tenant" tenant=a entries=2`))
		require.Equal(t, 1, strings.Count(logs.String(), `msg="dropped log entries past the retention period of the tenant" tenant=b entries=1`))
	})
}

func TestProcessor_DisabledTenant(t *testing.T) {
	now := testWindow1.Add(time.Hour)
	failingToCBucket := failingBucket{Bucket: objstore.NewInMemBucket(), err: errors.New("ToC read")}
	undecodableValue := []byte("not a stream")
	newProc := func(m multiBuilder, overrides testOverrides, logger log.Logger) *processor {
		return newProcessor(m, nil, &mockFlushCommitter{}, overrides, time.Hour, 0, 0, logger, prometheus.NewRegistry())
	}

	const maxAge = time.Hour
	newCommitProc := func(fc flushCommitter) *processor {
		return newProcessor(newTestMultiBuilder(), nil, fc, disabledFor("off"), 5*time.Minute, maxAge, testDroppedRecordsCommitInterval, log.NewNopLogger(), prometheus.NewRegistry())
	}
	feed := func(t *testing.T, p *processor, tenant string, offset int64) {
		t.Helper()
		rec := newTestRecord(t, tenant, testWindow1.Add(time.Minute))
		rec.Offset = offset
		require.NoError(t, p.processRecord(t.Context(), rec))
	}

	t.Run("drops the record as processed without decode, ToC read or builder", func(t *testing.T) {
		factory := newTestBuilderFactory()
		m := NewMultiObjectBuilder(factory, 1<<20, newBucketWatermarks(failingToCBucket), testOverrides{})
		p := newProc(m, disabledFor("off"), log.NewNopLogger())

		rec := &kgo.Record{Key: []byte("off"), Value: undecodableValue, Offset: 7, Timestamp: now}
		require.NoError(t, p.processRecord(t.Context(), rec))

		require.Equal(t, int64(7), p.lastOffset)
		require.False(t, p.firstRecordProcessedAt.IsZero())
		require.False(t, p.lastRecordProcessedAt.IsZero())
		require.Zero(t, factory.created)
		require.Empty(t, m.getBuilders())
		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.disabledTenantRecords))
		require.Zero(t, testutil.ToFloat64(p.metrics.recordFailures))
		require.Zero(t, testutil.ToFloat64(p.metrics.droppedRecords))
	})

	t.Run("counts a dropped record as received", func(t *testing.T) {
		p := newProc(newTestMultiBuilder(), disabledFor("off"), log.NewNopLogger())

		rec := newTestRecord(t, "off", now)
		require.NoError(t, p.processRecord(t.Context(), rec))

		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.records))
		require.Equal(t, float64(len(rec.Value)), testutil.ToFloat64(p.metrics.receivedBytes))
		require.Zero(t, testutil.ToFloat64(p.metrics.discardedBytes))
	})

	t.Run("builds only the records of the enabled tenants in a mixed batch", func(t *testing.T) {
		m := newTestMultiBuilder()
		p := newProc(m, disabledFor("off"), log.NewNopLogger())

		var last *kgo.Record
		for _, tenant := range []string{"on", "off", "on", "off", "off"} {
			last = newTestRecord(t, tenant, now)
			require.NoError(t, p.processRecord(t.Context(), last))
		}

		builders := m.getBuilders()
		require.Len(t, builders, 1)
		require.Equal(t, "on", builders[0].toc.tenant)
		require.Equal(t, last.Offset, p.lastOffset)
		require.Equal(t, 3.0, testutil.ToFloat64(p.metrics.disabledTenantRecords))
	})

	t.Run("drops only the records that arrive while the limit is off", func(t *testing.T) {
		disabled := false
		m := newTestMultiBuilder()
		p := newProc(m, testOverrides{enabled: func(string) bool { return !disabled }}, log.NewNopLogger())

		require.NoError(t, p.processRecord(t.Context(), newTestRecord(t, "tenant", now)))
		sizeAfterFirst := m.GetEstimatedSize()
		require.Positive(t, sizeAfterFirst)

		disabled = true
		require.NoError(t, p.processRecord(t.Context(), newTestRecord(t, "tenant", now)))
		require.Equal(t, sizeAfterFirst, m.GetEstimatedSize())

		disabled = false
		require.NoError(t, p.processRecord(t.Context(), newTestRecord(t, "tenant", now)))
		require.Greater(t, m.GetEstimatedSize(), sizeAfterFirst)
		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.disabledTenantRecords))
	})

	t.Run("flushes the buffered records of a tenant that is disabled later, and commits the dropped offsets", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			disabled := false
			fc := &mockFlushCommitter{}
			m := newTestMultiBuilder()
			p := newProcessor(m, nil, fc, testOverrides{enabled: func(string) bool { return !disabled }}, time.Hour, 0, 0, log.NewNopLogger(), prometheus.NewRegistry())
			startTestFlushLoop(t.Context(), t, p)

			require.NoError(t, p.processRecord(t.Context(), newTestRecord(t, "tenant", now)))
			disabled = true
			var last *kgo.Record
			for range 3 {
				last = newTestRecord(t, "tenant", now)
				require.NoError(t, p.processRecord(t.Context(), last))
			}
			require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))
			synctest.Wait()

			require.Equal(t, 1, fc.flushes)
			require.Equal(t, 1, fc.lastBuilderCount)
			require.Equal(t, last.Offset, fc.lastOffset)
		})
	})

	t.Run("drops a record with an empty key when the empty tenant is disabled", func(t *testing.T) {
		p := newProc(newTestMultiBuilder(), disabledFor(""), log.NewNopLogger())

		require.NoError(t, p.processRecord(t.Context(), &kgo.Record{Value: undecodableValue, Offset: 3}))

		require.Equal(t, int64(3), p.lastOffset)
		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.disabledTenantRecords))
	})

	t.Run("commits the last dropped offset once the interval passes when every record is dropped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p := newCommitProc(fc)
			startTestFlushLoop(t.Context(), t, p)

			feed(t, p, "off", 0)
			time.Sleep(testDroppedRecordsCommitInterval + time.Second)
			feed(t, p, "off", 1)
			synctest.Wait()

			require.Equal(t, 1, fc.flushes)
			require.Zero(t, fc.lastBuilderCount)
			require.Equal(t, int64(0), fc.lastOffset)
			require.Equal(t, flushReasonDroppedRecords, fc.lastReason)
		})
	})

	t.Run("does not commit the dropped offset while a record of an enabled tenant is buffered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p := newCommitProc(fc)
			startTestFlushLoop(t.Context(), t, p)

			feed(t, p, "on", 0)
			for offset := int64(1); offset <= 5; offset++ {
				time.Sleep(testDroppedRecordsCommitInterval)
				feed(t, p, "off", offset)
			}
			synctest.Wait()

			require.Zero(t, fc.flushes)
		})
	})

	t.Run("flushes at the max age when only disabled records arrive after an enabled record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fc := &mockFlushCommitter{}
			p := newCommitProc(fc)
			startTestFlushLoop(t.Context(), t, p)

			feed(t, p, "on", 0)
			feed(t, p, "off", 1)
			time.Sleep(maxAge + time.Second)
			feed(t, p, "off", 2)
			synctest.Wait()

			require.Equal(t, 1, fc.flushes)
			require.Equal(t, 1, fc.lastBuilderCount)
			require.Equal(t, int64(1), fc.lastOffset)
			require.Equal(t, flushReasonMaxAge, fc.lastReason)
		})
	})
}

func TestProcessor_BackfillEnd(t *testing.T) {
	const endOffset = 10
	newProc := func(records chan *kgo.Record) (*processor, *mockFlushCommitter) {
		fc := &mockFlushCommitter{}
		p := newProcessor(newTestMultiBuilder(), records, fc, testOverrides{}, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.stopAfterOffset(endOffset)
		return p, fc
	}
	record := func(t *testing.T, offset int64) *kgo.Record {
		t.Helper()
		rec := newTestRecord(t, "tenant", testWindow1.Add(time.Minute))
		rec.Offset = offset
		return rec
	}

	t.Run("processes the records up to the end offset without a flush", func(t *testing.T) {
		p, fc := newProc(nil)
		stop := startTestFlushLoop(t.Context(), t, p)

		for _, offset := range []int64{8, 9, endOffset} {
			require.NoError(t, p.processRecord(t.Context(), record(t, offset)))
		}
		require.NoError(t, stop())

		require.Zero(t, fc.flushes)
		require.Equal(t, int64(endOffset), p.lastOffset)
		require.False(t, p.rangeFinished)
	})

	t.Run("flushes up to the end offset and stops at the first record above it", func(t *testing.T) {
		p, fc := newProc(nil)
		stop := startTestFlushLoop(t.Context(), t, p)
		for _, offset := range []int64{8, 9, endOffset} {
			require.NoError(t, p.processRecord(t.Context(), record(t, offset)))
		}

		err := p.processRecord(t.Context(), record(t, endOffset+1))
		require.ErrorIs(t, err, errBackfillFinished)
		require.NoError(t, stop())

		require.Equal(t, 1, fc.flushes)
		require.Equal(t, int64(endOffset), fc.lastOffset)
		require.Equal(t, flushReasonBackfillEnd, fc.lastReason)
		require.Equal(t, 1, fc.lastBuilderCount)
		require.True(t, p.rangeFinished)
		require.Equal(t, 3.0, testutil.ToFloat64(p.metrics.records), "the record above the end offset is not counted")
	})

	t.Run("flushes nothing when no record was processed before the first record above the end offset", func(t *testing.T) {
		p, fc := newProc(nil)
		stop := startTestFlushLoop(t.Context(), t, p)

		err := p.processRecord(t.Context(), record(t, endOffset+1))
		require.ErrorIs(t, err, errBackfillFinished)
		require.NoError(t, stop())

		require.Zero(t, fc.flushes)
	})

	t.Run("flushes nothing when an earlier flush already covered every processed record", func(t *testing.T) {
		p, fc := newProc(nil)
		stop := startTestFlushLoop(t.Context(), t, p)
		require.NoError(t, p.processRecord(t.Context(), record(t, 9)))
		require.True(t, p.enqueueFlush(t.Context(), flushReasonIdle))

		err := p.processRecord(t.Context(), record(t, endOffset+1))
		require.ErrorIs(t, err, errBackfillFinished)
		require.NoError(t, stop())

		require.Equal(t, 1, fc.flushes)
		require.Equal(t, flushReasonIdle, fc.lastReason)
	})

	t.Run("commits the offset of the skipped records when the range holds no other record", func(t *testing.T) {
		fc := &mockFlushCommitter{}
		overrides := newBackfillOverrides(testOverrides{}, []string{"flood"})
		p := newProcessor(newTestMultiBuilder(), nil, fc, overrides, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.stopAfterOffset(endOffset)
		stop := startTestFlushLoop(t.Context(), t, p)
		for _, offset := range []int64{8, 9} {
			rec := newTestRecord(t, "flood", testWindow1.Add(time.Minute))
			rec.Offset = offset
			require.NoError(t, p.processRecord(t.Context(), rec))
		}

		err := p.processRecord(t.Context(), record(t, endOffset+1))
		require.ErrorIs(t, err, errBackfillFinished)
		require.NoError(t, stop())

		require.Equal(t, 1, fc.flushes)
		require.Equal(t, 0, fc.lastBuilderCount)
		require.Equal(t, int64(9), fc.lastOffset)
	})

	t.Run("builds the records of the tenants that the run does not skip", func(t *testing.T) {
		fc := &mockFlushCommitter{}
		overrides := newBackfillOverrides(testOverrides{}, []string{"flood"})
		p := newProcessor(newTestMultiBuilder(), nil, fc, overrides, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.stopAfterOffset(endOffset)
		stop := startTestFlushLoop(t.Context(), t, p)
		flood := newTestRecord(t, "flood", testWindow1.Add(time.Minute))
		flood.Offset = 8
		require.NoError(t, p.processRecord(t.Context(), flood))
		require.NoError(t, p.processRecord(t.Context(), record(t, 9)))

		require.ErrorIs(t, p.processRecord(t.Context(), record(t, endOffset+1)), errBackfillFinished)
		require.NoError(t, stop())

		require.Equal(t, 1, fc.flushes)
		require.Equal(t, 1, fc.lastBuilderCount)
		require.Equal(t, int64(9), fc.lastOffset)
	})

	t.Run("returns from Run without an error and reports the backfill as finished after the last flush", func(t *testing.T) {
		records := make(chan *kgo.Record, 4)
		p, fc := newProc(records)
		for _, offset := range []int64{9, endOffset, endOffset + 1, endOffset + 2} {
			records <- record(t, offset)
		}

		require.NoError(t, p.Run(t.Context()))

		require.Equal(t, 1, fc.flushes)
		require.Equal(t, int64(endOffset), fc.lastOffset)
		require.Equal(t, 1.0, testutil.ToFloat64(p.metrics.backfillFinished))
		require.Len(t, records, 1, "Run leaves the records after the first one above the end offset")
	})

	t.Run("returns the error of the last flush from Run and does not report the backfill as finished", func(t *testing.T) {
		records := make(chan *kgo.Record, 3)
		fc := newGatedFlushCommitter()
		p := newProcessor(newTestMultiBuilder(), records, fc, testOverrides{}, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.stopAfterOffset(endOffset)
		for _, offset := range []int64{9, endOffset, endOffset + 1} {
			records <- record(t, offset)
		}
		errRun := make(chan error, 1)
		go func() { errRun <- p.Run(t.Context()) }()

		fc.results <- errors.New("upload failed")

		require.ErrorContains(t, <-errRun, "upload failed")
		require.Zero(t, testutil.ToFloat64(p.metrics.backfillFinished))
	})

	t.Run("does not report the backfill as finished when a shutdown cancels the last flush", func(t *testing.T) {
		records := make(chan *kgo.Record, 3)
		fc := newGatedFlushCommitter()
		p := newProcessor(newTestMultiBuilder(), records, fc, testOverrides{}, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		p.stopAfterOffset(endOffset)
		for _, offset := range []int64{9, endOffset, endOffset + 1} {
			records <- record(t, offset)
		}
		ctx, cancel := context.WithCancel(t.Context())
		errRun := make(chan error, 1)
		go func() { errRun <- p.Run(ctx) }()
		require.Eventually(t, func() bool { return len(fc.startedOffsets()) == 1 }, 10*time.Second, time.Millisecond)

		cancel()

		require.NoError(t, <-errRun)
		require.Zero(t, testutil.ToFloat64(p.metrics.backfillFinished))
	})

	t.Run("never stops a normal builder", func(t *testing.T) {
		fc := &mockFlushCommitter{}
		p := newProcessor(newTestMultiBuilder(), nil, fc, testOverrides{}, 5*time.Minute, time.Hour, 0, log.NewNopLogger(), prometheus.NewRegistry())
		startTestFlushLoop(t.Context(), t, p)

		require.NoError(t, p.processRecord(t.Context(), record(t, math.MaxInt64)))

		require.False(t, p.rangeFinished)
		require.Zero(t, testutil.ToFloat64(p.metrics.backfillFinished))
	})
}
