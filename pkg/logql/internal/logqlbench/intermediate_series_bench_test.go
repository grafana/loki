package logqlbench

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
)

// selectorLowLines is the number of lines selectorLow matches. Each one is its own series in the
// high-cardinality shapes.
const selectorLowLines = numStreams / labelSubsetPeriod * linesPerStream

// BenchmarkIntermediateSeriesLimit compares the high-cardinality shapes with the intermediate
// series limit off and on. A sum shape, which holds one series, is the control.
func BenchmarkIntermediateSeriesLimit(b *testing.B) {
	// One core, for the same reason as in BenchmarkLogQLMetricQueries.
	runtime.GOMAXPROCS(1)

	dir, err := ensureFixtures(b)
	require.NoError(b, err)
	store, err := newBenchChunkStore(b, dir, &instrumentation{})
	require.NoError(b, err)

	type benchCase struct {
		query    benchQuery
		wantPeak int64
	}
	cases := []benchCase{{
		query:    benchQuery{expr: fmt.Sprintf("sum(count_over_time(%s[5m]))", selectorLow), description: "low intermediate, low output"},
		wantPeak: 1,
	}}
	for _, query := range highCardinalityQueries() {
		cases = append(cases, benchCase{query: query, wantPeak: selectorLowLines})
	}

	limits := []struct {
		name  string
		limit int
	}{
		{name: "off", limit: 0},
		// The engine raises the limit to max_query_series, which benchLimits sets to this value.
		// No shape reaches it.
		{name: "on", limit: math.MaxInt32},
	}

	for _, tc := range cases {
		params, err := logql.NewLiteralParams(tc.query.expr, fixtureStart, fixtureEnd, 5*time.Minute, 0, logproto.FORWARD, 0, nil, nil)
		require.NoError(b, err)

		b.Run("query="+tc.query.name(), func(b *testing.B) {
			for _, limit := range limits {
				b.Run("limit="+limit.name, func(b *testing.B) {
					engine := newBenchEngine(store, benchLimits{maxIntermediateSeries: limit.limit})
					runQuery(b, engine, params) // Warm up.

					b.ReportAllocs()
					var peak int64
					for b.Loop() {
						peak = max(peak, runQuery(b, engine, params).Statistics.Summary.IntermediateSeriesPeak)
					}

					// Not checked with the limit off, so that those cases also pass on a build with
					// the counter calls removed, which reports 0.
					if limit.limit > 0 {
						require.Equal(b, tc.wantPeak, peak, "the shape no longer holds the series it is meant to")
					}
					b.ReportMetric(float64(peak), "intermediate_series_peak")
				})
			}
		})
	}
}
