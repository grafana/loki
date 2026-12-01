package logql

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	yaml "go.yaml.in/yaml/v4"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/model/metadata"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/util/server"
)

func TestIntermediateSeriesCounter_ShouldTrackCurrentAndPeak(t *testing.T) {
	c := newIntermediateSeriesCounter(0)

	require.NoError(t, c.Reserve(3))
	require.NoError(t, c.Reserve(2))
	require.Equal(t, int64(5), c.Current())
	require.Equal(t, int64(5), c.Peak())

	c.Release(4)
	require.Equal(t, int64(1), c.Current())
	require.Equal(t, int64(5), c.Peak())

	require.NoError(t, c.Reserve(1))
	require.Equal(t, int64(2), c.Current())
	require.Equal(t, int64(5), c.Peak())
}

func TestIntermediateSeriesCounter_ShouldNeverFailWithoutALimit(t *testing.T) {
	c := newIntermediateSeriesCounter(0)

	require.NoError(t, c.Reserve(1_000_000))
	require.Equal(t, int64(1_000_000), c.Peak())
}

func TestIntermediateSeriesCounter_ShouldFailWithoutCountingAReservationOverTheLimit(t *testing.T) {
	c := newIntermediateSeriesCounter(3)

	require.NoError(t, c.Reserve(3))
	require.ErrorIs(t, c.Reserve(1), logqlerr.ErrLimit)
	require.Equal(t, int64(3), c.Current())
	require.Equal(t, int64(3), c.Peak())

	c.Release(1)
	require.NoError(t, c.Reserve(1))
}

func TestIntermediateSeriesCounter_ShouldCountNothingWhenNil(t *testing.T) {
	var c *intermediateSeriesCounter

	require.NoError(t, c.Reserve(5))
	c.Release(5)
	require.Zero(t, c.Current())
	require.Zero(t, c.Peak())
}

func TestIntermediateSeriesCounter_ShouldBeSafeForConcurrentUse(t *testing.T) {
	const (
		workers = 8
		each    = 1000
	)
	c := newIntermediateSeriesCounter(0)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				if err := c.Reserve(1); err != nil {
					t.Error(err)
					return
				}
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(workers*each), c.Current())
	require.Equal(t, int64(workers*each), c.Peak())
}

func TestIntermediateSeriesCounter_ShouldNotRejectAReservationThatFitsUnderContention(t *testing.T) {
	const (
		workers = 8
		each    = 50_000
	)
	c := newIntermediateSeriesCounter(1)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				if err := c.Reserve(2); !errors.Is(err, logqlerr.ErrLimit) {
					t.Errorf("expected logqlerr.ErrLimit, got %v", err)
					return
				}
			}
		}()
	}

	// Only this goroutine ever holds a reservation, so there is always room for it.
	for range each {
		if err := c.Reserve(1); err != nil {
			require.NoError(t, err)
		}
		c.Release(1)
	}
	wg.Wait()

	require.Zero(t, c.Current())
	require.Equal(t, int64(1), c.Peak(), "a rejected reservation must not move the peak")
}

func TestIntermediateSeriesCounterFromContext_ShouldReturnTheCounterOfTheContext(t *testing.T) {
	c := newIntermediateSeriesCounter(0)

	require.Same(t, c, intermediateSeriesCounterFromContext(withIntermediateSeriesCounter(context.Background(), c)))
	require.Nil(t, intermediateSeriesCounterFromContext(context.Background()))
}

// repeatedSeriesIterator returns an iterator over n series with a sample at each of the timestamps.
func repeatedSeriesIterator(n int, timestamps ...time.Time) iter.PeekingSampleIterator {
	series := make([]iter.SampleIterator, 0, n)
	for i := range n {
		lbs := labels.FromStrings("app", "a", "id", fmt.Sprint(i))
		samples := make([]logproto.Sample, 0, len(timestamps))
		for j, ts := range timestamps {
			samples = append(samples, logproto.Sample{Timestamp: ts.UnixNano(), Hash: uint64(j), Value: 1})
		}
		series = append(series, iter.NewSeriesIterator(logproto.Series{
			Labels:     lbs.String(),
			Samples:    samples,
			StreamHash: labels.StableHash(lbs),
		}))
	}
	return iter.NewPeekingSampleIterator(iter.NewTimestampFirstSortSampleIterator(series))
}

// drain steps the iterator to the end of the query and returns its error.
func drain(it RangeVectorIterator) error {
	for it.Next() {
		it.At()
	}
	return it.Error()
}

func TestBatchRangeVectorIterator_ShouldCountEachNewSeriesOnce(t *testing.T) {
	var (
		start    = time.Unix(10, 0)
		end      = time.Unix(30, 0)
		step     = 5 * time.Second
		selRange = (10 * time.Second).Nanoseconds()
		count    = &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	)

	for name, tc := range map[string]struct {
		build func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error)
	}{
		"batch": {
			build: func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error) {
				return newTimestampFirstRangeVectorIterator(it, count, selRange, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, limits)
			},
		},
		"first with timestamp": {
			build: func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error) {
				return newFirstWithTimestampIterator(it, selRange, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, limits), nil
			},
		},
		"last with timestamp": {
			build: func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error) {
				return newLastWithTimestampIterator(it, selRange, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, limits), nil
			},
		},
		"quantile sketch": {
			build: func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error) {
				return newQuantileSketchIterator(it, selRange, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, limits), nil
			},
		},
		"count distinct": {
			build: func(it iter.PeekingSampleIterator, limits iteratorLimits) (RangeVectorIterator, error) {
				return newCountDistinctIterator(it, selRange, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, false, limits), nil
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for caseName, c := range map[string]struct {
				it   iter.PeekingSampleIterator
				want int64
			}{
				"repeated series count once": {
					it:   repeatedSeriesIterator(3, start.Add(time.Second), start.Add(6*time.Second), start.Add(11*time.Second), start.Add(16*time.Second)),
					want: 3,
				},
				"churning series count each new one": {
					it:   distinctSeriesIterator(7, start.Add(time.Second)),
					want: 7,
				},
				"empty windows count nothing": {
					it:   iter.NewPeekingSampleIterator(iter.NoopSampleIterator),
					want: 0,
				},
			} {
				t.Run(caseName, func(t *testing.T) {
					counter := newIntermediateSeriesCounter(0)
					rangeIt, err := tc.build(c.it, iteratorLimits{counter: counter})
					require.NoError(t, err)

					require.NoError(t, drain(rangeIt))
					require.Equal(t, c.want, counter.Peak())
					require.Equal(t, c.want, counter.Current(), "the batch iterator never prunes its series")
				})
			}
		})
	}
}

func TestNewTimestampFirstRangeAggEvaluator_ShouldCountAgainstTheCounterOfTheContext(t *testing.T) {
	var (
		start  = time.Unix(10, 0)
		params = LiteralParams{start: start, end: time.Unix(30, 0), step: 5 * time.Second}
	)

	for name, op := range map[string]string{
		"count":                syntax.OpRangeTypeCount,
		"first with timestamp": syntax.OpRangeTypeFirstWithTimestamp,
		"last with timestamp":  syntax.OpRangeTypeLastWithTimestamp,
		"quantile sketch":      syntax.OpRangeTypeQuantileSketch,
	} {
		t.Run(name, func(t *testing.T) {
			counter := newIntermediateSeriesCounter(0)
			ctx := withIntermediateSeriesCounter(context.Background(), counter)
			expr := &syntax.RangeAggregationExpr{Left: &syntax.LogRangeExpr{Interval: 10 * time.Second}, Operation: op}

			ev, err := newTimestampFirstRangeAggEvaluator(ctx, distinctSeriesIterator(4, start.Add(time.Second)), expr, params, 0, false, iteratorLimits{})
			require.NoError(t, err)
			defer ev.Close()
			for {
				if next, _, _ := ev.Next(); !next {
					break
				}
			}
			require.NoError(t, ev.Error())

			require.Equal(t, int64(4), counter.Peak())
		})
	}
}

func TestDefaultEvaluator_ShouldCountBothLegsOfABinaryOperationAgainstOneCounter(t *testing.T) {
	const numSeries = 3
	var (
		start = time.Unix(60, 0)
		end   = time.Unix(120, 0)
	)
	expr, err := syntax.ParseSampleExpr(`sum(count_over_time({app="a"}[1m]) + rate({app="a"}[1m]))`)
	require.NoError(t, err)
	params, err := NewLiteralParams(expr.String(), start, end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
	require.NoError(t, err)

	counter := newIntermediateSeriesCounter(0)
	ctx := withIntermediateSeriesCounter(user.InjectOrgID(context.Background(), "fake"), counter)
	ev := NewDefaultEvaluator(NewMockQuerier(1, distinctStreams(numSeries, end)), 0, 0, NoLimits)
	stepEv, err := ev.NewStepEvaluator(ctx, ev, expr, params, RootContext(expr, 0))
	require.NoError(t, err)
	defer stepEv.Close()
	for {
		if next, _, _ := stepEv.Next(); !next {
			break
		}
	}
	require.NoError(t, stepEv.Error())

	require.Equal(t, int64(2*numSeries), counter.Peak())
}

func TestRangeVectorIterator_ShouldNotRaiseThePeakForASeriesThatFailsToParse(t *testing.T) {
	var (
		start = time.Unix(10, 0)
		end   = time.Unix(30, 0)
		count = &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	)
	newSeries := func(lbs string, hash uint64, ts time.Time) iter.SampleIterator {
		return iter.NewSeriesIterator(logproto.Series{
			Labels:     lbs,
			Samples:    []logproto.Sample{{Timestamp: ts.UnixNano(), Value: 1}},
			StreamHash: hash,
		})
	}

	// A range longer than the step overlaps, so the iterator batches; a shorter one streams.
	for name, kind := range map[string]struct {
		selRange time.Duration
		firstTS  time.Time
		secondTS time.Time
		wantType RangeVectorIterator
	}{
		"batch":  {selRange: 10 * time.Second, firstTS: start.Add(time.Second), secondTS: start.Add(2 * time.Second), wantType: &batchRangeVectorIterator{}},
		"stream": {selRange: 2 * time.Second, firstTS: start.Add(-time.Second), secondTS: start.Add(-500 * time.Millisecond), wantType: &streamRangeVectorIterator{}},
	} {
		for caseName, tc := range map[string]struct {
			badFirst bool
			wantPeak int64
		}{
			"as the first series":  {badFirst: true, wantPeak: 0},
			"after a valid series": {badFirst: false, wantPeak: 1},
		} {
			t.Run(name+"/"+caseName, func(t *testing.T) {
				series := []iter.SampleIterator{newSeries("not a label set", 2, kind.firstTS)}
				if !tc.badFirst {
					series = []iter.SampleIterator{
						newSeries(`{app="a"}`, 1, kind.firstTS),
						newSeries("not a label set", 2, kind.secondTS),
					}
				}

				counter := newIntermediateSeriesCounter(0)
				it := iter.NewPeekingSampleIterator(iter.NewTimestampFirstSortSampleIterator(series))
				rangeIt, err := newTimestampFirstRangeVectorIterator(it, count, kind.selRange.Nanoseconds(), (5 * time.Second).Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, iteratorLimits{counter: counter})
				require.NoError(t, err)
				require.IsType(t, kind.wantType, rangeIt)

				require.ErrorContains(t, drain(rangeIt), "failed to parse metric")
				require.Equal(t, tc.wantPeak, counter.Current())
				require.Equal(t, tc.wantPeak, counter.Peak())

				require.NoError(t, rangeIt.Close())
				require.Zero(t, counter.Current())
			})
		}
	}
}

func TestBatchRangeVectorIterator_ShouldReleaseItsSeriesOnClose(t *testing.T) {
	var (
		start = time.Unix(10, 0)
		end   = time.Unix(30, 0)
		count = &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	)
	counter := newIntermediateSeriesCounter(0)
	newIterator := func(n int) RangeVectorIterator {
		rangeIt, err := newTimestampFirstRangeVectorIterator(distinctSeriesIterator(n, start.Add(time.Second)), count, (10 * time.Second).Nanoseconds(), (5 * time.Second).Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, iteratorLimits{counter: counter})
		require.NoError(t, err)
		return rangeIt
	}

	first := newIterator(4)
	require.NoError(t, drain(first))
	require.Equal(t, int64(4), counter.Current())
	require.NoError(t, first.Close())
	require.Zero(t, counter.Current())

	second := newIterator(3)
	require.NoError(t, drain(second))
	require.NoError(t, second.Close())
	require.Zero(t, counter.Current())
	require.Equal(t, int64(4), counter.Peak(), "sequential iterators must not add up")

	// A repeated Close must not release what another iterator still holds.
	third := newIterator(2)
	require.NoError(t, drain(third))
	require.NoError(t, third.Close())
	other := newIterator(1)
	require.NoError(t, drain(other))
	_ = third.Close()
	require.Equal(t, int64(1), counter.Current())

	// Closing part way through must drop the buffered samples too, without disturbing the
	// vector the last At returned.
	partial := newIterator(2).(*batchRangeVectorIterator)
	require.True(t, partial.Next())
	require.True(t, partial.Next())
	_, vector := partial.At()
	require.NotEmpty(t, partial.window)
	require.NotNil(t, partial.at)
	require.NoError(t, partial.Close())
	require.Empty(t, partial.window)
	require.Nil(t, partial.at)
	require.Len(t, vector, 2)
	require.NotZero(t, vector.(SampleVector)[0].F)
	require.NoError(t, partial.Close())
}

func TestStreamRangeVectorIterator_ShouldNotReleaseAReservationItNeverMade(t *testing.T) {
	var (
		start = time.Unix(10, 0)
		end   = time.Unix(30, 0)
		count = &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	)
	it := iter.NewPeekingSampleIterator(iter.NewSeriesIterator(logproto.Series{
		Labels:     "not a label set",
		Samples:    []logproto.Sample{{Timestamp: start.Add(-time.Second).UnixNano(), Value: 1}},
		StreamHash: 1,
	}))

	counter := newIntermediateSeriesCounter(0)
	require.NoError(t, counter.Reserve(1))
	// A range shorter than the step does not overlap, so the iterator streams.
	rangeIt, err := newTimestampFirstRangeVectorIterator(it, count, (2 * time.Second).Nanoseconds(), (5 * time.Second).Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, iteratorLimits{counter: counter})
	require.NoError(t, err)
	require.IsType(t, &streamRangeVectorIterator{}, rangeIt)

	require.ErrorContains(t, drain(rangeIt), "failed to parse metric")
	require.NoError(t, rangeIt.Close())
	require.NoError(t, rangeIt.Close())
	require.Equal(t, int64(1), counter.Current(), "the reservation belongs to another iterator")
}

func TestStreamRangeVectorIterator_ShouldCountSeriesPerStep(t *testing.T) {
	const numSeries = 4
	var (
		start = time.Unix(10, 0)
		count = &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	)

	for name, tc := range map[string]struct {
		selRange time.Duration
		step     time.Duration
		end      time.Time
		it       func() iter.PeekingSampleIterator
		wantPeak int64
	}{
		"a stable series does not grow across steps": {
			selRange: 2 * time.Second, step: 5 * time.Second, end: time.Unix(30, 0),
			it: func() iter.PeekingSampleIterator {
				return repeatedSeriesIterator(numSeries, time.Unix(10, 0).Add(-time.Second), time.Unix(15, 0).Add(-time.Second), time.Unix(20, 0).Add(-time.Second), time.Unix(25, 0).Add(-time.Second))
			},
			wantPeak: numSeries,
		},
		"step greater than range": {
			selRange: time.Second, step: 10 * time.Second, end: time.Unix(30, 0),
			it: func() iter.PeekingSampleIterator {
				return repeatedSeriesIterator(numSeries, time.Unix(10, 0).Add(-500*time.Millisecond), time.Unix(20, 0).Add(-500*time.Millisecond))
			},
			wantPeak: numSeries,
		},
		"instant query": {
			selRange: 2 * time.Second, step: 0, end: start,
			it:       func() iter.PeekingSampleIterator { return distinctSeriesIterator(numSeries, start.Add(-time.Second)) },
			wantPeak: numSeries,
		},
	} {
		t.Run(name, func(t *testing.T) {
			counter := newIntermediateSeriesCounter(0)
			rangeIt, err := newTimestampFirstRangeVectorIterator(tc.it(), count, tc.selRange.Nanoseconds(), tc.step.Nanoseconds(), start.UnixNano(), tc.end.UnixNano(), 0, iteratorLimits{counter: counter})
			require.NoError(t, err)
			require.IsType(t, &streamRangeVectorIterator{}, rangeIt)

			for rangeIt.Next() {
				rangeIt.At()
				require.LessOrEqual(t, counter.Current(), int64(numSeries))
			}
			require.NoError(t, rangeIt.Error())
			require.Equal(t, tc.wantPeak, counter.Peak())

			require.NoError(t, rangeIt.Close())
			require.Zero(t, counter.Current())
		})
	}
}

func TestStreamRangeVectorIterator_ShouldReleaseTheStepBeforeTheNext(t *testing.T) {
	start := time.Unix(10, 0)
	count := &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	// 3 series in the first step, 1 in the second.
	series := []iter.SampleIterator{}
	for i, ts := range []time.Time{start.Add(-time.Second), start.Add(-time.Second), start.Add(-time.Second), start.Add(4 * time.Second)} {
		lbs := labels.FromStrings("app", "a", "id", fmt.Sprint(i))
		series = append(series, iter.NewSeriesIterator(logproto.Series{Labels: lbs.String(), StreamHash: labels.StableHash(lbs),
			Samples: []logproto.Sample{{Timestamp: ts.UnixNano(), Hash: uint64(i), Value: 1}}}))
	}
	it := iter.NewPeekingSampleIterator(iter.NewTimestampFirstSortSampleIterator(series))
	counter := newIntermediateSeriesCounter(0)
	rangeIt, err := newTimestampFirstRangeVectorIterator(it, count, (2 * time.Second).Nanoseconds(), (5 * time.Second).Nanoseconds(), start.UnixNano(), start.Add(5*time.Second).UnixNano(), 0, iteratorLimits{counter: counter})
	require.NoError(t, err)

	require.True(t, rangeIt.Next())
	require.Equal(t, int64(3), counter.Current())
	require.True(t, rangeIt.Next())
	require.Equal(t, int64(1), counter.Current())
	require.Equal(t, int64(3), counter.Peak())
}

func TestStreamRangeVectorIterator_ShouldNotRetainTheLabelsOfAReleasedStep(t *testing.T) {
	start := time.Unix(10, 0)
	count := &syntax.RangeAggregationExpr{Operation: syntax.OpRangeTypeCount}
	// 3 series in the first step, none in the second.
	series := []iter.SampleIterator{}
	for i := range 3 {
		lbs := labels.FromStrings("app", "a", "id", fmt.Sprint(i))
		series = append(series, iter.NewSeriesIterator(logproto.Series{Labels: lbs.String(), StreamHash: labels.StableHash(lbs),
			Samples: []logproto.Sample{{Timestamp: start.Add(-time.Second).UnixNano(), Hash: uint64(i), Value: 1}}}))
	}
	it := iter.NewPeekingSampleIterator(iter.NewTimestampFirstSortSampleIterator(series))
	counter := newIntermediateSeriesCounter(0)
	rangeIt, err := newTimestampFirstRangeVectorIterator(it, count, (2 * time.Second).Nanoseconds(), (5 * time.Second).Nanoseconds(), start.UnixNano(), start.Add(5*time.Second).UnixNano(), 0, iteratorLimits{counter: counter})
	require.NoError(t, err)
	streamIt, ok := rangeIt.(*streamRangeVectorIterator)
	require.True(t, ok)

	require.True(t, streamIt.Next())
	_, vector := streamIt.At()
	require.Len(t, vector, 3)
	held := streamIt.at

	require.True(t, streamIt.Next())
	require.Zero(t, counter.Current())
	for _, sample := range held {
		require.True(t, sample.Metric.IsEmpty(), "the iterator still holds the labels of a step it released")
	}
}

func TestEngine_ShouldReportTheIntermediateSeriesPeakInTheStatistics(t *testing.T) {
	const numSeries = 5
	var (
		start = time.Unix(60, 0)
		end   = time.Unix(120, 0)
	)

	for name, tc := range map[string]struct {
		maxSeries int
		wantErr   bool
	}{
		"success": {maxSeries: 100},
		"failure": {maxSeries: 2, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			eng := NewEngine(EngineOpts{}, NewMockQuerier(1, distinctStreams(numSeries, end)), &fakeLimits{maxSeries: tc.maxSeries, timeout: time.Minute}, log.NewNopLogger())
			params, err := NewLiteralParams(`count_over_time({app="a"}[1m])`, start, end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
			require.NoError(t, err)

			res, err := eng.Query(params).Exec(user.InjectOrgID(context.Background(), "fake"))

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Positive(t, res.Statistics.Summary.IntermediateSeriesPeak)
			require.LessOrEqual(t, res.Statistics.Summary.IntermediateSeriesPeak, int64(numSeries))
		})
	}
}

func TestEngine_ShouldFailAJobThatHoldsMoreThanTheIntermediateSeriesLimit(t *testing.T) {
	const numSeries = 5
	var (
		start = time.Unix(60, 0)
		end   = time.Unix(120, 0)
	)

	for name, tc := range map[string]struct {
		maxSeries             int
		maxIntermediateSeries int
		query                 string
		wantErr               bool
	}{
		"no limit": {
			maxSeries: numSeries,
			query:     `count_over_time({app="a"}[1m])`,
		},
		"under the limit": {
			maxSeries:             numSeries,
			maxIntermediateSeries: numSeries,
			query:                 `count_over_time({app="a"}[1m])`,
		},
		"over the limit": {
			maxIntermediateSeries: numSeries - 1,
			query:                 `count_over_time({app="a"}[1m])`,
			wantErr:               true,
		},
		"over the limit under an aggregation that keeps one series": {
			maxIntermediateSeries: numSeries - 1,
			query:                 `count(count_over_time({app="a"}[1m]))`,
			wantErr:               true,
		},
		"over the limit across the legs of a binary operation": {
			maxIntermediateSeries: numSeries + 1,
			query:                 `count(count_over_time({app="a"}[1m])) + count(count_over_time({app="a"}[1m]))`,
			wantErr:               true,
		},
		"under a limit raised to the series limit": {
			maxSeries:             100,
			maxIntermediateSeries: numSeries - 1,
			query:                 `count_over_time({app="a"}[1m])`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			limits := &fakeLimits{maxSeries: tc.maxSeries, maxIntermediateSeries: tc.maxIntermediateSeries, timeout: time.Minute}
			eng := NewEngine(EngineOpts{}, NewMockQuerier(1, distinctStreams(numSeries, end)), limits, log.NewNopLogger())
			params, err := NewLiteralParams(tc.query, start, end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
			require.NoError(t, err)

			_, err = eng.Query(params).Exec(user.InjectOrgID(context.Background(), "fake"))

			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, logqlerr.ErrLimit)
			require.ErrorContains(t, err, logqlerr.IntermediateSeriesLimitErrorPrefix)

			status, clientErr := server.ClientHTTPStatusAndError(err)
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, clientErr.Error(), logqlerr.IntermediateSeriesLimitErrorPrefix)
		})
	}
}

func TestEngine_ShouldFailALogsDrilldownRequestThatHoldsMoreThanTheIntermediateSeriesLimit(t *testing.T) {
	const limit = 3
	end := time.Unix(120, 0)

	limits := &fakeLimits{maxSeries: limit, maxIntermediateSeries: limit, timeout: time.Minute}
	eng := NewEngine(EngineOpts{}, NewMockQuerier(1, distinctStreams(10, end)), limits, log.NewNopLogger())
	params, err := NewLiteralParams(`count_over_time({app="a"}[1m])`, time.Unix(60, 0), end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
	require.NoError(t, err)
	ctx := httpreq.InjectQueryTags(user.InjectOrgID(context.Background(), "fake"), "Source=grafana-lokiexplore-app")

	res, err := eng.Query(params).Exec(ctx)

	require.ErrorIs(t, err, logqlerr.ErrLimit)
	require.ErrorContains(t, err, logqlerr.IntermediateSeriesLimitErrorPrefix)
	require.Empty(t, res.Warnings)
}

// crossings returns a counter that records every threshold it is called for, and the record.
func crossings(thresholds ...int) (*intermediateSeriesCounter, *[]int64) {
	var got []int64
	c := newIntermediateSeriesCounter(0).notifyOnCrossing(thresholds, func(threshold, _ int64) {
		got = append(got, threshold)
	})
	return c, &got
}

func TestIntermediateSeriesCounter_ShouldNotifyOnceForEachThresholdCrossed(t *testing.T) {
	c, got := crossings(10, 50, 100)

	for range 60 {
		require.NoError(t, c.Reserve(1))
	}

	require.Equal(t, []int64{10, 50}, *got)
}

func TestIntermediateSeriesCounter_ShouldNotNotifyUnderTheLowestThreshold(t *testing.T) {
	c, got := crossings(10, 50)

	require.NoError(t, c.Reserve(9))

	require.Empty(t, *got)
}

func TestIntermediateSeriesCounter_ShouldNotNotifyTwiceForChurnAroundAThreshold(t *testing.T) {
	c, got := crossings(10)

	for range 5 {
		require.NoError(t, c.Reserve(10))
		c.Release(10)
	}

	require.Equal(t, []int64{10}, *got)
}

func TestIntermediateSeriesCounter_ShouldNotifyOnceForADuplicatedThreshold(t *testing.T) {
	c, got := crossings(50, 10, 50, 10)

	require.NoError(t, c.Reserve(60))

	require.Equal(t, []int64{10, 50}, *got)
}

func TestIntermediateSeriesCounter_ShouldNotifyEveryThresholdOneReservationJumpsOver(t *testing.T) {
	c, got := crossings(50, 10)

	require.NoError(t, c.Reserve(60))

	require.Equal(t, []int64{10, 50}, *got)
}

func TestIntermediateSeriesCounter_ShouldNotifyOnceUnderConcurrentUse(t *testing.T) {
	var calls atomic.Int64
	c := newIntermediateSeriesCounter(0).notifyOnCrossing([]int{100}, func(_, _ int64) { calls.Add(1) })

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				if err := c.Reserve(1); err != nil {
					t.Error(err)
					return
				}
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(1), calls.Load())
}

func TestIntermediateSeriesCounter_ShouldNotifyEachThresholdOnceUnderConcurrentUseWithReleases(t *testing.T) {
	var (
		mtx sync.Mutex
		got []int64
	)
	thresholds := []int{10, 100, 1000, 3000}
	c := newIntermediateSeriesCounter(0).notifyOnCrossing(thresholds, func(threshold, _ int64) {
		mtx.Lock()
		defer mtx.Unlock()
		got = append(got, threshold)
	})

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				if err := c.Reserve(2); err != nil {
					t.Error(err)
					return
				}
				c.Release(1)
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(4000), c.Current())
	require.ElementsMatch(t, []int64{10, 100, 1000, 3000}, got)
}

func TestIntermediateSeriesCounter_ShouldNotNotifyForAReservationOverTheLimit(t *testing.T) {
	var got []int64
	c := newIntermediateSeriesCounter(5).notifyOnCrossing([]int{3, 10}, func(threshold, _ int64) {
		got = append(got, threshold)
	})

	require.NoError(t, c.Reserve(4))
	require.ErrorIs(t, c.Reserve(10), logqlerr.ErrLimit)

	require.Equal(t, []int64{3}, got)
	require.Equal(t, int64(4), c.Current())
	require.Equal(t, int64(4), c.Peak())
}

func TestEngineOpts_ShouldReadBreadcrumbThresholdsFromAFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		in      string
		want    []int
		wantErr bool
	}{
		"list":     {in: "10,50, 100", want: []int{10, 50, 100}},
		"empty":    {in: "", want: nil},
		"not int":  {in: "10,x", wantErr: true},
		"negative": {in: "10,-1", wantErr: true},
		"zero":     {in: "0", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var opts EngineOpts
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			opts.RegisterFlags(fs)
			require.NoError(t, fs.Parse([]string{"-intermediate-series-breadcrumbs=" + tc.in}))

			if tc.wantErr {
				require.Error(t, opts.Validate())
				require.Nil(t, newQueryOpts(opts).intermediateSeriesBreadcrumbs)
				return
			}
			require.NoError(t, opts.Validate())
			require.Equal(t, tc.want, newQueryOpts(opts).intermediateSeriesBreadcrumbs)
		})
	}
}

func TestEngineOpts_ShouldReadBreadcrumbThresholdsFromYAML(t *testing.T) {
	var opts EngineOpts
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	opts.RegisterFlags(fs)
	require.Equal(t, []int{10_000, 50_000, 100_000, 500_000}, newQueryOpts(opts).intermediateSeriesBreadcrumbs)

	require.NoError(t, yaml.Unmarshal([]byte("intermediate_series_breadcrumbs: \"5,7\"\n"), &opts))
	require.Equal(t, []int{5, 7}, newQueryOpts(opts).intermediateSeriesBreadcrumbs)

	require.Error(t, yaml.Unmarshal([]byte("intermediate_series_breadcrumbs: [5, 7]\n"), &opts))
}

func TestEngine_ShouldLogOneBreadcrumbForEachThresholdAJobCrosses(t *testing.T) {
	var (
		start      = time.Unix(60, 0)
		end        = time.Unix(120, 0)
		breadcrumb = regexp.MustCompile(`threshold=(\d+) intermediate_series=(\d+)`)
	)
	for name, tc := range map[string]struct {
		thresholds flagext.StringSliceCSV
		want       []int64
	}{
		"crosses two thresholds":  {thresholds: flagext.StringSliceCSV{"2", "4", "100"}, want: []int64{2, 4}},
		"under the lowest":        {thresholds: flagext.StringSliceCSV{"100"}, want: nil},
		"turned off with no list": {thresholds: nil, want: nil},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			eng := NewEngine(EngineOpts{IntermediateSeriesBreadcrumbs: tc.thresholds}, NewMockQuerier(1, distinctStreams(5, end)), NoLimits, log.NewLogfmtLogger(&buf))
			params, err := NewLiteralParams(`count(count_over_time({app="a"}[1m]))`, start, end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
			require.NoError(t, err)

			_, err = eng.Query(params).Exec(user.InjectOrgID(context.Background(), "fake"))
			require.NoError(t, err)

			var thresholds []int64
			for _, m := range breadcrumb.FindAllStringSubmatch(buf.String(), -1) {
				threshold, err := strconv.ParseInt(m[1], 10, 64)
				require.NoError(t, err)
				current, err := strconv.ParseInt(m[2], 10, 64)
				require.NoError(t, err)
				require.GreaterOrEqual(t, current, threshold, buf.String())
				thresholds = append(thresholds, threshold)
			}
			require.Equal(t, tc.want, thresholds, buf.String())
			if len(tc.want) > 0 {
				require.Contains(t, buf.String(), "tenant=fake")
				require.Contains(t, buf.String(), "count_over_time")
			}
		})
	}
}

func TestEngine_ShouldNotFailAJobThatCrossesAThresholdWithoutALogger(t *testing.T) {
	end := time.Unix(120, 0)
	eng := NewEngine(EngineOpts{IntermediateSeriesBreadcrumbs: flagext.StringSliceCSV{"2"}}, NewMockQuerier(1, distinctStreams(5, end)), NoLimits, nil)
	params, err := NewLiteralParams(`count(count_over_time({app="a"}[1m]))`, time.Unix(60, 0), end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
	require.NoError(t, err)

	_, err = eng.Query(params).Exec(user.InjectOrgID(context.Background(), "fake"))

	require.NoError(t, err)
}

func TestStreamFirstRangeVectorIterator_ShouldCountEachSeriesOnce(t *testing.T) {
	var (
		start         = time.Unix(10, 0)
		end           = time.Unix(30, 0)
		step          = 5 * time.Second
		countOverTime = mustRangeAggregation(t, `count_over_time({app="a"}[10s])`)
		byApp         = &syntax.Grouping{Groups: []string{"app"}}
	)

	for name, tc := range map[string]struct {
		it   iter.PeekingSampleIterator
		want int64
	}{
		"repeated series count once": {
			it:   repeatedSeriesIterator(3, start.Add(time.Second), start.Add(6*time.Second), start.Add(11*time.Second), start.Add(16*time.Second)),
			want: 3,
		},
		"churning series count each new one": {
			it:   distinctSeriesIterator(7, start.Add(time.Second)),
			want: 7,
		},
		"empty windows count nothing": {
			it:   iter.NewPeekingSampleIterator(iter.NoopSampleIterator),
			want: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			counter := newIntermediateSeriesCounter(0)
			ctx := withIntermediateSeriesCounter(t.Context(), counter)
			rangeIt, err := newStreamFirstRangeVectorIterator(ctx, tc.it, countOverTime, step.Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, byApp, 0, false)
			require.NoError(t, err)

			require.NoError(t, drain(rangeIt))
			require.Equal(t, tc.want, counter.Peak())
			require.Equal(t, tc.want, counter.Current(), "the stream-first iterator holds every series until Close")

			require.NoError(t, rangeIt.Close())
			require.Zero(t, counter.Current())
		})
	}
}

func TestStreamFirstRangeVectorIterator_ShouldNotCountASeriesItDoesNotHold(t *testing.T) {
	var (
		foo           = `{app="foo"}`
		bar           = `{app="bar"}`
		sec           = func(s int64) int64 { return s * int64(time.Second) }
		countOverTime = mustRangeAggregation(t, `count_over_time({app="foo"}[10s])`)
		byApp         = &syntax.Grouping{Groups: []string{"app"}}
		drilldown     = func(ctx context.Context) context.Context {
			return httpreq.InjectQueryTags(ctx, "Source=grafana-lokiexplore-app")
		}
	)

	for name, tc := range map[string]struct {
		input     []labeledSample
		ctx       func(context.Context) context.Context
		maxSeries int
		wantErr   bool
	}{
		"labels that fail to parse": {
			input:   []labeledSample{{foo, sec(4)}, {`{app=`, sec(5)}},
			wantErr: true,
		},
		"a series that carries an error label": {
			input:   []labeledSample{{foo, sec(4)}, {`{__error__="JSONParserErr", app="bar"}`, sec(5)}},
			wantErr: true,
		},
		"a series over the series limit": {
			input:     []labeledSample{{foo, sec(4)}, {bar, sec(5)}},
			maxSeries: 1,
			wantErr:   true,
		},
		"a series the series limit drops in a Logs Drilldown request": {
			input:     []labeledSample{{foo, sec(4)}, {bar, sec(5)}},
			ctx:       drilldown,
			maxSeries: 1,
		},
		"a series without samples in any window": {
			input: []labeledSample{{bar, sec(50)}, {foo, sec(5)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			counter := newIntermediateSeriesCounter(0)
			_, ctx := metadata.NewContext(withIntermediateSeriesCounter(t.Context(), counter))
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			rangeIt, err := newStreamFirstRangeVectorIterator(ctx, newLabeledSampleIterator(tc.input), countOverTime, 0, sec(10), sec(10), 0, byApp, tc.maxSeries, false)
			require.NoError(t, err)

			if tc.wantErr {
				require.Error(t, drain(rangeIt))
			} else {
				require.NoError(t, drain(rangeIt))
			}
			require.Equal(t, int64(1), counter.Current())
			require.Equal(t, int64(1), counter.Peak())

			require.NoError(t, rangeIt.Close())
			require.Zero(t, counter.Current())
		})
	}
}

func TestStreamFirstRangeVectorIterator_ShouldFailWhenASeriesTakesTheCounterOverItsLimit(t *testing.T) {
	sec := func(s int64) int64 { return s * int64(time.Second) }
	input := []labeledSample{{`{app="foo"}`, sec(4)}, {`{app="bar"}`, sec(5)}}

	counter := newIntermediateSeriesCounter(1)
	ctx := withIntermediateSeriesCounter(t.Context(), counter)
	rangeIt, err := newStreamFirstRangeVectorIterator(ctx, newLabeledSampleIterator(input), mustRangeAggregation(t, `count_over_time({app="foo"}[10s])`), 0, sec(10), sec(10), 0, &syntax.Grouping{}, 0, false)
	require.NoError(t, err)

	require.ErrorIs(t, drain(rangeIt), logqlerr.ErrLimit)
	require.Equal(t, int64(1), counter.Current())

	require.NoError(t, rangeIt.Close())
	require.Zero(t, counter.Current())
}

func TestStreamFirstRangeVectorIterator_ShouldReleaseItsSeriesOnClose(t *testing.T) {
	var (
		start         = time.Unix(10, 0)
		end           = time.Unix(30, 0)
		countOverTime = mustRangeAggregation(t, `count_over_time({app="a"}[10s])`)
	)
	counter := newIntermediateSeriesCounter(0)
	ctx := withIntermediateSeriesCounter(t.Context(), counter)
	newIterator := func(n int) RangeVectorIterator {
		rangeIt, err := newStreamFirstRangeVectorIterator(ctx, distinctSeriesIterator(n, start.Add(time.Second)), countOverTime, (5 * time.Second).Nanoseconds(), start.UnixNano(), end.UnixNano(), 0, &syntax.Grouping{}, 0, false)
		require.NoError(t, err)
		return rangeIt
	}

	first := newIterator(4)
	require.NoError(t, drain(first))
	require.Equal(t, int64(4), counter.Current())
	require.NoError(t, first.Close())
	require.Zero(t, counter.Current())

	second := newIterator(3)
	require.NoError(t, drain(second))
	require.NoError(t, second.Close())
	require.Zero(t, counter.Current())
	require.Equal(t, int64(4), counter.Peak(), "sequential iterators must not add up")

	// A repeated Close must not release what another iterator still holds.
	third := newIterator(2)
	require.NoError(t, drain(third))
	require.NoError(t, third.Close())
	other := newIterator(1)
	require.NoError(t, drain(other))
	_ = third.Close()
	require.Equal(t, int64(1), counter.Current())
}

func TestDefaultEvaluator_ShouldCountStreamFirstSeriesAgainstTheCounterOfTheContext(t *testing.T) {
	const numSeries = 3
	var (
		start = time.Unix(60, 0)
		end   = time.Unix(120, 0)
	)
	expr, err := syntax.ParseSampleExpr(`sum(count_over_time({app="a"}[1m]))`)
	require.NoError(t, err)
	params, err := NewLiteralParams(expr.String(), start, end, 30*time.Second, 0, logproto.FORWARD, 1000, nil, nil)
	require.NoError(t, err)

	series := make([]logproto.Series, 0, numSeries)
	for i := range numSeries {
		lbs := labels.FromStrings("app", "a", "id", fmt.Sprint(i))
		series = append(series, logproto.Series{
			Labels:     lbs.String(),
			Samples:    []logproto.Sample{{Timestamp: time.Unix(90, 0).UnixNano(), Value: 1}},
			StreamHash: labels.StableHash(lbs),
		})
	}
	querier := &seriesQuerier{series: series}
	limits := tenantStreamFirstLimits{enabled: map[string]bool{"a": true}}

	counter := newIntermediateSeriesCounter(0)
	ctx := withIntermediateSeriesCounter(contextForTenant(t, "a"), counter)
	ev := NewDefaultEvaluator(querier, 0, 0, limits)
	stepEv, err := ev.NewStepEvaluator(ctx, ev, expr, params, RootContext(expr, 0))
	require.NoError(t, err)
	for {
		if next, _, _ := stepEv.Next(); !next {
			break
		}
	}
	require.NoError(t, stepEv.Error())
	require.Equal(t, logproto.SAMPLE_ORDER_BY_STREAM, querier.sampleParams.Order)
	require.Equal(t, int64(numSeries), counter.Peak())

	require.NoError(t, stepEv.Close())
	require.Zero(t, counter.Current())
}
