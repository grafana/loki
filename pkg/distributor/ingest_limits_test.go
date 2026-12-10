package distributor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/quartz"
	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/pkg/push"
	"github.com/grafana/loki/v3/pkg/limits"
	"github.com/grafana/loki/v3/pkg/limits/proto"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// mockIngestLimitsFrontendClient mocks the RPC calls for tests.
type mockIngestLimitsFrontendClient struct {
	t                            *testing.T
	calls                        atomic.Uint64
	expectedExceedsLimitsRequest *proto.ExceedsLimitsRequest
	exceedsLimitsResponse        *proto.ExceedsLimitsResponse
	exceedsLimitsResponseErr     error
	// lastExceedsLimitsRequest is the most recent request received.
	lastExceedsLimitsRequest atomic.Pointer[proto.ExceedsLimitsRequest]
	// requireOrgID fails requests whose context does not carry the org ID of
	// the tenant, as the real client does when it sends the org ID to the
	// limits service.
	requireOrgID bool
}

// Implements the ingestLimitsFrontendClient interface.
func (c *mockIngestLimitsFrontendClient) ExceedsLimits(ctx context.Context, r *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error) {
	c.calls.Add(1)
	if c.requireOrgID {
		orgID, err := user.ExtractOrgID(ctx)
		if err != nil {
			return nil, err
		}
		require.Equal(c.t, r.Tenant, orgID)
	}
	c.lastExceedsLimitsRequest.Store(r)
	if c.expectedExceedsLimitsRequest != nil {
		// The order of the streams is not significant.
		require.Equal(c.t, c.expectedExceedsLimitsRequest.Tenant, r.Tenant)
		require.ElementsMatch(c.t, c.expectedExceedsLimitsRequest.Streams, r.Streams)
	}
	if c.exceedsLimitsResponseErr != nil {
		return nil, c.exceedsLimitsResponseErr
	}
	return c.exceedsLimitsResponse, nil
}

func TestIngestLimits_EnforceLimits(t *testing.T) {
	clock := quartz.NewMock(t)
	clock.Set(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))

	tests := []struct {
		name             string
		tenant           string
		streams          []KeyedStream
		expectedRequest  *proto.ExceedsLimitsRequest
		response         *proto.ExceedsLimitsResponse
		responseErr      error
		expectedAccepted []KeyedStream
		expectedRejected []KeyedStream
		expectedErr      string
	}{{
		// This test also asserts that streams are returned unmodified.
		name:   "error should be returned if limits cannot be checked",
		tenant: "test",
		streams: []KeyedStream{{
			HashKey:        1000, // Should not be used.
			HashKeyNoShard: 1,
			Stream: *logproto.FromStream(logproto.Stream{
				Labels: "foo",
				Entries: []logproto.Entry{{
					Timestamp: clock.Now(),
					Line:      "bar",
					StructuredMetadata: []logproto.LabelAdapter{{
						Name:  "baz",
						Value: "qux",
					}},
				}},
			}),
		}, {
			HashKey:        2000, // Should not be used.
			HashKeyNoShard: 2,
			Stream: *logproto.FromStream(logproto.Stream{
				Labels: "bar",
				Entries: []logproto.Entry{{
					Timestamp: clock.Now(),
					Line:      "baz",
					StructuredMetadata: []logproto.LabelAdapter{{
						Name:  "qux",
						Value: "corge",
					}},
				}},
			}),
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
				TotalSize:  9,
			}, {
				StreamHash: 2,
				TotalSize:  11,
			}},
		},
		responseErr: errors.New("failed to check limits"),
		expectedErr: "failed to check limits",
		expectedAccepted: []KeyedStream{{
			HashKey:        1000,
			HashKeyNoShard: 1,
			Stream: *logproto.FromStream(logproto.Stream{
				Labels: "foo",
				Entries: []logproto.Entry{{
					Timestamp: clock.Now(),
					Line:      "bar",
					StructuredMetadata: []logproto.LabelAdapter{{
						Name:  "baz",
						Value: "qux",
					}},
				}},
			}),
		}, {
			HashKey:        2000,
			HashKeyNoShard: 2,
			Stream: *logproto.FromStream(logproto.Stream{
				Labels: "bar",
				Entries: []logproto.Entry{{
					Timestamp: clock.Now(),
					Line:      "baz",
					StructuredMetadata: []logproto.LabelAdapter{{
						Name:  "qux",
						Value: "corge",
					}},
				}},
			}),
		}},
		expectedRejected: []KeyedStream{},
	}, {
		name:   "exceeds limits",
		tenant: "test",
		streams: []KeyedStream{{
			HashKey:        1000, // Should not be used.
			HashKeyNoShard: 1,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 1,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
		expectedAccepted: []KeyedStream{},
		expectedRejected: []KeyedStream{{
			HashKey:        1000,
			HashKeyNoShard: 1,
		}},
	}, {
		name:   "one of two streams exceeds limits",
		tenant: "test",
		streams: []KeyedStream{{
			HashKey:        1000, // Should not be used.
			HashKeyNoShard: 1,
		}, {
			HashKey:        2000, // Should not be used.
			HashKeyNoShard: 2,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}, {
				StreamHash: 2,
			}},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 1,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
		expectedAccepted: []KeyedStream{{
			HashKey:        2000, // Should not be used.
			HashKeyNoShard: 2,
		}},
		expectedRejected: []KeyedStream{{
			HashKey:        1000,
			HashKeyNoShard: 1,
		}},
	}, {
		// Only the stream limit rejects a stream. A result with any other
		// reason, including one this distributor does not know, accepts it.
		name:   "only the stream limit rejects a stream",
		tenant: "test",
		streams: []KeyedStream{
			{HashKey: 1000, HashKeyNoShard: 1},
			{HashKey: 2000, HashKeyNoShard: 2},
			{HashKey: 3000, HashKeyNoShard: 3},
			{HashKey: 4000, HashKeyNoShard: 4},
		},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{
				{StreamHash: 1},
				{StreamHash: 2},
				{StreamHash: 3},
				{StreamHash: 4},
			},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{
				{StreamHash: 1, Reason: uint32(limits.ReasonUnknown)},
				{StreamHash: 2, Reason: 3},
				{StreamHash: 3, Reason: 99},
				{StreamHash: 4, Reason: uint32(limits.ReasonMaxStreams)},
			},
		},
		expectedAccepted: []KeyedStream{
			{HashKey: 1000, HashKeyNoShard: 1},
			{HashKey: 2000, HashKeyNoShard: 2},
			{HashKey: 3000, HashKeyNoShard: 3},
		},
		expectedRejected: []KeyedStream{
			{HashKey: 4000, HashKeyNoShard: 4},
		},
	}, {
		name:   "does not exceed limits",
		tenant: "test",
		streams: []KeyedStream{{
			HashKey:        1000, // Should not be used.
			HashKeyNoShard: 1,
		}, {
			HashKey:        2000, // Should not be used.
			HashKeyNoShard: 2,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}, {
				StreamHash: 2,
			}},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{},
		},
		expectedAccepted: []KeyedStream{{
			HashKey:        1000, // Should not be used.
			HashKeyNoShard: 1,
		}, {
			HashKey:        2000, // Should not be used.
			HashKeyNoShard: 2,
		}},
		expectedRejected: []KeyedStream{},
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockClient := mockIngestLimitsFrontendClient{
				t:                            t,
				expectedExceedsLimitsRequest: test.expectedRequest,
				exceedsLimitsResponse:        test.response,
				exceedsLimitsResponseErr:     test.responseErr,
			}
			l := newIngestLimits(&mockClient, false, 0, 0, prometheus.NewRegistry())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			accepted, rejected, err := l.EnforceLimits(ctx, test.tenant, test.streams)
			if test.expectedErr != "" {
				require.EqualError(t, err, test.expectedErr)
				// The streams should be returned unmodified in accepted when there's an error.
				require.Equal(t, test.expectedAccepted, accepted)
				require.Equal(t, test.expectedRejected, rejected)
			} else {
				require.Nil(t, err)
				require.Equal(t, test.expectedAccepted, accepted)
				require.Equal(t, test.expectedRejected, rejected)
			}
		})
	}
}

func TestIngestLimits_ExceedsLimits(t *testing.T) {
	tests := []struct {
		name            string
		tenant          string
		streams         []KeyedStream
		expectedRequest *proto.ExceedsLimitsRequest
		response        *proto.ExceedsLimitsResponse
		responseErr     error
		expectedResult  []*proto.ExceedsLimitsResult
		expectedErr     string
	}{{
		name:   "error should be returned if limits cannot be checked",
		tenant: "test",
		streams: []KeyedStream{{
			HashKeyNoShard: 1,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}},
		},
		responseErr: errors.New("failed to check limits"),
		expectedErr: "failed to check limits",
	}, {
		name:   "exceeds limits",
		tenant: "test",
		streams: []KeyedStream{{
			HashKeyNoShard: 1,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 1,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
		expectedResult: []*proto.ExceedsLimitsResult{{
			StreamHash: 1,
			Reason:     uint32(limits.ReasonMaxStreams),
		}},
	}, {
		name:   "does not exceed limits",
		tenant: "test",
		streams: []KeyedStream{{
			HashKeyNoShard: 1,
		}},
		expectedRequest: &proto.ExceedsLimitsRequest{
			Tenant: "test",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 1,
			}},
		},
		response: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{},
		},
		expectedResult: []*proto.ExceedsLimitsResult{},
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockClient := mockIngestLimitsFrontendClient{
				t:                            t,
				expectedExceedsLimitsRequest: test.expectedRequest,
				exceedsLimitsResponse:        test.response,
				exceedsLimitsResponseErr:     test.responseErr,
			}
			l := newIngestLimits(&mockClient, false, 0, 0, prometheus.NewRegistry())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			res, err := l.ExceedsLimits(ctx, test.tenant, test.streams)
			if test.expectedErr != "" {
				require.EqualError(t, err, test.expectedErr)
				require.Nil(t, res)
			} else {
				require.Nil(t, err)
				require.Equal(t, test.expectedResult, res)
			}
		})
	}
}

func TestIngestLimits_EnforceLimits_Batching(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{
		t:            t,
		requireOrgID: true,
		exceedsLimitsResponse: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 2,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
	}
	l := newIngestLimits(client, true, 50*time.Millisecond, time.Second, prometheus.NewRegistry())
	stream := func(hash uint64) KeyedStream {
		return KeyedStream{HashKeyNoShard: hash}
	}
	type result struct {
		accepted, rejected []KeyedStream
		err                error
	}
	results := make([]result, 3)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, r, err := l.EnforceLimits(context.Background(), "test", []KeyedStream{stream(uint64(i + 1))})
			results[i] = result{a, r, err}
		}()
	}
	wg.Wait()
	// All callers should share one request.
	require.Equal(t, uint64(1), client.calls.Load())
	require.Empty(t, l.batches)
	for i, actual := range results {
		require.NoError(t, actual.err)
		if i == 1 {
			require.Empty(t, actual.accepted)
			require.Equal(t, []KeyedStream{stream(2)}, actual.rejected)
		} else {
			require.Equal(t, []KeyedStream{stream(uint64(i + 1))}, actual.accepted)
			require.Empty(t, actual.rejected)
		}
	}
}

func TestIngestLimits_ExceedsLimits_BatchingOnlyReturnsOwnResults(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{
		t:            t,
		requireOrgID: true,
		exceedsLimitsResponse: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{
				{StreamHash: 1, Reason: uint32(limits.ReasonMaxStreams)},
				{StreamHash: 2, Reason: uint32(limits.ReasonMaxStreams)},
				{StreamHash: 3, Reason: uint32(limits.ReasonMaxStreams)},
			},
		},
	}
	l := newIngestLimits(client, true, 50*time.Millisecond, time.Second, prometheus.NewRegistry())
	results := make([][]*proto.ExceedsLimitsResult, 3)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := l.ExceedsLimits(context.Background(), "test", []KeyedStream{{HashKeyNoShard: uint64(i + 1)}})
			require.NoError(t, err)
			results[i] = res
		}()
	}
	wg.Wait()
	// All callers shared one request, but each only gets its own result.
	require.Equal(t, uint64(1), client.calls.Load())
	for i, actual := range results {
		require.Len(t, actual, 1)
		require.Equal(t, uint64(i+1), actual[0].StreamHash)
	}
}

func TestIngestLimits_EnforceLimits_BatchingCanceled(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, time.Hour, time.Second, prometheus.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := l.EnforceLimits(ctx, "test", []KeyedStream{{HashKeyNoShard: 1}})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, client.calls.Load())
	require.Empty(t, l.batches)
}

func TestIngestLimits_BatchTimerStoppedWhenAbandoned(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, time.Hour, time.Second, prometheus.NewRegistry())
	b := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 1}})
	l.batchCallerCanceled(b)
	require.Empty(t, l.batches)
	// The timer was stopped by the last caller, so stopping it again reports
	// that there was nothing to stop, and doBatch never runs.
	require.False(t, b.timer.Stop())
	select {
	case <-b.done:
		require.Fail(t, "done should not be closed, doBatch did not run")
	default:
	}
}

func TestIngestLimits_DoBatchAbandonedAfterTimerFired(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, time.Hour, time.Second, prometheus.NewRegistry())
	b := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 1}})
	l.batchCallerCanceled(b)
	// If the timer fired just before Stop, doBatch runs anyway. It must find
	// the batch closed and exit without sending a request.
	l.doBatch(b)
	<-b.done
	require.ErrorIs(t, b.err, context.Canceled)
	require.Zero(t, client.calls.Load())
	require.Empty(t, l.batches)
}

func TestIngestLimits_EnforceLimits_BatchingFirstCallerCanceled(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, 100*time.Millisecond, time.Second, prometheus.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, _, err := l.EnforceLimits(ctx, "test", []KeyedStream{{HashKeyNoShard: 1}})
		firstErr <- err
	}()
	// Wait for the first caller to open the batch.
	require.Eventually(t, func() bool {
		l.batchesMtx.Lock()
		defer l.batchesMtx.Unlock()
		return len(l.batches) == 1
	}, time.Second, time.Millisecond)
	secondErr := make(chan error, 1)
	go func() {
		_, _, err := l.EnforceLimits(context.Background(), "test", []KeyedStream{{HashKeyNoShard: 2}})
		secondErr <- err
	}()
	require.Eventually(t, func() bool {
		l.batchesMtx.Lock()
		defer l.batchesMtx.Unlock()
		for _, b := range l.batches {
			return b.callers == 2
		}
		return false
	}, time.Second, time.Millisecond)
	cancel()
	// The first caller returns immediately, the second still gets its result.
	require.ErrorIs(t, <-firstErr, context.Canceled)
	require.NoError(t, <-secondErr)
	require.Equal(t, uint64(1), client.calls.Load())
}

func TestIngestLimits_EnforceLimits_BatchingDeduplicates(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{
		t:            t,
		requireOrgID: true,
		exceedsLimitsResponse: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 1,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
	}
	l := newIngestLimits(client, true, 50*time.Millisecond, time.Second, prometheus.NewRegistry())
	// Each stream has one 10 byte entry.
	stream := func(hash uint64) KeyedStream {
		return KeyedStream{
			HashKeyNoShard: hash,
			Stream: logproto.InternalStreamAdapter{
				ResourceLogs: []logproto.ResourceLogs{{
					ScopeLogs: []logproto.ScopeLogs{{
						Entries: []push.Entry{{Line: "0123456789"}},
					}},
				}},
			},
		}
	}
	var (
		wg                              sync.WaitGroup
		acceptedA, rejectedA, acceptedB []KeyedStream
		rejectedB                       []KeyedStream
		errA, errB                      error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		acceptedA, rejectedA, errA = l.EnforceLimits(context.Background(), "test", []KeyedStream{stream(3), stream(1)})
	}()
	go func() {
		defer wg.Done()
		acceptedB, rejectedB, errB = l.EnforceLimits(context.Background(), "test", []KeyedStream{stream(1), stream(2)})
	}()
	wg.Wait()
	// Both callers must be in the same batch for the test to be meaningful.
	require.Equal(t, uint64(1), client.calls.Load())
	// Streams are sent once, however many callers sent them. Stream 1 is sent
	// by both callers, so its sizes are added together. The order depends on
	// which caller arrived first.
	req := client.lastExceedsLimitsRequest.Load()
	require.Equal(t, "test", req.Tenant)
	require.ElementsMatch(t, []*proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 20},
		{StreamHash: 2, TotalSize: 10},
		{StreamHash: 3, TotalSize: 10},
	}, req.Streams)
	// Each caller gets only its own streams, in the order it sent them, and
	// both see stream 1 rejected.
	require.NoError(t, errA)
	require.Equal(t, []KeyedStream{stream(3)}, acceptedA)
	require.Equal(t, []KeyedStream{stream(1)}, rejectedA)
	require.NoError(t, errB)
	require.Equal(t, []KeyedStream{stream(2)}, acceptedB)
	require.Equal(t, []KeyedStream{stream(1)}, rejectedB)
}

func TestNewExceedsLimitsRequest_Deduplicates(t *testing.T) {
	actual, err := newExceedsLimitsRequest("test", []proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 10, IngestionPolicy: "a"},
		{StreamHash: 1, TotalSize: 10, IngestionPolicy: "b"}, // Same hash, so the same stream. The policy of the first is kept.
		{StreamHash: 1, TotalSize: 10, IngestionPolicy: "a"},
		{StreamHash: 2, TotalSize: 10, IngestionPolicy: "a"},
	})
	require.NoError(t, err)
	require.Equal(t, "test", actual.Tenant)
	require.Equal(t, []*proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 30, IngestionPolicy: "a"},
		{StreamHash: 2, TotalSize: 10, IngestionPolicy: "a"},
	}, actual.Streams)
}

func TestNewExceedsLimitsRequest_DoesNotModifyInput(t *testing.T) {
	streams := []proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 10},
		{StreamHash: 1, TotalSize: 10},
	}
	_, err := newExceedsLimitsRequest("test", streams)
	require.NoError(t, err)
	require.Equal(t, []proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 10},
		{StreamHash: 1, TotalSize: 10},
	}, streams)
}

func TestNewStreamMetadata(t *testing.T) {
	// Each stream has one 10 byte entry.
	stream := func(hash uint64, policy string) KeyedStream {
		return KeyedStream{
			HashKeyNoShard: hash,
			Policy:         policy,
			Stream: logproto.InternalStreamAdapter{
				ResourceLogs: []logproto.ResourceLogs{{
					ScopeLogs: []logproto.ScopeLogs{{
						Entries: []push.Entry{{Line: "0123456789"}},
					}},
				}},
			},
		}
	}
	actual := newStreamMetadata([]KeyedStream{stream(1, "a"), stream(1, "b"), stream(2, "a")})
	require.Equal(t, []proto.StreamMetadata{
		{StreamHash: 1, TotalSize: 10, IngestionPolicy: "a"},
		{StreamHash: 1, TotalSize: 10, IngestionPolicy: "b"},
		{StreamHash: 2, TotalSize: 10, IngestionPolicy: "a"},
	}, actual)
}

// mockIngestLimitsFrontendPoolClient is a pool client for an instance of a mockFrontend.
type mockIngestLimitsFrontendPoolClient struct {
	calls atomic.Int64
	wait  time.Duration
}

func (c *mockIngestLimitsFrontendPoolClient) ExceedsLimits(ctx context.Context, _ *proto.ExceedsLimitsRequest, _ ...grpc.CallOption) (*proto.ExceedsLimitsResponse, error) {
	c.calls.Inc()
	if c.wait > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.wait):
		}
	}
	return &proto.ExceedsLimitsResponse{}, nil
}

func (c *mockIngestLimitsFrontendPoolClient) Check(context.Context, *grpc_health_v1.HealthCheckRequest, ...grpc.CallOption) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

func (c *mockIngestLimitsFrontendPoolClient) List(context.Context, *grpc_health_v1.HealthListRequest, ...grpc.CallOption) (*grpc_health_v1.HealthListResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *mockIngestLimitsFrontendPoolClient) Watch(context.Context, *grpc_health_v1.HealthCheckRequest, ...grpc.CallOption) (grpc_health_v1.Health_WatchClient, error) {
	return nil, errors.New("not implemented")
}

func (c *mockIngestLimitsFrontendPoolClient) Close() error { return nil }

// newMockFrontendRingClient returns a ring client for a ring with one instance
// for each of the clients. The tests own the clients, so they can set how long
// each instance waits to respond and check which instances were called.
func newMockFrontendRingClient(clients []*mockIngestLimitsFrontendPoolClient, requestTimeout time.Duration, maxRetries int) *ingestLimitsFrontendRingClient {
	// Set up the fake ring.
	rs := ring.ReplicationSet{}
	byAddr := make(map[string]*mockIngestLimitsFrontendPoolClient)
	for i := range clients {
		addr := fmt.Sprintf("frontend-%d", i)
		rs.Instances = append(rs.Instances, ring.InstanceDesc{Addr: addr})
		byAddr[addr] = clients[i]
	}
	fakeRing := fakeRing{replicationSet: rs}
	// Set up a fake gRPC client pool containing all the fake clients.
	pool := ring_client.NewPool(
		"mock-ingest-limits-frontend",
		ring_client.PoolConfig{},
		nil,
		ring_client.PoolAddrFunc(func(addr string) (ring_client.PoolClient, error) {
			return byAddr[addr], nil
		}),
		prometheus.NewGauge(prometheus.GaugeOpts{Name: "mock-ingest-limits-frontend"}),
		log.NewNopLogger(),
	)
	return newIngestLimitsFrontendRingClient(&fakeRing, pool, false, 0, requestTimeout, maxRetries, log.NewNopLogger())
}

func TestIngestLimitsFrontendRingClient_TimeoutMaxRetries(t *testing.T) {
	t.Run("request timeout fails over to the next instance", func(t *testing.T) {
		clients := []*mockIngestLimitsFrontendPoolClient{{wait: time.Minute}, {wait: 0}}
		client := newMockFrontendRingClient(clients, time.Second, 1)
		// Do not random shuffle the clients.
		client.shuffle = func(int, func(i, j int)) {}
		_, err := client.ExceedsLimits(t.Context(), &proto.ExceedsLimitsRequest{
			Tenant: "foo",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 0x1,
			}},
		})
		require.NoError(t, err)
		// Both frontends were called as the first client timed out.
		require.Equal(t, int64(1), clients[0].calls.Load())
		require.Equal(t, int64(1), clients[1].calls.Load())
	})

	t.Run("zero means infinite retries", func(t *testing.T) {
		clients := []*mockIngestLimitsFrontendPoolClient{{wait: time.Second}, {wait: time.Second}, {wait: time.Second}, {wait: 0}}
		client := newMockFrontendRingClient(clients, 100*time.Millisecond, 0)
		client.shuffle = func(int, func(i, j int)) {}
		_, err := client.ExceedsLimits(t.Context(), &proto.ExceedsLimitsRequest{
			Tenant: "foo",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 0x1,
			}},
		})
		require.NoError(t, err)
		for _, c := range clients {
			require.Equal(t, int64(1), c.calls.Load())
		}
	})

	t.Run("stops after max retries", func(t *testing.T) {
		clients := []*mockIngestLimitsFrontendPoolClient{{wait: time.Minute}, {wait: time.Minute}, {wait: 0}}
		client := newMockFrontendRingClient(clients, 100*time.Millisecond, 1)
		client.shuffle = func(int, func(i, j int)) {}
		_, err := client.ExceedsLimits(t.Context(), &proto.ExceedsLimitsRequest{
			Tenant: "foo",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 0x1,
			}},
		})
		require.Error(t, err)
		require.Equal(t, int64(1), clients[0].calls.Load())
		require.Equal(t, int64(1), clients[1].calls.Load())
		require.Zero(t, clients[2].calls.Load())
	})

	t.Run("wraps around if exhausted all instances", func(t *testing.T) {
		clients := []*mockIngestLimitsFrontendPoolClient{{wait: time.Second}}
		client := newMockFrontendRingClient(clients, 100*time.Millisecond, 3)
		_, err := client.ExceedsLimits(t.Context(), &proto.ExceedsLimitsRequest{
			Tenant: "foo",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 0x1,
			}},
		})
		require.Error(t, err)
		require.Equal(t, int64(4), clients[0].calls.Load())
	})

	t.Run("canceled context returns err", func(t *testing.T) {
		clients := []*mockIngestLimitsFrontendPoolClient{{wait: time.Second}}
		client := newMockFrontendRingClient(clients, 100*time.Millisecond, 1)
		// Cancel the context before calling the client.
		canceledCtx, cancelFunc := context.WithCancel(t.Context())
		cancelFunc()
		_, err := client.ExceedsLimits(canceledCtx, &proto.ExceedsLimitsRequest{
			Tenant: "foo",
			Streams: []*proto.StreamMetadata{{
				StreamHash: 0x1,
			}},
		})
		require.EqualError(t, err, "context canceled")
		require.Equal(t, int64(0), clients[0].calls.Load())
	})
}
