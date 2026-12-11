package pattern

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/multierror"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/ingester/index"
	"github.com/grafana/loki/v3/pkg/loghttp/push"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/pattern/aggregation"
	"github.com/grafana/loki/v3/pkg/pattern/drain"
	"github.com/grafana/loki/v3/pkg/pattern/iter"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
	syntaxutil "github.com/grafana/loki/v3/pkg/util/syntax"
)

var tracer = otel.Tracer("pkg/pattern")

const indexShards = 32

// fakePartition is the partition that pushes which do not come from Kafka,
// such as those received over gRPC, are aggregated under. It stands in for a
// real Kafka partition so these pushes can use the same code as records
// consumed from Kafka. It is negative so it cannot collide with a real
// partition, and it is also used in tests.
const fakePartition int32 = -1

// instance is a tenant instance of the pattern ingester.
type instance struct {
	instanceID      string
	buf             []byte             // buffer used to compute fps.
	mapper          *ingester.FpMapper // using of mapper no longer needs mutex because reading from streams is lock-free
	streams         *streamsMap
	index           *index.BitPrefixInvertedIndex
	logger          log.Logger
	metrics         *ingesterMetrics
	drainCfg        *drain.Config
	limits          Limits
	owner           streamOwner
	volumeThreshold float64
	chunkFilter     chunk.RequestChunkFilterer

	aggMetricsMtx sync.Mutex
	aggMetrics    map[int32]metricsBucket // partition -> metricsBucket
	samplePeriod  time.Duration

	metricWriter       aggregation.EntryWriter
	patternWriter      aggregation.EntryWriter
	aggregationMetrics *aggregation.Metrics
}

// metricsBucket holds the aggregated metrics for one partition over one sample
// period. A bucket covers the window from start to start plus the sample
// period.
type metricsBucket struct {
	// The start of the window, inclusive. It truncated to the sample period, not
	// the wall clock time, and is used as the timestamp for both the ts field and
	// the log line timestamp when downsampling.
	start time.Time
	// The wall clock time entries were last added. Downsample uses it to avoid
	// writing a bucket before the window has expired. It cannot compare the end
	// of the window to the wall clock, because with consumer lag the end is in
	// the past while the bucket is still being filled. Writing it then would
	// split one window into several entries. Instead Downsample waits until the
	// bucket has been idle, or later records start a new window.
	lastObserved time.Time
	metrics      map[string]map[string]*aggregatedMetrics
}

type aggregatedMetrics struct {
	bytes uint64
	count uint64
}

func newInstance(
	instanceID string,
	logger log.Logger,
	metrics *ingesterMetrics,
	drainCfg *drain.Config,
	drainLimits Limits,
	owner streamOwner,
	metricWriter aggregation.EntryWriter,
	patternWriter aggregation.EntryWriter,
	aggregationMetrics *aggregation.Metrics,
	samplePeriod time.Duration,
	volumeThreshold float64,
	chunkFilter chunk.RequestChunkFilterer,
) (*instance, error) {
	index, err := index.NewBitPrefixWithShards(indexShards)
	if err != nil {
		return nil, err
	}
	i := &instance{
		buf:                make([]byte, 0, 1024),
		logger:             logger,
		instanceID:         instanceID,
		streams:            newStreamsMap(),
		index:              index,
		metrics:            metrics,
		drainCfg:           drainCfg,
		limits:             drainLimits,
		owner:              owner,
		volumeThreshold:    volumeThreshold,
		chunkFilter:        chunkFilter,
		aggMetrics:         make(map[int32]metricsBucket),
		samplePeriod:       samplePeriod,
		metricWriter:       metricWriter,
		patternWriter:      patternWriter,
		aggregationMetrics: aggregationMetrics,
	}
	i.mapper = ingester.NewFPMapper(i.getLabelsFromFingerprint)
	return i, nil
}

// Push pushes the log entries in the given PushRequest to the appropriate streams.
// It returns an error if any error occurs during the push operation.
func (i *instance) Push(ctx context.Context, req *logproto.PushRequest, now time.Time, partition int32) error {
	appendErr := multierror.New()

	for _, reqStream := range req.Streams {
		skip, err := i.skipStream(reqStream)
		if err != nil {
			appendErr.Add(err)
			continue
		}
		if skip {
			continue
		}

		// All streams are observed for metrics, if aggregation is enabled for the
		// tenant. Tenants that disable it must not accumulate metrics that would
		// never be written.
		// TODO(twhitney): this would be better as a queue that drops in response to backpressure
		if i.limits.MetricAggregationEnabled(i.instanceID) {
			i.Observe(ctx, reqStream.Labels, reqStream.Entries, now, partition)
		}

		// But only owned streamed are processed for patterns
		ownedStream, err := i.owner.Owns(i.instanceID, reqStream.Labels)
		if err != nil {
			appendErr.Add(err)
		}

		if ownedStream {
			if len(reqStream.Entries) == 0 {
				level.Warn(i.logger).Log(
					"msg", "skipping empty stream for aggregations",
					"stream", reqStream.Labels,
				)
				continue
			}
			s, _, err := i.streams.LoadOrStoreNew(reqStream.Labels,
				func() (*stream, error) {
					// add stream
					return i.createStream(ctx, reqStream)
				}, nil)
			if err != nil {
				appendErr.Add(err)
				continue
			}
			err = s.Push(ctx, reqStream.Entries)
			if err != nil {
				appendErr.Add(err)
				continue
			}
		}
	}

	return appendErr.Err()
}

// skipStream returns true if the stream should not be processed because it is
// already an aggregated metric or pattern stream, to avoid loops. It returns
// false and an error if the labels of the stream are invalid.
func (i *instance) skipStream(stream logproto.Stream) (bool, error) {
	lbls, err := syntax.ParseLabels(stream.Labels)
	if err != nil {
		return false, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}
	return constants.IsPatternIngesterStream(lbls.Has), nil
}

// streamOwner decides whether this ingester builds patterns for a stream.
type streamOwner interface {
	Owns(instanceID, labels string) (bool, error)
}

// ringOwner decides ownership using the pattern ingester ring.
type ringOwner struct {
	ringClient RingClient
	ingesterID string
}

func (r *ringOwner) Owns(instanceID, stream string) (bool, error) {
	var descs [1]ring.InstanceDesc
	replicationSet, err := r.ringClient.Ring().Get(
		lokiring.TokenFor(instanceID, stream),
		ring.WriteNoExtend,
		descs[:0],
		nil,
		nil,
	)
	if err != nil {
		return false, fmt.Errorf(
			"error getting replication set for stream %s: %v",
			stream,
			err,
		)
	}

	if replicationSet.Instances == nil {
		return false, errors.New("no instances found")
	}

	for _, instanceDesc := range replicationSet.Instances {
		if instanceDesc.Id == r.ingesterID {
			return true, nil
		}
	}
	return false, nil
}

// allStreamsOwner skips the ownership check and treats all streams as owned.
type allStreamsOwner struct{}

func (allStreamsOwner) Owns(_, _ string) (bool, error) { return true, nil }

// Iterator returns an iterator of pattern samples matching the given query patterns request.
func (i *instance) Iterator(ctx context.Context, req *logproto.QueryPatternsRequest) (iter.Iterator, error) {
	matchers, err := syntax.ParseMatchers(req.Query, true)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}
	from, through := util.RoundToMilliseconds(req.Start, req.End)
	step := model.Time(req.Step)
	if step < drain.TimeResolution {
		step = drain.TimeResolution
	}

	var iters []iter.Iterator
	err = i.forMatchingStreams(ctx, matchers, func(s *stream) error {
		iter, err := s.Iterator(ctx, from, through, step)
		if err != nil {
			return err
		}
		iters = append(iters, iter)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return iter.NewMerge(iters...), nil
}

// forMatchingStreams will execute a function for each stream that matches the given matchers
// and is not excluded by the chunk filter for the request.
func (i *instance) forMatchingStreams(
	ctx context.Context,
	matchers []*labels.Matcher,
	fn func(*stream) error,
) error {
	var chunkFilter chunk.Filterer
	if i.chunkFilter != nil {
		chunkFilter = i.chunkFilter.ForRequest(ctx)
	}

	filters, matchers := syntaxutil.SplitFiltersAndMatchers(matchers)
	ids, err := i.index.Lookup(matchers, nil)
	if err != nil {
		return err
	}

outer:
	for _, streamID := range ids {
		stream, ok := i.streams.LoadByFP(streamID)
		if !ok {
			// If a stream is missing here, it has already been flushed
			// and is supposed to be picked up from storage by querier
			continue
		}
		for _, filter := range filters {
			if !filter.Matches(stream.labels.Get(filter.Name)) {
				continue outer
			}
		}
		if chunkFilter != nil && chunkFilter.ShouldFilter(stream.labels) {
			continue
		}
		err := fn(stream)
		if err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) createStream(_ context.Context, pushReqStream logproto.Stream) (*stream, error) {
	labels, err := syntax.ParseLabels(pushReqStream.Labels)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}
	fp := i.getHashForLabels(labels)
	sortedLabels := i.index.Add(logproto.FromLabelsToLabelAdapters(labels), fp)
	firstEntryLine := pushReqStream.Entries[0].Line

	s, err := newStream(
		fp,
		sortedLabels,
		i.metrics,
		i.logger,
		drain.DetectLogFormat(firstEntryLine),
		i.instanceID,
		i.drainCfg,
		i.limits,
		i.patternWriter,
		i.aggregationMetrics,
		i.volumeThreshold,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create stream: %w", err)
	}
	return s, nil
}

func (i *instance) getHashForLabels(ls labels.Labels) model.Fingerprint {
	var fp uint64
	fp, i.buf = ls.HashWithoutLabels(i.buf, []string(nil)...)
	return i.mapper.MapFP(model.Fingerprint(fp), ls)
}

// Return labels associated with given fingerprint. Used by fingerprint mapper.
func (i *instance) getLabelsFromFingerprint(fp model.Fingerprint) labels.Labels {
	s, ok := i.streams.LoadByFP(fp)
	if !ok {
		return labels.EmptyLabels()
	}
	return s.labels
}

// removeStream removes a stream from the instance.
func (i *instance) removeStream(s *stream) {
	if i.streams.Delete(s) {
		i.index.Delete(s.labels, s.fp)
	}
}

// flushPatterns flushes all patterns from all streams in this instance.
func (i *instance) flushPatterns() {
	_ = i.streams.ForEach(func(s *stream) (bool, error) {
		s.flush()
		return true, nil
	})
}

// Observe adds the entries to the aggregated metrics of the sample period that
// contains now. If now is in a newer sample period than the open bucket, the
// open bucket is written first.
func (i *instance) Observe(ctx context.Context, stream string, entries []logproto.Entry, now time.Time, partition int32) {
	i.aggMetricsMtx.Lock()
	defer i.aggMetricsMtx.Unlock()

	_, sp := tracer.Start(ctx, "patternIngester.Observe")
	defer sp.End()

	sp.AddEvent("observe stream for metrics", trace.WithAttributes(
		attribute.String("stream", stream),
		attribute.Int("entries", len(entries)),
	))

	start := now.Truncate(i.samplePeriod)
	b, ok := i.aggMetrics[partition]
	if ok && start.After(b.start) {
		// The entries are in a newer window. Records only move forward in time,
		// so nothing more will arrive for the open bucket and it can be written.
		// Entries in an older window are added to the open bucket.
		i.flushBucket(b)
		ok = false
	}
	if !ok {
		b = metricsBucket{
			start:   start,
			metrics: make(map[string]map[string]*aggregatedMetrics),
		}
	}
	b.lastObserved = time.Now()
	i.aggMetrics[partition] = b

	for _, entry := range entries {
		lvl := constants.LogLevelUnknown
		structuredMetadata := logproto.FromLabelAdaptersToLabels(entry.StructuredMetadata)
		if structuredMetadata.Has(constants.LevelLabel) {
			lvl = strings.ToLower(structuredMetadata.Get(constants.LevelLabel))
		}

		streamMetrics, ok := b.metrics[stream]
		if !ok {
			streamMetrics = map[string]*aggregatedMetrics{}
			b.metrics[stream] = streamMetrics
		}

		if _, ok := streamMetrics[lvl]; !ok {
			streamMetrics[lvl] = &aggregatedMetrics{}
		}

		streamMetrics[lvl].bytes += uint64(len(entry.Line))
		streamMetrics[lvl].count++
	}
}

// Downsample writes the buckets that have not been observed for a sample
// period. A newer record writes the bucket of its partition in Observe,
// so this is for the buckets that no newer record will write, such as those of
// partitions that were revoked or have stopped receiving records. It must not
// write a bucket that is still being filled, as when a partition replays a
// backlog, because the record time of that bucket is in the past.
func (i *instance) Downsample(now time.Time) {
	i.aggMetricsMtx.Lock()
	defer i.aggMetricsMtx.Unlock()

	for partition, b := range i.aggMetrics {
		if now.Sub(b.lastObserved) >= i.samplePeriod {
			i.flushBucket(b)
			delete(i.aggMetrics, partition)
		}
	}
}

// flushBucket writes the aggregated metrics of the bucket, with the start of
// the bucket as their timestamp. The caller must hold aggMetricsMtx and is
// responsible for removing the bucket.
func (i *instance) flushBucket(b metricsBucket) {
	ts := model.TimeFromUnixNano(b.start.UnixNano())
	for stream, metricsByLevel := range b.metrics {
		lbls, err := syntax.ParseLabels(stream)
		if err != nil {
			continue
		}

		for level, metrics := range metricsByLevel {
			// we start with an empty bucket for each level, so only write if we have metrics
			if metrics.count > 0 {
				i.writeAggregatedMetrics(ts, lbls, level, metrics.bytes, metrics.count)
			}
		}
	}
}

func (i *instance) writeAggregatedMetrics(
	now model.Time,
	streamLbls labels.Labels,
	level string,
	totalBytes, totalCount uint64,
) {
	service := streamLbls.Get(push.LabelServiceName)
	if service == "" {
		service = push.ServiceUnknown
	}

	newLbls := labels.FromStrings(constants.AggregatedMetricLabel, service)

	sturcturedMetadata := []logproto.LabelAdapter{
		{Name: constants.LevelLabel, Value: level},
	}

	if i.metricWriter != nil {
		aggregatedEntry := aggregation.AggregatedMetricEntry(now, totalBytes, totalCount, streamLbls)

		// Record metrics
		if i.aggregationMetrics != nil {
			// Record aggregated metric entry size
			entrySize := len(aggregatedEntry)
			i.aggregationMetrics.AggregatedMetricBytesWrittenTotal.WithLabelValues(i.instanceID).Add(float64(entrySize))
		}

		i.metricWriter.WriteEntry(
			now.Time(),
			aggregatedEntry,
			newLbls,
			sturcturedMetadata,
		)

		i.metrics.metricSamples.WithLabelValues(i.instanceID).Inc()
	}
}
