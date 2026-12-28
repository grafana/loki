package query

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gorilla/websocket"
	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logcli_client "github.com/grafana/loki/v3/pkg/logcli/client"
	"github.com/grafana/loki/v3/pkg/logcli/output"
	"github.com/grafana/loki/v3/pkg/logcli/volume"
	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/loki"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util/marshal"
)

func Test_batch(t *testing.T) {
	tests := []struct {
		name          string
		streams       []logproto.Stream
		start, end    time.Time
		limit, batch  int
		labelMatcher  string
		forward       bool
		expectedCalls int
		expected      []string
	}{
		{
			name: "super simple forward",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"}, // End timestamp is exclusive
					},
				},
			},
			start:         time.Unix(1, 0),
			end:           time.Unix(3, 0),
			limit:         10,
			batch:         10,
			labelMatcher:  "{test=\"simple\"}",
			forward:       true,
			expectedCalls: 2, // Client doesn't know if the server hit a limit or there were no results so we have to query until there is no results, in this case 2 calls
			expected: []string{
				"line1",
				"line2",
			},
		},
		{
			name: "super simple backward",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"}, // End timestamp is exclusive
					},
				},
			},
			start:         time.Unix(1, 0),
			end:           time.Unix(3, 0),
			limit:         10,
			batch:         10,
			labelMatcher:  "{test=\"simple\"}",
			forward:       false,
			expectedCalls: 2,
			expected: []string{
				"line2",
				"line1",
			},
		},
		{
			name: "single stream forward batch",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
			},
			start:        time.Unix(1, 0),
			end:          time.Unix(11, 0),
			limit:        9,
			batch:        2,
			labelMatcher: "{test=\"simple\"}",
			forward:      true,
			// Our batchsize is 2 but each query will also return the overlapping last element from the
			// previous batch, as such we only get one item per call so we make a lot of calls
			// Call one:   line1 line2
			// Call two:   line2 line3
			// Call three: line3 line4
			// Call four:  line4 line5
			// Call five:  line5 line6
			// Call six:   line6 line7
			// Call seven: line7 line8
			// Call eight: line8 line9
			expectedCalls: 8,
			expected: []string{
				"line1", "line2", "line3", "line4", "line5", "line6", "line7", "line8", "line9",
			},
		},
		{
			name: "single stream backward batch",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
			},
			start:         time.Unix(1, 0),
			end:           time.Unix(11, 0),
			limit:         9,
			batch:         2,
			labelMatcher:  "{test=\"simple\"}",
			forward:       false,
			expectedCalls: 8,
			expected: []string{
				"line10", "line9", "line8", "line7", "line6", "line5", "line4", "line3", "line2",
			},
		},
		{
			name: "two streams forward batch",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"one\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
				{
					Labels: "{test=\"two\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 1000), Line: "s2line1"},
						{Timestamp: time.Unix(2, 1000), Line: "s2line2"},
						{Timestamp: time.Unix(3, 1000), Line: "s2line3"},
						{Timestamp: time.Unix(4, 1000), Line: "s2line4"},
						{Timestamp: time.Unix(5, 1000), Line: "s2line5"},
						{Timestamp: time.Unix(6, 1000), Line: "s2line6"},
						{Timestamp: time.Unix(7, 1000), Line: "s2line7"},
						{Timestamp: time.Unix(8, 1000), Line: "s2line8"},
						{Timestamp: time.Unix(9, 1000), Line: "s2line9"},
						{Timestamp: time.Unix(10, 1000), Line: "s2line10"},
					},
				},
			},
			start:        time.Unix(1, 0),
			end:          time.Unix(11, 0),
			limit:        12,
			batch:        3,
			labelMatcher: "{test=~\"one|two\"}",
			forward:      true,
			// Six calls
			// 1 line1, s2line1, line2
			// 2 line2, s2line2, line3
			// 3 line3, s2line3, line4
			// 4 line4, s2line4, line5
			// 5 line5, s2line5, line6
			// 6 line6, s2line6
			expectedCalls: 6,
			expected: []string{
				"line1", "s2line1", "line2", "s2line2", "line3", "s2line3", "line4", "s2line4", "line5", "s2line5", "line6", "s2line6",
			},
		},
		{
			name: "two streams backward batch",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"one\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
				{
					Labels: "{test=\"two\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 1000), Line: "s2line1"},
						{Timestamp: time.Unix(2, 1000), Line: "s2line2"},
						{Timestamp: time.Unix(3, 1000), Line: "s2line3"},
						{Timestamp: time.Unix(4, 1000), Line: "s2line4"},
						{Timestamp: time.Unix(5, 1000), Line: "s2line5"},
						{Timestamp: time.Unix(6, 1000), Line: "s2line6"},
						{Timestamp: time.Unix(7, 1000), Line: "s2line7"},
						{Timestamp: time.Unix(8, 1000), Line: "s2line8"},
						{Timestamp: time.Unix(9, 1000), Line: "s2line9"},
						{Timestamp: time.Unix(10, 1000), Line: "s2line10"},
					},
				},
			},
			start:         time.Unix(1, 0),
			end:           time.Unix(11, 0),
			limit:         12,
			batch:         3,
			labelMatcher:  "{test=~\"one|two\"}",
			forward:       false,
			expectedCalls: 6,
			expected: []string{
				"s2line10", "line10", "s2line9", "line9", "s2line8", "line8", "s2line7", "line7", "s2line6", "line6", "s2line5", "line5",
			},
		},
		{
			name: "single stream forward batch identical timestamps",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(6, 0), Line: "line6a"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
			},
			start:        time.Unix(1, 0),
			end:          time.Unix(11, 0),
			limit:        9,
			batch:        4,
			labelMatcher: "{test=\"simple\"}",
			forward:      true,
			// Our batchsize is 2 but each query will also return the overlapping last element from the
			// previous batch, as such we only get one item per call so we make a lot of calls
			// Call one:   line1 line2 line3 line4
			// Call two:   line4 line5 line6 line6a
			// Call three: line6 line6a line7 line8  <- notice line 6 and 6a share the same timestamp so they get returned as overlap in the next query.
			expectedCalls: 3,
			expected: []string{
				"line1", "line2", "line3", "line4", "line5", "line6", "line6a", "line7", "line8",
			},
		},
		{
			name: "single stream backward batch identical timestamps",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(6, 0), Line: "line6a"},
						{Timestamp: time.Unix(6, 0), Line: "line6b"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
			},
			start:        time.Unix(1, 0),
			end:          time.Unix(11, 0),
			limit:        11,
			batch:        4,
			labelMatcher: "{test=\"simple\"}",
			forward:      false,
			// Our batchsize is 2 but each query will also return the overlapping last element from the
			// previous batch, as such we only get one item per call so we make a lot of calls
			// Call one:   line10 line9 line8 line7
			// Call two:   line7 line6b line6a line6
			// Call three: line6b line6a line6 line5
			// Call four:  line5 line5 line3 line2
			expectedCalls: 4,
			expected: []string{
				"line10", "line9", "line8", "line7", "line6b", "line6a", "line6", "line5", "line4", "line3", "line2",
			},
		},
		{
			name: "single stream backward batch identical timestamps without limit",
			streams: []logproto.Stream{
				{
					Labels: "{test=\"simple\"}",
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(1, 0), Line: "line1"},
						{Timestamp: time.Unix(2, 0), Line: "line2"},
						{Timestamp: time.Unix(3, 0), Line: "line3"},
						{Timestamp: time.Unix(4, 0), Line: "line4"},
						{Timestamp: time.Unix(5, 0), Line: "line5"},
						{Timestamp: time.Unix(6, 0), Line: "line6"},
						{Timestamp: time.Unix(6, 0), Line: "line6a"},
						{Timestamp: time.Unix(6, 0), Line: "line6b"},
						{Timestamp: time.Unix(7, 0), Line: "line7"},
						{Timestamp: time.Unix(8, 0), Line: "line8"},
						{Timestamp: time.Unix(9, 0), Line: "line9"},
						{Timestamp: time.Unix(10, 0), Line: "line10"},
					},
				},
			},
			start:        time.Unix(1, 0),
			end:          time.Unix(11, 0),
			limit:        0,
			batch:        4,
			labelMatcher: "{test=\"simple\"}",
			forward:      false,
			// Our batchsize is 2 but each query will also return the overlapping last element from the
			// previous batch, as such we only get one item per call so we make a lot of calls
			// Call one:   line10 line9 line8 line7
			// Call two:   line7 line6b line6a line6
			// Call three: line6b line6a line6 line5
			// Call four:  line5 line5 line3 line2
			// Call five:  line1
			// Call six:   -
			expectedCalls: 6,
			expected: []string{
				"line10", "line9", "line8", "line7", "line6b", "line6a", "line6", "line5", "line4", "line3", "line2", "line1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newTestQueryClient(tt.streams...)
			writer := &bytes.Buffer{}
			out := output.NewRaw(writer, nil)
			q := Query{
				QueryString:     tt.labelMatcher,
				Start:           tt.start,
				End:             tt.end,
				Limit:           tt.limit,
				BatchSize:       tt.batch,
				Forward:         tt.forward,
				Step:            0,
				Interval:        0,
				Quiet:           false,
				NoLabels:        false,
				IgnoreLabelsKey: nil,
				ShowLabelsKey:   nil,
				FixedLabelsLen:  0,
				LocalConfig:     "",
			}
			require.NoError(t, q.DoQuery(tc, out, false))
			split := strings.Split(writer.String(), "\n")
			// Remove the last entry because there is always a newline after the last line which
			// leaves an entry element in the list of lines.
			if len(split) > 0 {
				split = split[:len(split)-1]
			}
			assert.Equal(t, tt.expected, split)
			assert.Equal(t, tt.expectedCalls, tc.queryRangeCalls)
		})
	}
}

type testQueryClient struct {
	engine          *logql.QueryEngine
	queryRangeCalls int
	queryErr        error
}

func TestQueryDoQueryPropagatesClientError(t *testing.T) {
	expectedErr := errors.New("client query failed")
	q := &Query{}
	q.SetInstant(time.Now())

	err := q.DoQuery(&testQueryClient{queryErr: expectedErr}, nil, false)
	require.ErrorIs(t, err, expectedErr)
	require.ErrorContains(t, err, "query failed")
}

func newTestQueryClient(testStreams ...logproto.Stream) *testQueryClient {
	q := logql.NewMockQuerier(0, testStreams)
	e := logql.NewEngine(logql.EngineOpts{}, q, logql.NoLimits, log.NewNopLogger())
	return &testQueryClient{
		engine:          e,
		queryRangeCalls: 0,
	}
}

func (t *testQueryClient) Query(_ string, _ int, _ time.Time, _ logproto.Direction, _ bool) (*loghttp.QueryResponse, error) {
	if t.queryErr == nil {
		panic("implement me")
	}
	return nil, t.queryErr
}

func (t *testQueryClient) QueryRange(queryStr string, limit int, from, through time.Time, direction logproto.Direction, step, interval time.Duration, _ bool) (*loghttp.QueryResponse, error) {
	ctx := user.InjectOrgID(context.Background(), "fake")

	params, err := logql.NewLiteralParams(queryStr, from, through, step, interval, direction, uint32(limit), nil, nil)
	if err != nil {
		return nil, err
	}

	v, err := t.engine.Query(params).Exec(ctx)
	if err != nil {
		return nil, err
	}

	value, err := marshal.NewResultValue(v.Data)
	if err != nil {
		return nil, err
	}

	q := &loghttp.QueryResponse{
		Status: "success",
		Data: loghttp.QueryResponseData{
			ResultType: value.Type(),
			Result:     value,
			Statistics: v.Statistics,
		},
	}
	t.queryRangeCalls++
	return q, nil
}

func (t *testQueryClient) ListLabelNames(_ bool, _, _ time.Time) (*loghttp.LabelResponse, error) {
	panic("implement me")
}

func (t *testQueryClient) ListLabelValues(_ string, _ bool, _, _ time.Time) (*loghttp.LabelResponse, error) {
	panic("implement me")
}

func (t *testQueryClient) Series(_ []string, _, _ time.Time, _ bool) (*loghttp.SeriesResponse, error) {
	panic("implement me")
}

func (t *testQueryClient) LiveTailQueryConn(_ string, _ time.Duration, _ int, _ time.Time, _ bool) (*websocket.Conn, error) {
	panic("implement me")
}

func (t *testQueryClient) GetOrgID() string {
	panic("implement me")
}

func (t *testQueryClient) GetStats(_ string, _, _ time.Time, _ bool) (*logproto.IndexStatsResponse, error) {
	panic("not implemented")
}

func (t *testQueryClient) GetVolume(_ *volume.Query) (*loghttp.QueryResponse, error) {
	panic("not implemented")
}

func (t *testQueryClient) GetVolumeRange(_ *volume.Query) (*loghttp.QueryResponse, error) {
	panic("not implemented")
}

func (t *testQueryClient) GetDetectedFields(
	_, _ string,
	_, _ int,
	_, _ time.Time,
	_ time.Duration,
	_ bool,
) (*loghttp.DetectedFieldsResponse, error) {
	panic("not implemented")
}

func (t *testQueryClient) CreateDeleteRequest(_ logcli_client.DeleteRequestParams, _ bool) error {
	panic("not implemented")
}

func (t *testQueryClient) ListDeleteRequests(_ bool) ([]logcli_client.DeleteRequest, error) {
	panic("not implemented")
}

func (t *testQueryClient) CancelDeleteRequest(_ string, _ bool, _ bool) error {
	panic("not implemented")
}

// warningsQueryClient answers like testQueryClient and adds warnings[i] to the answer of the i-th call.
type warningsQueryClient struct {
	*testQueryClient
	warnings [][]string
	calls    int
}

func (c *warningsQueryClient) Query(_ string, _ int, _ time.Time, _ logproto.Direction, _ bool) (*loghttp.QueryResponse, error) {
	return c.withWarnings(&loghttp.QueryResponse{
		Status: "success",
		Data:   loghttp.QueryResponseData{ResultType: loghttp.ResultTypeStream, Result: loghttp.Streams{}},
	}), nil
}

func (c *warningsQueryClient) QueryRange(queryStr string, limit int, from, through time.Time, direction logproto.Direction, step, interval time.Duration, quiet bool) (*loghttp.QueryResponse, error) {
	resp, err := c.testQueryClient.QueryRange(queryStr, limit, from, through, direction, step, interval, quiet)
	if err != nil {
		return nil, err
	}
	return c.withWarnings(resp), nil
}

func (c *warningsQueryClient) withWarnings(resp *loghttp.QueryResponse) *loghttp.QueryResponse {
	if c.calls < len(c.warnings) {
		resp.Warnings = c.warnings[c.calls]
	}
	c.calls++
	return resp
}

func TestDoQueryPrintsWarnings(t *testing.T) {
	streams := []logproto.Stream{{
		Labels: `{test="simple"}`,
		Entries: []logproto.Entry{
			{Timestamp: time.Unix(1, 0), Line: "line1"},
			{Timestamp: time.Unix(2, 0), Line: "line2"},
			{Timestamp: time.Unix(3, 0), Line: "line3"},
			{Timestamp: time.Unix(4, 0), Line: "line4"},
		},
	}}
	tests := []struct {
		name         string
		instant      bool
		showWarnings bool
		warnings     [][]string
		expectedLog  string
	}{
		{
			name:         "instant query",
			instant:      true,
			showWarnings: true,
			warnings:     [][]string{{"partial results"}},
			expectedLog:  "Warning: partial results\n",
		},
		{
			name:         "range query in batches prints each warning once",
			showWarnings: true,
			warnings:     [][]string{{"partial results"}, nil, {"partial results", "series limit reached"}},
			expectedLog:  "Warning: partial results\nWarning: series limit reached\n",
		},
		{
			name:         "range query without warnings",
			showWarnings: true,
			expectedLog:  "",
		},
		{
			name:        "instant query doesn't print warnings by default",
			instant:     true,
			warnings:    [][]string{{"partial results"}},
			expectedLog: "",
		},
		{
			name:        "range query doesn't print warnings by default",
			warnings:    [][]string{{"partial results"}, nil, {"partial results", "series limit reached"}},
			expectedLog: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prevOutput, prevFlags := stdlog.Writer(), stdlog.Flags()
			stdlog.SetOutput(&logs)
			stdlog.SetFlags(0)
			t.Cleanup(func() {
				stdlog.SetOutput(prevOutput)
				stdlog.SetFlags(prevFlags)
			})

			tc := &warningsQueryClient{testQueryClient: newTestQueryClient(streams...), warnings: tt.warnings}
			q := Query{
				QueryString:  `{test="simple"}`,
				Start:        time.Unix(1, 0),
				End:          time.Unix(5, 0),
				Limit:        10,
				BatchSize:    2,
				Forward:      true,
				Quiet:        true,
				ShowWarnings: tt.showWarnings,
			}
			if tt.instant {
				q.SetInstant(time.Unix(5, 0))
			}

			require.NoError(t, q.DoQuery(tc, output.NewRaw(&bytes.Buffer{}, nil), false))
			assert.Equal(t, tt.expectedLog, logs.String())
		})
	}
}

var legacySchemaConfigContents = `schema_config:
  configs:
  - from: 2020-05-15
    store: boltdb-shipper
    object_store: gcs
    schema: v10
    index:
      prefix: index_
      period: 168h
`

var schemaConfigContents = `schema_config:
  configs:
  - from: 2020-05-15
    store: boltdb-shipper
    object_store: gcs
    schema: v10
    index:
      prefix: index_
      period: 168h
  - from: 2020-07-31
    store: boltdb-shipper
    object_store: gcs
    schema: v11
    index:
      prefix: index_
      period: 24h
`
var schemaConfigContents2 = `schema_config:
  configs:
  - from: 2020-05-15
    store: boltdb-shipper
    object_store: gcs
    schema: v10
    index:
      prefix: index_
      period: 168h
  - from: 2020-07-31
    store: boltdb-shipper
    object_store: gcs
    schema: v11
    index:
      prefix: index_
      period: 24h
  - from: 2020-09-30
    store: boltdb-shipper
    object_store: gcs
    schema: v12
    index:
      prefix: index_
      period: 24h
`
var cm = storage.NewClientMetrics()

func setupTestEnv(t *testing.T) (string, client.ObjectClient) {
	t.Helper()
	tmpDir := t.TempDir()
	conf := loki.Config{
		StorageConfig: storage.Config{
			FSConfig: local.FSConfig{
				Directory: tmpDir,
			},
		},
	}

	client, err := GetObjectClient(types.StorageTypeFileSystem, conf, cm)
	require.NoError(t, err)
	require.NotNil(t, client)

	_, err = getLatestConfig(client, "456")
	require.Error(t, err)
	require.True(t, errors.Is(err, errNotExists))

	return tmpDir, client
}

func TestLoadFromURL(t *testing.T) {
	tmpDir, client := setupTestEnv(t)
	filename := "schemaconfig.yaml"

	// Missing schemaconfig.yaml file should error
	schemaConfig, err := LoadSchemaUsingObjectClient(client, filename)
	require.Error(t, err)
	require.Nil(t, schemaConfig)

	err = os.WriteFile(
		filepath.Join(tmpDir, filename),
		[]byte(schemaConfigContents),
		0666,
	)
	require.NoError(t, err)

	// Load single schemaconfig.yaml
	schemaConfig, err = LoadSchemaUsingObjectClient(client, filename)

	require.NoError(t, err)
	require.NotNil(t, schemaConfig)
}

func TestMultipleConfigs(t *testing.T) {
	tmpDir, client := setupTestEnv(t)

	err := os.WriteFile(
		filepath.Join(tmpDir, "456-schemaconfig.yaml"),
		[]byte(schemaConfigContents),
		0666,
	)
	require.NoError(t, err)

	config, err := getLatestConfig(client, "456")
	require.NoError(t, err)
	require.NotNil(t, config)
	require.Len(t, config.Configs, 2)

	err = os.WriteFile(
		filepath.Join(tmpDir, "456-schemaconfig-1.yaml"),
		[]byte(schemaConfigContents2),
		0666,
	)
	require.NoError(t, err)

	config, err = getLatestConfig(client, "456")
	require.NoError(t, err)
	require.NotNil(t, config)
	require.Len(t, config.Configs, 3)
}

func TestMultipleConfigsIncludingLegacy(t *testing.T) {
	tmpDir, client := setupTestEnv(t)

	err := os.WriteFile(
		filepath.Join(tmpDir, "schemaconfig.yaml"),
		[]byte(legacySchemaConfigContents),
		0666,
	)
	require.NoError(t, err)

	err = os.WriteFile(
		filepath.Join(tmpDir, "456-schemaconfig.yaml"),
		[]byte(schemaConfigContents),
		0666,
	)
	require.NoError(t, err)

	config, err := getLatestConfig(client, "456")
	require.NoError(t, err)
	require.NotNil(t, config)
	require.Len(t, config.Configs, 2)

	err = os.WriteFile(
		filepath.Join(tmpDir, "456-schemaconfig-1.yaml"),
		[]byte(schemaConfigContents2),
		0666,
	)
	require.NoError(t, err)

	config, err = getLatestConfig(client, "456")
	require.NoError(t, err)
	require.NotNil(t, config)
	require.Len(t, config.Configs, 3)
}

func TestLegacyConfigOnly(t *testing.T) {
	tmpDir, client := setupTestEnv(t)

	err := os.WriteFile(
		filepath.Join(tmpDir, "schemaconfig.yaml"),
		[]byte(legacySchemaConfigContents),
		0666,
	)
	require.NoError(t, err)

	config, err := getLatestConfig(client, "456")
	require.NoError(t, err)
	require.NotNil(t, config)
	require.Len(t, config.Configs, 1)
}

func TestDurationCeilDiv(t *testing.T) {
	tests := []struct {
		name   string
		d      time.Duration
		m      time.Duration
		expect int64
	}{
		{
			"10m / 5m = 2",
			10 * time.Minute,
			5 * time.Minute,
			2,
		},
		{
			"11m / 5m = 3",
			11 * time.Minute,
			5 * time.Minute,
			3,
		},
		{
			"1h / 15m = 4",
			1 * time.Hour,
			15 * time.Minute,
			4,
		},
		{
			"1h / 14m = 5",
			1 * time.Hour,
			14 * time.Minute,
			5,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name,
			func(t *testing.T) {
				require.Equal(t, tt.expect, ceilingDivision(tt.d, tt.m))
			},
		)
	}
}

func mustParseTime(value string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", value)
	if err != nil {
		panic(fmt.Errorf("invalid timestamp: %w", err))
	}

	return t
}

func cmpParallelJobSlice(t *testing.T, expected, actual []*parallelJob) {
	require.Equal(t, len(expected), len(actual), "job slice lengths don't match")

	for i, jobE := range expected {
		jobA := actual[i]

		require.Equal(t, jobE.q.Start, jobA.q.Start, "i=%d: job start not equal", i)
		require.Equal(t, jobE.q.End, jobA.q.End, "i=%d: job end not equal", i)
		require.Equal(t, jobE.q.Forward, jobA.q.Forward, "i=%d: job direction not equal", i)
	}
}

func TestParallelJobs(t *testing.T) {
	mkQuery := func(start, end string, d time.Duration, forward bool) *Query {
		return &Query{
			Start:            mustParseTime(start),
			End:              mustParseTime(end),
			ParallelDuration: d,
			Forward:          forward,
		}
	}

	mkParallelJob := func(start, end string, forward bool) *parallelJob {
		return &parallelJob{
			q: mkQuery(start, end, time.Minute, forward),
		}
	}

	tests := []struct {
		name string
		q    *Query
		jobs []*parallelJob
	}{
		{
			"1h range, 30m period, forward",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 16:00:00",
				30*time.Minute,
				true,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:30:00",
					true,
				),
				mkParallelJob(
					"2023-02-10 15:30:00",
					"2023-02-10 16:00:00",
					true,
				),
			},
		},
		{
			"1h range, 30m period, reverse",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 16:00:00",
				30*time.Minute,
				false,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:30:00",
					"2023-02-10 16:00:00",
					false,
				),
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:30:00",
					false,
				),
			},
		},
		{
			"1h1m range, 30m period, forward",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 16:01:00",
				30*time.Minute,
				true,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:30:00",
					true,
				),
				mkParallelJob(
					"2023-02-10 15:30:00",
					"2023-02-10 16:00:00",
					true,
				),
				mkParallelJob(
					"2023-02-10 16:00:00",
					"2023-02-10 16:01:00",
					true,
				),
			},
		},
		{
			"1h1m range, 30m period, reverse",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 16:01:00",
				30*time.Minute,
				false,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:31:00",
					"2023-02-10 16:01:00",
					false,
				),
				mkParallelJob(
					"2023-02-10 15:01:00",
					"2023-02-10 15:31:00",
					false,
				),
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:01:00",
					false,
				),
			},
		},
		{
			"15m range, 30m period, forward",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 15:15:00",
				30*time.Minute,
				true,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:15:00",
					true,
				),
			},
		},
		{
			"15m range, 30m period, reverse",
			mkQuery(
				"2023-02-10 15:00:00",
				"2023-02-10 15:15:00",
				30*time.Minute,
				false,
			),
			[]*parallelJob{
				mkParallelJob(
					"2023-02-10 15:00:00",
					"2023-02-10 15:15:00",
					false,
				),
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name,
			func(t *testing.T) {
				jobs := tt.q.parallelJobs()
				cmpParallelJobSlice(t, tt.jobs, jobs)
			},
		)
	}
}

type gapClient struct {
	*testQueryClient
	err      error
	failures int
	fail     func(start, end time.Time) bool
}

func (c *gapClient) QueryRange(query string, limit int, start, end time.Time, direction logproto.Direction, step, interval time.Duration, quiet bool) (*loghttp.QueryResponse, error) {
	if c.fail(start, end) {
		c.failures++
		return nil, c.err
	}
	return c.testQueryClient.QueryRange(query, limit, start, end, direction, step, interval, quiet)
}

func TestContinueOnErrors(t *testing.T) {
	for _, tc := range []struct {
		name             string
		enabled, forward bool
		limit            int
		err              error
		want             string
		failures         int
	}{
		{"default", false, true, 0, logcli_client.ErrServerError, "", 1},
		{"other error", true, true, 0, errors.New("bad request"), "", 1},
		{"forward", true, true, 0, logcli_client.ErrServerError, "before\nafter\nlast\n", 2},
		{"backward", true, false, 0, logcli_client.ErrServerError, "last\nafter\nbefore\n", 2},
		{"shared limit", true, true, 2, logcli_client.ErrServerError, "before\nafter\n", 2},
		{"limit reached before gap", true, true, 1, logcli_client.ErrServerError, "before\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := logproto.Stream{Labels: `{job="api"}`, Entries: []logproto.Entry{
				{Timestamp: time.Unix(30, 0), Line: "before"},
				{Timestamp: time.Unix(90, 0), Line: "missing"},
				{Timestamp: time.Unix(150, 0), Line: "after"},
				{Timestamp: time.Unix(210, 0), Line: "last"},
			}}
			c := &gapClient{testQueryClient: newTestQueryClient(stream), err: tc.err, fail: func(start, end time.Time) bool {
				return start.Before(time.Unix(120, 0)) && end.After(time.Unix(60, 0))
			}}
			q := Query{QueryString: stream.Labels, Start: time.Unix(0, 0), End: time.Unix(240, 0), BatchSize: 2, Limit: tc.limit, Forward: tc.forward, ContinueOnErrors: tc.enabled}
			var buf bytes.Buffer
			err := q.DoQuery(c, output.NewRaw(&buf, nil), false)
			if tc.want == "" {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.failures, c.failures)
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func TestContinueOnErrorsHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the first and third minute are readable. Return each entry at
		// the slice start so the overlapping page repeats it.
		params := r.URL.Query()
		var line string
		switch params.Get("start") + "-" + params.Get("end") {
		case "0-60000000000":
			line = "before"
		case "120000000000-180000000000":
			line = "after"
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if _, err := fmt.Fprintf(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"job":"api"},"values":[["%s","%s"]]}]}}`, params.Get("start"), line); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	q := Query{QueryString: `{job="api"}`, Start: time.Unix(0, 0), End: time.Unix(240, 0), Forward: true, BatchSize: 10, ContinueOnErrors: true}
	var buf bytes.Buffer
	require.NoError(t, q.DoQuery(&logcli_client.DefaultClient{Address: server.URL}, output.NewRaw(&buf, nil), false))
	require.Equal(t, "before\nafter\n", buf.String())
}

func TestContinueOnErrorsAfterPage(t *testing.T) {
	stream := logproto.Stream{Labels: `{job="api"}`, Entries: []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "first"},
		{Timestamp: time.Unix(10, 0), Line: "a"},
		{Timestamp: time.Unix(10, 0), Line: "b"},
		{Timestamp: time.Unix(30, 0), Line: "next"},
		{Timestamp: time.Unix(90, 0), Line: "missing"},
		{Timestamp: time.Unix(150, 0), Line: "last"},
		{Timestamp: time.Unix(160, 0), Line: "over limit"},
	}}
	q := Query{QueryString: stream.Labels, Start: time.Unix(0, 0), End: time.Unix(250, 0), BatchSize: 3, Limit: 5, Forward: true, ContinueOnErrors: true, Quiet: true}
	c := &gapClient{testQueryClient: newTestQueryClient(stream), err: logcli_client.ErrServerError, fail: func(start, end time.Time) bool {
		// The first page succeeds. Subsequent requests fail in [70s,130s).
		return start.After(q.Start) && start.Before(time.Unix(130, 0)) && end.After(time.Unix(70, 0))
	}}
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	old := os.Stderr
	os.Stderr = stderr
	defer func() { os.Stderr = old }()
	var buf bytes.Buffer
	err = q.DoQuery(c, output.NewRaw(&buf, nil), false)
	require.NoError(t, stderr.Close())
	require.NoError(t, err)
	require.Equal(t, "first\na\nb\nnext\nlast\n", buf.String())
	warnings, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	require.Contains(t, string(warnings), "Skipping failed query range")
	require.Contains(t, string(warnings), "start=1970-01-01T00:01:10Z end=1970-01-01T00:02:10Z")
}

func TestContinueOnErrorsInitialGap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		forward bool
		gap     time.Duration
		want    string
	}{
		{"forward", true, 10 * time.Minute, "first\nsecond\n"},
		{"backward", false, 10 * time.Minute, "second\nfirst\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(0, 0)
			end := start.Add(2 * time.Hour)
			healthy := start.Add(90 * time.Minute)
			if !tc.forward {
				healthy = start.Add(30 * time.Minute)
			}
			stream := logproto.Stream{Labels: `{job="api"}`, Entries: []logproto.Entry{
				{Timestamp: healthy, Line: "first"},
				{Timestamp: healthy.Add(time.Minute), Line: "second"},
			}}
			c := &gapClient{testQueryClient: newTestQueryClient(stream), err: logcli_client.ErrServerError, fail: func(from, to time.Time) bool {
				if tc.forward {
					return from.Before(start.Add(tc.gap))
				}
				return to.After(end.Add(-tc.gap))
			}}
			q := Query{QueryString: stream.Labels, Start: start, End: end, Forward: tc.forward, BatchSize: 10, ContinueOnErrors: true}
			var buf bytes.Buffer
			require.NoError(t, q.DoQuery(c, output.NewRaw(&buf, nil), false))
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func TestContinueOnErrorsOutage(t *testing.T) {
	for _, tc := range []struct {
		name, expr string
		duration   time.Duration
		calls      int
		wantErr    error
	}{
		{"metric", `count_over_time({job="api"}[1m])`, time.Hour, 1, logcli_client.ErrServerError},
		{"vector", "vector(1)", time.Hour, 1, logcli_client.ErrServerError},
		{"invalid", "{", time.Hour, 1, logcli_client.ErrServerError},
		{"one minute", `{job="api"}`, time.Minute, 5, errAllRangesFailed},
		{"short outage", `{job="api"}`, 2 * time.Minute, 5, errAllRangesFailed},
		{"request cap", `{job="api"} |= "error"`, 24 * time.Hour, 17, errAllRangesFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &gapClient{err: logcli_client.ErrServerError, fail: func(time.Time, time.Time) bool { return true }}
			q := Query{QueryString: tc.expr, Start: time.Unix(0, 0), End: time.Unix(0, 0).Add(tc.duration), BatchSize: 10, ContinueOnErrors: true}
			err := q.DoQuery(c, nil, false)
			require.ErrorIs(t, err, tc.wantErr)
			require.ErrorIs(t, err, logcli_client.ErrServerError)
			require.Equal(t, tc.calls, c.failures)
		})
	}
}

func TestRecoveryRanges(t *testing.T) {
	start := time.Unix(0, 123)
	require.Empty(t, recoveryRanges(start, start.Add(time.Nanosecond), true))
	for _, tc := range []struct {
		duration time.Duration
		count    int
	}{
		{2 * time.Nanosecond, 2},
		{time.Minute, 4},
		{150 * time.Second, 4},
		{128 * time.Minute, 16},
	} {
		end := start.Add(tc.duration)
		forward := recoveryRanges(start, end, true)
		backward := recoveryRanges(start, end, false)
		require.Len(t, forward, tc.count)
		require.Len(t, backward, tc.count)
		for i, r := range forward {
			require.Equal(t, start.Add(tc.duration*time.Duration(i)/time.Duration(tc.count)), r.start)
			require.Equal(t, start.Add(tc.duration*time.Duration(i+1)/time.Duration(tc.count)), r.end)
			require.Equal(t, r, backward[tc.count-1-i])
		}
	}
}

func TestContinueOnErrorsShortRange(t *testing.T) {
	stream := logproto.Stream{Labels: `{job="api"}`, Entries: []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "before"},
		{Timestamp: time.Unix(59, 0), Line: "after"},
	}}
	c := &gapClient{testQueryClient: newTestQueryClient(stream), err: logcli_client.ErrServerError, fail: func(start, end time.Time) bool {
		return start.Before(time.Unix(31, 0)) && end.After(time.Unix(30, 0))
	}}
	q := Query{QueryString: stream.Labels, Start: time.Unix(0, 0), End: time.Unix(60, 0), Forward: true, BatchSize: 10, ContinueOnErrors: true}
	var buf bytes.Buffer
	require.NoError(t, q.DoQuery(c, output.NewRaw(&buf, nil), false))
	require.Equal(t, "before\nafter\n", buf.String())
}

func TestContinueOnErrorsGapBoundaries(t *testing.T) {
	start := time.Unix(0, 0)
	// The outage [31m,65m) intersects six eight-minute slices covering [24m,72m).
	gapStart := start.Add(31 * time.Minute)
	gapEnd := start.Add(65 * time.Minute)
	for _, tc := range []struct {
		name    string
		forward bool
		want    string
	}{
		{"forward", true, "before\nafter\n"},
		{"backward", false, "after\nbefore\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := logproto.Stream{Labels: `{job="api"}`, Entries: []logproto.Entry{
				{Timestamp: start.Add(24*time.Minute - time.Nanosecond), Line: "before"},
				{Timestamp: start.Add(72 * time.Minute), Line: "after"},
			}}
			c := &gapClient{testQueryClient: newTestQueryClient(stream), err: logcli_client.ErrServerError, fail: func(from, to time.Time) bool {
				return from.Before(gapEnd) && to.After(gapStart)
			}}
			q := Query{QueryString: stream.Labels, Start: start, End: start.Add(128 * time.Minute), Forward: tc.forward, BatchSize: 10, ContinueOnErrors: true}
			var buf bytes.Buffer
			require.NoError(t, q.DoQuery(c, output.NewRaw(&buf, nil), false))
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func TestContinueOnErrorsIncompatibleOptions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query Query
		want  string
	}{
		{"forward interval", Query{Forward: true, Interval: time.Minute}, "--interval"},
		{"backward interval", Query{Interval: time.Minute}, "--interval"},
		{"part file", Query{PartPathPrefix: "logs"}, "--part-path-prefix"},
		{"merge", Query{MergeParts: true}, "--merge-parts"},
		{"keep", Query{KeepParts: true}, "--keep-parts"},
		{"overwrite", Query{OverwriteCompleted: true}, "--overwrite-completed-parts"},
		{"parallel", Query{ParallelMaxWorkers: 2}, "--parallel-max-workers"},
		{"parallel merge", Query{ParallelMaxWorkers: 3, PartPathPrefix: "logs", MergeParts: true}, "--parallel-max-workers"},
		{"local", Query{LocalConfig: "config.yaml"}, "remote range query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			q := tc.query
			q.ContinueOnErrors = true
			q.Start, q.End = time.Unix(0, 0), time.Unix(7200, 0)
			q.ParallelDuration = time.Hour
			if q.PartPathPrefix != "" {
				q.PartPathPrefix = filepath.Join(dir, q.PartPathPrefix)
			}
			require.ErrorContains(t, q.DoQuery(nil, nil, false), tc.want)
			if q.ParallelMaxWorkers > 1 {
				require.ErrorContains(t, q.DoQueryParallel(nil, nil, false), tc.want)
			}
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}
