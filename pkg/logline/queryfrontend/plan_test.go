package queryfrontend

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

func TestPlanSubRequest(t *testing.T) {
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	logReq := newTestLokiRequest(`{app="api"} |= "timeout"`, ts.Add(-time.Hour), ts)
	lookupErr := errors.New("lookup failed")
	hint := func(from, to time.Duration) hintprovider.HintTimeRange {
		return hintprovider.HintTimeRange{Start: ts.Add(from), End: ts.Add(to)}
	}
	protoHint := func(from, to time.Duration) logproto.HintTimeRange {
		return logproto.HintTimeRange{Start: ts.Add(from), End: ts.Add(to)}
	}

	shardedReq := *logReq
	shardedReq.Shards = []string{"not-a-shard"}

	sketch := quantileSketchExpr(t)
	sketchReq := newTestLokiRequest(sketch.String(), ts.Add(-time.Hour), ts)
	sketchReq.Plan = &plan.QueryPlan{AST: sketch}

	offsetReq := newTestLokiInstantRequest(`count_over_time({app="api"} |= "timeout" [5m] offset 1h)`, ts)

	for _, tc := range []struct {
		name   string
		result *hintPrefetchResult
		req    queryrangebase.Request
		// wantWait reports that planBeforeLookup leaves the decision to
		// planWithLookup. Otherwise its plan is final.
		wantWait bool
		want     subRequestPlan
		// wantErr reports that the plan carries an error to log.
		wantErr bool
	}{
		{
			name:    "an unreadable query passes through without waiting",
			result:  &hintPrefetchResult{ingesterCutoff: ts},
			req:     newTestLokiRequest(`{app=`, ts.Add(-time.Hour), ts),
			want:    passthroughPlan(reasonUnparseableQuery, nil),
			wantErr: true,
		},
		{
			name:   "a read end after the ingester cutoff passes through without waiting",
			result: &hintPrefetchResult{ingesterCutoff: ts.Add(-time.Minute)},
			req:    logReq,
			want:   passthroughPlan(reasonIngesterWindow, nil),
		},
		{
			name:   "a read end at the index min date passes through without waiting",
			result: &hintPrefetchResult{ingesterCutoff: ts, minDate: ts},
			req:    logReq,
			want:   passthroughPlan(reasonPreMinDate, nil),
		},
		{
			name:     "a lookup error passes through",
			result:   &hintPrefetchResult{ingesterCutoff: ts, err: lookupErr},
			req:      logReq,
			wantWait: true,
			want:     passthroughPlan(reasonLookupError, lookupErr),
		},
		{
			name:     "an unsupported query passes through",
			result:   &hintPrefetchResult{ingesterCutoff: ts, err: hintprovider.ErrUnsupported},
			req:      logReq,
			wantWait: true,
			want:     passthroughPlan(reasonUnsupported, nil),
		},
		{
			name:     "unreadable query shards pass through",
			result:   &hintPrefetchResult{ingesterCutoff: ts, ranges: []hintprovider.HintTimeRange{hint(-30*time.Minute, -20*time.Minute)}},
			req:      &shardedReq,
			wantWait: true,
			want:     passthroughPlan(reasonUnparseableShards, nil),
			wantErr:  true,
		},
		{
			name:     "no overlapping hint skips",
			result:   &hintPrefetchResult{ingesterCutoff: ts, ranges: []hintprovider.HintTimeRange{hint(-3*time.Hour, -2*time.Hour)}},
			req:      logReq,
			wantWait: true,
			want:     subRequestPlan{action: actionSkip},
		},
		{
			name:     "a sketch shard with no overlapping hint passes through",
			result:   &hintPrefetchResult{ingesterCutoff: ts, ranges: []hintprovider.HintTimeRange{hint(-3*time.Hour, -2*time.Hour)}},
			req:      sketchReq,
			wantWait: true,
			want:     passthroughPlan(reasonSketchShard, nil),
		},
		{
			name:     "an overlapping hint narrows to the clipped range",
			result:   &hintPrefetchResult{ingesterCutoff: ts, ranges: []hintprovider.HintTimeRange{hint(-90*time.Minute, -50*time.Minute)}},
			req:      logReq,
			wantWait: true,
			want:     subRequestPlan{action: actionNarrow, hints: []logproto.HintTimeRange{protoHint(-time.Hour, -50*time.Minute)}},
		},
		{
			name: "ranges over the cap narrow to coarsened ranges",
			result: &hintPrefetchResult{
				ingesterCutoff: ts,
				ranges: []hintprovider.HintTimeRange{
					hint(-50*time.Minute, -49*time.Minute),
					hint(-40*time.Minute, -39*time.Minute),
					hint(-10*time.Minute, -9*time.Minute),
				},
				maxRangesPerRequest: 2,
			},
			req:      logReq,
			wantWait: true,
			want: subRequestPlan{
				action:    actionNarrow,
				hints:     []logproto.HintTimeRange{protoHint(-50*time.Minute, -39*time.Minute), protoHint(-10*time.Minute, -9*time.Minute)},
				coarsened: true,
			},
		},
		{
			name:     "a metric offset moves the read window before the ingester cutoff",
			result:   &hintPrefetchResult{ingesterCutoff: ts.Add(-30 * time.Minute), ranges: []hintprovider.HintTimeRange{hint(-62*time.Minute, -61*time.Minute)}},
			req:      offsetReq,
			wantWait: true,
			want:     subRequestPlan{action: actionNarrow, hints: []logproto.HintTimeRange{protoHint(-62*time.Minute, -61*time.Minute)}},
		},
		{
			name: "a pre-min-date range that covers the window passes through",
			result: &hintPrefetchResult{
				ingesterCutoff: ts,
				ranges:         []hintprovider.HintTimeRange{{End: ts.Add(time.Hour), Source: hintprovider.HintSourcePreMinDate}},
			},
			req:      logReq,
			wantWait: true,
			want:     passthroughPlan(reasonPreMinDate, nil),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, w := planBeforeLookup(tc.result, tc.req)
			require.Equal(t, tc.wantWait, got.action == actionWait, "waits for the lookup")
			if got.action == actionWait {
				got = planWithLookup(tc.result, tc.req, w)
			}
			if tc.wantErr {
				require.Error(t, got.err)
				got.err = nil
			}
			require.Equal(t, tc.want, got)
		})
	}
}
