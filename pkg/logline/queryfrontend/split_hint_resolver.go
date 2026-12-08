package queryfrontend

import (
	"context"
	"time"

	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// splitHintResolver gives the query size limiter the hint ranges the filter will
// attach to each split of a query, planned the way the filter plans them.
type splitHintResolver struct {
	result      *hintPrefetchResult
	hintTimeout time.Duration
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
	if err != nil || timedOut {
		return nil, false, err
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
			hints[i].Full = true
		}
	}
	return hints, narrows, nil
}

// lookupCovers reports whether the lookup searches all of w. The first split
// of a query group looks up the group's indexed days, so its window also
// covers the group's earlier splits.
func (r *hintPrefetchResult) lookupCovers(w subRequestWindow) bool {
	return !w.readStart.Before(r.lookupStart) && !w.readEnd.After(r.lookupEnd)
}
