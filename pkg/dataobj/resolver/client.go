package resolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"runtime/debug"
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
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
	"github.com/grafana/loki/v3/pkg/util/constants"
	utillog "github.com/grafana/loki/v3/pkg/util/log"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

var _ metastore.RemoteRunReader = (*Client)(nil)

// Reasons of the fallback metric: why the client asks the metastore to resolve a run itself.
const (
	fallbackNoOwner         = "no_owner"
	fallbackRingError       = "ring_error"
	fallbackVersionMismatch = "version_mismatch"
	fallbackRejected        = "rejected"
	fallbackDataError       = "data_error"
	fallbackBuildFailed     = "build_failed"
	fallbackTooLarge        = "too_large"
	fallbackOwnersFailed    = "owners_failed"
)

// healthCheckTimeout bounds one health check of a resolver instance. The check runs in the client
// process. When that process is busy, a check can take seconds although the instance answers in
// milliseconds. A shorter timeout drops a healthy instance from the pool, and the next call opens a
// new connection.
const healthCheckTimeout = 10 * time.Second

// maxRequestEntries caps the index objects that one call names. The gRPC server limits the size of a
// request message, and each index object takes about 100 bytes. A larger set of runs goes in several
// calls. A single run that exceeds the cap goes in no call, and the metastore reads it.
var maxRequestEntries = 10_000

// errBreakerOpen is the error of a call that the breaker skipped.
var errBreakerOpen = status.Error(codes.Unavailable, "the breaker of the resolver instance is open")

// errProtocolMismatch marks an error of a service that speaks another protocol version than the
// client.
var errProtocolMismatch = errors.New("the resolver speaks another protocol version")

// errBuildRequest marks an error of a request that the client could not build. No call was made.
var errBuildRequest = errors.New("the client could not build the request")

// poolClient is the client of one resolver instance.
type poolClient struct {
	grpc_health_v1.HealthClient
	resolverpb.DataObjResolverClient
	io.Closer
}

// Client resolves index runs in the resolver component. It finds the owners of each run in the ring,
// sends the runs of each owner in one call, or in several calls when they name many index objects,
// and retries the runs of a failed owner on the next owner of each run.
//
// Client is a service. It runs the connection pool, so start it before the first call.
type Client struct {
	services.Service

	logger          log.Logger
	callIdleTimeout time.Duration
	ring            ring.ReadRing
	pool            *ring_client.Pool
	metrics         *clientMetrics
	breakers        *breakerSet
}

// NewClient returns a client that finds the owners of a run in r. It registers its metrics on reg,
// which may be nil.
func NewClient(cfg ClientConfig, r ring.ReadRing, logger log.Logger, reg prometheus.Registerer) (*Client, error) {
	if logger == nil {
		logger = log.NewNopLogger()
	}

	c := &Client{
		logger:          logger,
		callIdleTimeout: cfg.CallIdleTimeout,
		ring:            r,
		metrics:         newClientMetrics(reg),
		breakers:        newBreakerSet(cfg.BreakerFailures, cfg.BreakerOpenFor, time.Now),
	}

	unaryInterceptors := []grpc.UnaryClientInterceptor{
		middleware.ClientUserHeaderInterceptor,
		middleware.UnaryClientInstrumentInterceptor(c.metrics.requestDuration),
	}
	streamInterceptors := []grpc.StreamClientInterceptor{
		middleware.StreamClientUserHeaderInterceptor,
		middleware.StreamClientInstrumentInterceptor(c.metrics.requestDuration),
	}
	dialOpts, err := cfg.GRPCClientConfig.DialOption(unaryInterceptors, streamInterceptors, middleware.NoOpInvalidClusterValidationReporter)
	if err != nil {
		return nil, fmt.Errorf("dataobj resolver grpc dial option: %w", err)
	}
	dialOpts = append(dialOpts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))

	factory := ring_client.PoolAddrFunc(func(addr string) (ring_client.PoolClient, error) {
		conn, err := grpc.NewClient(addr, dialOpts...)
		if err != nil {
			return nil, fmt.Errorf("dataobj resolver grpc connection to %s: %w", addr, err)
		}
		return &poolClient{
			Closer:                conn,
			HealthClient:          grpc_health_v1.NewHealthClient(conn),
			DataObjResolverClient: resolverpb.NewDataObjResolverClient(conn),
		}, nil
	})

	poolCfg := ring_client.PoolConfig{
		CheckInterval:      15 * time.Second,
		HealthCheckEnabled: true,
		HealthCheckTimeout: healthCheckTimeout,
	}
	clients := promauto.With(reg).NewGauge(prometheus.GaugeOpts{
		Namespace: constants.Loki,
		Name:      "dataobj_resolver_clients",
		Help:      "The current number of connections to resolver instances.",
	})
	c.pool = ring_client.NewPool("dataobj-resolver", poolCfg, ring_client.NewRingServiceDiscovery(r), factory, clients, logger)

	c.Service = services.NewIdleService(
		func(ctx context.Context) error { return services.StartAndAwaitRunning(ctx, c.pool) },
		func(error) error { return services.StopAndAwaitTerminated(context.Background(), c.pool) },
	)
	return c, nil
}

// outcome is the result of one run, or an error that ends the sequence.
type outcome struct {
	result metastore.RemoteRunResult
	err    error
}

// ResolveRuns resolves runs in the resolver component. It implements [metastore.RemoteRunReader].
//
// Every run gets one result, or the sequence ends with an error. A sequence that ends because ctx
// ended yields the error of ctx.
func (c *Client) ResolveRuns(ctx context.Context, req metastore.SectionsRequest, runs [][]metastore.IndexEntry) iter.Seq2[metastore.RemoteRunResult, error] {
	return func(yield func(metastore.RemoteRunResult, error) bool) {
		tenantID, err := tenant.TenantID(ctx)
		if err != nil {
			yield(metastore.RemoteRunResult{}, err)
			return
		}

		ctx, cancel := context.WithCancel(ctx)

		// Each run produces one outcome. An error outcome ends the sequence. Several calls can send an
		// error, and the loop below drains the channel, so a send never blocks for good.
		outcomes := make(chan outcome, len(runs)+1)
		var calls sync.WaitGroup
		calls.Go(func() { c.resolve(ctx, &calls, tenantID, req, runs, outcomes) })
		go func() {
			calls.Wait()
			close(outcomes)
		}()

		defer func() {
			cancel()
			for range outcomes {
			}
		}()

		answered := 0
		for o := range outcomes {
			if o.err != nil {
				yield(metastore.RemoteRunResult{}, o.err)
				return
			}
			answered++
			if !yield(o.result, nil) {
				return
			}
		}

		if answered < len(runs) {
			cause := context.Cause(ctx)
			if cause == nil {
				cause = errors.New("the calls ended without a result for every run")
			}
			yield(metastore.RemoteRunResult{}, fmt.Errorf("resolved %d of %d index runs: %w", answered, len(runs), cause))
		}
	}
}

// guard runs fn on the goroutine of a call. A panic of fn would end the process, because no caller can
// recover it, so guard turns the panic into an error outcome.
func (c *Client) guard(ctx context.Context, outcomes chan<- outcome, fn func()) {
	defer func() {
		if panicked := recover(); panicked != nil {
			serverutil.RecordPanic()
			level.Error(utillog.WithContext(ctx, c.logger)).Log(
				"msg", "panic calling the resolver",
				"panic", panicked,
				"stack", string(debug.Stack()),
			)
			outcomes <- outcome{err: fmt.Errorf("calling the resolver: %v", panicked)}
		}
	}()
	fn()
}

// resolve sends the runs to their first owners. It adds one call for each first owner to calls.
func (c *Client) resolve(ctx context.Context, calls *sync.WaitGroup, tenantID string, req metastore.SectionsRequest, runs [][]metastore.IndexEntry, outcomes chan<- outcome) {
	c.guard(ctx, outcomes, func() {
		var (
			owners       = make([][]string, len(runs))
			byFirstOwner = map[string][]int{}
			ringErrors   int
			ringErr      error
		)
		for i, run := range runs {
			var err error
			owners[i], err = c.ownersOf(tenantID, run)
			switch {
			case err != nil:
				ringErrors, ringErr = ringErrors+1, err
				c.fallback(outcomes, i, fallbackRingError)
			case len(run) > maxRequestEntries:
				c.fallback(outcomes, i, fallbackTooLarge)
			case len(owners[i]) == 0:
				c.fallback(outcomes, i, fallbackNoOwner)
			default:
				byFirstOwner[owners[i][0]] = append(byFirstOwner[owners[i][0]], i)
			}
		}
		if ringErrors > 0 {
			level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "the ring found no owner for some runs, so the querier resolves them itself", "runs", ringErrors, "err", ringErr)
		}

		for addr, indices := range byFirstOwner {
			calls.Go(func() {
				c.guard(ctx, outcomes, func() { c.callOwner(ctx, calls, req, runs, owners, addr, indices, 0, outcomes) })
			})
		}
	})
}

// ownersOf returns the addresses of the instances that own run, the first owner first. It returns
// an error when the ring cannot find owners, such as when the ring is empty.
func (c *Client) ownersOf(tenantID string, run []metastore.IndexEntry) ([]string, error) {
	bufDescs, bufHosts, bufZones := ring.MakeBuffersForGet()
	set, err := c.ring.Get(runOwnershipKey(tenantID, run), ownersRead, bufDescs, bufHosts, bufZones)
	if err != nil {
		return nil, err
	}
	return set.GetAddresses(), nil
}

// callOwner sends the runs at indices to the instance at addr, which is the owner at position
// attempt of each of them, counted from zero. It retries the runs that the instance does not answer
// on their next owner.
func (c *Client) callOwner(ctx context.Context, calls *sync.WaitGroup, req metastore.SectionsRequest, runs [][]metastore.IndexEntry, owners [][]string, addr string, indices []int, attempt int, outcomes chan<- outcome) {
	answered := map[int]bool{}
	answer := func(i int, result metastore.RemoteRunResult) {
		answered[i] = true
		outcomes <- outcome{result: result}
	}

	// A failed call ends the loop. The runs of the later chunks stay unanswered, so the next owner
	// gets them.
	var err error
	for _, chunk := range chunksOf(runs, indices, maxRequestEntries) {
		if err = c.stream(ctx, addr, req, runs, chunk, answer); err != nil {
			break
		}
	}

	var unanswered []int
	for _, i := range indices {
		if !answered[i] {
			unanswered = append(unanswered, i)
		}
	}
	if len(unanswered) == 0 {
		return
	}
	if err == nil {
		err = errors.New("the resolver ended the response before it answered every run")
	}

	// A caller that gave up needs nothing more. ResolveRuns reports the error of the caller.
	if ctx.Err() != nil {
		return
	}

	// A request that one instance finds invalid can be valid for the metastore, for example during a
	// rollout, and the metastore reports the real error when it is not. A different protocol version
	// points to a rollout, where the next owner can differ too, so the metastore reads the runs. Any
	// other failure can be local to the instance, so the next owner tries.
	switch {
	case errors.Is(err, errBuildRequest):
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "the client could not build the request, so the querier reads the runs itself", "runs", len(unanswered), "err", err)
		for _, i := range unanswered {
			c.fallback(outcomes, i, fallbackBuildFailed)
		}
		return
	case status.Code(err) == codes.InvalidArgument:
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "the resolver rejected the request, so the querier reads the runs itself", "addr", addr, "runs", len(unanswered), "err", err)
		for _, i := range unanswered {
			c.fallback(outcomes, i, fallbackRejected)
		}
		return
	case status.Code(err) == codes.DataLoss:
		// A row of the index object does not fit the shard layout, so every owner fails the same way.
		// The metastore reads the runs and reports what it finds.
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "the resolver found a corrupt index, so the querier reads the runs itself", "addr", addr, "runs", len(unanswered), "err", err)
		for _, i := range unanswered {
			c.fallback(outcomes, i, fallbackDataError)
		}
		return
	case errors.Is(err, errProtocolMismatch):
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "the resolver speaks another protocol version, so the querier reads the runs itself", "addr", addr, "runs", len(unanswered))
		for _, i := range unanswered {
			c.fallback(outcomes, i, fallbackVersionMismatch)
		}
		return
	}

	if errors.Is(err, errBreakerOpen) {
		level.Debug(utillog.WithContext(ctx, c.logger)).Log("msg", "skipped a resolver instance because its breaker is open", "addr", addr, "runs", len(unanswered))
	} else {
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "resolver call failed", "addr", addr, "runs", len(unanswered), "err", err)
	}
	var (
		byNextOwner = map[string][]int{}
		leftToLocal int
	)
	for _, i := range unanswered {
		if attempt+1 >= len(owners[i]) {
			c.fallback(outcomes, i, fallbackOwnersFailed)
			leftToLocal++
			continue
		}
		next := owners[i][attempt+1]
		byNextOwner[next] = append(byNextOwner[next], i)
	}
	if leftToLocal > 0 {
		level.Warn(utillog.WithContext(ctx, c.logger)).Log("msg", "no owner is left, so the querier reads the runs itself", "runs", leftToLocal)
	}
	for next, nextIndices := range byNextOwner {
		calls.Go(func() {
			c.guard(ctx, outcomes, func() { c.callOwner(ctx, calls, req, runs, owners, next, nextIndices, attempt+1, outcomes) })
		})
	}
}

// chunksOf splits indices into groups whose runs hold at most maxEntries index objects together. A
// run of more index objects than the limit gets a group of its own.
func chunksOf(runs [][]metastore.IndexEntry, indices []int, maxEntries int) [][]int {
	var (
		chunks  [][]int
		current []int
		entries int
	)
	for _, i := range indices {
		if len(current) > 0 && entries+len(runs[i]) > maxEntries {
			chunks = append(chunks, current)
			current, entries = nil, 0
		}
		current = append(current, i)
		entries += len(runs[i])
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

// fallback asks the metastore to resolve run i itself.
func (c *Client) fallback(outcomes chan<- outcome, i int, reason string) {
	c.metrics.fallbackRuns.WithLabelValues(reason).Inc()
	outcomes <- outcome{result: metastore.RemoteRunResult{RunIndex: i, Fallback: true}}
}

// stream calls the instance at addr for the runs at indices, and calls answer for each run when it
// is complete. A run is complete when the next run starts, or when the stream ends without an error.
// A call that fails drops the run in progress, even if its last message arrived, so answer never
// sees a part of a run. A stream that ends without an answer for every run is a failure.
func (c *Client) stream(ctx context.Context, addr string, req metastore.SectionsRequest, runs [][]metastore.IndexEntry, indices []int, answer func(i int, result metastore.RemoteRunResult)) (err error) {
	// A request that the client cannot build is not the fault of the instance.
	pbReq, err := newRequest(req, runs, indices)
	if err != nil {
		return fmt.Errorf("%w: %w", errBuildRequest, err)
	}

	if !c.breakers.allow(addr) {
		c.metrics.requests.WithLabelValues("skipped").Inc()
		return errBreakerOpen
	}

	// Leaving the function ends the call. Otherwise a stream that the client stops reading would
	// keep the server busy until the whole request ends.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A timer ends the call when no message arrives for the idle timeout. Each message resets it.
	var idle atomic.Bool
	var timer *time.Timer
	if c.callIdleTimeout > 0 {
		timer = time.AfterFunc(c.callIdleTimeout, func() {
			idle.Store(true)
			cancel()
		})
		defer timer.Stop()
	}
	idleError := func(err error) error {
		if idle.Load() && ctx.Err() == nil {
			return status.Errorf(codes.DeadlineExceeded, "the resolver sent no message for %s: %v", c.callIdleTimeout, err)
		}
		return err
	}

	defer func() {
		result := c.breakers.record(ctx, addr, err)
		c.metrics.requests.WithLabelValues(result).Inc()
	}()

	instance, err := c.pool.GetClientFor(addr)
	if err != nil {
		return status.Errorf(codes.Unavailable, "connecting to the resolver instance: %v", err)
	}
	client, ok := instance.(*poolClient)
	if !ok {
		return status.Errorf(codes.Internal, "the pool returned a %T", instance)
	}
	responses, err := client.ResolveRuns(callCtx, pbReq)
	if err != nil {
		return idleError(err)
	}

	// The service sends all messages of a run one after the other. A new run index ends the run
	// before it.
	var (
		current     = -1
		resolved    metastore.RemoteRunResult
		cacheResult resolverpb.CacheResult
		answeredAll int
	)
	flush := func() {
		if current >= 0 {
			c.metrics.runs.WithLabelValues(cacheResultLabel(cacheResult)).Inc()
			answer(indices[current], resolved)
			answeredAll++
		}
	}
	for {
		response, err := responses.Recv()
		if errors.Is(err, io.EOF) {
			flush()
			if answeredAll < len(indices) {
				return status.Errorf(codes.Internal, "the resolver answered for %d of %d runs", answeredAll, len(indices))
			}
			return nil
		}
		if err != nil {
			if status.Code(err) == codes.FailedPrecondition && len(responses.Trailer().Get(protocolMismatchTrailer)) > 0 {
				return fmt.Errorf("%w: %w", errProtocolMismatch, err)
			}
			return idleError(err)
		}
		if timer != nil {
			timer.Reset(c.callIdleTimeout)
		}

		position := int(response.RunIndex)
		if position < 0 || position >= len(indices) {
			return status.Errorf(codes.Internal, "the resolver answered for run %d of %d runs", position, len(indices))
		}
		sections, err := decodeSections(response)
		if err != nil {
			return status.Errorf(codes.Internal, "decoding the response of the resolver: %v", err)
		}

		if position != current {
			flush()
			current = position
			cacheResult = response.CacheResult
			resolved = metastore.RemoteRunResult{
				RunIndex:  indices[position],
				ReadRows:  int(response.ReadRows),
				FromCache: answeredFromCache(response.CacheResult),
			}
		}
		resolved.Sections = append(resolved.Sections, sections...)
	}
}

// breakerSet skips an instance after it fails several calls in a row, for a short time, so a dead
// instance does not make every request wait for its timeout.
type breakerSet struct {
	failures int
	openFor  time.Duration
	now      func() time.Time

	mu    sync.Mutex
	state map[string]*breakerState
}

type breakerState struct {
	consecutiveFailures int
	openUntil           time.Time
}

func newBreakerSet(failures int, openFor time.Duration, now func() time.Time) *breakerSet {
	return &breakerSet{failures: failures, openFor: openFor, now: now, state: map[string]*breakerState{}}
}

// allow reports whether the client may call the instance at addr.
func (b *breakerSet) allow(addr string) bool {
	if b.failures <= 0 {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	state, ok := b.state[addr]
	return !ok || !b.now().Before(state.openUntil)
}

// record counts the end of a call to the instance at addr and returns the result label of the call.
// ctx is the context of the caller, and err is the error of the call.
//
// Only the health of the instance counts. A call that the caller ended says nothing about the
// instance. A request that the instance rejected as invalid, or as another protocol version, and a
// corrupt index that it found, show an instance that works. Any other failure counts, including a
// failed precondition that does not come from the protocol version, because it repeats on every
// call.
func (b *breakerSet) record(ctx context.Context, addr string, err error) string {
	switch {
	case err == nil:
		b.recordSuccess(addr)
		return "success"
	case ctx.Err() != nil:
		return "canceled"
	case errors.Is(err, errProtocolMismatch), status.Code(err) == codes.InvalidArgument, status.Code(err) == codes.DataLoss:
		b.recordSuccess(addr)
	default:
		b.recordFailure(addr)
	}
	return "error"
}

func (b *breakerSet) recordFailure(addr string) {
	if b.failures <= 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	state, ok := b.state[addr]
	if !ok {
		state = &breakerState{}
		b.state[addr] = state
	}
	state.consecutiveFailures++
	if state.consecutiveFailures >= b.failures {
		state.openUntil = b.now().Add(b.openFor)
	}
}

func (b *breakerSet) recordSuccess(addr string) {
	if b.failures <= 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.state, addr)
}

type clientMetrics struct {
	requests        *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	runs            *prometheus.CounterVec
	fallbackRuns    *prometheus.CounterVec
}

func newClientMetrics(reg prometheus.Registerer) *clientMetrics {
	factory := promauto.With(reg)
	return &clientMetrics{
		requests: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_resolver_client_requests_total",
			Help:      "Number of calls to resolver instances, by result.",
		}, []string{"result"}),
		requestDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace:                       constants.Loki,
			Name:                            "dataobj_resolver_client_request_duration_seconds",
			Help:                            "Time that a call to a resolver instance takes.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"operation", "status_code"}),
		runs: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_resolver_client_runs_total",
			Help:      "Number of runs that resolver instances resolved, by how they found the cache entries.",
		}, []string{"cache_result"}),
		fallbackRuns: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_resolver_client_fallback_runs_total",
			Help:      "Number of runs that the client left to the querier to resolve, by reason.",
		}, []string{"reason"}),
	}
}
