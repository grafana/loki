package ingester

import (
	"context"
	"errors"
	"math"
	"runtime/pprof"
	"sync"
	"testing"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

func shadowHistogram(t *testing.T, observer prometheus.Observer) *dto.Histogram {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, observer.(prometheus.Metric).Write(&metric))
	return metric.GetHistogram()
}

func TestShadowV5PairedMetricsRetry(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	store.onPut = func(w shadowUnitWrite) error {
		if w.tenant == shadowV5Tenant {
			require.Equal(t, float64(1), testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
			require.Equal(t, float64(len(w.encoded)), testutil.ToFloat64(i.metrics.shadowV5EncodedInFlight.WithLabelValues("v5")))
			require.Equal(t, float64(len(store.writes[0].encoded)), testutil.ToFloat64(i.metrics.shadowV5EncodedInFlight.WithLabelValues("v4")))
			return errors.New("retry this shadow")
		}
		return nil
	}
	require.Error(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	for _, format := range []string{"v4", "v5"} {
		require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PairedBytes.WithLabelValues("snappy", format, "all", "all")))
		require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5EncodedInFlight.WithLabelValues(format)))
	}
	require.Zero(t, shadowHistogram(t, i.metrics.shadowV5SizeRatio.WithLabelValues("snappy", "all", "all")).GetSampleCount())
	require.Equal(t, float64(1), testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5Waiting))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5InFlight))
	require.Equal(t, uint64(1), shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues("store", "error")).GetSampleCount())
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	require.Len(t, store.writes, 3, "retry skips the successful primary Put")
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	v4Bytes, v5Bytes := float64(len(store.writes[0].encoded)), float64(len(store.writes[2].encoded))
	for _, group := range []shadowV5Group{{"all", "all"}, {"source_size", "lt_4k"}, {"avg_line_size", "lt_128"}, {"metadata_share", "10_50pct"}, {"timestamps", "regular"}} {
		require.Equal(t, v4Bytes, testutil.ToFloat64(i.metrics.shadowV5PairedBytes.WithLabelValues("snappy", "v4", group.dimension, group.bucket)))
		require.Equal(t, v5Bytes, testutil.ToFloat64(i.metrics.shadowV5PairedBytes.WithLabelValues("snappy", "v5", group.dimension, group.bucket)))
		h := shadowHistogram(t, i.metrics.shadowV5SizeRatio.WithLabelValues("snappy", group.dimension, group.bucket))
		require.Equal(t, uint64(1), h.GetSampleCount())
		require.Equal(t, v5Bytes/v4Bytes, h.GetSampleSum())
	}
	for _, pair := range []struct {
		format string
		index  int
	}{{"v4", 0}, {"v5", 2}} {
		logical := float64(store.writes[pair.index].chunk.Data.UncompressedSize())
		require.Equal(t, logical, testutil.ToFloat64(i.metrics.shadowV5PairedUncompressed.WithLabelValues("snappy", pair.format)))
		require.Equal(t, math.Round(logical/1024)*1024, testutil.ToFloat64(i.metrics.shadowV5PairedIndexed.WithLabelValues("snappy", pair.format)))
	}
	for _, phase := range []string{"wait", "decode", "convert", "encode"} {
		require.Equal(t, uint64(2), shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues(phase, "success")).GetSampleCount())
	}
	require.Equal(t, uint64(1), shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues("store", "success")).GetSampleCount())
}

type shadowProfileStore struct {
	Store
	t *testing.T
}

func (s shadowProfileStore) Put(ctx context.Context, _ []chunk.Chunk) error {
	label, ok := pprof.Label(ctx, "loki_operation")
	require.True(s.t, ok)
	require.Equal(s.t, "v5_shadow_flush", label)
	return nil
}

func TestShadowV5ProfileAttribution(t *testing.T) {
	i, _, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	from, through := desc.chunk.Bounds()
	c := chunk.NewChunk(shadowV5SourceTenant, fp, lbs, chunkenc.NewFacade(desc.chunk, i.cfg.BlockSize, i.cfg.TargetChunkSize), model.TimeFromUnixNano(from.UnixNano()), model.TimeFromUnixNano(through.UnixNano()), 0)
	require.NoError(t, c.Encode())
	i.store = shadowProfileStore{t: t}
	require.NoError(t, i.flushShadowV5(user.InjectOrgID(context.Background(), shadowV5SourceTenant), &c))
}

func TestShadowV5GroupBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int
		stats chunkenc.V4ToV5Stats
		want  [4]string
	}{
		{"small", 4095, chunkenc.V4ToV5Stats{Entries: 2, LineBytes: 254}, [4]string{"lt_4k", "lt_128", "none", "insufficient"}},
		{"boundaries", 4096, chunkenc.V4ToV5Stats{Entries: 1, LineBytes: 900, MetadataBytes: 100, TimestampPairs: 1}, [4]string{"4k_64k", "128_1024", "10_50pct", "regular"}},
		{"metadata-half", 64 << 10, chunkenc.V4ToV5Stats{Entries: 1, LineBytes: 1024, MetadataBytes: 1024, TimestampPairs: 2, DifferentTimestampDeltas: true}, [4]string{"64k_256k", "ge_1024", "ge_50pct", "irregular"}},
		{"ties", 256 << 10, chunkenc.V4ToV5Stats{Entries: 1, LineBytes: 128, MetadataBytes: 1, TimestampPairs: 2, TimestampTies: 1, DifferentTimestampDeltas: true}, [4]string{"256k_1m", "128_1024", "lt_10pct", "ties"}},
		{"large", 1 << 20, chunkenc.V4ToV5Stats{Entries: 1, MetadataBytes: 1}, [4]string{"ge_1m", "lt_128", "ge_50pct", "insufficient"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := shadowV5Groups(tc.size, tc.stats)
			require.Equal(t, shadowV5Group{"all", "all"}, groups[0])
			for j, want := range tc.want {
				require.Equal(t, want, groups[j+1].bucket)
			}
		})
	}
}

func TestShadowV5IndexedMetricsRoundEachChunk(t *testing.T) {
	i, _, _, _, _ := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	for n := 0; n < 2; n++ {
		i.observeShadowV5Pair(100, 200, 511, 512, "snappy", chunkenc.V4ToV5Stats{Entries: 1})
	}
	require.Equal(t, float64(1022), testutil.ToFloat64(i.metrics.shadowV5PairedUncompressed.WithLabelValues("snappy", "v4")))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PairedIndexed.WithLabelValues("snappy", "v4")), "round per chunk, not after summation")
	require.Equal(t, float64(2048), testutil.ToFloat64(i.metrics.shadowV5PairedIndexed.WithLabelValues("snappy", "v5")))
}

func TestShadowV5MetricsPrimaryFailure(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	store.onPut = func(shadowUnitWrite) error { return errors.New("primary failure") }
	require.Error(t, i.flushChunks(user.InjectOrgID(context.Background(), shadowV5SourceTenant), fp, lbs, []*chunkDesc{desc}, &sync.Mutex{}))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PendingChunks))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PairedBytes.WithLabelValues("snappy", "v4", "all", "all")))
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5PairedBytes.WithLabelValues("snappy", "v5", "all", "all")))
	require.Zero(t, shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues("wait", "success")).GetSampleCount())
}

func TestShadowV5MetricsWaitingCancellation(t *testing.T) {
	i, _, _, _, _ := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	require.Empty(t, shadowV5FlushSlots)
	for n := 0; n < cap(shadowV5FlushSlots); n++ {
		shadowV5FlushSlots <- struct{}{}
	}
	t.Cleanup(func() {
		for n := 0; n < cap(shadowV5FlushSlots); n++ {
			<-shadowV5FlushSlots
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, i.acquireShadowV5Slot(ctx), context.Canceled)
	require.Zero(t, testutil.ToFloat64(i.metrics.shadowV5Waiting))
	require.Equal(t, uint64(1), shadowHistogram(t, i.metrics.shadowV5PhaseDuration.WithLabelValues("wait", "error")).GetSampleCount())
	require.Len(t, shadowV5FlushSlots, cap(shadowV5FlushSlots), "cancellation must not release another attempt's slot")
}
