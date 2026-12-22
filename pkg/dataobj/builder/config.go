package builder

import (
	"errors"
	"flag"
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
)

type Config struct {
	// LogsobjBuilder controls the construction of the data objects built from
	// the consumed records.
	LogsobjBuilder logsobj.BuilderBaseConfig `yaml:"logsobj_builder" category:"experimental"`

	// IndexobjBuilder controls the construction of the index object built for
	// each data object.
	IndexobjBuilder logsobj.BuilderBaseConfig `yaml:"indexobj_builder" category:"experimental"`

	IdleFlushTimeout time.Duration `yaml:"idle_flush_timeout" category:"experimental"`
	MaxBuilderAge    time.Duration `yaml:"max_builder_age" category:"experimental"`

	// DroppedRecordsCommitInterval is how long the builder holds the offset of
	// dropped records before it commits it, while it buffers no record. Zero turns
	// it off.
	DroppedRecordsCommitInterval time.Duration `yaml:"dropped_records_commit_interval" category:"experimental"`

	// FlushConcurrency is the maximum number of ToCs (tenant and window) that one
	// flush works on at the same time. The builders of one ToC run one after the
	// other. It must be at least 1.
	FlushConcurrency int `yaml:"flush_concurrency" category:"experimental"`

	// SortParallelism is the maximum number of goroutines that sort the logs of
	// one tenant when a flush builds a data object. It must be at least 1.
	SortParallelism int `yaml:"sort_parallelism" category:"experimental"`

	// This is temporary until we move to kafkav2.
	Topic string `yaml:"topic" category:"experimental"`

	// PartitionID overrides the Kafka partition this instance consumes. A negative value (the
	// default) derives the partition from the hostname.
	PartitionID int `yaml:"partition_id" category:"experimental"`

	// RequiredReplicasRefreshInterval is the time between two refreshes of
	// loki_dataobj_builder_required_replicas. Only the builder that consumes
	// partition 0 uses it.
	RequiredReplicasRefreshInterval time.Duration `yaml:"required_replicas_refresh_interval" category:"experimental"`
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
	return nil
}

func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.RegisterFlagsWithPrefix("dataobj.builder.", f)
}

func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	// These configs do not have defaults in the flagset so default values must be Set before registering
	// the flags to be documented correctly.
	_ = cfg.LogsobjBuilder.TargetPageSize.Set("1MB")
	_ = cfg.LogsobjBuilder.TargetObjectSize.Set("512MB")  // compressed
	_ = cfg.LogsobjBuilder.TargetSectionSize.Set("512MB") // uncompressed
	cfg.LogsobjBuilder.RegisterFlagsWithPrefix(prefix+"logsobj-builder.", f)

	_ = cfg.IndexobjBuilder.TargetPageSize.Set("128KB")    // smaller pages gives more opportunities to prune
	_ = cfg.IndexobjBuilder.TargetObjectSize.Set("512MB")  // compressed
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
		"Experimental: The name of the Kafka topic.",
	)
	f.DurationVar(
		&cfg.IdleFlushTimeout,
		prefix+"idle-flush-timeout",
		time.Hour,
		"Experimental: The maximum amount of time to wait in seconds before flushing an object that is no longer receiving new writes.",
	)
	f.DurationVar(&cfg.MaxBuilderAge,
		prefix+"max-builder-age",
		time.Hour,
		"Experimental: The maximum amount of time to accumulate data in a builder before flushing it. Defaults to 1 hour.",
	)
	f.DurationVar(&cfg.DroppedRecordsCommitInterval,
		prefix+"dropped-records-commit-interval",
		time.Minute,
		"Experimental: How long the builder holds the offset of dropped records before it commits it, while it buffers no record. 0 turns it off.",
	)
	f.IntVar(
		&cfg.FlushConcurrency,
		prefix+"flush-concurrency",
		1,
		"Experimental: The maximum number of ToCs (a tenant and a time window) that one flush builds, uploads and indexes at the same time. The in-time and the late data object of one ToC run one after the other, so a value above the number of ToCs in a flush gives no speed-up. Each extra ToC in progress adds the memory to sort, upload and index one object. If one ToC fails, the flush cancels the others. The builder commits the Kafka offset only after every ToC succeeds.",
	)
	f.IntVar(
		&cfg.SortParallelism,
		prefix+"sort-parallelism",
		2,
		"Experimental: The maximum number of goroutines that sort the logs of one tenant on flush.",
	)
	f.IntVar(
		&cfg.PartitionID,
		prefix+"partition-id",
		-1,
		"Experimental: The Kafka partition to consume. A negative value derives it from the instance hostname instead.",
	)
	f.DurationVar(
		&cfg.RequiredReplicasRefreshInterval,
		prefix+"required-replicas-refresh-interval",
		30*time.Second,
		"Experimental: How often the builder that consumes partition 0 reads the offsets of every partition to refresh the loki_dataobj_builder_required_replicas metric.",
	)
}
