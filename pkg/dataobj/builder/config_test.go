package builder

import (
	"flag"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfig_RegisterFlags(t *testing.T) {
	var cfg Config
	f := flag.NewFlagSet("test", flag.PanicOnError)
	cfg.RegisterFlags(f)
	cfg.Topic = "test"
	require.NoError(t, cfg.Validate())

	require.Equal(t, 1, cfg.FlushConcurrency)
	require.Equal(t, 2, cfg.SortParallelism)
	require.Equal(t, time.Minute, cfg.DroppedRecordsCommitInterval)

	require.Equal(t, 1<<20, int(cfg.LogsobjBuilder.TargetPageSize))
	require.Equal(t, 8, cfg.LogsobjBuilder.EstimatedCompressionRatio)
	require.Equal(t, "8", f.Lookup("dataobj.builder.logsobj-builder.estimated-compression-ratio").DefValue)

	require.Equal(t, 128<<10, int(cfg.IndexobjBuilder.TargetPageSize))
	require.Equal(t, 1, cfg.IndexobjBuilder.EstimatedCompressionRatio)
	require.Equal(t, "1", f.Lookup("dataobj.builder.indexobj-builder.estimated-compression-ratio").DefValue)

	require.NoError(t, f.Parse([]string{"-dataobj.builder.indexobj-builder.estimated-compression-ratio=4"}))
	require.Equal(t, 4, cfg.IndexobjBuilder.EstimatedCompressionRatio)
}

func TestConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name             string
		flushConcurrency int
		wantErr          string
	}{
		{name: "accepts a flush concurrency of 1", flushConcurrency: 1},
		{name: "accepts a flush concurrency above 1", flushConcurrency: 4},
		{name: "rejects a flush concurrency of 0", flushConcurrency: 0, wantErr: "flush concurrency must be at least 1"},
		{name: "rejects a negative flush concurrency", flushConcurrency: -1, wantErr: "flush concurrency must be at least 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
			cfg.Topic = "test"
			cfg.FlushConcurrency = tc.flushConcurrency

			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}

	newConfig := func(t *testing.T, args ...string) Config {
		t.Helper()
		var cfg Config
		f := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(f)
		require.NoError(t, f.Parse(append([]string{"-dataobj.builder.topic=test"}, args...)))
		return cfg
	}

	t.Run("accepts the default required replicas refresh interval", func(t *testing.T) {
		cfg := newConfig(t)
		require.NoError(t, cfg.Validate())
		require.Equal(t, 30*time.Second, cfg.RequiredReplicasRefreshInterval)
	})

	t.Run("accepts a dropped records commit interval of 0 and above, read from the flag", func(t *testing.T) {
		for _, interval := range []string{"0", "5m"} {
			cfg := newConfig(t, "-dataobj.builder.dropped-records-commit-interval="+interval)
			require.NoError(t, cfg.Validate())
			want, err := time.ParseDuration(interval)
			require.NoError(t, err)
			require.Equal(t, want, cfg.DroppedRecordsCommitInterval)
		}
	})

	t.Run("rejects a negative dropped records commit interval", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.dropped-records-commit-interval=-1s")
		require.EqualError(t, cfg.Validate(), "dropped records commit interval must not be negative")
	})

	t.Run("rejects a zero required replicas refresh interval", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.required-replicas-refresh-interval=0s")
		require.Error(t, cfg.Validate())
	})

	t.Run("accepts a sort parallelism of 1 and above, read from the flag", func(t *testing.T) {
		for _, parallelism := range []int{1, 4} {
			cfg := newConfig(t, "-dataobj.builder.sort-parallelism="+strconv.Itoa(parallelism))
			require.NoError(t, cfg.Validate())
			require.Equal(t, parallelism, cfg.SortParallelism)
		}
	})

	t.Run("rejects a sort parallelism of 0", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.sort-parallelism=0")
		require.EqualError(t, cfg.Validate(), "sort parallelism must be at least 1")
	})

	t.Run("rejects a negative sort parallelism", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.sort-parallelism=-1")
		require.EqualError(t, cfg.Validate(), "sort parallelism must be at least 1")
	})
	t.Run("turns the backfill off by default", func(t *testing.T) {
		cfg := newConfig(t)
		require.NoError(t, cfg.Validate())
		require.False(t, cfg.BackfillEnabled())
		require.Equal(t, int64(-1), cfg.BackfillStartOffset)
		require.Equal(t, int64(-1), cfg.BackfillEndOffset)
	})

	t.Run("accepts a backfill range read from the flags", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.partition-id=7", "-dataobj.builder.backfill-start-offset=10", "-dataobj.builder.backfill-end-offset=20", "-dataobj.builder.backfill-skip-tenants=a,b")
		require.NoError(t, cfg.Validate())
		require.True(t, cfg.BackfillEnabled())
		require.Equal(t, int64(10), cfg.BackfillStartOffset)
		require.Equal(t, int64(20), cfg.BackfillEndOffset)
		require.Equal(t, []string{"a", "b"}, []string(cfg.BackfillSkipTenants))
	})

	t.Run("accepts a backfill range of one offset", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.partition-id=7", "-dataobj.builder.backfill-start-offset=15", "-dataobj.builder.backfill-end-offset=15")
		require.NoError(t, cfg.Validate())
		require.True(t, cfg.BackfillEnabled())
	})

	t.Run("rejects a backfill with only a start offset", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.backfill-start-offset=10")
		require.EqualError(t, cfg.Validate(), "backfill start offset and end offset must be set together")
	})

	t.Run("rejects a backfill with only an end offset", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.backfill-end-offset=20")
		require.EqualError(t, cfg.Validate(), "backfill start offset and end offset must be set together")
	})

	t.Run("rejects a backfill without a partition id", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.backfill-start-offset=10", "-dataobj.builder.backfill-end-offset=20")
		require.EqualError(t, cfg.Validate(), "a backfill needs the partition to read, so set the partition id")
	})

	t.Run("turns the backfill off when both offsets are negative", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.backfill-start-offset=-5", "-dataobj.builder.backfill-end-offset=-3")
		require.NoError(t, cfg.Validate())
		require.False(t, cfg.BackfillEnabled())
	})

	t.Run("rejects a backfill range that ends before it starts", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.partition-id=7", "-dataobj.builder.backfill-start-offset=20", "-dataobj.builder.backfill-end-offset=10")
		require.EqualError(t, cfg.Validate(), "backfill start offset 20 is after end offset 10")
	})

	t.Run("rejects skipped tenants without a backfill range", func(t *testing.T) {
		cfg := newConfig(t, "-dataobj.builder.backfill-skip-tenants=a")
		require.EqualError(t, cfg.Validate(), "backfill skip tenants needs a backfill start and end offset")
	})
}
