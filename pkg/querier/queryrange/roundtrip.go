package queryrange

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/user"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	logutil "github.com/grafana/loki/v3/pkg/util/log"
	valid "github.com/grafana/loki/v3/pkg/validation"
)

const (
	// Parallelize the index stats requests, so it doesn't send a huge request to a single index-gw (i.e. {app=~".+"} for 30d).
	// Cached stats are reused for sub-ranges of a split without prorating chunks and streams, so we split the stats request in 8h intervals to limit their overcount.
	indexStatsQuerySplitInterval = 8 * time.Hour

	// Limited queries only need to fetch up to the requested line limit worth of logs,
	// Our defaults for splitting and parallelism are much too aggressive for large customers and result in
	// potentially GB of logs being returned by all the shards and splits which will overwhelm the frontend
	// Therefore we force max parallelism to `1` so that these queries are executed sequentially.
	// Below we also fix the number of shards to a static number.
	limitedQuerySplits = 1
)

// Config is the configuration for the queryrange tripperware
type Config struct {
	base.Config                  `yaml:",inline"`
	Transformer                  UserIDTransformer        `yaml:"-"`
	CacheIndexStatsResults       bool                     `yaml:"cache_index_stats_results"`
	StatsCacheConfig             IndexStatsCacheConfig    `yaml:"index_stats_results_cache" doc:"description=If a cache config is not specified and cache_index_stats_results is true, the config for the results cache is used."`
	CacheVolumeResults           bool                     `yaml:"cache_volume_results"`
	VolumeCacheConfig            VolumeCacheConfig        `yaml:"volume_results_cache" doc:"description=If a cache config is not specified and cache_volume_results is true, the config for the results cache is used."`
	CacheInstantMetricResults    bool                     `yaml:"cache_instant_metric_results"`
	InstantMetricCacheConfig     InstantMetricCacheConfig `yaml:"instant_metric_results_cache" doc:"description=If a cache config is not specified and cache_instant_metric_results is true, the config for the results cache is used."`
	InstantMetricQuerySplitAlign bool                     `yaml:"instant_metric_query_split_align" doc:"description=Whether to align the splits of instant metric query with splitByInterval and query's exec time. Useful when instant_metric_cache is enabled"`
	CacheSeriesResults           bool                     `yaml:"cache_series_results"`
	SeriesCacheConfig            SeriesCacheConfig        `yaml:"series_results_cache" doc:"description=If series_results_cache is not configured and cache_series_results is true, the config for the results cache is used."`
	CacheLabelResults            bool                     `yaml:"cache_label_results"`
	LabelsCacheConfig            LabelsCacheConfig        `yaml:"label_results_cache" doc:"description=If label_results_cache is not configured and cache_label_results is true, the config for the results cache is used."`

	// DataObjEnabled and DataObjStorageLag mirror -dataobj.enabled and -dataobj.storage-lag.
	DataObjEnabled    bool          `yaml:"-"`
	DataObjStorageLag time.Duration `yaml:"-"`

	// DataObjMaxOverReadFactor sets the shard cap of a query that prefers data objects. The cap is
	// this factor times the largest shard bucket count among the tenants of the query. It is never
	// more than valid.MaxShardFactor.
	//
	// When a query has more shards than a data object has buckets, several shards read the same
	// bucket. The query then over-reads data by up to this factor for the tenant with the most
	// buckets. A tenant with fewer buckets over-reads by more.
	//
	// The factor must be a power of two from 1 to valid.MaxShardFactor. Bucket counts are powers of
	// two, so the cap is a power of two too. The power-of-two strategy needs a power-of-two shard
	// count.
	DataObjMaxOverReadFactor int `yaml:"dataobj_max_over_read_factor" category:"experimental"`

	// DataObjMinSplitInterval is the smallest split interval of a query that prefers data objects.
	// Time splitting raises a smaller interval to this value. It rounds a larger interval up to a
	// multiple of this value. It does not turn splitting on for a query whose tenants all turn it
	// off. It must be greater than 0.
	DataObjMinSplitInterval time.Duration `yaml:"dataobj_min_split_interval" category:"experimental"`

	// DataObjPlanOverrideEnabled makes the query-frontend read DataObjPlanHeader. The header sets
	// the splits, shards and parallelism of a metric range query that prefers data objects.
	DataObjPlanOverrideEnabled bool `yaml:"dataobj_plan_override_enabled" category:"experimental"`

	// DataObjPlanner plans the splits and shards of metric queries that prefer data objects.
	DataObjPlanner DataObjPlannerConfig `yaml:"dataobj_planner" category:"experimental"`

	// now overrides time.Now in tests. A nil now means time.Now.
	now func() time.Time
}

// RegisterFlags adds the flags required to configure this flag set.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.Config.RegisterFlags(f)
	f.BoolVar(&cfg.CacheIndexStatsResults, "querier.cache-index-stats-results", true, "Cache index stats query results.")
	cfg.StatsCacheConfig.RegisterFlags(f)
	f.BoolVar(&cfg.CacheVolumeResults, "querier.cache-volume-results", true, "Cache volume query results.")
	cfg.VolumeCacheConfig.RegisterFlags(f)
	f.BoolVar(&cfg.CacheInstantMetricResults, "querier.cache-instant-metric-results", false, "Cache instant metric query results.")
	cfg.InstantMetricCacheConfig.RegisterFlags(f)
	f.BoolVar(&cfg.InstantMetricQuerySplitAlign, "querier.instant-metric-query-split-align", false, "Align the instant metric splits with splityByInterval and query's exec time.")
	f.BoolVar(&cfg.CacheSeriesResults, "querier.cache-series-results", true, "Cache series query results.")
	cfg.SeriesCacheConfig.RegisterFlags(f)
	f.BoolVar(&cfg.CacheLabelResults, "querier.cache-label-results", true, "Cache label query results.")
	cfg.LabelsCacheConfig.RegisterFlags(f)
	f.IntVar(&cfg.DataObjMaxOverReadFactor, "querier.dataobj-max-over-read-factor", defaultDataObjMaxOverReadFactor, fmt.Sprintf("Experimental: The over-read factor of a query that prefers data objects. It sets the maximum number of shards to this value times the number of shard buckets of the tenant. Must be a power of two from 1 to %d.", valid.MaxShardFactor))
	f.DurationVar(&cfg.DataObjMinSplitInterval, "querier.dataobj-min-split-interval", metastore.MetastoreWindowSize, "Experimental: The minimum split interval of a query that prefers data objects. A longer interval is rounded up to a multiple of this value. Must be greater than 0.")
	f.BoolVar(&cfg.DataObjPlanOverrideEnabled, "querier.dataobj-plan-override-enabled", false, fmt.Sprintf("Experimental: Read the %s header of metric range queries that prefer data objects. The header sets the splits, shards and parallelism of the query, for example splits=8,shards=16,parallelism=4. Shards must be a power of two up to %d, and splits must not be shorter than the longest range vector of the query. The query then skips the results cache, the query size limits and the parallelism limits of the tenant.", DataObjPlanHeader, valid.MaxShardFactor))
	cfg.DataObjPlanner.RegisterFlagsWithPrefix("querier.dataobj-planner.", f)
}

// Validate validates the config.
func (cfg *Config) Validate() error {
	if err := cfg.Config.Validate(); err != nil {
		return err
	}

	factor := cfg.DataObjMaxOverReadFactor
	if factor < 1 || factor > valid.MaxShardFactor || factor&(factor-1) != 0 {
		return errors.Errorf("invalid dataobj_max_over_read_factor: %d is not a power of two from 1 to %d", factor, valid.MaxShardFactor)
	}
	if cfg.DataObjMinSplitInterval <= 0 {
		return errors.Errorf("invalid dataobj_min_split_interval: %s is not greater than 0", cfg.DataObjMinSplitInterval)
	}
	if err := cfg.DataObjPlanner.Validate(); err != nil {
		return err
	}

	if cfg.CacheIndexStatsResults {
		if err := cfg.StatsCacheConfig.Validate(); err != nil {
			return errors.Wrap(err, "invalid index_stats_results_cache config")
		}
	}
	return nil
}

// Stopper gracefully shutdown resources created
type Stopper interface {
	Stop()
}

type StopperWrapper []Stopper

// Stop gracefully shutdowns created resources
func (s StopperWrapper) Stop() {
	for _, stopper := range s {
		if stopper != nil {
			stopper.Stop()
		}
	}
}

func newResultsCacheFromConfig(cfg base.ResultsCacheConfig, registerer prometheus.Registerer, log log.Logger, cacheType stats.CacheType) (cache.Cache, error) {
	if !cache.IsCacheConfigured(cfg.CacheConfig) {
		return nil, errors.Errorf("%s cache is not configured", cacheType)
	}

	c, err := cache.New(cfg.CacheConfig, registerer, log, cacheType, constants.Loki)
	if err != nil {
		return nil, err
	}

	if cfg.Compression == "snappy" {
		c = cache.NewSnappy(c, log)
	}

	return c, nil
}

// NewMiddleware returns a Middleware configured with middlewares to align, split and cache requests.
func NewMiddleware(
	cfg Config,
	engineOpts logql.EngineOpts,
	iqo util.IngesterQueryOptions,
	log log.Logger,
	limits Limits,
	schema config.SchemaConfig,
	cacheGenNumLoader base.CacheGenNumberLoader,
	retentionEnabled bool,
	registerer prometheus.Registerer,
	metricsNamespace string,
) (base.Middleware, Stopper, error) {
	metrics := NewMetrics(registerer, metricsNamespace)

	var (
		resultsCache       cache.Cache
		statsCache         cache.Cache
		volumeCache        cache.Cache
		instantMetricCache cache.Cache
		seriesCache        cache.Cache
		labelsCache        cache.Cache
		err                error
	)

	if cfg.CacheResults {
		resultsCache, err = newResultsCacheFromConfig(cfg.ResultsCacheConfig, registerer, log, stats.ResultCache)
		if err != nil {
			return nil, nil, err
		}
	}

	if cfg.CacheIndexStatsResults {
		statsCache, err = newResultsCacheFromConfig(cfg.StatsCacheConfig.ResultsCacheConfig, registerer, log, stats.StatsResultCache)
		if err != nil {
			return nil, nil, err
		}
	}

	if cfg.CacheVolumeResults {
		volumeCache, err = newResultsCacheFromConfig(cfg.VolumeCacheConfig.ResultsCacheConfig, registerer, log, stats.VolumeResultCache)
		if err != nil {
			return nil, nil, err
		}
	}

	if cfg.CacheInstantMetricResults {
		instantMetricCache, err = newResultsCacheFromConfig(cfg.InstantMetricCacheConfig.ResultsCacheConfig, registerer, log, stats.InstantMetricResultsCache)
		if err != nil {
			return nil, nil, err
		}
	}

	if cfg.CacheSeriesResults {
		seriesCache, err = newResultsCacheFromConfig(cfg.SeriesCacheConfig.ResultsCacheConfig, registerer, log, stats.SeriesResultCache)
		if err != nil {
			return nil, nil, err
		}
	}

	if cfg.CacheLabelResults {
		labelsCache, err = newResultsCacheFromConfig(cfg.LabelsCacheConfig.ResultsCacheConfig, registerer, log, stats.LabelResultCache)
		if err != nil {
			return nil, nil, err
		}
	}

	var codec base.Codec = DefaultCodec

	indexStatsTripperware, err := NewIndexStatsTripperware(cfg, log, limits, schema, codec, iqo, statsCache,
		cacheGenNumLoader, retentionEnabled, metrics, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	metricsTripperware, err := NewMetricTripperware(cfg, engineOpts, log, limits, schema, codec, iqo, resultsCache,
		cacheGenNumLoader, retentionEnabled, PrometheusExtractor{}, metrics, indexStatsTripperware, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	limitedTripperware, err := NewLimitedTripperware(cfg, engineOpts, log, limits, schema, metrics, codec, iqo, indexStatsTripperware, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	// NOTE: When we would start caching response from non-metric queries we would have to consider cache gen headers as well in
	// MergeResponse implementation for Loki codecs same as it is done in Cortex at https://github.com/cortexproject/cortex/blob/21bad57b346c730d684d6d0205efef133422ab28/pkg/querier/queryrange/query_range.go#L170
	logFilterTripperware, err := NewLogFilterTripperware(cfg, engineOpts, log, limits, schema, codec, iqo, resultsCache, cacheGenNumLoader, retentionEnabled, metrics, indexStatsTripperware, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	seriesTripperware, err := NewSeriesTripperware(cfg, log, limits, metrics, schema, codec, iqo, seriesCache, cacheGenNumLoader, retentionEnabled, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	labelsTripperware, err := NewLabelsTripperware(cfg, log, limits, codec, iqo, labelsCache, cacheGenNumLoader, retentionEnabled, metrics, schema, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	instantMetricTripperware, err := NewInstantMetricTripperware(cfg, engineOpts, log, limits, schema, metrics, codec, instantMetricCache, cacheGenNumLoader, retentionEnabled, indexStatsTripperware, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	seriesVolumeTripperware, err := NewVolumeTripperware(cfg, log, limits, schema, codec, iqo, volumeCache, cacheGenNumLoader, retentionEnabled, metrics, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	detectedFieldsTripperware, err := NewDetectedFieldsTripperware(
		limits,
		limitedTripperware,
		logFilterTripperware,
	)
	if err != nil {
		return nil, nil, err
	}

	detectedLabelsTripperware, err := NewDetectedLabelsTripperware(
		cfg,
		log,
		limits,
		schema,
		metrics,
		metricsNamespace,
		codec, limits, iqo)
	if err != nil {
		return nil, nil, err
	}

	// Pattern middleware is just a metric middleware with sharding disabled.
	// At some point hopefully we can implement sharding for pattern queries and remove this.
	patternConfig := Config{
		Config: base.Config{
			AlignQueriesWithStep: cfg.AlignQueriesWithStep,
			ResultsCacheConfig:   cfg.ResultsCacheConfig,
			CacheResults:         cfg.CacheResults,
			MaxRetries:           cfg.MaxRetries,
			ShardedQueries:       false,
			ShardAggregations:    []string{},
		},
		Transformer:                  cfg.Transformer,
		CacheIndexStatsResults:       cfg.CacheIndexStatsResults,
		StatsCacheConfig:             cfg.StatsCacheConfig,
		CacheVolumeResults:           cfg.CacheVolumeResults,
		VolumeCacheConfig:            cfg.VolumeCacheConfig,
		CacheInstantMetricResults:    cfg.CacheInstantMetricResults,
		InstantMetricCacheConfig:     cfg.InstantMetricCacheConfig,
		InstantMetricQuerySplitAlign: cfg.InstantMetricQuerySplitAlign,
		CacheSeriesResults:           cfg.CacheSeriesResults,
		SeriesCacheConfig:            cfg.SeriesCacheConfig,
		CacheLabelResults:            cfg.CacheLabelResults,
		LabelsCacheConfig:            cfg.LabelsCacheConfig,
	}
	patternTripperware, err := NewMetricTripperware(patternConfig, engineOpts, log, limits, schema, codec, iqo, resultsCache,
		cacheGenNumLoader, retentionEnabled, PrometheusExtractor{}, metrics, indexStatsTripperware, metricsNamespace)
	if err != nil {
		return nil, nil, err
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		var (
			metricRT         = metricsTripperware.Wrap(next)
			limitedRT        = limitedTripperware.Wrap(next)
			logFilterRT      = logFilterTripperware.Wrap(next)
			seriesRT         = seriesTripperware.Wrap(next)
			labelsRT         = labelsTripperware.Wrap(next)
			instantRT        = instantMetricTripperware.Wrap(next)
			statsRT          = base.MergeMiddlewares(StatsCollectorMiddleware(), indexStatsTripperware).Wrap(next)
			seriesVolumeRT   = seriesVolumeTripperware.Wrap(next)
			detectedFieldsRT = detectedFieldsTripperware.Wrap(next)
			detectedLabelsRT = detectedLabelsTripperware.Wrap(next)
			patternRT        = patternTripperware.Wrap(next)
		)

		return newRoundTripper(
			log,
			next,
			limitedRT,
			logFilterRT,
			metricRT,
			seriesRT,
			labelsRT,
			instantRT,
			statsRT,
			seriesVolumeRT,
			detectedFieldsRT,
			detectedLabelsRT,
			patternRT,
			limits,
		)
	}), StopperWrapper{resultsCache, statsCache, volumeCache}, nil
}

func NewDetectedLabelsTripperware(cfg Config, logger log.Logger, l Limits, schema config.SchemaConfig, metrics *Metrics, namespace string, merger base.Merger, limits Limits, iqo util.IngesterQueryOptions) (base.Middleware, error) {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		splitter := newDefaultSplitter(limits, iqo)

		queryRangeMiddleware := []base.Middleware{
			StatsCollectorMiddleware(),
			NewLimitsMiddleware(l),
			base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
			SplitByIntervalMiddleware(schema.Configs, limits, merger, splitter, metrics.SplitByMetrics),
		}

		if cfg.MaxRetries > 0 {
			queryRangeMiddleware = append(
				queryRangeMiddleware, base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(logger, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, namespace),
			)
		}
		limitedRt := NewLimitedRoundTripper(next, l, schema.Configs, queryRangeMiddleware...)
		return NewDetectedLabelsCardinalityFilter(limitedRt)
	}), nil
}

func NewDetectedLabelsCardinalityFilter(rt base.Handler) base.Handler {
	return base.HandlerFunc(
		func(ctx context.Context, req base.Request) (base.Response, error) {
			res, err := rt.Do(ctx, req)
			if err != nil {
				return nil, err
			}

			resp, ok := res.(*DetectedLabelsResponse)
			if !ok {
				return res, nil
			}

			var result []*logproto.DetectedLabel

			for _, dl := range resp.Response.DetectedLabels {
				result = append(result, &logproto.DetectedLabel{Label: dl.Label, Cardinality: dl.Cardinality})
			}
			return &DetectedLabelsResponse{
				Response: &logproto.DetectedLabelsResponse{DetectedLabels: result},
				Headers:  resp.Headers,
			}, nil
		})
}

type roundTripper struct {
	logger log.Logger

	next, limited, log, metric, series, labels, instantMetric, indexStats, seriesVolume, detectedFields, detectedLabels, pattern base.Handler

	limits Limits
}

// newRoundTripper creates a new queryrange roundtripper
func newRoundTripper(
	logger log.Logger,
	next, limited, log, metric, series, labels, instantMetric, indexStats, seriesVolume, detectedFields, detectedLabels, pattern base.Handler,
	limits Limits,
) roundTripper {
	return roundTripper{
		logger:         logger,
		limited:        limited,
		log:            log,
		limits:         limits,
		metric:         metric,
		series:         series,
		labels:         labels,
		instantMetric:  instantMetric,
		indexStats:     indexStats,
		seriesVolume:   seriesVolume,
		detectedFields: detectedFields,
		detectedLabels: detectedLabels,
		pattern:        pattern,
		next:           next,
	}
}

// Helper function to create and log query execution details
func logQueryExecution(ctx context.Context, logger log.Logger, values ...interface{}) {
	logValues := append([]interface{}{"msg", "executing query"}, values...)

	// Extract and append tags from context
	tags := httpreq.ExtractQueryTagsFromContext(ctx)
	tagValues := httpreq.TagsToKeyValues(tags)
	logValues = append(logValues, tagValues...)
	level.Info(logger).Log(logValues...)
}

func (r roundTripper) Do(ctx context.Context, req base.Request) (base.Response, error) {
	logger := logutil.WithContext(ctx, r.logger)

	switch op := req.(type) {
	case *LokiRequest:
		queryHash := util.HashedQuery(op.Query)
		logQueryExecution(ctx, logger,
			"type", "range",
			"query", op.Query,
			"start", op.StartTs.Format(time.RFC3339Nano),
			"end", op.EndTs.Format(time.RFC3339Nano),
			"start_delta", time.Since(op.StartTs),
			"end_delta", time.Since(op.EndTs),
			"length", op.EndTs.Sub(op.StartTs),
			"step", op.Step,
			"query_hash", queryHash,
		)

		if op.Plan == nil {
			return nil, errors.New("query plan is empty")
		}

		switch e := op.Plan.AST.(type) {
		case syntax.SampleExpr:
			// The error will be handled later.
			groups, err := e.MatcherGroups()
			if err != nil {
				level.Warn(logger).Log("msg", "unexpected matcher groups error in roundtripper", "err", err)
			}

			for _, g := range groups {
				if err := validateMatchers(ctx, r.limits, g.Matchers); err != nil {
					return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
				}
			}
			return r.metric.Do(ctx, req)
		case syntax.LogSelectorExpr:
			if err := validateMaxEntriesLimits(ctx, op.Limit, r.limits); err != nil {
				// Rejected before the middleware chain, so the line is emitted here.
				logFailedQueryUsageForRejection(ctx, req, err)
				return nil, err
			}

			if err := validateMatchers(ctx, r.limits, e.Matchers()); err != nil {
				return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
			}

			// Some queries we don't want to parallelize as aggressively, like limited queries and `datasample` queries
			tags := httpreq.ExtractQueryTagsFromContext(ctx)
			if !e.HasFilter() || strings.Contains(tags, "datasample") {
				return r.limited.Do(ctx, req)
			}
			return r.log.Do(ctx, req)
		default:
			return r.next.Do(ctx, req)
		}
	case *LokiSeriesRequest:
		logQueryExecution(ctx, logger,
			"type", "series",
			"match", logql.PrintMatches(op.Match),
			"length", op.EndTs.Sub(op.StartTs),
		)
		return r.series.Do(ctx, req)
	case *LabelRequest:
		logQueryExecution(ctx, logger,
			"type", "labels",
			"label", op.Name,
			"length", op.End.Sub(*op.Start),
			"query", op.Query,
		)
		return r.labels.Do(ctx, req)
	case *LokiInstantRequest:
		queryHash := util.HashedQuery(op.Query)
		logQueryExecution(ctx, logger,
			"type", "instant",
			"query", op.Query,
			"query_hash", queryHash,
		)
		switch op.Plan.AST.(type) {
		case syntax.SampleExpr:
			return r.instantMetric.Do(ctx, req)
		default:
			return r.next.Do(ctx, req)
		}
	case *logproto.IndexStatsRequest:
		logQueryExecution(ctx, logger,
			"type", "stats",
			"query", op.Matchers,
			"length", op.Through.Sub(op.From),
		)
		return r.indexStats.Do(ctx, req)
	case *logproto.LoglineIndexRequest:
		logQueryExecution(ctx, logger,
			"type", "logline_index",
			"query", op.Expr,
			"length", op.Through.Sub(op.From),
		)
		return r.next.Do(ctx, req)
	case *logproto.ShardsRequest:
		logQueryExecution(ctx, logger,
			"type", "shards",
			"query", op.Query,
			"length", op.Through.Sub(op.From),
			"target_bytes_per_shard", op.TargetBytesPerShard,
		)
		// Shards of different time ranges can't be merged, so the request isn't split like index stats.
		return r.next.Do(ctx, req)
	case *logproto.VolumeRequest:
		logQueryExecution(ctx, logger,
			"type", "volume_range",
			"query", op.Matchers,
			"length", op.Through.Sub(op.From),
			"step", op.Step,
			"limit", op.Limit,
			"aggregate_by", op.AggregateBy,
		)
		return r.seriesVolume.Do(ctx, req)
	case *DetectedFieldsRequest:
		logQueryExecution(ctx, logger,
			"type", "detected_fields",
			"end", op.End,
			"field_limit", op.Limit,
			"length", op.End.Sub(op.Start),
			"line_limit", op.LineLimit,
			"query", op.Query,
			"start", op.Start,
			"step", op.Step,
		)
		return r.detectedFields.Do(ctx, req)
	case *DetectedLabelsRequest:
		logQueryExecution(ctx, logger,
			"type", "detected_label",
			"end", op.End,
			"length", op.End.Sub(op.Start),
			"query", op.Query,
			"start", op.Start,
		)
		return r.detectedLabels.Do(ctx, req)
	case *logproto.QueryPatternsRequest:
		expr, err := syntax.ParseExpr(req.GetQuery())
		if err != nil {
			return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
		}

		groups, err := syntax.MatcherGroups(expr)
		if err != nil {
			level.Warn(logger).Log("msg", "unexpected matcher groups error in roundtripper", "err", err)
		}

		for _, g := range groups {
			if err := validateMatchers(ctx, r.limits, g.Matchers); err != nil {
				return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
			}
		}
		return r.pattern.Do(ctx, req)
	default:
		return r.next.Do(ctx, req)
	}
}

const (
	InstantQueryOp   = "instant_query"
	QueryRangeOp     = "query_range"
	SeriesOp         = "series"
	LabelNamesOp     = "labels"
	IndexStatsOp     = "index_stats"
	VolumeOp         = "volume"
	VolumeRangeOp    = "volume_range"
	IndexShardsOp    = "index_shards"
	DetectedFieldsOp = "detected_fields"
	PatternsQueryOp  = "patterns"
	DetectedLabelsOp = "detected_labels"
)

func getOperation(path string) string {
	switch {
	case strings.HasSuffix(path, "/query_range") || strings.HasSuffix(path, "/prom/query"):
		return QueryRangeOp
	case strings.HasSuffix(path, "/query"):
		return InstantQueryOp
	case strings.HasSuffix(path, "/series"):
		return SeriesOp
	case strings.HasSuffix(path, "/labels") || strings.HasSuffix(path, "/label"):
		return LabelNamesOp
	case strings.HasSuffix(path, "/index/stats"):
		return IndexStatsOp
	case strings.HasSuffix(path, "/index/volume"):
		return VolumeOp
	case strings.HasSuffix(path, "/index/volume_range"):
		return VolumeRangeOp
	case strings.HasSuffix(path, "/index/shards"):
		return IndexShardsOp
	case strings.HasSuffix(path, "/detected_fields"):
		return DetectedFieldsOp
	case strings.HasSuffix(path, "/patterns"):
		return PatternsQueryOp
	case strings.HasSuffix(path, "/detected_labels"):
		return DetectedLabelsOp
	case strings.HasSuffix(path, "/values"):
		if strings.Contains(path, "/label") {
			return LabelNamesOp
		}
		if strings.Contains(path, "/detected_field") {
			return DetectedFieldsOp
		}
		return ""
	default:
		return ""
	}
}

// NewLogFilterTripperware creates a new frontend tripperware responsible for handling log requests.
func NewLogFilterTripperware(cfg Config, engineOpts logql.EngineOpts, log log.Logger, limits Limits, schema config.SchemaConfig, merger base.Merger, iqo util.IngesterQueryOptions, c cache.Cache, cacheGenNumLoader base.CacheGenNumberLoader, retentionEnabled bool, metrics *Metrics, indexStatsTripperware base.Middleware, metricsNamespace string) (base.Middleware, error) {
	var cacheMiddleware base.Middleware
	if cfg.CacheResults {
		queryCacheMiddleware, err := NewLogResultCache(
			log,
			limits,
			c,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			NewDefaultLogCacheKeyGenerator(limits, cfg.Transformer),
			cacheGenNumLoader,
			retentionEnabled,
			metrics.LogResultCacheMetrics,
		)
		if err != nil {
			return nil, fmt.Errorf("error creating log result cache middleware: %v", err)
		}
		cacheMiddleware = queryCacheMiddleware
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		statsHandler := indexStatsTripperware.Wrap(next)
		retryNextHandler := next
		if cfg.MaxRetries > 0 {
			tr := base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics)
			rm := base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace)
			retryNextHandler = base.MergeMiddlewares(tr, rm).Wrap(next)
		}

		splitter := newDefaultSplitter(limits, iqo)
		queryRangeMiddleware := []base.Middleware{
			QueryMetricsMiddleware(metrics.QueryMetrics),
			StatsCollectorMiddleware(),
			NewLimitsMiddleware(limits),
			newLogQuerySizeLimiterMiddleware(engineOpts, log, limits, splitter, statsHandler),
		}

		queryRangeMiddleware = append(queryRangeMiddleware,
			base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
			SplitByIntervalMiddleware(schema.Configs, limits, merger, splitter, metrics.SplitByMetrics),
		)

		if cfg.CacheResults && cacheMiddleware != nil {
			queryRangeMiddleware = append(
				queryRangeMiddleware,
				base.InstrumentMiddleware("log_results_cache", metrics.InstrumentMiddlewareMetrics),
				cacheMiddleware,
			)
		}

		if cfg.ShardedQueries {
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQueryShardMiddleware(
					log,
					schema.Configs,
					engineOpts,
					metrics.InstrumentMiddlewareMetrics, // instrumentation is included in the sharding middleware
					metrics.shardMapper,
					cfg,
					limits,
					0, // 0 is unlimited shards
					statsHandler,
					retryNextHandler,
				),
			)
		} else {
			// The sharding middleware takes care of enforcing this limit for both shardable and non-shardable queries.
			// If we are not using sharding, we enforce the limit by adding this middleware after time splitting.
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQuerierSizeLimiterMiddleware(engineOpts, log, limits, statsHandler),
			)
		}

		if cfg.MaxRetries > 0 {
			queryRangeMiddleware = append(
				queryRangeMiddleware, base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
			)
		}

		return NewLimitedRoundTripper(next, limits, schema.Configs, queryRangeMiddleware...)
	}), nil
}

// NewLimitedTripperware creates a new frontend tripperware responsible for handling log requests which are label matcher only, no filter expression.
func NewLimitedTripperware(cfg Config, engineOpts logql.EngineOpts, log log.Logger, limits Limits, schema config.SchemaConfig, metrics *Metrics, merger base.Merger, iqo util.IngesterQueryOptions, indexStatsTripperware base.Middleware, metricsNamespace string) (base.Middleware, error) {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		statsHandler := indexStatsTripperware.Wrap(next)
		retryNextHandler := next
		if cfg.MaxRetries > 0 {
			tr := base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics)
			rm := base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace)
			retryNextHandler = base.MergeMiddlewares(tr, rm).Wrap(next)
		}

		queryRangeMiddleware := []base.Middleware{
			StatsCollectorMiddleware(),
			NewLimitsMiddleware(limits),
		}

		queryRangeMiddleware = append(queryRangeMiddleware,
			base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
			SplitByIntervalMiddleware(schema.Configs, WithMaxParallelism(limits, limitedQuerySplits), merger, newDefaultSplitter(limits, iqo), metrics.SplitByMetrics),
		)

		if cfg.ShardedQueries {
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQueryShardMiddleware(
					log,
					schema.Configs,
					engineOpts,
					metrics.InstrumentMiddlewareMetrics, // instrumentation is included in the sharding middleware
					metrics.shardMapper,
					cfg,
					limits,
					// Too many shards on limited queries results in slowing down this type of query
					// and overwhelming the frontend, therefore we fix the number of shards to prevent this.
					32, // 0 is unlimited shards
					statsHandler,
					retryNextHandler,
				),
			)
		}

		if cfg.MaxRetries > 0 {
			queryRangeMiddleware = append(
				queryRangeMiddleware, base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
			)
		}

		if len(queryRangeMiddleware) > 0 {
			return NewLimitedRoundTripper(next, limits, schema.Configs, queryRangeMiddleware...)
		}
		return next
	}), nil
}

// NewSeriesTripperware creates a new frontend tripperware responsible for handling series requests
func NewSeriesTripperware(
	cfg Config,
	log log.Logger,
	limits Limits,
	metrics *Metrics,
	schema config.SchemaConfig,
	merger base.Merger,
	iqo util.IngesterQueryOptions,
	c cache.Cache,
	cacheGenNumLoader base.CacheGenNumberLoader,
	retentionEnabled bool,
	metricsNamespace string,
) (base.Middleware, error) {
	var cacheMiddleware base.Middleware
	if cfg.CacheSeriesResults {
		var err error
		cacheMiddleware, err = NewSeriesCacheMiddleware(
			log,
			limits,
			merger,
			c,
			cacheGenNumLoader,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			cfg.Transformer,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create series cache middleware: %w", err)
		}
	}

	queryRangeMiddleware := []base.Middleware{
		StatsCollectorMiddleware(),
		NewLimitsMiddleware(limits),
		base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
		SplitByIntervalMiddleware(schema.Configs, limits, merger, newDefaultSplitter(limits, iqo), metrics.SplitByMetrics),
	}

	if cfg.CacheSeriesResults {
		queryRangeMiddleware = append(
			queryRangeMiddleware,
			base.InstrumentMiddleware("series_results_cache", metrics.InstrumentMiddlewareMetrics),
			cacheMiddleware,
		)
	}

	if cfg.MaxRetries > 0 {
		queryRangeMiddleware = append(queryRangeMiddleware,
			base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
			base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
		)
	}

	if cfg.ShardedQueries {
		queryRangeMiddleware = append(queryRangeMiddleware,
			NewSeriesQueryShardMiddleware(
				log,
				schema.Configs,
				metrics.InstrumentMiddlewareMetrics,
				metrics.shardMapper,
				limits,
				merger,
			),
		)
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		return NewLimitedRoundTripper(next, limits, schema.Configs, queryRangeMiddleware...)
	}), nil
}

// NewLabelsTripperware creates a new frontend tripperware responsible for handling labels requests.
func NewLabelsTripperware(
	cfg Config,
	log log.Logger,
	limits Limits,
	merger base.Merger,
	iqo util.IngesterQueryOptions,
	c cache.Cache,
	cacheGenNumLoader base.CacheGenNumberLoader,
	retentionEnabled bool,
	metrics *Metrics,
	schema config.SchemaConfig,
	metricsNamespace string,
) (base.Middleware, error) {
	var cacheMiddleware base.Middleware
	if cfg.CacheLabelResults {
		var err error
		cacheMiddleware, err = NewLabelsCacheMiddleware(
			log,
			limits,
			merger,
			c,
			cacheGenNumLoader,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			cfg.Transformer,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create labels cache middleware: %w", err)
		}
	}

	queryRangeMiddleware := []base.Middleware{
		StatsCollectorMiddleware(),
		NewLimitsMiddleware(limits),
		base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
		SplitByIntervalMiddleware(schema.Configs, limits, merger, newDefaultSplitter(limits, iqo), metrics.SplitByMetrics),
	}

	if cfg.CacheLabelResults {
		queryRangeMiddleware = append(
			queryRangeMiddleware,
			base.InstrumentMiddleware("label_results_cache", metrics.InstrumentMiddlewareMetrics),
			cacheMiddleware,
		)
	}

	if cfg.MaxRetries > 0 {
		queryRangeMiddleware = append(queryRangeMiddleware,
			base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
			base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
		)
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		// Do not forward any request header.
		return base.MergeMiddlewares(queryRangeMiddleware...).Wrap(next)
	}), nil
}

// NewMetricTripperware creates a new frontend tripperware responsible for handling metric queries
func NewMetricTripperware(cfg Config, engineOpts logql.EngineOpts, log log.Logger, limits Limits, schema config.SchemaConfig, merger base.Merger, iqo util.IngesterQueryOptions, c cache.Cache, cacheGenNumLoader base.CacheGenNumberLoader, retentionEnabled bool, extractor base.Extractor, metrics *Metrics, indexStatsTripperware base.Middleware, metricsNamespace string) (base.Middleware, error) {
	cacheKey := cacheKeyLimits{limits, cfg.Transformer, iqo}
	var queryCacheMiddleware base.Middleware
	if cfg.CacheResults {
		var err error
		queryCacheMiddleware, err = base.NewResultsCacheMiddleware(
			log,
			c,
			cacheKey,
			limits,
			merger,
			extractor,
			cacheGenNumLoader,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			false,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, err
		}
	}

	// The size limiter and the split middleware share one splitter, so that the limiter
	// counts the same splits that run.
	metricSplitter := newMetricQuerySplitter(cfg, limits, iqo)

	var planner *rangeQueryPlanner
	if cfg.DataObjPlanner.Enabled {
		planner = &rangeQueryPlanner{
			dataObjPlanner: dataObjPlanner{
				cfg:               cfg,
				engineOpts:        engineOpts,
				logger:            log,
				limits:            limits,
				schema:            schema,
				merger:            merger,
				metrics:           metrics,
				metricsNamespace:  metricsNamespace,
				extractor:         extractor,
				cacheGenNumLoader: cacheGenNumLoader,
				retentionEnabled:  retentionEnabled,
			},
			splitter: metricSplitter,
		}
		if cfg.CacheResults {
			planner.cache = c
		}
	}

	var planOverride *dataObjPlanOverride
	if cfg.DataObjPlanOverrideEnabled {
		planOverride = &dataObjPlanOverride{
			cfg:              cfg,
			engineOpts:       engineOpts,
			logger:           log,
			limits:           limits,
			schema:           schema,
			merger:           merger,
			metrics:          metrics,
			metricsNamespace: metricsNamespace,
		}
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		statsHandler := indexStatsTripperware.Wrap(next)
		retryNextHandler := next
		if cfg.MaxRetries > 0 {
			tr := base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics)
			rm := base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace)
			retryNextHandler = base.MergeMiddlewares(tr, rm).Wrap(next)
		}

		var plannedHandler base.Handler
		if planner != nil {
			plannedHandler = planner.handler(next, statsHandler)
		}

		queryRangeMiddleware := []base.Middleware{
			QueryMetricsMiddleware(metrics.QueryMetrics),
			StatsCollectorMiddleware(),
			NewLimitsMiddleware(limits),
			NewHistogramGateMiddleware(engineOpts),
		}

		if cfg.AlignQueriesWithStep {
			queryRangeMiddleware = append(
				queryRangeMiddleware,
				base.InstrumentMiddleware("step_align", metrics.InstrumentMiddlewareMetrics),
				base.StepAlignMiddleware,
			)
		}

		queryRangeMiddleware = append(
			queryRangeMiddleware,
			newSplitQuerySizeLimiterMiddleware(engineOpts, log, limits, metricSplitter, statsHandler),
		)

		queryRangeMiddleware = append(queryRangeMiddleware,
			NewSplitByRangeMiddleware(log, cfg, engineOpts, limits, false, metrics.rangeMapper),
			base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
			SplitByIntervalMiddleware(schema.Configs, limits, merger, metricSplitter, metrics.SplitByMetrics),
		)

		if cfg.CacheResults {
			queryRangeMiddleware = append(queryRangeMiddleware,
				base.InstrumentMiddleware("results_cache", metrics.InstrumentMiddlewareMetrics),
				queryCacheMiddleware,
			)
		}

		if cfg.ShardedQueries {
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQueryShardMiddleware(
					log,
					schema.Configs,
					engineOpts,
					metrics.InstrumentMiddlewareMetrics, // instrumentation is included in the sharding middleware
					metrics.shardMapper,
					cfg,
					limits,
					0, // 0 is unlimited shards
					statsHandler,
					retryNextHandler,
				),
			)
		} else {
			// The sharding middleware takes care of enforcing this limit for both shardable and non-shardable queries.
			// If we are not using sharding, we enforce the limit by adding this middleware after time splitting.
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQuerierSizeLimiterMiddleware(engineOpts, log, limits, statsHandler),
			)
		}

		if cfg.MaxRetries > 0 {
			queryRangeMiddleware = append(queryRangeMiddleware,
				base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
			)
		}

		// Keep the dataobj eligibility middleware last. It must judge the sub-queries that the queriers receive.
		queryRangeMiddleware = append(queryRangeMiddleware,
			base.InstrumentMiddleware("dataobj_eligibility", metrics.InstrumentMiddlewareMetrics),
			newDataObjEligibilityMiddleware(cfg, limits, metrics.DataObjMetrics),
		)

		// Finally, if the user selected any query range middleware, stitch it in.
		if len(queryRangeMiddleware) > 0 {
			rt := NewLimitedRoundTripper(next, limits, schema.Configs, queryRangeMiddleware...)
			return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
				lokiReq, ok := r.(*LokiRequest)
				if !ok {
					return next.Do(ctx, r)
				}
				if planOverride != nil {
					plan, ok, err := planOverride.plan(ctx, lokiReq)
					if err != nil {
						return nil, err
					}
					if ok {
						return planOverride.run(ctx, lokiReq, plan, next)
					}
				}
				if planner != nil && planner.prefers(ctx, lokiReq.Plan, lokiReq.Query, lokiReq.StartTs, lokiReq.EndTs) {
					return plannedHandler.Do(ctx, r)
				}
				return rt.Do(ctx, r)
			})
		}
		return next
	}), nil
}

// NewInstantMetricTripperware creates a new frontend tripperware responsible for handling metric queries
func NewInstantMetricTripperware(
	cfg Config,
	engineOpts logql.EngineOpts,
	log log.Logger,
	limits Limits,
	schema config.SchemaConfig,
	metrics *Metrics,
	merger base.Merger,
	c cache.Cache,
	cacheGenNumLoader base.CacheGenNumberLoader,
	retentionEnabled bool,
	indexStatsTripperware base.Middleware,
	metricsNamespace string,
) (base.Middleware, error) {
	var cacheMiddleware base.Middleware
	if cfg.CacheInstantMetricResults {
		var err error
		cacheMiddleware, err = NewInstantMetricCacheMiddleware(
			log,
			limits,
			merger,
			c,
			cacheGenNumLoader,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			cfg.Transformer,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, err
		}
	}

	var planner *instantQueryPlanner
	if cfg.DataObjPlanner.Enabled {
		planner = &instantQueryPlanner{dataObjPlanner{
			cfg:               cfg,
			engineOpts:        engineOpts,
			logger:            log,
			limits:            limits,
			schema:            schema,
			merger:            merger,
			metrics:           metrics,
			metricsNamespace:  metricsNamespace,
			extractor:         PrometheusExtractor{},
			cacheGenNumLoader: cacheGenNumLoader,
			retentionEnabled:  retentionEnabled,
		}}
		if cfg.CacheInstantMetricResults {
			planner.cache = c
		}
	}

	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		statsHandler := indexStatsTripperware.Wrap(next)
		retryNextHandler := next
		if cfg.MaxRetries > 0 {
			tr := base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics)
			rm := base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace)
			retryNextHandler = base.MergeMiddlewares(tr, rm).Wrap(next)
		}

		queryRangeMiddleware := []base.Middleware{
			StatsCollectorMiddleware(),
			NewLimitsMiddleware(limits),
			NewHistogramGateMiddleware(engineOpts),
			NewQuerySizeLimiterMiddleware(engineOpts, log, limits, statsHandler),
			NewSplitByRangeMiddleware(log, cfg, engineOpts, limits, cfg.InstantMetricQuerySplitAlign, metrics.rangeMapper),
		}

		if cfg.CacheInstantMetricResults {
			queryRangeMiddleware = append(
				queryRangeMiddleware,
				base.InstrumentMiddleware("instant_metric_results_cache", metrics.InstrumentMiddlewareMetrics),
				cacheMiddleware,
			)
		}

		if cfg.ShardedQueries {
			queryRangeMiddleware = append(queryRangeMiddleware,
				NewQueryShardMiddleware(
					log,
					schema.Configs,
					engineOpts,
					metrics.InstrumentMiddlewareMetrics, // instrumentation is included in the sharding middleware
					metrics.shardMapper,
					cfg,
					limits,
					0, // 0 is unlimited shards
					statsHandler,
					retryNextHandler,
				),
			)
		}

		if cfg.MaxRetries > 0 {
			queryRangeMiddleware = append(
				queryRangeMiddleware,
				base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
			)
		}

		// Keep the dataobj eligibility middleware last. It must judge the sub-queries that the queriers receive.
		queryRangeMiddleware = append(
			queryRangeMiddleware,
			base.InstrumentMiddleware("dataobj_eligibility", metrics.InstrumentMiddlewareMetrics),
			newDataObjEligibilityMiddleware(cfg, limits, metrics.DataObjMetrics),
		)

		rt := NewLimitedRoundTripper(next, limits, schema.Configs, queryRangeMiddleware...)
		if planner == nil {
			return rt
		}
		plannedHandler := planner.handler(next, statsHandler)
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			if req, ok := r.(*LokiInstantRequest); ok && planner.prefers(ctx, req.Plan, req.Query, req.TimeTs, req.TimeTs) {
				return plannedHandler.Do(ctx, r)
			}
			return rt.Do(ctx, r)
		})
	}), nil
}

func NewVolumeTripperware(cfg Config, log log.Logger, limits Limits, schema config.SchemaConfig, merger base.Merger, iqo util.IngesterQueryOptions, c cache.Cache, cacheGenNumLoader base.CacheGenNumberLoader, retentionEnabled bool, metrics *Metrics, metricsNamespace string) (base.Middleware, error) {
	// Parallelize the volume requests, so it doesn't send a huge request to a single index-gw (i.e. {app=~".+"} for 30d).
	// Indices are sharded by 24 hours, so we split the volume request in 24h intervals.
	limits = WithSplitByLimits(limits, 24*time.Hour)
	var cacheMiddleware base.Middleware
	if cfg.CacheVolumeResults {
		var err error
		cacheMiddleware, err = NewVolumeCacheMiddleware(
			log,
			limits,
			merger,
			c,
			cacheGenNumLoader,
			iqo,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			cfg.Transformer,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, err
		}
	}

	indexTw, err := sharedIndexTripperware(
		cacheMiddleware,
		cfg,
		merger,
		newDefaultSplitter(limits, iqo),
		iqo,
		limits,
		log,
		metrics,
		schema,
		metricsNamespace,
	)
	if err != nil {
		return nil, err
	}

	return volumeFeatureFlagRoundTripper(
		volumeRangeTripperware(indexTw),
		limits,
	), nil
}

func volumeRangeTripperware(nextTW base.Middleware) base.Middleware {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			seriesVolumeMiddlewares := []base.Middleware{
				StatsCollectorMiddleware(),
				NewVolumeMiddleware(),
				nextTW,
			}

			// wrap nextRT with our new middleware
			return base.MergeMiddlewares(
				seriesVolumeMiddlewares...,
			).Wrap(next).Do(ctx, r)
		})
	})
}

func volumeFeatureFlagRoundTripper(nextTW base.Middleware, limits Limits) base.Middleware {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		nextRt := nextTW.Wrap(next)
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			userID, err := user.ExtractOrgID(ctx)
			if err != nil {
				return nil, err
			}

			if !limits.VolumeEnabled(userID) {
				return nil, httpgrpc.Errorf(http.StatusNotFound, "not found")
			}

			return nextRt.Do(ctx, r)
		})
	})
}

func NewIndexStatsTripperware(cfg Config, log log.Logger, limits Limits, schema config.SchemaConfig, merger base.Merger, iqo util.IngesterQueryOptions, c cache.Cache, cacheGenNumLoader base.CacheGenNumberLoader, retentionEnabled bool, metrics *Metrics, metricsNamespace string) (base.Middleware, error) {
	limits = WithSplitByLimits(limits, indexStatsQuerySplitInterval)

	var cacheMiddleware base.Middleware
	if cfg.CacheIndexStatsResults {
		var err error
		cacheMiddleware, err = NewIndexStatsCacheMiddleware(
			log,
			limits,
			merger,
			c,
			cacheGenNumLoader,
			iqo,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(
					ctx,
					tenantIDs,
					schema.Configs,
					limits,
					model.Time(r.GetStart().UnixMilli()),
					model.Time(r.GetEnd().UnixMilli()),
				)
			},
			retentionEnabled,
			cfg.Transformer,
			metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, err
		}
	}

	return sharedIndexTripperware(
		cacheMiddleware,
		cfg,
		merger,
		newDefaultSplitter(limits, iqo),
		iqo,
		limits,
		log,
		metrics,
		schema,
		metricsNamespace,
	)
}

func sharedIndexTripperware(
	cacheMiddleware base.Middleware,
	cfg Config,
	merger base.Merger,
	split splitter,
	iqo util.IngesterQueryOptions,
	limits Limits,
	log log.Logger,
	metrics *Metrics,
	schema config.SchemaConfig,
	metricsNamespace string,
) (base.Middleware, error) {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		middlewares := []base.Middleware{
			IndexStatsContextCollectorMiddleware(),
			NewLimitsMiddleware(limits),
			indexStatsHintsMiddleware(iqo, time.Now),
			base.InstrumentMiddleware("split_by_interval", metrics.InstrumentMiddlewareMetrics),
			SplitByIntervalMiddleware(schema.Configs, limits, merger, split, metrics.SplitByMetrics),
			emptyHintsIndexStatsMiddleware(),
		}

		if cacheMiddleware != nil {
			middlewares = append(
				middlewares,
				base.InstrumentMiddleware("log_results_cache", metrics.InstrumentMiddlewareMetrics),
				cacheMiddleware,
			)
		}

		if cfg.MaxRetries > 0 {
			middlewares = append(
				middlewares,
				base.InstrumentMiddleware("retry", metrics.InstrumentMiddlewareMetrics),
				base.NewRetryMiddleware(log, cfg.MaxRetries, metrics.RetryMiddlewareMetrics, metricsNamespace),
			)
		}

		return base.MergeMiddlewares(middlewares...).Wrap(next)
	}), nil
}

// NewDetectedFieldsTripperware creates a new frontend tripperware responsible for handling detected field requests, which are basically log filter requests with a bit more processing.
func NewDetectedFieldsTripperware(
	limits Limits,
	limitedTripperware base.Middleware,
	logTripperware base.Middleware,
) (base.Middleware, error) {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		limitedHandler := limitedTripperware.Wrap(next)
		logHandler := logTripperware.Wrap(next)

		return NewDetectedFieldsHandler(limitedHandler, logHandler, limits)
	}), nil
}
