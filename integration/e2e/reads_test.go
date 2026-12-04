//go:build docker_e2e

package e2e

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/integration/client"
)

// Two streams carry the data the tests read. A label policy of {env="dev"} lets a reader see the
// first one and not the second, so each line and each label value is unique to one of them.
var (
	devStream = stream{
		labels: map[string]string{"job": "smoke", "env": "dev", "team": "alpha"},
		line:   `level=info msg="dev line" tier=free`,
	}
	prodStream = stream{
		labels: map[string]string{"job": "smoke", "env": "prod", "team": "beta"},
		line:   `level=error msg="prod line" tier=paid`,
	}

	// internalStream carries every label that Loki sets for its own use. The label, series and
	// detected label APIs hide these labels. It is only readable because the test configs turn
	// metric aggregation off.
	internalStream = stream{
		labels: map[string]string{
			"job":                   "internal",
			"env":                   "dev",
			"__time_shard__":        "1",
			"__stream_shard__":      "0",
			"__aggregated_metric__": "smoke",
			"__pattern__":           "smoke",
		},
		line: "internal line",
	}
	internalLabels = []string{"__time_shard__", "__stream_shard__", "__aggregated_metric__", "__pattern__"}
)

// stream is a log stream with a single line.
type stream struct {
	labels map[string]string
	line   string
}

// seedStreams is how many streams seed writes.
const seedStreams = 4

// seed writes the test streams through the Loki push API and a log record through the OTLP push
// API, and waits until they can be read.
func seed(t *testing.T, h *harness, now time.Time) {
	t.Helper()

	w := h.writer()
	for _, s := range []stream{devStream, prodStream, internalStream} {
		require.NoError(t, w.PushLogLine(s.line, now, nil, s.labels))
	}
	require.NoError(t, w.PushOTLPLogLine("otlp line", now, nil))
	h.waitQueryable(t, seedStreams)
}

// TestReadAPIs deploys Loki in every mode, writes a little data, and checks that the push APIs
// accept it and that every read API answers.
func TestReadAPIs(t *testing.T) {
	forEachMode(t, func(t *testing.T, h *harness) {
		now := time.Now()
		seed(t, h, now)
		r := h.reader()

		t.Run("push", func(t *testing.T) {
			// The Loki push API wrote the dev stream, and the OTLP push API a stream labelled with
			// its service name.
			status, body := get(t, r, "/loki/api/v1/query_range", queryParams(now, `{job="smoke", env="dev"}`))
			require.Equal(t, http.StatusOK, status, body)
			require.Contains(t, body, "dev line")

			status, body = get(t, r, "/loki/api/v1/query_range", queryParams(now, `{service_name="varlog"}`))
			require.Equal(t, http.StatusOK, status, body)
			require.Contains(t, body, "otlp line")
		})

		for _, e := range readEndpoints() {
			t.Run(e.name, func(t *testing.T) {
				status, body := e.get(t, r, now)
				require.Equal(t, http.StatusOK, status, body)
				for _, s := range e.allow {
					require.Contains(t, body, s)
				}
			})
		}
		t.Run("tail", func(t *testing.T) { testTail(t, h, "") })
		t.Run("internal labels", func(t *testing.T) { testInternalLabels(t, r, now) })
	})
}

// endpoint describes a read API and what a response to it looks like for the test data.
type endpoint struct {
	name   string
	path   string
	params func(now time.Time) url.Values

	// allow is text that is in the response, with and without a label policy.
	allow []string
	// deny is text that must not be in the response when the dev policy applies, because it
	// belongs to the prod stream.
	deny []string
}

func (e endpoint) get(t *testing.T, c *client.Client, now time.Time) (int, string) {
	return get(t, c, e.path, e.params(now))
}

func readEndpoints() []endpoint {
	selector := func(now time.Time) url.Values { return queryParams(now, `{job="smoke"}`) }
	rangeSelector := func(now time.Time) url.Values {
		v := queryParams(now, `{job="smoke"}`)
		v.Set("step", "60")
		return v
	}
	match := func(now time.Time) url.Values {
		v := queryParams(now, "")
		v.Del("query")
		v.Set("match[]", `{job="smoke"}`)
		return v
	}
	volume := func(now time.Time) url.Values {
		v := rangeSelector(now)
		v.Set("targetLabels", "env")
		return v
	}
	shards := func(now time.Time) url.Values {
		v := selector(now)
		v.Set("targetBytesPerShard", "1000000")
		return v
	}
	timeOnly := func(now time.Time) url.Values {
		v := queryParams(now, "")
		v.Del("query")
		return v
	}
	instant := func(query string) func(time.Time) url.Values {
		return func(now time.Time) url.Values {
			return url.Values{"query": {query}, "time": {nanos(now)}}
		}
	}

	return []endpoint{
		{name: "query", path: "/loki/api/v1/query", params: instant(`count_over_time({job="smoke"}[1h])`),
			allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`}},
		{name: "query_range", path: "/loki/api/v1/query_range", params: selector,
			allow: []string{"dev line"}, deny: []string{"prod line"}},
		{name: "query_range metric", path: "/loki/api/v1/query_range", params: func(now time.Time) url.Values {
			v := rangeSelector(now)
			v.Set("query", `sum by (env) (count_over_time({job="smoke"}[1h]))`)
			return v
		}, allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`}},
		{name: "series", path: "/loki/api/v1/series", params: match,
			allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`, `"team":"beta"`}},
		{name: "labels", path: "/loki/api/v1/labels", params: timeOnly,
			allow: []string{`"env"`, `"team"`}},
		{name: "label values", path: "/loki/api/v1/label/env/values", params: timeOnly,
			allow: []string{`"dev"`}, deny: []string{`"prod"`}},
		{name: "index stats", path: "/loki/api/v1/index/stats", params: selector,
			allow: []string{`"streams"`}},
		{name: "index volume", path: "/loki/api/v1/index/volume", params: volume,
			allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`}},
		{name: "index volume_range", path: "/loki/api/v1/index/volume_range", params: volume,
			allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`}},
		{name: "index shards", path: "/loki/api/v1/index/shards", params: shards,
			allow: []string{`"shards"`}},
		{name: "patterns", path: "/loki/api/v1/patterns", params: selector,
			allow: []string{`"status":"success"`}},
		{name: "detected labels", path: "/loki/api/v1/detected_labels", params: selector,
			allow: []string{`"team"`}},
		{name: "detected fields", path: "/loki/api/v1/detected_fields", params: selector,
			allow: []string{`"tier"`}},
		{name: "detected field values", path: "/loki/api/v1/detected_field/tier/values", params: selector,
			allow: []string{`"free"`}, deny: []string{`"paid"`}},
		{name: "legacy query", path: "/api/prom/query", params: selector,
			allow: []string{"dev line"}, deny: []string{"prod line"}},
		{name: "legacy label", path: "/api/prom/label", params: timeOnly,
			allow: []string{`"env"`}},
		{name: "legacy label values", path: "/api/prom/label/env/values", params: timeOnly,
			allow: []string{`"dev"`}, deny: []string{`"prod"`}},
		{name: "legacy series", path: "/api/prom/series", params: match,
			allow: []string{`"env":"dev"`}, deny: []string{`"env":"prod"`}},
	}
}

// testInternalLabels checks that the label names, series and detected labels APIs leave out the
// labels Loki sets for its own use.
func testInternalLabels(t *testing.T, r *client.Client, now time.Time) {
	// The stream with the internal labels has to be there, or the checks prove nothing.
	status, body := get(t, r, "/loki/api/v1/series", url.Values{
		"match[]": {`{job="internal"}`}, "start": {nanos(now.Add(-time.Hour))}, "end": {nanos(now.Add(time.Minute))},
	})
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, `"job":"internal"`)

	for _, e := range readEndpoints() {
		if e.name != "labels" && e.name != "legacy label" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			status, body := e.get(t, r, now)
			require.Equal(t, http.StatusOK, status, body)
			for _, label := range internalLabels {
				require.NotContains(t, body, label)
			}
		})
	}

	// The detected labels API looks at the streams the selector matches, so it has to select the
	// stream with the internal labels. The other label APIs take no selector.
	t.Run("detected labels", func(t *testing.T) {
		status, body := get(t, r, "/loki/api/v1/detected_labels", queryParams(now, `{job="internal"}`))
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"env"`)
		for _, label := range internalLabels {
			require.NotContains(t, body, label)
		}
	})

	// The series API returns the labels of every stream that matches, minus the ones the
	// distributor adds when it divides a stream. It keeps the labels that tell apart the streams
	// the pattern ingester writes. The test configs turn metric aggregation off, so the API does
	// not leave those streams out.
	t.Run("series", func(t *testing.T) {
		status, body := get(t, r, "/loki/api/v1/series", url.Values{
			"match[]": {`{job="internal"}`}, "start": {nanos(now.Add(-time.Hour))}, "end": {nanos(now.Add(time.Minute))},
		})
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"env":"dev"`)
		for _, label := range []string{"__time_shard__", "__stream_shard__"} {
			require.NotContains(t, body, label)
		}
	})
}

// testTail opens a tail connection, writes new lines to both test streams, and checks that the
// tail returns the dev line and, when a label policy applies, never the prod line.
func testTail(t *testing.T, h *harness, policy string) {
	wsURL := "ws" + strings.TrimPrefix(h.readURL, "http") + "/loki/api/v1/tail?" +
		url.Values{"query": {`{job="smoke"}`}}.Encode()
	header := http.Header{"X-Scope-OrgID": {tenant}}
	if policy != "" {
		header.Set(lbacHeader, policy)
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), wsURL, header)
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	// A tail returns entries that arrive after it opens, so keep writing until it returns one.
	done := make(chan struct{})
	defer close(done)
	go func() {
		w := h.writer()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-ticker.C:
				// A missed write only delays the line the test waits for.
				_ = w.PushLogLine(devStream.line, now, nil, devStream.labels)
				_ = w.PushLogLine(prodStream.line, now, nil, prodStream.labels)
			}
		}
	}()

	var seen strings.Builder
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(60*time.Second)))
	for !strings.Contains(seen.String(), "dev line") {
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err, "no tail response with the dev line")
		seen.Write(msg)
	}

	// Read on for a few more writes, which must not bring in the prod stream.
	if policy != "" {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(4*time.Second)))
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			seen.Write(msg)
		}
		require.NotContains(t, seen.String(), "prod line")
	}
}

// get sends a read request and fails the test if it cannot be sent.
func get(t *testing.T, c *client.Client, path string, params url.Values) (int, string) {
	t.Helper()

	status, body, err := c.RawGet(t.Context(), path, params)
	require.NoError(t, err)
	return status, body
}

// queryParams are the parameters of a query over the last hour.
func queryParams(now time.Time, query string) url.Values {
	return url.Values{
		"query": {query},
		"start": {nanos(now.Add(-time.Hour))},
		"end":   {nanos(now.Add(time.Minute))},
		"limit": {"100"},
	}
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }
