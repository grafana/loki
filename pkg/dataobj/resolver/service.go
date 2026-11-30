package resolver

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
	"github.com/grafana/loki/v3/pkg/util/constants"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

var _ resolverpb.DataObjResolverServer = (*Service)(nil)

// maxParallelRuns caps the runs that one request resolves at the same time. A request can name
// many runs, so the cap bounds the work that one request starts at once.
const maxParallelRuns = 64

// runResolver resolves one index run. [metastore.RunResolver] implements it.
type runResolver interface {
	ResolveRun(ctx context.Context, req metastore.SectionsRequest, run []metastore.IndexEntry) (metastore.RunResolution, error)
}

// Service is the gRPC server of the resolver component.
type Service struct {
	cfg      ServerConfig
	resolver runResolver
	logger   log.Logger
	metrics  *serviceMetrics

	// gate caps the requests that run at the same time. It is nil when no cap applies.
	gate *semaphore.Weighted
}

// NewService returns a service that resolves runs with resolver. It registers its metrics on reg,
// which may be nil.
func NewService(cfg ServerConfig, resolver runResolver, logger log.Logger, reg prometheus.Registerer) *Service {
	if logger == nil {
		logger = log.NewNopLogger()
	}

	s := &Service{
		cfg:      cfg,
		resolver: resolver,
		logger:   logger,
		metrics:  newServiceMetrics(reg),
	}
	if cfg.MaxConcurrentRequests > 0 {
		s.gate = semaphore.NewWeighted(int64(cfg.MaxConcurrentRequests))
	}
	return s
}

// ResolveRuns implements [resolverpb.DataObjResolverServer].
func (s *Service) ResolveRuns(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) (err error) {
	start := time.Now()
	defer func() {
		s.metrics.requests.WithLabelValues(status.Code(err).String()).Inc()
		s.metrics.requestDuration.Observe(time.Since(start).Seconds())
	}()

	if req.ProtocolVersion != protocolVersion {
		stream.SetTrailer(metadata.Pairs(protocolMismatchTrailer, "1"))
		return status.Errorf(codes.FailedPrecondition, "the resolver speaks protocol version %d, and the request has version %d", protocolVersion, req.ProtocolVersion)
	}
	sectionsReq, runs, err := parseRequest(req)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	ctx := stream.Context()
	if _, err := user.ExtractOrgID(ctx); err != nil {
		return status.Errorf(codes.InvalidArgument, "extracting org ID: %v", err)
	}

	release, err := s.admit(ctx)
	if err != nil {
		return err
	}
	defer release()

	// sendMu serializes stream.Send, which is not safe for concurrent use. It also keeps the messages
	// of one run together, because the client ends a run at the first message of the next run.
	var sendMu sync.Mutex

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxParallelRuns)
	for i, run := range runs {
		if groupCtx.Err() != nil {
			break
		}
		g.Go(func() (err error) {
			// The server cannot recover a panic on this goroutine, and the panic would end the process.
			defer func() {
				if panicked := recover(); panicked != nil {
					serverutil.RecordPanic()
					level.Error(s.logger).Log("msg", "panic resolving a run", "panic", panicked, "stack", string(debug.Stack()))
					err = fmt.Errorf("panic resolving a run: %v", panicked)
				}
			}()

			resolution, err := s.resolver.ResolveRun(groupCtx, sectionsReq, run)
			if err != nil {
				return err
			}

			sendMu.Lock()
			defer sendMu.Unlock()
			for _, response := range newResponses(i, resolution) {
				if err := stream.Send(response); err != nil {
					return sendFailure{err}
				}
				s.metrics.responseBytes.Add(float64(response.Size()))
			}
			return nil
		})
	}
	err = g.Wait()
	if err == nil && ctx.Err() != nil {
		// The request ended before every run finished.
		err = context.Cause(ctx)
	}
	return statusOf(ctx, err)
}

// admit waits for a free slot when the service caps its concurrent requests. The caller must call
// the returned function when the request ends.
func (s *Service) admit(ctx context.Context) (release func(), _ error) {
	if s.gate == nil {
		return func() {}, nil
	}

	waitCtx := ctx
	if s.cfg.MaxConcurrentQueueTimeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, s.cfg.MaxConcurrentQueueTimeout)
		defer cancel()
	}
	if err := s.gate.Acquire(waitCtx, 1); err != nil {
		if ctx.Err() != nil {
			return nil, statusOf(ctx, context.Cause(ctx))
		}
		return nil, status.Errorf(codes.ResourceExhausted, "the resolver already serves %d requests", s.cfg.MaxConcurrentRequests)
	}
	return func() { s.gate.Release(1) }, nil
}

// sendFailure is the error of a failed stream.Send. Its status already says what happened to the
// stream, so statusOf returns it unchanged.
type sendFailure struct{ error }

func (e sendFailure) Unwrap() error { return e.error }

// statusOf maps an error of a resolution to a gRPC status. ctx is the context of the request.
func statusOf(ctx context.Context, err error) error {
	if failedSend, ok := errors.AsType[sendFailure](err); ok {
		return failedSend.error
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, metastore.ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, metastore.ErrFlightQueueFull):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, metastore.ErrCorruptIndex):
		return status.Error(codes.DataLoss, err.Error())
	case ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		// The request is alive, so the deadline belongs to a flight that ran out of time. Another
		// instance can try again.
		return status.Error(codes.Unavailable, fmt.Sprintf("building an entry timed out: %v", err))
	}
	return status.Error(codes.Internal, err.Error())
}

type serviceMetrics struct {
	requests        *prometheus.CounterVec
	requestDuration prometheus.Histogram
	responseBytes   prometheus.Counter
}

func newServiceMetrics(reg prometheus.Registerer) *serviceMetrics {
	factory := promauto.With(reg)
	return &serviceMetrics{
		requests: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_resolver_requests_total",
			Help:      "Number of requests that the resolver served, by gRPC code.",
		}, []string{"code"}),
		requestDuration: factory.NewHistogram(prometheus.HistogramOpts{
			Namespace:                       constants.Loki,
			Name:                            "dataobj_resolver_request_duration_seconds",
			Help:                            "Time that the resolver takes to serve a request.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
		responseBytes: factory.NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_resolver_response_bytes_total",
			Help:      "Size of the response messages that the resolver sent, in bytes.",
		}),
	}
}
