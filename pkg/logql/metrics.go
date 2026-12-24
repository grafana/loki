package logql

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	promql_parser "github.com/prometheus/prometheus/promql/parser"

	"github.com/grafana/loki/v3/pkg/analytics"
	"github.com/grafana/loki/v3/pkg/logproto"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	logql_stats "github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/astmapper"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/server"
	"github.com/grafana/loki/v3/pkg/util/spanlogger"
)

const (
	QueryTypeMetric       = "metric"
	QueryTypeFilter       = "filter"
	QueryTypeLimited      = "limited"
	QueryTypeLabels       = "labels"
	QueryTypeSeries       = "series"
	QueryTypeStats        = "stats"
	QueryTypeLoglineIndex = "logline_index"
	QueryTypeShards       = "shards"
	QueryTypeVolume       = "volume"

	latencyTypeSlow = "slow"
	latencyTypeFast = "fast"

	slowQueryThresholdSecond = float64(10)
)

type componentCtxKey string

const (
	componentKey      componentCtxKey = "logql_component"
	componentFrontend string          = "frontend"
)

// WithComponentContext adds a component identifier to the context
func WithComponentContext(ctx context.Context, component string) context.Context {
	return context.WithValue(ctx, componentKey, component)
}

// isFrontendContext checks if the context indicates this is being logged from the frontend
func isFrontendContext(ctx context.Context) bool {
	component, _ := ctx.Value(componentKey).(string)
	return component == componentFrontend
}

var (
	bytesPerSecond = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_bytes_processed_per_seconds",
		Help:      "Distribution of bytes processed per second for LogQL queries.",
		// 50MB 100MB 200MB 400MB 600MB 800MB 1GB 2GB 3GB 4GB 5GB 6GB 7GB 8GB 9GB 10GB 15GB 20GB 30GB, 40GB 50GB 60GB
		Buckets: []float64{50 * 1e6, 100 * 1e6, 400 * 1e6, 600 * 1e6, 800 * 1e6, 1 * 1e9, 2 * 1e9, 3 * 1e9, 4 * 1e9, 5 * 1e9, 6 * 1e9, 7 * 1e9, 8 * 1e9, 9 * 1e9, 10 * 1e9, 15 * 1e9, 20 * 1e9, 30 * 1e9, 40 * 1e9, 50 * 1e9, 60 * 1e9},
	}, []string{"status_code", "type", "range", "latency_type", "sharded"})
	bytesProcessedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_bytes_processed_total",
		Help:      "Total number of bytes processed by LogQL queries, partitioned by tenant. Bytes from multi-tenant queries are split equally across the queried tenants and carry multi_tenant=\"true\".",
	}, []string{"tenant", "multi_tenant"})
	execLatency = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_latency_seconds",
		Help:      "Distribution of latency for LogQL queries.",
		// 0.25 0.5 1 2 4 8 16 32 64 128
		Buckets: prometheus.ExponentialBuckets(0.250, 2, 10),
	}, []string{"status_code", "type", "range"})
	chunkDownloadLatency = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_chunk_download_latency_seconds",
		Help:      "Distribution of chunk downloads latency for LogQL queries.",
		// 0.25 0.5 1 2 4 8 16 32 64 128
		Buckets: prometheus.ExponentialBuckets(0.250, 2, 10),
	}, []string{"status_code", "type", "range"})
	duplicatesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_duplicates_total",
		Help:      "Total count of duplicates found while executing LogQL queries.",
	})
	chunkDownloadedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_downloaded_chunk_total",
		Help:      "Total count of chunks downloaded found while executing LogQL queries.",
	}, []string{"status_code", "type", "range"})
	chunkFetchFailuresTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_chunk_fetch_failures_total",
		Help:      "Total count of chunks that failed to be fetched while executing LogQL queries.",
	}, []string{"status_code", "type", "range"})
	queriesWithChunkFetchFailuresTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_queries_with_chunk_fetch_failures_total",
		Help:      "Total count of LogQL queries that had at least one chunk fetch failure.",
	}, []string{"status_code", "type", "range"})
	ingesterLineTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: constants.Loki,
		Name:      "logql_querystats_ingester_sent_lines_total",
		Help:      "Total count of lines sent from ingesters while executing LogQL queries.",
	})

	bytePerSecondMetricUsage = analytics.NewStatistics("query_metric_bytes_per_second")
	bytePerSecondLogUsage    = analytics.NewStatistics("query_log_bytes_per_second")
	linePerSecondMetricUsage = analytics.NewStatistics("query_metric_lines_per_second")
	linePerSecondLogUsage    = analytics.NewStatistics("query_log_lines_per_second")
)

func RecordRangeAndInstantQueryMetrics(
	ctx context.Context,
	log log.Logger,
	p Params,
	status string,
	stats logql_stats.Result,
	result promql_parser.Value,
	err error,
) {
	var (
		logger        = fixLogger(ctx, log)
		rangeType     = GetRangeType(p)
		rt            = string(rangeType)
		latencyType   = latencyTypeFast
		returnedLines = 0
		queryTags, _  = ctx.Value(httpreq.QueryTagsHTTPHeader).(string) // it's ok to be empty.
	)

	queryType, queryTypeErr := QueryType(p.GetExpression())
	if queryTypeErr != nil {
		level.Warn(logger).Log("msg", "error parsing query type", "err", queryTypeErr)
	}

	// datasample queries are executed with limited roundtripper
	if queryType == QueryTypeFilter && strings.Contains(queryTags, "datasample") {
		queryType = QueryTypeLimited
	}

	resultCache := stats.Caches.Result

	if queryType == QueryTypeMetric && rangeType == InstantType {
		resultCache = stats.Caches.InstantMetricResult
	}

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	if result != nil && result.Type() == logqlmodel.ValueTypeStreams {
		returnedLines = int(result.(logqlmodel.Streams).Lines())
	}

	var (
		query       = p.QueryString()
		hashedQuery = util.HashedQuery(query)
	)

	logValues := make([]interface{}, 0, 50)

	var bloomRatio float64 // what % are filtered
	if stats.Index.TotalChunks > 0 {
		bloomRatio = float64(stats.Index.TotalChunks-stats.Index.PostFilterChunks) / float64(stats.Index.TotalChunks)
	}

	logValues = append(logValues, []interface{}{
		"latency", latencyType, // this can be used to filter log lines.
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"query", query,
		"query_hash", hashedQuery,
		"query_type", queryType,
		"range_type", rt,
		"length", p.End().Sub(p.Start()),
		"start_delta", time.Since(p.Start()),
		"end_delta", time.Since(p.End()),
		"step", p.Step(),
		"duration", logql_stats.ConvertSecondsToNanoseconds(stats.Summary.ExecTime),
		"status", status,
		"limit", p.Limit(),
		"returned_lines", returnedLines,
		"throughput", util.HumanizeBytes(uint64(stats.Summary.BytesProcessedPerSecond)),
		"total_bytes", util.HumanizeBytes(uint64(stats.Summary.TotalBytesProcessed)),
		"total_bytes_structured_metadata", util.HumanizeBytes(uint64(stats.Summary.TotalStructuredMetadataBytesProcessed)),
		"lines_per_second", stats.Summary.LinesProcessedPerSecond,
		"total_lines", stats.Summary.TotalLinesProcessed,
		"post_filter_lines", stats.Summary.TotalPostFilterLines,
		"total_entries", stats.Summary.TotalEntriesReturned,
		"store_chunks_download_time", stats.ChunksDownloadTime(),
		"dataobj_sections_resolution_max_time", stats.DataobjSectionsResolutionMaxTime(),
		"dataobj_logs_compacted_objects_count", stats.Querier.Store.Dataobj.LogsCompactedObjectsCount,
		"dataobj_logs_uncompacted_objects_count", stats.Querier.Store.Dataobj.LogsUncompactedObjectsCount,
		"dataobj_index_compacted_objects_count", stats.Querier.Store.Dataobj.IndexCompactedObjectsCount,
		"dataobj_index_uncompacted_objects_count", stats.Querier.Store.Dataobj.IndexUncompactedObjectsCount,
		"dataobj_index_objects_resolved_from_cache_count", stats.Querier.Store.Dataobj.IndexObjectsResolvedFromCacheCount,
		"dataobj_logs_downloaded_bytes", stats.Querier.Store.Dataobj.LogsDownloadedBytes,
		"dataobj_index_downloaded_bytes", stats.Querier.Store.Dataobj.IndexDownloadedBytes,
		"dataobj_bloom_checked_sections_count", stats.Querier.Store.Dataobj.BloomCheckedSectionsCount,
		"dataobj_bloom_pruned_sections_count", stats.Querier.Store.Dataobj.BloomPrunedSectionsCount,
		"dataobj_bloom_ambiguous_sections_count", stats.Querier.Store.Dataobj.BloomAmbiguousSectionsCount,
		"dataobj_time_range_hint_checked_sections_count", stats.Querier.Store.Dataobj.TimeRangeHintCheckedSectionsCount,
		"dataobj_time_range_hint_pruned_sections_count", stats.Querier.Store.Dataobj.TimeRangeHintPrunedSectionsCount,
		"queue_time", logql_stats.ConvertSecondsToNanoseconds(stats.Summary.QueueTime),
		"querier_exec_time", logql_stats.ConvertSecondsToNanoseconds(stats.Querier.QuerierExecTime),
		"splits", stats.Summary.Splits,
		"shards", stats.Summary.Shards,
		"stream_first_queries", stats.Summary.StreamFirstQueries,
		"timestamp_first_queries", stats.Summary.TimestampFirstQueries,
		"query_referenced_structured_metadata", stats.QueryReferencedStructuredMetadata(),
		"pipeline_wrapper_filtered_lines", stats.PipelineWrapperFilteredLines(),
		"chunk_refs_fetch_time", stats.ChunkRefsFetchTime(),
		"cache_chunk_req", stats.Caches.Chunk.EntriesRequested,
		"cache_chunk_hit", stats.Caches.Chunk.EntriesFound,
		"cache_chunk_bytes_stored", stats.Caches.Chunk.BytesSent,
		"cache_chunk_bytes_fetched", stats.Caches.Chunk.BytesReceived,
		"cache_chunk_download_time", stats.Caches.Chunk.CacheDownloadTime(),
		"cache_index_req", stats.Caches.Index.EntriesRequested,
		"cache_index_hit", stats.Caches.Index.EntriesFound,
		"cache_index_download_time", stats.Caches.Index.CacheDownloadTime(),
		"cache_stats_results_req", stats.Caches.StatsResult.EntriesRequested,
		"cache_stats_results_hit", stats.Caches.StatsResult.EntriesFound,
		"cache_stats_results_download_time", stats.Caches.StatsResult.CacheDownloadTime(),
		"cache_volume_results_req", stats.Caches.VolumeResult.EntriesRequested,
		"cache_volume_results_hit", stats.Caches.VolumeResult.EntriesFound,
		"cache_volume_results_download_time", stats.Caches.VolumeResult.CacheDownloadTime(),
		"cache_result_req", resultCache.EntriesRequested,
		"cache_result_hit", resultCache.EntriesFound,
		"cache_result_download_time", resultCache.CacheDownloadTime(),
		"cache_result_query_length_served", resultCache.CacheQueryLengthServed(),
		// The total of chunk reference fetched from index.
		"ingester_chunk_refs", stats.Ingester.Store.GetTotalChunksRef(),
		// Total number of chunks fetched.
		"ingester_chunk_downloaded", stats.Ingester.Store.GetTotalChunksDownloaded(),
		// Total of chunks matched by the query from ingesters.
		"ingester_chunk_matches", stats.Ingester.GetTotalChunksMatched(),
		// Total ingester reached for this query.
		"ingester_requests", stats.Ingester.GetTotalReached(),
		// Total time querier spent waiting on ingester gRPC Recv().
		"ingester_recv_wait_time", logql_stats.ConvertSecondsToNanoseconds(stats.Ingester.RecvWaitTime),
		// Total bytes processed but was already in memory (found in the headchunk). Includes structured metadata bytes.
		"ingester_chunk_head_bytes", util.HumanizeBytes(uint64(stats.Ingester.Store.Chunk.GetHeadChunkBytes())),
		// Total bytes of compressed chunks (blocks) processed.
		"ingester_chunk_compressed_bytes", util.HumanizeBytes(uint64(stats.Ingester.Store.Chunk.GetCompressedBytes())),
		// Total bytes decompressed and processed from chunks. Includes structured metadata bytes.
		"ingester_chunk_decompressed_bytes", util.HumanizeBytes(uint64(stats.Ingester.Store.Chunk.GetDecompressedBytes())),
		// Total lines post filtering.
		"ingester_post_filter_lines", stats.Ingester.Store.Chunk.GetPostFilterLines(),
		// Time spent being blocked on congestion control.
		"congestion_control_latency", stats.CongestionControlLatency(),
		"index_total_chunks", stats.Index.TotalChunks,
		"index_post_bloom_filter_chunks", stats.Index.PostFilterChunks,
		"index_bloom_filter_ratio", fmt.Sprintf("%.2f", bloomRatio),
		"index_used_bloom_filters", stats.Index.UsedBloomFilters,
		"index_shard_resolver_duration", time.Duration(stats.Index.ShardsDuration),
		"index_bloom_filter_time", logql_stats.ConvertSecondsToNanoseconds(stats.Index.BloomFilterTime),
		"index_chunk_refs_lookup_time", logql_stats.ConvertSecondsToNanoseconds(stats.Index.ChunkRefsLookupTime),
		"chunk_fetch_failures", stats.TotalChunkFetchFailures(),
	}...)

	if stats.Summary.EstimatedQueryBytes > 0 {
		logValues = append(logValues, "estimated_query_bytes", util.HumanizeBytes(uint64(stats.Summary.EstimatedQueryBytes)))
	}

	if stats.Summary.IntermediateSeriesPeak > 0 {
		logValues = append(logValues, "intermediate_series_peak", stats.Summary.IntermediateSeriesPeak)
	}

	logValues = appendLoglineStats(logValues, stats)

	if r, ok := result.(CountMinSketchVector); ok {
		cardinalityEstimate := r.F.HyperLogLog.Estimate()
		logValues = append(logValues, "cardinality_estimate", cardinalityEstimate)
	}

	logValues = append(logValues, httpreq.TagsToKeyValues(queryTags)...)

	if httpreq.ExtractHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader) == "true" {
		logValues = append(logValues, "disable_pipeline_wrappers", "true")
	} else {
		logValues = append(logValues, "disable_pipeline_wrappers", "false")
	}

	// Query is eligible for bloom filtering
	if hasMatchEqualLabelFilterBeforeParser(p) {
		logValues = append(logValues, "has_labelfilter_before_parser", "true")
	} else {
		logValues = append(logValues, "has_labelfilter_before_parser", "false")
	}

	// Add querier-specific metrics: total stream count
	// This is only logged from the querier component, not from the frontend
	// (where stats are merged and this value would be inaccurate)
	if !isFrontendContext(ctx) && stats.Index.TotalStreams > 0 {
		logValues = append(logValues, "index_total_streams", stats.Index.TotalStreams)
	}

	// Add frontend-specific metrics: approximate result size, streams count, lines count
	// These are available when logging from the frontend component
	if result != nil {
		resultSize := calculateResultSize(result)
		if resultSize > 0 {
			// approx_result_size is an estimate of the result size in bytes (without serialization)
			logValues = append(logValues, "approx_result_size", util.HumanizeBytes(uint64(resultSize)))
		}

		// Extract stream and line counts for log queries
		if streams, ok := result.(logqlmodel.Streams); ok {
			logValues = append(logValues,
				"result_streams_count", len(streams),
				"result_lines_count", streams.Lines(),
			)
		}
	}

	if err != nil {
		category, reason := server.ClassifyFailure(err)
		logValues = append(logValues, "err", err, "failure_category", category, "failure_reason", reason)
	}

	level.Info(logger).Log(
		logValues...,
	)

	sharded := strconv.FormatBool(false)
	if stats.Summary.Shards > 1 {
		sharded = strconv.FormatBool(true)
	}

	bytesPerSecond.WithLabelValues(status, queryType, rt, latencyType, sharded).
		Observe(float64(stats.Summary.BytesProcessedPerSecond))
	// Record per-tenant query bytes. For multi-tenant queries the aggregated byte total
	// is divided evenly across the tenants in the request, since the stats are not broken
	// down per tenant. This keeps the sum across tenants equal to the actual bytes
	// processed. TenantIDs returns a normalized (sorted, de-duplicated) list.
	//
	// The multi-tenant share is labelled multi_tenant="true" so consumers can tell it
	// apart from single-tenant usage. Single-tenant queries use an empty value, which
	// Prometheus treats as an absent label, so their series are unchanged.
	if tenantIDs, err := tenant.TenantIDs(ctx); err == nil && len(tenantIDs) > 0 {
		multiTenant := ""
		if len(tenantIDs) > 1 {
			multiTenant = "true"
		}
		bytesPerTenant := float64(stats.Summary.TotalBytesProcessed) / float64(len(tenantIDs))
		for _, tenantID := range tenantIDs {
			bytesProcessedTotal.WithLabelValues(tenantID, multiTenant).Add(bytesPerTenant)
		}
	}
	execLatency.WithLabelValues(status, queryType, rt).
		Observe(stats.Summary.ExecTime)
	chunkDownloadLatency.WithLabelValues(status, queryType, rt).
		Observe(stats.ChunksDownloadTime().Seconds())
	duplicatesTotal.Add(float64(stats.TotalDuplicates()))
	chunkDownloadedTotal.WithLabelValues(status, queryType, rt).
		Add(float64(stats.TotalChunksDownloaded()))
	if failures := stats.TotalChunkFetchFailures(); failures > 0 {
		chunkFetchFailuresTotal.WithLabelValues(status, queryType, rt).Add(float64(failures))
		queriesWithChunkFetchFailuresTotal.WithLabelValues(status, queryType, rt).Inc()
	}
	ingesterLineTotal.Add(float64(stats.Ingester.TotalLinesSent))

	recordUsageStats(queryType, stats)
}

func hasMatchEqualLabelFilterBeforeParser(p Params) bool {
	filters := syntax.ExtractLabelFiltersBeforeParser(p.GetExpression())
	if len(filters) == 0 {
		return false
	}
	for _, f := range filters {
		if !syntax.IsMatchEqualFilterer(f.LabelFilterer) {
			return false
		}
	}
	return true
}

func RecordLabelQueryMetrics(
	ctx context.Context,
	log log.Logger,
	start, end time.Time,
	label, query, status string,
	stats logql_stats.Result,
) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeLabels
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	level.Info(logger).Log(
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"splits", stats.Summary.Splits,
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"label", label,
		"query", query,
		"query_hash", util.HashedQuery(query),
		"total_entries", stats.Summary.TotalEntriesReturned,
		"cache_label_results_req", stats.Caches.LabelResult.EntriesRequested,
		"cache_label_results_hit", stats.Caches.LabelResult.EntriesFound,
		"cache_label_results_stored", stats.Caches.LabelResult.EntriesStored,
		"cache_label_results_download_time", stats.Caches.LabelResult.CacheDownloadTime(),
		"cache_label_results_query_length_served", stats.Caches.LabelResult.CacheQueryLengthServed(),
	)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

// fixLogger forces the given logger to include a caller=metrics.go kv pair.
// The given logger might be a spanlogger instance, in which case it only logs caller=spanlogger.go:<line>.
// We use `caller=metrics.go` when querying our logs for performance issues, and some logs were missing.
func fixLogger(ctx context.Context, logger log.Logger) log.Logger {
	nl := util_log.WithContext(ctx, logger)
	if _, ok := logger.(*spanlogger.SpanLogger); ok {
		return log.With(nl, "caller", "metrics.go")
	}
	return nl
}

func PrintMatches(matches []string) string {
	// not using comma (,) as separator as matcher may already have comma (e.g: `{a="b", c="d"}`)
	return strings.Join(matches, ":")
}

func RecordSeriesQueryMetrics(ctx context.Context, log log.Logger, start, end time.Time, match []string, status string, shards []string, stats logql_stats.Result) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeSeries
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	shard := extractShard(shards)

	logValues := make([]interface{}, 0, 15)
	logValues = append(logValues,
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"splits", stats.Summary.Splits,
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"match", PrintMatches(match),
		"query_hash", util.HashedQuery(PrintMatches(match)),
		"total_entries", stats.Summary.TotalEntriesReturned,
		"cache_series_results_req", stats.Caches.SeriesResult.EntriesRequested,
		"cache_series_results_hit", stats.Caches.SeriesResult.EntriesFound,
		"cache_series_results_stored", stats.Caches.SeriesResult.EntriesStored,
		"cache_series_results_download_time", stats.Caches.SeriesResult.CacheDownloadTime(),
		"cache_series_results_query_length_served", stats.Caches.SeriesResult.CacheQueryLengthServed(),
	)

	if shard != nil {
		logValues = append(logValues,
			"shard_num", shard.Shard,
			"shard_count", shard.Of,
		)
	}

	level.Info(logger).Log(logValues...)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

func RecordStatsQueryMetrics(ctx context.Context, log log.Logger, start, end time.Time, query string, status string, stats logql_stats.Result) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeStats
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	logValues := make([]interface{}, 0, 15)
	logValues = append(logValues,
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"query", query,
		"query_hash", util.HashedQuery(query),
		"total_entries", stats.Summary.TotalEntriesReturned)
	level.Info(logger).Log(logValues...)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

// appendLoglineStats adds the logline index fields for queries that went
// through the logline query-frontend middleware.
func appendLoglineStats(logValues []interface{}, stats logql_stats.Result) []interface{} {
	l := stats.Logline
	if l == nil {
		return logValues
	}
	logValues = append(logValues, "logline_outcome", l.Outcome)
	// A query skipped before the hint lookup has no other logline stats.
	if l.HintStatus == "" {
		return logValues
	}

	logValues = append(logValues,
		"logline_hint_status", l.HintStatus,
		"logline_hint_lookup_time", time.Duration(l.HintLookupTime),
		"logline_hint_wait_time", time.Duration(l.HintWaitTime),
		"logline_hint_ranges", l.HintRanges,
		"logline_hint_ranges_duration", time.Duration(l.HintRangesDuration),
		"logline_skipped_requests", l.SkippedRequests,
		"logline_narrowed_requests", l.NarrowedRequests,
		"logline_passthrough_requests", l.PassthroughRequests,
		"logline_object_requests", l.ObjectRequests,
		"logline_io_bytes", util.HumanizeBytes(uint64(l.IOBytes)),
		"logline_io_wait", time.Duration(l.IOWait),
		"shard_planned_chunks", l.PlannedChunks,
		"logline_scanned_chunks", l.ScannedChunks,
	)
	// Missing when no split went through shard planning, for example when the
	// results cache answered the whole query.
	if l.PlannedChunks > 0 {
		logValues = append(logValues, "logline_chunk_filter_ratio", fmt.Sprintf("%.2f", l.ChunkFilterRatio))
	}
	return logValues
}

func RecordLoglineIndexQueryMetrics(
	ctx context.Context,
	log log.Logger,
	start, end time.Time,
	query string,
	status string,
	stats logql_stats.Result,
	hintStats *logproto.HintQueryStats,
) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeLoglineIndex
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	logValues := make([]interface{}, 0, 15)
	logValues = append(logValues,
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"query", query,
		"query_hash", util.HashedQuery(query),
		"total_entries", stats.Summary.TotalEntriesReturned,
	)
	if hintStats != nil {
		logValues = append(logValues,
			"logline_object_requests", hintStats.ObjectStorageRequests,
			"logline_io_bytes", util.HumanizeBytes(uint64(hintStats.TotalIOBytes)),
			"logline_io_wait", hintStats.TotalIOWait,
		)
	}
	level.Info(logger).Log(logValues...)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

func RecordShardsQueryMetrics(
	ctx context.Context,
	log log.Logger,
	start,
	end time.Time,
	query string,
	targetBytesPerShard uint64,
	status string,
	shards int,
	stats logql_stats.Result,
) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeShards
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	var bloomRatio float64 // what % are filtered
	if stats.Index.TotalChunks > 0 {
		bloomRatio = float64(stats.Index.TotalChunks-stats.Index.PostFilterChunks) / float64(stats.Index.TotalChunks)
	}
	logValues := make([]interface{}, 0, 15)
	logValues = append(logValues,
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"query", query,
		"query_hash", util.HashedQuery(query),
		"target_bytes_per_shard", datasize.ByteSize(targetBytesPerShard).HumanReadable(),
		"shards", shards,
		"index_total_chunks", stats.Index.TotalChunks,
		"index_total_streams", stats.Index.TotalStreams,
		"index_post_bloom_filter_chunks", stats.Index.PostFilterChunks,
		"index_bloom_filter_ratio", fmt.Sprintf("%.2f", bloomRatio),
	)

	level.Info(logger).Log(logValues...)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

func RecordVolumeQueryMetrics(ctx context.Context, log log.Logger, start, end time.Time, query string, limit uint32, step time.Duration, status string, stats logql_stats.Result) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeVolume
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	rangeType := "range"
	if step == 0 {
		rangeType = "instant"
	}

	level.Info(logger).Log(
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"query", query,
		"query_hash", util.HashedQuery(query),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"range_type", rangeType,
		"step", step,
		"limit", limit,
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"splits", stats.Summary.Splits,
		"total_entries", stats.Summary.TotalEntriesReturned,
		// cache is accumulated by middleware used by the frontend only; logs from the queriers will not show cache stats
		"cache_volume_results_req", stats.Caches.VolumeResult.EntriesRequested,
		"cache_volume_results_hit", stats.Caches.VolumeResult.EntriesFound,
		"cache_volume_results_stored", stats.Caches.VolumeResult.EntriesStored,
		"cache_volume_results_download_time", stats.Caches.VolumeResult.CacheDownloadTime(),
		"cache_volume_results_query_length_served", stats.Caches.VolumeResult.CacheQueryLengthServed(),
	)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

func RecordDetectedFieldsQueryMetrics(ctx context.Context, log log.Logger, start, end time.Time, query string, status string, stats logql_stats.Result) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeVolume
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	level.Info(logger).Log(
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"query", query,
		"query_hash", util.HashedQuery(query),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"length", end.Sub(start),
		"status", status,
		// "duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
	)
	// TODO(twhitney): add stats and exec time
	// execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}

func recordUsageStats(queryType string, stats logql_stats.Result) {
	if queryType == QueryTypeMetric {
		bytePerSecondMetricUsage.Record(float64(stats.Summary.BytesProcessedPerSecond))
		linePerSecondMetricUsage.Record(float64(stats.Summary.LinesProcessedPerSecond))
	} else {
		bytePerSecondLogUsage.Record(float64(stats.Summary.BytesProcessedPerSecond))
		linePerSecondLogUsage.Record(float64(stats.Summary.LinesProcessedPerSecond))
	}
}

func QueryType(expr syntax.Expr) (string, error) {
	switch e := expr.(type) {
	case syntax.SampleExpr:
		return QueryTypeMetric, nil
	case syntax.LogSelectorExpr:
		if e.HasFilter() {
			return QueryTypeFilter, nil
		}
		return QueryTypeLimited, nil
	default:
		return "", nil
	}
}

func extractShard(shards []string) *astmapper.ShardAnnotation {
	if len(shards) == 0 {
		return nil
	}

	var shard astmapper.ShardAnnotation
	shard, err := astmapper.ParseShard(shards[0])
	if err != nil {
		return nil
	}

	return &shard
}

// calculateResultSize calculates an approximate estimate of the result size in bytes
// without serialization by summing up the actual data sizes plus estimated JSON overhead.
// This is an approximation and may not match the exact serialized size. Used for frontend logging.
func calculateResultSize(result promql_parser.Value) int {
	if result == nil {
		return 0
	}

	switch v := result.(type) {
	case logqlmodel.Streams:
		var size int
		for _, stream := range v {
			size += len(stream.Labels) // Stream labels
			size += 20
			for _, entry := range stream.Entries {
				size += len(entry.Line) // Entry line content
				size += 20              // Timestamp as string (~20 bytes for RFC3339Nano)
				size += 10              // JSON overhead for entry array (~10 bytes: ["timestamp","line"])
				for _, label := range entry.StructuredMetadata {
					size += len(label.Name) + len(label.Value) + 10 // +10 for JSON overhead
				}
				for _, label := range entry.Parsed {
					size += len(label.Name) + len(label.Value) + 10 // +10 for JSON overhead
				}
			}
		}
		size += 2 // Account for [] brackets
		return size
	case promql.Vector:
		var size int
		for _, sample := range v {
			size += estimateLabelsSize(sample.Metric) // Metric labels
			size += 30                                // Value array: [timestamp, value] (~30 bytes)
			size += 15                                // JSON object overhead (~15 bytes)
		}
		size += 2 // Account for [] brackets
		return size
	case promql.Matrix:
		var size int
		for _, series := range v {
			size += estimateLabelsSize(series.Metric) // Metric labels
			size += 10                                // Values array overhead
			size += len(series.Floats) * 20           // Each data point (~20 bytes: [timestamp, value])
			size += 15                                // JSON object overhead (~15 bytes)
		}
		size += 2 // Account for [] brackets
		return size
	case promql.Scalar:
		return 30 // Scalar: [timestamp, value] (~30 bytes)
	case promql.String:
		return 20 + len(v.V) // String: [timestamp, value] (~20 bytes + string length)
	default:
		return 0 // For unknown types, return 0
	}
}

// estimateLabelsSize estimates the JSON size of labels
func estimateLabelsSize(lbs labels.Labels) int {
	if lbs.Len() == 0 {
		return 2 // Account for {} brackets
	}
	var size int
	size += 2 // Account for {} brackets
	lbs.Range(func(label labels.Label) {
		size += len(label.Name) + len(label.Value) + 5 // "name":"value",
	})
	return size
}

func RecordDetectedLabelsQueryMetrics(ctx context.Context, log log.Logger, start time.Time, end time.Time, query string, status string, stats logql_stats.Result) {
	var (
		logger      = fixLogger(ctx, log)
		latencyType = latencyTypeFast
		queryType   = QueryTypeVolume
	)

	// Tag throughput metric by latency type based on a threshold.
	// Latency below the threshold is fast, above is slow.
	if stats.Summary.ExecTime > slowQueryThresholdSecond {
		latencyType = latencyTypeSlow
	}

	rangeType := "range"

	level.Info(logger).Log(
		"api", "detected_labels",
		"latency", latencyType,
		"query_type", queryType,
		"user_agent", httpreq.ExtractHeader(ctx, "User-Agent"),
		"query", query,
		"query_hash", util.HashedQuery(query),
		"start", start.Format(time.RFC3339Nano),
		"end", end.Format(time.RFC3339Nano),
		"start_delta", time.Since(start),
		"end_delta", time.Since(end),
		"range_type", rangeType,
		"length", end.Sub(start),
		"duration", time.Duration(int64(stats.Summary.ExecTime*float64(time.Second))),
		"status", status,
		"splits", stats.Summary.Splits,
		"total_entries", stats.Summary.TotalEntriesReturned,
		// cache is accumulated by middleware used by the frontend only; logs from the queriers will not show cache stats
		// "cache_volume_results_req", stats.Caches.VolumeResult.EntriesRequested,
		// "cache_volume_results_hit", stats.Caches.VolumeResult.EntriesFound,
		// "cache_volume_results_stored", stats.Caches.VolumeResult.EntriesStored,
		// "cache_volume_results_download_time", stats.Caches.VolumeResult.CacheDownloadTime(),
		// "cache_volume_results_query_length_served", stats.Caches.VolumeResult.CacheQueryLengthServed(),
	)

	execLatency.WithLabelValues(status, queryType, "").Observe(stats.Summary.ExecTime)
}
