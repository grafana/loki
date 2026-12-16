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
)

// splitByRange splits the range vector of a metric request into sub-queries. The split interval
// comes from the chunk policy or from the data-object policy, whichever fits the request. It splits
// a range request only when its steps do not read the same data, into legs as long as its time
// splits.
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

type originalQueryKey struct{}

// withOriginalQuery stores the query of the request before it is split, so the middlewares that
// receive the rewritten sub-queries can log the query the client sent.
func withOriginalQuery(ctx context.Context, query string) context.Context {
	return context.WithValue(ctx, originalQueryKey{}, query)
}

// originalQuery returns the query stored by withOriginalQuery, or query if the request was not split.
func originalQuery(ctx context.Context, query string) string {
	if q, ok := ctx.Value(originalQueryKey{}).(string); ok {
		return q
	}
	return query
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
	var (
		expr syntax.Expr
		err  error
	)
	switch req := request.(type) {
	case *LokiInstantRequest:
		expr, err = planExpr(req.Plan, req.Query)
	case *LokiRequest:
		expr, err = planExpr(req.Plan, req.Query)
	default:
		// The tripperwares pass only instant and range requests to this middleware, so this case
		// does not happen.
		return s.chunkPolicy
	}

	if err == nil && s.dataObjPolicy.shouldUse(tenantIDs, expr, request.GetStart(), request.GetEnd()) {
		return s.dataObjPolicy
	}

	return s.chunkPolicy
}

// splitsSteps returns whether the middleware splits the step-aligned range request r of expression
// expr. No two steps may read the same data, or every leg would read it again, so the range vectors
// must be no longer than the step unless r has a single step. No leg may read data before the
// lookback start of a tenant either, because the queriers reject a leg that reads only such data.
func (s *splitByRange) splitsSteps(ctx context.Context, tenantIDs []string, r *LokiRequest, expr syntax.Expr) bool {
	maxRange, maxOffset := maxRangeVectorAndOffsetDuration(expr)
	if maxRange > time.Duration(r.Step)*time.Millisecond && !r.StartTs.Equal(r.EndTs) {
		return false
	}

	firstRead := r.StartTs.Add(-maxOffset - maxRange)
	now := time.Now()
	for _, id := range tenantIDs {
		if lookback := s.limits.MaxQueryLookback(ctx, id); lookback > 0 && firstRead.Before(now.Add(-lookback)) {
			return false
		}
	}
	return true
}

func (s *splitByRange) Do(ctx context.Context, request queryrangebase.Request) (queryrangebase.Response, error) {
	logger := util_log.WithContext(ctx, s.logger)

	params, err := ParamsFromRequest(request)
	if err != nil {
		return nil, err
	}

	tenants, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	policy := s.policy(tenants, request)
	interval := policy.instantQueryInterval(tenants)
	rangeRequest, isRange := request.(*LokiRequest)
	if isRange {
		// With legs as long as the time splits, every step of every leg is a time split of its own,
		// which reads only the data of the leg at that step. The legs cut the range vectors, so
		// the call passes 0 as the longest range vector. The step then does not change the interval.
		interval = policy.rangeQueryInterval(tenants, time.Duration(rangeRequest.Step)*time.Millisecond, 0)
	}
	// if no interval configured, continue to the next middleware
	if interval == 0 {
		return s.next.Do(ctx, request)
	}

	if isRange {
		rangeRequest = rangeRequest.WithStartEnd(alignStartEnd(rangeRequest.Step, rangeRequest.StartTs, rangeRequest.EndTs)).(*LokiRequest)
		if !s.splitsSteps(ctx, tenants, rangeRequest, params.GetExpression()) {
			return s.next.Do(ctx, request)
		}
		// The time splits answer on the aligned steps, so the downstream engine evaluates them too.
		params, err = ParamsFromRequest(rangeRequest)
		if err != nil {
			return nil, err
		}
	}

	mapperStats := logql.NewMapperStats()

	var mapper logql.RangeMapper

	if s.splitAlign {
		ir, ok := request.(*LokiInstantRequest)
		if !ok {
			return nil, fmt.Errorf("expected *LokiInstantRequest, got %T", request)
		}
		mapper, err = logql.NewRangeMapperWithSplitAlign(interval, ir.TimeTs, s.metrics, mapperStats)
	} else {
		mapper, err = logql.NewRangeMapper(interval, s.metrics, mapperStats)
	}
	if err != nil {
		return nil, err
	}

	parse := mapper.Parse
	if isRange {
		// A range request is only mapped when the mapped expression has the same result.
		parse = mapper.ParseExact
	}
	noop, parsed, err := parse(params.GetExpression())
	if err != nil {
		level.Warn(logger).Log("msg", "failed mapping AST", "err", err.Error(), "query", request.GetQuery())
		return nil, err
	}
	level.Debug(logger).Log("msg", "mapped query", "interval", interval.String(), "noop", noop, "original", request.GetQuery(), "mapped", parsed.String())

	if noop {
		// the query cannot be split, so continue
		return s.next.Do(ctx, request)
	}

	// Update middleware stats
	queryStatsCtx := stats.FromContext(ctx)
	queryStatsCtx.AddSplitQueries(int64(mapperStats.GetSplitQueries()))

	ctx = withOriginalQuery(ctx, request.GetQuery())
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
