package config

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChunkStoreConfig_ValidateEarlyLineFilterRatio(t *testing.T) {
	for _, tc := range []struct {
		ratio float64
		valid bool
	}{
		{0, true},
		{0.5, true},
		{1, true},
		{-0.1, false},
		{1.5, false},
		{math.NaN(), false},
	} {
		cfg := ChunkStoreConfig{EarlyLineFilterRatio: tc.ratio}
		if tc.valid {
			require.NoError(t, cfg.Validate(), "ratio %v", tc.ratio)
		} else {
			require.ErrorContains(t, cfg.Validate(), "store.early-line-filter-ratio", "ratio %v", tc.ratio)
		}
	}
}

func TestChunkStoreConfig_EarlyLineFilterEnabled(t *testing.T) {
	// The analysis of the rollout computes the same buckets, so they must not change.
	for hostname, bucket := range map[string]float64{
		"querier-0":               2629,
		"querier-6c9f7d5b8-x2k4q": 2716,
		"ingester-zone-a-17":      7960,
	} {
		at := ChunkStoreConfig{EarlyLineFilterRatio: bucket / 10000}
		above := ChunkStoreConfig{EarlyLineFilterRatio: (bucket + 1) / 10000}
		require.False(t, at.EarlyLineFilterEnabled(hostname), hostname)
		require.True(t, above.EarlyLineFilterEnabled(hostname), hostname)
	}

	none, all := ChunkStoreConfig{}, ChunkStoreConfig{EarlyLineFilterRatio: 1}
	require.False(t, none.EarlyLineFilterEnabled("querier-0"))
	require.True(t, all.EarlyLineFilterEnabled("querier-0"))
}
