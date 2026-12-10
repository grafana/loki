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

	// defaultIngesterCutoffPollInterval is how often the query frontend reads the
	// builder group's committed offsets.
	defaultIngesterCutoffPollInterval = time.Minute
	// defaultPartitionSnapshotMaxAge is how long a read may be used. Three polls, so a few
	// missed ones leave the cutoff at query_ingesters_within.
	defaultPartitionSnapshotMaxAge = 3 * time.Minute
)

// Values of IngesterCutoffConfig.Mode.
const (
	// IngesterCutoffModeOff leaves the cutoff at query_ingesters_within and reads no Kafka.
	IngesterCutoffModeOff = "off"
	// IngesterCutoffModeDryRun reads Kafka and records the cutoff it would have used.
	IngesterCutoffModeDryRun = "dry_run"
	// IngesterCutoffModeLive uses the computed cutoff for queries.
	IngesterCutoffModeLive = "live"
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

	// IngesterCutoff computes the cutoff for data only ingesters hold, in place
	// of the fixed query_ingesters_within. See IngesterCutoffConfig.Mode.
	IngesterCutoff IngesterCutoffConfig `yaml:"ingester_cutoff"`
}

// IngesterCutoffConfig is how far the logline index may be trusted past
// the fixed query_ingesters_within cutoff, and how that decision is refreshed.
type IngesterCutoffConfig struct {
	// Mode is off, dry_run or live. Off never reads Kafka and the cutoff stays at
	// query_ingesters_within. Dry_run polls Kafka and records the cutoff it
	// would have used, but queries keep query_ingesters_within. Live uses the
	// computed cutoff.
	Mode string `yaml:"mode"`
	// PollInterval is how often the builder group's offsets are read.
	PollInterval time.Duration `yaml:"poll_interval"`
	// MaxAge is how old a read may be before the cutoff stays at the fallback.
	MaxAge time.Duration `yaml:"max_age"`
	// MaxIndexesPerShard is the most active indexes one shard may overlap a
	// read. Unsharded indexes are one shard. 0 leaves the cutoff at the
	// last-indexed cutoff.
	MaxIndexesPerShard int `yaml:"max_indexes_per_shard"`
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

	c.IngesterCutoff.RegisterFlagsWithPrefix(prefix+".ingester-cutoff", f)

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
	if err := c.IngesterCutoff.Validate(); err != nil {
		return fmt.Errorf("ingester_cutoff: %w", err)
	}
	return nil
}

// RegisterFlagsWithPrefix registers the ingester cutoff flags under prefix.
func (c *IngesterCutoffConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.StringVar(&c.Mode, prefix+".mode", IngesterCutoffModeOff,
		"How the logline ingester cutoff is computed. One of: off, dry_run, live. Off never reads Kafka and the cutoff stays at query_ingesters_within. Dry_run reads the builder's committed offsets and records the cutoff it would have used, but queries keep query_ingesters_within. Live uses the computed cutoff.")
	f.DurationVar(&c.PollInterval, prefix+".poll-interval", defaultIngesterCutoffPollInterval,
		"How often to read the builder consumer group's committed offsets.")
	f.DurationVar(&c.MaxAge, prefix+".max-age", defaultPartitionSnapshotMaxAge,
		"How old an offset read may be before the ingester cutoff stays at query_ingesters_within.")
	f.IntVar(&c.MaxIndexesPerShard, prefix+".max-indexes-per-shard", 0,
		"Most active indexes one shard may overlap a read. Unsharded indexes count as one shard. 0 leaves the cutoff at the last-indexed cutoff, which can be newer or older than query_ingesters_within.")
}

// Validate applies defaults and checks the ingester cutoff settings.
func (c *IngesterCutoffConfig) Validate() error {
	switch c.Mode {
	case "":
		c.Mode = IngesterCutoffModeOff
	case IngesterCutoffModeOff, IngesterCutoffModeDryRun, IngesterCutoffModeLive:
	default:
		return fmt.Errorf("mode must be one of %s, %s or %s, got %q",
			IngesterCutoffModeOff, IngesterCutoffModeDryRun, IngesterCutoffModeLive, c.Mode)
	}
	if c.PollInterval < 0 {
		return fmt.Errorf("poll_interval must be >= 0, got %v", c.PollInterval)
	}
	if c.PollInterval == 0 {
		c.PollInterval = defaultIngesterCutoffPollInterval
	}
	if c.MaxAge < 0 {
		return fmt.Errorf("max_age must be >= 0, got %v", c.MaxAge)
	}
	if c.MaxAge == 0 {
		c.MaxAge = defaultPartitionSnapshotMaxAge
	}
	if c.MaxIndexesPerShard < 0 {
		return fmt.Errorf("max_indexes_per_shard must be >= 0, got %d", c.MaxIndexesPerShard)
	}
	return nil
}
