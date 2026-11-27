package chunkbuilder

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"time"

	"github.com/grafana/dskit/flagext"

	"github.com/grafana/loki/v3/pkg/compression"
)

// DefaultConsumerGroup is the default Kafka consumer group of the
// chunk-builders. Each chunk-builder commits only the offset of its own
// partition to it.
const DefaultConsumerGroup = "chunk-builder"

// Config configures the chunk-builder.
type Config struct {
	// Enabled turns on the chunk-builder target. The target fails to start
	// without it.
	Enabled bool `yaml:"enabled"`

	// Topic is the Kafka topic that the chunk-builder consumes. It is a
	// separate setting from the Kafka topic of the ingesters, so the
	// chunk-builders can consume a topic that the ingesters never read.
	Topic string `yaml:"topic"`

	// PartitionID overrides the Kafka partition that this instance consumes. A
	// negative value derives the partition from the hostname.
	PartitionID int `yaml:"partition_id"`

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

	// IdleBytes is how many bytes of record values the partition consumes
	// after the last append to a stream before the stream's chunk is
	// finalized. It is measured in data, not time, so a restart finalizes the
	// same chunks.
	IdleBytes flagext.Bytes `yaml:"idle_bytes"`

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
		"Experimental: Enable the chunk-builder target. Each chunk-builder consumes one partition of a Kafka topic and uploads chunks of its streams. It is under development and does not index the chunks yet.",
	)
	f.StringVar(
		&cfg.Topic,
		prefix+"topic",
		"",
		"The Kafka topic that the chunk-builder consumes. Required when the chunk-builder is enabled.",
	)
	f.IntVar(
		&cfg.PartitionID,
		prefix+"partition-id",
		-1,
		"The Kafka partition to consume. A negative value derives it from the ordinal suffix of the instance hostname, so chunk-builder-3 consumes partition 3.",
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
	_ = cfg.IdleBytes.Set("1GB")
	f.Var(
		&cfg.IdleBytes,
		prefix+"idle-bytes",
		"How many bytes of record values the partition consumes after the last entry of a stream before the chunk-builder finalizes the stream's chunk. It is measured in data rather than time, so a restart finalizes the same chunks.",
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
	if cfg.PartitionID > math.MaxInt32 {
		return errors.New("the partition ID must fit in 32 bits")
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
	if cfg.IdleBytes == 0 {
		return errors.New("the idle bytes must be positive")
	}
	codec, err := compression.ParseCodec(cfg.ChunkEncoding)
	if err != nil {
		return fmt.Errorf("invalid chunk encoding: %w", err)
	}
	cfg.codec = codec
	return nil
}
