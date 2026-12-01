package distributor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/coder/quartz"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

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

	expectedCheckLimitsAndShardRequest *proto.CheckLimitsAndShardRequest
	checkLimitsAndShardResponse        *proto.CheckLimitsAndShardResponse
	checkLimitsAndShardResponseErr     error
}

// Implements the ingestLimitsFrontendClient interface.
func (c *mockIngestLimitsFrontendClient) CheckLimitsAndShard(_ context.Context, r *proto.CheckLimitsAndShardRequest) (*proto.CheckLimitsAndShardResponse, error) {
	c.calls.Add(1)
	if c.expectedCheckLimitsAndShardRequest != nil {
		require.Equal(c.t, c.expectedCheckLimitsAndShardRequest, r)
	}
	if c.checkLimitsAndShardResponseErr != nil {
		return nil, c.checkLimitsAndShardResponseErr
	}
	return c.checkLimitsAndShardResponse, nil
}

// Implements the ingestLimitsFrontendClient interface.
func (c *mockIngestLimitsFrontendClient) ExceedsLimits(_ context.Context, r *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error) {
	c.calls.Add(1)
	if c.expectedExceedsLimitsRequest != nil {
		require.Equal(c.t, c.expectedExceedsLimitsRequest, r)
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
			l := newIngestLimits(&mockClient, prometheus.NewRegistry())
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
			l := newIngestLimits(&mockClient, prometheus.NewRegistry())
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
		t: t,
		exceedsLimitsResponse: &proto.ExceedsLimitsResponse{
			Results: []*proto.ExceedsLimitsResult{{
				StreamHash: 2,
				Reason:     uint32(limits.ReasonMaxStreams),
			}},
		},
	}
	l := newIngestLimits(client, prometheus.NewRegistry())
	l.batchWindow = 50 * time.Millisecond

	var (
		wg       sync.WaitGroup
		accepted [2][]KeyedStream
		rejected [2][]KeyedStream
		errs     [2]error
		inputs   = [2][]KeyedStream{
			{{HashKeyNoShard: 1}},
			{{HashKeyNoShard: 2}, {HashKeyNoShard: 3}},
		}
	)
	for i := range inputs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accepted[i], rejected[i], errs[i] = l.EnforceLimits(context.Background(), "tenant", inputs[i])
		}()
	}
	wg.Wait()

	// Both calls are sent as one request.
	require.Equal(t, uint64(1), client.calls.Load())
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	// The first call is unaffected by the rejection of a stream from the second.
	require.Equal(t, inputs[0], accepted[0])
	require.Empty(t, rejected[0])
	require.Equal(t, []KeyedStream{{HashKeyNoShard: 3}}, accepted[1])
	require.Equal(t, []KeyedStream{{HashKeyNoShard: 2}}, rejected[1])
}

func TestNewBatchedExceedsLimitsRequest_DeduplicatesHashes(t *testing.T) {
	calls := []*enforceLimitsCall{
		{streams: []KeyedStream{{HashKeyNoShard: 1, Stream: *logproto.FromStream(logproto.Stream{Entries: []logproto.Entry{{Line: "abc"}}})}}},
		{streams: []KeyedStream{
			{HashKeyNoShard: 1, Stream: *logproto.FromStream(logproto.Stream{Entries: []logproto.Entry{{Line: "abcd"}}})},
			{HashKeyNoShard: 2},
		}},
	}
	actual, err := newBatchedExceedsLimitsRequest("tenant", calls)
	require.NoError(t, err)
	require.Len(t, actual.Streams, 2)
	require.Equal(t, uint64(1), actual.Streams[0].StreamHash)
	require.Equal(t, uint64(7), actual.Streams[0].TotalSize)
	require.Equal(t, uint64(2), actual.Streams[1].StreamHash)
}
