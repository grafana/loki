package ingester

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func shadowBatchFixture(t *testing.T, n int) (*Ingester, *shadowUnitStore, []*chunkDesc, labels.Labels, model.Fingerprint) {
	t.Helper()
	i, s, _, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	var cs []*chunkDesc
	for j := 0; j < n; j++ {
		c := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.Snappy, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, i.cfg.BlockSize, i.cfg.TargetChunkSize)
		ts := time.Unix(1700000000+int64(j)*60, 0)
		_, err := c.Append(&logproto.Entry{Timestamp: ts, Line: "primary must precede shadow", StructuredMetadata: []logproto.LabelAdapter{{Name: "status", Value: "ok"}}})
		require.NoError(t, err)
		require.NoError(t, c.Close())
		cs = append(cs, &chunkDesc{chunk: c, closed: true, reason: flushReasonForced, ingestedAt: ts.Add(time.Hour)})
	}
	return i, s, cs, lbs, fp
}

func TestShadowV5BatchPrimaryProgressAndFreshDeadline(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	i.cfg.FlushOpTimeout = 100 * time.Millisecond
	var primaryDeadline, shadowDeadline time.Time
	var primaryCtx context.Context
	primaryWrites := 0
	store.onPutContext = func(ctx context.Context, w shadowUnitWrite) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		if w.tenant == shadowV5SourceTenant {
			if primaryWrites == 0 {
				primaryDeadline = deadline
				primaryCtx = ctx
			} else {
				require.Equal(t, primaryDeadline, deadline)
			}
			primaryWrites++
		} else {
			require.Equal(t, len(cs), primaryWrites, "every primary must complete before any shadow Put")
			require.ErrorIs(t, primaryCtx.Err(), context.Canceled, "primary budget is released before shadow work")
			if shadowDeadline.IsZero() {
				shadowDeadline = deadline
				require.True(t, deadline.After(primaryDeadline), "shadow pass must have a fresh timeout")
				// Shadow storage consumes its whole budget. The pending primary writes
				// must already be durable even though the batch returns an error.
				<-ctx.Done()
				return ctx.Err()
			}
		}
		return nil
	}
	parent := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	require.ErrorIs(t, i.flushChunks(parent, fp, lbs, cs, lock), context.DeadlineExceeded)
	require.Len(t, store.writes, 4)
	for _, c := range cs {
		require.True(t, c.primaryFlushed)
		require.True(t, c.flushed.IsZero())
	}
	require.EqualValues(t, 3, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.Zero(t, testutil.ToFloat64(i.metrics.chunksFlushFailures))
	require.Empty(t, shadowV5FlushSlots)
	require.NoError(t, parent.Err())
	// Retry only shadows. Rebuilding the primary envelope must retain its exact
	// identity, timestamp and index size rather than changing the paired source.
	store.onPutContext = nil
	require.NoError(t, i.flushChunks(parent, fp, lbs, cs, lock))
	require.Len(t, store.writes, 7)
	for j, w := range store.writes[4:] {
		require.Equal(t, shadowV5Tenant, w.tenant)
		require.Equal(t, store.writes[j].chunk.From, w.chunk.From)
		require.Equal(t, store.writes[j].chunk.Through, w.chunk.Through)
		require.Equal(t, store.writes[j].chunk.IngestedAt, w.chunk.IngestedAt)
		require.Equal(t, store.writes[j].chunk.Data.UncompressedSize(), w.chunk.Data.UncompressedSize())
	}
	require.Equal(t, store.writes[3].encoded, store.writes[4].encoded)
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	for _, c := range cs {
		require.False(t, c.flushed.IsZero())
	}
}

func TestShadowV5BatchPartialShadowRetryAccounting(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	failed := errors.New("second shadow unavailable")
	shadowWrites := 0
	store.onPut = func(w shadowUnitWrite) error {
		if w.tenant == shadowV5Tenant {
			shadowWrites++
			if shadowWrites == 2 {
				return failed
			}
		}
		return nil
	}
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	require.ErrorIs(t, i.flushChunks(ctx, fp, lbs, cs, lock), failed)
	require.Len(t, store.writes, 5)
	require.False(t, cs[0].flushed.IsZero())
	require.True(t, cs[1].flushed.IsZero())
	require.True(t, cs[2].flushed.IsZero())
	require.EqualValues(t, 2, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.EqualValues(t, 1, shadowHistogram(t, i.metrics.shadowV5SizeRatio.WithLabelValues("snappy", "all", "all")).GetSampleCount())
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, cs, lock))
	require.Len(t, store.writes, 7, "retry must skip both completed pairs and primary writes")
	require.Equal(t, store.writes[4].encoded, store.writes[5].encoded)
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.EqualValues(t, 3, shadowHistogram(t, i.metrics.shadowV5SizeRatio.WithLabelValues("snappy", "all", "all")).GetSampleCount())
	require.NoError(t, i.flushChunks(ctx, fp, lbs, cs, lock))
	require.Len(t, store.writes, 7, "a completed batch must not re-count pairs or decrement pending twice")
}

func TestShadowV5BatchPrimaryFailureRetainsEarlierProgress(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	failure := errors.New("second primary failed")
	calls := 0
	store.onPut = func(w shadowUnitWrite) error {
		require.Equal(t, shadowV5SourceTenant, w.tenant)
		calls++
		if calls == 2 {
			return failure
		}
		return nil
	}
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	require.ErrorIs(t, i.flushChunks(ctx, fp, lbs, cs, lock), failure)
	require.True(t, cs[0].primaryFlushed)
	require.False(t, cs[1].primaryFlushed)
	require.False(t, cs[2].primaryFlushed)
	require.EqualValues(t, 1, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, cs, lock))
	require.Len(t, store.writes, 7)
	require.Equal(t, store.writes[1].encoded, store.writes[2].encoded, "retry failed primary with the same identity")
	for j, w := range store.writes {
		if j < 4 {
			require.Equal(t, shadowV5SourceTenant, w.tenant)
		} else {
			require.Equal(t, shadowV5Tenant, w.tenant)
		}
	}
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
}

func TestShadowV5BatchCallerCancellation(t *testing.T) {
	for _, phase := range []string{"primary", "shadow"} {
		t.Run(phase, func(t *testing.T) {
			i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
			ctx, cancel := context.WithCancel(user.InjectOrgID(context.Background(), shadowV5SourceTenant))
			defer cancel()
			store.onPutContext = func(putCtx context.Context, w shadowUnitWrite) error {
				if (phase == "primary" && w.tenant == shadowV5SourceTenant) || (phase == "shadow" && w.tenant == shadowV5Tenant) {
					cancel()
					<-putCtx.Done()
					return putCtx.Err()
				}
				return nil
			}
			require.ErrorIs(t, i.flushChunks(ctx, fp, lbs, cs, &sync.Mutex{}), context.Canceled)
			if phase == "primary" {
				require.Len(t, store.writes, 1)
				require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
			} else {
				require.Len(t, store.writes, 4)
				require.EqualValues(t, 3, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
			}
			require.Empty(t, shadowV5FlushSlots)
			require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5InFlight))
		})
	}
}

func TestShadowV5BatchUsesOneDeadlinePerPass(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	deadlines := map[string]time.Time{}
	store.onPutContext = func(ctx context.Context, w shadowUnitWrite) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		if previous, ok := deadlines[w.tenant]; ok {
			require.Equal(t, previous, deadline, "each chunk must share its pass deadline")
		} else {
			deadlines[w.tenant] = deadline
		}
		return nil
	}
	require.NoError(t, i.flushChunks(user.InjectOrgID(context.Background(), shadowV5SourceTenant), fp, lbs, cs, &sync.Mutex{}))
	require.True(t, deadlines[shadowV5Tenant].After(deadlines[shadowV5SourceTenant]))
	require.EqualValues(t, 3, shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues("prepare", "success")).GetSampleCount())
}

func TestShadowV5BatchHonorsParentDeadline(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	i.cfg.FlushOpTimeout = time.Second
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), shadowV5SourceTenant), 200*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	store.onPutContext = func(putCtx context.Context, w shadowUnitWrite) error {
		got, ok := putCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, deadline, got, "fresh budgets must not extend the caller's deadline")
		if w.tenant == shadowV5Tenant {
			<-putCtx.Done()
			return putCtx.Err()
		}
		return nil
	}
	require.ErrorIs(t, i.flushChunks(ctx, fp, lbs, cs, &sync.Mutex{}), context.DeadlineExceeded)
	require.Len(t, store.writes, 4)
	require.Empty(t, shadowV5FlushSlots)
}

func TestShadowV5BatchSlotWaitDoesNotBlockPrimaryWrites(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	i.cfg.FlushOpTimeout = 100 * time.Millisecond
	require.Empty(t, shadowV5FlushSlots)
	for j := 0; j < cap(shadowV5FlushSlots); j++ {
		shadowV5FlushSlots <- struct{}{}
	}
	defer func() {
		for j := 0; j < cap(shadowV5FlushSlots); j++ {
			<-shadowV5FlushSlots
		}
	}()
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	require.ErrorIs(t, i.flushChunks(ctx, fp, lbs, cs, &sync.Mutex{}), context.DeadlineExceeded)
	require.Len(t, store.writes, 3)
	for _, w := range store.writes {
		require.Equal(t, shadowV5SourceTenant, w.tenant)
	}
	for _, c := range cs {
		require.True(t, c.primaryFlushed)
		require.True(t, c.flushed.IsZero())
	}
	require.EqualValues(t, 3, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.Len(t, shadowV5FlushSlots, cap(shadowV5FlushSlots), "must not release another worker's permit")
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5Waiting))
}

func TestShadowV5BatchCheckpointPreservesUnfinishedPairs(t *testing.T) {
	i, store, cs, lbs, fp := shadowBatchFixture(t, 3)
	count := 0
	store.onPut = func(w shadowUnitWrite) error {
		if w.tenant == shadowV5Tenant {
			count++
			if count == 2 {
				return errors.New("checkpoint while shadow pending")
			}
		}
		return nil
	}
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	require.Error(t, i.flushChunks(ctx, fp, lbs, cs, &sync.Mutex{}))
	wire, err := toWireChunks(cs, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = toWireChunks(nil, wire) })
	persisted := make([]Chunk, len(wire))
	for j := range wire {
		persisted[j] = wire[j].Chunk
	}
	recovered, err := fromWireChunks(&i.cfg, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, persisted)
	require.NoError(t, err)
	require.False(t, recovered[0].flushed.IsZero())
	for _, c := range recovered[1:] {
		require.False(t, c.primaryFlushed)
		require.True(t, c.flushed.IsZero())
		c.reason = flushReasonForced
	}
	// Recovery has a fresh metrics registry and must replay both sides of every
	// unfinished pair. An already-complete pair remains complete.
	next, nextStore, _, _, _ := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	require.NoError(t, next.flushChunks(ctx, fp, lbs, recovered, &sync.Mutex{}))
	require.Len(t, nextStore.writes, 4)
	require.Equal(t, store.writes[1].encoded, nextStore.writes[0].encoded)
	require.Equal(t, store.writes[2].encoded, nextStore.writes[1].encoded)
	require.Equal(t, store.writes[4].encoded, nextStore.writes[2].encoded)
	require.Zero(t, testutil.ToFloat64(next.metrics.shadowV5PendingChunks))
	require.EqualValues(t, 2, shadowHistogram(t, next.metrics.shadowV5SizeRatio.WithLabelValues("snappy", "all", "all")).GetSampleCount())
	for _, c := range recovered {
		require.False(t, c.flushed.IsZero())
	}
}
