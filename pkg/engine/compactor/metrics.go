package compactor

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
)

// Label names for metrics.
const (
	labelTenant  = "tenant"
	labelOutcome = "outcome"
	labelThread  = "thread"
	labelReason  = "reason"
	labelPhase   = "phase"
	labelActor   = "actor"
	labelKind    = "kind"
	labelResult  = "result"

	// labelWindowLookback is the position of a ToC window in a pass: 0 for
	// the current window, 1 for the window before it, and so on up to the
	// number of older windows that the lookback reaches.
	labelWindowLookback = "window_lookback"
)

// phaseLabelPairMerge is the value of the phase label of corruptIndexesTotal.
const phaseLabelPairMerge = "pair_merge"

// coordinatorMetrics holds every metric emitted from the coordinator's
// per-tenant worker loops.
type coordinatorMetrics struct {
	indexesPerTenantWindow *prometheus.GaugeVec // tenant, window_lookback

	// indexesRemovedTotal counts source indexes removed by compaction
	// (cumulative). The index objects of one index run count as one index.
	// Use with indexesAddedTotal to compute net reduction:
	// removed - added = net_reduction.
	indexesRemovedTotal *prometheus.CounterVec // tenant

	// indexesAddedTotal counts the index runs that compaction adds. A run
	// counts as one index, as in indexesRemovedTotal.
	indexesAddedTotal *prometheus.CounterVec // tenant

	// tasksTotal counts compaction tasks of every kind that committed
	// compaction jobs dispatched. The kinds are IndexMerge, LogMerge, and IndexFilter.
	tasksTotal *prometheus.CounterVec // tenant

	// taskAttemptsTotal counts attempts to run a compaction task.
	taskAttemptsTotal *prometheus.CounterVec // actor, outcome=success|retry|failed|cancelled

	// corruptIndexesTotal counts each time the planner skips a corrupt index.
	corruptIndexesTotal *prometheus.CounterVec // tenant, phase

	// logMergeSkippedMergesTotal counts planned log merges that the planner
	// skipped because a sort prefix was too large.
	logMergeSkippedMergesTotal *prometheus.CounterVec // tenant

	// lastPlanTimestampSeconds is when the planner last planned every window
	// of a tenant without an error.
	lastPlanTimestampSeconds *prometheus.GaugeVec // tenant

	// pairJobsTotal counts the jobs of the coupled planner by kind and
	// outcome.
	pairJobsTotal *prometheus.CounterVec // tenant, kind, outcome

	// pairSkippedIndexesTotal counts the index runs that the coupled planner
	// skipped, by reason.
	pairSkippedIndexesTotal *prometheus.CounterVec // tenant, reason

	// pairLegacyIndexRuns is the number of legacy index runs that the last
	// scan of the coupled planner left as they are, per window.
	pairLegacyIndexRuns *prometheus.GaugeVec // tenant, window_lookback

	// pairStatsCacheIndexRuns and pairStatsCacheKeys are the size of the
	// stats cache of the coupled planner.
	pairStatsCacheIndexRuns *prometheus.GaugeVec // tenant
	pairStatsCacheKeys      *prometheus.GaugeVec // tenant

	// pairStatsKeyReadsTotal counts the stats reads of the sources of merges
	// whose cached stats hold no keys, including the reads that failed.
	pairStatsKeyReadsTotal *prometheus.CounterVec // tenant

	// pairStatsCacheRequestsTotal counts the stats reads of index runs, by
	// whether the cache held them.
	pairStatsCacheRequestsTotal *prometheus.CounterVec // tenant, result
}

func newCoordinatorMetrics(reg prometheus.Registerer) *coordinatorMetrics {
	f := promauto.With(reg)
	return &coordinatorMetrics{
		indexesPerTenantWindow: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_compaction_indexes_per_tenant_window",
			Help: "Per-tenant index count for each ToC window that the planner compacts. window_lookback is 0 for the current window and N for the window N windows before it. The index objects of one run count as one index. Bounded cardinality: one series per planned window per tenant, as -dataobj.compaction.lookback sets.",
		}, []string{labelTenant, labelWindowLookback}),
		indexesRemovedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_indexes_removed_total",
			Help: "Cumulative count of source indexes removed from the ToC by committed compaction jobs. The index objects of one run count as one index.",
		}, []string{labelTenant}),
		indexesAddedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_indexes_added_total",
			Help: "Cumulative count of compacted indexes written to the ToC by committed compaction jobs. The index objects of one run count as one index.",
		}, []string{labelTenant}),
		tasksTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_tasks_total",
			Help: "Cumulative count of compaction tasks (IndexMerge, LogMerge, IndexFilter) dispatched per tenant by committed compaction jobs.",
		}, []string{labelTenant}),
		taskAttemptsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_task_attempts_total",
			Help: "Attempts to run a compaction task, by actor and outcome. success = the attempt returned a valid artifact, retry = the attempt failed and the task runs again, failed = the attempt failed and the task runs no more, because it has no retries left or the tenant worker stopped at shutdown or when the tenant stopped, cancelled = a failed sibling task cancelled the dispatch while the attempt ran or waited to retry.",
		}, []string{labelActor, labelOutcome}),
		corruptIndexesTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_corrupt_indexes_total",
			Help: "Times the planner skipped an index because its sections do not share one stream layout, or its layout cannot be read. Each scan that reads the index increments it again, so a nonzero rate means a corrupt index is still in the ToC.",
		}, []string{labelTenant, labelPhase}),
		logMergeSkippedMergesTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_log_merge_skipped_merges_total",
			Help: "Planned log merges that the planner skipped because one stream sort prefix holds more than max-log-key-size bytes. Each scan that plans the merge increments it again, so a nonzero rate means a window that stays less compacted.",
		}, []string{labelTenant}),
		lastPlanTimestampSeconds: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_compaction_last_plan_timestamp_seconds",
			Help: "Unix time when the planner last planned every compacted window of the tenant without an error.",
		}, []string{labelTenant}),
		pairJobsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_pair_jobs_total",
			Help: "Jobs of the coupled planner by kind and outcome. kind = merge (K pairs into one pair) or split (one index run into one pair per log run). outcome = committed (the ToC swap applied), noop (dry run, or the ToC already held the swap), stale (the ToC no longer listed every source index when the job started), stopped (a shutdown or disabled compaction stopped the job after its tasks, while its swap waited for the lock of the ToC), or failed. A job that a shutdown or disabled compaction stops before its first task records no outcome.",
		}, []string{labelTenant, labelKind, labelOutcome}),
		pairSkippedIndexesTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_pair_skipped_indexes_total",
			Help: "Index runs that the coupled planner skipped in a scan, by reason. read_failed = the read of its stats failed, no_stats = it has no stats rows, shared_log_object = it shares a log object with another index run, unknown_pair = a planned merge held a log object of no pair. Each scan counts the index run again, so a nonzero rate means an index run that stays uncompacted. Corrupt index runs count in loki_dataobj_compaction_corrupt_indexes_total instead.",
		}, []string{labelTenant, labelReason}),
		pairLegacyIndexRuns: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_compaction_pair_legacy_index_runs",
			Help: "Index runs over more than one log run that the last scan of the coupled planner left as they are, per window. Planner version 1 wrote such index runs. The coupled planner splits them into pairs in the current window (window_lookback 0), and leaves them in older windows, which get no new data.",
		}, []string{labelTenant, labelWindowLookback}),
		pairStatsCacheIndexRuns: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_compaction_pair_stats_cache_index_runs",
			Help: "Index runs whose stats the coupled planner holds in memory for the tenant. The planner keeps only the index runs that the last ToC it read lists for each planned window.",
		}, []string{labelTenant}),
		pairStatsCacheKeys: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "loki_dataobj_compaction_pair_stats_cache_keys",
			Help: "Sort prefix keys in the stats that the coupled planner holds in memory for the tenant. Each key is one stats row of one log section. A key costs about 60 bytes, plus the label values that keys with the same values share. The planner keeps keys only for the current and the previous window.",
		}, []string{labelTenant}),
		pairStatsKeyReadsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_pair_stats_key_reads_total",
			Help: "Stats reads of index runs that the coupled planner made again to plan a merge, because the stats cache holds their stats without sort prefix keys. It counts failed reads too. The cache keeps keys only for the current and the previous window.",
		}, []string{labelTenant}),
		pairStatsCacheRequestsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_pair_stats_cache_requests_total",
			Help: "Stats reads of index runs by the coupled planner, by result. hit = the cache held the stats, miss = the planner read them from the bucket.",
		}, []string{labelTenant, labelResult}),
	}
}

// deleteTenant drops every per-tenant coordinator series for the tenant so a
// stopped worker's gauges do not linger and report a disabled tenant's
// last-known values.
func (m *coordinatorMetrics) deleteTenant(tenant string) {
	m.indexesPerTenantWindow.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
	m.lastPlanTimestampSeconds.DeleteLabelValues(tenant)
	m.corruptIndexesTotal.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
	m.logMergeSkippedMergesTotal.DeleteLabelValues(tenant)
	m.indexesRemovedTotal.DeleteLabelValues(tenant)
	m.indexesAddedTotal.DeleteLabelValues(tenant)
	m.tasksTotal.DeleteLabelValues(tenant)
	m.pairJobsTotal.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
	m.pairSkippedIndexesTotal.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
	m.pairLegacyIndexRuns.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
	m.pairStatsCacheIndexRuns.DeleteLabelValues(tenant)
	m.pairStatsCacheKeys.DeleteLabelValues(tenant)
	m.pairStatsKeyReadsTotal.DeleteLabelValues(tenant)
	m.pairStatsCacheRequestsTotal.DeletePartialMatch(prometheus.Labels{labelTenant: tenant})
}

// workerMetrics holds the worker-side metrics that the IndexMerge and LogMerge
// executors emit.
type workerMetrics struct {
	indexMergeTaskOutputBytesCompressed   *prometheus.HistogramVec // tenant
	indexMergeTaskOutputBytesUncompressed *prometheus.HistogramVec // tenant

	indexMergeTaskInputBytesCompressedTotal   *prometheus.CounterVec // tenant
	indexMergeTaskInputBytesUncompressedTotal *prometheus.CounterVec // tenant

	logMergeTasksTotal                      *prometheus.CounterVec   // tenant, outcome
	logMergeDurationSeconds                 *prometheus.HistogramVec // tenant
	logMergeTaskOutputBytesCompressed       *prometheus.HistogramVec // tenant
	logMergeTaskInputBytesUncompressed      *prometheus.HistogramVec // tenant
	logMergeTaskInputBytesCompressedTotal   *prometheus.CounterVec   // thread
	logMergeTaskInputBytesUncompressedTotal *prometheus.CounterVec   // thread
	logMergeDuplicateRecordsTotal           *prometheus.CounterVec   // tenant
}

func newWorkerMetrics(reg prometheus.Registerer) *workerMetrics {
	f := promauto.With(reg)
	byteBuckets := prometheus.ExponentialBuckets(512*1024, 2, 21) // 512KB - 0.5TB
	durationBuckets := prometheus.ExponentialBuckets(1, 2, 16)
	return &workerMetrics{
		indexMergeTaskOutputBytesCompressed: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loki_dataobj_compaction_index_merge_task_output_bytes_compressed",
			Help:    "Size of the bytes uploaded to object storage per successful IndexMerge task (post-encoding, what's stored at rest). One observation per task.",
			Buckets: byteBuckets,

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{labelTenant}),
		indexMergeTaskOutputBytesUncompressed: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loki_dataobj_compaction_index_merge_task_output_bytes_uncompressed",
			Help:    "Estimated size of the index objects of a successful IndexMerge task at flush, summed over the index objects of the run of the task. Sections that the builder holds count before encoding, and sections that it already cut count as encoded. One observation per task.",
			Buckets: byteBuckets,

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{labelTenant}),
		indexMergeTaskInputBytesCompressedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_index_merge_task_input_bytes_compressed_total",
			Help: "Compressed size of the source pages that IndexMerge tasks download, counted while tasks run. A task reads every page of the stats sections that it merges. It skips the postings pages that page statistics rule out for its key span. A source index can record no stream layout. The task then reads its stats pages to find the layout, and the count omits those reads. Includes tasks that later fail.",
		}, []string{labelTenant}),
		indexMergeTaskInputBytesUncompressedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_index_merge_task_input_bytes_uncompressed_total",
			Help: "Uncompressed size of the same source pages that loki_dataobj_compaction_index_merge_task_input_bytes_compressed_total counts. The two counters give the compression ratio of the input. Includes tasks that later fail.",
		}, []string{labelTenant}),
		logMergeTasksTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_log_merge_tasks_total",
			Help: "LogMerge tasks by outcome. success = compacted log objects uploaded, empty = no source data or records.",
		}, []string{labelTenant, labelOutcome}),
		logMergeDurationSeconds: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loki_dataobj_compaction_log_merge_duration_seconds",
			Help:    "Wall-clock duration of a LogMerge task on the worker.",
			Buckets: durationBuckets,

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{labelTenant}),
		logMergeTaskOutputBytesCompressed: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loki_dataobj_compaction_log_merge_task_output_bytes_compressed",
			Help:    "Total encoded bytes uploaded across all compacted log objects for a successful LogMerge task.",
			Buckets: byteBuckets,

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{labelTenant}),
		logMergeTaskInputBytesUncompressed: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loki_dataobj_compaction_log_merge_task_input_bytes_uncompressed",
			Help:    "Log line and structured metadata value bytes merged by a LogMerge task. One observation per task, for the same tasks as loki_dataobj_compaction_log_merge_duration_seconds.",
			Buckets: byteBuckets,

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{labelTenant}),
		logMergeTaskInputBytesCompressedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_log_merge_task_input_bytes_compressed_total",
			Help: "Compressed size of the source log pages that LogMerge tasks download, counted while tasks run. A task skips the sections of source objects whose streams all lie outside its key range. It downloads every page of the other sections, including the pages of streams outside the range. The reader downloads pages ahead of the merge. A running task can count pages that it has not merged yet. Includes tasks that later fail. A thread runs one task at a time, so rate() per thread gives the download throughput of its running task.",
		}, []string{labelThread}),
		logMergeTaskInputBytesUncompressedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_log_merge_task_input_bytes_uncompressed_total",
			Help: "Uncompressed log line and structured metadata value bytes merged by LogMerge tasks, counted while tasks run. It tracks the same bytes as loki_dataobj_compaction_log_merge_task_input_bytes_uncompressed. It is not the uncompressed size of the downloaded pages, so do not divide loki_dataobj_compaction_log_merge_task_input_bytes_compressed_total by it. Includes tasks that later fail. A thread runs one task at a time, so rate() per thread gives the throughput of its running task.",
		}, []string{labelThread}),
		logMergeDuplicateRecordsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_compaction_log_merge_duplicate_records_total",
			Help: "Records in successful LogMerge tasks that repeat an earlier record's stream, timestamp, line, and structured metadata. Duplicates are kept in the output.",
		}, []string{labelTenant}),
	}
}

// ObserveIndexMergeOutput satisfies executor.IndexMergeObserver. Called by
// the IndexMerge executor on the worker after each successful task.
func (m *workerMetrics) ObserveIndexMergeOutput(tenant string, compressed, uncompressed int64) {
	if compressed > 0 {
		m.indexMergeTaskOutputBytesCompressed.WithLabelValues(tenant).Observe(float64(compressed))
	}
	if uncompressed > 0 {
		m.indexMergeTaskOutputBytesUncompressed.WithLabelValues(tenant).Observe(float64(uncompressed))
	}
}

// ObserveIndexMergeInput satisfies executor.IndexMergeObserver. Called by
// the IndexMerge executor on the worker for each batch of downloaded pages.
func (m *workerMetrics) ObserveIndexMergeInput(tenant string, compressed, uncompressed int64) {
	m.indexMergeTaskInputBytesCompressedTotal.WithLabelValues(tenant).Add(float64(compressed))
	m.indexMergeTaskInputBytesUncompressedTotal.WithLabelValues(tenant).Add(float64(uncompressed))
}

// logMergeObserver returns the executor.LogMergeObserver for one worker
// thread. It satisfies executor.NewLogMergeObserverFunc.
func (m *workerMetrics) logMergeObserver(thread int) executor.LogMergeObserver {
	return &threadLogMergeMetrics{
		workerMetrics:          m,
		inputBytesCompressed:   m.logMergeTaskInputBytesCompressedTotal.WithLabelValues(strconv.Itoa(thread)),
		inputBytesUncompressed: m.logMergeTaskInputBytesUncompressedTotal.WithLabelValues(strconv.Itoa(thread)),
	}
}

// threadLogMergeMetrics is the executor.LogMergeObserver for one worker
// thread. It holds the thread's input bytes counters, so observing a batch
// does no label lookup.
type threadLogMergeMetrics struct {
	*workerMetrics
	inputBytesCompressed   prometheus.Counter
	inputBytesUncompressed prometheus.Counter
}

// ObserveLogMergeInputBytesUncompressed satisfies executor.LogMergeObserver.
func (m *threadLogMergeMetrics) ObserveLogMergeInputBytesUncompressed(bytes int64) {
	m.inputBytesUncompressed.Add(float64(bytes))
}

// ObserveLogMergeInputBytesCompressed satisfies executor.LogMergeObserver.
func (m *threadLogMergeMetrics) ObserveLogMergeInputBytesCompressed(bytes int64) {
	m.inputBytesCompressed.Add(float64(bytes))
}

// ObserveLogMerge satisfies executor.LogMergeObserver. Called by the LogMerge
// executor on the worker after each task attempt.
func (m *workerMetrics) ObserveLogMerge(tenant string, stats executor.LogMergeObservedStats, duration time.Duration) {
	outcome := stats.Outcome
	if outcome == "" {
		outcome = "unknown"
	}
	m.logMergeTasksTotal.WithLabelValues(tenant, outcome).Inc()
	m.logMergeDurationSeconds.WithLabelValues(tenant).Observe(duration.Seconds())
	m.logMergeTaskInputBytesUncompressed.WithLabelValues(tenant).Observe(float64(stats.InputBytes))
	if stats.Outcome != "success" {
		return
	}
	if stats.OutputBytesCompressed > 0 {
		m.logMergeTaskOutputBytesCompressed.WithLabelValues(tenant).Observe(float64(stats.OutputBytesCompressed))
	}
	m.logMergeDuplicateRecordsTotal.WithLabelValues(tenant).Add(float64(stats.DuplicateRecords))
}
