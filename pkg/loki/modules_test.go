package loki

import (
	"flag"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/compactor"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	loglinestore "github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	bloomshipperconfig "github.com/grafana/loki/v3/pkg/storage/stores/shipper/bloomshipper/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	"github.com/grafana/loki/v3/pkg/storage/types"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

func Test_calculateMaxLookBack(t *testing.T) {
	type args struct {
		pc                config.PeriodConfig
		maxLookBackConfig time.Duration
		minDuration       time.Duration
	}
	tests := []struct {
		name    string
		args    args
		want    time.Duration
		wantErr bool
	}{
		{
			name: "default",
			args: args{
				pc: config.PeriodConfig{
					ObjectType: "filesystem",
				},
				maxLookBackConfig: 0,
				minDuration:       time.Hour,
			},
			want:    time.Hour,
			wantErr: false,
		},
		{
			name: "infinite",
			args: args{
				pc: config.PeriodConfig{
					ObjectType: "filesystem",
				},
				maxLookBackConfig: -1,
				minDuration:       time.Hour,
			},
			want:    -1,
			wantErr: false,
		},
		{
			name: "invalid store type",
			args: args{
				pc: config.PeriodConfig{
					ObjectType: "gcs",
				},
				maxLookBackConfig: -1,
				minDuration:       time.Hour,
			},
			want:    0,
			wantErr: true,
		},
		{
			name: "less than minDuration",
			args: args{
				pc: config.PeriodConfig{
					ObjectType: "filesystem",
				},
				maxLookBackConfig: 1 * time.Hour,
				minDuration:       2 * time.Hour,
			},
			want:    0,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := calculateMaxLookBack(tt.args.pc, tt.args.maxLookBackConfig, tt.args.minDuration)
			if (err != nil) != tt.wantErr {
				t.Errorf("calculateMaxLookBack() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("calculateMaxLookBack() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func prepareGlobalMetricsRegistry(t *testing.T) {
	oldReg, oldGat := prometheus.DefaultRegisterer, prometheus.DefaultGatherer

	reg := prometheus.NewRegistry()
	prometheus.DefaultRegisterer, prometheus.DefaultGatherer = reg, reg

	t.Cleanup(func() {
		prometheus.DefaultRegisterer, prometheus.DefaultGatherer = oldReg, oldGat
	})
}

func TestMultiKVSetup(t *testing.T) {
	dir := t.TempDir()

	for target, checkFn := range map[string]func(t *testing.T, c Config){
		All: func(t *testing.T, c Config) {
			require.NotNil(t, c.CompactorConfig.CompactorRing.KVStore.Multi.ConfigProvider)
			require.NotNil(t, c.Distributor.DistributorRing.KVStore.Multi.ConfigProvider)
			require.NotNil(t, c.IndexGateway.Ring.KVStore.Multi.ConfigProvider)
			require.NotNil(t, c.Ingester.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider)
			require.NotNil(t, c.QueryScheduler.SchedulerRing.KVStore.Multi.ConfigProvider)
			require.NotNil(t, c.Ruler.Ring.KVStore.Multi.ConfigProvider)
		},

		Compactor: func(t *testing.T, c Config) {
			require.NotNil(t, c.CompactorConfig.CompactorRing.KVStore.Multi.ConfigProvider)
		},

		Distributor: func(t *testing.T, c Config) {
			require.NotNil(t, c.Ingester.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider)
		},

		IndexGateway: func(t *testing.T, c Config) {
			require.NotNil(t, c.IndexGateway.Ring.KVStore.Multi.ConfigProvider)
		},

		Ingester: func(t *testing.T, c Config) {
			require.NotNil(t, c.Ingester.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider)
		},

		QueryScheduler: func(t *testing.T, c Config) {
			require.NotNil(t, c.QueryScheduler.SchedulerRing.KVStore.Multi.ConfigProvider)
		},

		Ruler: func(t *testing.T, c Config) {
			require.NotNil(t, c.Ruler.Ring.KVStore.Multi.ConfigProvider)
		},
	} {
		t.Run(target, func(test *testing.T) {
			prepareGlobalMetricsRegistry(test)

			cfg := minimalWorkingConfig(test, dir, target)
			cfg.RuntimeConfig.LoadPath = []string{filepath.Join(dir, "config.yaml")}
			c, err := New(cfg)
			require.NoError(test, err)

			_, err = c.ModuleManager.InitModuleServices(cfg.Target...)
			require.NoError(test, err)
			defer c.Server.Stop()

			checkFn(test, c.Cfg)
		})
	}
}

func TestDataObjResolverTarget(t *testing.T) {
	dir := t.TempDir()
	prepareGlobalMetricsRegistry(t)

	cfg := minimalWorkingConfig(t, dir, DataObjResolver, func(c *Config) {
		c.DataObj.Enabled = true
		c.DataObj.Resolver.Ring.KVStore.Store = "inmemory"
		c.DataObj.Resolver.Ring.InstanceAddr = localhost
		c.StorageConfig.ObjectStore.Filesystem.Directory = dir
	})
	cfg.RuntimeConfig.LoadPath = []string{filepath.Join(dir, "config.yaml")}
	c, err := New(cfg)
	require.NoError(t, err)

	_, err = c.ModuleManager.InitModuleServices(cfg.Target...)
	require.NoError(t, err)
	defer c.Server.Stop()

	t.Run("serves the resolver service on the gRPC server", func(t *testing.T) {
		require.Contains(t, c.Server.GRPC.GetServiceInfo(), "dataobjresolverpb.DataObjResolver")
	})

	t.Run("registers the resolver in its own ring and runs no client", func(t *testing.T) {
		require.NotNil(t, c.dataObjResolverRingManager)
		require.Equal(t, lokiring.ServerMode, c.dataObjResolverRingManager.Mode)
		require.Nil(t, c.dataObjResolverClient)
	})

	t.Run("reloads the ring configuration from the runtime config", func(t *testing.T) {
		require.NotNil(t, c.Cfg.DataObj.Resolver.Ring.KVStore.Multi.ConfigProvider)
	})
}

func TestDataObjResolverClientWiring(t *testing.T) {
	newLoki := func(t *testing.T, clientEnabled bool) *Loki {
		t.Helper()

		dir := t.TempDir()
		prepareGlobalMetricsRegistry(t)
		cfg := minimalWorkingConfig(t, dir, DataObjMetastore, func(c *Config) {
			c.DataObj.Enabled = true
			c.DataObj.Resolver.Client.Enabled = clientEnabled
			c.DataObj.Resolver.Ring.KVStore.Store = "inmemory"
			c.DataObj.Resolver.Ring.InstanceAddr = localhost
			c.StorageConfig.ObjectStore.Filesystem.Directory = dir
		})
		cfg.RuntimeConfig.LoadPath = []string{filepath.Join(dir, "config.yaml")}
		l, err := New(cfg)
		require.NoError(t, err)

		_, err = l.ModuleManager.InitModuleServices(cfg.Target...)
		require.NoError(t, err)
		t.Cleanup(l.Server.Stop)
		return l
	}

	t.Run("builds the client and reads the ring as a client when the client is enabled", func(t *testing.T) {
		l := newLoki(t, true)

		require.NotNil(t, l.dataObjResolverClient)
		require.NotNil(t, l.dataObjResolverRingManager)
		require.Equal(t, lokiring.ClientMode, l.dataObjResolverRingManager.Mode)
		require.NotNil(t, l.dataObjMetastore)
	})

	t.Run("builds no client and no ring when the client is disabled", func(t *testing.T) {
		l := newLoki(t, false)

		require.Nil(t, l.dataObjResolverClient)
		require.Nil(t, l.dataObjResolverRingManager)
		require.NotNil(t, l.dataObjMetastore)
	})
}

func TestIndexGatewayClientConfig(t *testing.T) {
	for _, tc := range []struct {
		name              string
		mode              indexgateway.Mode
		perIndexOwnership bool
	}{
		{name: "simple mode", mode: indexgateway.SimpleMode},
		{name: "ring mode with per-index ownership", mode: indexgateway.RingMode, perIndexOwnership: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimalWorkingConfig(t, t.TempDir(), Querier)
			cfg.IndexGateway.Mode = tc.mode
			cfg.IndexGateway.Ring.KVStore.Store = "inmemory"
			cfg.IndexGateway.PerIndexOwnership.Enabled = tc.perIndexOwnership
			cfg.SchemaConfig.Configs[0].IndexTables.ShardedPathPrefix = "index_sharded/"
			flagext.DefaultValues(&cfg.StorageConfig.TSDBShipperConfig.IndexGatewayClientConfig)

			c, err := New(cfg)
			require.NoError(t, err)

			services, err := c.ModuleManager.InitModuleServices(Querier)
			defer func() {
				for _, service := range services {
					service.StopAsync()
				}
			}()
			require.NoError(t, err)

			clientCfg := c.Cfg.StorageConfig.TSDBShipperConfig.IndexGatewayClientConfig
			require.False(t, clientCfg.Disabled)
			require.Equal(t, tc.perIndexOwnership, clientCfg.PerIndexOwnership)
		})
	}
}

const localhost = "localhost"

// TestIndexGatewayInterceptorsOrderedBeforeServer is a regression test for a
// bug where initServer was called before initIndexGatewayInterceptors, resulting
// in the interceptors not being effective.
func TestIndexGatewayInterceptorsOrderedBeforeServer(t *testing.T) {
	dir := t.TempDir()
	cfg := minimalWorkingConfig(t, dir, IndexGateway)
	c, err := New(cfg)
	require.NoError(t, err)

	require.Contains(t, c.ModuleManager.DependenciesForModule(Server), IndexGatewayInterceptors,
		"Server must list IndexGatewayInterceptors as a dependency when target=index-gateway")
}

func minimalWorkingConfig(t *testing.T, dir, target string, cfgTransformers ...func(*Config)) Config {
	prepareGlobalMetricsRegistry(t)

	cfg := Config{}
	flagext.DefaultValues(&cfg)

	// Set to 0 to find any free port.
	cfg.Server.HTTPListenPort = 0
	cfg.Server.GRPCListenPort = 0
	cfg.Target = []string{target}

	// This would be overwritten by the default values setting.
	cfg.StorageConfig = storage.Config{
		FSConfig: local.FSConfig{Directory: dir},
		BloomShipperConfig: bloomshipperconfig.Config{
			WorkingDirectory:    []string{filepath.Join(dir, "blooms")},
			DownloadParallelism: 1,
		},
		TSDBShipperConfig: indexshipper.Config{
			ActiveIndexDirectory: filepath.Join(dir, "index"),
			CacheLocation:        filepath.Join(dir, "cache"),
			Mode:                 indexshipper.ModeWriteOnly,
			ResyncInterval:       24 * time.Hour,
			IndexReaderMode:      indexshipper.DefaultIndexReaderMode,
		},
	}

	// Disable some caches otherwise we'll get errors if we don't configure them
	cfg.QueryRange.CacheLabelResults = false
	cfg.QueryRange.CacheSeriesResults = false
	cfg.QueryRange.CacheIndexStatsResults = false
	cfg.QueryRange.CacheVolumeResults = false

	cfg.SchemaConfig = config.SchemaConfig{
		Configs: []config.PeriodConfig{
			{
				IndexType:  types.IndexTypeTSDB,
				ObjectType: types.StorageTypeFileSystem,
				IndexTables: config.IndexPeriodicTableConfig{
					PeriodicTableConfig: config.PeriodicTableConfig{
						Period: time.Hour * 24,
					}},
				Schema: "v11",
				From: config.DayTime{
					Time: model.Now(),
				},
			},
		},
	}

	cfg.Common.InstanceAddr = localhost
	cfg.MemberlistKV.AdvertiseAddr = localhost
	cfg.Ingester.LifecyclerConfig.Addr = localhost
	cfg.Distributor.DistributorRing.InstanceAddr = localhost
	cfg.IndexGateway.Mode = indexgateway.SimpleMode
	cfg.IndexGateway.Ring.InstanceAddr = localhost
	cfg.CompactorConfig.CompactorRing.InstanceAddr = localhost
	cfg.CompactorConfig.WorkingDirectory = filepath.Join(dir, "compactor")

	cfg.Ruler.Ring.InstanceAddr = localhost
	// "local" matches the ruler's local rule-store backend (pkg/ruler/rulestore/local.Name)
	cfg.Ruler.StoreConfig.Type = "local"
	cfg.Ruler.StoreConfig.Local.Directory = dir

	cfg.Common.CompactorAddress = "http://localhost:0"
	cfg.Common.PathPrefix = dir

	for _, transformer := range cfgTransformers {
		if transformer != nil {
			transformer(&cfg)
		}
	}

	return cfg
}

func TestInitPatternIngesterTee(t *testing.T) {
	tests := []struct {
		name           string
		patternEnabled bool
		kafkaIngestion bool
	}{
		{name: "disabled", patternEnabled: false},
		{name: "disabled when the pattern ingester consumes from Kafka", patternEnabled: true, kafkaIngestion: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loki := &Loki{}
			loki.Cfg.Pattern.Enabled = tc.patternEnabled
			loki.Cfg.Pattern.KafkaIngestion.Enabled = tc.kafkaIngestion

			svc, err := loki.initPatternIngesterTee()
			require.NoError(t, err)
			require.Nil(t, svc)
			require.Nil(t, loki.Tee)
		})
	}
}

// Puts both servers and an ingester in the service map, then checks only the
// ingester comes back - if the servers wait on each other, neither shuts down.
func TestServerServicesToWaitFor(t *testing.T) {
	ingester := services.NewIdleService(nil, nil)
	l := &Loki{serviceMap: map[string]services.Service{
		Server:         services.NewIdleService(nil, nil),
		InternalServer: services.NewIdleService(nil, nil),
		Ingester:       ingester,
	}}

	require.Equal(t, []services.Service{ingester}, l.serverServicesToWaitFor())
}

func TestLoglineStoreConfigBorrowsIngesterWindow(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		queryIngestersWithin time.Duration
		want                 time.Duration
	}{
		{name: "querier value", queryIngestersWithin: 3 * time.Hour, want: 3 * time.Hour},
		{name: "unset falls back to default", queryIngestersWithin: 0, want: loglinestore.DefaultQueryIngestersWithin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loki{}
			l.Cfg.Logline.Store.MinDate = "2026-01-01"
			l.Cfg.Querier.QueryIngestersWithin = tc.queryIngestersWithin

			cfg := l.loglineStoreConfig()
			require.Equal(t, tc.want, cfg.QueryIngestersWithin)
			require.Equal(t, "2026-01-01", cfg.MinDate)
			// The shared section stays untouched.
			require.Zero(t, l.Cfg.Logline.Store.QueryIngestersWithin)
		})
	}
}

func TestCompactorAddress(t *testing.T) {
	const (
		ownGRPCAddress = "10.0.0.1:9095"
		mainGRPC       = "loki-main:9095"
		compactorHTTP  = "http://compactor:3100"
	)

	for _, tc := range []struct {
		name        string
		target      []string
		mode        string
		grpcAddress string
		httpAddress string
		want        string
		wantGRPC    bool
		wantErr     bool
	}{
		{
			name:     "all targets with the compactor disabled uses the own address",
			target:   []string{All},
			mode:     compactor.HorizontalScalingModeDisabled,
			want:     ownGRPCAddress,
			wantGRPC: true,
		},
		{
			name:        "all targets with the main compactor uses the own address",
			target:      []string{All},
			mode:        compactor.HorizontalScalingModeMain,
			grpcAddress: mainGRPC,
			want:        ownGRPCAddress,
			wantGRPC:    true,
		},
		{
			name:        "all targets with a worker compactor uses the configured address",
			target:      []string{All},
			mode:        compactor.HorizontalScalingModeWorker,
			grpcAddress: mainGRPC,
			want:        mainGRPC,
			wantGRPC:    true,
		},
		{
			name:    "all targets with a worker compactor requires a configured address",
			target:  []string{All},
			mode:    compactor.HorizontalScalingModeWorker,
			wantErr: true,
		},
		{
			name:        "querier prefers the configured gRPC address",
			target:      []string{Querier},
			mode:        compactor.HorizontalScalingModeDisabled,
			grpcAddress: mainGRPC,
			httpAddress: compactorHTTP,
			want:        mainGRPC,
			wantGRPC:    true,
		},
		{
			name:        "querier falls back to the configured HTTP address",
			target:      []string{Querier},
			mode:        compactor.HorizontalScalingModeDisabled,
			httpAddress: compactorHTTP,
			want:        compactorHTTP,
		},
		{
			name:    "querier requires a configured address",
			target:  []string{Querier},
			mode:    compactor.HorizontalScalingModeDisabled,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var loki Loki
			loki.Cfg.Target = tc.target
			loki.Cfg.Server.GRPCListenAddress = "10.0.0.1"
			loki.Cfg.Server.GRPCListenPort = 9095
			loki.Cfg.CompactorConfig.HorizontalScalingMode = tc.mode
			loki.Cfg.Common.CompactorGRPCAddress = tc.grpcAddress
			loki.Cfg.Common.CompactorAddress = tc.httpAddress

			got, isGRPC, err := loki.compactorAddress()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantGRPC, isGRPC)
		})
	}
}

func TestInitDataObjCache(t *testing.T) {
	t.Run("the caches are limited to 8 MiB and the prefetcher is not limited when the backend has no limit", func(t *testing.T) {
		const defaultMetadataCacheMaxItemBytes = 8 << 20
		prepareGlobalMetricsRegistry(t)

		var prefetcher metadata.PrefetcherConfig
		prefetcher.RegisterFlagsWithPrefix("", flag.NewFlagSet("test", flag.PanicOnError))
		prefetcher.Enabled = true
		prefetcher.MaxRegionBytes = 2 * defaultMetadataCacheMaxItemBytes

		l := &Loki{}
		l.Cfg.DataObj.Enabled = true
		l.Cfg.DataObj.MetadataCache = cache.Config{
			Prefix:        "dataobj.metadata-cache.",
			EmbeddedCache: cache.EmbeddedCacheConfig{Enabled: true, MaxSizeMB: 1, TTL: time.Minute},
		}
		l.Cfg.DataObj.MetadataPrefetcher = prefetcher

		svc, err := l.initDataObjCache()
		require.NoError(t, err, "the prefetcher accepts a max region above the limit of the other caches")
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		defer func() {
			require.NoError(t, services.StopAndAwaitTerminated(t.Context(), svc))
		}()

		require.Equal(t, int64(defaultMetadataCacheMaxItemBytes), l.dataObjIndexCache.MaxItemBytes())
		require.Equal(t, int64(defaultMetadataCacheMaxItemBytes), l.dataObjTOCCache.MaxItemBytes())
	})
}

func TestDataObjResolverModules(t *testing.T) {
	t.Run("builds no ring and no client when data objects are off", func(t *testing.T) {
		l := &Loki{}
		l.Cfg.DataObj.Resolver.Client.Enabled = true

		svc, err := l.initDataObjResolverRing()
		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjResolverRingManager)

		svc, err = l.initDataObjResolverClient()
		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjResolverClient)
	})

	t.Run("builds no ring and no client when the client is off and the target is not the resolver", func(t *testing.T) {
		l := &Loki{}
		l.Cfg.DataObj.Enabled = true
		l.Cfg.Target = []string{Querier}

		svc, err := l.initDataObjResolverRing()
		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjResolverRingManager)

		svc, err = l.initDataObjResolverClient()
		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjResolverClient)
	})

	t.Run("builds no client for the resolver target even when the client is on, because the resolver reads the index objects itself", func(t *testing.T) {
		l := &Loki{}
		l.Cfg.DataObj.Enabled = true
		l.Cfg.DataObj.Resolver.Client.Enabled = true
		l.Cfg.Target = []string{DataObjResolver}

		svc, err := l.initDataObjResolverClient()
		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjResolverClient)
	})

	t.Run("refuses to start the resolver target without data objects", func(t *testing.T) {
		l := &Loki{}
		l.Cfg.Target = []string{DataObjResolver}

		_, err := l.initDataObjResolver()
		require.ErrorContains(t, err, "-dataobj.enabled")
	})
}
