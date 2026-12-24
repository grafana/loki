package queryrange

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v4"

	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logproto"
	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/seriesvolume"
	"github.com/grafana/loki/v3/pkg/util"
)

var nilMetrics = NewSplitByMetrics(nil)

var testSchemas = func() []config.PeriodConfig {
	confS := `
- from: "1950-01-01"
  store: boltdb-shipper
  object_store: gcs
  schema: v12
`

	var confs []config.PeriodConfig
	if err := yaml.Unmarshal([]byte(confS), &confs); err != nil {
		panic(err)
	}
	return confs
}()

var testSchemasTSDB = func() []config.PeriodConfig {
	confS := `
- from: "1950-01-01"
  store: tsdb
  object_store: gcs
  schema: v12
`

	var confs []config.PeriodConfig
	if err := yaml.Unmarshal([]byte(confS), &confs); err != nil {
		panic(err)
	}
	return confs
}()

var (
	// 62697274686461792063616b65
	refTime  = time.Date(2023, 1, 15, 8, 5, 30, 123456789, time.UTC)
	tenantID = "1"
)

func Test_splitQuery(t *testing.T) {
	type interval struct {
		start, end time.Time
	}

	for requestType, tc := range map[string]struct {
		requestBuilderFunc func(start, end time.Time) queryrangebase.Request
		endTimeInclusive   bool
	}{
		"logs request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &LokiRequest{
					Query:     `{app="foo"}`,
					Limit:     1,
					Step:      2,
					StartTs:   start,
					EndTs:     end,
					Direction: logproto.BACKWARD,
					Path:      "/query",
					Plan:      testutil.MustPlan(`{app="foo"}`),
				}
			},
		},
		"logs request with interval": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &LokiRequest{
					Query:     `{app="foo"}`,
					Limit:     1,
					Interval:  2,
					StartTs:   start,
					EndTs:     end,
					Direction: logproto.BACKWARD,
					Path:      "/query",
					Plan:      testutil.MustPlan(`{app="foo"}`),
				}
			},
		},
		"series request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &LokiSeriesRequest{
					Match:   []string{"match1"},
					StartTs: start,
					EndTs:   end,
					Path:    "/series",
					Shards:  []string{"shard1"},
				}
			},
			endTimeInclusive: true,
		},
		"label names request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return NewLabelRequest(start, end, `{foo="bar"}`, "", "/labels")
			},
			endTimeInclusive: true,
		},
		"label values request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return NewLabelRequest(start, end, `{foo="bar"}`, "test", "/label/test/values")
			},
			endTimeInclusive: true,
		},
		"index stats request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &logproto.IndexStatsRequest{
					From:     model.TimeFromUnix(start.Unix()),
					Through:  model.TimeFromUnix(end.Unix()),
					Matchers: `{host="agent"}`,
				}
			},
			endTimeInclusive: true,
		},
		"volume request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &logproto.VolumeRequest{
					From:        model.TimeFromUnix(start.Unix()),
					Through:     model.TimeFromUnix(end.Unix()),
					Matchers:    `{host="agent"}`,
					Limit:       5,
					AggregateBy: seriesvolume.Series,
				}
			},
			endTimeInclusive: true,
		},
	} {
		expectedSplitGap := time.Duration(0)
		if tc.endTimeInclusive {
			expectedSplitGap = util.SplitGap
		}

		t.Run(requestType, func(t *testing.T) {
			for name, intervals := range map[string]struct {
				input                            interval
				expected                         []interval
				expectedWithoutIngesterSplits    []interval
				splitInterval                    time.Duration
				limits                           fakeLimits
				queryOptions                     util.IngesterQueryOptions
				recentMetadataQueryWindowEnabled bool
			}{
				"no change": {
					input: interval{
						start: time.Unix(0, 0),
						end:   time.Unix(0, (1 * time.Hour).Nanoseconds()),
					},
					expected: []interval{
						{
							start: time.Unix(0, 0),
							end:   time.Unix(0, (1 * time.Hour).Nanoseconds()),
						},
					},
				},
				"align start": {
					input: interval{
						start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
						end:   time.Unix(0, (2 * time.Hour).Nanoseconds()),
					},
					expected: []interval{
						{
							start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
							end:   time.Unix(0, (1 * time.Hour).Nanoseconds()).Add(-expectedSplitGap),
						},
						{
							start: time.Unix(0, (1 * time.Hour).Nanoseconds()),
							end:   time.Unix(0, (2 * time.Hour).Nanoseconds()),
						},
					},
				},
				"align end": {
					input: interval{
						start: time.Unix(0, 0),
						end:   time.Unix(0, (115 * time.Minute).Nanoseconds()),
					},
					expected: []interval{
						{
							start: time.Unix(0, 0),
							end:   time.Unix(0, (1 * time.Hour).Nanoseconds()).Add(-expectedSplitGap),
						},
						{
							start: time.Unix(0, (1 * time.Hour).Nanoseconds()),
							end:   time.Unix(0, (115 * time.Minute).Nanoseconds()),
						},
					},
				},
				"align both": {
					input: interval{
						start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
						end:   time.Unix(0, (175 * time.Minute).Nanoseconds()),
					},
					expected: []interval{
						{
							start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
							end:   time.Unix(0, (1 * time.Hour).Nanoseconds()).Add(-expectedSplitGap),
						},
						{
							start: time.Unix(0, (1 * time.Hour).Nanoseconds()),
							end:   time.Unix(0, (2 * time.Hour).Nanoseconds()).Add(-expectedSplitGap),
						},
						{
							start: time.Unix(0, (2 * time.Hour).Nanoseconds()),
							end:   time.Unix(0, (175 * time.Minute).Nanoseconds()),
						},
					},
				},
				"no align": {
					input: interval{
						start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
						end:   time.Unix(0, (55 * time.Minute).Nanoseconds()),
					},
					expected: []interval{
						{
							start: time.Unix(0, (5 * time.Minute).Nanoseconds()),
							end:   time.Unix(0, (55 * time.Minute).Nanoseconds()),
						},
					},
				},
				"wholly within ingester query window": {
					input: interval{
						start: refTime.Add(-time.Hour).Truncate(time.Second),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					expectedWithoutIngesterSplits: []interval{
						{
							start: refTime.Add(-time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
					queryOptions:  ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
				},
				"partially within ingester query window": {
					input: interval{
						// overlapping `query_ingesters_within` window of 3h
						start: refTime.Add(-4 * time.Hour).Add(-30 * time.Minute).Truncate(time.Second),
						end:   refTime,
					},
					expected: []interval{
						// regular intervals until `query_ingesters_within` window
						{
							start: refTime.Add(-4 * time.Hour).Add(-30 * time.Minute).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 5, 5, 30, 123456789, time.UTC).Add(-expectedSplitGap),
						},
						// and then different intervals for queries to ingesters
						{
							start: time.Date(2023, 1, 15, 5, 5, 30, 123456789, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					expectedWithoutIngesterSplits: []interval{
						{
							start: refTime.Add(-4 * time.Hour).Add(-30 * time.Minute).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
					queryOptions:  ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
				},
				"not within ingester query window": {
					input: interval{
						// outside `query_ingesters_within` range of 3h
						start: refTime.Add(-5 * time.Hour).Truncate(time.Second),
						end:   refTime.Add(-4 * time.Hour).Truncate(time.Second),
					},
					expected: []interval{
						// regular intervals outside `query_ingesters_within` window
						{
							start: refTime.Add(-5 * time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC),
							end:   refTime.Add(-4 * time.Hour).Truncate(time.Second),
						},
					},
					splitInterval: time.Hour,
					limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
					queryOptions:  ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
				},
				"ingester query split by disabled": {
					input: interval{
						// overlapping `query_ingesters_within` range of 3h
						start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
						end:   refTime,
					},
					expected: []interval{
						// regular intervals only, since ingester split duration is 0
						{
							start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 0}},
					queryOptions:  ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
				},
				"ingester query split enabled but query_store_only enabled too": {
					input: interval{
						// overlapping `query_ingesters_within` range of 3h
						start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
						end:   refTime,
					},
					expected: []interval{
						// regular intervals only, since ingester split duration is 0
						{
							start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
					queryOptions:  ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour, queryStoreOnly: true},
				},
				"metadata recent query window should not affect other query types": {
					input: interval{
						start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-4 * time.Hour).Truncate(time.Second),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 3 * time.Hour},
					},
					recentMetadataQueryWindowEnabled: true,
				},
			} {
				t.Run(name, func(t *testing.T) {
					req := tc.requestBuilderFunc(intervals.input.start, intervals.input.end)
					var want []queryrangebase.Request

					// ingester splits do not apply for metadata queries
					var expected []interval
					switch req.(type) {
					case *LabelRequest, *LokiSeriesRequest:
						expected = intervals.expectedWithoutIngesterSplits

						if intervals.recentMetadataQueryWindowEnabled {
							t.Skip("this flow is tested in Test_splitRecentMetadataQuery")
						}
					}

					if expected == nil {
						expected = intervals.expected
					}

					for _, exp := range expected {
						want = append(want, tc.requestBuilderFunc(exp.start, exp.end))
					}

					if intervals.splitInterval == 0 {
						intervals.splitInterval = time.Hour
					}

					limits := intervals.limits
					limits.splitDuration = map[string]time.Duration{tenantID: intervals.splitInterval}
					limits.metadataSplitDuration = map[string]time.Duration{tenantID: intervals.splitInterval}

					splits, enabled := newDefaultSplitter(limits, intervals.queryOptions).split(refTime, []string{tenantID}, req)
					require.True(t, enabled)
					assertSplits(t, want, splits)
				})
			}
		})
	}
}

func Test_splitRecentMetadataQuery(t *testing.T) {
	type interval struct {
		start, end time.Time
	}

	expectedSplitGap := util.SplitGap

	for requestType, tc := range map[string]struct {
		requestBuilderFunc func(start, end time.Time) queryrangebase.Request
	}{
		"series request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return &LokiSeriesRequest{
					Match:   []string{"match1"},
					StartTs: start,
					EndTs:   end,
					Path:    "/series",
					Shards:  []string{"shard1"},
				}
			},
		},
		"label names request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return NewLabelRequest(start, end, `{foo="bar"}`, "", "/labels")
			},
		},
		"label values request": {
			requestBuilderFunc: func(start, end time.Time) queryrangebase.Request {
				return NewLabelRequest(start, end, `{foo="bar"}`, "test", "/label/test/values")
			},
		},
	} {
		t.Run(requestType, func(t *testing.T) {
			for name, intervals := range map[string]struct {
				input         interval
				expected      []interval
				splitInterval time.Duration
				limits        fakeLimits
				iqo           util.IngesterQueryOptions
			}{
				"wholly within recent metadata query window": {
					input: interval{
						start: refTime.Add(-time.Hour),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-time.Hour),
							end:   time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 2 * time.Hour},
					},
				},
				"start aligns with recent metadata query window": {
					input: interval{
						start: refTime.Add(-1 * time.Hour),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-time.Hour),
							end:   time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 1 * time.Hour},
					},
				},
				"partially within recent metadata query window": {
					input: interval{
						start: refTime.Add(-3 * time.Hour),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-3 * time.Hour),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   refTime.Add(-time.Hour).Add(-expectedSplitGap),
						},
						// apply split_recent_metadata_queries_by_interval for recent metadata queries
						{
							start: refTime.Add(-time.Hour),
							end:   time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 1 * time.Hour},
					},
				},
				"outside recent metadata query window": {
					input: interval{
						start: refTime.Add(-4 * time.Hour),
						end:   refTime.Add(-2 * time.Hour),
					},
					expected: []interval{
						{
							start: refTime.Add(-4 * time.Hour),
							end:   time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   refTime.Add(-2 * time.Hour),
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 1 * time.Hour},
					},
				},
				"end aligns with recent metadata query window": {
					input: interval{
						start: refTime.Add(-3 * time.Hour),
						end:   refTime.Add(-1 * time.Hour),
					},
					expected: []interval{
						{
							start: refTime.Add(-3 * time.Hour),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   refTime.Add(-1 * time.Hour),
						},
					},
					splitInterval: time.Hour,
					limits: fakeLimits{
						recentMetadataSplitDuration: map[string]time.Duration{tenantID: 30 * time.Minute},
						recentMetadataQueryWindow:   map[string]time.Duration{tenantID: 1 * time.Hour},
					},
				},
				"recent metadata window not configured": {
					input: interval{
						start: refTime.Add(-3 * time.Hour),
						end:   refTime,
					},
					expected: []interval{
						{
							start: refTime.Add(-3 * time.Hour),
							end:   time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
							end:   time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC).Add(-expectedSplitGap),
						},
						{
							start: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
							end:   refTime,
						},
					},
					splitInterval: time.Hour,
				},
			} {
				t.Run(name, func(t *testing.T) {
					req := tc.requestBuilderFunc(intervals.input.start, intervals.input.end)
					var want []queryrangebase.Request

					for _, exp := range intervals.expected {
						want = append(want, tc.requestBuilderFunc(exp.start, exp.end))
					}

					if intervals.splitInterval == 0 {
						intervals.splitInterval = time.Hour
					}

					limits := intervals.limits
					limits.splitDuration = map[string]time.Duration{tenantID: intervals.splitInterval}
					limits.metadataSplitDuration = map[string]time.Duration{tenantID: intervals.splitInterval}

					splits, enabled := newDefaultSplitter(limits, intervals.iqo).split(refTime, []string{tenantID}, req)
					require.True(t, enabled)
					assertSplits(t, want, splits)
				})
			}
		})
	}
}

func Test_splitMetricQuery(t *testing.T) {
	const seconds = 1e3 // 1e3 milliseconds per second.

	const shortRange = `rate({app="foo"}[1m])`
	const longRange = `rate({app="foo"}[7d])`

	for i, tc := range []struct {
		input         *LokiRequest
		expected      []queryrangebase.Request
		splitInterval time.Duration
		limits        fakeLimits
		iqo           util.IngesterQueryOptions
	}{
		// the step is lower than the interval therefore we should split only once.
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(0, 60*time.Minute.Nanoseconds()),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(0, 60*time.Minute.Nanoseconds()),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 24 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(60*60, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(60*60, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(24*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(24*3600, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 24 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(3*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(3*3600, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(2*24*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix((24*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix((24 * 3600), 0),
					EndTs:   time.Unix((2 * 24 * 3600), 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 24 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(2*3*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix((3*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix((3 * 3600), 0),
					EndTs:   time.Unix((2 * 3 * 3600), 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(3*3600, 0),
				EndTs:   time.Unix(3*24*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(3*3600, 0),
					EndTs:   time.Unix((24*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(24*3600, 0),
					EndTs:   time.Unix((2*24*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*24*3600, 0),
					EndTs:   time.Unix(3*24*3600, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 24 * time.Hour,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600, 0),
				EndTs:   time.Unix(3*3*3600, 0),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600, 0),
					EndTs:   time.Unix((3*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(3*3600, 0),
					EndTs:   time.Unix((2*3*3600)-15, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*3*3600, 0),
					EndTs:   time.Unix(3*3*3600, 0),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},

		// step not a multiple of interval
		// start time already step aligned
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600-9, 0), // 2h mod 17s = 9s
				EndTs:   time.Unix(3*3*3600, 0),
				Step:    17 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600-9, 0),
					EndTs:   time.Unix((3*3600)-5, 0), // 3h mod 17s = 5s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix((3*3600)+12, 0),
					EndTs:   time.Unix((2*3*3600)-10, 0), // 6h mod 17s = 10s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*3*3600+7, 0),
					EndTs:   time.Unix(3*3*3600+2, 0), // 9h mod 17s = 2s
					Step:    17 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},
		// end time already step aligned
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600, 0),
				EndTs:   time.Unix(3*3*3600+2, 0), // 9h mod 17s = 2s
				Step:    17 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600-9, 0),   // 2h mod 17s = 9s
					EndTs:   time.Unix((3*3600)-5, 0), // 3h mod 17s = 5s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix((3*3600)+12, 0),
					EndTs:   time.Unix((2*3*3600)-10, 0), // 6h mod 17s = 10s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*3*3600+7, 0),
					EndTs:   time.Unix(3*3*3600+2, 0),
					Step:    17 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},
		// start & end time not aligned with step
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600, 0),
				EndTs:   time.Unix(3*3*3600, 0),
				Step:    17 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600-9, 0),   // 2h mod 17s = 9s
					EndTs:   time.Unix((3*3600)-5, 0), // 3h mod 17s = 5s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix((3*3600)+12, 0),
					EndTs:   time.Unix((2*3*3600)-10, 0), // 6h mod 17s = 10s
					Step:    17 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*3*3600+7, 0),
					EndTs:   time.Unix(3*3*3600+2, 0), // 9h mod 17s = 2s
					Step:    17 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 3 * time.Hour,
		},

		// step larger than split interval: every step gets a split of its own
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(25*3600, 0),
				Step:    6 * 3600 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(0, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(6*3600, 0),
					EndTs:   time.Unix(6*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(12*3600, 0),
					EndTs:   time.Unix(12*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(18*3600, 0),
					EndTs:   time.Unix(18*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(24*3600, 0),
					EndTs:   time.Unix(24*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(30*3600, 0),
					EndTs:   time.Unix(30*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 15 * time.Minute,
		},
		{
			input: &LokiRequest{
				StartTs: time.Unix(1*3600, 0),
				EndTs:   time.Unix(3*3600, 0),
				Step:    6 * 3600 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(0, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(6*3600, 0),
					EndTs:   time.Unix(6*3600, 0),
					Step:    6 * 3600 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 15 * time.Minute,
		},
		// step equal to split interval: no two splits evaluate the same step
		{
			input: &LokiRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(2*3600, 0),
				Step:    3600 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(0, 0),
					EndTs:   time.Unix(0, 0),
					Step:    3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(3600, 0),
					EndTs:   time.Unix(3600, 0),
					Step:    3600 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Unix(2*3600, 0),
					EndTs:   time.Unix(2*3600, 0),
					Step:    3600 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
		},
		// a single step whose step is larger than the split interval still gets a split
		{
			input: &LokiRequest{
				StartTs: time.Unix(3600, 0),
				EndTs:   time.Unix(3600, 0),
				Step:    3600 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(3600, 0),
					EndTs:   time.Unix(3600, 0),
					Step:    3600 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: 15 * time.Minute,
		},
		// reduce split by to 6h instead of 1h
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600, 0),
				EndTs:   time.Unix(3*3*3600, 0),
				Step:    15 * seconds,
				Query:   `rate({app="foo"}[6h])`,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600, 0),
					EndTs:   time.Unix((6*3600)-15, 0),
					Step:    15 * seconds,
					Query:   `rate({app="foo"}[6h])`,
				},
				&LokiRequest{
					StartTs: time.Unix(6*3600, 0),
					EndTs:   time.Unix(3*3*3600, 0),
					Step:    15 * seconds,
					Query:   `rate({app="foo"}[6h])`,
				},
			},
			splitInterval: 1 * time.Hour,
		},
		// range vector too large we don't want to split it
		{
			input: &LokiRequest{
				StartTs: time.Unix(2*3600, 0),
				EndTs:   time.Unix(3*3*3600, 0),
				Step:    15 * seconds,
				Query:   longRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Unix(2*3600, 0),
					EndTs:   time.Unix(3*3*3600, 0),
					Step:    15 * seconds,
					Query:   longRange,
				},
			},
			splitInterval: 15 * time.Minute,
		},
		// query is wholly within ingester query window
		{
			input: &LokiRequest{
				StartTs: refTime.Add(-time.Hour),
				EndTs:   refTime,
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 7, 0o5, 30, 0, time.UTC), // start time is aligned down to step of 15s
					EndTs:   time.Date(2023, 1, 15, 7, 29, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 8, 5, 45, 0, time.UTC), // end time is aligned up to step of 15s
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
			limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
		},
		// query is partially within ingester query window
		{
			input: &LokiRequest{
				StartTs: refTime.Add(-4 * time.Hour).Add(-30 * time.Minute),
				EndTs:   refTime,
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				// regular intervals until `query_ingesters_within` window
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 3, 35, 30, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 3, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 4, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 5, 5, 15, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				// and then different intervals for queries to ingesters
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 5, 5, 30, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 5, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 7, 29, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 7, 30, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 8, 5, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
			limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
		},
		// not within ingester query window
		{
			input: &LokiRequest{
				StartTs: refTime.Add(-5 * time.Hour),
				EndTs:   refTime.Add(-4 * time.Hour),
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				// regular intervals until `query_ingesters_within` window
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 3, 5, 30, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 3, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 4, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 4, 5, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
			limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
		},
		// ingester query split by disabled
		{
			input: &LokiRequest{
				StartTs: refTime.Add(-4 * time.Hour),
				EndTs:   refTime,
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				// regular intervals only, since ingester split duration is 0
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 4, 5, 30, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 4, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 5, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 6, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 7, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 8, 5, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
			limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 0}},
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour},
		},
		// ingester query split by enabled, but query_store_only is enabled too
		{
			input: &LokiRequest{
				StartTs: refTime.Add(-4 * time.Hour),
				EndTs:   refTime,
				Step:    15 * seconds,
				Query:   shortRange,
			},
			expected: []queryrangebase.Request{
				// regular intervals only, since ingester split duration is 0
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 4, 5, 30, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 4, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 5, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 5, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 6, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 6, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 7, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 7, 59, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
				&LokiRequest{
					StartTs: time.Date(2023, 1, 15, 8, 0, 0, 0, time.UTC),
					EndTs:   time.Date(2023, 1, 15, 8, 5, 45, 0, time.UTC),
					Step:    15 * seconds,
					Query:   shortRange,
				},
			},
			splitInterval: time.Hour,
			limits:        fakeLimits{ingesterSplitDuration: map[string]time.Duration{tenantID: 90 * time.Minute}},
			iqo:           ingesterQueryOpts{queryIngestersWithin: 3 * time.Hour, queryStoreOnly: true},
		},
	} {
		// Set query plans
		tc.input.Plan = testutil.MustPlan(tc.input.Query)

		for _, e := range tc.expected {
			e.(*LokiRequest).Plan = &plan.QueryPlan{
				AST: syntax.MustParseExpr(e.GetQuery()),
			}
		}

		t.Run(strconv.Itoa(i), func(t *testing.T) {
			limits := tc.limits
			limits.splitDuration = map[string]time.Duration{tenantID: tc.splitInterval}

			splits, enabled := newMetricQuerySplitter(Config{}, limits, tc.iqo).split(refTime, []string{tenantID}, tc.input)
			require.True(t, enabled)
			if !assert.Equal(t, tc.expected, splits) {
				t.Logf("expected and actual do not match\n")
				defer t.Fail()

				if len(tc.expected) != len(splits) {
					t.Logf("expected %d splits, got %d\n", len(tc.expected), len(splits))
					return
				}

				for j := 0; j < len(tc.expected); j++ {
					exp := tc.expected[j]
					act := splits[j]
					equal := assert.Equal(t, exp, act)
					t.Logf("\t#%d [matches: %v]: expected %q/%q got %q/%q\n", j, equal, exp.GetStart(), exp.GetEnd(), act.GetStart(), act.GetEnd())
				}
			}
		})

	}
}

func Test_splitByInterval_Do(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")
	const intervals = 4
	next := queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		req := r.(*LokiRequest)
		// Limited cases collect two intervals. Keep later intervals in flight
		// so their completion cannot change the expected split count.
		intervalIndex := int(req.StartTs.Sub(time.Unix(0, 0)) / time.Hour)
		if req.Direction == logproto.BACKWARD {
			intervalIndex = intervals - 1 - intervalIndex
		}
		if req.Limit == 2 && intervalIndex >= 2 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: r.(*LokiRequest).Direction,
			Limit:     r.(*LokiRequest).Limit,
			Version:   uint32(loghttp.VersionV1),
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels: `{foo="bar", level="debug"}`,
						Entries: []logproto.Entry{
							{Timestamp: time.Unix(0, r.(*LokiRequest).StartTs.UnixNano()), Line: fmt.Sprintf("%d", r.(*LokiRequest).StartTs.UnixNano())},
						},
					},
				},
			},
		}, nil
	})

	l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
	defSplitter := newDefaultSplitter(l, nil)
	split := SplitByIntervalMiddleware(
		testSchemas,
		l,
		DefaultCodec,
		defSplitter,
		nilMetrics,
	).Wrap(next)

	tests := []struct {
		name string
		req  *LokiRequest
		want *LokiResponse
	}{
		{
			"backward",
			&LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (4 * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     1000,
				Step:      1,
				Direction: logproto.BACKWARD,
				Path:      "/api/prom/query_range",
			},
			&LokiResponse{
				Status:     loghttp.QueryStatusSuccess,
				Direction:  logproto.BACKWARD,
				Limit:      1000,
				Version:    1,
				Statistics: stats.Result{Summary: stats.Summary{Splits: 4}},
				Data: LokiData{
					ResultType: loghttp.ResultTypeStream,
					Result: []logproto.Stream{
						{
							Labels: `{foo="bar", level="debug"}`,
							Entries: []logproto.Entry{
								{Timestamp: time.Unix(0, 3*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 3*time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, 2*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 2*time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, 0), Line: fmt.Sprintf("%d", 0)},
							},
						},
					},
				},
			},
		},
		{
			"forward",
			&LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (4 * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     1000,
				Step:      1,
				Direction: logproto.FORWARD,
				Path:      "/api/prom/query_range",
			},
			&LokiResponse{
				Status:     loghttp.QueryStatusSuccess,
				Direction:  logproto.FORWARD,
				Statistics: stats.Result{Summary: stats.Summary{Splits: 4}},
				Limit:      1000,
				Version:    1,
				Data: LokiData{
					ResultType: loghttp.ResultTypeStream,
					Result: []logproto.Stream{
						{
							Labels: `{foo="bar", level="debug"}`,
							Entries: []logproto.Entry{
								{Timestamp: time.Unix(0, 0), Line: fmt.Sprintf("%d", 0)},
								{Timestamp: time.Unix(0, time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, 2*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 2*time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, 3*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 3*time.Hour.Nanoseconds())},
							},
						},
					},
				},
			},
		},
		{
			"forward limited",
			&LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (4 * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     2,
				Step:      1,
				Direction: logproto.FORWARD,
				Path:      "/api/prom/query_range",
			},
			&LokiResponse{
				Status:     loghttp.QueryStatusSuccess,
				Direction:  logproto.FORWARD,
				Limit:      2,
				Version:    1,
				Statistics: stats.Result{Summary: stats.Summary{Splits: 2}},
				Data: LokiData{
					ResultType: loghttp.ResultTypeStream,
					Result: []logproto.Stream{
						{
							Labels: `{foo="bar", level="debug"}`,
							Entries: []logproto.Entry{
								{Timestamp: time.Unix(0, 0), Line: fmt.Sprintf("%d", 0)},
								{Timestamp: time.Unix(0, time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", time.Hour.Nanoseconds())},
							},
						},
					},
				},
			},
		},
		{
			"backward limited",
			&LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (4 * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     2,
				Step:      1,
				Direction: logproto.BACKWARD,
				Path:      "/api/prom/query_range",
			},
			&LokiResponse{
				Status:     loghttp.QueryStatusSuccess,
				Direction:  logproto.BACKWARD,
				Limit:      2,
				Version:    1,
				Statistics: stats.Result{Summary: stats.Summary{Splits: 2}},
				Data: LokiData{
					ResultType: loghttp.ResultTypeStream,
					Result: []logproto.Stream{
						{
							Labels: `{foo="bar", level="debug"}`,
							Entries: []logproto.Entry{
								{Timestamp: time.Unix(0, 3*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 3*time.Hour.Nanoseconds())},
								{Timestamp: time.Unix(0, 2*time.Hour.Nanoseconds()), Line: fmt.Sprintf("%d", 2*time.Hour.Nanoseconds())},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := split.Do(ctx, tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.want, res)
		})
	}
}

func Test_series_splitByInterval_Do(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")
	next := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
		return &LokiSeriesResponse{
			Status:  "success",
			Version: uint32(loghttp.VersionV1),
			Data: []logproto.SeriesIdentifier{
				{
					Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "filename", Value: "/var/hostlog/apport.log"},
						{Key: "job", Value: "varlogs"},
					},
				},
				{
					Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "filename", Value: "/var/hostlog/test.log"},
						{Key: "job", Value: "varlogs"},
					},
				},
				{
					Labels: []logproto.SeriesIdentifier_LabelsEntry{
						{Key: "filename", Value: "/var/hostlog/test.log"},
						{Key: "job", Value: "varlogs"},
					},
				},
			},
		}, nil
	})

	l := fakeLimits{
		maxQueryParallelism: 1,
		metadataSplitDuration: map[string]time.Duration{
			"1": time.Hour,
		},
	}
	defSplitter := newDefaultSplitter(l, nil)
	split := SplitByIntervalMiddleware(
		testSchemas,
		l,
		DefaultCodec,
		defSplitter,
		nilMetrics,
	).Wrap(next)

	tests := []struct {
		name string
		req  *LokiSeriesRequest
		want *LokiSeriesResponse
	}{
		{
			"backward",
			&LokiSeriesRequest{
				StartTs: time.Unix(0, 0),
				EndTs:   time.Unix(0, (4 * time.Hour).Nanoseconds()),
				Match:   []string{`{job="varlogs"}`},
				Path:    "/loki/api/v1/series",
			},
			&LokiSeriesResponse{
				Statistics: stats.Result{Summary: stats.Summary{Splits: 4}},
				Status:     "success",
				Version:    1,
				Data: []logproto.SeriesIdentifier{
					{
						Labels: []logproto.SeriesIdentifier_LabelsEntry{
							{Key: "filename", Value: "/var/hostlog/apport.log"},
							{Key: "job", Value: "varlogs"},
						},
					},
					{
						Labels: []logproto.SeriesIdentifier_LabelsEntry{
							{Key: "filename", Value: "/var/hostlog/test.log"},
							{Key: "job", Value: "varlogs"},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := split.Do(ctx, tt.req)
			require.NoError(t, err)
			require.Equal(t, tt.want, res)
		})
	}
}

func Test_seriesvolume_splitByInterval_Do(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")
	setup := func(next queryrangebase.Handler, l Limits) queryrangebase.Handler {
		return SplitByIntervalMiddleware(
			testSchemas,
			l,
			DefaultCodec,
			newDefaultSplitter(l, nil),
			nilMetrics,
		).Wrap(next)
	}

	t.Run("volumes", func(t *testing.T) {
		from := model.TimeFromUnixNano(start.UnixNano())
		through := model.TimeFromUnixNano(end.UnixNano())

		next := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
			return &VolumeResponse{
				Response: &logproto.VolumeResponse{
					Volumes: []logproto.Volume{
						{Name: `{foo="bar"}`, Volume: 38},
						{Name: `{bar="baz"}`, Volume: 28},
					},
					Limit: 2,
				},
				Headers: nil,
			}, nil
		})

		l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
		split := setup(next, l)
		req := &logproto.VolumeRequest{
			From:     from,
			Through:  through,
			Matchers: "{}",
			Limit:    2,
		}

		res, err := split.Do(ctx, req)
		require.NoError(t, err)

		response := res.(*VolumeResponse)
		require.Len(t, response.Response.Volumes, 2)
		require.Equal(t, response.Response, &logproto.VolumeResponse{
			Volumes: []logproto.Volume{
				{Name: "{foo=\"bar\"}", Volume: 76},
				{Name: "{bar=\"baz\"}", Volume: 56},
			},
			Limit: 2,
		})
	})

	t.Run("volumes with limits", func(t *testing.T) {
		from := model.TimeFromUnixNano(start.UnixNano())
		through := model.TimeFromUnixNano(end.UnixNano())
		next := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
			return &VolumeResponse{
				Response: &logproto.VolumeResponse{
					Volumes: []logproto.Volume{
						{Name: `{foo="bar"}`, Volume: 38},
						{Name: `{bar="baz"}`, Volume: 28},
						{Name: `{foo="bar"}`, Volume: 38},
						{Name: `{fizz="buzz"}`, Volume: 28},
					},
					Limit: 1,
				},
				Headers: nil,
			}, nil
		})

		l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
		split := setup(next, l)
		req := &logproto.VolumeRequest{
			From:     from,
			Through:  through,
			Matchers: "{}",
			Limit:    1,
		}

		res, err := split.Do(ctx, req)
		require.NoError(t, err)

		response := res.(*VolumeResponse)
		require.Len(t, response.Response.Volumes, 1)
		require.Equal(t, response.Response, &logproto.VolumeResponse{
			Volumes: []logproto.Volume{
				{Name: "{foo=\"bar\"}", Volume: 152},
			},
			Limit: 1,
		})
	})

	// This will never happen because we hardcode 24h spit by for this code path
	// in the middleware. However, that split by is not validated here, so we either
	// need to support this case or error.
	t.Run("volumes with a query split by of 0", func(t *testing.T) {
		from := model.TimeFromUnixNano(start.UnixNano())
		through := model.TimeFromUnixNano(end.UnixNano())
		next := queryrangebase.HandlerFunc(func(_ context.Context, _ queryrangebase.Request) (queryrangebase.Response, error) {
			return &VolumeResponse{
				Response: &logproto.VolumeResponse{
					Volumes: []logproto.Volume{
						{Name: `{foo="bar"}`, Volume: 38},
						{Name: `{bar="baz"}`, Volume: 28},
					},
					Limit: 2,
				},
				Headers: nil,
			}, nil
		})

		l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, 0)
		split := setup(next, l)
		req := &logproto.VolumeRequest{
			From:     from,
			Through:  through,
			Matchers: "{}",
			Limit:    2,
		}

		res, err := split.Do(ctx, req)
		require.NoError(t, err)

		response := res.(*VolumeResponse)

		require.Len(t, response.Response.Volumes, 2)
		require.Contains(t, response.Response.Volumes, logproto.Volume{Name: `{foo="bar"}`, Volume: 38})
		require.Contains(t, response.Response.Volumes, logproto.Volume{Name: `{bar="baz"}`, Volume: 28})
	})
}

func Test_ExitEarly(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")

	var callCt int
	var mtx sync.Mutex

	next := queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		time.Sleep(time.Millisecond) // artificial delay to minimize race condition exposure in test

		mtx.Lock()
		defer mtx.Unlock()
		callCt++

		return &LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: r.(*LokiRequest).Direction,
			Limit:     r.(*LokiRequest).Limit,
			Version:   uint32(loghttp.VersionV1),
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels: `{foo="bar", level="debug"}`,
						Entries: []logproto.Entry{
							{
								Timestamp: time.Unix(0, r.(*LokiRequest).StartTs.UnixNano()),
								Line:      fmt.Sprintf("%d", r.(*LokiRequest).StartTs.UnixNano()),
							},
						},
					},
				},
			},
		}, nil
	})

	l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
	defSplitter := newDefaultSplitter(l, nil)
	split := SplitByIntervalMiddleware(
		testSchemas,
		l,
		DefaultCodec,
		defSplitter,
		nilMetrics,
	).Wrap(next)

	req := &LokiRequest{
		StartTs:   time.Unix(0, 0),
		EndTs:     time.Unix(0, (4 * time.Hour).Nanoseconds()),
		Query:     "",
		Limit:     2,
		Step:      1,
		Direction: logproto.FORWARD,
		Path:      "/api/prom/query_range",
	}

	expected := &LokiResponse{
		Status:    loghttp.QueryStatusSuccess,
		Direction: logproto.FORWARD,
		Limit:     2,
		Version:   1,
		Statistics: stats.Result{
			Summary: stats.Summary{
				Splits: 2,
			},
		},
		Data: LokiData{
			ResultType: loghttp.ResultTypeStream,
			Result: []logproto.Stream{
				{
					Labels: `{foo="bar", level="debug"}`,
					Entries: []logproto.Entry{
						{
							Timestamp: time.Unix(0, 0),
							Line:      fmt.Sprintf("%d", 0),
						},
						{
							Timestamp: time.Unix(0, time.Hour.Nanoseconds()),
							Line:      fmt.Sprintf("%d", time.Hour.Nanoseconds()),
						},
					},
				},
			},
		},
	}

	res, err := split.Do(ctx, req)

	mtx.Lock()
	count := callCt
	mtx.Unlock()

	require.Equal(t, int(req.Limit), count)
	require.NoError(t, err)
	require.Equal(t, expected, res)
}

func Test_DoesntDeadlock(t *testing.T) {
	n := 10

	next := queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		return &LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: r.(*LokiRequest).Direction,
			Limit:     r.(*LokiRequest).Limit,
			Version:   uint32(loghttp.VersionV1),
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels: `{foo="bar", level="debug"}`,
						Entries: []logproto.Entry{
							{
								Timestamp: time.Unix(0, r.(*LokiRequest).StartTs.UnixNano()),
								Line:      fmt.Sprintf("%d", r.(*LokiRequest).StartTs.UnixNano()),
							},
						},
					},
				},
			},
		}, nil
	})

	l := WithSplitByLimits(fakeLimits{maxQueryParallelism: n}, time.Hour)
	defSplitter := newDefaultSplitter(l, nil)
	split := SplitByIntervalMiddleware(
		testSchemas,
		l,
		DefaultCodec,
		defSplitter,
		nilMetrics,
	).Wrap(next)

	// split into n requests w/ n/2 limit, ensuring unused responses are cleaned up properly
	req := &LokiRequest{
		StartTs:   time.Unix(0, 0),
		EndTs:     time.Unix(0, (time.Duration(n) * time.Hour).Nanoseconds()),
		Query:     "",
		Limit:     uint32(n / 2),
		Step:      1,
		Direction: logproto.FORWARD,
		Path:      "/api/prom/query_range",
	}

	ctx := user.InjectOrgID(context.Background(), "1")

	startingGoroutines := runtime.NumGoroutine()

	// goroutines shouldn't blow up across 100 rounds
	for i := 0; i < 100; i++ {
		res, err := split.Do(ctx, req)
		require.NoError(t, err)
		require.Equal(t, 1, len(res.(*LokiResponse).Data.Result))
		require.Equal(t, n/2, len(res.(*LokiResponse).Data.Result[0].Entries))

	}
	runtime.GC()
	endingGoroutines := runtime.NumGoroutine()

	// give runtime a bit of slack when catching up -- this isn't an exact science :(
	// Allow for 1% increase in goroutines
	require.LessOrEqual(t, endingGoroutines, startingGoroutines*101/100)
}

func splitIntervalLogLines(start time.Time, n int, direction logproto.Direction) []logproto.Entry {
	entries := make([]logproto.Entry, n)
	for i := 0; i < n; i++ {
		offset := i
		if direction == logproto.BACKWARD {
			offset = n - 1 - i
		}
		ts := start.Add(time.Duration(offset) * time.Second)
		entries[i] = logproto.Entry{
			Timestamp: ts,
			Line:      strconv.FormatInt(ts.UnixNano(), 10),
		}
	}
	return entries
}

func Test_splitByInterval_Process_compactsOverLimit(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")
	const perSplit = 3
	const limit uint32 = 4
	const intervals = 3

	next := func(calls *atomic.Int32) queryrangebase.Handler {
		return queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
			req := r.(*LokiRequest)
			// Two intervals fill the limit. A worker may start the third after
			// delivering the second, but it must not complete before cancellation.
			intervalIndex := int(req.StartTs.Sub(time.Unix(0, 0)) / time.Hour)
			if req.Direction == logproto.BACKWARD {
				intervalIndex = intervals - 1 - intervalIndex
			}
			if intervalIndex >= 2 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			calls.Add(1)
			return &LokiResponse{
				Status:    loghttp.QueryStatusSuccess,
				Direction: req.Direction,
				Limit:     req.Limit,
				Version:   uint32(loghttp.VersionV1),
				Data: LokiData{
					ResultType: loghttp.ResultTypeStream,
					Result: []logproto.Stream{
						{
							Labels:  `{foo="bar", level="debug"}`,
							Entries: splitIntervalLogLines(req.StartTs, perSplit, req.Direction),
						},
					},
				},
			}, nil
		})
	}

	expectedEntries := func(direction logproto.Direction) []logproto.Entry {
		if direction == logproto.FORWARD {
			return append(
				splitIntervalLogLines(time.Unix(0, 0), perSplit, direction),
				splitIntervalLogLines(time.Unix(0, time.Hour.Nanoseconds()), 1, direction)...,
			)
		}
		newest := time.Unix(0, (2 * time.Hour).Nanoseconds())
		return append(
			splitIntervalLogLines(newest, perSplit, direction),
			splitIntervalLogLines(time.Unix(0, time.Hour.Nanoseconds()), perSplit, direction)[0],
		)
	}

	for _, direction := range []logproto.Direction{logproto.FORWARD, logproto.BACKWARD} {
		t.Run(direction.String()+"/Do", func(t *testing.T) {
			var calls atomic.Int32
			l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
			split := SplitByIntervalMiddleware(
				testSchemas,
				l,
				DefaultCodec,
				newDefaultSplitter(l, nil),
				nilMetrics,
			).Wrap(next(&calls))

			res, err := split.Do(ctx, &LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (time.Duration(intervals) * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     limit,
				Step:      1,
				Direction: direction,
				Path:      "/api/prom/query_range",
			})
			require.NoError(t, err)

			got := res.(*LokiResponse)
			require.Equal(t, int64(limit), got.Count())
			require.Equal(t, stats.Result{Summary: stats.Summary{Splits: 2}}, got.Statistics)
			require.Equal(t, expectedEntries(direction), got.Data.Result[0].Entries)
			require.Equal(t, int32(2), calls.Load())
		})

		t.Run(direction.String()+"/Process", func(t *testing.T) {
			var calls atomic.Int32
			h := &splitByInterval{next: next(&calls)}

			input := make([]*lokiResult, 0, intervals)
			for i := 0; i < intervals; i++ {
				start := time.Unix(0, (time.Duration(i) * time.Hour).Nanoseconds())
				input = append(input, &lokiResult{
					req: &LokiRequest{
						StartTs:   start,
						EndTs:     start.Add(time.Hour),
						Query:     "",
						Limit:     limit,
						Step:      1,
						Direction: direction,
						Path:      "/api/prom/query_range",
					},
					ch: make(chan *packedResp),
				})
			}
			if direction == logproto.BACKWARD {
				for i, j := 0, len(input)-1; i < j; i, j = i+1, j-1 {
					input[i], input[j] = input[j], input[i]
				}
			}

			response, err := h.Process(ctx, 1, int64(limit), input, 0)
			require.NoError(t, err)
			compacted, ok := response.(*LokiResponse)
			require.True(t, ok)
			require.Equal(t, int64(limit), compacted.Count())
			require.Equal(t, stats.Result{Summary: stats.Summary{Splits: 2}}, compacted.Statistics)
			require.Equal(t, expectedEntries(direction), compacted.Data.Result[0].Entries)
			require.Equal(t, int32(2), calls.Load())
		})
	}
}

func Test_splitByInterval_firstIntervalFillsLimit(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), "1")
	const perSplit = 3
	const limit uint32 = 3
	const intervals = 3

	next := queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		req := r.(*LokiRequest)
		firstStart := time.Unix(0, 0)
		if req.Direction == logproto.BACKWARD {
			firstStart = time.Unix(0, int64((intervals-1)*time.Hour))
		}
		if !req.StartTs.Equal(firstStart) {
			// This test completes only the first interval; completed discarded
			// intervals are covered separately by TestQueryUsageHTTPFlow.
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &LokiResponse{
			Status:    loghttp.QueryStatusSuccess,
			Direction: req.Direction,
			Limit:     req.Limit,
			Version:   uint32(loghttp.VersionV1),
			Data: LokiData{
				ResultType: loghttp.ResultTypeStream,
				Result: []logproto.Stream{
					{
						Labels:  `{foo="bar", level="debug"}`,
						Entries: splitIntervalLogLines(req.StartTs, perSplit, req.Direction),
					},
				},
			},
		}, nil
	})

	for _, direction := range []logproto.Direction{logproto.FORWARD, logproto.BACKWARD} {
		t.Run(direction.String(), func(t *testing.T) {
			l := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
			split := SplitByIntervalMiddleware(
				testSchemas,
				l,
				DefaultCodec,
				newDefaultSplitter(l, nil),
				nilMetrics,
			).Wrap(next)

			res, err := split.Do(ctx, &LokiRequest{
				StartTs:   time.Unix(0, 0),
				EndTs:     time.Unix(0, (time.Duration(intervals) * time.Hour).Nanoseconds()),
				Query:     "",
				Limit:     limit,
				Step:      1,
				Direction: direction,
				Path:      "/api/prom/query_range",
			})
			require.NoError(t, err)

			got := res.(*LokiResponse)
			require.Equal(t, int64(limit), got.Count())
			require.Equal(t, stats.Result{Summary: stats.Summary{Splits: 1}}, got.Statistics)

			firstStart := time.Unix(0, 0)
			if direction == logproto.BACKWARD {
				firstStart = time.Unix(0, (2 * time.Hour).Nanoseconds())
			}
			require.Equal(t, splitIntervalLogLines(firstStart, perSplit, direction), got.Data.Result[0].Entries)
		})
	}
}

func assertSplits(t *testing.T, want, splits []queryrangebase.Request) {
	t.Helper()

	if !assert.Equal(t, want, splits) {
		t.Logf("expected and actual do not match\n")
		defer t.Fail()

		if len(want) != len(splits) {
			t.Logf("expected %d splits, got %d\n", len(want), len(splits))
			return
		}

		for j := 0; j < len(want); j++ {
			exp := want[j]
			act := splits[j]
			equal := assert.Equal(t, exp, act)
			t.Logf("\t#%d [matches: %v]: expected %q/%q got %q/%q\n", j, equal, exp.GetStart(), exp.GetEnd(), act.GetStart(), act.GetEnd())
		}
	}
}

// responseMergerWithInjectedError lets the test fail after successful response collection.
type responseMergerWithInjectedError struct {
	calls         int
	err           error
	responseCount int
}

func (m *responseMergerWithInjectedError) MergeResponse(responses ...queryrangebase.Response) (queryrangebase.Response, error) {
	m.calls++
	m.responseCount = len(responses)
	if m.err != nil {
		return nil, m.err
	}
	return DefaultCodec.MergeResponse(responses...)
}

func TestSplitByIntervalPreservesUsageOnMergeFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			discardedWork, ctx := stats.NewDiscardedWorkContext(user.InjectOrgID(context.Background(), "test"))
			merger := &responseMergerWithInjectedError{}
			if fail {
				merger.err = errors.New("cannot merge responses")
			}
			limits := WithSplitByLimits(fakeLimits{maxQueryParallelism: 1}, time.Hour)
			handler := SplitByIntervalMiddleware(testSchemas, limits, merger, newDefaultSplitter(limits, nil), nilMetrics).Wrap(queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
				return logResponseWithScanUsage(100), nil
			}))
			response, err := handler.Do(ctx, &LokiRequest{
				Query: `{app="test"}`, StartTs: time.Unix(0, 0), EndTs: time.Unix(0, int64(2*time.Hour)),
				Direction: logproto.FORWARD, Limit: 0,
			})
			require.Equal(t, 2, merger.responseCount)
			require.Equal(t, 1, merger.calls)
			if fail {
				require.ErrorIs(t, err, merger.err)
				require.Nil(t, response)
				require.Equal(t, int64(200), discardedWork.Result().Summary.TotalBytesProcessed)
			} else {
				require.NoError(t, err)
				require.Equal(t, int64(200), response.(*LokiResponse).Statistics.Summary.TotalBytesProcessed)
				require.Equal(t, int64(2), response.(*LokiResponse).Statistics.Summary.Splits)
				require.Zero(t, discardedWork.Result().Summary.TotalBytesProcessed)
			}
		})
	}
}

func Test_splitByInterval_Process_mergesCompletedResponses(t *testing.T) {
	logResponse := func(direction logproto.Direction) func(int64) queryrangebase.Response {
		return func(bytesScanned int64) queryrangebase.Response {
			response := logResponseWithScanUsage(bytesScanned)
			response.Direction = direction
			if direction == logproto.BACKWARD {
				response.Data.Result[0].Entries[0].Timestamp = time.Unix(-bytesScanned, 0)
			}
			response.Limit = 10 // Both intervals finish before the line limit.
			return response
		}
	}

	for _, tc := range []struct {
		name     string
		response func(int64) queryrangebase.Response
	}{
		{name: "logs forward", response: logResponse(logproto.FORWARD)},
		{name: "logs backward", response: logResponse(logproto.BACKWARD)},
		{name: "metrics", response: func(bytesScanned int64) queryrangebase.Response {
			return metricResponseWithScanUsage(bytesScanned, strconv.FormatInt(bytesScanned, 10))
		}},
		{name: "series", response: func(bytesScanned int64) queryrangebase.Response {
			return &LokiSeriesResponse{Status: "success", Statistics: logResponseWithScanUsage(bytesScanned).Statistics,
				Data: []logproto.SeriesIdentifier{{Labels: []logproto.SeriesIdentifier_LabelsEntry{{Key: "app", Value: strconv.FormatInt(bytesScanned, 10)}}}}}
		}},
		{name: "labels", response: func(bytesScanned int64) queryrangebase.Response {
			return &LokiLabelNamesResponse{Status: "success", Statistics: logResponseWithScanUsage(bytesScanned).Statistics,
				Data: []string{"app", strconv.FormatInt(bytesScanned, 10)}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discardedWork, ctx := stats.NewDiscardedWorkContext(context.Background())
			responses := []queryrangebase.Response{tc.response(100), tc.response(200)}
			inputs := []*lokiResult{
				{req: &LokiRequest{}, ch: make(chan *packedResp)},
				{req: &LokiRequest{}, ch: make(chan *packedResp)},
			}

			// Use the configured codec for every response type. Process must
			// return its merged result, including data and statistics, once.
			want, err := DefaultCodec.MergeResponse(responses...)
			require.NoError(t, err)
			merger := &responseMergerWithInjectedError{}
			h := &splitByInterval{merger: merger, next: queryrangebase.HandlerFunc(func(_ context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
				if r == inputs[0].req {
					return responses[0], nil
				}
				return responses[1], nil
			})}

			got, err := h.Process(ctx, 2, 0, inputs, 10)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, 1, merger.calls)
			require.Equal(t, 2, merger.responseCount)

			// Normal completion must neither lose statistics nor send a second
			// copy to the discarded-work context.
			resultStats, ok := statisticsFromResponse(got)
			require.True(t, ok)
			require.Equal(t, int64(300), resultStats.Summary.TotalBytesProcessed)
			require.Equal(t, int64(2), resultStats.Summary.Splits)
			require.Zero(t, discardedWork.Result().Summary.TotalBytesProcessed)
		})
	}
}

// BenchmarkSplitByInterval measures splitting, collection and merging together,
// so moving the merge between Process and Do does not change the measured work.
func BenchmarkSplitByInterval(b *testing.B) {
	const intervals = 24
	const entriesPerInterval = 128
	start := time.Unix(0, 0)
	logs := make([]queryrangebase.Response, intervals)
	metrics := make([]queryrangebase.Response, intervals)
	labelNames := make([]queryrangebase.Response, intervals)
	for i := range intervals {
		intervalStart := start.Add(time.Duration(i) * time.Hour)
		logResponse := logResponseWithScanUsage(4096)
		logResponse.Limit = intervals * entriesPerInterval
		logResponse.Data.Result[0].Entries = splitIntervalLogLines(intervalStart, entriesPerInterval, logproto.FORWARD)
		logs[i] = logResponse

		metricResponse := metricResponseWithScanUsage(4096, "a")
		for j := range entriesPerInterval {
			metricResponse.Response.Data.Result[0].Samples = append(metricResponse.Response.Data.Result[0].Samples,
				logproto.LegacySample{TimestampMs: intervalStart.Add(time.Duration(j) * time.Second).UnixMilli(), Value: float64(j)})
		}
		metrics[i] = metricResponse
		labelNames[i] = &LokiLabelNamesResponse{Status: "success", Data: []string{"app", "cluster", "namespace"}, Statistics: logResponse.Statistics}
	}

	logRequest := func(count int, limit uint32) *LokiRequest {
		return &LokiRequest{Query: `{app="test"}`, StartTs: start, EndTs: start.Add(time.Duration(count) * time.Hour),
			Direction: logproto.FORWARD, Limit: limit}
	}
	metricRequest := logRequest(intervals, 0)
	metricRequest.Query = `sum(count_over_time({app="test"}[1m]))`
	metricRequest.Step = 1000

	for _, tc := range []struct {
		name        string
		request     queryrangebase.Request
		responses   []queryrangebase.Response
		stopAfter   int
		parallelism int
	}{
		{name: "logs_2_intervals", request: logRequest(2, intervals*entriesPerInterval), responses: logs, parallelism: 4},
		{name: "logs_24_intervals", request: logRequest(intervals, intervals*entriesPerInterval+1), responses: logs, parallelism: 4},
		{name: "logs_line_limit", request: logRequest(intervals, entriesPerInterval), responses: logs, stopAfter: 1, parallelism: 1},
		{name: "metrics_24_intervals", request: metricRequest, responses: metrics, parallelism: 4},
		{name: "labels_24_intervals", request: NewLabelRequest(start, start.Add(intervals*time.Hour), "", "", "/loki/api/v1/labels"), responses: labelNames, parallelism: 4},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := user.InjectOrgID(context.Background(), "1")
			limits := WithSplitByLimits(fakeLimits{maxSeries: 100, maxQueryParallelism: tc.parallelism,
				metadataSplitDuration: map[string]time.Duration{"1": time.Hour}}, time.Hour)
			handler := SplitByIntervalMiddleware(testSchemas, limits, DefaultCodec, newDefaultSplitter(limits, nil), nilMetrics).
				Wrap(queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
					index := int(r.GetStart().Sub(start) / time.Hour)
					// Keep work after the line limit in flight so this case measures
					// the same completed work regardless of goroutine scheduling.
					if tc.stopAfter > 0 && index >= tc.stopAfter {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return tc.responses[index], nil
				}))

			b.ReportAllocs()
			for b.Loop() {
				if _, err := handler.Do(ctx, tc.request); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSplitByInterval_ShouldReturnIntermediateSeriesLimitErrorOverSiblingCancellation(t *testing.T) {
	const (
		splits      = 4
		metricQuery = `sum(count_over_time({app="test"}[1m]))`
	)
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), "1"), 10*time.Second)
	defer cancel()
	limitErr := logqlerr.NewIntermediateSeriesLimitError(100)

	// Every split is in flight before the first one fails, so the failure always has siblings to cancel.
	var started sync.WaitGroup
	started.Add(splits)
	var cancelledByLimit atomic.Int32
	next := queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		started.Done()
		started.Wait()
		if r.GetStart().Equal(time.Unix(0, 0)) {
			return nil, limitErr
		}
		<-ctx.Done()
		if errors.Is(context.Cause(ctx), logqlerr.ErrLimit) {
			cancelledByLimit.Inc()
		}
		return nil, ctx.Err()
	})

	limits := WithSplitByLimits(fakeLimits{maxQueryParallelism: splits}, time.Hour)
	handler := SplitByIntervalMiddleware(testSchemas, limits, DefaultCodec, newDefaultSplitter(limits, nil), nilMetrics).Wrap(next)

	_, err := handler.Do(ctx, &LokiRequest{
		Query: metricQuery, Plan: testutil.MustPlan(metricQuery), StartTs: time.Unix(0, 0), EndTs: time.Unix(0, int64(splits*time.Hour)),
		Step: 60_000, Direction: logproto.FORWARD, Limit: 100, Path: "/loki/api/v1/query_range",
	})

	require.ErrorIs(t, err, logqlerr.ErrLimit)
	require.NotErrorIs(t, err, context.Canceled)
	require.Contains(t, err.Error(), logqlerr.IntermediateSeriesLimitErrorPrefix)
	require.Eventually(t, func() bool { return cancelledByLimit.Load() == splits-1 }, 5*time.Second, 5*time.Millisecond)
}

func TestSplitByInterval_ShouldReturnLaterSplitIntermediateSeriesLimitErrorWhileEarlierSplitsRun(t *testing.T) {
	const (
		splits      = 4
		metricQuery = `sum(count_over_time({app="test"}[1m]))`
	)
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), "1"), 10*time.Second)
	defer cancel()
	limitErr := logqlerr.NewIntermediateSeriesLimitError(100)
	lastSplitStart := time.Unix(0, int64((splits-1)*time.Hour))

	// The last split fails while every earlier one, which Process reads first, is still running.
	var started sync.WaitGroup
	started.Add(splits)
	var cancelledByLimit atomic.Int32
	next := queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		started.Done()
		started.Wait()
		if r.GetStart().Equal(lastSplitStart) {
			return nil, limitErr
		}
		<-ctx.Done()
		if errors.Is(context.Cause(ctx), logqlerr.ErrLimit) {
			cancelledByLimit.Inc()
		}
		return nil, ctx.Err()
	})

	limits := WithSplitByLimits(fakeLimits{maxQueryParallelism: splits}, time.Hour)
	handler := SplitByIntervalMiddleware(testSchemas, limits, DefaultCodec, newDefaultSplitter(limits, nil), nilMetrics).Wrap(next)

	_, err := handler.Do(ctx, &LokiRequest{
		Query: metricQuery, Plan: testutil.MustPlan(metricQuery), StartTs: time.Unix(0, 0), EndTs: time.Unix(0, int64(splits*time.Hour)),
		Step: 60_000, Direction: logproto.FORWARD, Limit: 100, Path: "/loki/api/v1/query_range",
	})

	require.ErrorIs(t, err, logqlerr.ErrLimit)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), logqlerr.IntermediateSeriesLimitErrorPrefix)
	require.Eventually(t, func() bool { return cancelledByLimit.Load() == splits-1 }, 5*time.Second, 5*time.Millisecond)
}

func TestLineLimitCanEndEarly_ShouldBeTrueOnlyForLimitedLogQueries(t *testing.T) {
	logRequest := &LokiRequest{Query: `{app="test"}`, Plan: testutil.MustPlan(`{app="test"}`)}
	metricRequest := &LokiRequest{Query: `sum(rate({app="test"}[1m]))`, Plan: testutil.MustPlan(`sum(rate({app="test"}[1m]))`)}

	tests := map[string]struct {
		threshold int64
		input     []*lokiResult
		expected  bool
	}{
		"log query with a limit":           {threshold: 100, input: []*lokiResult{{req: logRequest}}, expected: true},
		"log query without a plan":         {threshold: 100, input: []*lokiResult{{req: &LokiRequest{Query: `{app="test"}`}}}, expected: true},
		"metric query without a plan":      {threshold: 100, input: []*lokiResult{{req: &LokiRequest{Query: `sum(rate({app="test"}[1m]))`}}}, expected: false},
		"metric query without an AST":      {threshold: 100, input: []*lokiResult{{req: &LokiRequest{Query: `sum(rate({app="test"}[1m]))`, Plan: &plan.QueryPlan{}}}}, expected: false},
		"query that does not parse":        {threshold: 100, input: []*lokiResult{{req: &LokiRequest{Query: `{`}}}, expected: true},
		"log query without a limit":        {threshold: 0, input: []*lokiResult{{req: logRequest}}, expected: false},
		"metric query with a limit":        {threshold: 100, input: []*lokiResult{{req: metricRequest}}, expected: false},
		"request that is not a Loki query": {threshold: 100, input: []*lokiResult{{req: &LabelRequest{}}}, expected: false},
		"no splits":                        {threshold: 100, expected: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.expected, lineLimitCanEndEarly(tc.threshold, tc.input))
		})
	}
}
