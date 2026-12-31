package syntax

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

func Test_Extractor(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{
		`rate( ( {job="mysql"} |="error" !="timeout" ) [10s] )`,
		`absent_over_time( ( {job="mysql"} |="error" !="timeout" ) [10s] )`,
		`absent_over_time( ( {job="mysql"} |="error" !="timeout" ) [10s] offset 30s )`,
		`sum without(a) ( rate ( ( {job="mysql"} |="error" !="timeout" ) [10s] ) )`,
		`sum by(a) (rate( ( {job="mysql"} |="error" !="timeout" ) [10s] ) )`,
		`sum(count_over_time({job="mysql"}[5m]))`,
		`sum(count_over_time({job="mysql"} | json [5m]))`,
		`sum(count_over_time({job="mysql"} | logfmt [5m]))`,
		`sum(count_over_time({job="mysql"} | pattern "<foo> bar <buzz>" [5m]))`,
		`sum(count_over_time({job="mysql"} | regexp "(?P<foo>foo|bar)" [5m]))`,
		`sum(count_over_time({job="mysql"} | regexp "(?P<foo>foo|bar)" [5m] offset 1h))`,
		`topk(10,sum(rate({region="us-east1"}[5m])) by (name))`,
		`topk by (name)(10,sum(rate({region="us-east1"}[5m])))`,
		`avg( rate( ( {job="nginx"} |= "GET" ) [10s] ) ) by (region)`,
		`avg(min_over_time({job="nginx"} |= "GET" | unwrap foo[10s])) by (region)`,
		`sum by (cluster) (count_over_time({job="mysql"}[5m]))`,
		`sum by (cluster) (count_over_time({job="mysql"}[5m])) / sum by (cluster) (count_over_time({job="postgres"}[5m])) `,
		`
			sum by (cluster) (count_over_time({job="postgres"}[5m])) /
			sum by (cluster) (count_over_time({job="postgres"}[5m])) /
			sum by (cluster) (count_over_time({job="postgres"}[5m]))
			`,
		`sum by (cluster) (count_over_time({job="mysql"}[5m])) / min(count_over_time({job="mysql"}[5m])) `,
		`sum by (job) (
				count_over_time({namespace="tns"} |= "level=error"[5m])
			/
				count_over_time({namespace="tns"}[5m])
			)`,
		`stdvar_over_time({app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
			| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}" | unwrap foo [5m])`,
		`sum_over_time({namespace="tns"} |= "level=error" | json |foo>=5,bar<25ms|unwrap latency [5m])`,
		`sum by (job) (
				sum_over_time({namespace="tns"} |= "level=error" | json | foo=5 and bar<25ms | unwrap latency[5m])
			/
				count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m])
			)`,
		`sum by (job) (
				sum_over_time({namespace="tns"} |= "level=error" | json | foo=5 and bar<25ms | unwrap bytes(latency)[5m])
			/
				count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m])
			)`,
		`sum by (job) (
				sum_over_time(
					{namespace="tns"} |= "level=error" | json | avg=5 and bar<25ms | unwrap duration(latency) [5m]
				)
			/
				count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m])
			)`,
		`sum_over_time({namespace="tns"} |= "level=error" | json |foo>=5,bar<25ms | unwrap latency | __error__!~".*" | foo >5[5m])`,
		`absent_over_time({namespace="tns"} |= "level=error" | json |foo>=5,bar<25ms | unwrap latency | __error__!~".*" | foo >5[5m])`,
		`absent_over_time({namespace="tns"} |= "level=error" | json [5m])`,
		`sum by (job) (
				sum_over_time(
					{namespace="tns"} |= "level=error" | json | avg=5 and bar<25ms | unwrap duration(latency)  | __error__!~".*" [5m]
				)
			/
				count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m])
			)`,
		`label_replace(
				sum by (job) (
					sum_over_time(
						{namespace="tns"} |= "level=error" | json | avg=5 and bar<25ms | unwrap duration(latency)  | __error__!~".*" [5m]
					)
				/
					count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m])
				),
				"foo",
				"$1",
				"service",
				"(.*):.*"
			)
			`,
		`label_replace(
				sum by (job) (
					sum_over_time(
						{namespace="tns"} |= "level=error" | json | avg=5 and bar<25ms | unwrap duration(latency)  | __error__!~".*" [5m] offset 1h
					)
				/
					count_over_time({namespace="tns"} | logfmt | label_format foo=bar[5m] offset 1h)
				),
				"foo",
				"$1",
				"service",
				"(.*):.*"
			)
			`,
		`approx_count_distinct(mac, {job="mysql"}[10s])`,
		`approx_count_distinct(mac, {job="mysql"}[10s]) by ()`,
		`approx_count_distinct(mac, {job="mysql"}[10s]) by (version)`,
	} {
		t.Run(tc, func(t *testing.T) {
			expr, err := ParseSampleExpr(tc)
			require.Nil(t, err)
			extractor, err := expr.Extractor()
			require.Nil(t, err)
			require.NotNil(t, extractor)
		})
	}
}

// Test_Extractor_NilForExprsThatDoNotReadLogs pins the nil half of the Extractor
// contract. Callers skip reading chunks entirely when they get nil, so a change
// that returned a real extractor here would make these queries scan the store for
// samples they never derive from log lines.
func Test_Extractor_NilForExprsThatDoNotReadLogs(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{
		`vector(0)`,
		`1 + 1`,
	} {
		t.Run(tc, func(t *testing.T) {
			expr, err := ParseSampleExpr(tc)
			require.Nil(t, err)

			extractor, err := expr.Extractor()
			require.Nil(t, err)
			require.Nil(t, extractor)
		})
	}
}

// Test_Extractor_DoesNotMutateGroupingInPlace ensure the expression groups
// are not mutated in place. A VectorAggregationExpr's Grouping can be shared
// with another expression evaluated concurrently (e.g. the sum/count legs of
// a sharded avg_over_time), so extractor() must sort a private copy.
func Test_Extractor_DoesNotMutateGroupingInPlace(t *testing.T) {
	t.Parallel()

	expr, err := ParseSampleExpr(`sum by (c, a) (sum_over_time({job="mysql"} | unwrap bytes [5m]))`)
	require.NoError(t, err)

	vecAgg, ok := expr.(*VectorAggregationExpr)
	require.True(t, ok, "expected a VectorAggregationExpr, got %T", expr)
	require.Equal(t, []string{"c", "a"}, vecAgg.Grouping.Groups)

	_, err = expr.Extractor()
	require.NoError(t, err)

	require.Equal(t, []string{"c", "a"}, vecAgg.Grouping.Groups)
}

// Test_Extractor_InjectedGroupingLabels checks the labels of the samples that a vector
// aggregation's extractor emits. A pushed-down grouping reduces them at extraction. Without it,
// they keep every stream label, structured metadata key and parsed label, minus the unwrapped one.
func Test_Extractor_InjectedGroupingLabels(t *testing.T) {
	stream := labels.FromStrings("app", "x", "a", "1", "pod", "p1")
	metadata := labels.FromStrings("trace_id", "t1", "v", "7")
	line := []byte("b=2 w=5")

	tests := map[string]struct {
		query string
		want  labels.Labels
	}{
		"min with no grouping emits one unlabelled series": {
			query: `min(min_over_time({app="x"} | unwrap v [1m]))`,
			want:  labels.EmptyLabels(),
		},
		"max by keeps only the grouping": {
			query: `max by (a) (max_over_time({app="x"} | unwrap v [1m]))`,
			want:  labels.FromStrings("a", "1"),
		},
		"max by keeps a parsed label in the grouping": {
			query: `max by (a, b) (max_over_time({app="x"} | logfmt | unwrap w [1m]))`,
			want:  labels.FromStrings("a", "1", "b", "2"),
		},
		"max by keeps a structured metadata key in the grouping": {
			query: `max by (trace_id) (max_over_time({app="x"} | logfmt | unwrap w [1m]))`,
			want:  labels.FromStrings("trace_id", "t1"),
		},
		"min by the unwrapped label is not pushed, so every other label stays": {
			query: `min by (v) (min_over_time({app="x"} | unwrap v [1m]))`,
			want:  labels.FromStrings("app", "x", "a", "1", "pod", "p1", "trace_id", "t1"),
		},
		"max without drops its labels and the unwrapped one": {
			query: `max without (pod) (max_over_time({app="x"} | logfmt | unwrap w [1m]))`,
			want:  labels.FromStrings("app", "x", "a", "1", "b", "2", "trace_id", "t1", "v", "7"),
		},
		"max over min_over_time is not pushed": {
			query: `max by (a) (min_over_time({app="x"} | unwrap v [1m]))`,
			want:  labels.FromStrings("app", "x", "a", "1", "pod", "p1", "trace_id", "t1"),
		},
		"sum by the unwrapped label keeps it, as before": {
			query: `sum by (v) (sum_over_time({app="x"} | unwrap v [1m]))`,
			want:  labels.FromStrings("v", "7"),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			expr, err := ParseSampleExpr(tc.query)
			require.NoError(t, err)
			ex, err := expr.Extractor()
			require.NoError(t, err)
			sample, ok := ex.ForStream(stream).Process(0, log.UnsafeBytes{UnsafeData: line}, log.UnsafeLabels{UnsafeData: metadata})
			require.True(t, ok)
			require.Equal(t, tc.want, sample.Labels.Labels())
		})
	}
}

func TestLabelAggregationExtractorGrouping(t *testing.T) {
	stream := labels.FromStrings("foo", "bar", "mac", "aa:bb", "version", "1")
	tests := []struct {
		query string
		want  labels.Labels
	}{
		{
			query: `approx_count_distinct(mac, {foo="bar"}[1d])`,
			want:  labels.FromStrings("foo", "bar", "version", "1"),
		},
		{
			query: `approx_count_distinct(mac, {foo="bar"}[1d]) by ()`,
			want:  labels.EmptyLabels(),
		},
		{
			query: `approx_count_distinct(mac, {foo="bar"}[1d]) by (version)`,
			want:  labels.FromStrings("version", "1"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := ParseSampleExpr(tc.query)
			require.NoError(t, err)
			ex, err := expr.Extractor()
			require.NoError(t, err)
			sample, ok := ex.ForStream(stream).Process(0, log.UnsafeBytes{UnsafeData: []byte("line")}, log.UnsafeLabels{})
			require.True(t, ok)
			require.Equal(t, tc.want, sample.Labels.Labels())
		})
	}
}

func TestLabelAggregationExtractorDoesNotMutateGrouping(t *testing.T) {
	expr, err := ParseExpr(`approx_count_distinct(mac, {foo="bar"}[1d]) by (version, region)`)
	require.NoError(t, err)
	agg, ok := expr.(*LabelAggregationExpr)
	require.True(t, ok)
	require.Equal(t, []string{"version", "region"}, agg.Grouping.Groups)

	_, err = agg.Extractor()
	require.NoError(t, err)
	require.Equal(t, []string{"version", "region"}, agg.Grouping.Groups)
	require.Contains(t, agg.String(), "by (version,region)")
}

func TestCountDistinctSketchExprValidatesMatchers(t *testing.T) {
	invalid := NewCountDistinctSketchExpr("mac", &LogRangeExpr{
		Left:     newMatcherExpr(nil),
		Interval: time.Hour,
	}, &Grouping{Groups: []string{"version"}})
	require.Equal(t, logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0), validateSampleExpr(invalid))

	valid := NewCountDistinctSketchExpr("mac", &LogRangeExpr{
		Left:     newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
		Interval: time.Hour,
	}, &Grouping{Groups: []string{"version"}})
	require.NoError(t, validateSampleExpr(valid))
}

func TestKeepsErroredLines(t *testing.T) {
	leftOf := func(t *testing.T, query string) *LogRangeExpr {
		t.Helper()
		expr, err := ParseExpr(query)
		require.NoError(t, err)
		switch e := expr.(type) {
		case *RangeAggregationExpr:
			return e.Left
		case *LabelAggregationExpr:
			return e.Left
		default:
			t.Fatalf("query %q parsed into %T, want a range or label aggregation", query, expr)
			return nil
		}
	}

	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{
			name:  "a plain query does not keep the errored lines",
			query: `count_over_time({app="a"}[1m])`,
			want:  false,
		},
		{
			name:  `__error__!="" keeps the errored lines`,
			query: `count_over_time({app="a"} | json | __error__!="" [1m])`,
			want:  true,
		},
		{
			name:  `__error__="" drops the errored lines`,
			query: `count_over_time({app="a"} | json | __error__="" [1m])`,
			want:  false,
		},
		{
			name:  `a __error__!="" post filter after the unwrap keeps the errored lines`,
			query: `sum_over_time({app="a"} | unwrap v | __error__!="" [1m])`,
			want:  true,
		},
		{
			name:  `a __error__="" post filter after the unwrap drops the errored lines`,
			query: `sum_over_time({app="a"} | unwrap v | __error__="" [1m])`,
			want:  false,
		},
		{
			name:  "a plain approx_count_distinct query does not keep the errored lines",
			query: `approx_count_distinct(mac, {app="a"}[1m])`,
			want:  false,
		},
		{
			name:  `__error__!="" keeps the errored lines in an approx_count_distinct query`,
			query: `approx_count_distinct(mac, {app="a"} | logfmt | __error__!="" [1m])`,
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := KeepsErroredLines(leftOf(t, tc.query))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("a pipeline stage that fails to build returns the build error", func(t *testing.T) {
		query := `count_over_time({app="a"} | line_format "{{ nosuchfunc }}" [1m])`
		_, err := KeepsErroredLines(leftOf(t, query))
		require.Error(t, err)
	})
}

func TestStreamLineFilter(t *testing.T) {
	stream := labels.FromStrings("app", "foo")
	for _, tc := range []struct {
		query string
		want  bool // whether there is a leading filter, which keeps "keep" and rejects "drop"
	}{
		{`{app="foo"}`, false},
		{`{app="foo"} | logfmt`, false},
		{`{app="foo"} |= "keep"`, true},
		{`{app="foo"} | logfmt |= "keep"`, true}, // the parser moves the filter first
		{`{app="foo"} | line_format "keep" |= "keep"`, false},
		{`count_over_time({app="foo"}[1m])`, false},
		{`sum by (app) (count_over_time({app="foo"}[1m]))`, false},
		{`count_over_time({app="foo"} |= "keep" [1m])`, true},
		{`sum by (app) (count_over_time({app="foo"} |= "keep" [1m]))`, true},
		{`sum_over_time({app="foo"} |= "keep" | logfmt | unwrap v [1m])`, true},
		{`approx_count_distinct(v, {app="foo"} |= "keep" | logfmt [1m])`, true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := ParseExpr(tc.query)
			require.NoError(t, err)

			var filter func([]byte) bool
			if e, ok := expr.(SampleExpr); ok {
				extractor, err := e.Extractor()
				require.NoError(t, err)
				filter = extractor.ForStream(stream).LineFilter()
			} else {
				pipeline, err := expr.(LogSelectorExpr).Pipeline()
				require.NoError(t, err)
				filter = pipeline.ForStream(stream).LineFilter()
			}

			if !tc.want {
				require.Nil(t, filter)
				return
			}
			require.True(t, filter([]byte("keep")))
			require.False(t, filter([]byte("drop")))
		})
	}
}
