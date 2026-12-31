package config

import (
	"flag"
	"fmt"
	"hash/fnv"
	"math"
	"time"

	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
)

type ChunkStoreConfig struct {
	ChunkCacheConfig            cache.Config  `yaml:"chunk_cache_config"`
	ChunkCacheConfigL2          cache.Config  `yaml:"chunk_cache_config_l2"`
	SkipQueryWritebackOlderThan time.Duration `yaml:"skip_query_writeback_cache_older_than"`

	L2ChunkCacheHandoff time.Duration `yaml:"l2_chunk_cache_handoff"`

	// Not visible in yaml because the setting shouldn't be common between ingesters and queriers.
	// This exists in case we don't want to cache all the chunks but still want to take advantage of
	// ingester chunk write deduplication. But for the queriers we need the full value. So when this option
	// is set, use different caches for ingesters and queriers.
	chunkCacheStubs bool // don't write the full chunk to cache, just a stub entry

	// When DisableIndexDeduplication is true and chunk is already there in cache, only index would be written to the store and not chunk.
	DisableIndexDeduplication bool `yaml:"-"`

	// EarlyLineFilterRatio is temporary, for a staged rollout.
	EarlyLineFilterRatio float64 `yaml:"early_line_filter_ratio" category:"experimental"`
}

func (cfg *ChunkStoreConfig) ChunkCacheStubs() bool {
	return cfg.chunkCacheStubs
}

// RegisterFlags adds the flags required to configure this flag set.
func (cfg *ChunkStoreConfig) RegisterFlags(f *flag.FlagSet) {
	cfg.ChunkCacheConfig.RegisterFlagsWithPrefix("store.chunks-cache.", "", f)
	cfg.ChunkCacheConfigL2.RegisterFlagsWithPrefix("store.chunks-cache-l2.", "", f)
	f.DurationVar(&cfg.L2ChunkCacheHandoff, "store.chunks-cache-l2.handoff", 0, "Chunks will be handed off to the L2 cache after this duration. 0 to disable L2 cache.")
	f.BoolVar(&cfg.chunkCacheStubs, "store.chunks-cache.cache-stubs", false, "If true, don't write the full chunk to cache, just a stub entry.")
	f.DurationVar(&cfg.SkipQueryWritebackOlderThan, "store.skip-query-writeback-older-than", 0, "Chunks fetched from queriers before this duration will not be written to the cache. A value of 0 will write all chunks to the cache")
	f.Float64Var(&cfg.EarlyLineFilterRatio, "store.early-line-filter-ratio", 0, "Experimental: Fraction of processes, from 0 to 1, that run the leading line filters of a query before they resolve the structured metadata of a line. Each process decides once, from a hash of its hostname. This setting is temporary and will be removed.")
}

func (cfg *ChunkStoreConfig) Validate() error {
	if ratio := cfg.EarlyLineFilterRatio; math.IsNaN(ratio) || ratio < 0 || ratio > 1 {
		return fmt.Errorf("invalid store.early-line-filter-ratio %v: it must be from 0 to 1", ratio)
	}
	return nil
}

// EarlyLineFilterEnabled reports whether the process with this hostname runs line filters early. The
// result is stable: a process that is enabled at one ratio is enabled at every higher ratio.
func (cfg *ChunkStoreConfig) EarlyLineFilterEnabled(hostname string) bool {
	const buckets = 10000

	h := fnv.New64a()
	_, _ = h.Write([]byte(hostname))
	return float64(h.Sum64()%buckets) < math.Round(cfg.EarlyLineFilterRatio*buckets)
}
