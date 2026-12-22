package shardstreams

import (
	"flag"
	"fmt"
	"time"

	"github.com/grafana/loki/v3/pkg/util/flagext"
)

// Values for the deprecated Config.LimitsServiceStreamShardingMode. The distributor no longer reads
// the mode: whatever it is set to, the local rate store decides how streams are sharded, and the
// ingest-limits service is not asked for shard counts.
const (
	LimitsServiceStreamShardingModeDisabled = "disabled"
	LimitsServiceStreamShardingModeShadow   = "shadow"
	LimitsServiceStreamShardingModeLive     = "live"
)

type Config struct {
	Enabled bool `yaml:"enabled" json:"enabled" doc:"description=Automatically shard streams to keep them under the per-stream rate limit. Sharding is dictated by the desired rate."`

	TimeShardingEnabled bool `yaml:"time_sharding_enabled" json:"time_sharding_enabled" doc:"description=Automatically shard streams by adding a __time_shard__ label, with values calculated from the log timestamps divided by MaxChunkAge/2. This allows the out-of-order ingestion of very old logs. If both flags are enabled, time-based sharding will happen before rate-based sharding."`

	TimeShardingIgnoreRecent time.Duration `yaml:"time_sharding_ignore_recent" json:"time_sharding_ignore_recent" doc:"description=Logs with timestamps that are newer than this value will not be time-sharded."`

	LoggingEnabled bool `yaml:"logging_enabled" json:"logging_enabled" doc:"description=Whether to log sharding streams behavior or not. Not recommended for production environments."`

	// DesiredRate is the threshold used to shard the stream into smaller pieces.
	// Expected to be in bytes.
	DesiredRate flagext.ByteSize `yaml:"desired_rate" json:"desired_rate" doc:"description=Threshold used to cut a new shard. Default (1536KB) means if a rate is above 1536KB/s, it will be sharded into two streams."`

	MaxShardCount int `yaml:"max_shard_count" json:"max_shard_count"`

	// LimitsServiceStreamShardingMode is deprecated and has no effect: the distributor no longer
	// asks the ingest-limits service for shard counts. It is still parsed, so that configuration
	// that sets it still loads.
	LimitsServiceStreamShardingMode string `yaml:"limits_service_stream_sharding_mode" json:"limits_service_stream_sharding_mode" doc:"deprecated|description=Has no effect: the distributor no longer asks the ingest-limits service for shard counts, so the local rate store always decides how streams are sharded. Still one of 'disabled', 'shadow' or 'live'."`

	// LimitsServiceStreamShardingRateWindow is deprecated and has no effect: it is the window the
	// ingest-limits service averages stream rates over when deciding shard counts, which the
	// distributor no longer asks for. It is still parsed, so that configuration that sets it still
	// loads.
	LimitsServiceStreamShardingRateWindow time.Duration `yaml:"limits_service_stream_sharding_rate_window" json:"limits_service_stream_sharding_rate_window" doc:"deprecated|description=Has no effect: the ingest-limits service only uses it to decide shard counts, which the distributor no longer asks for. Must not be negative."`
}

// Validate returns an error if cfg is invalid.
func (cfg *Config) Validate() error {
	if cfg.MaxShardCount < 0 {
		return fmt.Errorf("invalid max_shard_count: %d must not be negative", cfg.MaxShardCount)
	}
	if cfg.LimitsServiceStreamShardingRateWindow < 0 {
		return fmt.Errorf("invalid limits_service_stream_sharding_rate_window %s: must not be negative", cfg.LimitsServiceStreamShardingRateWindow)
	}
	switch cfg.LimitsServiceStreamShardingMode {
	// The empty string is the zero value of the field, so a Config built in
	// code rather than from flags or YAML does not fail validation for never
	// having set it.
	case "", LimitsServiceStreamShardingModeDisabled, LimitsServiceStreamShardingModeShadow, LimitsServiceStreamShardingModeLive:
		return nil
	default:
		return fmt.Errorf("invalid limits_service_stream_sharding_mode %q: must be one of %q, %q, %q",
			cfg.LimitsServiceStreamShardingMode,
			LimitsServiceStreamShardingModeDisabled, LimitsServiceStreamShardingModeShadow, LimitsServiceStreamShardingModeLive)
	}
}

func (cfg *Config) RegisterFlagsWithPrefix(prefix string, fs *flag.FlagSet) {
	fs.BoolVar(&cfg.Enabled, prefix+".enabled", true, "Automatically shard streams to keep them under the per-stream rate limit")
	fs.BoolVar(&cfg.TimeShardingEnabled, prefix+".time-sharding-enabled", false, "Automatically shard streams by time (in MaxChunkAge/2 buckets), to allow out-of-order ingestion of very old logs.")
	fs.DurationVar(&cfg.TimeShardingIgnoreRecent, prefix+".time-sharding-ignore-recent", 40*time.Minute, "Logs with timestamps that are newer than this value will not be time-sharded.")
	fs.BoolVar(&cfg.LoggingEnabled, prefix+".logging-enabled", false, "Enable logging when sharding streams")
	cfg.DesiredRate.Set("1536KB") //nolint:errcheck
	fs.Var(&cfg.DesiredRate, prefix+".desired-rate", "threshold used to cut a new shard. Default (1536KB) means if a rate is above 1536KB/s, it will be sharded.")
	fs.IntVar(&cfg.MaxShardCount, prefix+".max-shard-count", 0, "Maximum number of shards that my be produced by rateStore. The default of 0 means unlimited.")
	fs.StringVar(&cfg.LimitsServiceStreamShardingMode, prefix+".limits-service-stream-sharding-mode", LimitsServiceStreamShardingModeDisabled, "Deprecated, has no effect: the distributor no longer asks the ingest-limits service for shard counts. One of 'disabled', 'shadow' or 'live'.")
	fs.DurationVar(&cfg.LimitsServiceStreamShardingRateWindow, prefix+".limits-service-stream-sharding-rate-window", 0, "Deprecated, has no effect: the ingest-limits service only uses it to decide shard counts, which the distributor no longer asks for.")
}
