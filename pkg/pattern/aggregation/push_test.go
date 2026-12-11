package aggregation

import (
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/go-kit/log"
	"github.com/go-logfmt/logfmt"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v4/pkg/logproto"
	logqlerr "github.com/grafana/loki/v4/pkg/logql/errors"
	"github.com/grafana/loki/v4/pkg/logql/syntax"
	"github.com/grafana/loki/v4/pkg/util"
	"github.com/grafana/loki/v4/pkg/util/constants"
)

const (
	testTenant   = "test1"
	testUsername = "user"
	testPassword = "secret"
	LogEntry     = "%s %s\n"
)

func Test_Push(t *testing.T) {
	lbls := labels.New(labels.Label{Name: "test", Value: "test"})
	structuredMetadata := []logproto.LabelAdapter{
		{Name: constants.LevelLabel, Value: "info"},
	}

	// create dummy loki server
	responses := make(chan response, 1) // buffered not to block the response handler
	backoff := backoff.Config{
		MinBackoff: 300 * time.Millisecond,
		MaxBackoff: 1 * time.Minute,
		MaxRetries: 1,
	}

	t.Run("sends log entry to loki server without TLS", func(t *testing.T) {
		// mock loki server
		mock := httptest.NewServer(createServerHandler(responses))
		require.NotNil(t, mock)
		defer mock.Close()

		// without TLS
		push, err := NewPush(
			mock.Listener.Addr().String(),
			"test1",
			2*time.Second,
			1*time.Second,
			config.DefaultHTTPClientConfig,
			"", "",
			false,
			&backoff,
			log.NewNopLogger(),
			NewMetrics(nil),
		)
		require.NoError(t, err)
		ts, payload := testPayload()
		push.WriteEntry(ts, payload, lbls, structuredMetadata)
		resp := <-responses
		assertResponse(t, resp, false, labelSet("test", "test"), ts, payload)
	})

	t.Run("sends log entry to loki server with basic auth", func(t *testing.T) {
		// mock loki server
		mock := httptest.NewServer(createServerHandler(responses))
		require.NotNil(t, mock)
		defer mock.Close()

		// with basic Auth
		push, err := NewPush(
			mock.Listener.Addr().String(),
			"test1",
			2*time.Second,
			1*time.Second,
			config.DefaultHTTPClientConfig,
			"user", "secret",
			false,
			&backoff,
			log.NewNopLogger(), NewMetrics(nil),
		)
		require.NoError(t, err)
		ts, payload := testPayload()
		push.WriteEntry(ts, payload, lbls, structuredMetadata)
		resp := <-responses
		assertResponse(t, resp, true, labelSet("test", "test"), ts, payload)
	})

	t.Run("batches push requests", func(t *testing.T) {
		// mock loki server
		responses := make(chan response, 10)
		mock := httptest.NewServer(createServerHandler(responses))
		require.NotNil(t, mock)
		defer mock.Close()

		client, err := config.NewClientFromConfig(
			config.DefaultHTTPClientConfig,
			"pattern-ingester-push-test",
			config.WithHTTP2Disabled(),
		)
		require.NoError(t, err)
		client.Timeout = 2 * time.Second

		u := url.URL{
			Scheme: "http",
			Host:   mock.Listener.Addr().String(),
			Path:   pushEndpoint,
		}

		p := &Push{
			lokiURL:     u.String(),
			tenantID:    "test1",
			httpClient:  client,
			userAgent:   defaultUserAgent,
			contentType: defaultContentType,
			username:    "user",
			password:    "secret",
			logger:      log.NewNopLogger(),
			quit:        make(chan struct{}),
			backoff:     &backoff,
			entries:     entries{},
			metrics:     NewMetrics(nil),
		}

		lbls1 := labels.New(labels.Label{Name: "test", Value: "test"})
		lbls2 := labels.New(
			labels.Label{Name: "test", Value: "test"},
			labels.Label{Name: "test2", Value: "test2"},
		)

		now := time.Now().Truncate(time.Second).UTC()
		then := now.Add(-1 * time.Minute)
		wayBack := now.Add(-5 * time.Minute)

		p.WriteEntry(
			wayBack,
			AggregatedMetricEntry(model.TimeFromUnix(wayBack.Unix()), 1, 1, lbls1),
			lbls1,
			structuredMetadata,
		)
		p.WriteEntry(
			then,
			AggregatedMetricEntry(model.TimeFromUnix(then.Unix()), 2, 2, lbls1),
			lbls1,
			structuredMetadata,
		)
		p.WriteEntry(
			now,
			AggregatedMetricEntry(model.TimeFromUnix(now.Unix()), 3, 3, lbls1),
			lbls1,
			structuredMetadata,
		)
		p.WriteEntry(
			wayBack,
			AggregatedMetricEntry(model.TimeFromUnix(wayBack.Unix()), 1, 1, lbls2),
			lbls2,
			structuredMetadata,
		)
		p.WriteEntry(
			then,
			AggregatedMetricEntry(model.TimeFromUnix(then.Unix()), 2, 2, lbls2),
			lbls2,
			structuredMetadata,
		)
		p.WriteEntry(
			now,
			AggregatedMetricEntry(model.TimeFromUnix(now.Unix()), 3, 3, lbls2),
			lbls2,
			structuredMetadata,
		)

		p.running.Add(1)
		go p.run(time.Nanosecond)

		select {
		case resp := <-responses:
			p.Stop()
			req := resp.pushReq
			assert.Len(t, req.Streams, 2)

			var stream1, stream2 logproto.Stream
			for _, stream := range req.Streams {
				if stream.Labels == lbls1.String() {
					stream1 = stream
				}

				if stream.Labels == lbls2.String() {
					stream2 = stream
				}
			}

			require.Len(t, stream1.Entries, 3)
			require.Len(t, stream2.Entries, 3)

			require.Equal(t, stream1.Entries[0].Timestamp, wayBack)
			require.Equal(t, stream1.Entries[1].Timestamp, then)
			require.Equal(t, stream1.Entries[2].Timestamp, now)

			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(wayBack.Unix()), 1, 1, lbls1),
				stream1.Entries[0].Line,
			)
			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(then.Unix()), 2, 2, lbls1),
				stream1.Entries[1].Line,
			)
			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(now.Unix()), 3, 3, lbls1),
				stream1.Entries[2].Line,
			)

			require.Equal(t, stream2.Entries[0].Timestamp, wayBack)
			require.Equal(t, stream2.Entries[1].Timestamp, then)
			require.Equal(t, stream2.Entries[2].Timestamp, now)

			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(wayBack.Unix()), 1, 1, lbls2),
				stream2.Entries[0].Line,
			)
			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(then.Unix()), 2, 2, lbls2),
				stream2.Entries[1].Line,
			)
			require.Equal(
				t,
				AggregatedMetricEntry(model.TimeFromUnix(now.Unix()), 3, 3, lbls2),
				stream2.Entries[2].Line,
			)

			// sanity check that bytes are logged in humanized form without whitespaces
			assert.Contains(t, stream1.Entries[0].Line, "bytes=1B")

		case <-time.After(5 * time.Second):
			t.Fatal("timeout")
		}
	})
}

// Test_PushStopDrainsBufferedEntries is a regression test for
// https://github.com/grafana/loki/issues/26553: entries buffered in a Push
// were silently dropped when Stop was called before the next push tick,
// which lost the patterns the ingester flushes during shutdown.
func Test_PushStopDrainsBufferedEntries(t *testing.T) {
	lbls := labels.New(labels.Label{Name: "test", Value: "test"})
	structuredMetadata := []logproto.LabelAdapter{
		{Name: constants.LevelLabel, Value: "info"},
	}

	responses := make(chan response, 1) // buffered not to block the response handler
	mock := httptest.NewServer(createServerHandler(responses))
	require.NotNil(t, mock)
	defer mock.Close()

	backoffCfg := backoff.Config{
		MinBackoff: 10 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		MaxRetries: 1,
	}

	push, err := NewPush(
		mock.Listener.Addr().String(),
		"test1",
		2*time.Second,
		// Push period far in the future: the periodic ticker can never fire
		// during the test, so only the drain on Stop can deliver the entry.
		time.Hour,
		config.DefaultHTTPClientConfig,
		"", "",
		false,
		&backoffCfg,
		log.NewNopLogger(),
		NewMetrics(nil),
	)
	require.NoError(t, err)

	ts, payload := testPayload()
	push.WriteEntry(ts, payload, lbls, structuredMetadata)

	push.Stop()

	select {
	case resp := <-responses:
		assertResponse(t, resp, false, lbls, ts, payload)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for buffered entry to be pushed on Stop")
	}

	// Stop must be idempotent: a second call must return promptly and must
	// not panic or push anything else.
	push.Stop()
	select {
	case resp := <-responses:
		t.Fatalf("unexpected second push on repeated Stop: %+v", resp.pushReq)
	default:
	}
}

// Test helpers

func assertResponse(t *testing.T, resp response, testAuth bool, ls labels.Labels, ts time.Time, payload string) {
	t.Helper()

	// assert metadata
	assert.Equal(t, testTenant, resp.tenantID)

	var expUser, expPass string

	if testAuth {
		expUser = testUsername
		expPass = testPassword
	}

	assert.Equal(t, expUser, resp.username)
	assert.Equal(t, expPass, resp.password)
	assert.Equal(t, defaultContentType, resp.contentType)
	assert.Equal(t, defaultUserAgent, resp.userAgent)

	// assert stream labels
	require.Len(t, resp.pushReq.Streams, 1)
	assert.Equal(t, ls.String(), resp.pushReq.Streams[0].Labels)
	assert.Equal(t, labels.StableHash(ls), resp.pushReq.Streams[0].Hash)

	// assert log entry
	require.Len(t, resp.pushReq.Streams, 1)
	require.Len(t, resp.pushReq.Streams[0].Entries, 1)
	assert.Equal(t, payload, resp.pushReq.Streams[0].Entries[0].Line)
	assert.Equal(t, ts, resp.pushReq.Streams[0].Entries[0].Timestamp)
}

type response struct {
	tenantID           string
	pushReq            logproto.PushRequest
	contentType        string
	userAgent          string
	username, password string
}

func createServerHandler(responses chan response) http.HandlerFunc {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		// Parse the request
		var pushReq logproto.PushRequest
		if err := util.ParseProtoReader(req.Context(), req.Body, int(req.ContentLength), math.MaxInt32, &pushReq, util.RawSnappy); err != nil {
			rw.WriteHeader(500)
			return
		}

		var username, password string

		basicAuth := req.Header.Get("Authorization")
		if basicAuth != "" {
			encoded := strings.TrimPrefix(basicAuth, "Basic ") // now we have just encoded `username:password`
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				rw.WriteHeader(500)
				return
			}
			toks := strings.FieldsFunc(string(decoded), func(r rune) bool {
				return r == ':'
			})
			username, password = toks[0], toks[1]
		}

		responses <- response{
			tenantID:    req.Header.Get("X-Scope-OrgID"),
			contentType: req.Header.Get("Content-Type"),
			userAgent:   req.Header.Get("User-Agent"),
			username:    username,
			password:    password,
			pushReq:     pushReq,
		}

		rw.WriteHeader(http.StatusOK)
	})
}

func labelSet(keyVals ...string) labels.Labels {
	if len(keyVals)%2 != 0 {
		panic("not matching key-value pairs")
	}

	lbls := labels.NewBuilder(labels.EmptyLabels())

	for i := 0; i < len(keyVals)-1; i += 2 {
		lbls.Set(keyVals[i], keyVals[i+1])
	}

	return lbls.Labels()
}

func testPayload() (time.Time, string) {
	ts := time.Now().UTC()
	payload := fmt.Sprintf(LogEntry, fmt.Sprint(ts.UnixNano()), "pppppp")

	return ts, payload
}

func Test_PushRetryStatusCodes(t *testing.T) {
	tests := []struct {
		name string
		// statuses are the status codes the server responds with to consecutive
		// push requests. Using more than one allows a case to fail and then
		// succeed, such as a 429 followed by a 200. Once the statuses run out,
		// the last one is used for all further requests.
		statuses []int
		// expectedRequests is the total number of push requests the server
		// should receive, including any retries.
		expectedRequests int
	}{
		{name: "429 is retried", statuses: []int{http.StatusTooManyRequests, http.StatusOK}, expectedRequests: 2},
		{name: "500 is retried", statuses: []int{http.StatusInternalServerError, http.StatusOK}, expectedRequests: 2},
		{name: "503 is retried", statuses: []int{http.StatusServiceUnavailable, http.StatusOK}, expectedRequests: 2},
		{name: "400 is not retried", statuses: []int{http.StatusBadRequest}, expectedRequests: 1},
		{name: "401 is not retried", statuses: []int{http.StatusUnauthorized}, expectedRequests: 1},
		{name: "403 is not retried", statuses: []int{http.StatusForbidden}, expectedRequests: 1},
		{name: "404 is not retried", statuses: []int{http.StatusNotFound}, expectedRequests: 1},
		{name: "413 is not retried", statuses: []int{http.StatusRequestEntityTooLarge}, expectedRequests: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mtx      sync.Mutex
				requests int
			)
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				mtx.Lock()
				n := requests
				requests++
				mtx.Unlock()
				rw.WriteHeader(tc.statuses[min(n, len(tc.statuses)-1)])
			}))
			defer server.Close()

			numRequests := func() int {
				mtx.Lock()
				defer mtx.Unlock()
				return requests
			}

			push, err := NewPush(
				server.Listener.Addr().String(),
				"test1",
				2*time.Second,
				50*time.Millisecond,
				config.DefaultHTTPClientConfig,
				"", "",
				false,
				&backoff.Config{MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond, MaxRetries: 5},
				log.NewNopLogger(),
				NewMetrics(nil),
			)
			require.NoError(t, err)
			defer push.Stop()

			ts, line := testPayload()
			push.WriteEntry(ts, line, labels.New(labels.Label{Name: "foo", Value: "bar"}), nil)

			require.Eventually(t, func() bool {
				return numRequests() >= tc.expectedRequests
			}, 5*time.Second, 10*time.Millisecond)
			// Give any further retries time to happen.
			require.Never(t, func() bool {
				return numRequests() > tc.expectedRequests
			}, 500*time.Millisecond, 10*time.Millisecond)
		})
	}
}

// entryWriters are the writers that build logfmt lines from stream labels.
// baseKeys are the fields each one writes itself.
var entryWriters = []struct {
	name     string
	write    func(lbls labels.Labels) string
	baseKeys []string
}{
	{
		name: "aggregated metric",
		write: func(lbls labels.Labels) string {
			return AggregatedMetricEntry(model.TimeFromUnix(1700000000), 100, 7, lbls)
		},
		baseKeys: []string{"ts", "bytes", "count"},
	},
	{
		name: "pattern",
		write: func(lbls labels.Labels) string {
			return PatternEntry(time.Unix(1700000000, 0), 7, "msg=<_>", lbls)
		},
		baseKeys: []string{"ts", "count", "detected_pattern"},
	},
}

// processLine runs line through `| logfmt <flags> | <filter>` the way the query path reads it.
func processLine(t *testing.T, line, flags, filter string) (labels.Labels, bool) {
	t.Helper()

	query := `{__aggregated_metric__="svc"} | logfmt ` + flags
	if filter != "" {
		query += ` | ` + filter
	}
	expr, err := syntax.ParseLogSelector(query, true)
	require.NoError(t, err)
	pipeline, err := expr.Pipeline()
	require.NoError(t, err)

	_, res, ok := pipeline.ForStream(labels.FromStrings("__aggregated_metric__", "svc")).
		Process(time.Now().UnixNano(), unsafeGetBytes(line), labels.EmptyLabels())
	if !ok {
		return labels.EmptyLabels(), false
	}
	return res.Labels(), true
}

func Test_EntriesCannotForgeLabels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lbls   labels.Labels
		filter string
	}{
		{
			name:   "forged value",
			lbls:   labelSet("app", `x" namespace="other`, "namespace", "secret"),
			filter: `namespace!="secret"`,
		},
		{
			name:   "trailing backslash value swallows the next label",
			lbls:   labelSet("app", `trail\`, "namespace", "secret"),
			filter: `namespace!="secret"`,
		},
		{
			name:   "forged label name",
			lbls:   labelSet("name=space", "other", "namespace", "secret"),
			filter: `namespace!="secret"`,
		},
		{
			name:   "label names that sanitise to the same key",
			lbls:   labelSet("namespace.x", "other", "namespace_x", "secret"),
			filter: `namespace_x!="secret"`,
		},
		{
			name:   "reserved key colliding label",
			lbls:   labelSet("count", "other", "namespace", "secret"),
			filter: `namespace!="secret"`,
		},
	} {
		for _, w := range entryWriters {
			t.Run(w.name+"/"+tc.name, func(t *testing.T) {
				line := w.write(tc.lbls)

				_, ok := processLine(t, line, "", tc.filter)
				require.False(t, ok, "forged line got past the filter: %s", line)
			})
		}
	}
}

// scanKeyvals returns the key/value pairs of line in the order they were written.
func scanKeyvals(t *testing.T, line string) [][2]string {
	t.Helper()

	var kvs [][2]string
	dec := logfmt.NewDecoder(strings.NewReader(line))
	require.True(t, dec.ScanRecord())
	for dec.ScanKeyval() {
		kvs = append(kvs, [2]string{string(dec.Key()), string(dec.Value())})
	}
	require.NoError(t, dec.Err())

	return kvs
}

func Test_EntriesSkipInternalLabels(t *testing.T) {
	internal := []string{"__aggregated_metric__", "__pattern__"}

	for _, w := range entryWriters {
		for _, name := range internal {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				line := w.write(labelSet(name, "forged", "namespace", "secret"))

				seen := map[string]int{}
				for _, kv := range scanKeyvals(t, line) {
					seen[kv[0]]++
				}

				for _, key := range w.baseKeys {
					require.Equal(t, 1, seen[key], "key %s", key)
				}
				for _, key := range internal {
					require.Zero(t, seen[key], "key %s", key)
				}
				require.Equal(t, 1, seen["namespace"])
				require.NotContains(t, line, "forged")

				lbs, ok := processLine(t, line, "--strict", "")
				require.True(t, ok)
				require.Equal(t, "7", lbs.Get("count"))
				require.Equal(t, "secret", lbs.Get("namespace"))
				require.False(t, lbs.Has(logqlerr.ErrorLabel))
			})
		}
	}
}

// Labels named like a base field stay in the line, after the base field, so a reader that tells the
// two apart by position can apply LBAC policies to them. A plain `| logfmt` keeps the first
// occurrence of a key, so it reads the base field, which this test deliberately does not cover.
func Test_EntriesKeepLabelsNamedLikeBaseFields(t *testing.T) {
	for _, w := range entryWriters {
		for _, name := range []string{"ts", "bytes", "count", "detected_pattern"} {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				line := w.write(labelSet(name, "label", "namespace", "secret"))

				var values []string
				for _, kv := range scanKeyvals(t, line) {
					if kv[0] == name {
						values = append(values, kv[1])
					}
				}

				// The base field comes first, the label last.
				if slices.Contains(w.baseKeys, name) {
					require.Len(t, values, 2, "line: %s", line)
					require.NotEqual(t, "label", values[0])
				} else {
					require.Len(t, values, 1, "line: %s", line)
				}
				require.Equal(t, "label", values[len(values)-1])

				lbs, ok := processLine(t, line, "--strict", "")
				require.True(t, ok, "line: %s", line)
				require.Equal(t, "secret", lbs.Get("namespace"))
				require.False(t, lbs.Has(logqlerr.ErrorLabel))
			})
		}
	}
}

func Test_EntriesRoundTripLabelValues(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "plain", value: "svc"},
		{name: "quote", value: `a"b`},
		{name: "backslash", value: `a\b`},
		{name: "trailing backslash", value: `trail\`},
		{name: "newline", value: "line1\nline2"},
		{name: "tab", value: "a\tb"},
		{name: "control chars", value: "a\x01b\x1fc"},
		{name: "invalid utf8", value: "a\xff\xfeb", want: "a  b"},
		{name: "equals", value: "a=b"},
		{name: "space", value: "a b"},
		{name: "empty", value: ""},
		{name: "null", value: "null"},
		{name: "unicode", value: "héllo ✓ 日本語"},
	} {
		want := tc.want
		if want == "" {
			want = tc.value
		}

		for _, w := range entryWriters {
			t.Run(w.name+"/"+tc.name, func(t *testing.T) {
				line := w.write(labels.FromStrings("app", tc.value, "namespace", "ns"))

				lbs, ok := processLine(t, line, "--strict --keep-empty", "")
				require.True(t, ok)
				require.False(t, lbs.Has(logqlerr.ErrorLabel), "parse error: %s", lbs.Get(logqlerr.ErrorDetailsLabel))
				require.True(t, lbs.Has("app"))
				require.Equal(t, want, lbs.Get("app"))
				require.Equal(t, "ns", lbs.Get("namespace"))
			})
		}
	}
}

func Test_EntriesSkipInvalidLabelNames(t *testing.T) {
	lbls := labelSet("app", "x", "bad name", "v", "ünïcode", "v", "name=space", "v", "detected_level", "warn", "namespace", "ns")

	for _, w := range entryWriters {
		t.Run(w.name, func(t *testing.T) {
			line := w.write(lbls)
			require.NotContains(t, line, "bad")
			require.NotContains(t, line, "ünïcode")
			require.NotContains(t, line, "name=space")
			require.True(t, strings.HasSuffix(line, " app=x detected_level=warn namespace=ns"), line)
		})
	}
}

func unsafeGetBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s)) // #nosec G103 -- we know the string is not mutated -- nosemgrep: use-of-unsafe-block
}
