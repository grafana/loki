package logql

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/prometheus/promql"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// ConcatDownstreamQueries returns the downstream queries with which the DownstreamEvaluator
// evaluates every ConcatSampleExpr of expr with params, in the order in which Walk visits them.
func ConcatDownstreamQueries(expr syntax.Expr, params Params) [][]DownstreamQuery {
	var queries [][]DownstreamQuery
	expr.Walk(func(e syntax.Expr) bool {
		c, ok := e.(*ConcatSampleExpr)
		if !ok {
			return true
		}
		qs := concatQueries(c, params)
		if GetRangeType(params) == RangeType {
			if shared, _, ok := sharedOffsetQueries(qs, params); ok {
				qs = shared
			}
		}
		queries = append(queries, qs)
		return false
	})
	return queries
}

// concatQueries returns a downstream query for every leg of c.
func concatQueries(c *ConcatSampleExpr, params Params) []DownstreamQuery {
	var queries []DownstreamQuery
	for cur := c; cur != nil; cur = cur.next {
		queries = append(queries, DownstreamQuery{
			Params: ParamsWithExpressionOverride{
				Params:             ParamOverridesFromShard(params, cur.shard),
				ExpressionOverride: cur.SampleExpr,
			},
		})
	}
	return queries
}

// sharedOffsetStepEvaluators runs the legs of a range query that differ only in their offset as one
// query over the union of their time ranges, so that the legs read each byte once. It returns
// ok=false when no legs can share a query.
func (ev *DownstreamEvaluator) sharedOffsetStepEvaluators(ctx context.Context, queries []DownstreamQuery, params Params) ([]StepEvaluator, bool, error) {
	shared, offsets, ok := sharedOffsetQueries(queries, params)
	if !ok {
		return nil, false, nil
	}

	results, err := ev.Downstream(ctx, shared, NewBufferedAccumulator(len(shared)))
	if err != nil {
		return nil, true, err
	}

	xs := make([]StepEvaluator, 0, len(queries))
	for i := range shared {
		m, ok := results[i].Data.(promql.Matrix)
		if !ok {
			return nil, true, fmt.Errorf("unexpected type (%T) uncoercible to StepEvaluator", results[i].Data)
		}
		for _, off := range offsets[i] {
			xs = append(xs, newOffsetStepEvaluator(m, params, off))
		}
	}
	return xs, true, nil
}

// sharedOffsetQueries returns the queries that run the legs of a range query that differ only in
// their offset as one query over the union of their time ranges. For every shared query, offsets
// holds the offsets of its legs relative to the shared query. It returns ok=false when no legs can
// share a query.
func sharedOffsetQueries(queries []DownstreamQuery, params Params) (shared []DownstreamQuery, offsets [][]time.Duration, ok bool) {
	type group struct {
		query   DownstreamQuery
		expr    syntax.SampleExpr
		offsets []time.Duration
	}

	step := params.Step()
	if step <= 0 {
		return nil, nil, false
	}

	var (
		groups []*group
		byKey  = map[string]*group{}
	)
	for _, q := range queries {
		expr, ok := q.Params.GetExpression().(syntax.SampleExpr)
		if !ok {
			return nil, nil, false
		}
		legOffsets := getOffsets(expr)
		if len(legOffsets) != 1 {
			return nil, nil, false
		}
		key := withOffset(expr, 0).String() + strings.Join(q.Params.Shards(), ",")
		g, ok := byKey[key]
		if !ok {
			g = &group{query: q, expr: expr}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.offsets = append(g.offsets, legOffsets[0])
	}
	if len(groups) == len(queries) {
		return nil, nil, false
	}

	window := params.End().Sub(params.Start()) + step
	shared = make([]DownstreamQuery, 0, len(groups))
	offsets = make([][]time.Duration, 0, len(groups))
	for _, g := range groups {
		minOff, maxOff := slices.Min(g.offsets), slices.Max(g.offsets)
		// The shared query must answer on the steps of every leg, and must not answer on more steps
		// than the legs together would.
		for _, off := range g.offsets {
			if (off-minOff)%step != 0 {
				return nil, nil, false
			}
		}
		if maxOff-minOff > time.Duration(len(g.offsets)-1)*window {
			return nil, nil, false
		}
		shared = append(shared, DownstreamQuery{
			Params: paramsWithStart{
				Params: ParamsWithExpressionOverride{
					Params:             g.query.Params,
					ExpressionOverride: withOffset(g.expr, minOff),
				},
				start: params.Start().Add(minOff - maxOff),
			},
		})
		relative := make([]time.Duration, 0, len(g.offsets))
		for _, off := range g.offsets {
			relative = append(relative, off-minOff)
		}
		offsets = append(offsets, relative)
	}
	return shared, offsets, true
}

// withOffset returns a copy of expr with the offset of its range aggregations set to offset.
func withOffset(expr syntax.SampleExpr, offset time.Duration) syntax.SampleExpr {
	expr = syntax.MustClone(expr)
	expr.Walk(func(e syntax.Expr) bool {
		if r, ok := e.(*syntax.RangeAggregationExpr); ok {
			r.Left.Offset = offset
		}
		return true
	})
	return expr
}

// paramsWithStart overrides the start of the query.
type paramsWithStart struct {
	Params
	start time.Time
}

// Start returns the overriding start.
func (p paramsWithStart) Start() time.Time {
	return p.start
}

// offsetStepEvaluator steps through the result of a query as if the query had offset more.
type offsetStepEvaluator struct {
	*MatrixStepEvaluator
	offset int64
}

func newOffsetStepEvaluator(m promql.Matrix, params Params, offset time.Duration) *offsetStepEvaluator {
	start := params.Start().Add(-offset)

	// MatrixStepEvaluator consumes the points of its series, so every evaluator needs its own series.
	series := make(promql.Matrix, 0, len(m))
	for _, s := range m {
		i := sort.Search(len(s.Floats), func(i int) bool { return s.Floats[i].T >= start.UnixMilli() })
		if i < len(s.Floats) {
			series = append(series, promql.Series{Metric: s.Metric, Floats: s.Floats[i:]})
		}
	}

	return &offsetStepEvaluator{
		MatrixStepEvaluator: NewMatrixStepEvaluator(start, params.End().Add(-offset), params.Step(), series),
		offset:              offset.Milliseconds(),
	}
}

func (e *offsetStepEvaluator) Next() (bool, int64, StepResult) {
	ok, ts, r := e.MatrixStepEvaluator.Next()
	if !ok {
		return false, 0, nil
	}
	vec := r.SampleVector()
	for i := range vec {
		vec[i].T += e.offset
	}
	return true, ts + e.offset, r
}
