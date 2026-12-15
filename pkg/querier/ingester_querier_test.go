package querier

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/user"
	"go.uber.org/atomic"
	"google.golang.org/grpc/codes"
	grpc_metadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/dskit/ring"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

func TestIngesterQuerier_earlyExitOnQuorum(t *testing.T) {
	t.Parallel()

	ringIngesters := []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("2.2.2.2", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)}
	tests := map[string]struct {
		method string
		testFn func(*IngesterQuerier) error
		retVal interface{}
	}{
		"label": {
			method: "Label",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.Label(context.Background(), nil)
				return err
			},
			retVal: new(logproto.LabelResponse),
		},
		"series": {
			method: "Series",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.Series(context.Background(), nil)
				return err
			},
			retVal: new(logproto.SeriesResponse),
		},
		"tailers_count": {
			method: "TailersCount",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.TailersCount(context.Background())
				return err
			},
			retVal: new(logproto.TailersCountResponse),
		},
		"get_chunk_ids": {
			method: "GetChunkIDs",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.GetChunkIDs(context.Background(), model.Time(0), model.Time(0))
				return err
			},
			retVal: new(logproto.GetChunkIDsResponse),
		},
	}

	var cnt atomic.Int32

	for testName, testData := range tests {
		for _, retErr := range []bool{true, false} {
			if retErr {
				testName += " call should return early on breaching max errors"
			} else {
				testName += " call should return early on reaching quorum"
			}

			t.Run(testName, func(t *testing.T) {
				wg := sync.WaitGroup{}
				wait := make(chan struct{})
				cnt.Store(0)

				runFn := func(args mock.Arguments) {
					wg.Done()

					ctx := args[0].(context.Context)
					select {
					case <-ctx.Done():
						// ctx should be cancelled after the first two replicas return
						require.ErrorIs(t, ctx.Err(), context.Canceled)
					case <-wait:
						cnt.Add(1)
					case <-time.After(time.Second):
						t.Error("timed out waiting for ctx cancellation")
					}
				}

				ingesterClient := newQuerierClientMock()
				if retErr {
					ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New(testData.method+" failed")).Run(runFn)
				} else {
					ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(testData.retVal, nil).Run(runFn)
				}

				ingesterQuerier, err := newTestIngesterQuerier(newReadRingMock(ringIngesters, 1), ingesterClient)
				require.NoError(t, err)

				wg.Add(3)
				go func() {
					// wait for all 3 replicas to get called before returning response
					wg.Wait()

					// return response from 2 of the 3 replicas
					wait <- struct{}{}
					wait <- struct{}{}
				}()

				err = testData.testFn(ingesterQuerier)
				ingesterClient.AssertNumberOfCalls(t, testData.method, 3)
				require.Equal(t, int32(2), cnt.Load())
				if retErr {
					require.ErrorContains(t, err, testData.method+" failed")
				} else {
					require.NoError(t, err)
				}
			})
		}
	}

	tests = map[string]struct {
		method string
		testFn func(*IngesterQuerier) error
		retVal interface{}
	}{
		"select_logs": {
			method: "Query",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectLogs(context.Background(), logql.SelectLogParams{
					QueryRequest: new(logproto.QueryRequest),
				})
				return err
			},
			retVal: newQueryClientMock(),
		},
		"select_sample": {
			method: "QuerySample",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectSample(context.Background(), logql.SelectSampleParams{
					SampleQueryRequest: new(logproto.SampleQueryRequest),
				})
				return err
			},
			retVal: newQuerySampleClientMock(),
		},
		"tail": {
			method: "Tail",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.Tail(context.Background(), new(logproto.TailRequest))
				return err
			},
			retVal: &mockQuerierTailClient{},
		},
	}

	for testName, testData := range tests {
		for _, retErr := range []bool{true, false} {
			if retErr {
				testName += " call should not return early on breaching max errors"
			} else {
				testName += " call should not return early on reaching quorum"
			}

			t.Run(testName, func(t *testing.T) {
				cnt.Store(0)
				wg := sync.WaitGroup{}
				wait := make(chan struct{})

				runFn := func(args mock.Arguments) {
					wg.Done()
					ctx := args[0].(context.Context)

					select {
					case <-ctx.Done():
						// should not be cancelled by the tracker
						require.NoError(t, ctx.Err())
					case <-wait:
						cnt.Add(1)
					case <-time.After(time.Second):
					}
				}

				ingesterClient := newQuerierClientMock()
				if retErr {
					ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New(testData.method+" failed")).Run(runFn)
				} else {
					ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(testData.retVal, nil).Run(runFn)
				}
				ingesterQuerier, err := newTestIngesterQuerier(newReadRingMock(ringIngesters, 1), ingesterClient)
				require.NoError(t, err)

				wg.Add(3)
				go func() {
					// wait for all 3 replicas to get called before returning response
					wg.Wait()

					// return response from 2 out of the 3 replicas
					wait <- struct{}{}
					wait <- struct{}{}
				}()

				err = testData.testFn(ingesterQuerier)
				ingesterClient.AssertNumberOfCalls(t, testData.method, 3)
				require.Equal(t, int32(2), cnt.Load())
				if retErr {
					require.ErrorContains(t, err, testData.method+" failed")
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestIngesterQuerierFetchesResponsesFromPartitionIngesters(t *testing.T) {
	t.Parallel()
	ctx := user.InjectOrgID(context.Background(), "test-user")
	ctx, cancel := context.WithTimeout(ctx, time.Second*10)
	defer cancel()

	ingesters := []ring.InstanceDesc{
		mockInstanceDescWithZone("1.1.1.1", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("2.2.2.2", ring.ACTIVE, "B"),
		mockInstanceDescWithZone("3.3.3.3", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("4.4.4.4", ring.ACTIVE, "B"),
		mockInstanceDescWithZone("5.5.5.5", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("6.6.6.6", ring.ACTIVE, "B"),
	}

	tests := map[string]struct {
		method string
		testFn func(*IngesterQuerier) error
		retVal interface{}
		shards int
	}{
		"label": {
			method: "Label",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.Label(ctx, nil)
				return err
			},
			retVal: new(logproto.LabelResponse),
		},
		"series": {
			method: "Series",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.Series(ctx, nil)
				return err
			},
			retVal: new(logproto.SeriesResponse),
		},
		"get_chunk_ids": {
			method: "GetChunkIDs",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.GetChunkIDs(ctx, model.Time(0), model.Time(0))
				return err
			},
			retVal: new(logproto.GetChunkIDsResponse),
		},
		"select_logs": {
			method: "Query",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectLogs(ctx, logql.SelectLogParams{
					QueryRequest: new(logproto.QueryRequest),
				})
				return err
			},
			retVal: newQueryClientMock(),
		},
		"select_sample": {
			method: "QuerySample",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectSample(ctx, logql.SelectSampleParams{
					SampleQueryRequest: new(logproto.SampleQueryRequest),
				})
				return err
			},
			retVal: newQuerySampleClientMock(),
		},
		"select_logs_shuffle_sharded": {
			method: "Query",
			testFn: func(ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectLogs(ctx, logql.SelectLogParams{
					QueryRequest: new(logproto.QueryRequest),
				})
				return err
			},
			retVal: newQueryClientMock(),
			shards: 2, // Must be less than number of partitions
		},
	}

	for testName, testData := range tests {
		cnt := atomic.NewInt32(0)

		t.Run(testName, func(t *testing.T) {
			cnt.Store(0)
			runFn := func(args mock.Arguments) {
				ctx := args[0].(context.Context)

				select {
				case <-ctx.Done():
					// should not be cancelled by the tracker
					require.NoErrorf(t, ctx.Err(), "tracker should not cancel ctx: %v", context.Cause(ctx))
				default:
					cnt.Add(1)
				}
			}

			instanceRing := newReadRingMock(ingesters, 0)
			ingesterClient := newQuerierClientMock()
			ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(testData.retVal, nil).Run(runFn)

			partitions := 3
			ingestersPerPartition := len(ingesters) / partitions
			assert.Greaterf(t, ingestersPerPartition, 1, "must have more than one ingester per partition")

			ingesterQuerier, err := newTestPartitionIngesterQuerier(newIngesterClientMockFactory(ingesterClient), instanceRing, newPartitionInstanceRingMock(instanceRing, ingesters, partitions, ingestersPerPartition), testData.shards)
			require.NoError(t, err)

			ingesterQuerier.querierConfig.QueryPartitionIngesters = true

			err = testData.testFn(ingesterQuerier)
			require.NoError(t, err)

			if testData.shards == 0 {
				testData.shards = partitions
			}
			expectedCalls := min(testData.shards, partitions)
			// Wait for responses: We expect one request per queried partition because we have request minimization enabled & ingesters are in multiple zones.
			// If shuffle sharding is enabled, we expect one query per shard as we write to a subset of partitions.
			require.Eventually(t, func() bool { return cnt.Load() >= int32(expectedCalls) }, time.Millisecond*100, time.Millisecond*1, "expected all ingesters to respond")
			ingesterClient.AssertNumberOfCalls(t, testData.method, expectedCalls)
		})
	}
}

func TestIngesterQuerier_QueriesSameIngestersWithPartitionContext(t *testing.T) {
	t.Parallel()
	userCtx := user.InjectOrgID(context.Background(), "test-user")
	testCtx, cancel := context.WithTimeout(userCtx, time.Second*10)
	defer cancel()

	ingesters := []ring.InstanceDesc{
		mockInstanceDescWithZone("1.1.1.1", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("2.2.2.2", ring.ACTIVE, "B"),
		mockInstanceDescWithZone("3.3.3.3", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("4.4.4.4", ring.ACTIVE, "B"),
		mockInstanceDescWithZone("5.5.5.5", ring.ACTIVE, "A"),
		mockInstanceDescWithZone("6.6.6.6", ring.ACTIVE, "B"),
	}

	tests := map[string]struct {
		method string
		testFn func(context.Context, *IngesterQuerier) error
		retVal interface{}
		shards int
	}{
		"select_logs": {
			method: "Query",
			testFn: func(ctx context.Context, ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectLogs(ctx, logql.SelectLogParams{
					QueryRequest: new(logproto.QueryRequest),
				})
				return err
			},
			retVal: newQueryClientMock(),
		},
		"select_sample": {
			method: "QuerySample",
			testFn: func(ctx context.Context, ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectSample(ctx, logql.SelectSampleParams{
					SampleQueryRequest: new(logproto.SampleQueryRequest),
				})
				return err
			},
			retVal: newQuerySampleClientMock(),
		},
		"select_logs_shuffle_sharded": {
			method: "Query",
			testFn: func(ctx context.Context, ingesterQuerier *IngesterQuerier) error {
				_, err := ingesterQuerier.SelectLogs(ctx, logql.SelectLogParams{
					QueryRequest: new(logproto.QueryRequest),
				})
				return err
			},
			retVal: newQueryClientMock(),
			shards: 2, // Must be less than number of partitions
		},
	}

	for testName, testData := range tests {
		cnt := atomic.NewInt32(0)
		ctx := NewPartitionContext(testCtx)

		t.Run(testName, func(t *testing.T) {
			cnt.Store(0)
			runFn := func(args mock.Arguments) {
				ctx := args[0].(context.Context)

				select {
				case <-ctx.Done():
					// should not be cancelled by the tracker
					require.NoErrorf(t, ctx.Err(), "tracker should not cancel ctx: %v", context.Cause(ctx))
				default:
					cnt.Add(1)
				}
			}

			instanceRing := newReadRingMock(ingesters, 0)
			ingesterClient := newQuerierClientMock()
			ingesterClient.On(testData.method, mock.Anything, mock.Anything, mock.Anything).Return(testData.retVal, nil).Run(runFn)
			ingesterClient.On("GetChunkIDs", mock.Anything, mock.Anything, mock.Anything).Return(new(logproto.GetChunkIDsResponse), nil).Run(runFn)

			partitions := 3
			ingestersPerPartition := len(ingesters) / partitions
			assert.Greaterf(t, ingestersPerPartition, 1, "must have more than one ingester per partition")

			mockClientFactory := mockIngesterClientFactory{
				requestedClients: make(map[string]int),
			}

			ingesterQuerier, err := newTestPartitionIngesterQuerier(mockClientFactory.newIngesterClientMockFactory(ingesterClient), instanceRing, newPartitionInstanceRingMock(instanceRing, ingesters, partitions, ingestersPerPartition), testData.shards)
			require.NoError(t, err)

			ingesterQuerier.querierConfig.QueryPartitionIngesters = true

			err = testData.testFn(ctx, ingesterQuerier)
			require.NoError(t, err)

			if testData.shards == 0 {
				testData.shards = partitions
			}
			expectedCalls := min(testData.shards, partitions)
			expectedIngesterCalls := expectedCalls
			// Wait for responses: We expect one request per queried partition because we have request minimization enabled & ingesters are in multiple zones.
			// If shuffle sharding is enabled, we expect one query per shard as we write to a subset of partitions.
			require.Eventually(t, func() bool { return cnt.Load() >= int32(expectedCalls) }, time.Millisecond*100, time.Millisecond*1, "expected ingesters to respond")
			ingesterClient.AssertNumberOfCalls(t, testData.method, expectedCalls)

			partitionCtx := ExtractPartitionContext(ctx)
			require.Equal(t, expectedIngesterCalls, len(partitionCtx.ingestersUsed))
			require.Equal(t, expectedIngesterCalls, len(mockClientFactory.requestedClients))

			for _, ingester := range partitionCtx.ingestersUsed {
				count, ok := mockClientFactory.requestedClients[ingester.addr]
				require.True(t, ok)
				require.Equal(t, count, 1)
			}

			// Now call getChunkIDs to ensure we only call the same ingesters as before.
			_, err = ingesterQuerier.GetChunkIDs(ctx, model.Time(0), model.Time(1))
			require.NoError(t, err)

			require.Eventually(t, func() bool { return cnt.Load() >= int32(expectedCalls) }, time.Millisecond*100, time.Millisecond*1, "expected ingesters to respond")
			ingesterClient.AssertNumberOfCalls(t, "GetChunkIDs", expectedCalls)

			// Finally, confirm we called the same ingesters again and didn't ask for any new clients
			require.Equal(t, expectedIngesterCalls, len(mockClientFactory.requestedClients))
			for _, ingester := range partitionCtx.ingestersUsed {
				count, ok := mockClientFactory.requestedClients[ingester.addr]
				require.True(t, ok)
				require.Equal(t, count, 1)
			}
		})
	}
}

func TestQuerier_tailDisconnectedIngesters(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		connectedIngestersAddr []string
		ringIngesters          []ring.InstanceDesc
		expectedClientsAddr    []string
	}{
		"no connected ingesters and empty ring": {
			connectedIngestersAddr: []string{},
			ringIngesters:          []ring.InstanceDesc{},
			expectedClientsAddr:    []string{},
		},
		"no connected ingesters and ring containing new ingesters": {
			connectedIngestersAddr: []string{},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE)},
			expectedClientsAddr:    []string{"1.1.1.1"},
		},
		"connected ingesters and ring contain the same ingesters": {
			connectedIngestersAddr: []string{"1.1.1.1", "2.2.2.2"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("2.2.2.2", ring.ACTIVE), mockInstanceDesc("1.1.1.1", ring.ACTIVE)},
			expectedClientsAddr:    []string{},
		},
		"ring contains new ingesters compared to the connected one": {
			connectedIngestersAddr: []string{"1.1.1.1"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("2.2.2.2", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)},
			expectedClientsAddr:    []string{"2.2.2.2", "3.3.3.3"},
		},
		"connected ingesters contain ingesters not in the ring anymore": {
			connectedIngestersAddr: []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)},
			expectedClientsAddr:    []string{},
		},
		"connected ingesters contain ingesters not in the ring anymore and the ring contains new ingesters too": {
			connectedIngestersAddr: []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE), mockInstanceDesc("4.4.4.4", ring.ACTIVE)},
			expectedClientsAddr:    []string{"4.4.4.4"},
		},
		"ring contains ingester in LEAVING state not listed in the connected ingesters": {
			connectedIngestersAddr: []string{"1.1.1.1"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("2.2.2.2", ring.LEAVING)},
			expectedClientsAddr:    []string{},
		},
		"ring contains ingester in PENDING state not listed in the connected ingesters": {
			connectedIngestersAddr: []string{"1.1.1.1"},
			ringIngesters:          []ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("2.2.2.2", ring.PENDING)},
			expectedClientsAddr:    []string{},
		},
	}

	for testName, testData := range tests {
		t.Run(testName, func(t *testing.T) {
			req := logproto.TailRequest{
				Query:    "{type=\"test\"}",
				DelayFor: 0,
				Limit:    10,
				Start:    time.Now(),
			}

			// For this test's purpose, whenever a new ingester client needs to
			// be created, the factory will always return the same mock instance
			ingesterClient := newQuerierClientMock()
			ingesterClient.On("Tail", mock.Anything, &req, mock.Anything).Return(&mockQuerierTailClient{}, nil)

			ingesterQuerier, err := newTestIngesterQuerier(newReadRingMock(testData.ringIngesters, 0), ingesterClient)
			require.NoError(t, err)

			actualClients, err := ingesterQuerier.TailDisconnectedIngesters(context.Background(), &req, testData.connectedIngestersAddr)
			require.NoError(t, err)

			actualClientsAddr := make([]string, 0, len(actualClients))
			for addr, client := range actualClients {
				actualClientsAddr = append(actualClientsAddr, addr)

				// The returned map of clients should never contain nil values
				assert.NotNil(t, client)
			}

			assert.ElementsMatch(t, testData.expectedClientsAddr, actualClientsAddr)
		})
	}
}

func TestConvertMatchersToString(t *testing.T) {
	for _, tc := range []struct {
		name     string
		matchers []*labels.Matcher
		expected string
	}{
		{
			name:     "empty matchers",
			matchers: []*labels.Matcher{},
			expected: "{}",
		},
		{
			name: "with matchers",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "foo", "equal"),
				labels.MustNewMatcher(labels.MatchNotEqual, "bar", "not-equal"),
			},
			expected: "{foo=\"equal\",bar!=\"not-equal\"}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, convertMatchersToString(tc.matchers))
		})
	}
}

func TestIngesterQuerier_Volume(t *testing.T) {
	t.Run("it gets label volumes from all the ingesters", func(t *testing.T) {
		ret := &logproto.VolumeResponse{
			Volumes: []logproto.Volume{
				{Name: `{foo="bar"}`, Volume: 38},
			},
			Limit: 10,
		}

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("GetVolume", mock.Anything, mock.Anything, mock.Anything).Return(ret, nil)

		ingesterQuerier, err := newTestIngesterQuerier(newReadRingMock([]ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)}, 0), ingesterClient)
		require.NoError(t, err)

		volumes, err := ingesterQuerier.Volume(context.Background(), "", 0, 1, 10, nil, "labels")
		require.NoError(t, err)

		require.Equal(t, []logproto.Volume{
			{Name: `{foo="bar"}`, Volume: 76},
		}, volumes.Volumes)
	})

	t.Run("it returns an empty result when an unimplemented error happens", func(t *testing.T) {
		ingesterClient := newQuerierClientMock()
		ingesterClient.On("GetVolume", mock.Anything, mock.Anything, mock.Anything).Return(nil, status.Error(codes.Unimplemented, "something bad"))

		ingesterQuerier, err := newTestIngesterQuerier(newReadRingMock([]ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)}, 0), ingesterClient)
		require.NoError(t, err)

		volumes, err := ingesterQuerier.Volume(context.Background(), "", 0, 1, 10, nil, "labels")
		require.NoError(t, err)

		require.Equal(t, []logproto.Volume(nil), volumes.Volumes)
	})
}

func TestIngesterQuerier_DetectedLabels(t *testing.T) {
	t.Run("it returns all unique detected labels from all ingesters", func(t *testing.T) {
		req := logproto.DetectedLabelsRequest{}

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("GetDetectedLabels", mock.Anything, mock.Anything, mock.Anything).Return(&logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"cluster": {Values: []string{"ingester"}},
			"foo":     {Values: []string{"abc", "abc", "ghi"}},
			"bar":     {Values: []string{"cgi", "def"}},
			"all-ids": {Values: []string{"1", "3", "3", "3"}},
		}}, nil)

		readRingMock := newReadRingMock([]ring.InstanceDesc{mockInstanceDesc("1.1.1.1", ring.ACTIVE), mockInstanceDesc("3.3.3.3", ring.ACTIVE)}, 0)
		ingesterQuerier, err := newTestIngesterQuerier(readRingMock, ingesterClient)
		require.NoError(t, err)

		detectedLabels, err := ingesterQuerier.DetectedLabel(context.Background(), &req)
		require.NoError(t, err)

		require.Equal(t, &logproto.LabelToValuesResponse{Labels: map[string]*logproto.UniqueLabelValues{
			"all-ids": {Values: []string{"1", "3"}},
			"bar":     {Values: []string{"cgi", "def"}},
			"cluster": {Values: []string{"ingester"}},
			"foo":     {Values: []string{"abc", "ghi"}},
		}}, detectedLabels)
	})
}

func TestIngesterQuerier_SelectSample_ShouldHonorSampleOrder(t *testing.T) {
	// One stream-first encoded batch: two complete streams, ascending in stream hash. Decoding it
	// timestamp-first would re-sort it and interleave the two streams.
	batch := &logproto.SampleQueryResponse{Series: []logproto.Series{
		{Labels: `{a="1"}`, StreamHash: 10, Samples: []logproto.Sample{{Timestamp: 1, Value: 1}, {Timestamp: 3, Value: 1}}},
		{Labels: `{a="2"}`, StreamHash: 20, Samples: []logproto.Sample{{Timestamp: 2, Value: 1}, {Timestamp: 4, Value: 1}}},
	}}

	newQuerier := func(t *testing.T) *IngesterQuerier {
		t.Helper()

		sampleClient := newQuerySampleClientMock()
		sampleClient.On("Recv").Return(batch, nil).Once()
		sampleClient.On("Recv").Return(nil, io.EOF)

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(sampleClient, nil)

		q, err := newTestIngesterQuerier(newReadRingMock([]ring.InstanceDesc{
			mockInstanceDesc("1.1.1.1", ring.ACTIVE),
		}, 0), ingesterClient)
		require.NoError(t, err)

		return q
	}

	collect := func(t *testing.T, order logproto.SampleOrder) []uint64 {
		t.Helper()

		iterators, err := newQuerier(t).SelectSample(context.Background(), logql.SelectSampleParams{
			SampleQueryRequest: &logproto.SampleQueryRequest{Order: order},
		})
		require.NoError(t, err)
		require.Len(t, iterators, 1)

		var hashes []uint64
		for iterators[0].Next() {
			hashes = append(hashes, iterators[0].StreamHash())
		}
		require.NoError(t, iterators[0].Err())

		return hashes
	}

	t.Run("stream-first order keeps each stream contiguous", func(t *testing.T) {
		require.Equal(t, []uint64{10, 10, 20, 20}, collect(t, logproto.SAMPLE_ORDER_BY_STREAM))
	})

	t.Run("timestamp-first order re-sorts the batch by timestamp", func(t *testing.T) {
		require.Equal(t, []uint64{10, 20, 10, 20}, collect(t, logproto.SAMPLE_ORDER_BY_TIMESTAMP))
	})

	t.Run("an unknown order is rejected without reaching any ingester", func(t *testing.T) {
		ingesterClient := newQuerierClientMock()
		q, err := newTestIngesterQuerier(newReadRingMock([]ring.InstanceDesc{
			mockInstanceDesc("1.1.1.1", ring.ACTIVE),
		}, 0), ingesterClient)
		require.NoError(t, err)

		_, err = q.SelectSample(context.Background(), logql.SelectSampleParams{
			SampleQueryRequest: &logproto.SampleQueryRequest{Order: logproto.SampleOrder(99)},
		})
		require.ErrorContains(t, err, "unknown sample order")
		ingesterClient.AssertNotCalled(t, "QuerySample", mock.Anything, mock.Anything, mock.Anything)
	})
}

func newTestIngesterQuerier(readRingMock *readRingMock, ingesterClient *querierClientMock) (*IngesterQuerier, error) {
	return newIngesterQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		readRingMock,
		nil,
		func(string) int { return 0 },
		newIngesterClientMockFactory(ingesterClient),
		constants.Loki,
		log.NewNopLogger(),
	)
}

func newTestPartitionIngesterQuerier(clientFactory client.PoolFactory, instanceRing *readRingMock, partitionRing *ring.PartitionInstanceRing, tenantShards int) (*IngesterQuerier, error) {
	return newIngesterQuerier(
		mockQuerierConfig(),
		mockIngesterClientConfig(),
		instanceRing,
		partitionRing,
		func(string) int { return tenantShards },
		clientFactory,
		constants.Loki,
		log.NewNopLogger(),
	)
}

var _ logproto.Querier_TailClient = &mockQuerierTailClient{}

// mockQuerierTailClient implements logproto.Querier_TailClient interface
type mockQuerierTailClient struct{}

func (c *mockQuerierTailClient) Recv() (*logproto.TailResponse, error) {
	return nil, nil
}

func (c *mockQuerierTailClient) Header() (grpc_metadata.MD, error) {
	return nil, nil
}

func (c *mockQuerierTailClient) Trailer() grpc_metadata.MD {
	return nil
}

func (c *mockQuerierTailClient) CloseSend() error {
	return nil
}

func (c *mockQuerierTailClient) Context() context.Context {
	return context.Background()
}

func (c *mockQuerierTailClient) SendMsg(_ interface{}) error {
	return nil
}

func (c *mockQuerierTailClient) RecvMsg(_ interface{}) error {
	return nil
}

// The read replica test splits a partition's reads between the read replica
// and its paired zone, and leaves the other partitions' reads spread across
// their zones.
func TestReadReplicaTestZoneSorter(t *testing.T) {
	instance := func(zone string) ring.InstanceDesc {
		return ring.InstanceDesc{Addr: zone, Zone: zone, State: ring.ACTIVE, Timestamp: time.Now().Unix()}
	}
	set := func(zones ...string) ring.ReplicationSet {
		rs := ring.ReplicationSet{ZoneAwarenessEnabled: true, MaxUnavailableZones: len(zones) - 1}
		for _, z := range zones {
			rs.Instances = append(rs.Instances, instance(z))
		}
		return rs
	}
	// reads returns how many of n reads of rs each zone answered, failing
	// the reads of the zones in failing.
	reads := func(rs ring.ReplicationSet, n int, failing ...string) map[string]int {
		var mtx sync.Mutex
		answered := map[string]int{}
		for range n {
			_, err := ring.DoUntilQuorum(context.Background(), rs, ring.DoUntilQuorumConfig{
				MinimizeRequests: true,
				ZoneSorter:       readReplicaTestZoneSorter,
			}, func(_ context.Context, in *ring.InstanceDesc) (string, error) {
				for _, z := range failing {
					if in.Zone == z {
						return "", errors.New("unavailable")
					}
				}
				mtx.Lock()
				answered[in.Zone]++
				mtx.Unlock()
				return in.Zone, nil
			}, func(string) {})
			require.NoError(t, err)
		}
		return answered
	}

	answered := reads(set("zone-a", "zone-b", "zone-c"), 1000)
	require.Zero(t, answered["zone-b"], "zone B answers only if zone A and the read replica fail")
	require.Equal(t, 1000, answered["zone-a"]+answered["zone-c"])
	require.InDelta(t, 500, answered["zone-c"], 100)

	answered = reads(set("zone-a", "zone-b", "zone-c"), 100, "zone-c")
	require.Equal(t, 100, answered["zone-a"]+answered["zone-b"], "queriers read from the other zones while the read replica fails")

	answered = reads(set("zone-a", "zone-b"), 1000)
	require.InDelta(t, 500, answered["zone-a"], 100, "partitions without a read replica spread their reads")
	require.Equal(t, 1000, answered["zone-a"]+answered["zone-b"])
}
