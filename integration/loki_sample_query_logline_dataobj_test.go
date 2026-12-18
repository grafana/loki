//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/integration/client"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logline/queryfrontend"
)

const (
	// loglinePushSpan is the longest time that a pushed line may precede the clock of a test.
	loglinePushSpan = 30 * time.Minute

	loglineAllLinesQuery = `sum by (app) (count_over_time({job="dataobj"}[1h]))`
	loglineNeedleQuery   = `sum by (app) (count_over_time({job="dataobj"} |= "needle-alpha" [1h]))`
)

var (
	// loglineIndexOffHeader makes the query-frontend skip the index lookup.
	loglineIndexOffHeader = client.Header{Name: queryfrontend.LoglineIndexHeader, Value: string(queryfrontend.LoglineIndexOff)}
	// loglineIndexLiveHeader makes the query-frontend look the line filter up in the index and send
	// the hint ranges to the querier.
	loglineIndexLiveHeader = client.Header{Name: queryfrontend.LoglineIndexHeader, Value: string(queryfrontend.LoglineIndexLive)}
)

// TestSampleQueryDataObjLoglineHints runs a metric query with a line filter against a cluster with
// a logline index. The cluster reads data objects.
//
// The query-frontend looks the line filter up in the logline index. It sends the time ranges that
// may hold a match to the querier. The query must return the same result as without the lookup,
// and the querier must read less.
func TestSampleQueryDataObjLoglineHints(t *testing.T) {
	t.Run("the querier opens fewer objects because it skips the objects outside the bounds of the hint ranges", func(t *testing.T) {
		t.Run("the querier reads the index objects itself", func(t *testing.T) {
			testSampleQueryDataObjLoglineHintsObjects(t, false)
		})

		t.Run("the querier resolves the sections via the metastore gateway", func(t *testing.T) {
			testSampleQueryDataObjLoglineHintsObjects(t, true)
		})
	})

	t.Run("the querier prunes the section that no hint range overlaps and still opens the object", func(t *testing.T) {
		t.Run("the querier reads the index objects itself", func(t *testing.T) {
			testSampleQueryDataObjLoglineHintsSections(t, false)
		})

		t.Run("the querier resolves the sections via the metastore gateway", func(t *testing.T) {
			testSampleQueryDataObjLoglineHintsSections(t, true)
		})
	})
}

func testSampleQueryDataObjLoglineHintsObjects(t *testing.T, viaMetastoreGateway bool) {
	env := startDataObjLoglineCluster(t, viaMetastoreGateway)

	// The first batch holds the only line with the needle. The test waits until the data object
	// builder has flushed the first batch, so the second batch lands in another object.
	env.pushAppLog(t, "a", 30*time.Minute, "msg=hit needle-alpha")
	env.pushAppLog(t, "a", 29*time.Minute, "msg=miss")
	env.pushAppLog(t, "b", 30*time.Minute, "msg=miss")
	env.pushAppLog(t, "b", 29*time.Minute, "msg=miss")
	env.waitAppLogs(t, map[string]float64{"a": 2, "b": 2})
	env.pushAppLog(t, "a", 10*time.Minute, "msg=miss")
	env.pushAppLog(t, "b", 10*time.Minute, "msg=miss")
	env.waitAppLogs(t, map[string]float64{"a": 3, "b": 3})

	want := map[string]float64{"a": 1}
	unhinted := env.query(t, loglineNeedleQuery, loglineIndexOffHeader)
	require.Equal(t, seriesCounts(want), vectorCounts(t, unhinted))
	unhintedStats := unhinted.Data.Statistics.Querier.Store.Dataobj
	require.Greater(t, unhintedStats.LogsUncompactedObjectsCount, int64(1), "the lines sit in more than one object")

	hinted := env.eventuallyHinted(t, loglineNeedleQuery, want, func(resp *client.Response) bool {
		return resp.Data.Statistics.Querier.Store.Dataobj.LogsUncompactedObjectsCount < unhintedStats.LogsUncompactedObjectsCount
	})

	t.Run("a query with hints returns the same result as one without, opens fewer objects and reads fewer rows", func(t *testing.T) {
		stats := hinted.Data.Statistics.Querier.Store.Dataobj
		require.Equal(t, seriesCounts(want), vectorCounts(t, hinted))
		require.Positive(t, stats.LogsUncompactedObjectsCount)
		require.Less(t, stats.LogsUncompactedObjectsCount, unhintedStats.LogsUncompactedObjectsCount)
		require.Less(t, stats.PrePredicateDecompressedRows, unhintedStats.PrePredicateDecompressedRows)
	})
}

func testSampleQueryDataObjLoglineHintsSections(t *testing.T, viaMetastoreGateway bool) {
	// A target section size of one byte gives each stream its own section. So the section of the
	// middle stream overlaps no hint range. A long maximum builder age and an idle flush timeout of
	// three seconds keep the three lines in one object.
	env := startDataObjLoglineCluster(t, viaMetastoreGateway, withExtraFlags(
		"-dataobj.builder.logsobj-builder.target-section-size=1B",
		"-dataobj.builder.idle-flush-timeout=3s",
		"-dataobj.builder.max-builder-age=30s",
	))

	env.pushAppLog(t, "early", 30*time.Minute, "msg=hit needle-alpha")
	env.pushAppLog(t, "middle", 20*time.Minute, "msg=miss")
	env.pushAppLog(t, "late", 10*time.Minute, "msg=hit needle-alpha")
	env.waitAppLogs(t, map[string]float64{"early": 1, "middle": 1, "late": 1})

	want := map[string]float64{"early": 1, "late": 1}
	unhinted := env.query(t, loglineNeedleQuery, loglineIndexOffHeader)
	require.Equal(t, seriesCounts(want), vectorCounts(t, unhinted))
	unhintedStats := unhinted.Data.Statistics.Querier.Store.Dataobj
	require.Equal(t, int64(1), unhintedStats.LogsUncompactedObjectsCount, "one object holds all the lines")

	checkedBefore := env.counter(t, "loki_querier_dataobj_time_range_hint_sections_checked_total")
	prunedBefore := env.counter(t, "loki_querier_dataobj_time_range_hint_sections_pruned_total")
	hinted := env.eventuallyHinted(t, loglineNeedleQuery, want, func(resp *client.Response) bool {
		return resp.Data.Statistics.Querier.Store.Dataobj.PrePredicateDecompressedRows < unhintedStats.PrePredicateDecompressedRows
	})

	t.Run("a query with hints opens the same object and reads the rows of the sections that a hint range overlaps", func(t *testing.T) {
		stats := hinted.Data.Statistics.Querier.Store.Dataobj
		require.Equal(t, unhintedStats.LogsUncompactedObjectsCount, stats.LogsUncompactedObjectsCount)
		require.Equal(t, int64(2), stats.PrePredicateDecompressedRows, "the lines of the early and the late stream")
	})

	t.Run("the query stats report three checked sections and one pruned section with hints, and none without", func(t *testing.T) {
		stats := hinted.Data.Statistics.Querier.Store.Dataobj
		require.Equal(t, int64(3), stats.TimeRangeHintCheckedSectionsCount, "one section for each stream")
		require.Equal(t, int64(1), stats.TimeRangeHintPrunedSectionsCount, "the section of the middle stream")
		require.Zero(t, unhintedStats.TimeRangeHintCheckedSectionsCount)
	})

	t.Run("the querier counters grow by at least the sections that the last hinted query checked and pruned", func(t *testing.T) {
		stats := hinted.Data.Statistics.Querier.Store.Dataobj
		checked := env.counter(t, "loki_querier_dataobj_time_range_hint_sections_checked_total") - checkedBefore
		pruned := env.counter(t, "loki_querier_dataobj_time_range_hint_sections_pruned_total") - prunedBefore

		// eventuallyHinted can run several hinted queries, so the counters have a lower bound only.
		require.GreaterOrEqual(t, checked, float64(stats.TimeRangeHintCheckedSectionsCount))
		require.GreaterOrEqual(t, pruned, float64(stats.TimeRangeHintPrunedSectionsCount))
		require.Positive(t, pruned)
	})
}

// loglineTestCluster is a cluster with a logline index, and the clients that talk to it.
type loglineTestCluster struct {
	// clock is the time that the test treats as now. Every line that the test pushes is at most
	// loglinePushSpan older than it.
	clock          time.Time
	cliDistributor *client.Client
	cliFrontend    *client.Client
	cliQuerier     *client.Client
}

// startDataObjLoglineCluster starts the cluster and returns once the distributor accepts pushes.
func startDataObjLoglineCluster(t *testing.T, viaMetastoreGateway bool, options ...dataObjClusterOption) *loglineTestCluster {
	t.Helper()

	options = append([]dataObjClusterOption{withLoglineIndex()}, options...)
	if viaMetastoreGateway {
		options = append(options, withMetastoreGateway())
	}
	clu := startDataObjCluster(t, options...)
	tenant := randStringRunes()
	env := &loglineTestCluster{
		clock:          hintsClock(time.Now()),
		cliDistributor: client.New(tenant, "", clu.distributor.HTTPURL()),
		cliFrontend:    client.New(tenant, "", clu.queryFrontend.HTTPURL()),
		cliQuerier:     client.New("", "", clu.querier.HTTPURL()),
	}
	env.cliFrontend.Now = env.clock

	require.Eventually(t, func() bool {
		return env.cliDistributor.PushLogLine("__warmup__", env.clock, nil, map[string]string{"job": "warmup"}) == nil
	}, 60*time.Second, 250*time.Millisecond, "distributor should be able to produce to an active partition")
	return env
}

// pushAppLog pushes a line to the stream of app, the given time before the clock.
func (e *loglineTestCluster) pushAppLog(t *testing.T, app string, age time.Duration, line string) {
	t.Helper()

	require.LessOrEqual(t, age, loglinePushSpan, "the line is older than loglinePushSpan, so it can fall in the previous metastore window")

	ts := e.clock.Add(-age)
	require.NoError(t, e.cliDistributor.PushLogLine(line, ts, nil, map[string]string{"job": "dataobj", "app": app}))
}

// waitAppLogs polls a query without the index until it counts want[app] lines for each app. The
// query returns the full count once the data object builder has written the objects that hold the
// lines.
func (e *loglineTestCluster) waitAppLogs(t *testing.T, want map[string]float64) {
	t.Helper()

	require.Eventually(t, func() bool {
		resp, err := e.cliFrontend.RunQuery(t.Context(), loglineAllLinesQuery, loglineIndexOffHeader)
		if err != nil {
			t.Logf("query: %v", err)
			return false
		}
		return equalCounts(resp, seriesCounts(want))
	}, 60*time.Second, 500*time.Millisecond, "the data-object store should eventually serve the complete expected result")
}

func (e *loglineTestCluster) query(t *testing.T, query string, header client.Header) *client.Response {
	t.Helper()

	resp, err := e.cliFrontend.RunQuery(t.Context(), query, header)
	require.NoError(t, err)
	return resp
}

// eventuallyHinted runs query with the live header until the result counts want[app] lines for
// each app and narrowed accepts its statistics. It returns that response.
//
// A query returns the result without hints while:
//   - the index builder has not flushed the logline index,
//   - the query-frontend has not polled the logline index, or
//   - the end of the query is inside the ingester window.
func (e *loglineTestCluster) eventuallyHinted(t *testing.T, query string, want map[string]float64, narrowed func(*client.Response) bool) *client.Response {
	t.Helper()

	var hinted *client.Response
	require.Eventually(t, func() bool {
		resp, err := e.cliFrontend.RunQuery(t.Context(), query, loglineIndexLiveHeader)
		if err != nil {
			t.Logf("query: %v", err)
			return false
		}
		if !equalCounts(resp, seriesCounts(want)) || !narrowed(resp) {
			t.Logf("not narrowed yet: result=%v want=%v dataobj=%+v logline=%+v", resp.Data.Vector, want, resp.Data.Statistics.Querier.Store.Dataobj, resp.Data.Statistics.Logline)
			return false
		}
		hinted = resp
		return true
	}, 90*time.Second, time.Second, "the index should eventually narrow the read of the query")
	return hinted
}

// counter returns the sum of the series of a counter in the metrics of the querier.
func (e *loglineTestCluster) counter(t *testing.T, name string) float64 {
	t.Helper()

	metrics, err := e.cliQuerier.Metrics()
	require.NoError(t, err)
	families, err := parseMetricFamilies(metrics)
	require.NoError(t, err)
	require.Contains(t, families, name)
	return families.SumCounters(name)
}

// seriesCounts returns the counts of each app under the key that vectorCounts gives to the series
// of the app.
func seriesCounts(byApp map[string]float64) map[string]float64 {
	counts := make(map[string]float64, len(byApp))
	for app, count := range byApp {
		counts[labels.FromMap(map[string]string{"app": app}).String()] = count
	}
	return counts
}

// hintsClock returns the time that a test uses as its clock. Every line pushed at most loglinePushSpan
// before the clock falls in the metastore window of the clock.
//
// The data object builder writes each metastore window to a separate object. A window boundary
// inside the lines of a test would add an object and break the object counts that the test
// asserts. So when the oldest line could fall in the previous window, hintsClock returns one
// second before the start of the current window.
func hintsClock(now time.Time) time.Time {
	windowStart := now.Truncate(metastore.MetastoreWindowSize)
	// When the clock is exactly loglinePushSpan after the window start, the oldest line sits on the
	// window start and needs no move. The check moves anyway, so the boundary needs no special case.
	if now.Sub(windowStart) <= loglinePushSpan {
		return windowStart.Add(-time.Second)
	}
	return now
}

func TestHintsClock(t *testing.T) {
	windowStart := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	t.Run("it returns the time unchanged when it is more than loglinePushSpan after the metastore window start", func(t *testing.T) {
		now := windowStart.Add(loglinePushSpan + time.Minute)

		require.Equal(t, now, hintsClock(now))
	})

	t.Run("it returns one second before the metastore window start when the time is at most loglinePushSpan after it", func(t *testing.T) {
		for _, offset := range []time.Duration{0, time.Second, 10 * time.Minute, loglinePushSpan} {
			require.Equal(t, windowStart.Add(-time.Second), hintsClock(windowStart.Add(offset)), "offset %s", offset)
		}
	})

	t.Run("it keeps the oldest line in the metastore window of the clock", func(t *testing.T) {
		for offset := time.Duration(0); offset < 24*time.Hour; offset += 7 * time.Minute {
			clock := hintsClock(windowStart.Add(offset))

			oldest := clock.Add(-loglinePushSpan)
			require.Equal(t, clock.Truncate(metastore.MetastoreWindowSize), oldest.Truncate(metastore.MetastoreWindowSize), "offset %s", offset)
		}
	})
}
