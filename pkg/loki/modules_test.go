package loki

import (
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/server"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/chunkbuilder"
	"github.com/grafana/loki/v3/pkg/compactor"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/distributor"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	loglinestore "github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	bloomshipperconfig "github.com/grafana/loki/v3/pkg/storage/stores/shipper/bloomshipper/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	"github.com/grafana/loki/v3/pkg/storage/types"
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

func TestInitChunkBuilder(t *testing.T) {
	t.Run("fails when the target is selected but not enabled", func(t *testing.T) {
		l := &Loki{}
		_, err := l.initChunkBuilder()
		require.EqualError(t, err, "the chunk-builder target needs -chunk-builder.enabled")
	})

	// newConfig returns the config of an enabled chunk-builder that stores
	// chunks on the filesystem, after parsing args. Topic auto-creation is
	// off, since a Kafka client with it sets the default partition count of
	// whatever broker listens on the default address.
	newConfig := func(t *testing.T, args ...string) Config {
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(fs)
		require.NoError(t, fs.Parse(args))
		cfg.KafkaConfig.AutoCreateTopicEnabled = false
		cfg.ChunkBuilder.Enabled = true
		cfg.ChunkBuilder.Topic = "replay"
		cfg.ChunkBuilder.InstanceID = "chunk-builder-0"
		// The memberlist KV store needs the MemberlistKV module.
		cfg.ChunkBuilder.PartitionRing.KVStore.Store = "inmemory"
		cfg.StorageConfig.FSConfig.Directory = t.TempDir()
		return cfg
	}

	// initChunkBuilder builds the chunk-builder, which fails without a chunk
	// client and an index object client for every schema period. Then it
	// starts the chunk-builder with a canceled context, which fails at once
	// and stops the clients that initChunkBuilder created.
	initChunkBuilder := func(t *testing.T, cfg Config) *Loki {
		// The chunk-builder registers its metrics with the default registerer.
		defaultRegisterer := prometheus.DefaultRegisterer
		prometheus.DefaultRegisterer = prometheus.NewRegistry()
		t.Cleanup(func() { prometheus.DefaultRegisterer = defaultRegisterer })

		l := &Loki{Cfg: cfg, ClientMetrics: storage.NewClientMetrics(), Server: &server.Server{HTTP: mux.NewRouter()}}
		chunkBuilder, err := l.initChunkBuilder()
		require.NoError(t, err)
		require.NotNil(t, chunkBuilder)

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, chunkBuilder.StartAsync(canceled))
		require.Error(t, chunkBuilder.AwaitTerminated(context.Background()))
		return l
	}

	t.Run("creates a chunk client and an index object client for every schema period", func(t *testing.T) {
		cfg := newConfig(t)
		period := func(from, schema string) config.PeriodConfig {
			var day config.DayTime
			require.NoError(t, day.Set(from))
			return config.PeriodConfig{
				From:       day,
				IndexType:  types.IndexTypeTSDB,
				ObjectType: types.StorageTypeFileSystem,
				Schema:     schema,
				IndexTables: config.IndexPeriodicTableConfig{
					PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour},
				},
			}
		}
		cfg.SchemaConfig.Configs = []config.PeriodConfig{period("2020-10-24", "v13"), period("2024-01-01", "v14")}

		initChunkBuilder(t, cfg)
	})

	t.Run("loads the schema periods from the schema config file", func(t *testing.T) {
		// Without the Store module, nothing else loads the file.
		path := filepath.Join(t.TempDir(), "schema.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`
configs:
  - from: "2020-10-24"
    store: tsdb
    object_store: filesystem
    schema: v13
    index:
      prefix: index_
      period: 24h
  - from: "2024-01-01"
    store: tsdb
    object_store: filesystem
    schema: v14
    index:
      prefix: index_
      period: 24h
`), 0o600))

		l := initChunkBuilder(t, newConfig(t, "-schema-config-file="+path))
		require.Len(t, l.Cfg.SchemaConfig.Configs, 2)
	})

	t.Run("defaults the shutdown marker to the path prefix and serves the endpoints", func(t *testing.T) {
		cfg := newConfig(t)
		cfg.SchemaConfig.Configs = []config.PeriodConfig{{
			From:       config.DayTime{Time: model.TimeFromUnix(0)},
			IndexType:  types.IndexTypeTSDB,
			ObjectType: types.StorageTypeFileSystem,
			Schema:     "v13",
			IndexTables: config.IndexPeriodicTableConfig{
				PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour},
			},
		}}
		cfg.Common.PathPrefix = t.TempDir()

		l := initChunkBuilder(t, cfg)
		require.Equal(t, cfg.Common.PathPrefix, l.Cfg.ChunkBuilder.ShutdownMarkerPath, "as the ingester's")

		rec := httptest.NewRecorder()
		l.Server.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chunk-builder/prepare_shutdown", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "unset", rec.Body.String())

		rec = httptest.NewRecorder()
		l.Server.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chunk-builder/prepare_partition_downscale", nil))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "the chunk-builder is not running")
	})
}

func TestInitChunkBuilderPartitionRing(t *testing.T) {
	t.Run("is not created when the chunk-builder is disabled", func(t *testing.T) {
		l := &Loki{}
		svc, err := l.initChunkBuilderPartitionRing()
		require.NoError(t, err)
		require.Nil(t, svc)
	})

	t.Run("is created for a distributor that writes to the chunk-builders", func(t *testing.T) {
		prepareGlobalMetricsRegistry(t)
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-distributor.kafka-partition-ring=chunk-builder"}))
		cfg.ChunkBuilder.PartitionRing.KVStore.Store = "inmemory"

		l := &Loki{Cfg: cfg, Server: &server.Server{HTTP: mux.NewRouter()}}
		svc, err := l.initChunkBuilderPartitionRing()
		require.NoError(t, err)
		require.NotNil(t, svc)
		require.Same(t, l.chunkBuilderPartitionRing, l.distributorPartitionRing())
	})

	t.Run("watches the chunk-builder partition ring and serves its page", func(t *testing.T) {
		prepareGlobalMetricsRegistry(t)
		var cfg Config
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		cfg.RegisterFlags(fs)
		require.NoError(t, fs.Parse(nil))
		cfg.ChunkBuilder.Enabled = true
		cfg.ChunkBuilder.PartitionRing.KVStore.Store = "inmemory"

		l := &Loki{Cfg: cfg, Server: &server.Server{HTTP: mux.NewRouter()}}
		svc, err := l.initChunkBuilderPartitionRing()
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		defer func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), svc)) }()

		// The in-memory KV store is shared within the process, so a partition
		// written under the chunk-builder key reaches the watcher.
		store, err := kv.NewClient(cfg.ChunkBuilder.PartitionRing.KVStore, ring.GetPartitionRingCodec(), nil, log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, store.CAS(t.Context(), chunkbuilder.PartitionRingKey, func(in any) (any, bool, error) {
			desc := ring.GetOrCreatePartitionRingDesc(in)
			desc.AddPartition(7, ring.PartitionActive, time.Now())
			desc.AddOrUpdateOwner("chunk-builder-7", ring.OwnerActive, 7, time.Now())
			return desc, true, nil
		}))
		require.Eventually(t, func() bool {
			return l.chunkBuilderPartitionRing.PartitionRing().PartitionsCount() == 1
		}, 10*time.Second, 10*time.Millisecond)

		rec := httptest.NewRecorder()
		l.Server.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chunk-builder/partition-ring", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "chunk-builder-7")
	})
}

func TestDistributorKafkaPartitionRing(t *testing.T) {
	t.Run("a distributor-only target picks partitions from the chunk-builders' ring", func(t *testing.T) {
		cfg := minimalWorkingConfig(t, t.TempDir(), Distributor, func(c *Config) {
			c.Distributor.KafkaPartitionRing = distributor.KafkaPartitionRingChunkBuilder
			c.Distributor.KafkaEnabled = true
			c.Distributor.IngesterEnabled = false
			c.KafkaConfig.Topic = "replay"
			// A Kafka client with topic auto-creation sets the default
			// partition count of whatever broker listens on the default
			// address.
			c.KafkaConfig.AutoCreateTopicEnabled = false
			c.ChunkBuilder.PartitionRing.KVStore.Store = "inmemory"
		})
		c, err := New(cfg)
		require.NoError(t, err)
		require.Contains(t, c.ModuleManager.DependenciesForModule(Distributor), ChunkBuilderPartitionRing)

		_, err = c.ModuleManager.InitModuleServices(cfg.Target...)
		require.NoError(t, err)
		defer c.Server.Stop()

		require.NotNil(t, c.distributor)
		require.False(t, c.Cfg.ChunkBuilder.Enabled)
		require.NotNil(t, c.chunkBuilderPartitionRing)
		require.Nil(t, c.partitionRing, "the ingesters' partition ring is not needed")
		require.Same(t, c.chunkBuilderPartitionRing, c.distributorPartitionRing())
	})

	t.Run("a distributor that writes to the ingesters does not depend on the chunk-builders' ring", func(t *testing.T) {
		cfg := minimalWorkingConfig(t, t.TempDir(), Distributor)
		c, err := New(cfg)
		require.NoError(t, err)
		require.NotContains(t, c.ModuleManager.DependenciesForModule(Distributor), ChunkBuilderPartitionRing)
		require.Nil(t, c.distributorPartitionRing())
	})

	t.Run("Kafka writes by the ingesters' ring still need Kafka ingestion in the ingester", func(t *testing.T) {
		l := &Loki{}
		l.Cfg.Distributor.KafkaEnabled = true
		l.Cfg.Distributor.KafkaPartitionRing = distributor.KafkaPartitionRingIngester
		_, err := l.initDistributor()
		require.EqualError(t, err, "kafka is enabled in distributor but not in ingester")
	})
}
