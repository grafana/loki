package tail

import (
	"bytes"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"gotest.tools/assert"

	"github.com/grafana/loki/v3/pkg/iter"
	loghttp "github.com/grafana/loki/v3/pkg/loghttp/legacy"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/util/marshal"
)

const (
	timeout  = 1 * time.Second
	throttle = 10 * time.Millisecond
)

func TestTailer(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		historicEntries iter.EntryIterator
		tailClient      *tailClientMock
		tester          func(t *testing.T, tailer *Tailer, tailClient *tailClientMock)
	}{
		"tail logs from historic entries only (no tail clients provided)": {
			historicEntries: testutil.NewFakeStreamIterator(1, 2),
			tailClient:      nil,
			tester: func(t *testing.T, tailer *Tailer, _ *tailClientMock) {
				responses, err := readFromTailer(tailer, 2)
				require.NoError(t, err)

				actual := flattenStreamsFromResponses(responses)
				expected := []logproto.Stream{
					testutil.NewFakeStream(1, 1),
					testutil.NewFakeStream(2, 1),
				}
				compareStreams(t, expected, actual)
			},
		},
		"tail logs from tail clients only (no historic entries provided)": {
			historicEntries: testutil.NewFakeStreamIterator(0, 0),
			tailClient:      newTailClientMock().mockRecvWithTrigger(mockTailResponse(testutil.NewFakeStream(1, 1))),
			tester: func(t *testing.T, tailer *Tailer, tailClient *tailClientMock) {
				tailClient.triggerRecv()

				responses, err := readFromTailer(tailer, 1)
				require.NoError(t, err)

				actual := flattenStreamsFromResponses(responses)
				expected := []logproto.Stream{
					testutil.NewFakeStream(1, 1),
				}
				compareStreams(t, expected, actual)
			},
		},
		"tail logs both from historic entries and tail clients": {
			historicEntries: testutil.NewFakeStreamIterator(1, 2),
			tailClient:      newTailClientMock().mockRecvWithTrigger(mockTailResponse(testutil.NewFakeStream(3, 1))),
			tester: func(t *testing.T, tailer *Tailer, tailClient *tailClientMock) {
				tailClient.triggerRecv()

				responses, err := readFromTailer(tailer, 3)
				require.NoError(t, err)

				actual := flattenStreamsFromResponses(responses)
				expected := []logproto.Stream{
					testutil.NewFakeStream(1, 1),
					testutil.NewFakeStream(2, 1),
					testutil.NewFakeStream(3, 1),
				}
				compareStreams(t, expected, actual)
			},
		},
		"honor max entries per tail response": {
			historicEntries: testutil.NewFakeStreamIterator(1, maxEntriesPerTailResponse+1),
			tailClient:      nil,
			tester: func(t *testing.T, tailer *Tailer, _ *tailClientMock) {
				responses, err := readFromTailer(tailer, maxEntriesPerTailResponse+1)
				require.NoError(t, err)

				require.Equal(t, 2, len(responses))
				assert.Equal(t, maxEntriesPerTailResponse, countEntriesInStreams(responses[0].Streams))
				assert.Equal(t, 1, countEntriesInStreams(responses[1].Streams))
				assert.Equal(t, 0, len(responses[1].DroppedEntries))
			},
		},
		"honor max buffered tail responses": {
			historicEntries: testutil.NewFakeStreamIterator(1, (maxEntriesPerTailResponse*maxBufferedTailResponses)+5),
			tailClient:      newTailClientMock().mockRecvWithTrigger(mockTailResponse(testutil.NewFakeStream(1, 1))),
			tester: func(t *testing.T, tailer *Tailer, tailClient *tailClientMock) {
				err := waitUntilTailerOpenStreamsHaveBeenConsumed(tailer)
				require.NoError(t, err)

				// Since the response channel is full/blocked, we do expect that all responses
				// are "full" and extra entries from historic entries have been dropped
				responses, err := readFromTailer(tailer, (maxEntriesPerTailResponse * maxBufferedTailResponses))
				require.NoError(t, err)

				require.Equal(t, maxBufferedTailResponses, len(responses))
				for i := 0; i < maxBufferedTailResponses; i++ {
					assert.Equal(t, maxEntriesPerTailResponse, countEntriesInStreams(responses[i].Streams))
					assert.Equal(t, 0, len(responses[1].DroppedEntries))
				}

				// Since we'll not receive dropped entries until the next tail response, we're now
				// going to trigger a Recv() from the tail client
				tailClient.triggerRecv()

				responses, err = readFromTailer(tailer, 1)
				require.NoError(t, err)

				require.Equal(t, 1, len(responses))
				assert.Equal(t, 1, countEntriesInStreams(responses[0].Streams))
				assert.Equal(t, 5, len(responses[0].DroppedEntries))
			},
		},
		"honor max dropped entries per tail response": {
			historicEntries: testutil.NewFakeStreamIterator(1, (maxEntriesPerTailResponse*maxBufferedTailResponses)+maxDroppedEntriesPerTailResponse+5),
			tailClient:      newTailClientMock().mockRecvWithTrigger(mockTailResponse(testutil.NewFakeStream(1, 1))),
			tester: func(t *testing.T, tailer *Tailer, tailClient *tailClientMock) {
				err := waitUntilTailerOpenStreamsHaveBeenConsumed(tailer)
				require.NoError(t, err)

				// Since the response channel is full/blocked, we do expect that all responses
				// are "full" and extra entries from historic entries have been dropped
				responses, err := readFromTailer(tailer, (maxEntriesPerTailResponse * maxBufferedTailResponses))
				require.NoError(t, err)

				require.Equal(t, maxBufferedTailResponses, len(responses))
				for i := 0; i < maxBufferedTailResponses; i++ {
					assert.Equal(t, maxEntriesPerTailResponse, countEntriesInStreams(responses[i].Streams))
					assert.Equal(t, 0, len(responses[1].DroppedEntries))
				}

				// Since we'll not receive dropped entries until the next tail response, we're now
				// going to trigger a Recv() from the tail client
				tailClient.triggerRecv()

				responses, err = readFromTailer(tailer, 1)
				require.NoError(t, err)

				require.Equal(t, 1, len(responses))
				assert.Equal(t, 1, countEntriesInStreams(responses[0].Streams))
				assert.Equal(t, maxDroppedEntriesPerTailResponse, len(responses[0].DroppedEntries))
			},
		},
	}

	for testName, test := range tests {
		t.Run(testName, func(t *testing.T) {
			tailDisconnectedIngesters := func([]string) (map[string]logproto.Querier_TailClient, error) {
				return map[string]logproto.Querier_TailClient{}, nil
			}

			tailClients := map[string]logproto.Querier_TailClient{}
			if test.tailClient != nil {
				tailClients["test"] = test.tailClient
			}

			tailer := newTailer(0, tailClients, test.historicEntries, tailDisconnectedIngesters, timeout, throttle, false, NewMetrics(nil), log.NewNopLogger())
			defer tailer.close()

			test.tester(t, tailer, test.tailClient)
		})
	}
}

func TestTailerBatchStreams(t *testing.T) {
	t.Parallel()

	singleStream := testutil.NewFakeStream(1, maxEntriesPerTailResponse+1)
	entries := testutil.NewFakeStream(1, 5).Entries
	// The first-seen order differs from the lexicographic label order.
	streamA := logproto.Stream{Labels: `{app="z"}`, Entries: []logproto.Entry{entries[0], entries[2]}}
	streamB := logproto.Stream{Labels: `{app="a"}`, Entries: []logproto.Entry{entries[1], entries[4]}}
	streamC := logproto.Stream{Labels: `{app="m"}`, Entries: []logproto.Entry{entries[3]}}

	baseLabels := labels.FromStrings("app", "foo")
	baseHash := labels.StableHash(baseLabels)
	entry1 := logproto.Entry{
		Timestamp:          time.Unix(1, 0),
		Line:               "line 1",
		StructuredMetadata: []logproto.LabelAdapter{{Name: "traceID", Value: "123"}},
		Parsed:             []logproto.LabelAdapter{{Name: "level", Value: "info"}},
	}
	entry2 := logproto.Entry{
		Timestamp:          time.Unix(2, 0),
		Line:               "line 2",
		StructuredMetadata: []logproto.LabelAdapter{{Name: "traceID", Value: "456"}},
		Parsed:             []logproto.LabelAdapter{{Name: "level", Value: "error"}},
	}
	entry3 := entry1
	entry3.Timestamp, entry3.Line = time.Unix(3, 0), "line 3"
	entry4 := entry2
	entry4.Timestamp, entry4.Line = time.Unix(4, 0), "line 4"
	// Both query-result streams originate from the same underlying stream.
	metadataStreamA := logproto.Stream{
		Labels:  `{app="foo", level="info", traceID="123"}`,
		Hash:    baseHash,
		Entries: []logproto.Entry{entry1, entry3},
	}
	metadataStreamB := logproto.Stream{
		Labels:  `{app="foo", level="error", traceID="456"}`,
		Hash:    baseHash,
		Entries: []logproto.Entry{entry2, entry4},
	}

	for _, tc := range []struct {
		name            string
		historicStreams []logproto.Stream
		encodingFlags   httpreq.EncodingFlags
		wantBatches     [][]logproto.Stream
		wantJSON        string
	}{
		{
			name:            "single stream across two batches",
			historicStreams: []logproto.Stream{singleStream},
			wantBatches: [][]logproto.Stream{
				{{Labels: singleStream.Labels, Entries: singleStream.Entries[:maxEntriesPerTailResponse]}},
				{{Labels: singleStream.Labels, Entries: singleStream.Entries[maxEntriesPerTailResponse:]}},
			},
		},
		{
			name:            "interleaved streams in first-seen order",
			historicStreams: []logproto.Stream{streamC, streamB, streamA},
			wantBatches:     [][]logproto.Stream{{streamA, streamB, streamC}},
		},
		{
			name:            "without categorized labels",
			historicStreams: []logproto.Stream{metadataStreamA, metadataStreamB},
			wantBatches: [][]logproto.Stream{{
				{Labels: metadataStreamA.Labels, Entries: metadataStreamA.Entries},
				{Labels: metadataStreamB.Labels, Entries: metadataStreamB.Entries},
			}},
			wantJSON: `{
				"streams": [
					{
						"stream": {"app": "foo", "level": "info", "traceID": "123"},
						"values": [["1000000000", "line 1"], ["3000000000", "line 3"]]
					},
					{
						"stream": {"app": "foo", "level": "error", "traceID": "456"},
						"values": [["2000000000", "line 2"], ["4000000000", "line 4"]]
					}
				]
			}`,
		},
		{
			name:            "with categorized labels",
			historicStreams: []logproto.Stream{metadataStreamA, metadataStreamB},
			encodingFlags:   httpreq.NewEncodingFlags(httpreq.FlagCategorizeLabels),
			wantBatches: [][]logproto.Stream{{
				{Labels: baseLabels.String(), Entries: []logproto.Entry{entry1, entry2, entry3, entry4}},
			}},
			wantJSON: `{
				"streams": [
					{
						"stream": {"app": "foo"},
						"values": [
							["1000000000", "line 1", {"structuredMetadata": {"traceID": "123"}, "parsed": {"level": "info"}}],
							["2000000000", "line 2", {"structuredMetadata": {"traceID": "456"}, "parsed": {"level": "error"}}],
							["3000000000", "line 3", {"structuredMetadata": {"traceID": "123"}, "parsed": {"level": "info"}}],
							["4000000000", "line 4", {"structuredMetadata": {"traceID": "456"}, "parsed": {"level": "error"}}]
						]
					}
				],
				"encodingFlags": ["categorize-labels"]
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tailDisconnectedIngesters := func([]string) (map[string]logproto.Querier_TailClient, error) {
				return map[string]logproto.Querier_TailClient{}, nil
			}
			historicEntries := iter.NewStreamsIterator(tc.historicStreams, logproto.FORWARD)
			tailer := newTailer(0, nil, historicEntries, tailDisconnectedIngesters, timeout, throttle,
				tc.encodingFlags.Has(httpreq.FlagCategorizeLabels), NewMetrics(nil), log.NewNopLogger())
			defer func() { require.NoError(t, tailer.close()) }()

			responses, err := readFromTailer(tailer, countEntriesInStreams(tc.historicStreams))
			require.NoError(t, err)
			require.Len(t, responses, len(tc.wantBatches))
			for i, response := range responses {
				require.Equal(t, tc.wantBatches[i], response.Streams)
				require.Empty(t, response.DroppedEntries)
			}

			if tc.wantJSON != "" {
				var buf bytes.Buffer
				require.NoError(t, marshal.WriteTailResponseJSON(*responses[0], &buf, tc.encodingFlags))
				require.JSONEq(t, tc.wantJSON, buf.String())
			}
		})
	}
}

func TestCategorizedLabels(t *testing.T) {
	t.Parallel()

	lbs := labels.FromStrings("app", "foo")
	createHistoricalEntries := func() iter.EntryIterator {
		return iter.NewStreamIterator(logproto.Stream{
			Labels: lbs.String(),
			Entries: []logproto.Entry{
				{
					Timestamp: time.Unix(1, 0),
					Line:      "foo=1",
				},
				{
					Timestamp:          time.Unix(2, 0),
					Line:               "foo=2",
					StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
				},
			},
		})
	}
	createTailClients := func() map[string]*tailClientMock {
		return map[string]*tailClientMock{
			"test1": newTailClientMock().mockRecvWithTrigger(mockTailResponse(logproto.Stream{
				Labels: lbs.String(),
				Entries: []logproto.Entry{
					{
						Timestamp: time.Unix(3, 0),
						Line:      "foo=3",
					},
				},
			})),
			"test2": newTailClientMock().mockRecvWithTrigger(mockTailResponse(logproto.Stream{
				Labels: labels.NewBuilder(lbs).Set("traceID", "123").Labels().String(),
				Entries: []logproto.Entry{
					{
						Timestamp:          time.Unix(4, 0),
						Line:               "foo=4",
						StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
					},
				},
			})),
			"test3": newTailClientMock().mockRecvWithTrigger(mockTailResponse(logproto.Stream{
				Labels: labels.NewBuilder(lbs).Set("traceID", "123").Set("foo", "5").Labels().String(),
				Entries: []logproto.Entry{
					{
						Timestamp:          time.Unix(5, 0),
						Line:               "foo=5",
						StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
						Parsed:             logproto.FromLabelsToLabelAdapters(labels.FromStrings("foo", "5")),
					},
				},
			})),
		}
	}

	for _, tc := range []struct {
		name             string
		categorizeLabels bool
		historicEntries  iter.EntryIterator
		tailClients      map[string]*tailClientMock
		expectedStreams  []logproto.Stream
	}{
		{
			name:             "without categorize",
			categorizeLabels: false,
			historicEntries:  createHistoricalEntries(),
			tailClients:      createTailClients(),
			expectedStreams: []logproto.Stream{
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp: time.Unix(1, 0),
							Line:      "foo=1",
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(2, 0),
							Line:               "foo=2",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp: time.Unix(3, 0),
							Line:      "foo=3",
						},
					},
				},
				{
					Labels: labels.NewBuilder(lbs).Set("traceID", "123").Labels().String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(4, 0),
							Line:               "foo=4",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
						},
					},
				},
				{
					Labels: labels.NewBuilder(lbs).Set("traceID", "123").Set("foo", "5").Labels().String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(5, 0),
							Line:               "foo=5",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
							Parsed:             logproto.FromLabelsToLabelAdapters(labels.FromStrings("foo", "5")),
						},
					},
				},
			},
		},
		{
			name:             "categorize",
			categorizeLabels: true,
			historicEntries:  createHistoricalEntries(),
			tailClients:      createTailClients(),
			expectedStreams: []logproto.Stream{
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp: time.Unix(1, 0),
							Line:      "foo=1",
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(2, 0),
							Line:               "foo=2",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp: time.Unix(3, 0),
							Line:      "foo=3",
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(4, 0),
							Line:               "foo=4",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
						},
					},
				},
				{
					Labels: lbs.String(),
					Entries: []logproto.Entry{
						{
							Timestamp:          time.Unix(5, 0),
							Line:               "foo=5",
							StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123")),
							Parsed:             logproto.FromLabelsToLabelAdapters(labels.FromStrings("foo", "5")),
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tailDisconnectedIngesters := func([]string) (map[string]logproto.Querier_TailClient, error) {
				return map[string]logproto.Querier_TailClient{}, nil
			}

			tailClients := map[string]logproto.Querier_TailClient{}
			for k, v := range tc.tailClients {
				tailClients[k] = v
			}

			tailer := newTailer(0, tailClients, tc.historicEntries, tailDisconnectedIngesters, timeout, throttle, tc.categorizeLabels, NewMetrics(nil), log.NewNopLogger())
			defer tailer.close()

			// Make tail clients receive their responses
			for _, client := range tc.tailClients {
				client.triggerRecv()
			}

			err := waitUntilTailerOpenStreamsHaveBeenConsumed(tailer)
			require.NoError(t, err)

			maxEntries := countEntriesInStreams(tc.expectedStreams)
			responses, err := readFromTailer(tailer, maxEntries)
			require.NoError(t, err)

			streams := flattenStreamsFromResponses(responses)
			require.ElementsMatch(t, tc.expectedStreams, streams)
		})
	}
}

func readFromTailer(tailer *Tailer, maxEntries int) ([]*loghttp.TailResponse, error) {
	responses := make([]*loghttp.TailResponse, 0)
	entriesCount := 0

	// Ensure we do not wait indefinitely
	timeoutTicker := time.NewTicker(timeout)
	defer timeoutTicker.Stop()

	for !tailer.stopped.Load() && entriesCount < maxEntries {
		select {
		case <-timeoutTicker.C:
			return nil, errors.New("timeout expired while reading responses from Tailer")
		case response := <-tailer.getResponseChan():
			responses = append(responses, response)
			entriesCount += countEntriesInStreams(response.Streams)
		default:
			time.Sleep(throttle)
		}
	}

	return responses, nil
}

func waitUntilTailerOpenStreamsHaveBeenConsumed(tailer *Tailer) error {
	// Ensure we do not wait indefinitely
	timeoutTicker := time.NewTicker(timeout)
	defer timeoutTicker.Stop()

	for {
		if isTailerOpenStreamsConsumed(tailer) {
			return nil
		}

		select {
		case <-timeoutTicker.C:
			return errors.New("timeout expired while waiting for Tailer to consume open streams")
		default:
			time.Sleep(throttle)
		}
	}
}

// isTailerOpenStreamsConsumed returns whether the input Tailer has fully
// consumed all streams from the openStreamIterator, which means the
// Tailer.loop() is now throttling
func isTailerOpenStreamsConsumed(tailer *Tailer) bool {
	tailer.streamMtx.Lock()
	defer tailer.streamMtx.Unlock()

	return tailer.openStreamIterator.IsEmpty() || tailer.openStreamIterator.Peek().Equal(time.Unix(0, 0))
}

func countEntriesInStreams(streams []logproto.Stream) int {
	count := 0

	for _, stream := range streams {
		count += len(stream.Entries)
	}

	return count
}

// flattenStreamsFromResponses returns an array of streams each one containing
// one and only one entry from the input list of responses. This function is used
// to abstract away implementation details in the Tailer when testing for the output
// regardless how the responses have been generated (ie. multiple entries grouped
// into the same stream)
func flattenStreamsFromResponses(responses []*loghttp.TailResponse) []logproto.Stream {
	result := make([]logproto.Stream, 0)

	for _, response := range responses {
		for _, stream := range response.Streams {
			for _, entry := range stream.Entries {
				result = append(result, logproto.Stream{
					Entries: []logproto.Entry{entry},
					Labels:  stream.Labels,
				})
			}
		}
	}

	return result
}

// compareStreams compares two slices of logproto.Stream
func compareStreams(t *testing.T, expected, actual []logproto.Stream) {
	t.Helper()
	require.Equal(t, len(expected), len(actual), "number of streams mismatch")

	for i := range expected {
		require.Equal(t, expected[i].Labels, actual[i].Labels, "labels mismatch at index %d", i)
		require.Equal(t, len(expected[i].Entries), len(actual[i].Entries), "number of entries mismatch at index %d", i)

		for j := range expected[i].Entries {
			require.Equal(t, expected[i].Entries[j].Line, actual[i].Entries[j].Line, "entry line mismatch at index %d,%d", i, j)
			require.Equal(t, expected[i].Entries[j].Timestamp.Unix(), actual[i].Entries[j].Timestamp.Unix(), "entry timestamp mismatch at index %d,%d", i, j)
		}
	}
}
