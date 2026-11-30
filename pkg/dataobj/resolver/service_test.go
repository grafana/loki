package resolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
)

const testTenant = "test-tenant"

var testNow = time.Date(2025, 1, 1, 15, 0, 0, 0, time.UTC)

func TestService(t *testing.T) {
	fixture := newTestFixture(t, 3)

	request := func(runs ...int) *resolverpb.ResolveRunsRequest {
		req, err := newRequest(fixture.request, fixture.runs, runs)
		require.NoError(t, err)
		return req
	}

	t.Run("sends one answer for each run with the sections of the run", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		stream, err := resolverpb.NewDataObjResolverClient(conn).ResolveRuns(fixture.ctx, request(0, 1, 2))
		require.NoError(t, err)

		answered := map[uint32][]string{}
		for {
			response, err := stream.Recv()
			if err != nil {
				break
			}
			sections, err := decodeSections(response)
			require.NoError(t, err)
			for _, section := range sections {
				answered[response.RunIndex] = append(answered[response.RunIndex], section.Section.ObjectPath)
			}
		}

		require.Len(t, answered, 3)
		var paths []string
		for i, runPaths := range answered {
			require.Len(t, runPaths, 1, "run %d lists the one section of its index object", i)
			paths = append(paths, runPaths...)
		}
		require.ElementsMatch(t, fixture.paths, paths)
	})

	t.Run("rejects a request of another protocol version", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		req := request(0)
		req.ProtocolVersion = protocolVersion + 1
		requireCode(t, fixture.call(conn, req), codes.FailedPrecondition)
	})

	t.Run("rejects a request with a matcher that does not compile", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		req := request(0)
		req.Matchers = []*resolverpb.Matcher{{Type: resolverpb.MATCH_TYPE_REGEXP, Name: "app", Value: "("}}
		requireCode(t, fixture.call(conn, req), codes.InvalidArgument)
	})

	t.Run("rejects a request without a stream matcher", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		req := request(0)
		req.Matchers = nil
		requireCode(t, fixture.call(conn, req), codes.InvalidArgument)
	})

	t.Run("rejects a request without a tenant", func(t *testing.T) {
		addr := startServer(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		stream, err := resolverpb.NewDataObjResolverClient(conn).ResolveRuns(t.Context(), request(0))
		require.NoError(t, err)
		_, err = stream.Recv()
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("answers RESOURCE_EXHAUSTED when the queue timeout of the flights expires before a build gets a slot", func(t *testing.T) {
		service := fixture.newService(t, ServerConfig{
			CacheMaxBytes:      64 << 20,
			MaxFlights:         1,
			FlightQueueTimeout: time.Nanosecond,
		})
		conn := fixture.serve(t, service)

		requireCode(t, fixture.call(conn, request(0, 1, 2)), codes.ResourceExhausted)
	})

	t.Run("frees the request slot when a request ends", func(t *testing.T) {
		service := fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20, MaxConcurrentRequests: 1, MaxConcurrentQueueTimeout: 50 * time.Millisecond})
		conn := fixture.serve(t, service)

		for range 3 {
			require.NoError(t, fixture.call(conn, request(0)))
		}
	})

	t.Run("marks the rejection of another protocol version with the trailer that tells the client", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		req := request(0)
		req.ProtocolVersion = protocolVersion + 1
		stream, err := resolverpb.NewDataObjResolverClient(conn).ResolveRuns(fixture.ctx, req)
		require.NoError(t, err)
		_, err = stream.Recv()

		requireCode(t, err, codes.FailedPrecondition)
		require.NotEmpty(t, stream.Trailer().Get(protocolMismatchTrailer))
	})

	t.Run("sets no protocol mismatch trailer for a request of the right version", func(t *testing.T) {
		conn := fixture.serve(t, fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20}))

		stream, err := resolverpb.NewDataObjResolverClient(conn).ResolveRuns(fixture.ctx, request(0))
		require.NoError(t, err)
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}

		require.Empty(t, stream.Trailer().Get(protocolMismatchTrailer))
	})

	t.Run("answers INTERNAL and keeps serving when the run resolver panics", func(t *testing.T) {
		service := NewService(ServerConfig{}, panickingResolver{}, log.NewNopLogger(), prometheus.NewRegistry())
		conn := fixture.serve(t, service)

		requireCode(t, fixture.call(conn, request(0)), codes.Internal)
		requireCode(t, fixture.call(conn, request(0)), codes.Internal)
	})

	t.Run("answers RESOURCE_EXHAUSTED when the service already serves its maximum of requests", func(t *testing.T) {
		service := fixture.newService(t, ServerConfig{CacheMaxBytes: 64 << 20, MaxConcurrentRequests: 1, MaxConcurrentQueueTimeout: time.Millisecond})
		require.NoError(t, service.gate.Acquire(t.Context(), 1))
		conn := fixture.serve(t, service)

		requireCode(t, fixture.call(conn, request(0)), codes.ResourceExhausted)
	})
}

func TestStatusOf(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	t.Run("maps an error that carries no cause of the caller to a code that lets another instance try", func(t *testing.T) {
		require.Equal(t, codes.Unavailable, status.Code(statusOf(t.Context(), context.DeadlineExceeded)))
		require.Equal(t, codes.Internal, status.Code(statusOf(t.Context(), context.Canceled)))
		require.Equal(t, codes.Internal, status.Code(statusOf(t.Context(), errors.New("disk"))))
	})

	t.Run("maps the end of the request of the caller to the code of the end", func(t *testing.T) {
		require.Equal(t, codes.Canceled, status.Code(statusOf(canceled, context.Canceled)))
	})

	t.Run("returns the status of a failed send unchanged", func(t *testing.T) {
		sendErr := status.Error(codes.Canceled, "the client left")
		require.Equal(t, sendErr, statusOf(t.Context(), sendFailure{sendErr}))
	})

	t.Run("maps the errors of the run resolver to the code that tells the caller what to do", func(t *testing.T) {
		require.Equal(t, codes.InvalidArgument, status.Code(statusOf(t.Context(), metastore.ErrInvalidRequest)))
		require.Equal(t, codes.ResourceExhausted, status.Code(statusOf(t.Context(), metastore.ErrFlightQueueFull)))
		require.Equal(t, codes.DataLoss, status.Code(statusOf(t.Context(), fmt.Errorf("%w: a span does not fit", metastore.ErrCorruptIndex))))
		require.NoError(t, statusOf(t.Context(), nil))
	})
}

// testFixture is a metastore with several index objects, each in a run of its own, and the request
// that resolves them.
type testFixture struct {
	ctx      context.Context
	metaback *metastore.ObjectMetastore
	paths    []string
	runs     [][]metastore.IndexEntry
	request  metastore.SectionsRequest
}

func newTestFixture(t *testing.T, indexObjects int) *testFixture {
	t.Helper()

	layout := streams.DefaultShardLayout()
	bucket := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	indexBucket := metastore.NewIndexBucket(bucket)
	tocWriter := metastore.NewTableOfContentsWriter(indexBucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))

	fixture := &testFixture{ctx: user.InjectOrgID(t.Context(), testTenant)}
	for i := range indexObjects {
		builder, err := indexobj.NewBuilder(testTenant, logsobj.BuilderBaseConfig{
			TargetPageSize:          1024 * 1024,
			TargetObjectSize:        10 * 1024 * 1024,
			TargetSectionSize:       128,
			BufferSize:              1024 * 1024,
			SectionStripeMergeLimit: 2,
		}, nil, indexobj.NewBuilderMetrics(nil), nil)
		require.NoError(t, err)

		dataPath := "data-" + string(rune('a'+i))
		for id, lbls := range []labels.Labels{
			labels.FromStrings("app", "foo", "env", "prod"),
			labels.FromStrings("app", "foo", "env", "dev"),
			labels.FromStrings("app", "bar", "env", "prod"),
		} {
			lbls.Range(func(l labels.Label) {
				builder.ObserveLabelPosting(postings.LabelObservation{
					ObjectPath:       dataPath,
					ShardBuckets:     int64(layout.Buckets()),
					SectionIndex:     0,
					ColumnName:       l.Name,
					LabelValue:       l.Value,
					StreamID:         int64(id + 1),
					Time:             postings.At(testNow.Add(-time.Hour)),
					UncompressedSize: 1,
					ShardBucket:      layout.BucketFromLabels(lbls),
				})
			})
		}

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })
		fixture.upload(t, indexBucket, tocWriter, obj, indexpointers.NewShardBuckets(layout))
		fixture.paths = append(fixture.paths, dataPath)
	}

	fixture.metaback = metastore.NewObjectMetastore(bucket, metastore.Config{}, log.NewNopLogger(), prometheus.NewRegistry())
	fixture.request = metastore.SectionsRequest{
		Start:    testNow.Add(-3 * time.Hour),
		End:      testNow.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	indexes, err := fixture.metaback.GetIndexes(fixture.ctx, metastore.GetIndexesRequest{Start: fixture.request.Start, End: fixture.request.End})
	require.NoError(t, err)
	require.Len(t, indexes.Indexes, indexObjects)

	// The ToC lists the objects by the path of the index object, not by the path of the data object.
	for _, entry := range indexes.Indexes {
		fixture.runs = append(fixture.runs, []metastore.IndexEntry{entry})
	}
	slices.SortFunc(fixture.runs, func(a, b []metastore.IndexEntry) int {
		return strings.Compare(a[0].Path, b[0].Path)
	})
	return fixture
}

func (f *testFixture) upload(t *testing.T, bucket objstore.Bucket, toc *metastore.TableOfContentsWriter, obj *dataobj.Object, buckets indexpointers.ShardBuckets) {
	t.Helper()

	up := uploader.New(uploader.Config{SHAPrefixSize: 2}, bucket, log.NewNopLogger())
	require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := up.Upload(t.Context(), obj)
	require.NoError(t, err)
	require.NoError(t, toc.WriteEntry(t.Context(), testTenant, metastore.TableOfContentsEntry{
		Path:         path,
		StartTime:    testNow.Add(-2 * time.Hour),
		EndTime:      testNow.Add(time.Hour),
		ShardBuckets: buckets,
	}))
}

// newService returns a service backed by the metastore of the fixture.
func (f *testFixture) newService(t *testing.T, cfg ServerConfig) *Service {
	t.Helper()

	runResolver := metastore.NewRunResolver(f.metaback, cfg.RunResolverConfig(), log.NewNopLogger(), prometheus.NewRegistry())
	return NewService(cfg, runResolver, log.NewNopLogger(), prometheus.NewRegistry())
}

// serve starts a gRPC server for server and returns a connection to it.
func (f *testFixture) serve(t *testing.T, server resolverpb.DataObjResolverServer) *grpc.ClientConn {
	t.Helper()

	addr := startServer(t, server, grpcAuth())
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainStreamInterceptor(middleware.StreamClientUserHeaderInterceptor))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// call sends the request and returns the first error of the response stream.
func (f *testFixture) call(conn *grpc.ClientConn, req *resolverpb.ResolveRunsRequest) error {
	stream, err := resolverpb.NewDataObjResolverClient(conn).ResolveRuns(f.ctx, req)
	if err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// startServer serves server on a free local port and returns the address. A real server has the
// interceptor that reads the tenant of a request, so pass it in opts when the test needs a tenant.
func startServer(t *testing.T, server resolverpb.DataObjResolverServer, opts ...grpc.ServerOption) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer(opts...)
	resolverpb.RegisterDataObjResolverServer(grpcServer, server)
	grpc_health_v1.RegisterHealthServer(grpcServer, servingHealth{})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	return listener.Addr().String()
}

func requireCode(t *testing.T, err error, expected ...codes.Code) {
	t.Helper()

	require.Error(t, err)
	require.Contains(t, expected, status.Code(err), "error: %v", err)
}

// staticRing is a [ring.ReadRing] that returns fixed owners.
type staticRing struct {
	ring.ReadRing

	// owners returns the addresses that own the key, the first owner first.
	owners func(key uint32) []string

	// err is the error of Get. It takes precedence over owners.
	err error

	all []string
}

func (r *staticRing) Get(key uint32, _ ring.Operation, _ []ring.InstanceDesc, _, _ []string) (ring.ReplicationSet, error) {
	if r.err != nil {
		return ring.ReplicationSet{}, r.err
	}

	set := ring.ReplicationSet{}
	for _, addr := range r.owners(key) {
		set.Instances = append(set.Instances, ring.InstanceDesc{Addr: addr})
	}
	return set, nil
}

func (r *staticRing) GetAllHealthy(ring.Operation) (ring.ReplicationSet, error) {
	set := ring.ReplicationSet{}
	for _, addr := range r.all {
		set.Instances = append(set.Instances, ring.InstanceDesc{Addr: addr})
	}
	return set, nil
}

// servingHealth is a health server that always reports SERVING, as the pool of the client expects.
type servingHealth struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (servingHealth) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

// grpcAuth is the server option that reads the tenant of a request from its headers, as a Loki server
// does when it has authentication on.
func grpcAuth() grpc.ServerOption {
	return grpc.ChainStreamInterceptor(middleware.StreamServerUserHeaderInterceptor)
}

// panickingResolver is a run resolver that panics.
type panickingResolver struct{}

func (panickingResolver) ResolveRun(context.Context, metastore.SectionsRequest, []metastore.IndexEntry) (metastore.RunResolution, error) {
	panic("boom")
}
