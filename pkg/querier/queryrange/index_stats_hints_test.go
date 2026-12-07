package queryrange

import (
	"context"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/util"
)

func TestIndexStatsQueryMiddleware(t *testing.T) {
	end := time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)
	query := `{app="foo"} |= "timeout"`
	narrowed := logproto.HintTimeRange{Start: end.Add(-170 * time.Minute), End: end.Add(-160 * time.Minute)}
	// The request's three hourly splits are narrowed, skipped, and read in full.
	planned := splitHintResolverFunc(func(_ context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
		require.Len(t, splits, 3)
		for _, s := range splits {
			require.Equal(t, query, s.GetQuery(), "the resolver plans the query, not its selector")
		}
		return []SplitHints{{Ranges: []logproto.HintTimeRange{narrowed}}, {}, {Full: true}}, true, nil
	})
	unplanned := splitHintResolverFunc(func(context.Context, []queryrangebase.Request) ([]SplitHints, bool, error) {
		return nil, false, nil
	})

	for _, tc := range []struct {
		desc      string
		query     string
		resolver  SplitHintResolver
		canceled  bool
		wantQuery string
		wantHints *logproto.HintTimeRanges
		wantErr   error
	}{
		{
			desc:      "a log query reads the stats of its selector",
			query:     query,
			wantQuery: `{app="foo"}`,
		},
		{
			desc:      "the resolver limits the stats to the chunks the query's splits read",
			query:     query,
			resolver:  planned,
			wantQuery: `{app="foo"}`,
			wantHints: &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{narrowed, {Start: end.Add(-time.Hour), End: end}}},
		},
		{
			desc:      "a resolver that narrows nothing reads the whole selector",
			query:     query,
			resolver:  unplanned,
			wantQuery: `{app="foo"}`,
		},
		{
			desc:     "a canceled request returns the cancellation",
			query:    query,
			resolver: unplanned,
			canceled: true,
			wantErr:  context.Canceled,
		},
		{
			desc:      "a selector passes through",
			query:     `{app="foo"}`,
			resolver:  planned,
			wantQuery: `{app="foo"}`,
		},
		{
			desc:      "a metric query passes through",
			query:     `count_over_time({app="foo"} |= "timeout" [5m])`,
			resolver:  planned,
			wantQuery: `count_over_time({app="foo"} |= "timeout" [5m])`,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(user.InjectOrgID(context.Background(), "1"))
			defer cancel()
			if tc.resolver != nil {
				ctx = WithSplitHintResolver(ctx, tc.resolver)
			}
			if tc.canceled {
				cancel()
			}
			req := &logproto.IndexStatsRequest{
				From:     model.TimeFromUnixNano(end.Add(-3 * time.Hour).UnixNano()),
				Through:  model.TimeFromUnixNano(end.UnixNano()),
				Matchers: tc.query,
			}
			var got *logproto.IndexStatsRequest
			next := queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				got = r.(*logproto.IndexStatsRequest)
				return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Chunks: 1}}, nil
			})
			splitter := newDefaultSplitter(fakeLimits{splitDuration: map[string]time.Duration{"1": time.Hour}}, nil)

			_, err := indexStatsQueryMiddleware(splitter).Wrap(next).Do(ctx, req)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.query, req.Matchers, "the request is not modified")
			if tc.wantErr != nil {
				require.Nil(t, got)
				return
			}
			require.Equal(t, tc.wantQuery, got.Matchers)
			require.Equal(t, tc.wantHints, got.HintRanges)
			require.Equal(t, req.From, got.From)
			require.Equal(t, req.Through, got.Through)
		})
	}

	t.Run("without a split interval the resolver plans the whole request", func(t *testing.T) {
		var resolved []queryrangebase.Request
		ctx := WithSplitHintResolver(user.InjectOrgID(context.Background(), "1"), splitHintResolverFunc(func(_ context.Context, splits []queryrangebase.Request) ([]SplitHints, bool, error) {
			resolved = splits
			return []SplitHints{{Full: true}}, true, nil
		}))
		req := &logproto.IndexStatsRequest{
			From:     model.TimeFromUnixNano(end.Add(-3 * time.Hour).UnixNano()),
			Through:  model.TimeFromUnixNano(end.UnixNano()),
			Matchers: query,
		}
		var got *logproto.IndexStatsRequest
		next := queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
			got = r.(*logproto.IndexStatsRequest)
			return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{}}, nil
		})

		_, err := indexStatsQueryMiddleware(newDefaultSplitter(fakeLimits{}, nil)).Wrap(next).Do(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []queryrangebase.Request{req}, resolved)
		require.Equal(t, &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{{Start: end.Add(-3 * time.Hour), End: end}}}, got.HintRanges)
	})
}

func TestIndexStatsHintsMiddleware(t *testing.T) {
	now := time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	hints := func(ranges ...logproto.HintTimeRange) *logproto.HintTimeRanges {
		return &logproto.HintTimeRanges{Ranges: ranges}
	}
	recentHint := logproto.HintTimeRange{Start: ago(5 * time.Hour), End: ago(4 * time.Hour)}
	ingesters := ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour}

	for _, tc := range []struct {
		desc          string
		iqo           util.IngesterQueryOptions
		from, through time.Time
		hints         *logproto.HintTimeRanges
		wantCalled    bool
		wantHints     *logproto.HintTimeRanges
	}{
		{
			desc:       "no hints pass through",
			iqo:        ingesters,
			from:       ago(6 * time.Hour),
			through:    now,
			wantCalled: true,
		},
		{
			desc:       "the ingester window is added to the hints",
			iqo:        ingesters,
			from:       ago(6 * time.Hour),
			through:    now,
			hints:      hints(recentHint),
			wantCalled: true,
			wantHints:  hints(recentHint, logproto.HintTimeRange{Start: ago(3 * time.Hour), End: now}),
		},
		{
			desc:       "an empty set over the ingester window still reads the ingesters",
			iqo:        ingesters,
			from:       ago(6 * time.Hour),
			through:    ago(time.Hour),
			hints:      hints(),
			wantCalled: true,
			wantHints:  hints(logproto.HintTimeRange{Start: ago(3 * time.Hour), End: ago(time.Hour)}),
		},
		{
			desc:    "an empty set before the ingester window is zero without a call",
			iqo:     ingesters,
			from:    ago(10 * time.Hour),
			through: ago(6 * time.Hour),
			hints:   hints(),
		},
		{
			desc:    "hints outside the request are zero without a call",
			iqo:     ingesters,
			from:    ago(10 * time.Hour),
			through: ago(6 * time.Hour),
			hints:   hints(recentHint),
		},
		{
			desc:       "hints are clipped to the request",
			iqo:        ingesters,
			from:       ago(10 * time.Hour),
			through:    ago(4*time.Hour + 30*time.Minute),
			hints:      hints(recentHint),
			wantCalled: true,
			wantHints:  hints(logproto.HintTimeRange{Start: ago(5 * time.Hour), End: ago(4*time.Hour + 30*time.Minute)}),
		},
		{
			desc:       "store-only queriers add no window",
			iqo:        ingesterQueryOpts{queryStoreOnly: true, queryIngestersWithin: 3 * time.Hour},
			from:       ago(6 * time.Hour),
			through:    now,
			hints:      hints(recentHint),
			wantCalled: true,
			wantHints:  hints(recentHint),
		},
		{
			desc:       "queriers that read every range from the ingesters drop the hints",
			iqo:        ingesterQueryOpts{},
			from:       ago(6 * time.Hour),
			through:    now,
			hints:      hints(recentHint),
			wantCalled: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			req := &logproto.IndexStatsRequest{
				From:       model.TimeFromUnixNano(tc.from.UnixNano()),
				Through:    model.TimeFromUnixNano(tc.through.UnixNano()),
				Matchers:   `{foo="bar"}`,
				HintRanges: tc.hints,
			}
			var got *logproto.IndexStatsRequest
			next := queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				got = r.(*logproto.IndexStatsRequest)
				return &IndexStatsResponse{Response: &logproto.IndexStatsResponse{Chunks: 1}}, nil
			})

			resp, err := indexStatsHintsMiddleware(tc.iqo, func() time.Time { return now }).Wrap(next).Do(context.Background(), req)
			require.NoError(t, err)
			if !tc.wantCalled {
				require.Nil(t, got)
				require.Equal(t, emptyIndexStatsResponse(), resp)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.wantHints, got.HintRanges)
			require.Equal(t, tc.hints, req.HintRanges, "the request is not modified")
		})
	}
}
