package logql

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"
)

// The shards of a grouped first/last_over_time() query hold different streams, so each of them can
// return a different set of series. The merge must match the series by labels.
func TestMergeFirstLastOverTimeStepEvaluator_ShouldMatchSeriesByLabels(t *testing.T) {
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }
	point := func(seconds int64, value float64) promql.FPoint {
		return promql.FPoint{T: at(seconds).UnixMilli(), F: value}
	}
	series := func(pod string, points ...promql.FPoint) promql.Series {
		return promql.Series{Metric: labels.FromStrings("pod", pod), Floats: points}
	}

	// instant evaluates one step at 60s, and ranged evaluates the steps at 60s, 120s, and 180s.
	instant := LiteralParams{start: at(60), end: at(60)}
	ranged := LiteralParams{start: at(60), end: at(180), step: time.Minute}

	tests := map[string]struct {
		params Params
		// shards returns new matrices on each call, because the evaluator consumes them.
		shards        func() []promql.Matrix
		expectedFirst []map[string]float64
		expectedLast  []map[string]float64
	}{
		"instant query, shards with no series in common": {
			params: instant,
			shards: func() []promql.Matrix {
				return []promql.Matrix{
					{series("a", point(10, 1))},
					{series("b", point(40, 2))},
				}
			},
			expectedFirst: []map[string]float64{{"a": 1, "b": 2}},
			expectedLast:  []map[string]float64{{"a": 1, "b": 2}},
		},
		"instant query, shards with one series in common": {
			params: instant,
			shards: func() []promql.Matrix {
				return []promql.Matrix{
					{series("b", point(40, 1))},
					{series("a", point(10, 2)), series("b", point(20, 3)), series("c", point(30, 4))},
				}
			},
			expectedFirst: []map[string]float64{{"a": 2, "b": 3, "c": 4}},
			expectedLast:  []map[string]float64{{"a": 2, "b": 1, "c": 4}},
		},
		// Neither sample is more correct than the other. The merge keeps the one from the first shard.
		"instant query, shards with the same series at the same timestamp": {
			params: instant,
			shards: func() []promql.Matrix {
				return []promql.Matrix{
					{series("a", point(10, 1))},
					{series("a", point(10, 2))},
				}
			},
			expectedFirst: []map[string]float64{{"a": 1}},
			expectedLast:  []map[string]float64{{"a": 1}},
		},
		"range query, shards with the same series but a gap in the first two steps of one shard": {
			params: ranged,
			shards: func() []promql.Matrix {
				return []promql.Matrix{
					{series("a", point(170, 1)), series("b", point(30, 2), point(100, 3), point(160, 4))},
					{series("a", point(20, 5), point(90, 6), point(150, 7)), series("b", point(15, 8), point(110, 9), point(140, 10))},
				}
			},
			expectedFirst: []map[string]float64{{"a": 5, "b": 8}, {"a": 6, "b": 3}, {"a": 7, "b": 10}},
			expectedLast:  []map[string]float64{{"a": 5, "b": 2}, {"a": 6, "b": 9}, {"a": 1, "b": 4}},
		},
	}

	// evaluate reads a fixed number of steps, because the evaluator never ends for an instant query.
	evaluate := func(t *testing.T, ev StepEvaluator, numSteps int) []map[string]float64 {
		steps := make([]map[string]float64, 0, numSteps)
		for range numSteps {
			ok, ts, res := ev.Next()
			require.True(t, ok)
			step := map[string]float64{}
			for _, sample := range res.SampleVector() {
				pod := sample.Metric.Get("pod")
				require.NotContains(t, step, pod, "the step has a duplicate series")
				require.Equal(t, ts, sample.T)
				step[pod] = sample.F
			}
			steps = append(steps, step)
		}
		require.NoError(t, ev.Error())
		return steps
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Run("first_over_time", func(t *testing.T) {
				ev := NewMergeFirstOverTimeStepEvaluator(tc.params, tc.shards(), 0, time.Minute)
				require.Equal(t, tc.expectedFirst, evaluate(t, ev, len(tc.expectedFirst)))
			})
			t.Run("last_over_time", func(t *testing.T) {
				ev := NewMergeLastOverTimeStepEvaluator(tc.params, tc.shards(), 0, time.Minute)
				require.Equal(t, tc.expectedLast, evaluate(t, ev, len(tc.expectedLast)))
			})
		})
	}
}
