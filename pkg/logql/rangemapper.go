package logql

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/go-kit/log/level"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// splittableVectorOp lists the vector aggregations that a split range aggregation can sit under.
// Only one whose operator matches the merge operator is pushed down into the split parts (see
// rangeMergeOps). The others run once, after the parts are merged, so they see the same values as
// without splitting.
var splittableVectorOp = map[string]struct{}{
	syntax.OpTypeSum:      {},
	syntax.OpTypeCount:    {},
	syntax.OpTypeMax:      {},
	syntax.OpTypeMin:      {},
	syntax.OpTypeAvg:      {},
	syntax.OpTypeStddev:   {},
	syntax.OpTypeStdvar:   {},
	syntax.OpTypeTopK:     {},
	syntax.OpTypeBottomK:  {},
	syntax.OpTypeSort:     {},
	syntax.OpTypeSortDesc: {},
}

// rangeMergeOps maps each range aggregation that can be split by range to the vector aggregation
// that merges its split parts over time. A range aggregation without a merge operator cannot be
// split.
//
// histogram_over_time is not one of them, on purpose: its histograms could be added up, but the parts of a split
// are built in two ways. rangeSplit copies the expression, and sumOverFullRange makes a new one from the
// operation and the log range alone, which would drop the buckets of a histogram. See
// Test_SplitRangeVectorMapping_Noop before adding it.
var rangeMergeOps = map[string]string{
	syntax.OpRangeTypeRate:      syntax.OpTypeSum,
	syntax.OpRangeTypeBytesRate: syntax.OpTypeSum,
	syntax.OpRangeTypeBytes:     syntax.OpTypeSum,
	syntax.OpRangeTypeCount:     syntax.OpTypeSum,
	syntax.OpRangeTypeSum:       syntax.OpTypeSum,
	syntax.OpRangeTypeMax:       syntax.OpTypeMax,
	syntax.OpRangeTypeMin:       syntax.OpTypeMin,
}

// RangeMapper is used to rewrite LogQL sample expressions into multiple
// downstream sample expressions with a smaller time range that can be executed
// using the downstream engine.
//
// A rewrite is performed using the following rules:
//  1. Check if query is splittable based on the range.
//  2. Check if the query is splittable based on the query AST
//  3. Range aggregations are split into multiple downstream range aggregation expressions
//     that are concatenated with an appropriate vector aggregator with a grouping operator.
//     If the range aggregation has a grouping, the grouping is also applied to
//     the resultant vector aggregator expression.
//     If the range aggregation has no grouping, a grouping operator using "without" is applied
//     to the resultant vector aggregator expression to preserve the stream labels.
//  4. Vector aggregations are split into multiple downstream vector aggregations
//     that are merged with vector aggregation using "without" and then aggregated
//     using the vector aggregation with the same operator,
//     either with or without grouping.
//  5. Left and right-hand side of binary operations are split individually
//     using the same rules as above.
type RangeMapper struct {
	splitByInterval time.Duration
	metrics         *MapperMetrics
	stats           *MapperStats

	splitAlignTs time.Time
}

// NewRangeMapperWithSplitAlign is similar to `NewRangeMapper` except it accepts additional `splitAlign` argument and used to
// align the subqueries generated according to that. Look at `rangeSplitAlign` method for more information.
func NewRangeMapperWithSplitAlign(interval time.Duration, splitAlign time.Time, metrics *MapperMetrics, stats *MapperStats) (RangeMapper, error) {
	rm, err := NewRangeMapper(interval, metrics, stats)
	if err != nil {
		return RangeMapper{}, err
	}
	rm.splitAlignTs = splitAlign

	return rm, nil
}

// NewRangeMapper creates a new RangeMapper instance with the given duration as
// split interval. The interval must be greater than 0.
func NewRangeMapper(interval time.Duration, metrics *MapperMetrics, stats *MapperStats) (RangeMapper, error) {
	if interval <= 0 {
		return RangeMapper{}, fmt.Errorf("cannot create RangeMapper with splitByInterval <= 0; got %s", interval)
	}
	return RangeMapper{
		splitByInterval: interval,
		metrics:         metrics,
		stats:           stats,
	}, nil
}

func NewRangeMapperMetrics(registerer prometheus.Registerer) *MapperMetrics {
	return newMapperMetrics(registerer, "range")
}

// Parse parses the given LogQL query string into a sample expression and
// applies the rewrite rules for splitting it into a sample expression that can
// be executed by the downstream engine.
// It returns a boolean indicating whether a rewrite was possible, the
// rewritten sample expression, and an error in case the rewrite failed.
func (m RangeMapper) Parse(expr syntax.Expr) (bool, syntax.Expr, error) {
	origExpr, ok := expr.(syntax.SampleExpr)
	if !ok {
		return true, nil, errors.New("only sample expression supported")
	}

	recorder := m.metrics.downstreamRecorder()

	if !isSplittableByRange(origExpr) {
		m.metrics.ParsedQueries.WithLabelValues(NoopKey).Inc()
		return true, origExpr, nil
	}

	modExpr, err := m.Map(origExpr, nil, recorder)
	if err != nil {
		m.metrics.ParsedQueries.WithLabelValues(FailureKey).Inc()
		return true, nil, err
	}

	noop := origExpr.String() == modExpr.String()
	if noop {
		// reset split queries counter if the query is a noop
		m.stats.resetSplitQueries()
		m.metrics.ParsedQueries.WithLabelValues(NoopKey).Inc()
	} else {
		m.metrics.ParsedQueries.WithLabelValues(SuccessKey).Inc()
	}

	recorder.Finish() // only record metrics for successful mappings

	return noop, modExpr, err
}

// Map rewrites sample expression expr and returns the resultant sample expression to be executed by the downstream engine
// It is called recursively on the expression tree.
//
// vectorAggrPushdown is the nearest vector aggregation above expr, or nil. Each case that maps a
// child decides what to pass down: the same aggregation, a rewritten one, or nil. Pass it on
// unchanged only when running the aggregation in each split part, before the merge, gives the
// same result. mapRangeAggregationExpr then uses it only if its operator matches the merge
// operator.
func (m RangeMapper) Map(expr syntax.SampleExpr, vectorAggrPushdown *syntax.VectorAggregationExpr, recorder *downstreamRecorder) (syntax.SampleExpr, error) {
	// immediately clone the passed expr to avoid mutating the original
	expr = syntax.MustClone(expr)
	switch e := expr.(type) {
	case *syntax.VectorAggregationExpr:
		return m.mapVectorAggregationExpr(e, vectorAggrPushdown, recorder)
	case *syntax.RangeAggregationExpr:
		return m.mapRangeAggregationExpr(e, vectorAggrPushdown, recorder), nil
	case *syntax.BinOpExpr:
		// The binary operation stays above the merge, and runs once. Only some operations with a
		// literal let a vector aggregation be pushed down through them; see pushdownThroughBinOp.
		lhsPushdown, rhsPushdown := pushdownThroughBinOp(e, vectorAggrPushdown)
		lhsMapped, err := m.Map(e.SampleExpr, lhsPushdown, recorder)
		if err != nil {
			return nil, err
		}
		// if left-hand side is a noop, we need to return the original expression
		// so the whole expression is a noop and thus not executed using the
		// downstream engine.
		// Note: literal expressions are identical to their mapped expression,
		// map binary expression if left-hand size is a literal
		if _, ok := e.SampleExpr.(*syntax.LiteralExpr); e.SampleExpr.String() == lhsMapped.String() && !ok {
			return e, nil
		}
		rhsMapped, err := m.Map(e.RHS, rhsPushdown, recorder)
		if err != nil {
			return nil, err
		}
		// if right-hand side is a noop, we need to return the original expression
		// so the whole expression is a noop and thus not executed using the
		// downstream engine
		// Note: literal expressions are identical to their mapped expression,
		// map binary expression if right-hand size is a literal
		if _, ok := e.RHS.(*syntax.LiteralExpr); e.RHS.String() == rhsMapped.String() && !ok {
			return e, nil
		}
		e.SampleExpr = lhsMapped
		e.RHS = rhsMapped
		return e, nil
	case *syntax.LabelReplaceExpr:
		// label_replace works on one series at a time, so it stays above the merge and runs once.
		// A vector aggregation above it is pushed down with a grouping that keeps every label
		// label_replace reads; see pushdownThroughLabelReplace.
		lhsMapped, err := m.Map(e.Left, pushdownThroughLabelReplace(e, vectorAggrPushdown), recorder)
		if err != nil {
			return nil, err
		}
		e.Left = lhsMapped
		return e, nil
	case *syntax.LabelAggregationExpr:
		// Temporal splitting of HLL estimates is unsafe; keep as-is.
		return e, nil
	case *syntax.HistogramFuncExpr:
		// Histograms cannot be split by range yet; keep as-is.
		return e, nil
	case *syntax.LiteralExpr:
		return e, nil
	case *syntax.VectorExpr:
		return e, nil
	default:
		// ConcatSampleExpr and DownstreamSampleExpr are not supported input expression types
		return nil, errors.Errorf("unexpected expr type (%T) for ASTMapper type (%T) ", expr, m)
	}
}

// getRangeInterval returns the interval in the range vector
// Note that this function must not be called with a BinOpExpr as argument
// as it returns only the range of the RHS.
// Example: expression `count_over_time({app="foo"}[10m])` returns 10m
func getRangeInterval(expr syntax.SampleExpr) time.Duration {
	var rangeInterval time.Duration
	expr.Walk(func(e syntax.Expr) bool {
		switch concrete := e.(type) {
		case *syntax.RangeAggregationExpr:
			rangeInterval = concrete.Left.Interval
		}
		return true
	})
	return rangeInterval
}

// hasLabelExtractionStage returns true if an expression contains a stage for label extraction,
// such as `| json` or `| logfmt`, that would result in an exploding amount of series in downstream queries.
func hasLabelExtractionStage(expr syntax.SampleExpr) bool {
	found := false
	expr.Walk(func(e syntax.Expr) bool {
		switch concrete := e.(type) {
		case *syntax.LogfmtParserExpr:
			found = true
		case *syntax.LineParserExpr:
			// It will **not** return true for `regexp`, `unpack` and `pattern`, since these label extraction
			// stages can control how many labels, and therefore the resulting amount of series, are extracted.
			if concrete.Op == syntax.OpParserTypeJSON {
				found = true
			}
		}
		return true
	})
	return found
}

// sumOverFullRange returns an expression that sums up individual downstream queries (with preserving labels)
// and dividing it by the full range in seconds to calculate a rate value.
// The operation defines the range aggregation operation of the downstream queries.
// Examples:
// rate({app="foo"}[2m])
// => (sum without (count_over_time({app="foo"}[1m]) ++ count_over_time({app="foo"}[1m]) offset 1m) / 120)
// rate({app="foo"} | unwrap bar [2m])
// => (sum without (sum_over_time({app="foo"}[1m]) ++ sum_over_time({app="foo"}[1m]) offset 1m) / 120)
func (m RangeMapper) sumOverFullRange(expr *syntax.RangeAggregationExpr, overrideDownstream *syntax.VectorAggregationExpr, operation string, rangeInterval time.Duration, recorder *downstreamRecorder) syntax.SampleExpr {
	var downstreamExpr syntax.SampleExpr = &syntax.RangeAggregationExpr{
		Left:      expr.Left,
		Operation: operation,
	}
	// Optimization: in case overrideDownstream exists, the downstream expression can be optimized with the grouping
	// and operation of the overrideDownstream expression in order to reduce the returned streams' label set.
	if overrideDownstream != nil {
		downstreamExpr = &syntax.VectorAggregationExpr{
			Left:      downstreamExpr,
			Grouping:  overrideDownstream.Grouping,
			Operation: overrideDownstream.Operation,
		}
		// Ensure our modified expression is still valid.
		if downstreamExpr.(*syntax.VectorAggregationExpr).Left.(*syntax.RangeAggregationExpr).Validate() != nil {
			return expr
		}
	}

	return &syntax.BinOpExpr{
		SampleExpr: &syntax.VectorAggregationExpr{
			Left: m.mapConcatSampleExpr(downstreamExpr, rangeInterval, recorder),
			Grouping: &syntax.Grouping{
				Without: true,
				Groups:  []string{},
			},
			Operation: syntax.OpTypeSum,
		},
		RHS:  &syntax.LiteralExpr{Val: rangeInterval.Seconds()},
		Op:   syntax.OpTypeDiv,
		Opts: &syntax.BinOpOptions{},
	}
}

// vectorAggrWithRangeDownstreams returns an expression that aggregates a concat sample expression of multiple range
// aggregations. If a vector aggregation is pushed down, the downstream queries of the concat sample expression are
// wrapped in the vector aggregation of the parent node.
// Example:
// min(bytes_over_time({job="bar"} [2m])
// => min without (bytes_over_time({job="bar"} [1m]) ++ bytes_over_time({job="bar"} [1m] offset 1m))
// min by (app) (bytes_over_time({job="bar"} [2m])
// => min without (min by (app) (bytes_over_time({job="bar"} [1m])) ++ min by (app) (bytes_over_time({job="bar"} [1m] offset 1m)))
func (m RangeMapper) vectorAggrWithRangeDownstreams(expr *syntax.RangeAggregationExpr, vectorAggrPushdown *syntax.VectorAggregationExpr, op string, rangeInterval time.Duration, recorder *downstreamRecorder) syntax.SampleExpr {
	grouping := expr.Grouping
	if expr.Grouping == nil {
		grouping = &syntax.Grouping{
			Without: true,
			Groups:  []string{},
		}
	}
	var downstream syntax.SampleExpr = expr
	if vectorAggrPushdown != nil {
		downstream = vectorAggrPushdown
	}
	return &syntax.VectorAggregationExpr{
		Left:      m.mapConcatSampleExpr(downstream, rangeInterval, recorder),
		Grouping:  grouping,
		Operation: op,
	}
}

// appendDownstream adds expression expr with a range interval 'interval' and offset 'offset' to the downstreams list.
// Returns the updated downstream ConcatSampleExpr.
func appendDownstream(downstreams *ConcatSampleExpr, expr syntax.SampleExpr, interval time.Duration, offset time.Duration) *ConcatSampleExpr {
	sampleExpr := syntax.MustClone(expr)
	sampleExpr.Walk(func(e syntax.Expr) bool {
		switch concrete := e.(type) {
		case *syntax.RangeAggregationExpr:
			concrete.Left.Interval = interval
			concrete.Left.Offset = offset
		}
		return true
	})
	downstreams = &ConcatSampleExpr{
		DownstreamSampleExpr: DownstreamSampleExpr{
			SampleExpr: sampleExpr,
		},
		next: downstreams,
	}
	return downstreams
}

func getOffsets(expr syntax.SampleExpr) []time.Duration {
	// Expect to always find at most 1 offset, so preallocate it accordingly
	offsets := make([]time.Duration, 0, 1)

	expr.Walk(func(e syntax.Expr) bool {
		switch concrete := e.(type) {
		case *syntax.RangeAggregationExpr:
			offsets = append(offsets, concrete.Left.Offset)
		}
		return true
	})
	return offsets
}

// getOriginalOffset returns the offset specified in the input expr
// Note that the returned offset can be zero or negative
func (m RangeMapper) getOriginalOffset(expr syntax.SampleExpr) (offset time.Duration, err error) {
	offsets := getOffsets(expr)
	if len(offsets) == 0 {
		return time.Duration(0), nil
	}
	if len(offsets) > 1 {
		return time.Duration(0), fmt.Errorf("found %d offsets while expecting at most 1", len(offsets))
	}

	return offsets[0], nil
}

// mapConcatSampleExpr transform expr in multiple downstream subexpressions split by offset range interval
// rangeInterval should be greater than m.splitByInterval, otherwise the resultant expression
// will have an unnecessary aggregation operation
func (m RangeMapper) mapConcatSampleExpr(expr syntax.SampleExpr, rangeInterval time.Duration, recorder *downstreamRecorder) syntax.SampleExpr {
	if m.splitAlignTs.IsZero() {
		return m.rangeSplit(expr, rangeInterval, recorder)
	}
	return m.rangeSplitAlign(expr, rangeInterval, recorder)
}

// rangeSplitAlign try to split given `rangeInterval` into units of `m.splitByInterval` by making sure `rangeInterval` is aligned with `m.splitByInterval` for as much as the units as possible.
// Consider following example with real use case.
// Instant Query: `sum(rate({foo="bar"}[3h])`
// execTs: 12:34:00
// splitBy: 1h
// Given above parameters, queries will be split into following
// 1. sum(rate({foo="bar"}[34m]))
// 2. sum(rate({foo="bar"}[1h] offset 34m))
// 3. sum(rate({foo="bar"}[1h] offset 1h34m))
// 4. sum(rate({foo="bar"}[26m] offset 2h34m))
func (m RangeMapper) rangeSplitAlign(
	expr syntax.SampleExpr, rangeInterval time.Duration, recorder *downstreamRecorder,
) syntax.SampleExpr {
	if rangeInterval <= m.splitByInterval {
		return expr
	}

	originalOffset, err := m.getOriginalOffset(expr)
	if err != nil {
		return expr
	}

	align := m.splitAlignTs.Sub(m.splitAlignTs.Truncate(m.splitByInterval)) // say, 12:34:00 - 12:00:00(truncated) = 34m

	if align == 0 {
		return m.rangeSplit(expr, rangeInterval, recorder) // Don't have to align
	}

	var (
		newRng = align

		// TODO(kavi): If the originalOffset is non-zero, there may be a edge case, where subqueries generated won't be aligned correctly. Handle this edge case in separate PR.
		newOffset            = originalOffset
		downstreams          *ConcatSampleExpr
		pendingRangeInterval = rangeInterval
		splits               = 0
	)

	// first subquery
	downstreams = appendDownstream(downstreams, expr, newRng, newOffset)
	splits++

	newOffset += align // e.g: offset 34m
	pendingRangeInterval -= newRng
	newRng = m.splitByInterval // [1h]

	// Rest of the subqueries.
	for pendingRangeInterval > 0 {
		if pendingRangeInterval < m.splitByInterval {
			newRng = pendingRangeInterval // last subquery
		}
		downstreams = appendDownstream(downstreams, expr, newRng, newOffset)
		newOffset += m.splitByInterval
		pendingRangeInterval -= newRng
		splits++
	}

	// update stats and metrics
	m.stats.AddSplitQueries(splits)
	recorder.Add(splits, MetricsKey)

	return downstreams
}

func (m RangeMapper) rangeSplit(expr syntax.SampleExpr, rangeInterval time.Duration, recorder *downstreamRecorder) syntax.SampleExpr {
	splitCount := int(math.Ceil(float64(rangeInterval) / float64(m.splitByInterval)))
	if splitCount <= 1 {
		return expr
	}

	originalOffset, err := m.getOriginalOffset(expr)
	if err != nil {
		return expr
	}

	var downstreams *ConcatSampleExpr
	for split := 0; split < splitCount; split++ {
		splitOffset := time.Duration(split) * m.splitByInterval
		// The range interval of the last downstream query can be smaller than the split interval
		splitRangeInterval := m.splitByInterval
		if splitOffset+splitRangeInterval > rangeInterval {
			splitRangeInterval = rangeInterval - splitOffset
		}
		// The offset of downstream queries is always the original offset + a multiple of the split interval
		splitOffset += originalOffset
		downstreams = appendDownstream(downstreams, expr, splitRangeInterval, splitOffset)
	}

	// Update stats and metrics
	m.stats.AddSplitQueries(splitCount)
	recorder.Add(splitCount, MetricsKey)

	return downstreams
}

func (m RangeMapper) mapVectorAggregationExpr(expr *syntax.VectorAggregationExpr, vectorAggrPushdown *syntax.VectorAggregationExpr, recorder *downstreamRecorder) (syntax.SampleExpr, error) {
	rangeInterval := getRangeInterval(expr)

	// in case the interval is smaller than the configured split interval,
	// don't split it.
	if rangeInterval <= m.splitByInterval {
		return expr, nil
	}

	// expr is the nearest vector aggregation to the inner expression, so it is the one to push
	// down. sort and sort_desc are the exception: they only change the order of the series, so a
	// vector aggregation above them is pushed through instead.
	pushdown := expr
	if vectorAggrPushdown != nil && (expr.Operation == syntax.OpTypeSort || expr.Operation == syntax.OpTypeSortDesc) {
		pushdown = vectorAggrPushdown
	}

	// Split the vector aggregation's inner expression
	lhsMapped, err := m.Map(expr.Left, pushdown, recorder)
	if err != nil {
		return nil, err
	}

	return &syntax.VectorAggregationExpr{
		Left:      lhsMapped,
		Grouping:  expr.Grouping,
		Params:    expr.Params,
		Operation: expr.Operation,
	}, nil
}

// pushdownThroughBinOp returns the vector aggregations to push down into the left and right sides
// of e, given the vector aggregation vectorAggrPushdown above it. Either can be nil.
//
// The binary operation runs once, after the merge, so a vector aggregation is pushed down through
// it only when running the aggregation before the operation gives the same result. That holds
// only for a literal c on one side, and only for these operations:
//   - sum over `x * c`, `c * x` or `x / c`: the sum scales by c.
//   - max or min over `x + c`, `c + x` or `x - c`: the order of the values stays the same.
//   - max or min over `x * c`, `c * x` or `x / c` with c > 0: the order stays the same.
//   - max or min over `c - x`, or over `x * c`, `c * x` or `x / c` with c < 0: the order is
//     reversed, so max becomes min and min becomes max.
//
// Everything else stops the pushdown:
//   - `+ c` or `- c` under sum would add or subtract c once per series, not once per group.
//   - A filter such as `> c` keeps or drops each series on its own value, not on the total.
//   - `c / x` is not monotonic, and matching two vectors depends on the exact label sets, which
//     pushdown removes.
//   - c that is zero, infinite or NaN, to avoid NaN and infinities that differ.
func pushdownThroughBinOp(e *syntax.BinOpExpr, vectorAggrPushdown *syntax.VectorAggregationExpr) (lhs, rhs *syntax.VectorAggregationExpr) {
	if vectorAggrPushdown == nil || (e.Opts != nil && e.Opts.ReturnBool) {
		return nil, nil
	}
	lhsLiteral, literalOnLeft := e.SampleExpr.(*syntax.LiteralExpr)
	rhsLiteral, literalOnRight := e.RHS.(*syntax.LiteralExpr)
	if literalOnLeft == literalOnRight {
		return nil, nil
	}
	c := 0.0
	if literalOnLeft {
		c = lhsLiteral.Val
	} else {
		c = rhsLiteral.Val
	}
	if c == 0 || math.IsNaN(c) || math.IsInf(c, 0) {
		return nil, nil
	}

	swap := map[string]string{syntax.OpTypeMax: syntax.OpTypeMin, syntax.OpTypeMin: syntax.OpTypeMax}
	op := ""
	switch vectorAggrPushdown.Operation {
	case syntax.OpTypeSum:
		if e.Op == syntax.OpTypeMul || (e.Op == syntax.OpTypeDiv && !literalOnLeft) {
			op = syntax.OpTypeSum
		}
	case syntax.OpTypeMax, syntax.OpTypeMin:
		switch {
		case e.Op == syntax.OpTypeAdd, e.Op == syntax.OpTypeSub && !literalOnLeft:
			op = vectorAggrPushdown.Operation
		case e.Op == syntax.OpTypeSub && literalOnLeft:
			op = swap[vectorAggrPushdown.Operation]
		case e.Op == syntax.OpTypeMul, e.Op == syntax.OpTypeDiv && !literalOnLeft:
			op = vectorAggrPushdown.Operation
			if c < 0 {
				op = swap[op]
			}
		}
	}
	if op == "" {
		return nil, nil
	}

	pushdown := &syntax.VectorAggregationExpr{
		Left:      vectorAggrPushdown.Left,
		Grouping:  vectorAggrPushdown.Grouping,
		Params:    vectorAggrPushdown.Params,
		Operation: op,
	}
	if literalOnLeft {
		return nil, pushdown
	}
	return pushdown, nil
}

// pushdownThroughLabelReplace returns the vector aggregation to push down into the inner expression
// of e, given the vector aggregation vectorAggrPushdown above it, or nil.
//
// label_replace writes dst from src, and keeps the old dst when its regex does not match. Pushed
// down unchanged, the grouping could drop src or dst before label_replace reads them, or group by
// a dst that does not exist yet. So the pushed-down grouping keeps every label that matters:
//   - by (G), dst not in G: by (G). The outer aggregation drops dst, whatever label_replace writes.
//   - by (G), dst in G: by (G, src). label_replace then reads the same src and old dst as without
//     the pushdown. An empty src is not a label, so it is not added.
//   - without (G), dst in G: without (G). The outer aggregation drops dst.
//   - without (G), dst not in G: without (G minus src), so src is kept.
//
// An unwrapped label needs no rule: the unwrap drops it, so label_replace sees the same labels
// either way.
func pushdownThroughLabelReplace(e *syntax.LabelReplaceExpr, vectorAggrPushdown *syntax.VectorAggregationExpr) *syntax.VectorAggregationExpr {
	if vectorAggrPushdown == nil {
		return nil
	}
	var without bool
	var groups []string
	if vectorAggrPushdown.Grouping != nil {
		without = vectorAggrPushdown.Grouping.Without
		groups = vectorAggrPushdown.Grouping.Groups
	}
	dstInGroups := slices.Contains(groups, e.Dst)

	// Never change groups in place: a Grouping can be shared by more than one node.
	pushedGroups := slices.Clone(groups)
	switch {
	case !without && dstInGroups && e.Src != "" && !slices.Contains(groups, e.Src):
		pushedGroups = append(pushedGroups, e.Src)
	case without && !dstInGroups:
		pushedGroups = slices.DeleteFunc(pushedGroups, func(l string) bool { return l == e.Src })
	}

	return &syntax.VectorAggregationExpr{
		Left:      vectorAggrPushdown.Left,
		Grouping:  &syntax.Grouping{Groups: pushedGroups, Without: without},
		Params:    vectorAggrPushdown.Params,
		Operation: vectorAggrPushdown.Operation,
	}
}

// mapRangeAggregationExpr maps expr into a new SampleExpr with multiple downstream subqueries split by range interval
// Optimization: in order to reduce the returned stream from the inner downstream functions, in case a range aggregation
// expression is aggregated by a vector aggregation expression whose operator matches the range merge operator,
// the downstream expression can be wrapped in that vector aggregation.
// Example: `sum by (a) (bytes_over_time)`
// Is mapped to `sum by (a) (sum without downstream<sum by (a) (bytes_over_time)>++downstream<sum by (a) (bytes_over_time)>++...)`
func (m RangeMapper) mapRangeAggregationExpr(expr *syntax.RangeAggregationExpr, vectorAggrPushdown *syntax.VectorAggregationExpr, recorder *downstreamRecorder) syntax.SampleExpr {
	rangeInterval := getRangeInterval(expr)

	// in case the interval is smaller than the configured split interval,
	// don't split it.
	if rangeInterval <= m.splitByInterval {
		return expr
	}

	mergeOp, ok := rangeMergeOps[expr.Operation]
	if !ok {
		// Parse does not reach this, because isSplittableByRange uses the same list. A direct
		// caller of Map can.
		level.Warn(util_log.Logger).Log(
			"msg", "unexpected range aggregation expression",
			"operation", expr.Operation,
		)
		return expr
	}

	// A pushed-down vector aggregation runs before merging the split legs over time,
	// so it is only valid when its operator matches the merge operator.
	if vectorAggrPushdown != nil && vectorAggrPushdown.Operation != mergeOp {
		vectorAggrPushdown = nil
	}
	if vectorAggrPushdown != nil {
		// The pushdown can come through nodes such as a binary operation, which stay above the
		// merge. Each split part runs only the vector aggregation over this range aggregation.
		vectorAggrPushdown = &syntax.VectorAggregationExpr{
			Left:      expr,
			Grouping:  vectorAggrPushdown.Grouping,
			Params:    vectorAggrPushdown.Params,
			Operation: vectorAggrPushdown.Operation,
		}
	}

	labelExtractor := hasLabelExtractionStage(expr)

	// Don't split a range aggregation with a label extractor: each split part can return one series
	// per extracted label set, which can be too many. Split it only when each part reduces its
	// output first, with its own grouping or with a pushed-down vector aggregation.
	if expr.Grouping == nil && vectorAggrPushdown == nil && labelExtractor {
		return expr
	}
	switch expr.Operation {
	case syntax.OpRangeTypeSum:
		return m.vectorAggrWithRangeDownstreams(expr, vectorAggrPushdown, mergeOp, rangeInterval, recorder)
	case syntax.OpRangeTypeBytes, syntax.OpRangeTypeCount:
		// With a label extractor, we only get here with a sum pushdown. Each split part already
		// returns that sum, so the outer sum merges the parts, and the inner sum without () merge
		// is left out.
		if labelExtractor && vectorAggrPushdown != nil {
			return m.mapConcatSampleExpr(vectorAggrPushdown, rangeInterval, recorder)
		}
		return m.vectorAggrWithRangeDownstreams(expr, vectorAggrPushdown, mergeOp, rangeInterval, recorder)
	case syntax.OpRangeTypeMax:
		return m.vectorAggrWithRangeDownstreams(expr, vectorAggrPushdown, mergeOp, rangeInterval, recorder)
	case syntax.OpRangeTypeMin:
		return m.vectorAggrWithRangeDownstreams(expr, vectorAggrPushdown, mergeOp, rangeInterval, recorder)
	case syntax.OpRangeTypeRate:
		// rate({app="foo"}[2m]) =>
		// => (sum without (count_over_time({app="foo"}[1m]) ++ count_over_time({app="foo"}[1m]) offset 1m) / 120)
		op := syntax.OpRangeTypeCount
		if expr.Left.Unwrap != nil {
			// rate({app="foo"} | unwrap bar [2m])
			// => (sum without (sum_over_time({app="foo"}[1m]) ++ sum_over_time({app="foo"}[1m]) offset 1m) / 120)
			op = syntax.OpRangeTypeSum
		}
		return m.sumOverFullRange(expr, vectorAggrPushdown, op, rangeInterval, recorder)
	case syntax.OpRangeTypeBytesRate:
		return m.sumOverFullRange(expr, vectorAggrPushdown, syntax.OpRangeTypeBytes, rangeInterval, recorder)
	default:
		// this should not be reachable.
		// If an operation is splittable it should have an optimization listed.
		level.Warn(util_log.Logger).Log(
			"msg", "unexpected range aggregation expression",
			"operation", expr.Operation,
		)
		return expr
	}
}

// isSplittableByRange returns whether it is possible to optimize the given
// sample expression.
// A vector aggregation is splittable, if the aggregation operation is
// supported and the inner expression is also splittable.
// A range aggregation is splittable, if the aggregation operation is
// supported.
// A binary expression is splittable, if both the left and the right-hand side
// are splittable.
func isSplittableByRange(expr syntax.SampleExpr) bool {
	switch e := expr.(type) {
	case *syntax.VectorAggregationExpr:
		_, ok := splittableVectorOp[e.Operation]
		return ok && isSplittableByRange(e.Left)
	case *syntax.RangeAggregationExpr:
		_, ok := rangeMergeOps[e.Operation]
		return ok
	case *syntax.BinOpExpr:
		_, literalLHS := e.SampleExpr.(*syntax.LiteralExpr)
		_, literalRHS := e.RHS.(*syntax.LiteralExpr)
		// Note: if both left-hand side and right-hand side are literal expressions,
		// the syntax.ParseSampleExpr returns a literal expression
		return (isSplittableByRange(e.SampleExpr) || literalLHS) && (isSplittableByRange(e.RHS) || literalRHS) && !(literalLHS && literalRHS)
	case *syntax.LabelReplaceExpr:
		return isSplittableByRange(e.Left)
	case *syntax.VectorExpr:
		return false
	default:
		return false
	}
}
