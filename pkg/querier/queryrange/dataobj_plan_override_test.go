package queryrange

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	base "github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

func TestParseDataObjPlan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    dataObjPlan
		wantErr string
	}{
		{name: "reads every key", value: "splits=8,shards=16,parallelism=3", want: dataObjPlan{splits: 8, shards: 16, parallelism: 3}},
		{name: "reads the keys in any order", value: "parallelism=3,shards=16,splits=8", want: dataObjPlan{splits: 8, shards: 16, parallelism: 3}},
		{name: "accepts the largest shard factor", value: "shards=256", want: dataObjPlan{splits: 1, shards: 256, parallelism: 1}},
		{name: "rejects shards that are not a power of two", value: "shards=3", wantErr: "shards is 3, not a power of two from 1 to 256"},
		{name: "rejects shards above the largest shard factor", value: "shards=512", wantErr: "shards is 512, not a power of two from 1 to 256"},
		{name: "sets a missing key to 1", value: "shards=4", want: dataObjPlan{splits: 1, shards: 4, parallelism: 1}},
		{name: "ignores spaces around pairs", value: " splits=2 , shards=4 ", want: dataObjPlan{splits: 2, shards: 4, parallelism: 1}},
		{name: "accepts the largest value", value: fmt.Sprintf("splits=%d", maxDataObjPlanValue), want: dataObjPlan{splits: maxDataObjPlanValue, shards: 1, parallelism: 1}},
		{name: "rejects an unknown key", value: "splits=2,shard=4", wantErr: `unknown key "shard"`},
		{name: "rejects a repeated key", value: "splits=2,splits=4", wantErr: `key "splits" is repeated`},
		{name: "rejects a pair without a value", value: "splits", wantErr: `"splits" is not a key=value pair`},
		{name: "rejects an empty value", value: "", wantErr: `"" is not a key=value pair`},
		{name: "rejects a value of 0", value: "splits=0", wantErr: `value "0" of key "splits" is not an integer`},
		{name: "rejects a value above the largest value", value: fmt.Sprintf("shards=%d", maxDataObjPlanValue+1), wantErr: `of key "shards" is not an integer`},
		{name: "rejects a value that is not an integer", value: "parallelism=two", wantErr: `value "two" of key "parallelism" is not an integer`},
		{name: "accepts splits times shards at the sub-query limit", value: "splits=3125,shards=32", want: dataObjPlan{splits: 3125, shards: 32, parallelism: 1}},
		{name: "rejects splits times shards above the sub-query limit", value: "splits=3126,shards=32", wantErr: "splits times shards is 100032, above the limit of 100000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDataObjPlan(tc.value)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDataObjPlanSplitter(t *testing.T) {
	start := time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)

	// splitRanges returns the start and end of each split of a range request with a 1m step.
	splitRanges := func(t *testing.T, splits int, start, end time.Time) [][2]time.Time {
		t.Helper()
		reqs, enabled := dataObjPlanSplitter{splits: splits}.split(time.Time{}, nil, newRangeRequest(streamFirstQuery, start, end))
		require.True(t, enabled)
		out := make([][2]time.Time, 0, len(reqs))
		for _, req := range reqs {
			out = append(out, [2]time.Time{req.GetStart(), req.GetEnd()})
		}
		return out
	}

	t.Run("cuts the range into equal step-aligned splits that neither overlap nor leave gaps", func(t *testing.T) {
		got := splitRanges(t, 4, start, start.Add(4*time.Hour-time.Minute))

		require.Equal(t, [][2]time.Time{
			{start, start.Add(59 * time.Minute)},
			{start.Add(1 * time.Hour), start.Add(1*time.Hour + 59*time.Minute)},
			{start.Add(2 * time.Hour), start.Add(2*time.Hour + 59*time.Minute)},
			{start.Add(3 * time.Hour), start.Add(3*time.Hour + 59*time.Minute)},
		}, got)
	})

	t.Run("spreads the remaining steps so that splits differ by at most one step", func(t *testing.T) {
		got := splitRanges(t, 3, start, start.Add(9*time.Minute))

		require.Equal(t, [][2]time.Time{
			{start, start.Add(2 * time.Minute)},
			{start.Add(3 * time.Minute), start.Add(5 * time.Minute)},
			{start.Add(6 * time.Minute), start.Add(9 * time.Minute)},
		}, got)
	})

	t.Run("gives one split for each step when the range has fewer steps than splits", func(t *testing.T) {
		got := splitRanges(t, 10, start, start.Add(2*time.Minute))

		require.Equal(t, [][2]time.Time{
			{start, start},
			{start.Add(time.Minute), start.Add(time.Minute)},
			{start.Add(2 * time.Minute), start.Add(2 * time.Minute)},
		}, got)
	})

	t.Run("rounds the start down and the end up to the step", func(t *testing.T) {
		got := splitRanges(t, 1, start.Add(30*time.Second), start.Add(90*time.Second))

		require.Equal(t, [][2]time.Time{{start, start.Add(2 * time.Minute)}}, got)
	})

	t.Run("turns splitting off for a request that is not a range query", func(t *testing.T) {
		_, enabled := dataObjPlanSplitter{splits: 2}.split(time.Time{}, nil, newInstantRequest(streamFirstQuery, start))

		require.False(t, enabled)
	})
}

func TestDataObjPlanOverride(t *testing.T) {
	const storageLag = 3 * time.Hour

	now := time.Now().UTC().Truncate(time.Hour)
	tenantCtx := user.InjectOrgID(t.Context(), "1")
	withPlan := func(value string) context.Context {
		return httpreq.InjectHeader(tenantCtx, DataObjPlanHeader, value)
	}

	// newHandlerWithLogger builds the metric tripperware over the given terminal handler. The tenant reads
	// data objects from 72h ago, and its parallelism limit is 1, so a plan that runs more
	// sub-queries at once proves that the override ignores it.
	newHandlerWithLogger := func(t *testing.T, terminal base.Handler, logger log.Logger) base.Handler {
		t.Helper()

		cfg := testConfig
		cfg.CacheResults = false
		cfg.CacheIndexStatsResults = false
		cfg.CacheInstantMetricResults = false
		cfg.MaxRetries = 0
		cfg.ShardedQueries = true
		cfg.DataObjEnabled = true
		cfg.DataObjStorageLag = storageLag
		cfg.DataObjPlanOverrideEnabled = true
		cfg.now = func() time.Time { return now }

		limits := WithSplitByLimits(fakeLimits{
			maxSeries:               math.MaxInt32,
			maxQueryParallelism:     1,
			tsdbMaxQueryParallelism: 1,
			queryTimeout:            time.Minute,
			maxQueryLength:          72 * time.Hour,
			streamFirstEnabled:      map[string]bool{"1": true},
			dataObjQueryStartTime:   map[string]time.Time{"1": now.Add(-72 * time.Hour)},
		}, time.Hour)

		tripperware, stopper, err := NewMiddleware(cfg, testEngineOpts, nil, logger, limits, config.SchemaConfig{Configs: testSchemasTSDB}, nil, false, prometheus.NewRegistry(), constants.Loki)
		require.NoError(t, err)
		if stopper != nil {
			t.Cleanup(stopper.Stop)
		}
		return tripperware.Wrap(terminal)
	}
	newHandler := func(t *testing.T, terminal base.Handler) base.Handler {
		t.Helper()
		return newHandlerWithLogger(t, terminal, util_log.Logger)
	}

	// newRecordingTerminal answers index stats requests with 64 GiB and every other request with
	// the test matrix. It records the requests.
	newRecordingTerminal := func() (base.Handler, *requestLog) {
		_, matrixHandler := promqlResult(matrix)
		requests := &requestLog{}
		return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			requests.add(r)
			if _, ok := r.(*logproto.IndexStatsRequest); ok {
				return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 1 << 36}}, nil
			}
			return matrixHandler.Do(ctx, r)
		}), requests
	}
	newRecordingHandler := func(t *testing.T) (base.Handler, *requestLog) {
		t.Helper()
		terminal, requests := newRecordingTerminal()
		return newHandler(t, terminal), requests
	}

	insideStart, insideEnd := now.Add(-30*time.Hour), now.Add(-24*time.Hour)
	rangeRequest := func(query string) *LokiRequest {
		return &LokiRequest{
			Query:     query,
			Plan:      &plan.QueryPlan{AST: syntax.MustParseExpr(query)},
			Limit:     1000,
			Step:      60000,
			StartTs:   insideStart,
			EndTs:     insideEnd,
			Direction: logproto.FORWARD,
			Path:      "/loki/api/v1/query_range",
		}
	}
	indexStatsRequests := func(requests *requestLog) int {
		requests.mtx.Lock()
		defer requests.mtx.Unlock()
		var n int
		for _, r := range requests.requests {
			if _, ok := r.(*logproto.IndexStatsRequest); ok {
				n++
			}
		}
		return n
	}

	t.Run("sends splits times shards eligible sub-queries for a query that prefers data objects", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		resp, err := handler.Do(withPlan("splits=4,shards=8,parallelism=2"), rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		promResp, ok := resp.(*LokiPromResponse)
		require.True(t, ok, "unexpected response type %T", resp)
		require.Equal(t, int64(4), promResp.Statistics.Summary.Splits)
		require.Equal(t, int64(32), promResp.Statistics.Summary.Shards)
		require.Zero(t, indexStatsRequests(requests))
		subQueries := requests.rangeRequests()
		require.Len(t, subQueries, 32)
		shardsBySplit := map[time.Time]int{}
		for _, req := range subQueries {
			require.True(t, req.DataObjOptions.GetEligible())
			require.Len(t, req.Shards, 1)
			shard, version, err := logql.ParseShard(req.Shards[0])
			require.NoError(t, err)
			require.Equal(t, logql.PowerOfTwoVersion, version)
			require.Equal(t, uint32(8), shard.PowerOfTwo.Of)
			shardsBySplit[req.StartTs]++
		}
		require.Len(t, shardsBySplit, 4)
		for _, n := range shardsBySplit {
			require.Equal(t, 8, n)
		}
	})

	t.Run("rejects a shard count that is not a power of two as a bad request", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("shards=3"), rangeRequest(streamFirstQuery))

		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
		require.Empty(t, requests.rangeRequests())
	})

	t.Run("rejects splits shorter than the range vector as a bad request", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("splits=12"), rangeRequest(`sum(count_over_time({app="a"}[1h]))`))

		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
		require.Contains(t, string(resp.Body), "splits of 30m0s are shorter than the range vector of 1h0m0s")
		require.Empty(t, requests.rangeRequests())
	})

	t.Run("accepts splits as long as the range vector", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("splits=6"), rangeRequest(`sum(count_over_time({app="a"}[1h]))`))

		require.NoError(t, err)
		require.Len(t, requests.rangeRequests(), 6)
	})

	t.Run("logs one line with the plan and the actual splits and shards", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, _ := newRecordingTerminal()
		handler := newHandlerWithLogger(t, terminal, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(withPlan("splits=4,shards=8,parallelism=2"), rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		lines := dataObjPlanLogLines(buf.String())
		require.Len(t, lines, 1)
		for _, kv := range []string{"org_id=1", "plan_splits=4", "plan_shards=8", "plan_parallelism=2", "status=success", "splits=4", "shards=32", "total_bytes_processed=0"} {
			require.Contains(t, lines[0], " "+kv+" ")
		}
	})

	t.Run("logs one error line when a sub-query fails", func(t *testing.T) {
		var buf bytes.Buffer
		terminal := base.HandlerFunc(func(context.Context, base.Request) (base.Response, error) {
			return nil, errors.New("querier failed")
		})
		handler := newHandlerWithLogger(t, terminal, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(withPlan("splits=2,shards=2"), rangeRequest(streamFirstQuery))

		require.Error(t, err)
		lines := dataObjPlanLogLines(buf.String())
		require.Len(t, lines, 1)
		require.Contains(t, lines[0], " status=error ")
		require.Contains(t, lines[0], "querier failed")
	})

	t.Run("logs no plan line for a request without a plan", func(t *testing.T) {
		var buf bytes.Buffer
		terminal, _ := newRecordingTerminal()
		handler := newHandlerWithLogger(t, terminal, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))

		_, err := handler.Do(tenantCtx, rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		require.Empty(t, dataObjPlanLogLines(buf.String()))
	})

	t.Run("sends one unsharded sub-query for each split when the plan has one shard", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("splits=5"), rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		subQueries := requests.rangeRequests()
		require.Len(t, subQueries, 5)
		for _, req := range subQueries {
			require.Empty(t, req.Shards)
		}
	})

	t.Run("runs as many sub-queries at once as the parallelism of the plan, above the tenant limit", func(t *testing.T) {
		var inflight, maxInflight atomic.Int64
		handler := newHandler(t, base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
			n := inflight.Add(1)
			defer inflight.Add(-1)
			for {
				current := maxInflight.Load()
				if n <= current || maxInflight.CompareAndSwap(current, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			_, matrixHandler := promqlResult(matrix)
			return matrixHandler.Do(ctx, r)
		}))

		_, err := handler.Do(withPlan("splits=4,shards=8,parallelism=4"), rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		require.Equal(t, int64(4), maxInflight.Load())
	})

	t.Run("runs the default chain when the request has no plan", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(tenantCtx, rangeRequest(streamFirstQuery))

		require.NoError(t, err)
		require.NotZero(t, indexStatsRequests(requests))
	})

	t.Run("runs the default chain for a query that does not prefer data objects", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("splits=4,shards=8"), rangeRequest(`sum(avg_over_time({app="a"} | logfmt | unwrap n [1m]))`))

		require.NoError(t, err)
		require.NotZero(t, indexStatsRequests(requests))
	})

	t.Run("rejects a request with an invalid plan as a bad request", func(t *testing.T) {
		handler, requests := newRecordingHandler(t)

		_, err := handler.Do(withPlan("splits=4,shard=8"), rangeRequest(streamFirstQuery))

		resp, ok := httpgrpc.HTTPResponseFromError(err)
		require.True(t, ok)
		require.Equal(t, int32(http.StatusBadRequest), resp.Code)
		require.Empty(t, requests.rangeRequests())
	})

	t.Run("returns the same samples as the query without splits and shards", func(t *testing.T) {
		const query = `sum by (pod) (count_over_time({app="a"}[5m]))`
		handler := newHandler(t, newDataObjPlanTestEngine(t, dataObjPlanTestStreams(insideStart.Add(-10*time.Minute), insideEnd)))

		want := runDataObjPlanTestQuery(withPlan("splits=1,shards=1"), t, handler, rangeRequest(query))
		require.NotEmpty(t, want)
		for _, value := range []string{"splits=7,shards=4,parallelism=8", "splits=3,shards=2,parallelism=8"} {
			got := runDataObjPlanTestQuery(withPlan(value), t, handler, rangeRequest(query))
			require.Equal(t, want, got, "plan %s", value)
		}
	})
}

// dataObjPlanLogLines returns the lines of the logfmt output that the plan override logged.
func dataObjPlanLogLines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, `msg="dataobj plan override"`) {
			lines = append(lines, line+" ")
		}
	}
	return lines
}

// dataObjPlanTestStreams returns 16 streams of {app="a"} with one entry every 30 seconds from
// start to end. Each stream has its own pod label.
func dataObjPlanTestStreams(start, end time.Time) []logproto.Stream {
	streams := make([]logproto.Stream, 0, 16)
	for i := range 16 {
		ls := labels.FromStrings("app", "a", "pod", fmt.Sprintf("pod-%d", i))
		stream := logproto.Stream{Labels: ls.String(), Hash: labels.StableHash(ls)}
		for ts := start; !ts.After(end); ts = ts.Add(30 * time.Second) {
			stream.Entries = append(stream.Entries, logproto.Entry{Timestamp: ts, Line: "line"})
		}
		streams = append(streams, stream)
	}
	return streams
}

// newDataObjPlanTestEngine returns a terminal handler that runs each range or instant request with
// the LogQL engine over the streams of its shard. A stream belongs to a shard when the shard matches
// the stable hash of its labels, as in data objects.
func newDataObjPlanTestEngine(t *testing.T, streams []logproto.Stream) base.Handler {
	t.Helper()
	return base.HandlerFunc(func(ctx context.Context, r base.Request) (base.Response, error) {
		var (
			encodedShards []string
			unsharded     base.Request
			path          string
		)
		switch req := r.(type) {
		case *LokiRequest:
			encodedShards, path = req.Shards, req.Path
			c := *req
			c.Shards = nil
			unsharded = &c
		case *LokiInstantRequest:
			encodedShards, path = req.Shards, req.Path
			c := *req
			c.Shards = nil
			unsharded = &c
		default:
			return nil, fmt.Errorf("unexpected request type %T", r)
		}

		shards, _, err := logql.ParseShards(encodedShards)
		if err != nil {
			return nil, err
		}
		selected := streams
		if len(shards) > 0 {
			selected = nil
			for _, stream := range streams {
				if shards[0].Match(model.Fingerprint(stream.Hash)) {
					selected = append(selected, stream)
				}
			}
		}

		params, err := ParamsFromRequest(unsharded)
		if err != nil {
			return nil, err
		}
		res, err := logql.NewEngine(testEngineOpts, logql.NewMockQuerier(0, selected), logql.NoLimits, log.NewNopLogger()).Query(params).Exec(ctx)
		if err != nil {
			return nil, err
		}
		return shardedResponse(res, params, path)
	})
}

// runDataObjPlanTestQuery runs the request and returns its samples by series, sorted by labels.
func runDataObjPlanTestQuery(ctx context.Context, t *testing.T, handler base.Handler, req *LokiRequest) map[string][]logproto.LegacySample {
	t.Helper()

	resp, err := handler.Do(ctx, req)
	require.NoError(t, err)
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
