package queryrange

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/model/metadata"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/querylimits"
	"github.com/grafana/loki/v3/pkg/util/server"
)

func TestLimits(t *testing.T) {
	l := fakeLimits{
		splitDuration: map[string]time.Duration{"a": time.Minute},
	}

	wrapped := WithSplitByLimits(l, time.Hour)

	// Test default
	require.Equal(t, wrapped.QuerySplitDuration("b"), time.Hour)
	// Ensure we override the underlying implementation
	require.Equal(t, wrapped.QuerySplitDuration("a"), time.Hour)

	r := &LokiRequest{
		Query:   "qry",
		StartTs: time.Now(),
		Step:    int64(time.Minute / time.Millisecond),
	}

	require.Equal(
		t,
		fmt.Sprintf("%s:%s:%d:%d:%d", "a", r.GetQuery(), r.GetStep(), r.GetStart().UnixMilli()/int64(time.Hour/time.Millisecond), int64(time.Hour)),
		cacheKeyLimits{wrapped, nil, nil}.GenerateCacheKey(context.Background(), "a", r),
	)
}

func TestMetricQueryCacheKey(t *testing.T) {
	const (
		defaultTenant       = "a"
		alternateTenant     = "b"
		query               = `sum(rate({foo="bar"}[1]))`
		defaultSplit        = time.Hour
		ingesterSplit       = 90 * time.Minute
		ingesterQueryWindow = defaultSplit * 3
	)

	step := (15 * time.Second).Milliseconds()

	l := fakeLimits{
		splitDuration:         map[string]time.Duration{defaultTenant: defaultSplit, alternateTenant: defaultSplit},
		ingesterSplitDuration: map[string]time.Duration{defaultTenant: ingesterSplit},
	}

	cases := []struct {
		name, tenantID string
		start, end     time.Time
		expectedSplit  time.Duration
		iqo            util.IngesterQueryOptions
	}{
		{
			name:          "outside ingester query window",
			tenantID:      defaultTenant,
			start:         time.Now().Add(-6 * time.Hour),
			end:           time.Now().Add(-5 * time.Hour),
			expectedSplit: defaultSplit,
			iqo: ingesterQueryOpts{
				queryIngestersWithin: ingesterQueryWindow,
				queryStoreOnly:       false,
			},
		},
		{
			name:          "within ingester query window",
			tenantID:      defaultTenant,
			start:         time.Now().Add(-6 * time.Hour),
			end:           time.Now().Add(-ingesterQueryWindow / 2),
			expectedSplit: ingesterSplit,
			iqo: ingesterQueryOpts{
				queryIngestersWithin: ingesterQueryWindow,
				queryStoreOnly:       false,
			},
		},
		{
			name:          "within ingester query window, but query store only",
			tenantID:      defaultTenant,
			start:         time.Now().Add(-6 * time.Hour),
			end:           time.Now().Add(-ingesterQueryWindow / 2),
			expectedSplit: defaultSplit,
			iqo: ingesterQueryOpts{
				queryIngestersWithin: ingesterQueryWindow,
				queryStoreOnly:       true,
			},
		},
		{
			name:          "within ingester query window, but no ingester split duration configured",
			tenantID:      alternateTenant,
			start:         time.Now().Add(-6 * time.Hour),
			end:           time.Now().Add(-ingesterQueryWindow / 2),
			expectedSplit: defaultSplit,
			iqo: ingesterQueryOpts{
				queryIngestersWithin: ingesterQueryWindow,
				queryStoreOnly:       false,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keyGen := cacheKeyLimits{l, nil, tc.iqo}

			r := &LokiRequest{
				Query:   query,
				StartTs: tc.start,
				EndTs:   tc.end,
				Step:    step,
			}

			// we use regex here because cache key always refers to the current time to get the ingester query window,
			// and therefore we can't know the current interval apriori without duplicating the logic
			pattern := regexp.MustCompile(fmt.Sprintf(`%s:%s:%d:(\d+):%d`, tc.tenantID, regexp.QuoteMeta(query), step, tc.expectedSplit))
			require.Regexp(t, pattern, keyGen.GenerateCacheKey(context.Background(), tc.tenantID, r))
		})
	}
}

func Test_seriesLimiter(t *testing.T) {
	cfg := testConfig
	cfg.CacheResults = false
	cfg.CacheIndexStatsResults = false
	// split in 7 with 2 in // max.
	l := WithSplitByLimits(fakeLimits{maxSeries: 1, maxQueryParallelism: 2}, time.Hour)
	tpw, stopper, err := NewMiddleware(cfg, testEngineOpts, nil, util_log.Logger, l, config.SchemaConfig{
		Configs: testSchemas,
	}, nil, false, nil, constants.Loki)
	if stopper != nil {
		defer stopper.Stop()
	}
	require.NoError(t, err)

	lreq := &LokiRequest{
		Query:     `rate({app="foo"} |= "foo"[1m])`,
		Limit:     1000,
		Step:      30000, // 30sec
		StartTs:   testTime.Add(-6 * time.Hour),
		EndTs:     testTime,
		Direction: logproto.FORWARD,
		Path:      "/query_range",
		Plan:      testutil.MustPlan(`rate({app="foo"} |= "foo"[1m])`),
	}

	ctx := user.InjectOrgID(context.Background(), "1")

	count, h := promqlResult(matrix)
	_, err = tpw.Wrap(h).Do(ctx, lreq)
	require.NoError(t, err)
	require.Equal(t, 7, *count)

	// 2 series should not be allowed.
	c := new(int)
	m := &sync.Mutex{}
	h = queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		m.Lock()
		defer m.Unlock()
		defer func() {
			*c++
		}()
		// first time returns  a single series
		if *c == 0 {
			params, err := ParamsFromRequest(req)
			if err != nil {
				return nil, err
			}
			return ResultToResponse(logqlmodel.Result{Data: matrix}, params)
		}
		// second time returns a different series.
		m := promql.Matrix{
			{
				Floats: []promql.FPoint{
					{
						T: toMs(testTime.Add(-4 * time.Hour)),
						F: 0.013333333333333334,
					},
				},
				Metric: labels.FromStrings(
					"filename", `/var/hostlog/apport.log`,
					"job", "anotherjob",
				),
			},
		}
		params, err := ParamsFromRequest(req)
		if err != nil {
			return nil, err
		}
		return ResultToResponse(logqlmodel.Result{Data: m}, params)
	})

	_, err = tpw.Wrap(h).Do(ctx, lreq)
	require.Error(t, err)
	require.LessOrEqual(t, *c, 4)
}

func Test_seriesLimiterDrilldown(t *testing.T) {
	// Test the drilldown scenario directly using the series limiter middleware
	middleware := newSeriesLimiter(1) // limit to 1 series

	// Create context with drilldown request headers
	tenantCtx := user.InjectOrgID(context.Background(), "1")
	ctx := httpreq.InjectQueryTags(tenantCtx, "Source="+constants.LogsDrilldownAppName)

	// Create metadata context to capture warnings
	md, ctx := metadata.NewContext(ctx)

	callCount := 0
	// Create a handler that returns 1 series on first call, then 1 more series on second call
	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		var result []queryrangebase.SampleStream

		if callCount == 0 {
			// First call: return 1 series
			result = []queryrangebase.SampleStream{
				{
					Labels: []logproto.LabelAdapter{
						{Name: "filename", Value: "/var/hostlog/app.log"},
						{Name: "job", Value: "firstjob"},
					},
					Samples: []logproto.LegacySample{{Value: 0.013333333333333334}},
				},
			}
		} else {
			// Second call: return 1 different series (this should trigger the drilldown logic)
			result = []queryrangebase.SampleStream{
				{
					Labels: []logproto.LabelAdapter{
						{Name: "filename", Value: "/var/hostlog/apport.log"},
						{Name: "job", Value: "anotherjob"},
					},
					Samples: []logproto.LegacySample{{Value: 0.026666666666666668}},
				},
			}
		}
		callCount++

		return &LokiPromResponse{
			Response: &queryrangebase.PrometheusResponse{
				Data: queryrangebase.PrometheusData{
					ResultType: "matrix",
					Result:     result,
				},
			},
		}, nil
	})

	wrappedHandler := middleware.Wrap(h)

	// First call - should succeed and add 1 series to the limiter
	resp1, err := wrappedHandler.Do(ctx, &LokiRequest{})
	require.NoError(t, err)
	require.NotNil(t, resp1)

	// Should have no warnings yet
	require.Len(t, md.Warnings(), 0)

	// Second call - should trigger drilldown logic and return with warning
	resp2, err := wrappedHandler.Do(ctx, &LokiRequest{})
	require.NoError(t, err)
	require.NotNil(t, resp2)

	// Verify that a warning was added about partial results
	warnings := md.Warnings()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "maximum number of series (1) reached for a single query; returning partial results")

	// The second response should be the original response since drilldown returns early
	lokiResp, ok := resp2.(*LokiPromResponse)
	require.True(t, ok)
	require.Len(t, lokiResp.Response.Data.Result, 1)

	// A request without the drilldown header should produce an error
	_, err = wrappedHandler.Do(tenantCtx, &LokiRequest{})
	require.Error(t, err)
}

func Test_MaxQueryParallelism(t *testing.T) {
	maxQueryParallelism := 2

	var count atomic.Int32
	var maxVal atomic.Int32
	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		cur := count.Inc()
		if cur > maxVal.Load() {
			maxVal.Store(cur)
		}
		defer count.Dec()
		// simulate some work
		time.Sleep(20 * time.Millisecond)
		return queryrangebase.NewEmptyPrometheusResponse(model.ValMatrix), nil
	})
	ctx := user.InjectOrgID(context.Background(), "foo")

	_, _ = NewLimitedRoundTripper(h, fakeLimits{maxQueryParallelism: maxQueryParallelism},
		testSchemas,
		queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return queryrangebase.HandlerFunc(func(c context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
				var wg sync.WaitGroup
				for i := 0; i < 10; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, _ = next.Do(c, &LokiRequest{})
					}()
				}
				wg.Wait()
				return nil, nil
			})
		}),
	).Do(ctx, &LokiRequest{})
	maxFound := int(maxVal.Load())
	require.LessOrEqual(t, maxFound, maxQueryParallelism, "max query parallelism: ", maxFound, " went over the configured one:", maxQueryParallelism)
}

func Test_MaxQueryParallelismLateScheduling(t *testing.T) {
	maxQueryParallelism := 2

	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		// simulate some work
		time.Sleep(20 * time.Millisecond)
		return queryrangebase.NewEmptyPrometheusResponse(model.ValMatrix), nil
	})
	ctx := user.InjectOrgID(context.Background(), "foo")

	_, err := NewLimitedRoundTripper(h, fakeLimits{maxQueryParallelism: maxQueryParallelism},
		testSchemas,
		queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return queryrangebase.HandlerFunc(func(c context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				for i := 0; i < 10; i++ {
					go func() {
						_, _ = next.Do(c, r)
					}()
				}
				return nil, nil
			})
		}),
	).Do(ctx, &LokiRequest{})

	require.NoError(t, err)
}

func Test_MaxQueryParallelismDisable(t *testing.T) {
	maxQueryParallelism := 0

	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		// simulate some work
		time.Sleep(20 * time.Millisecond)
		return queryrangebase.NewEmptyPrometheusResponse(model.ValMatrix), nil
	})
	ctx := user.InjectOrgID(context.Background(), "foo")

	_, err := NewLimitedRoundTripper(h, fakeLimits{maxQueryParallelism: maxQueryParallelism},
		testSchemas,
		queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return queryrangebase.HandlerFunc(func(c context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
				for i := 0; i < 10; i++ {
					go func() {
						_, _ = next.Do(c, &LokiRequest{})
					}()
				}
				return nil, nil
			})
		}),
	).Do(ctx, &LokiRequest{})
	require.Error(t, err)
}

// requireSentinelClassification asserts the contract every in-process rejection
// keeps: the sentinel survives to the classifier, and wrapping it in changed
// neither the status nor the message the client is served.
func requireSentinelClassification(t *testing.T, err error, sentinel error, wantCategory, wantReason string, wantStatus int, wantMessage string) {
	t.Helper()

	require.ErrorIs(t, err, sentinel)

	category, reason := server.ClassifyFailure(err)
	require.Equal(t, wantCategory, category)
	require.Equal(t, wantReason, reason)

	status, clientErr := server.ClientHTTPStatusAndError(err)
	require.Equal(t, wantStatus, status)
	require.Equal(t, wantMessage, clientErr.Error())
}

// Test_MaxQueryParallelismDisableClassification pins the classification of the
// 429 the frontend returns when a tenant has no query parallelism left.
func Test_MaxQueryParallelismDisableClassification(t *testing.T) {
	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return queryrangebase.NewEmptyPrometheusResponse(model.ValMatrix), nil
	})
	// The queryData value statsHTTPMiddleware installs marks this as a real user
	// query, which is what makes the failed-query usage line eligible.
	data := &queryData{}
	ctx := user.InjectOrgID(context.WithValue(context.Background(), ctxKey, data), "foo")

	lines := captureFailedQueryUsage(t)
	countBefore := failedQueryUsageCount(t, server.FailureThrottled)

	query := `{app="foo"} |= "bar"`
	_, err := NewLimitedRoundTripper(h, fakeLimits{maxQueryParallelism: 0},
		testSchemas,
		queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return next
		}),
	).Do(ctx, &LokiRequest{Query: query, StartTs: testTime.Add(-time.Hour), EndTs: testTime})
	require.Error(t, err)

	requireSentinelClassification(t, err, logqlerr.ErrMaxQueryParallelism,
		server.FailureThrottled, "max_query_parallelism",
		http.StatusTooManyRequests, "querying is disabled, please contact your Loki operator")

	// Rejected before the wrapped middleware chain runs, but still reported.
	line := lines.only(t)
	requireFailedQueryUsageShape(t, line)
	require.Equal(t, query, line["query"])
	require.Equal(t, fmt.Sprint(util.HashedQuery(query)), line["query_hash"])
	require.Equal(t, logql.QueryTypeFilter, line["query_type"])
	require.Equal(t, string(logql.RangeType), line["range_type"])
	require.Equal(t, time.Hour.String(), line["length"])
	require.Equal(t, "429", line["status"])
	require.Equal(t, "0B", line["total_bytes"])
	require.Equal(t, server.FailureThrottled, line["failure_category"])
	require.Equal(t, "max_query_parallelism", line["failure_reason"])
	require.Equal(t, "foo", line["org_id"])
	require.Equal(t, countBefore+1, failedQueryUsageCount(t, server.FailureThrottled))
	require.False(t, data.recorded)
}

// Test_MaxQueryParallelismNoUsageLineForMetadataQuery pins the type gate on the
// pre-chain path: series queries also go through NewLimitedRoundTripper, but
// they carry no query usage bytes, so they get no line.
func Test_MaxQueryParallelismNoUsageLineForMetadataQuery(t *testing.T) {
	h := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return queryrangebase.NewEmptyPrometheusResponse(model.ValMatrix), nil
	})
	ctx := user.InjectOrgID(context.WithValue(context.Background(), ctxKey, &queryData{}), "foo")

	lines := captureFailedQueryUsage(t)
	countBefore := failedQueryUsageCount(t, server.FailureThrottled)

	_, err := NewLimitedRoundTripper(h, fakeLimits{maxQueryParallelism: 0},
		testSchemas,
		queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
			return next
		}),
	).Do(ctx, &LokiSeriesRequest{Match: []string{`{app="foo"}`}, StartTs: testTime.Add(-time.Hour), EndTs: testTime})

	requireSentinelClassification(t, err, logqlerr.ErrMaxQueryParallelism,
		server.FailureThrottled, "max_query_parallelism",
		http.StatusTooManyRequests, "querying is disabled, please contact your Loki operator")
	require.Empty(t, lines.all())
	require.Equal(t, countBefore, failedQueryUsageCount(t, server.FailureThrottled))
}

// Test_MaxQueryLengthClassification drives the real limitsMiddleware, where
// max_query_length is enforced, and pins the classification of its rejection.
func Test_MaxQueryLengthClassification(t *testing.T) {
	called := false
	h := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		called = true
		return nil, nil
	})

	ctx := user.InjectOrgID(context.Background(), "1")
	_, err := NewLimitsMiddleware(fakeLimits{maxQueryLength: 24 * time.Hour}).Wrap(h).Do(ctx, &LokiRequest{
		Query:   `{app="foo"}`,
		StartTs: testTime.Add(-48 * time.Hour),
		EndTs:   testTime,
		Path:    "/loki/api/v1/query_range",
	})
	require.Error(t, err)
	require.False(t, called)

	requireSentinelClassification(t, err, logqlerr.ErrMaxQueryLength,
		server.FailureLimit, "max_query_length",
		http.StatusBadRequest, "the query time range exceeds the limit (query length: 48h0m0s, limit: 1d)")
}

func Test_MaxQueryLookBack(t *testing.T) {
	tpw, stopper, err := NewMiddleware(testConfig, testEngineOpts, nil, util_log.Logger, fakeLimits{
		maxQueryLookback:    1 * time.Hour,
		maxQueryParallelism: 1,
	}, config.SchemaConfig{
		Configs: testSchemas,
	}, nil, false, nil, constants.Loki)
	if stopper != nil {
		defer stopper.Stop()
	}
	require.NoError(t, err)

	lreq := &LokiRequest{
		Query:     `{app="foo"} |= "foo"`,
		Limit:     10000,
		StartTs:   testTime.Add(-6 * time.Hour),
		EndTs:     testTime,
		Direction: logproto.FORWARD,
		Path:      "/loki/api/v1/query_range",
		Plan:      testutil.MustPlan(`{app="foo"} |= "foo"`),
	}

	ctx := user.InjectOrgID(context.Background(), "1")

	called := false
	h := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		called = true
		return nil, nil
	})

	resp, err := tpw.Wrap(h).Do(ctx, lreq)
	require.NoError(t, err)
	require.False(t, called)
	require.Equal(t, resp.(*LokiResponse).Status, "success")
}

func Test_MaxQueryLookBack_Types(t *testing.T) {
	m := NewLimitsMiddleware(fakeLimits{
		maxQueryLookback:    1 * time.Hour,
		maxQueryParallelism: 1,
	})

	now := time.Now()
	type tcase struct {
		request          queryrangebase.Request
		expectedResponse queryrangebase.Response
	}
	cases := []tcase{
		{
			request: &logproto.IndexStatsRequest{
				From:    model.Time(now.UnixMilli()),
				Through: model.Time(now.Add(-90 * time.Minute).UnixMilli()),
			},
			expectedResponse: &IndexStatsResponse{},
		},
		{
			request: &logproto.VolumeRequest{
				From:    model.Time(now.UnixMilli()),
				Through: model.Time(now.Add(-90 * time.Minute).UnixMilli()),
			},
			expectedResponse: &VolumeResponse{},
		},
	}

	ctx := user.InjectOrgID(context.Background(), "1")

	h := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		return nil, nil
	})

	for _, tcase := range cases {
		resp, err := m.Wrap(h).Do(ctx, tcase.request)
		require.NoError(t, err)

		require.Equal(t, reflect.TypeOf(tcase.expectedResponse), reflect.TypeOf(resp))
	}
}

func Test_GenerateCacheKey_NoDivideZero(t *testing.T) {
	l := cacheKeyLimits{WithSplitByLimits(nil, 0), nil, nil}
	start := time.Now()
	r := &LokiRequest{
		Query:   "qry",
		StartTs: start,
		Step:    int64(time.Minute / time.Millisecond),
	}

	require.Equal(
		t,
		fmt.Sprintf("foo:qry:%d:0:0", r.GetStep()),
		l.GenerateCacheKey(context.Background(), "foo", r),
	)
}

func Test_WeightedParallelism(t *testing.T) {
	limits := &fakeLimits{
		tsdbMaxQueryParallelism: 2048,
		maxQueryParallelism:     10,
	}

	for _, cfgs := range []struct {
		desc    string
		periods string
	}{
		{
			desc: "end configs",
			periods: `
- from: "2022-01-01"
  store: boltdb-shipper
  object_store: gcs
  schema: v12
- from: "2022-01-02"
  store: tsdb
  object_store: gcs
  schema: v12
`,
		},
		{
			// Add another test that wraps the tested period configs with other unused configs
			// to ensure we bounds-test properly
			desc: "middle configs",
			periods: `
- from: "2021-01-01"
  store: boltdb-shipper
  object_store: gcs
  schema: v12
- from: "2022-01-01"
  store: boltdb-shipper
  object_store: gcs
  schema: v12
- from: "2022-01-02"
  store: tsdb
  object_store: gcs
  schema: v12
- from: "2023-01-02"
  store: tsdb
  object_store: gcs
  schema: v12
`,
		},
	} {
		var confs []config.PeriodConfig
		require.Nil(t, yaml.Unmarshal([]byte(cfgs.periods), &confs))
		parsed, err := time.Parse("2006-01-02", "2022-01-02")
		borderTime := model.TimeFromUnix(parsed.Unix())
		require.Nil(t, err)

		for _, tc := range []struct {
			desc       string
			start, end model.Time
			exp        int
		}{
			{
				desc:  "50% each",
				start: borderTime.Add(-time.Hour),
				end:   borderTime.Add(time.Hour),
				exp:   1029,
			},
			{
				desc:  "75/25 split",
				start: borderTime.Add(-3 * time.Hour),
				end:   borderTime.Add(time.Hour),
				exp:   519,
			},
			{
				desc:  "start==end",
				start: borderTime.Add(time.Hour),
				end:   borderTime.Add(time.Hour),
				exp:   2048,
			},
			{
				desc:  "huge range to make sure we don't int overflow in the calculations.",
				start: borderTime,
				end:   borderTime.Add(24 * time.Hour * 365 * 20),
				exp:   2048,
			},
		} {
			t.Run(cfgs.desc+tc.desc, func(t *testing.T) {
				require.Equal(t, tc.exp, WeightedParallelism(context.Background(), confs, "fake", limits, tc.start, tc.end))
			})
		}
	}
}

func Test_WeightedParallelism_DivideByZeroError(t *testing.T) {
	t.Run("query end before start", func(t *testing.T) {
		parsed, err := time.Parse("2006-01-02", "2022-01-02")
		require.NoError(t, err)
		borderTime := model.TimeFromUnix(parsed.Unix())

		confs := []config.PeriodConfig{
			{
				From: config.DayTime{
					Time: borderTime.Add(-1 * time.Hour),
				},
				IndexType: types.IndexTypeTSDB,
			},
		}

		result := WeightedParallelism(context.Background(), confs, "fake", &fakeLimits{tsdbMaxQueryParallelism: 50}, borderTime, borderTime.Add(-1*time.Hour))
		require.Equal(t, 1, result)
	})

	t.Run("negative start and end time", func(t *testing.T) {
		parsed, err := time.Parse("2006-01-02", "2022-01-02")
		require.NoError(t, err)
		borderTime := model.TimeFromUnix(parsed.Unix())

		confs := []config.PeriodConfig{
			{
				From: config.DayTime{
					Time: borderTime.Add(-1 * time.Hour),
				},
				IndexType: types.IndexTypeTSDB,
			},
		}

		result := WeightedParallelism(context.Background(), confs, "fake", &fakeLimits{maxQueryParallelism: 50}, -100, -50)
		require.Equal(t, 1, result)
	})

	t.Run("query start and end time before config start", func(t *testing.T) {
		parsed, err := time.Parse("2006-01-02", "2022-01-02")
		require.NoError(t, err)
		borderTime := model.TimeFromUnix(parsed.Unix())

		confs := []config.PeriodConfig{
			{
				From: config.DayTime{
					Time: borderTime.Add(-1 * time.Hour),
				},
				IndexType: types.IndexTypeTSDB,
			},
		}

		result := WeightedParallelism(context.Background(), confs, "fake", &fakeLimits{maxQueryParallelism: 50}, confs[0].From.Add(-24*time.Hour), confs[0].From.Add(-12*time.Hour))
		require.Equal(t, 1, result)
	})
}

func Test_MaxQuerySize(t *testing.T) {
	const statsBytes = 1000

	for _, tc := range []struct {
		desc       string
		query      string
		queryRange time.Duration
		queryStart time.Time
		queryEnd   time.Time
		limits     Limits

		shouldErr                bool
		expectedQueryStatsHits   int
		expectedQuerierStatsHits int
	}{
		{
			desc:       "Unlimited",
			query:      `{app="foo"} |= "foo"`,
			queryStart: testTime.Add(-48 * time.Hour),
			queryEnd:   testTime,
			limits: fakeLimits{
				maxQueryBytesRead:   0,
				maxQuerierBytesRead: 0,
			},

			shouldErr:                false,
			expectedQueryStatsHits:   0,
			expectedQuerierStatsHits: 0,
		},
		{
			desc:       "1 hour range",
			query:      `{app="foo"} |= "foo"`,
			queryStart: testTime.Add(-1 * time.Hour),
			queryEnd:   testTime,
			limits: fakeLimits{
				maxQueryBytesRead:   statsBytes,
				maxQuerierBytesRead: statsBytes,
			},

			shouldErr: false,
			// [testTime-1h, testTime)
			expectedQueryStatsHits:   1,
			expectedQuerierStatsHits: 1,
		},
		{
			desc:       "Query size too big",
			query:      `{app="foo"} |= "foo"`,
			queryStart: testTime.Add(-1 * time.Hour),
			queryEnd:   testTime,
			limits: fakeLimits{
				maxQueryBytesRead:   statsBytes - 1,
				maxQuerierBytesRead: statsBytes,
			},

			shouldErr:                true,
			expectedQueryStatsHits:   1,
			expectedQuerierStatsHits: 0,
		},
		{
			desc:       "Querier size too big",
			query:      `{app="foo"} |= "foo"`,
			queryStart: testTime.Add(-1 * time.Hour),
			queryEnd:   testTime,
			limits: fakeLimits{
				maxQueryBytesRead:   statsBytes,
				maxQuerierBytesRead: statsBytes - 1,
			},

			shouldErr:                true,
			expectedQueryStatsHits:   1,
			expectedQuerierStatsHits: 1,
		},
		{
			desc:       "Multi-matchers with offset",
			query:      `sum_over_time ({app="foo"} |= "foo" | unwrap foo [5m] ) / sum_over_time ({app="bar"} |= "bar" | unwrap bar [5m] offset 1h)`,
			queryStart: testTime.Add(-1 * time.Hour),
			queryEnd:   testTime,
			limits: fakeLimits{
				maxQueryBytesRead:   statsBytes,
				maxQuerierBytesRead: statsBytes,
			},

			shouldErr: false,
			// *2 since we have two matcher groups
			expectedQueryStatsHits:   1 * 2,
			expectedQuerierStatsHits: 1 * 2,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			queryStatsHits, queryStatsHandler := indexStatsResult(logproto.IndexStatsResponse{Bytes: uint64(statsBytes / max(tc.expectedQueryStatsHits, 1))})

			querierStatsHits, querierStatsHandler := indexStatsResult(logproto.IndexStatsResponse{Bytes: uint64(statsBytes / max(tc.expectedQuerierStatsHits, 1))})

			_, promHandler := promqlResult(matrix)

			lokiReq := &LokiRequest{
				Query:     tc.query,
				Limit:     1000,
				StartTs:   tc.queryStart,
				EndTs:     tc.queryEnd,
				Direction: logproto.FORWARD,
				Path:      "/query_range",
				Plan:      testutil.MustPlan(tc.query),
			}

			ctx := user.InjectOrgID(context.Background(), "foo")

			middlewares := []queryrangebase.Middleware{
				NewQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, tc.limits, queryStatsHandler),
				NewQuerierSizeLimiterMiddleware(testEngineOpts, util_log.Logger, tc.limits, querierStatsHandler),
			}

			_, err := queryrangebase.MergeMiddlewares(middlewares...).Wrap(promHandler).Do(ctx, lokiReq)

			if tc.shouldErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, tc.expectedQueryStatsHits, *queryStatsHits)
			require.Equal(t, tc.expectedQuerierStatsHits, *querierStatsHits)
		})
	}

	const bytesPerHour = 1000

	// bytesIn returns the bytes stored in a time range at a constant rate of bytesPerHour.
	bytesIn := func(from, through time.Time) uint64 {
		return uint64(through.Sub(from) * bytesPerHour / time.Hour)
	}

	// splitQuery is a metric range query with a 14s step that the size limiter checks
	// before the split middleware splits it. It is 1h long unless length is set. The
	// configured split interval is 30m, and a longer range vector makes the split interval
	// as long as the range vector.
	type splitQuery struct {
		query            string
		start            time.Time
		length           time.Duration
		limit            int
		iqo              util.IngesterQueryOptions
		ingesterSplit    time.Duration
		limitsContext    *querylimits.Context
		maxQueryLookback time.Duration
	}

	// runSplitQuery runs q through the size limiter and the split middleware. It returns the
	// bytes that the splits read. The index stats go through limitsMiddleware, so they do not
	// cover data before the lookback start. Each split reads its own time range, shifted back
	// by the offset of each matcher group, plus the range vector interval before it. Like a
	// querier, a split does not read data before the lookback start.
	runSplitQuery := func(q splitQuery) (uint64, error) {
		limits := fakeLimits{
			maxQueryBytesRead:     q.limit,
			maxQueryParallelism:   1,
			maxQueryLength:        30 * 24 * time.Hour,
			maxQueryLookback:      q.maxQueryLookback,
			splitDuration:         map[string]time.Duration{"foo": 30 * time.Minute},
			ingesterSplitDuration: map[string]time.Duration{"foo": q.ingesterSplit},
		}

		statsHandler := NewLimitsMiddleware(limits).Wrap(queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
			return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{
				Bytes: bytesIn(req.GetStart(), req.GetEnd()),
			}}, nil
		}))

		bytesRead := atomic.NewUint64(0)
		splitHandler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
			groups, err := syntax.MatcherGroups(syntax.MustParseExpr(req.GetQuery()))
			if err != nil {
				return nil, err
			}
			for _, grp := range groups {
				windowStart := req.GetStart().Add(-grp.Interval - grp.Offset)
				if q.maxQueryLookback > 0 {
					if lookbackStart := time.Now().Add(-q.maxQueryLookback); windowStart.Before(lookbackStart) {
						windowStart = lookbackStart
					}
				}
				bytesRead.Add(bytesIn(windowStart, req.GetEnd().Add(-grp.Offset)))
			}

			params, err := ParamsFromRequest(req)
			if err != nil {
				return nil, err
			}
			return ResultToResponse(logqlmodel.Result{Data: promql.Matrix{}}, params)
		})

		splitter := newMetricQuerySplitter(Config{}, limits, q.iqo)
		handler := queryrangebase.MergeMiddlewares(
			newSplitQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, splitter, statsHandler),
			SplitByIntervalMiddleware(testSchemas, limits, DefaultCodec, splitter, nilMetrics),
		).Wrap(splitHandler)

		length := q.length
		if length == 0 {
			length = time.Hour
		}

		ctx := user.InjectOrgID(context.Background(), "foo")
		if q.limitsContext != nil {
			ctx = querylimits.InjectQueryLimitsContextIntoContext(ctx, *q.limitsContext)
		}
		_, err := handler.Do(ctx, &LokiRequest{
			Query:     q.query,
			StartTs:   q.start,
			EndTs:     q.start.Add(length),
			Step:      (14 * time.Second).Milliseconds(),
			Direction: logproto.BACKWARD,
			Path:      "/query_range",
			Plan:      testutil.MustPlan(q.query),
		})
		return bytesRead.Load(), err
	}

	// requireLimitAtBytesRead checks that the size limiter rejects q with a limit 1% below the
	// bytes that the splits of q read, and accepts q with a limit 1% above them. It returns
	// the bytes that the splits read.
	requireLimitAtBytesRead := func(t *testing.T, q splitQuery) uint64 {
		q.limit = 0
		bytesRead, err := runSplitQuery(q)
		require.NoError(t, err)

		q.limit = int(bytesRead * 99 / 100)
		_, err = runSplitQuery(q)
		require.ErrorIs(t, err, logqlerr.ErrMaxQueryBytesRead)

		q.limit = int(bytesRead * 101 / 100)
		_, err = runSplitQuery(q)
		require.NoError(t, err)

		return bytesRead
	}

	storeStart := time.Date(2026, 10, 9, 16, 40, 0, 0, time.UTC)

	t.Run("rejects a split metric query below the bytes that its splits read again", func(t *testing.T) {
		bytesRead := requireLimitAtBytesRead(t, splitQuery{
			query: `sum by (env) (count_over_time({dataset="production"} |= "needle" [1h]))`,
			start: storeStart,
		})
		require.Greater(t, bytesRead, uint64(2*bytesPerHour))
	})

	t.Run("counts the re-reads of each matcher group with its own range interval and offset", func(t *testing.T) {
		requireLimitAtBytesRead(t, splitQuery{
			query: `sum(count_over_time({app="foo"} |= "needle" [1h])) / sum(count_over_time({app="bar"} |= "needle" [5m] offset 30m))`,
			start: storeStart,
		})
	})

	t.Run("counts the re-reads of ingester splits that the range interval does not widen", func(t *testing.T) {
		bytesRead := requireLimitAtBytesRead(t, splitQuery{
			query:         `sum by (env) (count_over_time({dataset="production"} |= "needle" [1h]))`,
			start:         time.Now().UTC().Truncate(time.Minute).Add(-time.Hour),
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
			ingesterSplit: 15 * time.Minute,
		})
		require.Greater(t, bytesRead, uint64(4*bytesPerHour))
	})

	t.Run("counts the reads of a split metric query whose range vector reaches before the lookback start", func(t *testing.T) {
		start := time.Now().UTC().Truncate(6 * time.Hour).Add(-24 * time.Hour)
		requireLimitAtBytesRead(t, splitQuery{
			query:            `sum by (env) (count_over_time({dataset="production"} |= "needle" [6h]))`,
			start:            start,
			length:           24 * time.Hour,
			maxQueryLookback: time.Since(start) + 3*time.Hour,
		})
	})

	t.Run("checks the query limits context with the data that its splits read again", func(t *testing.T) {
		const query = `sum by (env) (count_over_time({dataset="production"} |= "needle" [6h]))`
		day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
		piece := splitQuery{
			query:  query,
			start:  day,
			length: 24 * time.Hour,
			limitsContext: &querylimits.Context{
				Expr: query,
				From: day,
				To:   day.Add(48 * time.Hour),
			},
		}

		piece.limit = 70 * bytesPerHour
		_, err := runSplitQuery(piece)
		require.ErrorIs(t, err, logqlerr.ErrMaxQueryBytesRead)

		piece.limit = 110 * bytesPerHour
		_, err = runSplitQuery(piece)
		require.NoError(t, err)
	})

	t.Run("does not split a query limits context whose index stats lookup fails", func(t *testing.T) {
		const query = `sum(count_over_time({app="foo"} |= "needle" [5m]))`
		limits := fakeLimits{maxQueryBytesRead: 1000, maxQueryLength: time.Hour}
		_, statsResult := indexStatsResult(logproto.IndexStatsResponse{Bytes: 10})
		statsHandler := NewLimitsMiddleware(limits).Wrap(statsResult)
		splitter := newRecordingSplitter()
		_, promHandler := promqlResult(matrix)

		handler := newSplitQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, splitter, statsHandler).Wrap(promHandler)

		ctx := querylimits.InjectQueryLimitsContextIntoContext(user.InjectOrgID(context.Background(), "foo"), querylimits.Context{
			Expr: query,
			From: testTime.Add(-25 * 365 * 24 * time.Hour),
			To:   testTime,
		})
		_, err := handler.Do(ctx, &LokiRequest{
			Query:     query,
			StartTs:   testTime.Add(-30 * time.Minute),
			EndTs:     testTime,
			Step:      (time.Minute).Milliseconds(),
			Direction: logproto.FORWARD,
			Path:      "/query_range",
			Plan:      testutil.MustPlan(query),
		})
		require.NoError(t, err)
		require.Empty(t, *splitter.requests)
	})

	// runWithLimitsContext runs a 30m metric query that ends now through the split size
	// limiter, with a query limits context. The index stats go through limitsMiddleware, so
	// they apply max_query_lookback and max_query_length. It returns the requests that the
	// splitter got.
	runWithLimitsContext := func(t *testing.T, limits fakeLimits, limitsCtx querylimits.Context) []queryrangebase.Request {
		const query = `sum(count_over_time({app="foo"} |= "needle" [5m]))`
		_, statsResult := indexStatsResult(logproto.IndexStatsResponse{Bytes: 10})
		statsHandler := NewLimitsMiddleware(limits).Wrap(statsResult)
		splitter := newRecordingSplitter()
		_, promHandler := promqlResult(matrix)

		handler := newSplitQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, splitter, statsHandler).Wrap(promHandler)

		limitsCtx.Expr = query
		now := time.Now().UTC()
		ctx := querylimits.InjectQueryLimitsContextIntoContext(user.InjectOrgID(context.Background(), "foo"), limitsCtx)
		_, err := handler.Do(ctx, &LokiRequest{
			Query:     query,
			StartTs:   now.Add(-30 * time.Minute),
			EndTs:     now,
			Step:      (time.Minute).Milliseconds(),
			Direction: logproto.FORWARD,
			Path:      "/query_range",
			Plan:      testutil.MustPlan(query),
		})
		require.NoError(t, err)
		return *splitter.requests
	}

	t.Run("splits the query limits context only inside the max query lookback", func(t *testing.T) {
		limits := fakeLimits{maxQueryBytesRead: 1 << 30, maxQueryLookback: 24 * time.Hour, maxQueryLength: 48 * time.Hour}
		now := time.Now().UTC()

		requests := runWithLimitsContext(t, limits, querylimits.Context{
			From: now.Add(-25 * 365 * 24 * time.Hour),
			To:   now,
		})
		require.Len(t, requests, 2)
		require.False(t, requests[0].GetStart().Before(now.Add(-24*time.Hour)))
	})

	t.Run("does not count a query limits context that ends before the max query lookback", func(t *testing.T) {
		limits := fakeLimits{maxQueryBytesRead: 1 << 30, maxQueryLookback: 24 * time.Hour, maxQueryLength: 48 * time.Hour}
		now := time.Now().UTC()

		requests := runWithLimitsContext(t, limits, querylimits.Context{
			From: now.Add(-72 * time.Hour),
			To:   now.Add(-48 * time.Hour),
		})
		require.Len(t, requests, 1)
		require.Equal(t, `sum(count_over_time({app="foo"} |= "needle" [5m]))`, requests[0].GetQuery())
		require.False(t, requests[0].GetStart().Before(now.Add(-time.Hour)))
	})
}

func Test_MaxQuerySize_RejectionLogsQuery(t *testing.T) {
	const query = `{app="foo"} |= "foo"`

	for _, tc := range []struct {
		desc         string
		orgID        string
		expectedUser string
	}{
		{desc: "single tenant", orgID: "foo", expectedUser: "foo"},
		{desc: "federated tenants", orgID: "foo|bar", expectedUser: "bar|foo"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			// Resolve more bytes than the limit allows so the query is rejected.
			_, statsHandler := indexStatsResult(logproto.IndexStatsResponse{Bytes: 1000})
			_, promHandler := promqlResult(matrix)

			var logBuf bytes.Buffer
			logger := log.NewLogfmtLogger(&logBuf)

			lokiReq := &LokiRequest{
				Query:     query,
				Limit:     1000,
				StartTs:   testTime.Add(-1 * time.Hour),
				EndTs:     testTime,
				Direction: logproto.FORWARD,
				Path:      "/query_range",
				Plan:      testutil.MustPlan(query),
			}

			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			mw := NewQuerySizeLimiterMiddleware(testEngineOpts, logger, fakeLimits{maxQueryBytesRead: 100}, statsHandler)
			_, err := mw.Wrap(promHandler).Do(ctx, lokiReq)
			require.Error(t, err)

			var rejectionLine string
			for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
				if strings.Contains(line, "Query exceeds limits") {
					rejectionLine = line
				}
			}
			require.NotEmpty(t, rejectionLine, "no rejection line logged")

			// The rejection must log the query, its hash, and the tenants so it can be correlated with the query.
			require.Contains(t, rejectionLine, "status=rejected")
			require.Contains(t, rejectionLine, fmt.Sprintf("query=%q", query))
			require.Contains(t, rejectionLine, fmt.Sprintf("query_hash=%d", util.HashedQuery(query)))
			require.Contains(t, rejectionLine, "user="+tc.expectedUser)
			require.Equal(t, 1, strings.Count(rejectionLine, "user="))
		})
	}
}

func Test_MaxQuerySize_WithQueryLimitsContext(t *testing.T) {
	// a sentinal query value to control when our mock stats handler returns context stats
	ctxSentinal := `{context="true"}`

	for _, tc := range []struct {
		desc              string
		query             string
		queryStart        time.Time
		queryEnd          time.Time
		queryBytes        uint64
		contextStart      time.Time
		contextEnd        time.Time
		contextBytes      uint64
		limit             int
		shouldErr         bool
		expectedStatsHits int
	}{
		{
			desc:              "No context, query under limit",
			query:             `{app="foo"} |= "foo"`,
			queryStart:        testTime.Add(-1 * time.Hour),
			queryEnd:          testTime,
			queryBytes:        500,
			limit:             1000,
			shouldErr:         false,
			expectedStatsHits: 1,
		},
		{
			desc:              "Context range larger, both under limit",
			query:             `{app="foo"} |= "foo"`,
			queryStart:        testTime.Add(-1 * time.Hour),
			queryEnd:          testTime,
			queryBytes:        200,
			contextStart:      testTime.Add(-24 * time.Hour),
			contextEnd:        testTime,
			contextBytes:      800,
			limit:             1000,
			shouldErr:         false,
			expectedStatsHits: 2,
		},
		{
			desc:              "Context range larger, context exceeds limit",
			query:             `{app="foo"} |= "foo"`,
			queryStart:        testTime.Add(-1 * time.Hour),
			queryEnd:          testTime,
			queryBytes:        200,
			contextStart:      testTime.Add(-24 * time.Hour),
			contextEnd:        testTime,
			contextBytes:      1200,
			limit:             1000,
			shouldErr:         true,
			expectedStatsHits: 2,
		},
		{
			desc:              "Query range larger, query exceeds limit",
			query:             `{app="foo"} |= "foo"`,
			queryStart:        testTime.Add(-24 * time.Hour),
			queryEnd:          testTime,
			queryBytes:        1200,
			contextStart:      testTime.Add(-1 * time.Hour),
			contextEnd:        testTime,
			contextBytes:      200,
			limit:             1000,
			shouldErr:         true,
			expectedStatsHits: 2,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			statsHits := atomic.NewInt32(0)

			statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
				statsHits.Inc()

				bytes := tc.queryBytes
				if req.GetQuery() == ctxSentinal {
					bytes = tc.contextBytes
				}

				return &IndexStatsResponse{
					Response: &logproto.IndexStatsResponse{
						Bytes: bytes,
					},
				}, nil
			})

			promHandler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
				return &LokiPromResponse{
					Response: &queryrangebase.PrometheusResponse{
						Status: "success",
					},
				}, nil
			})

			lokiReq := &LokiRequest{
				Query:     tc.query,
				StartTs:   tc.queryStart,
				EndTs:     tc.queryEnd,
				Direction: logproto.FORWARD,
				Path:      "/query_range",
				Plan:      testutil.MustPlan(tc.query),
			}

			ctx := user.InjectOrgID(context.Background(), "foo")

			if !tc.contextStart.IsZero() && !tc.contextEnd.IsZero() {
				ctx = querylimits.InjectQueryLimitsContextIntoContext(ctx, querylimits.Context{
					Expr: ctxSentinal, // a hack to make mocking the stats handler easier, irl this should be the same query as in the request
					From: tc.contextStart,
					To:   tc.contextEnd,
				})
			}

			middlewares := []queryrangebase.Middleware{
				NewQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, fakeLimits{
					maxQueryBytesRead: tc.limit,
				}, statsHandler),
			}

			_, err := queryrangebase.MergeMiddlewares(middlewares...).Wrap(promHandler).Do(ctx, lokiReq)

			if tc.shouldErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, tc.expectedStatsHits, int(statsHits.Load()))
		})
	}
}

func Test_MaxQuerySize_MaxLookBackPeriod(t *testing.T) {
	engineOpts := testEngineOpts
	engineOpts.MaxLookBackPeriod = 1 * time.Hour

	lim := fakeLimits{
		maxQueryBytesRead:   1 << 10,
		maxQuerierBytesRead: 1 << 10,
	}

	statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		// This is the actual check that we're testing.
		require.Equal(t, testTime.Add(-engineOpts.MaxLookBackPeriod).UnixMilli(), req.GetStart().UnixMilli())

		return &IndexStatsResponse{
			Response: &logproto.IndexStatsResponse{
				Bytes: 1 << 10,
			},
		}, nil
	})

	for _, tc := range []struct {
		desc       string
		middleware queryrangebase.Middleware
	}{
		{
			desc:       "QuerySizeLimiter",
			middleware: NewQuerySizeLimiterMiddleware(engineOpts, util_log.Logger, lim, statsHandler),
		},
		{
			desc:       "QuerierSizeLimiter",
			middleware: NewQuerierSizeLimiterMiddleware(engineOpts, util_log.Logger, lim, statsHandler),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			lokiReq := &LokiInstantRequest{
				Query:     `{cluster="dev-us-central-0"}`,
				Limit:     1000,
				TimeTs:    testTime,
				Direction: logproto.FORWARD,
				Path:      "/loki/api/v1/query",
			}

			handler := tc.middleware.Wrap(
				queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
					return &LokiResponse{}, nil
				}),
			)

			ctx := user.InjectOrgID(context.Background(), "foo")
			_, err := handler.Do(ctx, lokiReq)
			require.NoError(t, err)
		})
	}
}

func TestSplitBytesRead(t *testing.T) {
	from := time.Date(2026, 10, 9, 16, 40, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	twoSplits := []queryrangebase.Request{
		&LokiRequest{StartTs: from, EndTs: from.Add(20 * time.Minute)},
		&LokiRequest{StartTs: from.Add(20 * time.Minute), EndTs: to},
	}

	t.Run("returns the bytes unchanged when the request has one split", func(t *testing.T) {
		oneSplit := []queryrangebase.Request{&LokiRequest{StartTs: from, EndTs: to}}
		require.Equal(t, uint64(1000), splitBytesRead(1000, syntax.MatcherRange{Interval: time.Hour}, from, to, time.Time{}, oneSplit))
	})

	t.Run("returns the bytes unchanged when the matcher group has no range vector interval", func(t *testing.T) {
		require.Equal(t, uint64(1000), splitBytesRead(1000, syntax.MatcherRange{}, from, to, time.Time{}, twoSplits))
	})

	t.Run("returns the bytes unchanged when the request is not split", func(t *testing.T) {
		require.Equal(t, uint64(1000), splitBytesRead(1000, syntax.MatcherRange{Interval: time.Hour}, from, to, time.Time{}, nil))
	})

	t.Run("returns the bytes unchanged when the split windows do not overlap", func(t *testing.T) {
		gappedSplits := []queryrangebase.Request{
			&LokiRequest{StartTs: from, EndTs: from.Add(time.Minute)},
			&LokiRequest{StartTs: to.Add(-time.Minute), EndTs: to},
		}
		require.Equal(t, uint64(1000), splitBytesRead(1000, syntax.MatcherRange{Interval: time.Minute}, from, to, time.Time{}, gappedSplits))
	})

	t.Run("scales the bytes by the time that the overlapping split windows read", func(t *testing.T) {
		require.Equal(t, uint64(1500), splitBytesRead(1000, syntax.MatcherRange{Interval: time.Hour}, from, to, time.Time{}, twoSplits))
	})

	t.Run("clips the stats and the split windows at the lookback start", func(t *testing.T) {
		lookbackStart := from.Add(-40 * time.Minute)
		require.Equal(t, uint64(1600), splitBytesRead(1000, syntax.MatcherRange{Interval: time.Hour}, from, to, lookbackStart, twoSplits))
	})

	t.Run("applies the lookback start to the windows that the offset shifts back", func(t *testing.T) {
		lookbackStart := from.Add(-40 * time.Minute)
		grp := syntax.MatcherRange{Interval: time.Hour, Offset: 20 * time.Minute}
		require.Equal(t, uint64(1600), splitBytesRead(1000, grp, from.Add(20*time.Minute), to.Add(20*time.Minute), lookbackStart, []queryrangebase.Request{
			&LokiRequest{StartTs: from.Add(20 * time.Minute), EndTs: from.Add(40 * time.Minute)},
			&LokiRequest{StartTs: from.Add(40 * time.Minute), EndTs: to.Add(20 * time.Minute)},
		}))
	})

	t.Run("scales the bytes by the read time when 1h splits each read a 24h range interval", func(t *testing.T) {
		dayTo := from.Add(24 * time.Hour)
		hourlySplits := make([]queryrangebase.Request, 0, 24)
		for start := from; start.Before(dayTo); start = start.Add(time.Hour) {
			hourlySplits = append(hourlySplits, &LokiRequest{StartTs: start, EndTs: start.Add(time.Hour)})
		}
		require.Equal(t, uint64(12500), splitBytesRead(1000, syntax.MatcherRange{Interval: 24 * time.Hour}, from, dayTo, time.Time{}, hourlySplits))
	})
}

func TestAcquireWithTiming(t *testing.T) {
	ctx := context.Background()
	sem := NewSemaphoreWithTiming(2)

	// Channel to collect waiting times
	waitingTimes := make(chan struct {
		GoroutineID int
		WaitingTime time.Duration
	}, 3)

	tryAcquire := func(n int64, goroutineID int) {
		elapsed, err := sem.Acquire(ctx, n)
		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
		waitingTimes <- struct {
			GoroutineID int
			WaitingTime time.Duration
		}{goroutineID, elapsed}

		defer sem.sem.Release(n)

		time.Sleep(10 * time.Millisecond)
	}

	go tryAcquire(1, 1)
	go tryAcquire(1, 2)

	// Sleep briefly to allow the first two goroutines to start running
	time.Sleep(5 * time.Millisecond)

	go tryAcquire(1, 3)

	// Collect and sort waiting times
	var waitingDurations []struct {
		GoroutineID int
		WaitingTime time.Duration
	}
	for i := 0; i < 3; i++ {
		waitingDurations = append(waitingDurations, <-waitingTimes)
	}
	// Find and check the waiting time for the third goroutine
	var waiting3 time.Duration
	for _, waiting := range waitingDurations {
		if waiting.GoroutineID == 3 {
			waiting3 = waiting.WaitingTime
			break
		}
	}

	// Check that the waiting time for the third request is larger than 0 milliseconds and less than 10 milliseconds
	require.Greater(t, waiting3, 0*time.Nanosecond)
	require.Less(t, waiting3, 10*time.Millisecond)
}

func metricResponseWithScanUsage(bytesScanned int64, series ...string) *LokiPromResponse {
	response := &LokiPromResponse{
		Statistics: stats.Result{Querier: stats.Querier{Store: stats.Store{Chunk: stats.Chunk{DecompressedBytes: bytesScanned}}}},
		Response:   &queryrangebase.PrometheusResponse{Status: "success", Data: queryrangebase.PrometheusData{ResultType: "matrix"}},
	}
	response.Statistics.ComputeSummary(time.Second, 0, 0)
	for _, name := range series {
		response.Response.Data.Result = append(response.Response.Data.Result, queryrangebase.SampleStream{
			Labels: []logproto.LabelAdapter{{Name: "series", Value: name}},
		})
	}
	return response
}

func TestSeriesLimiterPreservesRejectedUsage(t *testing.T) {
	for _, drilldown := range []bool{false, true} {
		t.Run(fmt.Sprintf("drilldown=%t", drilldown), func(t *testing.T) {
			ctx := context.Background()
			if drilldown {
				ctx = httpreq.InjectQueryTags(ctx, "Source="+constants.LogsDrilldownAppName)
			}
			_, ctx = metadata.NewContext(ctx)
			discardedWork, ctx := stats.NewDiscardedWorkContext(ctx)
			calls := 0
			limiter := newSeriesLimiter(1).Wrap(queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
				calls++
				return metricResponseWithScanUsage(50, "a", "b"), nil
			}))
			response, err := limiter.Do(ctx, &LokiRequest{})
			if drilldown {
				// Drilldown returns a response with a warning instead of failing;
				// its usage must stay on that response to avoid counting it twice.
				require.NoError(t, err)
				require.NotNil(t, response)
				require.Zero(t, discardedWork.Result().Summary.TotalBytesProcessed, "successful response owns its usage")
			} else {
				require.ErrorContains(t, err, "maximum number of series")
				require.Nil(t, response)
				require.Equal(t, int64(50), discardedWork.Result().Summary.TotalBytesProcessed)
				// Once rejected, further requests are rejected before execution.
				response, err = limiter.Do(ctx, &LokiRequest{})
				require.ErrorContains(t, err, "maximum number of series")
				require.Nil(t, response)
				require.Equal(t, 1, calls)
				require.Equal(t, int64(50), discardedWork.Result().Summary.TotalBytesProcessed)
			}
		})
	}
	discardedWork, ctx := stats.NewDiscardedWorkContext(context.Background())
	limiter := newSeriesLimiter(1).Wrap(queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		return metricResponseWithScanUsage(100, "a"), nil
	}))
	response, err := limiter.Do(ctx, &LokiRequest{})
	require.NoError(t, err)
	require.NotNil(t, response)
	require.Zero(t, discardedWork.Result().Summary.TotalBytesProcessed)
}

// recordingSplitter records the requests it gets and never splits. It is not safe for
// concurrent use.
type recordingSplitter struct {
	requests *[]queryrangebase.Request
}

func newRecordingSplitter() recordingSplitter {
	return recordingSplitter{requests: &[]queryrangebase.Request{}}
}

func (s recordingSplitter) split(_ time.Time, _ []string, r queryrangebase.Request) ([]queryrangebase.Request, bool) {
	*s.requests = append(*s.requests, r)
	return nil, false
}

// splitHintResolverFunc adapts a function to SplitHintResolver.
type splitHintResolverFunc func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error)

func (f splitHintResolverFunc) Resolve(ctx context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
	return f(ctx, splits)
}

// hintsFor returns a SplitHintResolver that gives every split h.
func hintsFor(h SplitHints) splitHintResolverFunc {
	return func(_ context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
		hints := make([]SplitHints, len(splits))
		for i := range hints {
			hints[i] = h
		}
		return hints, true, nil
	}
}

func indexStatsBytes(bytes uint64) *IndexStatsResponse {
	return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: bytes}}
}

func TestQuerySizeLimiter_RechecksWithSplitHintResolver(t *testing.T) {
	const (
		limit           = 100
		unfilteredBytes = 1000
		hintedBytes     = 10
	)
	query := `{app="foo"} |= "foo"`
	start := testTime.Add(-time.Hour)
	request := &LokiRequest{Query: query, StartTs: start, EndTs: testTime, Path: "/query_range"}
	hint := logproto.HintTimeRange{Start: testTime.Add(-time.Minute), End: testTime}
	narrowed := hintsFor(SplitHints{Ranges: []logproto.HintTimeRange{hint}})
	narrowedHints := &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{hint}}
	once := []*logproto.HintTimeRanges{narrowedHints}
	wider := &querylimits.Context{Expr: query, From: start.Add(-time.Hour), To: testTime}

	for _, tc := range []struct {
		name  string
		limit int
		// limitsCtx is the query limits context of the request.
		limitsCtx *querylimits.Context
		// contextBytes and hintedContextBytes are the bytes of a context wider
		// than the request, without and with hints.
		contextBytes       uint64
		hintedContextBytes uint64
		resolver           SplitHintResolver
		hintedBytes        uint64
		hintedErr          error

		wantResolve int
		// wantHints are the hints of each hinted stats call.
		wantHints    []*logproto.HintTimeRanges
		wantRejected bool
		wantErrMsg   string
	}{
		{
			name:        "under the limit does not ask for hints",
			limit:       unfilteredBytes,
			resolver:    narrowed,
			wantResolve: 0,
		},
		{
			name:         "without a resolver the rejection stands",
			wantRejected: true,
		},
		{
			name:        "narrowing hints bring the query under the limit",
			resolver:    narrowed,
			hintedBytes: hintedBytes,
			wantResolve: 1,
			wantHints:   once,
		},
		{
			name:        "skipped splits count no chunks",
			resolver:    hintsFor(SplitHints{}),
			wantResolve: 1,
			wantHints:   []*logproto.HintTimeRanges{{}},
		},
		{
			name: "hints that narrow nothing keep the rejection",
			resolver: splitHintResolverFunc(func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error) {
				return nil, false, nil
			}),
			wantResolve:  1,
			wantRejected: true,
		},
		{
			name: "hints that do not match the splits keep the rejection",
			resolver: splitHintResolverFunc(func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error) {
				return nil, true, nil
			}),
			wantResolve:  1,
			wantRejected: true,
		},
		{
			name:         "a failed hinted stats call keeps the rejection",
			resolver:     narrowed,
			hintedErr:    errors.New("stats failed"),
			wantResolve:  1,
			wantHints:    once,
			wantRejected: true,
		},
		{
			name:         "hinted bytes over the limit reject with the hinted bytes",
			resolver:     narrowed,
			hintedBytes:  200,
			wantResolve:  1,
			wantHints:    once,
			wantRejected: true,
			wantErrMsg:   "200 B",
		},
		{
			name:               "a wider context over the limit is rechecked before the request",
			limitsCtx:          wider,
			contextBytes:       5000,
			hintedContextBytes: hintedBytes,
			resolver:           narrowed,
			hintedBytes:        hintedBytes,
			wantResolve:        2,
			wantHints:          []*logproto.HintTimeRanges{narrowedHints, narrowedHints},
		},
		{
			name:               "a wider context under the limit with hints passes a request under the limit",
			limit:              2 * unfilteredBytes,
			limitsCtx:          wider,
			contextBytes:       5000,
			hintedContextBytes: hintedBytes,
			resolver:           narrowed,
			wantResolve:        1,
			wantHints:          once,
		},
		{
			// The request keeps its unfiltered bytes, which are larger than the
			// hinted context bytes.
			name:               "a wider context over the limit with hints rejects without rechecking the request",
			limitsCtx:          wider,
			contextBytes:       5000,
			hintedContextBytes: 200,
			resolver:           narrowed,
			hintedBytes:        hintedBytes,
			wantResolve:        1,
			wantHints:          once,
			wantRejected:       true,
			wantErrMsg:         "query: 1000 B",
		},
		{
			name:         "a wider context that hints do not narrow keeps the rejection",
			limitsCtx:    wider,
			contextBytes: 5000,
			resolver: splitHintResolverFunc(func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error) {
				return nil, false, nil
			}),
			wantResolve:  1,
			wantRejected: true,
		},
		{
			name:         "a wider context under the limit still rechecks",
			limitsCtx:    wider,
			contextBytes: limit - 1,
			resolver:     narrowed,
			hintedBytes:  hintedBytes,
			wantResolve:  1,
			wantHints:    once,
		},
		{
			// The context differs from the request only in spacing, so the hinted
			// request bytes count all it reads.
			name:        "an equal context rechecks",
			limitsCtx:   &querylimits.Context{Expr: `{app="foo"}|="foo"`, From: start, To: testTime},
			resolver:    narrowed,
			hintedBytes: hintedBytes,
			wantResolve: 1,
			wantHints:   once,
		},
		{
			name:         "a context with another query over the limit does not ask for hints",
			limitsCtx:    &querylimits.Context{Expr: `{app="bar"} |= "foo"`, From: start, To: testTime},
			resolver:     narrowed,
			wantResolve:  0,
			wantRejected: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu          sync.Mutex
				hintedCalls []*logproto.HintTimeRanges
			)
			stats := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
				r := req.(*logproto.IndexStatsRequest)
				if r.HintRanges != nil {
					mu.Lock()
					hintedCalls = append(hintedCalls, r.HintRanges)
					mu.Unlock()
					if tc.hintedErr != nil {
						return nil, tc.hintedErr
					}
					if r.Through.Sub(r.From) > 2*time.Hour {
						return indexStatsBytes(tc.hintedContextBytes), nil
					}
					return indexStatsBytes(tc.hintedBytes), nil
				}
				if r.Through.Sub(r.From) > 2*time.Hour {
					return indexStatsBytes(tc.contextBytes), nil
				}
				return indexStatsBytes(unfilteredBytes), nil
			})

			ctx := user.InjectOrgID(context.Background(), "foo")
			if tc.limitsCtx != nil {
				ctx = querylimits.InjectQueryLimitsContextIntoContext(ctx, *tc.limitsCtx)
			}
			resolveCalls := 0
			if tc.resolver != nil {
				ctx = WithSplitHintResolver(ctx, splitHintResolverFunc(func(ctx context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
					resolveCalls++
					return tc.resolver.Resolve(ctx, splits)
				}))
			}
			maxBytesRead := tc.limit
			if maxBytesRead == 0 {
				maxBytesRead = limit
			}

			ran := false
			_, err := newLogQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, fakeLimits{maxQueryBytesRead: maxBytesRead}, nil, stats).Wrap(
				queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
					ran = true
					return &LokiResponse{Status: "success"}, nil
				}),
			).Do(ctx, request)

			require.Equal(t, tc.wantResolve, resolveCalls)
			require.Equal(t, tc.wantHints, hintedCalls)
			if !tc.wantRejected {
				require.NoError(t, err)
				require.True(t, ran)
				return
			}
			require.ErrorIs(t, err, logqlerr.ErrMaxQueryBytesRead)
			require.False(t, ran)
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
			}
		})
	}
}

func TestQuerySizeLimiter_RecheckReturnsCancellation(t *testing.T) {
	request := &LokiRequest{Query: `{app="foo"} |= "foo"`, StartTs: testTime.Add(-time.Hour), EndTs: testTime, Path: "/query_range"}
	hint := logproto.HintTimeRange{Start: testTime.Add(-time.Minute), End: testTime}

	for _, tc := range []struct {
		name string
		// resolver and hinted get cancel, which cancels the query context.
		resolver func(cancel context.CancelFunc) SplitHintResolver
		hinted   func(cancel context.CancelFunc) error
	}{
		{
			name: "canceled resolve",
			resolver: func(cancel context.CancelFunc) SplitHintResolver {
				return splitHintResolverFunc(func(ctx context.Context, _ []queryrangebase.Request) ([]SplitHints, bool, error) {
					cancel()
					return nil, false, ctx.Err()
				})
			},
		},
		{
			// The lookup failed because the query was canceled, and finished
			// before the wait saw ctx end.
			name: "no hints after the query is canceled",
			resolver: func(cancel context.CancelFunc) SplitHintResolver {
				return splitHintResolverFunc(func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error) {
					cancel()
					return nil, false, nil
				})
			},
		},
		{
			// A canceled gRPC call fails with a status error, not ctx.Err().
			name: "a canceled hinted stats call",
			resolver: func(context.CancelFunc) SplitHintResolver {
				return hintsFor(SplitHints{Ranges: []logproto.HintTimeRange{hint}})
			},
			hinted: func(cancel context.CancelFunc) error {
				cancel()
				return status.Error(codes.Canceled, "context canceled")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(user.InjectOrgID(context.Background(), "foo"))
			defer cancel()
			ctx = WithSplitHintResolver(ctx, tc.resolver(cancel))
			stats := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
				if req.(*logproto.IndexStatsRequest).HintRanges != nil && tc.hinted != nil {
					return nil, tc.hinted(cancel)
				}
				return indexStatsBytes(1000), nil
			})

			_, err := newLogQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, fakeLimits{maxQueryBytesRead: 100}, nil, stats).Wrap(
				queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
					return &LokiResponse{Status: "success"}, nil
				}),
			).Do(ctx, request)
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, logqlerr.ErrMaxQueryBytesRead)
		})
	}
}

func TestQuerySizeLimiter_RecheckAsksAboutTheSplits(t *testing.T) {
	limits := fakeLimits{
		maxQueryBytesRead: 100,
		splitDuration:     map[string]time.Duration{"foo": time.Hour},
	}
	splitter := newDefaultSplitter(limits, nil)
	request := &LokiRequest{Query: `{app="foo"} |= "foo"`, StartTs: testTime.Add(-3 * time.Hour), EndTs: testTime, Path: "/query_range"}
	splits, enabled := splitter.split(time.Now().UTC(), []string{"foo"}, request)
	require.True(t, enabled)
	require.Len(t, splits, 4)

	var asked []queryrangebase.Request
	// The first split runs in full and the others are skipped.
	resolver := splitHintResolverFunc(func(_ context.Context, got []queryrangebase.Request) ([]SplitHints, bool, error) {
		asked = got
		hints := make([]SplitHints, len(got))
		hints[0].Full = true
		return hints, true, nil
	})
	var hinted *logproto.HintTimeRanges
	stats := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		if r := req.(*logproto.IndexStatsRequest); r.HintRanges != nil {
			hinted = r.HintRanges
			return indexStatsBytes(10), nil
		}
		return indexStatsBytes(1000), nil
	})

	ctx := WithSplitHintResolver(user.InjectOrgID(context.Background(), "foo"), resolver)
	_, err := newLogQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, splitter, stats).Wrap(
		queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
			return &LokiResponse{Status: "success"}, nil
		}),
	).Do(ctx, request)
	require.NoError(t, err)

	require.Len(t, asked, len(splits))
	for i := range splits {
		require.Equal(t, splits[i].GetStart(), asked[i].GetStart())
		require.Equal(t, splits[i].GetEnd(), asked[i].GetEnd())
	}
	// A Full split counts from its start minus the lookback, as the index stats of
	// the split do.
	require.Equal(t, &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{{
		Start: splits[0].GetStart().Add(-testEngineOpts.MaxLookBackPeriod),
		End:   splits[0].GetEnd(),
	}}}, hinted)
}

func TestQuerySizeLimiter_RecheckAsksAboutTheSplitsOfAWiderContext(t *testing.T) {
	limits := fakeLimits{
		maxQueryBytesRead: 100,
		splitDuration:     map[string]time.Duration{"foo": time.Hour},
	}
	splitter := newDefaultSplitter(limits, nil)
	query := `{app="foo"} |= "foo"`
	request := &LokiRequest{Query: query, StartTs: testTime.Add(-time.Hour), EndTs: testTime, Path: "/query_range"}
	limitsCtx := querylimits.Context{Expr: query, From: testTime.Add(-3 * time.Hour), To: testTime}
	contextSplits, _ := splitter.split(time.Now().UTC(), []string{"foo"}, &LokiRequest{Query: query, StartTs: limitsCtx.From, EndTs: limitsCtx.To, Path: "/query_range"})
	requestSplits, _ := splitter.split(time.Now().UTC(), []string{"foo"}, request)
	require.Greater(t, len(contextSplits), len(requestSplits))

	var asked [][]queryrangebase.Request
	resolver := splitHintResolverFunc(func(_ context.Context, got []queryrangebase.Request) ([]SplitHints, bool, error) {
		asked = append(asked, got)
		return make([]SplitHints, len(got)), true, nil
	})
	var hintedFrom []model.Time
	stats := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		if r := req.(*logproto.IndexStatsRequest); r.HintRanges != nil {
			hintedFrom = append(hintedFrom, r.From)
			return indexStatsBytes(10), nil
		}
		return indexStatsBytes(1000), nil
	})

	ctx := querylimits.InjectQueryLimitsContextIntoContext(user.InjectOrgID(context.Background(), "foo"), limitsCtx)
	ctx = WithSplitHintResolver(ctx, resolver)
	_, err := newLogQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, splitter, stats).Wrap(
		queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
			return &LokiResponse{Status: "success"}, nil
		}),
	).Do(ctx, request)
	require.NoError(t, err)

	// The context is rechecked with its own splits, then the request with its own.
	require.Len(t, asked, 2)
	for i, want := range [][]queryrangebase.Request{contextSplits, requestSplits} {
		require.Len(t, asked[i], len(want))
		for j := range want {
			require.Equal(t, want[j].GetStart(), asked[i][j].GetStart())
			require.Equal(t, want[j].GetEnd(), asked[i][j].GetEnd())
		}
	}
	require.Len(t, hintedFrom, 2)
	require.True(t, hintedFrom[0].Before(hintedFrom[1]), "the context's hinted stats call starts before the request's")
}

func TestQuerySizeLimiter_OnlyTheLogQueryLimiterRechecks(t *testing.T) {
	limits := fakeLimits{maxQueryBytesRead: 100, maxQuerierBytesRead: 100}
	request := &LokiRequest{Query: `{app="foo"} |= "foo"`, StartTs: testTime.Add(-time.Hour), EndTs: testTime, Path: "/query_range"}

	for name, middleware := range map[string]func(queryrangebase.Handler) queryrangebase.Middleware{
		"querier limiter": func(stats queryrangebase.Handler) queryrangebase.Middleware {
			return NewQuerierSizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, stats)
		},
		"instant metric query limiter": func(stats queryrangebase.Handler) queryrangebase.Middleware {
			return NewQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, stats)
		},
		"split metric query limiter": func(stats queryrangebase.Handler) queryrangebase.Middleware {
			return newSplitQuerySizeLimiterMiddleware(testEngineOpts, util_log.Logger, limits, nil, stats)
		},
	} {
		t.Run(name, func(t *testing.T) {
			resolveCalls := 0
			ctx := WithSplitHintResolver(user.InjectOrgID(context.Background(), "foo"), splitHintResolverFunc(func(ctx context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
				resolveCalls++
				return hintsFor(SplitHints{}).Resolve(ctx, splits)
			}))
			stats := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
				return indexStatsBytes(1000), nil
			})

			_, err := middleware(stats).Wrap(
				queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
					return &LokiResponse{Status: "success"}, nil
				}),
			).Do(ctx, request)
			require.Error(t, err)
			require.Zero(t, resolveCalls)
		})
	}
}
