package compactor

import (
	"flag"
	"math"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// TestConfig_ValidateRejectsBadValues verifies that each new coordinator-loop
// knob is validated when Enabled is true. The pre-existing
// MaxRunningCompactionTasks and Scheduler.Endpoint validations are exercised
// in compactor_test.go.
func TestConfig_ValidateRejectsBadValues(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr error
	}{
		{"polling interval zero", func(c *Config) { c.PollingInterval = 0 }, errInvalidPollingInterval},
		{"polling interval negative", func(c *Config) { c.PollingInterval = -1 }, errInvalidPollingInterval},
		{"toc consolidate timeout zero", func(c *Config) { c.ToCConsolidateTimeout = 0 }, errInvalidToCConsolidateTimeout},
		{"max runs negative", func(c *Config) { c.MaxRunsPerTask = -1 }, errInvalidMaxRunsPerTask},
		{"lookback zero", func(c *Config) { c.Lookback = 0 }, errInvalidLookback},
		{"lookback below one window", func(c *Config) { c.Lookback = 11 * time.Hour }, errInvalidLookback},
		{"task retry min backoff zero", func(c *Config) { c.TaskRetryMinBackoff = 0 }, errInvalidTaskRetryMinBackoff},
		{"task retry max backoff below min", func(c *Config) { c.TaskRetryMinBackoff = time.Minute; c.TaskRetryMaxBackoff = time.Second }, errInvalidTaskRetryMaxBackoff},
		{"deletion sweep enabled with zero max concurrent sweeps", func(c *Config) { c.DeletionSweep.Enabled = true; c.DeletionSweep.MaxConcurrentSweeps = 0 }, errInvalidMaxConcurrentSweeps},
		{"retention enabled with zero max concurrent tasks", func(c *Config) { c.Retention.Enabled = true; c.Retention.MaxConcurrentTasks = 0 }, errInvalidMaxConcurrentRetentionTasks},
		{"rescan interval zero", func(c *Config) { c.RescanInterval = 0 }, errInvalidRescanInterval},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.RegisterFlags(flag.NewFlagSet("test", flag.ContinueOnError))
			cfg.Enabled = true                       // validation is gated on Enabled
			cfg.Scheduler.Endpoint = defaultEndpoint // satisfy existing scheduler-endpoint check
			tc.mutate(&cfg)
			err := cfg.Validate()
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestConfig_MaxRunsPerTaskValidation(t *testing.T) {
	base := func(maxRuns int) Config {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.ContinueOnError))
		cfg.Enabled = true
		cfg.Scheduler.Endpoint = defaultEndpoint
		cfg.MaxRunsPerTask = maxRuns
		return cfg
	}

	t.Run("rejects zero", func(t *testing.T) {
		cfg := base(0)
		require.ErrorIs(t, cfg.Validate(), errInvalidMaxRunsPerTask)
	})

	t.Run("rejects one because a lone run would trigger compaction forever", func(t *testing.T) {
		cfg := base(1)
		require.ErrorIs(t, cfg.Validate(), errInvalidMaxRunsPerTask)
	})

	t.Run("accepts two", func(t *testing.T) {
		cfg := base(2)
		require.NoError(t, cfg.Validate())
	})
}

func TestConfig_MaxLogKeySize(t *testing.T) {
	parse := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlagsWithPrefix("dataobj.compaction.", fs)
		require.NoError(t, fs.Parse(args))
		return cfg
	}

	t.Run("defaults to 100GiB", func(t *testing.T) {
		require.Equal(t, flagext.Bytes(100<<30), parse(t).MaxLogKeySize)
	})

	t.Run("parses zero to disable the check", func(t *testing.T) {
		require.Zero(t, parse(t, "--dataobj.compaction.max-log-key-size=0").MaxLogKeySize)
	})
}

func TestConfig_TaskSizes(t *testing.T) {
	parse := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlagsWithPrefix("dataobj.compaction.", fs)
		require.NoError(t, fs.Parse(args))
		return cfg
	}

	t.Run("defaults to no split of index and log tasks", func(t *testing.T) {
		cfg := parse(t)
		require.Zero(t, cfg.MaxIndexTaskSize)
		require.Zero(t, cfg.MaxLogTaskSize)
	})

	t.Run("parses the index and log task sizes separately", func(t *testing.T) {
		cfg := parse(t, "--dataobj.compaction.max-index-task-size=1GB", "--dataobj.compaction.max-log-task-size=2GB")
		require.Equal(t, flagext.Bytes(1<<30), cfg.MaxIndexTaskSize)
		require.Equal(t, flagext.Bytes(2<<30), cfg.MaxLogTaskSize)
	})
}

func TestConfig_DeletionSweepDryRun(t *testing.T) {
	parse := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlagsWithPrefix("dataobj.compaction.", fs)
		require.NoError(t, fs.Parse(args))
		return cfg
	}

	t.Run("defaults to a dry run", func(t *testing.T) {
		require.True(t, parse(t).DeletionSweep.DryRun)
	})

	t.Run("parses false to delete the deletion candidates", func(t *testing.T) {
		require.False(t, parse(t, "--dataobj.compaction.deletion-sweep.dry-run=false").DeletionSweep.DryRun)
	})
}

func TestConfig_RetentionDryRun(t *testing.T) {
	parse := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlagsWithPrefix("dataobj.compaction.", fs)
		require.NoError(t, fs.Parse(args))
		return cfg
	}

	t.Run("defaults to a dry run", func(t *testing.T) {
		require.True(t, parse(t).Retention.DryRun)
	})

	t.Run("parses false to delete the expired ToCs", func(t *testing.T) {
		require.False(t, parse(t, "--dataobj.compaction.retention.dry-run=false").Retention.DryRun)
	})
}

func TestConfig_TaskMaxRetriesValidation(t *testing.T) {
	base := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlagsWithPrefix("dataobj.compaction.", fs)
		require.NoError(t, fs.Parse(args))
		cfg.Enabled = true
		return cfg
	}

	t.Run("accepts zero", func(t *testing.T) {
		cfg := base(t, "--dataobj.compaction.task-max-retries=0")
		require.Equal(t, 0, cfg.TaskMaxRetries)
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects a negative value", func(t *testing.T) {
		cfg := base(t, "--dataobj.compaction.task-max-retries=-1")
		require.ErrorIs(t, cfg.Validate(), errInvalidTaskMaxRetries)
	})
}

func TestConfigLookbackWindows(t *testing.T) {
	window := metastore.MetastoreWindowSize

	t.Run("returns the lookback in whole windows", func(t *testing.T) {
		require.Equal(t, 1, (&Config{Lookback: window}).lookbackWindows())
		require.Equal(t, 60, (&Config{Lookback: 30 * 24 * time.Hour}).lookbackWindows())
	})

	t.Run("rounds a lookback that is not a whole number of windows up", func(t *testing.T) {
		require.Equal(t, 2, (&Config{Lookback: window + time.Hour}).lookbackWindows())
	})

	t.Run("returns the windows of the largest lookback without an overflow", func(t *testing.T) {
		require.Equal(t, int(math.MaxInt64/int64(window))+1, (&Config{Lookback: math.MaxInt64}).lookbackWindows())
	})
}
