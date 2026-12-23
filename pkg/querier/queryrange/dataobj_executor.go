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
	logqlstats "github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache/resultscache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/stats"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/querylimits"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

const (
	// plannerBaseSplitInterval is the split length the planner starts from. It is the window of the
	// metastore, so splits line up with the data objects.
	plannerBaseSplitInterval = metastore.MetastoreWindowSize

	// plannerMinSplitInterval is the shortest split the planner cuts for a query that reads log lines.
	// Its lines dominate its bytes, so a shorter split reads almost no data again.
	plannerMinSplitInterval = 30 * time.Minute

	// plannerMinCountSplitInterval is the shortest split the planner cuts for a query that reads only
	// timestamps and labels. Each split re-reads pages of the timestamp and label columns, so a
	// shorter split reads more data again.
	plannerMinCountSplitInterval = time.Hour

	// plannerMinShards and plannerMaxShards bound the shards of a split. Data objects hold 32
	// shard buckets, so a power of two up to 32 shards reads no data twice. Benchmarks found that 4
	// shards about halve the latency of queries that read 150 MB or more, at a small cost in querier
	// time.
	plannerMinShards = 4
	plannerMaxShards = 32
)

// DataObjPlannerConfig configures the planner of metric range queries that prefer data objects.
type DataObjPlannerConfig struct {
	// Enabled runs metric range queries that prefer data objects with a plan, instead of the default
	// split and shard middlewares. It applies only when sharded queries are enabled.
	Enabled bool `yaml:"enabled"`

	// EntriesPerShard is the index entries one shard should read, for a query that reads only
	// timestamps and stream labels, such as count_over_time without a pipeline.
	EntriesPerShard int `yaml:"entries_per_shard"`

	// BytesPerShard is the index bytes one shard should read, for a query that reads log lines:
	// one with a pipeline, an unwrap, or a bytes aggregation.
	BytesPerShard flagext.ByteSize `yaml:"bytes_per_shard"`

	// MaxRounds limits the sub-queries of a query to this many times the capacity. A query keeps at
	// least plannerMinShards shards per split, so it can exceed the limit.
	MaxRounds int `yaml:"max_rounds"`

	// Capacity is the number of sub-queries that the queriers run at the same time for a tenant. 0
	// uses the max query parallelism of the tenant.
	Capacity int `yaml:"capacity"`
}

// RegisterFlagsWithPrefix registers the flags of the planner.
func (cfg *DataObjPlannerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false, "Experimental: Plan the splits and shards of metric range queries that prefer data objects from their index stats and the parallelism of the tenant, instead of the default split and shard settings. Planned queries use their own results cache keys. It applies only when sharded queries are enabled.")
	f.IntVar(&cfg.EntriesPerShard, prefix+"entries-per-shard", 8_000_000, "Experimental: The index entries one shard should read, for a metric query that reads only timestamps and stream labels.")
	cfg.BytesPerShard = 200 * 1024 * 1024
	f.Var(&cfg.BytesPerShard, prefix+"bytes-per-shard", "Experimental: The index bytes one shard should read, for a metric query that reads log lines: one with a pipeline, an unwrap, or a bytes aggregation.")
	f.IntVar(&cfg.MaxRounds, prefix+"max-rounds", 4, "Experimental: The most sub-queries of a planned query, as a multiple of the capacity. A query keeps at least 4 shards per split, so it can exceed this limit.")
	f.IntVar(&cfg.Capacity, prefix+"capacity", 0, "Experimental: The number of sub-queries that the queriers run at the same time for a tenant. The planner sizes plans to it. 0 uses the max query parallelism of the tenant.")
}

// Validate returns an error when the planner is enabled with a setting that is not positive.
func (cfg *DataObjPlannerConfig) Validate() error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.EntriesPerShard <= 0 || cfg.BytesPerShard == 0 || cfg.MaxRounds <= 0 {
		return errors.New("invalid dataobj_planner config: entries_per_shard, bytes_per_shard and max_rounds must be greater than 0")
	}
	if cfg.Capacity < 0 {
		return errors.New("invalid dataobj_planner config: capacity must not be negative")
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

// planInputs are the inputs of choosePlan.
type planInputs struct {
	// work is the work of the query from its index stats: entries, or bytes for a query that reads
	// log lines. workPerShard is the work one shard should do, in the same unit.
	work         uint64
	workPerShard uint64
	// capacity is the number of sub-queries that run at the same time.
	capacity  int
	maxRounds int
	// length is the range of the query.
	length time.Duration
	// minInterval is the shortest split length allowed: the longest range vector of the query, so
	// each split reads at most twice the data of its own range.
	minInterval time.Duration
	// countSplits returns the number of splits of the query for a split interval.
	countSplits func(interval time.Duration) int
	// shortestSplit is the shortest split length that choosePlan cuts to spread a heavy query.
	shortestSplit time.Duration
}

// maxSubQueries returns the most sub-queries of a plan: maxRounds times the capacity.
func (in planInputs) maxSubQueries() int {
	return max(in.maxRounds, 1) * max(in.capacity, 1)
}

// shortestSplit returns the shortest split length of a query whose longest range vector is
// maxRange. A query that reads log lines can use shorter splits than one that reads only timestamps
// and labels, because its splits read less data again.
func shortestSplit(maxRange time.Duration, readsLines bool) time.Duration {
	if readsLines {
		return max(plannerMinSplitInterval, maxRange)
	}
	return max(plannerMinCountSplitInterval, maxRange)
}

// choosePlan returns the plan of a query.
//
// It starts from splits of plannerBaseSplitInterval, or minInterval when that is longer. Each split
// gets one shard for each workPerShard of its share of the work, as a power of two from
// plannerMinShards to plannerMaxShards. Then:
//   - Over the most sub-queries, it lengthens the splits, then lowers the most shards allowed. A
//     longer split reads less data again, and shards up to plannerMaxShards read none.
//   - When a split needs more than the most shards, it halves the splits within the most
//     sub-queries. It keeps a shorter split only when that adds sub-queries. A heavy query then
//     gets shards nearer workPerShard.
//
// No split is shorter than minInterval, nor shorter than shortestSplit after halving. When the splits are at least
// twice the length and have plannerMinShards shards, choosePlan returns the plan even if it is over
// the cap.
func choosePlan(in planInputs) queryPlan {
	maxSubQueries := in.maxSubQueries()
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

	// Halving a split that covers the whole query adds no sub-queries, so the loop goes on halving
	// past it. It keeps only a plan that adds sub-queries.
	for interval := result.interval / 2; interval >= in.shortestSplit &&
		neededShards(workPerSplit(in.work, result.splits), in.workPerShard) > uint64(maxShards); interval /= 2 {
		shorter := at(interval)
		if shorter.subQueries() > maxSubQueries {
			break
		}
		if shorter.subQueries() > result.subQueries() {
			result = shorter
		}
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

// dataObjExecutor runs metric range queries that prefer data objects. It replaces the default
// middleware chain for those queries with one function: it checks the limits, looks up the index
// stats once, plans the splits and shards from them, and runs the plan.
type dataObjExecutor struct {
	cfg              Config
	engineOpts       logql.EngineOpts
	logger           log.Logger
	limits           Limits
	schema           config.SchemaConfig
	merger           base.Merger
	metrics          *Metrics
	metricsNamespace string
	splitter         *metricQuerySplitter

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

// prefers reports whether the executor runs r: when r prefers data objects over its range.
func (e *dataObjExecutor) prefers(ctx context.Context, r *LokiRequest) bool {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return false
	}
	// A query that does not parse fails on the default path with the usual error.
	expr, err := planExpr(r.Plan, r.Query)
	if err != nil {
		return false
	}
	return dataObjResolve(e.cfg, e.limits, tenantIDs, expr, r.StartTs, r.EndTs).prefers()
}

// handler returns the handler of planned queries. next answers the sub-queries, and statsHandler
// answers index stats requests.
//
// NewLimitedRoundTripper bounds the sub-queries in flight to the parallelism of the tenant. The
// sub-queries go through retries and the data-object eligibility middleware, as on the default
// path.
func (e *dataObjExecutor) handler(next, statsHandler base.Handler) base.Handler {
	middlewares := []base.Middleware{
		base.MiddlewareFunc(func(downstream base.Handler) base.Handler {
			return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
				req, ok := r.(*LokiRequest)
				if !ok {
					return nil, fmt.Errorf("expected *LokiRequest, got %T", r)
				}
				return e.metricRange(ctx, req, statsHandler, downstream)
			})
		}),
	}
	if e.cfg.MaxRetries > 0 {
		middlewares = append(middlewares, base.NewRetryMiddleware(e.logger, e.cfg.MaxRetries, e.metrics.RetryMiddlewareMetrics, e.metricsNamespace))
	}
	// Keep the eligibility middleware last. It must judge the sub-queries that the queriers receive.
	middlewares = append(middlewares, newDataObjEligibilityMiddleware(e.cfg, e.limits, e.metrics.DataObjMetrics))

	return base.MergeMiddlewares(
		QueryMetricsMiddleware(e.metrics.QueryMetrics),
		StatsCollectorMiddleware(),
	).Wrap(NewLimitedRoundTripper(next, e.limits, e.schema.Configs, middlewares...))
}

// metricRange runs a metric range query. downstream answers the sub-queries.
func (e *dataObjExecutor) metricRange(ctx context.Context, req *LokiRequest, statsHandler, downstream base.Handler) (base.Response, error) {
	logger := util_log.WithContext(ctx, e.logger)
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	clamped, outside, err := clampToLimits(ctx, logger, e.limits, tenantIDs, req)
	if err != nil {
		return nil, err
	}
	if outside {
		return NewEmptyResponse(clamped)
	}
	req = clamped.(*LokiRequest)
	expr, err := planExpr(req.Plan, req.Query)
	if err != nil {
		return nil, err
	}
	if err := e.engineOpts.CheckHistograms(expr); err != nil {
		return nil, err
	}
	if e.cfg.AlignQueriesWithStep && req.Step > 0 {
		req = req.WithStartEnd(alignToStep(req.StartTs, req.Step), alignToStep(req.EndTs, req.Step)).(*LokiRequest)
	}

	groups, groupStats, err := e.indexStats(ctx, req.StartTs, req.EndTs, expr, statsHandler)
	if err != nil {
		// The shard middleware of the default path also fails the query. Wrap the error, so that a
		// canceled query keeps its status.
		return nil, fmt.Errorf("get index stats of planned query: %w", err)
	}
	indexStats := stats.MergeStats(groupStats...)

	now := time.Now().UTC()
	readsLines := readsLogLines(expr)
	work, workPerShard := e.cfg.DataObjPlanner.work(indexStats, readsLines)
	maxRange, _ := maxRangeVectorAndOffsetDuration(expr)
	capacity := e.cfg.DataObjPlanner.Capacity
	if capacity <= 0 {
		capacity = MinWeightedParallelism(ctx, tenantIDs, e.schema.Configs, e.limits, model.Time(req.StartTs.UnixMilli()), model.Time(req.EndTs.UnixMilli()))
	}
	inputs := planInputs{
		work:         work,
		workPerShard: workPerShard,
		capacity:     capacity,
		maxRounds:    e.cfg.DataObjPlanner.MaxRounds,
		length:       req.EndTs.Sub(req.StartTs),
		minInterval:  maxRange,
		countSplits: func(interval time.Duration) int {
			return len(e.splitter.splitWithInterval(now, tenantIDs, req, interval))
		},
	}
	inputs.shortestSplit = shortestSplit(maxRange, readsLines)
	plan := choosePlan(inputs)
	splits := e.splitter.splitWithInterval(now, tenantIDs, req, plan.interval)

	if err := e.checkQueryBytes(ctx, tenantIDs, req, groups, groupStats, splits, plan.interval, statsHandler); err != nil {
		return nil, err
	}
	sharding := &fixedSharding{
		cfg:     e.cfg,
		limits:  e.limits,
		shards:  plan.shards,
		metrics: e.metrics.shardMapper,
		ng:      logql.NewDownstreamEngine(e.engineOpts, DownstreamHandler{limits: e.limits, next: downstream}, e.limits, e.logger),
		next:    downstream,
	}
	if err := e.checkQuerierBytes(ctx, tenantIDs, expr, indexStats, plan); err != nil {
		return nil, err
	}

	level.Info(logger).Log(
		"msg", "dataobj query plan",
		"query_hash", util.HashedQuery(req.Query),
		"length", inputs.length,
		"index_entries", indexStats.Entries,
		"index_bytes", indexStats.Bytes,
		"reads_lines", readsLines,
		"work_per_shard", workPerShard,
		"capacity", inputs.capacity,
		"split_interval", plan.interval,
		"splits", plan.splits,
		"shards", plan.shards,
		"sub_queries", plan.subQueries(),
	)

	// As on the default path, a split that ends inside the min sharding lookback runs unsharded, so
	// that sharding does not multiply the load on the ingesters.
	var splitHandler base.Handler = &shardSplitter{limits: e.limits, shardingware: sharding, next: downstream, now: time.Now}
	if e.results != nil {
		cacheMiddleware, err := e.resultsCache(plan.interval)
		if err != nil {
			return nil, fmt.Errorf("create results cache of planned query: %w", err)
		}
		splitHandler = cacheMiddleware.Wrap(splitHandler)
	}
	// The split middleware runs the splits concurrently, merges them, and applies the series limit.
	return SplitByIntervalMiddleware(e.schema.Configs, e.limits, e.merger, plannedSplits(splits), e.metrics.SplitByMetrics).
		Wrap(splitHandler).Do(ctx, req)
}

// alignToStep returns t rounded down to a multiple of step milliseconds. step must be greater
// than 0.
func alignToStep(t time.Time, step int64) time.Time {
	return time.UnixMilli((t.UnixMilli() / step) * step)
}

// indexStats returns the matcher groups of expr and the index stats of each group over [from, to].
// The two slices have the same length.
func (e *dataObjExecutor) indexStats(ctx context.Context, from, to time.Time, expr syntax.Expr, statsHandler base.Handler) ([]syntax.MatcherRange, []*stats.Stats, error) {
	groups, err := syntax.MatcherGroups(expr)
	if err != nil {
		return nil, nil, err
	}
	if len(groups) == 0 {
		groups = append(groups, syntax.MatcherRange{})
	}
	// Ten concurrent stats requests bound the index load of a query with many matcher groups.
	const maxConcurrentIndexReq = 10
	groupStats, err := getStatsForMatchers(ctx, util_log.WithContext(ctx, e.logger), statsHandler,
		model.Time(from.UnixMilli()), model.Time(to.UnixMilli()), groups, maxConcurrentIndexReq, e.engineOpts.MaxLookBackPeriod, nil)
	if err != nil {
		return nil, nil, err
	}
	return groups, groupStats, nil
}

// checkQueryBytes returns an error when req reads more than max_query_bytes_read. The bytes count
// the data that the splits read again. groupStats holds the index stats of each of groups over the
// range of req.
//
// A query limits context that covers more than req counts too, from its own index lookup. A failed
// lookup of the context skips it, as on the default path.
func (e *dataObjExecutor) checkQueryBytes(ctx context.Context, tenantIDs []string, req *LokiRequest, groups []syntax.MatcherRange, groupStats []*stats.Stats, splits []base.Request, interval time.Duration, statsHandler base.Handler) error {
	limit := validation.SmallestPositiveNonZeroIntPerTenant(tenantIDs, func(id string) int { return e.limits.MaxQueryBytesRead(ctx, id) })
	if limit <= 0 {
		return nil
	}

	lookbackStart := e.lookbackStart(ctx, tenantIDs)
	bytes := splitsBytesRead(groups, groupStats, req.StartTs, req.EndTs, lookbackStart, splits)
	if limitsCtx := querylimits.ExtractQueryLimitsContextFromContext(ctx); coversMore(limitsCtx, req) {
		contextBytes, err := e.contextBytes(ctx, tenantIDs, req, *limitsCtx, lookbackStart, interval, statsHandler)
		if err != nil {
			level.Warn(util_log.WithContext(ctx, e.logger)).Log("msg", "skipped the query limits context in the query size check", "query_hash", util.HashedQuery(req.Query), "err", err)
		}
		bytes = max(bytes, contextBytes)
	}

	if bytes > uint64(limit) {
		return maxQueryBytesReadSpec.exceededErr(humanize.IBytes(bytes), humanize.IBytes(uint64(limit)))
	}
	return nil
}

// coversMore reports whether the query limits context c reads data that req does not: it has a
// wider range or a different query. A nil or incomplete c covers nothing.
func coversMore(c *querylimits.Context, req *LokiRequest) bool {
	if c == nil || c.Expr == "" || c.From.IsZero() || c.To.IsZero() {
		return false
	}
	return c.From.Before(req.StartTs) || c.To.After(req.EndTs) || c.Expr != req.Query
}

// contextBytes returns the bytes that the query limits context c reads, split at interval with the
// step of req. It returns 0 when c ends before lookbackStart.
func (e *dataObjExecutor) contextBytes(ctx context.Context, tenantIDs []string, req *LokiRequest, c querylimits.Context, lookbackStart time.Time, interval time.Duration, statsHandler base.Handler) (uint64, error) {
	c, ok := withinMaxQueryLookback(c, lookbackStart)
	if !ok {
		return 0, nil
	}
	ctxReq := contextRequest(req, &c)
	if ctxReq == nil {
		return 0, fmt.Errorf("parse query limits context expression %q", c.Expr)
	}
	groups, groupStats, err := e.indexStats(ctx, c.From, c.To, ctxReq.Plan.AST, statsHandler)
	if err != nil {
		return 0, err
	}
	splits := e.splitter.splitWithInterval(time.Now().UTC(), tenantIDs, ctxReq, interval)
	return splitsBytesRead(groups, groupStats, c.From, c.To, lookbackStart, splits), nil
}

// splitsBytesRead returns the bytes that splits of [from, to] read together. groupStats holds the
// index stats of each of groups over [from, to]. A zero lookbackStart does not bound the read
// windows of the splits.
func splitsBytesRead(groups []syntax.MatcherRange, groupStats []*stats.Stats, from, to, lookbackStart time.Time, splits []base.Request) uint64 {
	var bytes uint64
	for i, grp := range groups {
		if i < len(groupStats) && groupStats[i] != nil {
			bytes += splitBytesRead(groupStats[i].Bytes, grp, from, to, lookbackStart, splits)
		}
	}
	return bytes
}

// lookbackStart returns now minus the max query lookback of the tenants, or the zero time when
// they set none.
func (e *dataObjExecutor) lookbackStart(ctx context.Context, tenantIDs []string) time.Time {
	lookback := validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, func(id string) time.Duration { return e.limits.MaxQueryLookback(ctx, id) })
	if lookback <= 0 {
		return time.Time{}
	}
	return time.Now().Add(-lookback)
}

// shardProbeMetrics counts the parses that checkQuerierBytes makes to learn whether a query shards.
// It is not registered, so these parses do not count queries twice in the shard mapper metrics.
var shardProbeMetrics = logql.NewShardMapperMetrics(nil)

// checkQuerierBytes rejects a plan whose sub-queries read more than max_querier_bytes_read on
// average. The bytes come from the index, as in the default shard middleware. A query that the
// shard mapper cannot shard runs one sub-query for each split.
func (e *dataObjExecutor) checkQuerierBytes(ctx context.Context, tenantIDs []string, expr syntax.Expr, indexStats stats.Stats, plan queryPlan) error {
	limit := validation.SmallestPositiveNonZeroIntPerTenant(tenantIDs, func(id string) int { return e.limits.MaxQuerierBytesRead(ctx, id) })
	if limit <= 0 {
		return nil
	}

	mapper := logql.NewShardMapper(fixedShardStrategy(plan.shards), shardProbeMetrics, shardAggregations(e.cfg, e.limits, tenantIDs))
	noop, _, _, err := mapper.Parse(expr)
	if err != nil {
		return fmt.Errorf("map planned query to check max_querier_bytes_read: %w", err)
	}
	subQueries, spec := plan.subQueries(), maxQuerierBytesReadShardableSpec
	if noop {
		subQueries, spec = plan.splits, maxQuerierBytesReadUnshardableSpec
	}

	perSubQuery := indexStats.Bytes / uint64(max(subQueries, 1))
	if perSubQuery <= uint64(limit) {
		return nil
	}
	return spec.exceededErr(humanize.IBytes(perSubQuery), humanize.IBytes(uint64(limit)))
}

// resultsCache returns the results cache middleware of planned queries. interval is the split
// length that the cache keys use. e.results must not be nil.
func (e *dataObjExecutor) resultsCache(interval time.Duration) (base.Middleware, error) {
	return base.NewResultsCacheMiddleware(
		e.logger,
		e.results.cache,
		plannedCacheKey{interval: interval, transformer: e.cfg.Transformer},
		e.limits,
		e.merger,
		e.results.extractor,
		e.results.cacheGenNumLoader,
		func(_ context.Context, r base.Request) bool {
			return !r.GetCachingOptions().Disabled
		},
		func(ctx context.Context, tenantIDs []string, r base.Request) int {
			return MinWeightedParallelism(ctx, tenantIDs, e.schema.Configs, e.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli()))
		},
		e.results.retentionEnabled,
		false,
		e.metrics.ResultsCacheMetrics,
	)
}

// plannedSplits is a splitter that returns the splits of a plan for any request.
type plannedSplits []base.Request

func (s plannedSplits) split(time.Time, []string, base.Request) ([]base.Request, bool) {
	return s, true
}

// plannedCacheKey generates the results cache keys of planned queries. The key holds the split
// interval, because results of one key must come from splits of the same length.
type plannedCacheKey struct {
	interval    time.Duration
	transformer UserIDTransformer
}

// GenerateCacheKey returns the key of r: the tenant, the query, the step, the interval bucket of
// the start of r, and the interval.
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

// fixedSharding shards each request it gets into a fixed number of shards.
type fixedSharding struct {
	cfg     Config
	limits  Limits
	shards  int
	metrics *logql.MapperMetrics
	ng      *logql.DownstreamEngine
	next    base.Handler
}

func (s *fixedSharding) Do(ctx context.Context, r base.Request) (base.Response, error) {
	params, err := ParamsFromRequest(r)
	if err != nil {
		return nil, err
	}
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	mapper := logql.NewShardMapper(fixedShardStrategy(s.shards), s.metrics, shardAggregations(s.cfg, s.limits, tenantIDs))
	noop, _, parsed, err := mapper.Parse(params.GetExpression())
	if err != nil {
		return nil, err
	}
	if noop {
		return s.next.Do(ctx, r)
	}

	path, err := requestPath(r)
	if err != nil {
		return nil, err
	}
	res, err := s.ng.Query(ctx, logql.ParamsWithExpressionOverride{Params: params, ExpressionOverride: parsed}).Exec(ctx)
	if err != nil {
		// Keep the usage of the shards that completed before the failure.
		logqlstats.JoinDiscardedWork(ctx, res.Statistics)
		return nil, err
	}
	return shardedResponse(res, params, path)
}

// fixedShardStrategy returns a strategy of n power-of-two shards. n must be a power of two greater
// than 1. choosePlan only plans such shard counts.
func fixedShardStrategy(n int) logql.ShardingStrategy {
	return logql.NewPowerOfTwoStrategy(logql.ConstantShards(n))
}
