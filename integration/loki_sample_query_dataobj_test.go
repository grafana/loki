//go:build integration

package integration

import (
	"context"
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

// TestSampleQueryStreamDataObjEquivalence ingests the same data through the real distributor and
// Kafka, then reads it back two ways: once from the chunk store, after a flush, as the baseline;
// once from data objects, built from the same Kafka records by a dataobj-builder, routed there by
// the querier's stream-first data-object band. The two must return identical results.
func TestSampleQueryStreamDataObjEquivalence(t *testing.T) {
	t.Run("the querier reads the index objects itself", func(t *testing.T) {
		testSampleQueryStreamDataObjEquivalence(t, false)
	})

	t.Run("the querier resolves the sections via the metastore gateway", func(t *testing.T) {
		testSampleQueryStreamDataObjEquivalence(t, true)
	})
}

func testSampleQueryStreamDataObjEquivalence(t *testing.T, viaMetastoreGateway bool) {
	options := []dataObjClusterOption{withChunksOnlyQuerier()}
	if viaMetastoreGateway {
		options = append(options, withMetastoreGateway())
	}

	var (
		clu            = startDataObjCluster(t, options...)
		tDistributor   = clu.distributor
		tIngester      = clu.ingester
		tIndexGateway  = clu.indexGateway
		tQuerier       = clu.querier
		tQueryFrontend = clu.queryFrontend
	)

	var (
		ctx    = context.Background()
		tenant = randStringRunes()
		now    = time.Now()

		tsA1 = now.Add(-6 * time.Minute)
		tsA2 = now.Add(-5 * time.Minute)
		tsA3 = now.Add(-4 * time.Minute)
		tsB1 = now.Add(-3 * time.Minute)
		tsB2 = now.Add(-2 * time.Minute)
	)

	cliDistributor := client.New(tenant, "", tDistributor.HTTPURL())
	cliFrontend := client.New(tenant, "", tQueryFrontend.HTTPURL())
	cliFrontend.Now = now
	cliIngester := client.New(tenant, "", tIngester.HTTPURL())
	cliIndexGateway := client.New("", "", tIndexGateway.HTTPURL())

	streamLabels := func(app string) map[string]string { return map[string]string{"job": "dataobjit", "app": app} }

	// Grouping by every fixture label keeps one output series per stream.
	const countQuery = `sum by (job, app) (count_over_time({job="dataobjit"}[1h]))`
	expectedCounts := map[string]float64{
		labels.FromMap(streamLabels("a")).String(): 3,
		labels.FromMap(streamLabels("b")).String(): 2,
	}

	const sumQuery = `sum by (job, app) (sum_over_time({job="dataobjit"} | logfmt | unwrap n [1h]))`
	expectedSums := map[string]float64{
		labels.FromMap(streamLabels("a")).String(): 60,
		labels.FromMap(streamLabels("b")).String(): 3,
	}

	// Each expected rate is the matching count or sum above, divided by the 3600 seconds in [1h].
	const rateQuery = `sum by (job, app) (rate({job="dataobjit"}[1h]))`
	expectedRates := map[string]float64{
		labels.FromMap(streamLabels("a")).String(): 3.0 / 3600,
		labels.FromMap(streamLabels("b")).String(): 2.0 / 3600,
	}

	const rateUnwrapQuery = `sum by (job, app) (rate({job="dataobjit"} | logfmt | unwrap n [1h]))`
	expectedUnwrapRates := map[string]float64{
		labels.FromMap(streamLabels("a")).String(): 60.0 / 3600,
		labels.FromMap(streamLabels("b")).String(): 3.0 / 3600,
	}

	// Only stream b carries structured metadata, so the section holds a bloom filter for trace_id and
	// the line-filter query below never reads the metadata column.
	const (
		traceID          = "trace-b"
		metadataQuery    = `sum by (job, app) (count_over_time({job="dataobjit"} | trace_id="` + traceID + `" [1h]))`
		missingQuery     = `sum by (job, app) (count_over_time({job="dataobjit"} | trace_id="trace-none" [1h]))`
		streamLabelQuery = `sum by (job, app) (count_over_time({job="dataobjit"} | app="a" [1h]))`
	)
	traceMetadata := map[string]string{"trace_id": traceID}

	// runCountQuery and valuesOf return plain errors, not require, so the Eventually loops below can
	// call them from their own goroutine.
	runCountQuery := func() (*client.Response, error) {
		return cliFrontend.RunQuery(ctx, countQuery)
	}
	valuesOf := func(resp *client.Response) (map[string]float64, error) {
		if resp.Data.ResultType != "vector" {
			return nil, fmt.Errorf("unexpected result type %q", resp.Data.ResultType)
		}
		got := map[string]float64{}
		for _, s := range resp.Data.Vector {
			v, err := strconv.ParseFloat(s.Value, 64)
			if err != nil {
				return nil, err
			}
			got[labels.FromMap(s.Metric).String()] = v
		}
		return got, nil
	}

	// Wait until the distributor can produce to an ACTIVE partition before pushing the real data.
	require.Eventually(t, func() bool {
		return cliDistributor.PushLogLine("__warmup__", now, nil, map[string]string{"job": "warmup"}) == nil
	}, 60*time.Second, 250*time.Millisecond, "distributor should be able to produce to an active partition")

	require.NoError(t, cliDistributor.PushLogLine("msg=a1 n=10", tsA1, nil, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=a2 n=20", tsA2, nil, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=a3 n=30", tsA3, nil, streamLabels("a")))
	require.NoError(t, cliDistributor.PushLogLine("msg=b1 n=1", tsB1, traceMetadata, streamLabels("b")))
	require.NoError(t, cliDistributor.PushLogLine("msg=b2 n=2", tsB2, traceMetadata, streamLabels("b")))

	// Flush to chunks, sync the index, and query, retrying until the result matches. The
	// querier is store-only, so there's no direct way to check Kafka-consumption completeness;
	// retrying the flush proves it instead, since a flush before the ingester consumes every record
	// would produce a partial result that could never match.
	require.Eventually(t, func() bool {
		if err := cliIngester.FlushTenant(""); err != nil {
			t.Logf("flush: %v", err)
			return false
		}
		// Best effort: ignore a sync already running; the next retry re-triggers it.
		if _, err := cliIndexGateway.TriggerSyncIndexes(); err != nil {
			t.Logf("sync trigger: %v", err)
			return false
		}
		resp, err := runCountQuery()
		if err != nil {
			t.Logf("baseline query: %v", err)
			return false
		}
		counts, err := valuesOf(resp)
		if err != nil {
			t.Logf("baseline counts: %v", err)
			return false
		}
		return reflect.DeepEqual(counts, expectedCounts)
	}, 60*time.Second, 500*time.Millisecond, "the chunk store should eventually serve the complete expected result")

	t.Run("a count_over_time query served by the chunk store returns the complete expected result and reads chunks", func(t *testing.T) {
		resp, err := runCountQuery()
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, expectedCounts, counts)
		require.Positive(t, resp.Data.Statistics.Querier.Store.Chunk.DecompressedLines)
	})

	t.Run("a sum_over_time query served by the chunk store returns the expected sums and reads chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, sumQuery)
		require.NoError(t, err)

		sums, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, expectedSums, sums)
		require.Positive(t, resp.Data.Statistics.Querier.Store.Chunk.DecompressedLines)
	})

	t.Run("a rate query served by the chunk store returns the expected rates and reads chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, rateQuery)
		require.NoError(t, err)

		rates, err := valuesOf(resp)
		require.NoError(t, err)
		require.InDeltaMapValues(t, expectedRates, rates, 1e-12)
		require.Positive(t, resp.Data.Statistics.Querier.Store.Chunk.DecompressedLines)
	})

	t.Run("a rate query with an unwrap served by the chunk store returns the expected rates and reads chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, rateUnwrapQuery)
		require.NoError(t, err)

		rates, err := valuesOf(resp)
		require.NoError(t, err)
		require.InDeltaMapValues(t, expectedUnwrapRates, rates, 1e-12)
		require.Positive(t, resp.Data.Statistics.Querier.Store.Chunk.DecompressedLines)
	})

	clu.restartQuerierOnDataObjects(t, "-dataobj.metadata-cache.embedded-cache.enabled=true")

	// The dataobj-builder flushes and uploads on its own (idle-flush-timeout/max-builder-age are set
	// short in the cluster setup); there's no force-flush endpoint. The metastore does an uncached lookup per
	// request, so poll the query itself rather than any builder-internal state.
	require.Eventually(t, func() bool {
		resp, err := runCountQuery()
		if err != nil {
			t.Logf("data-object query: %v", err)
			return false
		}
		counts, err := valuesOf(resp)
		if err != nil {
			t.Logf("data-object counts: %v", err)
			return false
		}
		return reflect.DeepEqual(counts, expectedCounts)
	}, 60*time.Second, 500*time.Millisecond, "the data-object store should eventually serve the complete expected result")

	t.Run("a query served by data objects returns the complete expected result, reports dataobj stats, and reads no chunks and no second-stage rows", func(t *testing.T) {
		resp, err := runCountQuery()
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, expectedCounts, counts)

		store := resp.Data.Statistics.Querier.Store
		require.Positive(t, store.Dataobj.PrePredicateDecompressedRows)
		require.Positive(t, store.Dataobj.PrePredicateDecompressedBytes)
		require.Positive(t, store.Dataobj.SectionsResolutionMaxTime)
		require.Positive(t, store.Dataobj.LogsUncompactedObjectsCount)
		require.Zero(t, store.Dataobj.LogsCompactedObjectsCount, "only the builder writes objects in this cluster")
		if viaMetastoreGateway {
			// The gateway opened the index objects, or its cache covered them. Either way, the stats of
			// the query report them.
			require.Positive(t, store.Dataobj.IndexUncompactedObjectsCount+store.Dataobj.IndexObjectsResolvedFromCacheCount)
		} else {
			require.Positive(t, store.Dataobj.IndexUncompactedObjectsCount)
			require.Zero(t, store.Dataobj.IndexObjectsResolvedFromCacheCount, "only the metastore gateway has the cache")
		}
		require.Zero(t, store.Dataobj.IndexCompactedObjectsCount, "only the builder writes objects in this cluster")
		require.Zero(t, store.Dataobj.PostFilterRows)
		require.Zero(t, store.Dataobj.BloomCheckedSectionsCount, "the query has no equality filter on a name")
		require.Zero(t, store.Chunk.DecompressedLines)
	})

	t.Run("a further query served by data objects hits the metadata cache for log objects because it opens the same objects again", func(t *testing.T) {
		_, err := runCountQuery()
		require.NoError(t, err)

		metrics, err := client.New("", "", tQuerier.HTTPURL()).Metrics()
		require.NoError(t, err)

		families, err := parseMetricFamilies(metrics)
		require.NoError(t, err)
		hits := func(kind string) float64 {
			series := dskit_metrics.FindMetricsInFamilyMatchingLabels(families["loki_dataobj_metadata_cache_hits_total"], "kind", kind)
			require.Len(t, series, 1, "series of the %s kind", kind)
			return series[0].GetCounter().GetValue()
		}
		require.Positive(t, hits("logs"))
		if !viaMetastoreGateway {
			require.Positive(t, hits("index"))
		}
	})

	t.Run("a sum_over_time query served by data objects returns the same sums as the chunk store and reads no chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, sumQuery)
		require.NoError(t, err)

		sums, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, expectedSums, sums)

		store := resp.Data.Statistics.Querier.Store
		require.Positive(t, store.Dataobj.PrePredicateDecompressedRows)
		require.Zero(t, store.Chunk.DecompressedLines)
	})

	t.Run("a rate query served by data objects returns the same rates as the chunk store and reads no chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, rateQuery)
		require.NoError(t, err)

		rates, err := valuesOf(resp)
		require.NoError(t, err)
		require.InDeltaMapValues(t, expectedRates, rates, 1e-12)

		store := resp.Data.Statistics.Querier.Store
		require.Positive(t, store.Dataobj.PrePredicateDecompressedRows)
		require.Zero(t, store.Chunk.DecompressedLines)
	})

	t.Run("a rate query with an unwrap served by data objects returns the same rates as the chunk store and reads no chunks", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, rateUnwrapQuery)
		require.NoError(t, err)

		rates, err := valuesOf(resp)
		require.NoError(t, err)
		require.InDeltaMapValues(t, expectedUnwrapRates, rates, 1e-12)

		store := resp.Data.Statistics.Querier.Store
		require.Positive(t, store.Dataobj.PrePredicateDecompressedRows)
		require.Zero(t, store.Chunk.DecompressedLines)
	})

	t.Run("a line-filter query served by data objects returns the matching stream and reports no second-stage bytes because the line column is read first and the matching stream holds no structured metadata", func(t *testing.T) {
		resp, err := cliFrontend.RunQuery(ctx, `sum by (job, app) (count_over_time({job="dataobjit"} |= "a" [1h]))`)
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, map[string]float64{labels.FromMap(streamLabels("a")).String(): 3}, counts)

		dataobjStats := resp.Data.Statistics.Querier.Store.Dataobj
		require.Positive(t, dataobjStats.PrePredicateDecompressedRows)
		require.Positive(t, dataobjStats.PrePredicateDecompressedBytes)
		require.Zero(t, dataobjStats.PostPredicateDecompressedBytes)
		require.Positive(t, dataobjStats.SectionsResolutionMaxTime)
	})

	t.Run("a structured metadata filter on a value that the objects hold returns its stream and reports checked sections that the bloom filters kept", func(t *testing.T) {
		if !viaMetastoreGateway {
			t.Skip("only the metastore gateway reports the bloom stats")
		}

		resp, err := cliFrontend.RunQuery(ctx, metadataQuery)
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, map[string]float64{labels.FromMap(streamLabels("b")).String(): 2}, counts)

		dataobjStats := resp.Data.Statistics.Querier.Store.Dataobj
		require.Positive(t, dataobjStats.BloomCheckedSectionsCount)
		require.Less(t, dataobjStats.BloomPrunedSectionsCount, dataobjStats.BloomCheckedSectionsCount)
		require.Zero(t, dataobjStats.BloomAmbiguousSectionsCount)
	})

	t.Run("a structured metadata filter on a value that no object holds returns nothing and reports every checked section as pruned", func(t *testing.T) {
		if !viaMetastoreGateway {
			t.Skip("only the metastore gateway reports the bloom stats")
		}

		resp, err := cliFrontend.RunQuery(ctx, missingQuery)
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Empty(t, counts)

		dataobjStats := resp.Data.Statistics.Querier.Store.Dataobj
		require.Positive(t, dataobjStats.BloomCheckedSectionsCount)
		require.Equal(t, dataobjStats.BloomCheckedSectionsCount, dataobjStats.BloomPrunedSectionsCount)
		require.Zero(t, dataobjStats.BloomAmbiguousSectionsCount)
	})

	t.Run("a filter on a stream label returns its stream and reports its checked sections as ambiguous because the bloom filters hold no stream labels", func(t *testing.T) {
		if !viaMetastoreGateway {
			t.Skip("only the metastore gateway reports the bloom stats")
		}

		resp, err := cliFrontend.RunQuery(ctx, streamLabelQuery)
		require.NoError(t, err)

		counts, err := valuesOf(resp)
		require.NoError(t, err)
		require.Equal(t, map[string]float64{labels.FromMap(streamLabels("a")).String(): 3}, counts)

		dataobjStats := resp.Data.Statistics.Querier.Store.Dataobj
		require.Positive(t, dataobjStats.BloomCheckedSectionsCount)
		require.Positive(t, dataobjStats.BloomAmbiguousSectionsCount)
		require.Zero(t, dataobjStats.BloomPrunedSectionsCount)
	})

	t.Run("after the queries the querier counts object-store requests and bytes for the metastore and the streams reader, and none under the other component label", func(t *testing.T) {
		metrics, err := client.New("", "", tQuerier.HTTPURL()).Metrics()
		require.NoError(t, err)

		families, err := parseMetricFamilies(metrics)
		require.NoError(t, err)
		seriesValue := func(name string, labelNamesAndValues ...string) float64 {
			series := dskit_metrics.FindMetricsInFamilyMatchingLabels(families[name], labelNamesAndValues...)
			require.Len(t, series, 1, "series of %s with labels %v", name, labelNamesAndValues)
			return series[0].GetCounter().GetValue()
		}

		const requests = "loki_querier_dataobj_object_store_requests_total"
		const bytes = "loki_querier_dataobj_fetched_compressed_bytes_total"
		require.Positive(t, seriesValue(requests, "component", "metastore", "operation", "get"))
		require.Positive(t, seriesValue(requests, "component", "metastore", "operation", "get_range"), "the reads of the index objects count, also when the metastore gateway made them")
		require.Positive(t, seriesValue(requests, "component", "streams-reader", "operation", "get_range"))
		require.Positive(t, seriesValue(bytes, "component", "metastore"))
		require.Positive(t, seriesValue(bytes, "component", "streams-reader"))
		for _, operation := range []string{"attributes", "get", "get_range"} {
			require.Zero(t, seriesValue(requests, "component", "other", "operation", operation))
		}
		require.Zero(t, seriesValue(bytes, "component", "other"))
	})

	t.Run("the querier calls the metastore gateway for the queries, no call fails, and the gateway counts the bloom outcomes of the sections", func(t *testing.T) {
		if !viaMetastoreGateway {
			t.Skip("the querier reads the index objects itself")
		}

		metrics, err := client.New("", "", tQuerier.HTTPURL()).Metrics()
		require.NoError(t, err)

		// The components of the cluster share one metrics registry, so the metrics of the client
		// of the querier and of the gateway are in the same output.
		families, err := parseMetricFamilies(metrics)
		require.NoError(t, err)
		series := func(name string, labelNamesAndValues ...string) []float64 {
			var values []float64
			for _, s := range dskit_metrics.FindMetricsInFamilyMatchingLabels(families[name], labelNamesAndValues...) {
				values = append(values, s.GetCounter().GetValue())
			}
			return values
		}

		clientCalls := series("loki_dataobj_metastore_gateway_client_requests_total", "result", "success")
		require.Len(t, clientCalls, 1)
		require.Positive(t, clientCalls[0])
		require.Empty(t, series("loki_dataobj_metastore_gateway_client_requests_total", "result", "error"))

		served := series("loki_dataobj_metastore_gateway_requests_total", "code", "OK")
		require.Len(t, served, 1)
		require.Positive(t, served[0])

		for _, outcome := range []string{"pruned", "passed_by_ambiguity", "passed_by_bloom"} {
			sections := series("loki_dataobj_metastore_gateway_bloom_sections_total", "outcome", outcome)
			require.Len(t, sections, 1, "series of the %s outcome", outcome)
			require.Positive(t, sections[0], "sections with the %s outcome", outcome)
		}

		ratios := dskit_metrics.FindMetricsInFamilyMatchingLabels(families["loki_dataobj_metastore_gateway_bloom_pruning_ratio"])
		require.Len(t, ratios, 1)
		require.Positive(t, ratios[0].GetHistogram().GetSampleCount())
	})
}
