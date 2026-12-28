package compactor

import (
	"flag"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
)

func TestConfig_IsDeletionEnabled(t *testing.T) {
	tests := []struct {
		name             string
		retentionEnabled bool
		deletionEnabled  bool
		want             bool
	}{
		{name: "both disabled", retentionEnabled: false, deletionEnabled: false, want: false},
		{name: "retention only", retentionEnabled: true, deletionEnabled: false, want: true},
		{name: "deletion only", retentionEnabled: false, deletionEnabled: true, want: true},
		{name: "both enabled", retentionEnabled: true, deletionEnabled: true, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				RetentionEnabled: tc.retentionEnabled,
				DeletionEnabled:  tc.deletionEnabled,
			}
			require.Equal(t, tc.want, cfg.IsDeletionEnabled())
		})
	}
}

func TestConfig_ValidateDeletionWithoutRetention(t *testing.T) {
	t.Run("flag registration defaults to false and parses true", func(t *testing.T) {
		var cfg Config
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		cfg.RegisterFlags(fs)
		require.False(t, cfg.DeletionEnabled)

		require.NoError(t, fs.Parse([]string{"-compactor.deletion-enabled=true"}))
		require.True(t, cfg.DeletionEnabled)
	})

	t.Run("deletion_enabled requires delete_request_store", func(t *testing.T) {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.DeletionEnabled = true
		cfg.DeleteRequestStore = ""

		err := cfg.Validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete-request-store")
	})

	t.Run("deletion_enabled validates prefix and sets ApplyRetentionInterval", func(t *testing.T) {
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.DeletionEnabled = true
		cfg.DeleteRequestStore = "filesystem"
		cfg.CompactionInterval = 10 * time.Minute
		cfg.ApplyRetentionInterval = 0
		cfg.DeletionMarkerObjectStorePrefix = "markers/"

		require.NoError(t, cfg.Validate())
		require.Equal(t, 15*time.Minute, cfg.ApplyRetentionInterval)

		cfg.DeletionMarkerObjectStorePrefix = "markers"
		require.Error(t, cfg.Validate())
	})
}
