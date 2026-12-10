// Package client provides gRPC client implementation for limits-frontend.
// An example use case is the distributor, which needs to ask limits-frontend
// if a push request has exceeded per-tenant limits.
package client

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/grpcclient"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/v3/pkg/limits/proto"
	"github.com/grafana/loki/v3/pkg/util/server"
)

var (
	LimitsRead = ring.NewOp([]ring.InstanceState{ring.ACTIVE}, nil)
)

var (
	frontendClients = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loki_ingest_limits_frontend_clients",
		Help: "The current number of ingest limits frontend clients.",
	})
	frontendRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "loki_ingest_limits_frontend_client_request_duration_seconds",
		Help:    "The duration of requests to the ingest limits frontend.",
		Buckets: prometheus.ExponentialBuckets(0.001, 4, 6),
	}, []string{"operation", "status_code"})
	frontendRequestSize = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "loki_ingest_limits_frontend_client_request_size_bytes",
		Help:    "The size requests to the ingest limits frontend.",
		Buckets: prometheus.ExponentialBuckets(1024, 4, 8), // 1KiB to 16MiB
	}, []string{"operation"})
)

// sizer is implemented by generated protobuf messages.
type sizer interface {
	Size() int
}

// unaryClientRequestSizeInterceptor observes the size of the request for each
// unary call. The size is observed before the call is made, so it is recorded
// for calls that fail as well as those that succeed.
func unaryClientRequestSizeInterceptor(hist *prometheus.HistogramVec) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if m, ok := req.(sizer); ok {
			hist.WithLabelValues(method).Observe(float64(m.Size()))
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// Config contains the config for an ingest-limits-frontend client.
type Config struct {
	GRPCClientConfig             grpcclient.Config              `yaml:"grpc_client_config" doc:"description=Configures client gRPC connections to limits service."`
	PoolConfig                   PoolConfig                     `yaml:"pool_config,omitempty" doc:"description=Configures client gRPC connections pool to limits service."`
	GRPCUnaryClientInterceptors  []grpc.UnaryClientInterceptor  `yaml:"-"`
	GRCPStreamClientInterceptors []grpc.StreamClientInterceptor `yaml:"-"`
	ShuffleShardEnabled          bool                           `yaml:"shuffle_shard_enabled"`
	ShuffleShardSize             int                            `yaml:"shuffle_shard_size"`
	// RequestTimeout is the timeout for a request to one instance. When it
	// elapses the request fails over to the next instance. Zero means no
	// timeout.
	RequestTimeout time.Duration `yaml:"request_timeout"`
	// MaxRetries is the maximum number of other instances a failed request is
	// retried against. A request makes at most MaxRetries plus one attempts in
	// total. -1 means no limit: every instance is tried at most once.
	MaxRetries int `yaml:"max_retries"`

	// Internal is used to indicate that this client communicates on behalf of
	// a machine and not a user. When Internal = true, the client won't attempt
	// to inject an userid into the context.
	Internal bool `yaml:"-"`
}

func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.RegisterFlagsWithPrefix("ingest-limits-frontend-client", f)
	f.BoolVar(
		&cfg.ShuffleShardEnabled,
		"ingest-limits-frontend-client.shuffle-shard-enabled",
		false,
		"[Experimental]: Enable shuffle sharding.",
	)
	f.IntVar(
		&cfg.ShuffleShardSize,
		"ingest-limits-frontend-client.shuffle-shard-size",
		1,
		"[Experimental]: The number of shards per tenant.",
	)
	f.DurationVar(
		&cfg.RequestTimeout,
		"ingest-limits-frontend-client.request-timeout",
		0,
		"The timeout for a request to one ingest-limits-frontend instance. When it elapses, the request fails over to the next instance. 0 means no timeout.",
	)
	f.IntVar(
		&cfg.MaxRetries,
		"ingest-limits-frontend-client.max-retries",
		-1,
		"The maximum number of other ingest-limits-frontend instances a failed request is retried against. Each instance is tried at most once, so a request makes at most this many retries plus one attempt in total. -1 means no limit, and 0 disables retries.",
	)
}

func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	cfg.GRPCClientConfig.RegisterFlagsWithPrefix(prefix, f)
	cfg.PoolConfig.RegisterFlagsWithPrefix(prefix, f)
}

func (cfg *Config) Validate() error {
	if err := cfg.GRPCClientConfig.Validate(); err != nil {
		return fmt.Errorf("invalid gRPC client config: %w", err)
	}
	if cfg.RequestTimeout < 0 {
		return errors.New("request timeout cannot be negative")
	}
	if cfg.MaxRetries < -1 {
		return errors.New("max retries cannot be less than -1")
	}
	return nil
}

// PoolConfig contains the config for a pool of ingest-limits-frontend clients.
type PoolConfig struct {
	ClientCleanupPeriod     time.Duration `yaml:"client_cleanup_period"`
	HealthCheckIngestLimits bool          `yaml:"health_check_ingest_limits"`
	RemoteTimeout           time.Duration `yaml:"remote_timeout"`
}

func (cfg *PoolConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.DurationVar(&cfg.ClientCleanupPeriod, prefix+".client-cleanup-period", 15*time.Second, "How frequently to clean up clients for ingest-limits-frontend that have gone away.")
	f.BoolVar(&cfg.HealthCheckIngestLimits, prefix+".health-check-ingest-limits", true, "Run a health check on each ingest-limits-frontend client during periodic cleanup.")
	f.DurationVar(&cfg.RemoteTimeout, prefix+".remote-timeout", 1*time.Second, "Timeout for the health check.")
}

// Client is a gRPC client for the ingest-limits-frontend.
type Client struct {
	proto.IngestLimitsFrontendClient
	grpc_health_v1.HealthClient
	io.Closer
}

// NewClient returns a new Client for the specified ingest-limits-frontend.
func NewClient(cfg Config, addr string) (*Client, error) {
	opts := []grpc.DialOption{
		grpc.WithDefaultCallOptions(cfg.GRPCClientConfig.CallOptions()...),
	}
	unaryInterceptors, streamInterceptors := getGRPCInterceptors(&cfg)
	dialOpts, err := cfg.GRPCClientConfig.DialOption(unaryInterceptors, streamInterceptors, middleware.NoOpInvalidClusterValidationReporter)
	if err != nil {
		return nil, err
	}
	opts = append(opts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	opts = append(opts, dialOpts...)
	// nolint:staticcheck // grpc.Dial() has been deprecated; we'll address it before upgrading to gRPC 2.
	conn, err := grpc.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{
		IngestLimitsFrontendClient: proto.NewIngestLimitsFrontendClient(conn),
		HealthClient:               grpc_health_v1.NewHealthClient(conn),
		Closer:                     conn,
	}, nil
}

// getInterceptors returns the gRPC interceptors for the given Config.
func getGRPCInterceptors(cfg *Config) ([]grpc.UnaryClientInterceptor, []grpc.StreamClientInterceptor) {
	var (
		unaryInterceptors  []grpc.UnaryClientInterceptor
		streamInterceptors []grpc.StreamClientInterceptor
	)

	unaryInterceptors = append(unaryInterceptors, cfg.GRPCUnaryClientInterceptors...)
	unaryInterceptors = append(unaryInterceptors, server.UnaryClientQueryTagsInterceptor)
	unaryInterceptors = append(unaryInterceptors, server.UnaryClientHTTPHeadersInterceptor)
	if !cfg.Internal {
		unaryInterceptors = append(unaryInterceptors, middleware.ClientUserHeaderInterceptor)
	}
	unaryInterceptors = append(unaryInterceptors, unaryClientRequestSizeInterceptor(frontendRequestSize))
	unaryInterceptors = append(unaryInterceptors, middleware.UnaryClientInstrumentInterceptor(frontendRequestDuration))

	streamInterceptors = append(streamInterceptors, cfg.GRCPStreamClientInterceptors...)
	streamInterceptors = append(streamInterceptors, server.StreamClientQueryTagsInterceptor)
	streamInterceptors = append(streamInterceptors, server.StreamClientHTTPHeadersInterceptor)
	if !cfg.Internal {
		streamInterceptors = append(streamInterceptors, middleware.StreamClientUserHeaderInterceptor)
	}
	streamInterceptors = append(streamInterceptors, middleware.StreamClientInstrumentInterceptor(frontendRequestDuration))

	return unaryInterceptors, streamInterceptors
}

// NewPool returns a new pool of clients for the ingest-limits-frontend.
func NewPool(
	name string,
	cfg PoolConfig,
	ring ring.ReadRing,
	factory ring_client.PoolFactory,
	logger log.Logger,
) *ring_client.Pool {
	poolCfg := ring_client.PoolConfig{
		CheckInterval:      cfg.ClientCleanupPeriod,
		HealthCheckEnabled: cfg.HealthCheckIngestLimits,
		HealthCheckTimeout: cfg.RemoteTimeout,
	}
	return ring_client.NewPool(
		name,
		poolCfg,
		ring_client.NewRingServiceDiscovery(ring),
		factory,
		frontendClients,
		logger,
	)
}

// NewPoolFactory returns a new factory for ingest-limits-frontend clients.
func NewPoolFactory(cfg Config) ring_client.PoolFactory {
	return ring_client.PoolAddrFunc(func(addr string) (ring_client.PoolClient, error) {
		return NewClient(cfg, addr)
	})
}
