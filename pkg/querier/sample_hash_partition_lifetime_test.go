package querier

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/validation"
)

type partitionLifetimeClient struct {
	*querierClientMock
	mu      sync.Mutex
	streams []*partitionLifetimeStream
	release chan struct{}
	series  *logproto.Series
	// header optionally gates negotiation to exercise cross-partition failure.
	header func(context.Context, int, uint8) (metadata.MD, error)
}

func (c *partitionLifetimeClient) QuerySample(ctx context.Context, _ *logproto.SampleQueryRequest, _ ...grpc.CallOption) (logproto.Querier_QuerySampleClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &partitionLifetimeStream{ctx: ctx, id: len(c.streams), owner: c, receiving: make(chan struct{})}
	c.streams = append(c.streams, s)
	return s, nil
}
func (c *partitionLifetimeClient) snapshot() []*partitionLifetimeStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*partitionLifetimeStream(nil), c.streams...)
}

type partitionLifetimeStream struct {
	logproto.Querier_QuerySampleClient
	ctx       context.Context
	id        int
	owner     *partitionLifetimeClient
	closes    atomic.Int32
	receiving chan struct{}
	sent      bool
}

func (s *partitionLifetimeStream) Header() (metadata.MD, error) {
	if s.owner.header != nil {
		return s.owner.header(s.ctx, s.id, util.SampleHashVersionFromContext(s.ctx))
	}
	return metadata.Pairs(util.SampleHashVersionHeader, "2"), nil
}
func (s *partitionLifetimeStream) Context() context.Context { return s.ctx }
func (s *partitionLifetimeStream) CloseSend() error         { s.closes.Add(1); return nil }
func (s *partitionLifetimeStream) Recv() (*logproto.SampleQueryResponse, error) {
	if s.sent {
		return nil, io.EOF
	}
	close(s.receiving)
	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-s.owner.release:
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	s.sent = true
	if s.owner.series != nil {
		return &logproto.SampleQueryResponse{Series: []logproto.Series{*s.owner.series}}, nil
	}
	return &logproto.SampleQueryResponse{Series: []logproto.Series{{Labels: `{job="lifetime"}`, StreamHash: 1, Samples: []logproto.Sample{{Timestamp: 1, Value: 1, Hash: 2}}}}}, nil
}

func newPartitionLifetimeQuerier(t *testing.T, n int, c *partitionLifetimeClient) *IngesterQuerier {
	t.Helper()
	var instances []ring.InstanceDesc
	for i := 0; i < n; i++ {
		instances = append(instances, mockInstanceDescWithZone(fmt.Sprint(i), ring.ACTIVE, "a"))
	}
	r := newReadRingMock(instances, 0)
	q, err := newTestPartitionIngesterQuerier(newIngesterClientMockFactory(c), r, newPartitionInstanceRingMock(r, instances, n, 1), 0)
	require.NoError(t, err)
	q.querierConfig.QueryPartitionIngesters = true
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, services.StopAndAwaitTerminated(ctx, q.pool))
	})
	return q
}
func partitionLifetimeContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), "test"), 5*time.Second)
	t.Cleanup(cancel)
	return NewPartitionContext(util.WithSampleHashVersion(ctx, util.SampleHashV2)), cancel
}
func partitionLifetimeParams(order logproto.SampleOrder) logql.SelectSampleParams {
	return logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Order: order}}
}

func TestSampleHashPartitionStreamsSurviveSetup(t *testing.T) {
	for _, n := range []int{1, 3} {
		for _, order := range []logproto.SampleOrder{logproto.SAMPLE_ORDER_BY_TIMESTAMP, logproto.SAMPLE_ORDER_BY_STREAM} {
			t.Run(fmt.Sprintf("partitions=%d/order=%v", n, order), func(t *testing.T) {
				client := &partitionLifetimeClient{querierClientMock: newQuerierClientMock(), release: make(chan struct{})}
				q := newPartitionLifetimeQuerier(t, n, client)
				ctx, _ := partitionLifetimeContext(t)
				its, err := q.SelectSample(ctx, partitionLifetimeParams(order))
				require.NoError(t, err)
				require.Len(t, its, n)
				t.Cleanup(func() {
					for _, it := range its {
						_ = it.Close()
					}
				})
				streams := client.snapshot()
				require.Len(t, streams, n)
				for _, s := range streams {
					require.NoError(t, s.ctx.Err(), "RPC must outlive successful partition setup")
				}
				// Early closing one selected stream must not cancel another partition.
				require.NoError(t, its[0].Close())
				require.NoError(t, its[0].Close())
				live := 0
				for _, s := range streams {
					if s.ctx.Err() == nil {
						live++
					}
				}
				require.Equal(t, n-1, live)
				close(client.release)
				for _, it := range its[1:] {
					require.True(t, it.Next())
					require.EqualValues(t, 1, it.At().Value)
					require.False(t, it.Next())
					require.NoError(t, it.Err())
					require.NoError(t, it.Close())
				}
				for _, s := range streams {
					require.ErrorIs(t, s.ctx.Err(), context.Canceled)
					require.EqualValues(t, 1, s.closes.Load())
				}
				require.NoError(t, ctx.Err(), "iterator cleanup must not cancel the caller")
			})
		}
	}
}

func TestSampleHashPartitionFailedNegotiationClosesOtherStreams(t *testing.T) {
	for _, failure := range []string{"old-server", "header-error"} {
		t.Run(failure, func(t *testing.T) {
			gate := make(chan struct{})
			client := &partitionLifetimeClient{querierClientMock: newQuerierClientMock(), release: make(chan struct{})}
			headerErr := fmt.Errorf("header transport failed")
			client.header = func(ctx context.Context, id int, _ uint8) (metadata.MD, error) {
				if id != 0 {
					return metadata.Pairs(util.SampleHashVersionHeader, "2"), nil
				}
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if failure == "header-error" {
					return nil, headerErr
				}
				return nil, nil
			}
			q := newPartitionLifetimeQuerier(t, 3, client)
			ctx, _ := partitionLifetimeContext(t)
			result := make(chan error, 1)
			go func() {
				its, err := q.SelectSample(ctx, partitionLifetimeParams(logproto.SAMPLE_ORDER_BY_TIMESTAMP))
				for _, it := range its {
					_ = it.Close()
				}
				result <- err
			}()
			// Let two partitions return successful streams before rejecting the third.
			p := ExtractPartitionContext(ctx)
			require.Eventually(t, func() bool { p.mtx.Lock(); defer p.mtx.Unlock(); return len(p.ingestersUsed) == 2 }, time.Second, time.Millisecond)
			close(gate)
			select {
			case err := <-result:
				if failure == "old-server" {
					require.ErrorIs(t, err, util.ErrSampleHashVersionUnsupported)
				} else {
					require.ErrorIs(t, err, headerErr)
				}
			case <-time.After(time.Second):
				t.Fatal("failure did not cancel the partition fan-out")
			}
			require.Eventually(t, func() bool {
				streams := client.snapshot()
				if len(streams) != 3 {
					return false
				}
				for _, s := range streams {
					if s.ctx.Err() == nil || s.closes.Load() != 1 {
						return false
					}
				}
				return true
			}, time.Second, time.Millisecond, "all opened streams, including successful peer partitions, must close")
			require.NoError(t, ctx.Err(), "negotiation failure must permit caller-owned fallback")
		})
	}
}

func TestSampleHashPartitionParentCancellation(t *testing.T) {
	for _, phase := range []string{"header", "read"} {
		t.Run(phase, func(t *testing.T) {
			client := &partitionLifetimeClient{querierClientMock: newQuerierClientMock(), release: make(chan struct{})}
			if phase == "header" {
				client.header = func(ctx context.Context, _ int, _ uint8) (metadata.MD, error) { <-ctx.Done(); return nil, ctx.Err() }
			}
			q := newPartitionLifetimeQuerier(t, 3, client)
			ctx, cancel := partitionLifetimeContext(t)
			done := make(chan error, 1)
			if phase == "header" {
				go func() {
					its, err := q.SelectSample(ctx, partitionLifetimeParams(logproto.SAMPLE_ORDER_BY_TIMESTAMP))
					for _, it := range its {
						_ = it.Close()
					}
					done <- err
				}()
				require.Eventually(t, func() bool { return len(client.snapshot()) == 3 }, time.Second, time.Millisecond)
			} else {
				its, err := q.SelectSample(ctx, partitionLifetimeParams(logproto.SAMPLE_ORDER_BY_TIMESTAMP))
				require.NoError(t, err)
				t.Cleanup(func() {
					for _, it := range its {
						_ = it.Close()
					}
				})
				go func() {
					if its[0].Next() {
						done <- fmt.Errorf("unexpected sample before release")
						return
					}
					done <- its[0].Err()
				}()
				require.Eventually(t, func() bool {
					for _, s := range client.snapshot() {
						select {
						case <-s.receiving:
							return true
						default:
						}
					}
					return false
				}, time.Second, time.Millisecond)
			}
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("caller cancellation did not unblock stream")
			}
			require.Eventually(t, func() bool {
				for _, s := range client.snapshot() {
					if s.ctx.Err() == nil || s.closes.Load() != 1 {
						return false
					}
				}
				return true
			}, time.Second, time.Millisecond)
		})
	}
}

func TestSampleHashPartitionOldServerFallbackDeduplicates(t *testing.T) {
	now := time.Now()
	series := logproto.Series{Labels: `{job="test"}`, StreamHash: 1, Samples: []logproto.Sample{{Timestamp: now.UnixNano(), Value: 1, Hash: util.UniqueSampleHash(`{job="test"}`, []byte("line"))}}}
	gate := make(chan struct{})
	client := &partitionLifetimeClient{querierClientMock: newQuerierClientMock(), release: make(chan struct{}), series: &series}
	close(client.release)
	client.header = func(ctx context.Context, id int, _ uint8) (metadata.MD, error) {
		if id != 0 {
			return metadata.Pairs(util.SampleHashVersionHeader, "2"), nil
		}
		select {
		case <-gate:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	iq := newPartitionLifetimeQuerier(t, 3, client)
	store := newStoreMock()
	store.On("SelectSamples", mock.MatchedBy(func(ctx context.Context) bool { return util.SampleHashVersionFromContext(ctx) == util.SampleHashLegacy }), mock.Anything).Return(iter.NewSeriesIterator(series), nil).Once()
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	q, err := newQuerier(Config{EnableChunkV5: true, QueryIngestersWithin: 0}, mockIngesterClientConfig(), newIngesterClientMockFactory(client), mockReadRingWithOneActiveIngester(), &mockDeleteGettter{}, store, limits)
	require.NoError(t, err)
	unused := q.ingesterQuerier
	q.ingesterQuerier = iq
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, services.StopAndAwaitTerminated(ctx, unused.pool))
	})
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), "test"), 5*time.Second)
	defer cancel()
	selector := `count_over_time({job="test"}[1m])`
	params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Selector: selector, Start: now.Add(-time.Minute), End: now.Add(time.Second), Plan: testutil.MustPlan(selector)}}
	type outcome struct {
		it  iter.SampleIterator
		err error
	}
	done := make(chan outcome, 1)
	go func() { it, err := q.SelectSamples(ctx, params); done <- outcome{it, err} }()
	require.Eventually(t, func() bool {
		streams := client.snapshot()
		if len(streams) != 3 {
			return false
		}
		p := ExtractPartitionContext(streams[0].ctx)
		p.mtx.Lock()
		defer p.mtx.Unlock()
		return len(p.ingestersUsed) == 2
	}, time.Second, time.Millisecond)
	close(gate)
	var result outcome
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("fallback did not finish")
	}
	require.NoError(t, result.err)
	t.Cleanup(func() { _ = result.it.Close() })
	count := 0
	for result.it.Next() {
		count++
		require.Equal(t, series.Samples[0], result.it.At())
	}
	require.NoError(t, result.it.Err())
	require.NoError(t, result.it.Close())
	require.Equal(t, 1, count, "fallback must deduplicate all three live partitions and stored data")
	streams := client.snapshot()
	require.Len(t, streams, 6)
	for _, s := range streams {
		if util.SampleHashVersionFromContext(s.ctx) == util.SampleHashV2 {
			require.Eventually(t, func() bool { return s.ctx.Err() != nil && s.closes.Load() == 1 }, time.Second, time.Millisecond)
		} else {
			require.Positive(t, s.closes.Load())
		}
	}
	require.NoError(t, ctx.Err())
	store.AssertExpectations(t)
}
