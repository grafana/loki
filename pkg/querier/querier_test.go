package querier

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/compactor/deletion/deletionproto"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	querier_limits "github.com/grafana/loki/v3/pkg/querier/limits"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/validation"
)

const (
	// Custom query timeout used in tests
	queryTimeout = 12 * time.Second
)

func TestQuerier_Label_QueryTimeoutConfigFlag(t *testing.T) {
	startTime := time.Now().Add(-1 * time.Minute)
	endTime := time.Now()

	request := logproto.LabelRequest{
		Name:   "test",
		Values: true,
		Start:  &startTime,
		End:    &endTime,
	}

	ingesterClient := newQuerierClientMock()
	ingesterClient.On("Label", mock.Anything, &request, mock.Anything).Return(mockLabelResponse([]string{}), nil)

	store := newStoreMock()
	store.On("LabelValuesForMetricName", mock.Anything, "test", model.TimeFromUnixNano(startTime.UnixNano()), model.TimeFromUnixNano(endTime.UnixNano()), "logs", "test").Return([]string{"foo", "bar"}, nil)
	limitsCfg := defaultLimitsTestConfig()
	limitsCfg.QueryTimeout = model.Duration(queryTimeout)
	limits, err := validation.NewOverrides(limitsCfg, nil)
	require.NoError(t, err)

	q, err := newQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		&mockDeleteGettter{},
		store, limits)
	require.NoError(t, err)

	ctx := user.InjectOrgID(context.Background(), "test")
	_, err = q.Label(ctx, &request)
	require.NoError(t, err)

	calls := ingesterClient.GetMockedCallsByMethod("Label")
	assert.Equal(t, 1, len(calls))
	deadline, ok := calls[0].Arguments.Get(0).(context.Context).Deadline()
	assert.True(t, ok)
	assert.WithinDuration(t, deadline, time.Now().Add(queryTimeout), 1*time.Second)

	calls = store.GetMockedCallsByMethod("LabelValuesForMetricName")
	assert.Equal(t, 1, len(calls))
	deadline, ok = calls[0].Arguments.Get(0).(context.Context).Deadline()
	assert.True(t, ok)
	assert.WithinDuration(t, deadline, time.Now().Add(queryTimeout), 1*time.Second)

	store.AssertExpectations(t)
}

func mockQuerierConfig() Config {
	return Config{
		TailMaxDuration: 1 * time.Minute,
	}
}

func mockQueryResponse(streams []logproto.Stream) *logproto.QueryResponse {
	return &logproto.QueryResponse{
		Streams: streams,
	}
}

func mockLabelResponse(values []string) *logproto.LabelResponse {
	return &logproto.LabelResponse{
		Values: values,
	}
}

func defaultLimitsTestConfig() validation.Limits {
	limits := validation.Limits{}
	flagext.DefaultValues(&limits)
	return limits
}

func TestQuerier_validateQueryRequest(t *testing.T) {
	request := logproto.QueryRequest{
		Selector:  `{type="test", fail="yes"} |= "foo"`,
		Limit:     10,
		Start:     time.Now().Add(-1 * time.Minute),
		End:       time.Now(),
		Direction: logproto.FORWARD,
		Plan:      testutil.MustPlan(`{type="test", fail="yes"} |= "foo"`),
	}

	store := newStoreMock()
	store.On("SelectLogs", mock.Anything, mock.Anything).Return(mockStreamIterator(1, 2), nil)

	queryClient := newQueryClientMock()
	queryClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 2)}), nil)

	ingesterClient := newQuerierClientMock()
	ingesterClient.On("Query", mock.Anything, &request, mock.Anything).Return(queryClient, nil)

	defaultLimits := defaultLimitsTestConfig()
	defaultLimits.MaxStreamsMatchersPerQuery = 1
	defaultLimits.MaxQueryLength = model.Duration(2 * time.Minute)

	limits, err := validation.NewOverrides(defaultLimits, nil)
	require.NoError(t, err)

	q, err := newQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		&mockDeleteGettter{},
		store, limits)
	require.NoError(t, err)

	ctx := user.InjectOrgID(context.Background(), "test")

	_, err = q.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: &request})
	require.Equal(t, httpgrpc.Errorf(http.StatusBadRequest, "max streams matchers per query exceeded, matchers-count > limit (2 > 1)"), err)

	request.Selector = `{type="test"}`
	request.Plan = testutil.MustPlan(`{type="test"}`)
	_, err = q.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: &request})
	require.NoError(t, err)

	request.Start = request.End.Add(-3*time.Minute - 2*time.Second)
	_, err = q.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: &request})
	require.Equal(t, httpgrpc.Errorf(http.StatusBadRequest, "the query time range exceeds the limit (query length: 3m2s, limit: 2m)"), err)
}

func TestQuerier_HintRanges(t *testing.T) {
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	offsets := []time.Duration{0, time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond, 5 * time.Millisecond}
	allOffsets := append([]time.Duration(nil), offsets...)

	tests := []struct {
		name        string
		hints       []logproto.HintTimeRange
		expected    []time.Duration
		expectStore bool
	}{
		{
			name:        "nil hints preserve current behavior",
			expected:    allOffsets,
			expectStore: true,
		},
		{
			name:        "empty hints preserve current behavior",
			hints:       []logproto.HintTimeRange{},
			expected:    allOffsets,
			expectStore: true,
		},
		{
			name: "disjoint hints skip the store",
			hints: []logproto.HintTimeRange{{
				Start: base.Add(10 * time.Millisecond),
				End:   base.Add(11 * time.Millisecond),
			}},
		},
		{
			name: "hint boundaries are half open and clipped",
			hints: []logproto.HintTimeRange{
				{Start: base.Add(-time.Millisecond), End: base.Add(2 * time.Millisecond)},
				{Start: base.Add(6 * time.Millisecond), End: base.Add(8 * time.Millisecond)},
			},
			expected:    []time.Duration{0, time.Millisecond},
			expectStore: true,
		},
		{
			name: "multiple ranges form a union",
			hints: []logproto.HintTimeRange{
				{Start: base.Add(4 * time.Millisecond), End: base.Add(6 * time.Millisecond)},
				{Start: base.Add(time.Millisecond), End: base.Add(2 * time.Millisecond)},
				{Start: base.Add(3 * time.Millisecond), End: base.Add(5 * time.Millisecond)},
			},
			expected: []time.Duration{
				time.Millisecond,
				3 * time.Millisecond,
				4 * time.Millisecond,
				5 * time.Millisecond,
			},
			expectStore: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/logs", func(t *testing.T) {
			store := newStoreMock()
			entries := make([]logproto.Entry, 0, len(offsets))
			for _, offset := range offsets {
				entries = append(entries, logproto.Entry{Timestamp: base.Add(offset), Line: offset.String()})
			}
			store.On("SelectLogs", mock.Anything, mock.Anything).Return(iter.NewStreamIterator(logproto.Stream{
				Labels:  `{foo="bar"}`,
				Hash:    123,
				Entries: entries,
			}), nil)

			limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
			require.NoError(t, err)
			q, err := New(
				Config{QueryStoreOnly: true},
				store,
				nil,
				nil,
				limits,
				&mockDeleteGettter{},
				log.NewNopLogger(),
				nil,
				0,
				0,
			)
			require.NoError(t, err)

			it, err := q.SelectLogs(
				user.InjectOrgID(context.Background(), "test"),
				logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
					Start:      base,
					End:        base.Add(6 * time.Millisecond),
					Direction:  logproto.FORWARD,
					Selector:   `{foo="bar"}`,
					Plan:       testutil.MustPlan(`{foo="bar"}`),
					HintRanges: tc.hints,
				}},
			)
			require.NoError(t, err)

			var got []time.Duration
			for it.Next() {
				got = append(got, it.At().Timestamp.Sub(base))
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, tc.expected, got)

			calls := store.GetMockedCallsByMethod("SelectLogs")
			if tc.expectStore {
				require.Len(t, calls, 1)
				passed := calls[0].Arguments.Get(1).(logql.SelectLogParams)
				require.Equal(t, tc.hints, passed.HintRanges)
			} else {
				require.Empty(t, calls)
			}
		})

		t.Run(tc.name+"/samples", func(t *testing.T) {
			store := newStoreMock()
			samples := make([]logproto.Sample, 0, len(offsets))
			for _, offset := range offsets {
				samples = append(samples, logproto.Sample{Timestamp: base.Add(offset).UnixNano(), Value: float64(offset)})
			}
			store.On("SelectSamples", mock.Anything, mock.Anything).Return(iter.NewSeriesIterator(logproto.Series{
				Labels:     `{foo="bar"}`,
				StreamHash: 123,
				Samples:    samples,
			}), nil)

			limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
			require.NoError(t, err)
			q, err := New(
				Config{QueryStoreOnly: true},
				store,
				nil,
				nil,
				limits,
				&mockDeleteGettter{},
				log.NewNopLogger(),
				nil,
				0,
				0,
			)
			require.NoError(t, err)

			it, err := q.SelectSamples(
				user.InjectOrgID(context.Background(), "test"),
				logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
					Start:      base,
					End:        base.Add(6 * time.Millisecond),
					Selector:   `count_over_time({foo="bar"}[5m])`,
					Plan:       testutil.MustPlan(`count_over_time({foo="bar"}[5m])`),
					HintRanges: tc.hints,
				}},
			)
			require.NoError(t, err)

			var got []time.Duration
			for it.Next() {
				got = append(got, time.Unix(0, it.At().Timestamp).Sub(base))
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, tc.expected, got)

			calls := store.GetMockedCallsByMethod("SelectSamples")
			if tc.expectStore {
				require.Len(t, calls, 1)
				passed := calls[0].Arguments.Get(1).(logql.SelectSampleParams)
				require.Equal(t, tc.hints, passed.HintRanges)
			} else {
				require.Empty(t, calls)
			}
		})
	}
}

func TestQuerier_HintRangesPruneBackendIntervals(t *testing.T) {
	now := time.Now()
	start := now.Add(-2 * time.Hour)
	cfg := mockQuerierConfig()
	cfg.QueryIngestersWithin = 30 * time.Minute
	cfg.IngesterQueryStoreMaxLookback = cfg.QueryIngestersWithin

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	tests := []struct {
		name                  string
		hints                 []logproto.HintTimeRange
		expectedStoreCalls    int
		expectedIngesterCalls int
	}{
		{
			name: "store-only hint skips ingesters",
			hints: []logproto.HintTimeRange{{
				Start: start,
				End:   now.Add(-time.Hour),
			}},
			expectedStoreCalls: 1,
		},
		{
			name: "ingester-only hint skips store",
			hints: []logproto.HintTimeRange{{
				Start: now.Add(-5 * time.Minute),
				End:   now,
			}},
			expectedIngesterCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/logs", func(t *testing.T) {
			ingesterClient, store, q, err := setupIngesterQuerierMocks(cfg, limits)
			require.NoError(t, err)

			it, err := q.SelectLogs(
				user.InjectOrgID(context.Background(), "test"),
				logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
					Selector:   `{foo="bar"}`,
					Start:      start,
					End:        now,
					Direction:  logproto.FORWARD,
					Plan:       testutil.MustPlan(`{foo="bar"}`),
					HintRanges: tc.hints,
				}},
			)
			require.NoError(t, err)
			require.NoError(t, it.Close())
			require.Len(t, store.GetMockedCallsByMethod("SelectLogs"), tc.expectedStoreCalls)
			require.Len(t, ingesterClient.GetMockedCallsByMethod("Query"), tc.expectedIngesterCalls)
		})

		t.Run(tc.name+"/samples", func(t *testing.T) {
			ingesterClient, store, q, err := setupIngesterQuerierMocks(cfg, limits)
			require.NoError(t, err)

			it, err := q.SelectSamples(
				user.InjectOrgID(context.Background(), "test"),
				logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
					Selector:   `count_over_time({foo="bar"}[5m])`,
					Start:      start,
					End:        now,
					Plan:       testutil.MustPlan(`count_over_time({foo="bar"}[5m])`),
					HintRanges: tc.hints,
				}},
			)
			require.NoError(t, err)
			require.NoError(t, it.Close())
			require.Len(t, store.GetMockedCallsByMethod("SelectSamples"), tc.expectedStoreCalls)
			require.Len(t, ingesterClient.GetMockedCallsByMethod("QuerySample"), tc.expectedIngesterCalls)
		})
	}
}

func TestQuerier_SeriesAPI(t *testing.T) {
	mkReq := func(groups []string) *logproto.SeriesRequest {
		return &logproto.SeriesRequest{
			Start:  time.Unix(0, 0),
			End:    time.Unix(10, 0),
			Groups: groups,
		}
	}

	mockSeriesResponse := func(series []map[string]string) *logproto.SeriesResponse {
		resp := &logproto.SeriesResponse{}
		for _, s := range series {
			resp.Series = append(resp.Series, logproto.SeriesIdentifierFromMap(s))
		}
		return resp
	}

	for _, tc := range []struct {
		desc  string
		req   *logproto.SeriesRequest
		setup func(*storeMock, *queryClientMock, *querierClientMock, validation.Limits, *logproto.SeriesRequest)
		run   func(*testing.T, *SingleTenantQuerier, *logproto.SeriesRequest)
	}{
		{
			"ingester error",
			mkReq([]string{`{a="1"}`}),
			func(store *storeMock, _ *queryClientMock, ingester *querierClientMock, _ validation.Limits, req *logproto.SeriesRequest) {
				ingester.On("Series", mock.Anything, req, mock.Anything).Return(nil, errors.New("tst-err"))

				store.On("SelectSeries", mock.Anything, mock.Anything).Return(nil, nil)
			},
			func(t *testing.T, q *SingleTenantQuerier, req *logproto.SeriesRequest) {
				ctx := user.InjectOrgID(context.Background(), "test")
				_, err := q.Series(ctx, req)
				require.Error(t, err)
			},
		},
		{
			"store error",
			mkReq([]string{`{a="1"}`}),
			func(store *storeMock, _ *queryClientMock, ingester *querierClientMock, _ validation.Limits, req *logproto.SeriesRequest) {
				ingester.On("Series", mock.Anything, req, mock.Anything).Return(mockSeriesResponse([]map[string]string{
					{"a": "1"},
				}), nil)

				store.On("SelectSeries", mock.Anything, mock.Anything).Return(nil, context.DeadlineExceeded)
			},
			func(t *testing.T, q *SingleTenantQuerier, req *logproto.SeriesRequest) {
				ctx := user.InjectOrgID(context.Background(), "test")
				_, err := q.Series(ctx, req)
				require.Error(t, err)
			},
		},
		{
			"no matches",
			mkReq([]string{`{a="1"}`}),
			func(store *storeMock, _ *queryClientMock, ingester *querierClientMock, _ validation.Limits, req *logproto.SeriesRequest) {
				ingester.On("Series", mock.Anything, req, mock.Anything).Return(mockSeriesResponse(nil), nil)
				store.On("SelectSeries", mock.Anything, mock.Anything).Return(nil, nil)
			},
			func(t *testing.T, q *SingleTenantQuerier, req *logproto.SeriesRequest) {
				ctx := user.InjectOrgID(context.Background(), "test")
				resp, err := q.Series(ctx, req)
				require.Nil(t, err)
				require.Equal(t, &logproto.SeriesResponse{Series: make([]logproto.SeriesIdentifier, 0)}, resp)
			},
		},
		{
			"returns series",
			mkReq([]string{`{a="1"}`}),
			func(store *storeMock, _ *queryClientMock, ingester *querierClientMock, _ validation.Limits, req *logproto.SeriesRequest) {
				ingester.On("Series", mock.Anything, req, mock.Anything).Return(mockSeriesResponse([]map[string]string{
					{"a": "1", "b": "2"},
					{"a": "1", "b": "3"},
				}), nil)

				store.On("SelectSeries", mock.Anything, mock.Anything).Return([]logproto.SeriesIdentifier{
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "4"},
					}},
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "5"},
					}},
				}, nil)
			},
			func(t *testing.T, q *SingleTenantQuerier, req *logproto.SeriesRequest) {
				ctx := user.InjectOrgID(context.Background(), "test")
				resp, err := q.Series(ctx, req)
				require.Nil(t, err)
				require.ElementsMatch(t, []logproto.SeriesIdentifier{
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "2"},
					}},
					{
						Labels: []logproto.SeriesIdentifier_LabelsEntry{
							{Key: "a", Value: "1"},
							{Key: "b", Value: "3"},
						},
					},
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "4"},
					}},
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "5"},
					}},
				}, resp.GetSeries())
			},
		},
		{
			"dedupes",
			mkReq([]string{`{a="1"}`}),
			func(store *storeMock, _ *queryClientMock, ingester *querierClientMock, _ validation.Limits, req *logproto.SeriesRequest) {
				ingester.On("Series", mock.Anything, req, mock.Anything).Return(mockSeriesResponse([]map[string]string{
					{"a": "1", "b": "2"},
				}), nil)

				store.On("SelectSeries", mock.Anything, mock.Anything).Return([]logproto.SeriesIdentifier{
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "2"},
					}},
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "3"},
					}},
				}, nil)
			},
			func(t *testing.T, q *SingleTenantQuerier, req *logproto.SeriesRequest) {
				ctx := user.InjectOrgID(context.Background(), "test")
				resp, err := q.Series(ctx, req)
				require.Nil(t, err)
				require.ElementsMatch(t, []logproto.SeriesIdentifier{
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "2"},
					}},
					{Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "a", Value: "1"},
						{Key: "b", Value: "3"},
					}},
				}, resp.GetSeries())
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			store := newStoreMock()
			queryClient := newQueryClientMock()
			ingesterClient := newQuerierClientMock()
			defaultLimits := defaultLimitsTestConfig()
			if tc.setup != nil {
				tc.setup(store, queryClient, ingesterClient, defaultLimits, tc.req)
			}

			limits, err := validation.NewOverrides(defaultLimits, nil)
			require.NoError(t, err)

			q, err := newQuerier(
				mockQuerierConfig(),
				mockIngesterClientConfig(),
				newIngesterClientMockFactory(ingesterClient),
				mockReadRingWithOneActiveIngester(),
				&mockDeleteGettter{},
				store, limits)
			require.NoError(t, err)

			tc.run(t, q, tc.req)
		})
	}
}

func TestQuerier_IngesterMaxQueryLookback(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		desc          string
		lookback      time.Duration
		end           time.Time
		skipIngesters bool
	}{
		{
			desc:          "0 value always queries ingesters",
			lookback:      0,
			end:           time.Now().Add(time.Hour),
			skipIngesters: false,
		},
		{
			desc:          "query ingester",
			lookback:      time.Hour,
			end:           time.Now(),
			skipIngesters: false,
		},
		{
			desc:          "skip ingester",
			lookback:      time.Hour,
			end:           time.Now().Add(-2 * time.Hour),
			skipIngesters: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			req := logproto.QueryRequest{
				Selector:  `{app="foo"}`,
				Limit:     1000,
				Start:     tc.end.Add(-6 * time.Hour),
				End:       tc.end,
				Direction: logproto.FORWARD,
				Plan:      testutil.MustPlan(`{app="foo"}`),
			}

			queryClient := newQueryClientMock()
			ingesterClient := newQuerierClientMock()

			if !tc.skipIngesters {
				ingesterClient.On("Query", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)
				queryClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 1)}), nil).Once()
				queryClient.On("Recv").Return(nil, io.EOF).Once()
			}

			store := newStoreMock()
			store.On("SelectLogs", mock.Anything, mock.Anything).Return(mockStreamIterator(0, 1), nil)

			conf := mockQuerierConfig()
			conf.QueryIngestersWithin = tc.lookback
			q, err := newQuerier(
				conf,
				mockIngesterClientConfig(),
				newIngesterClientMockFactory(ingesterClient),
				mockReadRingWithOneActiveIngester(),
				&mockDeleteGettter{},
				store, limits)
			require.NoError(t, err)

			ctx := user.InjectOrgID(context.Background(), "test")

			res, err := q.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: &req})
			require.Nil(t, err)

			// since streams are loaded lazily, force iterators to exhaust
			//nolint:revive
			for res.Next() {
			}
			queryClient.AssertExpectations(t)
			ingesterClient.AssertExpectations(t)
			store.AssertExpectations(t)
		})
	}
}

func TestQuerier_buildQueryIntervals(t *testing.T) {
	// For simplicity it is always assumed that ingesterQueryStoreMaxLookback and queryIngestersWithin both would be set upto 11 hours so
	// overlappingQuery has range of last 11 hours while nonOverlappingQuery has range older than last 11 hours.
	// We would test the cases below with both the queries.
	overlappingQuery := QueryInterval{
		start: time.Now().Add(-6 * time.Hour),
		end:   time.Now(),
	}

	nonOverlappingQuery := QueryInterval{
		start: time.Now().Add(-24 * time.Hour),
		end:   time.Now().Add(-12 * time.Hour),
	}

	type response struct {
		ingesterQueryInterval *QueryInterval
		storeQueryInterval    *QueryInterval
	}

	compareResponse := func(t *testing.T, expectedResponse, actualResponse response) {
		if expectedResponse.ingesterQueryInterval == nil {
			require.Nil(t, actualResponse.ingesterQueryInterval)
		} else {
			require.InDelta(t, expectedResponse.ingesterQueryInterval.start.Unix(), actualResponse.ingesterQueryInterval.start.Unix(), 1)
			require.InDelta(t, expectedResponse.ingesterQueryInterval.end.Unix(), actualResponse.ingesterQueryInterval.end.Unix(), 1)
		}

		if expectedResponse.storeQueryInterval == nil {
			require.Nil(t, actualResponse.storeQueryInterval)
		} else {
			require.InDelta(t, expectedResponse.storeQueryInterval.start.Unix(), actualResponse.storeQueryInterval.start.Unix(), 1)
			require.InDelta(t, expectedResponse.storeQueryInterval.end.Unix(), actualResponse.storeQueryInterval.end.Unix(), 1)
		}
	}

	for _, tc := range []struct {
		name                                string
		ingesterQueryStoreMaxLookback       time.Duration
		queryIngestersWithin                time.Duration
		overlappingQueryExpectedResponse    response
		nonOverlappingQueryExpectedResponse response
	}{
		{
			name: "default values, query ingesters and store for whole duration",
			overlappingQueryExpectedResponse: response{ // query both store and ingesters
				ingesterQueryInterval: &overlappingQuery,
				storeQueryInterval:    &overlappingQuery,
			},
			nonOverlappingQueryExpectedResponse: response{ // query both store and ingesters
				ingesterQueryInterval: &nonOverlappingQuery,
				storeQueryInterval:    &nonOverlappingQuery,
			},
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 1h",
			ingesterQueryStoreMaxLookback: time.Hour,
			overlappingQueryExpectedResponse: response{ // query ingesters for last 1h and store until last 1h.
				ingesterQueryInterval: &QueryInterval{
					start: time.Now().Add(-time.Hour),
					end:   overlappingQuery.end,
				},
				storeQueryInterval: &QueryInterval{
					start: overlappingQuery.start,
					end:   time.Now().Add(-time.Hour),
				},
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 10h",
			ingesterQueryStoreMaxLookback: 10 * time.Hour,
			overlappingQueryExpectedResponse: response{ // query just the ingesters.
				ingesterQueryInterval: &overlappingQuery,
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 1h and queryIngestersWithin set to 2h, ingesterQueryStoreMaxLookback takes precedence",
			ingesterQueryStoreMaxLookback: time.Hour,
			queryIngestersWithin:          2 * time.Hour,
			overlappingQueryExpectedResponse: response{ // query ingesters for last 1h and store until last 1h.
				ingesterQueryInterval: &QueryInterval{
					start: time.Now().Add(-time.Hour),
					end:   overlappingQuery.end,
				},
				storeQueryInterval: &QueryInterval{
					start: overlappingQuery.start,
					end:   time.Now().Add(-time.Hour),
				},
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 2h and queryIngestersWithin set to 1h, ingesterQueryStoreMaxLookback takes precedence",
			ingesterQueryStoreMaxLookback: 2 * time.Hour,
			queryIngestersWithin:          time.Hour,
			overlappingQueryExpectedResponse: response{ // query ingesters for last 2h and store until last 2h.
				ingesterQueryInterval: &QueryInterval{
					start: time.Now().Add(-2 * time.Hour),
					end:   overlappingQuery.end,
				},
				storeQueryInterval: &QueryInterval{
					start: overlappingQuery.start,
					end:   time.Now().Add(-2 * time.Hour),
				},
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to -1, query just ingesters",
			ingesterQueryStoreMaxLookback: -1,
			overlappingQueryExpectedResponse: response{
				ingesterQueryInterval: &overlappingQuery,
			},
			nonOverlappingQueryExpectedResponse: response{
				ingesterQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                 "queryIngestersWithin set to 1h",
			queryIngestersWithin: time.Hour,
			overlappingQueryExpectedResponse: response{ // query both store and ingesters since query overlaps queryIngestersWithin
				ingesterQueryInterval: &overlappingQuery,
				storeQueryInterval:    &overlappingQuery,
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store since query doesn't overlap queryIngestersWithin
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
		{
			name:                 "queryIngestersWithin set to 10h",
			queryIngestersWithin: 10 * time.Hour,
			overlappingQueryExpectedResponse: response{ // query both store and ingesters since query overlaps queryIngestersWithin
				ingesterQueryInterval: &overlappingQuery,
				storeQueryInterval:    &overlappingQuery,
			},
			nonOverlappingQueryExpectedResponse: response{ // query just the store since query doesn't overlap queryIngestersWithin
				storeQueryInterval: &nonOverlappingQuery,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			querier := SingleTenantQuerier{cfg: Config{
				IngesterQueryStoreMaxLookback: tc.ingesterQueryStoreMaxLookback,
				QueryIngestersWithin:          tc.queryIngestersWithin,
			}}

			ingesterQueryInterval, storeQueryInterval := querier.buildQueryIntervals(overlappingQuery.start, overlappingQuery.end)
			compareResponse(t, tc.overlappingQueryExpectedResponse, response{
				ingesterQueryInterval: ingesterQueryInterval,
				storeQueryInterval:    storeQueryInterval,
			})

			ingesterQueryInterval, storeQueryInterval = querier.buildQueryIntervals(nonOverlappingQuery.start, nonOverlappingQuery.end)
			compareResponse(t, tc.nonOverlappingQueryExpectedResponse, response{
				ingesterQueryInterval: ingesterQueryInterval,
				storeQueryInterval:    storeQueryInterval,
			})
		})
	}
}

func TestQuerier_calculateIngesterMaxLookbackPeriod(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		ingesterQueryStoreMaxLookback time.Duration
		queryIngestersWithin          time.Duration
		expected                      time.Duration
	}{
		{
			name:     "defaults are set; infinite lookback period if no values are set",
			expected: -1,
		},
		{
			name:                          "only setting ingesterQueryStoreMaxLookback",
			ingesterQueryStoreMaxLookback: time.Hour,
			expected:                      time.Hour,
		},
		{
			name:                          "setting both ingesterQueryStoreMaxLookback and queryIngestersWithin; ingesterQueryStoreMaxLookback takes precedence",
			ingesterQueryStoreMaxLookback: time.Hour,
			queryIngestersWithin:          time.Minute,
			expected:                      time.Hour,
		},
		{
			name:                 "only setting queryIngestersWithin",
			queryIngestersWithin: time.Minute,
			expected:             time.Minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			querier := SingleTenantQuerier{cfg: Config{
				IngesterQueryStoreMaxLookback: tc.ingesterQueryStoreMaxLookback,
				QueryIngestersWithin:          tc.queryIngestersWithin,
			}}

			assert.Equal(t, tc.expected, querier.calculateIngesterMaxLookbackPeriod(querier.cfg.QueryIngestersWithin))
		})
	}
}

func TestQuerier_isWithinIngesterMaxLookbackPeriod(t *testing.T) {
	overlappingQuery := QueryInterval{
		start: time.Now().Add(-6 * time.Hour),
		end:   time.Now(),
	}

	nonOverlappingQuery := QueryInterval{
		start: time.Now().Add(-24 * time.Hour),
		end:   time.Now().Add(-12 * time.Hour),
	}

	for _, tc := range []struct {
		name                          string
		ingesterQueryStoreMaxLookback time.Duration
		queryIngestersWithin          time.Duration
		overlappingWithinRange        bool
		nonOverlappingWithinRange     bool
	}{
		{
			name:                      "default values, query ingesters and store for whole duration",
			overlappingWithinRange:    true,
			nonOverlappingWithinRange: true,
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 1h",
			ingesterQueryStoreMaxLookback: time.Hour,
			overlappingWithinRange:        true,
			nonOverlappingWithinRange:     false,
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 10h",
			ingesterQueryStoreMaxLookback: 10 * time.Hour,
			overlappingWithinRange:        true,
			nonOverlappingWithinRange:     false,
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to 1h and queryIngestersWithin set to 16h, ingesterQueryStoreMaxLookback takes precedence",
			ingesterQueryStoreMaxLookback: time.Hour,
			queryIngestersWithin:          16 * time.Hour, // if used, this would put the nonOverlapping query in range
			overlappingWithinRange:        true,
			nonOverlappingWithinRange:     false,
		},
		{
			name:                          "ingesterQueryStoreMaxLookback set to -1, query just ingesters",
			ingesterQueryStoreMaxLookback: -1,
			overlappingWithinRange:        true,
			nonOverlappingWithinRange:     true,
		},
		{
			name:                      "queryIngestersWithin set to 1h",
			queryIngestersWithin:      time.Hour,
			overlappingWithinRange:    true,
			nonOverlappingWithinRange: false,
		},
		{
			name:                      "queryIngestersWithin set to 10h",
			queryIngestersWithin:      10 * time.Hour,
			overlappingWithinRange:    true,
			nonOverlappingWithinRange: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			querier := SingleTenantQuerier{cfg: Config{
				IngesterQueryStoreMaxLookback: tc.ingesterQueryStoreMaxLookback,
				QueryIngestersWithin:          tc.queryIngestersWithin,
			}}

			lookbackPeriod := querier.calculateIngesterMaxLookbackPeriod(querier.cfg.QueryIngestersWithin)
			assert.Equal(t, tc.overlappingWithinRange, querier.isWithinIngesterMaxLookbackPeriod(lookbackPeriod, overlappingQuery.end))
			assert.Equal(t, tc.nonOverlappingWithinRange, querier.isWithinIngesterMaxLookbackPeriod(lookbackPeriod, nonOverlappingQuery.end))
		})
	}
}

func TestQuerier_RequestingIngesters(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "test")

	requestMapping := map[string]struct {
		ingesterMethod string
		storeMethod    string
	}{
		"SelectLogs": {
			ingesterMethod: "Query",
			storeMethod:    "SelectLogs",
		},
		"SelectSamples": {
			ingesterMethod: "QuerySample",
			storeMethod:    "SelectSamples",
		},
		"LabelValuesForMetricName": {
			ingesterMethod: "Label",
			storeMethod:    "LabelValuesForMetricName",
		},
		"LabelNamesForMetricName": {
			ingesterMethod: "Label",
			storeMethod:    "LabelNamesForMetricName",
		},
		"Series": {
			ingesterMethod: "Series",
			storeMethod:    "SelectSeries",
		},
	}

	tests := []struct {
		desc                             string
		start, end                       time.Time
		setIngesterQueryStoreMaxLookback bool
		expectedCallsStore               int
		expectedCallsIngesters           int
	}{
		{
			desc:                   "Data in storage and ingesters",
			start:                  time.Now().Add(-time.Hour * 2),
			end:                    time.Now(),
			expectedCallsStore:     1,
			expectedCallsIngesters: 1,
		},
		{
			desc:                   "Data in ingesters (IngesterQueryStoreMaxLookback not set)",
			start:                  time.Now().Add(-time.Minute * 15),
			end:                    time.Now(),
			expectedCallsStore:     1,
			expectedCallsIngesters: 1,
		},
		{
			desc:                   "Data only in storage",
			start:                  time.Now().Add(-time.Hour * 2),
			end:                    time.Now().Add(-time.Hour * 1),
			expectedCallsStore:     1,
			expectedCallsIngesters: 0,
		},
		{
			desc:                             "Data in ingesters (IngesterQueryStoreMaxLookback set)",
			start:                            time.Now().Add(-time.Minute * 15),
			end:                              time.Now(),
			setIngesterQueryStoreMaxLookback: true,
			expectedCallsStore:               0,
			expectedCallsIngesters:           1,
		},
	}

	requests := []struct {
		name string
		do   func(querier *SingleTenantQuerier, start, end time.Time) error
	}{
		{
			name: "SelectLogs",
			do: func(querier *SingleTenantQuerier, start, end time.Time) error {
				_, err := querier.SelectLogs(ctx, logql.SelectLogParams{
					QueryRequest: &logproto.QueryRequest{
						Selector:  `{type="test", fail="yes"} |= "foo"`,
						Limit:     10,
						Start:     start,
						End:       end,
						Direction: logproto.FORWARD,
						Plan:      testutil.MustPlan(`{type="test", fail="yes"} |= "foo"`),
					},
				})

				return err
			},
		},
		{
			name: "SelectSamples",
			do: func(querier *SingleTenantQuerier, start, end time.Time) error {
				_, err := querier.SelectSamples(ctx, logql.SelectSampleParams{
					SampleQueryRequest: &logproto.SampleQueryRequest{
						Selector: `count_over_time({foo="bar"}[5m])`,
						Start:    start,
						End:      end,
						Plan:     testutil.MustPlan(`count_over_time({foo="bar"}[5m])`),
					},
				})
				return err
			},
		},
		{
			name: "LabelValuesForMetricName",
			do: func(querier *SingleTenantQuerier, start, end time.Time) error {
				_, err := querier.Label(ctx, &logproto.LabelRequest{
					Name:   "type",
					Values: true,
					Start:  &start,
					End:    &end,
				})
				return err
			},
		},
		{
			name: "LabelNamesForMetricName",
			do: func(querier *SingleTenantQuerier, start, end time.Time) error {
				_, err := querier.Label(ctx, &logproto.LabelRequest{
					Values: false,
					Start:  &start,
					End:    &end,
				})
				return err
			},
		},
		{
			name: "Series",
			do: func(querier *SingleTenantQuerier, start, end time.Time) error {
				_, err := querier.Series(ctx, &logproto.SeriesRequest{
					Start: start,
					End:   end,
				})
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			conf := mockQuerierConfig()
			conf.QueryIngestersWithin = time.Minute * 30
			if tc.setIngesterQueryStoreMaxLookback {
				conf.IngesterQueryStoreMaxLookback = conf.QueryIngestersWithin
			}

			limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
			require.NoError(t, err)

			for _, request := range requests {
				t.Run(request.name, func(t *testing.T) {
					ingesterClient, store, querier, err := setupIngesterQuerierMocks(conf, limits)
					require.NoError(t, err)

					err = request.do(querier, tc.start, tc.end)
					require.NoError(t, err)

					callsIngesters := ingesterClient.GetMockedCallsByMethod(requestMapping[request.name].ingesterMethod)
					assert.Equal(t, tc.expectedCallsIngesters, len(callsIngesters))

					callsStore := store.GetMockedCallsByMethod(requestMapping[request.name].storeMethod)
					assert.Equal(t, tc.expectedCallsStore, len(callsStore))
				})
			}
		})
	}
}

func TestQuerier_Volumes(t *testing.T) {
	t.Run("it returns volumes from the store", func(t *testing.T) {
		ret := &logproto.VolumeResponse{Volumes: []logproto.Volume{
			{Name: "foo", Volume: 38},
		}}

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		ingesterClient := newQuerierClientMock()
		store := newStoreMock()
		store.On("Volume", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ret, nil)

		conf := mockQuerierConfig()
		conf.QueryIngestersWithin = time.Minute * 30
		conf.IngesterQueryStoreMaxLookback = conf.QueryIngestersWithin

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			store, limits)
		require.NoError(t, err)

		now := time.Now()
		from := model.TimeFromUnix(now.Add(-1 * time.Hour).Unix())
		through := model.TimeFromUnix(now.Add(-35 * time.Minute).Unix())
		req := &logproto.VolumeRequest{From: from, Through: through, Matchers: `{}`, Limit: 10}
		ctx := user.InjectOrgID(context.Background(), "test")
		resp, err := querier.Volume(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []logproto.Volume{{Name: "foo", Volume: 38}}, resp.Volumes)
	})

	t.Run("it returns volumes from the ingester", func(t *testing.T) {
		ret := &logproto.VolumeResponse{Volumes: []logproto.Volume{
			{Name: "foo", Volume: 38},
		}}

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("GetVolume", mock.Anything, mock.Anything, mock.Anything).Return(ret, nil)

		store := newStoreMock()

		conf := mockQuerierConfig()
		conf.QueryIngestersWithin = time.Minute * 30
		conf.IngesterQueryStoreMaxLookback = conf.QueryIngestersWithin

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			store, limits)
		require.NoError(t, err)

		now := time.Now()
		from := model.TimeFromUnix(now.Add(-15 * time.Minute).Unix())
		through := model.TimeFromUnix(now.Unix())
		req := &logproto.VolumeRequest{From: from, Through: through, Matchers: `{}`, Limit: 10}
		ctx := user.InjectOrgID(context.Background(), "test")
		resp, err := querier.Volume(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []logproto.Volume{{Name: "foo", Volume: 38}}, resp.Volumes)
	})

	t.Run("it merges volumes from the store and ingester", func(t *testing.T) {
		ret := &logproto.VolumeResponse{Volumes: []logproto.Volume{
			{Name: "foo", Volume: 38},
		}}

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("GetVolume", mock.Anything, mock.Anything, mock.Anything).Return(ret, nil)

		store := newStoreMock()
		store.On("Volume", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ret, nil)

		conf := mockQuerierConfig()
		conf.QueryIngestersWithin = time.Minute * 30
		conf.IngesterQueryStoreMaxLookback = conf.QueryIngestersWithin

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			store, limits)
		require.NoError(t, err)

		now := time.Now()
		from := model.TimeFromUnix(now.Add(-time.Hour).Unix())
		through := model.TimeFromUnix(now.Unix())
		req := &logproto.VolumeRequest{From: from, Through: through, Matchers: `{}`, Limit: 10}
		ctx := user.InjectOrgID(context.Background(), "test")
		resp, err := querier.Volume(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []logproto.Volume{{Name: "foo", Volume: 76}}, resp.Volumes)
	})
}

func setupIngesterQuerierMocks(conf Config, limits *validation.Overrides) (*querierClientMock, *storeMock, *SingleTenantQuerier, error) {
	queryClient := newQueryClientMock()
	queryClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 1)}), nil)

	querySampleClient := newQuerySampleClientMock()
	querySampleClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 1)}), nil)

	ingesterClient := newQuerierClientMock()
	ingesterClient.On("Query", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)
	ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(querySampleClient, nil)
	ingesterClient.On("Label", mock.Anything, mock.Anything, mock.Anything).Return(mockLabelResponse([]string{"bar"}), nil)
	ingesterClient.On("Series", mock.Anything, mock.Anything, mock.Anything).Return(&logproto.SeriesResponse{
		Series: []logproto.SeriesIdentifier{
			{
				Labels: []logproto.SeriesIdentifier_LabelsEntry{{Key: "bar", Value: "1"}},
			},
		},
	}, nil)
	ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything).Return(&logproto.DetectedLabelsResponse{
		DetectedLabels: []*logproto.DetectedLabel{
			{Label: "pod", Cardinality: 1},
			{Label: "namespace", Cardinality: 3},
			{Label: "customerId", Cardinality: 200},
		},
	}, nil)

	store := newStoreMock()
	store.On("SelectLogs", mock.Anything, mock.Anything).Return(mockStreamIterator(0, 1), nil)
	store.On("SelectSamples", mock.Anything, mock.Anything).Return(mockSampleIterator(querySampleClient), nil)
	store.On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]string{"1", "2", "3"}, nil)
	store.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]string{"foo"}, nil)
	store.On("SelectSeries", mock.Anything, mock.Anything).Return([]logproto.SeriesIdentifier{
		{Labels: []logproto.SeriesIdentifier_LabelsEntry{{Key: "foo", Value: "1"}}},
	}, nil)

	querier, err := newQuerier(
		conf,
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		&mockDeleteGettter{},
		store, limits)
	if err != nil {
		return nil, nil, nil, err
	}

	return ingesterClient, store, querier, nil
}

func TestQuerier_SelectLogWithDeletes(t *testing.T) {
	store := newStoreMock()
	store.On("SelectLogs", mock.Anything, mock.Anything).Return(mockStreamIterator(1, 2), nil)

	queryClient := newQueryClientMock()
	queryClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 2)}), nil)

	ingesterClient := newQuerierClientMock()
	ingesterClient.On("Query", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	delGetter := &mockDeleteGettter{
		results: []deletionproto.DeleteRequest{
			{Query: `0`, StartTime: 0, EndTime: 100},
			{Query: `1`, StartTime: 200, EndTime: 400},
			{Query: `2`, StartTime: 400, EndTime: 500},
			{Query: `3`, StartTime: 500, EndTime: 700},
			{Query: `4`, StartTime: 700, EndTime: 900},
		},
	}

	q, err := newQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		delGetter, store, limits)
	require.NoError(t, err)

	ctx := user.InjectOrgID(context.Background(), "test")

	request := logproto.QueryRequest{
		Selector:  `{type="test"} |= "foo"`,
		Limit:     10,
		Start:     time.Unix(0, 300000000),
		End:       time.Unix(0, 600000000),
		Direction: logproto.FORWARD,
		Plan:      testutil.MustPlan(`{type="test"} |= "foo"`),
	}

	_, err = q.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: &request})
	require.NoError(t, err)

	expectedRequest := &logproto.QueryRequest{
		Selector:  request.Selector,
		Limit:     request.Limit,
		Start:     request.Start,
		End:       request.End,
		Direction: request.Direction,
		Deletes: []*logproto.Delete{
			{Selector: "1", Start: 200000000, End: 400000000},
			{Selector: "2", Start: 400000000, End: 500000000},
			{Selector: "3", Start: 500000000, End: 700000000},
		},
		Plan: testutil.MustPlan(request.Selector),
	}

	require.Contains(t, store.Calls[0].Arguments, logql.SelectLogParams{QueryRequest: expectedRequest})
	require.Contains(t, ingesterClient.Calls[0].Arguments, expectedRequest)
	require.Equal(t, "test", delGetter.user)
}

func TestQuerier_SelectSamplesWithDeletes(t *testing.T) {
	queryClient := newQuerySampleClientMock()
	queryClient.On("Recv").Return(mockQueryResponse([]logproto.Stream{mockStream(1, 2)}), nil)

	store := newStoreMock()
	store.On("SelectSamples", mock.Anything, mock.Anything).Return(mockSampleIterator(queryClient), nil)

	ingesterClient := newQuerierClientMock()
	ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	delGetter := &mockDeleteGettter{
		results: []deletionproto.DeleteRequest{
			{Query: `0`, StartTime: 0, EndTime: 100},
			{Query: `1`, StartTime: 200, EndTime: 400},
			{Query: `2`, StartTime: 400, EndTime: 500},
			{Query: `3`, StartTime: 500, EndTime: 700},
			{Query: `4`, StartTime: 700, EndTime: 900},
		},
	}

	q, err := newQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		delGetter, store, limits)
	require.NoError(t, err)

	ctx := user.InjectOrgID(context.Background(), "test")

	request := logproto.SampleQueryRequest{
		Selector: `count_over_time({foo="bar"}[5m])`,
		Start:    time.Unix(0, 300000000),
		End:      time.Unix(0, 600000000),
		Plan:     testutil.MustPlan(`count_over_time({foo="bar"}[5m])`),
	}

	_, err = q.SelectSamples(ctx, logql.SelectSampleParams{SampleQueryRequest: &request})
	require.NoError(t, err)

	expectedRequest := logql.SelectSampleParams{
		SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: request.Selector,
			Start:    request.Start,
			End:      request.End,
			Deletes: []*logproto.Delete{
				{Selector: "1", Start: 200000000, End: 400000000},
				{Selector: "2", Start: 400000000, End: 500000000},
				{Selector: "3", Start: 500000000, End: 700000000},
			},
			Plan: testutil.MustPlan(request.Selector),
		},
	}

	require.Contains(t, store.Calls[0].Arguments, expectedRequest)
	require.Contains(t, ingesterClient.Calls[0].Arguments, expectedRequest.SampleQueryRequest)
	require.Equal(t, "test", delGetter.user)
}

func TestQuerier_SelectSamples_StreamOrder(t *testing.T) {
	selector := `count_over_time({foo="bar"}[5m])`
	newRequest := func(order logproto.SampleOrder) logql.SelectSampleParams {
		return logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Start:    time.Unix(0, 0),
			End:      time.Unix(0, 21),
			Plan:     testutil.MustPlan(selector),
			Order:    order,
		}}
	}

	t.Run("stream-first order groups the ingester's and the store's streams, not interleaved by timestamp", func(t *testing.T) {
		queryClient := newQuerySampleClientMock()
		queryClient.On("Recv").Return(&logproto.SampleQueryResponse{
			Series: []logproto.Series{{
				Labels:     `{stream="a"}`,
				StreamHash: 10,
				Samples:    []logproto.Sample{{Timestamp: 2, Hash: 2, Value: 1}, {Timestamp: 3, Hash: 3, Value: 1}},
			}},
		}, nil).Once()
		queryClient.On("Recv").Return(&logproto.SampleQueryResponse{
			Series: []logproto.Series{{
				Labels:     `{stream="c"}`,
				StreamHash: 30,
				Samples:    []logproto.Sample{{Timestamp: 6, Hash: 6, Value: 1}, {Timestamp: 7, Hash: 7, Value: 1}},
			}},
		}, nil).Once()
		queryClient.On("Recv").Return(nil, io.EOF)

		store := newStoreMock()
		store.On("SelectSamples", mock.Anything, mock.Anything).Return(iter.NewStreamFirstSortSampleIterator([]iter.SampleIterator{
			iter.NewSeriesIterator(logproto.Series{
				Labels:     `{stream="b"}`,
				StreamHash: 20,
				Samples:    []logproto.Sample{{Timestamp: 1, Hash: 1, Value: 1}, {Timestamp: 8, Hash: 8, Value: 1}},
			}),
			iter.NewSeriesIterator(logproto.Series{
				Labels:     `{stream="d"}`,
				StreamHash: 40,
				Samples:    []logproto.Sample{{Timestamp: 4, Hash: 4, Value: 1}, {Timestamp: 5, Hash: 5, Value: 1}},
			}),
		}), nil)

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		q, err := newQuerier(
			mockQuerierConfig(),
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{}, store, limits)
		require.NoError(t, err)

		ctx := user.InjectOrgID(context.Background(), "test")
		it, err := q.SelectSamples(ctx, newRequest(logproto.SAMPLE_ORDER_BY_STREAM))
		require.NoError(t, err)

		var got []int64
		for it.Next() {
			got = append(got, it.At().Timestamp)
		}
		require.NoError(t, it.Err())
		require.Equal(t, []int64{2, 3, 1, 8, 6, 7, 4, 5}, got, "must group by StreamHash (10, 20, 30, 40 in turn), not interleave by timestamp")
	})

	t.Run("an unknown order is rejected once every source has already answered, closing what was opened", func(t *testing.T) {
		var closed atomic.Int64
		store := newStoreMock()
		store.On("SelectSamples", mock.Anything, mock.Anything).Return(&closeTrackingSampleIterator{
			SampleIterator: iter.NewSeriesIterator(logproto.Series{Labels: `{stream="a"}`}),
			closed:         &closed,
		}, nil)
		ingesterClient := newQuerierClientMock()

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		cfg := mockQuerierConfig()
		cfg.QueryStoreOnly = true
		q, err := newQuerier(
			cfg,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{}, store, limits)
		require.NoError(t, err)

		ctx := user.InjectOrgID(context.Background(), "test")
		_, err = q.SelectSamples(ctx, newRequest(logproto.SampleOrder(99)))
		require.ErrorContains(t, err, "unknown sample order")

		ingesterClient.AssertNotCalled(t, "QuerySample", mock.Anything, mock.Anything, mock.Anything)
		require.Equal(t, int64(1), closed.Load(), "the store's iterator, already open when the order was rejected, must be closed")
	})

	t.Run("closes an already-opened ingester iterator when the store call that follows fails", func(t *testing.T) {
		queryClient := newQuerySampleClientMock()
		queryClient.On("Recv").Return(nil, io.EOF)
		ingesterClient := newQuerierClientMock()
		ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)

		storeErr := errors.New("store unavailable")
		store := newStoreMock()
		store.On("SelectSamples", mock.Anything, mock.Anything).Return(nil, storeErr)

		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)

		q, err := newQuerier(
			mockQuerierConfig(),
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{}, store, limits)
		require.NoError(t, err)

		ctx := user.InjectOrgID(context.Background(), "test")
		_, err = q.SelectSamples(ctx, newRequest(logproto.SAMPLE_ORDER_BY_TIMESTAMP))
		require.ErrorIs(t, err, storeErr)

		// The ingester's gRPC stream opens successfully regardless of what the server will
		// eventually do with it; closing it is what tears that stream down.
		require.Equal(t, 1, queryClient.closeSendCalls)
	})
}

func newQuerier(cfg Config, clientCfg client.Config, clientFactory ring_client.PoolFactory, ring ring.ReadRing, dg *mockDeleteGettter, store storage.Store, limits *validation.Overrides) (*SingleTenantQuerier, error) {
	iq, err := newIngesterQuerier(cfg, clientCfg, ring, nil, nil, clientFactory, constants.Loki, util_log.Logger)
	if err != nil {
		return nil, err
	}

	return New(cfg, store, nil, iq, limits, dg, log.NewNopLogger(), nil, 0, 0)
}

func TestQuerier_DetectedLabels(t *testing.T) {
	manyValues := []string{}
	now := time.Now()
	for i := 0; i < 60; i++ {
		manyValues = append(manyValues, "a"+strconv.Itoa(i))
	}

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	ctx := user.InjectOrgID(context.Background(), "test")

	conf := mockQuerierConfig()
	conf.IngesterQueryStoreMaxLookback = 0

	request := logproto.DetectedLabelsRequest{
		Start: now,
		End:   now,
		Query: "",
	}

	t.Run("when both store and ingester responses are present, a combined response is returned", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"cluster":       {Values: []string{"ingester"}},
			"ingesterLabel": {Values: []string{"abc", "def", "ghi", "abc"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{"storeLabel"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel", mock.Anything).
			Return([]string{"val1", "val2"}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		calls := ingesterClient.GetMockedCallsByMethod("GetDetectedLabels")
		assert.Equal(t, 1, len(calls))

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 3)
		expectedCardinality := map[string]uint64{"storeLabel": 2, "ingesterLabel": 3, "cluster": 1}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("when both store and ingester responses are present, duplicates are removed", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"cluster":       {Values: []string{"ingester"}},
			"ingesterLabel": {Values: []string{"abc", "def", "ghi", "abc"}},
			"commonLabel":   {Values: []string{"abc", "def", "ghi", "abc"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{"storeLabel", "commonLabel"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel", mock.Anything).
			Return([]string{"val1", "val2"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "commonLabel", mock.Anything).
			Return([]string{"def", "xyz", "lmo", "abc"}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		calls := ingesterClient.GetMockedCallsByMethod("GetDetectedLabels")
		assert.Equal(t, 1, len(calls))

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 4)

		expectedCardinality := map[string]uint64{"storeLabel": 2, "ingesterLabel": 3, "cluster": 1, "commonLabel": 5}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("returns a response when ingester data is empty", func(t *testing.T) {
		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&logproto.LabelToValuesResponse{}, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{"storeLabel1", "storeLabel2"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel1", mock.Anything).
			Return([]string{"val1", "val2"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel2", mock.Anything).
			Return([]string{"val1", "val2"}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 2)
		expectedCardinality := map[string]uint64{"storeLabel1": 2, "storeLabel2": 2}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("label is not present when the values are nil", func(t *testing.T) {
		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&logproto.LabelToValuesResponse{}, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{"storeLabel1", "pod"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel1", mock.Anything).
			Return([]string{"val1", "val2"}, nil).
			On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "pod", mock.Anything).
			Return(nil, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 1)
		expectedCardinality := map[string]uint64{"storeLabel1": 2}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("returns a response when store data is empty", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"cluster":       {Values: []string{"ingester"}},
			"ingesterLabel": {Values: []string{"abc", "def", "ghi", "abc"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 2)
		expectedCardinality := map[string]uint64{"cluster": 1, "ingesterLabel": 3}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("id types like uuids, guids and numbers are not relevant detected labels", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"all-ints":   {Values: []string{"1", "2", "3", "4"}},
			"all-floats": {Values: []string{"1.2", "2.3", "3.4", "4.5"}},
			"all-uuids":  {Values: []string{"751e8ee6-b377-4b2e-b7b5-5508fbe980ef", "6b7e2663-8ecb-42e1-8bdc-0c5de70185b3", "2e1e67ff-be4f-47b8-aee1-5d67ff1ddabf", "c95b2d62-74ed-4ed7-a8a1-eb72fc67946e"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 0)
	})

	t.Run("allows boolean values, even if numeric", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"boolean-ints":            {Values: []string{"0", "1"}},
			"boolean-bools":           {Values: []string{"true", "false"}},
			"boolean-bools-uppercase": {Values: []string{"TRUE", "FALSE"}},
			"single-id":               {Values: []string{"751e8ee6-b377-4b2e-b7b5-5508fbe980ef"}},
			"non-boolean-ints":        {Values: []string{"6", "7"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 3)

		foundLabels := make([]string, 0, len(detectedLabels))
		for _, d := range detectedLabels {
			foundLabels = append(foundLabels, d.Label)
		}

		assert.ElementsMatch(t, []string{"boolean-ints", "boolean-bools", "boolean-bools-uppercase"}, foundLabels)
	})

	t.Run("static labels are always returned no matter their cardinality or value types", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"cluster":   {Values: []string{"val1"}},
			"namespace": {Values: manyValues},
			"pod":       {Values: []string{"1", "2", "3", "4"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)
		request := logproto.DetectedLabelsRequest{
			Start: now,
			End:   now,
			Query: "",
		}

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		detectedLabels := resp.DetectedLabels
		assert.Len(t, detectedLabels, 3)
		expectedCardinality := map[string]uint64{"cluster": 1, "pod": 4, "namespace": 60}
		for _, d := range detectedLabels {
			card := expectedCardinality[d.Label]
			assert.Equal(t, d.Cardinality, card, "Expected cardinality mismatch for: ", d.Label)
		}
	})

	t.Run("no panics with ingester response is nil", func(t *testing.T) {
		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)
		request := logproto.DetectedLabelsRequest{
			Start: now,
			End:   now.Add(2 * time.Hour),
			Query: "",
		}

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		_, err = querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)
	})

	t.Run("boolean values from multiple ingesters are deduplicated before the relevance check", func(t *testing.T) {
		ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"boolean-ints": {Values: []string{"0", "1"}},
		}}

		ingesterClient := newQuerierClientMock()
		storeClient := newStoreMock()

		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(&ingesterResponse, nil)
		storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]string{}, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			newReadRingMock([]ring.InstanceDesc{
				mockInstanceDescWithZone("ingester-1", ring.ACTIVE, ""),
				mockInstanceDescWithZone("ingester-2", ring.ACTIVE, ""),
			}, 0),
			&mockDeleteGettter{},
			storeClient, limits)
		require.NoError(t, err)

		resp, err := querier.DetectedLabels(ctx, &request)
		require.NoError(t, err)

		// Both ingesters were queried through the same mock client.
		calls := ingesterClient.GetMockedCallsByMethod("GetDetectedLabels")
		require.Equal(t, 2, len(calls))

		detectedLabels := resp.DetectedLabels
		foundLabels := make([]string, 0, len(detectedLabels))
		for _, d := range detectedLabels {
			foundLabels = append(foundLabels, d.Label)
		}

		// The merged values from both ingesters are deduplicated to {0,1}
		// before shouldRejectLabel applies the boolean carve-out, so the
		// label is kept.
		assert.Contains(t, foundLabels, "boolean-ints")
		for _, d := range detectedLabels {
			if d.Label == "boolean-ints" {
				assert.Equal(t, uint64(2), d.Cardinality)
			}
		}
	})
}

func BenchmarkQuerierDetectedLabels(b *testing.B) {
	now := time.Now()

	limits, _ := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	ctx := user.InjectOrgID(context.Background(), "test")

	conf := mockQuerierConfig()
	conf.IngesterQueryStoreMaxLookback = 0

	request := logproto.DetectedLabelsRequest{
		Start: now,
		End:   now,
		Query: "",
	}
	ingesterResponse := logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
		"cluster":       {Values: []string{"ingester"}},
		"ingesterLabel": {Values: []string{"abc", "def", "ghi", "abc"}},
	}}

	ingesterClient := newQuerierClientMock()
	storeClient := newStoreMock()

	ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&ingesterResponse, nil)
	storeClient.On("LabelNamesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]string{"storeLabel"}, nil).
		On("LabelValuesForMetricName", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "storeLabel", mock.Anything).
		Return([]string{"val1", "val2"}, nil)

	querier, _ := newQuerier(
		conf,
		mockIngesterClientConfig(),
		newIngesterClientMockFactory(ingesterClient),
		mockReadRingWithOneActiveIngester(),
		&mockDeleteGettter{},
		storeClient, limits)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err := querier.DetectedLabels(ctx, &request)
		assert.NoError(b, err)
	}
}

func TestSingleTenantQuerier_storeForSelectSamples(t *testing.T) {
	var (
		now        = time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
		storageLag = 3 * time.Hour
		lagEdge    = now.Add(-storageLag)
		hour       = func(h int) time.Time { return time.Date(2026, 1, 10, h, 0, 0, 0, time.UTC) }
	)

	type timeRange struct{ start, end time.Time }

	// selectRangesWithLimits returns the time ranges the chunk store and the data-object store were
	// asked for, when the querier reads the store leg of a request from start to end.
	selectRangesWithLimits := func(t *testing.T, limits querier_limits.Limits, withDataObjStore bool, options *logproto.DataObjOptions, order logproto.SampleOrder, start, end time.Time) (chunks, dataObjs []timeRange) {
		t.Helper()
		chunkStore, dataObjStore := &mockStore{}, &mockStore{}

		var querierDataObjStore Store
		if withDataObjStore {
			querierDataObjStore = dataObjStore
		}
		cfg := Config{DataObjStorageLag: storageLag}
		q, err := New(cfg, chunkStore, querierDataObjStore, nil, limits, &mockDeleteGettter{}, log.NewNopLogger(), nil, 0, 0)
		require.NoError(t, err)
		q.now = func() time.Time { return now }

		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Start: start, End: end, Order: order, DataObjOptions: options}}
		ctx := user.InjectOrgID(context.Background(), "tenant")
		store, err := q.storeForSelectSamples(ctx, params)
		require.NoError(t, err)
		it, err := store.SelectSamples(ctx, params)
		require.NoError(t, err)
		require.NoError(t, it.Close())

		for _, req := range chunkStore.receivedSampleReqs {
			chunks = append(chunks, timeRange{req.Start.UTC(), req.End.UTC()})
		}
		for _, req := range dataObjStore.receivedSampleReqs {
			dataObjs = append(dataObjs, timeRange{req.Start.UTC(), req.End.UTC()})
		}
		return chunks, dataObjs
	}

	// selectRangesFor is selectRangesWithLimits with limits that return tenantStart as the read start.
	selectRangesFor := func(t *testing.T, tenantStart time.Time, withDataObjStore bool, options *logproto.DataObjOptions, order logproto.SampleOrder, start, end time.Time) (chunks, dataObjs []timeRange) {
		t.Helper()
		return selectRangesWithLimits(t, &testutil.MockLimits{DataObjReadStartVal: tenantStart}, withDataObjStore, options, order, start, end)
	}

	// selectRanges is selectRangesFor with a request that the query-frontend marked eligible.
	selectRanges := func(t *testing.T, tenantStart time.Time, withDataObjStore bool, order logproto.SampleOrder, start, end time.Time) (chunks, dataObjs []timeRange) {
		t.Helper()
		return selectRangesFor(t, tenantStart, withDataObjStore, &logproto.DataObjOptions{Eligible: true}, order, start, end)
	}

	t.Run("reads only chunks for a request without data-object options", func(t *testing.T) {
		chunks, dataObjs := selectRangesFor(t, hour(0), true, nil, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks for a request the query-frontend did not mark eligible", func(t *testing.T) {
		chunks, dataObjs := selectRangesFor(t, hour(0), true, &logproto.DataObjOptions{}, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks for a tenant without a data-object start time", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, time.Time{}, true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks for a timestamp-first request", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), true, logproto.SAMPLE_ORDER_BY_TIMESTAMP, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks when the querier has no data-object store", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), false, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads data objects for a tenant start time at the Unix epoch", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, time.Unix(0, 0).UTC(), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Empty(t, chunks)
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, dataObjs)
	})

	t.Run("reads data objects for a tenant start time before the Unix epoch", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, time.Unix(-3600, 0).UTC(), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Empty(t, chunks)
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, dataObjs)
	})

	t.Run("reads only data objects for a request inside the data-object range", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Empty(t, chunks)
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, dataObjs)
	})

	t.Run("reads chunks before the tenant start time and data objects after it", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(2), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(3))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Equal(t, []timeRange{{hour(2), hour(3)}}, dataObjs)
	})

	t.Run("reads data objects up to now minus the storage lag and chunks after it", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(8), now)
		require.Equal(t, []timeRange{{lagEdge, now}}, chunks)
		require.Equal(t, []timeRange{{hour(8), lagEdge}}, dataObjs)
	})

	t.Run("reads chunks before the tenant start time, data objects up to now minus the storage lag, and chunks after it", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(2), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), now)
		require.Equal(t, []timeRange{{hour(1), hour(2)}, {lagEdge, now}}, chunks)
		require.Equal(t, []timeRange{{hour(2), lagEdge}}, dataObjs)
	})

	t.Run("reads chunks before now minus the retention period and data objects after it", func(t *testing.T) {
		overrides, err := validation.NewOverrides(validation.Limits{
			DataObjQueryStartTime: flagext.Time(hour(0)),
			RetentionPeriod:       model.Duration(10 * time.Hour),
		}, nil)
		require.NoError(t, err)

		chunks, dataObjs := selectRangesWithLimits(t, overrides, true, &logproto.DataObjOptions{Eligible: true}, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), lagEdge)
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Equal(t, []timeRange{{hour(2), lagEdge}}, dataObjs)
	})

	t.Run("reads only chunks for a request that ends exactly at the tenant start time", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(2), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks for a request that starts exactly at now minus the storage lag", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), true, logproto.SAMPLE_ORDER_BY_STREAM, lagEdge, now)
		require.Equal(t, []timeRange{{lagEdge, now}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("returns an error for a stream-first request without a tenant", func(t *testing.T) {
		q, err := New(Config{DataObjStorageLag: storageLag}, &mockStore{}, &mockStore{}, nil, &testutil.MockLimits{DataObjReadStartVal: hour(0)}, &mockDeleteGettter{}, log.NewNopLogger(), nil, 0, 0)
		require.NoError(t, err)

		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Start: hour(1), End: hour(2), Order: logproto.SAMPLE_ORDER_BY_STREAM, DataObjOptions: &logproto.DataObjOptions{Eligible: true}}}
		_, err = q.storeForSelectSamples(context.Background(), params)
		require.Error(t, err)
	})

	t.Run("reads only chunks for a request that ends before the tenant start time", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(3), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), hour(2))
		require.Equal(t, []timeRange{{hour(1), hour(2)}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks for a request that starts after now minus the storage lag", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, hour(0), true, logproto.SAMPLE_ORDER_BY_STREAM, lagEdge.Add(time.Minute), now)
		require.Equal(t, []timeRange{{lagEdge.Add(time.Minute), now}}, chunks)
		require.Empty(t, dataObjs)
	})

	t.Run("reads only chunks when the tenant start time is after now minus the storage lag", func(t *testing.T) {
		chunks, dataObjs := selectRanges(t, lagEdge.Add(time.Minute), true, logproto.SAMPLE_ORDER_BY_STREAM, hour(1), now)
		require.Equal(t, []timeRange{{hour(1), now}}, chunks)
		require.Empty(t, dataObjs)
	})
}

func TestConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		overrideConfig func(cfg *Config)
		wantErr        string
	}{
		{
			name:           "accepts the default config",
			overrideConfig: func(*Config) {},
		},
		{
			name: "rejects a querier that is both store-only and ingester-only",
			overrideConfig: func(cfg *Config) {
				cfg.QueryStoreOnly = true
				cfg.QueryIngesterOnly = true
			},
			wantErr: "querier.query_store_only and querier.query_ingester_only cannot both be true",
		},
		{
			name: "accepts any ingester lookback when data objects are disabled",
			overrideConfig: func(cfg *Config) {
				cfg.QueryIngestersWithin = 0
			},
		},
		{
			name: "accepts a store-only querier without an ingester lookback",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryStoreOnly = true
				cfg.QueryIngestersWithin = 0
			},
		},
		{
			name: "accepts an ingester-only querier without an ingester lookback",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryIngesterOnly = true
				cfg.QueryIngestersWithin = 0
			},
		},
		{
			name: "accepts a storage lag equal to the ingester lookback",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryIngestersWithin = 3 * time.Hour
				cfg.DataObjStorageLag = 3 * time.Hour
			},
		},
		{
			name: "accepts a storage lag greater than the ingester lookback",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryIngestersWithin = 2 * time.Hour
				cfg.DataObjStorageLag = 3 * time.Hour
			},
		},
		{
			name: "rejects a querier that sends every query to the ingesters",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryIngestersWithin = 0
				cfg.DataObjStorageLag = 3 * time.Hour
			},
			wantErr: "querier.query_ingesters_within must be greater than 0",
		},
		{
			name: "rejects a storage lag lower than the ingester lookback",
			overrideConfig: func(cfg *Config) {
				cfg.DataObjEnabled = true
				cfg.QueryIngestersWithin = 3 * time.Hour
				cfg.DataObjStorageLag = 2 * time.Hour
			},
			wantErr: "dataobj.storage_lag (2h0m0s) must not be lower than querier.query_ingesters_within (3h0m0s)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			flagext.DefaultValues(&cfg)
			tc.overrideConfig(&cfg)

			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
