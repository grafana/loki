package store

import (
	"flag"
	"fmt"
	"time"
)

const (
	DefaultBucketPrefix         = "logline/"
	DefaultPollInterval         = 15 * time.Minute
	DefaultPollConcurrency      = 50
	DefaultQueryIngestersWithin = 1 * time.Hour
)

// Config holds configuration for the index Store.
type Config struct {
	BucketPrefix string `yaml:"bucket_prefix"`
	// PollInterval also sets how often the scheduler plans compaction and
	// deletes indexes, because it acts on every new snapshot.
	PollInterval    time.Duration `yaml:"poll_interval"`
	PollConcurrency int           `yaml:"poll_concurrency"`
	// MinDate is the first date partition (YYYY-MM-DD) considered trustworthy
	// for query-path reads. Required when logline is enabled.
	MinDate              string        `yaml:"min_date"`
	QueryIngestersWithin time.Duration `yaml:"-"`
}

// RegisterFlags registers configuration flags with the given FlagSet.
func (c *Config) RegisterFlags(f *flag.FlagSet) {
	if f == nil {
		f = flag.CommandLine
	}
	f.StringVar(&c.BucketPrefix, "logline-store.bucket-prefix", DefaultBucketPrefix,
		"Path prefix for all objects in the bucket")
	f.DurationVar(&c.PollInterval, "logline-store.poll-interval", DefaultPollInterval,
		"How often to poll object storage for new indexes. On the query-frontend and correctness targets with logline.index_progress enabled and query_ingesters_within above 0, each poll also reads the index builders' progress from Kafka. The logline-scheduler target also plans compaction and deletes indexes at this interval.")
	f.IntVar(&c.PollConcurrency, "logline-store.poll-concurrency", DefaultPollConcurrency,
		"Number of concurrent meta.json fetches during poll")
	f.StringVar(&c.MinDate, "logline-store.min-date", "",
		"Earliest trusted index date partition (YYYY-MM-DD) for query-path reads; required when logline is enabled")
}

// Validate checks constraints and applies defaults for zero-valued fields.
func (c *Config) Validate() error {
	if c.PollInterval < 0 {
		return fmt.Errorf("poll_interval must be non-negative, got %v", c.PollInterval)
	}
	if c.PollConcurrency < 0 {
		return fmt.Errorf("poll_concurrency must be non-negative, got %d", c.PollConcurrency)
	}
	// A negative window would disable the ingester cutoff and let queries trust too-new indexes.
	if c.QueryIngestersWithin < 0 {
		return fmt.Errorf("query_ingesters_within must be non-negative, got %v", c.QueryIngestersWithin)
	}
	if c.MinDate == "" {
		return fmt.Errorf("min_date is required (YYYY-MM-DD)")
	}
	if parsed, err := time.Parse("2006-01-02", c.MinDate); err != nil || parsed.Format("2006-01-02") != c.MinDate {
		return fmt.Errorf("min_date must be YYYY-MM-DD, got %q", c.MinDate)
	}
	if c.BucketPrefix == "" {
		c.BucketPrefix = DefaultBucketPrefix
	}
	if c.PollInterval == 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.PollConcurrency == 0 {
		c.PollConcurrency = DefaultPollConcurrency
	}
	return nil
}
