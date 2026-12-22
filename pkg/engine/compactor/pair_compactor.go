package compactor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// Values of the outcome label of pairJobsTotal.
const (
	pairJobOutcomeCommitted = "committed"
	pairJobOutcomeNoop      = "noop"
	pairJobOutcomeStale     = "stale"
	pairJobOutcomeFailed    = "failed"
	pairJobOutcomeStopped   = "stopped"
)

// pairCompactor runs the coupled compaction of one tenant.
//
// Every rescanInterval, it scans the windows of the tenant and plans jobs
// for the index runs that no planned job leases. Each job runs in its own
// goroutine. The task slots of the tenant admit the tasks of every job by
// priority, so the slots stay busy while any job has a task to run.
//
// Leases coordinate the jobs of one process. If two planners compact one
// tenant, their jobs can do the same work, and only one swap applies. The
// ToC writer reports an identical swap as already applied, which counts as a
// noop, and rejects a swap whose sources another swap removed, which counts
// as a failed job.
//
// A planned job keeps its place until it runs. Later scans plan every index
// run that no planned job leases. These are fresh ingest, the outputs of
// committed jobs, and index runs that earlier scans left unmerged. Only this
// tenant's compactor removes index runs from the ToC, so a planned job
// normally stays valid. The job still checks the ToC before its first task,
// and the swap fails if a source is gone.
type pairCompactor struct {
	tenant     string
	logger     log.Logger
	planner    *pairPlanner
	bucket     objstore.Bucket
	publisher  *tocPublisher
	dispatcher *planDispatcher
	limits     Limits
	metrics    *coordinatorMetrics

	// windows returns the ToC windows to scan, newest first.
	windows func() []time.Time
	clock   func() time.Time
	// sleep blocks for the given duration or until ctx is done.
	sleep          func(ctx context.Context, d time.Duration)
	rescanInterval time.Duration

	// maxIndexTaskSize is the maximum uncompressed postings size of one
	// IndexMerge task. 0 disables the split.
	maxIndexTaskSize uint64

	// newRangeIOConfig returns the range I/O config of one read of a job. It
	// must not be nil.
	newRangeIOConfig func() (rangeio.Config, error)

	slots       *taskSlots
	leases      *runLeases
	runningJobs sync.WaitGroup

	// plannedJobs counts the jobs that start received. It sets the plan
	// order of each job. Only the goroutine of run uses it.
	plannedJobs uint64
}

// newPairPlanner returns the planner of the coupled planner, with the
// settings of c. It reads the stats of index runs through cache.
func (c *coordinator) newPairPlanner(cache *logSectionsCache) *pairPlanner {
	return &pairPlanner{
		logger:                      c.pairLogger,
		bucket:                      c.indexBucket,
		metrics:                     c.metrics,
		strategy:                    c.logMergePlanningStrategy,
		maxLogsRunUncompressedBytes: c.limits.MaxLogsRunSizeUncompressedBytes,
		maxLogTaskSize:              uint64(c.cfg.MaxLogTaskSize),
		maxLogKeySize:               uint64(c.cfg.MaxLogKeySize),
		cache:                       cache,
		newRangeIOConfig:            c.newRangeIOConfig,
	}
}

// newPairCompactor returns the coupled compactor of tenant, with the settings
// and dependencies of c.
func (c *coordinator) newPairCompactor(tenant string) *pairCompactor {
	return &pairCompactor{
		tenant:           tenant,
		logger:           log.With(c.pairLogger, "tenant", tenant),
		planner:          c.newPairPlanner(newLogSectionsCache(tenant, c.metrics)),
		bucket:           c.indexBucket,
		publisher:        c.publisher,
		dispatcher:       c.pairDispatcher,
		limits:           c.limits,
		metrics:          c.metrics,
		windows:          c.windows,
		clock:            c.clock,
		sleep:            c.sleep,
		rescanInterval:   c.cfg.RescanInterval,
		maxIndexTaskSize: uint64(c.cfg.MaxIndexTaskSize),
		newRangeIOConfig: c.newRangeIOConfig,
		slots:            newTaskSlots(c.cfg.MaxRunningCompactionTasks),
		leases:           newRunLeases(),
	}
}

// run plans and starts jobs for the tenant every rescanInterval, until ctx is
// cancelled or compaction of the tenant is disabled. The supervisor starts run
// again if compaction comes back on.
//
// Jobs that did not start stop when run returns. A job that started runs its
// tasks to completion and swaps the ToC. run returns after every job ends.
func (p *pairCompactor) run(ctx context.Context) {
	jobsCtx, stopJobs := context.WithCancel(ctx)
	defer func() {
		stopJobs()
		p.runningJobs.Wait()
	}()

	for jobsCtx.Err() == nil {
		if !p.limits.CompactionEnabled(p.tenant) {
			level.Info(p.logger).Log("msg", "pair-compaction: stopping, because compaction is disabled for the tenant")
			return
		}
		p.planAndStart(jobsCtx)
		p.sleep(jobsCtx, p.rescanInterval)
	}
}

// planAndStart plans every window of the tenant, newest first, and starts the jobs it
// plans. It returns the number of jobs it started. A window that fails to plan
// does not stop the other windows.
//
// planAndStart sets the last plan timestamp of the tenant only if it planned
// every index run of every window, from the bucket or from the stats cache.
func (p *pairCompactor) planAndStart(ctx context.Context) int {
	var (
		started  int
		complete = true
	)
	windows := p.windows()
	p.planner.cache.retainWindows(windows)
	for lookback, window := range windows {
		leased := p.leases.snapshot()
		legacy := ignoreLegacy
		if lookback == 0 {
			legacy = splitLegacy
		}
		plan, err := p.planner.planWindow(ctx, p.tenant, window, leased, legacy)
		if err != nil {
			complete = false
			if ctx.Err() == nil {
				level.Warn(p.logger).Log("msg", "pair-compaction: planning window failed", "window", window, "err", err)
			}
			continue
		}
		if !plan.isComplete() {
			complete = false
		}
		p.metrics.indexesPerTenantWindow.WithLabelValues(p.tenant, strconv.Itoa(lookback)).Set(float64(plan.indexRuns))
		p.metrics.pairLegacyIndexRuns.WithLabelValues(p.tenant, strconv.Itoa(lookback)).Set(float64(len(plan.legacy)))
		for _, job := range plan.jobs {
			if p.start(ctx, job) {
				started++
			}
		}
	}
	if complete {
		p.metrics.lastPlanTimestampSeconds.WithLabelValues(p.tenant).Set(float64(p.clock().UnixNano()) / 1e9)
	}
	return started
}

// start leases the sources and log objects of job and runs job in a new
// goroutine. It returns false if a planned job already leases one of them.
func (p *pairCompactor) start(ctx context.Context, job pairJob) bool {
	lease := jobLease{indexes: job.replaces().sourcePaths(), logObjects: job.logObjects()}
	if !p.leases.tryAcquire(lease) {
		level.Warn(p.logger).Log("msg", "pair-compaction: skipping job, because another planned job leases one of its indexes or log objects", "job", job.kind())
		return false
	}
	planOrder := p.plannedJobs
	p.plannedJobs++
	p.runningJobs.Go(func() {
		// Release only after the swap. A scan takes its lease snapshot
		// before it reads the ToC. If the lease ended before the swap, a
		// scan could see the lease free and then read a ToC that still
		// lists the sources, so it would plan them a second time.
		defer p.leases.release(lease)
		p.runJob(ctx, job, planOrder)
	})
	return true
}

// runJob waits for the first task slot of job, checks that the ToC still lists
// its sources, runs it, and swaps the ToC. planOrder is the plan order of job.
//
// runJob records an outcome for each job that runs a task, or that finds its
// sources gone. A job that ctx stops before its first task records no
// outcome, because it did no work.
func (p *pairCompactor) runJob(ctx context.Context, job pairJob, planOrder uint64) {
	scope := job.replaces()
	logger := log.With(p.logger, "window", scope.window, "job", job.kind(), "sources", len(scope.sources))

	priority := job.priority()
	priority.planOrder = planOrder
	slots, err := p.slots.startJob(ctx, priority)
	if err != nil {
		return
	}
	defer slots.releaseHeld()

	paths := scope.sourcePaths()
	exists, err := existsInToC(ctx, p.bucket, p.tenant, scope.window, paths)
	if err != nil {
		if ctx.Err() == nil {
			p.jobFailed(logger, job, err)
		}
		return
	}
	if !exists {
		level.Info(logger).Log("msg", "pair-compaction: skipping job, because the ToC no longer lists all its indexes")
		p.metrics.pairJobsTotal.WithLabelValues(p.tenant, job.kind(), pairJobOutcomeStale).Inc()
		return
	}
	// Planning can take the stats of a source from the cache, which does not
	// open its index objects. A source that the ToC lists but the bucket lost
	// must not be swapped out, because no read reports it.
	if err := p.requireSourcesExist(ctx, paths); err != nil {
		if ctx.Err() == nil {
			p.jobFailed(logger, job, err)
		}
		return
	}

	env := jobEnv{
		tenant:           p.tenant,
		logger:           logger,
		bucket:           p.bucket,
		dispatcher:       p.dispatcher,
		slots:            slots,
		maxIndexTaskSize: p.maxIndexTaskSize,
		newRangeIOConfig: p.newRangeIOConfig,
	}
	newRuns, tasks, err := job.execute(ctx, env)
	if err != nil {
		p.jobFailed(logger, job, err)
		return
	}

	// Without the swap, the next scan runs the finished tasks again. So at
	// shutdown a swap still runs if no other swap of the ToC holds its lock.
	// A swap that waits behind another one stops, so a long queue of swaps
	// cannot hold up the shutdown.
	swapped, err := p.publisher.Replace(ctx, p.tenant, scope.window, paths, newRuns)
	switch {
	case errors.Is(err, errSwapWaitStopped):
		level.Info(logger).Log("msg", "pair-compaction: job stopped before its swap, so the next scan plans its indexes again", "tasks", tasks)
		p.metrics.pairJobsTotal.WithLabelValues(p.tenant, job.kind(), pairJobOutcomeStopped).Inc()
		return
	case err != nil:
		p.jobFailed(logger, job, err)
		return
	}
	if !swapped {
		level.Debug(logger).Log("msg", "pair-compaction: ToC swap wrote nothing, because of dry run or because the ToC already holds it")
		p.metrics.pairJobsTotal.WithLabelValues(p.tenant, job.kind(), pairJobOutcomeNoop).Inc()
		return
	}
	level.Info(logger).Log("msg", "pair-compaction: job committed", "removed_indexes", len(scope.sources), "added_indexes", len(newRuns), "added_index_objects", entryCount(newRuns), "tasks", tasks)
	p.metrics.pairJobsTotal.WithLabelValues(p.tenant, job.kind(), pairJobOutcomeCommitted).Inc()
	p.metrics.indexesRemovedTotal.WithLabelValues(p.tenant).Add(float64(len(scope.sources)))
	p.metrics.indexesAddedTotal.WithLabelValues(p.tenant).Add(float64(len(newRuns)))
	p.metrics.tasksTotal.WithLabelValues(p.tenant).Add(float64(tasks))
}

// requireSourcesExist returns an error that wraps errCorruptIndex if the
// bucket holds no index object at a path in paths.
func (p *pairCompactor) requireSourcesExist(ctx context.Context, paths []string) error {
	for _, path := range paths {
		exists, err := p.bucket.Exists(ctx, path)
		if err != nil {
			return fmt.Errorf("check source index %s exists: %w", path, err)
		}
		if !exists {
			p.metrics.corruptIndexesTotal.WithLabelValues(p.tenant, phaseLabelPairMerge).Inc()
			return fmt.Errorf("%w: the ToC lists source index %s, but the bucket holds no such object", errCorruptIndex, path)
		}
	}
	return nil
}

func (p *pairCompactor) jobFailed(logger log.Logger, job pairJob, err error) {
	sources := make([]string, len(job.replaces().sources))
	for i, run := range job.replaces().sources {
		sources[i] = run.String()
	}
	level.Warn(logger).Log("msg", "pair-compaction: job failed, so the next scan plans its indexes again", "indexes", strings.Join(sources, ","), "err", err)
	p.metrics.pairJobsTotal.WithLabelValues(p.tenant, job.kind(), pairJobOutcomeFailed).Inc()
}

// jobLease is what one planned job leases.
type jobLease struct {
	// indexes are the paths of the index objects that the job replaces.
	indexes []string

	// logObjects are the paths of the log objects that the job reads.
	logObjects []string
}

// leaseSnapshot is a copy of the leases of every planned job.
type leaseSnapshot struct {
	indexes    map[string]struct{}
	logObjects map[string]struct{}
}

func (s leaseSnapshot) holdsIndex(path string) bool {
	_, ok := s.indexes[path]
	return ok
}

func (s leaseSnapshot) holdsLogObject(path string) bool {
	_, ok := s.logObjects[path]
	return ok
}

// runLeases holds the index objects and log objects of the planned jobs. A
// job leases them until its swap ends, so no scan plans them again.
//
// runLeases is safe for concurrent use.
type runLeases struct {
	leasesMu   sync.Mutex
	indexes    map[string]struct{}
	logObjects map[string]struct{}
}

func newRunLeases() *runLeases {
	return &runLeases{indexes: make(map[string]struct{}), logObjects: make(map[string]struct{})}
}

// snapshot returns a copy of the leases.
func (l *runLeases) snapshot() leaseSnapshot {
	l.leasesMu.Lock()
	defer l.leasesMu.Unlock()
	return leaseSnapshot{indexes: maps.Clone(l.indexes), logObjects: maps.Clone(l.logObjects)}
}

// tryAcquire takes every path of lease and returns true, or takes none and
// returns false if any path is leased already.
func (l *runLeases) tryAcquire(lease jobLease) bool {
	l.leasesMu.Lock()
	defer l.leasesMu.Unlock()
	if slices.ContainsFunc(lease.indexes, func(path string) bool { _, ok := l.indexes[path]; return ok }) ||
		slices.ContainsFunc(lease.logObjects, func(path string) bool { _, ok := l.logObjects[path]; return ok }) {
		return false
	}
	for _, path := range lease.indexes {
		l.indexes[path] = struct{}{}
	}
	for _, path := range lease.logObjects {
		l.logObjects[path] = struct{}{}
	}
	return true
}

// release ends lease.
func (l *runLeases) release(lease jobLease) {
	l.leasesMu.Lock()
	defer l.leasesMu.Unlock()
	for _, path := range lease.indexes {
		delete(l.indexes, path)
	}
	for _, path := range lease.logObjects {
		delete(l.logObjects, path)
	}
}
