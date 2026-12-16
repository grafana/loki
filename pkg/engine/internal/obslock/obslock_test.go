package obslock

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

func TestRWMutex(t *testing.T) {
	t.Run("records one wait and one hold sample under the lock, mode, and reason of each site", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		metrics := NewMetrics(reg, "test_lock_wait_seconds", "test_lock_hold_seconds")

		var mut RWMutex
		mut.Init("resourcesMut", metrics)

		writeGuard := mut.WriteSite("cancel").Lock()
		time.Sleep(time.Millisecond)
		writeGuard.Unlock()

		readGuard := mut.ReadSite("find_tasks").RLock()
		time.Sleep(time.Millisecond)
		readGuard.RUnlock()

		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_wait_seconds", map[string]string{
			"lock": "resourcesMut", "mode": modeWrite, "reason": "cancel",
		}))
		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_hold_seconds", map[string]string{
			"lock": "resourcesMut", "mode": modeWrite, "reason": "cancel",
		}))
		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_wait_seconds", map[string]string{
			"lock": "resourcesMut", "mode": modeRead, "reason": "find_tasks",
		}))
		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_hold_seconds", map[string]string{
			"lock": "resourcesMut", "mode": modeRead, "reason": "find_tasks",
		}))
	})

	t.Run("locks and unlocks while a scrape blocks new lookups on the metric vecs", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		metrics := NewMetrics(reg, "test_lock_wait_seconds", "test_lock_hold_seconds")

		var mut RWMutex
		mut.Init("resourcesMut", metrics)
		writeSite := mut.WriteSite("cancel")
		readSite := mut.ReadSite("find_tasks")

		blockNewVecLookups(t, metrics.waitSeconds)
		blockNewVecLookups(t, metrics.holdSeconds)

		requireCompletes(t, func() {
			writeSite.Lock().Unlock()
			readSite.RLock().RUnlock()
		})
	})

	t.Run("locks without recording when the mutex has no metrics", func(t *testing.T) {
		var mut RWMutex
		mut.Init("resourcesMut", nil)

		requireCompletes(t, func() {
			mut.WriteSite("cancel").Lock().Unlock()
			mut.ReadSite("find_tasks").RLock().RUnlock()
		})
	})
}

func TestMutex(t *testing.T) {
	t.Run("records one wait and one hold sample under mode write", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		metrics := NewMetrics(reg, "test_lock_wait_seconds", "test_lock_hold_seconds")

		var mut Mutex
		mut.Init("conn_write", metrics)

		guard := mut.Site("send_frame").Lock()
		time.Sleep(time.Millisecond)
		guard.Unlock()

		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_wait_seconds", map[string]string{
			"lock": "conn_write", "mode": modeWrite, "reason": "send_frame",
		}))
		require.Equal(t, uint64(1), histogramSampleCount(t, reg, "test_lock_hold_seconds", map[string]string{
			"lock": "conn_write", "mode": modeWrite, "reason": "send_frame",
		}))
	})

	t.Run("locks and unlocks while a scrape blocks new lookups on the metric vecs", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		metrics := NewMetrics(reg, "test_lock_wait_seconds", "test_lock_hold_seconds")

		var mut Mutex
		mut.Init("conn_write", metrics)
		sendSite := mut.Site("send_frame")
		closeSite := mut.Site("close")

		blockNewVecLookups(t, metrics.waitSeconds)
		blockNewVecLookups(t, metrics.holdSeconds)

		requireCompletes(t, func() {
			sendSite.Lock().Unlock()
			closeSite.Lock().Unlock()
		})
	})

	t.Run("locks without recording when sites are created before Init", func(t *testing.T) {
		var mut Mutex

		requireCompletes(t, func() {
			mut.Site("send_frame").Lock().Unlock()
		})
	})
}

// blockNewVecLookups makes every later lookup on vec wait, as a registry
// scrape can. It holds the read lock of vec in Collect and queues a writer
// for a new label set behind it. The test cleanup releases both.
//
// vec must have at least two children, so Collect blocks on its second send
// while it holds the read lock.
func blockNewVecLookups(t *testing.T, vec *prometheus.HistogramVec) {
	t.Helper()

	collected := make(chan prometheus.Metric)
	go func() {
		vec.Collect(collected)
		close(collected)
	}()
	t.Cleanup(func() {
		for range collected {
		}
	})

	select {
	case <-collected:
	case <-time.After(5 * time.Second):
		t.Fatal("vec did not start to collect")
	}

	go vec.WithLabelValues("pending", "writer", "label_set")

	// The writer goroutine can queue later than this function runs. A probe
	// lookup returns until the writer queues, and blocks after.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		probed := make(chan struct{})
		go func() {
			vec.WithLabelValues("probe", "probe", "probe")
			close(probed)
		}()

		select {
		case <-probed:
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
	t.Fatal("new lookups on vec did not block")
}

// requireCompletes fails the test if fn does not return within a timeout.
func requireCompletes(t *testing.T, fn func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a lock site waited on a metric vec")
	}
}

func histogramSampleCount(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) uint64 {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if labelsEqual(metric, labels) {
				return metric.GetHistogram().GetSampleCount()
			}
		}
	}

	require.Failf(t, "metric not found", "metric %s with labels %v was not collected", name, labels)
	return 0
}

func labelsEqual(metric *dto.Metric, want map[string]string) bool {
	if len(metric.GetLabel()) != len(want) {
		return false
	}
	for _, label := range metric.GetLabel() {
		if want[label.GetName()] != label.GetValue() {
			return false
		}
	}
	return true
}
