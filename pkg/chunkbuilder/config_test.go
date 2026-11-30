package chunkbuilder

import (
	"flag"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
)

func TestConfig_RegisterFlags(t *testing.T) {
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

	require.False(t, cfg.Enabled)
	require.Empty(t, cfg.Topic)
	hostname, err := os.Hostname()
	require.NoError(t, err)
	require.Equal(t, hostname, cfg.InstanceID, "the hostname is the default instance ID, as for ingesters")
	require.Equal(t, DefaultConsumerGroup, cfg.ConsumerGroup)
	// The chunk and flush settings match the ingester defaults.
	require.Equal(t, 256<<10, cfg.BlockSize)
	require.Equal(t, 1572864, cfg.TargetChunkSize)
	require.Equal(t, "gzip", cfg.ChunkEncoding)
	require.Equal(t, 2*time.Hour, cfg.MaxChunkAge)
	require.Equal(t, 30*time.Minute, cfg.ChunkIdlePeriod)
	require.Equal(t, 30*time.Second, cfg.FlushCheckPeriod)
	require.Equal(t, 32, cfg.ConcurrentFlushes)
	require.Equal(t, 10*time.Second, cfg.FlushOpBackoff.MinBackoff)
	require.Equal(t, time.Minute, cfg.FlushOpBackoff.MaxBackoff)
	require.Equal(t, 10, cfg.FlushOpBackoff.MaxRetries)
	require.Equal(t, 10*time.Minute, cfg.FlushOpTimeout)
	// The partition ring settings match the ingester defaults.
	require.Equal(t, "memberlist", cfg.PartitionRing.KVStore.Store)
	require.Equal(t, 1, cfg.PartitionRing.MinOwnersCount)
	require.Equal(t, 10*time.Second, cfg.PartitionRing.MinOwnersDuration)
	require.Equal(t, 13*time.Hour, cfg.PartitionRing.DeleteInactivePartitionAfter)
	require.Equal(t, 30*time.Second, cfg.OwnedStreamsCheckInterval)
	require.Empty(t, cfg.ShutdownMarkerPath, "Loki defaults it to the path prefix")
	require.Equal(t, DefaultTSDBStagingPathPrefix, cfg.TSDBStagingPathPrefix)
	// Each checkpoint rotates the head, as often as the ingester rotates its.
	require.Equal(t, 15*time.Minute, cfg.CheckpointInterval)
	require.Equal(t, int64(4<<30), int64(cfg.CheckpointMaxConsumedBytes))
	require.Empty(t, cfg.CheckpointStore, "it is required, so no schema period change moves the checkpoints")
	require.Equal(t, DefaultCheckpointPathPrefix, cfg.CheckpointPathPrefix)
}

func TestConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(cfg *Config)
		err    string
	}{
		{
			name:   "valid with a topic and the defaults",
			modify: func(_ *Config) {},
		},
		{
			name:   "invalid without an instance ID",
			modify: func(cfg *Config) { cfg.InstanceID = "" },
			err:    "the instance ID is required",
		},
		{
			name:   "invalid without a topic",
			modify: func(cfg *Config) { cfg.Topic = "" },
			err:    "the topic is required",
		},
		{
			name:   "invalid without a consumer group",
			modify: func(cfg *Config) { cfg.ConsumerGroup = "" },
			err:    "the consumer group is required",
		},
		{
			name:   "invalid with a chunk block size of 0",
			modify: func(cfg *Config) { cfg.BlockSize = 0 },
			err:    "the chunk block size must be positive",
		},
		{
			name:   "invalid with a chunk target size of 0",
			modify: func(cfg *Config) { cfg.TargetChunkSize = 0 },
			err:    "the chunk target size must be positive",
		},
		{
			name:   "invalid with a max chunk age of 0",
			modify: func(cfg *Config) { cfg.MaxChunkAge = 0 },
			err:    "the max chunk age must be positive",
		},
		{
			name:   "invalid with a chunk idle period of 0",
			modify: func(cfg *Config) { cfg.ChunkIdlePeriod = 0 },
			err:    "the chunk idle period must be positive",
		},
		{
			name:   "invalid with a flush check period of 0",
			modify: func(cfg *Config) { cfg.FlushCheckPeriod = 0 },
			err:    "the flush check period must be at least 1ms",
		},
		{
			name:   "invalid with a flush check period too short for its jitter",
			modify: func(cfg *Config) { cfg.FlushCheckPeriod = time.Nanosecond },
			err:    "the flush check period must be at least 1ms",
		},
		{
			name:   "valid with the shortest flush check period",
			modify: func(cfg *Config) { cfg.FlushCheckPeriod = time.Millisecond },
		},
		{
			name:   "invalid without concurrent flushes",
			modify: func(cfg *Config) { cfg.ConcurrentFlushes = 0 },
			err:    "the concurrent flushes must be positive",
		},
		{
			name:   "invalid with a flush op backoff period of 0",
			modify: func(cfg *Config) { cfg.FlushOpBackoff.MinBackoff = 0 },
			err:    "the flush op backoff periods must be positive",
		},
		{
			name:   "invalid with a flush op backoff min period above its max period",
			modify: func(cfg *Config) { cfg.FlushOpBackoff.MinBackoff = 2 * cfg.FlushOpBackoff.MaxBackoff },
			err:    "the flush op backoff min period must not exceed its max period",
		},
		{
			name:   "invalid without flush op retries",
			modify: func(cfg *Config) { cfg.FlushOpBackoff.MaxRetries = 0 },
			err:    "the flush op backoff retries must be positive",
		},
		{
			name:   "invalid with a flush op timeout of 0",
			modify: func(cfg *Config) { cfg.FlushOpTimeout = 0 },
			err:    "the flush op timeout must be positive",
		},
		{
			name:   "invalid with an unknown chunk encoding",
			modify: func(cfg *Config) { cfg.ChunkEncoding = "nope" },
			err:    "invalid chunk encoding: invalid encoding: nope, supported: " + compression.SupportedCodecs(),
		},
		{
			name:   "invalid with more than one partition owner to wait for",
			modify: func(cfg *Config) { cfg.PartitionRing.MinOwnersCount = 2 },
			err:    "the partition ring min partition owners count must be 1, since a partition has exactly one chunk-builder, not 2",
		},
		{
			name:   "invalid with no partition owner to wait for",
			modify: func(cfg *Config) { cfg.PartitionRing.MinOwnersCount = 0 },
			err:    "the partition ring min partition owners count must be 1, since a partition has exactly one chunk-builder, not 0",
		},
		{
			name:   "invalid with an owned streams check interval of 0",
			modify: func(cfg *Config) { cfg.OwnedStreamsCheckInterval = 0 },
			err:    "the owned streams check interval must be positive",
		},
		{
			name:   "valid with a checkpoint interval of 1s",
			modify: func(cfg *Config) { cfg.CheckpointInterval = time.Second },
		},
		{
			name:   "invalid with a checkpoint interval below 1s",
			modify: func(cfg *Config) { cfg.CheckpointInterval = time.Second - time.Millisecond },
			err:    "the checkpoint interval must be at least 1s",
		},
		{
			name:   "valid without a consumed bytes cap",
			modify: func(cfg *Config) { cfg.CheckpointMaxConsumedBytes = 0 },
		},
		{
			name:   "invalid without a checkpoint store",
			modify: func(cfg *Config) { cfg.CheckpointStore = "" },
			err:    "the checkpoint store is required",
		},
		{
			name:   "invalid without a checkpoint path prefix",
			modify: func(cfg *Config) { cfg.CheckpointPathPrefix = "" },
			err:    "invalid checkpoint path prefix: prefix must be set",
		},
		{
			name:   "invalid with a checkpoint path prefix below the TSDB staging path prefix",
			modify: func(cfg *Config) { cfg.CheckpointPathPrefix = DefaultTSDBStagingPathPrefix + "checkpoints/" },
			err:    "the checkpoint path prefix chunk-builder-staging/checkpoints/ overlaps the TSDB staging path prefix chunk-builder-staging/",
		},
		{
			name:   "invalid with a checkpoint path prefix that holds the TSDB staging path prefix",
			modify: func(cfg *Config) { cfg.TSDBStagingPathPrefix = DefaultCheckpointPathPrefix + "staging/" },
			err:    "the checkpoint path prefix chunk-builder-checkpoints/ overlaps the TSDB staging path prefix chunk-builder-checkpoints/staging/",
		},
		{
			name:   "invalid without a TSDB staging path prefix",
			modify: func(cfg *Config) { cfg.TSDBStagingPathPrefix = "" },
			err:    "invalid TSDB staging path prefix: prefix must be set",
		},
		{
			name:   "invalid with a TSDB staging path prefix without a trailing slash",
			modify: func(cfg *Config) { cfg.TSDBStagingPathPrefix = "staging" },
			err:    "invalid TSDB staging path prefix: prefix should end with a path separator i.e '/'",
		},
		{
			name:   "invalid with a TSDB staging path prefix that starts with a slash",
			modify: func(cfg *Config) { cfg.TSDBStagingPathPrefix = "/staging/" },
			err:    "invalid TSDB staging path prefix: prefix should never start with a path separator i.e '/'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
			cfg.Enabled = true
			cfg.Topic = "replay"
			cfg.CheckpointStore = "filesystem"
			tc.modify(&cfg)

			err := cfg.Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.err)
		})
	}
}
