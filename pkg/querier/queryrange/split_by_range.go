package queryrange

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/marshal"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

// splitByRange splits the range vector of a metric request into sub-queries. The split interval of
// an instant request comes from the chunk policy or from the data-object policy, whichever fits the
// request. A range request uses the interval that splits it by time.
type splitByRange struct {
	logger        log.Logger
	next          queryrangebase.Handler
	limits        Limits
	chunkPolicy   chunkSplitIntervalPolicy
	dataObjPolicy *dataObjSplitIntervalPolicy
	ng            *logql.DownstreamEngine
	metrics       *logql.MapperMetrics

	// Whether to align rangeInterval align to splitByInterval in the subqueries.
	splitAlign bool
}

// NewSplitByRangeMiddleware creates a new Middleware that splits log requests by the range interval.
func NewSplitByRangeMiddleware(logger log.Logger, cfg Config, engineOpts logql.EngineOpts, limits Limits, splitAlign bool, metrics *logql.MapperMetrics) queryrangebase.Middleware {
	return queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
		return &splitByRange{
			logger:        log.With(logger, "middleware", "InstantQuery.splitByRangeVector"),
			next:          next,
			limits:        limits,
			chunkPolicy:   newChunkSplitIntervalPolicy(limits),
			dataObjPolicy: newDataObjSplitIntervalPolicy(cfg, limits),
			ng: logql.NewDownstreamEngine(engineOpts, DownstreamHandler{
				limits:     limits,
				next:       next,
				splitAlign: splitAlign,
			}, limits, logger),
			metrics:    metrics,
			splitAlign: splitAlign,
		}
	})
}

// policy returns the split policy of the request.
func (s *splitByRange) policy(tenantIDs []string, request queryrangebase.Request) splitIntervalPolicy {
	req, ok := request.(*LokiInstantRequest)
	if !ok {
		// The instant tripperware passes only instant requests to this middleware, so this case does
		// not happen.
		return s.chunkPolicy
	}

	expr, err := planExpr(req.Plan, req.Query)
	if err == nil && s.dataObjPolicy.shouldUse(tenantIDs, expr, req.TimeTs, req.TimeTs) {
		return s.dataObjPolicy
	}

	return s.chunkPolicy
}

// maxRangeMappedPoints is the most points per series that the downstream queries of a range mapped
// range request may return together, because the query frontend holds all of them before it
// combines them. It is the most points per series that the API allows a range query.
const maxRangeMappedPoints = 11000

// mapRangeRequest returns the expression that the middleware maps the range request r to, and the
// params that it evaluates the expression with. It returns false when the middleware does not map r.
func mapRangeRequest(ctx context.Context, tenants []string, limits Limits, r *LokiRequest, metrics *logql.MapperMetrics, mapperStats *logql.MapperStats) (syntax.Expr, logql.Params, bool, error) {
	// A leg can read only data before the lookback start of one tenant but not of another. The
	// queriers reject the leg for the first tenant, and dropping it loses data of the second.
	if !sameMaxQueryLookback(ctx, tenants, limits) {
		return nil, nil, false, nil
	}
	// The legs of a range request share one downstream query only when their offsets are whole steps.
	step := time.Duration(r.Step) * time.Millisecond
	interval := validation.SmallestPositiveNonZeroDurationPerTenant(tenants, limits.QuerySplitDuration)
	interval = (interval + step - 1) / step * step
	if interval == 0 {
		return nil, nil, false, nil
	}

	// The time splits answer on these steps, so the downstream engine must evaluate on them too.
	params, err := ParamsFromRequest(r.WithStartEnd(alignStartEnd(r.Step, r.StartTs, r.EndTs)))
	if err != nil {
		return nil, nil, false, err
	}
	mapper, err := logql.NewRangeMapper(interval, metrics, mapperStats)
	if err != nil {
		return nil, nil, false, err
	}
	// Range requests only map expressions whose mapped expression has the same result.
	noop, mapped, err := mapper.ParseExact(params.GetExpression())
	if err != nil || noop {
		return nil, nil, false, err
	}
	if downstreamPoints(mapped, params) > maxRangeMappedPoints {
		return nil, nil, false, nil
	}
	return mapped, params, true, nil
}

// downstreamPoints returns the points per series that the downstream queries of the range mapped
// expression expr return together.
func downstreamPoints(expr syntax.Expr, params logql.Params) int64 {
	var points int64
	for _, queries := range logql.ConcatDownstreamQueries(expr, params) {
		for _, q := range queries {
			points += int64(q.Params.End().Sub(q.Params.Start())/q.Params.Step()) + 1
		}
	}
	return points
}

// sameMaxQueryLookback returns whether all tenants have the same max query lookback.
func sameMaxQueryLookback(ctx context.Context, tenants []string, limits Limits) bool {
	for i := 1; i < len(tenants); i++ {
		if limits.MaxQueryLookback(ctx, tenants[i]) != limits.MaxQueryLookback(ctx, tenants[0]) {
			return false
		}
	}
	return true
}

func (s *splitByRange) Do(ctx context.Context, request queryrangebase.Request) (queryrangebase.Response, error) {
	logger := util_log.WithContext(ctx, s.logger)

	tenants, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	if r, ok := request.(*LokiRequest); ok {
		mapperStats := logql.NewMapperStats()
		mapped, params, ok, err := mapRangeRequest(ctx, tenants, s.limits, r, s.metrics, mapperStats)
		if err != nil {
			level.Warn(logger).Log("msg", "failed mapping AST", "err", err.Error(), "query", request.GetQuery())
			return nil, err
		}
		if !ok {
			level.Debug(logger).Log("msg", "range query not mapped", "query", request.GetQuery())
			return s.next.Do(ctx, request)
		}
		level.Debug(logger).Log("msg", "mapped range query", "original", request.GetQuery(), "mapped", mapped.String())
		return s.exec(ctx, params, mapped, mapperStats)
	}

	params, err := ParamsFromRequest(request)
	if err != nil {
		return nil, err
	}

	interval := s.policy(tenants, request).instantQueryInterval(tenants)
	// if no interval configured, continue to the next middleware
	if interval == 0 {
		return s.next.Do(ctx, request)
	}

	mapperStats := logql.NewMapperStats()

	ir, ok := request.(*LokiInstantRequest)
	if !ok {
		return nil, fmt.Errorf("expected *LokiInstantRequest, got %T", request)
	}

	var mapper logql.RangeMapper

	if s.splitAlign {
		mapper, err = logql.NewRangeMapperWithSplitAlign(interval, ir.TimeTs, s.metrics, mapperStats)
	} else {
		mapper, err = logql.NewRangeMapper(interval, s.metrics, mapperStats)
	}
	if err != nil {
		return nil, err
	}

	noop, parsed, err := mapper.Parse(params.GetExpression())
	if err != nil {
		level.Warn(logger).Log("msg", "failed mapping AST", "err", err.Error(), "query", request.GetQuery())
		return nil, err
	}
	level.Debug(logger).Log("msg", "mapped instant query", "interval", interval.String(), "noop", noop, "original", request.GetQuery(), "mapped", parsed.String())

	if noop {
		// the query cannot be split, so continue
		return s.next.Do(ctx, request)
	}

	return s.exec(ctx, params, parsed, mapperStats)
}

// exec evaluates the mapped expression parsed with params on the downstream engine.
func (s *splitByRange) exec(ctx context.Context, params logql.Params, parsed syntax.Expr, mapperStats *logql.MapperStats) (queryrangebase.Response, error) {
	// Update middleware stats
	queryStatsCtx := stats.FromContext(ctx)
	queryStatsCtx.AddSplitQueries(int64(mapperStats.GetSplitQueries()))

	query := s.ng.Query(ctx, logql.ParamsWithExpressionOverride{Params: params, ExpressionOverride: parsed})

	res, err := query.Exec(ctx)
	if err != nil {
		return nil, err
	}

	value, err := marshal.NewResultValue(res.Data)
	if err != nil {
		return nil, err
	}

	switch res.Data.Type() {
	case parser.ValueTypeMatrix:
		return &LokiPromResponse{
			Response: &queryrangebase.PrometheusResponse{
				Status: loghttp.QueryStatusSuccess,
				Data: queryrangebase.PrometheusData{
					ResultType: loghttp.ResultTypeMatrix,
					Result:     toProtoMatrix(value.(loghttp.Matrix)),
				},
			},
			Statistics: res.Statistics,
		}, nil
	case parser.ValueTypeVector:
		return &LokiPromResponse{
			Response: &queryrangebase.PrometheusResponse{
				Status: loghttp.QueryStatusSuccess,
				Data: queryrangebase.PrometheusData{
					ResultType: loghttp.ResultTypeVector,
					Result:     toProtoVector(value.(loghttp.Vector)),
				},
			},
			Statistics: res.Statistics,
		}, nil
	default:
		return nil, fmt.Errorf("unexpected downstream response type (%T)", res.Data.Type())
	}
}
