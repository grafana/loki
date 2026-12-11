package queryrange

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache/resultscache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/stats"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

const (
	// plannerBaseSplitInterval is the split length the planner starts from. It is the window of the
	// metastore, so splits line up with the data objects.
	plannerBaseSplitInterval = metastore.MetastoreWindowSize

	// plannerMinSplitInterval is the shortest split the planner cuts.
	plannerMinSplitInterval = 30 * time.Minute

	// plannerMinShards and plannerMaxShards bound the shards of a split. Data objects hold 32
	// shard buckets, so up to 32 shards read no data twice. Benchmarks found 4 shards about halves
	// latency from about 150 MB at a small cost in querier time.
	plannerMinShards = 4
	plannerMaxShards = 32
)

// DataObjPlannerConfig configures the planner of metric queries that prefer data objects.
type DataObjPlannerConfig struct {
	// Enabled sends metric queries that prefer data objects to the planner, instead of the default
	// split and shard middlewares.
	Enabled bool `yaml:"enabled"`

	// EntriesPerShard is the index entries one shard should read, for a query that reads only
	// timestamps and stream labels, such as count_over_time without a pipeline.
	EntriesPerShard int `yaml:"entries_per_shard"`

	// BytesPerShard is the index bytes one shard should read, for a query that reads log lines:
	// one with a pipeline, an unwrap, or a bytes aggregation. Such a query reads the lines, so its
	// work follows their bytes, not the number of entries.
	BytesPerShard flagext.ByteSize `yaml:"bytes_per_shard"`

	// MaxRounds caps the sub-queries of a query at this many times its parallelism.
	MaxRounds int `yaml:"max_rounds"`
}

// RegisterFlagsWithPrefix registers the flags of the planner.
func (cfg *DataObjPlannerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false, "Experimental: Plan the splits and shards of metric queries that prefer data objects from their index stats and the parallelism of the tenant, instead of the default split and shard settings.")
	f.IntVar(&cfg.EntriesPerShard, prefix+"entries-per-shard", 8_000_000, "Experimental: The index entries one shard should read, for a metric query that reads only timestamps and stream labels.")
	cfg.BytesPerShard = 200 * 1024 * 1024
	f.Var(&cfg.BytesPerShard, prefix+"bytes-per-shard", "Experimental: The index bytes one shard should read, for a metric query that reads log lines: one with a pipeline, an unwrap, or a bytes aggregation.")
	f.IntVar(&cfg.MaxRounds, prefix+"max-rounds", 4, "Experimental: The most sub-queries of a planned query, as a multiple of the parallelism of the tenant.")
}

// Validate returns an error when the planner is enabled with a setting that is not positive.
func (cfg *DataObjPlannerConfig) Validate() error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.EntriesPerShard <= 0 || cfg.BytesPerShard == 0 || cfg.MaxRounds <= 0 {
		return errors.New("invalid dataobj_planner config: entries_per_shard, bytes_per_shard and max_rounds must be greater than 0")
	}
	return nil
}

// queryPlan is the split interval and the shards of a planned query.
type queryPlan struct {
	// interval is the split length. A plan with one split does not split the query.
	interval time.Duration
	splits   int
	// shards is a power of two from plannerMinShards to plannerMaxShards.
	shards int
}

// subQueries returns the number of sub-queries of the plan.
func (p queryPlan) subQueries() int {
	return p.splits * p.shards
}

// planInputs are the inputs of choosePlan.
type planInputs struct {
	// work is the work of the query from its index stats: entries, or bytes for a query that reads
	// log lines. workPerShard is the work one shard should do, in the same unit.
	work         uint64
	workPerShard uint64
	parallelism  int
	maxRounds    int
	// length is the time the query splits: the range of a range query, or the range vector of an
	// instant query.
	length time.Duration
	// minInterval is the shortest split that does not read data twice, such as the range vector of
	// a range query. It is 0 when any split length works.
	minInterval time.Duration
	// countSplits returns the number of splits of the query for a split interval.
	countSplits func(interval time.Duration) int
}

// choosePlan returns the plan of a query.
//
// It starts from splits of plannerBaseSplitInterval, or minInterval when that is longer. Each split
// gets one shard for each workPerShard of its share of the work, as a power of two from
// plannerMinShards to plannerMaxShards. Then:
//   - Over maxRounds times the parallelism, it lengthens the splits, then lowers the most shards
//     allowed. A longer split reads less data again, and shards up to plannerMaxShards read none.
//   - When a split needs more than the most shards and the plan is under one round, it shortens the
//     splits down to a quarter of the length. A heavy short query then uses the parallelism it has.
//
// No split is shorter than minInterval or plannerMinSplitInterval.
func choosePlan(in planInputs) queryPlan {
	parallelism := max(in.parallelism, 1)
	maxSubQueries := max(in.maxRounds, 1) * parallelism
	maxShards := plannerMaxShards

	at := func(interval time.Duration) queryPlan {
		splits := max(in.countSplits(interval), 1)
		shards := min(maxShards, shardsForWork(workPerSplit(in.work, splits), in.workPerShard))
		return queryPlan{interval: interval, splits: splits, shards: shards}
	}
	result := at(max(plannerBaseSplitInterval, in.minInterval))

	for result.subQueries() > maxSubQueries {
		switch {
		case result.interval < 2*in.length:
			result = at(2 * result.interval)
		case result.shards > plannerMinShards:
			maxShards = result.shards / 2
			result = at(result.interval)
		default:
			return result
		}
	}

	floor := max(plannerMinSplitInterval, in.minInterval, in.length/4)
	for result.subQueries() < parallelism && result.interval/2 >= floor &&
		neededShards(workPerSplit(in.work, result.splits), in.workPerShard) > uint64(maxShards) {
		shorter := at(result.interval / 2)
		if shorter.subQueries() > maxSubQueries {
			break
		}
		result = shorter
	}
	return result
}

// workPerSplit returns the share of work of one of splits splits, rounded up.
func workPerSplit(work uint64, splits int) uint64 {
	n := uint64(max(splits, 1))
	return (work + n - 1) / n
}

// neededShards returns the shards that work needs at workPerShard each, rounded up. It returns 0
// when workPerShard is 0.
func neededShards(work, workPerShard uint64) uint64 {
	if workPerShard == 0 {
		return 0
	}
	return (work + workPerShard - 1) / workPerShard
}

// shardsForWork returns the shards for work at workPerShard each, as a power of two from
// plannerMinShards to plannerMaxShards.
func shardsForWork(work, workPerShard uint64) int {
	wanted := neededShards(work, workPerShard)
	if wanted <= plannerMinShards {
		return plannerMinShards
	}
	if wanted >= plannerMaxShards {
		return plannerMaxShards
	}
	return 1 << bits.Len64(wanted-1)
}

// readsLogLines reports whether expr reads log lines, and not only timestamps and stream labels.
// A pipeline, an unwrap and a bytes aggregation read lines.
func readsLogLines(expr syntax.Expr) bool {
	var reads bool
	expr.Walk(func(e syntax.Expr) bool {
		switch e := e.(type) {
		case *syntax.RangeAggregationExpr:
			if e.Operation == syntax.OpRangeTypeBytes || e.Operation == syntax.OpRangeTypeBytesRate {
				reads = true
			}
		case *syntax.LogRangeExpr:
			if e.Unwrap != nil {
				reads = true
			}
			if p, ok := e.Left.(*syntax.PipelineExpr); ok && len(p.MultiStages) > 0 {
				reads = true
			}
		}
		return !reads
	})
	return reads
}

// dataObjPlanner holds what the planners of range and instant queries share. A planner runs metric
// queries that prefer data objects with a plan from their index entries and the parallelism of the
// tenant. It replaces the default split, size limit, results cache and shard middlewares for those
// queries.
type dataObjPlanner struct {
	cfg              Config
	engineOpts       logql.EngineOpts
	logger           log.Logger
	limits           Limits
	schema           config.SchemaConfig
	merger           base.Merger
	metrics          *Metrics
	metricsNamespace string

	// cache is the results cache of the planned queries, or nil when they are not cached. extractor
	// cuts cached results by time.
	cache             cache.Cache
	extractor         base.Extractor
	cacheGenNumLoader base.CacheGenNumberLoader
	retentionEnabled  bool
}

// rangeQueryPlanner plans metric range queries. It cuts them at the interval of the plan, on
// multiples of it from the Unix epoch.
type rangeQueryPlanner struct {
	dataObjPlanner
	splitter *metricQuerySplitter
}

// instantQueryPlanner plans metric instant queries. It cuts their range vectors at the interval of
// the plan.
type instantQueryPlanner struct {
	dataObjPlanner
}

// prefers reports whether a request goes to the planner: when it prefers data objects over its
// range from start to end.
func (p *dataObjPlanner) prefers(ctx context.Context, queryPlan *plan.QueryPlan, query string, start, end time.Time) bool {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return false
	}
	// A query that does not parse fails on the default path with the usual error.
	expr, err := planExpr(queryPlan, query)
	if err != nil {
		return false
	}
	return dataObjResolve(p.cfg, p.limits, tenantIDs, expr, start, end).prefers()
}

// handler returns the handler of planned range queries. statsHandler answers index stats requests.
func (p *rangeQueryPlanner) handler(next, statsHandler base.Handler) base.Handler {
	// The first middlewares match those of the default chain of range queries.
	leading := []base.Middleware{
		QueryMetricsMiddleware(p.metrics.QueryMetrics),
		StatsCollectorMiddleware(),
		NewLimitsMiddleware(p.limits),
		NewHistogramGateMiddleware(p.engineOpts),
	}
	if p.cfg.AlignQueriesWithStep {
		leading = append(leading, base.StepAlignMiddleware)
	}
	return p.handlerWith(next, leading, func(ctx context.Context, r base.Request, next base.Handler) (base.Response, error) {
		return p.run(ctx, r, next, statsHandler)
	})
}

// handler returns the handler of planned instant queries. statsHandler answers index stats requests.
func (p *instantQueryPlanner) handler(next, statsHandler base.Handler) base.Handler {
	// The first middlewares match those of the default chain of instant queries.
	leading := []base.Middleware{
		StatsCollectorMiddleware(),
		NewLimitsMiddleware(p.limits),
		NewHistogramGateMiddleware(p.engineOpts),
	}
	return p.handlerWith(next, leading, func(ctx context.Context, r base.Request, next base.Handler) (base.Response, error) {
		return p.run(ctx, r, next, statsHandler)
	})
}

// handlerWith returns a handler that runs leading, then run, then retries and the data-object
// eligibility middleware, with the parallelism of the tenant.
func (p *dataObjPlanner) handlerWith(next base.Handler, leading []base.Middleware, run func(ctx context.Context, r base.Request, next base.Handler) (base.Response, error)) base.Handler {
	middlewares := append(append([]base.Middleware{}, leading...), base.MiddlewareFunc(func(next base.Handler) base.Handler {
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			return run(ctx, r, next)
		})
	}))
	if p.cfg.MaxRetries > 0 {
		middlewares = append(middlewares, base.NewRetryMiddleware(p.logger, p.cfg.MaxRetries, p.metrics.RetryMiddlewareMetrics, p.metricsNamespace))
	}
	// Keep the eligibility middleware last. It must judge the sub-queries that the queriers receive.
	middlewares = append(middlewares, newDataObjEligibilityMiddleware(p.cfg, p.limits, p.metrics.DataObjMetrics))
	return NewLimitedRoundTripper(next, p.limits, p.schema.Configs, middlewares...)
}

// plannedRequest is a request with the inputs of its plan.
type plannedRequest struct {
	tenantIDs  []string
	maxRange   time.Duration
	byGroup    matcherStats
	indexStats stats.Stats
	readsLines bool
	inputs     planInputs
}

// prepare reads the index stats of r and fills the inputs of its plan that do not depend on the kind
// of query.
func (p *dataObjPlanner) prepare(ctx context.Context, r base.Request, statsHandler base.Handler) (plannedRequest, error) {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return plannedRequest{}, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}
	params, err := ParamsFromRequest(r)
	if err != nil {
		return plannedRequest{}, err
	}
	expr := params.GetExpression()

	byGroup, err := p.indexStats(ctx, r, expr, statsHandler)
	if err != nil {
		return plannedRequest{}, httpgrpc.Errorf(http.StatusInternalServerError, "failed to get index stats for query: %s", err.Error())
	}

	// A query that reads only timestamps and labels does work for each entry. One that reads log
	// lines does work for each byte, and index bytes overstate the work of the first kind 15 to 50
	// times.
	indexStats := byGroup.merged()
	readsLines := readsLogLines(expr)
	work, workPerShard := indexStats.Entries, uint64(p.cfg.DataObjPlanner.EntriesPerShard)
	if readsLines {
		work, workPerShard = indexStats.Bytes, uint64(p.cfg.DataObjPlanner.BytesPerShard)
	}
	maxRange, _ := maxRangeVectorAndOffsetDuration(expr)
	return plannedRequest{
		tenantIDs:  tenantIDs,
		maxRange:   maxRange,
		byGroup:    byGroup,
		indexStats: indexStats,
		readsLines: readsLines,
		inputs: planInputs{
			work:         work,
			workPerShard: workPerShard,
			parallelism:  MinWeightedParallelism(ctx, tenantIDs, p.schema.Configs, p.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli())),
			maxRounds:    p.cfg.DataObjPlanner.MaxRounds,
		},
	}, nil
}

// execute checks the byte limits of r and planned, logs planned, then runs r through middlewares
// and next. limiter checks max_query_bytes_read.
func (p *dataObjPlanner) execute(ctx context.Context, r base.Request, next base.Handler, req plannedRequest, planned queryPlan, limiter *querySizeLimiter, middlewares []base.Middleware) (base.Response, error) {
	if err := p.checkQueryBytes(ctx, req.tenantIDs, r, req.byGroup, limiter); err != nil {
		return nil, err
	}
	if err := p.checkQuerierBytes(ctx, req.tenantIDs, req.indexStats, planned); err != nil {
		return nil, err
	}
	p.logPlan(ctx, r, req, planned)
	return base.MergeMiddlewares(middlewares...).Wrap(next).Do(ctx, r)
}

// run plans a range query, checks its byte limits, and runs it through the split, results cache
// and shard middlewares of the plan.
func (p *rangeQueryPlanner) run(ctx context.Context, r base.Request, next, statsHandler base.Handler) (base.Response, error) {
	rangeReq, ok := r.(*LokiRequest)
	if !ok {
		return nil, fmt.Errorf("expected *LokiRequest, got %T", r)
	}
	req, err := p.prepare(ctx, r, statsHandler)
	if err != nil {
		return nil, err
	}
	req.inputs.length = rangeReq.EndTs.Sub(rangeReq.StartTs)
	req.inputs.minInterval = req.maxRange
	req.inputs.countSplits = func(interval time.Duration) int {
		return len(p.splitter.splitWithInterval(time.Now(), req.tenantIDs, rangeReq, interval))
	}
	planned := choosePlan(req.inputs)

	// The size limit and the split middleware share one splitter, so that the limit counts the
	// splits that run.
	splitter := plannedRangeSplitter{splitter: p.splitter, interval: planned.interval}
	limiter := newQuerySizeLimiter(nil, p.engineOpts, p.logger, p.limits.MaxQueryBytesRead, maxQueryBytesReadSpec, statsHandler)
	limiter.splitter = splitter
	limiter.maxQueryLookback = p.limits.MaxQueryLookback
	middlewares, err := p.appendCacheAndShards([]base.Middleware{
		SplitByIntervalMiddleware(p.schema.Configs, p.limits, p.merger, splitter, p.metrics.SplitByMetrics),
	}, planned, planned.interval)
	if err != nil {
		return nil, err
	}
	return p.execute(ctx, r, next, req, planned, limiter, middlewares)
}

// run plans an instant query, checks its byte limits, and runs it through the range split, results
// cache and shard middlewares of the plan.
func (p *instantQueryPlanner) run(ctx context.Context, r base.Request, next, statsHandler base.Handler) (base.Response, error) {
	if _, ok := r.(*LokiInstantRequest); !ok {
		return nil, fmt.Errorf("expected *LokiInstantRequest, got %T", r)
	}
	req, err := p.prepare(ctx, r, statsHandler)
	if err != nil {
		return nil, err
	}
	req.inputs.length = req.maxRange
	req.inputs.countSplits = func(interval time.Duration) int {
		return int(math.Ceil(float64(req.maxRange) / float64(interval)))
	}
	planned := choosePlan(req.inputs)

	// A plan of one split leaves the range vector whole.
	interval := planned.interval
	if planned.splits <= 1 {
		interval = 0
	}
	// As in the default chain of instant queries, the limit does not count the data that the legs
	// read again.
	limiter := newQuerySizeLimiter(nil, p.engineOpts, p.logger, p.limits.MaxQueryBytesRead, maxQueryBytesReadSpec, statsHandler)
	middlewares, err := p.appendCacheAndShards([]base.Middleware{
		base.MiddlewareFunc(func(next base.Handler) base.Handler {
			split := newSplitByRange(p.logger, p.cfg, p.engineOpts, p.limits, p.cfg.InstantMetricQuerySplitAlign, p.metrics.rangeMapper, next)
			return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
				return split.splitWithInterval(ctx, req.tenantIDs, r, interval)
			})
		}),
	}, planned, interval)
	if err != nil {
		return nil, err
	}
	return p.execute(ctx, r, next, req, planned, limiter, middlewares)
}

// appendCacheAndShards appends the results cache, when results are cached, and the shard middleware
// of planned. interval is the split length the cache keys use.
func (p *dataObjPlanner) appendCacheAndShards(middlewares []base.Middleware, planned queryPlan, interval time.Duration) ([]base.Middleware, error) {
	if p.cache != nil {
		cacheMiddleware, err := base.NewResultsCacheMiddleware(
			p.logger,
			p.cache,
			plannedCacheKey{interval: interval, transformer: p.cfg.Transformer},
			p.limits,
			p.merger,
			p.extractor,
			p.cacheGenNumLoader,
			func(_ context.Context, r base.Request) bool {
				return !r.GetCachingOptions().Disabled
			},
			func(ctx context.Context, tenantIDs []string, r base.Request) int {
				return MinWeightedParallelism(ctx, tenantIDs, p.schema.Configs, p.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli()))
			},
			p.retentionEnabled,
			false,
			p.metrics.ResultsCacheMetrics,
		)
		if err != nil {
			return nil, err
		}
		middlewares = append(middlewares, cacheMiddleware)
	}
	if planned.shards > 1 {
		middlewares = append(middlewares, newFixedShardMiddleware(p.cfg, p.engineOpts, p.logger, p.limits, planned.shards, p.metrics.shardMapper))
	}
	return middlewares, nil
}

// matcherStats holds the index stats of each matcher group of a query.
type matcherStats struct {
	groups []syntax.MatcherRange
	// stats holds the stats of each group of groups, in the same order.
	stats []*stats.Stats
}

// merged returns the sum of the stats of all groups.
func (m matcherStats) merged() stats.Stats {
	return stats.MergeStats(m.stats...)
}

// indexStats returns the index stats of every matcher group of expr over the range of r. They are
// the stats that the size limiter reads, so the planner and the limit share one lookup.
func (p *dataObjPlanner) indexStats(ctx context.Context, r base.Request, expr syntax.Expr, statsHandler base.Handler) (matcherStats, error) {
	groups, err := syntax.MatcherGroups(expr)
	if err != nil {
		return matcherStats{}, err
	}
	if len(groups) == 0 {
		groups = append(groups, syntax.MatcherRange{})
	}
	// Ten stats requests at a time bound the load of a query with many legs, as in the size limiter.
	const maxConcurrentIndexReq = 10
	results, err := getStatsForMatchers(ctx, util_log.WithContext(ctx, p.logger), statsHandler,
		model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli()), groups, maxConcurrentIndexReq, p.engineOpts.MaxLookBackPeriod, nil)
	if err != nil {
		return matcherStats{}, err
	}
	return matcherStats{groups: groups, stats: results}, nil
}

// checkQueryBytes returns an error when r reads more than max_query_bytes_read. It reads the bytes
// of r from byGroup, the index stats the planner already holds, so it looks up the index again only
// for a query limits context that covers more than r. limiter has the splitter of the plan, or none
// when the query is not split by time.
func (p *dataObjPlanner) checkQueryBytes(ctx context.Context, tenantIDs []string, r base.Request, byGroup matcherStats, limiter *querySizeLimiter) error {
	return limiter.checkLimit(ctx, tenantIDs, r, func(lookbackStart time.Time) (uint64, error) {
		combined := combinedBytesRead(byGroup.groups, byGroup.stats, r.GetStart(), r.GetEnd(), lookbackStart, func() []base.Request {
			return limiter.split(tenantIDs, r)
		})
		return combined.Bytes, nil
	})
}

// checkQuerierBytes rejects a plan whose sub-queries read more than max_querier_bytes_read on
// average. The bytes come from the index, as in the default shard middleware. A query that cannot
// be sharded runs fewer, larger sub-queries than the plan, so the check can let it through.
func (p *dataObjPlanner) checkQuerierBytes(ctx context.Context, tenantIDs []string, indexStats stats.Stats, planned queryPlan) error {
	limit := validation.SmallestPositiveNonZeroIntPerTenant(tenantIDs, func(id string) int { return p.limits.MaxQuerierBytesRead(ctx, id) })
	if limit <= 0 || planned.subQueries() <= 0 {
		return nil
	}
	perSubQuery := indexStats.Bytes / uint64(planned.subQueries())
	if perSubQuery <= uint64(limit) {
		return nil
	}
	return maxQuerierBytesReadShardableSpec.exceededErr(humanize.IBytes(perSubQuery), humanize.IBytes(uint64(limit)))
}

// logPlan logs the inputs and the result of planning r.
func (p *dataObjPlanner) logPlan(ctx context.Context, r base.Request, req plannedRequest, planned queryPlan) {
	level.Info(util_log.WithContext(ctx, p.logger)).Log(
		"msg", "dataobj query plan",
		"query_hash", util.HashedQuery(r.GetQuery()),
		"length", req.inputs.length,
		"index_entries", req.indexStats.Entries,
		"index_bytes", req.indexStats.Bytes,
		"reads_lines", req.readsLines,
		"work_per_shard", req.inputs.workPerShard,
		"parallelism", req.inputs.parallelism,
		"split_interval", planned.interval,
		"splits", planned.splits,
		"shards", planned.shards,
		"sub_queries", planned.subQueries(),
	)
}

// plannedRangeSplitter cuts range queries at a fixed interval, on multiples of it from the Unix epoch.
type plannedRangeSplitter struct {
	splitter *metricQuerySplitter
	interval time.Duration
}

func (s plannedRangeSplitter) split(execTime time.Time, tenantIDs []string, r base.Request) ([]base.Request, bool) {
	req, ok := r.(*LokiRequest)
	if !ok {
		return nil, false
	}
	return s.splitter.splitWithInterval(execTime, tenantIDs, req, s.interval), true
}

// plannedCacheKey generates the results cache keys of planned queries. The key holds the split
// interval, because results of one key must come from splits of the same length.
type plannedCacheKey struct {
	interval    time.Duration
	transformer UserIDTransformer
}

func (k plannedCacheKey) GenerateCacheKey(ctx context.Context, userID string, r resultscache.Request) string {
	var bucket int64
	if ms := k.interval.Milliseconds(); ms > 0 {
		bucket = r.GetStart().UnixMilli() / ms
	}
	if k.transformer != nil {
		userID = k.transformer(ctx, userID)
	}
	return fmt.Sprintf("dataobj-plan:%s:%s:%d:%d:%d", userID, r.GetQuery(), r.GetStep(), bucket, k.interval)
}
