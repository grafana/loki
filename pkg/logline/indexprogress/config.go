package indexprogress

import (
	"flag"
	"fmt"
	"time"

	"github.com/grafana/loki/v3/pkg/kafka"
)

const (
	// ModeOff leaves the cutoff at query_ingesters_within and reads no Kafka.
	ModeOff = "off"
	// ModeDryRun reads Kafka and records the cutoff it would have used.
	ModeDryRun = "dry_run"
	// ModeLive uses the computed cutoff for queries.
	ModeLive = "live"
)

const defaultPollInterval = time.Minute

type Config struct {
	Mode         string        `yaml:"mode"`
	PollInterval time.Duration `yaml:"poll_interval"`

	// Source is resolved from other config sections (the root kafka_config and
	// the builder's consumer group) by the caller, so it is not a setting here.
	Source Source `yaml:"-"`
}

// Source is where the builders' progress is read from: the Kafka cluster and the
// consumer group the builders commit their offsets to.
type Source struct {
	Kafka         kafka.Config
	ConsumerGroup string // the group the builders commit to
}

func (c *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.StringVar(&c.Mode, prefix+".mode", ModeOff,
		"How the logline ingester cutoff is computed. One of: off, dry_run, live. Off never reads Kafka and the cutoff stays at query_ingesters_within. Dry_run reads the builder's committed offsets and records the cutoff it would have used, but queries keep query_ingesters_within. Live uses the computed cutoff.")
	f.DurationVar(&c.PollInterval, prefix+".poll-interval", defaultPollInterval,
		"How often to read the builder consumer group's committed offsets.")
}

func (c *Config) Validate() error {
	switch c.Mode {
	case "":
		c.Mode = ModeOff
	case ModeOff, ModeDryRun, ModeLive:
	default:
		return fmt.Errorf("mode must be one of %s, %s or %s, got %q",
			ModeOff, ModeDryRun, ModeLive, c.Mode)
	}
	if c.PollInterval < 0 {
		return fmt.Errorf("poll_interval must be >= 0, got %v", c.PollInterval)
	}
	if c.PollInterval == 0 {
		c.PollInterval = defaultPollInterval
	}
	return nil
}
