package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

func TestServer_SectionsFromIndexRunsWithFakeResolver(t *testing.T) {
	// callTimeout bounds a call that blocks on the behaviour of the server, so a regression fails
	// the test and does not hang it.
	const callTimeout = 10 * time.Second

	t.Run("sends the messages of a run one after the other when many runs read in parallel", func(t *testing.T) {
		const runs = 16
		var allRunsStarted sync.WaitGroup
		allRunsStarted.Add(runs)
		resolver := resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
			allRunsStarted.Done()
			allRunsStarted.Wait()
			return wideSections(run[0].Path, 3), nil
		})
		client := startServer(t, NewServer(resolver, prometheus.NewRegistry()))

		var requestRuns []metastore.IndexRun
		for i := range runs {
			requestRuns = append(requestRuns, []metastore.IndexEntry{{Path: fmt.Sprintf("index-%d", i)}})
		}
		req, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}}, requestRuns)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(user.InjectOrgID(t.Context(), objtest.Tenant), callTimeout)
		defer cancel()
		stream, err := client.SectionsFromIndexRuns(ctx, req)
		require.NoError(t, err)

		var (
			order    []uint32
			messages = map[uint32]int{}
		)
		for {
			response, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			if len(order) == 0 || order[len(order)-1] != response.IndexRunPosition {
				order = append(order, response.IndexRunPosition)
			}
			messages[response.IndexRunPosition]++
		}

		require.Len(t, order, runs, "each run appears in one block of messages")
		require.ElementsMatch(t, order, slices.Collect(maps.Keys(messages)))
		for run, count := range messages {
			require.Greater(t, count, 1, "run %d needs several messages for the test to check anything", run)
		}
	})

	t.Run("reads at most maxParallelIndexRunsPerRequest index runs of a request at the same time", func(t *testing.T) {
		var running, peak atomic.Int32
		resolver := resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, error) {
			now := running.Inc()
			defer running.Dec()
			for {
				seen := peak.Load()
				if now <= seen || peak.CompareAndSwap(seen, now) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			return nil, nil
		})
		client := startServer(t, NewServer(resolver, prometheus.NewRegistry()))
		var requestRuns []metastore.IndexRun
		for i := range 4 * maxParallelIndexRunsPerRequest {
			requestRuns = append(requestRuns, []metastore.IndexEntry{{Path: fmt.Sprintf("index-%d", i)}})
		}
		req, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}}, requestRuns)
		require.NoError(t, err)

		stream, err := client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), objtest.Tenant), req)
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				require.ErrorIs(t, err, io.EOF)
				break
			}
		}

		require.LessOrEqual(t, int(peak.Load()), maxParallelIndexRunsPerRequest)
		require.Greater(t, int(peak.Load()), 1, "the runs read in parallel")
	})

	t.Run("stops the other runs and returns the error of the run that failed, and reports in the trailer what the runs read before", func(t *testing.T) {
		otherRunStarted := make(chan struct{})
		stopped := make(chan struct{}, 1)
		resolver := resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
			if run[0].Path == "index-0" {
				<-otherRunStarted
				return nil, fmt.Errorf("resolving run: %w", metastore.ErrCorruptIndex)
			}
			xcap.RegionFromContext(ctx).Record(dataobj.StatObjectsOpenedUncompacted.Observe(2))
			close(otherRunStarted)
			<-ctx.Done()
			stopped <- struct{}{}
			return nil, ctx.Err()
		})
		server := NewServer(resolver, prometheus.NewRegistry())
		client := startServer(t, server)
		req, err := EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "index-0"}}, {{Path: "index-1"}}},
		)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(user.InjectOrgID(t.Context(), objtest.Tenant), callTimeout)
		defer cancel()
		stream, err := client.SectionsFromIndexRuns(ctx, req)
		require.NoError(t, err)
		err = utiltest.RecvAndDiscardAll(stream, nil)

		require.Equal(t, codes.DataLoss, status.Code(err), "error: %v", err)
		require.Equal(t, 1.0, testutil.ToFloat64(server.requests.WithLabelValues("DataLoss")))
		callerCtx, recorded := xcaptest.NewRegion(t)
		require.NoError(t, recordSectionsFromIndexRunsStats(callerCtx, stream.Trailer()))
		require.Equal(t, int64(2), recorded(dataobj.StatObjectsOpenedUncompacted), "the run that the failure stopped had opened its index objects before")
		select {
		case <-stopped:
		case <-time.After(callTimeout):
			t.Fatal("the other run did not stop")
		}
	})

	t.Run("reports the bloom counts of a run that ended before another run failed, in the trailer and the counters", func(t *testing.T) {
		answered := make(chan struct{})
		resolver := resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
			if run[0].Path == "index-0" {
				select {
				case <-answered:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("resolving run: %w", metastore.ErrCorruptIndex)
			}
			region := xcap.RegionFromContext(ctx)
			region.Record(metastore.StatMetastoreBloomSectionsChecked.Observe(4))
			region.Record(metastore.StatMetastoreBloomSectionsPruned.Observe(1))
			close(answered)
			return nil, nil
		})
		server := NewServer(resolver, prometheus.NewRegistry())
		client := startServer(t, server)
		req, err := EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "index-0"}}, {{Path: "index-1"}}},
		)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(user.InjectOrgID(t.Context(), objtest.Tenant), callTimeout)
		defer cancel()
		stream, err := client.SectionsFromIndexRuns(ctx, req)
		require.NoError(t, err)

		err = utiltest.RecvAndDiscardAll(stream, nil)

		require.Equal(t, codes.DataLoss, status.Code(err), "error: %v", err)
		callerCtx, recorded := xcaptest.NewRegion(t)
		require.NoError(t, recordSectionsFromIndexRunsStats(callerCtx, stream.Trailer()))
		require.Equal(t, int64(4), recorded(metastore.StatMetastoreBloomSectionsChecked))
		require.Equal(t, int64(1), recorded(metastore.StatMetastoreBloomSectionsPruned))
		require.Equal(t, 1.0, testutil.ToFloat64(server.bloomSections.WithLabelValues("pruned")))
		require.Equal(t, 3.0, testutil.ToFloat64(server.bloomSections.WithLabelValues("passed_by_bloom")))
	})

	t.Run("ends with the code Canceled when the caller cancels the request", func(t *testing.T) {
		reading := make(chan struct{})
		resolver := resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, error) {
			close(reading)
			<-ctx.Done()
			return nil, fmt.Errorf("resolving run: %w", ctx.Err())
		})
		reg := prometheus.NewRegistry()
		server := NewServer(resolver, reg)
		client := startServer(t, server)
		req, err := EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "index-0"}}},
		)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(user.InjectOrgID(t.Context(), objtest.Tenant), callTimeout)
		defer cancel()
		stream, err := client.SectionsFromIndexRuns(ctx, req)
		require.NoError(t, err)
		<-reading
		cancel()
		_, err = stream.Recv()

		require.Equal(t, codes.Canceled, status.Code(err), "error: %v", err)
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(server.requests.WithLabelValues("Canceled")) == 1
		}, callTimeout, 10*time.Millisecond)
	})

	t.Run("ends with the code Canceled without reading a run when the request ended before the first run started", func(t *testing.T) {
		var reads atomic.Int32
		resolver := resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, error) {
			reads.Inc()
			return nil, nil
		})
		server := NewServer(resolver, prometheus.NewRegistry())
		req, err := EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "index-0"}}, {{Path: "index-1"}}, {{Path: "index-2"}}},
		)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = server.SectionsFromIndexRuns(req, &fakeServerStream{ctx: ctx})

		require.Equal(t, codes.Canceled, status.Code(err), "error: %v", err)
		require.Zero(t, reads.Load())
		require.Equal(t, 1.0, testutil.ToFloat64(server.requests.WithLabelValues("Canceled")))
	})

	t.Run("records no request when the handler panics", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		server := NewServer(resolverFunc(nil), reg)
		req := &gatewaypb.SectionsFromIndexRunsRequest{ProtocolVersion: protocolVersion + 1}

		require.Panics(t, func() {
			_ = server.SectionsFromIndexRuns(req, &fakeServerStream{ctx: t.Context(), panicOnTrailer: true})
		})

		requests, err := testutil.GatherAndCount(reg, "loki_dataobj_metastore_gateway_requests_total")
		require.NoError(t, err)
		require.Zero(t, requests)
	})

	t.Run("ends with the status of the send when the response does not fit the message limit of the transport", func(t *testing.T) {
		resolver := resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
			return wideSections(run[0].Path, 1), nil
		})
		server := NewServer(resolver, prometheus.NewRegistry())
		client := startServer(t, server, grpc.MaxSendMsgSize(maxResponseMessageBytes))
		req, err := EncodeSectionsFromIndexRunsRequest(
			metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}},
			[]metastore.IndexRun{{{Path: "index-0"}}},
		)
		require.NoError(t, err)

		stream, err := client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), objtest.Tenant), req)
		require.NoError(t, err)
		_, err = stream.Recv()

		require.Equal(t, codes.ResourceExhausted, status.Code(err), "error: %v", err)
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(server.requests.WithLabelValues("ResourceExhausted")) == 1
		}, callTimeout, 10*time.Millisecond)
	})
}

func TestStatusOf(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()

	for _, test := range []struct {
		name string
		ctx  context.Context
		err  error
		want codes.Code
	}{
		{name: "returns no error for no error", ctx: t.Context(), err: nil, want: codes.OK},
		{name: "maps an invalid request to INVALID_ARGUMENT", ctx: t.Context(), err: fmt.Errorf("resolving run: %w", metastore.ErrInvalidRequest), want: codes.InvalidArgument},
		{name: "maps a corrupt index to DATA_LOSS", ctx: t.Context(), err: fmt.Errorf("resolving run: %w", metastore.ErrCorruptIndex), want: codes.DataLoss},
		{name: "maps a load that ran out of time to UNAVAILABLE", ctx: t.Context(), err: fmt.Errorf("resolving run: %w", metastore.ErrResolveTimeout), want: codes.Unavailable},
		{name: "maps the end of the deadline of the request to DEADLINE_EXCEEDED", ctx: expired, err: context.DeadlineExceeded, want: codes.DeadlineExceeded},
		{name: "maps the cancellation of the request to CANCELED", ctx: canceled, err: context.Canceled, want: codes.Canceled},
		{name: "maps a wrapped deadline error of an expired request to DEADLINE_EXCEEDED", ctx: expired, err: fmt.Errorf("resolving run: %w", context.DeadlineExceeded), want: codes.DeadlineExceeded},
		{name: "maps a wrapped cancellation of a canceled request to CANCELED", ctx: canceled, err: fmt.Errorf("resolving run: %w", context.Canceled), want: codes.Canceled},
		{name: "maps a deadline error of a request that is alive to INTERNAL", ctx: t.Context(), err: context.DeadlineExceeded, want: codes.Internal},
		{name: "maps a wrapped cancellation of a request that is alive to INTERNAL", ctx: t.Context(), err: fmt.Errorf("resolving run: %w", context.Canceled), want: codes.Internal},
		{name: "maps another error to INTERNAL", ctx: t.Context(), err: errors.New("boom"), want: codes.Internal},
		{name: "maps a wrapped status error to INTERNAL", ctx: t.Context(), err: fmt.Errorf("resolving run: %w", status.Error(codes.NotFound, "no such object")), want: codes.Internal},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := statusOf(test.ctx, test.err)

			require.Equal(t, test.want, status.Code(got), "error: %v", got)
		})
	}

	t.Run("returns a status error unchanged", func(t *testing.T) {
		statusErr := status.Error(codes.Canceled, "the caller left")

		require.Equal(t, statusErr, statusOf(t.Context(), statusErr))
	})
}

type resolverFunc func(ctx context.Context, req metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error)

func (f resolverFunc) SectionsFromIndexRun(ctx context.Context, req metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
	return f(ctx, req, run)
}

// wideSections returns the given number of sections. Each one takes more than
// maxResponseMessageBytes once encoded, so each fills a response message of its own.
func wideSections(path string, sections int) []metastore.SectionStreams {
	ids := make([]int, 600_000)
	for i := range ids {
		ids[i] = i
	}

	out := make([]metastore.SectionStreams, sections)
	for i := range out {
		out[i] = metastore.SectionStreams{Section: postings.SectionRef{ObjectPath: path, SectionIndex: int64(i)}, StreamBitmap: bitmapOf(ids...)}
	}
	return out
}

// startServer serves server on a free local port and returns a client of it.
func startServer(t *testing.T, server gatewaypb.DataObjMetastoreGatewayServer, serverOptions ...grpc.ServerOption) gatewaypb.DataObjMetastoreGatewayClient {
	t.Helper()

	address := utiltest.StartGRPCServer(t, func(s *grpc.Server) { gatewaypb.RegisterDataObjMetastoreGatewayServer(s, server) }, serverOptions...)
	return gatewaypb.NewDataObjMetastoreGatewayClient(utiltest.DialGRPC(t, address))
}

// fakeServerStream is a server stream with the context ctx. It discards the responses and the
// trailers. With panicOnTrailer, it panics when the server sets a trailer, which makes the handler
// panic on its own goroutine.
type fakeServerStream struct {
	grpc.ServerStream
	ctx            context.Context
	panicOnTrailer bool
}

func (s *fakeServerStream) Context() context.Context { return s.ctx }

func (s *fakeServerStream) Send(*gatewaypb.SectionsFromIndexRunsResponse) error { return nil }

func (s *fakeServerStream) SetTrailer(metadata.MD) {
	if s.panicOnTrailer {
		panic("the fake stream does not take trailers")
	}
}
