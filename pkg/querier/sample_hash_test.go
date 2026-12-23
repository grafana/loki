package querier

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/validation"
)

type identityTestServer struct {
	logproto.UnimplementedQuerierServer
	negotiate bool
}

func TestSampleHashQuerierFallbackDeduplicatesAllSources(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   Config
		calls int
	}{
		{"schema", Config{EnableChunkV5: true}, 2},
		{"shadow-tenant", Config{V5ShadowTenant: "test"}, 2},
		{"other-tenant-stays-legacy", Config{EnableChunkV5: true, V5ShadowTenant: "test-v5"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) { testSampleHashQuerierFallback(t, tc.cfg, tc.calls) })
	}
}

func testSampleHashQuerierFallback(t *testing.T, cfg Config, calls int) {
	t.Helper()
	now := time.Now()
	series := logproto.Series{Labels: `{job="test"}`, StreamHash: 1, Samples: []logproto.Sample{{Timestamp: now.UnixNano(), Value: 1, Hash: util.UniqueSampleHash(`{job="test"}`, []byte("line"))}}}
	oldStream := newQuerySampleClientMock() // Deliberately sends no V2 header.
	oldStream.On("Recv").Return(&logproto.SampleQueryResponse{Series: []logproto.Series{series}}, nil).Once()
	oldStream.On("Recv").Return(nil, io.EOF)
	ingesterClient := newQuerierClientMock()
	ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(oldStream, nil).Times(calls)
	store := newStoreMock()
	store.On("SelectSamples", mock.MatchedBy(func(ctx context.Context) bool {
		return util.SampleHashVersionFromContext(ctx) == util.SampleHashLegacy
	}), mock.Anything).Return(iter.NewSeriesIterator(series), nil).Once()
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	cfg.QueryIngestersWithin = 0
	q, err := newQuerier(cfg, mockIngesterClientConfig(), newIngesterClientMockFactory(ingesterClient), mockReadRingWithOneActiveIngester(), &mockDeleteGettter{}, store, limits)
	require.NoError(t, err)
	selector := `count_over_time({job="test"}[1m])`
	request := &logproto.SampleQueryRequest{Selector: selector, Start: now.Add(-time.Minute), End: now.Add(time.Second), Plan: testutil.MustPlan(selector)}
	it, err := q.SelectSamples(user.InjectOrgID(context.Background(), "test"), logql.SelectSampleParams{SampleQueryRequest: request})
	require.NoError(t, err)
	count := 0
	for it.Next() {
		count++
		require.Equal(t, series.Samples[0], it.At())
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Equal(t, 1, count, "live and stored replicas must deduplicate after fallback")
	require.Equal(t, calls, oldStream.closeSendCalls, "all opened streams must be closed")
	if calls == 1 {
		for _, call := range ingesterClient.GetMockedCallsByMethod("QuerySample") {
			ctx := call.Arguments.Get(0).(context.Context)
			md, _ := metadata.FromOutgoingContext(ctx)
			require.Empty(t, md.Get(util.SampleHashVersionHeader), "nonmatching tenant must not negotiate V2")
		}
	}
	ingesterClient.AssertExpectations(t)
	store.AssertExpectations(t)
}

func (s *identityTestServer) QuerySample(_ *logproto.SampleQueryRequest, stream logproto.Querier_QuerySampleServer) error {
	ctx := stream.Context()
	if s.negotiate {
		var err error
		ctx, err = util.AcceptSampleHashVersion(ctx, stream.SendHeader)
		if err != nil {
			return err
		}
	}
	hasher := util.NewSampleHasher(ctx)
	return stream.Send(&logproto.SampleQueryResponse{Series: []logproto.Series{{Labels: `{job="test"}`, StreamHash: 1, Samples: []logproto.Sample{{Timestamp: 1, Value: 1, Hash: hasher.Hash(`{job="test"}`, []byte("line"))}}}}})
}

func TestSampleHashTransportCompatibility(t *testing.T) {
	for _, modern := range []bool{false, true} {
		name := "old-server"
		if modern {
			name = "new-server"
		}
		t.Run(name, func(t *testing.T) {
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer()
			logproto.RegisterQuerierServer(server, &identityTestServer{negotiate: modern})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(func() { server.Stop(); _ = listener.Close() })
			conn, err := grpc.NewClient("passthrough:///sample-hash-test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			client := logproto.NewQuerierClient(conn)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, version := range []uint8{util.SampleHashLegacy, util.SampleHashV2} {
				queryCtx := util.WithSampleHashVersion(ctx, version)
				stream, err := querySampleWithHash(queryCtx, client, &logproto.SampleQueryRequest{})
				if version == util.SampleHashV2 && !modern {
					require.ErrorIs(t, err, util.ErrSampleHashVersionUnsupported)
					// Retry the same old server using its original wire identity.
					queryCtx = util.WithSampleHashVersion(queryCtx, util.SampleHashLegacy)
					stream, err = querySampleWithHash(queryCtx, client, &logproto.SampleQueryRequest{})
				}
				require.NoError(t, err)
				response, err := stream.Recv()
				require.NoError(t, err)
				hasher := util.NewSampleHasher(queryCtx)
				require.Equal(t, hasher.Hash(`{job="test"}`, []byte("line")), response.Series[0].Samples[0].Hash)
				_, err = stream.Recv()
				require.ErrorIs(t, err, io.EOF)
				require.NoError(t, stream.CloseSend())
				require.NoError(t, stream.CloseSend())
			}
		})
	}
}
