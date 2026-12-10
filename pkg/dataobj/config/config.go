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
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/hedging"
)

// DefaultStorageLag is the default of -dataobj.storage-lag.
const DefaultStorageLag = 3 * time.Hour

type Config struct {
	Builder builder.Config `yaml:"builder"`
	// Uploader is shared by every target that uploads data objects.
	Uploader         uploader.Config  `yaml:"uploader"`
	Metastore        metastore.Config `yaml:"metastore"`
	MetastoreGateway gateway.Config   `yaml:"metastore_gateway" category:"experimental" doc:"description=Experimental. Configures the dataobj-metastore-gateway."`
	// MetadataCache caches the metadata region of log objects and index objects, or the entire object
	// if it is tiny. When the ToC resolver is enabled (-dataobj-metastore.toc-resolver.enabled), it also
	// holds the tables of contents (ToCs) that the resolver refreshes. It is enabled when a backend is
	// configured.
	MetadataCache cache.Config `yaml:"metadata_cache" doc:"description=Caches the metadata region of the log objects and index objects the querier reads, or the entire object if it is tiny. When the ToC resolver is enabled (-dataobj-metastore.toc-resolver.enabled), the cache also holds the tables of contents (ToCs) that the resolver refreshes. The cache is enabled when a backend is configured. Entries are keyed by object path, so the cache cannot differentiate entries between different buckets and clusters. Multiple installations must not share the same cache backend."`
	// MetadataPrefetcher serves the metadata of log objects from entries that MetadataCache holds in
	// pieces.
	MetadataPrefetcher metadata.PrefetcherConfig `yaml:"metadata_prefetcher" category:"experimental"`
	// ReadHedging hedges the object-storage reads of the querier and the dataobj-metastore-gateway:
	// a read with no response after ReadHedging.At gets another request, and the first response
	// wins. It is off when ReadHedging.At is 0.
	ReadHedging hedging.Config `yaml:"querier_read_hedging" category:"experimental" doc:"description=Experimental. Hedges the object-storage reads of data objects by the querier and the dataobj-metastore-gateway. A read of an object or of a range of an object that has no response headers after the delay gets another request, and the first response wins. A response that stalls in its body is not hedged. Writes, deletes, listings and existence checks are not hedged. Hedging needs an S3, GCS, Azure or Swift backend."`
	// Compaction is the dataobj-compaction-planner target's configuration.
	// Disabled by default; setting Compaction.Enabled = true in addition
	// to the top-level Enabled flag opts the deployment in.
	Compaction compactor.Config `yaml:"compaction"`
	// StorageBucketPrefix is the prefix to use for the storage bucket.
	StorageBucketPrefix string        `yaml:"storage_bucket_prefix"`
	Enabled             bool          `yaml:"enabled"`
	StorageLag          time.Duration `yaml:"storage_lag" category:"experimental"`
}

func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.Builder.RegisterFlags(f)
	cfg.Uploader.RegisterFlagsWithPrefix("dataobj.uploader.", f)
	cfg.Metastore.RegisterFlags(f)
	cfg.MetastoreGateway.RegisterFlags(f)
	cfg.MetadataCache.RegisterFlagsWithPrefix("dataobj.metadata-cache.", "", f)
	cfg.MetadataPrefetcher.RegisterFlagsWithPrefix("dataobj.metadata-prefetcher.", f)
	cfg.Compaction.RegisterFlags(f)
	// Stalled reads come in bursts, and one query reads many ranges in parallel, so the limit of
	// hedged requests is higher than the default of the chunk store.
	cfg.ReadHedging.RegisterFlagsWithPrefixAndDefaults("dataobj.querier.read-", hedging.Config{UpTo: 2, MaxPerSecond: 50}, f)
	f.StringVar(
		&cfg.StorageBucketPrefix,
		"dataobj-storage-bucket-prefix",
		"dataobj/",
		"The prefix to use for the storage bucket.",
	)
	f.BoolVar(
		&cfg.Enabled,
		"dataobj.enabled",
		false,
		"Enable data objects.",
	)
	f.DurationVar(
		&cfg.StorageLag,
		"dataobj.storage-lag",
		DefaultStorageLag,
		"Delay after which data objects hold all the data.",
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
	if cfg.MetadataPrefetcher.Enabled && !cache.IsCacheConfigured(cfg.MetadataCache) {
		return errors.New("the metadata prefetcher needs the metadata cache: configure dataobj.metadata_cache")
	}
	if err := cfg.MetadataPrefetcher.Validate(); err != nil {
		return err
	}
	return nil
}
