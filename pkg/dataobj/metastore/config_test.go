package metastore

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfig_Validate(t *testing.T) {
	const storageLag = 3 * time.Hour

	t.Run("accepts the defaults of the flags, which enable the resolver and the cache", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		require.True(t, cfg.TOCResolver.Enabled)
		require.True(t, cfg.SectionsResolverCache.Enabled)
		require.NoError(t, cfg.Validate(storageLag))
	})

	t.Run("returns the error of the ToC resolver config", func(t *testing.T) {
		const shortStorageLag = 10 * time.Minute
		cfg := Config{TOCResolver: testResolverConfig()}

		require.EqualError(t, cfg.Validate(shortStorageLag), "twice the refresh interval of the ToC resolver (2m0s) must not exceed a tenth of the storage lag (10m0s)")
	})

	t.Run("returns the error of the sections resolver cache config", func(t *testing.T) {
		cfg := Config{SectionsResolverCache: SectionsResolverCacheConfig{Enabled: true, ResolveTimeout: time.Minute}}

		require.EqualError(t, cfg.Validate(storageLag), "the size limit of the sections resolver cache must be positive")
	})

	t.Run("returns the error of the remote sections resolver config", func(t *testing.T) {
		cfg := Config{RemoteSectionsResolver: RemoteSectionsResolverConfig{Enabled: true}}
		cfg.RemoteSectionsResolver.GRPCClientConfig.GRPCCompression = "bogus"

		require.EqualError(t, cfg.Validate(storageLag), `unsupported compression type: "bogus"`)
	})
}

func TestRemoteSectionsResolverConfig_Validate(t *testing.T) {
	t.Run("accepts the defaults of the flags, which disable the resolver", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		require.False(t, cfg.RemoteSectionsResolver.Enabled)
		require.NoError(t, cfg.RemoteSectionsResolver.Validate())
	})

	t.Run("accepts the defaults of the flags when the resolver is enabled", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		cfg.RemoteSectionsResolver.Enabled = true

		require.NoError(t, cfg.RemoteSectionsResolver.Validate())
	})

	t.Run("accepts any settings when the resolver is disabled", func(t *testing.T) {
		var cfg RemoteSectionsResolverConfig
		cfg.GRPCClientConfig.GRPCCompression = "bogus"

		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects a gRPC compression that the client does not support when the resolver is enabled", func(t *testing.T) {
		cfg := RemoteSectionsResolverConfig{Enabled: true}
		cfg.GRPCClientConfig.GRPCCompression = "bogus"

		require.EqualError(t, cfg.Validate(), `unsupported compression type: "bogus"`)
	})
}

func TestTOCResolverConfig_Validate(t *testing.T) {
	const (
		storageLag    = 3 * time.Hour
		minStorageLag = 20 * time.Minute
	)

	enabled := func(mutate func(*TOCResolverConfig)) TOCResolverConfig {
		cfg := testResolverConfig()
		mutate(&cfg)
		return cfg
	}

	t.Run("accepts the defaults of the flags with the default storage lag", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		require.True(t, cfg.TOCResolver.Enabled)
		require.NoError(t, cfg.TOCResolver.Validate(storageLag))
	})

	t.Run("accepts any settings when the resolver is disabled", func(t *testing.T) {
		require.NoError(t, TOCResolverConfig{}.Validate(storageLag))
	})

	t.Run("accepts a storage lag of 20 minutes when the refresh interval is one minute", func(t *testing.T) {
		cfg := testResolverConfig()
		require.NoError(t, cfg.Validate(minStorageLag))
	})

	t.Run("rejects a storage lag below 20 minutes when the refresh interval is one minute", func(t *testing.T) {
		cfg := testResolverConfig()
		require.EqualError(t, cfg.Validate(minStorageLag-time.Second), "twice the refresh interval of the ToC resolver (2m0s) must not exceed a tenth of the storage lag (19m59s)")
	})

	t.Run("rejects a refresh interval that is not positive", func(t *testing.T) {
		cfg := enabled(func(c *TOCResolverConfig) { c.RefreshInterval = 0 })
		require.EqualError(t, cfg.Validate(storageLag), "the refresh interval of the ToC resolver (0s) must be at least 1s")
	})

	t.Run("rejects a refresh interval below one second", func(t *testing.T) {
		cfg := enabled(func(c *TOCResolverConfig) { c.RefreshInterval = 999 * time.Millisecond })
		require.EqualError(t, cfg.Validate(storageLag), "the refresh interval of the ToC resolver (999ms) must be at least 1s")
	})

	t.Run("accepts a refresh interval of one second", func(t *testing.T) {
		cfg := enabled(func(c *TOCResolverConfig) { c.RefreshInterval = time.Second })
		require.NoError(t, cfg.Validate(storageLag))
	})

	t.Run("rejects an active window shorter than the refresh interval", func(t *testing.T) {
		cfg := enabled(func(c *TOCResolverConfig) { c.ActiveWindow = c.RefreshInterval - time.Second })
		require.EqualError(t, cfg.Validate(storageLag), "the active window of the ToC resolver (59s) must not be shorter than its refresh interval (1m0s)")
	})

	t.Run("rejects a size limit of zero", func(t *testing.T) {
		cfg := enabled(func(c *TOCResolverConfig) { c.MaxMemoryCacheBytes = 0 })
		require.EqualError(t, cfg.Validate(storageLag), "the max memory cache bytes of the ToC resolver must be positive")
	})
}
