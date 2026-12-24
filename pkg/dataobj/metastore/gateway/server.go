package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/xcap"
)

const (
	bloomOutcomePruned            = "pruned"
	bloomOutcomePassedByAmbiguity = "passed_by_ambiguity"
	bloomOutcomePassedByBloom     = "passed_by_bloom"
)

const (
	// maxParallelIndexRunsPerRequest is the most index runs that one request reads at the same time.
	// A request can name many index runs, so the limit bounds the work that the request starts.
	maxParallelIndexRunsPerRequest = 64

	// maxResponseMessageBytes is the estimated size at which the server starts a new response
	// message. A message can exceed it by one section. The value leaves room for that section under
	// the 4 MiB default message limit of gRPC.
	maxResponseMessageBytes = 1 << 20
)

// sectionsResolver lists the logs sections of one index run.
type sectionsResolver interface {
	SectionsFromIndexRun(ctx context.Context, req metastore.SectionsRequest, run metastore.IndexRun) (sections []metastore.SectionStreams, err error)
}

// Server is the gRPC server of the dataobj-metastore-gateway. It serves the logs sections of index
// runs. A request fails as a whole when one of its runs fails.
type Server struct {
	resolver sectionsResolver

	requests        *prometheus.CounterVec
	requestDuration prometheus.Histogram
	responseBytes   prometheus.Counter

	bloomSections     *prometheus.CounterVec
	bloomPruningRatio prometheus.Histogram
}

var _ gatewaypb.DataObjMetastoreGatewayServer = (*Server)(nil)

// NewServer returns a server that reads runs with resolver. It registers its metrics in reg, which
// may be nil.
func NewServer(resolver sectionsResolver, reg prometheus.Registerer) *Server {
	server := &Server{
		resolver: resolver,
		requests: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_metastore_gateway_requests_total",
			Help:      "Number of requests that the dataobj metastore gateway served, by gRPC code.",
		}, []string{"code"}),
		requestDuration: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Namespace:                       constants.Loki,
			Name:                            "dataobj_metastore_gateway_request_duration_seconds",
			Help:                            "Time that the dataobj metastore gateway takes to serve a request.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
		responseBytes: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_metastore_gateway_response_bytes_total",
			Help:      "Size of the response messages that the dataobj metastore gateway sent, in bytes.",
		}),
		bloomSections: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "dataobj_metastore_gateway_bloom_sections_total",
			Help:      "Number of logs sections that the equality predicates checked, by outcome.",
		}, []string{"outcome"}),
		bloomPruningRatio: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Namespace:                       constants.Loki,
			Name:                            "dataobj_metastore_gateway_bloom_pruning_ratio",
			Help:                            "Share of the checked sections that the equality predicates removed, for each request that checked at least one section.",
			Buckets:                         []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1},
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
	}
	// Create the three series now, so each exports 0 before the first request.
	for _, outcome := range []string{bloomOutcomePruned, bloomOutcomePassedByAmbiguity, bloomOutcomePassedByBloom} {
		server.bloomSections.WithLabelValues(outcome)
	}
	return server
}

// SectionsFromIndexRuns implements [gatewaypb.DataObjMetastoreGatewayServer].
func (s *Server) SectionsFromIndexRuns(req *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
	start := time.Now()
	err := s.sectionsFromIndexRuns(req, stream)

	// A deferred call would record a request that panicked as OK, because the error is still nil
	// while the panic unwinds the stack.
	s.requests.WithLabelValues(status.Code(err).String()).Inc()
	s.requestDuration.Observe(time.Since(start).Seconds())
	return err
}

func (s *Server) sectionsFromIndexRuns(req *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
	if req.ProtocolVersion != protocolVersion {
		stream.SetTrailer(metadata.Pairs(ProtocolMismatchTrailer, strconv.Itoa(protocolVersion)))
		return status.Errorf(codes.FailedPrecondition, "the gateway speaks protocol version %d, and the request has version %d", protocolVersion, req.ProtocolVersion)
	}
	sectionsReq, runs, err := fromProtoSectionsFromIndexRunsRequest(req)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if len(runs) == 0 {
		return status.Error(codes.InvalidArgument, "at least one index run is required")
	}

	// The reads of the call record their statistics in the region of one span. The runs use a context
	// without the capture, so the capture holds one region however many runs the call has.
	ctx, capture := xcap.NewCapture(stream.Context(), nil)
	defer capture.End()
	ctx, span := xcap.StartSpan(ctx, tracer, regionSectionsFromIndexRuns)
	defer span.End()

	// sendMu serializes stream.Send, which is not safe for concurrent use. It also keeps the messages
	// of one run next to each other in the stream.
	var sendMu sync.Mutex

	g, groupCtx := errgroup.WithContext(xcap.ContextWithoutCapture(ctx))
	g.SetLimit(maxParallelIndexRunsPerRequest)
	for i, run := range runs {
		if groupCtx.Err() != nil {
			break
		}
		g.Go(func() error {
			sections, err := s.resolver.SectionsFromIndexRun(groupCtx, sectionsReq, run)
			if err != nil {
				return err
			}

			sendMu.Lock()
			defer sendMu.Unlock()
			for _, response := range toProtoSectionsResponses(i, sections, maxResponseMessageBytes) {
				if err := stream.Send(response); err != nil {
					return status.Convert(err).Err()
				}
				s.responseBytes.Add(float64(response.Size()))
			}
			return nil
		})
	}
	err = g.Wait()
	if err == nil && ctx.Err() != nil {
		// The request ended before every run finished.
		err = ctx.Err()
	}

	// Report the statistics before the status, so a call that fails reports what it read.
	stats := sectionsFromIndexRunsStatsOf(span.Region())
	s.recordBloomStats(stats)
	trailer, trailerErr := encodeSectionsFromIndexRunsStats(stats)
	if trailerErr != nil {
		level.Warn(util_log.Logger).Log("msg", "the metastore gateway could not report the statistics of a call", "err", trailerErr)
	} else {
		stream.SetTrailer(trailer)
	}
	return statusOf(ctx, err)
}

// recordBloomStats adds the bloom counts of a request to the bloom metrics. A request that checked
// no section adds nothing. This includes a request without an equality predicate.
func (s *Server) recordBloomStats(stats *gatewaypb.SectionsFromIndexRunsStats) {
	if stats.BloomSectionsChecked == 0 {
		return
	}

	// The counts keep pruned + ambiguous <= checked, so passedByBloom is never negative. Add
	// panics on a negative value.
	passedByBloom := stats.BloomSectionsChecked - stats.BloomSectionsPruned - stats.BloomSectionsAmbiguous
	s.bloomSections.WithLabelValues(bloomOutcomePruned).Add(float64(stats.BloomSectionsPruned))
	s.bloomSections.WithLabelValues(bloomOutcomePassedByAmbiguity).Add(float64(stats.BloomSectionsAmbiguous))
	s.bloomSections.WithLabelValues(bloomOutcomePassedByBloom).Add(float64(passedByBloom))
	s.bloomPruningRatio.Observe(float64(stats.BloomSectionsPruned) / float64(stats.BloomSectionsChecked))
}

// statusOf maps the error of a request to a gRPC status. ctx is the context of the request.
//
// It returns a status error unchanged, because the status already says what happened. It checks
// the error itself and not the errors that it wraps. The metastore wraps every error of a run, and
// the gateway must not pass on the status that an object store client put in one of them.
func statusOf(ctx context.Context, err error) error {
	if _, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		return err
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, metastore.ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, metastore.ErrCorruptIndex):
		return status.Error(codes.DataLoss, err.Error())
	case errors.Is(err, metastore.ErrResolveTimeout):
		// The load ran out of time, not the request. UNAVAILABLE marks the error as transient.
		return status.Error(codes.Unavailable, err.Error())
	case ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	}
	return status.Error(codes.Internal, fmt.Sprintf("reading index runs: %v", err))
}
