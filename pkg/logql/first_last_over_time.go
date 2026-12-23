package logql

import (
	"math"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"

	"github.com/grafana/loki/v3/pkg/iter"
)

// newFirstWithTimestampIterator returns an iterator the returns the first value
// of a windowed aggregation.
func newFirstWithTimestampIterator(
	it iter.PeekingSampleIterator,
	selRange, step, start, end, offset int64,
	limits iteratorLimits,
) RangeVectorIterator {
	inner := newBatchRangeVectorIterator(it, selRange, step, start, end, offset, limits)
	return &firstWithTimestampBatchRangeVectorIterator{
		batchRangeVectorIterator: inner,
	}
}

type firstWithTimestampBatchRangeVectorIterator struct {
	*batchRangeVectorIterator
	at []promql.Sample
}

// At aggregates the underlying window by picking the first sample with its
// timestamp.
func (r *firstWithTimestampBatchRangeVectorIterator) At() (int64, StepResult) {
	if r.at == nil {
		r.at = make([]promql.Sample, 0, len(r.window))
	}
	r.at = r.at[:0]
	// convert ts from nano to milli seconds as the iterator work with nanoseconds
	ts := (r.current + r.offset) / 1e+6
	for _, series := range r.window {
		s := r.agg(series.Floats)
		r.at = append(r.at, promql.Sample{
			F:      s.F,
			T:      sampleTimestampToMillis(s.T),
			Metric: series.Metric,
		})
	}
	return ts, SampleVector(r.at)
}

// agg returns the first sample with its timestamp. The input is assumed to be
// in order.
func (r *firstWithTimestampBatchRangeVectorIterator) agg(samples []promql.FPoint) promql.FPoint {
	if len(samples) == 0 {
		return promql.FPoint{F: math.NaN(), T: 0}
	}
	return samples[0]
}

func newLastWithTimestampIterator(
	it iter.PeekingSampleIterator,
	selRange, step, start, end, offset int64,
	limits iteratorLimits,
) RangeVectorIterator {
	inner := newBatchRangeVectorIterator(it, selRange, step, start, end, offset, limits)
	return &lastWithTimestampBatchRangeVectorIterator{
		batchRangeVectorIterator: inner,
	}
}

// lastWithTimestampBatchRangeVectorIterator returns an iterator that returns the
// last point in a windowed aggregation.
type lastWithTimestampBatchRangeVectorIterator struct {
	*batchRangeVectorIterator
	at []promql.Sample
}

// At aggregates the underlying window by picking the last sample with its
// timestamp.
func (r *lastWithTimestampBatchRangeVectorIterator) At() (int64, StepResult) {
	if r.at == nil {
		r.at = make([]promql.Sample, 0, len(r.window))
	}
	r.at = r.at[:0]
	// convert ts from nano to milli seconds as the iterator work with nanoseconds
	ts := (r.current + r.offset) / 1e+6
	for _, series := range r.window {
		s := r.agg(series.Floats)
		r.at = append(r.at, promql.Sample{
			F:      s.F,
			T:      sampleTimestampToMillis(s.T),
			Metric: series.Metric,
		})
	}
	return ts, SampleVector(r.at)
}

// agg returns the last sample with its timestamp. The input is assumed to be
// in order.
func (r *lastWithTimestampBatchRangeVectorIterator) agg(samples []promql.FPoint) promql.FPoint {
	if len(samples) == 0 {
		return promql.FPoint{F: math.NaN(), T: 0}
	}
	return samples[len(samples)-1]
}

// mergeOverTimeStepEvaluator merges the first or last samples that the shards picked. The shards
// hold different streams, so each of them can return a different set of series, and more than one
// shard can return the same series.
type mergeOverTimeStepEvaluator struct {
	start, end, ts time.Time
	step           time.Duration
	matrices       []promql.Matrix
	// replaces returns true if a sample at timestamp candidate replaces the one at timestamp current.
	replaces func(candidate, current int64) bool
	// groups maps the labels hash of a series to its index in the vector of the current step.
	groups        map[uint64]int
	offset        time.Duration
	rangeInterval time.Duration
}

func newMergeOverTimeStepEvaluator(
	params Params,
	m []promql.Matrix,
	offset, rangeInterval time.Duration,
	replaces func(candidate, current int64) bool,
) StepEvaluator {
	if len(m) == 0 {
		return EmptyEvaluator[SampleVector]{}
	}

	var (
		start = params.Start()
		end   = params.End()
		step  = params.Step()
	)

	return &mergeOverTimeStepEvaluator{
		start:         start,
		end:           end,
		ts:            start.Add(-step), // will be corrected on first Next() call
		step:          step,
		matrices:      m,
		replaces:      replaces,
		groups:        map[uint64]int{},
		offset:        offset,
		rangeInterval: rangeInterval,
	}
}

// Next returns the first or last element within one step of each matrix.
func (e *mergeOverTimeStepEvaluator) Next() (bool, int64, StepResult) {
	vec := promql.Vector{}

	e.ts = e.ts.Add(e.step)
	if e.ts.After(e.end) {
		return false, 0, nil
	}
	ts := e.ts.UnixNano() / int64(time.Millisecond)

	groups := e.groups
	clear(groups)

	for i, m := range e.matrices {
		for j, series := range m {
			if len(series.Floats) == 0 || !e.inRange(series.Floats[0].T, ts) {
				continue
			}

			candidate := series.Floats[0]
			hash := labels.StableHash(series.Metric)
			if idx, ok := groups[hash]; !ok {
				groups[hash] = len(vec)
				vec = append(vec, promql.Sample{Metric: series.Metric, T: candidate.T, F: candidate.F})
			} else if e.replaces(candidate.T, vec[idx].T) {
				vec[idx].T = candidate.T
				vec[idx].F = candidate.F
			}
			e.pop(i, j)
		}
	}

	// Align vector timestamps with step
	for i := range vec {
		vec[i].T = ts
	}

	return true, ts, SampleVector(vec)
}

// pop drops the float of the s'th series in the r'th matrix.
func (e *mergeOverTimeStepEvaluator) pop(r, s int) {
	if len(e.matrices[r][s].Floats) <= 1 {
		e.matrices[r][s].Floats = nil
		return
	}
	e.matrices[r][s].Floats = e.matrices[r][s].Floats[1:]
}

// inRange returns true if sampleTimestamp, the timestamp of the sample a shard picked as its
// first/last candidate, falls inside the aggregation window ending at stepTimestamp.
func (e *mergeOverTimeStepEvaluator) inRange(sampleTimestamp, stepTimestamp int64) bool {
	// The window is shifted back by the offset. Work in nanoseconds because truncating a
	// sub-millisecond offset to milliseconds moves the lower bound and drops the sample on it.
	windowEnd := stepTimestamp*int64(time.Millisecond) - e.offset.Nanoseconds()

	// An instant query has a single output step, so a candidate a shard returns has no other
	// step to be confused with. The shard already restricted it to the right window, so there
	// is nothing left to check here.
	if e.step.Milliseconds() == 0 {
		return true
	}

	// Compare against the range vector's own interval, not the step. The step would silently
	// drop series from grouped, sharded first/last_over_time range queries whenever the interval
	// is wider.
	//
	// The interval is half-open: the lower bound is exclusive, the upper bound is inclusive.
	windowStart := windowEnd - e.rangeInterval.Nanoseconds()
	return windowStart/int64(time.Millisecond) < sampleTimestamp && sampleTimestamp <= sampleTimestampToMillis(windowEnd)
}

func (*mergeOverTimeStepEvaluator) Close() error { return nil }

func (*mergeOverTimeStepEvaluator) Error() error { return nil }

// NewMergeFirstOverTimeStepEvaluator returns an evaluator that merges the first samples of each series
// from the shards of a first_over_time() query.
func NewMergeFirstOverTimeStepEvaluator(params Params, m []promql.Matrix, offset, rangeInterval time.Duration) StepEvaluator {
	return newMergeOverTimeStepEvaluator(params, m, offset, rangeInterval, func(candidate, current int64) bool {
		return candidate < current
	})
}

// NewMergeLastOverTimeStepEvaluator returns an evaluator that merges the last samples of each series
// from the shards of a last_over_time() query.
func NewMergeLastOverTimeStepEvaluator(params Params, m []promql.Matrix, offset, rangeInterval time.Duration) StepEvaluator {
	return newMergeOverTimeStepEvaluator(params, m, offset, rangeInterval, func(candidate, current int64) bool {
		return candidate > current
	})
}

// sampleTimestampToMillis converts a sample's nanosecond timestamp to milliseconds, rounding up.
//
// Truncating down instead could shift the timestamp into the previous millisecond, making the
// sharded merge (mergeOverTimeStepEvaluator) attribute the sample to the wrong output step.
func sampleTimestampToMillis(sampleTimestamp int64) int64 {
	const millis = int64(time.Millisecond)
	return (sampleTimestamp + millis - 1) / millis
}
