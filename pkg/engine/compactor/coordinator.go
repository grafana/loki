package compactor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"
	"golang.org/x/sync/errgroup"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// coordinator drives the per-tenant compaction workers. Each iteration
// re-reads the ToC and re-plans, so a crash recovers on the next pass.
type coordinator struct {
	cfg    Config
	logger log.Logger
	// pairLogger is the logger of the coupled planner. It has its own
	// component, so it does not derive from logger.
	pairLogger log.Logger
	// indexBucket is the index storage. It holds the ToCs and the index
	// objects.
	indexBucket objstore.Bucket
	// pairDispatcher runs the tasks of the coupled planner. It has no
	// concurrency limit of its own, because the task slots of each tenant
	// admit the tasks.
	pairDispatcher *planDispatcher
	publisher      *tocPublisher
	// clock is injected so tests can pin the current time; production
	// wiring sets it to time.Now.
	clock func() time.Time
	// sleep blocks for the given duration or until ctx is cancelled. Injected
	// so tests can make per-tenant rescan waits instant and deterministic.
	sleep   func(ctx context.Context, d time.Duration)
	metrics *coordinatorMetrics
	limits  Limits
	// logMergePlanningStrategy groups log runs into merges by size level.
	logMergePlanningStrategy *v2.SizeLeveledStrategy
	// sweeps dispatches the deletion sweeps. It is nil if the deletion sweep
	// is disabled.
	sweeps *sweepScheduler
	// retention dispatches the retention tasks. It is nil if the retention
	// task is disabled.
	retention *retentionScheduler
	// newRangeIOConfig returns the range I/O config of one planning pass or
	// one read of a job. It must not be nil.
	newRangeIOConfig func() (rangeio.Config, error)
}

// newCoordinator constructs a coordinator wired to a real
// *metastore.TableOfContentsWriter and a workflow.Runner. indexBucket is the
// index storage. dataBucket is the root of the data object storage. Only the
// deletion sweep and the retention task use dataBucket, so it may be nil if
// both are disabled.
//
// baseLogger must not carry a component key. newCoordinator sets a different
// component for the coordinator, the coupled planner, the sweep scheduler,
// and the retention scheduler.
//
// newRangeIOConfig returns the range I/O config of one planning pass of a
// window, and of one read of a job. It must not be nil.
func newCoordinator(
	cfg Config,
	baseLogger log.Logger,
	indexBucket objstore.Bucket,
	dataBucket objstore.BucketReader,
	runner workflow.Runner,
	metastoreWriter *metastore.TableOfContentsWriter,
	reg prometheus.Registerer,
	limits Limits,
	newRangeIOConfig func() (rangeio.Config, error),
) (*coordinator, error) {
	logMergePlanningStrategy, err := v2.NewSizeLeveledStrategy(v2.DefaultSizeLevelBase, v2.DefaultSizeLevelRatio, cfg.MaxRunsPerTask)
	if err != nil {
		return nil, fmt.Errorf("log merge planning strategy: %w", err)
	}
	logger := log.With(baseLogger, "component", "window-scanner")
	pairLogger := log.With(baseLogger, "component", "pair-planner")
	// runWith returns a run function that logs the workflow of each plan with
	// logger, so the lines of a job carry the component of its dispatcher.
	runWith := func(logger log.Logger) runFunc {
		return func(ctx context.Context, opts workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
			return runPlan(ctx, logger, runner, opts, plan)
		}
	}
	metrics := newCoordinatorMetrics(reg)
	c := &coordinator{
		cfg:            cfg,
		logger:         logger,
		pairLogger:     pairLogger,
		indexBucket:    indexBucket,
		pairDispatcher: newPlanDispatcher(pairLogger, runWith(pairLogger), 0, cfg.TaskMaxRetries, cfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		publisher: &tocPublisher{
			writer:  metastoreWriter,
			timeout: cfg.ToCConsolidateTimeout,
			dryRun:  cfg.DryRun,
		},
		clock:                    time.Now,
		sleep:                    sleepUntil,
		metrics:                  metrics,
		limits:                   limits,
		logMergePlanningStrategy: logMergePlanningStrategy,
		newRangeIOConfig:         newRangeIOConfig,
	}
	if cfg.DeletionSweep.Enabled {
		sweepLogger := log.With(baseLogger, "component", "deletion-sweep-scheduler")
		c.sweeps = newSweepScheduler(cfg.DeletionSweep, sweepLogger, dataBucket, limits, runWith(sweepLogger), metrics.taskAttemptsTotal)
	}
	if cfg.Retention.Enabled {
		retentionLogger := log.With(baseLogger, "component", "retention-scheduler")
		c.retention = newRetentionScheduler(cfg.Retention, retentionLogger, dataBucket, indexBucket, limits, runWith(retentionLogger), metrics.taskAttemptsTotal)
	}
	return c, nil
}

// sleepUntil blocks for d or returns early when ctx is cancelled. A
// non-positive d returns immediately.
func sleepUntil(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Run keeps one worker running for each tenant that has work in a compacted
// window's ToC and is enabled for compaction. It re-checks every
// PollingInterval until ctx is cancelled, then waits for all workers to exit.
//
// If the deletion sweep or the retention task is enabled, Run also keeps one
// loop running for each tenant that the scheduler of that task discovers and
// that has the task enabled.
//
// Cancelling ctx stops new dispatches and retries. A compaction dispatch in
// progress runs its tasks to completion, then swaps the ToC if every task
// succeeded. Cancelling ctx stops a running sweep or retention task. Run
// returns after the slowest compaction dispatch finishes. Nothing bounds that
// wait, so the process supervisor must allow for it.
func (c *coordinator) Run(ctx context.Context) error {
	level.Info(c.logger).Log(
		"msg", "starting dataobj compaction coordinator",
		"polling_interval", c.cfg.PollingInterval,
		"planner_version", plannerVersion,
	)
	compaction := newTenantsSupervisor(c.logger, c.cfg.PollingInterval, c.discoverTenants, c.compactionEnabled, c.runTenant)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return compaction.Run(gctx) })
	g.Go(func() error {
		if c.sweeps == nil {
			return nil
		}
		return c.sweeps.supervisor(c.cfg.PollingInterval).Run(gctx)
	})
	g.Go(func() error {
		if c.retention == nil {
			return nil
		}
		return c.retention.supervisor(c.cfg.PollingInterval).Run(gctx)
	})
	return g.Wait()
}

// windows returns the metastore-aligned windows the coordinator compacts on
// each pass, newest first: the current window followed by the older windows
// of cfg.Lookback.
func (c *coordinator) windows() []time.Time {
	current := c.clock().UTC().Truncate(metastore.MetastoreWindowSize)
	lookback := c.cfg.lookbackWindows()
	out := make([]time.Time, 0, lookback+1)
	for i := 0; i <= lookback; i++ {
		out = append(out, current.Add(-time.Duration(i)*metastore.MetastoreWindowSize))
	}
	return out
}

// compactionEnabled reports whether compaction is enabled for tenant, so the
// supervisor runs a worker for it.
func (c *coordinator) compactionEnabled(tenant string) bool {
	return c.limits.CompactionEnabled(tenant)
}

// runTenant runs the compaction loop for tenant until ctx is cancelled. It
// deletes the tenant's per-tenant metric series when the loop exits.
func (c *coordinator) runTenant(ctx context.Context, tenant string) {
	defer c.metrics.deleteTenant(tenant)
	c.newPairCompactor(tenant).run(ctx)
}

// discoverTenants returns the union of the tenants with a ToC in every
// compacted window.
//
// A window with no ToCs contributes no tenants. This happens after each window
// boundary and in windows that received no data. A listing error fails the
// call, because a partial result could make a tenant with work look absent.
func (c *coordinator) discoverTenants(ctx context.Context) (map[string]struct{}, error) {
	tenants := make(map[string]struct{})
	for _, window := range c.windows() {
		listed, err := metastore.ListTableOfContentsTenants(ctx, c.indexBucket, window)
		if err != nil {
			return nil, fmt.Errorf("list ToCs for window %s: %w", window, err)
		}
		for _, tenant := range listed {
			tenants[tenant] = struct{}{}
		}
	}
	return tenants, nil
}

// layoutKey identifies a stream layout as a map key. Two layouts have equal
// keys if and only if they are equal.
type layoutKey struct {
	schemaLabels string
	shardBuckets uint32
	streamOrder  streams.StreamOrder
}

// String returns k in a form for logs and errors.
func (k layoutKey) String() string {
	return fmt.Sprintf("{schema=%q shards=%d order=%d}", k.schemaLabels, k.shardBuckets, k.streamOrder)
}

func newLayoutKey(layout streams.Layout) layoutKey {
	return layoutKey{
		schemaLabels: strings.Join(layout.SchemaLabels(), ","),
		shardBuckets: layout.ShardLayout().Buckets(),
		streamOrder:  layout.StreamOrder(),
	}
}

// skipOversizedMerges removes the merges whose largest sort prefix is above
// maxLogKeySize bytes, and returns the runs of the removed merges. A
// maxLogKeySize of 0 disables the check.
//
// A merge writes all records of one sort prefix into one object, and the task
// splitter cannot cut a sort prefix. Such a merge makes an object too large
// for a worker, so its tasks fail on every attempt. A failed task also cancels
// the other tasks of the plan, so the whole index never compacts.
//
// The returned runs must stay unmerged, because no task rewrites their data.
func skipOversizedMerges(logger log.Logger, metrics *coordinatorMetrics, maxLogKeySize uint64, tenant string, keys sectionKeySizes, merges []*compactionv2pb.TaskSpec) (kept []*compactionv2pb.TaskSpec, skipped []*compactionv2pb.RunRef) {
	if maxLogKeySize == 0 {
		return merges, nil
	}
	for _, merge := range merges {
		key, size := keys.largestKey(merge.Runs)
		if size <= maxLogKeySize {
			kept = append(kept, merge)
			continue
		}
		level.Warn(logger).Log(
			"msg", "log-compaction: skipping merge, because a sort prefix is larger than the maximum key size",
			"runs", len(merge.Runs),
			"shard_bucket", key.prefix.ShardBucket,
			"sort_prefix", strings.Join(key.labels, ","),
			"size", size,
			"max_log_key_size", maxLogKeySize,
		)
		metrics.logMergeSkippedMergesTotal.WithLabelValues(tenant).Inc()
		skipped = append(skipped, merge.Runs...)
	}
	return kept, skipped
}

// existsInToC reports whether the latest ToC of the tenant's window lists every
// index object in paths. A missing ToC is an error, because planning read it.
func existsInToC(ctx context.Context, bucket objstore.Bucket, tenant string, window time.Time, paths []string) (bool, error) {
	entries, err := loadTenantIndexes(ctx, bucket, window, tenant)
	if err != nil {
		return false, err
	}
	listed := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		listed[e.Path] = struct{}{}
	}
	for _, path := range paths {
		if _, ok := listed[path]; !ok {
			return false, nil
		}
	}
	return true, nil
}

// indexFilterForUnmerged returns an IndexFilter task that keeps only the
// unmerged runs from sourceIndexRun. Its run takes the time range of the
// unmerged runs.
func indexFilterForUnmerged(sourceIndexRun indexRun, unmerged []*compactionv2pb.RunRef) (indexFilterTask, error) {
	var objectPaths []string
	for _, run := range unmerged {
		for _, section := range run.Sections {
			objectPaths = append(objectPaths, section.ObjectPath)
		}
	}
	slices.Sort(objectPaths)
	objectPaths = slices.Compact(objectPaths)
	sourceIndexPaths, err := sourcePathsInKeyOrder(sourceIndexRun)
	if err != nil {
		return indexFilterTask{}, err
	}
	return indexFilterTask{
		sourceIndexPaths: sourceIndexPaths,
		objectPaths:      objectPaths,
		inputRange:       runsTimeRange(unmerged),
	}, nil
}

// sourcePathsInKeyOrder returns the paths of the index objects of run in
// posting key order. A worker that reads them as one sequence needs that
// order, and the ToC does not promise an order for its entries.
//
// It returns an error that wraps errCorruptIndex if run has several index
// objects and one has no posting key bounds, or if the key ranges of two
// overlap. A worker could not read such a run as one sequence.
func sourcePathsInKeyOrder(run indexRun) ([]string, error) {
	entries := slices.Clone(run.entries)
	if len(entries) > 1 {
		for _, entry := range entries {
			if entry.PostingKeys.IsZero() {
				return nil, fmt.Errorf("%w: index object %s of run %s has no posting key bounds", errCorruptIndex, entry.Path, run)
			}
		}
	}
	slices.SortStableFunc(entries, func(a, b indexpointers.IndexPointer) int {
		return cmp.Or(a.PostingKeys.Min().Compare(b.PostingKeys.Min()), a.PostingKeys.Max().Compare(b.PostingKeys.Max()))
	})
	paths := make([]string, len(entries))
	for i, entry := range entries {
		if i > 0 && entries[i-1].PostingKeys.Max().Compare(entry.PostingKeys.Min()) >= 0 {
			return nil, fmt.Errorf("%w: index objects %s and %s of run %s have overlapping posting key ranges", errCorruptIndex, entries[i-1].Path, entry.Path, run)
		}
		paths[i] = entry.Path
	}
	return paths, nil
}

// skipCorruptIndex logs and counts a corrupt index that phase skipped. phase
// is the label value of corruptIndexesTotal. index names the index in the
// log: an index path or an index run description.
func skipCorruptIndex(logger log.Logger, metrics *coordinatorMetrics, tenant string, window time.Time, index, phase string, err error) {
	level.Error(logger).Log("msg", "skipping corrupt index",
		"tenant", tenant, "window", window, "index", index, "phase", phase, "err", err)
	metrics.corruptIndexesTotal.WithLabelValues(tenant, phase).Inc()
}

// runsTimeRange returns the time range of the sections of runs: from the
// earliest section start to the latest section end.
func runsTimeRange(runs []*compactionv2pb.RunRef) timeRange {
	var minTS, maxTS int64
	first := true
	for _, run := range runs {
		for _, sec := range run.Sections {
			if first {
				minTS, maxTS, first = sec.MinTimestamp, sec.MaxTimestamp, false
				continue
			}
			minTS = min(minTS, sec.MinTimestamp)
			maxTS = max(maxTS, sec.MaxTimestamp)
		}
	}
	return newTimeRange(time.Unix(0, minTS), time.Unix(0, maxTS))
}

// timeRange is an inclusive range of time, in UTC.
type timeRange struct {
	start, end time.Time
}

// newTimeRange returns the range from start to end, both inclusive, in UTC.
func newTimeRange(start, end time.Time) timeRange {
	return timeRange{start: start.UTC(), end: end.UTC()}
}

// plannedRun is what planning knows about the index run that one merge
// writes. Every entry of the run takes:
//
//   - the time range of the merge inputs,
//   - the shard layout of the merge inputs.
//
// ReplaceIndexPointers requires one time range for all entries of a run.
type plannedRun struct {
	timeRange    timeRange
	shardBuckets indexpointers.ShardBuckets
}

// entries returns the run with an entry for each artifact. Each entry takes the
// path and the posting key bounds of its artifact. It returns an error if
// artifacts is empty.
func (r plannedRun) entries(artifacts []v2.ResultArtifact) (metastore.IndexRunEntries, error) {
	if len(artifacts) == 0 {
		return nil, errors.New("task has no artifacts")
	}
	run := make(metastore.IndexRunEntries, 0, len(artifacts))
	for _, artifact := range artifacts {
		run = append(run, metastore.TableOfContentsEntry{
			Path:         artifact.Path,
			StartTime:    r.timeRange.start,
			EndTime:      r.timeRange.end,
			ShardBuckets: r.shardBuckets,
			PostingKeys:  artifact.PostingKeys,
		})
	}
	return run, nil
}

// outputRuns returns one run for each planned run: the ToC entries of its
// artifacts. artifacts[i] holds the artifacts of planned[i].
//
// A length mismatch returns an error. It stops a ToC swap that would drop a
// result or reference the wrong object.
func outputRuns(planned []plannedRun, artifacts [][]v2.ResultArtifact) ([]metastore.IndexRunEntries, error) {
	if len(planned) != len(artifacts) {
		return nil, fmt.Errorf("got artifacts of %d tasks for %d tasks", len(artifacts), len(planned))
	}
	runs := make([]metastore.IndexRunEntries, 0, len(planned))
	for i, p := range planned {
		entries, err := p.entries(artifacts[i])
		if err != nil {
			return nil, fmt.Errorf("task %d: %w", i, err)
		}
		runs = append(runs, entries)
	}
	return runs, nil
}

func entryCount(runs []metastore.IndexRunEntries) int {
	var count int
	for _, run := range runs {
		count += len(run)
	}
	return count
}
