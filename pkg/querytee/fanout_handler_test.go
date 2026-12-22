package querytee

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querytee/comparator"
)

func TestFanOutHandler_Do(t *testing.T) {
	const (
		routeName     = "test_route"
		tenantID      = "test-tenant"
		primaryBody   = `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"backend":"1"},"values":[["1000000000","primary line"]]}]}}`
		secondaryBody = `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"backend":"2"},"values":[["1000000000","secondary line"]]}]}}`
		otherBody     = `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"backend":"3"},"values":[["1000000000","other line"]]}]}}`
	)

	req := &queryrange.LokiRequest{
		Query:   `{app="test"}`,
		StartTs: time.Now().Add(-1 * time.Hour),
		EndTs:   time.Now(),
		Limit:   100,
	}

	newHandlerWithConfig := func(cfg FanOutHandlerConfig, backends ...*ProxyBackend) *FanOutHandler {
		cfg.Backends = backends
		cfg.Codec = queryrange.DefaultCodec
		cfg.Metrics = NewProxyMetrics(prometheus.NewRegistry())
		cfg.RouteName = routeName
		if cfg.Logger == nil {
			cfg.Logger = log.NewNopLogger()
		}
		return NewFanOutHandler(cfg)
	}

	newHandlerWithLogger := func(logger log.Logger, comp comparator.ResponsesComparator, backends ...*ProxyBackend) *FanOutHandler {
		return newHandlerWithConfig(FanOutHandlerConfig{Logger: logger, Comparator: comp}, backends...)
	}

	newHandler := func(comp comparator.ResponsesComparator, backends ...*ProxyBackend) *FanOutHandler {
		return newHandlerWithLogger(log.NewNopLogger(), comp, backends...)
	}

	comparedCount := func(handler *FanOutHandler, backend *ProxyBackend, result, cause string) float64 {
		return prom_testutil.ToFloat64(handler.metrics.responsesComparedTotal.WithLabelValues(backend.name, backend.Alias(), routeName, result, cause, unknownIssuer, tenantID))
	}

	// bodyWithStats returns a response body whose stats carry the bytes processed, the queue time
	// in seconds and the number of entries that the given cache found.
	bodyWithStats := func(bytesProcessed, queueTime int, cache string, cacheEntriesFound int) string {
		return fmt.Sprintf(`{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"test"},"values":[["1000000000","line"]]}],"stats":{"summary":{"totalBytesProcessed":%d,"queueTime":%d},"cache":{%q:{"entriesFound":%d}}}}}`, bytesProcessed, queueTime, cache, cacheEntriesFound)
	}

	// bodyWithSummary returns a response body whose stats carry the given summary and the given
	// querier wall time in seconds.
	bodyWithSummary := func(summary string, querierWallTime float64) string {
		return fmt.Sprintf(`{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"test"},"values":[["1000000000","line"]]}],"stats":{"summary":%s,"querier":{"querierExecTime":%v}}}}`, summary, querierWallTime)
	}

	// statRatio returns the count and the sum of the observed ratios of a stat, bucketed by the
	// primary value of primaryBucketStat. It also checks the label names of the series.
	statRatio := func(t *testing.T, handler *FanOutHandler, stat, primaryBucketStat, primaryBucket, queriersLoadStatus, resultCacheStatus string) (uint64, float64) {
		t.Helper()

		ratio, err := handler.metrics.secondaryBackendStatsRatio.GetMetricWithLabelValues(routeName, stat, primaryBucketStat, primaryBucket, queriersLoadStatus, resultCacheStatus)
		require.NoError(t, err)
		var observed dto.Metric
		require.NoError(t, ratio.(prometheus.Metric).Write(&observed))
		labels := map[string]string{}
		for _, label := range observed.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		require.Equal(t, map[string]string{
			"route":                routeName,
			"stat":                 stat,
			"primary_bucket_stat":  primaryBucketStat,
			"primary_bucket":       primaryBucket,
			"queriers_load_status": queriersLoadStatus,
			"result_cache_status":  resultCacheStatus,
		}, labels)
		return observed.GetHistogram().GetSampleCount(), observed.GetHistogram().GetSampleSum()
	}

	t.Run("returns the primary response when the secondary backend answers first", func(t *testing.T) {
		handler := newHandler(nil,
			newTestBackend(t, "backend-1", RolePrimary, 50*time.Millisecond, http.StatusOK, primaryBody),
			newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody),
		)

		resp, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		lokiResp, ok := resp.(*queryrange.LokiResponse)
		require.True(t, ok)
		require.Len(t, lokiResp.Data.Result, 1)
		require.Contains(t, lokiResp.Data.Result[0].Labels, `backend="1"`)
		require.Equal(t, "primary line", lokiResp.Data.Result[0].Entries[0].Line)
	})

	t.Run("returns the primary response without waiting for a blocked secondary backend and compares the pair after the request context ends", func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		secondary := newTestBackendWithHandler(t, "backend-2", RoleSecondary, func(w http.ResponseWriter, _ *http.Request) {
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(secondaryBody))
		})
		handler := newHandler(&recordingComparator{},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, primaryBody),
			secondary,
		)
		ctx, cancel := context.WithCancel(user.InjectOrgID(t.Context(), tenantID))
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := handler.Do(ctx, req)
			done <- err
		}()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("Do did not return while the secondary backend was blocked")
		}

		cancel()
		unblock()
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("compares the secondary response with the primary response and ignores the other backends", func(t *testing.T) {
		comp := &recordingComparator{}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 30*time.Millisecond, http.StatusOK, secondaryBody)
		handler := newHandler(comp,
			newTestBackend(t, "backend-3", RoleOther, 0, http.StatusOK, otherBody),
			secondary,
			newTestBackend(t, "backend-1", RolePrimary, 100*time.Millisecond, http.StatusOK, primaryBody),
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, []comparedBodies{{expected: primaryBody, actual: secondaryBody}}, comp.recorded())
	})

	t.Run("returns the primary error and skips the comparison when the primary backend answers with an error status", func(t *testing.T) {
		comp := &recordingComparator{}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody)
		handler := newHandler(comp,
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusGatewayTimeout, ""),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.EqualError(t, err, "failed to decode response from backend-1: rpc error: code = Code(504) desc = ")
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonSkipped, "http_5xx") == 1 }, 5*time.Second, 10*time.Millisecond)
		require.Empty(t, comp.recorded())
	})

	t.Run("counts a match and observes the ratio of the bytes processed and the execution times when both backends answer", func(t *testing.T) {
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK,
			bodyWithSummary(`{"totalBytesProcessed":250,"totalLinesProcessed":300,"execTime":1,"queueTime":0.02,"splits":8,"shards":3}`, 3))
		handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK,
				bodyWithSummary(`{"totalBytesProcessed":1000,"totalLinesProcessed":400,"execTime":2,"queueTime":0.05,"splits":4}`, 12)),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
		for stat, tc := range map[string]struct {
			primaryBucket string
			expectedRatio float64
		}{
			"bytes_processed":   {primaryBucket: "less_than_1gb", expectedRatio: 0.25},
			"exec_time":         {primaryBucket: "1s_to_5s", expectedRatio: 0.5},
			"querier_wall_time": {primaryBucket: "10s_to_30s", expectedRatio: 0.25},
		} {
			count, sum := statRatio(t, handler, stat, stat, tc.primaryBucket, "both_idle", "both_miss")
			require.Equal(t, uint64(1), count, stat)
			require.InDelta(t, tc.expectedRatio, sum, 1e-9, stat)
		}
		count, sum := statRatio(t, handler, "exec_time", "bytes_processed", "less_than_1gb", "both_idle", "both_miss")
		require.Equal(t, uint64(1), count)
		require.InDelta(t, 0.5, sum, 1e-9)
		require.Equal(t, 4, prom_testutil.CollectAndCount(handler.metrics.secondaryBackendStatsRatio))
	})

	for name, tc := range map[string]struct {
		querierWallTime float64
		bucket          string
	}{
		"puts a primary querier wall time of 50 ms in the less_than_100ms bucket":    {querierWallTime: 0.05, bucket: "less_than_100ms"},
		"puts a primary querier wall time of 300 ms in the 100ms_to_500ms bucket":    {querierWallTime: 0.3, bucket: "100ms_to_500ms"},
		"puts a primary querier wall time of 800 ms in the 500ms_to_1s bucket":       {querierWallTime: 0.8, bucket: "500ms_to_1s"},
		"puts a primary querier wall time of 3 s in the 1s_to_5s bucket":             {querierWallTime: 3, bucket: "1s_to_5s"},
		"puts a primary querier wall time of 7 s in the 5s_to_10s bucket":            {querierWallTime: 7, bucket: "5s_to_10s"},
		"puts a primary querier wall time of 20 s in the 10s_to_30s bucket":          {querierWallTime: 20, bucket: "10s_to_30s"},
		"puts a primary querier wall time of 45 s in the 30s_to_60s bucket":          {querierWallTime: 45, bucket: "30s_to_60s"},
		"puts a primary querier wall time of exactly 60 s in the 30s_to_60s bucket":  {querierWallTime: 60, bucket: "30s_to_60s"},
		"puts a primary querier wall time of 61 s in the 1m_to_5m bucket":            {querierWallTime: 61, bucket: "1m_to_5m"},
		"puts a primary querier wall time of exactly 5 min in the 1m_to_5m bucket":   {querierWallTime: 300, bucket: "1m_to_5m"},
		"puts a primary querier wall time of 10 min in the 5m_to_30m bucket":         {querierWallTime: 600, bucket: "5m_to_30m"},
		"puts a primary querier wall time of exactly 30 min in the 5m_to_30m bucket": {querierWallTime: 1800, bucket: "5m_to_30m"},
		"puts a primary querier wall time of 31 min in the more_than_30m bucket":     {querierWallTime: 1860, bucket: "more_than_30m"},
	} {
		t.Run(name, func(t *testing.T) {
			secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, bodyWithSummary(`{}`, tc.querierWallTime))
			handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
				newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, bodyWithSummary(`{}`, tc.querierWallTime)),
				secondary,
			)

			_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

			require.NoError(t, err)
			require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
			count, sum := statRatio(t, handler, "querier_wall_time", "querier_wall_time", tc.bucket, "both_idle", "both_miss")
			require.Equal(t, uint64(1), count)
			require.InDelta(t, 1, sum, 1e-9)
			require.Equal(t, 1, prom_testutil.CollectAndCount(handler.metrics.secondaryBackendStatsRatio))
		})
	}

	for name, tc := range map[string]struct {
		summary, stat, bucket string
	}{
		"puts a primary of 0.5 GB in the less_than_1gb bytes bucket":           {summary: `{"totalBytesProcessed":500000000}`, stat: "bytes_processed", bucket: "less_than_1gb"},
		"puts a primary of exactly 1 GB in the less_than_1gb bytes bucket":     {summary: `{"totalBytesProcessed":1000000000}`, stat: "bytes_processed", bucket: "less_than_1gb"},
		"puts a primary just above 1 GB in the 1gb_to_10gb bytes bucket":       {summary: `{"totalBytesProcessed":1000000001}`, stat: "bytes_processed", bucket: "1gb_to_10gb"},
		"puts a primary of exactly 10 GB in the 1gb_to_10gb bytes bucket":      {summary: `{"totalBytesProcessed":10000000000}`, stat: "bytes_processed", bucket: "1gb_to_10gb"},
		"puts a primary of 50 GB in the 10gb_to_100gb bytes bucket":            {summary: `{"totalBytesProcessed":50000000000}`, stat: "bytes_processed", bucket: "10gb_to_100gb"},
		"puts a primary of 500 GB in the 100gb_to_1tb bytes bucket":            {summary: `{"totalBytesProcessed":500000000000}`, stat: "bytes_processed", bucket: "100gb_to_1tb"},
		"puts a primary of exactly 1 TB in the 100gb_to_1tb bytes bucket":      {summary: `{"totalBytesProcessed":1000000000000}`, stat: "bytes_processed", bucket: "100gb_to_1tb"},
		"puts a primary of 2 TB in the more_than_1tb bytes bucket":             {summary: `{"totalBytesProcessed":2000000000000}`, stat: "bytes_processed", bucket: "more_than_1tb"},
		"puts a primary of 50 ms in the less_than_100ms execution time bucket": {summary: `{"execTime":0.05}`, stat: "exec_time", bucket: "less_than_100ms"},
		"puts a primary of 300 ms in the 100ms_to_500ms execution bucket":      {summary: `{"execTime":0.3}`, stat: "exec_time", bucket: "100ms_to_500ms"},
		"puts a primary of 800 ms in the 500ms_to_1s execution time bucket":    {summary: `{"execTime":0.8}`, stat: "exec_time", bucket: "500ms_to_1s"},
		"puts a primary of 3 s in the 1s_to_5s execution time bucket":          {summary: `{"execTime":3}`, stat: "exec_time", bucket: "1s_to_5s"},
		"puts a primary of 7 s in the 5s_to_10s execution time bucket":         {summary: `{"execTime":7}`, stat: "exec_time", bucket: "5s_to_10s"},
		"puts a primary of 20 s in the 10s_to_30s execution time bucket":       {summary: `{"execTime":20}`, stat: "exec_time", bucket: "10s_to_30s"},
		"puts a primary of 45 s in the 30s_to_60s execution time bucket":       {summary: `{"execTime":45}`, stat: "exec_time", bucket: "30s_to_60s"},
		"puts a primary of exactly 60 s in the 30s_to_60s execution bucket":    {summary: `{"execTime":60}`, stat: "exec_time", bucket: "30s_to_60s"},
		"puts a primary of 61 s in the more_than_60s execution time bucket":    {summary: `{"execTime":61}`, stat: "exec_time", bucket: "more_than_60s"},
	} {
		t.Run(name, func(t *testing.T) {
			secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, bodyWithSummary(tc.summary, 0))
			handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
				newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, bodyWithSummary(tc.summary, 0)),
				secondary,
			)

			_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

			require.NoError(t, err)
			require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
			count, sum := statRatio(t, handler, tc.stat, tc.stat, tc.bucket, "both_idle", "both_miss")
			require.Equal(t, uint64(1), count)
			require.InDelta(t, 1, sum, 1e-9)
			expectedSeries := 1
			if tc.stat == "exec_time" {
				expectedSeries = 2
			}
			require.Equal(t, expectedSeries, prom_testutil.CollectAndCount(handler.metrics.secondaryBackendStatsRatio))
		})
	}

	for name, tc := range map[string]struct {
		primarySummary, secondarySummary string
		bucket                           string
		expectedRatio                    float64
		expectedSeries                   int
	}{
		"puts the execution time ratio in the bucket of the primary bytes and not of the secondary bytes": {
			primarySummary:   `{"totalBytesProcessed":50000000000,"execTime":1}`,
			secondarySummary: `{"totalBytesProcessed":500000000,"execTime":1}`,
			bucket:           "10gb_to_100gb", expectedRatio: 1, expectedSeries: 3,
		},
		"puts the execution time ratio in the zero bucket and skips the bytes ratio when the primary processed no bytes": {
			primarySummary:   `{"execTime":2}`,
			secondarySummary: `{"totalBytesProcessed":500000000,"execTime":1}`,
			bucket:           "zero", expectedRatio: 0.5, expectedSeries: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, bodyWithSummary(tc.secondarySummary, 0))
			handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
				newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, bodyWithSummary(tc.primarySummary, 0)),
				secondary,
			)

			_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

			require.NoError(t, err)
			require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
			count, sum := statRatio(t, handler, "exec_time", "bytes_processed", tc.bucket, "both_idle", "both_miss")
			require.Equal(t, uint64(1), count)
			require.InDelta(t, tc.expectedRatio, sum, 1e-9)
			require.Equal(t, tc.expectedSeries, prom_testutil.CollectAndCount(handler.metrics.secondaryBackendStatsRatio))
		})
	}

	for name, tc := range map[string]struct {
		primaryBody, secondaryBody  string
		expectedLoad, expectedCache string
	}{
		"labels the ratios primary_busy and primary_hit when only the primary queued the query and found a cached entry": {
			primaryBody: bodyWithStats(1000, 1, "result", 1), secondaryBody: bodyWithStats(500, 0, "result", 0),
			expectedLoad: "primary_busy", expectedCache: "primary_hit",
		},
		"labels the ratios secondary_busy and secondary_hit when only the secondary queued the query and found a cached entry": {
			primaryBody: bodyWithStats(1000, 0, "result", 0), secondaryBody: bodyWithStats(500, 1, "result", 1),
			expectedLoad: "secondary_busy", expectedCache: "secondary_hit",
		},
		"labels the ratios both_busy and both_hit when both backends queued the query and found a cached entry": {
			primaryBody: bodyWithStats(1000, 1, "result", 1), secondaryBody: bodyWithStats(500, 1, "result", 1),
			expectedLoad: "both_busy", expectedCache: "both_hit",
		},
		"labels the ratios both_hit when the primary found an entry in the instant metric results cache and the secondary in the range results cache": {
			primaryBody: bodyWithStats(1000, 0, "instantMetricResult", 1), secondaryBody: bodyWithStats(500, 0, "result", 1),
			expectedLoad: "both_idle", expectedCache: "both_hit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, tc.secondaryBody)
			handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
				newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, tc.primaryBody),
				secondary,
			)

			_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

			require.NoError(t, err)
			require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
			count, sum := statRatio(t, handler, "bytes_processed", "bytes_processed", "less_than_1gb", tc.expectedLoad, tc.expectedCache)
			require.Equal(t, uint64(1), count)
			require.InDelta(t, 0.5, sum, 1e-9)
		})
	}

	t.Run("counts a failed pair with the compare_error cause when the comparator fails", func(t *testing.T) {
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody)
		handler := newHandler(staticComparator{err: errors.New("cannot compare")},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, primaryBody),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonFailed, causeCompareError) == 1 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("counts a failed pair with the cause of the failure when the secondary backend answers with an error status", func(t *testing.T) {
		logs := &syncBuffer{}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusBadRequest, "invalid query")
		handler := newHandlerWithLogger(log.NewLogfmtLogger(logs), &recordingComparator{},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, bodyWithStats(1000, 0, "result", 0)),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonFailed, "http_4xx") == 1 }, 5*time.Second, 10*time.Millisecond)
		count, _ := statRatio(t, handler, "bytes_processed", "bytes_processed", "less_than_1gb", "both_idle", "both_miss")
		require.Zero(t, count)
		require.Contains(t, logs.String(), "secondary_err=")
		require.Contains(t, logs.String(), "desc = invalid query")
	})

	t.Run("counts a failed pair with the transport cause when the secondary backend refuses the connection", func(t *testing.T) {
		closed := httptest.NewServer(nil)
		closedURL, err := url.Parse(closed.URL)
		require.NoError(t, err)
		closed.Close()
		secondary, err := NewProxyBackend("backend-2", closedURL, time.Second, RoleSecondary)
		require.NoError(t, err)
		handler := newHandler(&recordingComparator{},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, primaryBody),
			secondary,
		)

		_, err = handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonFailed, "transport") == 1 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("returns the primary error and counts a skipped pair with the timeout cause when the primary backend times out", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		primary := newTestBackendWithHandler(t, "backend-1", RolePrimary, func(http.ResponseWriter, *http.Request) { <-release })
		primary.timeout = 50 * time.Millisecond
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody)
		handler := newHandler(&recordingComparator{}, primary, secondary)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonSkipped, "timeout") == 1 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("logs a mismatch at the warn level and the compared pair with the stats of both backends", func(t *testing.T) {
		logs := &syncBuffer{}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, bodyWithStats(500, 0, "result", 0))
		handler := newHandlerWithLogger(log.NewLogfmtLogger(logs), staticComparator{
			summary: &comparator.ComparisonSummary{MismatchCause: comparator.CauseSampleValueMismatch},
			err:     comparator.ErrComparisonMismatch,
		},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, bodyWithStats(1000, 0, "result", 0)),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return comparedCount(handler, secondary, comparisonMismatch, comparator.CauseSampleValueMismatch) == 1
		}, 5*time.Second, 10*time.Millisecond)
		output := logs.String()
		for _, expected := range []string{
			`level=warn msg="compared responses were not equal"`,
			`msg="secondary pair"`,
			"route=test_route",
			"tenant=test-tenant",
			"result=mismatch",
			"cause=sample_value_mismatch",
			"returned_backend=primary",
			"primary_bytes_processed=1000",
			"secondary_bytes_processed=500",
		} {
			require.Contains(t, output, expected)
		}
		count, sum := statRatio(t, handler, "bytes_processed", "bytes_processed", "less_than_1gb", "both_idle", "both_miss")
		require.Equal(t, uint64(1), count)
		require.InDelta(t, 0.5, sum, 1e-9)
	})

	t.Run("observes the ratio of the stats of a metric query", func(t *testing.T) {
		const query = `sum(count_over_time({app="a"}[5m]))`
		metricReq := &queryrange.LokiRequest{
			Query:   query,
			Plan:    &plan.QueryPlan{AST: syntax.MustParseExpr(query)},
			StartTs: time.Now().Add(-1 * time.Hour),
			EndTs:   time.Now(),
		}
		matrixBody := func(bytesProcessed int) string {
			return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[],"stats":{"summary":{"totalBytesProcessed":%d}}}}`, bytesProcessed)
		}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, matrixBody(500))
		handler := newHandler(staticComparator{summary: &comparator.ComparisonSummary{}},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, matrixBody(1000)),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), metricReq)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
		count, sum := statRatio(t, handler, "bytes_processed", "bytes_processed", "less_than_1gb", "both_idle", "both_miss")
		require.Equal(t, uint64(1), count)
		require.InDelta(t, 0.5, sum, 1e-9)
	})

	type answer struct {
		delay  time.Duration
		status int
	}
	const slow = 250 * time.Millisecond
	// bodyOf returns the body of an answer. An answer with a status other than 200 has no body.
	bodyOf := func(a answer, successBody string) string {
		if a.status == http.StatusOK {
			return successBody
		}
		return ""
	}
	var (
		fastOK       = answer{delay: 0, status: http.StatusOK}
		slowOK       = answer{delay: slow, status: http.StatusOK}
		fast400      = answer{delay: 0, status: http.StatusBadRequest}
		fast500      = answer{delay: 0, status: http.StatusInternalServerError}
		fast503      = answer{delay: 0, status: http.StatusServiceUnavailable}
		slow500      = answer{delay: slow, status: http.StatusInternalServerError}
		primaryErr   = "failed to decode response from backend-1: rpc error: code = Code(500) desc = "
		secondaryErr = "failed to decode response from backend-2: rpc error: code = Code(500) desc = "
	)
	for name, tc := range map[string]struct {
		strategy                   ResponseSelectionStrategy
		secondaryBackendStrategy   SelectionStrategy
		primary, secondary         answer
		expectedLine, expectedFail string
		expectedStatus             int
	}{
		"returns the secondary response when the strategy is secondary and the primary backend answers first": {
			strategy: secondaryResponseStrategy{}, primary: fastOK, secondary: slowOK,
			expectedLine: "secondary line",
		},
		"returns the secondary error when the strategy is secondary and the secondary backend fails": {
			strategy: secondaryResponseStrategy{}, primary: fastOK, secondary: fast500,
			expectedFail: secondaryErr, expectedStatus: http.StatusInternalServerError,
		},
		"returns the secondary response when the strategy is fastest and the primary backend fails before the secondary backend answers": {
			strategy: fastestResponseStrategy{}, primary: fast500, secondary: slowOK,
			expectedLine: "secondary line",
		},
		"returns the primary response when the strategy is fastest and the secondary backend answers with a 4xx before the primary backend answers": {
			strategy: fastestResponseStrategy{}, primary: slowOK, secondary: fast400,
			expectedLine: "primary line",
		},
		"returns the primary error when the strategy is fastest and both backends fail and the primary backend fails last": {
			strategy: fastestResponseStrategy{}, primary: slow500, secondary: fast503,
			expectedFail: primaryErr, expectedStatus: http.StatusInternalServerError,
		},
		"returns the primary error when the strategy is fastest and both backends fail and the primary backend fails first": {
			strategy: fastestResponseStrategy{}, primary: fast500, secondary: slow500,
			expectedFail: primaryErr, expectedStatus: http.StatusInternalServerError,
		},
		"returns the primary error when the strategy is fastest, the secondary backend strategy keeps the request off the secondary backend and the primary backend fails": {
			strategy: fastestResponseStrategy{}, secondaryBackendStrategy: declineAllStrategy{}, primary: fast500, secondary: fastOK,
			expectedFail: primaryErr, expectedStatus: http.StatusInternalServerError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			handler := newHandlerWithConfig(FanOutHandlerConfig{
				ResponseSelectionStrategy: tc.strategy,
				SecondaryBackendStrategy:  tc.secondaryBackendStrategy,
			},
				newTestBackend(t, "backend-1", RolePrimary, tc.primary.delay, tc.primary.status, bodyOf(tc.primary, primaryBody)),
				newTestBackend(t, "backend-2", RoleSecondary, tc.secondary.delay, tc.secondary.status, bodyOf(tc.secondary, secondaryBody)),
			)

			resp, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

			if tc.expectedFail != "" {
				require.EqualError(t, err, tc.expectedFail)
				failure, ok := resp.(*NonDecodableResponse)
				require.True(t, ok)
				require.Equal(t, tc.expectedStatus, failure.StatusCode)
				return
			}
			require.NoError(t, err)
			lokiResp, ok := resp.(*queryrange.LokiResponse)
			require.True(t, ok)
			require.Equal(t, tc.expectedLine, lokiResp.Data.Result[0].Entries[0].Line)
		})
	}

	t.Run("returns the first success without waiting for a blocked backend when the strategy is fastest", func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		primary := newTestBackendWithHandler(t, "backend-1", RolePrimary, func(w http.ResponseWriter, _ *http.Request) {
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(primaryBody))
		})
		handler := newHandlerWithConfig(FanOutHandlerConfig{ResponseSelectionStrategy: fastestResponseStrategy{}},
			primary,
			newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody),
		)

		type outcome struct {
			resp queryrangebase.Response
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			resp, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)
			done <- outcome{resp: resp, err: err}
		}()

		select {
		case got := <-done:
			require.NoError(t, got.err)
			lokiResp, ok := got.resp.(*queryrange.LokiResponse)
			require.True(t, ok)
			require.Equal(t, "secondary line", lokiResp.Data.Result[0].Entries[0].Line)
		case <-time.After(3 * time.Second):
			t.Fatal("Do did not return while the primary backend was blocked")
		}
	})

	t.Run("compares the secondary response with the primary response and logs returned_backend=secondary when the strategy is secondary", func(t *testing.T) {
		logs := &syncBuffer{}
		comp := &recordingComparator{}
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 0, http.StatusOK, secondaryBody)
		handler := newHandlerWithConfig(FanOutHandlerConfig{
			ResponseSelectionStrategy: secondaryResponseStrategy{},
			Comparator:                comp,
			Logger:                    log.NewLogfmtLogger(logs),
		},
			newTestBackend(t, "backend-1", RolePrimary, 0, http.StatusOK, primaryBody),
			secondary,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, []comparedBodies{{expected: primaryBody, actual: secondaryBody}}, comp.recorded())
		require.Contains(t, logs.String(), "returned_backend=secondary")
	})

	t.Run("counts only the picked response in the responses total when the strategy is fastest and a backend with the \"other\" role answers first", func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		secondary := newTestBackend(t, "backend-2", RoleSecondary, 50*time.Millisecond, http.StatusOK, secondaryBody)
		primary := newTestBackendWithHandler(t, "backend-1", RolePrimary, func(w http.ResponseWriter, _ *http.Request) {
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(primaryBody))
		})
		other := newTestBackend(t, "backend-3", RoleOther, 0, http.StatusOK, otherBody)
		handler := newHandlerWithConfig(FanOutHandlerConfig{ResponseSelectionStrategy: fastestResponseStrategy{}, Comparator: &recordingComparator{}},
			primary, secondary, other,
		)

		_, err := handler.Do(user.InjectOrgID(t.Context(), tenantID), req)
		unblock()

		require.NoError(t, err)
		require.Eventually(t, func() bool { return comparedCount(handler, secondary, comparisonMatch, "") == 1 }, 5*time.Second, 10*time.Millisecond)
		for backend, expected := range map[*ProxyBackend]float64{primary: 0, secondary: 1, other: 0} {
			require.Equal(t, expected, prom_testutil.ToFloat64(handler.metrics.responsesTotal.WithLabelValues(backend.name, backend.Alias(), http.MethodGet, routeName, unknownIssuer)), backend.name)
		}
	})
}

func TestTenantLabel(t *testing.T) {
	t.Run("returns the tenant ID of a single-tenant request", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), "tenant1")

		require.Equal(t, "tenant1", tenantLabel(ctx))
	})

	t.Run("returns the sorted tenant IDs without duplicates, joined by a pipe, for a multi-tenant request", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), "tenant2|tenant1|tenant2")

		require.Equal(t, "tenant1|tenant2", tenantLabel(ctx))
	})

	t.Run("returns the unknown tenant when the context has no tenant ID", func(t *testing.T) {
		require.Equal(t, unknownTenant, tenantLabel(t.Context()))
	})
}

func newTestBackend(t *testing.T, name string, role BackendRole, delay time.Duration, status int, body string) *ProxyBackend {
	t.Helper()

	return newTestBackendWithHandler(t, name, role, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func newTestBackendWithHandler(t *testing.T, name string, role BackendRole, handler http.HandlerFunc) *ProxyBackend {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	backend, err := NewProxyBackend(name, serverURL, 5*time.Second, role)
	require.NoError(t, err)
	return backend
}

type recordingComparator struct {
	mu    sync.Mutex
	calls []comparedBodies
}

type comparedBodies struct {
	expected string
	actual   string
}

func (c *recordingComparator) Compare(expected, actual []byte, _ time.Time) (*comparator.ComparisonSummary, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, comparedBodies{expected: string(expected), actual: string(actual)})
	return &comparator.ComparisonSummary{}, nil
}

func (c *recordingComparator) recorded() []comparedBodies {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.calls)
}

// syncBuffer is a buffer that the goroutine of the comparison and the test can use at the same time.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// staticComparator returns a fixed comparison outcome.
type staticComparator struct {
	summary *comparator.ComparisonSummary
	err     error
}

func (c staticComparator) Compare(_, _ []byte, _ time.Time) (*comparator.ComparisonSummary, error) {
	return c.summary, c.err
}

// declineAllStrategy keeps every request off the secondary backend.
type declineAllStrategy struct{}

func (declineAllStrategy) Select(_ []string, _ queryrangebase.Request) Selection {
	return Selection{Selected: false, Reason: "declined"}
}
