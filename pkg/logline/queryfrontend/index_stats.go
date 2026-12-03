package queryfrontend

import (
	"context"
	"errors"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// doIndexStats answers an index stats request with the cached estimate, then
// re-runs it with hint ranges when that estimate is large enough for a live
// lookup to be worth the extra round trip.
//
// The second call goes through the index-stats tripperware. That tripperware
// adds the ingester window, splits the request, and skips the results cache
// for hinted requests. A lookup that fails, or a query live mode would not
// narrow, keeps the unfiltered estimate: it is a safe over-estimate.
func (h *loglinePrefetchHandler) doIndexStats(ctx context.Context, req *logproto.IndexStatsRequest) (queryrangebase.Response, error) {
	// Ranges already set means a caller chose them. Pass the request through
	// so this handler does not look the query up again.
	if req.HintRanges != nil {
		return h.next.Do(ctx, req)
	}

	resp, err := h.next.Do(ctx, req)
	if err != nil {
		return resp, err
	}

	logger := util_log.WithContext(ctx, h.logger)
	hints, err := h.indexStatsHintRanges(ctx, logger, req, resp)
	if err != nil {
		return nil, err
	}
	if hints == nil {
		return resp, nil
	}

	clone := *req
	clone.HintRanges = hints
	level.Debug(logger).Log(
		"msg", "re-running index stats with logline hint ranges",
		"hint_ranges", len(hints.Ranges),
	)
	refined, err := h.next.Do(ctx, &clone)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The unfiltered estimate is still a correct upper bound.
		level.Warn(logger).Log("msg", "hinted index stats failed; returning the unfiltered estimate", "err", err)
		return resp, nil
	}
	return refined, nil
}

// indexStatsHintRanges returns the hint set for a second stats call, or nil
// when resp should be returned as it is. An empty set counts no stored chunk.
func (h *loglinePrefetchHandler) indexStatsHintRanges(
	ctx context.Context,
	logger log.Logger,
	req *logproto.IndexStatsRequest,
	resp queryrangebase.Response,
) (*logproto.HintTimeRanges, error) {
	stats, ok := resp.(*queryrange.IndexStatsResponse)
	if !ok || stats == nil || stats.Response == nil {
		return nil, nil
	}

	header := httpreq.ExtractHeader(ctx, LoglineIndexHeader)
	tenant, _ := user.ExtractOrgID(ctx)
	tenantMode := modeFromLimit(h.limits.LoglineQueryMode(tenant))
	mode, passthrough := resolveMode(header, tenantMode, h.defaultMode, h.requireOptInHeader)
	// Dry-run must not change the number Grafana shows. The live header does
	// not skip the threshold here: this call is the estimate, not a correctness test.
	if passthrough || mode != ModeLive {
		return nil, nil
	}
	minQueryBytes := h.limits.LoglineQueryMinQueryBytesForIndex(tenant)
	if minQueryBytes > 0 && stats.Response.Bytes < uint64(minQueryBytes) {
		return nil, nil
	}

	// Hints cannot match the ingester window, so a request that ends inside it
	// has nothing to look up. The tripperware adds that window back onto the
	// second call, which is why covering the stored part is enough to skip it.
	cutoff := h.ingesterWindowStart(time.Now())
	start, end := req.GetStart(), req.GetEnd()
	storedEnd := end
	if !cutoff.IsZero() && cutoff.Before(storedEnd) {
		storedEnd = cutoff
	}
	if !storedEnd.After(start) {
		return nil, nil
	}

	expr, err := syntax.ParseExpr(req.GetQuery())
	if err != nil {
		return nil, nil
	}
	// Match the query path so the estimate does not understate a query live
	// mode leaves alone. ngramLength <= 0 lets ProvideHints decide.
	if h.ngramLength > 0 && !indexStatsQuerySupported(expr, h.ngramLength, h.maxConjunctions) {
		return nil, nil
	}

	through := req.Through
	if !cutoff.IsZero() && cutoff.Before(end) {
		through = model.TimeFromUnixNano(cutoff.UnixNano())
	}
	lookupCtx := ctx
	if h.hintTimeout > 0 {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, h.hintTimeout)
		defer cancel()
	}
	hints, _, err := h.hintProvider.ProvideHints(lookupCtx, tenant, expr, req.From, through)
	if errors.Is(err, hintprovider.ErrUnsupported) || errors.Is(err, hintprovider.ErrUnconstrained) {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		level.Warn(logger).Log("msg", "logline hint lookup failed; returning the unfiltered index stats estimate", "err", err)
		return nil, nil
	}
	// A nil result is not an empty hint set. An empty set would count no
	// stored chunk, so keep the unfiltered estimate instead.
	if hints == nil {
		return nil, nil
	}

	set := &logproto.HintTimeRanges{Ranges: clipHintRangesForInterval(hints.TimeRanges, start, end)}
	if iter.NewHintTimeRangeSet(set, start, storedEnd).Covers(start, storedEnd) {
		return nil, nil
	}
	return set, nil
}

// indexStatsQuerySupported reports whether live mode would narrow expr.
// A metric query uses the metric check: a wrapped absent_over_time still has
// needles, and live mode does not narrow it.
func indexStatsQuerySupported(expr syntax.Expr, ngramLength, maxConjunctions int) bool {
	if _, isMetric := expr.(syntax.SampleExpr); isMetric {
		return len(hintprovider.SupportedMetricQuery(expr, ngramLength, maxConjunctions)) > 0
	}
	return len(hintprovider.SupportedQuery(expr, ngramLength, maxConjunctions)) > 0
}
