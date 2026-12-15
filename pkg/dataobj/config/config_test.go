package config

import (
	"flag"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	yaml "go.yaml.in/yaml/v4"

	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

func TestConfig_Validate(t *testing.T) {
	t.Run("accepts the default values without a Kafka topic when Kafka ingestion is disabled", func(t *testing.T) {
		cfg := enabledConfig()

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("rejects the default values without a Kafka topic when Kafka ingestion is enabled", func(t *testing.T) {
		cfg := enabledConfig()

		require.EqualError(t, cfg.Validate(true), "topic is required")
	})

	t.Run("accepts the default values with a Kafka topic when Kafka ingestion is enabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Builder.Topic = "dataobj"

		require.NoError(t, cfg.Validate(true))
	})

	t.Run("rejects an invalid uploader config when Kafka ingestion is disabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Uploader.SHAPrefixSize = 0

		require.EqualError(t, cfg.Validate(false), "SHAPrefixSize: prefix size 0 is not in [1, 56)")
	})

	t.Run("accepts an invalid config when data objects are disabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Enabled = false
		cfg.Uploader.SHAPrefixSize = 0

		require.NoError(t, cfg.Validate(true))
	})

	t.Run("accepts the default gateway ring when the remote sections resolver is enabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Metastore.RemoteSectionsResolver.Enabled = true

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("rejects an invalid gateway ring when the remote sections resolver is enabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Metastore.RemoteSectionsResolver.Enabled = true
		cfg.MetastoreGateway.Ring.HeartbeatTimeout = 0

		require.EqualError(t, cfg.Validate(false), "the remote sections resolver needs a valid ring of the dataobj-metastore-gateway: -dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0")
	})

	t.Run("accepts an invalid gateway ring when the remote sections resolver is enabled and data objects are disabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Enabled = false
		cfg.Metastore.RemoteSectionsResolver.Enabled = true
		cfg.MetastoreGateway.Ring.HeartbeatTimeout = 0

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("accepts an invalid gateway ring when the remote sections resolver is disabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetastoreGateway.Ring.HeartbeatTimeout = 0

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("accepts the metadata prefetcher with a metadata cache", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetadataPrefetcher.Enabled = true
		cfg.MetadataCache.Cache = cache.NewMockCache()

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("rejects the metadata prefetcher without a metadata cache", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetadataPrefetcher.Enabled = true

		require.EqualError(t, cfg.Validate(false), "the metadata prefetcher needs the metadata cache: configure dataobj.metadata_cache")
	})

	t.Run("rejects a metadata cache lookup timeout that is not positive", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetadataCache.LookupTimeout = 0

		require.EqualError(t, cfg.Validate(false), "the metadata cache lookup timeout must be positive")
	})

	t.Run("rejects a metadata cache load timeout that is not positive", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetadataCache.LoadTimeout = -time.Second

		require.EqualError(t, cfg.Validate(false), "the metadata cache load timeout must be positive")
	})

	t.Run("rejects an invalid config of the metadata prefetcher", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.MetadataPrefetcher.Enabled = true
		cfg.MetadataPrefetcher.Compression = "gzip"
		cfg.MetadataCache.Cache = cache.NewMockCache()

		require.EqualError(t, cfg.Validate(false), `unsupported metadata prefetcher compression "gzip"`)
	})

	t.Run("accepts a rangeio buffer pool limit of zero", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = 0

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("accepts a rangeio buffer pool limit of the minimum buffer size", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = rangeio.MinBufferSize

		require.NoError(t, cfg.Validate(false))
	})

	t.Run("rejects a rangeio buffer pool limit above zero and below the minimum buffer size", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = rangeio.MinBufferSize - 1

		require.EqualError(t, cfg.Validate(false), "-dataobj.rangeio-buffer-pool-max-idle-bytes must be 0 or at least 65536 bytes, got 65535 bytes")
	})

	t.Run("accepts a rangeio buffer pool limit below the minimum buffer size when data objects are disabled", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.Enabled = false
		cfg.RangeIOBufferPoolMaxIdleBytes = 1

		require.NoError(t, cfg.Validate(false))
	})
}

func TestConfig_RangeIOBufferPoolMaxIdleBytes(t *testing.T) {
	t.Run("sets the size to the default buffer pool size when no flag or YAML value is set", func(t *testing.T) {
		cfg := enabledConfig()

		require.Equal(t, flagext.ByteSize(rangeio.DefaultBufferPoolSize), cfg.RangeIOBufferPoolMaxIdleBytes)
	})

	t.Run("sets the size from -dataobj.rangeio-buffer-pool-max-idle-bytes", func(t *testing.T) {
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(fs)

		require.NoError(t, fs.Parse([]string{"-dataobj.rangeio-buffer-pool-max-idle-bytes=16MB"}))

		require.Equal(t, flagext.ByteSize(16<<20), cfg.RangeIOBufferPoolMaxIdleBytes)
	})

	t.Run("parses a flag value of 64KB as the minimum buffer size", func(t *testing.T) {
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(fs)

		require.NoError(t, fs.Parse([]string{"-dataobj.rangeio-buffer-pool-max-idle-bytes=64KB"}))

		require.Equal(t, flagext.ByteSize(rangeio.MinBufferSize), cfg.RangeIOBufferPoolMaxIdleBytes)
	})

	t.Run("sets the size from rangeio_buffer_pool_max_idle_bytes in YAML", func(t *testing.T) {
		cfg := enabledConfig()

		require.NoError(t, yaml.Unmarshal([]byte("rangeio_buffer_pool_max_idle_bytes: 16MB\n"), &cfg))

		require.Equal(t, flagext.ByteSize(16<<20), cfg.RangeIOBufferPoolMaxIdleBytes)
	})
}

func TestConfig_NewRangeIOConfig(t *testing.T) {
	t.Run("returns a buffer pool of the default size when the size is the default", func(t *testing.T) {
		cfg := enabledConfig()

		got, err := cfg.NewRangeIOConfig()

		require.NoError(t, err)
		require.NotNil(t, got.BufferPool)
		require.Equal(t, rangeio.DefaultBufferPoolSize, got.BufferPool.MaxIdleBytes())
	})

	t.Run("returns a buffer pool of the configured size and the default of every other field", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = flagext.ByteSize(16 << 20)

		got, err := cfg.NewRangeIOConfig()

		require.NoError(t, err)
		require.Equal(t, 16<<20, got.BufferPool.MaxIdleBytes())
		got.BufferPool = nil
		require.Equal(t, rangeio.DefaultConfig(), got)
	})

	t.Run("returns a config without a buffer pool when the size is zero", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = 0

		got, err := cfg.NewRangeIOConfig()

		require.NoError(t, err)
		require.Equal(t, rangeio.DefaultConfig(), got)
	})

	t.Run("returns an error when the size is above zero and below the minimum buffer size", func(t *testing.T) {
		cfg := enabledConfig()
		cfg.RangeIOBufferPoolMaxIdleBytes = rangeio.MinBufferSize - 1

		_, err := cfg.NewRangeIOConfig()

		require.EqualError(t, err, "creating the range buffer pool: the maximum idle size of a buffer pool is 65535 bytes, below the minimum of 65536 bytes")
	})
}

func TestConfig_Experimental(t *testing.T) {
	t.Run("starts the description of every flag with Experimental", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		var cfg Config
		cfg.RegisterFlags(fs)

		fs.VisitAll(func(f *flag.Flag) {
			require.True(t, strings.HasPrefix(f.Usage, "Experimental: "), "the description of -%s is %q", f.Name, f.Usage)
		})
	})

	t.Run("tags every option with the experimental category", func(t *testing.T) {
		require.Empty(t, fieldsWithoutExperimentalCategory(reflect.TypeFor[Config](), "dataobj"))
	})
}

// fieldsWithoutExperimentalCategory returns the YAML path of each field under typ that has no
// experimental category. It enters only the structs that the dataobj code owns. A shared type, such
// as a cache config, cannot carry the category of one feature, so its field in the owning struct
// carries it.
func fieldsWithoutExperimentalCategory(typ reflect.Type, path string) []string {
	var missing []string
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		fieldPath := path + "." + name
		if field.Tag.Get("category") != "experimental" {
			missing = append(missing, fieldPath)
		}
		if field.Type.Kind() == reflect.Struct && ownedByDataobj(field.Type) {
			missing = append(missing, fieldsWithoutExperimentalCategory(field.Type, fieldPath)...)
		}
	}
	return missing
}

func ownedByDataobj(typ reflect.Type) bool {
	pkg := typ.PkgPath()
	return strings.HasPrefix(pkg, "github.com/grafana/loki/v3/pkg/dataobj") || pkg == "github.com/grafana/loki/v3/pkg/engine/compactor"
}

// enabledConfig returns a config with the default values and data objects enabled.
func enabledConfig() Config {
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.Enabled = true
	return cfg
}
