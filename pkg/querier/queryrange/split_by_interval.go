package queryrange

import (
	"context"
	"net/http"
	"time"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/tenant"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/model"
	attribute "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

type lokiResult struct {
	req queryrangebase.Request
	ch  chan *packedResp
}

type packedResp struct {
	resp queryrangebase.Response
	err  error
}

func statisticsFromResponse(resp queryrangebase.Response) (stats.Result, bool) {
	switch r := resp.(type) {
	case *LokiResponse:
		return r.Statistics, true
	case *LokiPromResponse:
		return r.Statistics, true
	case *LokiSeriesResponse:
		return r.Statistics, true
	case *LokiLabelNamesResponse:
		return r.Statistics, true
	case *DetectedFieldsResponse:
		return r.Statistics, true
	default:
		return stats.Result{}, false
	}
}

type SplitByMetrics struct {
	splits prometheus.Histogram
}

func NewSplitByMetrics(r prometheus.Registerer) *SplitByMetrics {
	return &SplitByMetrics{
		splits: promauto.With(r).NewHistogram(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "query_frontend_partitions",
			Help:      "Number of time-based partitions (sub-requests) per request",
			Buckets:   prometheus.ExponentialBuckets(1, 4, 5), // 1 -> 1024
		}),
	}
}

type splitByInterval struct {
	configs  []config.PeriodConfig
	next     queryrangebase.Handler
	limits   Limits
	merger   queryrangebase.Merger
	metrics  *SplitByMetrics
	splitter splitter
}

// SplitByIntervalMiddleware creates a new Middleware that splits log requests by a given interval.
func SplitByIntervalMiddleware(configs []config.PeriodConfig, limits Limits, merger queryrangebase.Merger, splitter splitter, metrics *SplitByMetrics) queryrangebase.Middleware {
	if metrics == nil {
		metrics = NewSplitByMetrics(nil)
	}

	return queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
		return &splitByInterval{
			configs:  configs,
			next:     next,
			limits:   limits,
			merger:   merger,
			metrics:  metrics,
			splitter: splitter,
		}
	})
}

func (h *splitByInterval) Feed(ctx context.Context, input []*lokiResult) chan *lokiResult {
	ch := make(chan *lokiResult)

	go func() {
		defer close(ch)
		for _, d := range input {
			select {
			case <-ctx.Done():
				return
			case ch <- d:
				continue
			}
		}
	}()

	return ch
}

// Process returns one complete response on success and nil on error.
func (h *splitByInterval) Process(
	ctx context.Context,
	parallelism int,
	threshold int64,
	input []*lokiResult,
	maxSeries int,
) (queryrangebase.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	discardedUsage := &discardedResponseUsageTracker{}
	var responses []queryrangebase.Response

	finishResponses := func(queryErr error) (queryrangebase.Response, error) {
		cancel(errors.New("split by interval process canceled"))
		var response queryrangebase.Response
		if queryErr == nil {
			// Early log exits already compacted their responses. Merge normal
			// completion here as well, before attaching discarded statistics.
			if len(responses) == 1 {
				response = responses[0]
			} else {
				response, queryErr = h.merger.MergeResponse(responses...)
			}
		}
		if queryErr != nil {
			// Both collection and merge failures must retain the original usage.
			discardedUsage.finalizeFailedResponseUsage(ctx, responses)
			return nil, queryErr
		}
		return discardedUsage.finalizeSuccessfulResponseUsage(response), nil
	}

	ch := h.Feed(ctx, input)

	// queries with 0 limits should not be exited early
	unlimited := threshold == 0

	// Parallelism will be at least 1
	p := max(parallelism, 1)
	// don't spawn unnecessary goroutines
	if len(input) < parallelism {
		p = len(input)
	}

	// per request wrapped handler for limiting the amount of series.
	next := newSeriesLimiter(maxSeries).Wrap(h.next)
	for i := 0; i < p; i++ {
		go h.loop(ctx, ch, next, discardedUsage)
	}

	for _, x := range input {
		select {
		case <-ctx.Done():
			// Finalization preserves collected and uncollected usage. Keep the original
			// cause so a real failure wins over a generic cancellation.
			return finishResponses(context.Cause(ctx))
		case data := <-x.ch:
			discardedUsage.markResponseCollected(x)
			if data.err != nil {
				// Cancel the siblings with this failure as the cause, so it is not
				// lost behind a generic cancellation.
				cancel(data.err)
				return finishResponses(data.err)
			}

			responses = append(responses, data.resp)

			// see if we can exit early if a limit has been reached
			if casted, ok := data.resp.(*LokiResponse); !unlimited && ok {
				threshold -= casted.Count()

				if threshold <= 0 {
					// Stop in-flight splits before compacting; merge can take
					// long enough that the next interval would otherwise start.
					cancel(errors.New("split by interval process canceled"))

					// Each split still carries the original line limit, so holding
					// every sub-response until a final merge is O(splits × limit).
					// Compact immediately so oversized splits can be GC'd and so a
					// single result preserves the number of responses merged here.
					if allLokiResponses(responses) {
						responses = []queryrangebase.Response{mergeLokiResponse(responses...)}
					}

					return finishResponses(nil)
				}

			}

		}
	}

	return finishResponses(nil)
}

func (h *splitByInterval) loop(ctx context.Context, ch <-chan *lokiResult, next queryrangebase.Handler, discardedUsage *discardedResponseUsageTracker) {
	for data := range ch {

		ctx, sp := tracer.Start(ctx, "interval")
		if sp.SpanContext().IsSampled() {
			data.req.LogToSpan(sp)
		}

		resp, err := next.Do(ctx, data.req)
		if err == nil {
			discardedUsage.recordResponse(data, resp)
		}
		sp.End()

		select {
		case <-ctx.Done():
			return
		case data.ch <- &packedResp{resp, err}:
			// The parent Process method will return on the first error. So stop
			// processng.
			if err != nil {
				return
			}
		}
	}
}

func (h *splitByInterval) Do(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "%s", err.Error())
	}

	now := time.Now().UTC()
	intervals, enabled := h.splitter.split(now, tenantIDs, r)

	// skip split by if unset
	if !enabled {
		return h.next.Do(ctx, r)
	}

	h.metrics.splits.Observe(float64(len(intervals)))

	// no interval should not be processed by the frontend.
	if len(intervals) == 0 {
		return h.next.Do(ctx, r)
	}

	if intervals = h.readingAfterLookbackStart(ctx, tenantIDs, now, intervals); len(intervals) == 0 {
		return NewEmptyResponse(r)
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("n_intervals", len(intervals)))

	if len(intervals) == 1 {
		return h.next.Do(ctx, intervals[0])
	}

	var limit int64
	switch req := r.(type) {
	case *LokiRequest:
		limit = int64(req.Limit)
		if req.Direction == logproto.BACKWARD {
			for i, j := 0, len(intervals)-1; i < j; i, j = i+1, j-1 {
				intervals[i], intervals[j] = intervals[j], intervals[i]
			}
		}
	case *DetectedFieldsRequest:
		limit = int64(req.LineLimit)
		for i, j := 0, len(intervals)-1; i < j; i, j = i+1, j-1 {
			intervals[i], intervals[j] = intervals[j], intervals[i]
		}
	case *LokiSeriesRequest, *LabelRequest, *logproto.IndexStatsRequest, *logproto.VolumeRequest, *logproto.ShardsRequest, *DetectedLabelsRequest:
		// Set this to 0 since this is not used in Series/Labels/Index Request.
		limit = 0
	default:
		return nil, httpgrpc.Errorf(http.StatusBadRequest, "unknown request type")
	}

	input := make([]*lokiResult, 0, len(intervals))
	for _, interval := range intervals {
		input = append(input, &lokiResult{
			req: interval,
			ch:  make(chan *packedResp),
		})
	}

	maxSeries := validation.SmallestPositiveIntPerTenant(tenantIDs, h.limits.MaxQuerySeries)
	maxParallelism := MinWeightedParallelism(ctx, tenantIDs, h.configs, h.limits, model.Time(r.GetStart().UnixMilli()), model.Time(r.GetEnd().UnixMilli()))
	// Process returns the final response; merging it again would reset its split count.
	return h.Process(ctx, maxParallelism, limit, input, maxSeries)
}

// readingAfterLookbackStart returns the splits that read data after the lookback start (now
// minus the max query lookback) of a tenant. The queriers do not read data of a tenant before
// its lookback start, and reject a split of a metric query that reads only data before it.
//
// It keeps a split that reads data of any tenant, so when the tenants have different max
// query lookbacks, the queriers can still reject a split for a tenant with a later lookback
// start.
func (h *splitByInterval) readingAfterLookbackStart(ctx context.Context, tenantIDs []string, now time.Time, splits []queryrangebase.Request) []queryrangebase.Request {
	lookbackCapture := func(id string) time.Duration { return h.limits.MaxQueryLookback(ctx, id) }
	maxQueryLookback := validation.MaxDurationOrZeroPerTenant(tenantIDs, lookbackCapture)
	if maxQueryLookback <= 0 {
		return splits
	}
	lookbackStart := now.Add(-maxQueryLookback)

	reading := make([]queryrangebase.Request, 0, len(splits))
	for _, split := range splits {
		if end, ok := metricReadEnd(split); !ok || !end.Before(lookbackStart) {
			reading = append(reading, split)
		}
	}
	return reading
}

// metricReadEnd returns the end of the data that the metric range request r reads: the end of r
// minus the smallest offset of its range aggregations. It returns false when r is not a metric
// range request.
func metricReadEnd(r queryrangebase.Request) (time.Time, bool) {
	req, ok := r.(*LokiRequest)
	if !ok {
		return time.Time{}, false
	}
	expr, err := planExpr(req.Plan, req.Query)
	if err != nil {
		return time.Time{}, false
	}
	sampleExpr, ok := expr.(syntax.SampleExpr)
	if !ok {
		return time.Time{}, false
	}

	var (
		offset time.Duration
		found  bool
	)
	sampleExpr.Walk(func(e syntax.Expr) bool {
		if rng, ok := e.(*syntax.RangeAggregationExpr); ok {
			if !found || rng.Left.Offset < offset {
				offset = rng.Left.Offset
			}
			found = true
		}
		return true
	})
	if !found {
		return time.Time{}, false
	}
	return req.EndTs.Add(-offset), true
}

func allLokiResponses(responses []queryrangebase.Response) bool {
	for _, r := range responses {
		if _, ok := r.(*LokiResponse); !ok {
			return false
		}
	}
	return true
}

// maxRangeVectorAndOffsetDuration returns the maximum range vector and offset duration within a LogQL query.
func maxRangeVectorAndOffsetDuration(expr syntax.Expr) (time.Duration, time.Duration) {
	if _, ok := expr.(syntax.SampleExpr); !ok {
		return 0, 0
	}

	var maxRVDuration, maxOffset time.Duration
	expr.Walk(func(e syntax.Expr) bool {
		if r, ok := e.(*syntax.LogRangeExpr); ok {
			if r.Interval > maxRVDuration {
				maxRVDuration = r.Interval
			}
			if r.Offset > maxOffset {
				maxOffset = r.Offset
			}
		}
		return true
	})
	return maxRVDuration, maxOffset
}
