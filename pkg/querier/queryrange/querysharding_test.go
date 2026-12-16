package queryrange

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase/definitions"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

var (
	nilShardingMetrics = logql.NewShardMapperMetrics(nil)
	defaultReq         = func() *LokiRequest {
		return &LokiRequest{
			Step:      1000,
			Limit:     100,
			StartTs:   start,
			EndTs:     end,
			Direction: logproto.BACKWARD,
			Path:      "/loki/api/v1/query_range",
		}
	}
	lokiResps = []queryrangebase.Response{
		&LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: logproto.BACKWARD,
			Limit:     defaultReq().Limit,
			Version:   1,
			Headers: []definitions.PrometheusResponseHeader{
				{Name: "Header", Values: []string{"value"}},
			},
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels: `{foo="bar", level="debug"}`,
						Entries: []logproto.Entry{
							{Timestamp: time.Unix(0, 6), Line: "6"},
							{Timestamp: time.Unix(0, 5), Line: "5"},
						},
					},
				},
			},
		},
		&LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: logproto.BACKWARD,
			Limit:     100,
			Version:   1,
			Headers: []definitions.PrometheusResponseHeader{
				{Name: "Header", Values: []string{"value"}},
			},
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels: `{foo="bar", level="error"}`,
						Entries: []logproto.Entry{
							{Timestamp: time.Unix(0, 2), Line: "2"},
							{Timestamp: time.Unix(0, 1), Line: "1"},
						},
					},
				},
			},
		},
	}
)

func Test_shardSplitter(t *testing.T) {
	req := defaultReq().WithStartEnd(start, end)

	for _, tc := range []struct {
		desc        string
		lookback    time.Duration
		shouldShard bool
	}{
		{
			desc:        "older than lookback",
			lookback:    -time.Minute, // a negative lookback will ensure the entire query doesn't cross the sharding boundary & can safely be sharded.
			shouldShard: true,
		},
		{
			desc:        "overlaps lookback",
			lookback:    end.Sub(start) / 2, // intersect the request causing it to avoid sharding
			shouldShard: false,
		},
		{
			desc:        "newer than lookback",
			lookback:    end.Sub(start) + 1, // the entire query is in the ingester range and should avoid sharding.
			shouldShard: false,
		},
		{
			desc:        "default",
			lookback:    0,
			shouldShard: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			var didShard bool
			splitter := &shardSplitter{
				shardingware: queryrangebase.HandlerFunc(func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
					didShard = true
					return mockHandler(lokiResps[0], nil).Do(ctx, req)
				}),
				next: mockHandler(lokiResps[1], nil),
				now:  func() time.Time { return end },
				limits: fakeLimits{
					minShardingLookback: tc.lookback,
					queryTimeout:        time.Minute,
					maxQueryParallelism: 1,
				},
			}

			resp, err := splitter.Do(user.InjectOrgID(context.Background(), "1"), req)
			require.Nil(t, err)

			require.Equal(t, tc.shouldShard, didShard)
			require.Nil(t, err)

			if tc.shouldShard {
				require.Equal(t, lokiResps[0], resp)
			} else {
				require.Equal(t, lokiResps[1], resp)
			}
		})
	}
}

func Test_astMapper(t *testing.T) {
	var lock sync.Mutex
	called := 0

	handler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		lock.Lock()
		defer lock.Unlock()
		resp := lokiResps[called]
		called++
		return resp, nil
	})

	// TSDB is the only index type; sharding is resolved dynamically from index
	// stats. Return a large byte count and cap the factor via maxShards so the
	// query deterministically shards into 2.
	statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return &IndexStatsResponse{
			Response: &logproto.IndexStatsResponse{Bytes: 1 << 40},
		}, nil
	})

	mware := newASTMapperware(
		[]config.PeriodConfig{
			{IndexType: types.IndexTypeTSDB},
		},
		testEngineOpts,
		handler,
		handler,
		statsHandler,
		log.NewNopLogger(),
		nilShardingMetrics,
		Config{},
		fakeLimits{maxSeries: math.MaxInt32, maxQueryParallelism: 1, tsdbMaxQueryParallelism: 1, queryTimeout: time.Second},
		2,
	)

	req := defaultReq()
	req.Query = `{foo="bar"}`
	req.Plan = testutil.MustPlan(req.Query)
	resp, err := mware.Do(user.InjectOrgID(context.Background(), "1"), req)
	require.Nil(t, err)

	require.Equal(t, []*definitions.PrometheusResponseHeader{
		{Name: "Header", Values: []string{"value"}},
	}, resp.GetHeaders())

	expected, err := DefaultCodec.MergeResponse(lokiResps...)
	sort.Sort(logproto.Streams(expected.(*LokiResponse).Data.Result))
	require.Nil(t, err)
	require.Equal(t, called, 2)
	require.Equal(t, expected.(*LokiResponse).Data, resp.(*LokiResponse).Data)
}

func Test_astMapper_QuerySizeLimits(t *testing.T) {
	noErr := ""
	for _, tc := range []struct {
		desc                string
		query               string
		maxQuerierBytesSize int
		orgID               string // defaults to "1"

		err                      string
		expectedStatsHandlerHits int
	}{
		{
			desc:                "Non shardable query",
			query:               `sum_over_time({app="foo"} |= "foo" | unwrap foo [1h])`,
			maxQuerierBytesSize: 100,

			err:                      noErr,
			expectedStatsHandlerHits: 1,
		},
		{
			desc:                     "Non shardable query too big",
			query:                    `quantile_over_time(0.99, {app="foo"} | json busy="utilization" | unwrap busy [5m])`,
			maxQuerierBytesSize:      10,
			err:                      fmt.Sprintf(limErrQuerierTooManyBytesUnshardableTmpl, "100 B", "10 B"),
			expectedStatsHandlerHits: 1,
		},
		{
			desc:                "Shardable query",
			query:               `count_over_time({app="foo"} |= "foo" [1h])`,
			maxQuerierBytesSize: 100,

			err:                      noErr,
			expectedStatsHandlerHits: 1,
		},
		{
			desc:                "Shardable query too big",
			query:               `count_over_time({app="foo"} |= "foo" [1h])`,
			maxQuerierBytesSize: 10,

			err:                      fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "100 B", "10 B"),
			expectedStatsHandlerHits: 1,
		},
		{
			desc:                "Partially Shardable query fitting",
			query:               `count_over_time({app="foo"} |= "foo" [1h]) - sum_over_time({app="foo"} |= "foo" | unwrap foo [1h])`,
			maxQuerierBytesSize: 100,

			err:                      noErr,
			expectedStatsHandlerHits: 2,
		},
		{
			desc:                "Partially Shardable LHS too big",
			query:               `count_over_time({app="bar"} |= "bar" [1h]) - sum_over_time({app="foo"} |= "foo" | unwrap foo [1h])`,
			maxQuerierBytesSize: 100,

			err:                      fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "500 B", "100 B"),
			expectedStatsHandlerHits: 2,
		},
		{
			desc:                "Partially Shardable RHS too big",
			query:               `count_over_time({app="foo"} |= "foo" [1h]) - sum_over_time({app="bar"} |= "bar" | unwrap foo [1h])`,
			maxQuerierBytesSize: 100,

			err:                      fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "500 B", "100 B"),
			expectedStatsHandlerHits: 2,
		},
		{
			desc:                "Federated shardable query",
			query:               `count_over_time({app="foo"} |= "foo" [1h])`,
			maxQuerierBytesSize: 100,
			orgID:               "1|2",

			err:                      noErr,
			expectedStatsHandlerHits: 1,
		},
		{
			desc:                "Federated shardable query too big",
			query:               `count_over_time({app="foo"} |= "foo" [1h])`,
			maxQuerierBytesSize: 10,
			orgID:               "1|2",

			err:                      fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "100 B", "10 B"),
			expectedStatsHandlerHits: 1,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			orgID := tc.orgID
			if orgID == "" {
				orgID = "1"
			}

			statsCalled := 0
			handler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
				if casted, ok := req.(*logproto.IndexStatsRequest); ok {
					statsCalled++

					var bytes uint64
					if strings.Contains(casted.Matchers, `app="foo"`) {
						bytes = 100
					}
					if strings.Contains(casted.Matchers, `app="bar"`) {
						bytes = 500
					}

					return &IndexStatsResponse{
						Response: &logproto.IndexStatsResponse{
							Bytes: bytes,
						},
					}, nil
				}
				if _, ok := req.(*LokiRequest); ok {
					return &LokiPromResponse{Response: &queryrangebase.PrometheusResponse{
						Data: queryrangebase.PrometheusData{
							ResultType: loghttp.ResultTypeVector,
							Result: []queryrangebase.SampleStream{
								{
									Labels:  []logproto.LabelAdapter{{Name: "foo", Value: "bar"}},
									Samples: []logproto.LegacySample{{Value: 10, TimestampMs: 10}},
								},
							},
						},
					}}, nil
				}

				return nil, nil
			})

			var logBuf bytes.Buffer
			// Sync logger: the sharding engine may log from multiple goroutines.
			logger := log.NewSyncLogger(log.NewLogfmtLogger(&logBuf))

			mware := newASTMapperware(
				[]config.PeriodConfig{
					{IndexType: types.IndexTypeTSDB},
				},
				testEngineOpts,
				handler,
				handler,
				nil,
				logger,
				nilShardingMetrics,
				Config{},
				fakeLimits{
					maxSeries:               math.MaxInt32,
					maxQueryParallelism:     1,
					tsdbMaxQueryParallelism: 1,
					queryTimeout:            time.Minute,
					maxQuerierBytesRead:     tc.maxQuerierBytesSize,
				},
				0,
			)

			req := defaultReq()
			req.Query = tc.query
			req.Plan = testutil.MustPlan(tc.query)
			_, err := mware.Do(user.InjectOrgID(context.Background(), orgID), req)

			// findLine returns the logged line containing marker, or "" if none.
			// Both the rejection and accepted lines use a context-aware logger, but
			// other lines in the buffer also carry org_id, so assertions must target
			// the specific line.
			findLine := func(marker string) string {
				for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
					if strings.Contains(line, marker) {
						return line
					}
				}
				return ""
			}

			if tc.err == noErr {
				require.NoError(t, err)

				// The accepted line must carry the tenant (uses the context logger).
				acceptedLine := findLine("Query is within limits")
				require.NotEmpty(t, acceptedLine, "no accepted line logged")
				require.Contains(t, acceptedLine, "org_id="+orgID)
				require.Equal(t, 1, strings.Count(acceptedLine, "org_id="))
			} else {
				require.Error(t, err)
				require.ErrorContains(t, err, tc.err)

				// A query rejected for exceeding MaxQuerierBytesRead must log the query,
				// its hash, and the tenant so the rejection can be correlated with the query.
				rejectionLine := findLine("Query exceeds limits")
				require.NotEmpty(t, rejectionLine, "no rejection line logged")
				require.Contains(t, rejectionLine, "org_id="+orgID)
				require.Equal(t, 1, strings.Count(rejectionLine, "org_id="))
				require.Contains(t, rejectionLine, fmt.Sprintf("query=%q", tc.query))
				require.Contains(t, rejectionLine, fmt.Sprintf("query_hash=%d", util.HashedQuery(tc.query)))
			}

			require.Equal(t, tc.expectedStatsHandlerHits, statsCalled)
		})
	}
}

func Test_astMapper_QuerySizeLimits_SplitInstantQueryLogsOriginalQuery(t *testing.T) {
	const query = `sum(count_over_time({app="foo"} |= "foo" [3h]))`

	// The index reports 100 B for every split and the limit is 10 B, so each split is rejected.
	handler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		if _, ok := req.(*logproto.IndexStatsRequest); ok {
			return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 100}}, nil
		}
		return nil, fmt.Errorf("unexpected request %T", req)
	})

	var logBuf bytes.Buffer
	// Sync logger: the split and sharding engines log from multiple goroutines.
	logger := log.NewSyncLogger(log.NewLogfmtLogger(&logBuf))

	limits := fakeLimits{
		maxSeries:                  math.MaxInt32,
		maxQueryParallelism:        1,
		tsdbMaxQueryParallelism:    1,
		queryTimeout:               time.Minute,
		maxQuerierBytesRead:        10,
		instantMetricSplitDuration: map[string]time.Duration{"1": time.Hour},
	}

	shard := newASTMapperware(
		[]config.PeriodConfig{{IndexType: types.IndexTypeTSDB}},
		testEngineOpts,
		handler,
		handler,
		nil,
		logger,
		nilShardingMetrics,
		Config{},
		limits,
		0,
	)
	split := NewSplitByRangeMiddleware(logger, Config{}, testEngineOpts, limits, false, nilShardingMetrics).Wrap(shard)

	req := &LokiInstantRequest{
		Query:  query,
		TimeTs: time.Unix(4*3600, 0),
		Path:   "/loki/api/v1/query",
		Plan:   testutil.MustPlan(query),
	}
	_, err := split.Do(user.InjectOrgID(context.Background(), "1"), req)
	require.ErrorContains(t, err, fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "100 B", "10 B"))

	// The rejection must carry the query and hash of the executing query line, not of the split.
	var rejections []string
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if strings.Contains(line, "Query exceeds limits") {
			rejections = append(rejections, line)
		}
	}
	require.NotEmpty(t, rejections, "no rejection line logged")
	for _, line := range rejections {
		require.Contains(t, line, fmt.Sprintf("query=%q", query))
		require.Contains(t, line, fmt.Sprintf("query_hash=%d", util.HashedQuery(query)))
	}
}

func Test_astMapper_ShardAggregations(t *testing.T) {
	const query = `quantile_over_time(0.5, {app="foo"} | unwrap foo [1h])`

	// The index reports 100 B and the limit is 10 B, so every subtest fails before the query runs.
	// The subtests do not check that failure. They check which error comes back, because the
	// message says whether the query is shardable.
	exceedQuerierBytesRead := func(t *testing.T, cfg Config) error {
		t.Helper()

		handler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
			return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 100}}, nil
		})
		mware := newASTMapperware(
			[]config.PeriodConfig{{IndexType: types.IndexTypeTSDB}},
			testEngineOpts,
			handler,
			handler,
			nil,
			log.NewNopLogger(),
			nilShardingMetrics,
			cfg,
			fakeLimits{maxSeries: math.MaxInt32, maxQueryParallelism: 1, tsdbMaxQueryParallelism: 1, queryTimeout: time.Minute, maxQuerierBytesRead: 10},
			0,
		)

		req := defaultReq()
		req.Query = query
		req.Plan = testutil.MustPlan(query)
		_, err := mware.Do(user.InjectOrgID(t.Context(), "1"), req)
		return err
	}

	t.Run("shards an aggregation that the config lists", func(t *testing.T) {
		cfg := Config{}
		cfg.ShardAggregations = []string{logql.ShardQuantileOverTime}

		err := exceedQuerierBytesRead(t, cfg)

		require.ErrorContains(t, err, fmt.Sprintf(limErrQuerierTooManyBytesShardableTmpl, "100 B", "10 B"))
	})

	t.Run("does not shard an aggregation that the config does not list", func(t *testing.T) {
		err := exceedQuerierBytesRead(t, Config{})

		require.ErrorContains(t, err, fmt.Sprintf(limErrQuerierTooManyBytesUnshardableTmpl, "100 B", "10 B"))
	})
}

func Test_astMapper_TSDBShardingStrategyUsesContext(t *testing.T) {
	type strategyContextKey struct{}

	handler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		switch req.(type) {
		case *logproto.IndexStatsRequest:
			return &IndexStatsResponse{
				Response: &logproto.IndexStatsResponse{
					Bytes: 100,
				},
			}, nil
		case *LokiRequest:
			return lokiResps[0], nil
		default:
			return nil, fmt.Errorf("request not supported: %T", req)
		}
	})

	calls := 0
	mware := newASTMapperware(
		[]config.PeriodConfig{
			{IndexType: types.IndexTypeTSDB},
		},
		testEngineOpts,
		handler,
		handler,
		nil,
		log.NewNopLogger(),
		nilShardingMetrics,
		Config{},
		fakeLimits{
			maxSeries:               math.MaxInt32,
			maxQueryParallelism:     1,
			tsdbMaxQueryParallelism: 1,
			queryTimeout:            time.Minute,
			tsdbShardingStrategy: func(ctx context.Context, userID string) string {
				calls++
				require.Equal(t, "strategy-context", ctx.Value(strategyContextKey{}))
				require.Equal(t, "tenant-a", userID)
				return logql.PowerOfTwoVersion.String()
			},
		},
		0,
	)

	req := defaultReq()
	req.Query = `{app="foo"}`
	req.Plan = testutil.MustPlan(req.Query)
	ctx := context.WithValue(context.Background(), strategyContextKey{}, "strategy-context")
	ctx = user.InjectOrgID(ctx, "tenant-a")

	_, err := mware.Do(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

func Test_astMapper_ShardPlannedChunks(t *testing.T) {
	for _, tc := range []struct {
		desc            string
		strategy        logql.ShardVersion
		query           string
		indexChunks     uint64
		expectedPlanned int64
		expectedScanned int64
	}{
		{
			desc:            "power of two sharded query",
			strategy:        logql.PowerOfTwoVersion,
			query:           `{foo="bar"}`,
			indexChunks:     40,
			expectedPlanned: 40,
			expectedScanned: 10, // 5 for each of the 2 shards
		},
		{
			desc:            "power of two unshardable query",
			strategy:        logql.PowerOfTwoVersion,
			query:           `quantile_over_time(0.99, {foo="bar"} | unwrap foo [1h])`,
			indexChunks:     40,
			expectedPlanned: 40,
			expectedScanned: 5,
		},
		{
			desc:            "bounded sharded query",
			strategy:        logql.BoundedVersion,
			query:           `{foo="bar"}`,
			indexChunks:     40,
			expectedPlanned: 35, // 15 + 20 from the shards, the index stats aren't looked up
			expectedScanned: 10,
		},
		{
			desc:     "nothing planned",
			strategy: logql.PowerOfTwoVersion,
			query:    `quantile_over_time(0.99, {foo="bar"} | unwrap foo [1h])`,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			queried := stats.Result{Querier: stats.Querier{Store: stats.Store{TotalChunksScanned: 5}}}
			handler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
				switch r := req.(type) {
				case *logproto.IndexStatsRequest:
					return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 1 << 40, Chunks: tc.indexChunks}}, nil
				case *logproto.ShardsRequest:
					return &ShardsResponse{Response: &logproto.ShardsResponse{Shards: []logproto.Shard{
						{Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64 / 2}, Stats: &logproto.IndexStatsResponse{Chunks: 15}},
						{Bounds: logproto.FPBounds{Min: math.MaxUint64/2 + 1, Max: math.MaxUint64}, Stats: &logproto.IndexStatsResponse{Chunks: 20}},
					}}}, nil
				case *LokiRequest:
					if _, ok := r.Plan.AST.(syntax.SampleExpr); ok {
						return &LokiPromResponse{
							Response: &queryrangebase.PrometheusResponse{
								Status: loghttp.QueryStatusSuccess,
								Data:   queryrangebase.PrometheusData{ResultType: loghttp.ResultTypeMatrix},
							},
							Statistics: queried,
						}, nil
					}
					return &LokiResponse{
						Status:     loghttp.QueryStatusSuccess,
						Direction:  r.Direction,
						Limit:      r.Limit,
						Version:    1,
						Data:       LokiData{ResultType: loghttp.ResultTypeStream},
						Statistics: queried,
					}, nil
				default:
					return nil, fmt.Errorf("request not supported: %T", req)
				}
			})

			mware := newASTMapperware(
				[]config.PeriodConfig{
					{IndexType: types.IndexTypeTSDB},
				},
				testEngineOpts,
				handler,
				handler,
				nil,
				log.NewNopLogger(),
				nilShardingMetrics,
				Config{},
				fakeLimits{
					maxSeries:               math.MaxInt32,
					maxQueryParallelism:     1,
					tsdbMaxQueryParallelism: 1,
					queryTimeout:            time.Minute,
					tsdbShardingStrategy: func(context.Context, string) string {
						return tc.strategy.String()
					},
				},
				2,
			)

			req := defaultReq()
			req.Query = tc.query
			req.Plan = testutil.MustPlan(tc.query)
			resp, err := mware.Do(user.InjectOrgID(context.Background(), "1"), req)
			require.NoError(t, err)

			var idx stats.Index
			switch resp := resp.(type) {
			case *LokiResponse:
				idx = resp.Statistics.Index
			case *LokiPromResponse:
				idx = resp.Statistics.Index
			default:
				t.Fatalf("unexpected response type %T", resp)
			}
			require.Equal(t, tc.expectedPlanned, idx.ShardPlannedChunks)
			require.Equal(t, tc.expectedScanned, idx.ShardPlannedChunksScanned)
		})
	}
}

func Test_ShardingByPass(t *testing.T) {
	called := 0
	handler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		called++
		return nil, nil
	})

	mware := newASTMapperware(
		[]config.PeriodConfig{
			{IndexType: types.IndexTypeTSDB},
		},
		testEngineOpts,
		handler,
		handler,
		nil,
		log.NewNopLogger(),
		nilShardingMetrics,
		Config{},
		fakeLimits{maxSeries: math.MaxInt32, maxQueryParallelism: 1, tsdbMaxQueryParallelism: 1},
		0,
	)

	req := defaultReq()
	req.Query = `1+1`
	req.Plan = testutil.MustPlan(req.Query)

	_, err := mware.Do(user.InjectOrgID(context.Background(), "1"), req)
	require.Nil(t, err)
	require.Equal(t, called, 1)
}

// astmapper successful stream & prom conversion

func mockHandler(resp queryrangebase.Response, err error) queryrangebase.Handler {
	return queryrangebase.HandlerFunc(func(ctx context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		if expired := ctx.Err(); expired != nil {
			return nil, expired
		}

		return resp, err
	})
}

func Test_InstantSharding(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")

	var lock sync.Mutex
	called := 0
	shards := []string{}

	// TSDB is the only index type; sharding is resolved dynamically from index
	// stats. Return a large byte count and cap the factor via maxShards so the
	// query deterministically shards into 3.
	statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return &IndexStatsResponse{
			Response: &logproto.IndexStatsResponse{Bytes: 1 << 40},
		}, nil
	})

	cpyPeriodConf := testSchemasTSDB[0]
	sharding := NewQueryShardMiddleware(log.NewNopLogger(), []config.PeriodConfig{
		cpyPeriodConf,
	}, testEngineOpts, queryrangebase.NewInstrumentMiddlewareMetrics(nil, constants.Loki),
		nilShardingMetrics,
		Config{},
		fakeLimits{
			maxSeries:               math.MaxInt32,
			maxQueryParallelism:     10,
			tsdbMaxQueryParallelism: 10,
			queryTimeout:            time.Second,
		},
		3,
		statsHandler,
		nil,
	)
	response, err := sharding.Wrap(queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		lock.Lock()
		defer lock.Unlock()
		called++
		shards = append(shards, r.(*LokiInstantRequest).Shards...)
		return &LokiPromResponse{Response: &queryrangebase.PrometheusResponse{
			Data: queryrangebase.PrometheusData{
				ResultType: loghttp.ResultTypeVector,
				Result: []queryrangebase.SampleStream{
					{
						Labels:  []logproto.LabelAdapter{{Name: "foo", Value: "bar"}},
						Samples: []logproto.LegacySample{{Value: 10, TimestampMs: 10}},
					},
				},
			},
		}}, nil
	})).Do(ctx, &LokiInstantRequest{
		Query:  `rate({app="foo"}[1m])`,
		TimeTs: util.TimeFromMillis(10),
		Path:   "/v1/query",
		Plan:   testutil.MustPlan(`rate({app="foo"}[1m])`),
	})
	require.NoError(t, err)
	require.Equal(t, 3, called, "expected 3 calls but got {}", called)
	require.Len(t, response.(*LokiPromResponse).Response.Data.Result, 3)
	require.ElementsMatch(t, []string{"0_of_3", "1_of_3", "2_of_3"}, shards)
	require.Equal(t, queryrangebase.PrometheusData{
		ResultType: loghttp.ResultTypeVector,
		Result: []queryrangebase.SampleStream{
			{
				Labels:  []logproto.LabelAdapter{{Name: "foo", Value: "bar"}},
				Samples: []logproto.LegacySample{{Value: 10, TimestampMs: 10}},
			},
			{
				Labels:  []logproto.LabelAdapter{{Name: "foo", Value: "bar"}},
				Samples: []logproto.LegacySample{{Value: 10, TimestampMs: 10}},
			},
			{
				Labels:  []logproto.LabelAdapter{{Name: "foo", Value: "bar"}},
				Samples: []logproto.LegacySample{{Value: 10, TimestampMs: 10}},
			},
		},
	}, response.(*LokiPromResponse).Response.Data)
	require.Equal(t, loghttp.QueryStatusSuccess, response.(*LokiPromResponse).Response.Status)
}

func Test_SeriesShardingHandler(t *testing.T) {
	sharding := NewSeriesQueryShardMiddleware(log.NewNopLogger(), []config.PeriodConfig{
		{
			IndexType: types.IndexTypeTSDB,
		},
	},
		queryrangebase.NewInstrumentMiddlewareMetrics(nil, constants.Loki),
		nilShardingMetrics,
		fakeLimits{
			maxQueryParallelism:     10,
			tsdbMaxQueryParallelism: 10,
		},
		DefaultCodec,
	)
	ctx := user.InjectOrgID(context.Background(), "1")

	response, err := sharding.Wrap(queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		req, ok := r.(*LokiSeriesRequest)
		if !ok {
			return nil, errors.New("not a series call")
		}
		return &LokiSeriesResponse{
			Status:  "success",
			Version: 1,
			Data: []logproto.SeriesIdentifier{
				{
					Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "foo", Value: "bar"},
					},
				},
				{
					Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "shard", Value: req.Shards[0]},
					},
				},
			},
		}, nil
	})).Do(ctx, &LokiSeriesRequest{
		Match:   []string{"foo", "bar"},
		StartTs: time.Unix(0, 1),
		EndTs:   time.Unix(0, 10),
		Path:    "foo",
	})

	// Series queries fan out into config.DefaultRowShards shards.
	expectedData := []logproto.SeriesIdentifier{
		{
			Labels: []logproto.SeriesIdentifier_LabelsEntry{
				{Key: "foo", Value: "bar"},
			},
		},
	}
	for i := 0; i < config.DefaultRowShards; i++ {
		expectedData = append(expectedData, logproto.SeriesIdentifier{
			Labels: []logproto.SeriesIdentifier_LabelsEntry{
				{Key: "shard", Value: fmt.Sprintf("%d_of_%d", i, config.DefaultRowShards)},
			},
		})
	}

	actual := response.(*LokiSeriesResponse)
	require.NoError(t, err)
	require.Equal(t, "success", actual.Status)
	require.ElementsMatch(t, expectedData, actual.Data)
}

func TestShardingAcrossConfigs_ASTMapper(t *testing.T) {
	now := model.Now()
	confs := []config.PeriodConfig{
		{
			From:      config.DayTime{Time: now.Add(-30 * 24 * time.Hour)},
			IndexType: types.IndexTypeTSDB,
		},
		{
			From:      config.DayTime{Time: now.Add(-24 * time.Hour)},
			IndexType: types.IndexTypeTSDB,
		},
	}

	for _, tc := range []struct {
		name              string
		req               queryrangebase.Request
		resp              queryrangebase.Response
		numExpectedShards int
	}{
		{
			name: "logs query touching just the active schema config",
			req:  defaultReq().WithStartEnd(now.Add(-time.Hour).Time(), now.Time()).WithQuery(`{foo="bar"}`),
			resp: &LokiResponse{
				Status: loghttp.QueryStatusSuccess,
				Headers: []definitions.PrometheusResponseHeader{
					{Name: "Header", Values: []string{"value"}},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "logs query touching just the prev schema config",
			req:  defaultReq().WithStartEnd(confs[0].From.Time.Time(), confs[0].From.Time.Add(time.Hour).Time()).WithQuery(`{foo="bar"}`),
			resp: &LokiResponse{
				Status: loghttp.QueryStatusSuccess,
				Headers: []definitions.PrometheusResponseHeader{
					{Name: "Header", Values: []string{"value"}},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "metric query touching just the active schema config",
			req:  defaultReq().WithStartEnd(confs[1].From.Time.Add(5*time.Minute).Time(), confs[1].From.Time.Add(time.Hour).Time()).WithQuery(`rate({foo="bar"}[1m])`),
			resp: &LokiPromResponse{
				Response: &queryrangebase.PrometheusResponse{
					Status: loghttp.QueryStatusSuccess,
					Data: queryrangebase.PrometheusData{
						ResultType: "",
						Result:     []queryrangebase.SampleStream{},
					},
					Headers: []*definitions.PrometheusResponseHeader{
						{Name: "Header", Values: []string{"value"}},
					},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "metric query touching just the prev schema config",
			req:  defaultReq().WithStartEnd(confs[0].From.Time.Add(time.Hour).Time(), confs[0].From.Time.Add(2*time.Hour).Time()).WithQuery(`rate({foo="bar"}[1m])`),
			resp: &LokiPromResponse{
				Response: &queryrangebase.PrometheusResponse{
					Status: loghttp.QueryStatusSuccess,
					Data: queryrangebase.PrometheusData{
						ResultType: "",
						Result:     []queryrangebase.SampleStream{},
					},
					Headers: []*definitions.PrometheusResponseHeader{
						{Name: "Header", Values: []string{"value"}},
					},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "logs query covering both schemas",
			req:  defaultReq().WithStartEnd(confs[0].From.Time.Time(), now.Time()).WithQuery(`{foo="bar"}`),
			resp: &LokiResponse{
				Status: loghttp.QueryStatusSuccess,
				Headers: []definitions.PrometheusResponseHeader{
					{Name: "Header", Values: []string{"value"}},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "metric query covering both schemas",
			req:  defaultReq().WithStartEnd(confs[0].From.Time.Time(), now.Time()).WithQuery(`rate({foo="bar"}[1m])`),
			resp: &LokiPromResponse{
				Response: &queryrangebase.PrometheusResponse{
					Status: loghttp.QueryStatusSuccess,
					Data: queryrangebase.PrometheusData{
						ResultType: "",
						Result:     []queryrangebase.SampleStream{},
					},
					Headers: []*definitions.PrometheusResponseHeader{
						{Name: "Header", Values: []string{"value"}},
					},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "metric query with start/end within first schema but with large enough range to cover previous schema too",
			req:  defaultReq().WithStartEnd(confs[1].From.Time.Add(5*time.Minute).Time(), confs[1].From.Time.Add(time.Hour).Time()).WithQuery(`rate({foo="bar"}[30m])`),
			resp: &LokiPromResponse{
				Response: &queryrangebase.PrometheusResponse{
					Status: loghttp.QueryStatusSuccess,
					Data: queryrangebase.PrometheusData{
						ResultType: "",
						Result:     []queryrangebase.SampleStream{},
					},
					Headers: []*definitions.PrometheusResponseHeader{
						{Name: "Header", Values: []string{"value"}},
					},
				},
			},
			numExpectedShards: 2,
		},
		{
			name: "metric query with start/end within first schema but with large enough offset to shift it to previous schema",
			req:  defaultReq().WithStartEnd(confs[1].From.Time.Add(5*time.Minute).Time(), now.Time()).WithQuery(`rate({foo="bar"}[1m] offset 12h)`),
			resp: &LokiPromResponse{
				Response: &queryrangebase.PrometheusResponse{
					Status: loghttp.QueryStatusSuccess,
					Data: queryrangebase.PrometheusData{
						ResultType: "",
						Result:     []queryrangebase.SampleStream{},
					},
					Headers: []*definitions.PrometheusResponseHeader{
						{Name: "Header", Values: []string{"value"}},
					},
				},
			},
			numExpectedShards: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lock sync.Mutex
			called := 0

			handler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
				lock.Lock()
				defer lock.Unlock()
				called++
				return tc.resp, nil
			})

			// TSDB is the only index type; sharding is resolved dynamically from
			// index stats. Return a large byte count and cap the factor via
			// maxShards so all queries deterministically shard into 2.
			statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
				return &IndexStatsResponse{
					Response: &logproto.IndexStatsResponse{Bytes: 1 << 40},
				}, nil
			})

			mware := newASTMapperware(
				confs,
				testEngineOpts,
				handler,
				handler,
				statsHandler,
				log.NewNopLogger(),
				nilShardingMetrics,
				Config{},
				fakeLimits{maxSeries: math.MaxInt32, maxQueryParallelism: 1, tsdbMaxQueryParallelism: 1, queryTimeout: time.Second},
				2,
			)

			// currently all the tests call `defaultReq()` which creates an instance of the type LokiRequest
			// if in the future that isn't true, we need another way to access the Plan field of an arbitrary query type
			// or we should set the Plan in calls to `GetExpression` if the Plan is nil by calling `ParseExpr` or similar
			tc.req.(*LokiRequest).Plan = &plan.QueryPlan{
				AST: syntax.MustParseExpr(tc.req.GetQuery()),
			}

			resp, err := mware.Do(user.InjectOrgID(context.Background(), "1"), tc.req)
			require.Nil(t, err)

			require.Equal(t, []*definitions.PrometheusResponseHeader{
				{Name: "Header", Values: []string{"value"}},
			}, resp.GetHeaders())

			require.Equal(t, tc.numExpectedShards, called)
		})
	}
}

func TestShardingAcrossConfigs_SeriesSharding(t *testing.T) {
	now := model.Now()
	confs := []config.PeriodConfig{
		{
			From:      config.DayTime{Time: now.Add(-30 * 24 * time.Hour)},
			IndexType: types.IndexTypeTSDB,
		},
		{
			From:      config.DayTime{Time: now.Add(-24 * time.Hour)},
			IndexType: types.IndexTypeTSDB,
		},
	}

	for _, tc := range []struct {
		name              string
		req               *LokiSeriesRequest
		numExpectedShards int
	}{
		{
			name: "series query touching just the active schema config",
			req: &LokiSeriesRequest{
				Match:   []string{"foo", "bar"},
				StartTs: confs[1].From.Time.Add(5 * time.Minute).Time(),
				EndTs:   now.Time(),
				Path:    "foo",
			},
			numExpectedShards: 16,
		},
		{
			name: "series query touching just the prev schema config",
			req: &LokiSeriesRequest{
				Match:   []string{"foo", "bar"},
				StartTs: confs[0].From.Time.Time(),
				EndTs:   confs[0].From.Time.Add(time.Hour).Time(),
				Path:    "foo",
			},
			numExpectedShards: 16,
		},
		{
			name: "series query covering both schemas",
			req: &LokiSeriesRequest{
				Match:   []string{"foo", "bar"},
				StartTs: confs[0].From.Time.Time(),
				EndTs:   now.Time(),
				Path:    "foo",
			}, numExpectedShards: 16,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), "1")
			var lock sync.Mutex
			called := 0

			mware := NewSeriesQueryShardMiddleware(
				log.NewNopLogger(),
				confs,
				queryrangebase.NewInstrumentMiddlewareMetrics(nil, constants.Loki),
				nilShardingMetrics,
				fakeLimits{
					maxQueryParallelism:     10,
					tsdbMaxQueryParallelism: 10,
				},
				DefaultCodec,
			)

			_, err := mware.Wrap(queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				_, ok := r.(*LokiSeriesRequest)
				if !ok {
					return nil, errors.New("not a series call")
				}
				lock.Lock()
				defer lock.Unlock()
				called++
				return &LokiSeriesResponse{
					Status:  "success",
					Version: 1,
					Data:    []logproto.SeriesIdentifier{},
				}, nil
			})).Do(ctx, tc.req)
			require.NoError(t, err)

			require.Equal(t, tc.numExpectedShards, called)
		})
	}
}

func Test_ASTMapper_MaxLookBackPeriod(t *testing.T) {
	engineOpts := testEngineOpts
	engineOpts.MaxLookBackPeriod = 1 * time.Hour

	queryHandler := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return &LokiResponse{}, nil
	})

	statsHandler := queryrangebase.HandlerFunc(func(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		// This is the actual check that we're testing.
		require.Equal(t, testTime.Add(-engineOpts.MaxLookBackPeriod).UnixMilli(), req.GetStart().UnixMilli())

		return &IndexStatsResponse{
			Response: &logproto.IndexStatsResponse{
				Bytes: 1 << 10,
			},
		}, nil
	})

	mware := newASTMapperware(
		testSchemasTSDB,
		engineOpts,
		queryHandler,
		queryHandler,
		statsHandler,
		log.NewNopLogger(),
		nilShardingMetrics,
		Config{},
		fakeLimits{maxSeries: math.MaxInt32, tsdbMaxQueryParallelism: 1, queryTimeout: time.Second},
		0,
	)

	q := `{cluster="dev-us-central-0"}`
	lokiReq := &LokiInstantRequest{
		Query:     q,
		Limit:     1000,
		TimeTs:    testTime,
		Direction: logproto.FORWARD,
		Path:      "/loki/api/v1/query",
		Plan:      testutil.MustPlan(q),
	}

	ctx := user.InjectOrgID(context.Background(), "foo")
	_, err := mware.Do(ctx, lokiReq)
	require.NoError(t, err)
}
