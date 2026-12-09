package builder

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/grafana/dskit/flagext"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
)

type Config struct {
	// LogsobjBuilder controls the construction of the data objects built from
	// the consumed records.
	LogsobjBuilder logsobj.BuilderBaseConfig `yaml:"logsobj_builder"`

	// IndexobjBuilder controls the construction of the index object built for
	// each data object.
	IndexobjBuilder logsobj.BuilderBaseConfig `yaml:"indexobj_builder"`

	IdleFlushTimeout time.Duration `yaml:"idle_flush_timeout"`
	MaxBuilderAge    time.Duration `yaml:"max_builder_age"`

	// DroppedRecordsCommitInterval is how long the builder holds the offset of
	// dropped records before it commits it, while it buffers no record. Zero turns
	// it off.
	DroppedRecordsCommitInterval time.Duration `yaml:"dropped_records_commit_interval"`

	// FlushConcurrency is the maximum number of ToCs (tenant and window) that one
	// flush works on at the same time. The builders of one ToC run one after the
	// other. It must be at least 1.
	FlushConcurrency int `yaml:"flush_concurrency"`

	// SortParallelism is the maximum number of goroutines that sort the logs of
	// one tenant when a flush builds a data object. It must be at least 1.
	SortParallelism int `yaml:"sort_parallelism"`

	// This is temporary until we move to kafkav2.
	Topic string `yaml:"topic"`

	// PartitionID overrides the Kafka partition this instance consumes. A negative value (the
	// default) derives the partition from the hostname.
	PartitionID int `yaml:"partition_id"`

	// RequiredReplicasRefreshInterval is the time between two refreshes of
	// loki_dataobj_builder_required_replicas. Only the builder that consumes
	// partition 0 uses it.
	RequiredReplicasRefreshInterval time.Duration `yaml:"required_replicas_refresh_interval"`

	// BackfillStartOffset and BackfillEndOffset turn the builder into a
	// backfill run over the inclusive offset range of its partition. Both
	// default to -1, which turns the backfill off. A Config that does not come
	// from RegisterFlags must set them to -1. The zero value is the range 0 to
	// 0. See [Config.BackfillEnabled].
	BackfillStartOffset int64 `yaml:"backfill_start_offset" category:"experimental"`
	BackfillEndOffset   int64 `yaml:"backfill_end_offset" category:"experimental"`

	// BackfillSkipTenants lists the tenants that a backfill run does not build.
	BackfillSkipTenants flagext.StringSliceCSV `yaml:"backfill_skip_tenants" category:"experimental"`
}

// BackfillEnabled reports whether the builder runs as a backfill over a
// range of offsets.
func (cfg *Config) BackfillEnabled() bool {
	return cfg.BackfillStartOffset >= 0 && cfg.BackfillEndOffset >= 0
}

func (cfg *Config) Validate() error {
	if err := cfg.LogsobjBuilder.Validate(); err != nil {
		return err
	}
	if err := cfg.IndexobjBuilder.Validate(); err != nil {
		return err
	}
	if cfg.Topic == "" {
		return errors.New("topic is required")
	}
	if cfg.DroppedRecordsCommitInterval < 0 {
		return errors.New("dropped records commit interval must not be negative")
	}
	if cfg.FlushConcurrency < 1 {
		return errors.New("flush concurrency must be at least 1")
	}
	if cfg.SortParallelism < 1 {
		return errors.New("sort parallelism must be at least 1")
	}
	if cfg.RequiredReplicasRefreshInterval <= 0 {
		return errors.New("required replicas refresh interval must be positive")
	}
	return cfg.validateBackfill()
}

func (cfg *Config) validateBackfill() error {
	if (cfg.BackfillStartOffset >= 0) != (cfg.BackfillEndOffset >= 0) {
		return errors.New("backfill start offset and end offset must be set together")
	}
	if !cfg.BackfillEnabled() {
		if len(cfg.BackfillSkipTenants) > 0 {
			return errors.New("backfill skip tenants needs a backfill start and end offset")
		}
		return nil
	}
	if cfg.BackfillStartOffset > cfg.BackfillEndOffset {
		return fmt.Errorf("backfill start offset %d is after end offset %d", cfg.BackfillStartOffset, cfg.BackfillEndOffset)
	}
	if cfg.PartitionID < 0 {
		return errors.New("a backfill needs the partition to read, so set the partition id")
	}
	return nil
}

func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.RegisterFlagsWithPrefix("dataobj.builder.", f)
}

func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	// These configs do not have defaults in the flagset so default values must be Set before registering
	// the flags to be documented correctly.
	_ = cfg.LogsobjBuilder.TargetPageSize.Set("1MB")
	_ = cfg.LogsobjBuilder.TargetObjectSize.Set("512MB") // compressed
	_ = cfg.LogsobjBuilder.BufferSize.Set("128MB")
	_ = cfg.LogsobjBuilder.TargetSectionSize.Set("512MB") // uncompressed
	cfg.LogsobjBuilder.RegisterFlagsWithPrefix(prefix+"logsobj-builder.", f)

	_ = cfg.IndexobjBuilder.TargetPageSize.Set("128KB")   // smaller pages gives more opportunities to prune
	_ = cfg.IndexobjBuilder.TargetObjectSize.Set("512MB") // compressed
	_ = cfg.IndexobjBuilder.BufferSize.Set("128MB")
	_ = cfg.IndexobjBuilder.TargetSectionSize.Set("512MB") // uncompressed
	cfg.IndexobjBuilder.RegisterFlagsWithPrefix(prefix+"indexobj-builder.", f)
	// BuilderBaseConfig registers the estimated compression ratio with a fixed
	// default, so override it for index objects after registration.
	cfg.IndexobjBuilder.EstimatedCompressionRatio = 1
	f.Lookup(prefix + "indexobj-builder.estimated-compression-ratio").DefValue = "1"

	f.StringVar(
		&cfg.Topic,
		prefix+"topic",
		"",
		"The name of the Kafka topic.",
	)
	f.DurationVar(
		&cfg.IdleFlushTimeout,
		prefix+"idle-flush-timeout",
		time.Hour,
		"The maximum amount of time to wait in seconds before flushing an object that is no longer receiving new writes.",
	)
	f.DurationVar(&cfg.MaxBuilderAge,
		prefix+"max-builder-age",
		time.Hour,
		"The maximum amount of time to accumulate data in a builder before flushing it. Defaults to 1 hour.",
	)
	f.DurationVar(&cfg.DroppedRecordsCommitInterval,
		prefix+"dropped-records-commit-interval",
		time.Minute,
		"How long the builder holds the offset of dropped records before it commits it, while it buffers no record. 0 turns it off.",
	)
	f.IntVar(
		&cfg.FlushConcurrency,
		prefix+"flush-concurrency",
		1,
		"The maximum number of ToCs (a tenant and a time window) that one flush builds, uploads and indexes at the same time. The in-time and the late data object of one ToC run one after the other, so a value above the number of ToCs in a flush gives no speed-up. Each extra ToC in progress adds the memory to sort, upload and index one object. If one ToC fails, the flush cancels the others. The builder commits the Kafka offset only after every ToC succeeds.",
	)
	f.IntVar(
		&cfg.SortParallelism,
		prefix+"sort-parallelism",
		2,
		"The maximum number of goroutines that sort the logs of one tenant on flush.",
	)
	f.IntVar(
		&cfg.PartitionID,
		prefix+"partition-id",
		-1,
		"The Kafka partition to consume. A negative value derives it from the instance hostname instead.",
	)
	f.DurationVar(
		&cfg.RequiredReplicasRefreshInterval,
		prefix+"required-replicas-refresh-interval",
		30*time.Second,
		"How often the builder that consumes partition 0 reads the offsets of every partition to refresh the loki_dataobj_builder_required_replicas metric.",
	)
	f.Int64Var(
		&cfg.BackfillStartOffset,
		prefix+"backfill-start-offset",
		-1,
		"Experimental: the first offset of a backfill run. Set it together with the end offset and the partition id. The value -1 for both offsets turns the backfill off. The run reads the offsets from the start offset to the end offset of the partition. It ignores the table of contents (ToC) watermark of the normal builder. It keeps its own ToC watermark and its own consumer group, so it never changes the watermark or the committed offset of the normal builder. Run it as its own process, because it reads the same partition as the normal builder.",
	)
	f.Int64Var(
		&cfg.BackfillEndOffset,
		prefix+"backfill-end-offset",
		-1,
		"Experimental: the last offset of a backfill run, inclusive. Set it together with the start offset. The run flushes and stops when it reads a record above this offset, and then sets loki_dataobj_builder_backfill_finished to 1.",
	)
	f.Var(
		&cfg.BackfillSkipTenants,
		prefix+"backfill-skip-tenants",
		"Experimental: a comma-separated list of tenants that a backfill run does not build. It needs the start and end offsets.",
	)
}
