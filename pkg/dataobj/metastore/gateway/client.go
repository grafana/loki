package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

var _ metastore.RemoteSectionsResolver = (*Client)(nil)

const (
	// poolCheckInterval is how often the pool checks its connections and drops the connections to
	// gateways that are no longer healthy in the ring.
	poolCheckInterval = 15 * time.Second

	// healthCheckTimeout bounds one health check of a gateway. The check runs in the client process.
	// When that process is busy, a check can take seconds although the gateway answers in
	// milliseconds. A check that times out drops a healthy gateway from the pool, and the next call
	// opens a new connection.
	healthCheckTimeout = 10 * time.Second

	// maxRounds is the largest number of rounds of one resolution. Each failed round excludes a
	// gateway, so while the ring does not change a resolution needs at most replicationFactor
	// rounds. The cap stops a loop that makes no progress.
	maxRounds = 2 * replicationFactor
)

var (
	// errProtocolMismatch marks the error of a gateway that speaks another protocol version than the
	// client.
	errProtocolMismatch = errors.New("the metastore gateway speaks another protocol version")

	// errBuildRequest marks the error of a request that the client could not build. The client made
	// no call.
	errBuildRequest = errors.New("the client could not build the request")
)

// poolClient is the connection to one gateway.
type poolClient struct {
	grpc_health_v1.HealthClient
	gatewaypb.DataObjMetastoreGatewayClient
	io.Closer
}

// Client resolves the logs sections of index runs via the metastore gateways. It finds the owners
// of each run in the ring. It does not read a run itself.
//
// SectionsFromIndexRuns is safe for concurrent use. Each resolution keeps its own set of excluded
// gateways.
//
// A Client is a service. It runs the ring client and the connection pool.
type Client struct {
	*services.BasicService

	logger    log.Logger
	ownership *RingOwnership
	pool      *ring_client.Pool

	connections     prometheus.Gauge
	requests        *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec

	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher
}

// NewClient returns a Client in the New state. It finds the gateways in the ring that ringCfg
// configures. It returns an error when ringCfg or cfg is not valid for a client. The Client writes
// its logs to logger and registers its metrics in reg, which may be nil.
func NewClient(ringCfg RingConfig, cfg metastore.RemoteSectionsResolverConfig, logger log.Logger, reg prometheus.Registerer) (*Client, error) {
	if err := cfg.GRPCClientConfig.Validate(); err != nil {
		return nil, err
	}

	rm, err := NewRingClient(ringCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create the metastore gateway ring client: %w", err)
	}
	return newClient(cfg, rm.Ring, logger, reg, rm)
}

// newClient returns a Client that finds the owners of a run in r. The Client starts subservices and
// its connection pool when it starts, and stops them when it stops.
func newClient(cfg metastore.RemoteSectionsResolverConfig, r ring.ReadRing, logger log.Logger, reg prometheus.Registerer, subservices ...services.Service) (*Client, error) {
	c := &Client{
		logger:    logger,
		ownership: NewRingOwnership(r),

		connections: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_metastore_gateway_client_connections",
			Help:      "The current number of connections to gateways.",
		}),
		requests: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_metastore_gateway_client_requests_total",
			Help:      "Number of calls to gateways, by result.",
		}, []string{"result"}),
		requestDuration: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Namespace:                       constants.Loki,
			Name:                            "dataobj_metastore_gateway_client_request_duration_seconds",
			Help:                            "Time that a call to a gateway takes.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"operation", "status_code"}),
	}

	dialOpts, err := cfg.GRPCClientConfig.DialOption(
		[]grpc.UnaryClientInterceptor{
			middleware.ClientUserHeaderInterceptor,
			middleware.UnaryClientInstrumentInterceptor(c.requestDuration),
		},
		[]grpc.StreamClientInterceptor{
			middleware.StreamClientUserHeaderInterceptor,
			middleware.StreamClientInstrumentInterceptor(c.requestDuration),
		},
		middleware.NoOpInvalidClusterValidationReporter,
	)
	if err != nil {
		return nil, fmt.Errorf("create the metastore gateway gRPC dial options: %w", err)
	}
	dialOpts = append(dialOpts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))

	factory := ring_client.PoolAddrFunc(func(addr string) (ring_client.PoolClient, error) {
		conn, err := grpc.NewClient(addr, dialOpts...)
		if err != nil {
			return nil, fmt.Errorf("connect to the metastore gateway at %s: %w", addr, err)
		}
		return &poolClient{
			Closer:                        conn,
			HealthClient:                  grpc_health_v1.NewHealthClient(conn),
			DataObjMetastoreGatewayClient: gatewaypb.NewDataObjMetastoreGatewayClient(conn),
		}, nil
	})
	poolCfg := ring_client.PoolConfig{
		CheckInterval:      poolCheckInterval,
		HealthCheckEnabled: true,
		HealthCheckTimeout: healthCheckTimeout,
	}
	c.pool = ring_client.NewPool("dataobj-metastore-gateway", poolCfg, ring_client.NewRingServiceDiscovery(r), factory, c.connections, logger)

	c.subservices, err = services.NewManager(append(subservices, c.pool)...)
	if err != nil {
		return nil, fmt.Errorf("create the metastore gateway client subservices: %w", err)
	}
	c.subservicesWatcher = services.NewFailureWatcher()
	c.subservicesWatcher.WatchManager(c.subservices)

	c.BasicService = services.NewBasicService(c.starting, c.running, c.stopping)
	return c, nil
}

func (c *Client) starting(ctx context.Context) error {
	if err := services.StartManagerAndAwaitHealthy(ctx, c.subservices); err != nil {
		return fmt.Errorf("start the metastore gateway client subservices: %w", err)
	}
	return nil
}

func (c *Client) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-c.subservicesWatcher.Chan():
		return fmt.Errorf("metastore gateway client subservice failed: %w", err)
	}
}

func (c *Client) stopping(_ error) error {
	if err := services.StopManagerAndAwaitStopped(context.Background(), c.subservices); err != nil {
		return fmt.Errorf("stop the metastore gateway client subservices: %w", err)
	}
	return nil
}

// SectionsFromIndexRuns resolves the logs sections of runs via the gateways. It implements
// [metastore.RemoteSectionsResolver].
//
// The client sends each run to the first owner of the run in the ring. A gateway that fails is
// excluded for the rest of the resolution, for every run, because it would probably fail for the
// other runs too. The client sends the runs that the gateway did not answer to their next owner.
//
// Without an error, the sequence yields the sections of each run exactly once. A run with no
// section yields nothing.
//
// The sequence yields one error, and then ends, when:
//   - ctx does not carry exactly one tenant ID
//   - the ring fails, or a run has no owner in the ring
//   - the client cannot build the request
//   - every owner of a run is excluded, because it failed for this run or for another run
//   - the resolution needs more rounds than maxRounds, which only a bug can cause
//   - a gateway fails in a way that the next owner would repeat
//   - ctx ends
//
// The error of a gateway names the gateway and wraps its error.
func (c *Client) SectionsFromIndexRuns(ctx context.Context, req metastore.SectionsRequest, runs []metastore.IndexRun) iter.Seq2[[]metastore.DataobjSectionDescriptorWithIndex, error] {
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return func(yield func([]metastore.DataobjSectionDescriptorWithIndex, error) bool) {
			yield(nil, fmt.Errorf("extract the org ID: %w", err))
		}
	}
	return c.sectionsFromIndexRunsOnGatewaysWithRetries(ctx, tenantID, req, runs)
}

// sectionsFromIndexRunsOnGatewaysWithRetries resolves the sections of runs in rounds. A round sends
// each run without an answer to its first owner that is not excluded, in one call for each
// gateway. The client looks the owners up in the ring again at the start of each round. The
// sequence yields the sections of each run when a call answers the run.
func (c *Client) sectionsFromIndexRunsOnGatewaysWithRetries(ctx context.Context, tenantID string, req metastore.SectionsRequest, runs []metastore.IndexRun) iter.Seq2[[]metastore.DataobjSectionDescriptorWithIndex, error] {
	return func(yield func([]metastore.DataobjSectionDescriptorWithIndex, error) bool) {
		// excluded holds the gateways that failed during the resolution, with their errors. A gateway
		// that failed for one run would probably fail for the others.
		excluded := make(map[string]error)

		// remaining holds the runs that have no answer.
		remaining := runs

		// ctxEndedError is the error of a resolution that ctx ended before every run had an answer. It
		// wraps the error of ctx and its cause, so errors.Is finds both.
		ctxEndedError := func() error {
			err := ctx.Err()
			if cause := context.Cause(ctx); errors.Is(cause, err) {
				err = cause
			} else {
				err = fmt.Errorf("%w: %w", err, cause)
			}
			return fmt.Errorf("the resolution ended before the metastore gateways answered every index run: %w", err)
		}

		for round := 1; len(remaining) > 0; round++ {
			// This never happens: each failed round excludes a gateway. The check protects against a bug
			// that would make the loop spin.
			if round > maxRounds {
				yield(nil, fmt.Errorf("the resolution did not end after %d rounds, and %d index runs have no answer", maxRounds, len(remaining)))
				return
			}

			runsByGateway, err := c.assignIndexRunsToGateways(tenantID, remaining, excluded)
			if err != nil {
				// ctx ended between two rounds. Report it, not the ring error.
				if ctx.Err() != nil {
					err = ctxEndedError()
				}
				yield(nil, err)
				return
			}

			// A call that fails reports the runs that it did not answer. They are the runs of the next
			// round. The gateway that failed is excluded, so each failed round leaves fewer usable
			// gateways and the loop ends.
			remaining = nil
			for sections, failure := range c.sectionsFromIndexRunsOnGateways(ctx, req, runsByGateway) {
				if failure == nil {
					if !yield(sections, nil) {
						return
					}
					continue
				}

				// When ctx ends, the calls that still run fail. The gateways are not at fault, so the
				// resolution ends here. It does not exclude the gateways or try other owners.
				if ctx.Err() != nil {
					yield(nil, ctxEndedError())
					return
				}

				if !failure.isRetryable() {
					yield(nil, fmt.Errorf("the metastore gateway at %s cannot answer the request, and the next owner would fail the same way: %w", failure.addr, failure.err))
					return
				}

				level.Warn(util_log.WithContext(ctx, c.logger)).Log("msg", "the metastore gateway call failed", "addr", failure.addr, "runs", len(failure.unanswered), "err", failure.err)
				excluded[failure.addr] = failure.err
				remaining = append(remaining, failure.unanswered...)
			}
		}
	}
}

// sectionsFromIndexRunsOnGateways makes one call to each gateway of runsByGateway, in parallel. It
// yields the sections of each run when its call has them, in the order that they come. A run with no
// section yields nothing.
//
// The second value of the sequence is set when the call to a gateway fails. The sequence yields one
// such failure for each gateway that fails, and goes on with the other gateways. Returning from the
// loop cancels the calls that still run, and waits for them.
func (c *Client) sectionsFromIndexRunsOnGateways(ctx context.Context, req metastore.SectionsRequest, runsByGateway map[string][]metastore.IndexRun) iter.Seq2[[]metastore.DataobjSectionDescriptorWithIndex, *gatewayError] {
	return func(yield func([]metastore.DataobjSectionDescriptorWithIndex, *gatewayError) bool) {
		ctx, cancel := context.WithCancel(ctx)

		// event is the sections of a run, or the failure of a call.
		type event struct {
			sections []metastore.DataobjSectionDescriptorWithIndex
			failure  *gatewayError
		}

		// A call reports at most one event for each of its runs, and one failure, so no call waits for
		// the caller.
		var capacity int
		for _, runs := range runsByGateway {
			capacity += len(runs) + 1
		}
		events := make(chan event, capacity)

		var calls sync.WaitGroup
		for addr, runs := range runsByGateway {
			calls.Go(func() {
				answered := make([]bool, len(runs))
				for answer, err := range c.sectionsFromIndexRunsOnGateway(ctx, addr, req, runs) {
					if err != nil {
						var unanswered []metastore.IndexRun
						for i, run := range runs {
							if !answered[i] {
								unanswered = append(unanswered, run)
							}
						}
						events <- event{failure: &gatewayError{addr: addr, err: err, unanswered: unanswered}}
						return
					}

					answered[answer.position] = true
					if len(answer.sections) > 0 {
						events <- event{sections: answer.sections}
					}
				}
			})
		}
		go func() {
			calls.Wait()
			close(events)
		}()

		defer func() {
			cancel()
			for range events {
			}
		}()

		for event := range events {
			if !yield(event.sections, event.failure) {
				return
			}
		}
	}
}

// indexRunSections is the sections of one run of a call to a gateway.
type indexRunSections struct {
	// position is the position of the run in the call.
	position int
	sections []metastore.DataobjSectionDescriptorWithIndex
}

// sectionsFromIndexRunsOnGateway makes one call to the gateway at addr, without a retry. The
// sequence yields the sections of each run when the run is complete. A run is complete when the next
// run starts, or when the call ends without an error.
//
// A call that fails drops the run in progress, even if its last message arrived, so the sequence
// never yields a part of a run. It yields one error, and then ends. A call that ends without an
// answer for every run fails.
//
// When Recv returns io.EOF or an error, the sequence records the statistics that the gateway
// reports in the xcap region of ctx. It does so before it yields the last run or the error, also
// when the call fails. A call that the client ends first records nothing.
func (c *Client) sectionsFromIndexRunsOnGateway(ctx context.Context, addr string, req metastore.SectionsRequest, runs []metastore.IndexRun) iter.Seq2[indexRunSections, error] {
	return func(yield func(indexRunSections, error) bool) {
		// A request that the client cannot build is not the fault of the gateway.
		pbReq, err := EncodeSectionsFromIndexRunsRequest(req, runs)
		if err != nil {
			yield(indexRunSections{}, fmt.Errorf("%w: %w", errBuildRequest, err))
			return
		}

		// result is the label of the metric. A failure sets it before it yields, because the caller
		// can cancel ctx right after.
		result := "success"
		defer func() { c.requests.WithLabelValues(result).Inc() }()
		fail := func(err error) {
			result = "error"
			if ctx.Err() != nil {
				result = "canceled"
			}
			yield(indexRunSections{}, err)
		}

		// Leaving the function ends the call. Otherwise a call that the client stops reading would
		// keep the gateway busy until the whole request ends.
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		instance, err := c.pool.GetClientFor(addr)
		if err != nil {
			fail(status.Errorf(codes.Unavailable, "connect to the metastore gateway: %v", err))
			return
		}
		responses, err := instance.(*poolClient).SectionsFromIndexRuns(callCtx, pbReq)
		if err != nil {
			fail(err)
			return
		}

		// The gateway sends all messages of a run one after the other. A new run position ends the run
		// before it.
		var (
			currIndexRunIdx      = -1
			currIndexRunSections []metastore.SectionStreams
			completedIndexRuns   = make([]bool, len(runs))
		)

		// yieldCurrentRun yields the index run in progress, if there is one. It returns false when the caller
		// stopped reading.
		yieldCurrentRun := func() bool {
			if currIndexRunIdx < 0 {
				return true
			}
			completedIndexRuns[currIndexRunIdx] = true
			if !yield(indexRunSections{position: currIndexRunIdx, sections: metastore.NewDataobjSectionDescriptorsWithIndex(runs[currIndexRunIdx], currIndexRunSections)}, nil) {
				// The caller stopped reading. Do not call fail, because yield must not run again.
				result = "canceled"
				return false
			}
			return true
		}

		for {
			response, err := responses.Recv()
			if err != nil {
				// The trailer is valid only after Recv returned an error, io.EOF included, so this is
				// the only place that records the statistics. A call that ends before, because the
				// caller stops reading or the client rejects a message, reports no statistics.
				if statsErr := recordSectionsFromIndexRunsStats(ctx, responses.Trailer()); statsErr != nil {
					level.Warn(util_log.WithContext(ctx, c.logger)).Log("msg", "ignored the statistics of a metastore gateway call", "addr", addr, "err", statsErr)
				}
			}
			if errors.Is(err, io.EOF) {
				if !yieldCurrentRun() {
					return
				}
				if missing := slices.Index(completedIndexRuns, false); missing >= 0 {
					fail(status.Errorf(codes.Internal, "the metastore gateway ended the call without an answer for the index run at position %d", missing))
				}
				return
			}
			if err != nil {
				if status.Code(err) == codes.FailedPrecondition && len(responses.Trailer().Get(ProtocolMismatchTrailer)) > 0 {
					err = fmt.Errorf("%w: %w", errProtocolMismatch, err)
				}
				fail(err)
				return
			}

			position := int(response.IndexRunPosition)
			if position < 0 || position >= len(runs) {
				fail(status.Errorf(codes.Internal, "the metastore gateway answered for the index run at position %d, which is out of bounds for a call of %d index runs", position, len(runs)))
				return
			}
			decoded, err := DecodeSectionsFromIndexRunsResponse(response)
			if err != nil {
				fail(status.Errorf(codes.Internal, "decode the response of the metastore gateway: %v", err))
				return
			}

			if position != currIndexRunIdx {
				if completedIndexRuns[position] {
					fail(status.Errorf(codes.Internal, "the metastore gateway answered the index run at position %d twice", position))
					return
				}
				if !yieldCurrentRun() {
					return
				}
				currIndexRunIdx, currIndexRunSections = position, nil
			}
			currIndexRunSections = append(currIndexRunSections, decoded...)
		}
	}
}

// assignIndexRunsToGateways groups the runs by gateway. It sends each run to the first owner of the
// run that is not in excluded. It looks the owners up in the ring, so a change of the ring between
// two rounds takes effect. It keeps the order of the ring, because the first owner of a run holds
// the cache of the run.
//
// It returns an error when the ring fails, when the ring has no owner for a run, or when every
// owner of a run is excluded. In the last case, the error wraps the error of the last owner in
// ring order.
func (c *Client) assignIndexRunsToGateways(tenantID string, runs []metastore.IndexRun, excluded map[string]error) (map[string][]metastore.IndexRun, error) {
	runsByGateway := make(map[string][]metastore.IndexRun)
	for _, run := range runs {
		set, err := c.ownership.Owners(tenantID, run[0])
		if err != nil {
			return nil, fmt.Errorf("find the metastore gateways of the index run %s in the ring: %w", run[0].Path, err)
		}
		owners := set.GetAddresses()
		if len(owners) == 0 {
			return nil, fmt.Errorf("the ring has no metastore gateway for the index run %s", run[0].Path)
		}

		next := slices.IndexFunc(owners, func(addr string) bool {
			_, failed := excluded[addr]
			return !failed
		})
		if next < 0 {
			last := owners[len(owners)-1]
			return nil, fmt.Errorf("none of the %d metastore gateways of the index run %s is left, and the last one at %s failed: %w", len(owners), run[0].Path, last, excluded[last])
		}
		runsByGateway[owners[next]] = append(runsByGateway[owners[next]], run)
	}
	return runsByGateway, nil
}

// gatewayError is the error of the call to one gateway.
type gatewayError struct {
	addr string
	err  error

	// unanswered holds the runs of the call that the gateway did not answer before it failed.
	unanswered []metastore.IndexRun
}

// isRetryable reports whether another owner can answer the unanswered runs. It returns false when
// the next owner would probably fail the same way:
//   - the client cannot build the request
//   - a gateway rejects the request as invalid
//   - a gateway finds a corrupt index object
//   - a gateway speaks another protocol version
//
// Any other failure can be local to the gateway, so the function returns true.
func (e *gatewayError) isRetryable() bool {
	return !errors.Is(e.err, errBuildRequest) &&
		!errors.Is(e.err, errProtocolMismatch) &&
		status.Code(e.err) != codes.InvalidArgument &&
		status.Code(e.err) != codes.DataLoss
}
