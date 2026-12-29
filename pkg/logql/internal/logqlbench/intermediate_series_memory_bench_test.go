package logqlbench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/util/heaptest"
)

// forceGCEnv turns off the forced GCs of BenchmarkIntermediateSeriesMemory when it is false.
const forceGCEnv = "LOGQLBENCH_FORCE_GC"

// seriesShape is a selector whose lines form a known number of series.
type seriesShape struct {
	name     string
	selector string
	// series is the number of series in the lines of each span.
	series map[string]int
	// reference is a query that reads the same lines into one series. It is empty for a shape that
	// reads nothing from the store.
	reference string
	// querier overrides the chunk store.
	querier logql.Querier
}

func seriesShapes() []seriesShape {
	return []seriesShape{
		{
			// Each line is a series.
			name:      "line",
			selector:  selectorLow,
			series:    map[string]int{"12h": 101_680, "24h": selectorLowLines},
			reference: fmt.Sprintf("sum(count_over_time(%s [5m]))", selectorLow),
		},
		{
			// The series of the line shape, with the labels that logfmt extracts added to each.
			name:      "parsed",
			selector:  selectorLow + " | logfmt",
			series:    map[string]int{"12h": 101_680, "24h": selectorLowLines},
			reference: fmt.Sprintf("sum(count_over_time(%s [5m]))", selectorLow),
		},
		{
			// Each stream has a series per value of the shard metadata.
			name:      "shard",
			selector:  selectorMedium + " | drop trace_id, span_id",
			series:    map[string]int{"12h": 11_600, "24h": 12_500},
			reference: fmt.Sprintf("sum(count_over_time(%s [5m]))", selectorMedium),
		},
		{
			// Few series with a point per second each. A fixture line takes more memory in the store
			// than its point takes in the iterator, so this shape does not use the store.
			name:     "generated",
			selector: `{source="generated"}`,
			series:   map[string]int{"12h": 200, "24h": 200},
			querier:  newGeneratedQuerier(200),
		},
	}
}

// generatedQuerier returns series that share one slice of samples, so that they take little memory.
type generatedQuerier struct {
	series []logproto.Series
}

func newGeneratedQuerier(count int) generatedQuerier {
	samples := make([]logproto.Sample, daySecs)
	for i := range samples {
		samples[i] = logproto.Sample{Timestamp: fixtureStart.Add(time.Duration(i) * time.Second).UnixNano(), Value: 1}
	}
	series := make([]logproto.Series, count)
	for i := range series {
		name := padValue(fmt.Sprintf("series-%03d", i))
		series[i] = logproto.Series{Labels: fmt.Sprintf("{series=%q}", name), StreamHash: uint64(i), Samples: samples}
	}
	return generatedQuerier{series: series}
}

func (generatedQuerier) SelectLogs(context.Context, logql.SelectLogParams) (iter.EntryIterator, error) {
	return nil, errors.New("generatedQuerier has no logs")
}

func (q generatedQuerier) SelectSamples(_ context.Context, params logql.SelectSampleParams) (iter.SampleIterator, error) {
	it := iter.NewTimestampFirstMultiSeriesIterator(q.series)
	return iter.NewTimeRangedSampleIterator(it, params.Start.UnixNano(), params.End.UnixNano()), nil
}

// BenchmarkIntermediateSeriesMemory measures how much live heap a query takes for the intermediate
// series it holds. Use it to fit the memory per series, which turns a limit on series into a limit
// on memory.
//
// The cases vary how many series a query reads, and how many of them are in the range window at
// once. Each case reports:
//
//   - live-B: the peak live heap of the query, above the heap before it. It includes the chunks of
//     the store. The iterator=reference case with the same series and span shows how much that is.
//   - read_series: the series in the lines that the query reads. The batch iterator holds all of
//     them until it closes. For both iterators, the label extractor keeps their labels until the
//     query ends.
//   - windowed_series: the series in the fullest window. The batch iterator, which the engine uses
//     when the step is not larger than the range, makes room for 1,024 points in each. Only the
//     series=generated cases outgrow that. The streaming iterator keeps no points.
//
// The iterator=reference cases only report live-B. A case fails if the query does not hold the
// number of series it is meant to.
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

	// measure reports the live heap of the query. It returns the peak series count that the query
	// reports, and the largest value of its result.
	measure := func(b *testing.B, querier logql.Querier, expr string, end time.Time, step time.Duration) (peak, largest int) {
		params, err := logql.NewLiteralParams(expr, fixtureStart, end, step, 0, logproto.FORWARD, 0, nil, nil)
		require.NoError(b, err)
		engine := newBenchEngine(querier, benchLimits{})

		var live uint64
		for b.Loop() {
			sampler := heaptest.Start(heaptest.Options{Interval: 10 * time.Millisecond, ForceGC: forceGC})
			res := runQuery(b, engine, params)
			live = max(live, sampler.Stop().Growth().Live)

			peak = int(res.Statistics.Summary.IntermediateSeriesPeak)
			require.IsType(b, promql.Matrix{}, res.Data)
			for _, series := range res.Data.(promql.Matrix) {
				for _, point := range series.Floats {
					largest = max(largest, int(point.F))
				}
			}
		}
		b.ReportMetric(float64(live), "live-B")
		return peak, largest
	}

	iterators := []struct {
		name   string
		ranges []string
		step   func(rng time.Duration) time.Duration
	}{
		{
			name:   "batch",
			ranges: []string{"5m", "30m", "2h", "6h", "12h"},
			step:   func(time.Duration) time.Duration { return 5 * time.Minute },
		},
		{
			name:   "streaming",
			ranges: []string{"30m", "2h", "6h"},
			step:   func(rng time.Duration) time.Duration { return 2 * rng },
		},
	}

	for _, shape := range seriesShapes() {
		querier := shape.querier
		if querier == nil {
			querier = store
		}

		for _, span := range []string{"12h", "24h"} {
			spanDuration, err := time.ParseDuration(span)
			require.NoError(b, err)
			end := fixtureStart.Add(spanDuration)

			if shape.reference != "" {
				b.Run(fmt.Sprintf("iterator=reference/series=%s/span=%s/range=5m", shape.name, span), func(b *testing.B) {
					peak, _ := measure(b, querier, shape.reference, end, 5*time.Minute)
					require.Equal(b, 1, peak)
				})
			}

			for _, iterator := range iterators {
				for _, rangeName := range iterator.ranges {
					b.Run(fmt.Sprintf("iterator=%s/series=%s/span=%s/range=%s", iterator.name, shape.name, span, rangeName), func(b *testing.B) {
						rng, err := time.ParseDuration(rangeName)
						require.NoError(b, err)

						// The query returns the number of series in each window.
						expr := fmt.Sprintf("count(count_over_time(%s [%s]))", shape.selector, rangeName)
						peak, windowed := measure(b, querier, expr, end, iterator.step(rng))

						held := shape.series[span]
						if iterator.name == "streaming" {
							held = windowed // It holds a series for one step.
						}
						require.Equal(b, held, peak, "the query does not hold the series it is meant to")
						b.ReportMetric(float64(shape.series[span]), "read_series")
						b.ReportMetric(float64(windowed), "windowed_series")
					})
				}
			}
		}
	}
}
