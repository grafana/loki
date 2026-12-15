package queryfrontend

import (
	"context"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// splitHintResolver gives the query size limiter the hint ranges the filter will
// attach to each split of a query, planned the way the filter plans them.
type splitHintResolver struct {
	result      *hintPrefetchResult
	hintTimeout time.Duration
	metrics     *Metrics
	logger      log.Logger
}

var _ queryrange.SplitHintResolver = splitHintResolver{}

// Resolve waits for the lookup like a sub-request does, then plans splits. A
// lookup that fails or times out narrows nothing, so ok is false.
//
// A split of the query that waits for the lookup is inside the lookup's
// window. A split of a wider query limits context can reach outside it, and
// then runs in full.
func (s splitHintResolver) Resolve(ctx context.Context, splits []queryrangebase.Request) ([]queryrange.SplitHints, bool, error) {
	plans := make([]subRequestPlan, len(splits))
	windows := make([]subRequestWindow, len(splits))
	waits := false
	for i, req := range splits {
		plans[i], windows[i] = planBeforeLookup(s.result, req)
		if plans[i].action == actionWait && !s.result.lookupCovers(windows[i]) {
			plans[i] = subRequestPlan{action: actionPassthrough}
		}
		waits = waits || plans[i].action == actionWait
	}
	if !waits {
		return nil, false, nil
	}

	timedOut, err := s.result.waitForLookup(ctx, s.hintTimeout)
	if err == nil {
		// The lookup of a canceled query can end with the cancellation before
		// the wait sees it. That is not a lookup error.
		err = ctx.Err()
	}
	if err != nil {
		return nil, false, err
	}
	if timedOut {
		s.observePassthrough(ctx, passthroughPlan(reasonTimeout, nil))
		return nil, false, nil
	}

	hints := make([]queryrange.SplitHints, len(splits))
	narrows := false
	for i, req := range splits {
		plan := plans[i]
		if plan.action == actionWait {
			plan = planWithLookup(s.result, req, windows[i])
		}
		switch plan.action {
		case actionNarrow:
			hints[i].Ranges = plan.hints
			narrows = true
		case actionSkip:
			narrows = true
		default:
			// A failed lookup passes through every split that waits for it, so
			// it is counted once.
			if plan.reason == reasonUnsupported || plan.reason == reasonLookupError {
				s.observePassthrough(ctx, plan)
				return nil, false, nil
			}
			hints[i].Full = true
		}
	}
	return hints, narrows, nil
}

// observePassthrough counts a lookup that timed out, does not support the
// query, or failed, and logs a timeout and a failure, as the filter does. The
// limiter asks only about a query over max_query_bytes_read, so such a lookup
// blocks the query, and the filter never counts it.
func (s splitHintResolver) observePassthrough(ctx context.Context, plan subRequestPlan) {
	logger := util_log.WithContext(ctx, s.logger)
	switch plan.reason {
	case reasonTimeout:
		s.metrics.hintPassthrough.WithLabelValues("limiter", "timeout").Inc()
		level.Warn(logger).Log("msg", "hint prefetch timeout, query size limiter rejects the query on the estimate without hints", "timeout", s.hintTimeout)
	case reasonUnsupported:
		s.metrics.hintPassthrough.WithLabelValues("limiter", "unsupported").Inc()
	case reasonLookupError:
		s.metrics.hintPassthrough.WithLabelValues("limiter", "error").Inc()
		level.Warn(logger).Log("msg", "hint provider error, query size limiter rejects the query on the estimate without hints", "err", plan.err)
	}
}

// lookupCovers reports whether the lookup searches all of w. The first split
// of a query group looks up the group's indexed days, so its window also
// covers the group's earlier splits.
func (r *hintPrefetchResult) lookupCovers(w subRequestWindow) bool {
	return !w.readStart.Before(r.lookupStart) && !w.readEnd.After(r.lookupEnd)
}
