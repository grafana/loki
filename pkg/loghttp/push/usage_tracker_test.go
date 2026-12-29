package push

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

func TestUsageTracker(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	tracker := NewUsageTracker(func(tenant string) ([]string, int) {
		switch tenant {
		case "one":
			return []string{"cluster", "team"}, 2
		case "two":
			return []string{"job"}, 1
		default:
			return nil, 0
		}
	}, reg)
	receive := func(tenant string, n float64, pairs ...string) {
		tracker.ReceivedBytesAdd(t.Context(), tenant, 0, labels.FromStrings(pairs...), n, "loki")
	}
	receive("off", 100, "team", "x")
	receive("one", 1, "cluster", "a,b", "team", "c")
	receive("one", 2, "cluster", "a", "team", "b,c")
	receive("one", 4, "cluster", "new")
	receive("one", 8, "cluster", "a,b", "team", "c", "pod", "unrelated")
	tracker.DiscardedBytesAdd(t.Context(), "one", "old", labels.FromStrings("cluster", "a", "team", "b,c"), 2, "loki")
	tracker.DiscardedBytesAdd(t.Context(), "one", "limit", labels.FromStrings("cluster", "other"), 3, "otlp")
	tracker.DiscardedBytesAdd(t.Context(), "two", "limit", labels.FromStrings("job", "idle"), 0, "loki")
	receive("two", 7, "job", "")
	receive("two", 5, "pod", "no-job")
	receive("two", 6, "job", "overflow")
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP loki_usage_tracker_bytes_received_total Bytes received by stream labels before validation.
# TYPE loki_usage_tracker_bytes_received_total counter
loki_usage_tracker_bytes_received_total{label_cluster="a,b",label_team="c",overflow="false",tenant="one"} 9
loki_usage_tracker_bytes_received_total{label_cluster="a",label_team="b,c",overflow="false",tenant="one"} 2
loki_usage_tracker_bytes_received_total{label_cluster="",label_team="",overflow="true",tenant="one"} 4
loki_usage_tracker_bytes_received_total{label_job="",overflow="false",tenant="two"} 12
loki_usage_tracker_bytes_received_total{label_job="",overflow="true",tenant="two"} 6
# HELP loki_usage_tracker_bytes_discarded_total Bytes discarded by stream labels.
# TYPE loki_usage_tracker_bytes_discarded_total counter
loki_usage_tracker_bytes_discarded_total{label_cluster="a,b",label_team="c",overflow="false",tenant="one"} 0
loki_usage_tracker_bytes_discarded_total{label_cluster="a",label_team="b,c",overflow="false",tenant="one"} 2
loki_usage_tracker_bytes_discarded_total{label_cluster="",label_team="",overflow="true",tenant="one"} 3
loki_usage_tracker_bytes_discarded_total{label_job="",overflow="false",tenant="two"} 0
loki_usage_tracker_bytes_discarded_total{label_job="",overflow="true",tenant="two"} 0
`)))
}

func TestUsageTrackerConcurrentOverflow(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	tracker := NewUsageTracker(func(string) ([]string, int) { return []string{"cluster"}, 10 }, reg)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 1000 {
				lbs := labels.FromStrings("cluster", fmt.Sprintf("%d-%d", i, j))
				tracker.ReceivedBytesAdd(t.Context(), "one", 0, lbs, 3, "loki")
				tracker.DiscardedBytesAdd(t.Context(), "one", "limit", lbs, 1, "loki")
			}
		})
	}
	for range 10 {
		_, err := reg.Gather()
		require.NoError(t, err)
	}
	wg.Wait()
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)
	for _, f := range families {
		require.Len(t, f.Metric, 11)
		var total float64
		for _, m := range f.Metric {
			total += m.GetCounter().GetValue()
		}
		if f.GetName() == "loki_usage_tracker_bytes_received_total" {
			require.Equal(t, 24000.0, total)
		} else {
			require.Equal(t, 8000.0, total)
		}
	}
}

func TestUsageTrackerReloadAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		names, limit := []string{"cluster"}, 2
		reg := prometheus.NewPedanticRegistry()
		tracker := NewUsageTracker(func(string) ([]string, int) { return names, limit }, reg)
		add := func(cluster string) {
			tracker.ReceivedBytesAdd(t.Context(), "a", 0, labels.FromStrings("cluster", cluster, "team", "ops"), 1, "loki")
		}
		count := func(n int) {
			t.Helper()
			got, err := testutil.GatherAndCount(reg)
			require.NoError(t, err)
			require.Equal(t, n, got)
		}
		add("first")
		add("second")
		count(4)
		limit = 1
		count(0)
		add("first")
		add("second")
		count(4)
		time.Sleep(16 * time.Minute)
		count(0)
		add("third")
		count(2)
		names = []string{"team"}
		add("first")
		add("second")
		count(2)
		names = nil
		require.Nil(t, trackerForTenant(tracker, "a"))
		count(0)
	})
}

func TestUsageTrackerEmptyStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewPedanticRegistry()
		tracker := NewUsageTracker(func(string) ([]string, int) { return []string{"cluster"}, 1 }, reg)
		limits := &fakeLimits{}
		push := func(body string) {
			t.Helper()
			req := httptest.NewRequest("POST", "/loki/api/v1/push", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			_, _, err := ParseLokiRequest("one", req, limits, nil, 100<<20, 100<<20, tracker, newMockStreamResolver("one", limits), util_log.Logger)
			require.NoError(t, err)
		}

		for i := 1; i <= 4; i++ {
			push(`{"streams":[{"stream":{"cluster":"idle"},"values":[]},{"stream":{"cluster":"paid"},"values":[["1570818238000000000","abc"]]}]}`)
			assert.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(fmt.Sprintf(`
# HELP loki_usage_tracker_bytes_received_total Bytes received by stream labels before validation.
# TYPE loki_usage_tracker_bytes_received_total counter
loki_usage_tracker_bytes_received_total{label_cluster="paid",overflow="false",tenant="one"} %d
`, 3*i)), "loki_usage_tracker_bytes_received_total"))
			time.Sleep(10 * time.Minute)
		}

		// Empty updates must not extend the 15-minute lifetime of the last real entry.
		push(`{"streams":[{"stream":{"cluster":"paid"},"values":[]}]}`)
		tracker.DiscardedBytesAdd(t.Context(), "one", "limit", labels.FromStrings("cluster", "paid"), 0, "loki")
		time.Sleep(6 * time.Minute)
		families, err := reg.Gather()
		require.NoError(t, err)
		require.Empty(t, families)
	})
}
