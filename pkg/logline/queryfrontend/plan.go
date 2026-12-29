package queryfrontend

import (
	"errors"
	"time"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// subRequestAction is what the filter does with one split or shard sub-request.
type subRequestAction int

const (
	actionPassthrough subRequestAction = iota
	actionSkip
	actionNarrow
	// actionWait means the decision needs the lookup. Only planBeforeLookup
	// returns it.
	actionWait
)

// passthroughReason is why a sub-request runs without hint ranges.
type passthroughReason int

const (
	reasonUnparseableQuery passthroughReason = iota
	reasonUnparseableShards
	reasonIngesterWindow
	reasonPreMinDate
	reasonSketchShard
	reasonTimeout
	reasonUnsupported
	reasonLookupError
)

// subRequestWindow is the part of a sub-request the filter compares with the
// hint ranges.
type subRequestWindow struct {
	expr syntax.Expr
	// readStart and readEnd are the querier's read window. A metric query
	// widens them by its range interval and offset.
	readStart, readEnd time.Time
	// overlapEnd is the exclusive end for overlap and clipping. A metric read
	// includes readEnd, so it is readEnd plus 1ns.
	overlapEnd time.Time
}

// subRequestPlan is the filter's decision for one sub-request. Planning has no
// side effects: the filter records metrics and logs when it runs the plan.
type subRequestPlan struct {
	action subRequestAction
	// reason is set for actionPassthrough.
	reason passthroughReason
	// err is logged with some pass-through reasons.
	err error
	// hints and coarsened are set for actionNarrow.
	hints     []logproto.HintTimeRange
	coarsened bool
}

func passthroughPlan(reason passthroughReason, err error) subRequestPlan {
	return subRequestPlan{action: actionPassthrough, reason: reason, err: err}
}

// planBeforeLookup plans the sub-requests that pass through whatever the
// lookup returns, so they run without waiting for it. Any other sub-request
// gets actionWait, and planWithLookup decides it with the window returned here.
func planBeforeLookup(result *hintPrefetchResult, req queryrangebase.Request) (subRequestPlan, subRequestWindow) {
	// Shard requests store internal operations in Query. Those strings do not
	// parse, so the plan is read first. A request that cannot be read at all
	// passes through, because a nil expression would be treated as a log query.
	expr, err := requestExpr(req)
	if err != nil {
		return passthroughPlan(reasonUnparseableQuery, err), subRequestWindow{}
	}

	// A metric sub-request reads before its start. Overlap and clipping use
	// that window so a lookback match is not treated as a miss. Log queries
	// widen by zero.
	w := subRequestWindow{expr: expr, readStart: req.GetStart().UTC(), readEnd: req.GetEnd().UTC()}
	if groups, err := syntax.MatcherGroups(expr); err == nil && len(groups) == 1 {
		w.readStart, w.readEnd = groups[0].Widen(w.readStart, w.readEnd)
	}
	// Metric overlap uses the exclusive end of rangeVectorReadWindow and
	// selectSampleParamsFor. Log splits and the cutoff checks stay on readEnd.
	w.overlapEnd = w.readEnd
	if _, isMetric := expr.(syntax.SampleExpr); isMetric {
		w.overlapEnd = w.readEnd.Add(time.Nanosecond)
	}

	switch {
	case store.IsTooNew(w.readEnd, result.ingesterCutoff):
		return passthroughPlan(reasonIngesterWindow, nil), w
	case !w.readEnd.After(result.minDate):
		return passthroughPlan(reasonPreMinDate, nil), w
	default:
		return subRequestPlan{action: actionWait}, w
	}
}

// planWithLookup plans a sub-request that planBeforeLookup left waiting, once
// the lookup is done. w is the window planBeforeLookup returned.
func planWithLookup(result *hintPrefetchResult, req queryrangebase.Request, w subRequestWindow) subRequestPlan {
	if result.err != nil {
		if errors.Is(result.err, hintprovider.ErrUnsupported) {
			return passthroughPlan(reasonUnsupported, nil)
		}
		return passthroughPlan(reasonLookupError, result.err)
	}

	queryShards, _, err := logql.ParseShards(requestQueryShards(req))
	if err != nil {
		return passthroughPlan(reasonUnparseableShards, err)
	}

	spans := overlappingSpans(result.ranges, queryShards, w.readStart, w.overlapEnd)
	if len(spans) == 0 {
		return skipPlan(w.expr)
	}
	hints, coarsened := hintRangesForSpans(result.ranges, spans, w.readStart, w.overlapEnd, result.maxRangesPerRequest)
	if len(hints) == 0 {
		return skipPlan(w.expr)
	}

	// A pre-min-date-only interval has no indexed coverage. Leave hints off so
	// the querier scans the interval normally.
	if passthroughCoversInterval(result.ranges, spans, hints, w.readStart, w.overlapEnd) {
		return passthroughPlan(reasonPreMinDate, nil)
	}
	return subRequestPlan{action: actionNarrow, hints: hints, coarsened: coarsened}
}

// skipPlan skips a sub-request that no hint overlaps. Quantile sketch shards
// and count-min sketch shards pass through instead: each merger accepts only
// its sketch, so an empty response cannot stand in for one.
func skipPlan(expr syntax.Expr) subRequestPlan {
	if isQuantileSketch(expr) || isCountMinSketch(expr) {
		return passthroughPlan(reasonSketchShard, nil)
	}
	return subRequestPlan{action: actionSkip}
}
