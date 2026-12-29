package loki

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/server"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/compactor"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	loglinestore "github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	bloomshipperconfig "github.com/grafana/loki/v3/pkg/storage/stores/shipper/bloomshipper/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
	tsdbindex "github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/storage/types"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"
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

func TestShipperStoreConfigForTargets(t *testing.T) {
	for _, tc := range []struct {
		name               string
		target             []string
		expectedMode       indexshipper.Mode
		expectedQueryStore bool
		expectedAsyncStore bool
	}{
		{name: "all", target: []string{All}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "all with index gateway", target: []string{All, IndexGateway}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "all with bloom planner and builder", target: []string{All, BloomPlanner, BloomBuilder}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "all listed last", target: []string{BloomBuilder, All}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "all with querier", target: []string{All, Querier}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "all with ingester", target: []string{All, Ingester}, expectedMode: indexshipper.ModeReadWrite, expectedQueryStore: true},
		{name: "ingester", target: []string{Ingester}, expectedMode: indexshipper.ModeWriteOnly},
		{name: "querier", target: []string{Querier}, expectedMode: indexshipper.ModeReadOnly, expectedAsyncStore: true},
		{name: "index gateway", target: []string{IndexGateway}, expectedMode: indexshipper.ModeReadOnly},
		{name: "bloom builder", target: []string{BloomBuilder}, expectedMode: indexshipper.ModeReadOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimalWorkingConfig(t, t.TempDir(), All)
			cfg.Target = tc.target
			c := &Loki{Cfg: cfg}

			c.updateConfigForShipperStore()
			require.NoError(t, c.setupAsyncStore())

			require.Equal(t, tc.expectedMode, c.Cfg.StorageConfig.TSDBShipperConfig.Mode)
			require.Equal(t, tc.expectedQueryStore, c.Cfg.Ingester.QueryStore)
			require.Equal(t, tc.expectedAsyncStore, c.Cfg.StorageConfig.EnableAsyncStore)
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

func TestIndexGatewayWaitForIndexPreload(t *testing.T) {
	app, manager, files := startIndexGatewayWithBrokenTenantIndex(t)

	readiness := app.readyHandler(manager, atomic.NewBool(false))
	health := app.grpcHealthCheck(manager)
	status := func() int {
		response := httptest.NewRecorder()
		readiness(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
		return response.Code
	}
	require.Never(t, func() bool { return status() != http.StatusServiceUnavailable }, 250*time.Millisecond, 10*time.Millisecond)
	healthResponse, err := health.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, healthResponse.Status)

	// Repair the tenant index while the gateway is running. The retry must
	// download it successfully before the readiness checks pass.
	require.NoError(t, os.Rename(files.validIndex, files.tenantObject))
	require.Eventually(t, func() bool { return status() == http.StatusOK }, 10*time.Second, 10*time.Millisecond)
	healthResponse, err = health.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, healthResponse.Status)
	require.FileExists(t, files.cachedTenantIndex)
}

func TestIndexGatewayStopsDuringIndexPreload(t *testing.T) {
	app, manager, _ := startIndexGatewayWithBrokenTenantIndex(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	manager.StopAsync()
	require.NoError(t, manager.AwaitStopped(ctx))
	require.Equal(t, services.Terminated, app.serviceMap[Store].State())
	require.Equal(t, services.Terminated, app.serviceMap[IndexGateway].State())
	require.Empty(t, manager.ServicesByState()[services.Failed])
}

type indexPreloadTestFiles struct {
	validIndex        string
	tenantObject      string
	cachedTenantIndex string
}

func startIndexGatewayWithBrokenTenantIndex(t *testing.T) (*Loki, *services.Manager, indexPreloadTestFiles) {
	t.Helper()

	dir := t.TempDir()
	cfg := minimalWorkingConfig(t, dir, IndexGateway)
	cfg.StorageConfig.FSConfig.Directory = filepath.Join(dir, "objects")
	cfg.StorageConfig.TSDBShipperConfig.QueryReadyNumDays = 1
	cfg.StorageConfig.TSDBShipperConfig.DownloadTimeout = time.Minute
	period := &cfg.SchemaConfig.Configs[0]
	period.From.Time = model.TimeFromUnix(0)
	period.IndexTables.Prefix = "index_"
	overrides := filepath.Join(dir, "overrides.yaml")
	require.NoError(t, os.WriteFile(overrides, []byte("overrides:\n  preloaded-tenant:\n    query_ready_index_num_days: 1\n"), 0600))
	cfg.RuntimeConfig.LoadPath = []string{overrides}

	// Put a valid common index and a broken tenant index in the same table.
	// Only the runtime override selects the tenant index for preload.
	now := time.Now()
	tableName := fmt.Sprintf("index_%d", now.Unix()/int64(24*time.Hour/time.Second))
	builder := tsdb.NewBuilder(tsdbindex.FormatV3)
	stamp := model.TimeFromUnix(now.Unix())
	builder.AddSeries(labels.FromStrings("app", "preload-test"), 1, []tsdbindex.ChunkMeta{{MinTime: int64(stamp), MaxTime: int64(stamp)}})
	id, err := builder.Build(t.Context(), dir, func(from, through model.Time, checksum uint32) tsdb.Identifier {
		return tsdb.NewPrefixedIdentifier(tsdb.SingleTenantTSDBIdentifier{
			TS: now, From: from, Through: through, Checksum: checksum,
		}, dir, "")
	})
	require.NoError(t, err)
	indexFile, err := os.ReadFile(id.Path())
	require.NoError(t, err)
	objectsTable := filepath.Join(cfg.StorageConfig.FSConfig.Directory, tableName)
	tenantDir := filepath.Join(objectsTable, "preloaded-tenant")
	require.NoError(t, os.MkdirAll(tenantDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(objectsTable, id.Name()), indexFile, 0600))
	tenantFile := filepath.Join(tenantDir, id.Name())
	// zero out the index file to make it error
	require.NoError(t, os.WriteFile(tenantFile, make([]byte, len(indexFile)), 0600))

	app, err := New(cfg)
	require.NoError(t, err)
	serviceMap, err := app.ModuleManager.InitModuleServices(IndexGateway)
	require.NoError(t, err)
	app.serviceMap = serviceMap
	var allServices []services.Service
	for _, svc := range serviceMap {
		allServices = append(allServices, svc)
	}
	manager, err := services.NewManager(allServices...)
	require.NoError(t, err)
	require.NoError(t, manager.StartAsync(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		manager.StopAsync()
		require.NoError(t, manager.AwaitStopped(ctx))
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, manager.AwaitHealthy(ctx))

	// Wait for the common index download so each test starts during preload.
	cacheTable := filepath.Join(cfg.StorageConfig.TSDBShipperConfig.CacheLocation, tableName)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(cacheTable, id.Name()))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	return app, manager, indexPreloadTestFiles{
		validIndex:        id.Path(),
		tenantObject:      tenantFile,
		cachedTenantIndex: filepath.Join(cacheTable, "preloaded-tenant", id.Name()),
	}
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
		flagext.DefaultValues(&l.Cfg.DataObj.MetadataCache)
		l.Cfg.DataObj.MetadataCache.Prefix = "dataobj.metadata-cache."
		l.Cfg.DataObj.MetadataCache.EmbeddedCache = cache.EmbeddedCacheConfig{Enabled: true, MaxSizeMB: 1, TTL: time.Minute}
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

func TestInitDataObjMetastore(t *testing.T) {
	for _, tc := range []struct {
		name          string
		targets       []string
		wantUserAgent string
	}{
		{
			name:          "names the object storage client after the querier for the querier target",
			targets:       []string{Querier},
			wantUserAgent: "thanos-dataobj-querier/",
		},
		{
			name:          "names the object storage client after the gateway for the dataobj-metastore-gateway target",
			targets:       []string{DataObjMetastoreGateway},
			wantUserAgent: "thanos-dataobj-metastore-gateway/",
		},
		{
			name:          "names the object storage client after the querier when the process runs the querier and the gateway",
			targets:       []string{Querier, DataObjMetastoreGateway},
			wantUserAgent: "thanos-dataobj-querier/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var userAgent atomic.String
			s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				userAgent.Store(r.UserAgent())
				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(s3Server.Close)

			l, err := New(minimalWorkingConfig(t, t.TempDir(), tc.targets[0], func(cfg *Config) {
				cfg.Target = tc.targets
				cfg.DataObj.Enabled = true
				cfg.SchemaConfig.Configs[0].ObjectType = types.StorageTypeS3

				s3Cfg := &cfg.StorageConfig.ObjectStore.S3
				s3Cfg.Endpoint = strings.TrimPrefix(s3Server.URL, "http://")
				s3Cfg.Insecure = true
				s3Cfg.BucketName = "test-bucket"
				s3Cfg.Region = "us-east-1"
				s3Cfg.AccessKeyID = "access-key"
				s3Cfg.SecretAccessKey = flagext.SecretWithValue("secret-key")
			}))
			require.NoError(t, err)

			_, err = l.initDataObjMetastore()
			require.NoError(t, err)
			require.NotNil(t, l.dataObjMetastore)

			_, err = l.dataObjBucket.Exists(t.Context(), "object")
			require.NoError(t, err)
			require.Contains(t, userAgent.Load(), tc.wantUserAgent)
		})
	}

	t.Run("fails when the buffer pool size of the range I/O config is above zero and below the minimum", func(t *testing.T) {
		l, err := New(minimalWorkingConfig(t, t.TempDir(), Querier, func(cfg *Config) {
			cfg.DataObj.Enabled = true
			cfg.DataObj.RangeIOBufferPoolMaxIdleBytes = 1
		}))
		require.NoError(t, err)

		_, err = l.initDataObjMetastore()

		require.EqualError(t, err, "new dataobj range I/O config: creating the range buffer pool: the maximum idle size of a buffer pool is 1 bytes, below the minimum of 65536 bytes")
	})
}

func TestInitDataObjMetastoreGateway(t *testing.T) {
	newTestLokiForDataObjMetastoreGateway := func(t *testing.T, instanceID string) *Loki {
		t.Helper()

		l, err := New(minimalWorkingConfig(t, t.TempDir(), DataObjMetastoreGateway, func(cfg *Config) {
			cfg.DataObj.Enabled = true
			cfg.DataObj.MetastoreGateway.Ring.KVStore.Store = "inmemory"
			cfg.DataObj.MetastoreGateway.Ring.InstanceID = instanceID
		}))
		require.NoError(t, err)
		l.Server = &server.Server{HTTP: mux.NewRouter(), GRPC: grpc.NewServer()}
		l.dataObjMetastore = metastore.NewObjectMetastore(objstore.NewInMemBucket(), metastore.Config{}, nil, prometheus.NewRegistry())
		return l
	}

	t.Run("serves the SectionsFromIndexRuns RPC on the gRPC server and records its requests in the global metrics registry", func(t *testing.T) {
		prepareGlobalMetricsRegistry(t)
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")
		l.Server.GRPC = grpc.NewServer(grpc.ChainStreamInterceptor(middleware.StreamServerUserHeaderInterceptor))
		_, err := l.initDataObjMetastoreGateway()
		require.NoError(t, err)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		go func() { _ = l.Server.GRPC.Serve(listener) }()
		t.Cleanup(l.Server.GRPC.Stop)
		client := gatewaypb.NewDataObjMetastoreGatewayClient(utiltest.DialGRPC(t, listener.Addr().String()))
		req, err := gateway.EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "missing-index-object"}}},
		)
		require.NoError(t, err)

		err = utiltest.RecvAndDiscardAll(client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), "tenant-a"), req))

		require.Error(t, err, "the index object does not exist")
		requests, err := promtest.GatherAndCount(prometheus.DefaultGatherer, "loki_dataobj_metastore_gateway_requests_total")
		require.NoError(t, err)
		require.Equal(t, 1, requests)
	})

	t.Run("returns the gateway service and serves its ring page", func(t *testing.T) {
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")

		svc, err := l.initDataObjMetastoreGateway()

		require.NoError(t, err)
		require.IsType(t, &gateway.Gateway{}, svc)
		rec := httptest.NewRecorder()
		l.Server.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dataobj-metastore-gateway/ring", nil))
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("serves the ring page for a POST request", func(t *testing.T) {
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")

		_, err := l.initDataObjMetastoreGateway()

		require.NoError(t, err)
		rec := httptest.NewRecorder()
		l.Server.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/dataobj-metastore-gateway/ring", nil))
		require.NotEqual(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("serves the ring page on the internal server when it is enabled", func(t *testing.T) {
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")
		l.Cfg.InternalServer.Enable = true
		l.InternalServer = &server.Server{HTTP: mux.NewRouter()}

		_, err := l.initDataObjMetastoreGateway()

		require.NoError(t, err)
		rec := httptest.NewRecorder()
		l.InternalServer.HTTP.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dataobj-metastore-gateway/ring", nil))
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("advertises the gRPC listen port in the ring", func(t *testing.T) {
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")
		l.Cfg.Server.GRPCListenPort = 9095

		_, err := l.initDataObjMetastoreGateway()

		require.NoError(t, err)
		require.Equal(t, 9095, l.Cfg.DataObj.MetastoreGateway.Ring.ListenPort)
	})

	t.Run("gives the ring the memberlist KV when the memberlist module initializes", func(t *testing.T) {
		prepareGlobalMetricsRegistry(t)
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")

		_, err := l.initMemberlistKV()

		require.NoError(t, err)
		require.NotNil(t, l.Cfg.DataObj.MetastoreGateway.Ring.KVStore.MemberlistKV)
	})

	t.Run("gives the ring the runtime config provider when the runtime config module initializes", func(t *testing.T) {
		prepareGlobalMetricsRegistry(t)
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway-0")
		l.Cfg.RuntimeConfig.LoadPath = []string{filepath.Join(t.TempDir(), "config.yaml")}

		_, err := l.initRuntimeConfig()

		require.NoError(t, err)
		require.NotNil(t, l.Cfg.DataObj.MetastoreGateway.Ring.KVStore.Multi.ConfigProvider)
	})

	t.Run("returns an error when the instance ID does not end with a number", func(t *testing.T) {
		l := newTestLokiForDataObjMetastoreGateway(t, "gateway")

		_, err := l.initDataObjMetastoreGateway()

		require.EqualError(t, err, `new dataobj metastore gateway: -dataobj.metastore-gateway.ring.instance-id "gateway" must end with a dash and a number, for example gateway-0`)
	})
}

func TestSetupModuleManager(t *testing.T) {
	t.Run("registers the dataobj-metastore-gateway as a hidden target that depends on the server, the metastore, the runtime config and memberlist", func(t *testing.T) {
		l, err := New(minimalWorkingConfig(t, t.TempDir(), DataObjMetastoreGateway))
		require.NoError(t, err)

		require.True(t, l.ModuleManager.IsTargetableModule(DataObjMetastoreGateway))
		require.False(t, l.ModuleManager.IsUserVisibleModule(DataObjMetastoreGateway))
		require.Equal(t, []string{DataObjCache, DataObjMetastore, DataObjMetastoreGatewayClient, MemberlistKV, RuntimeConfig, Server}, l.ModuleManager.DependenciesForModule(DataObjMetastoreGateway))
	})

	t.Run("registers the dataobj-metastore-gateway-client as a hidden module that the metastore depends on", func(t *testing.T) {
		l, err := New(minimalWorkingConfig(t, t.TempDir(), Querier))
		require.NoError(t, err)

		require.False(t, l.ModuleManager.IsTargetableModule(DataObjMetastoreGatewayClient))
		require.False(t, l.ModuleManager.IsUserVisibleModule(DataObjMetastoreGatewayClient))
		require.Equal(t, []string{MemberlistKV, RuntimeConfig, Server}, l.ModuleManager.DependenciesForModule(DataObjMetastoreGatewayClient))
		require.Contains(t, l.ModuleManager.DependenciesForModule(DataObjMetastore), DataObjMetastoreGatewayClient)
	})
}

func TestInitDataObjMetastoreGatewayClient(t *testing.T) {
	newTestLoki := func(t *testing.T, target string, transform func(*Config)) *Loki {
		t.Helper()

		l, err := New(minimalWorkingConfig(t, t.TempDir(), target, func(cfg *Config) {
			cfg.DataObj.Enabled = true
			cfg.DataObj.Metastore.RemoteSectionsResolver.Enabled = true
			cfg.DataObj.MetastoreGateway.Ring.KVStore.Store = "inmemory"
			cfg.DataObj.MetastoreGateway.Ring.InstanceID = "gateway-0"
			if transform != nil {
				transform(cfg)
			}
		}))
		require.NoError(t, err)
		return l
	}

	t.Run("builds the client for a querier, and the client runs and stops", func(t *testing.T) {
		l := newTestLoki(t, Querier, nil)

		svc, err := l.initDataObjMetastoreGatewayClient()

		require.NoError(t, err)
		require.NotNil(t, svc)
		require.Same(t, svc, l.dataObjMetastoreGatewayClient)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), svc))
	})

	t.Run("builds no client when the client is disabled", func(t *testing.T) {
		l := newTestLoki(t, Querier, func(cfg *Config) { cfg.DataObj.Metastore.RemoteSectionsResolver.Enabled = false })

		svc, err := l.initDataObjMetastoreGatewayClient()

		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjMetastoreGatewayClient)
	})

	t.Run("builds no client when data objects are disabled", func(t *testing.T) {
		l := newTestLoki(t, Querier, func(cfg *Config) { cfg.DataObj.Enabled = false })

		svc, err := l.initDataObjMetastoreGatewayClient()

		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjMetastoreGatewayClient)
	})

	t.Run("builds no client in a process that runs the gateway and no querier", func(t *testing.T) {
		l := newTestLoki(t, DataObjMetastoreGateway, nil)

		svc, err := l.initDataObjMetastoreGatewayClient()

		require.NoError(t, err)
		require.Nil(t, svc)
		require.Nil(t, l.dataObjMetastoreGatewayClient)
	})

	t.Run("builds the client in a process that runs the gateway and a querier", func(t *testing.T) {
		l := newTestLoki(t, Querier, func(cfg *Config) { cfg.Target = []string{Querier, DataObjMetastoreGateway} })

		svc, err := l.initDataObjMetastoreGatewayClient()

		require.NoError(t, err)
		require.NotNil(t, svc)
	})

	t.Run("returns an error when the client config is not valid", func(t *testing.T) {
		l := newTestLoki(t, Querier, func(cfg *Config) { cfg.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = 0 })

		_, err := l.initDataObjMetastoreGatewayClient()

		require.EqualError(t, err, "new dataobj metastore gateway client: create the metastore gateway ring client: -dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0")
	})
}
