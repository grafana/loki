package compactor

import (
	"testing"
	"time"

	"github.com/grafana/dskit/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
)

func TestCoordinatorMetrics_DeleteTenant(t *testing.T) {
	m := newCoordinatorMetrics(prometheus.NewRegistry())

	// Target tenant series across every per-tenant vector.
	m.indexesPerTenantWindow.WithLabelValues("acme", "0").Set(2)
	m.indexesPerTenantWindow.WithLabelValues("acme", "1").Set(20)
	m.indexesRemovedTotal.WithLabelValues("acme").Add(1)
	m.indexesAddedTotal.WithLabelValues("acme").Add(3)
	m.tasksTotal.WithLabelValues("acme").Add(4)
	m.lastPlanTimestampSeconds.WithLabelValues("acme").Set(10)
	m.corruptIndexesTotal.WithLabelValues("acme", phaseLabelPairMerge).Inc()
	m.logMergeSkippedMergesTotal.WithLabelValues("acme").Inc()

	// A second tenant that must survive.
	m.indexesPerTenantWindow.WithLabelValues("other", "0").Set(4)
	m.lastPlanTimestampSeconds.WithLabelValues("other").Set(7)

	// A non-tenant-labeled metric that must survive.
	m.taskAttemptsTotal.WithLabelValues("log-merge", attemptOutcomeSuccess).Inc()

	// Baseline: every series exists before the delete. Counting series (rather
	// than reading values via ToFloat64) avoids lazily re-creating a series and
	// keeps the post-delete assertions honest.
	require.Equal(t, 3, testutil.CollectAndCount(m.indexesPerTenantWindow), "two acme window lookbacks + other")
	require.Equal(t, 1, testutil.CollectAndCount(m.indexesRemovedTotal))
	require.Equal(t, 1, testutil.CollectAndCount(m.indexesAddedTotal))
	require.Equal(t, 1, testutil.CollectAndCount(m.tasksTotal))
	require.Equal(t, 2, testutil.CollectAndCount(m.lastPlanTimestampSeconds), "acme + other before delete")
	require.Equal(t, 1, testutil.CollectAndCount(m.corruptIndexesTotal))
	require.Equal(t, 1, testutil.CollectAndCount(m.logMergeSkippedMergesTotal))

	m.deleteTenant("acme")

	// Every acme-only series is gone; series shared with "other" drop only acme.
	require.Equal(t, 1, testutil.CollectAndCount(m.indexesPerTenantWindow), "only the other tenant's window series remains")
	require.Equal(t, 0, testutil.CollectAndCount(m.indexesRemovedTotal))
	require.Equal(t, 0, testutil.CollectAndCount(m.indexesAddedTotal))
	require.Equal(t, 0, testutil.CollectAndCount(m.tasksTotal))
	require.Equal(t, 0, testutil.CollectAndCount(m.corruptIndexesTotal))
	require.Equal(t, 0, testutil.CollectAndCount(m.logMergeSkippedMergesTotal))

	// The other tenant and the non-tenant metric are untouched.
	require.Equal(t, 1, testutil.CollectAndCount(m.lastPlanTimestampSeconds), "only the surviving tenant remains")
	require.Equal(t, 7.0, testutil.ToFloat64(m.lastPlanTimestampSeconds.WithLabelValues("other")))
	require.Equal(t, 1, testutil.CollectAndCount(m.taskAttemptsTotal), "non-tenant-labeled metric survives")
}

func TestWorkerMetrics_LogMergeObserver(t *testing.T) {
	t.Run("adds input bytes to the series of the observer's thread only", func(t *testing.T) {
		m := newWorkerMetrics(prometheus.NewRegistry())
		thread0 := m.logMergeObserver(0)
		thread3 := m.logMergeObserver(3)

		thread0.ObserveLogMergeInputBytesUncompressed(10)
		thread0.ObserveLogMergeInputBytesUncompressed(5)
		thread3.ObserveLogMergeInputBytesUncompressed(7)

		require.Equal(t, 2, testutil.CollectAndCount(m.logMergeTaskInputBytesUncompressedTotal))
		require.Equal(t, 15.0, testutil.ToFloat64(m.logMergeTaskInputBytesUncompressedTotal.WithLabelValues("0")))
		require.Equal(t, 7.0, testutil.ToFloat64(m.logMergeTaskInputBytesUncompressedTotal.WithLabelValues("3")))
	})

	t.Run("adds compressed input bytes to the series of the observer's thread only", func(t *testing.T) {
		m := newWorkerMetrics(prometheus.NewRegistry())
		thread0 := m.logMergeObserver(0)
		thread3 := m.logMergeObserver(3)

		thread0.ObserveLogMergeInputBytesCompressed(10)
		thread0.ObserveLogMergeInputBytesCompressed(5)
		thread3.ObserveLogMergeInputBytesCompressed(7)

		require.Equal(t, 2, testutil.CollectAndCount(m.logMergeTaskInputBytesCompressedTotal))
		require.Equal(t, 15.0, testutil.ToFloat64(m.logMergeTaskInputBytesCompressedTotal.WithLabelValues("0")))
		require.Equal(t, 7.0, testutil.ToFloat64(m.logMergeTaskInputBytesCompressedTotal.WithLabelValues("3")))
		require.Equal(t, 0.0, testutil.ToFloat64(m.logMergeTaskInputBytesUncompressedTotal.WithLabelValues("0")), "compressed bytes must not touch the uncompressed series")
	})
}

func TestWorkerMetrics_ObserveIndexMergeInput(t *testing.T) {
	t.Run("adds compressed and uncompressed bytes to the series of the tenant only", func(t *testing.T) {
		m := newWorkerMetrics(prometheus.NewRegistry())

		m.ObserveIndexMergeInput("acme", 10, 40)
		m.ObserveIndexMergeInput("acme", 5, 20)
		m.ObserveIndexMergeInput("other", 7, 28)

		require.Equal(t, 2, testutil.CollectAndCount(m.indexMergeTaskInputBytesCompressedTotal))
		require.Equal(t, 15.0, testutil.ToFloat64(m.indexMergeTaskInputBytesCompressedTotal.WithLabelValues("acme")))
		require.Equal(t, 60.0, testutil.ToFloat64(m.indexMergeTaskInputBytesUncompressedTotal.WithLabelValues("acme")))
		require.Equal(t, 7.0, testutil.ToFloat64(m.indexMergeTaskInputBytesCompressedTotal.WithLabelValues("other")))
		require.Equal(t, 28.0, testutil.ToFloat64(m.indexMergeTaskInputBytesUncompressedTotal.WithLabelValues("other")))
	})
}

func TestWorkerMetrics_ObserveLogMerge(t *testing.T) {
	t.Run("observes task input bytes for every outcome so the sum pairs with the duration sum", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := newWorkerMetrics(reg)

		m.ObserveLogMerge("acme", executor.LogMergeObservedStats{Outcome: "success", InputBytes: 300}, 3*time.Second)
		m.ObserveLogMerge("acme", executor.LogMergeObservedStats{Outcome: "empty"}, time.Second)

		mfm, err := metrics.NewMetricFamilyMapFromGatherer(reg)
		require.NoError(t, err)
		inputBytes, err := metrics.FindHistogramWithNameAndLabels(mfm, "loki_dataobj_compaction_log_merge_task_input_bytes_uncompressed", labelTenant, "acme")
		require.NoError(t, err)
		duration, err := metrics.FindHistogramWithNameAndLabels(mfm, "loki_dataobj_compaction_log_merge_duration_seconds", labelTenant, "acme")
		require.NoError(t, err)
		require.Equal(t, uint64(2), inputBytes.GetSampleCount())
		require.Equal(t, duration.GetSampleCount(), inputBytes.GetSampleCount())
		require.Equal(t, 300.0, inputBytes.GetSampleSum())
		require.Equal(t, 4.0, duration.GetSampleSum())
	})
}

func TestHistograms_ExposeClassicAndNativeBuckets(t *testing.T) {
	reg := prometheus.NewRegistry()
	worker := newWorkerMetrics(reg)

	worker.ObserveIndexMergeOutput("acme", 1<<20, 1<<21)
	worker.ObserveLogMerge("acme", executor.LogMergeObservedStats{Outcome: "success", InputBytes: 1 << 30, OutputBytesCompressed: 1 << 29}, 20*time.Minute)

	mfm, err := metrics.NewMetricFamilyMapFromGatherer(reg)
	require.NoError(t, err)

	for _, name := range []string{
		"loki_dataobj_compaction_index_merge_task_output_bytes_compressed",
		"loki_dataobj_compaction_index_merge_task_output_bytes_uncompressed",
		"loki_dataobj_compaction_log_merge_duration_seconds",
		"loki_dataobj_compaction_log_merge_task_output_bytes_compressed",
		"loki_dataobj_compaction_log_merge_task_input_bytes_uncompressed",
	} {
		t.Run("exposes classic and native buckets for "+name, func(t *testing.T) {
			h, err := metrics.FindHistogramWithNameAndLabels(mfm, name)
			require.NoError(t, err)
			require.NotEmpty(t, h.GetBucket())
			require.NotEmpty(t, h.GetPositiveSpan())
		})
	}
}
