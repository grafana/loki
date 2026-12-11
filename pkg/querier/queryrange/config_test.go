package queryrange

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	valid "github.com/grafana/loki/v3/pkg/validation"
)

func TestConfig_Validate(t *testing.T) {
	newValidConfig := func(t *testing.T) Config {
		t.Helper()

		var cfg Config
		flagext.DefaultValues(&cfg)
		// The default config caches index stats. That cache needs a backend, and these tests set none.
		cfg.CacheIndexStatsResults = false
		require.NoError(t, cfg.Validate())
		return cfg
	}

	t.Run("accepts an over-read factor of 1", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = 1

		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the largest over-read factor", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = valid.MaxShardFactor

		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the smallest positive minimum split interval", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMinSplitInterval = time.Nanosecond

		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the largest minimum split interval", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMinSplitInterval = math.MaxInt64

		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts the default planner settings with the planner enabled", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjPlanner.Enabled = true

		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts a planner setting of 0 while the planner is disabled", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjPlanner.MaxRounds = 0

		require.NoError(t, cfg.Validate())
	})

	for _, tc := range []struct {
		name   string
		modify func(*DataObjPlannerConfig)
	}{
		{name: "rejects entries_per_shard of 0 while the planner is enabled", modify: func(c *DataObjPlannerConfig) { c.EntriesPerShard = 0 }},
		{name: "rejects a negative entries_per_shard while the planner is enabled", modify: func(c *DataObjPlannerConfig) { c.EntriesPerShard = -1 }},
		{name: "rejects bytes_per_shard of 0 while the planner is enabled", modify: func(c *DataObjPlannerConfig) { c.BytesPerShard = 0 }},
		{name: "rejects max_rounds of 0 while the planner is enabled", modify: func(c *DataObjPlannerConfig) { c.MaxRounds = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newValidConfig(t)
			cfg.DataObjPlanner.Enabled = true
			tc.modify(&cfg.DataObjPlanner)

			require.ErrorContains(t, cfg.Validate(), "invalid dataobj_planner config")
		})
	}

	t.Run("rejects an over-read factor of 0", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = 0

		require.EqualError(t, cfg.Validate(), "invalid dataobj_max_over_read_factor: 0 is not a power of two from 1 to 256")
	})

	t.Run("rejects a negative over-read factor", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = math.MinInt

		require.EqualError(t, cfg.Validate(), fmt.Sprintf("invalid dataobj_max_over_read_factor: %d is not a power of two from 1 to 256", math.MinInt))
	})

	t.Run("rejects an over-read factor that is not a power of two", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = 3

		require.EqualError(t, cfg.Validate(), "invalid dataobj_max_over_read_factor: 3 is not a power of two from 1 to 256")
	})

	t.Run("rejects an even over-read factor that is not a power of two", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = 6

		require.EqualError(t, cfg.Validate(), "invalid dataobj_max_over_read_factor: 6 is not a power of two from 1 to 256")
	})

	t.Run("rejects an over-read factor above the largest shard factor", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMaxOverReadFactor = valid.MaxShardFactor * 2

		require.EqualError(t, cfg.Validate(), "invalid dataobj_max_over_read_factor: 512 is not a power of two from 1 to 256")
	})

	t.Run("rejects a minimum split interval of 0", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMinSplitInterval = 0

		require.EqualError(t, cfg.Validate(), "invalid dataobj_min_split_interval: 0s is not greater than 0")
	})

	t.Run("rejects a negative minimum split interval", func(t *testing.T) {
		cfg := newValidConfig(t)
		cfg.DataObjMinSplitInterval = -time.Hour

		require.EqualError(t, cfg.Validate(), "invalid dataobj_min_split_interval: -1h0m0s is not greater than 0")
	})
}
