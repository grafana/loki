package config

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/builder"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/engine/compactor"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// DefaultStorageLag is the default of -dataobj.storage-lag.
const DefaultStorageLag = 3 * time.Hour

type Config struct {
	Builder builder.Config `yaml:"builder" category:"experimental"`
	// Uploader is shared by every target that uploads data objects.
	Uploader         uploader.Config  `yaml:"uploader" category:"experimental"`
	Metastore        metastore.Config `yaml:"metastore" category:"experimental"`
	MetastoreGateway gateway.Config   `yaml:"metastore_gateway" category:"experimental" doc:"description=Experimental: Configures the dataobj-metastore-gateway."`
	// MetadataCache caches the metadata region of log objects and index objects, or the entire object
	// if it is tiny. When the ToC resolver is enabled (-dataobj-metastore.toc-resolver.enabled), it also
	// holds the tables of contents (ToCs) that the resolver refreshes. It is enabled when a backend is
	// configured.
	MetadataCache metadata.CacheConfig `yaml:"metadata_cache" category:"experimental" doc:"description=Caches the metadata region of the log objects and index objects the querier reads, or the entire object if it is tiny. When the ToC resolver is enabled (-dataobj-metastore.toc-resolver.enabled), the cache also holds the tables of contents (ToCs) that the resolver refreshes. The cache is enabled when a backend is configured. Entries are keyed by object path, so the cache cannot differentiate entries between different buckets and clusters. Multiple installations must not share the same cache backend."`
	// MetadataPrefetcher serves the metadata of log objects from entries that MetadataCache holds in
	// pieces.
	MetadataPrefetcher metadata.PrefetcherConfig `yaml:"metadata_prefetcher" category:"experimental"`
	// RangeIOBufferPoolMaxIdleBytes is the maximum total size of the idle buffers in one
	// [rangeio.BufferPool].
	//
	// The data object store creates one pool for each SelectSamples call that it serves from data
	// objects. A query makes one such call for each combination of a stream-first vector
	// selector and a tenant. The compaction worker creates one pool for each task. The
	// metastore keeps one pool for its whole life. It serves the reads that run on a context with no
	// range I/O config.
	//
	// A value of 0 disables pooling. A value above 0 must be at least [rangeio.MinBufferSize].
	RangeIOBufferPoolMaxIdleBytes flagext.ByteSize `yaml:"rangeio_buffer_pool_max_idle_bytes" category:"experimental"`
	// Compaction is the dataobj-compaction-planner target's configuration.
	// Disabled by default; setting Compaction.Enabled = true in addition
	// to the top-level Enabled flag opts the deployment in.
	Compaction compactor.Config `yaml:"compaction" category:"experimental"`
	// StorageBucketPrefix is the prefix to use for the storage bucket.
	StorageBucketPrefix string        `yaml:"storage_bucket_prefix" category:"experimental"`
	Enabled             bool          `yaml:"enabled" category:"experimental"`
	StorageLag          time.Duration `yaml:"storage_lag" category:"experimental"`
}

// NewRangeIOConfig returns a [rangeio.Config] with a new [rangeio.BufferPool] of
// size cfg.RangeIOBufferPoolMaxIdleBytes. A size of 0 gives a config without a pool.
//
// NewRangeIOConfig returns an error when the size is above 0 and below
// [rangeio.MinBufferSize]. [Config.Validate] rejects such a size.
func (cfg *Config) NewRangeIOConfig() (rangeio.Config, error) {
	if cfg.RangeIOBufferPoolMaxIdleBytes == 0 {
		return rangeio.DefaultConfig(), nil
	}
	return rangeio.DefaultConfigWithBufferPool(uint64(cfg.RangeIOBufferPoolMaxIdleBytes))
}

func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.Builder.RegisterFlags(f)
	cfg.Uploader.RegisterFlagsWithPrefix("dataobj.uploader.", f)
	cfg.Metastore.RegisterFlags(f)
	cfg.MetastoreGateway.RegisterFlags(f)
	cfg.MetadataCache.RegisterFlagsWithPrefix("dataobj.metadata-cache.", "", f)
	cfg.MetadataPrefetcher.RegisterFlagsWithPrefix("dataobj.metadata-prefetcher.", f)
	cfg.RangeIOBufferPoolMaxIdleBytes = flagext.ByteSize(rangeio.DefaultBufferPoolSize)
	f.Var(&cfg.RangeIOBufferPoolMaxIdleBytes, "dataobj.rangeio-buffer-pool-max-idle-bytes", fmt.Sprintf("Experimental: maximum total size of the idle buffers that one buffer pool keeps for reuse when it reads data objects. A query has one pool for each combination of a vector selector and a tenant that it reads from data objects, and a compaction task has one pool. Set to 0 to disable memory pooling. A value above 0 must be at least %d bytes.", rangeio.MinBufferSize))
	cfg.Compaction.RegisterFlags(f)
	f.StringVar(
		&cfg.StorageBucketPrefix,
		"dataobj-storage-bucket-prefix",
		"dataobj/",
		"Experimental: The prefix to use for the storage bucket.",
	)
	f.BoolVar(
		&cfg.Enabled,
		"dataobj.enabled",
		false,
		"Experimental: Enable data objects.",
	)
	f.DurationVar(
		&cfg.StorageLag,
		"dataobj.storage-lag",
		DefaultStorageLag,
		"Experimental: Delay after which data objects hold all the data.",
	)
}

// Validate returns an error when the config is not valid. kafkaIngestionEnabled says whether the
// process consumes Kafka. Only then does Validate check Builder, because only the Kafka builder
// reads it and its topic has no default.
func (cfg *Config) Validate(kafkaIngestionEnabled bool) error {
	if !cfg.Enabled {
		// Do not validate configuration if disabled.
		return nil
	}

	// The remote sections resolver finds the gateways in their ring.
	if cfg.Metastore.RemoteSectionsResolver.Enabled {
		if err := cfg.MetastoreGateway.Ring.Validate(); err != nil {
			return fmt.Errorf("the remote sections resolver needs a valid ring of the dataobj-metastore-gateway: %w", err)
		}
	}
	if kafkaIngestionEnabled {
		if err := cfg.Builder.Validate(); err != nil {
			return err
		}
	}
	if err := cfg.Uploader.Validate(); err != nil {
		return err
	}
	if err := cfg.Compaction.Validate(); err != nil {
		return err
	}
	if err := cfg.MetadataCache.Validate(); err != nil {
		return err
	}
	if cfg.MetadataPrefetcher.Enabled && !cache.IsCacheConfigured(cfg.MetadataCache.Config) {
		return errors.New("the metadata prefetcher needs the metadata cache: configure dataobj.metadata_cache")
	}
	if err := cfg.MetadataPrefetcher.Validate(); err != nil {
		return err
	}
	if cfg.RangeIOBufferPoolMaxIdleBytes != 0 && uint64(cfg.RangeIOBufferPoolMaxIdleBytes) < rangeio.MinBufferSize {
		return fmt.Errorf("-dataobj.rangeio-buffer-pool-max-idle-bytes must be 0 or at least %d bytes, got %d bytes", rangeio.MinBufferSize, uint64(cfg.RangeIOBufferPoolMaxIdleBytes))
	}
	return nil
}
