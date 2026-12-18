package queryrange

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	querier_limits "github.com/grafana/loki/v3/pkg/querier/limits"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
)

func Test_RangeVectorSplitAlign(t *testing.T) {
	var (
		twelve34 = time.Date(1970, 1, 1, 12, 34, 0, 0, time.UTC) // 1970 12:34:00 UTC
		twelve   = time.Date(1970, 1, 1, 12, 00, 0, 0, time.UTC) // 1970 12:00:00 UTC
		eleven   = twelve.Add(-1 * time.Hour)                    // 1970 11:00:00 UTC
		ten      = eleven.Add(-1 * time.Hour)                    // 1970 10:00:00 UTC

		sixAM       = time.Date(2026, 10, 9, 6, 0, 0, 0, time.UTC) // inside the data-object range
		midnight    = sixAM.Add(-6 * time.Hour)
		noonBefore  = midnight.Add(-12 * time.Hour)
		sixPMBefore = midnight.Add(-6 * time.Hour)
	)

	for _, tc := range []struct {
		name             string
		in               queryrangebase.Request
		subQueries       []queryrangebase.RequestResponse
		expected         queryrangebase.Response
		splitByInterval  time.Duration
		dataObjEnabled   bool
		minSplitInterval time.Duration
	}{
		{
			name:            "splits a sum of bytes_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum(bytes_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(bytes_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[1m]))`, 1, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[1m]))`, 2, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[1m]))`, 3, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(1+2+3, time.Unix(180, 0)), // original `TimeTs` of the query.
		},
		{
			name:            "splits a sum of bytes_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum(bytes_over_time({app="foo"}[3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(bytes_over_time({app="foo"}[3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[34m]))`, 1, twelve34),
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[1h]))`, 2, twelve),
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[1h]))`, 3, eleven),
				subQueryRequestResponseWithQueryTime(`sum(bytes_over_time({app="foo"}[26m]))`, 4, ten),
			},
			expected: expectedMergedResponseWithTime(1+2+3+4, twelve34), // original `TimeTs` of the query.
		},
		{
			name:            "splits a sum by label of bytes_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (bytes_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (bytes_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[1m]))`, 10, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[1m]))`, 20, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[1m]))`, 30, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(10+20+30, time.Unix(180, 0)),
		},
		{
			name:            "splits a sum by label of bytes_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (bytes_over_time({app="foo"}[3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (bytes_over_time({app="foo"}[3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[34m]))`, 10, twelve34), // 12:34:00
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[1h]))`, 20, twelve),    // 12:00:00 aligned
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[1h]))`, 30, eleven),    // 11:00:00 aligned
				subQueryRequestResponseWithQueryTime(`sum by (bar)(bytes_over_time({app="foo"}[26m]))`, 40, ten),      // 10:00:00
			},
			expected: expectedMergedResponseWithTime(10+20+30+40, twelve34),
		},
		{
			name:            "splits a sum of count_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[1m]))`, 1, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[1m]))`, 1, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[1m]))`, 1, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(1+1+1, time.Unix(180, 0)),
		},
		{
			name:            "splits a sum of count_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[34m]))`, 1, twelve34),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[1h]))`, 1, twelve),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[1h]))`, 1, eleven),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[26m]))`, 1, ten),
			},
			expected: expectedMergedResponseWithTime(1+1+1+1, twelve34),
		},
		{
			name:            "splits a sum by label of count_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (count_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (count_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[1m]))`, 0, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[1m]))`, 0, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[1m]))`, 0, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(0+0+0, time.Unix(180, 0)),
		},
		{
			name:            "splits a sum by label of count_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (count_over_time({app="foo"}[3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (count_over_time({app="foo"}[3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[34m]))`, 0, twelve34),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[1h]))`, 0, twelve),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[1h]))`, 0, eleven),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(count_over_time({app="foo"}[26m]))`, 0, ten),
			},
			expected: expectedMergedResponseWithTime(0+0+0+0, twelve34),
		},
		{
			name:            "splits a sum of sum_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum(sum_over_time({app="foo"} | unwrap bar [3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(sum_over_time({app="foo"} | unwrap bar [3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[1m]))`, 1, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[1m]))`, 2, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[1m]))`, 3, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(1+2+3, time.Unix(180, 0)),
		},
		{
			name:            "splits a sum of sum_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum(sum_over_time({app="foo"} | unwrap bar [3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(sum_over_time({app="foo"} | unwrap bar [3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[34m]))`, 1, twelve34),
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[1h]))`, 2, twelve),
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[1h]))`, 3, eleven),
				subQueryRequestResponseWithQueryTime(`sum(sum_over_time({app="foo"} | unwrap bar[26m]))`, 4, ten),
			},
			expected: expectedMergedResponseWithTime(1+2+3+4, twelve34),
		},
		{
			name:            "splits a sum by label of sum_over_time into whole pieces when the query time is a multiple of the split interval",
			splitByInterval: 1 * time.Minute,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3m]))`,
				TimeTs: time.Unix(180, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m]))`, 1, time.Unix(60, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m]))`, 2, time.Unix(120, 0)),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m]))`, 3, time.Unix(180, 0)),
			},
			expected: expectedMergedResponseWithTime(1+2+3, time.Unix(180, 0)),
		},
		{
			name:            "splits a sum by label of sum_over_time into partial first and last pieces when the query time is not a multiple of the split interval",
			splitByInterval: 1 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3h]))`,
				TimeTs: twelve34,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[34m]))`, 1, twelve34),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1h]))`, 2, twelve),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1h]))`, 3, eleven),
				subQueryRequestResponseWithQueryTime(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[26m]))`, 4, ten),
			},
			expected: expectedMergedResponseWithTime(1+2+3+4, twelve34),
		},
		{
			name:            "splits a sum of count_over_time over the data-object range at the minimum split interval boundaries",
			splitByInterval: 1 * time.Hour,
			dataObjEnabled:  true,
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[24h]))`,
				TimeTs: sixAM,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[24h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, sixAM),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[12h]))`, 1, midnight),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, noonBefore),
			},
			expected: expectedMergedResponseWithTime(1+1+1, sixAM),
		},
		{
			name:             "splits a sum of count_over_time over the data-object range at the boundaries of a configured minimum split interval of 6 hours",
			splitByInterval:  1 * time.Hour,
			dataObjEnabled:   true,
			minSplitInterval: 6 * time.Hour,
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[24h]))`,
				TimeTs: sixAM,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[24h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, sixAM),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, midnight),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, sixPMBefore),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, noonBefore),
			},
			expected: expectedMergedResponseWithTime(1+1+1+1, sixAM),
		},
		{
			name:            "splits a sum of rate over the data-object range into count_over_time pieces at the minimum split interval boundaries and divides the total by the range in seconds",
			splitByInterval: 1 * time.Hour,
			dataObjEnabled:  true,
			in: &LokiInstantRequest{
				Query:  `sum(rate({app="foo"}[24h]))`,
				TimeTs: sixAM,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(rate({app="foo"}[24h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, sixAM),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[12h]))`, 1, midnight),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[6h]))`, 1, noonBefore),
			},
			expected: expectedMergedResponseWithTime((1+1+1)/float64(24*60*60), sixAM),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := dataObjTenantLimits("tenant")
			limits.maxSeries = 10000
			limits.queryTimeout = time.Second
			limits.instantMetricSplitDuration = map[string]time.Duration{"tenant": tc.splitByInterval}

			ctx := user.InjectOrgID(context.TODO(), "tenant")

			byTimeTs := make(map[int64]queryrangebase.RequestResponse)
			for _, v := range tc.subQueries {
				key := v.Request.(*LokiInstantRequest).TimeTs.UnixNano()
				byTimeTs[key] = v
			}

			cfg := dataObjTestConfig
			cfg.DataObjEnabled = tc.dataObjEnabled
			if tc.minSplitInterval != 0 {
				cfg.DataObjMinSplitInterval = tc.minSplitInterval
			}
			srm := NewSplitByRangeMiddleware(log.NewNopLogger(), cfg, testEngineOpts, limits, true, nilShardingMetrics) // enable splitAlign

			resp, err := srm.Wrap(queryrangebase.HandlerFunc(
				func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
					// req should match with one of the subqueries.
					ts := req.(*LokiInstantRequest).TimeTs
					subq, ok := byTimeTs[ts.UnixNano()]
					if !ok { // every req **should** match with one of the subqueries
						return nil, fmt.Errorf("subquery request '%s-%s' not found", req.GetQuery(), ts)
					}

					// Assert subquery request
					assert.Equal(t, subq.Request.GetQuery(), req.GetQuery())
					assert.Equal(t, subq.Request, req)
					return subq.Response, nil

				})).Do(ctx, tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, resp.(*LokiPromResponse).Response)
		})
	}
}

func Test_RangeVectorSplit(t *testing.T) {
	limits := dataObjTenantLimits("tenant")
	limits.maxSeries = 10000
	limits.queryTimeout = time.Second
	limits.instantMetricSplitDuration = map[string]time.Duration{"tenant": time.Minute}

	ctx := user.InjectOrgID(context.TODO(), "tenant")
	sixAM := time.Date(2026, 10, 9, 6, 0, 0, 0, time.UTC) // inside the data-object range

	for _, tc := range []struct {
		in             queryrangebase.Request
		subQueries     []queryrangebase.RequestResponse
		expected       queryrangebase.Response
		dataObjEnabled bool
	}{
		{
			in: &LokiInstantRequest{
				Query:  `sum(bytes_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(bytes_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum(bytes_over_time({app="foo"}[1m]))`, 1),
				subQueryRequestResponse(`sum(bytes_over_time({app="foo"}[1m] offset 1m0s))`, 2),
				subQueryRequestResponse(`sum(bytes_over_time({app="foo"}[1m] offset 2m0s))`, 3),
			},
			expected: expectedMergedResponse(1 + 2 + 3),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (bytes_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (bytes_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum by (bar)(bytes_over_time({app="foo"}[1m]))`, 10),
				subQueryRequestResponse(`sum by (bar)(bytes_over_time({app="foo"}[1m] offset 1m0s))`, 20),
				subQueryRequestResponse(`sum by (bar)(bytes_over_time({app="foo"}[1m] offset 2m0s))`, 30),
			},
			expected: expectedMergedResponse(10 + 20 + 30),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum(count_over_time({app="foo"}[1m]))`, 1),
				subQueryRequestResponse(`sum(count_over_time({app="foo"}[1m] offset 1m0s))`, 1),
				subQueryRequestResponse(`sum(count_over_time({app="foo"}[1m] offset 2m0s))`, 1),
			},
			expected: expectedMergedResponse(1 + 1 + 1),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (count_over_time({app="foo"}[3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (count_over_time({app="foo"}[3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum by (bar)(count_over_time({app="foo"}[1m]))`, 0),
				subQueryRequestResponse(`sum by (bar)(count_over_time({app="foo"}[1m] offset 1m0s))`, 0),
				subQueryRequestResponse(`sum by (bar)(count_over_time({app="foo"}[1m] offset 2m0s))`, 0),
			},
			expected: expectedMergedResponse(0 + 0 + 0),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum(sum_over_time({app="foo"} | unwrap bar [3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(sum_over_time({app="foo"} | unwrap bar [3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum(sum_over_time({app="foo"} | unwrap bar[1m]))`, 1),
				subQueryRequestResponse(`sum(sum_over_time({app="foo"} | unwrap bar[1m] offset 1m0s))`, 2),
				subQueryRequestResponse(`sum(sum_over_time({app="foo"} | unwrap bar[1m] offset 2m0s))`, 3),
			},
			expected: expectedMergedResponse(1 + 2 + 3),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3m]))`,
				TimeTs: time.Unix(1, 0),
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum by (bar) (sum_over_time({app="foo"} | unwrap bar [3m]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponse(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m]))`, 1),
				subQueryRequestResponse(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m] offset 1m0s))`, 2),
				subQueryRequestResponse(`sum by (bar)(sum_over_time({app="foo"} | unwrap bar[1m] offset 2m0s))`, 3),
			},
			expected: expectedMergedResponse(1 + 2 + 3),
		},
		{
			in: &LokiInstantRequest{
				Query:  `sum(count_over_time({app="foo"}[24h]))`,
				TimeTs: sixAM,
				Path:   "/loki/api/v1/query",
				Plan:   testutil.MustPlan(`sum(count_over_time({app="foo"}[24h]))`),
			},
			subQueries: []queryrangebase.RequestResponse{
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[12h]))`, 1, sixAM),
				subQueryRequestResponseWithQueryTime(`sum(count_over_time({app="foo"}[12h] offset 12h0m0s))`, 2, sixAM),
			},
			expected:       expectedMergedResponseWithTime(1+2, sixAM),
			dataObjEnabled: true,
		},
	} {
		t.Run(tc.in.GetQuery(), func(t *testing.T) {
			cfg := dataObjTestConfig
			cfg.DataObjEnabled = tc.dataObjEnabled
			srm := NewSplitByRangeMiddleware(log.NewNopLogger(), cfg, testEngineOpts, limits, false, nilShardingMetrics)

			resp, err := srm.Wrap(queryrangebase.HandlerFunc(
				func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
					// Assert subquery request
					for _, reqResp := range tc.subQueries {
						if req.GetQuery() == reqResp.Request.GetQuery() {
							require.Equal(t, reqResp.Request, req)
							// return the test data subquery response
							return reqResp.Response, nil
						}
					}

					return nil, fmt.Errorf("%s", "subquery request '"+req.GetQuery()+"' not found")
				})).Do(ctx, tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.expected, resp.(*LokiPromResponse).Response)
		})
	}
}

func Test_RangeVectorSplit_RangeRequest(t *testing.T) {
	limits := dataObjTenantLimits("tenant")
	limits.maxSeries = 10000
	limits.queryTimeout = time.Second
	limits.splitDuration = map[string]time.Duration{"tenant": time.Minute}

	ctx := user.InjectOrgID(context.TODO(), "tenant")
	at := func(d time.Duration) time.Time { return time.Unix(0, 0).Add(d).UTC() }
	sixAM := time.Date(2026, 10, 9, 6, 0, 0, 0, time.UTC) // inside the data-object range

	for _, tc := range []struct {
		name                       string
		query                      string
		start, end                 time.Time
		step                       time.Duration
		dataObjEnabled             bool
		expectedQueries            []string
		expectedStart, expectedEnd time.Time
	}{
		{
			name:  "legs on the aligned steps of the request",
			query: `sum by (app) (count_over_time({app="foo"}[3m]))`,
			start: at(10*time.Minute + 30*time.Second),
			end:   at(19*time.Minute + 10*time.Second),
			step:  3 * time.Minute,
			expectedQueries: []string{
				`sum by (app)(count_over_time({app="foo"}[1m]))`,
				`sum by (app)(count_over_time({app="foo"}[1m] offset 1m0s))`,
				`sum by (app)(count_over_time({app="foo"}[1m] offset 2m0s))`,
			},
			expectedStart: at(9 * time.Minute),
			expectedEnd:   at(21 * time.Minute),
		},
		{
			name:  "range vectors shorter than the step",
			query: `sum by (app) (count_over_time({app="foo"}[2m30s]))`,
			start: at(9 * time.Minute),
			end:   at(21 * time.Minute),
			step:  3 * time.Minute,
			expectedQueries: []string{
				`sum by (app)(count_over_time({app="foo"}[1m]))`,
				`sum by (app)(count_over_time({app="foo"}[1m] offset 1m0s))`,
				`sum by (app)(count_over_time({app="foo"}[30s] offset 2m0s))`,
			},
			expectedStart: at(9 * time.Minute),
			expectedEnd:   at(21 * time.Minute),
		},
		{
			name:  "a single step with range vectors longer than the step",
			query: `sum by (app) (count_over_time({app="foo"}[3m]))`,
			start: at(10 * time.Minute),
			end:   at(10 * time.Minute),
			step:  time.Minute,
			expectedQueries: []string{
				`sum by (app)(count_over_time({app="foo"}[1m]))`,
				`sum by (app)(count_over_time({app="foo"}[1m] offset 1m0s))`,
				`sum by (app)(count_over_time({app="foo"}[1m] offset 2m0s))`,
			},
			expectedStart: at(10 * time.Minute),
			expectedEnd:   at(10 * time.Minute),
		},
		{
			name:           "legs as long as the minimum split interval for data objects",
			query:          `sum by (app) (count_over_time({app="foo"}[24h]))`,
			start:          sixAM,
			end:            sixAM,
			step:           time.Hour,
			dataObjEnabled: true,
			expectedQueries: []string{
				`sum by (app)(count_over_time({app="foo"}[12h]))`,
				`sum by (app)(count_over_time({app="foo"}[12h] offset 12h0m0s))`,
			},
			expectedStart: sixAM,
			expectedEnd:   sixAM,
		},
		{
			name:            "range vectors longer than the step are not mapped",
			query:           `sum by (app) (count_over_time({app="foo"}[3m]))`,
			start:           at(10 * time.Minute),
			end:             at(15 * time.Minute),
			step:            time.Minute,
			expectedQueries: []string{`sum by (app) (count_over_time({app="foo"}[3m]))`},
			expectedStart:   at(10 * time.Minute),
			expectedEnd:     at(15 * time.Minute),
		},
		{
			// The steps are aligned to 10m and 11m, so the range vectors of the two steps overlap.
			name:            "a single step between two aligned steps is not mapped",
			query:           `sum by (app) (count_over_time({app="foo"}[3m]))`,
			start:           at(10*time.Minute + 30*time.Second),
			end:             at(10*time.Minute + 30*time.Second),
			step:            time.Minute,
			expectedQueries: []string{`sum by (app) (count_over_time({app="foo"}[3m]))`},
			expectedStart:   at(10*time.Minute + 30*time.Second),
			expectedEnd:     at(10*time.Minute + 30*time.Second),
		},
		{
			name:            "range vectors that fit in the split interval are not mapped",
			query:           `sum by (app) (count_over_time({app="foo"}[1m]))`,
			start:           at(10 * time.Minute),
			end:             at(15 * time.Minute),
			step:            time.Minute,
			expectedQueries: []string{`sum by (app) (count_over_time({app="foo"}[1m]))`},
			expectedStart:   at(10 * time.Minute),
			expectedEnd:     at(15 * time.Minute),
		},
		{
			name:  "max over count_over_time is mapped without pushing max down",
			query: `max by (app) (count_over_time({app="foo"}[3m]))`,
			start: at(9 * time.Minute),
			end:   at(21 * time.Minute),
			step:  3 * time.Minute,
			expectedQueries: []string{
				`count_over_time({app="foo"}[1m])`,
				`count_over_time({app="foo"}[1m] offset 1m0s)`,
				`count_over_time({app="foo"}[1m] offset 2m0s)`,
			},
			expectedStart: at(9 * time.Minute),
			expectedEnd:   at(21 * time.Minute),
		},
		{
			name:            "an unsplittable query is not mapped",
			query:           `max by (app) (count_over_time({app="foo"} | logfmt [3m]))`,
			start:           at(9 * time.Minute),
			end:             at(21 * time.Minute),
			step:            3 * time.Minute,
			expectedQueries: []string{`max by (app) (count_over_time({app="foo"} | logfmt [3m]))`},
			expectedStart:   at(9 * time.Minute),
			expectedEnd:     at(21 * time.Minute),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dataObjTestConfig
			cfg.DataObjEnabled = tc.dataObjEnabled
			srm := NewSplitByRangeMiddleware(log.NewNopLogger(), cfg, testEngineOpts, limits, false, nilShardingMetrics)

			var (
				mu   sync.Mutex
				reqs []queryrangebase.Request
			)
			resp, err := srm.Wrap(queryrangebase.HandlerFunc(
				func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
					mu.Lock()
					reqs = append(reqs, req)
					mu.Unlock()
					return rangeResponse(req.GetStart(), req.GetEnd(), tc.step, func(ts time.Time) float64 { return float64(ts.Unix()) }), nil
				})).Do(ctx, &LokiRequest{
				Query:   tc.query,
				StartTs: tc.start,
				EndTs:   tc.end,
				Step:    tc.step.Milliseconds(),
				Path:    "/loki/api/v1/query_range",
				Plan:    testutil.MustPlan(tc.query),
			})
			require.NoError(t, err)

			queries := make([]string, 0, len(reqs))
			for _, req := range reqs {
				queries = append(queries, req.GetQuery())
				require.Equal(t, tc.expectedStart, req.GetStart().UTC())
				require.Equal(t, tc.expectedEnd, req.GetEnd().UTC())
				require.Equal(t, tc.step.Milliseconds(), req.GetStep())
			}
			require.ElementsMatch(t, tc.expectedQueries, queries)

			// Every step sums the samples of the legs at the step.
			expected := rangeResponse(tc.expectedStart, tc.expectedEnd, tc.step, func(ts time.Time) float64 {
				return float64(len(tc.expectedQueries)) * float64(ts.Unix())
			})
			require.Equal(t, expected.Response, resp.(*LokiPromResponse).Response)
		})
	}
}

// unevenStreams returns streams whose number of entries, line sizes and values differ between
// streams and over time, so that a different stream has the most entries in different minutes.
// The streams have entries only in the first 20 seconds of every minute from start to end.
func unevenStreams(nStreams int, start, end time.Time) []logproto.Stream {
	r := rand.New(rand.NewSource(11)) //#nosec G404 -- Generation of test data only, no need for a cryptographic PRNG -- nosemgrep: math-random-used
	streams := make([]logproto.Stream, 0, nStreams)
	for i := 0; i < nStreams; i++ {
		ls := labels.FromStrings("app", fmt.Sprint(i%3), "index", fmt.Sprint(i))
		stream := logproto.Stream{Labels: ls.String(), Hash: labels.StableHash(ls)}
		for minute := start; minute.Before(end); minute = minute.Add(time.Minute) {
			offsets := make([]time.Duration, r.Intn(4))
			for j := range offsets {
				offsets[j] = time.Duration(r.Int63n(int64(20 * time.Second)))
			}
			slices.Sort(offsets)
			for _, offset := range offsets {
				stream.Entries = append(stream.Entries, logproto.Entry{
					Timestamp: minute.Add(offset),
					Line:      fmt.Sprintf("v=%d msg=%s", r.Intn(10), strings.Repeat("x", r.Intn(30))),
				})
			}
		}
		streams = append(streams, stream)
	}
	return streams
}

// withTenantLabel returns streams with a tenant label of value id.
func withTenantLabel(streams []logproto.Stream, id string) []logproto.Stream {
	out := make([]logproto.Stream, 0, len(streams))
	for _, s := range streams {
		ls, err := syntax.ParseLabels(s.Labels)
		if err != nil {
			panic(err)
		}
		ls = labels.NewBuilder(ls).Set("tenant", id).Labels()
		out = append(out, logproto.Stream{Labels: ls.String(), Hash: labels.StableHash(ls), Entries: s.Entries})
	}
	return out
}

// lookbackQuerier selects the samples of every tenant of a query from the streams of the
// tenant. It clamps and rejects the time range for every tenant like the queriers do.
type lookbackQuerier struct {
	logql.MockQuerier
	streams map[string]logql.MockQuerier
	limits  querier_limits.TimeRangeLimits
}

func (q lookbackQuerier) SelectSamples(ctx context.Context, params logql.SelectSampleParams) (iter.SampleIterator, error) {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return nil, err
	}
	its := make([]iter.SampleIterator, 0, len(tenantIDs))
	for _, id := range tenantIDs {
		start, end, err := querier_limits.ValidateQueryTimeRangeLimits(ctx, id, q.limits, params.Start, params.End)
		if err != nil {
			return nil, err
		}
		req := *params.SampleQueryRequest
		req.Start, req.End = start, end
		it, err := q.streams[id].SelectSamples(ctx, logql.SelectSampleParams{SampleQueryRequest: &req})
		if err != nil {
			return nil, err
		}
		its = append(its, it)
	}
	if len(its) == 1 {
		return its[0], nil
	}
	return iter.NewTimestampFirstSortSampleIterator(its), nil
}

// lookbackLimits are limits with a max query lookback for every tenant.
type lookbackLimits struct {
	fakeLimits
	lookback map[string]time.Duration
}

func (l lookbackLimits) MaxQueryLookback(_ context.Context, id string) time.Duration {
	return l.lookback[id]
}

// rangeRequestHandler returns a handler with the middlewares of the metric tripperware that
// change the time range or the query of a range request. Its backend runs the requests that
// reach it on engine and records them. Without split and rangeMapping, it runs requests unsplit,
// on the steps that the split middlewares align them to.
func rangeRequestHandler(limits Limits, engine *logql.QueryEngine, split, rangeMapping bool) (queryrangebase.Handler, func() []queryrangebase.Request) {
	var (
		mu   sync.Mutex
		reqs []queryrangebase.Request
	)
	backend := queryrangebase.HandlerFunc(func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()

		params, err := ParamsFromRequest(req)
		if err != nil {
			return nil, err
		}
		res, err := engine.Query(params).Exec(ctx)
		if err != nil {
			return nil, err
		}
		return ResultToResponse(res, params)
	})

	middlewares := []queryrangebase.Middleware{NewLimitsMiddleware(limits)}
	if !split && !rangeMapping {
		middlewares = append(middlewares, queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				return next.Do(ctx, r.WithStartEnd(alignStartEnd(r.GetStep(), r.GetStart(), r.GetEnd())))
			})
		}))
	}
	if rangeMapping {
		middlewares = append(middlewares, NewSplitByRangeMiddleware(log.NewNopLogger(), Config{}, testEngineOpts, limits, false, nilShardingMetrics))
	}
	if split {
		middlewares = append(middlewares, SplitByIntervalMiddleware(testSchemas, limits, DefaultCodec, newMetricQuerySplitter(Config{}, limits, nil), nilMetrics))
	}
	return queryrangebase.MergeMiddlewares(middlewares...).Wrap(backend), func() []queryrangebase.Request {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
}

// mapped returns whether any of reqs runs a query other than query.
func mapped(reqs []queryrangebase.Request, query string) bool {
	return slices.ContainsFunc(reqs, func(r queryrangebase.Request) bool { return r.GetQuery() != query })
}

// readTime returns the time that the range vectors of reqs read, summed over the range vectors.
func readTime(t *testing.T, reqs []queryrangebase.Request) time.Duration {
	t.Helper()
	var total time.Duration
	for _, r := range reqs {
		expr, err := syntax.ParseExpr(r.GetQuery())
		require.NoError(t, err)
		expr.Walk(func(e syntax.Expr) bool {
			if rng, ok := e.(*syntax.LogRangeExpr); ok {
				total += r.GetEnd().Sub(r.GetStart()) + rng.Interval
			}
			return true
		})
	}
	return total
}

// requireMatrixInDelta requires the series of expected and actual to have the same labels and
// timestamps, and values that differ by at most a relative error of 1e-9.
func requireMatrixInDelta(t *testing.T, expected, actual promql.Matrix) {
	t.Helper()
	sort.Sort(expected)
	sort.Sort(actual)
	require.Len(t, actual, len(expected))
	for i := range expected {
		require.Equal(t, expected[i].Metric, actual[i].Metric)
		require.Len(t, actual[i].Floats, len(expected[i].Floats), expected[i].Metric.String())
		for j, p := range expected[i].Floats {
			require.Equal(t, p.T, actual[i].Floats[j].T, expected[i].Metric.String())
			require.InDelta(t, p.F, actual[i].Floats[j].F, 1e-9*math.Max(1, math.Abs(p.F)), "%s at %d", expected[i].Metric, p.T)
		}
	}
}

func doRangeRequest(ctx context.Context, t *testing.T, handler queryrangebase.Handler, query string, start, end time.Time, step time.Duration) promql.Matrix {
	t.Helper()
	resp, err := handler.Do(ctx, &LokiRequest{
		Query:   query,
		StartTs: start,
		EndTs:   end,
		Step:    step.Milliseconds(),
		Limit:   1000,
		Path:    "/loki/api/v1/query_range",
		Plan:    testutil.MustPlan(query),
	})
	require.NoError(t, err)
	res, err := ResponseToResult(resp)
	require.NoError(t, err)
	return res.Data.(promql.Matrix)
}

func Test_RangeVectorSplit_RangeRequestResults(t *testing.T) {
	m := time.Minute
	at := func(d time.Duration) time.Time { return time.Unix(0, 0).Add(d).UTC() }
	streams := unevenStreams(12, at(0), at(5*time.Hour))
	limits := fakeLimits{
		maxSeries:           100000,
		maxQueryParallelism: 8,
		queryTimeout:        time.Minute,
		splitDuration:       map[string]time.Duration{"tenant": 10 * m},
	}
	engine := logql.NewEngine(logql.EngineOpts{}, logql.NewMockQuerier(1, streams), logql.NoLimits, log.NewNopLogger())
	ctx := user.InjectOrgID(context.Background(), "tenant")

	const unwrap = `| regexp "v=(?P<v>[0-9]+)" | unwrap v`
	queries := []struct {
		query  string
		mapped bool
	}{
		{`sum by (app) (count_over_time({app=~".+"} %s))`, true},
		{`sum(rate({app=~".+"} %s))`, true},
		{`sum without (index) (bytes_over_time({app=~".+"} %s))`, true},
		{`max by (app) (max_over_time({app=~".+"} ` + unwrap + ` %s))`, true},
		{`min(min_over_time({app=~".+"} ` + unwrap + ` %s))`, true},
		{`count_over_time({app=~".+"} %s)`, true},
		{`count(sum_over_time({app=~".+"} ` + unwrap + ` %s))`, true},
		{`sum by (app) (count_over_time({app=~".+"} | logfmt %s))`, true},
		{`sum(count_over_time({app=~".+"} %s)) / sum(bytes_over_time({app=~".+"} %s))`, true},
		{`max by (app) (count_over_time({app=~".+"} %s))`, true},
		{`avg(rate({app=~".+"} %s))`, true},
		{`sum by (app) (max_over_time({app=~".+"} ` + unwrap + ` %s))`, true},
		{`min by (app) (bytes_over_time({app=~".+"} | logfmt %s))`, false},
	}

	for _, w := range []struct {
		name             string
		start, end, step time.Duration
		// overlap is whether the steps read the same data.
		overlap bool
	}{
		{name: "range vectors as long as the step", start: 60 * m, end: 200 * m, step: 35 * m},
		{name: "gaps between the steps", start: 60 * m, end: 240 * m, step: time.Hour},
		{name: "unaligned start and end", start: 61*m + 30*time.Second, end: 200*m + 10*time.Second, step: 40 * m},
		{name: "one step", start: 90 * m, end: 90 * m, step: m},
		{name: "range vectors longer than the step", start: 60 * m, end: 120 * m, step: 10 * m, overlap: true},
	} {
		for _, q := range queries {
			for _, rng := range []string{`[30m]`, `[35m]`, `[30m] offset 5m`} {
				query := strings.ReplaceAll(q.query, "%s", rng)
				t.Run(fmt.Sprintf("%s/%s", w.name, query), func(t *testing.T) {
					unsplit, _ := rangeRequestHandler(limits, engine, false, false)
					expected := doRangeRequest(ctx, t, unsplit, query, at(w.start), at(w.end), w.step)

					split, splitRequests := rangeRequestHandler(limits, engine, true, false)
					requireMatrixInDelta(t, expected, doRangeRequest(ctx, t, split, query, at(w.start), at(w.end), w.step))

					handler, requests := rangeRequestHandler(limits, engine, true, true)
					actual := doRangeRequest(ctx, t, handler, query, at(w.start), at(w.end), w.step)
					requireMatrixInDelta(t, expected, actual)

					reqs := requests()
					require.LessOrEqual(t, readTime(t, reqs), readTime(t, splitRequests()))
					require.Equal(t, q.mapped && !w.overlap, mapped(reqs, query))
					if mapped(reqs, query) {
						// Every leg of every step is a split of its own, which reads only the leg.
						for _, r := range reqs {
							require.Equal(t, r.GetStart(), r.GetEnd(), r.GetQuery())
						}
					}
				})
			}
		}
	}
}

func Test_RangeVectorSplit_RangeRequestsWithinMaxQueryLookback(t *testing.T) {
	m := time.Minute
	now := time.Now().UTC()
	streams := unevenStreams(12, now.Truncate(m).Add(-5*time.Hour), now.Truncate(m))
	// The lookback start falls 15m30s after a step of 30m, between the entries of two minutes, so
	// that it does not matter that the middlewares and the querier each read the time a little
	// later. The oldest leg of the step after it would read only data before it.
	stepBefore := now.Truncate(30 * m).Add(-150 * m)
	lookbackStart := stepBefore.Add(15*m + 30*time.Second)
	limits := fakeLimits{
		maxSeries:           100000,
		maxQueryParallelism: 8,
		queryTimeout:        time.Minute,
		maxQueryLookback:    now.Sub(lookbackStart),
		splitDuration:       map[string]time.Duration{"tenant": 10 * m},
	}
	querier := lookbackQuerier{streams: map[string]logql.MockQuerier{"tenant": logql.NewMockQuerier(1, streams)}, limits: limits}
	engine := logql.NewEngine(logql.EngineOpts{}, querier, logql.NoLimits, log.NewNopLogger())
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const query = `sum by (app) (count_over_time({app=~".+"}[30m]))`

	for _, tc := range []struct {
		name       string
		start, end time.Time
		step       time.Duration
		mapped     bool
	}{
		{name: "steps that read after the lookback start", start: stepBefore.Add(90 * m), end: now, step: 30 * m, mapped: true},
		{name: "a first step that reads before the lookback start", start: stepBefore.Add(30 * m), end: now, step: 30 * m},
		{name: "a single step that reads after the lookback start", start: stepBefore.Add(90 * m), end: stepBefore.Add(90 * m), step: m, mapped: true},
		{name: "a single step that reads before the lookback start", start: stepBefore.Add(30 * m), end: stepBefore.Add(30 * m), step: m},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsplit, _ := rangeRequestHandler(limits, engine, false, false)
			expected := doRangeRequest(ctx, t, unsplit, query, tc.start, tc.end, tc.step)
			require.NotEmpty(t, expected)

			handler, requests := rangeRequestHandler(limits, engine, true, true)
			actual := doRangeRequest(ctx, t, handler, query, tc.start, tc.end, tc.step)

			requireMatrixInDelta(t, expected, actual)
			require.Equal(t, tc.mapped, mapped(requests(), query))
		})
	}
}

func Test_RangeVectorSplit_MultiTenantRangeRequestsWithinMaxQueryLookback(t *testing.T) {
	m := time.Minute
	now := time.Now().UTC()
	streams := unevenStreams(6, now.Truncate(m).Add(-5*time.Hour), now.Truncate(m))
	// The lookback start of tenant a falls 15m30s after a step of 30m, as in
	// Test_RangeVectorSplit_RangeRequestsWithinMaxQueryLookback.
	stepBefore := now.Truncate(30 * m).Add(-150 * m)
	lookback := now.Sub(stepBefore.Add(15*m + 30*time.Second))
	limits := lookbackLimits{
		fakeLimits: fakeLimits{
			maxSeries:           100000,
			maxQueryParallelism: 8,
			queryTimeout:        time.Minute,
			splitDuration:       map[string]time.Duration{"a": 10 * m, "b": 10 * m, "c": 10 * m},
		},
		lookback: map[string]time.Duration{"a": lookback, "b": 0, "c": 4 * time.Hour},
	}
	querier := lookbackQuerier{streams: map[string]logql.MockQuerier{}, limits: limits}
	for _, id := range []string{"a", "b", "c"} {
		querier.streams[id] = logql.NewMockQuerier(1, withTenantLabel(streams, id))
	}
	engine := logql.NewEngine(logql.EngineOpts{}, querier, logql.NoLimits, log.NewNopLogger())
	const query = `sum by (tenant) (count_over_time({app=~".+"}[30m]))`

	for _, tc := range []struct {
		name    string
		tenants string
		start   time.Time
		mapped  bool
	}{
		{name: "a first step that reads before the lookback start of a tenant", tenants: "a|b", start: stepBefore.Add(30 * m)},
		{name: "a first step that reads after the lookback start of every tenant", tenants: "b|c", start: stepBefore.Add(30 * m), mapped: true},
		{name: "steps that read after the lookback start of every tenant", tenants: "a|b", start: stepBefore.Add(90 * m), mapped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), tc.tenants)
			unsplit, _ := rangeRequestHandler(limits, engine, false, false)
			expected := doRangeRequest(ctx, t, unsplit, query, tc.start, now, 30*m)
			require.Len(t, expected, 2)

			handler, requests := rangeRequestHandler(limits, engine, true, true)
			actual := doRangeRequest(ctx, t, handler, query, tc.start, now, 30*m)

			requireMatrixInDelta(t, expected, actual)
			require.Equal(t, tc.mapped, mapped(requests(), query))
		})
	}
}

// rangeResponse returns a matrix response with one series that has a sample of value(ts) at every
// step from start to end.
func rangeResponse(start, end time.Time, step time.Duration, value func(time.Time) float64) *LokiPromResponse {
	var samples []logproto.LegacySample
	for ts := start; !ts.After(end); ts = ts.Add(step) {
		samples = append(samples, logproto.LegacySample{TimestampMs: ts.UnixMilli(), Value: value(ts)})
	}
	return &LokiPromResponse{
		Response: &queryrangebase.PrometheusResponse{
			Status: loghttp.QueryStatusSuccess,
			Data: queryrangebase.PrometheusData{
				ResultType: loghttp.ResultTypeMatrix,
				Result: []queryrangebase.SampleStream{
					{
						Labels:  []logproto.LabelAdapter{{Name: "app", Value: "foo"}},
						Samples: samples,
					},
				},
			},
		},
	}
}

// subQueryRequestResponse returns a RequestResponse containing the expected subQuery instant request
// and a response containing a sample value returned from the following wrapper
func subQueryRequestResponseWithQueryTime(expectedSubQuery string, sampleValue float64, exec time.Time) queryrangebase.RequestResponse {
	return queryrangebase.RequestResponse{
		Request: &LokiInstantRequest{
			Query:  expectedSubQuery,
			TimeTs: exec,
			Path:   "/loki/api/v1/query",
			Plan:   testutil.MustPlan(expectedSubQuery),
		},
		Response: &LokiPromResponse{
			Response: &queryrangebase.PrometheusResponse{
				Status: loghttp.QueryStatusSuccess,
				Data: queryrangebase.PrometheusData{
					ResultType: loghttp.ResultTypeVector,
					Result: []queryrangebase.SampleStream{
						{
							Labels: []logproto.LabelAdapter{
								{Name: "app", Value: "foo"},
							},
							Samples: []logproto.LegacySample{
								{TimestampMs: 1000, Value: sampleValue},
							},
						},
					},
				},
			},
		},
	}
}

// subQueryRequestResponse returns a RequestResponse containing the expected subQuery instant request
// and a response containing a sample value returned from the following wrapper
func subQueryRequestResponse(expectedSubQuery string, sampleValue float64) queryrangebase.RequestResponse {
	return queryrangebase.RequestResponse{
		Request: &LokiInstantRequest{
			Query:  expectedSubQuery,
			TimeTs: time.Unix(1, 0),
			Path:   "/loki/api/v1/query",
			Plan:   testutil.MustPlan(expectedSubQuery),
		},
		Response: &LokiPromResponse{
			Response: &queryrangebase.PrometheusResponse{
				Status: loghttp.QueryStatusSuccess,
				Data: queryrangebase.PrometheusData{
					ResultType: loghttp.ResultTypeVector,
					Result: []queryrangebase.SampleStream{
						{
							Labels: []logproto.LabelAdapter{
								{Name: "app", Value: "foo"},
							},
							Samples: []logproto.LegacySample{
								{TimestampMs: 1000, Value: sampleValue},
							},
						},
					},
				},
			},
		},
	}
}

// expectedMergedResponse returns the expected middleware Prometheus response with the samples
// as the expectedSampleValue
func expectedMergedResponse(expectedSampleValue float64) *queryrangebase.PrometheusResponse {
	return &queryrangebase.PrometheusResponse{
		Status: loghttp.QueryStatusSuccess,
		Data: queryrangebase.PrometheusData{
			ResultType: loghttp.ResultTypeVector,
			Result: []queryrangebase.SampleStream{
				{
					Labels: []logproto.LabelAdapter{},
					Samples: []logproto.LegacySample{
						{TimestampMs: 1000, Value: expectedSampleValue},
					},
				},
			},
		},
	}
}

func expectedMergedResponseWithTime(expectedSampleValue float64, exec time.Time) *queryrangebase.PrometheusResponse {
	return &queryrangebase.PrometheusResponse{
		Status: loghttp.QueryStatusSuccess,
		Data: queryrangebase.PrometheusData{
			ResultType: loghttp.ResultTypeVector,
			Result: []queryrangebase.SampleStream{
				{
					Labels: []logproto.LabelAdapter{},
					Samples: []logproto.LegacySample{
						{TimestampMs: exec.UnixMilli(), Value: expectedSampleValue},
					},
				},
			},
		},
	}
}
