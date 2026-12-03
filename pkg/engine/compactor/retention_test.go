package compactor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

// newTestRetentionScheduler returns a scheduler that uses bucket as the data
// bucket. Its index bucket is bucket under metastore.IndexStoragePrefix.
func newTestRetentionScheduler(maxConcurrent int, bucket objstore.Bucket, limits Limits, run runFunc) *retentionScheduler {
	metrics := newCoordinatorMetrics(prometheus.NewRegistry())
	return newRetentionScheduler(RetentionConfig{MaxConcurrentTasks: maxConcurrent, DryRun: true}, log.NewNopLogger(), bucket, metastore.NewIndexBucket(bucket), limits, run, metrics.taskAttemptsTotal)
}

func TestRetentionMinute(t *testing.T) {
	t.Run("returns the minute five minutes before the deletion sweep of the tenant", func(t *testing.T) {
		for _, tenant := range []string{"a", "tenant-1", "tenant-2"} {
			minute := retentionMinute(tenant)
			require.GreaterOrEqual(t, minute, 0)
			require.Less(t, minute, 60)
			require.Equal(t, sweepMinute(tenant), (minute+retentionLeadMinutes)%60)
		}
	})

	t.Run("wraps to the previous hour when the deletion sweep runs in the first five minutes", func(t *testing.T) {
		var tenant string
		for i := 0; ; i++ {
			tenant = fmt.Sprintf("tenant-%d", i)
			if sweepMinute(tenant) < retentionLeadMinutes {
				break
			}
		}
		require.Equal(t, sweepMinute(tenant)+60-retentionLeadMinutes, retentionMinute(tenant))
	})
}

func TestRetentionScheduler_RunTenant(t *testing.T) {
	const tenant = "t"
	minute := time.Duration(retentionMinute(tenant)) * time.Minute

	t.Run("dispatches one Retention plan for the tenant at its minute of every hour", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now().Truncate(time.Hour)
			ctx, cancel := context.WithCancel(t.Context())
			recorder := &sweepRecorder{}
			recorder.respond = func(context.Context, int) ([]v2.ResultArtifact, error) {
				if recorder.calls() == 3 {
					cancel()
				}
				return nil, nil
			}
			limits := newFakeLimits(tenant)
			limits.setRetention(tenant, true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			s.runTenant(ctx, tenant)

			require.Equal(t, []time.Time{start.Add(minute), start.Add(time.Hour + minute), start.Add(2*time.Hour + minute)}, recorder.times)
			for i, plan := range recorder.plans {
				root, err := plan.Root()
				require.NoError(t, err)
				require.Equal(t, tenant, root.(*physical.Retention).Tenant)
				require.Equal(t, recorder.times[i].Add(-24*time.Hour), root.(*physical.Retention).Cutoff)
				require.Equal(t, tenant, recorder.opts[i].Tenant)
				require.Equal(t, []string{"compaction", "retention"}, recorder.opts[i].Actor)
			}
		})
	})

	t.Run("moves the next task to the following run time when a task runs past its run time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now().Truncate(time.Hour)
			ctx, cancel := context.WithCancel(t.Context())
			recorder := &sweepRecorder{}
			recorder.respond = func(context.Context, int) ([]v2.ResultArtifact, error) {
				if recorder.calls() == 2 {
					cancel()
				} else {
					time.Sleep(90 * time.Minute)
				}
				return nil, nil
			}
			limits := newFakeLimits(tenant)
			limits.setRetention(tenant, true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			s.runTenant(ctx, tenant)

			require.Equal(t, []time.Time{start.Add(minute), start.Add(2*time.Hour + minute)}, recorder.times)
		})
	})

	t.Run("runs the next task one hour after a failed task", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now().Truncate(time.Hour)
			ctx, cancel := context.WithCancel(t.Context())
			recorder := &sweepRecorder{}
			recorder.respond = func(context.Context, int) ([]v2.ResultArtifact, error) {
				if recorder.calls() == 2 {
					cancel()
				}
				return nil, errors.New("retention failed")
			}
			limits := newFakeLimits(tenant)
			limits.setRetention(tenant, true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			s.runTenant(ctx, tenant)

			require.Equal(t, []time.Time{start.Add(minute), start.Add(time.Hour + minute)}, recorder.times)
		})
	})

	t.Run("returns without a task when the context is cancelled before the minute", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			recorder := &sweepRecorder{}
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), newFakeLimits(), recorder.run)

			s.runTenant(ctx, tenant)

			require.Zero(t, recorder.calls())
		})
	})
}

func TestRetentionScheduler_Run(t *testing.T) {
	t.Run("logs the tenant, its minute, and the cutoff when it dispatches a task", func(t *testing.T) {
		var logs bytes.Buffer
		limits := newFakeLimits("a")
		limits.setRetention("a", true, 24*time.Hour)
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, (&sweepRecorder{}).run)
		s.logger = log.NewLogfmtLogger(log.NewSyncWriter(&logs))
		now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
		s.clock = func() time.Time { return now }

		s.run(t.Context(), "a")

		require.Contains(t, logs.String(), fmt.Sprintf(`msg="dispatching retention task" tenant=a minute=%d cutoff=2026-11-03T12:00:00Z`, retentionMinute("a")))
	})

	for _, tc := range []struct {
		name       string
		dryRun     bool
		wantDelete bool
	}{
		{"dispatches a plan that only logs the expired ToCs when dry run is on", true, false},
		{"dispatches a plan that deletes the expired ToCs when dry run is off", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &sweepRecorder{}
			metrics := newCoordinatorMetrics(prometheus.NewRegistry())
			limits := newFakeLimits("a")
			limits.setRetention("a", true, 24*time.Hour)
			cfg := RetentionConfig{MaxConcurrentTasks: 1, DryRun: tc.dryRun}
			bucket := objstore.NewInMemBucket()
			s := newRetentionScheduler(cfg, log.NewNopLogger(), bucket, bucket, limits, recorder.run, metrics.taskAttemptsTotal)
			now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
			s.clock = func() time.Time { return now }

			s.run(t.Context(), "a")

			require.Len(t, recorder.plans, 1)
			root, err := recorder.plans[0].Root()
			require.NoError(t, err)
			require.Equal(t, &physical.Retention{NodeID: root.ID(), Tenant: "a", Cutoff: now.Add(-24 * time.Hour), Delete: tc.wantDelete}, root)
		})
	}

	for _, tc := range []struct {
		name       string
		compaction bool
		retention  bool
		period     time.Duration
	}{
		{"dispatches no task when the retention period of the tenant is not positive", true, true, 0},
		{"dispatches no task when the retention limit of the tenant is off", true, false, 24 * time.Hour},
		{"dispatches no task when compaction of the tenant is off", false, true, 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &sweepRecorder{}
			limits := newFakeLimits()
			limits.setEnabled("a", tc.compaction)
			limits.setRetention("a", tc.retention, tc.period)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			s.run(t.Context(), "a")

			require.Zero(t, recorder.calls())
			require.Empty(t, s.slots, "the skipped task must free its slot")
		})
	}

	t.Run("dispatches no task and logs a warning when the retention period is below the maximum sample age plus one window", func(t *testing.T) {
		var logs bytes.Buffer
		recorder := &sweepRecorder{}
		limits := newFakeLimits("a")
		limits.setRetention("a", true, 7*24*time.Hour)
		limits.setRejectOldSamples("a", true, 7*24*time.Hour)
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)
		s.logger = log.NewLogfmtLogger(log.NewSyncWriter(&logs))

		s.run(t.Context(), "a")

		require.Zero(t, recorder.calls())
		require.Contains(t, logs.String(), `msg="skipping retention task; the retention period is too short" tenant=a retention_period=168h0m0s min_retention_period=180h0m0s`)
	})

	t.Run("dispatches no task and logs a warning when the tenant accepts log lines of any age", func(t *testing.T) {
		var logs bytes.Buffer
		recorder := &sweepRecorder{}
		limits := newFakeLimits("a")
		limits.setRetention("a", true, 30*24*time.Hour)
		limits.setRejectOldSamples("a", false, 0)
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)
		s.logger = log.NewLogfmtLogger(log.NewSyncWriter(&logs))

		s.run(t.Context(), "a")

		require.Zero(t, recorder.calls())
		require.Contains(t, logs.String(), `msg="skipping retention task; the tenant accepts log lines of any age" tenant=a`)
	})

	t.Run("dispatches a task when the retention period covers the maximum sample age plus one window", func(t *testing.T) {
		recorder := &sweepRecorder{}
		limits := newFakeLimits("a")
		limits.setRetention("a", true, 7*24*time.Hour+12*time.Hour)
		limits.setRejectOldSamples("a", true, 7*24*time.Hour)
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

		s.run(t.Context(), "a")

		require.Equal(t, 1, recorder.calls())
	})

	t.Run("dispatches no task and logs a warning when the retention period is below the minimum", func(t *testing.T) {
		var logs bytes.Buffer
		recorder := &sweepRecorder{}
		limits := newFakeLimits("a")
		limits.setRetention("a", true, time.Hour)
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)
		s.logger = log.NewLogfmtLogger(log.NewSyncWriter(&logs))

		s.run(t.Context(), "a")

		require.Zero(t, recorder.calls())
		require.Contains(t, logs.String(), `msg="skipping retention task; the retention period is too short" tenant=a retention_period=1h0m0s min_retention_period=24h0m0s`)
	})

	t.Run("waits for a free slot when the maximum number of tasks runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			recorder := &sweepRecorder{respond: func(context.Context, int) ([]v2.ResultArtifact, error) {
				<-release
				return nil, nil
			}}
			limits := newFakeLimits("a", "b")
			limits.setRetention("a", true, 24*time.Hour)
			limits.setRetention("b", true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			var wg sync.WaitGroup
			wg.Go(func() { s.run(t.Context(), "a") })
			wg.Go(func() { s.run(t.Context(), "b") })
			synctest.Wait()
			require.Equal(t, 1, recorder.calls())

			close(release)
			wg.Wait()
			require.Equal(t, 2, recorder.calls())
		})
	})

	t.Run("stops a running task when the context is cancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			var taskErr error
			recorder := &sweepRecorder{respond: func(runCtx context.Context, _ int) ([]v2.ResultArtifact, error) {
				<-runCtx.Done()
				taskErr = runCtx.Err()
				return nil, taskErr
			}}
			limits := newFakeLimits("a", "b")
			limits.setRetention("a", true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			var wg sync.WaitGroup
			wg.Go(func() { s.run(ctx, "a") })
			synctest.Wait()
			cancel()
			wg.Wait()

			require.ErrorIs(t, taskErr, context.Canceled)
			require.Empty(t, s.slots, "the stopped task must free its slot")
		})
	})

	t.Run("returns without a task when the context ends while it waits for a slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			recorder := &sweepRecorder{respond: func(context.Context, int) ([]v2.ResultArtifact, error) {
				<-release
				return nil, nil
			}}
			limits := newFakeLimits("a", "b")
			limits.setRetention("a", true, 24*time.Hour)
			limits.setRetention("b", true, 24*time.Hour)
			s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, recorder.run)

			var wg sync.WaitGroup
			wg.Go(func() { s.run(t.Context(), "a") })
			synctest.Wait()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			s.run(ctx, "b")
			require.Equal(t, 1, recorder.calls())

			close(release)
			wg.Wait()
		})
	})
}

func TestRetentionScheduler_Discover(t *testing.T) {
	now := time.Date(2026, 11, 4, 13, 0, 0, 0, time.UTC)
	current := now.Truncate(metastore.MetastoreWindowSize)
	putToC := func(t *testing.T, bucket objstore.Bucket, tenant string, window time.Time) {
		t.Helper()
		path := metastore.IndexStoragePrefix + "/" + metastore.TableOfContentsPath(tenant, window)
		require.NoError(t, bucket.Upload(t.Context(), path, bytes.NewReader([]byte("toc"))))
	}

	t.Run("returns the tenants with compacted objects or a ToC in the current or the previous window", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), "objects/tenants/a/aa/compacted", bytes.NewReader([]byte("x"))))
		require.NoError(t, bucket.Upload(t.Context(), "index/v0/indexes/tenants/b/bb/compacted", bytes.NewReader([]byte("x"))))
		putToC(t, bucket, "c", current)
		putToC(t, bucket, "d", current.Add(-metastore.MetastoreWindowSize))
		putToC(t, bucket, "e", current.Add(-2*metastore.MetastoreWindowSize))
		s := newTestRetentionScheduler(1, bucket, newFakeLimits(), (&sweepRecorder{}).run)
		s.clock = func() time.Time { return now }

		tenants, err := s.discover(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{"a": {}, "b": {}, "c": {}, "d": {}}, tenants)
	})

	t.Run("returns an error when the listing of compacted tenants fails", func(t *testing.T) {
		bucket := errBucket{Bucket: objstore.NewInMemBucket()}
		s := newTestRetentionScheduler(1, bucket, newFakeLimits(), (&sweepRecorder{}).run)

		_, err := s.discover(t.Context())
		require.ErrorContains(t, err, "list tenants with compacted objects")
	})

	t.Run("returns an error when the listing of recent ToCs fails", func(t *testing.T) {
		s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), newFakeLimits(), (&sweepRecorder{}).run)
		s.indexBucket = errBucket{Bucket: objstore.NewInMemBucket()}
		s.clock = func() time.Time { return now }

		_, err := s.discover(t.Context())
		require.ErrorContains(t, err, "list ToCs for window")
	})
}

func TestRetentionScheduler_Enabled(t *testing.T) {
	limits := newFakeLimits("on", "no-period", "off")
	limits.setRetention("on", true, 24*time.Hour)
	limits.setRetention("no-period", true, 0)
	limits.setRetention("off", false, 24*time.Hour)
	limits.setRetention("no-compaction", true, 24*time.Hour)
	s := newTestRetentionScheduler(1, objstore.NewInMemBucket(), limits, (&sweepRecorder{}).run)

	t.Run("returns false for a tenant without compaction", func(t *testing.T) {
		require.False(t, s.enabled("no-compaction"))
	})

	t.Run("returns true for a tenant with the limit, compaction, and a positive retention period", func(t *testing.T) {
		require.True(t, s.enabled("on"))
	})

	t.Run("returns false for a tenant without a retention period", func(t *testing.T) {
		require.False(t, s.enabled("no-period"))
	})

	t.Run("returns false for a tenant without the limit", func(t *testing.T) {
		require.False(t, s.enabled("off"))
	})
}
