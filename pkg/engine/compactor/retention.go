package compactor

import (
	"context"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/deletion"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

// retentionLeadMinutes is how many minutes before the deletion sweep of a
// tenant its retention task runs. So the sweep that follows already finds the
// objects of the deleted ToCs unreachable.
const retentionLeadMinutes = 5

// retentionBuffer is how long after the end of the retention period of a
// tenant the task waits before it deletes a ToC.
//
// The dataobj builder keeps a line until it is a little more than the
// retention period old, and writes it into the ToC of its window up to the
// maximum builder age later. A write into a deleted ToC fails the flush, so
// the buffer must be larger than both together.
const retentionBuffer = 24 * time.Hour

// retentionScheduler dispatches one retention task per enabled tenant every
// hour, retentionLeadMinutes before the deletion sweep of the tenant.
//
// A window expires every 12 hours, so most hourly tasks delete nothing. A
// failed task does not run again until the next hour, and that task also
// deletes the ToCs that the failed task did not delete.
//
// retentionScheduler is safe for concurrent use.
type retentionScheduler struct {
	logger log.Logger
	// dataBucket is the root of the data object storage. discover lists the
	// tenants with compacted objects in it.
	dataBucket objstore.BucketReader
	// indexBucket is the index storage. discover lists the tenants with recent
	// ToCs in it.
	indexBucket objstore.BucketReader
	limits      Limits
	dispatcher  *planDispatcher
	// deleteExpired makes the tasks delete the expired ToCs.
	deleteExpired bool
	// slots holds one token for each task that runs. Its capacity caps the
	// tasks that run at the same time, across all tenants.
	slots chan struct{}
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration)
}

// newRetentionScheduler returns a retentionScheduler that runs plans with run.
// It counts task attempts in attempts, with the actor "retention".
func newRetentionScheduler(
	cfg RetentionConfig,
	logger log.Logger,
	dataBucket objstore.BucketReader,
	indexBucket objstore.BucketReader,
	limits Limits,
	run runFunc,
	attempts *prometheus.CounterVec,
) *retentionScheduler {
	return &retentionScheduler{
		logger:      logger,
		dataBucket:  dataBucket,
		indexBucket: indexBucket,
		limits:      limits,
		// The next hourly task is the retry, so the dispatcher does not
		// retry.
		dispatcher:    newPlanDispatcher(logger, run, 1, 0, backoff.Config{}, attempts),
		deleteExpired: !cfg.DryRun,
		slots:         make(chan struct{}, cfg.MaxConcurrentTasks),
		now:           time.Now,
		sleep:         sleepUntil,
	}
}

// supervisor returns a tenantsSupervisor that keeps one retention loop
// running for each discovered tenant that enabledFor accepts. It discovers
// tenants every pollInterval.
func (s *retentionScheduler) supervisor(pollInterval time.Duration) *tenantsSupervisor {
	enabled := func(tenant string) bool {
		_, ok := s.enabledFor(tenant)
		return ok
	}
	return newTenantsSupervisor(s.logger, pollInterval, s.discover, enabled, s.runTenant)
}

// discover returns the tenants with compacted objects or with a ToC in the
// current or the previous window.
//
// The compacted objects find a tenant that stopped writing data, so its last
// ToCs still expire. The recent ToCs find a new tenant before its first
// compaction, so its task starts before its oldest ToC expires. The previous
// window covers the time after a window boundary, when the current window
// has no ToCs yet.
func (s *retentionScheduler) discover(ctx context.Context) (map[string]struct{}, error) {
	tenants, err := deletion.ListCompactedTenants(ctx, s.dataBucket, s.logger)
	if err != nil {
		return nil, fmt.Errorf("list tenants with compacted objects: %w", err)
	}
	current := s.now().UTC().Truncate(metastore.MetastoreWindowSize)
	for _, window := range []time.Time{current, current.Add(-metastore.MetastoreWindowSize)} {
		listed, err := metastore.ListTableOfContentsTenants(ctx, s.indexBucket, window)
		if err != nil {
			return nil, fmt.Errorf("list ToCs for window %s: %w", window, err)
		}
		for _, tenant := range listed {
			tenants[tenant] = struct{}{}
		}
	}
	return tenants, nil
}

// enabledFor returns the retention period of tenant, and reports whether the
// retention task runs for tenant. The task needs compaction, because only
// compaction keeps the tenant in discover after it stops writing data. It
// also needs a positive retention period.
func (s *retentionScheduler) enabledFor(tenant string) (time.Duration, bool) {
	if !s.limits.DataObjRetentionEnabled(tenant) || !s.limits.CompactionEnabled(tenant) {
		return 0, false
	}
	period := s.limits.RetentionPeriod(tenant)
	return period, period > 0
}

// runTenant runs the retention task of tenant at its minute of every hour
// until ctx is cancelled. It waits for each task to finish, so tasks of one
// tenant never overlap. A task that ends after the next run time skips that
// run time and starts at the one after it.
func (s *retentionScheduler) runTenant(ctx context.Context, tenant string) {
	minute := retentionMinute(tenant)
	for {
		now := s.now()
		s.sleep(ctx, nextSweepTime(now, minute).Sub(now))
		if ctx.Err() != nil {
			return
		}
		s.run(ctx, tenant)
	}
}

func (s *retentionScheduler) run(ctx context.Context, tenant string) {
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-s.slots }()

	// The supervisor stops the loop only at its next poll, so the limits can
	// already disable the task. A period of 0 or less turns retention off, so
	// the task skips it without a warning.
	period, ok := s.enabledFor(tenant)
	if !ok {
		return
	}
	if period < physical.MinRetentionPeriod {
		level.Warn(s.logger).Log("msg", "skipping retention task; the retention period is too short", "tenant", tenant, "retention_period", period, "min_retention_period", physical.MinRetentionPeriod)
		return
	}
	cutoff := s.now().Add(-period).Add(-retentionBuffer)
	level.Info(s.logger).Log("msg", "dispatching retention task", "tenant", tenant, "minute", retentionMinute(tenant), "cutoff", cutoff)

	// Each delete of a ToC stands alone, and the next task deletes the ToCs
	// that a stopped task did not reach. So shutdown stops a running task.
	plan := buildRetentionPlan(tenant, cutoff, s.deleteExpired)
	_, err := s.dispatcher.RunCancellable(ctx, tenant, []*physical.Plan{plan})
	switch {
	case err == nil:
	case ctx.Err() != nil:
		level.Info(s.logger).Log("msg", "retention task stopped", "tenant", tenant, "err", err)
	default:
		level.Warn(s.logger).Log("msg", "retention task failed; the next one starts in the next hour", "tenant", tenant, "err", err)
	}
}

// retentionMinute returns the minute of the hour, from 0 to 59, at which the
// retention task of tenant runs. It is retentionLeadMinutes before the
// minute of the deletion sweep of tenant, and does not change across
// restarts.
func retentionMinute(tenant string) int {
	return (sweepMinute(tenant) + 60 - retentionLeadMinutes) % 60
}
