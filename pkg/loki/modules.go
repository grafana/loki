package loki

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/NYTimes/gziphandler"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/dns"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/codec"
	"github.com/grafana/dskit/kv/memberlist"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/runtimeconfig"
	"github.com/grafana/dskit/server"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	gerrors "github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/common/model"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"

	"github.com/grafana/loki/v3/pkg/analytics"
	"github.com/grafana/loki/v3/pkg/bloombuild/builder"
	"github.com/grafana/loki/v3/pkg/bloombuild/planner"
	bloomprotos "github.com/grafana/loki/v3/pkg/bloombuild/protos"
	"github.com/grafana/loki/v3/pkg/bloomgateway"
	"github.com/grafana/loki/v3/pkg/chunkbuilder"
	"github.com/grafana/loki/v3/pkg/compactor"
	compactorclient "github.com/grafana/loki/v3/pkg/compactor/client"
	"github.com/grafana/loki/v3/pkg/compactor/client/grpc"
	"github.com/grafana/loki/v3/pkg/compactor/deletion"
	"github.com/grafana/loki/v3/pkg/compactor/generationnumber"
	dataobjbuilder "github.com/grafana/loki/v3/pkg/dataobj/builder"
	"github.com/grafana/loki/v3/pkg/dataobj/explorer"
	"github.com/grafana/loki/v3/pkg/distributor"
	enginecompactor "github.com/grafana/loki/v3/pkg/engine/compactor"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/limits"
	limits_frontend "github.com/grafana/loki/v3/pkg/limits/frontend"
	limitsproto "github.com/grafana/loki/v3/pkg/limits/proto"
	loglinebuilder "github.com/grafana/loki/v3/pkg/logline/builder"
	loglinecompactor "github.com/grafana/loki/v3/pkg/logline/compactor"
	loglinecorrectness "github.com/grafana/loki/v3/pkg/logline/correctness"
	loglinelimits "github.com/grafana/loki/v3/pkg/logline/limits"
	loglinequeryfrontend "github.com/grafana/loki/v3/pkg/logline/queryfrontend"
	loglinescheduler "github.com/grafana/loki/v3/pkg/logline/scheduler"
	loglinestore "github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/lokifrontend/frontend"
	"github.com/grafana/loki/v3/pkg/lokifrontend/frontend/transport"
	"github.com/grafana/loki/v3/pkg/lokifrontend/frontend/v1/frontendv1pb"
	"github.com/grafana/loki/v3/pkg/lokifrontend/frontend/v2/frontendv2pb"
	"github.com/grafana/loki/v3/pkg/pattern"
	"github.com/grafana/loki/v3/pkg/querier"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/tail"
	"github.com/grafana/loki/v3/pkg/ruler"
	base_ruler "github.com/grafana/loki/v3/pkg/ruler/base"
	"github.com/grafana/loki/v3/pkg/ruler/rulestore/local"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/scheduler"
	"github.com/grafana/loki/v3/pkg/scheduler/schedulerpb"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/bucket"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	chunk_util "github.com/grafana/loki/v3/pkg/storage/chunk/client/util"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/bloomshipper"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/util/limiter"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/mempool"
	"github.com/grafana/loki/v3/pkg/util/querylimits"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
	"github.com/grafana/loki/v3/pkg/validation"
)

// The various modules that make up Loki.
const (
	Ring                            = "ring"
	Overrides                       = "overrides"
	OverridesExporter               = "overrides-exporter"
	TenantConfigs                   = "tenant-configs"
	Server                          = "server"
	InternalServer                  = "internal-server"
	Distributor                     = "distributor"
	IngestLimits                    = "ingest-limits"
	IngestLimitsRing                = "ingest-limits-ring"
	IngestLimitsFrontend            = "ingest-limits-frontend"
	IngestLimitsFrontendRing        = "ingest-limits-frontend-ring"
	Ingester                        = "ingester"
	PatternIngester                 = "pattern-ingester"
	PatternRingClient               = "pattern-ring-client"
	PatternIngesterTee              = "pattern-ingester-tee"
	Querier                         = "querier"
	QueryFrontend                   = "query-frontend"
	QueryFrontendTripperware        = "query-frontend-tripperware"
	QueryLimiter                    = "query-limiter"
	QueryLimitsInterceptors         = "query-limits-interceptors"
	QueryLimitsTripperware          = "query-limits-tripperware"
	Store                           = "store"
	RulerStorage                    = "ruler-storage"
	Ruler                           = "ruler"
	RuleEvaluator                   = "rule-evaluator"
	Compactor                       = "compactor"
	IndexGateway                    = "index-gateway"
	IndexGatewayRing                = "index-gateway-ring"
	IndexGatewayInterceptors        = "index-gateway-interceptors"
	BloomStore                      = "bloom-store"
	BloomGateway                    = "bloom-gateway"
	BloomGatewayClient              = "bloom-gateway-client"
	BloomPlanner                    = "bloom-planner"
	BloomBuilder                    = "bloom-builder"
	QueryScheduler                  = "query-scheduler"
	QuerySchedulerRing              = "query-scheduler-ring"
	IngesterQuerier                 = "ingester-querier"
	IngesterGRPCInterceptors        = "ingester-grpc-interceptors"
	RuntimeConfig                   = "runtime-config"
	MemberlistKV                    = "memberlist-kv"
	Analytics                       = "analytics"
	CacheGenerationLoader           = "cache-generation-loader"
	PartitionRing                   = "partition-ring"
	DataObjExplorer                 = "dataobj-explorer"
	DataObjCache                    = "dataobj-cache"
	DataObjMetastore                = "dataobj-metastore"
	DataObjBuilder                  = "dataobj-builder"
	DataObjCompactionPlanner        = "dataobj-compaction-planner"
	DataObjCompactionWorker         = "dataobj-compaction-worker"
	ScratchStore                    = "scratch-store"
	LoglineIndexBuilder             = "logline-index-builder"
	LoglineBuilderPartitionRing     = "logline-index-builder-partition-ring"
	LoglineQueryFrontendTripperware = "logline-query-frontend-tripperware"
	LoglineCorrectness              = "logline-correctness"
	LoglineScheduler                = "logline-scheduler"
	LoglineCompactor                = "logline-compactor"
	ChunkBuilder                    = "chunk-builder"
	ChunkBuilderPartitionRing       = "chunk-builder-partition-ring"
	All                             = "all"
	AuthMiddleware                  = "auth-middleware"
	LabelAccess                     = "label-access"
	LabelAccessUserIDTransformer    = "label-access-user-id-transformer"
	LabelAccessInterceptors         = "label-access-interceptors"
	LabelAccessStoreWrapper         = "label-access-store-wrapper"
	LabelAccessIngesterWrapper      = "label-access-ingester-wrapper"
	LabelAccessTripperware          = "label-access-tripperware"
	Filterers                       = "filterers"
	AuthTripperware                 = "auth-tripperware"
)

const (
	schedulerRingKey    = "scheduler"
	indexGatewayRingKey = "index-gateway"
	bloomGatewayRingKey = "bloom-gateway"
)

// Builds a slice of services to wait for, except the other server,
// as they would deadlock and wait on each other.
func (t *Loki) serverServicesToWaitFor() []services.Service {
	svs := []services.Service(nil)
	for m, s := range t.serviceMap {
		if m != Server && m != InternalServer {
			svs = append(svs, s)
		}
	}
	return svs
}

func (t *Loki) initServer() (services.Service, error) {
	prometheus.MustRegister(version.NewCollector(constants.Loki))
	// unregister default go collector
	prometheus.Unregister(collectors.NewGoCollector())
	// register collector with additional metrics
	prometheus.MustRegister(collectors.NewGoCollector(
		collectors.WithGoCollectorRuntimeMetrics(collectors.MetricsAll),
	))

	// Loki handles signals on its own.
	DisableSignalHandling(&t.Cfg.Server)

	t.Metrics = server.NewServerMetrics(t.Cfg.Server)
	serv, err := server.NewWithMetrics(t.Cfg.Server, t.Metrics)
	if err != nil {
		return nil, err
	}

	t.Server = serv

	s := NewServerService(t.Server, t.serverServicesToWaitFor)

	// Best effort to propagate the org ID from the start.
	h := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !t.Cfg.AuthEnabled {
				next.ServeHTTP(w, r.WithContext(user.InjectOrgID(r.Context(), t.Cfg.NoAuthTenant)))
				return
			}

			_, ctx, _ := user.ExtractOrgIDFromHTTPRequest(r)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}(t.Server.HTTPServer.Handler)

	t.Server.HTTPServer.Handler = middleware.Merge(serverutil.RecoveryHTTPMiddleware).Wrap(h)
	serverutil.EnableUnencryptedHTTP2(t.Server.HTTPServer)

	if t.Cfg.Server.HTTPListenPort == 0 {
		t.Cfg.Server.HTTPListenPort = portFromAddr(t.Server.HTTPListenAddr().String())
	}

	if t.Cfg.Server.GRPCListenPort == 0 {
		t.Cfg.Server.GRPCListenPort = portFromAddr(t.Server.GRPCListenAddr().String())
	}

	return s, nil
}

func portFromAddr(addr string) int {
	parts := strings.Split(addr, ":")
	port := parts[len(parts)-1]
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return portNumber
}

func (t *Loki) initInternalServer() (services.Service, error) {
	// Loki handles signals on its own.
	DisableSignalHandling(&t.Cfg.InternalServer.Config)
	serv, err := server.New(t.Cfg.InternalServer.Config)
	if err != nil {
		return nil, err
	}

	t.InternalServer = serv

	s := NewServerService(t.InternalServer, t.serverServicesToWaitFor)

	return s, nil
}

func (t *Loki) initRing() (_ services.Service, err error) {
	t.ring, err = ring.New(t.Cfg.Ingester.LifecyclerConfig.RingConfig, "ingester", ingester.RingKey, util_log.Logger, prometheus.WrapRegistererWithPrefix(t.Cfg.MetricsNamespace+"_", prometheus.DefaultRegisterer))
	if err != nil {
		return
	}
	t.Server.HTTP.Path("/ring").Methods("GET", "POST").Handler(t.ring)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/ring").Methods("GET", "POST").Handler(t.ring)
	}
	return t.ring, nil
}

func (t *Loki) initRuntimeConfig() (services.Service, error) {
	if len(t.Cfg.RuntimeConfig.LoadPath) == 0 {
		// no need to initialize module if load path is empty
		return nil, nil
	}

	t.Cfg.RuntimeConfig.Loader = loadRuntimeConfig

	// make sure to set default limits before we start loading configuration into memory
	validation.SetDefaultLimitsForYAMLUnmarshalling(t.Cfg.LimitsConfig)
	runtime.SetDefaultLimitsForYAMLUnmarshalling(t.Cfg.OperationalConfig)

	var err error
	t.runtimeConfig, err = runtimeconfig.New(t.Cfg.RuntimeConfig, "loki", prometheus.WrapRegistererWithPrefix("loki_", prometheus.DefaultRegisterer), util_log.Logger)
	t.TenantLimits = newtenantLimitsFromRuntimeConfig(t.runtimeConfig)

	// Update config fields using runtime config. Only if multiKV is used for given ring these returned functions will be
	// called and register the listener.

	// By doing the initialization here instead of per-module init function, we avoid the problem
	// of projects based on Loki forgetting the wiring if they override module's init method (they also don't have access to private symbols).
	t.Cfg.CompactorConfig.CompactorRing.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.Distributor.DistributorRing.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.IndexGateway.Ring.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.Ingester.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.QueryScheduler.SchedulerRing.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.Ruler.Ring.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.IngestLimits.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)
	t.Cfg.IngestLimitsFrontend.LifecyclerConfig.RingConfig.KVStore.Multi.ConfigProvider = multiClientRuntimeConfigChannel(t.runtimeConfig)

	return t.runtimeConfig, err
}

func (t *Loki) initOverrides() (_ services.Service, err error) {
	if t.Cfg.LimitsConfig.IndexGatewayShardSize == 0 {
		t.Cfg.LimitsConfig.IndexGatewayShardSize = t.Cfg.IndexGateway.Ring.ReplicationFactor
	}
	t.Overrides, err = validation.NewOverrides(t.Cfg.LimitsConfig, t.TenantLimits)
	// overrides are not a service, since they don't have any operational state.
	return nil, err
}

func (t *Loki) initOverridesExporter() (services.Service, error) {
	if t.Cfg.isTarget(OverridesExporter) && t.TenantLimits == nil || t.Overrides == nil {
		// This target isn't enabled by default ("all") and requires per-tenant limits to run.
		return nil, errors.New("overrides-exporter has been enabled, but no runtime configuration file was configured")
	}

	exporter := validation.NewOverridesExporter(t.Overrides)
	prometheus.MustRegister(exporter)

	// The overrides-exporter has no state and reads overrides for runtime configuration each time it
	// is collected so there is no need to return any service.
	return nil, nil
}

func (t *Loki) initTenantConfigs() (_ services.Service, err error) {
	t.tenantConfigs, err = runtime.NewTenantConfigs(newTenantConfigProvider(t.runtimeConfig))
	// tenantConfigs are not a service, since they don't have any operational state.
	return nil, err
}

func (t *Loki) initDistributor() (services.Service, error) {
	t.Cfg.Distributor.KafkaConfig = t.Cfg.KafkaConfig

	if t.Cfg.Distributor.KafkaEnabled && !t.Cfg.Ingester.KafkaIngestion.Enabled {
		return nil, errors.New("kafka is enabled in distributor but not in ingester")
	}

	// Add ingestion policy interceptors to ingester client
	t.Cfg.IngesterClient.GRPCUnaryClientInterceptors = append(
		t.Cfg.IngesterClient.GRPCUnaryClientInterceptors,
		validation.ClientIngestionPolicyInterceptor,
	)
	t.Cfg.IngesterClient.GRCPStreamClientInterceptors = append(
		t.Cfg.IngesterClient.GRCPStreamClientInterceptors,
		validation.StreamClientIngestionPolicyInterceptor,
	)

	var err error
	logger := log.With(util_log.Logger, "component", "distributor")
	t.distributor, err = distributor.New(
		t.Cfg.Distributor,
		t.Cfg.Ingester,
		t.Cfg.IngesterClient,
		t.tenantConfigs,
		t.ring,
		t.partitionRing,
		t.Overrides,
		prometheus.DefaultRegisterer,
		t.Cfg.MetricsNamespace,
		t.Tee,
		t.UsageTracker,
		t.Cfg.IngestLimitsFrontendClient,
		t.ingestLimitsFrontendRing,
		t.Cfg.IngestLimits.NumPartitions,
		logger,
	)
	if err != nil {
		return nil, err
	}

	// Register the distributor to receive Push requests over GRPC
	// EXCEPT when running with `-target=all` or `-target=` contains `ingester`
	if !t.Cfg.isTarget(All) && !t.Cfg.isTarget(Ingester) {
		logproto.RegisterPusherServer(t.Server.GRPC, t.distributor)
	}

	httpPushHandlerMiddleware := middleware.Merge(
		serverutil.RecoveryHTTPMiddleware,
		t.HTTPAuthMiddleware,
		validation.NewIngestionPolicyMiddleware(util_log.Logger),
	)

	lokiPushHandler := httpPushHandlerMiddleware.Wrap(http.HandlerFunc(t.distributor.PushHandler))
	otlpPushHandler := httpPushHandlerMiddleware.Wrap(http.HandlerFunc(t.distributor.OTLPPushHandler))

	t.Server.HTTP.Path("/distributor/ring").Methods("GET", "POST").Handler(t.distributor)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/distributor/ring").Methods("GET", "POST").Handler(t.distributor)
	}

	t.Server.HTTP.Path(constants.PathPromPush).Methods("POST").Handler(lokiPushHandler)
	t.Server.HTTP.Path(constants.PathLokiPush).Methods("POST").Handler(lokiPushHandler)
	t.Server.HTTP.Path("/otlp/v1/logs").Methods("POST").Handler(otlpPushHandler)
	return t.distributor, nil
}

func (t *Loki) initIngestLimitsRing() (_ services.Service, err error) {
	if !t.Cfg.IngestLimits.Enabled {
		return nil, nil
	}

	reg := prometheus.WrapRegistererWithPrefix(t.Cfg.MetricsNamespace+"_", prometheus.DefaultRegisterer)

	t.ingestLimitsRing, err = ring.New(
		t.Cfg.IngestLimits.LifecyclerConfig.RingConfig,
		limits.RingName,
		limits.RingKey,
		util_log.Logger,
		reg,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create %s ring: %w", limits.RingName, err)
	}

	t.Server.HTTP.Path("/ingest-limits/ring").Methods("GET", "POST").Handler(t.ingestLimitsRing)
	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/ingest-limits/ring").Methods("GET", "POST").Handler(t.ingestLimitsRing)
	}

	return t.ingestLimitsRing, nil
}

func (t *Loki) initIngestLimits() (services.Service, error) {
	if !t.Cfg.IngestLimits.Enabled {
		return nil, nil
	}

	t.Cfg.IngestLimits.LifecyclerConfig.ListenPort = t.Cfg.Server.GRPCListenPort
	t.Cfg.IngestLimits.KafkaConfig = t.Cfg.KafkaConfig

	ingestLimits, err := limits.New(
		t.Cfg.IngestLimits,
		t.Overrides,
		util_log.Logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}
	t.ingestLimits = ingestLimits

	limitsproto.RegisterIngestLimitsServer(t.Server.GRPC, ingestLimits)

	// Register HTTP handler for metadata
	t.Server.HTTP.Path("/ingest-limits/usage/{tenant}").Methods("GET").Handler(ingestLimits)

	return ingestLimits, nil
}

func (t *Loki) initIngestLimitsFrontendRing() (_ services.Service, err error) {
	if !t.Cfg.IngestLimits.Enabled {
		return nil, nil
	}

	reg := prometheus.WrapRegistererWithPrefix(t.Cfg.MetricsNamespace+"_", prometheus.DefaultRegisterer)

	if t.ingestLimitsFrontendRing, err = ring.New(
		t.Cfg.IngestLimitsFrontend.LifecyclerConfig.RingConfig,
		limits_frontend.RingName,
		limits_frontend.RingKey,
		util_log.Logger,
		reg,
	); err != nil {
		return nil, fmt.Errorf("failed to create %s ring: %w", limits_frontend.RingName, err)
	}

	t.Server.HTTP.Path("/ingest-limits-frontend/ring").
		Methods("GET", "POST").
		Handler(t.ingestLimitsFrontendRing)
	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/ingest-limits-frontend/ring").
			Methods("GET", "POST").
			Handler(t.ingestLimitsFrontendRing)
	}

	return t.ingestLimitsFrontendRing, nil
}

func (t *Loki) initIngestLimitsFrontend() (services.Service, error) {
	if !t.Cfg.IngestLimits.Enabled {
		return nil, nil
	}

	// Members of the ring are expected to listen on their gRPC server port.
	t.Cfg.IngestLimitsFrontend.LifecyclerConfig.ListenPort = t.Cfg.Server.GRPCListenPort

	logger := log.With(util_log.Logger, "component", "ingest-limits-frontend")
	ingestLimitsFrontend, err := limits_frontend.New(
		t.Cfg.IngestLimitsFrontend,
		limits.RingName,
		t.ingestLimitsRing,
		logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}
	t.ingestLimitsFrontend = ingestLimitsFrontend
	limitsproto.RegisterIngestLimitsFrontendServer(t.Server.GRPC, ingestLimitsFrontend)

	// Register HTTP handler to check if a tenant exceeds limits
	// Returns a JSON response for the frontend to display which
	// streams are rejected.
	t.Server.HTTP.Path("/ingest-limits/exceeds-limits").Methods("POST").Handler(ingestLimitsFrontend)

	return ingestLimitsFrontend, nil
}

func (t *Loki) initQuerier() (services.Service, error) {
	logger := log.With(util_log.Logger, "component", "querier")
	if t.Cfg.Ingester.QueryStoreMaxLookBackPeriod != 0 {
		t.Cfg.Querier.IngesterQueryStoreMaxLookback = t.Cfg.Ingester.QueryStoreMaxLookBackPeriod
	}

	// Use Pattern ingester RetainFor value to determine when to query pattern ingesters
	t.Cfg.Querier.QueryPatternIngestersWithin = t.Cfg.Pattern.RetainFor

	// Querier worker's max concurrent must be the same as the querier setting
	t.Cfg.Worker.MaxConcurrent = t.Cfg.Querier.MaxConcurrent
	deleteStore, err := t.deleteRequestsClient("querier", t.Overrides)
	if err != nil {
		return nil, err
	}

	var loglineStore *loglinestore.Store
	if t.Cfg.Logline.Query.Enabled {
		// Query-frontend tripperware also constructs a store. Distinct
		// component labels let both register metrics in a single binary.
		loglineStore, err = loglinestore.New(
			context.Background(),
			t.Cfg.SchemaConfig,
			t.Cfg.StorageConfig.ObjectStore,
			t.loglineStoreConfig(),
			logger,
			prometheus.WrapRegistererWith(prometheus.Labels{"component": "querier"}, prometheus.DefaultRegisterer),
		)
		if err != nil {
			return nil, err
		}
	}

	// dataObjStore stays a nil interface when data objects are disabled, so the querier sees no
	// data-object store.
	var dataObjStore querier.Store
	if t.dataObjMetastore != nil {
		var storeOpts []querier.DataObjStoreOption

		if t.lbacChunkFilterer != nil {
			storeOpts = append(storeOpts, querier.WithDataObjStreamFilterer(t.lbacChunkFilterer))
		}

		if t.dataObjLogsCache != nil {
			storeOpts = append(storeOpts, querier.WithDataObjMetadataCache(t.dataObjLogsCache))
		}

		// The prefetcher serves the metadata of log objects. Index objects and ToCs use their own caches.
		if t.dataObjMetadataPrefetcher != nil {
			storeOpts = append(storeOpts, querier.WithDataObjMetadataPrefetcher(t.dataObjMetadataPrefetcher))
		}

		dataObjStore, err = querier.NewDataObjStore(t.Store, t.dataObjBucket, t.dataObjMetastore, prometheus.DefaultRegisterer, storeOpts...)
		if err != nil {
			return nil, err
		}
	}

	t.Querier, err = querier.New(
		t.Cfg.Querier,
		t.Store,
		dataObjStore,
		t.ingesterQuerier,
		t.Overrides,
		deleteStore,
		logger,
		loglineStore,
		t.Cfg.Logline.Index.NgramLength,
		t.Cfg.Logline.Query.MaxHintParallel,
	)
	if err != nil {
		return nil, err
	}

	if t.Cfg.Pattern.Enabled {
		patternQuerier, err := pattern.NewIngesterQuerier(t.Cfg.Pattern, t.PatternRingClient, t.Cfg.MetricsNamespace, prometheus.DefaultRegisterer, util_log.Logger)
		if err != nil {
			return nil, err
		}
		t.Querier.WithPatternQuerier(patternQuerier)
	}

	if t.Cfg.Querier.MultiTenantQueriesEnabled {
		t.Querier = querier.NewMultiTenantQuerier(t.Querier, util_log.Logger)
	}

	querierWorkerServiceConfig := querier.WorkerServiceConfig{
		AllEnabled:            t.Cfg.isTarget(All),
		GrpcListenAddress:     t.Cfg.Server.GRPCListenAddress,
		GrpcListenPort:        t.Cfg.Server.GRPCListenPort,
		QuerierWorkerConfig:   &t.Cfg.Worker,
		QueryFrontendEnabled:  t.Cfg.isTarget(QueryFrontend),
		QuerySchedulerEnabled: t.Cfg.isTarget(QueryScheduler),
		SchedulerRing:         scheduler.SafeReadRing(t.Cfg.QueryScheduler, t.querySchedulerRingManager),
	}

	toMerge := []middleware.Interface{
		httpreq.ExtractQueryMetricsMiddleware(),
		httpreq.ExtractQueryTagsMiddleware(),
		// Propagate all headers but the authorization header to avoid security issues.
		httpreq.PropagateAllHeadersMiddleware(httpreq.AuthorizationHeader),
		serverutil.RecoveryHTTPMiddleware,
		t.HTTPAuthMiddleware,
		serverutil.NewPrepopulateMiddleware(),
	}

	t.querierAPI = querier.NewQuerierAPI(t.Cfg.Querier, t.Querier, t.Overrides, logger)

	indexStatsHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.IndexStats", t.Overrides)
	indexShardsHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.IndexShards", t.Overrides)
	volumeHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.VolumeInstant", t.Overrides)
	volumeRangeHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.VolumeRange", t.Overrides)
	seriesHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.Series", t.Overrides)

	if t.supportIndexDeleteRequest() && t.Cfg.CompactorConfig.RetentionEnabled {
		toMerge = append(
			toMerge,
			queryrangebase.CacheGenNumberHeaderSetterMiddleware(t.cacheGenerationLoader),
		)

		indexStatsHTTPMiddleware = middleware.Merge(
			queryrangebase.CacheGenNumberHeaderSetterMiddleware(t.cacheGenerationLoader),
			indexStatsHTTPMiddleware,
		)

		volumeHTTPMiddleware = middleware.Merge(
			queryrangebase.CacheGenNumberHeaderSetterMiddleware(t.cacheGenerationLoader),
			volumeHTTPMiddleware,
		)

		volumeRangeHTTPMiddleware = middleware.Merge(
			queryrangebase.CacheGenNumberHeaderSetterMiddleware(t.cacheGenerationLoader),
			volumeRangeHTTPMiddleware,
		)
	}

	labelsHTTPMiddleware := querier.WrapQuerySpanAndTimeout("query.Label", t.Overrides)

	if t.Cfg.Querier.PerRequestLimitsEnabled {
		toMerge = append(
			toMerge,
			querylimits.NewQueryLimitsMiddleware(log.With(util_log.Logger, "component", "query-limits-middleware")),
		)
		labelsHTTPMiddleware = middleware.Merge(
			querylimits.NewQueryLimitsMiddleware(log.With(util_log.Logger, "component", "query-limits-middleware")),
			labelsHTTPMiddleware,
		)
	}

	httpMiddleware := middleware.Merge(toMerge...)

	handler := querier.NewQuerierHandler(t.querierAPI)
	httpHandler := querier.NewQuerierHTTPHandler(handler)

	// If the querier is running standalone without the query-frontend or query-scheduler, we must register the internal
	// HTTP handler externally (as it's the only handler that needs to register on querier routes) and provide the
	// external Loki Server HTTP handler to the frontend worker to ensure requests it processes use the default
	// middleware instrumentation.
	if querierWorkerServiceConfig.QuerierRunningStandalone() {
		labelsHTTPMiddleware = middleware.Merge(httpMiddleware, labelsHTTPMiddleware)
		indexStatsHTTPMiddleware = middleware.Merge(httpMiddleware, indexStatsHTTPMiddleware)
		indexShardsHTTPMiddleware = middleware.Merge(httpMiddleware, indexShardsHTTPMiddleware)
		volumeHTTPMiddleware = middleware.Merge(httpMiddleware, volumeHTTPMiddleware)
		volumeRangeHTTPMiddleware = middleware.Merge(httpMiddleware, volumeRangeHTTPMiddleware)
		seriesHTTPMiddleware = middleware.Merge(httpMiddleware, seriesHTTPMiddleware)

		// First, register the internal querier handler with the external HTTP server
		router := t.Server.HTTP
		if t.Cfg.Server.PathPrefix != "" {
			router = router.PathPrefix(t.Cfg.Server.PathPrefix).Subrouter()
		}

		router.Path(constants.PathLokiQueryRange).Methods("GET", "POST").Handler(
			middleware.Merge(
				httpMiddleware,
				querier.WrapQuerySpanAndTimeout("query.RangeQuery", t.Overrides),
			).Wrap(httpHandler),
		)

		router.Path(constants.PathLokiQuery).Methods("GET", "POST").Handler(
			middleware.Merge(
				httpMiddleware,
				querier.WrapQuerySpanAndTimeout("query.InstantQuery", t.Overrides),
			).Wrap(httpHandler),
		)

		router.Path(constants.PathLokiLabel).Methods("GET", "POST").Handler(labelsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiLabels).Methods("GET", "POST").Handler(labelsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiLabelNameValues).Methods("GET", "POST").Handler(labelsHTTPMiddleware.Wrap(httpHandler))

		router.Path(constants.PathLokiSeries).Methods("GET", "POST").Handler(seriesHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiIndexStats).Methods("GET", "POST").Handler(indexStatsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiIndexShards).Methods("GET", "POST").Handler(indexShardsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiIndexVolume).Methods("GET", "POST").Handler(volumeHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiIndexVolumeRange).Methods("GET", "POST").Handler(volumeRangeHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathLokiPatterns).Methods("GET", "POST").Handler(httpHandler)

		router.Path(constants.PathPromQuery).Methods("GET", "POST").Handler(
			middleware.Merge(
				httpMiddleware,
				querier.WrapQuerySpanAndTimeout("query.LogQuery", t.Overrides),
			).Wrap(httpHandler),
		)

		router.Path(constants.PathPromLabel).Methods("GET", "POST").Handler(labelsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathPromLabelNameValues).Methods("GET", "POST").Handler(labelsHTTPMiddleware.Wrap(httpHandler))
		router.Path(constants.PathPromSeries).Methods("GET", "POST").Handler(seriesHTTPMiddleware.Wrap(httpHandler))
	}

	// We always want to register tail routes externally, tail requests are different from normal queries, they
	// are HTTP requests that get upgraded to websocket requests and need to be handled/kept open by the Queriers.
	// The frontend has code to proxy these requests, however when running in the same processes
	// (such as target=All) we don't want the frontend to proxy and instead we want the Queriers
	// to directly register these routes.
	// In practice this means we always want the queriers to register the tail routes externally, when a querier
	// is standalone ALL routes are registered externally, and when it's in the same process as a frontend,
	// we disable the proxying of the tail routes in initQueryFrontend() and we still want these routes regiestered
	// on the external router.
	tailQuerier := tail.NewQuerier(t.ingesterQuerier, t.Querier, deleteStore, t.Overrides, t.Cfg.Querier.TailMaxDuration, tail.NewMetrics(prometheus.DefaultRegisterer), log.With(util_log.Logger, "component", "tail-querier"))
	t.Server.HTTP.Path(constants.PathLokiTail).Methods("GET", "POST").Handler(httpMiddleware.Wrap(http.HandlerFunc(tailQuerier.TailHandler)))
	t.Server.HTTP.Path(constants.PathPromTail).Methods("GET", "POST").Handler(httpMiddleware.Wrap(http.HandlerFunc(tailQuerier.TailHandler)))

	internalMiddlewares := []queryrangebase.Middleware{
		serverutil.RecoveryMiddleware,
		queryrange.Instrument{Metrics: t.Metrics},
		queryrange.Tracer{},
	}
	if t.supportIndexDeleteRequest() && t.Cfg.CompactorConfig.RetentionEnabled {
		internalMiddlewares = append(
			internalMiddlewares,
			queryrangebase.CacheGenNumberContextSetterMiddleware(t.cacheGenerationLoader),
		)
	}
	internalHandler := queryrangebase.MergeMiddlewares(internalMiddlewares...).Wrap(handler)

	svc, err := querier.InitWorkerService(
		logger,
		querierWorkerServiceConfig,
		prometheus.DefaultRegisterer,
		internalHandler,
		t.Codec,
	)
	if err != nil {
		return nil, err
	}

	if svc != nil {
		svc.AddListener(newStopListener(deleteStore.Stop))
	}
	return withLoglineStorePolling(loglineStore, svc)
}

// withLoglineStorePolling starts catalog polling on the querier store so the
// metadata cache's PollNotify loop can evict IDs that leave the snapshot. The
// poller is loglinestore.NewPollingService, same helper the query-frontend uses. The
// wrap below is querier-only: this module already returns the worker.
func withLoglineStorePolling(loglineStore *loglinestore.Store, svc services.Service) (services.Service, error) {
	if loglineStore == nil {
		return svc, nil
	}

	storeSvc := loglinestore.NewPollingService(loglineStore, "querier-logline-store", nil)

	if svc == nil {
		return storeSvc, nil
	}

	w := services.NewFailureWatcher()
	w.WatchService(storeSvc)
	w.WatchService(svc)

	return services.NewBasicService(
		func(ctx context.Context) error {
			if err := services.StartAndAwaitRunning(ctx, storeSvc); err != nil {
				return err
			}
			return services.StartAndAwaitRunning(ctx, svc)
		},
		func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return nil
			case err := <-w.Chan():
				return err
			}
		},
		func(_ error) error {
			defer w.Close()
			err := services.StopAndAwaitTerminated(context.Background(), svc)
			if stopErr := services.StopAndAwaitTerminated(context.Background(), storeSvc); err == nil {
				err = stopErr
			}
			return err
		},
	), nil
}

// initDataObjCache builds the metadata caches of the data objects and, when enabled, the metadata prefetcher. They share
// one backend. The prefetcher serves the log objects when enabled. Otherwise the logs cache does. It returns no service
// when data objects are disabled or no cache is configured.
func (t *Loki) initDataObjCache() (services.Service, error) {
	if !t.Cfg.DataObj.Enabled || !cache.IsCacheConfigured(t.Cfg.DataObj.MetadataCache) {
		return nil, nil
	}

	logger := log.With(util_log.Logger, "component", "querier")

	backend, maxItemBytes, err := metadata.NewBackend(t.Cfg.DataObj.MetadataCache, prometheus.DefaultRegisterer, logger)
	if err != nil {
		return nil, fmt.Errorf("creating data object metadata cache: %w", err)
	}

	if t.Cfg.DataObj.MetadataPrefetcher.Enabled {
		t.dataObjMetadataPrefetcher, err = metadata.NewCachedPrefetcher(backend, maxItemBytes, t.Cfg.DataObj.MetadataPrefetcher, prometheus.DefaultRegisterer, logger)
		if err != nil {
			backend.Stop()
			return nil, err
		}
	}

	// The prefetcher takes the limit of the backend as it is, where zero means no limit, because it bounds its items by
	// max_region_bytes. The other caches need a limit: the decoder reads no more than the limit of a cache in bytes of
	// metadata for an item, and the bound also stops a corrupt layout from driving a huge allocation. They use 8 MiB
	// when the backend has none.
	metadataCacheMaxItemBytes := maxItemBytes
	if metadataCacheMaxItemBytes <= 0 {
		metadataCacheMaxItemBytes = 8 << 20
	}

	cacheMetrics := metadata.NewCacheMetrics(prometheus.DefaultRegisterer)
	t.dataObjIndexCache = metadata.NewCache(backend, metadataCacheMaxItemBytes, metadata.KindIndexCache, cacheMetrics, logger)
	t.dataObjTOCCache = metadata.NewCache(backend, metadataCacheMaxItemBytes, metadata.KindTOCCache, cacheMetrics, logger)
	if t.dataObjMetadataPrefetcher == nil {
		t.dataObjLogsCache = metadata.NewCache(backend, metadataCacheMaxItemBytes, metadata.KindLogsCache, cacheMetrics, logger)
	}

	// The modules that use the caches depend on this one, so they stop before it. The backend ignores a repeated Stop.
	return services.NewIdleService(nil, func(error) error {
		t.dataObjIndexCache.Stop()
		t.dataObjTOCCache.Stop()
		if t.dataObjLogsCache != nil {
			t.dataObjLogsCache.Stop()
		}
		if t.dataObjMetadataPrefetcher != nil {
			t.dataObjMetadataPrefetcher.Stop()
		}
		return nil
	}), nil
}

// initDataObjMetastore builds the metastore of the data objects. The metastore is also a service, which refreshes its
// ToCs. It returns no service when data objects are disabled.
func (t *Loki) initDataObjMetastore() (services.Service, error) {
	if !t.Cfg.DataObj.Enabled {
		return nil, nil
	}

	bucket, err := t.getDataObjBucket("dataobj-querier")
	if err != nil {
		return nil, err
	}

	// A nil cache must not reach WithIndexMetadataCache: it takes an interface, so it would hold a typed nil pointer.
	metastoreOpts := []metastore.ObjectMetastoreOption{metastore.WithTOCResolverCache(t.dataObjTOCCache)}
	if t.dataObjIndexCache != nil {
		metastoreOpts = append(metastoreOpts, metastore.WithIndexMetadataCache(t.dataObjIndexCache))
	}

	t.dataObjBucket = bucket
	t.dataObjMetastore = metastore.NewObjectMetastore(bucket, t.Cfg.DataObj.Metastore, log.With(util_log.Logger, "component", "querier"), prometheus.DefaultRegisterer, metastoreOpts...)
	return t.dataObjMetastore, nil
}

func (t *Loki) initIngester() (_ services.Service, err error) {
	logger := log.With(util_log.Logger, "component", "ingester")
	t.Cfg.Ingester.LifecyclerConfig.ListenPort = t.Cfg.Server.GRPCListenPort
	t.Cfg.Ingester.KafkaIngestion.KafkaConfig = t.Cfg.KafkaConfig

	if t.Cfg.Ingester.ShutdownMarkerPath == "" && t.Cfg.Common.PathPrefix != "" {
		t.Cfg.Ingester.ShutdownMarkerPath = t.Cfg.Common.PathPrefix
	}
	if t.Cfg.Ingester.ShutdownMarkerPath == "" {
		level.Warn(util_log.Logger).Log("msg", "The config setting shutdown marker path is not set. The /ingester/prepare_shutdown endpoint won't work")
	}

	t.Ingester, err = ingester.New(t.Cfg.Ingester, t.Cfg.IngesterClient, t.Store, t.Overrides, t.tenantConfigs, prometheus.DefaultRegisterer, t.Cfg.Distributor.WriteFailuresLogging, t.Cfg.MetricsNamespace, logger, t.UsageTracker, t.ring, t.PartitionRingWatcher)
	if err != nil {
		return
	}

	if t.Cfg.Ingester.Wrapper != nil {
		t.Ingester = t.Cfg.Ingester.Wrapper.Wrap(t.Ingester)
	}

	logproto.RegisterPusherServer(t.Server.GRPC, t.Ingester)
	logproto.RegisterQuerierServer(t.Server.GRPC, t.Ingester)
	logproto.RegisterStreamDataServer(t.Server.GRPC, t.Ingester)

	registerIngesterHTTPRoutes(t.Server.HTTP, t.Ingester, t.Cfg.Ingester.GETRequestForFlushAndShutdownEnabled)
	return t.Ingester, nil
}

// registerIngesterHTTPRoutes registers the ingester's operator endpoints. /flush and
// /ingester/shutdown change state, so a GET request on them is rejected with 405
// Method Not Allowed unless allowGETForFlushAndShutdown is true.
func registerIngesterHTTPRoutes(router *mux.Router, i ingester.Interface, allowGETForFlushAndShutdown bool) {
	httpMiddleware := middleware.Merge(
		serverutil.RecoveryHTTPMiddleware,
	)
	rejectGETMiddleware := rejectGETUnlessAllowed(allowGETForFlushAndShutdown)

	router.Methods("GET", "POST").Path("/flush").Handler(
		httpMiddleware.Wrap(
			rejectGETMiddleware.Wrap(
				http.HandlerFunc(i.FlushHandler),
			),
		),
	)

	router.Methods("POST", "GET").Path("/ingester/shutdown").Handler(
		httpMiddleware.Wrap(
			rejectGETMiddleware.Wrap(
				http.HandlerFunc(i.ShutdownHandler),
			),
		),
	)
	// Tenant-scoped flush (experimental). The tenant is the "tenant" param rather than
	// X-Scope-OrgID because the caller is an operator, so it carries no auth
	// middleware, like /flush.
	router.Methods("POST").Path("/flush/tenant").Handler(
		httpMiddleware.Wrap(http.HandlerFunc(i.FlushTenantHandler)),
	)
	router.Methods("POST", "GET", "DELETE").Path("/ingester/prepare_shutdown").Handler(
		httpMiddleware.Wrap(http.HandlerFunc(i.PrepareShutdown)),
	)
	router.Methods("POST", "GET", "DELETE").Path("/ingester/prepare_partition_downscale").Handler(
		httpMiddleware.Wrap(http.HandlerFunc(i.PreparePartitionDownscaleHandler)),
	)
}

// rejectGETUnlessAllowed returns a middleware that answers a GET request with
// 405 Method Not Allowed unless allowGET is true, and passes every other request
// to the wrapped handler.
func rejectGETUnlessAllowed(allowGET bool) middleware.Func {
	return func(next http.Handler) http.Handler {
		if allowGET {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (t *Loki) initPatternIngester() (_ services.Service, err error) {
	if !t.Cfg.Pattern.Enabled {
		return nil, nil
	}
	t.Cfg.Pattern.LifecyclerConfig.ListenPort = t.Cfg.Server.GRPCListenPort
	t.Cfg.Pattern.KafkaIngestion.KafkaConfig = t.Cfg.KafkaConfig
	t.PatternIngester, err = pattern.New(
		t.Cfg.Pattern,
		t.Overrides,
		t.PatternRingClient,
		t.Cfg.MetricsNamespace,
		prometheus.DefaultRegisterer,
		util_log.Logger,
	)
	if err != nil {
		return nil, err
	}
	logproto.RegisterPatternServer(t.Server.GRPC, t.PatternIngester)

	t.Server.HTTP.Path("/pattern/ring").Methods("GET", "POST").Handler(t.PatternIngester)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/pattern/ring").Methods("GET", "POST").Handler(t.PatternIngester)
	}
	return t.PatternIngester, nil
}

func (t *Loki) initPatternRingClient() (_ services.Service, err error) {
	if !t.Cfg.Pattern.Enabled {
		return nil, nil
	}
	ringClient, err := pattern.NewRingClient(t.Cfg.Pattern, t.Cfg.MetricsNamespace, prometheus.DefaultRegisterer, util_log.Logger)
	if err != nil {
		return nil, err
	}
	t.PatternRingClient = ringClient
	return ringClient, nil
}

func (t *Loki) initPatternIngesterTee() (services.Service, error) {
	logger := util_log.Logger

	if !t.Cfg.Pattern.Enabled {
		_ = level.Debug(logger).Log("msg", " pattern ingester tee service disabled")
		return nil, nil
	}
	if t.Cfg.Pattern.KafkaIngestion.Enabled {
		_ = level.Info(logger).Log("msg", "pattern ingester tee service disabled because the pattern ingester consumes from Kafka")
		return nil, nil
	}
	_ = level.Debug(logger).Log("msg", "initializing pattern ingester tee service...")

	svc, err := pattern.NewTeeService(
		t.Cfg.Pattern,
		t.Overrides,
		t.PatternRingClient,
		t.tenantConfigs,
		t.Cfg.MetricsNamespace,
		prometheus.DefaultRegisterer,
		logger,
	)
	if err != nil {
		return nil, err
	}

	t.Tee = distributor.WrapTee(t.Tee, svc)

	return services.NewBasicService(
		svc.Start,
		func(_ context.Context) error {
			svc.WaitUntilDone()
			return nil
		},
		func(_ error) error {
			svc.WaitUntilDone()
			return nil
		},
	), nil
}

func (t *Loki) initStore() (services.Service, error) {
	// Set configs pertaining to object storage based indices
	if config.UsingObjectStorageIndex(t.Cfg.SchemaConfig.Configs) {
		t.updateConfigForShipperStore()
		err := t.setupAsyncStore()
		if err != nil {
			return nil, err
		}
	}

	perIndexOwnership := t.usePerIndexOwnership()
	if perIndexOwnership {
		// Read the sharded index copy of the schema periods that have one, and
		// preload only the indexes this gateway owns, after it has joined the
		// ring and can tell which those are.
		filter := indexgateway.NewIndexOwnershipFilter(t.indexGatewayRingManager.Ring, t.indexGatewayRingManager.RingLifecycler.GetInstanceAddr())
		t.Cfg.StorageConfig.TSDBShipperConfig.PerIndexOwnership = true
		t.Cfg.StorageConfig.TSDBShipperConfig.TenantFilter = filter.FilterTenants
		t.Cfg.StorageConfig.TSDBShipperConfig.SkipInitialQueryReadiness = true
		// Evict indexes this gateway no longer owns, judged from ACTIVE instances
		t.Cfg.StorageConfig.TSDBShipperConfig.DropFilter = filter.FilterTenantsToDrop
	}

	store, err := storage.NewStore(t.Cfg.StorageConfig, t.Cfg.ChunkStoreConfig, t.Cfg.SchemaConfig, t.Overrides, t.ClientMetrics, prometheus.DefaultRegisterer, util_log.Logger, t.Cfg.MetricsNamespace)
	if err != nil {
		return nil, err
	}

	t.Store = store

	stopStore := func(_ error) error {
		t.Store.Stop()
		return nil
	}

	if perIndexOwnership {
		logger := log.With(util_log.Logger, "component", "index-gateway")
		watcher := indexgateway.NewIndexOwnershipWatcher(t.Cfg.IndexGateway.PerIndexOwnership, t.indexGatewayRingManager.Ring, store, logger, prometheus.DefaultRegisterer)
		t.indexGatewayRingManager.SetBeforeActive(watcher.Preload)
		return services.NewBasicService(nil, watcher.Run, stopStore), nil
	}

	return services.NewIdleService(nil, stopStore), nil
}

func (t *Loki) initBloomStore() (services.Service, error) {
	// BloomStore is a dependency of IndexGateway and Bloom Planner & Builder.
	// Do not instantiate store and do not create a service if neither ar enabled.
	if !t.Cfg.BloomGateway.Enabled && !t.Cfg.BloomBuild.Enabled {
		return nil, nil
	}

	if !config.UsingObjectStorageIndex(t.Cfg.SchemaConfig.Configs) {
		return nil, errors.New("not using shipper index type")
	}

	t.updateConfigForShipperStore()

	var err error
	logger := log.With(util_log.Logger, "component", "bloomstore")

	reg := prometheus.DefaultRegisterer
	bsCfg := t.Cfg.StorageConfig.BloomShipperConfig

	var metasCache cache.Cache
	if t.Cfg.isTarget(IndexGateway) && cache.IsCacheConfigured(bsCfg.MetasCache) {
		metasCache, err = cache.New(bsCfg.MetasCache, reg, logger, stats.BloomMetasCache, constants.Loki)

		// always enable LRU cache
		lruCfg := bsCfg.MetasLRUCache
		lruCfg.Enabled = true
		lruCfg.PurgeInterval = 1 * time.Minute
		lruCache := cache.NewEmbeddedCache("inmemory-metas-lru", lruCfg, reg, logger, stats.BloomMetasCache)

		metasCache = cache.NewTiered([]cache.Cache{lruCache, metasCache})
		if err != nil {
			return nil, fmt.Errorf("failed to create metas cache: %w", err)
		}
	} else {
		level.Info(logger).Log("msg", "no metas cache configured")
	}

	blocksCache := bloomshipper.NewFsBlocksCache(bsCfg.BlocksCache, reg, logger)
	if err = bloomshipper.LoadBlocksDirIntoCache(bsCfg.WorkingDirectory, blocksCache, logger); err != nil {
		level.Warn(logger).Log("msg", "failed to preload blocks cache", "err", err)
	}

	var pageAllocator mempool.Allocator

	// Set global BloomPageAllocator variable
	switch bsCfg.MemoryManagement.BloomPageAllocationType {
	case "simple":
		pageAllocator = &mempool.SimpleHeapAllocator{}
	case "dynamic":
		// sync buffer pool for bloom pages
		// 128KB 256KB 512KB 1MB 2MB 4MB 8MB 16MB 32MB 64MB 128MB
		pageAllocator = mempool.NewBytePoolAllocator(128<<10, 128<<20, 2)
	case "fixed":
		pageAllocator = mempool.New("bloom-page-pool", bsCfg.MemoryManagement.BloomPageMemPoolBuckets, reg)
	default:
		// should not happen as the type is validated upfront
		return nil, fmt.Errorf("failed to create bloom store: invalid allocator type")
	}

	t.BloomStore, err = bloomshipper.NewBloomStore(t.Cfg.SchemaConfig.Configs, t.Cfg.StorageConfig, t.ClientMetrics, metasCache, blocksCache, pageAllocator, reg, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create bloom store: %w", err)
	}

	return services.NewIdleService(nil, func(_ error) error {
		t.BloomStore.Stop()
		return nil
	}), nil
}

func (t *Loki) updateConfigForShipperStore() {
	// Always set these configs
	clientCfg := &t.Cfg.StorageConfig.TSDBShipperConfig.IndexGatewayClientConfig
	clientCfg.Mode = t.Cfg.IndexGateway.Mode
	clientCfg.PerIndexOwnership = t.Cfg.IndexGateway.PerIndexOwnership.Enabled

	if t.Cfg.IndexGateway.Mode == indexgateway.RingMode {
		clientCfg.Ring = t.indexGatewayRingManager.Ring
	}

	t.Cfg.StorageConfig.TSDBShipperConfig.IngesterName = t.Cfg.Ingester.LifecyclerConfig.ID

	// If RF > 1 and current or upcoming index type is boltdb-shipper then disable index dedupe and write dedupe cache.
	// This is to ensure that index entries are replicated to all the boltdb files in ingesters flushing replicated data.
	if t.Cfg.Ingester.LifecyclerConfig.RingConfig.ReplicationFactor > 1 {
		t.Cfg.ChunkStoreConfig.DisableIndexDeduplication = true
	}

	switch true {
	case t.Cfg.isTarget(Ingester):
		// We do not want ingester to unnecessarily keep downloading files
		t.Cfg.StorageConfig.TSDBShipperConfig.Mode = indexshipper.ModeWriteOnly
		t.Cfg.StorageConfig.TSDBShipperConfig.IngesterDBRetainPeriod = shipperQuerierIndexUpdateDelay(t.Cfg.StorageConfig.TSDBShipperConfig.ResyncInterval)

	case t.Cfg.isTarget(Querier), t.Cfg.isTarget(Ruler), t.isModuleActive(IndexGateway), t.Cfg.isTarget(BloomPlanner), t.Cfg.isTarget(BloomBuilder):
		// We do not want query to do any updates to index
		t.Cfg.StorageConfig.TSDBShipperConfig.Mode = indexshipper.ModeReadOnly

	default:
		// All other targets use the shipper store in RW mode
		t.Cfg.StorageConfig.TSDBShipperConfig.Mode = indexshipper.ModeReadWrite
		t.Cfg.StorageConfig.TSDBShipperConfig.IngesterDBRetainPeriod = shipperQuerierIndexUpdateDelay(t.Cfg.StorageConfig.TSDBShipperConfig.ResyncInterval)
	}
}

func (t *Loki) setupAsyncStore() error {
	var asyncStore bool

	shipperConfigIdx := config.ActivePeriodConfig(t.Cfg.SchemaConfig.Configs)
	iTy := t.Cfg.SchemaConfig.Configs[shipperConfigIdx].IndexType
	if iTy != types.IndexTypeTSDB {
		shipperConfigIdx++
	}

	minIngesterQueryStoreDuration := shipperMinIngesterQueryStoreDuration(
		t.Cfg.Ingester.MaxChunkAge,
		shipperQuerierIndexUpdateDelay(t.Cfg.StorageConfig.TSDBShipperConfig.ResyncInterval),
	)

	switch true {
	case t.Cfg.isTarget(Querier), t.Cfg.isTarget(Ruler):
		// Do not use the AsyncStore if the querier is configured with QueryStoreOnly set to true
		if t.Cfg.Querier.QueryStoreOnly {
			break
		}
		// Use AsyncStore to query both ingesters local store and chunk store for store queries.
		// Only queriers should use the AsyncStore, it should never be used in ingesters.
		asyncStore = true
	case t.Cfg.isTarget(IndexGateway):
		// we want to use the actual storage when running the index-gateway, so we remove the Addr from the config
		t.Cfg.StorageConfig.TSDBShipperConfig.IndexGatewayClientConfig.Disabled = true
	case t.Cfg.isTarget(All):
		// We want ingester to also query the store when using boltdb-shipper but only when running with target All.
		// We do not want to use AsyncStore otherwise it would start spiraling around doing queries over and over again to the ingesters and store.
		// ToDo: See if we can avoid doing this when not running loki in clustered mode.
		t.Cfg.Ingester.QueryStore = true

		mlb, err := calculateMaxLookBack(
			t.Cfg.SchemaConfig.Configs[shipperConfigIdx],
			t.Cfg.Ingester.QueryStoreMaxLookBackPeriod,
			minIngesterQueryStoreDuration,
		)
		if err != nil {
			return err
		}
		t.Cfg.Ingester.QueryStoreMaxLookBackPeriod = mlb
	}

	if asyncStore {
		t.Cfg.StorageConfig.EnableAsyncStore = true

		t.Cfg.StorageConfig.AsyncStoreConfig = storage.AsyncStoreCfg{
			IngesterQuerier: t.ingesterQuerier,
			QueryIngestersWithin: calculateAsyncStoreQueryIngestersWithin(
				t.Cfg.Querier.QueryIngestersWithin,
				minIngesterQueryStoreDuration,
			),
		}
	}

	return nil
}

func (t *Loki) initIngesterQuerier() (_ services.Service, err error) {
	logger := log.With(util_log.Logger, "component", "ingester-querier")

	t.ingesterQuerier, err = querier.NewIngesterQuerier(t.Cfg.Querier, t.Cfg.IngesterClient, t.ring, t.partitionRing, t.Overrides.IngestionPartitionsTenantShardSize, t.Cfg.MetricsNamespace, logger)
	if err != nil {
		return nil, err
	}

	return services.NewIdleService(nil, nil), nil
}

// Placeholder limits type to pass to cortex frontend
type disabledShuffleShardingLimits struct{}

func (disabledShuffleShardingLimits) MaxQueriersPerUser(_ string) uint { return 0 }

func (disabledShuffleShardingLimits) MaxQueryCapacity(_ string) float64 { return 0 }

// ingesterQueryOptions exists simply to avoid dependency cycles when using querier.Config directly in queryrange.NewMiddleware
type ingesterQueryOptions struct {
	querier.Config
}

func (i ingesterQueryOptions) QueryStoreOnly() bool {
	return i.Config.QueryStoreOnly
}

func (i ingesterQueryOptions) QueryIngestersWithin() time.Duration {
	return i.Config.QueryIngestersWithin
}

func (t *Loki) initQueryFrontendMiddleware() (_ services.Service, err error) {
	level.Debug(util_log.Logger).Log("msg", "initializing query frontend tripperware")

	middleware, stopper, err := queryrange.NewMiddleware(
		t.Cfg.QueryRange,
		t.Cfg.Querier.Engine,
		ingesterQueryOptions{t.Cfg.Querier},
		util_log.Logger,
		t.Overrides,
		t.Cfg.SchemaConfig,
		t.cacheGenerationLoader, t.Cfg.CompactorConfig.RetentionEnabled,
		prometheus.DefaultRegisterer,
		t.Cfg.MetricsNamespace,
	)
	if err != nil {
		return
	}
	t.stopper = stopper
	t.QueryFrontEndMiddleware = middleware

	return services.NewIdleService(nil, nil), nil
}

func (t *Loki) initCacheGenerationLoader() (_ services.Service, err error) {
	var client generationnumber.CacheGenClient
	if t.supportIndexDeleteRequest() {
		compactorAddress, isGRPCAddress, err := t.compactorAddress()
		if err != nil {
			return nil, err
		}

		reg := prometheus.WrapRegistererWith(prometheus.Labels{"for": "cache_gen", "client_type": t.Cfg.Target.String()}, prometheus.DefaultRegisterer)
		if isGRPCAddress {
			client, err = compactorclient.NewGRPCClient(compactorAddress, t.Cfg.CompactorGRPCClient, reg)
			if err != nil {
				return nil, err
			}
		} else {
			client, err = compactorclient.NewHTTPClient(compactorAddress, t.Cfg.CompactorHTTPClient)
			if err != nil {
				return nil, err
			}
		}
	}

	t.cacheGenerationLoader = generationnumber.NewGenNumberLoader(client, prometheus.DefaultRegisterer)
	return services.NewIdleService(nil, func(_ error) error {
		t.cacheGenerationLoader.Stop()
		return nil
	}), nil
}

func (t *Loki) supportIndexDeleteRequest() bool {
	return config.UsingObjectStorageIndex(t.Cfg.SchemaConfig.Configs)
}

// compactorAddress returns the configured address of the compactor.
// It prefers grpc address over http. If the address is grpc then the bool would be true otherwise false
func (t *Loki) compactorAddress() (string, bool, error) {
	// With -target=all the compactor runs in this process and serves the delete requests API on the local gRPC server.
	// A compactor worker does not hold the delete requests store, so it has to ask the main compactor.
	if t.Cfg.isTarget(All) && t.Cfg.CompactorConfig.HorizontalScalingMode != compactor.HorizontalScalingModeWorker {
		return net.JoinHostPort(t.Cfg.Server.GRPCListenAddress, strconv.Itoa(t.Cfg.Server.GRPCListenPort)), true, nil
	}

	if t.Cfg.Common.CompactorAddress == "" && t.Cfg.Common.CompactorGRPCAddress == "" {
		return "", false, errors.New("query filtering for deletes requires 'compactor_grpc_address' or 'compactor_address' to be configured")
	}

	if t.Cfg.Common.CompactorGRPCAddress != "" {
		return t.Cfg.Common.CompactorGRPCAddress, true, nil
	}

	return t.Cfg.Common.CompactorAddress, false, nil
}

func (t *Loki) initQueryFrontend() (_ services.Service, err error) {
	level.Debug(util_log.Logger).Log("msg", "initializing query frontend", "config", fmt.Sprintf("%+v", t.Cfg.Frontend))

	combinedCfg := frontend.CombinedFrontendConfig{
		Handler:       t.Cfg.Frontend.Handler,
		FrontendV1:    t.Cfg.Frontend.FrontendV1,
		FrontendV2:    t.Cfg.Frontend.FrontendV2,
		DownstreamURL: t.Cfg.Frontend.DownstreamURL,
	}
	frontendTripper, frontendV1, frontendV2, err := frontend.InitFrontend(
		combinedCfg,
		scheduler.SafeReadRing(t.Cfg.QueryScheduler, t.querySchedulerRingManager),
		disabledShuffleShardingLimits{},
		t.Cfg.Server.GRPCListenPort,
		util_log.Logger,
		prometheus.DefaultRegisterer,
		t.Cfg.MetricsNamespace,
		t.Codec,
	)
	if err != nil {
		return nil, err
	}

	if frontendV1 != nil {
		frontendv1pb.RegisterFrontendServer(t.Server.GRPC, frontendV1)
		t.frontend = frontendV1
		level.Debug(util_log.Logger).Log("msg", "using query frontend", "version", "v1")
	} else if frontendV2 != nil {
		frontendv2pb.RegisterFrontendForQuerierServer(t.Server.GRPC, frontendV2)
		t.frontend = frontendV2
		level.Debug(util_log.Logger).Log("msg", "using query frontend", "version", "v2")
	} else {
		level.Debug(util_log.Logger).Log("msg", "no query frontend configured")
	}

	roundTripper := queryrange.NewSerializeRoundTripper(t.QueryFrontEndMiddleware.Wrap(frontendTripper), queryrange.DefaultCodec, t.Cfg.Frontend.SupportParquetEncoding)

	frontendHandler := transport.NewHandler(t.Cfg.Frontend.Handler, roundTripper, util_log.Logger, prometheus.DefaultRegisterer, t.Cfg.MetricsNamespace)
	if t.Cfg.Frontend.CompressResponses {
		frontendHandler = gziphandler.GzipHandler(frontendHandler)
	}

	// TODO: add SerializeHTTPHandler
	toMerge := []middleware.Interface{
		httpreq.ExtractQueryTagsMiddleware(),
		// Propagate all headers but the authorization header to avoid security issues.
		httpreq.PropagateAllHeadersMiddleware(httpreq.AuthorizationHeader),
		serverutil.RecoveryHTTPMiddleware,
		t.HTTPAuthMiddleware,
		queryrange.StatsHTTPMiddleware,
		serverutil.NewPrepopulateMiddleware(),
	}

	if t.Cfg.Querier.PerRequestLimitsEnabled {
		logger := log.With(util_log.Logger, "component", "query-limiter-middleware")
		toMerge = append(toMerge, querylimits.NewQueryLimitsMiddleware(logger))
	}

	frontendHandler = middleware.Merge(toMerge...).Wrap(frontendHandler)

	var defaultHandler http.Handler
	// If this process also acts as a Querier we don't do any proxying of tail requests
	if t.Cfg.Frontend.TailProxyURL != "" && !t.isModuleActive(Querier) {
		httpMiddleware := middleware.Merge(
			httpreq.ExtractQueryTagsMiddleware(),
			t.HTTPAuthMiddleware,
			queryrange.StatsHTTPMiddleware,
		)
		tailURL, err := url.Parse(t.Cfg.Frontend.TailProxyURL)
		if err != nil {
			return nil, err
		}
		cfg, err := t.Cfg.Frontend.TLS.GetTLSConfig()
		if err != nil {
			return nil, err
		}

		tp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(tailURL)
				pr.Out.Host = tailURL.Host
			},
			Transport: &http.Transport{
				TLSClientConfig: cfg,
			},
		}

		defaultHandler = httpMiddleware.Wrap(tp)
	} else {
		defaultHandler = frontendHandler
	}
	t.Server.HTTP.Path(constants.PathLokiQueryRange).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiQuery).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiLabel).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiLabels).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiLabelNameValues).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiSeries).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiPatterns).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiDetectedLabels).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiDetectedFields).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiDetectedFieldNameValues).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiIndexStats).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiIndexShards).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiIndexVolume).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathLokiIndexVolumeRange).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathPromQuery).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathPromLabel).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathPromLabelNameValues).Methods("GET", "POST").Handler(frontendHandler)
	t.Server.HTTP.Path(constants.PathPromSeries).Methods("GET", "POST").Handler(frontendHandler)

	// Only register tailing requests if this process does not act as a Querier
	// If this process is also a Querier the Querier will register the tail endpoints.
	if !t.isModuleActive(Querier) {
		// defer tail endpoints to the default handler
		t.Server.HTTP.Path(constants.PathLokiTail).Methods("GET", "POST").Handler(defaultHandler)
		t.Server.HTTP.Path(constants.PathPromTail).Methods("GET", "POST").Handler(defaultHandler)
	}

	if t.frontend == nil {
		return services.NewIdleService(nil, func(_ error) error {
			if t.stopper != nil {
				t.stopper.Stop()
				t.stopper = nil
			}
			return nil
		}), nil
	}

	return services.NewIdleService(func(ctx context.Context) error {
		return services.StartAndAwaitRunning(ctx, t.frontend)
	}, func(_ error) error {
		// Log but not return in case of error, so that other following dependencies
		// are stopped too.
		if err := services.StopAndAwaitTerminated(context.Background(), t.frontend); err != nil {
			level.Warn(util_log.Logger).Log("msg", "failed to stop frontend service", "err", err)
		}

		if t.stopper != nil {
			t.stopper.Stop()
		}
		return nil
	}), nil
}

func (t *Loki) initRulerStorage() (_ services.Service, err error) {
	// if the ruler is not configured and we're in single binary then let's just log an error and continue.
	// unfortunately there is no way to generate a "default" config and compare default against actual
	// to determine if it's unconfigured.  the following check, however, correctly tests this.
	// Single binary integration tests will break if this ever drifts
	var storageNotConfigured bool
	var storagekey string
	if t.Cfg.StorageConfig.UseThanosObjstore {
		storageNotConfigured = t.Cfg.RulerStorage.IsDefaults()
		storagekey = "ruler_storage"
	} else {
		storageNotConfigured = t.Cfg.Ruler.StoreConfig.IsDefaults()
		storagekey = "ruler.storage"
	}
	if t.Cfg.isTarget(All) && storageNotConfigured {
		level.Info(util_log.Logger).Log("msg", "Ruler storage is not configured; ruler will not be started.",
			"config_key", storagekey)
		return
	}

	// To help reduce user confusion, warn if the user has configured both the legacy ruler.storage and the new ruler_storage is overriding it, or vice versa.
	if t.Cfg.StorageConfig.UseThanosObjstore && !t.Cfg.Ruler.StoreConfig.IsDefaults() {
		level.Warn(util_log.Logger).Log("msg", "ruler.storage exists and is not empty, but will be ignored in favour of ruler_storage because storage_config.use_thanos_objstore is true.")
	} else if !t.Cfg.StorageConfig.UseThanosObjstore && !t.Cfg.RulerStorage.IsDefaults() {
		level.Warn(util_log.Logger).Log("msg", "ruler_storage exists and is not empty, but will be ignored in favour of ruler.storage because storage_config.use_thanos_objstore is false.")
	}

	// Make sure storage directory exists if using a filesystem store
	var localStoreDir string
	if t.Cfg.StorageConfig.UseThanosObjstore {
		// storage_config.use_thanos_objstore is true so we're using
		// ruler_storage. Is it one of the local backend spellings
		// 'filesystem' or 'local'?
		switch t.Cfg.RulerStorage.Backend {
		case local.Name:
			localStoreDir = t.Cfg.RulerStorage.Local.Directory
		case bucket.Filesystem:
			localStoreDir = t.Cfg.RulerStorage.Filesystem.Directory
		}
	} else if t.Cfg.Ruler.StoreConfig.Type == "local" {
		// Legacy ruler.storage.local.directory
		localStoreDir = t.Cfg.Ruler.StoreConfig.Local.Directory
	}
	if localStoreDir != "" {
		err := chunk_util.EnsureDirectory(localStoreDir)
		if err != nil {
			return nil, err
		}
	}

	if t.Cfg.StorageConfig.UseThanosObjstore {
		t.RulerStorage, err = base_ruler.NewRuleStore(context.Background(), t.Cfg.RulerStorage, t.Overrides, ruler.GroupLoader{}, util_log.Logger)
	} else {
		t.RulerStorage, err = base_ruler.NewLegacyRuleStore(t.Cfg.Ruler.StoreConfig, t.Cfg.StorageConfig.Hedging, t.ClientMetrics, ruler.GroupLoader{}, util_log.Logger)
	}

	return
}

func (t *Loki) initRuler() (_ services.Service, err error) {
	if t.RulerStorage == nil {
		level.Warn(util_log.Logger).Log("msg", "RulerStorage is nil. Not starting the ruler.")
		return nil, nil
	}

	if t.ruleEvaluator == nil {
		level.Warn(util_log.Logger).Log("msg", "RuleEvaluator is nil. Not starting the ruler.") // TODO better error msg
		return nil, nil
	}

	t.Cfg.Ruler.Ring.ListenPort = t.Cfg.Server.GRPCListenPort

	t.ruler, err = ruler.NewRuler(
		t.Cfg.Ruler,
		t.ruleEvaluator,
		prometheus.DefaultRegisterer,
		util_log.Logger,
		t.RulerStorage,
		t.Overrides,
		t.Cfg.MetricsNamespace,
	)
	if err != nil {
		return
	}

	t.rulerAPI = base_ruler.NewAPI(t.ruler, t.RulerStorage, util_log.Logger)

	// Expose HTTP endpoints.
	if t.Cfg.Ruler.EnableAPI {
		t.Server.HTTP.Path("/ruler/ring").Methods("GET", "POST").Handler(t.ruler)

		if t.Cfg.InternalServer.Enable {
			t.InternalServer.HTTP.Path("/ruler/ring").Methods("GET", "POST").Handler(t.ruler)
		}

		base_ruler.RegisterRulerServer(t.Server.GRPC, t.ruler)

		// Prometheus Rule API Routes
		t.Server.HTTP.Path(constants.PathPrometheusRules).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.PrometheusRules)))
		t.Server.HTTP.Path(constants.PathPrometheusAlerts).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.PrometheusAlerts)))

		// Ruler Legacy API Routes
		t.Server.HTTP.Path(constants.PathPromRules).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.ListRules)))
		t.Server.HTTP.Path(constants.PathPromRulesNamespace).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.ListRules)))
		t.Server.HTTP.Path(constants.PathPromRulesNamespace).Methods("POST").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.CreateRuleGroup)))
		t.Server.HTTP.Path(constants.PathPromRulesNamespace).Methods("DELETE").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.DeleteNamespace)))
		t.Server.HTTP.Path(constants.PathPromRulesNamespaceGroup).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.GetRuleGroup)))
		t.Server.HTTP.Path(constants.PathPromRulesNamespaceGroup).Methods("DELETE").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.DeleteRuleGroup)))

		// Ruler API Routes
		t.Server.HTTP.Path(constants.PathLokiRules).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.ListRules)))
		t.Server.HTTP.Path(constants.PathLokiRulesNamespace).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.ListRules)))
		t.Server.HTTP.Path(constants.PathLokiRulesNamespace).Methods("POST").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.CreateRuleGroup)))
		t.Server.HTTP.Path(constants.PathLokiRulesNamespace).Methods("DELETE").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.DeleteNamespace)))
		t.Server.HTTP.Path(constants.PathLokiRulesNamespaceGroup).Methods("GET").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.GetRuleGroup)))
		t.Server.HTTP.Path(constants.PathLokiRulesNamespaceGroup).Methods("DELETE").Handler(t.HTTPAuthMiddleware.Wrap(http.HandlerFunc(t.rulerAPI.DeleteRuleGroup)))
	}

	deleteStore, err := t.deleteRequestsClient("ruler", t.Overrides)
	if err != nil {
		return nil, err
	}
	t.ruler.AddListener(newStopListener(deleteStore.Stop))

	return t.ruler, nil
}

func (t *Loki) initRuleEvaluator() (services.Service, error) {
	if err := t.Cfg.Ruler.Evaluation.Validate(); err != nil {
		return nil, fmt.Errorf("invalid ruler evaluation config: %w", err)
	}

	var (
		evaluator ruler.Evaluator
		err       error
	)

	mode := t.Cfg.Ruler.Evaluation.Mode
	logger := log.With(util_log.Logger, "component", "ruler", "evaluation_mode", mode)

	var svc services.Service
	switch mode {
	case ruler.EvalModeLocal:
		var deleteStore deletion.DeleteRequestsClient
		deleteStore, err = t.deleteRequestsClient("rule-evaluator", t.Overrides)
		if err != nil {
			break
		}

		var engine *logql.QueryEngine
		engine, err = t.createRulerQueryEngine(logger, deleteStore)
		if err != nil {
			break
		}

		evaluator, err = ruler.NewLocalEvaluator(engine, logger)

		// The delete client needs to be stopped when the evaluator is stopped.
		// We wrap the client on a IDLE service and call Stop on shutdown.
		svc = services.NewIdleService(nil, func(_ error) error {
			deleteStore.Stop()
			return nil
		})
	case ruler.EvalModeRemote:
		qfClient, e := ruler.DialQueryFrontend(&t.Cfg.Ruler.Evaluation.QueryFrontend)
		if e != nil {
			return nil, fmt.Errorf("failed to dial query frontend for remote rule evaluation: %w", err)
		}

		evaluator, err = ruler.NewRemoteEvaluator(qfClient, t.Overrides, logger, prometheus.DefaultRegisterer)
	default:
		err = fmt.Errorf("unknown rule evaluation mode %q", mode)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create %s rule evaluator: %w", mode, err)
	}

	t.ruleEvaluator = ruler.NewEvaluatorWithJitter(evaluator, t.Cfg.Ruler.Evaluation.MaxJitter, fnv.New32a(), logger)

	if t.RulerEvaluatorWrapper != nil {
		t.ruleEvaluator = t.RulerEvaluatorWrapper(t.ruleEvaluator)
	}

	return svc, nil
}

func (t *Loki) initMemberlistKV() (services.Service, error) {
	reg := prometheus.DefaultRegisterer

	t.Cfg.MemberlistKV.MetricsNamespace = constants.Loki
	t.Cfg.MemberlistKV.Codecs = []codec.Codec{
		ring.GetCodec(),
		analytics.JSONCodec,
		ring.GetPartitionRingCodec(),
	}

	dnsProviderReg := prometheus.WrapRegistererWithPrefix(
		t.Cfg.MetricsNamespace+"_",
		prometheus.WrapRegistererWith(
			prometheus.Labels{"name": "memberlist"},
			reg,
		),
	)
	dnsProvider := dns.NewProvider(dns.GolangResolverType, 0, util_log.Logger, dnsProviderReg)

	// TODO(ashwanth): This is not considering component specific overrides for InstanceInterfaceNames.
	// This should be fixed in the future.
	var err error
	t.Cfg.MemberlistKV.AdvertiseAddr, err = ring.GetInstanceAddr(
		t.Cfg.MemberlistKV.AdvertiseAddr,
		t.Cfg.Common.Ring.InstanceInterfaceNames,
		util_log.Logger,
		t.Cfg.Common.Ring.EnableIPv6,
	)
	if err != nil {
		return nil, err
	}
	t.MemberlistKV = memberlist.NewKVInitService(&t.Cfg.MemberlistKV, util_log.Logger, dnsProvider, reg)

	t.Cfg.CompactorConfig.CompactorRing.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.Distributor.DistributorRing.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.IndexGateway.Ring.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.Ingester.LifecyclerConfig.RingConfig.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.QueryScheduler.SchedulerRing.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.Ruler.Ring.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.Pattern.LifecyclerConfig.RingConfig.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.Ingester.KafkaIngestion.PartitionRingConfig.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.ChunkBuilder.PartitionRing.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.IngestLimits.LifecyclerConfig.RingConfig.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV
	t.Cfg.IngestLimitsFrontend.LifecyclerConfig.RingConfig.KVStore.MemberlistKV = t.MemberlistKV.GetMemberlistKV

	t.Server.HTTP.Handle("/memberlist", t.MemberlistKV)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/memberlist").Methods("GET").Handler(t.MemberlistKV)
	}

	return t.MemberlistKV, nil
}

func (t *Loki) initCompactorWorkerMode() (services.Service, error) {
	err := t.Cfg.SchemaConfig.Load()
	if err != nil {
		return nil, err
	}

	if !config.UsingObjectStorageIndex(t.Cfg.SchemaConfig.Configs) {
		return nil, errors.New("for running the compactor in worker mode, the schema must use tsdb index type")
	}

	if t.Cfg.Common.CompactorGRPCAddress == "" {
		return nil, errors.New("for running compactor in worker mode, compactor_grpc_address must be configured to grpc address of the main compactor")
	}

	reg := prometheus.WrapRegistererWith(prometheus.Labels{"for": "job_queue", "client_type": "compactor_worker"}, prometheus.DefaultRegisterer)
	compactorClient, err := compactorclient.NewGRPCClient(t.Cfg.Common.CompactorGRPCAddress, t.Cfg.CompactorGRPCClient, reg)
	if err != nil {
		return nil, err
	}

	chunkClients := make(map[config.DayTime]client.Client)
	for _, periodConfig := range t.Cfg.SchemaConfig.Configs {
		if !config.IsObjectStorageIndex(periodConfig.IndexType) {
			continue
		}

		chunkClient, err := storage.NewChunkClient(
			periodConfig.ObjectType,
			"compactor-worker",
			t.Cfg.StorageConfig,
			t.Cfg.SchemaConfig,
			periodConfig,
			prometheus.DefaultRegisterer,
			t.ClientMetrics,
			util_log.Logger,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create chunk client: %w", err)
		}

		chunkClients[periodConfig.From] = chunkClient
	}

	return compactor.NewWorkerManager(t.Cfg.CompactorConfig, compactorClient, t.Cfg.SchemaConfig, chunkClients, prometheus.DefaultRegisterer)
}

func (t *Loki) initCompactor() (services.Service, error) {
	if t.Cfg.CompactorConfig.HorizontalScalingMode == compactor.HorizontalScalingModeWorker {
		return t.initCompactorWorkerMode()
	}

	// Set some config sections from other config sections in the config struct
	t.Cfg.CompactorConfig.CompactorRing.ListenPort = t.Cfg.Server.GRPCListenPort

	err := t.Cfg.SchemaConfig.Load()
	if err != nil {
		return nil, err
	}

	if !config.UsingObjectStorageIndex(t.Cfg.SchemaConfig.Configs) {
		level.Info(util_log.Logger).Log("msg", "schema does not use tsdb index type, not starting compactor")
		return nil, nil
	}

	objectClients := make(map[config.DayTime]client.ObjectClient)
	for _, periodConfig := range t.Cfg.SchemaConfig.Configs {
		if !config.IsObjectStorageIndex(periodConfig.IndexType) {
			continue
		}

		objectClient, err := storage.NewObjectClient(periodConfig.ObjectType, "compactor", t.Cfg.StorageConfig, t.ClientMetrics)
		if err != nil {
			return nil, fmt.Errorf("failed to create object client: %w", err)
		}

		objectClients[periodConfig.From] = objectClient
	}

	var deleteRequestStoreClient client.ObjectClient
	if t.Cfg.CompactorConfig.RetentionEnabled {
		if deleteStore := t.Cfg.CompactorConfig.DeleteRequestStore; deleteStore != "" {
			deleteRequestStoreClient, err = storage.NewObjectClient(deleteStore, "delete-store", t.Cfg.StorageConfig, t.ClientMetrics)
			if err != nil {
				return nil, fmt.Errorf("failed to create delete request store object client: %w", err)
			}
		} else {
			return nil, fmt.Errorf("compactor.delete-request-store should be configured when retention is enabled")
		}
	}

	indexUpdatePropagationMaxDelay := shipperQuerierIndexUpdateDelay(t.Cfg.StorageConfig.TSDBShipperConfig.ResyncInterval)
	t.compactor, err = compactor.NewCompactor(
		t.Cfg.CompactorConfig,
		objectClients,
		deleteRequestStoreClient,
		t.Cfg.SchemaConfig,
		t.Overrides,
		indexUpdatePropagationMaxDelay,
		prometheus.DefaultRegisterer,
		t.Cfg.MetricsNamespace,
	)
	if err != nil {
		return nil, err
	}

	t.compactor.RegisterIndexCompactor(types.IndexTypeTSDB, tsdb.NewIndexCompactorWithDedupeMetrics(prometheus.DefaultRegisterer))
	prefix, compactorHandler := t.compactor.Handler()
	t.Server.HTTP.PathPrefix(prefix).Handler(compactorHandler)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.PathPrefix(prefix).Handler(compactorHandler)
	}

	if t.Cfg.CompactorConfig.RetentionEnabled {
		t.Server.HTTP.Path(constants.PathLokiDelete).Methods("PUT", "POST").Handler(t.addCompactorMiddleware(t.compactor.DeleteRequestsHandler.AddDeleteRequestHandler))
		t.Server.HTTP.Path(constants.PathLokiDelete).Methods("GET").Handler(t.addCompactorMiddleware(t.compactor.DeleteRequestsHandler.GetAllDeleteRequestsHandler))
		t.Server.HTTP.Path(constants.PathLokiDelete).Methods("DELETE").Handler(t.addCompactorMiddleware(t.compactor.DeleteRequestsHandler.CancelDeleteRequestHandler))
		t.Server.HTTP.Path(constants.PathLokiCacheGenNumbers).Methods("GET").Handler(t.addCompactorMiddleware(t.compactor.DeleteRequestsHandler.GetCacheGenerationNumberHandler))
		t.Server.HTTP.Path(constants.PathLokiIncreaseCacheGenNumbers).Methods("POST").Handler(t.addCompactorMiddleware(t.compactor.DeleteRequestsHandler.UpdateCacheGenerationNumberHandler))
		grpc.RegisterCompactorServer(t.Server.GRPC, t.compactor.DeleteRequestsGRPCHandler)
	}

	if t.Cfg.CompactorConfig.HorizontalScalingMode == compactor.HorizontalScalingModeMain {
		grpc.RegisterJobQueueServer(t.Server.GRPC, t.compactor.JobQueue)
	}

	return t.compactor, nil
}

func (t *Loki) addCompactorMiddleware(h http.HandlerFunc) http.Handler {
	return middleware.Merge(t.HTTPAuthMiddleware, deletion.TenantMiddleware(t.Overrides)).Wrap(h)
}

func (t *Loki) initBloomGateway() (services.Service, error) {
	if !t.Cfg.BloomGateway.Enabled {
		return nil, nil
	}
	logger := log.With(util_log.Logger, "component", "bloom-gateway")

	gateway, err := bloomgateway.New(t.Cfg.BloomGateway, t.BloomStore, logger, prometheus.DefaultRegisterer)
	if err != nil {
		return nil, err
	}
	logproto.RegisterBloomGatewayServer(t.Server.GRPC, gateway)
	return gateway, nil
}

func (t *Loki) initIndexGateway() (services.Service, error) {

	logger := log.With(util_log.Logger, "component", "index-gateway")

	var bloomQuerier indexgateway.BloomQuerier
	if t.Cfg.BloomGateway.Enabled {
		resolver := bloomgateway.NewBlockResolver(t.BloomStore, logger)
		querierCfg := bloomgateway.QuerierConfig{
			BuildTableOffset: t.Cfg.BloomBuild.Planner.MinTableOffset,
			BuildInterval:    t.Cfg.BloomBuild.Planner.PlanningInterval,
		}
		bloomQuerier = bloomgateway.NewQuerier(t.bloomGatewayClient, querierCfg, t.Overrides, resolver, prometheus.DefaultRegisterer, logger)
	}

	gateway, err := indexgateway.NewIndexGateway(t.Cfg.IndexGateway, t.Overrides, logger, prometheus.DefaultRegisterer, t.Store, nil, bloomQuerier)
	if err != nil {
		return nil, err
	}

	logproto.RegisterIndexGatewayServer(t.Server.GRPC, gateway)

	// On-demand index sync: refresh the object-listing cache and download newly
	// shipped indexes so a freshly flushed index becomes queryable without
	// waiting for the periodic list-cache TTL. This is cluster-wide and not
	// tenant-scoped, so it carries no auth middleware (mirroring /flush and
	// /flush/tenant). PUT triggers an async sync; GET reports its status.
	t.Server.HTTP.Methods("PUT").Path("/sync-indexes").Handler(http.HandlerFunc(gateway.SyncIndexesHandler))
	t.Server.HTTP.Methods("GET").Path("/sync-indexes").Handler(http.HandlerFunc(gateway.SyncIndexStatusHandler))

	return gateway, nil
}

func (t *Loki) initIndexGatewayRing() (_ services.Service, err error) {
	// Inherit ring listen port from gRPC config
	t.Cfg.IndexGateway.Ring.ListenPort = t.Cfg.Server.GRPCListenPort

	if t.Cfg.IndexGateway.Mode != indexgateway.RingMode {
		return
	}

	t.Cfg.StorageConfig.TSDBShipperConfig.Mode = indexshipper.ModeReadOnly

	managerMode := lokiring.ClientMode
	if t.Cfg.isTarget(IndexGateway) {
		managerMode = lokiring.ServerMode
	}
	rm, err := lokiring.NewRingManager(indexGatewayRingKey, managerMode, t.Cfg.IndexGateway.Ring, t.Cfg.IndexGateway.Ring.ReplicationFactor, indexgateway.NumTokens, util_log.Logger, prometheus.DefaultRegisterer)
	if err != nil {
		return nil, gerrors.Wrap(err, "new index gateway ring manager")
	}

	t.indexGatewayRingManager = rm

	t.Server.HTTP.Path("/indexgateway/ring").Methods("GET", "POST").Handler(t.indexGatewayRingManager)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/indexgateway/ring").Methods("GET", "POST").Handler(t.indexGatewayRingManager)
	}

	return t.indexGatewayRingManager, nil
}

// usePerIndexOwnership reports whether this process is an index gateway that
// owns indexes per (tenant, table) in the ring.
func (t *Loki) usePerIndexOwnership() bool {
	return t.Cfg.IndexGateway.PerIndexOwnership.Enabled &&
		t.Cfg.IndexGateway.Mode == indexgateway.RingMode &&
		t.Cfg.isTarget(IndexGateway) &&
		t.indexGatewayRingManager != nil &&
		t.indexGatewayRingManager.Mode == lokiring.ServerMode
}

func (t *Loki) initIndexGatewayInterceptors() (services.Service, error) {
	// Only expose per-tenant metric if index gateway runs as standalone service
	if t.Cfg.isTarget(IndexGateway) {
		interceptors := indexgateway.NewServerInterceptors(prometheus.DefaultRegisterer)
		t.Cfg.Server.GRPCMiddleware = append(t.Cfg.Server.GRPCMiddleware, interceptors.PerTenantRequestCount)
		t.Cfg.Server.GRPCStreamMiddleware = append(t.Cfg.Server.GRPCStreamMiddleware, interceptors.PerTenantStreamRequest)
	}
	return nil, nil
}

func (t *Loki) initBloomPlanner() (services.Service, error) {
	if !t.Cfg.BloomBuild.Enabled {
		return nil, nil
	}

	p, err := planner.New(
		t.Cfg.BloomBuild.Planner,
		t.Overrides,
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig,
		t.ClientMetrics,
		t.BloomStore,
		log.With(util_log.Logger, "component", "bloom-planner"),
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}

	bloomprotos.RegisterPlannerForBuilderServer(t.Server.GRPC, p)
	return p, nil
}

func (t *Loki) initBloomGatewayClient() (services.Service, error) {
	var err error
	if t.Cfg.BloomGateway.Enabled {
		logger := log.With(util_log.Logger, "component", "bloom-gateway-client")
		t.bloomGatewayClient, err = bloomgateway.NewClient(t.Cfg.BloomGateway.Client, prometheus.DefaultRegisterer, logger)
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (t *Loki) initBloomBuilder() (services.Service, error) {
	if !t.Cfg.BloomBuild.Enabled {
		return nil, nil
	}

	return builder.New(
		t.Cfg.BloomBuild.Builder,
		t.Overrides,
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig,
		t.ClientMetrics,
		t.Store,
		t.BloomStore,
		t.bloomGatewayClient,
		log.With(util_log.Logger, "component", "bloom-builder"),
		prometheus.DefaultRegisterer,
	)
}

func (t *Loki) initQueryScheduler() (services.Service, error) {
	s, err := scheduler.NewScheduler(t.Cfg.QueryScheduler, t.Overrides, util_log.Logger, t.querySchedulerRingManager, prometheus.DefaultRegisterer, t.Cfg.MetricsNamespace)
	if err != nil {
		return nil, err
	}

	schedulerpb.RegisterSchedulerForFrontendServer(t.Server.GRPC, s)
	schedulerpb.RegisterSchedulerForQuerierServer(t.Server.GRPC, s)

	t.queryScheduler = s
	return s, nil
}

func (t *Loki) initQuerySchedulerRing() (_ services.Service, err error) {
	if !t.Cfg.QueryScheduler.UseSchedulerRing {
		return
	}

	// Set some config sections from other config sections in the config struct
	t.Cfg.QueryScheduler.SchedulerRing.ListenPort = t.Cfg.Server.GRPCListenPort

	managerMode := lokiring.ClientMode
	if t.Cfg.isTarget(QueryScheduler) || t.Cfg.isTarget(All) {
		managerMode = lokiring.ServerMode
	}
	rm, err := lokiring.NewRingManager(schedulerRingKey, managerMode, t.Cfg.QueryScheduler.SchedulerRing, scheduler.ReplicationFactor, scheduler.NumTokens, util_log.Logger, prometheus.DefaultRegisterer)
	if err != nil {
		return nil, gerrors.Wrap(err, "new scheduler ring manager")
	}

	t.querySchedulerRingManager = rm

	t.Server.HTTP.Path("/scheduler/ring").Methods("GET", "POST").Handler(t.querySchedulerRingManager)

	if t.Cfg.InternalServer.Enable {
		t.InternalServer.HTTP.Path("/scheduler/ring").Methods("GET", "POST").Handler(t.querySchedulerRingManager)
	}

	return t.querySchedulerRingManager, nil
}

func (t *Loki) initQueryLimiter() (services.Service, error) {
	_ = level.Debug(util_log.Logger).Log("msg", "initializing query limiter")
	logger := log.With(util_log.Logger, "component", "query-limiter")
	t.Overrides = querylimits.NewLimiter(logger, t.Overrides)
	return nil, nil
}

func (t *Loki) initQueryLimitsInterceptors() (services.Service, error) {
	_ = level.Debug(util_log.Logger).Log("msg", "initializing query limits interceptors")
	t.Cfg.Server.GRPCMiddleware = append(t.Cfg.Server.GRPCMiddleware, querylimits.ServerQueryLimitsInterceptor)
	t.Cfg.Server.GRPCStreamMiddleware = append(t.Cfg.Server.GRPCStreamMiddleware, querylimits.StreamServerQueryLimitsInterceptor)

	return nil, nil
}

func (t *Loki) initIngesterGRPCInterceptors() (services.Service, error) {
	_ = level.Debug(util_log.Logger).Log("msg", "initializing ingester query tags interceptors")
	t.Cfg.Server.GRPCStreamMiddleware = append(
		t.Cfg.Server.GRPCStreamMiddleware,
		serverutil.StreamServerQueryTagsInterceptor,
		serverutil.StreamServerHTTPHeadersInterceptor,
		validation.StreamServerIngestionPolicyInterceptor,
	)

	t.Cfg.Server.GRPCMiddleware = append(
		t.Cfg.Server.GRPCMiddleware,
		serverutil.UnaryServerQueryTagsInterceptor,
		serverutil.UnaryServerHTTPHeadersnIterceptor,
		validation.ServerIngestionPolicyInterceptor,
	)

	return nil, nil
}

func (t *Loki) initAnalytics() (services.Service, error) {
	if !t.Cfg.Analytics.Enabled {
		return nil, nil
	}
	t.Cfg.Analytics.Leader = false
	if t.isModuleActive(Ingester) {
		t.Cfg.Analytics.Leader = true
	}

	analytics.Target(t.Cfg.Target.String())
	period, err := t.Cfg.SchemaConfig.SchemaForTime(model.Now())
	if err != nil {
		return nil, err
	}

	objectClient, err := storage.NewObjectClient(period.ObjectType, "analytics", t.Cfg.StorageConfig, t.ClientMetrics)
	if err != nil {
		level.Info(util_log.Logger).Log("msg", "failed to initialize usage report", "err", err)
		return nil, nil
	}
	ur, err := analytics.NewReporter(t.Cfg.Analytics, t.Cfg.Ingester.LifecyclerConfig.RingConfig.KVStore, objectClient, util_log.Logger, prometheus.DefaultRegisterer)
	if err != nil {
		level.Info(util_log.Logger).Log("msg", "failed to initialize usage report", "err", err)
		return nil, nil
	}
	t.usageReport = ur
	return ur, nil
}

// The Ingest Partition Ring is responsible for watching the available ingesters and assigning partitions to incoming requests.
func (t *Loki) initPartitionRing() (services.Service, error) {
	if !t.Cfg.Ingester.KafkaIngestion.Enabled && !t.Cfg.Querier.QueryPartitionIngesters {
		return nil, nil
	}

	kvClient, err := kv.NewClient(t.Cfg.Ingester.KafkaIngestion.PartitionRingConfig.KVStore, ring.GetPartitionRingCodec(), kv.RegistererWithKVName(prometheus.DefaultRegisterer, ingester.PartitionRingName+"-watcher"), util_log.Logger)
	if err != nil {
		return nil, fmt.Errorf("creating KV store for partitions ring watcher: %w", err)
	}

	ringOptions := ring.DefaultPartitionRingOptions()
	ringOptions.ShuffleShardCacheSize = t.Cfg.Ingester.KafkaIngestion.PartitionRingConfig.ShuffleShardCacheSize

	t.PartitionRingWatcher = ring.NewPartitionRingWatcherWithOptions(ingester.PartitionRingName, ingester.PartitionRingKey, kvClient, ringOptions, util_log.Logger, prometheus.WrapRegistererWithPrefix("loki_", prometheus.DefaultRegisterer))
	t.partitionRing = ring.NewPartitionInstanceRing(t.PartitionRingWatcher, t.ring, t.Cfg.Ingester.LifecyclerConfig.RingConfig.HeartbeatTimeout)

	// Expose a web page to view the partitions ring state.
	t.Server.HTTP.Path("/partition-ring").Methods("GET", "POST").Handler(ring.NewPartitionRingPageHandler(t.PartitionRingWatcher, ring.NewPartitionRingEditor(ingester.PartitionRingKey, kvClient)))

	return t.PartitionRingWatcher, nil
}

func (t *Loki) initDataObjExplorer() (services.Service, error) {
	store, err := t.getDataObjBucket("dataobj-explorer")
	if err != nil {
		return nil, err
	}

	explorer, err := explorer.New(store, util_log.Logger)
	if err != nil {
		return nil, err
	}
	path, handler := explorer.Handler()
	t.Server.HTTP.PathPrefix(path).Handler(handler)
	return explorer, nil
}

func (t *Loki) initDataObjBuilder() (services.Service, error) {
	if !t.Cfg.DataObj.Enabled {
		return nil, nil
	}
	store, err := t.getDataObjBucket("dataobj-builder")
	if err != nil {
		return nil, err
	}

	level.Info(util_log.Logger).Log("msg", "initializing dataobj builder")
	dataObjBuilder, err := dataobjbuilder.New(
		t.Cfg.KafkaConfig,
		t.Cfg.DataObj.Builder,
		t.Cfg.DataObj.Uploader,
		store,
		t.scratchStore,
		prometheus.DefaultRegisterer,
		util_log.Logger,
		t.Overrides,
	)
	if err != nil {
		return nil, err
	}
	t.dataObjBuilder = dataObjBuilder

	return t.dataObjBuilder, nil
}

// initChunkBuilderPartitionRing watches the chunk-builders' partition ring, as
// initPartitionRing watches the ingesters', and serves its page.
func (t *Loki) initChunkBuilderPartitionRing() (services.Service, error) {
	if !t.Cfg.ChunkBuilder.Enabled {
		return nil, nil
	}
	ringCfg := t.Cfg.ChunkBuilder.PartitionRing
	kvClient, err := kv.NewClient(ringCfg.KVStore, ring.GetPartitionRingCodec(), kv.RegistererWithKVName(prometheus.DefaultRegisterer, chunkbuilder.PartitionRingName+"-watcher"), util_log.Logger)
	if err != nil {
		return nil, fmt.Errorf("creating KV store for the chunk-builder partition ring watcher: %w", err)
	}

	ringOptions := ring.DefaultPartitionRingOptions()
	ringOptions.ShuffleShardCacheSize = ringCfg.ShuffleShardCacheSize
	t.chunkBuilderPartitionRing = ring.NewPartitionRingWatcherWithOptions(chunkbuilder.PartitionRingName, chunkbuilder.PartitionRingKey, kvClient, ringOptions, util_log.Logger, prometheus.WrapRegistererWithPrefix("loki_", prometheus.DefaultRegisterer))

	// Expose a web page to view the partition ring state, as /partition-ring
	// does for the ingesters' partition ring.
	t.Server.HTTP.Path("/chunk-builder/partition-ring").Methods("GET", "POST").Handler(ring.NewPartitionRingPageHandler(t.chunkBuilderPartitionRing, ring.NewPartitionRingEditor(chunkbuilder.PartitionRingKey, kvClient)))

	return t.chunkBuilderPartitionRing, nil
}

func (t *Loki) initChunkBuilder() (services.Service, error) {
	// Only the chunk-builder target needs this module, so a disabled
	// chunk-builder means the target was selected by mistake.
	if !t.Cfg.ChunkBuilder.Enabled {
		return nil, errors.New("the chunk-builder target needs -chunk-builder.enabled")
	}
	level.Info(util_log.Logger).Log("msg", "initializing chunk-builder")

	// The shutdown marker defaults to the path prefix, as the ingester's.
	if t.Cfg.ChunkBuilder.ShutdownMarkerPath == "" && t.Cfg.Common.PathPrefix != "" {
		t.Cfg.ChunkBuilder.ShutdownMarkerPath = t.Cfg.Common.PathPrefix
	}
	if t.Cfg.ChunkBuilder.ShutdownMarkerPath == "" {
		level.Warn(util_log.Logger).Log("msg", "The config setting shutdown marker path is not set. The /chunk-builder/prepare_shutdown endpoint won't work")
	}

	// The Store module loads -schema-config-file, and the chunk-builder does
	// not depend on it.
	if err := t.Cfg.SchemaConfig.Load(); err != nil {
		return nil, fmt.Errorf("failed to load the schema config: %w", err)
	}

	// The chunk-builder uploads chunks with a chunk client per schema period,
	// and stages the TSDB files of each period with an object client, as the
	// period's TSDB index store uploads its files. Unlike compactor workers,
	// it creates clients for every period, since it builds chunks for any
	// period that its entries fall in. It does not depend on the Store
	// module, which would bring an index with a WAL that it does not need.
	chunkClients := make(map[config.DayTime]client.Client, len(t.Cfg.SchemaConfig.Configs))
	indexClients := make(map[config.DayTime]client.ObjectClient, len(t.Cfg.SchemaConfig.Configs))
	stopClients := func() {
		for _, c := range chunkClients {
			c.Stop()
		}
		for _, c := range indexClients {
			c.Stop()
		}
	}
	for _, periodConfig := range t.Cfg.SchemaConfig.Configs {
		chunkClient, err := storage.NewChunkClient(
			periodConfig.ObjectType,
			ChunkBuilder,
			t.Cfg.StorageConfig,
			t.Cfg.SchemaConfig,
			periodConfig,
			prometheus.DefaultRegisterer,
			t.ClientMetrics,
			util_log.Logger,
		)
		if err != nil {
			stopClients()
			return nil, fmt.Errorf("failed to create the chunk client of the schema period from %s: %w", periodConfig.From, err)
		}
		chunkClients[periodConfig.From] = chunkClient

		indexClient, err := storage.NewObjectClient(periodConfig.ObjectType, ChunkBuilder, t.Cfg.StorageConfig, t.ClientMetrics)
		if err != nil {
			stopClients()
			return nil, fmt.Errorf("failed to create the index object client of the schema period from %s: %w", periodConfig.From, err)
		}
		indexClients[periodConfig.From] = indexClient
	}

	// The checkpoints need conditional writes, which only the objstore
	// buckets have. They live in one store whatever the schema periods, so a
	// new period never moves them.
	checkpointBucket, err := t.getChunkBuilderCheckpointBucket()
	if err != nil {
		stopClients()
		return nil, fmt.Errorf("failed to create the chunk-builder checkpoint store %s: %w", t.Cfg.ChunkBuilder.CheckpointStore, err)
	}

	chunkBuilder, err := chunkbuilder.New(t.Cfg.KafkaConfig, t.Cfg.ChunkBuilder, t.Cfg.SchemaConfig, chunkClients, indexClients, checkpointBucket, t.chunkBuilderPartitionRing, prometheus.DefaultRegisterer, util_log.Logger)
	if err != nil {
		stopClients()
		_ = checkpointBucket.Close()
		return nil, err
	}
	registerChunkBuilderHTTPRoutes(t.Server.HTTP, chunkBuilder)
	return chunkBuilder, nil
}

// chunkBuilderHandlers are the operator endpoints of the chunk-builder.
type chunkBuilderHandlers interface {
	PrepareShutdownHandler(w http.ResponseWriter, r *http.Request)
	PreparePartitionDownscaleHandler(w http.ResponseWriter, r *http.Request)
}

// registerChunkBuilderHTTPRoutes registers the operator endpoints of the
// chunk-builder, as registerIngesterHTTPRoutes registers the ingester's
// prepare-shutdown and prepare partition downscale endpoints.
func registerChunkBuilderHTTPRoutes(router *mux.Router, h chunkBuilderHandlers) {
	httpMiddleware := middleware.Merge(
		serverutil.RecoveryHTTPMiddleware,
	)
	router.Methods("POST", "GET", "DELETE").Path("/chunk-builder/prepare_shutdown").Handler(
		httpMiddleware.Wrap(http.HandlerFunc(h.PrepareShutdownHandler)),
	)
	router.Methods("POST", "GET", "DELETE").Path("/chunk-builder/prepare_partition_downscale").Handler(
		httpMiddleware.Wrap(http.HandlerFunc(h.PreparePartitionDownscaleHandler)),
	)
}

func (t *Loki) initDataObjCompactionPlanner() (services.Service, error) {
	const componentName = "dataobj-compaction-planner"
	if !t.Cfg.DataObj.Enabled || !t.Cfg.DataObj.Compaction.Enabled {
		return nil, nil
	}

	if err := t.Cfg.DataObj.Compaction.Validate(); err != nil {
		return nil, fmt.Errorf("invalid dataobj compaction config: %w", err)
	}

	store, err := t.getDataObjBucket(componentName)
	if err != nil {
		return nil, err
	}
	// The compactor outputs and the ToC reads use the same index prefix as the
	// dataobj-builder.
	indexBucket := metastore.NewIndexBucket(store)

	reg := prometheus.WrapRegistererWith(
		prometheus.Labels{"component": componentName},
		prometheus.DefaultRegisterer,
	)
	tocWriter := metastore.NewTableOfContentsWriter(
		indexBucket,
		metastore.DefaultTocWriterBackoffConfig,
		metastore.DefaultTocBuilderConfig,
		log.With(util_log.Logger, "component", "window-scanner"),
		metastore.NewTocWriterMetrics(reg),
		indexobj.NewBuilderMetrics(reg),
	)

	c, err := enginecompactor.New(enginecompactor.PlannerParams{
		Config:          t.Cfg.DataObj.Compaction,
		IndexBucket:     indexBucket,
		DataBucket:      store,
		MetastoreWriter: tocWriter,
		Limits:          t.Overrides,
		Logger:          util_log.Logger,
		Registerer:      prometheus.DefaultRegisterer,
	})
	if err != nil {
		return nil, err
	}

	if err := c.Scheduler().RegisterMetrics(prometheus.DefaultRegisterer); err != nil {
		return nil, err
	}
	c.Scheduler().Service().AddListener(services.NewListener(
		nil, nil, nil,
		func(_ services.State) { c.Scheduler().UnregisterMetrics(prometheus.DefaultRegisterer) },
		func(_ services.State, _ error) { c.Scheduler().UnregisterMetrics(prometheus.DefaultRegisterer) },
	))

	// Only register the HTTP frame handler when the user provided an
	// advertise address (i.e., remote-worker mode). In-process-only mode
	// does not need a router registration.
	if t.Cfg.DataObj.Compaction.Scheduler.AdvertiseAddr != "" {
		c.Scheduler().RegisterSchedulerServer(t.Server.HTTP)
	}

	// Return the Planner rather than c.Scheduler().Service(). The Planner
	// service runs the coordinator loop. The scheduler service alone would
	// never run it.
	t.dataObjCompactionPlanner = c
	return c, nil
}

func (t *Loki) initDataObjCompactionWorker() (services.Service, error) {
	if !t.Cfg.DataObj.Enabled || !t.Cfg.DataObj.Compaction.Enabled {
		return nil, nil
	}

	if err := t.Cfg.DataObj.Compaction.Validate(); err != nil {
		return nil, fmt.Errorf("invalid dataobj compaction config: %w", err)
	}

	store, err := t.getDataObjBucket("dataobj-compaction-worker")
	if err != nil {
		return nil, err
	}

	// The IndexMerge executor writes merged-index objects under the index
	// prefix. The ToC pointers that the planner writes resolve under the same
	// prefix.
	indexBucket := metastore.NewIndexBucket(store)

	w, err := enginecompactor.NewWorker(enginecompactor.WorkerParams{
		Config:      t.Cfg.DataObj.Compaction.Worker,
		IndexBucket: indexBucket,
		// Source log objects live at the unprefixed dataobj root, so the
		// LogMerge executor reads them through the unprefixed store rather than
		// the index-prefixed bucket used for index I/O and ToC.
		DataBucket:      store,
		ScratchStore:    t.scratchStore,
		IndexobjCfg:     t.Cfg.DataObj.Compaction.IndexobjBuilder,
		TenantOverrides: t.Overrides,
		LogsobjCfg:      t.Cfg.DataObj.Compaction.LogsobjBuilder,
		Logger:          util_log.Logger,
		Registerer:      prometheus.DefaultRegisterer,
	})
	if err != nil {
		return nil, err
	}

	if err := w.RegisterMetrics(prometheus.DefaultRegisterer); err != nil {
		return nil, err
	}
	w.Service().AddListener(services.NewListener(
		nil, nil, nil,
		func(_ services.State) { w.UnregisterMetrics(prometheus.DefaultRegisterer) },
		func(_ services.State, _ error) { w.UnregisterMetrics(prometheus.DefaultRegisterer) },
	))

	// AdvertiseAddr is required by NewWorker, so RegisterWorkerServer
	// always installs a real handler here.
	w.RegisterWorkerServer(t.Server.HTTP)

	t.dataObjCompactionWorker = w
	return w.Service(), nil
}

func (t *Loki) initScratchStore() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", "scratch-store")
	store, err := scratch.Open(logger, t.Cfg.Common.ScratchPath)
	if err != nil {
		return nil, err
	}

	metrics := scratch.NewMetrics()
	if err := metrics.Register(prometheus.DefaultRegisterer); err != nil {
		return nil, err
	}

	t.scratchStore = scratch.ObserveStore(metrics, store)
	return services.NewIdleService(nil, nil), nil
}

// getChunkBuilderCheckpointBucket returns the bucket of the chunk-builder's
// checkpoint store, an object store type or a named store, configured in the
// object_store section of storage_config.
func (t *Loki) getChunkBuilderCheckpointBucket() (objstore.Bucket, error) {
	cfg := t.Cfg.StorageConfig.ObjectStore
	backend := t.Cfg.ChunkBuilder.CheckpointStore
	if st, ok := cfg.NamedStores.LookupStoreType(backend); ok {
		// Override the config with the values of the named store.
		if err := cfg.NamedStores.OverrideConfig(&cfg.Config, backend); err != nil {
			return nil, err
		}
		backend = st
	}
	return bucket.NewClient(context.Background(), backend, cfg.Config, "chunk-builder-checkpoints", util_log.Logger, nil)
}

func (t *Loki) getDataObjBucket(clientName string) (objstore.Bucket, error) {
	schema, err := t.Cfg.SchemaConfig.SchemaForTime(model.Now())
	if err != nil {
		return nil, fmt.Errorf("failed to get schema for now: %w", err)
	}

	// Handle named stores
	cfg := t.Cfg.StorageConfig.ObjectStore
	backend := schema.ObjectType
	if st, ok := cfg.NamedStores.LookupStoreType(schema.ObjectType); ok {
		backend = st
		// override config with values from named store config
		if err := cfg.NamedStores.OverrideConfig(&cfg.Config, schema.ObjectType); err != nil {
			return nil, err
		}
	}

	var objstoreBucket objstore.Bucket
	objstoreBucket, err = bucket.NewClient(context.Background(), backend, cfg.Config, clientName, util_log.Logger, nil)
	if err != nil {
		return nil, err
	}

	if t.Cfg.DataObj.StorageBucketPrefix != "" {
		objstoreBucket = objstore.NewPrefixedBucket(objstoreBucket, t.Cfg.DataObj.StorageBucketPrefix)
	}

	return objstoreBucket, nil
}

func (t *Loki) deleteRequestsClient(clientType string, limits limiter.CombinedLimits) (deletion.DeleteRequestsClient, error) {
	if !t.supportIndexDeleteRequest() || !t.Cfg.CompactorConfig.RetentionEnabled {
		return deletion.NewNoOpDeleteRequestsClient(), nil
	}

	compactorAddress, isGRPCAddress, err := t.compactorAddress()
	if err != nil {
		return nil, err
	}

	reg := prometheus.WrapRegistererWith(prometheus.Labels{"for": "delete_requests", "client_type": clientType}, prometheus.DefaultRegisterer)
	var compactorClient deletion.CompactorClient
	if isGRPCAddress {
		compactorClient, err = compactorclient.NewGRPCClient(compactorAddress, t.Cfg.CompactorGRPCClient, reg)
		if err != nil {
			return nil, err
		}
	} else {
		compactorClient, err = compactorclient.NewHTTPClient(compactorAddress, t.Cfg.CompactorHTTPClient)
		if err != nil {
			return nil, err
		}
	}

	client, err := deletion.NewDeleteRequestsClient(compactorClient, t.deleteClientMetrics, clientType)
	if err != nil {
		return nil, err
	}

	return deletion.NewPerTenantDeleteRequestsClient(client, limits), nil
}

func (t *Loki) createRulerQueryEngine(logger log.Logger, deleteStore deletion.DeleteRequestsClient) (eng *logql.QueryEngine, err error) {
	q, err := querier.New(t.Cfg.Querier, t.Store, nil, t.ingesterQuerier, t.Overrides, deleteStore, logger, nil, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("could not create querier: %w", err)
	}

	return logql.NewEngine(t.Cfg.Querier.Engine, q, t.Overrides, logger), nil
}

func calculateMaxLookBack(pc config.PeriodConfig, maxLookBackConfig, minDuration time.Duration) (time.Duration, error) {
	if pc.ObjectType != indexshipper.FilesystemObjectStoreType && maxLookBackConfig.Nanoseconds() != 0 {
		return 0, errors.New("it is an error to specify a non zero `query_store_max_look_back_period` value when using any object store other than `filesystem`")
	}

	if maxLookBackConfig == 0 {
		// If the QueryStoreMaxLookBackPeriod is still it's default value of 0, set it to the minDuration.
		return minDuration, nil
	} else if maxLookBackConfig > 0 && maxLookBackConfig < minDuration {
		// If the QueryStoreMaxLookBackPeriod is > 0 (-1 is allowed for infinite), make sure it's at least greater than minDuration or throw an error
		return 0, fmt.Errorf("the configured query_store_max_look_back_period of '%v' is less than the calculated default of '%v' "+
			"which is calculated based on the max_chunk_age + 15 minute boltdb-shipper interval + 15 min additional buffer.  Increase this value"+
			"greater than the default or remove it from the configuration to use the default", maxLookBackConfig, minDuration)
	}
	return maxLookBackConfig, nil
}

func calculateAsyncStoreQueryIngestersWithin(queryIngestersWithinConfig, minDuration time.Duration) time.Duration {
	// 0 means do not limit queries, we would also not limit ingester queries from AsyncStore.
	if queryIngestersWithinConfig == 0 {
		return 0
	}

	if queryIngestersWithinConfig < minDuration {
		return minDuration
	}
	return queryIngestersWithinConfig
}

// shipperQuerierIndexUpdateDelay returns duration it could take for queriers to serve the index since it was uploaded.
// It considers upto 3 sync attempts for the indexgateway/queries to be successful in syncing the files to factor in worst case scenarios like
// failures in sync, low download throughput, various kinds of caches in between etc. which can delay the sync operation from getting all the updates from the storage.
func shipperQuerierIndexUpdateDelay(resyncInterval time.Duration) time.Duration {
	return resyncInterval * 3
}

// shipperIngesterIndexUploadDelay returns duration it could take for an index file containing id of a chunk to be uploaded to the shared store since it got flushed.
func shipperIngesterIndexUploadDelay() time.Duration {
	shardDBsByDuration := 15 * time.Minute // TODO(chaudum): This was copied from boltdb-shipper but is also used by tsdb-shipper
	return shardDBsByDuration + indexshipper.UploadInterval
}

// shipperMinIngesterQueryStoreDuration returns minimum duration(with some buffer) ingesters should query their stores to
// avoid missing any logs or chunk ids due to async nature of shipper.
func shipperMinIngesterQueryStoreDuration(maxChunkAge, querierUpdateDelay time.Duration) time.Duration {
	return maxChunkAge + shipperIngesterIndexUploadDelay() + querierUpdateDelay + 5*time.Minute
}

// NewServerService constructs service from Server component.
// servicesToWaitFor is called when server is stopping, and should return all
// services that need to terminate before server actually stops.
// N.B.: this function is NOT Cortex specific, please let's keep it that way.
// Passed server should not react on signals. Early return from Run function is considered to be an error.
func NewServerService(serv *server.Server, servicesToWaitFor func() []services.Service) services.Service {
	serverDone := make(chan error, 1)

	runFn := func(ctx context.Context) error {
		go func() {
			defer close(serverDone)
			serverDone <- serv.Run()
		}()

		select {
		case <-ctx.Done():
			return nil
		case err := <-serverDone:
			if err != nil {
				return err
			}
			return fmt.Errorf("server stopped unexpectedly")
		}
	}

	stoppingFn := func(_ error) error {
		// wait until all modules are done, and then shutdown server.
		for _, s := range servicesToWaitFor() {
			_ = s.AwaitTerminated(context.Background())
		}

		// shutdown HTTP and gRPC servers (this also unblocks Run)
		serv.Shutdown()

		// if not closed yet, wait until server stops.
		<-serverDone
		level.Info(util_log.Logger).Log("msg", "server stopped")
		return nil
	}

	return services.NewBasicService(nil, runFn, stoppingFn)
}

// DisableSignalHandling puts a dummy signal handler
func DisableSignalHandling(config *server.Config) {
	config.SignalHandler = make(ignoreSignalHandler)
}

type ignoreSignalHandler chan struct{}

func (dh ignoreSignalHandler) Loop() {
	<-dh
}

func (dh ignoreSignalHandler) Stop() {
	close(dh)
}

// loglineStoreConfig returns the shared logline.store section with the
// ingester window borrowed from querier.query_ingesters_within. The store has
// no flag for it, and the query frontend narrows with the same value, so every
// target that builds a store must go through here to classify indexes alike.
func (t *Loki) loglineStoreConfig() loglinestore.Config {
	cfg := t.Cfg.Logline.Store
	cfg.QueryIngestersWithin = t.Cfg.Querier.QueryIngestersWithin
	if cfg.QueryIngestersWithin == 0 {
		cfg.QueryIngestersWithin = loglinestore.DefaultQueryIngestersWithin
	}
	return cfg
}

func (t *Loki) initLoglineBuilderPartitionRing() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", LoglineIndexBuilder)

	// The builder reads the producer partition ring the ingesters publish, so
	// it watches the ingester partition ring key over Loki's memberlist. It
	// keeps its own watcher rather than reusing t.PartitionRingWatcher so its
	// logline_partition_ring_* metrics stay unchanged; see the TODO on
	// builder.PartitionRingWatcher.
	var err error
	t.loglinePartitionRing, err = loglinebuilder.NewPartitionRingWatcher(
		t.Cfg.Ingester.KafkaIngestion.PartitionRingConfig.KVStore,
		ingester.PartitionRingKey,
		logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}
	return t.loglinePartitionRing, nil
}

// initLoglineQueryFrontendTripperware wraps the query frontend middleware with
// logline query narrowing: a prefetch layer outside everything already in
// QueryFrontEndMiddleware, and a filter layer right before the frontend sends
// each split request downstream.
func (t *Loki) initLoglineQueryFrontendTripperware() (services.Service, error) {
	cfg := t.Cfg.Logline.Query
	if !cfg.Enabled {
		return nil, nil
	}
	// One n-gram length for the whole index, owned by logline.index. The index
	// does not record it, so a reader must use the value the builder did.
	cfg.NgramLength = t.Cfg.Logline.Index.NgramLength
	cfg.AlignQueriesWithStep = t.Cfg.QueryRange.AlignQueriesWithStep

	wrapped, storeService, cleanup, err := loglinequeryfrontend.WrapMiddleware(
		cfg,
		loglinequeryfrontend.Deps{
			Store:                t.loglineStoreConfig(),
			SchemaConfig:         t.Cfg.SchemaConfig,
			ObjectStore:          t.Cfg.StorageConfig.ObjectStore,
			ResultsCache:         t.Cfg.QueryRange.ResultsCacheConfig.CacheConfig,
			QueryIngestersWithin: t.Cfg.Querier.QueryIngestersWithin,
		},
		// Per-tenant mode and minimum query bytes are limits_config settings,
		// so tenants override them in the runtime config like any limit.
		t.Overrides,
		t.QueryFrontEndMiddleware,
		log.With(util_log.Logger, "module", LoglineQueryFrontendTripperware),
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, fmt.Errorf("initialize logline query frontend tripperware: %w", err)
	}
	t.QueryFrontEndMiddleware = wrapped

	if storeService == nil {
		cleanup()
		return nil, nil
	}
	return storeService, nil
}

func (t *Loki) initLoglineIndexBuilder() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", LoglineIndexBuilder)

	indexStore, err := loglinestore.New(
		context.Background(),
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig.ObjectStore,
		t.loglineStoreConfig(),
		logger,
		prometheus.WrapRegistererWith(prometheus.Labels{"component": "index-builder"}, prometheus.DefaultRegisterer),
	)
	if err != nil {
		return nil, fmt.Errorf("creating logline index store: %w", err)
	}

	// Kafka is copied in from the root kafka_config by applyLoglineKafkaConfig,
	// so there is a single kafka section and a single set of -kafka.* flags.
	svc, err := loglinebuilder.New(
		indexStore,
		t.Cfg.Logline.Builder,
		t.Cfg.Logline.Store.MinDate,
		t.loglinePartitionRing,
		logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}
	return svc, nil
}

func (t *Loki) initLoglineCorrectness() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", LoglineCorrectness)

	// NgramLength has no correctness flag. It is owned by logline.index, and
	// the index does not record it, so a reader must use the value the builder
	// did. The store's ingester window comes from loglineStoreConfig, so
	// IndexesForRange and IndexesExcludedByIngesterWindow match production
	// narrowing. AlignQueriesWithStep comes from query_range, so a metric
	// cycle uses the same step alignment as the query frontend.
	cfg := t.Cfg.Logline.Correctness
	cfg.NgramLength = t.Cfg.Logline.Index.NgramLength
	cfg.AlignQueriesWithStep = t.Cfg.QueryRange.AlignQueriesWithStep

	indexStore, err := loglinestore.New(
		context.Background(),
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig.ObjectStore,
		t.loglineStoreConfig(),
		logger,
		prometheus.WrapRegistererWith(prometheus.Labels{"component": "correctness"}, prometheus.DefaultRegisterer),
	)
	if err != nil {
		return nil, fmt.Errorf("creating logline index store: %w", err)
	}

	svc, err := loglinecorrectness.New(
		indexStore,
		cfg,
		logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}

	loglinecorrectness.RegisterHandlers(t.Server, svc, logger)
	return svc, nil
}

// initLoglineScheduler plans compaction jobs, hands them to logline workers,
// and deletes indexes that are past retention or were merged away.
func (t *Loki) initLoglineScheduler() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", LoglineScheduler)

	indexStore, err := loglinestore.New(
		context.Background(),
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig.ObjectStore,
		t.loglineStoreConfig(),
		logger,
		prometheus.WrapRegistererWith(prometheus.Labels{"component": "compaction-scheduler"}, prometheus.DefaultRegisterer),
	)
	if err != nil {
		return nil, fmt.Errorf("creating logline index store: %w", err)
	}

	// Indexes are shared across tenants, so retention reads every tenant's
	// limits rather than the per-tenant view t.Overrides gives.
	overrides, err := validation.NewOverrides(t.Cfg.LimitsConfig, t.TenantLimits)
	if err != nil {
		return nil, fmt.Errorf("creating logline retention limits: %w", err)
	}

	svc, err := loglinescheduler.New(
		indexStore,
		loglinelimits.NewMaxLimits(overrides, prometheus.DefaultRegisterer),
		loglinescheduler.Config{
			Compaction: t.Cfg.Logline.Compaction,
			Retention:  t.Cfg.Logline.Retention,
		},
		logger,
		prometheus.DefaultRegisterer,
	)
	if err != nil {
		return nil, err
	}

	if err := loglinescheduler.RegisterHandlers(t.Server, svc, logger); err != nil {
		return nil, err
	}
	return svc, nil
}

// initLoglineCompactor runs the compaction jobs handed out by the logline
// scheduler.
func (t *Loki) initLoglineCompactor() (services.Service, error) {
	logger := log.With(util_log.Logger, "module", LoglineCompactor)

	indexStore, err := loglinestore.New(
		context.Background(),
		t.Cfg.SchemaConfig,
		t.Cfg.StorageConfig.ObjectStore,
		t.loglineStoreConfig(),
		logger,
		prometheus.WrapRegistererWith(prometheus.Labels{"component": "compactor"}, prometheus.DefaultRegisterer),
	)
	if err != nil {
		return nil, fmt.Errorf("creating logline index store: %w", err)
	}

	// Merged indexes must apply the same density threshold the builder used.
	return loglinecompactor.New(
		indexStore,
		loglinecompactor.Config{
			Compaction:       t.Cfg.Logline.Compaction,
			DensityThreshold: t.Cfg.Logline.Index.DensityThreshold,
		},
		logger,
		prometheus.DefaultRegisterer,
	)
}
