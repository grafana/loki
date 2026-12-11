package queryrange

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/tenant"

	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	valid "github.com/grafana/loki/v3/pkg/validation"
)

// DataObjPlanHeader is the request header that sets the plan of a metric range query that prefers
// data objects. Its value is a comma-separated list of key=value pairs, for example
// "splits=8,shards=16,parallelism=4":
//   - splits is the number of time splits of the query range.
//   - shards is the number of shards of each split. It is a power of two up to
//     valid.MaxShardFactor.
//   - parallelism is the most sub-queries of the query that run at the same time.
//
// A key that the value leaves out is 1. The query-frontend reads the header only when
// Config.DataObjPlanOverrideEnabled is set.
const DataObjPlanHeader = "X-Dataobj-Plan"

const (
	// maxDataObjPlanValue is the largest value of a key of DataObjPlanHeader.
	maxDataObjPlanValue = 10000

	// maxDataObjPlanSubQueries is the largest product of splits and shards. It stops a typo from
	// starting a very large number of sub-queries.
	maxDataObjPlanSubQueries = 100000
)

// dataObjPlan is the plan that DataObjPlanHeader sets. Every field is from 1 to
// maxDataObjPlanValue, and splits times shards is at most maxDataObjPlanSubQueries. shards is a
// power of two up to valid.MaxShardFactor.
type dataObjPlan struct {
	splits      int
	shards      int
	parallelism int
}

// parseDataObjPlan parses the value of DataObjPlanHeader. It rejects unknown and repeated keys,
// so that a typo cannot run a benchmark with a plan that differs from the one it reports.
func parseDataObjPlan(value string) (dataObjPlan, error) {
	plan := dataObjPlan{splits: 1, shards: 1, parallelism: 1}
	seen := make(map[string]bool, 3)
	for _, pair := range strings.Split(value, ",") {
		key, raw, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			return dataObjPlan{}, fmt.Errorf("%q is not a key=value pair", pair)
		}
		if seen[key] {
			return dataObjPlan{}, fmt.Errorf("key %q is repeated", key)
		}
		seen[key] = true

		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxDataObjPlanValue {
			return dataObjPlan{}, fmt.Errorf("value %q of key %q is not an integer from 1 to %d", raw, key, maxDataObjPlanValue)
		}

		switch key {
		case "splits":
			plan.splits = n
		case "shards":
			plan.shards = n
		case "parallelism":
			plan.parallelism = n
		default:
			return dataObjPlan{}, fmt.Errorf("unknown key %q", key)
		}
	}
	// Production shards data-object queries by powers of two only. Another count gives
	// fingerprint ranges that do not match shard buckets, so it reads data differently.
	if plan.shards > valid.MaxShardFactor || plan.shards&(plan.shards-1) != 0 {
		return dataObjPlan{}, fmt.Errorf("shards is %d, not a power of two from 1 to %d", plan.shards, valid.MaxShardFactor)
	}
	if plan.splits*plan.shards > maxDataObjPlanSubQueries {
		return dataObjPlan{}, fmt.Errorf("splits times shards is %d, above the limit of %d", plan.splits*plan.shards, maxDataObjPlanSubQueries)
	}
	return plan, nil
}

// dataObjPlanOverride runs metric range queries that prefer data objects and carry
// DataObjPlanHeader with the plan of the header.
//
// It runs the middlewares of the metric tripperware, but it skips the results cache, the query
// size limiters and the shard resolution from index stats. It ignores the parallelism limits of
// the tenants.
type dataObjPlanOverride struct {
	cfg              Config
	engineOpts       logql.EngineOpts
	logger           log.Logger
	limits           Limits
	schema           config.SchemaConfig
	merger           base.Merger
	metrics          *Metrics
	metricsNamespace string
}

// plan returns the plan of the request. ok is false when the request carries no plan, or does not
// prefer data objects. The caller then runs the request on the default path.
//
// An invalid plan is a bad request, even for a request that does not prefer data objects. So is a
// plan whose splits are shorter than the longest range vector of the query.
func (o *dataObjPlanOverride) plan(ctx context.Context, r *LokiRequest) (plan dataObjPlan, ok bool, err error) {
	value := httpreq.ExtractHeader(ctx, DataObjPlanHeader)
	if value == "" {
		return dataObjPlan{}, false, nil
	}

	plan, err = parseDataObjPlan(value)
	if err != nil {
		return dataObjPlan{}, false, httpgrpc.Errorf(http.StatusBadRequest, "invalid %s header: %s", DataObjPlanHeader, err.Error())
	}

	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return dataObjPlan{}, false, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	// A query that does not parse fails on the default path with the usual error.
	expr, err := planExpr(r.Plan, r.Query)
	if err != nil {
		return dataObjPlan{}, false, nil
	}
	if !dataObjResolve(o.cfg, o.limits, tenantIDs, expr, r.StartTs, r.EndTs).prefers() {
		return dataObjPlan{}, false, nil
	}

	// The default split policies never cut a split shorter than the longest range vector. Such a
	// split reads the data of its neighbours again, which the benchmark must not count.
	maxRange, _ := maxRangeVectorAndOffsetDuration(expr)
	if splitLength := r.EndTs.Sub(r.StartTs) / time.Duration(plan.splits); splitLength < maxRange {
		return dataObjPlan{}, false, httpgrpc.Errorf(http.StatusBadRequest, "invalid %s header: splits of %s are shorter than the range vector of %s", DataObjPlanHeader, splitLength, maxRange)
	}
	return plan, true, nil
}

// run runs the request with the plan and sends its sub-queries to next. It logs one line for the
// request when it completes, with the message "dataobj plan override".
func (o *dataObjPlanOverride) run(ctx context.Context, r *LokiRequest, plan dataObjPlan, next base.Handler) (base.Response, error) {
	start := time.Now()
	resp, err := o.runPlan(ctx, r, plan, next)
	o.logRun(ctx, r, plan, resp, err, time.Since(start))
	return resp, err
}

// logRun logs the plan, the result and the duration of a request that run completed. The line is
// separate from the query-frontend metrics line, so that benchmark runs can be selected on their
// own.
func (o *dataObjPlanOverride) logRun(ctx context.Context, r *LokiRequest, plan dataObjPlan, resp base.Response, err error, duration time.Duration) {
	logValues := []any{
		"msg", "dataobj plan override",
		"query_hash", util.HashedQuery(r.Query),
		"start", r.StartTs.Format(time.RFC3339Nano),
		"end", r.EndTs.Format(time.RFC3339Nano),
		"length", r.EndTs.Sub(r.StartTs),
		"step", time.Duration(r.Step) * time.Millisecond,
		"plan_splits", plan.splits,
		"plan_shards", plan.shards,
		"plan_parallelism", plan.parallelism,
		"duration", duration,
	}
	promResp, isPromResp := resp.(*LokiPromResponse)
	switch {
	case err != nil:
		logValues = append(logValues, "status", "error", "err", err)
	case isPromResp:
		st := promResp.Statistics
		// total_bytes_processed is a plain byte count so that LogQL can unwrap it. The metrics
		// line logs total_bytes in a human-readable form.
		logValues = append(logValues,
			"status", "success",
			"splits", st.Summary.Splits,
			"shards", st.Summary.Shards,
			"querier_exec_time", stats.ConvertSecondsToNanoseconds(st.Querier.QuerierExecTime),
			"queue_time", stats.ConvertSecondsToNanoseconds(st.Summary.QueueTime),
			"total_bytes_processed", st.Summary.TotalBytesProcessed,
		)
	default:
		logValues = append(logValues, "status", "success", "response_type", fmt.Sprintf("%T", resp))
	}
	logValues = append(logValues, httpreq.TagsToKeyValues(httpreq.ExtractQueryTagsFromContext(ctx))...)
	level.Info(util_log.WithContext(ctx, o.logger)).Log(logValues...)
}

// runPlan builds the middlewares of the plan and runs the request through them.
func (o *dataObjPlanOverride) runPlan(ctx context.Context, r *LokiRequest, plan dataObjPlan, next base.Handler) (base.Response, error) {
	limits := dataObjPlanLimits{Limits: o.limits, parallelism: plan.parallelism}

	middlewares := []base.Middleware{
		QueryMetricsMiddleware(o.metrics.QueryMetrics),
		StatsCollectorMiddleware(),
		NewLimitsMiddleware(limits),
		NewHistogramGateMiddleware(o.engineOpts),
	}
	if o.cfg.AlignQueriesWithStep {
		middlewares = append(middlewares, base.StepAlignMiddleware)
	}
	middlewares = append(middlewares,
		SplitByIntervalMiddleware(o.schema.Configs, limits, o.merger, dataObjPlanSplitter{splits: plan.splits}, o.metrics.SplitByMetrics),
	)
	if plan.shards > 1 {
		middlewares = append(middlewares, newFixedShardMiddleware(o.cfg, o.engineOpts, o.logger, limits, plan.shards, o.metrics.shardMapper))
	}
	if o.cfg.MaxRetries > 0 {
		middlewares = append(middlewares, base.NewRetryMiddleware(o.logger, o.cfg.MaxRetries, o.metrics.RetryMiddlewareMetrics, o.metricsNamespace))
	}
	middlewares = append(middlewares, newDataObjEligibilityMiddleware(o.cfg, o.limits, o.metrics.DataObjMetrics))

	// The limited round tripper reads the parallelism of the plan, so it runs at most that many
	// sub-queries at the same time across all splits and shards.
	return NewLimitedRoundTripper(next, limits, o.schema.Configs, middlewares...).Do(ctx, r)
}

// dataObjPlanLimits replaces the parallelism limits of the tenants with the parallelism of a plan.
// The split middleware, the downstreamer and the limited round tripper all read these limits.
//
// The limited round tripper weights the two limits by the schema periods that the query covers.
// Both limits are the same, so the weighted value is the parallelism of the plan. Integer
// division can round it down by one for a query that covers more than one period.
type dataObjPlanLimits struct {
	Limits
	parallelism int
}

func (l dataObjPlanLimits) MaxQueryParallelism(context.Context, string) int {
	return l.parallelism
}

func (l dataObjPlanLimits) TSDBMaxQueryParallelism(context.Context, string) int {
	return l.parallelism
}

// dataObjPlanSplitter cuts a metric range request into a fixed number of time splits. The splits
// are step-aligned and hold the same number of steps, give or take one. A range with fewer steps
// than splits gets one split for each step.
type dataObjPlanSplitter struct {
	splits int
}

func (s dataObjPlanSplitter) split(_ time.Time, _ []string, r base.Request) ([]base.Request, bool) {
	req, ok := r.(*LokiRequest)
	if !ok || req.Step <= 0 {
		return nil, false
	}

	start, end := alignStartEnd(req.Step, req.StartTs, req.EndTs)
	step := time.Duration(req.Step) * time.Millisecond
	points := int(end.Sub(start)/step) + 1
	if points < 1 {
		return nil, false
	}

	n := min(s.splits, points)
	splits := make([]base.Request, 0, n)
	for i := range n {
		first, last := i*points/n, (i+1)*points/n-1
		splits = append(splits, req.WithStartEnd(start.Add(time.Duration(first)*step), start.Add(time.Duration(last)*step)))
	}
	return splits, true
}

// newFixedShardMiddleware returns a middleware that cuts each request into the given number of
// power-of-two shards. shards must be a power of two greater than 1. parseDataObjPlan and
// choosePlan only make such shard counts.
func newFixedShardMiddleware(cfg Config, engineOpts logql.EngineOpts, logger log.Logger, limits Limits, shards int, metrics *logql.MapperMetrics) base.Middleware {
	return base.MiddlewareFunc(func(next base.Handler) base.Handler {
		return &dataObjPlanSharding{
			cfg:     cfg,
			limits:  limits,
			shards:  shards,
			metrics: metrics,
			ng:      logql.NewDownstreamEngine(engineOpts, DownstreamHandler{limits: limits, next: next}, limits, logger),
			next:    next,
		}
	})
}

// dataObjPlanSharding shards each request it gets into a fixed number of shards.
type dataObjPlanSharding struct {
	cfg     Config
	limits  Limits
	shards  int
	metrics *logql.MapperMetrics
	ng      *logql.DownstreamEngine
	next    base.Handler
}

func (s *dataObjPlanSharding) Do(ctx context.Context, r base.Request) (base.Response, error) {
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
		stats.JoinDiscardedWork(ctx, res.Statistics)
		return nil, err
	}
	return shardedResponse(res, params, path)
}

// fixedShardStrategy returns a strategy of n power-of-two shards. n must be a power of two greater
// than 1.
func fixedShardStrategy(n int) logql.ShardingStrategy {
	return logql.NewPowerOfTwoStrategy(logql.ConstantShards(n))
}
