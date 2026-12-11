package queryrange

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/stats"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/util/querylimits"
)

func TestChoosePlan(t *testing.T) {
	const million = 1_000_000

	// ceilSplits counts the splits of a range of length cut at interval, ignoring alignment.
	ceilSplits := func(length time.Duration) func(time.Duration) int {
		return func(interval time.Duration) int {
			return max(1, int(math.Ceil(float64(length)/float64(interval))))
		}
	}

	for _, tc := range []struct {
		name string
		in   planInputs
		want queryPlan
	}{
		{
			name: "gives a query with few entries one split of the base interval and the minimum shards",
			in:   planInputs{work: 2 * million, workPerShard: 8 * million, parallelism: 128, maxRounds: 4, splitShape: splitShape{length: time.Hour, minInterval: 5 * time.Minute, countSplits: ceilSplits(time.Hour)}},
			want: queryPlan{interval: 12 * time.Hour, splits: 1, shards: 4},
		},
		{
			name: "gives one shard for each entries per shard, rounded up to a power of two",
			in:   planInputs{work: 61 * million, workPerShard: 8 * million, parallelism: 128, maxRounds: 4, splitShape: splitShape{length: 6 * time.Hour, countSplits: ceilSplits(6 * time.Hour)}},
			want: queryPlan{interval: 12 * time.Hour, splits: 1, shards: 8},
		},
		{
			name: "shards each split of a long query by its share of the entries",
			in:   planInputs{work: 1400 * million, workPerShard: 8 * million, parallelism: 128, maxRounds: 4, splitShape: splitShape{length: 168 * time.Hour, countSplits: ceilSplits(168 * time.Hour)}},
			want: queryPlan{interval: 12 * time.Hour, splits: 14, shards: 16},
		},
		{
			name: "lengthens the splits of a query over the cap and shards each longer split by its entries",
			in:   planInputs{work: 1400 * million, workPerShard: 8 * million, parallelism: 32, maxRounds: 4, splitShape: splitShape{length: 168 * time.Hour, countSplits: ceilSplits(168 * time.Hour)}},
			want: queryPlan{interval: 48 * time.Hour, splits: 4, shards: 32},
		},
		{
			name: "halves the shards once a query over the cap has one split",
			in:   planInputs{work: 1400 * million, workPerShard: 8 * million, parallelism: 8, maxRounds: 1, splitShape: splitShape{length: 24 * time.Hour, countSplits: ceilSplits(24 * time.Hour)}},
			want: queryPlan{interval: 48 * time.Hour, splits: 1, shards: 8},
		},
		{
			name: "keeps the minimum shards when even they exceed the cap",
			in:   planInputs{work: 0, workPerShard: 8 * million, parallelism: 1, maxRounds: 1, splitShape: splitShape{length: time.Hour, countSplits: ceilSplits(time.Hour)}},
			want: queryPlan{interval: 12 * time.Hour, splits: 1, shards: 4},
		},
		{
			name: "shortens the splits of a heavy short query that needs more than the most shards until it fills one round",
			in:   planInputs{work: 559 * million, workPerShard: 8 * million, parallelism: 64, maxRounds: 4, splitShape: splitShape{length: time.Hour, minInterval: 5 * time.Minute, countSplits: ceilSplits(time.Hour)}},
			want: queryPlan{interval: 45 * time.Minute, splits: 2, shards: 32},
		},
		{
			name: "does not shorten the splits of a heavy short query below the range vector",
			in:   planInputs{work: 559 * million, workPerShard: 8 * million, parallelism: 128, maxRounds: 4, splitShape: splitShape{length: 2 * time.Hour, minInterval: time.Hour, countSplits: ceilSplits(2 * time.Hour)}},
			want: queryPlan{interval: 90 * time.Minute, splits: 2, shards: 32},
		},
		{
			name: "does not shorten the splits of a heavy short query past the cap",
			in:   planInputs{work: 559 * million, workPerShard: 8 * million, parallelism: 40, maxRounds: 1, splitShape: splitShape{length: time.Hour, countSplits: ceilSplits(time.Hour)}},
			want: queryPlan{interval: 90 * time.Minute, splits: 1, shards: 32},
		},
		{
			name: "does not shorten the splits of a short query whose split fits the most shards",
			in:   planInputs{work: 200 * million, workPerShard: 8 * million, parallelism: 64, maxRounds: 4, splitShape: splitShape{length: time.Hour, countSplits: ceilSplits(time.Hour)}},
			want: queryPlan{interval: 12 * time.Hour, splits: 1, shards: 32},
		},
		{
			name: "starts from the range vector when it is longer than the base interval",
			in:   planInputs{work: 2 * million, workPerShard: 8 * million, parallelism: 128, maxRounds: 4, splitShape: splitShape{length: 72 * time.Hour, minInterval: 24 * time.Hour, countSplits: ceilSplits(72 * time.Hour)}},
			want: queryPlan{interval: 24 * time.Hour, splits: 3, shards: 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, choosePlan(tc.in))
		})
	}
}

func TestShardsForWork(t *testing.T) {
	for _, tc := range []struct {
		name         string
		work         uint64
		workPerShard uint64
		want         int
	}{
		{name: "returns the minimum for no work", work: 0, workPerShard: 10, want: 4},
		{name: "returns the minimum up to four shards of work", work: 40, workPerShard: 10, want: 4},
		{name: "rounds five shards of work up to eight", work: 41, workPerShard: 10, want: 8},
		{name: "returns an exact power of two unchanged", work: 160, workPerShard: 10, want: 16},
		{name: "caps at the maximum", work: 10_000, workPerShard: 10, want: 32},
		{name: "returns the minimum when the work per shard is 0", work: 10_000, workPerShard: 0, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, shardsForWork(tc.work, tc.workPerShard))
		})
	}
}

func TestReadsLogLines(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{name: "a count over a selector reads no lines", query: `sum(count_over_time({app="a"}[5m]))`, want: false},
		{name: "a rate over a selector reads no lines", query: `sum by (pod) (rate({app="a", env="b"}[5m]))`, want: false},
		{name: "a line filter reads lines", query: `sum(count_over_time({app="a"} |= "error" [5m]))`, want: true},
		{name: "a parser reads lines", query: `sum(count_over_time({app="a"} | logfmt [5m]))`, want: true},
		{name: "an unwrap reads lines", query: `sum(sum_over_time({app="a"} | logfmt | unwrap n [5m]))`, want: true},
		{name: "a bytes aggregation reads lines", query: `sum(bytes_over_time({app="a"}[5m]))`, want: true},
		{name: "one leg with a filter makes a binary expression read lines", query: `sum(count_over_time({app="a"}[5m])) / sum(count_over_time({app="a"} |= "x" [5m]))`, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, readsLogLines(syntax.MustParseExpr(tc.query)))
		})
	}
}

func TestPlannedCacheKey(t *testing.T) {
	start := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	req := &LokiRequest{Query: `sum(count_over_time({app="a"}[5m]))`, Step: 60000, StartTs: start, EndTs: start.Add(time.Hour)}

	t.Run("puts requests of one interval bucket under one key", func(t *testing.T) {
		k := plannedCacheKey{interval: 12 * time.Hour}
		later := req.WithStartEnd(start.Add(5*time.Hour), start.Add(6*time.Hour))

		require.Equal(t, k.GenerateCacheKey(context.Background(), "1", req), k.GenerateCacheKey(context.Background(), "1", later.(*LokiRequest)))
	})

	t.Run("puts the same request under different keys for different intervals", func(t *testing.T) {
		a := plannedCacheKey{interval: 12 * time.Hour}.GenerateCacheKey(context.Background(), "1", req)
		b := plannedCacheKey{interval: 24 * time.Hour}.GenerateCacheKey(context.Background(), "1", req)

		require.NotEqual(t, a, b)
		require.True(t, strings.HasPrefix(a, "dataobj-plan:1:"))
	})

	t.Run("puts requests of different steps under different keys", func(t *testing.T) {
		k := plannedCacheKey{interval: 12 * time.Hour}
		otherStep := *req
		otherStep.Step = 30000

		require.NotEqual(t, k.GenerateCacheKey(context.Background(), "1", req), k.GenerateCacheKey(context.Background(), "1", &otherStep))
	})

	t.Run("puts requests in different interval buckets under different keys", func(t *testing.T) {
		k := plannedCacheKey{interval: 12 * time.Hour}
		nextBucket := req.WithStartEnd(start.Add(12*time.Hour), start.Add(13*time.Hour))

		require.NotEqual(t, k.GenerateCacheKey(context.Background(), "1", req), k.GenerateCacheKey(context.Background(), "1", nextBucket.(*LokiRequest)))
	})

	t.Run("puts the transformed user ID in the key", func(t *testing.T) {
		k := plannedCacheKey{interval: 12 * time.Hour, transformer: func(_ context.Context, userID string) string { return userID + "-x" }}

		require.True(t, strings.HasPrefix(k.GenerateCacheKey(context.Background(), "1", req), "dataobj-plan:1-x:"))
	})

	t.Run("uses one key for all times when the interval is 0", func(t *testing.T) {
		k := plannedCacheKey{}
		muchLater := req.WithStartEnd(start.Add(100*time.Hour), start.Add(101*time.Hour))

		require.Equal(t, k.GenerateCacheKey(context.Background(), "1", req), k.GenerateCacheKey(context.Background(), "1", muchLater.(*LokiRequest)))
	})
}

func TestInstantQueryPlannerLegs(t *testing.T) {
	onBoundary := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	planner := func(splitAlign bool) *instantQueryPlanner {
		cfg := testConfig
		cfg.InstantMetricQuerySplitAlign = splitAlign
		return &instantQueryPlanner{dataObjPlanner{cfg: cfg}}
	}

	t.Run("counts one leg for each interval of the range vector, rounded up", func(t *testing.T) {
		require.Equal(t, 3, planner(false).legs(syntax.MustParseExpr(`sum(count_over_time({app="a"}[30h]))`), onBoundary, 12*time.Hour))
	})

	t.Run("counts the extra leg of an aligned split at a time off the interval boundary", func(t *testing.T) {
		expr := syntax.MustParseExpr(`sum(count_over_time({app="a"}[24h]))`)

		require.Equal(t, 2, planner(true).legs(expr, onBoundary, 12*time.Hour))
		require.Equal(t, 3, planner(true).legs(expr, onBoundary.Add(time.Hour), 12*time.Hour))
	})

	t.Run("counts one leg for a query that the range mapper cannot split", func(t *testing.T) {
		require.Equal(t, 1, planner(false).legs(syntax.MustParseExpr(`sum(absent_over_time({app="a"}[48h]))`), onBoundary, 12*time.Hour))
	})

	t.Run("counts one leg for an interval of 0", func(t *testing.T) {
		require.Equal(t, 1, planner(false).legs(syntax.MustParseExpr(`sum(count_over_time({app="a"}[48h]))`), onBoundary, 0))
	})
}

func TestCheckQuerierBytes(t *testing.T) {
	ctx := context.Background()
	planner := dataObjPlanner{cfg: testConfig, limits: fakeLimits{maxQuerierBytesRead: 1000}}
	plannedWith := func(query string, bytes uint64) plannedRequest {
		return plannedRequest{
			tenantIDs: []string{"1"},
			expr:      syntax.MustParseExpr(query),
			byGroup:   matcherStats{groups: []matcherGroupStats{{stats: &stats.Stats{Bytes: bytes}}}},
			plan:      queryPlan{interval: 12 * time.Hour, splits: 2, shards: 4},
		}
	}

	t.Run("accepts a shardable query whose bytes fit the limit over all its sub-queries", func(t *testing.T) {
		require.NoError(t, planner.checkQuerierBytes(ctx, plannedWith(streamFirstQuery, 8000)))
	})

	t.Run("rejects an unshardable query whose bytes fit the limit over its sub-queries but not over its splits", func(t *testing.T) {
		err := planner.checkQuerierBytes(ctx, plannedWith(`sum(absent_over_time({app="a"}[1m]))`, 8000))

		require.ErrorIs(t, err, logqlerr.ErrQuerierTooManyBytes)
	})

	t.Run("accepts any query when the tenant sets no limit", func(t *testing.T) {
		unlimited := dataObjPlanner{cfg: testConfig, limits: fakeLimits{}}

		require.NoError(t, unlimited.checkQuerierBytes(ctx, plannedWith(`sum(absent_over_time({app="a"}[1m]))`, math.MaxUint32)))
	})
}

func TestDataObjPlanner(t *testing.T) {
	const storageLag = 3 * time.Hour

	now := time.Now().UTC().Truncate(time.Hour)
	ctx := user.InjectOrgID(t.Context(), "1")

	// plannerConfig returns the config with the planner on. Results are cached when cacheResults
	// is set.
	plannerConfig := func(cacheResults bool) Config {
		cfg := testConfig
		cfg.CacheResults = cacheResults
		cfg.CacheIndexStatsResults = false
		cfg.CacheInstantMetricResults = false
		cfg.MaxRetries = 0
		cfg.ShardedQueries = true
		cfg.DataObjEnabled = true
		cfg.DataObjStorageLag = storageLag
		cfg.DataObjPlanner = DataObjPlannerConfig{Enabled: true, EntriesPerShard: 1000, BytesPerShard: 10_000, MaxRounds: 4}
		cfg.now = func() time.Time { return now }
		return cfg
	}
	// plannerLimits returns the limits of a tenant that reads data objects from 72h ago and has a
	// parallelism of 16. opts change the limits.
	plannerLimits := func(opts ...func(*fakeLimits)) Limits {
		limits := fakeLimits{
			maxSeries:               math.MaxInt32,
			maxQueryParallelism:     16,
			tsdbMaxQueryParallelism: 16,
			queryTimeout:            time.Minute,
			maxQueryLength:          72 * time.Hour,
			streamFirstEnabled:      map[string]bool{"1": true},
			dataObjQueryStartTime:   map[string]time.Time{"1": now.Add(-72 * time.Hour)},
		}
		for _, opt := range opts {
			opt(&limits)
		}
		return WithSplitByLimits(limits, time.Hour)
	}

	// newConfiguredHandler builds the query-range middleware with the planner on, over terminal.
	// configure changes the config, and opts change the limits.
	newConfiguredHandler := func(t *testing.T, terminal base.Handler, cacheResults bool, logger log.Logger, configure func(*Config), opts ...func(*fakeLimits)) base.Handler {
		t.Helper()
		cfg := plannerConfig(cacheResults)
		configure(&cfg)

		tripperware, stopper, err := NewMiddleware(cfg, testEngineOpts, nil, logger, plannerLimits(opts...), config.SchemaConfig{Configs: testSchemasTSDB}, nil, false, prometheus.NewRegistry(), constants.Loki)
		require.NoError(t, err)
		if stopper != nil {
			t.Cleanup(stopper.Stop)
		}
		return tripperware.Wrap(terminal)
	}
	newHandler := func(t *testing.T, terminal base.Handler, cacheResults bool, logger log.Logger, opts ...func(*fakeLimits)) base.Handler {
		t.Helper()
		return newConfiguredHandler(t, terminal, cacheResults, logger, func(*Config) {}, opts...)
	}
	requireBadRequest := func(t *testing.T, err error) {
		t.Helper()
		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok, "unexpected error %v", err)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
	}

	// The index stats middleware splits stats requests by time, so the fake index answers with
	// entries in proportion to the time of each request.
	entriesFor := func(r *logproto.IndexStatsRequest, entriesPerHour float64) uint64 {
		return uint64(entriesPerHour * r.Through.Sub(r.From).Hours())
	}

	// newRecordingTerminal answers index stats with entriesPerHour and queries with the test
	// matrix, and records the query requests.
	newRecordingTerminal := func(entriesPerHour float64) (base.Handler, *requestLog) {
		_, matrixHandler := promqlResult(matrix)
		_, vectorHandler := promqlResult(vector)
		requests := &requestLog{}
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			switch r := r.(type) {
			case *logproto.IndexStatsRequest:
				entries := entriesFor(r, entriesPerHour)
				return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Entries: entries, Bytes: entries * 100}}, nil
			case *LokiInstantRequest:
				requests.add(r)
				return vectorHandler.Do(ctx, r)
			default:
				requests.add(r)
				return matrixHandler.Do(ctx, r)
			}
		}), requests
	}
	// shardFactors returns the shard factor of each recorded request, by request type.
	shardFactors := func(t *testing.T, reqs []base.Request) []uint32 {
		t.Helper()
		out := make([]uint32, 0, len(reqs))
		for _, r := range reqs {
			var encoded []string
			switch r := r.(type) {
			case *LokiRequest:
				encoded = r.Shards
			case *LokiInstantRequest:
				encoded = r.Shards
			}
			require.Len(t, encoded, 1)
			shard, version, err := logql.ParseShard(encoded[0])
			require.NoError(t, err)
			require.Equal(t, logql.PowerOfTwoVersion, version)
			out = append(out, shard.PowerOfTwo.Of)
		}
		return out
	}
	queryRequests := func(l *requestLog) []base.Request {
		l.mtx.Lock()
		defer l.mtx.Unlock()
		return append([]base.Request(nil), l.requests...)
	}

	// The range ends one step before an hour boundary, 24h ago, inside the data-object range and
	// within one 12h window.
	rangeEnd := now.Add(-24 * time.Hour).Truncate(12 * time.Hour).Add(-time.Minute)
	rangeRequest := func(query string, length time.Duration) *LokiRequest {
		return &LokiRequest{
			Query: query, Plan: &plan.QueryPlan{AST: syntax.MustParseExpr(query)}, Limit: 1000, Step: 60000,
			StartTs: rangeEnd.Add(-length + time.Minute), EndTs: rangeEnd, Direction: logproto.FORWARD, Path: "/loki/api/v1/query_range",
		}
	}
	instantRequest := func(query string) *LokiInstantRequest {
		return &LokiInstantRequest{
			Query: query, Plan: &plan.QueryPlan{AST: syntax.MustParseExpr(query)}, Limit: 1000,
			TimeTs: rangeEnd, Direction: logproto.FORWARD, Path: "/loki/api/v1/query",
		}
	}

	t.Run("runs a small range query as one split of the minimum shards", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger())

		resp, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		require.NoError(t, err)
		reqs := queryRequests(requests)
		require.Len(t, reqs, 4)
		require.Equal(t, []uint32{4, 4, 4, 4}, shardFactors(t, reqs))
		for _, r := range reqs {
			require.True(t, r.(*LokiRequest).DataObjOptions.GetEligible())
		}
		require.Equal(t, int64(4), resp.(*LokiPromResponse).Statistics.Summary.Shards)
	})

	t.Run("cuts a long range query at 12h boundaries and shards each split by its entries", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(1300)
		handler := newHandler(t, terminal, false, log.NewNopLogger())

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 48*time.Hour))

		require.NoError(t, err)
		reqs := queryRequests(requests)
		starts := map[time.Time]int{}
		for i, f := range shardFactors(t, reqs) {
			require.Equal(t, uint32(16), f)
			starts[reqs[i].(*LokiRequest).StartTs]++
		}
		require.Len(t, starts, 4)
		for start, n := range starts {
			require.Equal(t, 16, n)
			if start != rangeRequest(streamFirstQuery, 48*time.Hour).StartTs {
				require.True(t, start.Equal(start.Truncate(12*time.Hour)), "split at %s is not on a 12h boundary", start)
			}
		}
	})

	t.Run("plans a query that reads lines from its index bytes", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(200)
		handler := newHandler(t, terminal, false, log.NewNopLogger())

		_, err := handler.Do(ctx, rangeRequest(`sum(count_over_time({app="a"} |= "x" [1m]))`, 6*time.Hour))

		require.NoError(t, err)
		require.Equal(t, []uint32{16}, dedupe(shardFactors(t, queryRequests(requests))))
	})

	t.Run("splits the range vector of an instant query into legs of 12h and shards each leg", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(50)
		handler := newHandler(t, terminal, false, log.NewNopLogger())

		_, err := handler.Do(ctx, instantRequest(`sum(count_over_time({app="a"}[48h]))`))

		require.NoError(t, err)
		reqs := queryRequests(requests)
		legs := map[string]int{}
		for _, r := range reqs {
			req, ok := r.(*LokiInstantRequest)
			require.True(t, ok, "unexpected request type %T", r)
			legs[req.Query+"@"+req.TimeTs.String()]++
		}
		require.GreaterOrEqual(t, len(legs), 4)
		for leg, n := range legs {
			require.Equal(t, 4, n, "shards of leg %s", leg)
			require.NotContains(t, leg, "[48h]", "the range vector was not split")
		}
		require.Equal(t, []uint32{4}, dedupe(shardFactors(t, reqs)))
	})

	t.Run("serves a repeated range query from the results cache", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, true, log.NewNopLogger())

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))
		require.NoError(t, err)
		first := len(queryRequests(requests))
		_, err = handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))
		require.NoError(t, err)

		require.Equal(t, 4, first)
		require.Len(t, queryRequests(requests), first, "the second query reached the queriers")
	})

	t.Run("keys the cached results of one-split range queries by their 12h window", func(t *testing.T) {
		terminal, _ := newRecordingTerminal(500)
		resultsCache := cache.NewMockCache()
		passthrough := base.MiddlewareFunc(func(next base.Handler) base.Handler { return next })
		tripperware, err := NewMetricTripperware(plannerConfig(true), testEngineOpts, log.NewNopLogger(), plannerLimits(), config.SchemaConfig{Configs: testSchemasTSDB},
			DefaultCodec, nil, resultsCache, nil, false, PrometheusExtractor{}, NewMetrics(prometheus.NewRegistry(), constants.Loki), passthrough, constants.Loki)
		require.NoError(t, err)
		handler := tripperware.Wrap(terminal)
		query := rangeRequest(streamFirstQuery, 6*time.Hour)
		earlier := query.WithStartEnd(query.StartTs.Add(-12*time.Hour), query.EndTs.Add(-12*time.Hour))

		_, err = handler.Do(ctx, query)
		require.NoError(t, err)
		_, err = handler.Do(ctx, earlier)
		require.NoError(t, err)

		require.Len(t, resultsCache.GetKeys(), 2)
	})

	t.Run("plans a query that reads no lines from its index entries, not its bytes", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		require.NoError(t, err)
		require.Equal(t, []uint32{4}, dedupe(shardFactors(t, queryRequests(requests))), "the bytes would give 32 shards")
		require.Contains(t, buf.String(), " work_per_shard=1000 ")
	})

	t.Run("runs a query that does not prefer data objects on the default path", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(ctx, rangeRequest(`sum(avg_over_time({app="a"} | logfmt | unwrap n [1m]))`, 6*time.Hour))

		require.NoError(t, err)
		require.NotContains(t, buf.String(), `msg="dataobj query plan"`)
		starts := map[time.Time]bool{}
		for _, r := range queryRequests(requests) {
			starts[r.GetStart()] = true
		}
		require.GreaterOrEqual(t, len(starts), 6, "the default path splits the 6h query by 1h")
	})

	t.Run("logs the plan of a planned query", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, _ := newRecordingTerminal(1700)
		handler := newHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		require.NoError(t, err)
		require.Contains(t, buf.String(), `msg="dataobj query plan"`)
		require.Contains(t, buf.String(), " index_entries=10")
		for _, kv := range []string{"reads_lines=false", "parallelism=16", "split_interval=12h0m0s", "splits=1", "shards=16", "sub_queries=16"} {
			require.Regexp(t, ` `+kv+`( |\n)`, buf.String())
		}
	})

	t.Run("rejects a plan whose sub-queries read more than max_querier_bytes_read", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQuerierBytesRead = 1000 })

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok, "unexpected error %v", err)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
		require.Empty(t, queryRequests(requests))
	})

	t.Run("checks max_query_bytes_read with the index stats of the plan, without a second lookup", func(t *testing.T) {
		statsRequests := func(t *testing.T, opts ...func(*fakeLimits)) int {
			t.Helper()
			terminal, _ := newRecordingTerminal(500)
			var count atomic.Int64
			counting := base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
				if _, ok := r.(*logproto.IndexStatsRequest); ok {
					count.Add(1)
				}
				return terminal.Do(ctx, r)
			})
			_, err := newHandler(t, counting, false, log.NewNopLogger(), opts...).Do(ctx, rangeRequest(streamFirstQuery, 48*time.Hour))
			require.NoError(t, err)
			return int(count.Load())
		}

		withoutLimit := statsRequests(t)
		withLimit := statsRequests(t, func(l *fakeLimits) { l.maxQueryBytesRead = math.MaxInt32 })

		require.Positive(t, withoutLimit)
		require.Equal(t, withoutLimit, withLimit)
	})

	t.Run("rejects a query that reads more than max_query_bytes_read", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQueryBytesRead = 1000 })

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok, "unexpected error %v", err)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
		require.Empty(t, queryRequests(requests))
	})

	t.Run("rejects a planned query whose wider query limits context reads more than max_query_bytes_read", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQueryBytesRead = 1_000_000 })
		req := rangeRequest(streamFirstQuery, 6*time.Hour)

		_, err := handler.Do(ctx, req)
		require.NoError(t, err, "the request alone fits the limit")
		before := len(queryRequests(requests))

		limitsCtx := querylimits.InjectQueryLimitsContextIntoContext(ctx, querylimits.Context{Expr: streamFirstQuery, From: req.EndTs.Add(-48 * time.Hour), To: req.EndTs})
		_, err = handler.Do(limitsCtx, req)

		requireBadRequest(t, err)
		require.Len(t, queryRequests(requests), before)
	})

	t.Run("rejects a query whose planned splits read more than max_query_bytes_read only with their re-reads", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(1300)
		// The query reads about 6.4 MB, and its 12h splits read about 6.8 MB together.
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQueryBytesRead = 6_600_000 })

		_, err := handler.Do(ctx, rangeRequest(`sum(count_over_time({app="a"}[1h]))`, 48*time.Hour))

		requireBadRequest(t, err)
		require.Empty(t, queryRequests(requests))
	})

	t.Run("counts the data that the planned splits read again against max_query_bytes_read, not that of the default splits", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, _ := newRecordingTerminal(1300)
		// The query reads about 6.4 MB. Its 12h splits read about 6.8 MB together, and the 1h splits
		// of the default path would read about 12.5 MB.
		handler := newHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)), func(l *fakeLimits) { l.maxQueryBytesRead = 9_000_000 })

		_, err := handler.Do(ctx, rangeRequest(`sum(count_over_time({app="a"}[1h]))`, 48*time.Hour))

		require.NoError(t, err)
		require.Contains(t, buf.String(), " split_interval=12h0m0s ")
	})

	t.Run("rejects an instant query that reads more than max_query_bytes_read", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQueryBytesRead = 1000 })

		_, err := handler.Do(ctx, instantRequest(`sum(count_over_time({app="a"}[6h]))`))

		requireBadRequest(t, err)
		require.Empty(t, queryRequests(requests))
	})

	t.Run("rejects an instant query whose sub-queries read more than max_querier_bytes_read", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewNopLogger(), func(l *fakeLimits) { l.maxQuerierBytesRead = 1000 })

		_, err := handler.Do(ctx, instantRequest(`sum(count_over_time({app="a"}[6h]))`))

		requireBadRequest(t, err)
		require.Empty(t, queryRequests(requests))
	})

	t.Run("keeps the cancellation of a query whose index stats lookup was canceled", func(t *testing.T) {
		terminal := base.HandlerFunc(func(context.Context, base.Request) (base.Response, error) {
			return nil, context.Canceled
		})
		handler := newHandler(t, terminal, false, log.NewNopLogger())

		_, err := handler.Do(ctx, rangeRequest(streamFirstQuery, 6*time.Hour))

		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("runs a query with a plan header on the override path, not the planner", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, requests := newRecordingTerminal(500)
		handler := newConfiguredHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)), func(cfg *Config) { cfg.DataObjPlanOverrideEnabled = true })

		_, err := handler.Do(httpreq.InjectHeader(ctx, DataObjPlanHeader, "shards=8"), rangeRequest(streamFirstQuery, 6*time.Hour))

		require.NoError(t, err)
		require.Equal(t, []uint32{8}, dedupe(shardFactors(t, queryRequests(requests))))
		require.NotContains(t, buf.String(), `msg="dataobj query plan"`)
	})

	t.Run("runs an instant query whose range vector is outside the data-object range on the default path", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, requests := newRecordingTerminal(500)
		handler := newHandler(t, terminal, false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))
		req := instantRequest(`sum(count_over_time({app="a"}[1h]))`)
		req.TimeTs = now

		_, err := handler.Do(ctx, req)

		require.NoError(t, err)
		require.NotContains(t, buf.String(), `msg="dataobj query plan"`)
		reqs := queryRequests(requests)
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			require.Empty(t, r.(*LokiInstantRequest).Shards, "the planner shards every query, and the default path does not shard this small one")
		}
	})

	t.Run("serves a repeated instant query from the results cache", func(t *testing.T) {
		terminal, requests := newRecordingTerminal(500)
		handler := newConfiguredHandler(t, terminal, false, log.NewNopLogger(), func(cfg *Config) { cfg.CacheInstantMetricResults = true })
		query := `sum(count_over_time({app="a"}[6h]))`

		_, err := handler.Do(ctx, instantRequest(query))
		require.NoError(t, err)
		first := len(queryRequests(requests))
		_, err = handler.Do(ctx, instantRequest(query))
		require.NoError(t, err)

		require.Equal(t, 4, first)
		require.Len(t, queryRequests(requests), first, "the second query reached the queriers")
	})

	t.Run("returns the same samples as the unsplit range and instant queries", func(t *testing.T) {
		streams := dataObjPlanTestStreams(rangeEnd.Add(-50*time.Hour), rangeEnd)
		engine := newDataObjPlanTestEngine(t, streams)
		terminal := func(entriesPerHour float64) base.Handler {
			return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
				if r, ok := r.(*logproto.IndexStatsRequest); ok {
					return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Entries: entriesFor(r, entriesPerHour)}}, nil
				}
				return engine.Do(ctx, r)
			})
		}

		for _, entriesPerHour := range []float64{0, 300, 30_000} {
			planned := newHandler(t, terminal(entriesPerHour), false, log.NewNopLogger())
			rangeQuery := rangeRequest(`sum by (pod) (count_over_time({app="a"}[5m]))`, 48*time.Hour)
			want, err := engine.Do(ctx, rangeQuery)
			require.NoError(t, err)
			got, err := planned.Do(ctx, rangeQuery)
			require.NoError(t, err)
			require.Equal(t, promSamples(t, want), promSamples(t, got), "range query with %v entries per hour", entriesPerHour)

			instantQuery := instantRequest(`sum by (pod) (count_over_time({app="a"}[36h]))`)
			want, err = engine.Do(ctx, instantQuery)
			require.NoError(t, err)
			got, err = planned.Do(ctx, instantQuery)
			require.NoError(t, err)
			require.Equal(t, promSamples(t, want), promSamples(t, got), "instant query with %v entries per hour", entriesPerHour)
		}

		var buf bytes.Buffer
		// A parallelism of 128 leaves room for more sub-queries than one split of 32 shards.
		planned := newHandler(t, terminal(2_000_000), false, log.NewLogfmtLogger(log.NewSyncWriter(&buf)), func(l *fakeLimits) {
			l.maxQueryParallelism, l.tsdbMaxQueryParallelism = 128, 128
		})
		shortQuery := rangeRequest(`sum by (pod) (count_over_time({app="a"}[5m]))`, 2*time.Hour)
		want, err := engine.Do(ctx, shortQuery)
		require.NoError(t, err)
		got, err := planned.Do(ctx, shortQuery)
		require.NoError(t, err)
		require.Equal(t, promSamples(t, want), promSamples(t, got), "heavy short range query")
		require.Contains(t, buf.String(), `msg="dataobj query plan"`)
		require.NotContains(t, buf.String(), " split_interval=12h0m0s ", "the heavy short query was not cut into shorter splits")
	})
}

// dedupe returns the distinct values of xs, sorted.
func dedupe(xs []uint32) []uint32 {
	seen := map[uint32]bool{}
	var out []uint32
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// promSamples returns the samples of a matrix or vector response by series, sorted by time.
func promSamples(t *testing.T, resp base.Response) map[string][]logproto.LegacySample {
	t.Helper()
	promResp, ok := resp.(*LokiPromResponse)
	require.True(t, ok, "unexpected response type %T", resp)
	out := map[string][]logproto.LegacySample{}
	for _, series := range promResp.Response.Data.Result {
		samples := append([]logproto.LegacySample(nil), series.Samples...)
		sort.Slice(samples, func(i, j int) bool { return samples[i].TimestampMs < samples[j].TimestampMs })
		out[logproto.FromLabelAdaptersToLabels(series.Labels).String()] = samples
	}
	return out
}
