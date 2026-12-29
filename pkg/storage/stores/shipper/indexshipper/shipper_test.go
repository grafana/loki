package indexshipper

import (
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
)

func TestConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:   "defaults",
			mutate: func(*Config) {},
		},
		{
			name:    "index gateway client is validated",
			mutate:  func(cfg *Config) { cfg.IndexGatewayClientConfig.MaxRetries = -2 },
			wantErr: "shipper.index-gateway-client: index gateway client max-retries",
		},
		{
			name:    "series workers must be positive",
			mutate:  func(cfg *Config) { cfg.StreamingIndexSeriesReadWorkers = 0 },
			wantErr: "shipper.streaming-index-series-read-workers must be at least 1",
		},
		{
			name:    "resync interval must be positive when reading the index",
			mutate:  func(cfg *Config) { cfg.ResyncInterval = 0 },
			wantErr: "shipper.resync-interval must be greater than zero",
		},
		{
			name:    "resync interval must not be negative",
			mutate:  func(cfg *Config) { cfg.ResyncInterval = -time.Minute },
			wantErr: "shipper.resync-interval must be greater than zero",
		},
		{
			name: "resync interval is not used in write-only mode",
			mutate: func(cfg *Config) {
				cfg.Mode = ModeWriteOnly
				cfg.ResyncInterval = 0
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{}
			flagext.DefaultValues(&cfg)
			tc.mutate(&cfg)

			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestConfig_SeriesReadWorkerSlots(t *testing.T) {
	var cfg Config
	flagext.DefaultValues(&cfg)
	require.Equal(t, 1, cfg.StreamingIndexSeriesReadWorkers)

	cfg.IndexReaderMode = IndexReaderModeStream
	cfg.InitSeriesReadWorkerSlots()
	require.Nil(t, cfg.SeriesReadWorkerSlots)

	cfg.StreamingIndexSeriesReadWorkers = 3
	cfg.InitSeriesReadWorkerSlots()
	require.False(t, cfg.SeriesReadWorkerSlots.TryAcquire(3))
	require.True(t, cfg.SeriesReadWorkerSlots.TryAcquire(2))
	cfg.SeriesReadWorkerSlots.Release(2)
	period, _ := cfg.ForPeriod(config.PeriodConfig{})
	period.InitSeriesReadWorkerSlots()
	require.Same(t, cfg.SeriesReadWorkerSlots, period.SeriesReadWorkerSlots)
}

func TestConfig_ForPeriod(t *testing.T) {
	unsharded := config.PeriodConfig{IndexTables: config.IndexPeriodicTableConfig{PathPrefix: "index/"}}
	sharded := config.PeriodConfig{IndexTables: config.IndexPeriodicTableConfig{PathPrefix: "index/", ShardedPathPrefix: "index_sharded/"}}
	filterTenants := func(_ string, tenants []string) ([]string, error) { return tenants, nil }
	filterFiles := func(_, _ string, files []storage.IndexFile) ([]storage.IndexFile, error) { return files, nil }

	t.Run("without per-index ownership every period reads path_prefix", func(t *testing.T) {
		for _, p := range []config.PeriodConfig{unsharded, sharded} {
			cfg, prefix := Config{}.ForPeriod(p)
			require.Equal(t, "index/", prefix)
			require.False(t, cfg.PerIndexOwnership)
		}
	})

	owning := Config{
		PerIndexOwnership:         true,
		SkipInitialQueryReadiness: true,
		DropFilter:                filterTenants,
		FileFilter:                filterFiles,
	}

	t.Run("with per-index ownership a sharded period reads the sharded copy with the filters", func(t *testing.T) {
		cfg, prefix := owning.ForPeriod(sharded)
		require.Equal(t, "index_sharded/", prefix)
		require.True(t, cfg.PerIndexOwnership)
		require.True(t, cfg.SkipInitialQueryReadiness)
		require.NotNil(t, cfg.DropFilter)
		require.NotNil(t, cfg.FileFilter)
	})

	t.Run("with per-index ownership another period reads path_prefix without the filters", func(t *testing.T) {
		cfg, prefix := owning.ForPeriod(unsharded)
		require.Equal(t, "index/", prefix)
		require.False(t, cfg.PerIndexOwnership)
		require.False(t, cfg.SkipInitialQueryReadiness)
		require.Nil(t, cfg.DropFilter)
		require.Nil(t, cfg.FileFilter)
	})
}
