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

// BenchmarkIntermediateSeriesLimit measures what the limit on intermediate series costs a query
// that stays under it. Compare limit=on with limit=off.
//
// The counter behind the limit also runs with the limit off, to report the peak. To measure the
// cost of the counter, compare limit=off with the same cases on a build that does not create it,
// reserve or release series with it, or record its peak.
//
// The high-cardinality shapes use the batch iterator, which reserves each series once. The
// streaming cases reserve a series again at every step that it has samples in. A sum, which holds
// one series, is the control.
//
// A limit=on case fails if the query does not hold the number of series it is meant to.
func BenchmarkIntermediateSeriesLimit(b *testing.B) {
	// One core, for the same reason as in BenchmarkLogQLMetricQueries.
	runtime.GOMAXPROCS(1)

	dir, err := ensureFixtures(b)
	require.NoError(b, err)
	store, err := newBenchChunkStore(b, dir, &instrumentation{})
	require.NoError(b, err)

	type benchCase struct {
		query    benchQuery
		step     time.Duration
		wantPeak int64
	}
	// The engine picks the streaming iterator when the step is larger than the range.
	const batchStep, streamingStep = 5 * time.Minute, 6 * time.Minute
	cases := []benchCase{
		{
			query:    benchQuery{expr: fmt.Sprintf("sum(count_over_time(%s[5m]))", selectorLow), description: "low intermediate, low output"},
			step:     batchStep,
			wantPeak: 1,
		},
		{
			query:    benchQuery{expr: fmt.Sprintf("count(count_over_time(%s[5m]))", selectorLow), description: "high intermediate, low output, streaming, new series at every step"},
			step:     streamingStep,
			wantPeak: 720,
		},
		{
			query:    benchQuery{expr: fmt.Sprintf("count(count_over_time(%s | drop trace_id, span_id [5m]))", selectorMedium), description: "high intermediate, low output, streaming, same series at every step"},
			step:     streamingStep,
			wantPeak: 4720,
		},
	}
	for _, query := range highCardinalityQueries() {
		cases = append(cases, benchCase{query: query, step: batchStep, wantPeak: selectorLowLines})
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
		params, err := logql.NewLiteralParams(tc.query.expr, fixtureStart, fixtureEnd, tc.step, 0, logproto.FORWARD, 0, nil, nil)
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

					// Not checked with the limit off, so that those cases also pass on a build without
					// the counter, which reports 0.
					if limit.limit > 0 {
						require.Equal(b, tc.wantPeak, peak, "the query does not hold the series it is meant to")
					}
					b.ReportMetric(float64(peak), "intermediate_series_peak")
				})
			}
		})
	}
}
