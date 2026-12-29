package logqlbench

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	lokiiter "github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/util/heaptest"
)

// forceGCEnv turns off the forced GCs of BenchmarkIntermediateSeriesMemory when it is false.
const forceGCEnv = "LOGQLBENCH_FORCE_GC"

// seriesShape is a source of samples that form series of a known size.
type seriesShape struct {
	name     string
	selector string
	// reference is a query that reads the same lines into one series. It is empty for a shape that
	// reads nothing from the store.
	reference string
	// timestamps yields the ascending timestamps of each series, in nanoseconds. It can reuse the
	// slice.
	timestamps iter.Seq[[]int64]
	// querier overrides the chunk store.
	querier logql.Querier
}

var seriesShapes = []seriesShape{
	{
		// Each line is a series.
		name:       "line",
		selector:   selectorLow,
		reference:  fmt.Sprintf("sum(count_over_time(%s [5m]))", selectorLow),
		timestamps: fixtureSeries(labelSubsetName, labelSubsetValue, linesPerStream),
	},
	{
		// Each stream has a series per value of the shard metadata.
		name:       "shard",
		selector:   selectorMedium + " | drop trace_id, span_id",
		reference:  fmt.Sprintf("sum(count_over_time(%s [5m]))", selectorMedium),
		timestamps: fixtureSeries(labelMediumInputName, padValue("svc-0"), 50),
	},
	{
		// Few series with many points each. A fixture line takes more memory in the store than its
		// point takes in the iterator, so this shape does not use the store.
		name:       "generated",
		selector:   `{source="generated"}`,
		timestamps: generatedSeries,
		querier:    generatedQuerier{},
	},
}

// fixtureSeries yields the series of the fixture streams that have the label. Line j of a stream
// belongs to series j%seriesPerStream of that stream.
func fixtureSeries(labelName, labelValue string, seriesPerStream int) iter.Seq[[]int64] {
	return func(yield func([]int64) bool) {
		rng := fixtureRNG()
		var series []int64
		for i := range numStreams {
			// Every stream has to draw from rng, as it did when the fixture was generated.
			offsetSecs, durSecs := streamWindow(i, rng)
			if streamLabels(i).Get(labelName) != labelValue {
				continue
			}
			for first := range seriesPerStream {
				series = series[:0]
				for j := first; j < linesPerStream; j += seriesPerStream {
					series = append(series, lineTime(offsetSecs, durSecs, j).UnixNano())
				}
				if !yield(series) {
					return
				}
			}
		}
	}
}

// generatedSeriesCount is the number of series of generatedQuerier. Each has one sample per second.
const generatedSeriesCount = 200

func generatedSeries(yield func([]int64) bool) {
	series := make([]int64, daySecs)
	for i := range series {
		series[i] = fixtureStart.Add(time.Duration(i) * time.Second).UnixNano()
	}
	for range generatedSeriesCount {
		if !yield(series) {
			return
		}
	}
}

// generatedQuerier returns the samples of generatedSeries without storing them.
type generatedQuerier struct{}

func (generatedQuerier) SelectLogs(context.Context, logql.SelectLogParams) (lokiiter.EntryIterator, error) {
	return nil, errors.New("generatedQuerier has no logs")
}

func (generatedQuerier) SelectSamples(_ context.Context, params logql.SelectSampleParams) (lokiiter.SampleIterator, error) {
	it := &generatedIterator{next: fixtureStart, end: params.End, series: generatedSeriesCount - 1}
	if fixtureEnd.Before(it.end) {
		it.end = fixtureEnd
	}
	for i := range it.labels {
		it.labels[i] = fmt.Sprintf("{series=%q}", padValue(fmt.Sprintf("series-%03d", i)))
	}
	return it, nil
}

// generatedIterator returns one sample of every series, then moves on by a second.
type generatedIterator struct {
	labels    [generatedSeriesCount]string
	next, end time.Time
	timestamp int64
	series    int
}

func (i *generatedIterator) Next() bool {
	i.series++
	if i.series == generatedSeriesCount {
		if !i.next.Before(i.end) {
			return false
		}
		i.series = 0
		i.timestamp = i.next.UnixNano()
		i.next = i.next.Add(time.Second)
	}
	return true
}

func (i *generatedIterator) At() logproto.Sample {
	return logproto.Sample{Timestamp: i.timestamp, Value: 1}
}
func (i *generatedIterator) Labels() string     { return i.labels[i.series] }
func (i *generatedIterator) StreamHash() uint64 { return uint64(i.series) }
func (i *generatedIterator) Err() error         { return nil }
func (i *generatedIterator) Close() error       { return nil }

// BenchmarkIntermediateSeriesMemory measures the live heap of queries that hold a known number of
// intermediate series, to fit the memory each series costs. The cases vary the fields of
// [iteratorLoad].
//
// The live heap also holds the chunks of the store. The iterator=reference cases read the same
// lines into one series, to show how much that is for each series shape and span.
//
// It forces GCs while a query runs, so ignore its times.
func BenchmarkIntermediateSeriesMemory(b *testing.B) {
	forceGC := true
	if v, ok := os.LookupEnv(forceGCEnv); ok {
		var err error
		forceGC, err = strconv.ParseBool(v)
		require.NoError(b, err, forceGCEnv)
	}

	dir, err := ensureFixtures(b)
	require.NoError(b, err)
	store, err := newBenchChunkStore(b, dir, &instrumentation{})
	require.NoError(b, err)

	// measure returns the peak live heap of the query above the heap before it.
	measure := func(b *testing.B, engine logql.Engine, expr string, end time.Time, step time.Duration, wantPeak int) uint64 {
		params, err := logql.NewLiteralParams(expr, fixtureStart, end, step, 0, logproto.FORWARD, 0, nil, nil)
		require.NoError(b, err)

		var live uint64
		for b.Loop() {
			sampler := heaptest.Start(heaptest.Options{Interval: 10 * time.Millisecond, ForceGC: forceGC})
			peak := runQuery(b, engine, params)
			live = max(live, sampler.Stop().Growth().Live)
			require.Equal(b, int64(wantPeak), peak, "the query does not hold the computed number of series")
		}
		return live
	}

	iterators := []struct {
		name   string
		ranges []string
		step   func(rng time.Duration) time.Duration
		buffer int                    // points that the iterator makes room for per series
		peak   func(iteratorLoad) int // the peak series count that the query reports
	}{
		{
			name:   "batch",
			ranges: []string{"5m", "30m", "2h", "6h", "12h"},
			step:   func(time.Duration) time.Duration { return 5 * time.Minute },
			buffer: 1024, // the capacity that getSeries in pkg/logql/range_vector.go allocates
			// It holds a series until it closes.
			peak: func(l iteratorLoad) int { return l.retained },
		},
		{
			// The engine picks the streaming iterator when the step is larger than the range.
			name:   "streaming",
			ranges: []string{"30m", "2h", "6h"},
			step:   func(rng time.Duration) time.Duration { return 2 * rng },
			// It holds a series for one step.
			peak: func(l iteratorLoad) int { return l.windowed },
		},
	}

	for _, shape := range seriesShapes {
		engine := newBenchEngine(store, benchLimits{})
		if shape.querier != nil {
			engine = newBenchEngine(shape.querier, benchLimits{})
		}

		for _, span := range []string{"12h", "24h"} {
			spanDuration, err := time.ParseDuration(span)
			require.NoError(b, err)
			end := fixtureStart.Add(spanDuration)

			if shape.reference != "" {
				b.Run(fmt.Sprintf("iterator=reference/series=%s/span=%s/range=5m", shape.name, span), func(b *testing.B) {
					live := measure(b, engine, shape.reference, end, 5*time.Minute, 1)
					b.ReportMetric(float64(live), "live-B")
				})
			}

			for _, iterator := range iterators {
				for _, rangeName := range iterator.ranges {
					b.Run(fmt.Sprintf("iterator=%s/series=%s/span=%s/range=%s", iterator.name, shape.name, span, rangeName), func(b *testing.B) {
						rng, err := time.ParseDuration(rangeName)
						require.NoError(b, err)
						step := iterator.step(rng)

						load := computeIteratorLoad(shape.timestamps, fixtureStart.UnixNano(), end.UnixNano(), rng.Nanoseconds(), step.Nanoseconds(), iterator.buffer)
						live := measure(b, engine, fmt.Sprintf("count(count_over_time(%s [%s]))", shape.selector, rangeName), end, step, iterator.peak(load))
						b.ReportMetric(float64(live), "live-B")
						b.ReportMetric(float64(load.read), "read_series")
						b.ReportMetric(float64(load.retained), "retained_series")
						b.ReportMetric(float64(load.windowed), "windowed_series")
						b.ReportMetric(float64(load.overflow), "overflow_points")
					})
				}
			}
		}
	}
}
