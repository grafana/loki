package logql

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
)

// TestMergeLastOverTimeStepEvaluator_DisjointShardSeries reproduces incident 6459:
// shard-local row positions must not identify series with different labels.
func TestMergeLastOverTimeStepEvaluator_DisjointShardSeries(t *testing.T) {
	const wantTS int64 = 1_767_269_100_000 // 2026-01-01 12:05:00 UTC in Unix milliseconds.
	at := time.Date(2026, time.January, 1, 12, 5, 0, 0, time.UTC)
	params, err := NewLiteralParams(
		`last_over_time({db=~".+"} | logfmt | unwrap value [5m])`,
		at, at, 0, 0, logproto.FORWARD, 0, nil, nil,
	)
	require.NoError(t, err)

	dbA := labels.FromStrings("db", "a")
	dbB := labels.FromStrings("db", "b")
	// Both shards have a single series at row 0, but the series are disjoint.
	shards := []promql.Matrix{
		{
			{
				Metric: dbA,
				Floats: []promql.FPoint{{T: at.Add(-4 * time.Minute).UnixMilli(), F: 1}}, // 12:01 UTC
			},
		},
		{
			{
				Metric: dbB,
				Floats: []promql.FPoint{{T: at.Add(-time.Minute).UnixMilli(), F: 2}}, // 12:04 UTC
			},
		},
	}
	ev := NewMergeLastOverTimeStepEvaluator(params, shards, 0, 5*time.Minute)
	t.Cleanup(func() { require.NoError(t, ev.Close()) })

	ok, ts, result := ev.Next()
	require.True(t, ok)
	require.NoError(t, ev.Error())
	require.Equal(t, wantTS, ts)

	values := make(map[string]float64)
	for _, sample := range result.SampleVector() {
		series := sample.Metric.String()
		require.Equal(t, wantTS, sample.T, "sample timestamp for %s", series)
		require.NotContains(t, values, series, "duplicate series %s", series)
		values[series] = sample.F
	}
	require.Equal(t, map[string]float64{
		dbA.String(): 1,
		dbB.String(): 2,
	}, values)
}
