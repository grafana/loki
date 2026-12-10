package distributor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/coder/quartz"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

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
	l := newIngestLimits(client, true, 10*time.Millisecond, time.Second, prometheus.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := l.EnforceLimits(ctx, "test", []KeyedStream{{HashKeyNoShard: 1}})
	require.ErrorIs(t, err, context.Canceled)
	// The batch is removed when the interval elapses, without being sent.
	require.Eventually(t, func() bool {
		l.batchesMtx.Lock()
		defer l.batchesMtx.Unlock()
		return len(l.batches) == 0
	}, time.Second, time.Millisecond)
	require.Zero(t, client.calls.Load())
}

func TestIngestLimits_BatchNotSentWhenAllCallersLeft(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, 10*time.Millisecond, time.Second, prometheus.NewRegistry())
	b := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 1}})
	l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 2}})
	l.batchCallerCanceled(b)
	l.batchCallerCanceled(b)
	<-b.done
	require.NoError(t, b.err)
	require.Zero(t, client.calls.Load())
	require.Empty(t, l.batches)
}

func TestIngestLimits_BatchSentWhenSomeCallersLeft(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, 50*time.Millisecond, time.Second, prometheus.NewRegistry())
	b := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 1}})
	l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 2}})
	l.batchCallerCanceled(b)
	<-b.done
	require.NoError(t, b.err)
	require.Equal(t, uint64(1), client.calls.Load())
}

func TestIngestLimits_NewBatchAfterSent(t *testing.T) {
	client := &mockIngestLimitsFrontendClient{t: t, requireOrgID: true, exceedsLimitsResponse: &proto.ExceedsLimitsResponse{}}
	l := newIngestLimits(client, true, 10*time.Millisecond, time.Second, prometheus.NewRegistry())
	b1 := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 1}})
	<-b1.done
	b2 := l.nextBatch("test", []proto.StreamMetadata{{StreamHash: 2}})
	require.NotSame(t, b1, b2)
	<-b2.done
	require.Equal(t, uint64(2), client.calls.Load())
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
