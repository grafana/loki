package logql

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/promql"
	promql_parser "github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/util/server"
)

func histogramRunQuery(t *testing.T, streams []logproto.Stream, query string, start, end time.Time, step time.Duration) (promql_parser.Value, error) {
	t.Helper()
	return histogramRunQueryAt(t, EngineOpts{EnableHistograms: true}, streams, query, start, end, step)
}

// histogramRunQueryWith runs an instant query at 60s with the given options, and returns its vector.
func histogramRunQueryWith(t *testing.T, opts EngineOpts, streams []logproto.Stream, query string) (promql.Vector, error) {
	t.Helper()
	res, err := histogramRunQueryAt(t, opts, streams, query, time.Unix(60, 0), time.Unix(60, 0), 0)
	if err != nil {
		return nil, err
	}
	vec, ok := res.(promql.Vector)
	require.True(t, ok, "%T", res)
	return vec, nil
}

func histogramRunQueryAt(t *testing.T, opts EngineOpts, streams []logproto.Stream, query string, start, end time.Time, step time.Duration) (promql_parser.Value, error) {
	t.Helper()
	eng := NewEngine(opts, NewMockQuerier(0, streams), NoLimits, log.NewNopLogger())
	params, err := NewLiteralParams(query, start, end, step, 0, logproto.FORWARD, 1000, nil, nil)
	require.NoError(t, err)
	res, err := eng.Query(params).Exec(user.InjectOrgID(context.Background(), "fake"))
	if err != nil {
		return nil, err
	}
	return res.Data, nil
}

func histogramInstant(t *testing.T, streams []logproto.Stream, query string) map[string]float64 {
	t.Helper()
	res, err := histogramRunQuery(t, streams, query, time.Unix(60, 0), time.Unix(60, 0), 0)
	require.NoError(t, err, query)
	vec, ok := res.(promql.Vector)
	require.True(t, ok, "%s returned a %T", query, res)
	out := make(map[string]float64, len(vec))
	for _, s := range vec {
		require.Nil(t, s.H, "the result of a query is a float")
		out[s.Metric.String()] = s.F
	}
	return out
}

func histogramScalar(t *testing.T, streams []logproto.Stream, query string) float64 {
	t.Helper()
	got := histogramInstant(t, streams, query)
	require.Len(t, got, 1, query)
	for _, v := range got {
		return v
	}
	return math.NaN()
}

// histogramSevenValues are the values of a stream. In the buckets 1, 2, 4 and 8 they are:
//
//	(-Inf, 1]: 0.5
//	(1, 2]:    1.5, 1.5
//	(2, 4]:    3
//	(4, 8]:    6, 6
//	(8, +Inf): 100
var histogramSevenValues = []logproto.Stream{
	histogramStream(`{app="a"}`,
		timedValue{time.Unix(10, 0), "0.5"}, timedValue{time.Unix(15, 0), "1.5"}, timedValue{time.Unix(20, 0), "1.5"},
		timedValue{time.Unix(25, 0), "3"}, timedValue{time.Unix(30, 0), "6"}, timedValue{time.Unix(35, 0), "6"}, timedValue{time.Unix(40, 0), "100"}),
}

const histogramCustomBuckets = `histogram_over_time(buckets(1, 2, 4, 8), {app="a"} | logfmt | unwrap duration [1m])`

func TestHistogramFuncs_countSumAvg(t *testing.T) {
	require.Equal(t, 7.0, histogramScalar(t, histogramSevenValues, `histogram_count(`+histogramCustomBuckets+`)`))
	require.InDelta(t, 118.5, histogramScalar(t, histogramSevenValues, `histogram_sum(`+histogramCustomBuckets+`)`), 1e-9)
	require.InDelta(t, 118.5/7, histogramScalar(t, histogramSevenValues, `histogram_avg(`+histogramCustomBuckets+`)`), 1e-9)

	const exponential = `histogram_over_time({app="a"} | logfmt | unwrap duration [1m])`
	require.Equal(t, 7.0, histogramScalar(t, histogramSevenValues, `histogram_count(`+exponential+`)`))
	require.InDelta(t, 118.5, histogramScalar(t, histogramSevenValues, `histogram_sum(`+exponential+`)`), 1e-9)
}

func TestHistogramFuncs_quantile(t *testing.T) {
	for _, tc := range []struct {
		q    float64
		want float64
		why  string
	}{
		{0.1, 0.7, "rank 0.7 is 70% of the way through the lowest bucket, which is taken as (0, 1] and contains one observation"},
		{0.5, 3.0, "rank 3.5 is halfway through the (2, 4] bucket, which contains one observation"},
		{0.6, 4.4, "rank 4.2 is a tenth of the way through the (4, 8] bucket, which contains two observations"},
		{0.9, 8, "rank 6.3 is past the 6 observations up to 8, so it is in the bucket above the last bound, and the result is that bound"},
		{1, 8, "rank 7 is the highest observation, which is in the bucket above the last bound, so the result is that bound"},
	} {
		t.Run(fmt.Sprint(tc.q), func(t *testing.T) {
			got := histogramScalar(t, histogramSevenValues, fmt.Sprintf(`histogram_quantile(%v, %s)`, tc.q, histogramCustomBuckets))
			require.InDelta(t, tc.want, got, 1e-9, tc.why)
		})
	}

	t.Run("a quantile out of range", func(t *testing.T) {
		require.True(t, math.IsInf(histogramScalar(t, histogramSevenValues, `histogram_quantile(-0.5, `+histogramCustomBuckets+`)`), -1))
		require.True(t, math.IsInf(histogramScalar(t, histogramSevenValues, `histogram_quantile(1.5, `+histogramCustomBuckets+`)`), 1))
	})
}

func TestHistogramFuncs_fraction(t *testing.T) {
	for _, tc := range []struct {
		lower, upper string
		want         float64
		why          string
	}{
		{"0", "2", 3.0 / 7, "0.5, 1.5 and 1.5, with the bound 2 on the edge of a bucket"},
		{"2", "8", 3.0 / 7, "3, 6 and 6"},
		{"1", "8", 5.0 / 7, "1.5, 1.5, 3, 6 and 6"},
		{"-Inf", "+Inf", 1, "everything, the bucket above the last bound included"},
		{"-Inf", "1", 1.0 / 7, "less than or equal to the first bound"},
		{"4", "4", 0, "an empty interval"},
		{"8", "2", 0, "an interval that ends before it starts"},
	} {
		t.Run(tc.lower+"_"+tc.upper, func(t *testing.T) {
			got := histogramScalar(t, histogramSevenValues, fmt.Sprintf(`histogram_fraction(%s, %s, %s)`, tc.lower, tc.upper, histogramCustomBuckets))
			require.InDelta(t, tc.want, got, 1e-9, tc.why)
		})
	}

	t.Run("a threshold on a bound is exact", func(t *testing.T) {
		got := histogramScalar(t, histogramSevenValues, `histogram_fraction(0, 2, `+histogramCustomBuckets+`)`)
		require.Equal(t, 3.0/7, got)
	})
}

func TestHistogramFuncs_quantiles(t *testing.T) {
	got := histogramInstant(t, histogramSevenValues, `histogram_quantiles(`+histogramCustomBuckets+`, "quantile", 0.1, 0.5, 0.9, 0.999)`)
	require.Len(t, got, 4)
	require.InDelta(t, 0.7, got[`{app="a", quantile="0.1"}`], 1e-9)
	require.InDelta(t, 3.0, got[`{app="a", quantile="0.5"}`], 1e-9)
	require.InDelta(t, 8.0, got[`{app="a", quantile="0.9"}`], 1e-9)
	require.InDelta(t, 8.0, got[`{app="a", quantile="0.999"}`], 1e-9)

	t.Run("the label has the name that was asked for", func(t *testing.T) {
		got := histogramInstant(t, histogramSevenValues, `histogram_quantiles(`+histogramCustomBuckets+`, "q", 0.5)`)
		require.Equal(t, map[string]float64{`{app="a", q="0.5"}`: 3}, got)
	})

	t.Run("the same values as histogram_quantile", func(t *testing.T) {
		for _, q := range []string{"0.1", "0.5", "0.9"} {
			single := histogramScalar(t, histogramSevenValues, `histogram_quantile(`+q+`, `+histogramCustomBuckets+`)`)
			many := histogramInstant(t, histogramSevenValues, `histogram_quantiles(`+histogramCustomBuckets+`, "quantile", `+q+`, 0.99)`)
			require.Equal(t, single, many[`{app="a", quantile="`+q+`"}`])
		}
	})
}

func requireSameFloats(t *testing.T, want, got map[string]float64) {
	t.Helper()
	require.Len(t, got, len(want))
	for lbs, w := range want {
		g, ok := got[lbs]
		require.True(t, ok, "series %s", lbs)
		if math.IsNaN(w) {
			require.True(t, math.IsNaN(g), "series %s is %v", lbs, g)
			continue
		}
		require.Equal(t, w, g, "series %s", lbs)
	}
}

func TestHistogramFuncs_nonFiniteValues(t *testing.T) {
	stream := func(lbs string, values ...string) logproto.Stream {
		var timed []timedValue
		for i, v := range values {
			timed = append(timed, timedValue{time.Unix(int64(10*(i+1)), 0), v})
		}
		return histogramStream(lbs, timed...)
	}
	streams := []logproto.Stream{
		stream(`{app="nan"}`, "1", "NaN", "3"),
		stream(`{app="inf"}`, "1", "2", "+Inf"),
		stream(`{app="neg"}`, "-Inf", "1", "2"),
		stream(`{app="both"}`, "+Inf", "-Inf"), // the sum is NaN, and the count is the total of the buckets
		stream(`{app="only a NaN"}`, "NaN"),
	}
	const rng = `{app=~".+"} | logfmt | unwrap duration [1m]`

	// What the functions have to return, from the lines above. Each line is a value, so the count is the number of
	// lines. The sum follows the IEEE rules. The average is the sum over the count, which is not zero, so it is
	// the same as sum when that is NaN or infinite.
	wantCount := map[string]float64{`{app="nan"}`: 3, `{app="inf"}`: 3, `{app="neg"}`: 3, `{app="both"}`: 2, `{app="only a NaN"}`: 1}
	wantSum := map[string]float64{
		`{app="nan"}`:        math.NaN(),
		`{app="inf"}`:        math.Inf(1),
		`{app="neg"}`:        math.Inf(-1),
		`{app="both"}`:       math.NaN(),
		`{app="only a NaN"}`: math.NaN(),
	}
	wantAvg := wantSum

	for name, buckets := range map[string]string{"exponential": "", "custom": "buckets(1, 2, 4), "} {
		t.Run(name, func(t *testing.T) {
			h := `histogram_over_time(` + buckets + rng + `) by (app)`

			for _, fn := range []struct {
				name   string
				want   map[string]float64
				sameAs string
			}{
				{"histogram_count", wantCount, `sum by (app) (count_over_time({app=~".+"} | logfmt [1m]))`},
				{"histogram_sum", wantSum, `sum by (app) (sum_over_time(` + rng + `))`},
				{"histogram_avg", wantAvg, `avg_over_time(` + rng + `) by (app)`},
			} {
				t.Run(fn.name, func(t *testing.T) {
					got := histogramInstant(t, streams, fn.name+`(`+h+`)`)
					requireSameFloats(t, fn.want, got)
					requireSameFloats(t, histogramInstant(t, streams, fn.sameAs), got)
				})
			}
		})
	}

	t.Run("a quantile can be infinite", func(t *testing.T) {
		const inf = `histogram_over_time({app="inf"} | logfmt | unwrap duration [1m])`
		const neg = `histogram_over_time({app="neg"} | logfmt | unwrap duration [1m])`
		require.True(t, math.IsInf(histogramScalar(t, streams, `histogram_quantile(1, `+inf+`)`), 1))
		require.True(t, math.IsInf(histogramScalar(t, streams, `histogram_quantile(0, `+neg+`)`), -1))
	})

	// A NaN is above every number, as it is for Prometheus: it is in the count and in no exponential bucket, so a
	// quantile that is below its share of the observations is the one of the numbers, and the others are NaN.
	t.Run("a quantile of a window that has a NaN", func(t *testing.T) {
		nan := []logproto.Stream{stream(`{app="a"}`, "1", "2", "NaN", "3")}
		const exponential = `histogram_over_time({app="a"} | logfmt | unwrap duration [1m])`
		inBucketOf := func(q float64, number float64) {
			t.Helper()
			// The bucket i of schema 3 is above 2^((i-1)/8) up to 2^(i/8), including that bound.
			i := math.Ceil(math.Log2(number) * 8)
			got := histogramScalar(t, nan, fmt.Sprintf(`histogram_quantile(%v, %s)`, q, exponential))
			require.Greater(t, got, math.Exp2((i-1)/8), "q=%v", q)
			require.LessOrEqual(t, got, math.Exp2(i/8), "q=%v", q)
		}
		// Three of the four observations are numbers.
		inBucketOf(0.25, 1)
		inBucketOf(0.5, 2)
		inBucketOf(0.75, 3)
		for _, q := range []string{"0.76", "0.9", "1"} {
			require.True(t, math.IsNaN(histogramScalar(t, nan, `histogram_quantile(`+q+`, `+exponential+`)`)), "q=%s", q)
		}

		// A NaN is in the last custom bucket, which has no upper bound, so the median of 1, NaN and 3 is in the
		// bucket of 3: (2, 4].
		custom := []logproto.Stream{stream(`{app="a"}`, "1", "NaN", "3")}
		require.Equal(t, 3.0, histogramScalar(t, custom, `histogram_quantile(0.5, histogram_over_time(buckets(1, 2, 4), {app="a"} | logfmt | unwrap duration [1m]))`))
	})

	t.Run("a window without a line has no series", func(t *testing.T) {
		require.Empty(t, histogramInstant(t, histogramSevenValues, `histogram_count(histogram_over_time({app="a"} | logfmt | unwrap duration [1m] offset 10m))`))
	})
}

func TestHistogramFuncs_quantileMatchesQuantileOverTime(t *testing.T) {
	const n = 20000
	// Pseudo random with a fixed seed gives the same values each run.
	r := rand.New(rand.NewSource(1))
	entries := make([]timedValue, 0, n)
	for i := range n {
		// A log-normal distribution, like a latency: from a millisecond to ten seconds.
		v := math.Exp(r.NormFloat64()*1.2 - 1)
		entries = append(entries, timedValue{time.Unix(0, 0).Add(time.Duration(i+1) * 2900 * time.Microsecond), strconv.FormatFloat(v, 'g', -1, 64)})
	}
	streams := []logproto.Stream{histogramStream(`{app="a"}`, entries...)}
	const rng = `{app="a"} | logfmt | unwrap duration [1m]`

	const pinned = 1e-9
	// The estimate is also close to the exact quantile. A quantile that is one bucket off is 9% off, so this
	// catches it.
	const tolerance = 0.05
	for _, tc := range []struct {
		q                string
		exact, estimated float64
	}{
		// exact is the quantile of the sorted values. estimated is the quatile of their histogram.
		// Both are calculated from the entries directly. If a seed, number of entries, or the formula changes
		// then those constants need to be recalculated.
		{"0.1", 0.0774534885589, 0.0777321468629},
		{"0.5", 0.369922852168, 0.370616291245},
		{"0.9", 1.77136570466, 1.77166402762},
		{"0.99", 6.43540675804, 6.41937318104},
	} {
		t.Run(tc.q, func(t *testing.T) {
			exact := histogramScalar(t, streams, `quantile_over_time(`+tc.q+`, `+rng+`)`)
			estimated := histogramScalar(t, streams, `histogram_quantile(`+tc.q+`, histogram_over_time(`+rng+`))`)
			require.InEpsilon(t, tc.exact, exact, pinned, "quantile_over_time")
			require.InEpsilon(t, tc.estimated, estimated, pinned, "histogram_quantile")
			require.InEpsilon(t, exact, estimated, tolerance, "exact %v, estimated %v", exact, estimated)
		})
	}
}

func TestHistogramFuncs_withTheRestOfTheQuery(t *testing.T) {
	streams := []logproto.Stream{
		histogramStream(`{app="a", pod="1"}`, timedValue{time.Unix(10, 0), "0.5"}, timedValue{time.Unix(20, 0), "1.5"}),
		histogramStream(`{app="a", pod="2"}`, timedValue{time.Unix(15, 0), "3"}, timedValue{time.Unix(25, 0), "6"}),
		histogramStream(`{app="b", pod="1"}`, timedValue{time.Unix(12, 0), "2"}),
	}
	const rng = `{app=~".+"} | logfmt | unwrap duration [1m]`

	t.Run("on the sum of the series of an app", func(t *testing.T) {
		got := histogramInstant(t, streams, `histogram_count(sum by (app) (histogram_over_time(`+rng+`)))`)
		require.Equal(t, map[string]float64{`{app="a"}`: 4, `{app="b"}`: 1}, got)
	})

	t.Run("the grouping can be in the range aggregation", func(t *testing.T) {
		inside := histogramInstant(t, streams, `histogram_sum(histogram_over_time(`+rng+`) by (app))`)
		outside := histogramInstant(t, streams, `histogram_sum(sum by (app) (histogram_over_time(`+rng+`)))`)
		require.Equal(t, inside, outside)
		require.InDelta(t, 11, inside[`{app="a"}`], 1e-9)
	})

	t.Run("without grouping it is a series for each stream", func(t *testing.T) {
		got := histogramInstant(t, streams, `histogram_count(histogram_over_time(`+rng+`))`)
		require.Len(t, got, 3)
	})

	t.Run("the result is a float, so it goes in the arithmetic of a query", func(t *testing.T) {
		got := histogramInstant(t, streams, `histogram_sum(sum by (app) (histogram_over_time(`+rng+`))) / histogram_count(sum by (app) (histogram_over_time(`+rng+`)))`)
		require.InDelta(t, 11.0/4, got[`{app="a"}`], 1e-9)
		require.InDelta(t, 2, got[`{app="b"}`], 1e-9)

		got = histogramInstant(t, streams, `sum(histogram_count(sum by (app) (histogram_over_time(`+rng+`))))`)
		require.Equal(t, map[string]float64{`{}`: 5}, got)

		got = histogramInstant(t, streams, `histogram_quantile(0.5, sum by (app) (histogram_over_time(`+rng+`))) > 1`)
		require.Contains(t, got, `{app="a"}`)
	})

	t.Run("label_replace on the result", func(t *testing.T) {
		got := histogramInstant(t, streams, `label_replace(histogram_count(sum by (app) (histogram_over_time(`+rng+`))), "application", "$1", "app", "(.*)")`)
		require.Equal(t, 4.0, got[`{app="a", application="a"}`])
	})

	t.Run("a range query has a value at each step", func(t *testing.T) {
		res, err := histogramRunQuery(t, streams, `histogram_count(sum by (app) (histogram_over_time({app=~".+"} | logfmt | unwrap duration [30s])))`, time.Unix(30, 0), time.Unix(60, 0), 15*time.Second)
		require.NoError(t, err)
		matrix, ok := res.(promql.Matrix)
		require.True(t, ok, "%T", res)
		require.Len(t, matrix, 2)

		var seriesA promql.Series
		for _, s := range matrix {
			if s.Metric.Get("app") == "a" {
				seriesA = s
			}
		}
		// The windows of 30s that end at 30s, 45s and 60s hold the lines at (0, 30], (15, 45] and (30, 60].
		require.Equal(t, []promql.FPoint{{T: 30_000, F: 4}, {T: 45_000, F: 2}}, seriesA.Floats[:2])
		for _, s := range matrix {
			require.Empty(t, s.Histograms)
		}
	})
}

func TestHistogramFuncs_errors(t *testing.T) {
	t.Run("a bucket limit error fails the query", func(t *testing.T) {
		values := make([]timedValue, 0, maxHistogramBuckets+1)
		for i := range maxHistogramBuckets + 1 {
			values = append(values, timedValue{time.Unix(int64(1+i%50), 0), strconv.FormatFloat(histogramValueInBucket(i), 'g', -1, 64)})
		}
		streams := []logproto.Stream{histogramStream(`{app="a"}`, values...)}

		_, err := histogramRunQuery(t, streams, `histogram_count(histogram_over_time({app="a"} | logfmt | unwrap duration [1m]))`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.ErrorIs(t, err, logqlerr.ErrHistogramBucketLimit)

		// It is a limit that the client hit, and it is reported as the limit of buckets and not as the limit of series.
		category, reason := server.ClassifyFailure(err)
		require.Equal(t, server.FailureLimit, category)
		require.Equal(t, "histogram_bucket_limit", reason)
		status, _ := server.ClientHTTPStatusAndError(err)
		require.Equal(t, http.StatusBadRequest, status)

		// The bounds are the way out, as the error says.
		_, err = histogramRunQuery(t, streams, `histogram_count(histogram_over_time(buckets(1, 10, 100), {app="a"} | logfmt | unwrap duration [1m]))`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.NoError(t, err)
	})

	t.Run("a reader of something that is not a histogram is a client error", func(t *testing.T) {
		// The parser does not allow it, so the query is not validated, as a caller that skips validation would do.
		streams := []logproto.Stream{histogramStream(`{app="a"}`, timedValue{time.Unix(10, 0), "1"})}
		_, err := histogramEvaluate(t, streams, `histogram_count(rate({app="a"}[1m]))`, time.Unix(60, 0), time.Unix(60, 0), 0, 0)
		require.ErrorIs(t, err, logqlerr.ErrParse)
		require.ErrorContains(t, err, "histogram_count needs a histogram")
	})

	t.Run("a line that is not a number fails the query", func(t *testing.T) {
		streams := []logproto.Stream{histogramStream(`{app="a"}`, timedValue{time.Unix(10, 0), "oops"})}
		_, err := histogramRunQuery(t, streams, `histogram_count(histogram_over_time({app="a"} | logfmt | unwrap duration [1m]))`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.ErrorIs(t, err, logqlerr.ErrPipeline)

		_, err = histogramRunQuery(t, streams, `histogram_count(histogram_over_time({app="a"} | logfmt | unwrap duration | __error__="" [1m]))`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.NoError(t, err)
	})

	t.Run("a series limit applies to the series that the query returns", func(t *testing.T) {
		streams := make([]logproto.Stream, 0, 5)
		for i := range 5 {
			streams = append(streams, histogramStream(fmt.Sprintf(`{app="a", pod="%d"}`, i), timedValue{time.Unix(10, 0), "1"}))
		}
		// Five histograms are one series each. The readers return a series for each histogram.
		got := histogramInstant(t, streams, `histogram_count(histogram_over_time({app="a"} | logfmt | unwrap duration [1m]))`)
		require.Len(t, got, 5)
		got = histogramInstant(t, streams, `histogram_quantiles(histogram_over_time({app="a"} | logfmt | unwrap duration [1m]), "q", 0.5, 0.9)`)
		require.Len(t, got, 10, "a series for each quantile")
	})
}

func TestHistogramFuncs_quantilesReplaceALabelOfTheSeries(t *testing.T) {
	streams := []logproto.Stream{histogramStream(`{app="a", quantile="old"}`, timedValue{time.Unix(10, 0), "1"}, timedValue{time.Unix(20, 0), "3"})}
	const h = `histogram_over_time(buckets(1, 2, 4), {app="a"} | logfmt | unwrap duration [1m])`

	want := histogramScalar(t, streams, `histogram_quantile(0.5, `+h+`)`)
	got := histogramInstant(t, streams, `histogram_quantiles(`+h+`, "quantile", 0.5)`)
	require.Equal(t, map[string]float64{`{app="a", quantile="0.5"}`: want}, got)
}

func TestHistogramFuncs_quantilesFailWhenTheLabelMakesTwoSeriesTheSame(t *testing.T) {
	const h = `histogram_over_time(buckets(1, 2, 4), {app="a"} | logfmt | unwrap duration [1m])`
	values := []timedValue{{time.Unix(10, 0), "1"}, {time.Unix(20, 0), "3"}}

	t.Run("two series that differ in the label", func(t *testing.T) {
		streams := []logproto.Stream{
			histogramStream(`{app="a", quantile="x"}`, values...),
			histogramStream(`{app="a", quantile="y"}`, values...),
		}
		_, err := histogramRunQuery(t, streams, `histogram_quantiles(`+h+`, "quantile", 0.5, 0.9)`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.ErrorIs(t, err, logqlerr.ErrParse)
		require.ErrorContains(t, err, `the label "quantile" makes two or more series identical ({app="a", quantile="0.5"})`)
	})

	t.Run("a series with the label and a series without it", func(t *testing.T) {
		streams := []logproto.Stream{
			histogramStream(`{app="a", quantile="x"}`, values...),
			histogramStream(`{app="a"}`, values...),
		}
		_, err := histogramRunQuery(t, streams, `histogram_quantiles(`+h+`, "quantile", 0.5)`, time.Unix(60, 0), time.Unix(60, 0), 0)
		require.ErrorIs(t, err, logqlerr.ErrParse)
	})

	t.Run("a label that tells the series apart is not a collision", func(t *testing.T) {
		streams := []logproto.Stream{
			histogramStream(`{app="a", pod="1", quantile="x"}`, values...),
			histogramStream(`{app="a", pod="2", quantile="x"}`, values...),
		}
		got := histogramInstant(t, streams, `histogram_quantiles(`+h+`, "quantile", 0.5, 0.9)`)
		require.Len(t, got, 4)
		require.Contains(t, got, `{app="a", pod="1", quantile="0.5"}`)
		require.Contains(t, got, `{app="a", pod="2", quantile="0.9"}`)
	})

	t.Run("series without the label cannot collide", func(t *testing.T) {
		streams := []logproto.Stream{
			histogramStream(`{app="a", pod="1"}`, values...),
			histogramStream(`{app="a", pod="2"}`, values...),
		}
		require.Len(t, histogramInstant(t, streams, `histogram_quantiles(`+h+`, "quantile", 0.5, 0.9)`), 4)
	})

	t.Run("grouping the label away avoids it", func(t *testing.T) {
		streams := []logproto.Stream{
			histogramStream(`{app="a", quantile="x"}`, values...),
			histogramStream(`{app="a", quantile="y"}`, values...),
		}
		got := histogramInstant(t, streams, `histogram_quantiles(sum by (app) (`+h+`), "quantile", 0.5)`)
		require.Len(t, got, 1)
	})
}
