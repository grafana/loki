package queryfrontend

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

func TestSplitHintResolver(t *testing.T) {
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	query := `{app="api"} |= "timeout"`
	// Three hourly splits. The last ends after the ingester cutoff.
	splits := []queryrangebase.Request{
		newTestLokiRequest(query, ts.Add(-3*time.Hour), ts.Add(-2*time.Hour)),
		newTestLokiRequest(query, ts.Add(-2*time.Hour), ts.Add(-time.Hour)),
		newTestLokiRequest(query, ts.Add(-time.Hour), ts),
	}
	cutoff := ts.Add(-30 * time.Minute)
	hint := hintprovider.HintTimeRange{Start: ts.Add(-150 * time.Minute), End: ts.Add(-140 * time.Minute)}
	// lookup returns a running lookup that searches from the first split's start
	// to the cutoff.
	lookup := func(r *hintPrefetchResult) *hintPrefetchResult {
		r.ingesterCutoff, r.lookupStart, r.lookupEnd = cutoff, ts.Add(-3*time.Hour), cutoff
		r.done = make(chan struct{})
		return r
	}
	done := func(r *hintPrefetchResult) *hintPrefetchResult {
		close(r.done)
		return r
	}

	for _, tc := range []struct {
		name string
		// result's lookup is still running unless done closes it.
		result   *hintPrefetchResult
		canceled bool
		want     []queryrange.SplitHints
		wantOK   bool
		wantErr  error
		// wantWait reports that Resolve waits for the running lookup.
		wantWait bool
	}{
		{
			name:   "narrows, skips, and reads the ingester window in full",
			result: done(lookup(&hintPrefetchResult{ranges: []hintprovider.HintTimeRange{hint}})),
			want: []queryrange.SplitHints{
				{Ranges: []logproto.HintTimeRange{{Start: hint.Start, End: hint.End}}},
				{},
				{Full: true},
			},
			wantOK: true,
		},
		{
			// A split of a wider query limits context can start before the lookup.
			// A missing hint there is not a miss.
			name: "a split outside the lookup is read in full",
			result: done(func() *hintPrefetchResult {
				r := lookup(&hintPrefetchResult{ranges: []hintprovider.HintTimeRange{hint}})
				r.lookupStart = ts.Add(-2 * time.Hour)
				return r
			}()),
			want:   []queryrange.SplitHints{{Full: true}, {}, {Full: true}},
			wantOK: true,
		},
		{
			name:   "splits that pass through before the lookup do not wait for it",
			result: &hintPrefetchResult{ingesterCutoff: ts.Add(-4 * time.Hour), done: make(chan struct{})},
		},
		{
			name:   "a lookup error narrows nothing",
			result: done(lookup(&hintPrefetchResult{err: errors.New("lookup failed")})),
		},
		{
			// The first split of a query group looks up the group with a deadline of
			// its own, which can pass while the query still runs.
			name:   "a group lookup past its deadline narrows nothing",
			result: done(lookup(&hintPrefetchResult{err: context.DeadlineExceeded})),
		},
		{
			name:     "a lookup that times out narrows nothing",
			result:   lookup(&hintPrefetchResult{}),
			wantWait: true,
		},
		{
			name:     "a canceled query returns the cancellation",
			result:   lookup(&hintPrefetchResult{}),
			canceled: true,
			wantErr:  context.Canceled,
			wantWait: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}

			hints, ok, err := splitHintResolver{result: tc.result, hintTimeout: 10 * time.Millisecond}.Resolve(ctx, splits)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				require.Equal(t, tc.want, hints)
			}
			require.Equal(t, tc.wantWait, tc.result.wait.duration(time.Now()) > 0, "waits for the lookup")
		})
	}
}

func TestPrefetch_PublishesSplitHintResolver(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	hint := hintprovider.HintTimeRange{Start: now.Add(-45 * time.Minute), End: now.Add(-30 * time.Minute)}
	query := `{job="test"} |= "timeout"`
	cfg := Config{NgramLength: 6, HintTimeout: time.Second}
	live := mockLimits{modes: map[string]Mode{"test": ModeLive}, defaultMinQueryBytes: 1}

	// resolveFrom runs a query through the prefetch handler. When the handler
	// publishes a resolver, it asks it about the whole query.
	resolveFrom := func(t *testing.T, hp *mockHintProvider, cfg Config, limits mockLimits, from, through time.Time) (hints []queryrange.SplitHints, ok, published bool) {
		t.Helper()
		next := queryrangebase.HandlerFunc(func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
			if _, isStats := req.(*logproto.IndexStatsRequest); isStats {
				return &queryrange.IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 1000}}, nil
			}
			resolver := queryrange.SplitHintResolverFromContext(ctx)
			published = resolver != nil
			if published {
				var err error
				hints, ok, err = resolver.Resolve(ctx, []queryrangebase.Request{req})
				require.NoError(t, err)
			}
			return emptyStreamResponse(), nil
		})
		_, err := prefetchMiddlewareForTest(hp, cfg, limits, newTestMetrics(), nil).Wrap(next).Do(testTenantContext(), newTestLokiRequest(query, from, through))
		require.NoError(t, err)
		return hints, ok, published
	}

	t.Run("a live lookup publishes the hints the filter plans", func(t *testing.T) {
		hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{hint}}}
		hints, ok, published := resolveFrom(t, hp, cfg, live, now.Add(-time.Hour), now)
		require.True(t, published)
		require.True(t, ok)
		require.Equal(t, []queryrange.SplitHints{{Ranges: []logproto.HintTimeRange{{Start: hint.Start, End: hint.End}}}}, hints)
	})

	t.Run("dry-run does not publish", func(t *testing.T) {
		hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{hint}}}
		_, _, published := resolveFrom(t, hp, Config{DryRun: true, NgramLength: 6, HintTimeout: time.Second}, mockLimits{defaultMinQueryBytes: 1}, now.Add(-time.Hour), now)
		require.False(t, published)
	})

	t.Run("a query below the byte threshold does not publish", func(t *testing.T) {
		hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{hint}}}
		_, _, published := resolveFrom(t, hp, cfg, mockLimits{modes: map[string]Mode{"test": ModeLive}, defaultMinQueryBytes: 5000}, now.Add(-time.Hour), now)
		require.False(t, published)
		require.Zero(t, hp.Calls())
	})

	t.Run("a query before the index min date does not publish", func(t *testing.T) {
		hp := &mockHintProvider{minDate: now.Add(-24 * time.Hour)}
		_, _, published := resolveFrom(t, hp, cfg, live, now.Add(-48*time.Hour), now.Add(-30*time.Hour))
		require.False(t, published)
		require.Zero(t, hp.Calls())
	})
}

func TestPrefetch_IndexStatsSplitHintResolver(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	hint := hintprovider.HintTimeRange{Start: now.Add(-45 * time.Minute), End: now.Add(-30 * time.Minute)}
	cfg := Config{NgramLength: 6, HintTimeout: time.Second}
	live := mockLimits{modes: map[string]Mode{"test": ModeLive}, defaultMinQueryBytes: 1}

	// resolve sends an index stats request for query through the prefetch
	// handler. The gate's stats calls report 1000 bytes. When the handler
	// publishes a resolver, it asks it about the whole request.
	resolve := func(t *testing.T, cfg Config, limits mockLimits, query string) (hints []queryrange.SplitHints, published bool, hp *mockHintProvider, gateCalls int) {
		t.Helper()
		hp = &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{hint}}}
		req := &logproto.IndexStatsRequest{
			From:     model.TimeFromUnixNano(now.Add(-time.Hour).UnixNano()),
			Through:  model.TimeFromUnixNano(now.UnixNano()),
			Matchers: query,
		}
		next := queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
			if r != req {
				gateCalls++
				return &queryrange.IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 1000}}, nil
			}
			resolver := queryrange.SplitHintResolverFromContext(ctx)
			published = resolver != nil
			if published {
				var ok bool
				var err error
				hints, ok, err = resolver.Resolve(ctx, []queryrangebase.Request{r})
				require.NoError(t, err)
				require.True(t, ok)
			}
			return &queryrange.IndexStatsResponse{Response: &logproto.IndexStatsResponse{}}, nil
		})
		_, err := prefetchMiddlewareForTest(hp, cfg, limits, newTestMetrics(), nil).Wrap(next).Do(testTenantContext(), req)
		require.NoError(t, err)
		return hints, published, hp, gateCalls
	}

	t.Run("a live log query publishes the hints the filter plans", func(t *testing.T) {
		hints, published, _, _ := resolve(t, cfg, live, `{job="test"} |= "timeout"`)
		require.True(t, published)
		require.Equal(t, []queryrange.SplitHints{{Ranges: []logproto.HintTimeRange{{Start: hint.Start, End: hint.End}}}}, hints)
	})

	t.Run("a query below the byte threshold does not publish", func(t *testing.T) {
		_, published, hp, _ := resolve(t, cfg, mockLimits{modes: map[string]Mode{"test": ModeLive}, defaultMinQueryBytes: 5000}, `{job="test"} |= "timeout"`)
		require.False(t, published)
		require.Zero(t, hp.Calls())
	})

	// The dry-run lookup would run after the gate, without waiting for it.
	t.Run("dry-run passes through without a gate or a lookup", func(t *testing.T) {
		_, published, hp, gateCalls := resolve(t, Config{DryRun: true, NgramLength: 6, HintTimeout: time.Second}, mockLimits{defaultMinQueryBytes: 1}, `{job="test"} |= "timeout"`)
		require.False(t, published)
		require.Zero(t, gateCalls)
		require.Zero(t, hp.Calls())
	})

	t.Run("a metric query passes through without a gate or a lookup", func(t *testing.T) {
		_, published, hp, gateCalls := resolve(t, cfg, live, `count_over_time({job="test"} |= "timeout" [5m])`)
		require.False(t, published)
		require.Zero(t, gateCalls)
		require.Zero(t, hp.Calls())
	})
}

func TestPrefetch_QueryGroupSplitHintResolver(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	groupFrom := now.Add(-72 * time.Hour)
	query := `{job="test"} |= "timeout"`
	cfg := Config{NgramLength: 6, HintTimeout: time.Second, QueryIngestersWithin: 2 * time.Hour}
	limits := mockLimits{modes: map[string]Mode{"test": ModeLive}, defaultMinQueryBytes: 1, groupPlanning: true}
	hint := hintprovider.HintTimeRange{Start: now.Add(-60 * time.Hour), End: now.Add(-59 * time.Hour)}
	// The splits of a query limits context that covers the group. The request
	// is the last of them.
	days := []queryrangebase.Request{
		newTestLokiRequest(query, groupFrom, now.Add(-48*time.Hour)),
		newTestLokiRequest(query, now.Add(-48*time.Hour), now.Add(-24*time.Hour)),
		newTestLokiRequest(query, now.Add(-24*time.Hour), now),
	}

	// resolve runs the group's most recent day through the prefetch handler and
	// asks the resolver it publishes about every day of the group.
	resolve := func(t *testing.T, estimate string) ([]queryrange.SplitHints, bool) {
		t.Helper()
		var hints []queryrange.SplitHints
		var ok bool
		next := queryrangebase.HandlerFunc(func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
			if _, isStats := req.(*logproto.IndexStatsRequest); isStats {
				return &queryrange.IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: 1000}}, nil
			}
			resolver := queryrange.SplitHintResolverFromContext(ctx)
			require.NotNil(t, resolver)
			var err error
			hints, ok, err = resolver.Resolve(ctx, days)
			require.NoError(t, err)
			return emptyStreamResponse(), nil
		})
		// The mock returns its hints for any window, as if each lookup covered
		// the whole group.
		hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{hint}}}
		_, err := prefetchMiddlewareForTest(hp, cfg, limits, newTestMetrics(), nil).Wrap(next).Do(queryGroupContext(groupFrom, now, estimate), newTestLokiRequest(query, now.Add(-24*time.Hour), now))
		require.NoError(t, err)
		return hints, ok
	}

	t.Run("the first split resolves the days of the group", func(t *testing.T) {
		hints, ok := resolve(t, "")
		require.True(t, ok)
		require.Equal(t, []queryrange.SplitHints{
			{Ranges: []logproto.HintTimeRange{{Start: hint.Start, End: hint.End}}},
			{},
			{Full: true},
		}, hints)
	})

	t.Run("a later split reads the days outside its own lookup in full", func(t *testing.T) {
		hints, ok := resolve(t, "1000")
		require.False(t, ok)
		require.Nil(t, hints)
	})
}
