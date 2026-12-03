package builder

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/scratch"
)

// newTestMockBuilder returns a mockBuilder wrapping a real builder that already
// holds a log line, so it can be flushed.
func newTestMockBuilder(t *testing.T) *mockBuilder {
	t.Helper()
	realBuilder, err := logsobj.NewBuilder("test", testBuilderCfg, scratch.NewMemory(), logsobj.NewBuilderMetrics(), log.NewNopLogger(), logsobj.NoTenantOverrides{})
	require.NoError(t, err)
	b := &mockBuilder{builder: realBuilder}
	now := time.Now()
	require.NoError(t, b.Append(logproto.Stream{
		Labels:  `{foo="bar"}`,
		Entries: []logproto.Entry{{Timestamp: now, Line: "baz"}},
	}, now))
	return b
}

func TestFlusher_Flush(t *testing.T) {
	const (
		expectSuccessMetrics = `
		# HELP loki_dataobj_builder_flushes_total Total number of flushes.
		# TYPE loki_dataobj_builder_flushes_total counter
		loki_dataobj_builder_flushes_total{reason="builder_full"} 1
		loki_dataobj_builder_flushes_total{reason="idle"} 0
		loki_dataobj_builder_flushes_total{reason="max_age"} 0
		# HELP loki_dataobj_builder_flush_failures_total Total number of failed flushes.
		# TYPE loki_dataobj_builder_flush_failures_total counter
		loki_dataobj_builder_flush_failures_total 0
		`
		expectFailureMetrics = `
		# HELP loki_dataobj_builder_flushes_total Total number of flushes.
		# TYPE loki_dataobj_builder_flushes_total counter
		loki_dataobj_builder_flushes_total{reason="builder_full"} 1
		loki_dataobj_builder_flushes_total{reason="idle"} 0
		loki_dataobj_builder_flushes_total{reason="max_age"} 0
		# HELP loki_dataobj_builder_flush_failures_total Total number of failed flushes.
		# TYPE loki_dataobj_builder_flush_failures_total counter
		loki_dataobj_builder_flush_failures_total 1
		`
	)
	flushMetricNames := []string{
		"loki_dataobj_builder_flushes_total",
		"loki_dataobj_builder_flush_failures_total",
	}

	t.Run("should succeed and transfer ownership of the object to the caller", func(t *testing.T) {
		var (
			reg          = prometheus.NewRegistry()
			testCtx      = t.Context()
			testBuilder  = newTestMockBuilder(t)
			testUploader = &mockUploader{}
		)
		testBuilder.flushCloser = &countingCloser{}
		f := newFlusher(testUploader, log.NewNopLogger(), reg)
		obj, objCloser, objPath, err := f.Flush(testCtx, testBuilder, classInTime, flushReasonBuilderFull)
		require.NoError(t, err)
		require.NotNil(t, obj)
		require.NotNil(t, objCloser)
		require.Equal(t, "object_001", objPath)
		require.Len(t, testUploader.uploaded, 1)
		require.Equal(t, 0, testBuilder.flushCloser.closed)
		require.NoError(t, objCloser.Close())
		require.Equal(t, 1, testBuilder.flushCloser.closed)
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(expectSuccessMetrics), flushMetricNames...))
	})

	t.Run("should fail when the builder fails", func(t *testing.T) {
		var (
			reg         = prometheus.NewRegistry()
			testCtx     = t.Context()
			testBuilder = newTestMockBuilder(t)
		)
		testBuilder.nextErr = errors.New("mock error")
		f := newFlusher(&mockUploader{}, log.NewNopLogger(), reg)
		obj, objCloser, objPath, err := f.Flush(testCtx, testBuilder, classInTime, flushReasonBuilderFull)
		require.EqualError(t, err, "failed to flush data object builder: mock error")
		require.Nil(t, obj)
		require.Nil(t, objCloser)
		require.Empty(t, objPath)
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(expectFailureMetrics), flushMetricNames...))
	})

	t.Run("should release the object when the upload fails", func(t *testing.T) {
		var (
			reg         = prometheus.NewRegistry()
			testCtx     = t.Context()
			testBuilder = newTestMockBuilder(t)
		)
		testBuilder.flushCloser = &countingCloser{}
		f := newFlusher(&failureUploader{}, log.NewNopLogger(), reg)
		obj, objCloser, objPath, err := f.Flush(testCtx, testBuilder, classInTime, flushReasonBuilderFull)
		require.EqualError(t, err, "failed to upload object: mock error")
		require.Nil(t, obj)
		require.Nil(t, objCloser)
		require.Empty(t, objPath)
		require.Equal(t, 1, testBuilder.flushCloser.closed)
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(expectFailureMetrics), flushMetricNames...))
	})

	t.Run("should count a failure to release the uploaded object without failing the flush", func(t *testing.T) {
		var (
			reg         = prometheus.NewRegistry()
			testCtx     = t.Context()
			testBuilder = newTestMockBuilder(t)
		)
		testBuilder.flushCloser = &countingCloser{err: errors.New("close error")}
		f := newFlusher(&mockUploader{}, log.NewNopLogger(), reg)
		obj, objCloser, objPath, err := f.Flush(testCtx, testBuilder, classInTime, flushReasonBuilderFull)
		require.NoError(t, err)
		require.NotNil(t, obj)
		require.Equal(t, "object_001", objPath)
		require.NoError(t, objCloser.Close())
		require.Equal(t, 1, testBuilder.flushCloser.closed)
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(expectSuccessMetrics), flushMetricNames...))
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
		# HELP loki_dataobj_builder_release_failures_total Total number of failures to release a flushed data object's scratch storage. These do not fail the flush.
		# TYPE loki_dataobj_builder_release_failures_total counter
		loki_dataobj_builder_release_failures_total 1
		`), "loki_dataobj_builder_release_failures_total"))
	})

	t.Run("should return the upload error when releasing the object also fails", func(t *testing.T) {
		var (
			testCtx     = t.Context()
			testBuilder = newTestMockBuilder(t)
		)
		testBuilder.flushCloser = &countingCloser{err: errors.New("close error")}
		f := newFlusher(&failureUploader{}, log.NewNopLogger(), prometheus.NewRegistry())
		_, _, _, err := f.Flush(testCtx, testBuilder, classInTime, flushReasonBuilderFull)
		require.EqualError(t, err, "failed to upload object: mock error")
		require.Equal(t, 1, testBuilder.flushCloser.closed)
	})
}

// failFirstUploader fails its first Upload call. The other calls go to the
// embedded [mockUploader].
type failFirstUploader struct {
	mockUploader
	calls int
}

func (u *failFirstUploader) Upload(ctx context.Context, obj *dataobj.Object) (string, error) {
	u.calls++
	if u.calls == 1 {
		return "", errors.New("mock error")
	}
	return u.mockUploader.Upload(ctx, obj)
}

func TestFlusher_ObjectMetrics(t *testing.T) {
	rec := testWindow1.Add(6 * time.Hour)
	// objectCounts returns the number of uploaded objects of the in-time and
	// the late class: the sample counts of their size histograms.
	objectCounts := func(t *testing.T, f *flusherImpl) [numClasses]uint64 {
		t.Helper()
		var counts [numClasses]uint64
		for cls := range numClasses {
			var m dto.Metric
			require.NoError(t, f.objectSize[cls].Write(&m))
			counts[cls] = m.GetHistogram().GetSampleCount()
		}
		return counts
	}

	t.Run("counts one object of each class", func(t *testing.T) {
		f := newFlusher(&mockUploader{}, log.NewNopLogger(), prometheus.NewRegistry())

		_, _, _, err := f.Flush(t.Context(), newTestMockBuilder(t), classInTime, flushReasonIdle)
		require.NoError(t, err)
		_, _, _, err = f.Flush(t.Context(), newTestMockBuilder(t), classLate, flushReasonIdle)
		require.NoError(t, err)

		require.Equal(t, [numClasses]uint64{1, 1}, objectCounts(t, f))
	})

	t.Run("records the size of each uploaded object in the histogram of its class", func(t *testing.T) {
		uploader := &mockUploader{}
		f := newFlusher(uploader, log.NewNopLogger(), prometheus.NewRegistry())

		_, _, _, err := f.Flush(t.Context(), newTestMockBuilder(t), classInTime, flushReasonIdle)
		require.NoError(t, err)
		_, _, _, err = f.Flush(t.Context(), newTestMockBuilder(t), classLate, flushReasonIdle)
		require.NoError(t, err)

		for cls, want := range map[class]*dataobj.Object{classInTime: uploader.uploaded[0], classLate: uploader.uploaded[1]} {
			var m dto.Metric
			require.NoError(t, f.objectSize[cls].Write(&m))
			require.Equal(t, uint64(1), m.GetHistogram().GetSampleCount(), cls.String())
			require.Equal(t, float64(want.Size()), m.GetHistogram().GetSampleSum(), cls.String())
		}
	})

	t.Run("labels the classes in_time and late", func(t *testing.T) {
		require.Equal(t, "in_time", classInTime.String())
		require.Equal(t, "late", classLate.String())
	})

	t.Run("exports the series of both classes before the first flush", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		newFlusher(&mockUploader{}, log.NewNopLogger(), reg)

		require.Equal(t, 2, testutil.CollectAndCount(reg, "loki_dataobj_builder_object_size_bytes"))
	})

	t.Run("counts the object of the retry once after a failed upload", func(t *testing.T) {
		f := newFlusher(&failFirstUploader{}, log.NewNopLogger(), prometheus.NewRegistry())

		_, _, _, err := f.Flush(t.Context(), newTestMockBuilder(t), classLate, flushReasonIdle)
		require.Error(t, err)
		_, _, _, err = f.Flush(t.Context(), newTestMockBuilder(t), classLate, flushReasonIdle)
		require.NoError(t, err)

		require.Equal(t, [numClasses]uint64{0, 1}, objectCounts(t, f))
	})

	t.Run("counts an uploaded object whose flush fails later, and counts the objects again after the restart", func(t *testing.T) {
		flusher := newFlusher(&mockUploader{}, log.NewNopLogger(), prometheus.NewRegistry())
		tocWriter := &mockTOCWriter{err: context.DeadlineExceeded}
		fc := newFlushCommitter(flusher, &mockCommitter{}, &mockIndexer{}, tocWriter, "test-topic", 0, 1, log.NewNopLogger(), prometheus.NewRegistry())
		newBuilders := func() []*tocScopedBuilders {
			m := NewMultiObjectBuilder(newTestBuilderFactory(), math.MaxInt, newTestWatermarks(), constThreshold(testLateThreshold))
			_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 1)
			require.NoError(t, err)
			return m.getBuilders()
		}

		require.Error(t, fc.Flush(t.Context(), newBuilders(), "test", 1))
		require.Equal(t, [numClasses]uint64{1, 1}, objectCounts(t, flusher))

		tocWriter.err = nil
		require.NoError(t, fc.Flush(t.Context(), newBuilders(), "test", 1))
		require.Equal(t, [numClasses]uint64{2, 2}, objectCounts(t, flusher))
	})

	t.Run("counts an object of each class when late and in-time lines flush", func(t *testing.T) {
		bf := newBenchFlush(t, benchBucketLatency{}, 1)
		m := NewMultiObjectBuilder(bf.factory, math.MaxInt, newTestWatermarks(), constThreshold(testLateThreshold))
		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 1)
		require.NoError(t, err)

		require.NoError(t, bf.committer.Flush(t.Context(), m.getBuilders(), flushReasonMaxAge, 1))

		require.Equal(t, [numClasses]uint64{1, 1}, objectCounts(t, bf.flusher))
	})

	t.Run("counts no object when a replay drops every record", func(t *testing.T) {
		bf := newBenchFlush(t, benchBucketLatency{}, 1)
		watermarks := newTestWatermarks()
		watermarks.set(tocKey{tenant: "tenant", window: rec.UTC().Truncate(metastore.MetastoreWindowSize)}, 5)
		m := NewMultiObjectBuilder(bf.factory, math.MaxInt, watermarks, constThreshold(testLateThreshold))

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 3)
		require.NoError(t, err)
		require.Equal(t, 1, res.Dropped)
		require.NoError(t, bf.committer.Flush(t.Context(), m.getBuilders(), flushReasonIdle, 3))

		require.Equal(t, [numClasses]uint64{0, 0}, objectCounts(t, bf.flusher))
	})
}
