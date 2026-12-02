package builder

import (
	"context"
	"fmt"
	"io"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/dataobj"
)

const (
	flushReasonBuilderFull    = "builder_full"
	flushReasonIdle           = "idle"
	flushReasonMaxAge         = "max_age"
	flushReasonDroppedRecords = "dropped_records"
)

// An uploader allows mocking of [uploader.Uploader] in tests.
type uploader interface {
	Upload(ctx context.Context, obj *dataobj.Object) (string, error)
}

// A flusherImpl is responsible for flushing data object builders to data objects.
type flusherImpl struct {
	uploader uploader
	logger   log.Logger

	// Metrics.
	flushes         *prometheus.CounterVec
	flushFailures   prometheus.Counter
	flushDuration   prometheus.Histogram
	releaseFailures prometheus.Counter

	objectSize [numClasses]prometheus.Histogram
}

// objectSizeBuckets double from 1 KiB to 1 GiB. A larger object falls in the
// +Inf bucket.
var objectSizeBuckets = prometheus.ExponentialBuckets(1<<10, 2, 21)

func newFlusher(uploader uploader, logger log.Logger, r prometheus.Registerer) *flusherImpl {
	f := &flusherImpl{
		uploader: uploader,
		logger:   logger,
		flushes: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_flushes_total",
			Help: "Total number of flushes.",
		}, []string{"reason"}),
		flushFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_flush_failures_total",
			Help: "Total number of failed flushes.",
		}),
		releaseFailures: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_builder_release_failures_total",
			Help: "Total number of failures to release a flushed data object's scratch storage. These do not fail the flush.",
		}),
		flushDuration: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Name: "loki_dataobj_builder_flush_duration_seconds",
			Help: "Time taken to flush a data object.",

			Buckets:                         prometheus.DefBuckets,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 0,
		}),
	}
	// Initialize each counter to 0, otherwise neither the rate nor increase
	// PromQL functions detect increases from 0 to 1.
	f.flushes.WithLabelValues(flushReasonBuilderFull).Add(0)
	f.flushes.WithLabelValues(flushReasonIdle).Add(0)
	f.flushes.WithLabelValues(flushReasonMaxAge).Add(0)

	objectSize := promauto.With(r).NewHistogramVec(prometheus.HistogramOpts{
		Name:                            "loki_dataobj_builder_object_size_bytes",
		Help:                            "Size in bytes of the data objects that the builder uploaded, by class (in_time or late).",
		Buckets:                         objectSizeBuckets,
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: 0,
	}, []string{"class"})
	// Create the series of every class now. A class with no objects then
	// reports zero, not a missing series.
	for c := range numClasses {
		f.objectSize[c] = objectSize.WithLabelValues(c.String()).(prometheus.Histogram)
	}
	return f
}

// Flush flushes the data object builder. It returns an error if the flush fails.
func (f *flusherImpl) Flush(ctx context.Context, builder logsBuilder, cls class, reason string) (*dataobj.Object, io.Closer, string, error) {
	f.flushes.WithLabelValues(reason).Inc()
	timer := prometheus.NewTimer(f.flushDuration)
	defer timer.ObserveDuration()
	obj, objCloser, objPath, err := f.flush(ctx, builder, cls)
	if err != nil {
		f.flushFailures.Inc()
	}
	return obj, objCloser, objPath, err
}

// flush builds a sorted data object from the builder and uploads it.
// On success the caller owns the returned [io.Closer]; reads of the object fail
// once it is closed. If an error is returned the closer is always nil.
func (f *flusherImpl) flush(ctx context.Context, builder logsBuilder, cls class) (*dataobj.Object, io.Closer, string, error) {
	sortedObj, sortedObjCloser, err := builder.FlushAndSort(ctx)
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to flush data object builder: %w", err)
	}

	objectPath, err := f.uploader.Upload(ctx, sortedObj)
	if err != nil {
		f.release(sortedObjCloser, "upload_failed")
		return nil, nil, "", fmt.Errorf("failed to upload object: %w", err)
	}

	// Observe after the upload, so a failed upload does not count. A later
	// failure of the flush does not undo it: the object is in storage, and the
	// restart uploads the same lines again as a new object.
	f.objectSize[cls].Observe(float64(sortedObj.Size()))

	// Ownership of the sorted object transfers to the caller, but it is still
	// released through f.release so failures are counted in one place wherever
	// the object happens to be closed.
	return sortedObj, closerFunc(func() { f.release(sortedObjCloser, "uploaded") }), objectPath, nil
}

// release closes a data object's backing scratch storage. Failures are counted
// and logged rather than returned, so a cleanup failure never hides the flush
// result. state tells whether the upload of the object failed or succeeded.
func (f *flusherImpl) release(closer io.Closer, state string) {
	if err := closer.Close(); err != nil {
		f.releaseFailures.Inc()
		level.Warn(f.logger).Log("msg", "failed to release data object", "state", state, "err", err)
	}
}

// closerFunc adapts a release function to [io.Closer]. Close always reports
// success, because releasing scratch storage is cleanup that its caller cannot
// act on.
type closerFunc func()

func (f closerFunc) Close() error {
	f()
	return nil
}
