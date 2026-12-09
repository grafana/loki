package queryfrontend

import (
	"flag"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/flagext"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

const (
	defaultNgramLength             = 6
	defaultMaxHintParallel         = 64
	defaultMaxConjunctions         = 1
	defaultHintTimeout             = 15 * time.Second
	defaultMaxHintRangesPerRequest = 100_000

	// defaultHorizonBuffer is slack subtracted from the Kafka read time. One
	// store poll, so a commit can be visible to the hint lookup.
	defaultHorizonBuffer = 15 * time.Minute
	// defaultHorizonPollInterval is how often the query frontend reads the
	// builder group's committed offsets.
	defaultHorizonPollInterval = 15 * time.Second
	// defaultHorizonMaxAge is how long a read may be used. A few missed polls
	// and the cutoff stays at query_ingesters_within.
	defaultHorizonMaxAge = time.Minute

	// defaultHorizonConsumerGroup is the builder group whose commits are read.
	// It matches builder.DefaultConsumerGroupName. It is not inherited from
	// kafka_config.consumer_group, which belongs to the ingesters.
	defaultHorizonConsumerGroup = "logline-index-builder"
)

// Config is logline's read path configuration.
type Config struct {
	// Enabled turns on logline filtering in the query path.
	Enabled bool `yaml:"enabled"`
	// DryRun performs passive hint lookups for verification without modifying
	// query execution.
	DryRun bool `yaml:"dry_run"`
	// RequireOptInHeader requires X-Logline-Index header to activate logline
	// behavior. Applies to both active narrowing and dry-run mode.
	RequireOptInHeader bool `yaml:"require_opt_in_header"`
	// NgramLength is the n-gram size used for hint lookups against the logline index.
	// Defaults to 6 when zero.
	NgramLength int `yaml:"-"`
	// MaxHintParallel is the maximum number of concurrent hint index workers
	// dispatched per query. Defaults to 64 when zero.
	MaxHintParallel int `yaml:"max_hint_parallel"`
	// MaxConjunctions is the most needle sets a query is planned into. A filter
	// with an or, or a regex with alternation, gives one set per branch, and
	// the sets are ORed. Over the limit, sets collapse to the needles they
	// share. 1 gives one set, the needles every branch shares. Defaults to 1
	// when zero.
	MaxConjunctions int `yaml:"max_conjunctions"`
	// QueryIngestersWithin is the window of recent data that lives only in
	// ingesters (not yet flushed to object storage). The logline index cannot
	// cover this window, so it is always passed through to the Loki pipeline.
	// Populated from Loki's querier.query_ingesters_within at assembly time.
	QueryIngestersWithin time.Duration `yaml:"-"`
	// HintTimeout is the maximum time to wait for the logline index hint
	// lookup before falling back to passthrough. Defaults to 15s when zero.
	HintTimeout time.Duration `yaml:"hint_timeout"`
	// HintCacheTTL is the TTL for cached hint results. When no external cache
	// backend (memcached/redis) is available from Loki's results cache config,
	// an in-process embedded cache is used automatically.
	// Set to 0 to disable hint caching.
	HintCacheTTL time.Duration `yaml:"hint_cache_ttl"`
	// HintCacheMaxSizeMB is the maximum size in megabytes for the embedded
	// hint cache. Only used when no external cache backend is configured.
	// Defaults to 100 when zero.
	HintCacheMaxSizeMB int64 `yaml:"hint_cache_max_size_mb"`
	// MaxHintRangesPerRequest is the maximum number of hint ranges attached to
	// one split or shard sub-request. When a sub-request has more hint ranges
	// than this limit, the smallest gaps between each document shard's ranges
	// are merged until it fits. The merged ranges still cover every match.
	// 0 disables the limit.
	MaxHintRangesPerRequest int `yaml:"max_hint_ranges_per_request"`
	// AlignQueriesWithStep floors both ends of a range metric query onto the step
	// before the splitter rounds the end up. Populated from
	// query_range.align_queries_with_step at assembly time.
	AlignQueriesWithStep bool `yaml:"-"`

	// AvailabilityHorizon replaces the fixed query_ingesters_within cutoff
	// when enabled. While disabled, a poll still records the horizon it would
	// have used.
	AvailabilityHorizon AvailabilityHorizonConfig `yaml:"availability_horizon"`
}

// AvailabilityHorizonConfig is how far the logline index may be trusted past
// the fixed query_ingesters_within cutoff, and how that decision is refreshed.
type AvailabilityHorizonConfig struct {
	// Enabled uses the computed horizon as the query cutoff. Default off, so
	// the cutoff stays at query_ingesters_within.
	Enabled bool `yaml:"enabled"`
	// Buffer is subtracted from the Kafka read. It covers the delay until the
	// querier's store snapshot sees an uploaded index.
	Buffer time.Duration `yaml:"buffer"`
	// PollInterval is how often the builder group's offsets are read.
	PollInterval time.Duration `yaml:"poll_interval"`
	// MaxAge is how old a read may be before the cutoff stays at the fallback.
	MaxAge time.Duration `yaml:"max_age"`
	// MaxIndexesPerShard is the most active indexes one shard may overlap a
	// read. Unsharded indexes are one shard. 0 leaves the cutoff at the
	// builder horizon.
	MaxIndexesPerShard int `yaml:"max_indexes_per_shard"`

	// ConsumerGroup is the builder group whose commits are read. The reader
	// does not join it. Brokers, topic and credentials come from the root
	// kafka_config, not from the builder's Kafka config when that overrides
	// them. The group is never inherited from kafka_config.consumer_group,
	// which belongs to the ingesters.
	ConsumerGroup string `yaml:"consumer_group"`
}

// RegisterFlagsWithPrefix registers the section's flags under prefix.
func (c *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&c.Enabled, prefix+".enabled", false,
		"Enable logline filtering in the query path.")
	f.BoolVar(&c.DryRun, prefix+".dry-run", false,
		"Run logline hint lookups passively for verification without modifying query execution")
	f.BoolVar(&c.RequireOptInHeader, prefix+".require-opt-in-header", true,
		"Require X-Logline-Index header to activate hint narrowing")
	f.IntVar(&c.MaxHintParallel, prefix+".max-hint-parallel", 0,
		"Maximum concurrent hint index workers per query (default 64)")
	f.IntVar(&c.MaxConjunctions, prefix+".max-conjunctions", defaultMaxConjunctions,
		"Maximum needle sets a query is planned into. Filters with or and regexes with alternation give one set per branch. 1 keeps only the needles every branch shares.")
	f.DurationVar(&c.HintTimeout, prefix+".hint-timeout", 0,
		"Maximum time to wait for logline index hint lookup (default 15s)")
	f.DurationVar(&c.HintCacheTTL, prefix+".hint-cache-ttl", 2*time.Minute,
		"TTL for cached hint results. Uses Loki results cache backend; set to 0 to disable.")
	f.Int64Var(&c.HintCacheMaxSizeMB, prefix+".hint-cache-max-size-mb", 0,
		"Max size in MB for embedded hint cache when no external backend is configured (default 100)")
	f.IntVar(&c.MaxHintRangesPerRequest, prefix+".max-hint-ranges-per-request", defaultMaxHintRangesPerRequest,
		"Maximum number of hint ranges attached to one split or shard sub-request. When a sub-request has more hint ranges than this limit, Loki merges the smallest gaps between each document shard's ranges until it fits. The merged ranges still cover every match. 0 disables the limit.")

	c.AvailabilityHorizon.RegisterFlagsWithPrefix(prefix+".availability-horizon", f)

	// Cancel-and-rerun no longer reads these. Keep them so existing
	// deployments still start, and remove them in a follow-up.
	const shardPlanningDeprecated = "Deprecated: cancel-and-rerun has been removed. This flag is ignored and will be removed in a future release."
	f.Var(deprecatedBoolFlag{name: prefix + ".shard-planning.enabled", logger: util_log.Logger}, prefix+".shard-planning.enabled", shardPlanningDeprecated)
	flagext.DeprecatedFlag(f, prefix+".shard-planning.min-time-reduction-ratio", shardPlanningDeprecated, util_log.Logger)
}

// deprecatedBoolFlag accepts a boolean flag and ignores the value.
// IsBoolFlag preserves the bare -flag form, which a plain DeprecatedFlag rejects.
type deprecatedBoolFlag struct {
	name   string
	logger log.Logger
}

func (deprecatedBoolFlag) String() string { return "deprecated" }

func (deprecatedBoolFlag) IsBoolFlag() bool { return true }

func (d deprecatedBoolFlag) Set(string) error {
	level.Warn(d.logger).Log("msg", "flag disabled", "flag", d.name)
	flagext.DeprecatedFlagsUsed.Inc()
	return nil
}

// Validate checks constraints and applies defaults for zero-valued fields.
func (c *Config) Validate() error {
	if c.NgramLength <= 0 {
		c.NgramLength = defaultNgramLength
	}
	if c.MaxHintParallel <= 0 {
		c.MaxHintParallel = defaultMaxHintParallel
	}
	if c.MaxConjunctions < 0 {
		return fmt.Errorf("max_conjunctions must be >= 0")
	}
	if c.MaxConjunctions == 0 {
		c.MaxConjunctions = defaultMaxConjunctions
	}
	if c.HintTimeout <= 0 {
		c.HintTimeout = defaultHintTimeout
	}
	if c.HintCacheTTL < 0 {
		return fmt.Errorf("hint_cache_ttl must be >= 0")
	}
	if c.HintCacheMaxSizeMB < 0 {
		return fmt.Errorf("hint_cache_max_size_mb must be >= 0")
	}
	if c.HintCacheMaxSizeMB == 0 {
		c.HintCacheMaxSizeMB = 100
	}
	if c.MaxHintRangesPerRequest < 0 {
		return fmt.Errorf("max_hint_ranges_per_request must be >= 0")
	}
	if err := c.AvailabilityHorizon.Validate(); err != nil {
		return fmt.Errorf("availability_horizon: %w", err)
	}
	return nil
}

// RegisterFlagsWithPrefix registers the horizon flags under prefix.
func (c *AvailabilityHorizonConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&c.Enabled, prefix+".enabled", false,
		"Use the builder's committed offsets as the logline availability cutoff. While false, the cutoff stays at query_ingesters_within and the computed horizon is only recorded.")
	f.DurationVar(&c.Buffer, prefix+".buffer", defaultHorizonBuffer,
		"Time subtracted from a Kafka offset read before it is used as the availability horizon. Covers the delay until an uploaded index is visible to the querier.")
	f.DurationVar(&c.PollInterval, prefix+".poll-interval", defaultHorizonPollInterval,
		"How often to read the builder consumer group's committed offsets.")
	f.DurationVar(&c.MaxAge, prefix+".max-age", defaultHorizonMaxAge,
		"How old an offset read may be before the availability cutoff stays at query_ingesters_within.")
	f.IntVar(&c.MaxIndexesPerShard, prefix+".max-indexes-per-shard", 0,
		"Most active indexes one shard may overlap a read. Unsharded indexes count as one shard. 0 leaves the cutoff at the builder horizon, which can be newer or older than query_ingesters_within.")
	f.StringVar(&c.ConsumerGroup, prefix+".consumer-group", defaultHorizonConsumerGroup,
		"Builder consumer group whose committed offsets are read. The reader does not join the group. Not inherited from kafka_config.consumer_group, which belongs to the ingesters. Brokers, topic and credentials come from the root kafka_config, not from a builder Kafka override.")
}

// Validate applies defaults and checks the horizon settings.
func (c *AvailabilityHorizonConfig) Validate() error {
	if c.Buffer < 0 {
		return fmt.Errorf("buffer must be >= 0, got %v", c.Buffer)
	}
	if c.Buffer == 0 {
		c.Buffer = defaultHorizonBuffer
	}
	if c.PollInterval < 0 {
		return fmt.Errorf("poll_interval must be >= 0, got %v", c.PollInterval)
	}
	if c.PollInterval == 0 {
		c.PollInterval = defaultHorizonPollInterval
	}
	if c.MaxAge < 0 {
		return fmt.Errorf("max_age must be >= 0, got %v", c.MaxAge)
	}
	if c.MaxAge == 0 {
		c.MaxAge = defaultHorizonMaxAge
	}
	if c.MaxIndexesPerShard < 0 {
		return fmt.Errorf("max_indexes_per_shard must be >= 0, got %d", c.MaxIndexesPerShard)
	}
	if c.ConsumerGroup == "" {
		c.ConsumerGroup = defaultHorizonConsumerGroup
	}
	return nil
}
