package compactor

import (
	"context"
	"errors"
	"flag"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/services"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// fakeLimits reports the per-tenant compaction gates, maximum log run size,
// retention period, and old sample limits. Use setEnabled, setSweep,
// setRetention, setRejectOldSamples and setMaxLogsRunUncompressedBytes to
// adjust a tenant at runtime. By default, a tenant rejects old samples with a
// maximum age of 0.
type fakeLimits struct {
	mu                          sync.Mutex
	enabled                     map[string]bool
	sweep                       map[string]bool
	retention                   map[string]bool
	retentionPeriod             map[string]time.Duration
	acceptsAnyAge               map[string]bool
	rejectOldSamplesMaxAge      map[string]time.Duration
	maxLogsRunUncompressedBytes map[string]uint64
}

// newFakeLimits returns limits that enable compaction for enabledTenants only.
func newFakeLimits(enabledTenants ...string) *fakeLimits {
	enabled := make(map[string]bool, len(enabledTenants))
	for _, t := range enabledTenants {
		enabled[t] = true
	}
	return &fakeLimits{
		enabled:                     enabled,
		sweep:                       map[string]bool{},
		retention:                   map[string]bool{},
		retentionPeriod:             map[string]time.Duration{},
		acceptsAnyAge:               map[string]bool{},
		rejectOldSamplesMaxAge:      map[string]time.Duration{},
		maxLogsRunUncompressedBytes: map[string]uint64{},
	}
}

func (f *fakeLimits) MaxLogsRunSizeUncompressedBytes(userID string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxLogsRunUncompressedBytes[userID]
}

func (f *fakeLimits) setMaxLogsRunUncompressedBytes(userID string, size uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.maxLogsRunUncompressedBytes[userID] = size
}

func (f *fakeLimits) DeletionSweepEnabled(userID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sweep[userID]
}

func (f *fakeLimits) setSweep(userID string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweep[userID] = on
}

func (f *fakeLimits) DataObjRetentionEnabled(userID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retention[userID]
}

func (f *fakeLimits) RetentionPeriod(userID string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retentionPeriod[userID]
}

// setRetention sets the retention gate and the retention period of userID.
func (f *fakeLimits) setRetention(userID string, on bool, period time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retention[userID] = on
	f.retentionPeriod[userID] = period
}

func (f *fakeLimits) RejectOldSamples(userID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.acceptsAnyAge[userID]
}

func (f *fakeLimits) RejectOldSamplesMaxAge(userID string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rejectOldSamplesMaxAge[userID]
}

// setRejectOldSamples sets whether userID rejects old samples, and the
// maximum age of the samples that it accepts.
func (f *fakeLimits) setRejectOldSamples(userID string, on bool, maxAge time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acceptsAnyAge[userID] = !on
	f.rejectOldSamplesMaxAge[userID] = maxAge
}

func (f *fakeLimits) CompactionEnabled(userID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled[userID]
}

func (f *fakeLimits) setEnabled(userID string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enabled[userID] = on
}

// TestPlanner_BootShutdown boots the scaffold with an in-process-only
// scheduler (empty AdvertiseAddr), waits for it to reach Running, then
// stops it. It must transition cleanly with no error.
func TestPlanner_BootShutdown(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Scheduler: SchedulerConfig{
			Endpoint: defaultEndpoint,
			// AdvertiseAddr left empty -> scheduler runs in-process only.
		},
		PollingInterval:           defaultPollingInterval,
		MaxRunsPerTask:            defaultMaxRunsPerTask,
		ToCConsolidateTimeout:     defaultToCConsolidateTimeout,
		MaxRunningCompactionTasks: defaultMaxRunningCompactionTasks,
	}

	bucket := objstore.NewInMemBucket()
	tocWriter := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	c, err := New(PlannerParams{
		Config:          cfg,
		IndexBucket:     bucket,
		MetastoreWriter: tocWriter,
		Limits:          newFakeLimits(),
		Logger:          log.NewNopLogger(),
	})
	require.NoError(t, err)
	require.NotNil(t, c.Scheduler(), "scheduler must be constructed")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, services.StartAndAwaitRunning(ctx, c))
	require.Equal(t, services.Running, c.State())

	require.NoError(t, services.StopAndAwaitTerminated(ctx, c))
	require.Equal(t, services.Terminated, c.State())
}

// TestConfig_Validate_DisabledIsNoop captures the default-behaviour
// invariant: a Config with Enabled=false validates regardless of any
// other fields (including ones that would be invalid when enabled).
func TestConfig_Validate_DisabledIsNoop(t *testing.T) {
	cfg := Config{
		Enabled:                   false,
		MaxRunningCompactionTasks: -1, // would fail when enabled
	}
	require.NoError(t, cfg.Validate())
}

func TestConfig_Validate_DisabledCompaction(t *testing.T) {
	t.Run("returns an error when the deletion sweep is enabled while compaction is disabled", func(t *testing.T) {
		cfg := Config{Enabled: false, DeletionSweep: DeletionSweepConfig{Enabled: true, MaxConcurrentSweeps: 1}}
		require.ErrorIs(t, cfg.Validate(), errDeletionSweepRequiresCompaction)
	})

	t.Run("returns an error when the retention task is enabled while compaction is disabled", func(t *testing.T) {
		cfg := Config{Enabled: false, Retention: RetentionConfig{Enabled: true, MaxConcurrentTasks: 1}}
		require.ErrorIs(t, cfg.Validate(), errRetentionRequiresCompaction)
	})

	t.Run("accepts the retention task when compaction is enabled", func(t *testing.T) {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.Enabled = true
		cfg.Retention.Enabled = true
		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the deletion sweep when compaction is enabled", func(t *testing.T) {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.Enabled = true
		cfg.DeletionSweep.Enabled = true
		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the deletion sweep without dry run when compaction is enabled", func(t *testing.T) {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.Enabled = true
		cfg.DeletionSweep.Enabled = true
		cfg.DeletionSweep.DryRun = false
		require.NoError(t, cfg.Validate())
	})
}

// TestConfig_Validate_EnabledRejectsBadValues captures the validation
// surface that gets exercised when the operator turns the compaction
// planner on.
func TestConfig_Validate_EnabledRejectsBadValues(t *testing.T) {
	t.Run("negative max_running_compaction_tasks", func(t *testing.T) {
		cfg := Config{
			Enabled:                   true,
			MaxRunningCompactionTasks: -1,
			Scheduler:                 SchedulerConfig{Endpoint: defaultEndpoint},
		}
		err := cfg.Validate()
		require.Error(t, err)
		require.ErrorIs(t, err, errInvalidMaxRunningCompactionTasks)
	})

	t.Run("empty scheduler endpoint", func(t *testing.T) {
		cfg := Config{
			Enabled:   true,
			Scheduler: SchedulerConfig{Endpoint: ""},
		}
		err := cfg.Validate()
		require.Error(t, err)
		require.True(t, errors.Is(err, errEmptySchedulerEndpoint))
	})

	t.Run("happy path", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		cfg.Enabled = true
		require.NoError(t, cfg.Validate())
	})
}

// TestNew_InvalidAdvertiseAddr exercises the constructor error path
// when an unparseable advertise address is supplied. Pins the error
// wrapping in resolveAdvertiseAddr.
func TestNew_InvalidAdvertiseAddr(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Scheduler: SchedulerConfig{
			AdvertiseAddr: "not-a-valid-host:port:::",
			Endpoint:      defaultEndpoint,
		},
	}
	bucket := objstore.NewInMemBucket()
	tocWriter := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	_, err := New(PlannerParams{
		Config:          cfg,
		IndexBucket:     bucket,
		MetastoreWriter: tocWriter,
		Limits:          newFakeLimits(),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "resolve advertise address",
		"error must mention the resolution step for operator clarity, got: %v", err)
}

// TestNew_NilLimitsErrors verifies that New returns an error when Limits is nil.
func TestNew_NilLimitsErrors(t *testing.T) {
	bucket := objstore.NewInMemBucket()
	tocWriter := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	_, err := New(PlannerParams{
		Config:          Config{Enabled: true, Scheduler: SchedulerConfig{Endpoint: defaultEndpoint}},
		IndexBucket:     bucket,
		MetastoreWriter: tocWriter,
		// Limits intentionally nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "limits is required")
}

func TestNew_DeletionSweep(t *testing.T) {
	newParams := func(dataBucket objstore.BucketReader) PlannerParams {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.Enabled = true
		cfg.DeletionSweep.Enabled = true
		bucket := objstore.NewInMemBucket()
		return PlannerParams{
			Config:          cfg,
			IndexBucket:     bucket,
			DataBucket:      dataBucket,
			MetastoreWriter: metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil)),
			Limits:          newFakeLimits(),
			Logger:          log.NewNopLogger(),
		}
	}

	t.Run("returns an error when the deletion sweep is enabled without a data bucket", func(t *testing.T) {
		_, err := New(newParams(nil))
		require.ErrorContains(t, err, "data bucket is required")
	})

	t.Run("starts and stops cleanly with the deletion sweep enabled", func(t *testing.T) {
		c, err := New(newParams(objstore.NewInMemBucket()))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, services.StartAndAwaitRunning(ctx, c))
		require.NoError(t, services.StopAndAwaitTerminated(ctx, c))
		require.Equal(t, services.Terminated, c.State())
	})
}

func TestNew_Retention(t *testing.T) {
	newParams := func(dataBucket objstore.BucketReader) PlannerParams {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.Enabled = true
		cfg.Retention.Enabled = true
		bucket := objstore.NewInMemBucket()
		return PlannerParams{
			Config:          cfg,
			IndexBucket:     bucket,
			DataBucket:      dataBucket,
			MetastoreWriter: metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil)),
			Limits:          newFakeLimits(),
			Logger:          log.NewNopLogger(),
		}
	}

	t.Run("returns an error when the retention task is enabled without a data bucket", func(t *testing.T) {
		_, err := New(newParams(nil))
		require.ErrorContains(t, err, "data bucket is required when the retention task is enabled")
	})

	t.Run("starts and stops cleanly with the retention task enabled", func(t *testing.T) {
		c, err := New(newParams(objstore.NewInMemBucket()))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, services.StartAndAwaitRunning(ctx, c))
		require.NoError(t, services.StopAndAwaitTerminated(ctx, c))
		require.Equal(t, services.Terminated, c.State())
	})
}
