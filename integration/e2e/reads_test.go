//go:build docker_e2e

package e2e

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/integration/client"
)

// The tests read two streams. A label policy of {env="dev"} lets a reader see the first one and
// not the second, so everything that tells them apart is defined here once, and the expectations
// of readEndpoints are built from these values. They share the labels job, env and team and the
// field tier, so a response that names those proves nothing about a policy. They differ in:
//
//   - the value of env, team, tier and in the line itself;
//   - prodRegionLabel, a label name only the prod stream has;
//   - prodCodeField, a logfmt field name only the prod stream has.
const (
	jobLabel        = "job"
	envLabel        = "env"
	teamLabel       = "team"
	prodRegionLabel = "region"
	tierField       = "tier"
	prodCodeField   = "code"

	devEnv  = "dev"
	prodEnv = "prod"

	devLine  = "dev line"
	prodLine = "prod line"
)

var (
	devStream = stream{
		labels: map[string]string{jobLabel: "smoke", envLabel: devEnv, teamLabel: "alpha"},
		line:   `level=info msg="` + devLine + `" ` + tierField + `=free`,
	}
	prodStream = stream{
		labels: map[string]string{jobLabel: "smoke", envLabel: prodEnv, teamLabel: "beta", prodRegionLabel: "eu"},
		line:   `level=error msg="` + prodLine + `" ` + tierField + `=paid ` + prodCodeField + `=500`,
	}
)

// stream is a log stream with a single line.
type stream struct {
	labels map[string]string
	line   string
}

// seedStreams is how many streams seed writes: the dev and the prod stream, and the one the OTLP
// push API creates.
const seedStreams = 3

// seed writes the test streams through the Loki push API and a log record through the OTLP push
// API, and waits until they can be read.
func seed(t *testing.T, h *harness, now time.Time) {
	t.Helper()

	w := h.writer()
	for _, s := range []stream{devStream, prodStream} {
		require.NoError(t, w.PushLogLine(s.line, now, nil, s.labels))
	}
	require.NoError(t, w.PushOTLPLogLine("otlp line", now, nil))
	h.waitQueryable(t, seedStreams)
	waitVolume(t, h, now)
}

// waitVolume waits until the volume API returns both test streams. The ingester holding a stream
// does not mean the querier can already count its bytes, and a volume query that runs before then
// returns an empty result.
func waitVolume(t *testing.T, h *harness, now time.Time) {
	t.Helper()

	var volume endpoint
	for _, e := range readEndpoints() {
		if e.name == "index volume_range" {
			volume = e
		}
	}
	require.NotEmpty(t, volume.name, "no volume_range endpoint")

	r := h.reader()
	require.Eventually(t, func() bool {
		status, body, err := r.RawGet(t.Context(), volume.path, volume.params(now))
		return err == nil && status == http.StatusOK &&
			strings.Contains(body, jsonPair(envLabel, devEnv)) && strings.Contains(body, jsonPair(envLabel, prodEnv))
	}, 30*time.Second, 500*time.Millisecond, "the volume API did not return the test streams")
}

// TestReadAPIs deploys Loki in every mode, writes a little data, and checks that the push APIs
// accept it and that every read API answers, with the data that the label policy tests then
// expect to be filtered out.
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
			require.Contains(t, body, devLine)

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
				// Without a policy the response has the prod data. It is the baseline that shows the
				// deny checks of TestLabelPolicies can fail.
				if !e.strict(h) {
					return
				}
				for _, s := range e.deny {
					require.Contains(t, body, s)
				}
			})
		}
		t.Run("tail", func(t *testing.T) { testTail(t, h, "") })
	})
}

// endpoint describes a read API and what a response to it looks like for the test data.
type endpoint struct {
	name   string
	path   string
	params func(now time.Time) url.Values

	// allow is text that is in the response, with and without a label policy.
	allow []string
	// deny is text that is in the response without a label policy, and must not be in it when
	// the dev policy applies, because it belongs to the prod stream.
	deny []string
	// policyAllow is text that is in the response only when the dev policy applies.
	policyAllow []string
	// strictModes are the modes in which deny and policyAllow are checked. Empty means all of them.
	strictModes []mode
}

// strict reports whether the deny and policyAllow checks apply in the harness's mode.
func (e endpoint) strict(h *harness) bool {
	return len(e.strictModes) == 0 || slices.Contains(e.strictModes, h.mode)
}

func (e endpoint) get(t *testing.T, c *client.Client, now time.Time) (int, string) {
	return get(t, c, e.path, e.params(now))
}

// jsonPair is a JSON object member as it appears in a response, such as "env":"dev".
func jsonPair(name, value string) string { return `"` + name + `":"` + value + `"` }

// jsonKey is a JSON string as it appears in a response, such as "env".
func jsonKey(name string) string { return `"` + name + `"` }

// readEndpoints is every read API the tests call. Its expectations are written against devStream
// and prodStream, and they are only as strong as the differences between the two streams.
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
		v.Set("targetLabels", envLabel)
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

	var (
		devEnvPair  = jsonPair(envLabel, devEnv)
		prodEnvPair = jsonPair(envLabel, prodEnv)
	)

	return []endpoint{
		{name: "query", path: "/loki/api/v1/query", params: instant(`count_over_time({job="smoke"}[1h])`),
			allow: []string{devEnvPair}, deny: []string{prodEnvPair}},
		{name: "query_range", path: "/loki/api/v1/query_range", params: selector,
			allow: []string{devLine}, deny: []string{prodLine}},
		{name: "query_range metric", path: "/loki/api/v1/query_range", params: func(now time.Time) url.Values {
			v := rangeSelector(now)
			v.Set("query", `sum by (env) (count_over_time({job="smoke"}[1h]))`)
			return v
		}, allow: []string{devEnvPair}, deny: []string{prodEnvPair}},
		{name: "series", path: "/loki/api/v1/series", params: match,
			allow: []string{devEnvPair}, deny: []string{prodEnvPair, jsonPair(teamLabel, "beta")}},
		{name: "labels", path: "/loki/api/v1/labels", params: timeOnly,
			allow: []string{jsonKey(envLabel), jsonKey(teamLabel)}, deny: []string{jsonKey(prodRegionLabel)}},
		{name: "label values", path: "/loki/api/v1/label/env/values", params: timeOnly,
			allow: []string{jsonKey(devEnv)}, deny: []string{jsonKey(prodEnv)}},
		// The stream count is what shows that stats respect the policy: two streams match the
		// selector, and one of them is the prod stream. A single binary counts 0 streams while the
		// data is still in the ingester, so only the distributed deployment can check the count.
		{name: "index stats", path: "/loki/api/v1/index/stats", params: selector,
			allow: []string{`"streams":`}, deny: []string{`"streams":2`}, policyAllow: []string{`"streams":1`},
			strictModes: []mode{distributed}},
		{name: "index volume", path: "/loki/api/v1/index/volume", params: volume,
			allow: []string{devEnvPair}, deny: []string{prodEnvPair}},
		{name: "index volume_range", path: "/loki/api/v1/index/volume_range", params: volume,
			allow: []string{devEnvPair}, deny: []string{prodEnvPair}},
		// Shards and patterns have nothing in their responses that belongs to one stream, so the
		// tests only check that they answer, with and without a policy.
		{name: "index shards", path: "/loki/api/v1/index/shards", params: shards,
			allow: []string{`"shards"`}},
		{name: "patterns", path: "/loki/api/v1/patterns", params: selector,
			allow: []string{`"status":"success"`}},
		{name: "detected labels", path: "/loki/api/v1/detected_labels", params: selector,
			allow: []string{jsonKey(teamLabel)}, deny: []string{jsonKey(prodRegionLabel)}},
		{name: "detected fields", path: "/loki/api/v1/detected_fields", params: selector,
			allow: []string{jsonKey(tierField)}, deny: []string{jsonKey(prodCodeField)}},
		{name: "detected field values", path: "/loki/api/v1/detected_field/tier/values", params: selector,
			allow: []string{jsonKey("free")}, deny: []string{jsonKey("paid")}},
		{name: "legacy query", path: "/api/prom/query", params: selector,
			allow: []string{devLine}, deny: []string{prodLine}},
		{name: "legacy label", path: "/api/prom/label", params: timeOnly,
			allow: []string{jsonKey(envLabel)}, deny: []string{jsonKey(prodRegionLabel)}},
		{name: "legacy label values", path: "/api/prom/label/env/values", params: timeOnly,
			allow: []string{jsonKey(devEnv)}, deny: []string{jsonKey(prodEnv)}},
		{name: "legacy series", path: "/api/prom/series", params: match,
			allow: []string{devEnvPair}, deny: []string{prodEnvPair}},
	}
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
	for !strings.Contains(seen.String(), devLine) {
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err, "no tail response with the dev line")
		seen.Write(msg)
	}

	// Read on for a few more writes, which must not bring in the prod stream. Only the read
	// deadline ends this: any other error means the connection closed early, and then the check
	// would pass without having looked at anything.
	if policy != "" {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(4*time.Second)))
		for {
			_, msg, err := conn.ReadMessage()
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				break
			}
			require.NoError(t, err)
			seen.Write(msg)
		}
		require.NotContains(t, seen.String(), prodLine)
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
