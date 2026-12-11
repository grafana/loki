package queryrange

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	// shard buckets, so a power of two up to 32 shards reads no data twice. Benchmarks found that 4
	// shards about halve the latency of queries that read 150 MB or more, at a small cost in querier
	// time.
	plannerMinShards = 4
	plannerMaxShards = 32
)

// DataObjPlannerConfig configures the planner of metric queries that prefer data objects.
type DataObjPlannerConfig struct {
	// Enabled sends metric queries that prefer data objects to the planner, instead of the default
	// split and shard middlewares. Planned queries use their own results cache keys, and apply
	// max_querier_bytes_read to the average sub-query of the plan.
	Enabled bool `yaml:"enabled"`

	// EntriesPerShard is the index entries one shard should read, for a query that reads only
	// timestamps and stream labels, such as count_over_time without a pipeline.
	EntriesPerShard int `yaml:"entries_per_shard"`

	// BytesPerShard is the index bytes one shard should read, for a query that reads log lines:
	// one with a pipeline, an unwrap, or a bytes aggregation. Such a query reads the lines, so its
	// work follows their bytes, not the number of entries.
	BytesPerShard flagext.ByteSize `yaml:"bytes_per_shard"`

	// MaxRounds limits the sub-queries of a query to this many times its parallelism. A query
	// keeps at least plannerMinShards shards per split, and its splits grow to at most twice the
	// query length, so it can exceed the limit.
	MaxRounds int `yaml:"max_rounds"`
}

// RegisterFlagsWithPrefix registers the flags of the planner.
func (cfg *DataObjPlannerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false, "Experimental: Plan the splits and shards of metric queries that prefer data objects from their index stats and the parallelism of the tenant, instead of the default split and shard settings. Planned queries use their own results cache keys, and apply max_querier_bytes_read to the average sub-query of the plan.")
	f.IntVar(&cfg.EntriesPerShard, prefix+"entries-per-shard", 8_000_000, "Experimental: The index entries one shard should read, for a metric query that reads only timestamps and stream labels.")
	cfg.BytesPerShard = 200 * 1024 * 1024
	f.Var(&cfg.BytesPerShard, prefix+"bytes-per-shard", "Experimental: The index bytes one shard should read, for a metric query that reads log lines: one with a pipeline, an unwrap, or a bytes aggregation.")
	f.IntVar(&cfg.MaxRounds, prefix+"max-rounds", 4, "Experimental: The most sub-queries of a planned query, as a multiple of the parallelism of the tenant. A query keeps at least 4 shards per split, and its splits grow to at most twice the query length, so it can exceed this limit.")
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

// work returns the work of a query from its index stats, and the work one shard should do, in the
// same unit. The work of a query that reads only timestamps and labels follows its entries. The
// work of one that reads log lines follows its bytes. For the first kind, index bytes overstate the
// processed bytes 15 to 50 times.
func (cfg DataObjPlannerConfig) work(indexStats stats.Stats, readsLines bool) (work, perShard uint64) {
	if readsLines {
		return indexStats.Bytes, uint64(cfg.BytesPerShard)
	}
	return indexStats.Entries, uint64(cfg.EntriesPerShard)
}

// queryPlan is the split interval and the shards of a planned query.
type queryPlan struct {
	interval time.Duration
	splits   int
	// shards is a power of two from plannerMinShards to plannerMaxShards.
	shards int
}

// subQueries returns the number of sub-queries of the plan.
func (p queryPlan) subQueries() int {
	return p.splits * p.shards
}

// splitInterval returns the split length of the plan. It returns 0 for a plan of one split, which
// does not split the query.
func (p queryPlan) splitInterval() time.Duration {
	if p.splits <= 1 {
		return 0
	}
	return p.interval
}

// splitShape describes how a query splits by time.
type splitShape struct {
	// length is the time the query splits: the range of a range query, or the range vector of an
	// instant query.
	length time.Duration
	// minInterval is the shortest split length allowed. For a range query it is the longest range
	// vector, so each split reads at most twice the data of its own range. It is 0 when any length
	// works.
	minInterval time.Duration
	// countSplits returns the number of splits of the query for a split interval.
	countSplits func(interval time.Duration) int
}

// planInputs are the inputs of choosePlan.
type planInputs struct {
	splitShape
	// work is the work of the query from its index stats: entries, or bytes for a query that reads
	// log lines. workPerShard is the work one shard should do, in the same unit.
	work         uint64
	workPerShard uint64
	parallelism  int
	maxRounds    int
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
// No split is shorter than minInterval or plannerMinSplitInterval. When the splits are at least
// twice the length and have plannerMinShards shards, choosePlan returns the plan even if it is over
// the cap.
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

// workPerSplit returns work divided by splits, rounded up. It treats splits below 1 as 1.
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

// dataObjPlanner holds the state that the range and instant planners share. A planner runs a
// metric query that prefers data objects. It plans the query from the index stats of the query and
// the parallelism of the tenant. It replaces the default split, results cache, shard and size limit
// middlewares.
type dataObjPlanner struct {
	cfg              Config
	engineOpts       logql.EngineOpts
	logger           log.Logger
	limits           Limits
	schema           config.SchemaConfig
	merger           base.Merger
	metrics          *Metrics
	metricsNamespace string

	// results is the results cache of the planned queries, or nil when they are not cached.
	results *plannedResultsCache
}

// plannedResultsCache is the results cache of planned queries.
type plannedResultsCache struct {
	cache cache.Cache
	// extractor cuts cached results by time.
	extractor         base.Extractor
	cacheGenNumLoader base.CacheGenNumberLoader
	retentionEnabled  bool
}

// newDataObjPlanner returns the state that the range and instant planners share. results is nil
// when planned queries are not cached.
func newDataObjPlanner(cfg Config, engineOpts logql.EngineOpts, logger log.Logger, limits Limits, schema config.SchemaConfig, merger base.Merger, metrics *Metrics, metricsNamespace string, results *plannedResultsCache) dataObjPlanner {
	return dataObjPlanner{
		cfg:              cfg,
		engineOpts:       engineOpts,
		logger:           logger,
		limits:           limits,
		schema:           schema,
		merger:           merger,
		metrics:          metrics,
		metricsNamespace: metricsNamespace,
		results:          results,
	}
}

// rangeQueryPlanner plans metric range queries. It cuts them at the interval of the plan, on
// multiples of it from the Unix epoch. The ingester query window uses the ingester split interval,
// when one is set.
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
// eligibility middleware. NewLimitedRoundTripper bounds the sub-queries in flight to the
// parallelism of the tenant.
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

// plannedRequest is a request with its index stats and its plan.
type plannedRequest struct {
	tenantIDs  []string
	expr       syntax.Expr
	byGroup    matcherStats
	readsLines bool
	inputs     planInputs
	plan       queryPlan
}

// plan looks up the index stats of r and chooses its plan. shapeOf returns how r splits by time,
// from the tenants and the expression of r.
func (p *dataObjPlanner) plan(ctx context.Context, r base.Request, statsHandler base.Handler, shapeOf func(tenantIDs []string, expr syntax.Expr) splitShape) (plannedRequest, error) {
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
		// The shard middleware of the default path also fails the query. Wrap the error, so that a
		// canceled query keeps its status.
		return plannedRequest{}, fmt.Errorf("get index stats of planned query: %w", err)
	}

	readsLines := readsLogLines(expr)
	work, workPerShard := p.cfg.DataObjPlanner.work(byGroup.merged(), readsLines)
	inputs := planInputs{
		splitShape:   shapeOf(tenantIDs, expr),
		work:         work,
		workPerShard: workPerShard,
		parallelism:  MinWeightedParallelism(ctx, tenantIDs, p.schema.Configs, p.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli())),
		maxRounds:    p.cfg.DataObjPlanner.MaxRounds,
	}
	return plannedRequest{
		tenantIDs:  tenantIDs,
		expr:       expr,
		byGroup:    byGroup,
		readsLines: readsLines,
		inputs:     inputs,
		plan:       choosePlan(inputs),
	}, nil
}

// execute checks the byte limits of req, logs its plan, then runs r through split, the results
// cache and the shard middleware of the plan. checker checks max_query_bytes_read. cacheInterval
// is the split length that the cache keys use.
func (p *dataObjPlanner) execute(ctx context.Context, r base.Request, next base.Handler, req plannedRequest, checker *querySizeChecker, split base.Middleware, cacheInterval time.Duration) (base.Response, error) {
	if err := p.checkQueryBytes(ctx, r, req, checker); err != nil {
		return nil, err
	}
	if err := p.checkQuerierBytes(ctx, req); err != nil {
		return nil, err
	}

	middlewares := []base.Middleware{split}
	if p.results != nil {
		cacheMiddleware, err := p.resultsCache(cacheInterval)
		if err != nil {
			return nil, fmt.Errorf("create results cache of planned query: %w", err)
		}
		middlewares = append(middlewares, cacheMiddleware)
	}
	middlewares = append(middlewares, newFixedShardMiddleware(p.cfg, p.engineOpts, p.logger, p.limits, req.plan.shards, p.metrics.shardMapper))

	p.logPlan(ctx, r, req)
	return base.MergeMiddlewares(middlewares...).Wrap(next).Do(ctx, r)
}

// run plans a range query, checks its byte limits, and runs it through the split, results cache
// and shard middlewares of the plan.
func (p *rangeQueryPlanner) run(ctx context.Context, r base.Request, next, statsHandler base.Handler) (base.Response, error) {
	rangeReq, ok := r.(*LokiRequest)
	if !ok {
		return nil, fmt.Errorf("expected *LokiRequest, got %T", r)
	}
	req, err := p.plan(ctx, r, statsHandler, func(tenantIDs []string, expr syntax.Expr) splitShape {
		maxRange, _ := maxRangeVectorAndOffsetDuration(expr)
		return splitShape{
			length:      rangeReq.EndTs.Sub(rangeReq.StartTs),
			minInterval: maxRange,
			countSplits: func(interval time.Duration) int {
				return len(p.splitter.splitWithInterval(time.Now(), tenantIDs, rangeReq, interval))
			},
		}
	})
	if err != nil {
		return nil, err
	}

	// The checker and the split middleware share one splitter, so that the checker counts the data
	// that the splits read again.
	splitter := plannedRangeSplitter{splitter: p.splitter, interval: req.plan.interval}
	checker := newQuerySizeChecker(p.engineOpts, p.logger, p.limits.MaxQueryBytesRead, maxQueryBytesReadSpec, statsHandler,
		&splitReReads{splitter: splitter, maxQueryLookback: p.limits.MaxQueryLookback})
	split := SplitByIntervalMiddleware(p.schema.Configs, p.limits, p.merger, splitter, p.metrics.SplitByMetrics)
	// The cache keys use the plan interval even for one split. With interval 0, every time window
	// of the query would share one key, and its cached extent would grow with each refresh.
	return p.execute(ctx, r, next, req, checker, split, req.plan.interval)
}

// run plans an instant query, checks its byte limits, and runs it through the range split, results
// cache and shard middlewares of the plan.
func (p *instantQueryPlanner) run(ctx context.Context, r base.Request, next, statsHandler base.Handler) (base.Response, error) {
	instantReq, ok := r.(*LokiInstantRequest)
	if !ok {
		return nil, fmt.Errorf("expected *LokiInstantRequest, got %T", r)
	}
	req, err := p.plan(ctx, r, statsHandler, func(_ []string, expr syntax.Expr) splitShape {
		maxRange, _ := maxRangeVectorAndOffsetDuration(expr)
		return splitShape{
			length: maxRange,
			countSplits: func(interval time.Duration) int {
				return p.legs(expr, instantReq.TimeTs, interval)
			},
		}
	})
	if err != nil {
		return nil, err
	}

	interval := req.plan.splitInterval()
	// The checker counts no re-reads, because the legs of a range vector do not overlap. As on the
	// default path, it does not start the query limits context at the max query lookback.
	checker := newQuerySizeChecker(p.engineOpts, p.logger, p.limits.MaxQueryBytesRead, maxQueryBytesReadSpec, statsHandler, nil)
	split := base.MiddlewareFunc(func(next base.Handler) base.Handler {
		splitter := newSplitByRange(p.logger, p.cfg, p.engineOpts, p.limits, p.cfg.InstantMetricQuerySplitAlign, p.metrics.rangeMapper, next)
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			return splitter.splitWithInterval(ctx, req.tenantIDs, r, interval)
		})
	})
	return p.execute(ctx, r, next, req, checker, split, interval)
}

// legs returns the downstream queries that the range split makes of the instant query expr at
// time at, with legs of interval. It returns 1 when the range split passes the query on whole:
// for an interval of 0, or an expression that the range mapper cannot split. A Parse error also
// returns 1, because the range split then fails the query with that error.
func (p *instantQueryPlanner) legs(expr syntax.Expr, at time.Time, interval time.Duration) int {
	if interval <= 0 {
		return 1
	}
	mapperStats := logql.NewMapperStats()
	var (
		mapper logql.RangeMapper
		err    error
	)
	if p.cfg.InstantMetricQuerySplitAlign {
		mapper, err = logql.NewRangeMapperWithSplitAlign(interval, at, rangeSplitProbeMetrics, mapperStats)
	} else {
		mapper, err = logql.NewRangeMapper(interval, rangeSplitProbeMetrics, mapperStats)
	}
	if err != nil {
		return 1
	}
	if noop, _, err := mapper.Parse(expr); err != nil || noop {
		return 1
	}
	return max(mapperStats.GetSplitQueries(), 1)
}

// resultsCache returns the results cache middleware of planned queries. interval is the split
// length that the cache keys use. p.results must not be nil.
func (p *dataObjPlanner) resultsCache(interval time.Duration) (base.Middleware, error) {
	return base.NewResultsCacheMiddleware(
		p.logger,
		p.results.cache,
		plannedCacheKey{interval: interval, transformer: p.cfg.Transformer},
		p.limits,
		p.merger,
		p.results.extractor,
		p.results.cacheGenNumLoader,
		func(_ context.Context, r base.Request) bool {
			return !r.GetCachingOptions().Disabled
		},
		func(ctx context.Context, tenantIDs []string, r base.Request) int {
			return MinWeightedParallelism(ctx, tenantIDs, p.schema.Configs, p.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli()))
		},
		p.results.retentionEnabled,
		false,
		p.metrics.ResultsCacheMetrics,
	)
}

// indexStats returns the index stats of every matcher group of expr over the range of r.
func (p *dataObjPlanner) indexStats(ctx context.Context, r base.Request, expr syntax.Expr, statsHandler base.Handler) (matcherStats, error) {
	groups, err := syntax.MatcherGroups(expr)
	if err != nil {
		return matcherStats{}, err
	}
	if len(groups) == 0 {
		groups = append(groups, syntax.MatcherRange{})
	}
	// Ten concurrent stats requests bound the index load of a query with many matcher groups.
	const maxConcurrentIndexReq = 10
	return lookupMatcherStats(ctx, util_log.WithContext(ctx, p.logger), statsHandler, r.GetStart(), r.GetEnd(), groups, maxConcurrentIndexReq, p.engineOpts.MaxLookBackPeriod, nil)
}

// checkQueryBytes returns an error when r reads more than max_query_bytes_read. It takes the bytes
// of r from the index stats of req, so it does not look up the index again for r. A query limits
// context still needs its own lookup.
func (p *dataObjPlanner) checkQueryBytes(ctx context.Context, r base.Request, req plannedRequest, checker *querySizeChecker) error {
	return checker.checkLimit(ctx, req.tenantIDs, r, func(lookbackStart time.Time) (uint64, error) {
		read := req.byGroup.bytesRead(lookbackStart, func() []base.Request {
			return checker.split(req.tenantIDs, r)
		})
		return read.Bytes, nil
	})
}

// shardProbeMetrics and rangeSplitProbeMetrics count the parses that the planner makes to check how
// a query splits and shards. They are not registered, so these parses do not count queries twice in
// the mapper metrics.
var (
	shardProbeMetrics      = logql.NewShardMapperMetrics(nil)
	rangeSplitProbeMetrics = logql.NewRangeMapperMetrics(nil)
)

// checkQuerierBytes rejects a plan whose sub-queries read more than max_querier_bytes_read on
// average. The bytes come from the index, as in the default shard middleware, and do not count the
// data that splits read again. A query that the shard mapper cannot shard runs one sub-query for
// each split.
func (p *dataObjPlanner) checkQuerierBytes(ctx context.Context, req plannedRequest) error {
	limit := validation.SmallestPositiveNonZeroIntPerTenant(req.tenantIDs, func(id string) int { return p.limits.MaxQuerierBytesRead(ctx, id) })
	if limit <= 0 {
		return nil
	}

	mapper := logql.NewShardMapper(fixedShardStrategy(req.plan.shards), shardProbeMetrics, shardAggregations(p.cfg, p.limits, req.tenantIDs))
	noop, _, _, err := mapper.Parse(req.expr)
	if err != nil {
		return fmt.Errorf("map planned query to check max_querier_bytes_read: %w", err)
	}
	subQueries, spec := req.plan.subQueries(), maxQuerierBytesReadShardableSpec
	if noop {
		subQueries, spec = req.plan.splits, maxQuerierBytesReadUnshardableSpec
	}

	perSubQuery := req.byGroup.merged().Bytes / uint64(max(subQueries, 1))
	if perSubQuery <= uint64(limit) {
		return nil
	}
	return spec.exceededErr(humanize.IBytes(perSubQuery), humanize.IBytes(uint64(limit)))
}

// logPlan logs the inputs and the result of planning r.
func (p *dataObjPlanner) logPlan(ctx context.Context, r base.Request, req plannedRequest) {
	indexStats := req.byGroup.merged()
	level.Info(util_log.WithContext(ctx, p.logger)).Log(
		"msg", "dataobj query plan",
		"query_hash", util.HashedQuery(r.GetQuery()),
		"length", req.inputs.length,
		"index_entries", indexStats.Entries,
		"index_bytes", indexStats.Bytes,
		"reads_lines", req.readsLines,
		"work_per_shard", req.inputs.workPerShard,
		"parallelism", req.inputs.parallelism,
		"split_interval", req.plan.interval,
		"splits", req.plan.splits,
		"shards", req.plan.shards,
		"sub_queries", req.plan.subQueries(),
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
