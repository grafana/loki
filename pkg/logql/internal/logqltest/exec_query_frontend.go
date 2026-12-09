package logqltest

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/metrics"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc"

	"github.com/grafana/loki/v3/pkg/logline"
	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	loglinefrontend "github.com/grafana/loki/v3/pkg/logline/queryfrontend"
	loglinestore "github.com/grafana/loki/v3/pkg/logline/store"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	v2 "github.com/grafana/loki/v3/pkg/lokifrontend/frontend/v2"
	"github.com/grafana/loki/v3/pkg/lokifrontend/frontend/v2/frontendv2pb"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/querier/worker"
	"github.com/grafana/loki/v3/pkg/scheduler"
	"github.com/grafana/loki/v3/pkg/scheduler/schedulerpb"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/validation"
)

const loglineMaxConjunctions = 4

// queryFrontendExecutionStack runs queries through a query-frontend + query-scheduler +
// querier-worker loop over gRPC.
type queryFrontendExecutionStack struct {
	t                    *testing.T
	stackName            string
	queryShardingEnabled bool
	loglineEnabled       bool
	limits               execLimits
	evals                *evalRegistry
	tenantLimits         *queryFrontendTenantLimits
	engineOpts           logql.EngineOpts
	newQuerier           newScriptQuerierFunc
	handler              http.Handler
	handlerForStore      func(*loglinestore.Store) (http.Handler, error)

	// dataObjQueryStart is the time from which the tenant reads stream-first queries from data objects.
	// Both the query-frontend and the querier use it. It is zero when the stack reads no data
	// objects.
	dataObjQueryStart time.Time

	// querierMu guards the swap of querier against reads from in-flight sharded subqueries.
	querierMu       sync.RWMutex
	querier         logql.Querier
	loglineProvider *hintprovider.LoglineHintProvider
}

// newQueryFrontendTimestampFirstStack returns the query-frontend stack in timestamp-first order,
// changed by opts.
func newQueryFrontendTimestampFirstStack(t *testing.T, stackName string, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	o := newStackOptions(opts...)
	return newQueryFrontendStack(t, stackName, o, false, newChunkQuerier, time.Time{})
}

// newQueryFrontendStreamFirstStack returns the query-frontend stack with query sharding and
// stream-first execution on, changed by opts.
func newQueryFrontendStreamFirstStack(t *testing.T, stackName string, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	o := newStackOptions(append([]stackOption{withQuerySharding()}, opts...)...)
	return newQueryFrontendStack(t, stackName, o, true, newChunkQuerier, time.Time{})
}

// newQueryFrontendDataObjStack returns the query-frontend stack with query sharding and
// stream-first execution on, changed by opts. The stack reads all the data of stream-first queries
// from data objects.
func newQueryFrontendDataObjStack(t *testing.T, stackName string, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	return newQueryFrontendDataObjStackFrom(t, stackName, epoch, opts...)
}

// newQueryFrontendDataObjAndChunkStack returns the query-frontend stack with query sharding and
// stream-first execution on, changed by opts. The stack reads the data of stream-first queries
// from chunks before splitDataObjStart and from data objects after.
func newQueryFrontendDataObjAndChunkStack(t *testing.T, stackName string, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	return newQueryFrontendDataObjStackFrom(t, stackName, epoch.Add(splitDataObjStart), opts...)
}

// newQueryFrontendDataObjMetastoreGatewayStack returns the query-frontend stack with query sharding
// and stream-first execution on, changed by opts. The stack reads all the data of stream-first
// queries from data objects. Its querier resolves the sections of the index runs via a metastore
// gateway.
func newQueryFrontendDataObjMetastoreGatewayStack(t *testing.T, stackName string, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	o := newStackOptions(append([]stackOption{withQuerySharding()}, opts...)...)
	return newQueryFrontendStack(t, stackName, o, true, newTestingMetastoreGateway(t).newQuerierFunc(epoch), epoch)
}

// newQueryFrontendDataObjStackFrom returns the query-frontend stack with query sharding and
// stream-first execution on, changed by opts. The stack reads the data of stream-first queries
// from data objects from dataObjQueryStart on.
func newQueryFrontendDataObjStackFrom(t *testing.T, stackName string, dataObjQueryStart time.Time, opts ...stackOption) (*queryFrontendExecutionStack, error) {
	o := newStackOptions(append([]stackOption{withQuerySharding()}, opts...)...)
	return newQueryFrontendStack(t, stackName, o, true, newDataObjQuerierFunc(dataObjQueryStart), dataObjQueryStart)
}

// newQueryFrontendStack builds a self-contained query-frontend + query-scheduler +
// querier-worker loop wired over gRPC, changed by o. The querier runs queries over the querier that
// newQuerier builds, in stream-first order when streamFirstExecutionEnabled is set.
//
// A non-zero dataObjQueryStart turns data objects on in the query-frontend from that time on. The
// query-frontend then marks the queries that a querier may read from data objects.
func newQueryFrontendStack(t *testing.T, stackName string, o stackOptions, streamFirstExecutionEnabled bool, newQuerier newScriptQuerierFunc, dataObjQueryStart time.Time) (*queryFrontendExecutionStack, error) {
	var (
		logger       = log.NewNopLogger()
		ctx          = context.Background()
		schemaConfig = newQueryFrontendSchemaConfig()
		limits       = newExecLimits(o, streamFirstExecutionEnabled, nil)
		engineOpts   = newEngineOpts(o)
	)

	s := &queryFrontendExecutionStack{t: t, queryShardingEnabled: o.queryShardingEnabled, loglineEnabled: o.loglineEnabled, stackName: stackName, limits: limits, evals: newEvalRegistry(), engineOpts: engineOpts, newQuerier: newQuerier, dataObjQueryStart: dataObjQueryStart}

	var shutdown []func()
	stop := func() {
		for i := len(shutdown) - 1; i >= 0; i-- {
			shutdown[i]()
		}
	}
	abort := func(err error) (*queryFrontendExecutionStack, error) {
		stop()
		return nil, err
	}

	overrides, tenantLimits, err := newQueryFrontendOverrides(limits, dataObjQueryStart, o.loglineEnabled)
	if err != nil {
		return abort(err)
	}
	s.tenantLimits = tenantLimits

	// Start the query-scheduler.
	schedulerReg := prometheus.NewRegistry()
	var schedulerCfg scheduler.Config
	flagext.DefaultValues(&schedulerCfg)
	schedulerCfg.UseSchedulerRing = false
	schedulerInstance, err := scheduler.NewScheduler(schedulerCfg, overrides, logger, nil, schedulerReg, constants.Loki)
	if err != nil {
		return abort(err)
	}
	schedulerListener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		return abort(err)
	}
	schedulerServer := grpc.NewServer()
	schedulerpb.RegisterSchedulerForFrontendServer(schedulerServer, schedulerInstance)
	schedulerpb.RegisterSchedulerForQuerierServer(schedulerServer, schedulerInstance)
	go schedulerServer.Serve(schedulerListener) //nolint:errcheck
	shutdown = append(shutdown, schedulerServer.GracefulStop)
	if err := services.StartAndAwaitRunning(ctx, schedulerInstance); err != nil {
		return abort(err)
	}
	shutdown = append(shutdown, func() { _ = services.StopAndAwaitTerminated(ctx, schedulerInstance) })
	schedulerAddr := schedulerListener.Addr().String()

	// Frontend. Its own gRPC listener receives results straight from the querier, so the
	// advertised address/port must point at it before NewFrontend wires the scheduler workers.
	frontendListener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		return abort(err)
	}
	frontendHost, frontendPortStr, err := net.SplitHostPort(frontendListener.Addr().String())
	if err != nil {
		return abort(err)
	}
	frontendPort, err := strconv.Atoi(frontendPortStr)
	if err != nil {
		return abort(err)
	}
	var frontendCfg v2.Config
	flagext.DefaultValues(&frontendCfg)
	frontendCfg.SchedulerAddress = schedulerAddr
	frontendCfg.Addr = frontendHost
	frontendCfg.Port = frontendPort
	// Send the parsed query plan to the querier, not just the query string. Sharding rewrites some
	// aggregations into internal ops (e.g. __quantile_sketch_over_time__) that are not valid LogQL
	// text; carrying the plan lets the querier use the AST instead of re-parsing it.
	frontendCfg.Encoding = v2.EncodingProtobuf
	frontendInstance, err := v2.NewFrontend(frontendCfg, nil, logger, prometheus.NewRegistry(), queryrange.DefaultCodec, constants.Loki)
	if err != nil {
		return abort(err)
	}
	// The querier sends results back to the frontend over this listener with the org in gRPC
	// metadata; extract it into the context so the frontend's QueryResult can read the tenant.
	// The interceptor tolerates a missing org so the pool's health checks (no org) still pass.
	frontendGRPC := grpc.NewServer(grpc.ChainUnaryInterceptor(extractOrgUnaryInterceptor))
	frontendv2pb.RegisterFrontendForQuerierServer(frontendGRPC, frontendInstance)
	go frontendGRPC.Serve(frontendListener) //nolint:errcheck
	shutdown = append(shutdown, frontendGRPC.GracefulStop)
	if err := services.StartAndAwaitRunning(ctx, frontendInstance); err != nil {
		return abort(err)
	}
	shutdown = append(shutdown, func() { _ = services.StopAndAwaitTerminated(ctx, frontendInstance) })

	// Querier worker + handler.
	var workerCfg worker.Config
	flagext.DefaultValues(&workerCfg)
	workerCfg.SchedulerAddress = schedulerAddr
	workerCfg.QuerierID = "logqltest"
	workerCfg.MaxConcurrent = 16
	workerInstance, err := worker.NewQuerierWorker(workerCfg, nil, s.queryHandler(logger), logger, prometheus.NewRegistry(), queryrange.DefaultCodec)
	if err != nil {
		return abort(err)
	}
	if err := services.StartAndAwaitRunning(ctx, workerInstance); err != nil {
		return abort(err)
	}
	shutdown = append(shutdown, func() { _ = services.StopAndAwaitTerminated(ctx, workerInstance) })

	// Tripperware + serialize handler: decode an HTTP request, run it through the tripperware onto
	// the frontend, encode the response back.
	tripperware, stopper, err := newQueryFrontendTripperware(logger, engineOpts, overrides, schemaConfig, o.queryShardingEnabled, !dataObjQueryStart.IsZero())
	if err != nil {
		return abort(err)
	}
	if stopper != nil {
		shutdown = append(shutdown, stopper.Stop)
	}
	// Logline hint planning runs in the frontend, so a new store also requires a new frontend
	// handler. Index lookups moved to queriers in https://github.com/grafana/loki-private/issues/2818,
	// but planning still uses the frontend's catalog. Reuse the existing transport services.
	s.handlerForStore = func(indexStore *loglinestore.Store) (http.Handler, error) {
		middleware := tripperware
		if o.loglineEnabled {
			cfg := loglinefrontend.Config{Enabled: true, NgramLength: logline.DefaultNgramLength, MaxConjunctions: loglineMaxConjunctions}
			var err error
			middleware, _, err = loglinefrontend.WrapMiddlewareWithStore(cfg, loglinefrontend.Deps{}, overrides, indexStore, middleware, logger, prometheus.NewRegistry())
			if err != nil {
				return nil, err
			}
		}
		return queryrange.NewSerializeHTTPHandler(middleware.Wrap(frontendInstance), queryrange.DefaultCodec), nil
	}

	// Wait for the query-frontend<->query-scheduler and querier<->query-scheduler connections to establish.
	if err := waitReady(ctx, frontendInstance, schedulerReg, 15*time.Second); err != nil {
		return abort(err)
	}

	t.Cleanup(stop)
	return s, nil
}

func (s *queryFrontendExecutionStack) name() string {
	return s.stackName
}

func (s *queryFrontendExecutionStack) isQueryShardingSupported() bool {
	return s.queryShardingEnabled
}

func (s *queryFrontendExecutionStack) isStreamFirstEnabled() bool {
	return s.limits.StreamFirstExecutionEnabled(tenant)
}

func (*queryFrontendExecutionStack) isEvalSupported(_ evalCmd, exp expectations) bool {
	// A scalar cannot round-trip the response codec.
	return exp.scalar == nil
}

func (s *queryFrontendExecutionStack) setStores(stores *scriptStores) {
	q := s.newQuerier(s.t, stores)
	var provider *hintprovider.LoglineHintProvider
	if s.loglineEnabled {
		var err error
		// There is no polling lifecycle to invalidate cached index metadata.
		provider, err = hintprovider.NewLoglineHintProvider(stores.logline, logline.DefaultNgramLength, 0, loglineMaxConjunctions, nil, log.NewNopLogger(), nil)
		require.NoError(s.t, err)
	}
	handler, err := s.handlerForStore(stores.logline)
	require.NoError(s.t, err)

	s.querierMu.Lock()
	s.querier = q
	s.loglineProvider = provider
	s.querierMu.Unlock()
	s.handler = handler
}

func (s *queryFrontendExecutionStack) eval(cmd evalCmd) (logqlmodel.Result, error) {
	defer s.tenantLimits.set(cmd.limits)()
	evalTag, release := s.evals.register(cmd.limits)
	defer release()

	var lokiReq queryrangebase.Request
	if cmd.mode == evalInstant {
		lokiReq = &queryrange.LokiInstantRequest{
			Query:     cmd.query,
			Limit:     1000,
			TimeTs:    epoch.Add(cmd.ts),
			Direction: cmd.direction,
			Path:      "/loki/api/v1/query",
		}
	} else {
		lokiReq = &queryrange.LokiRequest{
			Query:     cmd.query,
			Limit:     1000,
			Step:      cmd.step.Milliseconds(),
			StartTs:   epoch.Add(cmd.start),
			EndTs:     epoch.Add(cmd.end),
			Direction: cmd.direction,
			Path:      "/loki/api/v1/query_range",
		}
	}

	baseCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The harness calls the handler directly, so it sets the query tag on the context as the HTTP
	// server's middleware would.
	userCtx := httpreq.InjectQueryTags(user.InjectOrgID(baseCtx, tenant), evalTag)

	// EncodeRequest only serialises the query string and range into a URL; it never parses, so
	// even a malformed query reaches the server, where DecodeRequest parses it and surfaces the
	// error.
	httpReq, err := queryrange.DefaultCodec.EncodeRequest(userCtx, lokiReq)
	if err != nil {
		return logqlmodel.Result{}, err
	}

	// Add flag to categorize labels. This is mimicking standard behavior of our most important client: Grafana
	flags := httpreq.NewEncodingFlags(httpreq.FlagCategorizeLabels)
	httpreq.AddEncodingFlags(httpReq, flags)
	httpReq = httpReq.WithContext(httpreq.AddEncodingFlagsToContext(userCtx, flags))

	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, httpReq)

	respObj, err := queryrange.DefaultCodec.DecodeResponse(userCtx, rec.Result(), lokiReq)
	if err != nil {
		return logqlmodel.Result{}, err
	}
	res, err := queryrange.ResponseToResult(respObj)
	if err != nil {
		return res, err
	}
	return res, checkDataObjReads(cmd.query, res, s.dataObjQueryStart)
}

// queryHandler creates and returns a query handler function.
func (s *queryFrontendExecutionStack) queryHandler(logger log.Logger) queryrangebase.HandlerFunc {
	return func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
		if _, ok := req.(*logproto.IndexStatsRequest); ok {
			return &queryrange.IndexStatsResponse{
				// Answer index-stats probes with a synthetic byte count that – in conjunction with
				// the configured TSDBMaxBytesPerShard – is designed to always trigger query sharding.
				Response: &logproto.IndexStatsResponse{Bytes: 4 * 1024},
			}, nil
		}

		s.querierMu.RLock()
		q := s.querier
		provider := s.loglineProvider
		s.querierMu.RUnlock()
		if q == nil {
			return nil, fmt.Errorf("querier not ready")
		}

		if req, ok := req.(*logproto.LoglineIndexRequest); ok {
			if provider == nil {
				return nil, fmt.Errorf("logline hint provider not configured")
			}
			expr, err := syntax.ParseExpr(req.Expr)
			if err != nil {
				return nil, err
			}
			res, err := provider.QueryHints(ctx, expr, req)
			if err != nil {
				return nil, err
			}
			return &queryrange.LoglineIndexResponse{Response: res}, nil
		}

		eval, err := s.evals.lookup(httpreq.ExtractQueryTagsFromContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("logqltest: %w", err)
		}
		engine := logql.NewEngine(s.engineOpts, q, s.limits.withEval(eval), logger)

		params, err := queryrange.ParamsFromRequest(req)
		if err != nil {
			return nil, err
		}

		// The streams are written under the package tenant, so run the query as that tenant.
		execCtx := user.InjectOrgID(ctx, tenant)
		res, err := engine.Query(params).Exec(execCtx)
		if err != nil {
			return nil, err
		}
		return queryrange.ResultToResponse(res, params)
	}
}

// defaultMaxQuerySeries returns the default series limit of a tenant. It reads the default once.
var defaultMaxQuerySeries = sync.OnceValue(func() int {
	var limits validation.Limits
	flagext.DefaultValues(&limits)
	return limits.MaxQuerySeries
})

// newQueryFrontendOverrides returns the limits of the query-frontend. They take the series limit and
// stream-first execution from querierLimits, so the query-frontend and the querier agree. The
// returned queryFrontendTenantLimits changes the series limit for one eval. The tenant reads data
// objects from dataObjQueryStart on. A zero dataObjQueryStart turns them off.
func newQueryFrontendOverrides(querierLimits logql.Limits, dataObjQueryStart time.Time, loglineEnabled bool) (*validation.Overrides, *queryFrontendTenantLimits, error) {
	var limits validation.Limits
	flagext.DefaultValues(&limits)

	limits.MaxQuerySeries = querierLimits.MaxQuerySeries(tenant)
	limits.MaxQueryIntermediateSeries = querierLimits.MaxQueryIntermediateSeries(tenant)
	limits.StreamFirstExecutionEnabled = querierLimits.StreamFirstExecutionEnabled(tenant)
	limits.DataObjQueryStartTime = flagext.Time(dataObjQueryStart)
	if loglineEnabled {
		limits.LoglineQueryMode = "live"
		// Script datasets are smaller than the production byte threshold.
		limits.LoglineQueryMinQueryBytesForIndex = 0
	}

	// Set both bytes-per-shard limits to a low value to deterministically fan out each query into a
	// handful of shards.
	if err := limits.TSDBMaxBytesPerShard.Set("1024"); err != nil {
		return nil, nil, err
	}
	if err := limits.DataObjMaxBytesPerShard.Set("1024"); err != nil {
		return nil, nil, err
	}

	// Disable split-by-interval. The metric query splitter aligns sub-query boundaries to the
	// absolute step grid, which shifts range-query points, and then causes mismatches with assertions.
	_ = limits.QuerySplitDuration.Set("0")
	_ = limits.InstantMetricQuerySplitDuration.Set("0")

	tenantLimits := newQueryFrontendTenantLimits(limits)
	overrides, err := validation.NewOverrides(limits, tenantLimits)
	return overrides, tenantLimits, err
}

// queryFrontendTenantLimits are the query-frontend's limits for the tenant. They are base, with the
// series limits of the running eval applied when it sets any. They are safe for concurrent use.
type queryFrontendTenantLimits struct {
	base *validation.Limits
	eval atomic.Pointer[validation.Limits]
}

// newQueryFrontendTenantLimits returns tenant limits that are base until an eval sets a limit.
func newQueryFrontendTenantLimits(base validation.Limits) *queryFrontendTenantLimits {
	return &queryFrontendTenantLimits{base: &base}
}

// set makes the series limits that eval sets the tenant's series limits, and returns the function
// that restores the base limits once the eval ends. An eval that sets no limit leaves the base
// limits as they are.
func (l *queryFrontendTenantLimits) set(eval evalLimits) (reset func()) {
	if eval.maxQuerySeries > 0 || eval.maxQueryIntermediateSeries > 0 {
		limits := *l.base
		if eval.maxQuerySeries > 0 {
			limits.MaxQuerySeries = eval.maxQuerySeries
		}
		if eval.maxQueryIntermediateSeries > 0 {
			limits.MaxQueryIntermediateSeries = eval.maxQueryIntermediateSeries
		}
		l.eval.Store(&limits)
	}
	return func() { l.eval.Store(nil) }
}

func (l *queryFrontendTenantLimits) TenantLimits(string) *validation.Limits {
	if limits := l.eval.Load(); limits != nil {
		return limits
	}
	return l.base
}

func (l *queryFrontendTenantLimits) AllByUserID() map[string]*validation.Limits {
	return map[string]*validation.Limits{tenant: l.TenantLimits(tenant)}
}

// newQueryFrontendSchemaConfig creates the schema config used by the query-frontend execution stack.
func newQueryFrontendSchemaConfig() config.SchemaConfig {
	schema := config.SchemaConfig{Configs: []config.PeriodConfig{{
		From:       config.DayTime{Time: model.Earliest},
		IndexType:  "tsdb",
		ObjectType: "filesystem",
		Schema:     "v13",
		IndexTables: config.IndexPeriodicTableConfig{
			PathPrefix:          "index/",
			PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour},
		},
	}}}

	// Pre-warm VersionAsInt to avoid a data race condition.
	for i := range schema.Configs {
		_, _ = schema.Configs[i].VersionAsInt()
	}

	return schema
}

func newQueryFrontendTripperware(logger log.Logger, engineOpts logql.EngineOpts, overrides *validation.Overrides, schema config.SchemaConfig, sharded, dataObjEnabled bool) (queryrangebase.Middleware, queryrange.Stopper, error) {
	var cfg queryrange.Config
	flagext.DefaultValues(&cfg)
	// The querier of the stack reads data objects up to now, with no storage lag.
	cfg.DataObjEnabled = dataObjEnabled
	cfg.CacheResults = false
	cfg.CacheIndexStatsResults = false
	cfg.CacheVolumeResults = false
	cfg.CacheInstantMetricResults = false
	cfg.CacheSeriesResults = false
	cfg.CacheLabelResults = false

	// Match the direct path exactly: no step alignment, single execution (no retries).
	cfg.AlignQueriesWithStep = false
	cfg.MaxRetries = 0
	cfg.ShardedQueries = sharded

	// Enable the aggregations that only shard behind this flag. quantile_over_time uses the
	// count-min/quantile sketch path; first/last_over_time use the timestamp-carrying merge path;
	// approx_count_distinct uses the HyperLogLog sketch path.
	cfg.ShardAggregations = []string{"quantile_over_time", "first_over_time", "last_over_time", "approx_topk", "approx_count_distinct"}

	return queryrange.NewMiddleware(
		cfg,
		engineOpts,
		nil,
		logger,
		overrides,
		schema,
		nil,
		false,
		prometheus.NewRegistry(),
		constants.Loki,
	)
}

func waitReady(ctx context.Context, frontendInstance *v2.Frontend, schedulerReg prometheus.Gatherer, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var connectedQueriers float64
	for time.Now().Before(deadline) {
		mfm, err := metrics.NewMetricFamilyMapFromGatherer(schedulerReg)
		if err != nil {
			return err
		}
		connectedQueriers = mfm.SumGauges("loki_query_scheduler_connected_querier_clients")
		if frontendInstance.CheckReady(ctx) == nil && connectedQueriers >= 1 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("frontend/scheduler/querier connections did not establish within %s (frontend ready=%v, connected queriers=%v)",
		timeout, frontendInstance.CheckReady(ctx) == nil, connectedQueriers)
}

// extractOrgUnaryInterceptor lifts the org id from gRPC metadata into the request context so the
// frontend's QueryResult can read the tenant. A missing org is tolerated so an unauthenticated
// call still passes.
func extractOrgUnaryInterceptor(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	if _, newCtx, err := user.ExtractFromGRPCRequest(ctx); err == nil {
		ctx = newCtx
	}
	return handler(ctx, req)
}
