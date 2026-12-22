//go:build integration

package integration

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/integration/client"
	"github.com/grafana/loki/v3/integration/cluster"
	"github.com/grafana/loki/v3/pkg/labelaccess"
	"github.com/grafana/loki/v3/pkg/labelaccess/types"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

const (
	logsQuery    = `{job="varlog"} |= "line"`
	metricsQuery = "count_over_time(" + logsQuery + " [2h])"
)

func buildLBACPolicyHeaders(tenantID string, policies []types.LabelPolicy) []string {
	headers := make([]string, len(policies))
	for i := range policies {
		matchers := make([]string, len(policies[i].Selector))
		for j, selector := range policies[i].Selector {
			matcher, err := types.LabelMatcherToPromLabel(selector)
			if err != nil {
				panic(err)
			}
			matchers[j] = matcher.String()
		}
		headers[i] = fmt.Sprintf("%s:%s", tenantID, url.PathEscape("{"+strings.Join(matchers, ", ")+"}"))
	}
	return headers
}

// newPolicy builds a LabelPolicy fixture from a selector string, panicking on
// malformed input.
func newPolicy(selector string) types.LabelPolicy {
	//nolint:forbidigo // parses a matcher selector with regexes, not a plain label set
	matchers, err := parser.NewParser(parser.Options{}).ParseMetricSelector(selector)
	if err != nil {
		panic(err)
	}
	policy := types.LabelPolicy{Selector: make([]*types.LabelMatcher, len(matchers))}
	for i, m := range matchers {
		lm, err := types.LabelMatcherFromPromLabel(m)
		if err != nil {
			panic(err)
		}
		policy.Selector[i] = lm
	}
	return policy
}

var (
	testCases = []*testQueryAndLabelResults{
		{
			name:          "no matches",
			createCluster: clusterAllLBAC,
			tenantID:      randStringRunes(),
			now:           time.Now(),
			labelPolicies: []types.LabelPolicy{newPolicy(`{not="existing"}`)},
		},
		{
			name:          "disabled",
			createCluster: clusterAll,
			tenantID:      randStringRunes(),
			now:           time.Now(),
			labelPolicies: []types.LabelPolicy{
				newPolicy(`{env="dev"}`),
			},
			labelValues: map[string][]string{
				"classification": {"confidential", "secret"},
				"env":            {"dev", "prod"},
				"job":            {"varlog"},
			},
			lines: []string{"line1", "line2", "line3", "line4"},
			streams: []map[string]string{
				{
					"classification": "confidential",
					"env":            "dev",
					"job":            "varlog",
				},
				{
					"classification": "secret",
					"env":            "prod",
					"job":            "varlog",
				},
				{
					"classification": "secret",
					"env":            "dev",
					"job":            "varlog",
				},
				{
					"job": "varlog",
				},
			},
		},
		{
			name:          "lbac enabled",
			createCluster: clusterAllLBAC,
			tenantID:      randStringRunes(),
			now:           time.Now(),
			labelPolicies: []types.LabelPolicy{
				newPolicy(`{env="dev"}`),
			},
			labelValues: map[string][]string{
				"classification": {"confidential", "secret"},
				"env":            {"dev"},
				"job":            {"varlog"},
			},
			lines: []string{"line1", "line3"},
			streams: []map[string]string{
				{
					"classification": "confidential",
					"env":            "dev",
					"job":            "varlog",
				},
				{
					"classification": "secret",
					"env":            "dev",
					"job":            "varlog",
				},
			},
		},
		{
			name:          "multiple policies",
			createCluster: clusterAllLBAC,
			tenantID:      randStringRunes(),
			now:           time.Now(),
			labelPolicies: []types.LabelPolicy{
				newPolicy(`{env="dev", classification!="secret"}`),
				newPolicy(`{classification=~"secre.*"}`),
			},
			labelValues: map[string][]string{
				"env":            {"dev", "prod"},
				"classification": {"secret", "confidential"},
				"job":            {"varlog"},
			},
			lines: []string{"line1", "line3", "line4"},
			streams: []map[string]string{
				{
					"classification": "confidential",
					"env":            "dev",
					"job":            "varlog",
				},
				{
					"classification": "secret",
					"env":            "dev",
					"job":            "varlog",
				},
				{
					"classification": "secret",
					"env":            "prod",
					"job":            "varlog",
				},
			},
		},
	}
)

func clusterAll(t *testing.T) *cluster.Component {
	clu := cluster.New(nil, cluster.SchemaWithTSDB, func(c *cluster.Cluster) {
		c.SetSchemaVer(fmt.Sprintf("v%d", config.LatestSchemaVersion))
	})
	t.Cleanup(func() {
		assert.NoError(t, clu.Cleanup())
	})

	tAll := clu.AddComponent("all", "-target=all")
	require.NoError(t, clu.Run())

	return tAll
}

func clusterAllLBAC(t *testing.T) *cluster.Component {
	clu := cluster.New(nil, cluster.SchemaWithTSDB, func(c *cluster.Cluster) {
		c.SetSchemaVer(fmt.Sprintf("v%d", config.LatestSchemaVersion))
	})
	t.Cleanup(func() {
		assert.NoError(t, clu.Cleanup())
	})

	tAll := clu.AddComponent("all", "-target=all", "-lbac.enabled=true")
	require.NoError(t, clu.Run())

	return tAll
}

func clusterAllLBACAggregation(t *testing.T) *cluster.Component {
	clu := cluster.New(nil, cluster.SchemaWithTSDB, func(c *cluster.Cluster) {
		c.SetSchemaVer(fmt.Sprintf("v%d", config.LatestSchemaVersion))
	})
	t.Cleanup(func() {
		assert.NoError(t, clu.Cleanup())
	})

	tAll := clu.AddComponent("all", "-target=all", "-lbac.enabled=true", "-limits.aggregation-enabled=true", "-pattern-ingester.enabled=true")
	require.NoError(t, clu.Run())

	return tAll
}

// TestLabelAccessDefault starts a Loki cluster and verifies
// the query results are as expected as per the testCase configuration
func TestLabelAccessTestCases(t *testing.T) {
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.createCluster == nil {
				panic("test case is missing createCluster function")
			}
			tAll := testCase.createCluster(t)
			testCase.ingest(t, tAll)
			cliQuery := testCase.cliQuery(t, tAll)

			testCase.logsQuery(t, cliQuery)
			testCase.labelValuesQuery(t, cliQuery)
			testCase.seriesQuery(t, cliQuery)
			testCase.metricsRangeQuery(t, cliQuery)
			testCase.metricsQuery(t, cliQuery)

			testCase.flush(t, tAll)
			testCase.seriesQuery(t, cliQuery)
		})
	}
}

// TestLabelAccessPatterns verifies that LBAC policies are propagated to and
// enforced by the pattern ingester.
func TestLabelAccessPatterns(t *testing.T) {
	// Every case pushes the same data, so this is the unfiltered result.
	allPatterns := []string{"dev request handled <_>", "prod request handled <_>"}

	for _, tc := range []struct {
		name     string
		policies []types.LabelPolicy
		want     []string
	}{
		{
			name: "no policy",
			want: []string{"dev request handled <_>", "prod request handled <_>"},
		},
		{
			name:     "positive policy",
			policies: []types.LabelPolicy{newPolicy(`{env="dev"}`)},
			want:     []string{"dev request handled <_>"},
		},
		{
			name:     "exclusion policy",
			policies: []types.LabelPolicy{newPolicy(`{env!="prod"}`)},
			want:     []string{"dev request handled <_>"},
		},
		{
			name:     "multiple policies are ORed",
			policies: []types.LabelPolicy{newPolicy(`{env="dev"}`), newPolicy(`{env="prod"}`)},
			want:     []string{"dev request handled <_>", "prod request handled <_>"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tAll := clusterAllLBACAggregation(t)
			tenantID := randStringRunes()
			now := time.Now()

			cliWrite := client.New(tenantID, "", tAll.HTTPURL())
			cliWrite.Now = now
			// The querier drops patterns seen fewer than 30 times (minClusterSize).
			for i := range 40 {
				for _, env := range []string{"dev", "prod"} {
					line := fmt.Sprintf("%s request handled %d", env, i)
					require.NoError(t, cliWrite.PushLogLine(line, now.Add(time.Duration(i)*time.Millisecond), nil,
						map[string]string{"env": env, "service_name": "svc"}))
				}
			}

			tq := &testQueryAndLabelResults{tenantID: tenantID, now: now, labelPolicies: tc.policies}
			cliQuery := tq.cliQuery(t, tAll)
			cliQuery.Now = now.Add(time.Second)

			// The distributor tees pushes to the pattern ingester asynchronously.
			cliAll := client.New(tenantID, "", tAll.HTTPURL())
			cliAll.Now = cliQuery.Now
			// Wait until the unfiltered view shows every pattern, so a filtered result
			// below can't be confused with patterns that haven't been detected yet.
			require.Eventually(t, func() bool {
				patterns, err := cliAll.Patterns(context.Background(), `{service_name="svc"}`)
				return err == nil && len(patterns) == len(allPatterns)
			}, 30*time.Second, 500*time.Millisecond, "patterns were never detected")

			patterns, err := cliQuery.Patterns(context.Background(), `{service_name="svc"}`)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, patterns)
		})
	}
}

// TestLabelAccessPatternIngesterStreams verifies that, under a negative policy, aggregated metric
// and pattern streams are only served to queries that read their lines, and that Drilldown's
// aggregated metric queries keep working. A negative policy matches these streams, because they
// don't carry the labels of the streams they were derived from.
func TestLabelAccessPatternIngesterStreams(t *testing.T) {
	const (
		aggMetricSelector = `{__aggregated_metric__=~".+"}`
		// sumByEnv is the shape of Drilldown's aggregated metric query.
		sumByEnv = `sum by (env) (sum_over_time({__aggregated_metric__="svc"} | logfmt | unwrap count [1h]))`
	)
	drilldownHeader := client.Header{Name: "X-Query-Tags", Value: "source=" + constants.LogsDrilldownAppName}

	tAll := clusterAllLBACAggregation(t)
	tenantID := randStringRunes()
	now := time.Now()

	cliWrite := client.New(tenantID, "", tAll.HTTPURL())
	cliWrite.Now = now
	aggMetricLabels := map[string]string{constants.AggregatedMetricLabel: "svc"}
	for _, env := range []string{"prod", "dev"} {
		require.NoError(t, cliWrite.PushLogLine(
			fmt.Sprintf(`count=10 bytes=1024 service_name="svc" env=%q detected_level="info"`, env),
			now.Add(-time.Minute), nil, aggMetricLabels))
	}
	// The distributor adds __time_shard__ to the pattern ingester's streams when it time-shards
	// them, which lets a query select pattern streams without naming __pattern__.
	timeShard := fmt.Sprintf("%d_%d", now.Add(-time.Hour).Unix(), now.Unix())
	require.NoError(t, cliWrite.PushLogLine(
		`detected_level="info" detected_pattern="request <_>" count=3 service_name="svc" env="prod"`,
		now.Add(-time.Minute), nil,
		map[string]string{constants.PatternLabel: "svc", constants.TimeShardLabel: timeShard}))

	tq := &testQueryAndLabelResults{tenantID: tenantID, now: now, labelPolicies: []types.LabelPolicy{newPolicy(`{env!="dev"}`)}}
	cliLBAC := tq.cliQuery(t, tAll)
	cliAll := client.New(tenantID, "", tAll.HTTPURL())
	cliAll.Now = cliLBAC.Now

	lineCount := func(t *testing.T, c *client.Client, query string, headers ...client.Header) int {
		t.Helper()
		resp, err := c.RunRangeQuery(context.Background(), query, headers...)
		require.NoError(t, err)
		var n int
		for _, s := range resp.Data.Stream {
			n += len(s.Values)
		}
		return n
	}
	// envsOf returns the env labels of the series or streams of a query response.
	envsOf := func(resp *client.Response) []string {
		seen := map[string]struct{}{}
		for _, m := range resp.Data.Matrix {
			seen[m.Metric["env"]] = struct{}{}
		}
		for _, s := range resp.Data.Stream {
			seen[s.Stream["env"]] = struct{}{}
		}
		return slices.Sorted(maps.Keys(seen))
	}

	// check runs every check against cliAll, which must see the streams, so a check can't pass
	// only because the data isn't there, and against cliLBAC, which must not.
	check := func(t *testing.T, flushed bool) {
		for _, tc := range []struct {
			name string
			// count returns how many entries of the special streams the response holds.
			count func(t *testing.T, c *client.Client) int
			// storeOnly is set for the endpoints that don't read from the ingesters.
			storeOnly bool
		}{
			{"series", func(t *testing.T, c *client.Client) int {
				series, err := c.Series(context.Background(), aggMetricSelector)
				require.NoError(t, err)
				return len(series)
			}, false},
			{"volume", func(t *testing.T, c *client.Client) int {
				volumes, err := c.Volume(context.Background(), aggMetricSelector)
				require.NoError(t, err)
				return len(volumes)
			}, false},
			{"stats", func(t *testing.T, c *client.Client) int {
				stats, err := c.IndexStats(context.Background(), aggMetricSelector)
				require.NoError(t, err)
				return stats.Streams
			}, true},
			{"detected labels", func(t *testing.T, c *client.Client) int {
				detected, err := c.DetectedLabels(context.Background(), aggMetricSelector)
				require.NoError(t, err)
				return len(detected)
			}, false},
			{"pattern streams by __pattern__", func(t *testing.T, c *client.Client) int {
				return lineCount(t, c, `{__pattern__=~".+"}`, drilldownHeader)
			}, false},
			{"pattern streams by __time_shard__", func(t *testing.T, c *client.Client) int {
				return lineCount(t, c, `{__time_shard__=~".+"}`)
			}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.storeOnly && !flushed {
					t.Skip("only reads from the store")
				}
				require.NotZero(t, tc.count(t, cliAll), "without a policy")
				require.Zero(t, tc.count(t, cliLBAC), "with a negative policy")
			})
		}

		for _, method := range []struct {
			name string
			run  func(c *client.Client, query string, headers ...client.Header) (*client.Response, error)
		}{
			{"GET", func(c *client.Client, query string, headers ...client.Header) (*client.Response, error) {
				return c.RunRangeQuery(context.Background(), query, headers...)
			}},
			{"POST", func(c *client.Client, query string, headers ...client.Header) (*client.Response, error) {
				return c.RunRangeQueryPost(context.Background(), query, headers...)
			}},
		} {
			for _, tc := range []struct {
				name  string
				query string
			}{
				{"log query", `{__aggregated_metric__="svc"} | logfmt`},
				{"metric query", sumByEnv},
			} {
				t.Run(method.name+" "+tc.name, func(t *testing.T) {
					envs := func(c *client.Client) []string {
						resp, err := method.run(c, tc.query, drilldownHeader)
						require.NoError(t, err)
						return envsOf(resp)
					}
					require.Equal(t, []string{"dev", "prod"}, envs(cliAll), "without a policy")
					require.Equal(t, []string{"prod"}, envs(cliLBAC), "with a negative policy")
				})
			}
		}
	}

	// Before the flush, so that the tail's history, which only reads from the store, is empty.
	t.Run("live tail", func(t *testing.T) {
		const (
			aggMetricLine = `count=1 bytes=1 service_name="svc" env="prod" detected_level="info"`
			sentinelLine  = "sentinel"
		)
		// The tail's selector matches an aggregated metric stream and a plain stream the policy
		// allows. Lines of the plain stream, pushed after an aggregated metric line, show that the
		// tail has been sent everything pushed before them.
		tailLabels := map[string]string{"tail": "test"}
		aggMetricTailLabels := map[string]string{constants.AggregatedMetricLabel: "svc", "tail": "test"}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type lineCounts struct{ aggMetric, sentinel atomic.Int64 }
		tail := func(c *client.Client) *lineCounts {
			out := make(chan client.TailResult)
			wc, err := c.Tail(ctx, `{tail="test"}`, out)
			require.NoError(t, err)
			t.Cleanup(func() { _ = wc.Close() })
			var n lineCounts
			go func() {
				for resp := range out {
					for _, s := range resp.Response.Streams {
						for _, e := range s.Entries {
							switch e.Line {
							case aggMetricLine:
								n.aggMetric.Inc()
							case sentinelLine:
								n.sentinel.Inc()
							}
						}
					}
				}
			}()
			return &n
		}
		all, lbac := tail(cliAll), tail(cliLBAC)

		// A tail only gets lines pushed after the ingesters have registered it, so push until
		// both tails get one.
		require.Eventually(t, func() bool {
			require.NoError(t, cliWrite.PushLogLine(sentinelLine, time.Now(), nil, tailLabels))
			return all.sentinel.Load() > 0 && lbac.sentinel.Load() > 0
		}, 30*time.Second, 200*time.Millisecond, "the tails never got a line")

		sentinels := lbac.sentinel.Load()
		require.NoError(t, cliWrite.PushLogLine(aggMetricLine, time.Now(), nil, aggMetricTailLabels))
		require.NoError(t, cliWrite.PushLogLine(sentinelLine, time.Now(), nil, tailLabels))
		require.Eventually(t, func() bool {
			return all.aggMetric.Load() > 0 && lbac.sentinel.Load() > sentinels
		}, 30*time.Second, 100*time.Millisecond, "the tails never got the lines")
		require.Zero(t, lbac.aggMetric.Load(), "with a negative policy")
	})

	t.Run("ingester", func(t *testing.T) { check(t, false) })
	tq.flush(t, tAll)
	t.Run("store", func(t *testing.T) { check(t, true) })
}

type testQueryAndLabelResults struct {
	name          string
	createCluster func(t *testing.T) *cluster.Component
	tenantID      string
	now           time.Time
	labelPolicies []types.LabelPolicy
	labelValues   map[string][]string // expected label values that match the label policy
	lines         []string            // expected lines that match the label policy
	streams       []map[string]string // expected streams
}

func (tc *testQueryAndLabelResults) flush(t *testing.T, tAll *cluster.Component) {
	cliWrite := client.New(tc.tenantID, "", tAll.HTTPURL())
	require.NoError(t, cliWrite.Flush())
}

func (tc *testQueryAndLabelResults) ingest(t *testing.T, tAll *cluster.Component) *client.Client {
	cliWrite := client.New(tc.tenantID, "", tAll.HTTPURL())
	cliWrite.Now = tc.now

	require.NoError(t, cliWrite.PushLogLine("line1", tc.now, nil, map[string]string{"env": "dev", "classification": "confidential"}))
	require.NoError(t, cliWrite.PushLogLine("line2", tc.now.Add(time.Second), nil))
	require.NoError(t, cliWrite.PushLogLine("line3", tc.now.Add(2*time.Second), nil, map[string]string{"classification": "secret", "env": "dev"}))
	require.NoError(t, cliWrite.PushLogLine("line4", tc.now.Add(3*time.Second), nil, map[string]string{"classification": "secret", "env": "prod"}))
	return cliWrite
}

func (tc *testQueryAndLabelResults) cliQuery(_ *testing.T, tAll *cluster.Component) *client.Client {
	headers := buildLBACPolicyHeaders(tc.tenantID, tc.labelPolicies)

	cliQuery := client.New(
		tc.tenantID,
		"",
		tAll.HTTPURL(),
		client.InjectHeadersOption{
			labelaccess.HTTPHeaderKey: headers,
		},
	)
	cliQuery.Now = tc.now.Add(4 * time.Second)
	return cliQuery
}

func (tc *testQueryAndLabelResults) labelValuesQuery(t *testing.T, qc *client.Client) {
	t.Run("label-values-query", func(t *testing.T) {
		labelMap := make(map[string][]string)
		labelNames, err := qc.LabelNames(context.Background())
		require.NoError(t, err)
		for _, label := range labelNames {
			labelValues, err := qc.LabelValues(context.Background(), label)
			require.NoError(t, err)
			labelMap[label] = labelValues
		}
		require.NoError(t, err)

		require.Equal(t, normalizeLabelsData(tc.labelValues), normalizeLabelsData(labelMap))
	})
}
func (tc *testQueryAndLabelResults) logsQuery(t *testing.T, qc *client.Client) {
	t.Run("logs-query", func(t *testing.T) {

		// query the available lines
		output, err := qc.RunRangeQuery(context.Background(), logsQuery)
		require.NoError(t, err)
		assert.Equal(t, "success", output.Status)
		assert.Equal(t, "streams", output.Data.ResultType)

		var actualLines []string
		for _, row := range output.Data.Stream {
			for _, lines := range row.Values {
				actualLines = append(actualLines, lines[1])
			}
		}
		assert.ElementsMatch(t, tc.lines, actualLines)
	})
}

func (tc *testQueryAndLabelResults) seriesQuery(t *testing.T, qc *client.Client) {
	t.Run("series-query", func(t *testing.T) {
		seriesResult, err := qc.Series(context.Background(), "{}")
		require.NoError(t, err)
		require.ElementsMatch(t, tc.streams, seriesResult)
	})
}

func (tc *testQueryAndLabelResults) metricsQuery(t *testing.T, qc *client.Client) {
	t.Run("metrics-query", func(t *testing.T) {
		output, err := qc.RunQuery(context.Background(), metricsQuery)
		require.NoError(t, err)
		assert.Equal(t, "success", output.Status)
		assert.Equal(t, "vector", output.Data.ResultType)

		var streams []map[string]string
		for _, row := range output.Data.Vector {
			streams = append(streams, labels.FromMap(row.Metric).Map())
		}
		assert.ElementsMatch(t, tc.streams, streams)
	})
}

func (tc *testQueryAndLabelResults) metricsRangeQuery(t *testing.T, qc *client.Client) {
	t.Run("metrics-range-query", func(t *testing.T) {
		output, err := qc.RunRangeQuery(context.Background(), metricsQuery)
		require.NoError(t, err)
		require.Equal(t, "success", output.Status)
		require.Equal(t, "matrix", output.Data.ResultType)
		require.EqualValues(t, len(tc.lines), maxStepValue(t, output.Data.Matrix))
	})
}

// maxStepValue returns the largest per-step sum across all series in the matrix
// which will fully cover the time range without double-counting.
func maxStepValue(t *testing.T, matrix []client.MatrixValues) float64 {
	t.Helper()

	perStep := map[float64]float64{}
	for _, row := range matrix {
		for _, sample := range row.Values {
			require.Len(t, sample, 2)
			ts, ok := sample[0].(float64)
			require.True(t, ok)
			value, ok := sample[1].(string)
			require.True(t, ok)

			parsed, err := strconv.ParseFloat(value, 64)
			require.NoError(t, err)
			perStep[ts] += parsed
		}
	}

	var maxValue float64
	for _, total := range perStep {
		if total > maxValue {
			maxValue = total
		}
	}

	return maxValue
}

func normalizeLabelsData(labels map[string][]string) map[string][]string {
	normalized := make(map[string][]string, len(labels))
	for name, values := range labels {
		sortedValues := append([]string(nil), values...)
		sort.Strings(sortedValues)
		normalized[name] = sortedValues
	}
	return normalized
}
