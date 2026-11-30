//go:build integration

package integration

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	dskit_metrics "github.com/grafana/dskit/metrics"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/integration/client"
)

// TestDataObjResolver runs the queries of the data object read path with the dataobj-resolver
// component. It pushes five lines into two streams through Kafka, waits until the dataobj-builder
// writes them, and then checks three things:
//
//   - every query returns the expected result when the querier resolves its index runs in the
//     resolver component;
//   - the resolver component did the work, and kept its entries for the next query;
//   - the result does not change when the query resolves locally, or when the resolver is gone.
func TestDataObjResolver(t *testing.T) {
	clu := startDataObjCluster(t, withResolver())

	var (
		ctx    = t.Context()
		tenant = randStringRunes()
		now    = time.Now()
	)

	cliDistributor := client.New(tenant, "", clu.distributor.HTTPURL())
	cliFrontend := client.New(tenant, "", clu.queryFrontend.HTTPURL())
	cliFrontend.Now = now

	streamLabels := func(app string) map[string]string { return map[string]string{"job": "dataobjit", "app": app} }
	streamKey := func(app string) string { return labels.FromMap(streamLabels(app)).String() }

	require.Eventually(t, func() bool {
		return cliDistributor.PushLogLine("__warmup__", now, nil, map[string]string{"job": "warmup"}) == nil
	}, 60*time.Second, 250*time.Millisecond, "distributor should be able to produce to an active partition")

	require.NoError(t, cliDistributor.PushLogLine("msg=a1 n=10", now.Add(-6*time.Minute), map[string]string{"trace_id": "abc"}, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=a2 n=20", now.Add(-5*time.Minute), map[string]string{"trace_id": "def"}, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=a3 n=30", now.Add(-4*time.Minute), nil, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=b1 n=1", now.Add(-3*time.Minute), map[string]string{"trace_id": "abc"}, streamLabels("b")))
	require.NoError(t, cliDistributor.PushLogLine("msg=b2 n=2", now.Add(-2*time.Minute), nil, streamLabels("b")))

	queries := []struct {
		name     string
		query    string
		expected map[string]float64
	}{
		{
			name:     "counts the lines of every stream",
			query:    `sum by (job, app) (count_over_time({job="dataobjit"}[1h]))`,
			expected: map[string]float64{streamKey("a"): 3, streamKey("b"): 2},
		},
		{
			name:     "counts the lines of the streams that match a negative matcher",
			query:    `sum by (job, app) (count_over_time({job="dataobjit", app!="b"}[1h]))`,
			expected: map[string]float64{streamKey("a"): 3},
		},
		{
			name:     "counts the lines of the streams that match a regular expression",
			query:    `sum by (job, app) (count_over_time({job="dataobjit", app=~"b|c"}[1h]))`,
			expected: map[string]float64{streamKey("b"): 2},
		},
		{
			name:     "sums an unwrapped value",
			query:    `sum by (job, app) (sum_over_time({job="dataobjit"} | logfmt | unwrap n [1h]))`,
			expected: map[string]float64{streamKey("a"): 60, streamKey("b"): 3},
		},
		{
			name:     "counts the lines that match a line filter",
			query:    `sum by (job, app) (count_over_time({job="dataobjit"} |= "a" [1h]))`,
			expected: map[string]float64{streamKey("a"): 3},
		},
		{
			name:     "counts the lines that match a structured metadata filter",
			query:    `sum by (job, app) (count_over_time({job="dataobjit"} | trace_id="abc" [1h]))`,
			expected: map[string]float64{streamKey("a"): 1, streamKey("b"): 1},
		},
		{
			name:     "counts nothing for a selector that matches no stream",
			query:    `sum by (job, app) (count_over_time({job="dataobjit", app="missing"}[1h]))`,
			expected: map[string]float64{},
		},
	}

	runQuery := func(query string, headers ...client.Header) (map[string]float64, error) {
		resp, err := cliFrontend.RunQuery(ctx, query, headers...)
		if err != nil {
			return nil, err
		}
		return vectorValues(resp)
	}

	require.Eventually(t, func() bool {
		counts, err := runQuery(queries[0].query)
		if err != nil {
			t.Logf("data-object query: %v", err)
			return false
		}
		return reflect.DeepEqual(counts, queries[0].expected)
	}, 60*time.Second, 500*time.Millisecond, "the data objects should eventually serve the complete expected result")

	querier := client.New("", "", clu.querier.HTTPURL())

	// metricSum adds the series of a metric that have the labels. Every component of the cluster runs in
	// this process and reports one registry, so the querier reports the metrics of the resolver too, also
	// after the resolver stops.
	metricSum := func(name string, labelNamesAndValues ...string) float64 {
		metrics, err := querier.Metrics()
		require.NoError(t, err)
		families, err := parseMetricFamilies(metrics)
		require.NoError(t, err)

		var sum float64
		for _, series := range dskit_metrics.FindMetricsInFamilyMatchingLabels(families[name], labelNamesAndValues...) {
			sum += series.GetCounter().GetValue()
		}
		return sum
	}
	servedRequests := func() float64 { return metricSum("loki_dataobj_resolver_requests_total", "code", "OK") }

	t.Run("every query returns the expected result and the resolver component resolves its runs", func(t *testing.T) {
		before := servedRequests()
		for _, query := range queries {
			t.Run(query.name, func(t *testing.T) {
				resp, err := cliFrontend.RunQuery(ctx, query.query)
				require.NoError(t, err)

				values, err := vectorValues(resp)
				require.NoError(t, err)
				require.Equal(t, query.expected, values)

				if len(query.expected) > 0 {
					store := resp.Data.Statistics.Querier.Store
					require.Positive(t, store.Dataobj.PrePredicateDecompressedRows)
					require.Positive(t, store.Dataobj.SectionsResolutionMaxTime)
					require.Zero(t, store.Chunk.DecompressedLines)
				}
			})
		}

		require.Greater(t, servedRequests(), before, "the resolver should serve the runs of the queries")
		require.Zero(t, metricSum("loki_dataobj_resolver_client_fallback_runs_total"), "the querier should not resolve any run itself while the resolver runs")
		require.Positive(t, metricSum("loki_dataobj_resolver_runs_total", "cache_result", "miss_filled"), "the resolver should build the entries of the runs once")
	})

	t.Run("a repeated query is answered from the entries that the resolver holds", func(t *testing.T) {
		_, err := runQuery(queries[0].query)
		require.NoError(t, err)
		hitsBefore := metricSum("loki_dataobj_resolver_runs_total", "cache_result", "hit")

		values, err := runQuery(queries[0].query)
		require.NoError(t, err)
		require.Equal(t, queries[0].expected, values)
		require.Greater(t, metricSum("loki_dataobj_resolver_runs_total", "cache_result", "hit"), hitsBefore)
	})

	t.Run("a query with the tag resolver=local returns the same result without calling the resolver", func(t *testing.T) {
		before := servedRequests()
		for _, query := range queries {
			values, err := runQuery(query.query, client.Header{Name: "X-Query-Tags", Value: "resolver=local"})
			require.NoError(t, err, query.name)
			require.Equal(t, query.expected, values, query.name)
		}
		require.Equal(t, before, servedRequests())
	})

	t.Run("every query returns the same result when the resolver component is gone, because the querier resolves the runs itself", func(t *testing.T) {
		clu.resolver.Stop()

		for _, query := range queries {
			values, err := runQuery(query.query)
			require.NoError(t, err, query.name)
			require.Equal(t, query.expected, values, query.name)
		}
		require.Positive(t, metricSum("loki_dataobj_resolver_client_fallback_runs_total"), "the querier should resolve the runs itself")
	})
}

// vectorValues returns the samples of an instant query result by their label set.
func vectorValues(resp *client.Response) (map[string]float64, error) {
	if resp.Data.ResultType != "vector" {
		return nil, fmt.Errorf("unexpected result type %q", resp.Data.ResultType)
	}

	values := make(map[string]float64, len(resp.Data.Vector))
	for _, sample := range resp.Data.Vector {
		value, err := strconv.ParseFloat(sample.Value, 64)
		if err != nil {
			return nil, err
		}
		values[labels.FromMap(sample.Metric).String()] = value
	}
	return values, nil
}
