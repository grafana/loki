package indexgateway

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"slices"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/grpcclient"
	"github.com/grafana/dskit/instrument"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/grafana/loki/v3/pkg/distributor/clientpool"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/discovery"
	"github.com/grafana/loki/v3/pkg/util/jumphash"
)

// ClientConfig configures the Index Gateway client used to communicate with
// the Index Gateway server.
type ClientConfig struct {
	// Mode sets in which mode the client will operate. It is actually defined at the
	// index_gateway YAML section and reused here.
	Mode Mode `yaml:"-"`

	// PoolConfig defines the behavior of the gRPC connection pool used to communicate
	// with the Index Gateway.
	//
	// Only relevant for the ring mode.
	// It is defined at the distributors YAML section and reused here.
	PoolConfig clientpool.PoolConfig `yaml:"-"`

	// Ring is the Index Gateway ring used to find the appropriate Index Gateway instance
	// this client should talk to.
	//
	// Only relevant for the ring mode.
	Ring ring.ReadRing `yaml:"-"`

	// GRPCClientConfig configures the gRPC connection between the Index Gateway client and the server.
	//
	// Used by both, ring and simple mode.
	GRPCClientConfig grpcclient.Config `yaml:"grpc_client_config"`

	// Address of the Index Gateway instance responsible for retaining the index for all tenants.
	//
	// Only relevant for the simple mode.
	Address string `yaml:"server_address,omitempty"`

	// Forcefully disable the use of the index gateway client for the storage.
	// This is mainly useful for the index-gateway component which should always use the storage.
	Disabled bool `yaml:"-"`

	// LogGatewayRequests configures if requests sent to the gateway should be logged or not.
	// The log messages are of type debug and contain the address of the gateway and the relevant tenant.
	LogGatewayRequests bool `yaml:"log_gateway_requests"`

	GRPCUnaryClientInterceptors  []grpc.UnaryClientInterceptor  `yaml:"-"`
	GRCPStreamClientInterceptors []grpc.StreamClientInterceptor `yaml:"-"`

	TimeBasedShardingBuckets []string `yaml:"time_based_sharding_buckets" category:"Experimental"`

	// MinShuffleShardSize is the minimum number of index gateway instances included in the
	// shuffle shard, regardless of the max-capacity setting. Only applies to simple mode.
	MinShuffleShardSize int `yaml:"min_shuffle_shard_size"`

	// MaxInFlightRequests caps concurrent RPCs across all requests from this client.
	// Requests reserve their RPC slots up front. Zero disables the cap.
	MaxInFlightRequests int `yaml:"max_in_flight_requests" category:"experimental"`

	// MaxRetries caps how many further index gateway instances a failed request is tried
	// against. -1 preserves the legacy retry limits; zero disables retries.
	MaxRetries int `yaml:"max_retries" category:"experimental"`

	// PerIndexOwnership is copied from the index gateway config. The client
	// routes to table owners for schema periods with a sharded index copy.
	PerIndexOwnership bool `yaml:"-"`

	// PerIndexMaxConcurrentParts caps how many parts of one request are in flight
	// at once when routing to index owners.
	PerIndexMaxConcurrentParts int `yaml:"per_index_max_concurrent_parts" category:"experimental" doc:"hidden"`

	// TableRange is the range of index tables of the schema period this client
	// serves. It is set by the store and used when routing to table owners.
	TableRange config.TableRange `yaml:"-"`
}

// RegisterFlagsWithPrefix register client-specific flags with the given prefix.
//
// Flags that are used by both, client and server, are defined in the indexgateway package.
func (i *ClientConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	i.GRPCClientConfig.RegisterFlagsWithPrefix(prefix+".grpc", f)
	f.StringVar(&i.Address, prefix+".server-address", "", "Hostname or IP of the Index Gateway gRPC server running in simple mode. Can also be prefixed with dns+, dnssrv+, or dnssrvnoa+ to resolve a DNS A record with multiple IP's, a DNS SRV record with a followup A record lookup, or a DNS SRV record without a followup A record lookup, respectively.")
	f.BoolVar(&i.LogGatewayRequests, prefix+".log-gateway-requests", false, "Whether requests sent to the gateway should be logged or not.")

	// Routing in simple mode.
	f.Var(
		(*flagext.StringSlice)(&i.TimeBasedShardingBuckets),
		prefix+".time-based-sharding-buckets",
		"Experimental: Defines buckets for time-based sharding. Time based sharding only takes affect when index gateways run in simple mode. To enable client side time-based sharding of queries across index gateway instances set at least one bucket in the format of a string representation of a time.Duration, e.g. ['168h', '336h', '504h']",
	)
	f.IntVar(&i.MinShuffleShardSize, prefix+".min-shuffle-shard-size", 3, "Minimum number of index gateway instances included in the shuffle shard, regardless of the max-capacity setting. A value of 0 disables the minimum. Only applies to simple mode.")

	// Request limits in both modes.
	f.IntVar(&i.MaxInFlightRequests, prefix+".max-in-flight-requests", 0, "Experimental: Maximum number of concurrent RPCs this index gateway client can reserve across requests. Each request reserves available slots up front and reserves one slot for each part it can send in parallel. If no slots are available, the request is rejected immediately with HTTP 503. The limit applies per client, with one client per schema period. 0 disables the limit.")
	f.IntVar(&i.MaxRetries, prefix+".max-retries", -1, "Experimental: Maximum number of other index gateway instances a failed request is retried against. Each instance is tried at most once, so a request makes at most this many retries plus one attempt in total. Bounding this stops a single request from walking every replica, which can otherwise block the calling goroutine for the sum of every replica's timeout. -1 preserves the existing behavior: up to 2 retries for GetShards and all candidate instances for other requests. 0 disables retries.")

	// Routing in ring mode.
	f.IntVar(&i.PerIndexMaxConcurrentParts, prefix+".per-index-max-concurrent-parts", 8, "Experimental: Maximum number of parts of one request sent at once when routing to index owners. Applies to schema periods with a sharded_path_prefix when -index-gateway.per-index-ownership.enabled is set in ring mode. The request reserves up to this many RPC slots under -"+prefix+".max-in-flight-requests and reuses them until it finishes.")
}

func (i *ClientConfig) RegisterFlags(f *flag.FlagSet) {
	i.RegisterFlagsWithPrefix("index-gateway-client", f)
}

// Validate returns an error if the configuration is not usable.
func (i *ClientConfig) Validate() error {
	if i.MaxInFlightRequests < 0 {
		return errors.New("index gateway client max-in-flight-requests must be greater than or equal to 0")
	}
	if i.MaxRetries < -1 {
		return errors.New("index gateway client max-retries must be greater than or equal to -1")
	}
	if i.PerIndexMaxConcurrentParts < 1 {
		return errors.New("index gateway client per-index-max-concurrent-parts must be greater than or equal to 1")
	}
	return nil
}

// validatePerIndex checks the requirements for clients that route to table owners.
func (i *ClientConfig) validatePerIndex() error {
	if !i.perIndex() {
		return nil
	}
	if i.PerIndexMaxConcurrentParts < 1 {
		return errors.New("index gateway client per-index-max-concurrent-parts must be greater than or equal to 1")
	}
	if p := i.TableRange.PeriodConfig.IndexTables.Period; p != config.ObjectStorageIndexRequiredPeriod {
		return fmt.Errorf("index gateway client per-index routing requires an index period of %s, got %s", config.ObjectStorageIndexRequiredPeriod, p)
	}
	return nil
}

type GatewayClient struct {
	logger                            log.Logger
	cfg                               ClientConfig
	storeGatewayClientRequestDuration *prometheus.HistogramVec
	retriesHistogram                  *prometheus.HistogramVec
	inFlight                          *inFlightGate
	ownership                         *IndexOwnership
	fanoutMetrics                     *fanoutMetrics
	dnsProvider                       discovery.DNS
	pool                              *client.Pool
	ring                              ring.ReadRing
	limits                            Limits
	buckets                           []time.Duration
	done                              chan struct{}
}

// NewGatewayClient instantiates a new client used to communicate with an Index Gateway instance.
//
// If it is configured to be in ring mode, a pool of GRPC connections to all Index Gateway instances is created using a ring.
// Otherwise, it creates a GRPC connection pool to as many addresses as can be resolved from the given address.
func NewGatewayClient(cfg ClientConfig, r prometheus.Registerer, limits Limits, logger log.Logger, metricsNamespace string) (*GatewayClient, error) {
	if err := cfg.validatePerIndex(); err != nil {
		return nil, err
	}

	latency := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: constants.Loki,
		Name:      "index_gateway_request_duration_seconds",
		Help:      "Time (in seconds) spent serving requests when using the index gateway",
		Buckets:   instrument.DefBuckets,
	}, []string{"operation", "status_code"})
	if r != nil {
		err := r.Register(latency)
		if err != nil {
			alreadyErr, ok := err.(prometheus.AlreadyRegisteredError)
			if !ok {
				return nil, err
			}
			latency = alreadyErr.ExistingCollector.(*prometheus.HistogramVec)
		}
	}

	retries := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: constants.Loki,
		Name:      "index_gateway_request_retries",
		Help:      "Number of retries attempted before a successful or failed index gateway request",
		Buckets:   []float64{0, 1, 2, 3, 4, 5, 10, 15, 20, 25, 30, 40, 50, 100},
	}, []string{"status"})
	if r != nil {
		err := r.Register(retries)
		if err != nil {
			alreadyErr, ok := err.(prometheus.AlreadyRegisteredError)
			if !ok {
				return nil, err
			}
			retries = alreadyErr.ExistingCollector.(*prometheus.HistogramVec)
		}
	}

	buckets := make([]time.Duration, len(cfg.TimeBasedShardingBuckets))
	for i := range len(buckets) {
		b, err := time.ParseDuration(cfg.TimeBasedShardingBuckets[i])
		if err != nil {
			level.Warn(logger).Log("msg", "failed to parse time duration of bucket", "err", err.Error(), "value", cfg.TimeBasedShardingBuckets[i])
			continue
		}
		buckets[i] = b.Abs() * -1 // Buckets reference times in the past, so we need negative durations
	}
	// Sort descending, since we have negative duration values
	slices.SortFunc(buckets, func(a, b time.Duration) int { return cmp.Compare(b, a) })

	gateReg := prometheus.WrapRegistererWithPrefix("loki_index_gateway_client_", r)

	sgClient := &GatewayClient{
		logger:                            logger,
		cfg:                               cfg,
		storeGatewayClientRequestDuration: latency,
		retriesHistogram:                  retries,
		inFlight:                          newInFlightGate(cfg.MaxInFlightRequests, gateReg),
		ring:                              cfg.Ring,
		limits:                            limits,
		buckets:                           buckets,
		done:                              make(chan struct{}),
	}
	if cfg.perIndex() {
		sgClient.ownership = NewIndexOwnership(cfg.Ring)
		sgClient.fanoutMetrics = newFanoutMetrics(r)
	}

	unaryInterceptors, streamInterceptors := instrumentation(cfg, sgClient.storeGatewayClientRequestDuration)
	dialOpts, err := cfg.GRPCClientConfig.DialOption(unaryInterceptors, streamInterceptors, middleware.NoOpInvalidClusterValidationReporter)
	if err != nil {
		return nil, errors.Wrap(err, "index gateway grpc dial option")
	}
	dialOpts = append(dialOpts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	factory := func(addr string) (client.PoolClient, error) {
		igPool, err := NewClientPool(addr, dialOpts)
		if err != nil {
			return nil, errors.Wrap(err, "new index gateway grpc pool")
		}

		return igPool, nil
	}

	//FIXME(ewelch) we don't expose the pool configs nor set defaults, and register flags is kind of messed up with remote config being defined somewhere else
	//make a separate PR to make the pool config generic so it can be used with proper names in multiple places.
	sgClient.cfg.PoolConfig.RemoteTimeout = 2 * time.Second
	sgClient.cfg.PoolConfig.ClientCleanupPeriod = 5 * time.Second
	sgClient.cfg.PoolConfig.HealthCheckIngesters = true

	if sgClient.cfg.Mode == RingMode {
		sgClient.pool = clientpool.NewPool("index-gateway", sgClient.cfg.PoolConfig, sgClient.ring, client.PoolAddrFunc(factory), logger, metricsNamespace)
	} else {
		// Note we don't use clientpool.NewPool because we want to provide our own discovery function
		poolCfg := client.PoolConfig{
			CheckInterval:      sgClient.cfg.PoolConfig.ClientCleanupPeriod,
			HealthCheckEnabled: sgClient.cfg.PoolConfig.HealthCheckIngesters,
			HealthCheckTimeout: sgClient.cfg.PoolConfig.RemoteTimeout,
		}
		clients := prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_clients",
			Help:      "The current number of index gateway clients.",
		})
		if r != nil {
			err := r.Register(clients)
			if err != nil {
				alreadyErr, ok := err.(prometheus.AlreadyRegisteredError)
				if !ok {
					return nil, err
				}
				clients = alreadyErr.ExistingCollector.(prometheus.Gauge)
			}
		}
		//TODO(ewelch) we can't use metrics in the provider because of duplicate registration errors
		dnsProvider := discovery.NewDNS(logger, sgClient.cfg.PoolConfig.ClientCleanupPeriod, sgClient.cfg.Address, nil)
		sgClient.dnsProvider = dnsProvider

		discovery := func() ([]string, error) {
			return dnsProvider.Addresses(), nil
		}
		sgClient.pool = client.NewPool("index gateway", poolCfg, discovery, client.PoolAddrFunc(factory), clients, logger)

	}

	// We have to start the pool service, it will handle removing stale clients in the background
	err = services.StartAndAwaitRunning(context.Background(), sgClient.pool)
	if err != nil {
		return nil, errors.Wrap(err, "failed to start index gateway connection pool")
	}

	return sgClient, nil
}

// Stop stops the execution of this gateway client.
func (s *GatewayClient) Stop() {
	ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Second, errors.New("service shutdown timeout expired"))
	defer cancel()
	err := services.StopAndAwaitTerminated(ctx, s.pool)
	if err != nil {
		level.Error(s.logger).Log("msg", "failed to stop index gateway connection pool", "err", err)
	}
	if s.cfg.Mode == SimpleMode {
		s.dnsProvider.Stop()
	}
}

func (s *GatewayClient) GetChunkRef(ctx context.Context, in *logproto.GetChunkRefRequest) (*logproto.GetChunkRefResponse, error) {
	if s.cfg.perIndex() {
		filter := requestShard(in.Matchers)
		req := fanOutRequest{op: "GetChunkRef", from: in.From, through: in.Through, filter: filter}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.GetChunkRefResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			part.Matchers = narrowMatchers(in.Matchers, filter, p.Shard)
			return client.GetChunkRef(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeChunkRefResponses(resps), nil
		}
	}

	var (
		resp *logproto.GetChunkRefResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.GetChunkRef(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) GetSeries(ctx context.Context, in *logproto.GetSeriesRequest) (*logproto.GetSeriesResponse, error) {
	if s.cfg.perIndex() {
		filter := requestShard(in.Matchers)
		req := fanOutRequest{op: "GetSeries", from: in.From, through: in.Through, filter: filter}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.GetSeriesResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			part.Matchers = narrowMatchers(in.Matchers, filter, p.Shard)
			return client.GetSeries(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeSeriesResponses(resps), nil
		}
	}

	var (
		resp *logproto.GetSeriesResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.GetSeries(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) LabelNamesForMetricName(ctx context.Context, in *logproto.LabelNamesForMetricNameRequest) (*logproto.LabelResponse, error) {
	if s.cfg.perIndex() {
		req := fanOutRequest{op: "LabelNamesForMetricName", from: in.From, through: in.Through, filter: requestShard(in.Matchers)}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.LabelResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			return client.LabelNamesForMetricName(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeLabelResponses(resps), nil
		}
	}

	var (
		resp *logproto.LabelResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.LabelNamesForMetricName(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) LabelValuesForMetricName(ctx context.Context, in *logproto.LabelValuesForMetricNameRequest) (*logproto.LabelResponse, error) {
	if s.cfg.perIndex() {
		req := fanOutRequest{op: "LabelValuesForMetricName", from: in.From, through: in.Through, filter: requestShard(in.Matchers)}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.LabelResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			return client.LabelValuesForMetricName(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeLabelResponses(resps), nil
		}
	}

	var (
		resp *logproto.LabelResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.LabelValuesForMetricName(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) GetStats(ctx context.Context, in *logproto.IndexStatsRequest) (*logproto.IndexStatsResponse, error) {
	if s.cfg.perIndex() {
		filter := requestShard(in.Matchers)
		req := fanOutRequest{op: "GetStats", from: in.From, through: in.Through, filter: filter}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.IndexStatsResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			part.Matchers = narrowMatchers(in.Matchers, filter, p.Shard)
			return client.GetStats(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeStatsResponses(resps), nil
		}
	}

	var (
		resp *logproto.IndexStatsResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.GetStats(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) GetVolume(ctx context.Context, in *logproto.VolumeRequest) (*logproto.VolumeResponse, error) {
	if s.cfg.perIndex() {
		filter := requestShard(in.Matchers)
		req := fanOutRequest{op: "GetVolume", from: in.From, through: in.Through, filter: filter}
		resps, ok, err := fanOut(ctx, s, req, func(ctx context.Context, client logproto.IndexGatewayClient, p requestPart) (*logproto.VolumeResponse, error) {
			part := *in
			part.From, part.Through = p.From, p.Through
			part.Matchers = narrowMatchers(in.Matchers, filter, p.Shard)
			return client.GetVolume(ctx, &part)
		})
		if ok {
			if err != nil {
				return nil, err
			}
			return mergeVolumeResponses(resps, in.Limit), nil
		}
	}

	var (
		resp *logproto.VolumeResponse
		err  error
	)
	err = s.poolDo(ctx, func(client logproto.IndexGatewayClient) error {
		resp, err = client.GetVolume(ctx, in)
		return err
	}, s.addrsForQueryEnd(in.Through))
	return resp, err
}

func (s *GatewayClient) GetShards(ctx context.Context, in *logproto.ShardsRequest) (res *logproto.ShardsResponse, err error) {
	maxRetries := s.cfg.MaxRetries
	if maxRetries < 0 {
		// Keep the legacy GetShards ceiling when disabled
		maxRetries = 2
	}
	callback := func(client logproto.IndexGatewayClient) error {
		perReplicaResult := &logproto.ShardsResponse{}
		streamer, err := client.GetShards(ctx, in)
		if err != nil {
			return errors.Wrap(err, "get shards")
		}

		// TODO(owen-d): stream currently unused (buffered) because query planning doesn't expect a streamed response,
		// but can be improved easily in the future by using a stream here.
		for {
			resp, err := streamer.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return errors.WithStack(err)
			}
			perReplicaResult.Merge(resp)
		}

		// Since `poolDo` retries on error, we only want to set the response if we got a successful response.
		// This avoids cases where we add duplicates to the response on retries.
		res = perReplicaResult

		return nil
	}

	if s.cfg.perIndex() {
		if parts := splitByTable(in.From, in.Through, s.cfg.TableRange); len(parts) > 0 {
			tenantID, err := tenant.TenantID(ctx)
			if err != nil {
				return nil, errors.Wrap(err, "index gateway client get tenant ID")
			}
			shards := IndexShards(s.shardFactor(tenantID))
			if len(parts) == 1 {
				// A request that reads one table is planned by the owners of each
				// shard of the tenant's index in that table, and the plans are
				// concatenated in fingerprint order.
				s.fanoutMetrics.getShardsRequests.WithLabelValues("single").Inc()
				s.fanoutMetrics.requestParts.WithLabelValues("GetShards").Observe(float64(len(shards)))
				if len(shards) == 1 {
					if _, err := s.inFlight.reserve(ctx, 1); err != nil {
						return nil, mapInFlightGateError(err)
					}
					defer s.inFlight.release(1)
					if err := s.doOnIndexOwners(tenantID, parts[0].Table, shards[0], maxRetries, callback); err != nil {
						return nil, err
					}
					return res, nil
				}
				return s.getShardsPerShard(ctx, in, tenantID, parts[0].Table, shards, maxRetries)
			}
			s.fanoutMetrics.getShardsRequests.WithLabelValues("multi").Inc()
			return s.getShardsAcrossTables(ctx, in, tenantID, parts, shards, maxRetries)
		}
	}

	if err := s.poolDoWithMaxRetries(
		ctx,
		maxRetries,
		callback,
		s.addrsForQueryEnd(in.Through),
	); err != nil {
		return nil, err
	}
	return res, nil
}

// getShardsPerShard sends in to the owners of every shard of tenantID's index
// in table, with at most PerIndexMaxConcurrentParts in flight, and concatenates
// the plans in fingerprint order (see concatShardsResponses). The first error
// cancels the other parts and is returned.
func (s *GatewayClient) getShardsPerShard(ctx context.Context, in *logproto.ShardsRequest, tenantID, table string, shards []index.ShardAnnotation, maxRetries int) (*logproto.ShardsResponse, error) {
	results := make([]*logproto.ShardsResponse, len(shards))
	want := min(len(results), s.cfg.PerIndexMaxConcurrentParts)
	slots, err := s.inFlight.reserve(ctx, want)
	if err != nil {
		return nil, mapInFlightGateError(err)
	}
	defer s.inFlight.release(slots)
	if slots < want {
		s.fanoutMetrics.concurrencyLimitedRequests.Inc()
		defer s.fanoutMetrics.concurrencyLimitedRequests.Dec()
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(slots)
	for i, shard := range shards {
		// Each owner plans over its shard's fingerprint range only; it may hold
		// the files of other shards it owns, or a whole index downloaded on
		// demand.
		query, err := withShardMatcher(in.Query, shard)
		if err != nil {
			return nil, err
		}
		part := *in
		part.Query = query
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return s.doOnIndexOwners(tenantID, table, shard, maxRetries, func(client logproto.IndexGatewayClient) error {
				resp, err := receiveShards(gctx, client, &part)
				if err != nil {
					return err
				}
				results[i] = resp
				return nil
			})
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return concatShardsResponses(results, shards), nil
}

// receiveShards sends a GetShards request to client and buffers the streamed
// response into one.
func receiveShards(ctx context.Context, client logproto.IndexGatewayClient, in *logproto.ShardsRequest) (*logproto.ShardsResponse, error) {
	result := &logproto.ShardsResponse{}
	streamer, err := client.GetShards(ctx, in)
	if err != nil {
		return nil, errors.Wrap(err, "get shards")
	}
	for {
		resp, err := streamer.Recv()
		if err == io.EOF {
			return result, nil
		}
		if err != nil {
			return nil, errors.WithStack(err)
		}
		result.Merge(resp)
	}
}

// poolDo tries each gateway once, up to cfg.MaxRetries retries when configured.
func (s *GatewayClient) poolDo(
	ctx context.Context,
	callback func(client logproto.IndexGatewayClient) error,
	filterServerList func([]string) []string,
) error {
	return s.poolDoWithMaxRetries(ctx, s.cfg.MaxRetries, callback, filterServerList)
}

func (s *GatewayClient) poolDoWithMaxRetries(
	ctx context.Context,
	maxRetries int,
	callback func(client logproto.IndexGatewayClient) error,
	filterServerList func([]string) []string,
) error {
	if _, err := s.inFlight.reserve(ctx, 1); err != nil {
		return mapInFlightGateError(err)
	}
	defer s.inFlight.release(1)

	userID, err := tenant.TenantID(ctx)
	if err != nil {
		return errors.Wrap(err, "index gateway client get tenant ID")
	}
	addrs, err := s.getServerAddresses(userID)
	if err != nil {
		return err
	}

	if len(addrs) == 0 {
		level.Error(s.logger).Log("msg", fmt.Sprintf("no index gateway instances found for tenant %s", userID))
		return fmt.Errorf("no index gateway instances found for tenant %s", userID)
	}

	if s.cfg.Mode == SimpleMode {
		slices.Sort(addrs)
		addrs = filterServerList(addrs)
		addrs = s.jumpHashShuffleSharding(userID, addrs)
	}

	return s.tryAddrs(userID, addrs, maxRetries, callback)
}

// tryAddrs calls callback on the gateways at addrs in random order until one
// succeeds, giving up after maxRetries failures when maxRetries >= 0.
func (s *GatewayClient) tryAddrs(
	userID string,
	addrs []string,
	maxRetries int,
	callback func(client logproto.IndexGatewayClient) error,
) error {
	// shuffle addresses to make sure we don't always access the same Index Gateway instances in sequence for same tenant.
	rand.Shuffle(len(addrs), func(i, j int) {
		addrs[i], addrs[j] = addrs[j], addrs[i]
	})

	var (
		errCount int
		lastErr  error
		status   = "failure"
	)
	defer func() { s.retriesHistogram.WithLabelValues(status).Observe(float64(errCount)) }()

	for _, addr := range addrs {
		if s.cfg.LogGatewayRequests {
			level.Debug(s.logger).Log("msg", "sending request to gateway", "gateway", addr, "tenant", userID)
		}

		err := s.do(addr, callback)
		if err == nil {
			status = "success"
			return nil
		}

		lastErr = err
		errCount++

		if isServiceUnavailable(err) {
			level.Warn(s.logger).Log("msg", "index gateway request returned HTTP 503", "gateway", addr, "tenant", userID, "err", err)
		} else {
			level.Error(s.logger).Log("msg", "index gateway request failed, trying another instance", "gateway", addr, "tenant", userID, "err", err)
		}

		if maxRetries >= 0 && errCount > maxRetries {
			break
		}
	}

	return lastErr
}

func (s *GatewayClient) do(addr string, callback func(client logproto.IndexGatewayClient) error) error {
	genericClient, err := s.pool.GetClientFor(addr)
	if err != nil {
		return errors.Wrapf(err, "get client for index gateway %s", addr)
	}
	if s.fanoutMetrics != nil {
		s.fanoutMetrics.activeRPCs.Inc()
		defer s.fanoutMetrics.activeRPCs.Dec()
	}
	return callback(genericClient.(logproto.IndexGatewayClient))
}

// jumpHashShuffleSharding uses jump hash to consistently select a subset of index gateway instances for a tenant.
// It ensures that each tenant gets a deterministic set of gateways based on the IndexGatewayMaxCapacity limit,
// which is expressed as a fraction (0.0 to 1.0) of the total available gateways.
// The function hashes the tenant ID to distribute tenants across gateways,
// providing stable gateway assignments while allowing for controlled capacity allocation per tenant.
func (s *GatewayClient) jumpHashShuffleSharding(tenant string, addrs []string) []string {
	if len(addrs) <= 1 {
		return addrs
	}

	f := s.limits.IndexGatewayMaxCapacity(tenant)
	if f == 1.0 || f == 0.0 {
		return addrs
	}

	maxAvailableGateways := len(addrs)
	numUserGateways := int(math.Ceil(float64(maxAvailableGateways) * f))
	if numUserGateways < s.cfg.MinShuffleShardSize {
		numUserGateways = s.cfg.MinShuffleShardSize
	}
	if numUserGateways >= maxAvailableGateways {
		return addrs
	}

	cs := xxhash.Sum64String(tenant)
	idx := int(jumphash.Hash(cs, maxAvailableGateways))

	subset := make([]string, 0, numUserGateways)
	for i := range numUserGateways {
		subset = append(subset, addrs[(idx+i)%len(addrs)])
	}

	return subset
}

func (s *GatewayClient) getServerAddresses(tenantID string) ([]string, error) {
	var addrs []string
	// The GRPC pool we use only does discovery calls when cleaning up already existing connections,
	// so the list of addresses should always be provided from the external provider (ring or DNS)
	// and not from the RegisteredAddresses method as this list is only populated after a call to GetClientFor
	if s.cfg.Mode == RingMode {
		r := GetShuffleShardingSubring(s.ring, tenantID, s.limits)
		rs, err := r.GetReplicationSetForOperation(IndexesRead)
		if err != nil {
			return nil, errors.Wrap(err, "index gateway get ring")
		}
		addrs = rs.GetAddresses()
	} else {
		addrs = s.dnsProvider.Addresses()
	}

	// DNS and ring discovery can return duplicate addresses.
	return dedupe(addrs), nil
}

// dedupe removes duplicate addresses in place, preserving their first occurrence.
// Discovery returns a fresh slice, so its backing array can be reused.
func dedupe(addrs []string) []string {
	seen := make(map[string]struct{}, len(addrs))
	unique := addrs[:0]
	for _, addr := range addrs {
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		unique = append(unique, addr)
	}
	return unique
}

func instrumentation(cfg ClientConfig, clientRequestDuration *prometheus.HistogramVec) ([]grpc.UnaryClientInterceptor, []grpc.StreamClientInterceptor) {
	var unaryInterceptors []grpc.UnaryClientInterceptor
	unaryInterceptors = append(unaryInterceptors, cfg.GRPCUnaryClientInterceptors...)
	unaryInterceptors = append(unaryInterceptors, middleware.ClientUserHeaderInterceptor)
	unaryInterceptors = append(unaryInterceptors, middleware.UnaryClientInstrumentInterceptor(clientRequestDuration))

	var streamInterceptors []grpc.StreamClientInterceptor
	streamInterceptors = append(streamInterceptors, cfg.GRCPStreamClientInterceptors...)
	streamInterceptors = append(streamInterceptors, middleware.StreamClientUserHeaderInterceptor)
	streamInterceptors = append(streamInterceptors, middleware.StreamClientInstrumentInterceptor(clientRequestDuration))

	return unaryInterceptors, streamInterceptors
}

// addrsForQueryEnd filters a tenant's gateways with addressesForQueryEndTime.
func (s *GatewayClient) addrsForQueryEnd(through model.Time) func([]string) []string {
	return func(addrs []string) []string {
		return addressesForQueryEndTime(addrs, through.Time(), s.buckets, time.Now().UTC())
	}
}

func addressesForQueryEndTime(addrs []string, t time.Time, buckets []time.Duration, now time.Time) []string {
	n := len(addrs)
	m := len(buckets)

	// If there are no buckets, return all addresses
	if m < 1 {
		return addrs
	}

	// The bucketing only really makes sense if there are equal or more than 2^len(buckets) index gateways.
	// Example with 3 buckets and 8 instances:
	// Bucket 0:  now       -> now - 7d   => addrs[0:4]
	// Bucket 1:  now - 7d  -> now - 14d  => addrs[4:6]
	// Bucket 2:  now - 14d -> now - 21d  => addrs[6:7]
	// Remainder: now - 21d -> now - Inf  => addrs[7:8]
	if n < (1 << m) {
		return addrs
	}

	today := now.Truncate(24 * time.Hour)
	start, end := 0, n>>1

	for i := range m {
		if t.After(today.Add(buckets[i])) {
			break
		}

		start = end
		end = end + (n >> (i + 2)) // n / 2^(i+2)

		if i == m-1 {
			end = n
		}
	}

	return addrs[start:end]
}

// fanoutMetrics are the metrics of per-index routing.
type fanoutMetrics struct {
	requestParts               *prometheus.HistogramVec
	requestTables              *prometheus.HistogramVec
	boundaryParts              *prometheus.CounterVec
	getShardsRequests          *prometheus.CounterVec
	activeRPCs                 prometheus.Gauge
	concurrencyLimitedRequests prometheus.Gauge
}

func newFanoutMetrics(r prometheus.Registerer) *fanoutMetrics {
	return &fanoutMetrics{
		requestTables: promauto.With(r).NewHistogramVec(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_request_tables",
			Help:      "Number of index tables a request is split into with per-index routing.",
			Buckets:   []float64{1, 2, 3, 4, 7, 14, 31},

			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"operation"}),
		requestParts: promauto.With(r).NewHistogramVec(prometheus.HistogramOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_request_parts",
			Help:      "Number of parts a request is split into with per-index routing: one per index table and per fingerprint-range shard of the tenant's index. Each part is a separate index gateway request.",
			Buckets:   []float64{1, 2, 4, 8, 16, 32, 64, 128, 256},
		}, []string{"operation"}),
		boundaryParts: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_boundary_parts_total",
			Help:      "Index gateway requests sent with per-index routing only because a request ends exactly at the start of an index table.",
		}, []string{"operation"}),
		getShardsRequests: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_get_shards_requests_total",
			Help:      "GetShards requests sent with per-index routing, by whether they read a single index table or several. Plans are gathered from the owners of every table and fingerprint shard.",
		}, []string{"tables"}),
		activeRPCs: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_active_rpcs",
			Help:      "Number of RPCs currently running on this per-index client, including requests routed without fan-out.",
		}),
		concurrencyLimitedRequests: promauto.With(r).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "index_gateway_client_fanout_concurrency_limited_requests",
			Help:      "Number of in-flight fan-out requests that reserved fewer RPC slots than they asked for.",
		}),
	}
}

// getShardsAcrossTables gathers plans from every table/shard owner. An owner
// can have only part of a table locally, so sending the full request to one
// gateway cannot provide a complete plan.
func (s *GatewayClient) getShardsAcrossTables(ctx context.Context, in *logproto.ShardsRequest, tenantID string, tables []tablePart, shards []index.ShardAnnotation, maxRetries int) (*logproto.ShardsResponse, error) {
	results := make([]*logproto.ShardsResponse, len(tables)*len(shards))
	want := min(len(results), s.cfg.PerIndexMaxConcurrentParts)
	slots, err := s.inFlight.reserve(ctx, want)
	if err != nil {
		return nil, mapInFlightGateError(err)
	}
	defer s.inFlight.release(slots)
	if slots < want {
		s.fanoutMetrics.concurrencyLimitedRequests.Inc()
		defer s.fanoutMetrics.concurrencyLimitedRequests.Dec()
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(slots)
	s.fanoutMetrics.requestParts.WithLabelValues("GetShards").Observe(float64(len(results)))
	for ti, table := range tables {
		for si, shard := range shards {
			part := *in
			part.From, part.Through = table.From, table.Through
			if shard.Of > 1 {
				query, err := withShardMatcher(in.Query, shard)
				if err != nil {
					return nil, err
				}
				part.Query = query
			}
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				return s.doOnIndexOwners(tenantID, table.Table, shard, maxRetries, func(client logproto.IndexGatewayClient) error {
					response, err := receiveShards(gctx, client, &part)
					if err != nil {
						return err
					}
					results[ti*len(shards)+si] = response
					return nil
				})
			})
		}
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	merged := make([]*logproto.ShardsResponse, len(shards))
	for si, shard := range shards {
		var plans []*logproto.ShardsResponse
		from, through := shard.GetFromThrough()
		for ti := range tables {
			plans = append(plans, clipShardsResponse(results[ti*len(shards)+si], from, through))
		}
		merged[si] = coalesceTableShardPlans(plans)
	}
	return concatShardsResponses(merged, shards), nil
}
