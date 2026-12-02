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

const hintedStatsBytes = uint64(42)

func TestIndexStats_RefinesOnlyWhenLiveAndLargeEnough(t *testing.T) {
	// Index stats bounds are milliseconds, so a hint has to use the same
	// precision to cover a request exactly.
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := now.Add(-24 * time.Hour)
	through := now.Add(-4 * time.Hour)
	partial := &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{{
		Start: from.Add(time.Hour),
		End:   from.Add(2 * time.Hour),
	}}}

	tests := []struct {
		name           string
		query          string
		bytes          uint64
		threshold      int64
		mode           Mode
		requireOptIn   bool
		dryRun         bool
		ctx            context.Context
		hints          *hintprovider.Hints
		hintErr        error
		delay          time.Duration
		hintTimeout    time.Duration
		from, through  time.Time
		ngramLength    int
		hintedErr      error
		wantHintCalls  int
		wantStatsCalls int
		wantBytes      uint64
	}{
		{
			name:           "below the threshold",
			bytes:          999,
			threshold:      1000,
			wantStatsCalls: 1,
			wantBytes:      999,
		},
		{
			name:           "at the threshold",
			bytes:          1000,
			threshold:      1000,
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
		{
			name:           "above the threshold",
			bytes:          5000,
			threshold:      1000,
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
		{
			name:           "threshold of zero still refines a small estimate",
			bytes:          10,
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
		{
			name:           "live header does not skip the threshold",
			bytes:          10,
			threshold:      1000,
			ctx:            testTenantContextWithLive(),
			wantStatsCalls: 1,
			wantBytes:      10,
		},
		{
			name:           "live header above the threshold",
			bytes:          5000,
			threshold:      1000,
			requireOptIn:   true,
			ctx:            testTenantContextWithLive(),
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
		{
			name:           "dry-run",
			bytes:          5000,
			threshold:      1000,
			dryRun:         true,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "tenant mode off",
			bytes:          5000,
			threshold:      1000,
			mode:           ModeOff,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "header off",
			bytes:          5000,
			threshold:      1000,
			ctx:            testTenantContextWithForceDisable(),
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "opt-in required and no header",
			bytes:          5000,
			threshold:      1000,
			requireOptIn:   true,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "selector without a line filter",
			query:          `{app="api"}`,
			bytes:          5000,
			threshold:      1000,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "wrapped absent_over_time",
			query:          `sum(absent_over_time({app="api"} |= "timeout" [5m]))`,
			bytes:          5000,
			threshold:      1000,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "metric query live mode would narrow",
			query:          `count_over_time({app="api"} |= "timeout" [5m])`,
			bytes:          5000,
			threshold:      1000,
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
		{
			name:           "unparseable query",
			query:          `???`,
			bytes:          5000,
			threshold:      1000,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "request is inside the ingester window",
			bytes:          5000,
			threshold:      1000,
			from:           now.Add(-30 * time.Minute),
			through:        now,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "unsupported query",
			bytes:          5000,
			threshold:      1000,
			hintErr:        hintprovider.ErrUnsupported,
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "unconstrained query",
			bytes:          5000,
			threshold:      1000,
			hintErr:        hintprovider.ErrUnconstrained,
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "nil hints",
			bytes:          5000,
			threshold:      1000,
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "lookup timeout",
			bytes:          5000,
			threshold:      1000,
			delay:          50 * time.Millisecond,
			hintTimeout:    15 * time.Millisecond,
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "lookup error",
			bytes:          5000,
			threshold:      1000,
			hintErr:        errors.New("object storage"),
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:           "hinted stats call fails",
			bytes:          5000,
			threshold:      1000,
			hints:          partial,
			hintedErr:      errors.New("index gateway"),
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      5000,
		},
		{
			name:           "hints cover the stored range",
			bytes:          5000,
			threshold:      1000,
			hints:          &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{{Start: from, End: through}}},
			wantHintCalls:  1,
			wantStatsCalls: 1,
			wantBytes:      5000,
		},
		{
			name:      "unset ngram length lets the provider decide",
			bytes:     5000,
			threshold: 1000,
			// A selector without a filter is unsupported once n-grams are
			// configured. With the length unset, the provider's result is used.
			query:          `{app="api"}`,
			ngramLength:    -1,
			hints:          partial,
			wantHintCalls:  1,
			wantStatsCalls: 2,
			wantBytes:      hintedStatsBytes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := tt.query
			if query == "" {
				query = `{app="api"} |= "timeout"`
			}
			reqFrom, reqThrough := from, through
			if !tt.from.IsZero() {
				reqFrom, reqThrough = tt.from, tt.through
			}
			hp := &mockHintProvider{hints: tt.hints, err: tt.hintErr, delay: tt.delay}
			stats := &recordingStatsHandler{plainBytes: tt.bytes, hintedBytes: hintedStatsBytes, hintedErr: tt.hintedErr}
			ngram := 6
			if tt.ngramLength != 0 {
				ngram = tt.ngramLength
			}
			timeout := time.Second
			if tt.hintTimeout > 0 {
				timeout = tt.hintTimeout
			}
			handler := prefetchMiddlewareForTest(hp, Config{
				NgramLength:          ngram,
				QueryIngestersWithin: 3 * time.Hour,
				HintTimeout:          timeout,
				DryRun:               tt.dryRun,
				RequireOptInHeader:   tt.requireOptIn,
			}, mockLimits{
				modes:                map[string]Mode{"test": tt.mode},
				defaultMinQueryBytes: tt.threshold,
			}, newTestMetrics(), nil).Wrap(stats)

			ctx := tt.ctx
			if ctx == nil {
				ctx = testTenantContext()
			}
			req := indexStatsRequest(query, reqFrom, reqThrough)
			resp, err := handler.Do(ctx, req)
			require.NoError(t, err)
			require.Equal(t, tt.wantBytes, resp.(*queryrange.IndexStatsResponse).Response.Bytes)
			require.Equal(t, tt.wantHintCalls, hp.Calls())
			require.Len(t, stats.reqs, tt.wantStatsCalls)
			require.Nil(t, req.HintRanges)
			require.Nil(t, stats.reqs[0].HintRanges)
		})
	}
}

func TestIndexStats_SecondCallCarriesClippedHintRanges(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := now.Add(-24 * time.Hour)
	through := now.Add(-4 * time.Hour)
	shard := hintprovider.HintTimeRange{
		Start:             from.Add(time.Hour),
		End:               from.Add(2 * time.Hour),
		DocumentShard:     3,
		DocumentShardBits: 4,
	}
	passthroughEnd := from.Add(2 * time.Hour)
	indexed := hintprovider.HintTimeRange{Start: from.Add(6 * time.Hour), End: from.Add(8 * time.Hour)}

	tests := []struct {
		name  string
		hints []hintprovider.HintTimeRange
		want  []logproto.HintTimeRange
	}{
		{
			name:  "partial range keeps its document shard",
			hints: []hintprovider.HintTimeRange{shard},
			want: []logproto.HintTimeRange{{
				Start: shard.Start, End: shard.End, DocumentShard: 3, DocumentShardBits: 4,
			}},
		},
		{
			name:  "empty hints count no stored chunk",
			hints: nil,
			want:  []logproto.HintTimeRange{},
		},
		{
			name: "pre-min-date sentinel becomes the overlap it covers",
			hints: []hintprovider.HintTimeRange{
				{End: passthroughEnd},
				indexed,
			},
			want: []logproto.HintTimeRange{
				{Start: from, End: passthroughEnd},
				{Start: indexed.Start, End: indexed.End},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: tt.hints}}
			stats := &recordingStatsHandler{plainBytes: 5000, hintedBytes: hintedStatsBytes}
			handler := indexStatsTestHandler(hp, stats, Config{
				NgramLength:          6,
				QueryIngestersWithin: 3 * time.Hour,
				HintTimeout:          time.Second,
			}, 1000)

			req := indexStatsRequest(`{app="api"} |= "timeout"`, from, through)
			resp, err := handler.Do(testTenantContext(), req)
			require.NoError(t, err)
			require.Equal(t, hintedStatsBytes, resp.(*queryrange.IndexStatsResponse).Response.Bytes)
			require.Len(t, stats.reqs, 2)
			require.Nil(t, stats.reqs[0].HintRanges)
			require.NotNil(t, stats.reqs[1].HintRanges)
			requireHintRanges(t, stats.reqs[1].HintRanges.Ranges, tt.want)

			gotFrom, gotThrough := hp.Window()
			require.Equal(t, req.From, gotFrom)
			require.Equal(t, req.Through, gotThrough)
		})
	}
}

func TestIndexStats_LookupStopsAtTheIngesterCutoff(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := now.Add(-24 * time.Hour)
	// The request runs into the ingester window. Hints cover that stored part,
	// so a second call would not change the estimate: the tripperware adds the
	// ingester window itself.
	hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{{
		Start: from,
		End:   now,
	}}}}
	stats := &recordingStatsHandler{plainBytes: 5000, hintedBytes: hintedStatsBytes}
	handler := indexStatsTestHandler(hp, stats, Config{
		NgramLength:          6,
		QueryIngestersWithin: 3 * time.Hour,
		HintTimeout:          time.Second,
	}, 1000)

	req := indexStatsRequest(`{app="api"} |= "timeout"`, from, now)
	resp, err := handler.Do(testTenantContext(), req)
	require.NoError(t, err)
	require.Equal(t, uint64(5000), resp.(*queryrange.IndexStatsResponse).Response.Bytes)
	require.Equal(t, 1, hp.Calls())
	require.Len(t, stats.reqs, 1)

	gotFrom, gotThrough := hp.Window()
	cutoff := model.TimeFromUnixNano(now.Add(-3 * time.Hour).UnixNano())
	require.Equal(t, req.From, gotFrom)
	require.Greater(t, gotThrough, cutoff-model.Time(time.Second/time.Millisecond))
	require.Less(t, gotThrough, cutoff+model.Time(time.Second/time.Millisecond))
}

func TestIndexStats_CanceledLookupReturnsTheCancel(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	release := make(chan struct{})
	hp := &mockHintProvider{release: release}
	stats := &recordingStatsHandler{plainBytes: 5000}
	handler := indexStatsTestHandler(hp, stats, Config{
		NgramLength:          6,
		QueryIngestersWithin: 3 * time.Hour,
		HintTimeout:          time.Second,
	}, 1000)

	ctx, cancel := context.WithCancel(testTenantContext())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for hp.Calls() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()

	resp, err := handler.Do(ctx, indexStatsRequest(`{app="api"} |= "timeout"`, now.Add(-24*time.Hour), now.Add(-4*time.Hour)))
	<-done
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, resp)
	require.Len(t, stats.reqs, 1)
}

func TestIndexStats_ExistingHintRangesPassThrough(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := now.Add(-24 * time.Hour)
	through := now.Add(-4 * time.Hour)
	hp := &mockHintProvider{hints: &hintprovider.Hints{TimeRanges: []hintprovider.HintTimeRange{{
		Start: from.Add(time.Hour),
		End:   from.Add(2 * time.Hour),
	}}}}
	stats := &recordingStatsHandler{plainBytes: 5000, hintedBytes: hintedStatsBytes}
	handler := indexStatsTestHandler(hp, stats, Config{
		NgramLength:          6,
		QueryIngestersWithin: 3 * time.Hour,
		HintTimeout:          time.Second,
	}, 1000)

	req := indexStatsRequest(`{app="api"} |= "timeout"`, from, through)
	req.HintRanges = &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{{Start: from, End: through}}}
	resp, err := handler.Do(testTenantContext(), req)
	require.NoError(t, err)
	require.Equal(t, hintedStatsBytes, resp.(*queryrange.IndexStatsResponse).Response.Bytes)
	require.Equal(t, 0, hp.Calls())
	require.Len(t, stats.reqs, 1)
	require.Equal(t, req.HintRanges, stats.reqs[0].HintRanges)
}

func TestIndexStats_FirstCallErrorSkipsTheLookup(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	hp := &mockHintProvider{}
	statsErr := errors.New("stats failed")
	stats := &recordingStatsHandler{err: statsErr}
	handler := indexStatsTestHandler(hp, stats, Config{
		NgramLength:          6,
		QueryIngestersWithin: 3 * time.Hour,
		HintTimeout:          time.Second,
	}, 1000)

	resp, err := handler.Do(testTenantContext(), indexStatsRequest(`{app="api"} |= "timeout"`, now.Add(-24*time.Hour), now.Add(-4*time.Hour)))
	require.ErrorIs(t, err, statsErr)
	require.Nil(t, resp)
	require.Equal(t, 0, hp.Calls())
	require.Len(t, stats.reqs, 1)
}

type recordingStatsHandler struct {
	plainBytes  uint64
	hintedBytes uint64
	hintedErr   error
	err         error
	reqs        []*logproto.IndexStatsRequest
}

func (h *recordingStatsHandler) Do(_ context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
	statsReq := req.(*logproto.IndexStatsRequest)
	clone := *statsReq
	if statsReq.HintRanges != nil {
		copied := *statsReq.HintRanges
		copied.Ranges = append([]logproto.HintTimeRange(nil), statsReq.HintRanges.Ranges...)
		clone.HintRanges = &copied
	}
	h.reqs = append(h.reqs, &clone)
	if h.err != nil {
		return nil, h.err
	}
	bytes := h.plainBytes
	if statsReq.HintRanges != nil {
		if h.hintedErr != nil {
			return nil, h.hintedErr
		}
		bytes = h.hintedBytes
	}
	return &queryrange.IndexStatsResponse{Response: &logproto.IndexStatsResponse{Bytes: bytes}}, nil
}

func indexStatsTestHandler(hp *mockHintProvider, next queryrangebase.Handler, cfg Config, threshold int64) queryrangebase.Handler {
	return prefetchMiddlewareForTest(hp, cfg, mockLimits{defaultMinQueryBytes: threshold}, newTestMetrics(), nil).Wrap(next)
}

func indexStatsRequest(query string, from, through time.Time) *logproto.IndexStatsRequest {
	return &logproto.IndexStatsRequest{
		From:     model.TimeFromUnixNano(from.UnixNano()),
		Through:  model.TimeFromUnixNano(through.UnixNano()),
		Matchers: query,
	}
}

func requireHintRanges(t *testing.T, got, want []logproto.HintTimeRange) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		require.Truef(t, got[i].Start.Equal(want[i].Start), "start %d: got %s want %s", i, got[i].Start, want[i].Start)
		require.Truef(t, got[i].End.Equal(want[i].End), "end %d: got %s want %s", i, got[i].End, want[i].End)
		require.Equal(t, want[i].DocumentShard, got[i].DocumentShard)
		require.Equal(t, want[i].DocumentShardBits, got[i].DocumentShardBits)
	}
}
