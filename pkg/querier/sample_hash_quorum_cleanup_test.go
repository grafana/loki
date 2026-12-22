package querier

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type quorumHeaderClient struct {
	*querierClientMock
	calls           atomic.Int32
	allStarted      chan struct{}
	blockedCanceled chan struct{}
	mu              sync.Mutex
	streams         []*quorumHeaderStream
}

func (c *quorumHeaderClient) QuerySample(ctx context.Context, _ *logproto.SampleQueryRequest, _ ...grpc.CallOption) (logproto.Querier_QuerySampleClient, error) {
	id := c.calls.Add(1) - 1
	stream := &quorumHeaderStream{ctx: ctx, block: id == 0, allStarted: c.allStarted, blockedCanceled: c.blockedCanceled}
	c.mu.Lock()
	c.streams = append(c.streams, stream)
	c.mu.Unlock()
	if id == 2 {
		close(c.allStarted)
	}
	return stream, nil
}

type quorumHeaderStream struct {
	logproto.Querier_QuerySampleClient
	ctx                         context.Context
	block, sent                 bool
	allStarted, blockedCanceled chan struct{}
	closes                      atomic.Int32
}

func (s *quorumHeaderStream) Header() (metadata.MD, error) {
	select {
	case <-s.allStarted:
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	if s.block {
		<-s.ctx.Done()
		close(s.blockedCanceled)
		return nil, s.ctx.Err()
	}
	return metadata.Pairs(util.SampleHashVersionHeader, "2"), nil
}
func (s *quorumHeaderStream) Context() context.Context { return s.ctx }
func (s *quorumHeaderStream) CloseSend() error         { s.closes.Add(1); return nil }
func (s *quorumHeaderStream) Recv() (*logproto.SampleQueryResponse, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return &logproto.SampleQueryResponse{Series: []logproto.Series{{Labels: `{job="quorum"}`, StreamHash: 1, Samples: []logproto.Sample{{Timestamp: 1, Value: 1, Hash: 2}}}}}, nil
}

// Exercise actual IngesterQuerier fan-out, Header negotiation, quorum selection,
// client iterators and close wrappers. A slow unselected attempt must terminate
// while selected streams are still alive and usable by the caller.
func TestSampleHashQuorumCancelsPendingHeaderPreservesSelectedStreams(t *testing.T) {
	client := &quorumHeaderClient{querierClientMock: newQuerierClientMock(), allStarted: make(chan struct{}), blockedCanceled: make(chan struct{})}
	readRing := newReadRingMock([]ring.InstanceDesc{mockInstanceDesc("one", ring.ACTIVE), mockInstanceDesc("two", ring.ACTIVE), mockInstanceDesc("three", ring.ACTIVE)}, 1)
	q, err := newIngesterQuerier(mockQuerierConfig(), mockIngesterClientConfig(), readRing, nil, func(string) int { return 0 }, newIngesterClientMockFactory(client), constants.Loki, log.NewNopLogger())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	its, err := q.SelectSample(util.WithSampleHashVersion(ctx, util.SampleHashV2), logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Order: logproto.SAMPLE_ORDER_BY_TIMESTAMP}})
	require.NoError(t, err)
	require.Len(t, its, 2)
	defer func() {
		for _, it := range its {
			_ = it.Close()
		}
	}()
	select {
	case <-client.blockedCanceled:
	case <-time.After(time.Second):
		t.Fatal("unselected Header remained active after quorum")
	}
	for _, it := range its {
		require.True(t, it.Next(), "selected stream canceled with quorum attempt")
		require.NoError(t, it.Err())
		require.Equal(t, float64(1), it.At().Value)
		require.False(t, it.Next())
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
		require.NoError(t, it.Close())
	}
	client.mu.Lock()
	streams := append([]*quorumHeaderStream(nil), client.streams...)
	client.mu.Unlock()
	require.Len(t, streams, 3)
	require.Eventually(t, func() bool {
		for _, stream := range streams {
			if stream.ctx.Err() == nil || stream.closes.Load() != 1 {
				return false
			}
		}
		return true
	}, time.Second, time.Millisecond)
}
