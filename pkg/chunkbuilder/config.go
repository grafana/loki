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
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// DefaultConsumerGroup is the default Kafka consumer group of the
// chunk-builders. Each chunk-builder commits only the offset of its own
// partition to it.
const DefaultConsumerGroup = "chunk-builder"

// The default and the bounds of the positions max bytes. A record must fit in
// a produce batch, with room for its overhead.
const (
	defaultPositionsMaxBytes = 15 << 20
	minPositionsMaxBytes     = 1 << 10
	maxPositionsMaxBytes     = kafka.ProducerBatchMaxBytes - 64<<10
)

// defaultBlockStoreMaxFiles keeps the block store's mappings, one a chunk
// file, under the kernel's default cap of 65530 per process.
const defaultBlockStoreMaxFiles = 50000

// positionsTopic returns the positions topic of the config.
func (cfg *Config) positionsTopic() string {
	if cfg.PositionsTopic != "" {
		return cfg.PositionsTopic
	}
	return cfg.Topic + ".positions"
}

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
	// rotates into files that ship into the live index, on the wall clock. It
	// matches the ingester's 15m.
	TSDBRotationPeriod time.Duration `yaml:"tsdb_rotation_period"`

	// PositionsInterval is how often the chunk-builder walks its streams for
	// their durable positions and the low watermark, produces them to the
	// positions topic and commits.
	PositionsInterval time.Duration `yaml:"positions_interval"`

	// PositionsTopic is the topic of the positions records. Partition N holds
	// the records of partition N of Topic. Empty means Topic with the
	// ".positions" suffix.
	PositionsTopic string `yaml:"positions_topic"`

	// PositionsMaxBytes is the largest positions record, before compression.
	PositionsMaxBytes flagext.ByteSize `yaml:"positions_max_bytes"`

	// PositionsTopicCreate creates the positions topic if it is missing.
	PositionsTopicCreate bool `yaml:"positions_topic_create"`

	// StartFromEnd starts at the end of the partition, whatever was committed
	// or recorded.
	StartFromEnd bool `yaml:"start_from_end"`

	// CheckpointDirectory is the local directory of the checkpoints, or empty
	// to never checkpoint, and CheckpointInterval how often the chunk-builder
	// checkpoints.
	CheckpointDirectory string        `yaml:"checkpoint_directory"`
	CheckpointInterval  time.Duration `yaml:"checkpoint_interval"`

	// BlockStoreEnabled keeps the cut blocks of each chunk in a memory-mapped
	// file of the chunk's own until it is flushed, under the checkpoint
	// directory, up to BlockStoreMaxFiles files.
	BlockStoreEnabled  bool `yaml:"block_store_enabled"`
	BlockStoreMaxFiles int  `yaml:"block_store_max_files"`
	// BlockStoreHeads keeps the heads of the chunks in their files too.
	BlockStoreHeads bool `yaml:"block_store_heads"`
	// BlockStoreSymbols keeps the structured metadata symbols of the chunks
	// in their files too.
	BlockStoreSymbols bool `yaml:"block_store_symbols"`
	// ZeroCopyDecoding decodes the records' lines and structured metadata as
	// views of the records instead of copies (see decode.go).
	ZeroCopyDecoding bool `yaml:"zero_copy_decoding"`

	// PositionsTopicRetention is the retention of a positions topic that the
	// chunk-builder creates when the cluster refuses a compacted one.
	PositionsTopicRetention time.Duration `yaml:"positions_topic_retention"`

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
		"Experimental: Enable the chunk-builder target. Each chunk-builder consumes one partition of a backfill topic, uploads chunks of its streams and ships a TSDB index of them into the live index tables, as ingesters do. It is under development.",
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
		"How often the in-memory TSDB index of the uploaded chunks rotates into one multi-tenant file per daily table, which ships into the live index tables, as ingesters rotate and ship their TSDB head. Rotations align to the wall clock and are checked every minute, or every period if it is shorter. It must be at least 1s.",
	)
	f.DurationVar(
		&cfg.PositionsInterval,
		prefix+"positions-interval",
		time.Minute,
		"How often the chunk-builder walks its streams for the position of each stream's oldest entry that is not durable, and for the low watermark: the oldest record with an entry whose chunk is open, not uploaded, or in a TSDB head that has not shipped. Each walk produces them to the positions topic, then commits the offset before the low watermark.",
	)
	f.StringVar(
		&cfg.PositionsTopic,
		prefix+"positions-topic",
		"",
		"The topic of the positions records, which a start reads to resume at the low watermark and skip each stream's durable entries. Partition N holds the records of partition N. Defaults to the topic with the .positions suffix.",
	)
	cfg.PositionsMaxBytes = flagext.ByteSize(defaultPositionsMaxBytes)
	f.Var(
		&cfg.PositionsMaxBytes,
		prefix+"positions-max-bytes",
		"The largest positions record, before compression. A larger record drops the positions nearest the low watermark, whose streams a restart builds again from it.",
	)
	f.BoolVar(
		&cfg.PositionsTopicCreate,
		prefix+"positions-topic-create",
		true,
		"Create the positions topic if it is missing, compacted, with as many partitions as the topic.",
	)
	f.DurationVar(
		&cfg.PositionsTopicRetention,
		prefix+"positions-topic-retention",
		6*time.Hour,
		"The retention of a positions topic that the chunk-builder creates when the cluster refuses a compacted topic. A start that finds no record resumes after the committed offset and skips nothing, which costs duplicates, never data.",
	)
	f.BoolVar(
		&cfg.StartFromEnd,
		prefix+"start-from-end",
		false,
		"Start at the end of the partition at every start, ignoring the committed offset, the positions records and the checkpoints. The chunk-builder never builds the records the partition held before, so use it only for a chunk-builder whose chunks nothing needs, such as one that shadows the ingesters, for example for its first rollout. It still checkpoints, so a later start without it can restore a checkpoint once a positions record of the same run exists.",
	)
	f.StringVar(
		&cfg.CheckpointDirectory,
		prefix+"checkpoint-directory",
		"",
		"Experimental: the local directory where the chunk-builder checkpoints the chunks it holds in memory, so a restart restores them instead of consuming its partition again from the low watermark. Put it on a persistent volume. A checkpoint commits nothing: a start uses it only if the positions topic agrees with it. One chunk-builder uses it at a time: a start locks it, and fails if another holds the lock. Empty never checkpoints.",
	)
	f.DurationVar(
		&cfg.CheckpointInterval,
		prefix+"checkpoint-interval",
		5*time.Minute,
		"How often the chunk-builder checkpoints, with -chunk-builder.checkpoint-directory. It also checkpoints when it stops without prepare-shutdown.",
	)
	f.BoolVar(
		&cfg.BlockStoreEnabled,
		prefix+"block-store-enabled",
		false,
		"Experimental: keep the compressed blocks that each chunk cuts in a memory-mapped file of the chunk's own under -chunk-builder.checkpoint-directory instead of in memory, from its first block until it is flushed, so the chunks being built or waiting to be flushed keep only the raw entries of their heads in memory. The chunk is encoded into its file and uploads from there. Checkpoints copy the blocks. A block stays in memory when the disk is full or failing. The chunk files are scratch, in <checkpoint-directory>/block-store: a start removes those of an earlier process. Needs a unix system.",
	)
	f.BoolVar(
		&cfg.BlockStoreHeads,
		prefix+"block-store-heads",
		true,
		"Experimental: with -chunk-builder.block-store-enabled, keep the entries of each chunk's head in its file too, so memory keeps 16 bytes for each, and every open chunk has a file from its first entry. Disable it to keep heads in memory, as without the block store.",
	)
	f.BoolVar(
		&cfg.BlockStoreSymbols,
		prefix+"block-store-symbols",
		true,
		"Experimental: with -chunk-builder.block-store-enabled, keep the labels of each chunk's structured metadata symbols in its file too, so memory keeps about 13 bytes for each and no pointers. Disable it to keep them in memory, as without the block store.",
	)
	f.BoolVar(
		&cfg.ZeroCopyDecoding,
		prefix+"zero-copy-decoding",
		true,
		"Experimental: decode the lines and structured metadata of the Kafka records as views of the records instead of copies, since the chunks copy them anyway. Disable it to decode copies, as partition ingesters do.",
	)
	f.IntVar(
		&cfg.BlockStoreMaxFiles,
		prefix+"block-store-max-files",
		defaultBlockStoreMaxFiles,
		"The most chunk files of the block store, one for each open chunk or chunk waiting to be flushed. Each is a memory mapping, which the kernel caps per process (vm.max_map_count, 65530 by default). Past it, new chunks keep their blocks in memory.",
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
	if cfg.CheckpointDirectory != "" && cfg.CheckpointInterval <= 0 {
		return errors.New("the checkpoint interval must be positive")
	}
	if cfg.BlockStoreEnabled {
		switch {
		case cfg.CheckpointDirectory == "":
			return errors.New("the block store needs a checkpoint directory")
		case cfg.BlockStoreMaxFiles <= 0:
			return errors.New("the block store max files must be positive")
		}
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
	if cfg.PositionsInterval <= 0 {
		return errors.New("the positions interval must be positive")
	}
	if cfg.PositionsTopic != "" && cfg.PositionsTopic == cfg.Topic {
		return errors.New("the positions topic must differ from the topic")
	}
	if cfg.PositionsMaxBytes < minPositionsMaxBytes || cfg.PositionsMaxBytes > maxPositionsMaxBytes {
		return fmt.Errorf("the positions max bytes must be between %d and %d", minPositionsMaxBytes, maxPositionsMaxBytes)
	}
	if cfg.PositionsTopicRetention <= 0 {
		return errors.New("the positions topic retention must be positive")
	}
	codec, err := compression.ParseCodec(cfg.ChunkEncoding)
	if err != nil {
		return fmt.Errorf("invalid chunk encoding: %w", err)
	}
	cfg.codec = codec
	return nil
}
