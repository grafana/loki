package queryfrontend

import (
	"context"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// doIndexStats answers a live index stats request for a log query. The
// queriers read the stats of a bare selector only, so the request goes on with
// the query's selector. When those stats reach minQueryBytes, they run again
// with the hint ranges the filter would attach to the query, so the estimate
// counts only the chunks the queriers read once Logline narrows it. A lookup
// or hinted stats call that fails keeps the stats of the selector.
//
// Any other request passes through. A bare selector has nothing to narrow.
func (h *loglinePrefetchHandler) doIndexStats(ctx context.Context, logger log.Logger, tenant string, req *logproto.IndexStatsRequest, minQueryBytes int64) (queryrangebase.Response, error) {
	expr, err := syntax.ParseLogSelector(req.Matchers, true)
	if _, bare := expr.(*syntax.MatchersExpr); err != nil || bare {
		return h.next.Do(ctx, req)
	}

	selectorReq := *req
	selectorReq.Matchers = syntax.MatchersString(expr.Matchers())
	resp, err := h.next.Do(ctx, &selectorReq)
	if err != nil {
		return nil, err
	}
	hints, err := h.indexStatsHints(ctx, logger, tenant, req, expr, resp, minQueryBytes)
	if err != nil {
		return nil, err
	}
	if hints == nil {
		return resp, nil
	}

	selectorReq.HintRanges = hints
	hinted, err := h.next.Do(ctx, &selectorReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		level.Warn(logger).Log("msg", "hinted index stats failed; returning the stats without hints", "err", err)
		return resp, nil
	}
	return hinted, nil
}

// indexStatsHints returns the hint ranges the filter would attach to a query
// over req, or nil when resp is below minQueryBytes or Logline would not narrow
// the query. It returns an error only when ctx is done.
//
// The lookup searches the stored part of req, and splitHintResolver plans it
// the way the filter plans a split. The part in the ingester window is a split
// of its own, which the filter passes through, so it counts in full.
func (h *loglinePrefetchHandler) indexStatsHints(ctx context.Context, logger log.Logger, tenant string, req *logproto.IndexStatsRequest, expr syntax.LogSelectorExpr, resp queryrangebase.Response, minQueryBytes int64) (*logproto.HintTimeRanges, error) {
	stats, ok := resp.(*queryrange.IndexStatsResponse)
	if !ok || stats.Response == nil || (minQueryBytes > 0 && stats.Response.Bytes < uint64(minQueryBytes)) {
		return nil, nil
	}
	if h.ngramLength > 0 && len(hintprovider.SupportedQuery(expr, h.ngramLength, h.maxConjunctions)) == 0 {
		return nil, nil
	}

	start, end := req.GetStart().UTC(), req.GetEnd().UTC()
	storedEnd := end
	if cutoff := h.ingesterWindowStart(time.Now()); !cutoff.IsZero() && cutoff.Before(end) {
		storedEnd = cutoff
	}
	result := &hintPrefetchResult{
		ingesterCutoff:      storedEnd,
		minDate:             h.minDate(),
		stats:               hintprovider.NewQueryStats(),
		done:                make(chan struct{}),
		maxRangesPerRequest: h.maxHintRangesPerRequest,
		lookupStart:         start,
		lookupEnd:           storedEnd,
	}
	if !storedEnd.After(maxTime(start, result.minDate)) {
		return nil, nil
	}
	splits := []queryrangebase.Request{req.WithStartEnd(start, storedEnd)}
	if storedEnd.Before(end) {
		splits = append(splits, req.WithStartEnd(storedEnd, end))
	}

	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go h.lookupHints(lookupCtx, logger, tenant, expr, start, storedEnd, result)
	hints, ok, err := splitHintResolver{result: result, hintTimeout: h.hintTimeout}.Resolve(ctx, splits)
	if err == nil {
		// A lookup that the cancellation ended reports no hints instead of ctx.Err().
		err = ctx.Err()
	}
	if err != nil || !ok {
		return nil, err
	}
	return queryrange.ResolvedHintRanges(splits, hints, 0), nil
}
