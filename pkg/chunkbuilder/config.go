package chunkbuilder

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	"github.com/grafana/loki/v3/pkg/storage/config"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// DefaultConsumerGroup is the default Kafka consumer group of the
// chunk-builders. Each chunk-builder commits only the offset of its own
// partition to it.
const DefaultConsumerGroup = "chunk-builder"

// DefaultTSDBStagingPathPrefix is the default object storage prefix of the
// staged TSDB files.
const DefaultTSDBStagingPathPrefix = "chunk-builder-staging/"

// minFlushCheckPeriod is the shortest flush check period.
const minFlushCheckPeriod = time.Millisecond

// minTSDBRotationPeriod is the shortest TSDB rotation period. File names hold
// the start of their head in seconds.
const minTSDBRotationPeriod = time.Second

// Config configures the chunk-builder.
type Config struct {
	// Enabled turns on the chunk-builder target. The target fails to start
	// without it.
	Enabled bool `yaml:"enabled"`

	// Topic is the Kafka topic that the chunk-builder consumes. It is a
	// separate setting from the Kafka topic of the ingesters, so the
	// chunk-builders can consume a topic that the ingesters never read.
	Topic string `yaml:"topic"`

	// InstanceID identifies the chunk-builder in the partition ring. Its
	// ordinal suffix is the partition that it consumes, as the lifecycler ID
	// of a partition ingester.
	InstanceID string `yaml:"instance_id" doc:"default=<hostname>"`

	// ConsumerGroup is the Kafka consumer group that the chunk-builder resumes
	// from.
	ConsumerGroup string `yaml:"consumer_group"`

	// BlockSize is the uncompressed size of a block of a chunk. It matches
	// -ingester.chunks-block-size.
	BlockSize int `yaml:"chunk_block_size"`

	// TargetChunkSize is the compressed size at which a chunk is full. It
	// matches -ingester.chunk-target-size.
	TargetChunkSize int `yaml:"chunk_target_size"`

	// ChunkEncoding is the compression of chunks. It matches
	// -ingester.chunk-encoding.
	ChunkEncoding string `yaml:"chunk_encoding"`

	// MaxChunkAge is the longest span of data time that a chunk can hold.
	// Entries older than the newest entry of their stream minus half of it are
	// late, as in ingesters.
	MaxChunkAge time.Duration `yaml:"max_chunk_age"`

	// ChunkIdlePeriod is how long a chunk can go without an append before the
	// sweep finalizes it, as -ingester.chunks-idle-period. Its default is
	// shorter than the ingester's: replays send a stream's entries much faster
	// than it logged them, so a stream that goes quiet has usually ended.
	ChunkIdlePeriod time.Duration `yaml:"chunk_idle_period"`

	// FlushCheckPeriod is how often the sweep looks for idle chunks and for
	// finalized chunks to flush again. It matches -ingester.flush-check-period.
	FlushCheckPeriod time.Duration `yaml:"flush_check_period"`

	// ConcurrentFlushes is the number of flush queues, each with one worker
	// that uploads finalized chunks. It matches -ingester.concurrent-flushes.
	ConcurrentFlushes int `yaml:"concurrent_flushes"`

	// FlushOpBackoff is the backoff of a flush that fails. It matches
	// -ingester.flush-op-backoff-*.
	FlushOpBackoff backoff.Config `yaml:"flush_op_backoff"`

	// FlushOpTimeout is the timeout of one attempt to flush the finalized
	// chunks of a stream, and of the build and upload of each staged TSDB
	// file. It matches -ingester.flush-op-timeout.
	FlushOpTimeout time.Duration `yaml:"flush_op_timeout"`

	// PartitionRing is the partition ring that the chunk-builders register
	// their partitions in, as partition ingesters do in theirs. It has its own
	// key, PartitionRingKey.
	PartitionRing partitionring.Config `yaml:"partition_ring" doc:"description=The partition ring of the chunk-builders. Each chunk-builder registers its partition in it, as partition ingesters do in theirs, under a key of its own."`

	// OwnedStreamsCheckInterval is how often the chunk-builder checks the
	// partition ring for changes, to find the streams that the ring routes to
	// another partition. It matches -ingester.owned-streams-check-interval.
	OwnedStreamsCheckInterval time.Duration `yaml:"owned_streams_check_interval"`

	// ShutdownMarkerPath is the directory of the shutdown marker, which the
	// prepare-shutdown endpoint writes. It matches
	// -ingester.shutdown-marker-path.
	ShutdownMarkerPath string `yaml:"shutdown_marker_path"`

	// lifecyclerPollingInterval is the polling interval of the partition ring
	// lifecycler, or the lifecycler's default if 0. Tests lower it, as
	// partitionring.Config's.
	lifecyclerPollingInterval time.Duration

	// TSDBRotationPeriod is how often the TSDB head of the uploaded chunks
	// rotates into staged files, on the wall clock. It matches the ingester's
	// 15m.
	TSDBRotationPeriod time.Duration `yaml:"tsdb_rotation_period"`

	// TSDBStagingPathPrefix is the object storage prefix of the staged TSDB
	// files, in the object store of each file's schema period.
	TSDBStagingPathPrefix string `yaml:"tsdb_staging_path_prefix"`

	// codec is ChunkEncoding, parsed by Validate.
	codec compression.Codec
}

// RegisterFlags registers the flags of the chunk-builder.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.RegisterFlagsWithPrefix("chunk-builder.", f)
}

// RegisterFlagsWithPrefix registers the flags of the chunk-builder with
// prefix.
func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(
		&cfg.Enabled,
		prefix+"enabled",
		false,
		"Experimental: Enable the chunk-builder target. Each chunk-builder consumes one partition of a Kafka topic, uploads chunks of its streams and stages a TSDB index of them. It is under development and does not publish the index yet, so queries cannot see the chunks.",
	)
	f.StringVar(
		&cfg.Topic,
		prefix+"topic",
		"",
		"The Kafka topic that the chunk-builder consumes. Required when the chunk-builder is enabled.",
	)
	hostname, err := os.Hostname()
	if err != nil {
		// Validate requires an instance ID, so the start fails without one.
		level.Error(util_log.Logger).Log("msg", "failed to get hostname", "err", err)
	}
	f.StringVar(
		&cfg.InstanceID,
		prefix+"instance-id",
		hostname,
		"The ID of the chunk-builder in the partition ring. Its ordinal suffix is the Kafka partition that it consumes, as for partition ingesters: chunk-builder-3 consumes partition 3. An ID that contains local or ends in .lan consumes partition 0, and with local and an ordinal suffix, such as chunk-builder-local-3, it fails the start, since every replica would consume partition 0.",
	)
	f.StringVar(
		&cfg.ConsumerGroup,
		prefix+"consumer-group",
		DefaultConsumerGroup,
		"The Kafka consumer group whose committed offset the chunk-builder resumes from.",
	)
	f.IntVar(
		&cfg.BlockSize,
		prefix+"chunk-block-size",
		1<<18,
		"The uncompressed size in bytes of a block of a chunk, as -ingester.chunks-block-size.",
	)
	f.IntVar(
		&cfg.TargetChunkSize,
		prefix+"chunk-target-size",
		1572864,
		"The compressed size in bytes at which a chunk is full and the chunk-builder finalizes it, as -ingester.chunk-target-size.",
	)
	f.StringVar(
		&cfg.ChunkEncoding,
		prefix+"chunk-encoding",
		compression.GZIP.String(),
		fmt.Sprintf("The compression of chunks, as -ingester.chunk-encoding. Available options: %s.", compression.SupportedCodecs()),
	)
	f.DurationVar(
		&cfg.MaxChunkAge,
		prefix+"max-chunk-age",
		2*time.Hour,
		"The longest span of log timestamps that a chunk can hold. The chunk-builder finalizes a chunk before an entry would make it longer. An entry older than the newest entry of its stream minus half of this is counted as late, but kept.",
	)
	f.DurationVar(
		&cfg.ChunkIdlePeriod,
		prefix+"chunk-idle-period",
		20*time.Minute,
		"How long a chunk can go without an entry before the chunk-builder finalizes it, as -ingester.chunks-idle-period. The default is shorter than the ingester's, since a replayed stream that goes quiet has usually ended.",
	)
	f.DurationVar(
		&cfg.FlushCheckPeriod,
		prefix+"flush-check-period",
		30*time.Second,
		"How often the chunk-builder looks for idle chunks and for finalized chunks to flush again, as -ingester.flush-check-period. The first check is delayed by a random time up to 0.8x the period, and each period has +/- 20% of jitter. It must be at least 1ms.",
	)
	f.IntVar(
		&cfg.ConcurrentFlushes,
		prefix+"concurrent-flushes",
		32,
		"How many flushes can run at the same time, as -ingester.concurrent-flushes.",
	)
	f.DurationVar(
		&cfg.FlushOpBackoff.MinBackoff,
		prefix+"flush-op-backoff-min-period",
		10*time.Second,
		"The minimum backoff period when a flush fails, as -ingester.flush-op-backoff-min-period.",
	)
	f.DurationVar(
		&cfg.FlushOpBackoff.MaxBackoff,
		prefix+"flush-op-backoff-max-period",
		time.Minute,
		"The maximum backoff period when a flush fails, as -ingester.flush-op-backoff-max-period.",
	)
	f.IntVar(
		&cfg.FlushOpBackoff.MaxRetries,
		prefix+"flush-op-backoff-retries",
		10,
		"The maximum retries of a failed flush, as -ingester.flush-op-backoff-retries. After them, the next flush check tries again.",
	)
	f.DurationVar(
		&cfg.FlushOpTimeout,
		prefix+"flush-op-timeout",
		10*time.Minute,
		"The timeout of one attempt to flush a stream, as -ingester.flush-op-timeout. It also bounds the build and upload of each staged TSDB file.",
	)
	cfg.PartitionRing.RegisterFlagsWithPrefix(prefix, f)
	f.DurationVar(
		&cfg.OwnedStreamsCheckInterval,
		prefix+"owned-streams-check-interval",
		30*time.Second,
		"How often the chunk-builder checks the partition ring for changes, to flush the streams that the ring routes to another partition, as -ingester.owned-streams-check-interval.",
	)
	f.StringVar(
		&cfg.ShutdownMarkerPath,
		prefix+"shutdown-marker-path",
		"",
		"The directory of the marker file that the prepare-shutdown endpoint writes, so a restart keeps the preparation, as -ingester.shutdown-marker-path. Defaults to common.path_prefix.",
	)
	f.DurationVar(
		&cfg.TSDBRotationPeriod,
		prefix+"tsdb-rotation-period",
		15*time.Minute,
		"How often the in-memory TSDB index of the uploaded chunks rotates into one multi-tenant file per daily table in the staging prefix, as ingesters rotate their TSDB head. Rotations align to the wall clock and are checked every minute, or every period if it is shorter. It must be at least 1s.",
	)
	f.StringVar(
		&cfg.TSDBStagingPathPrefix,
		prefix+"tsdb-staging-path-prefix",
		DefaultTSDBStagingPathPrefix,
		"The object storage path prefix of the staged TSDB files, in the object store of each file's schema period. It must end with a '/' and must not overlap the index path prefix of any schema period, since queriers must not see the files until they are published.",
	)
}

// Validate returns an error if the config is not valid. Loki calls it only
// when the chunk-builder is enabled, because the topic has no default.
func (cfg *Config) Validate() error {
	if cfg.Topic == "" {
		return errors.New("the topic is required")
	}
	if cfg.ConsumerGroup == "" {
		return errors.New("the consumer group is required")
	}
	if cfg.InstanceID == "" {
		return errors.New("the instance ID is required")
	}
	if cfg.OwnedStreamsCheckInterval <= 0 {
		return errors.New("the owned streams check interval must be positive")
	}
	// A partition has exactly one chunk-builder (invariant 2), so a partition
	// that waits for more owners never becomes ACTIVE.
	if cfg.PartitionRing.MinOwnersCount != 1 {
		return fmt.Errorf("the partition ring min partition owners count must be 1, since a partition has exactly one chunk-builder, not %d", cfg.PartitionRing.MinOwnersCount)
	}
	if cfg.BlockSize <= 0 {
		return errors.New("the chunk block size must be positive")
	}
	if cfg.TargetChunkSize <= 0 {
		return errors.New("the chunk target size must be positive")
	}
	if cfg.MaxChunkAge <= 0 {
		return errors.New("the max chunk age must be positive")
	}
	if cfg.ChunkIdlePeriod <= 0 {
		return errors.New("the chunk idle period must be positive")
	}
	// The jitter of the sweep draws a random duration below a fraction of the
	// period, which must not round down to 0.
	if cfg.FlushCheckPeriod < minFlushCheckPeriod {
		return fmt.Errorf("the flush check period must be at least %s", minFlushCheckPeriod)
	}
	if cfg.ConcurrentFlushes <= 0 {
		return errors.New("the concurrent flushes must be positive")
	}
	if cfg.FlushOpBackoff.MinBackoff <= 0 || cfg.FlushOpBackoff.MaxBackoff <= 0 {
		return errors.New("the flush op backoff periods must be positive")
	}
	if cfg.FlushOpBackoff.MinBackoff > cfg.FlushOpBackoff.MaxBackoff {
		return errors.New("the flush op backoff min period must not exceed its max period")
	}
	if cfg.FlushOpBackoff.MaxRetries <= 0 {
		return errors.New("the flush op backoff retries must be positive")
	}
	if cfg.FlushOpTimeout <= 0 {
		return errors.New("the flush op timeout must be positive")
	}
	if cfg.TSDBRotationPeriod < minTSDBRotationPeriod {
		return fmt.Errorf("the TSDB rotation period must be at least %s", minTSDBRotationPeriod)
	}
	if err := config.ValidatePathPrefix(cfg.TSDBStagingPathPrefix); err != nil {
		return fmt.Errorf("invalid TSDB staging path prefix: %w", err)
	}
	codec, err := compression.ParseCodec(cfg.ChunkEncoding)
	if err != nil {
		return fmt.Errorf("invalid chunk encoding: %w", err)
	}
	cfg.codec = codec
	return nil
}
