package bucket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cristalhq/hedgedhttp"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadAttemptObserver(t *testing.T) {
	okResponse := func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data"))}, nil
	}
	t.Run("records the time to headers and to the end of the body of a read", func(t *testing.T) {
		readAttemptDuration.Reset()
		rt := observeReadAttempts(log.NewNopLogger())(roundTripFunc(okResponse))
		req, err := http.NewRequest(http.MethodGet, "http://bucket/obj", nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		require.Equal(t, 2, testutil.CollectAndCount(readAttemptDuration))
		require.Equal(t, uint64(1), sampleCount(t, "headers", "original", "ok"))
		require.Equal(t, uint64(1), sampleCount(t, "body", "original", "ok"))
	})

	t.Run("labels a hedged attempt and a canceled attempt", func(t *testing.T) {
		readAttemptDuration.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		rt := observeReadAttempts(log.NewNopLogger())(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cancel()
			return nil, r.Context().Err()
		}))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://bucket/obj", nil)
		require.NoError(t, err)
		hedgedRT, err := hedgedhttp.NewRoundTripper(time.Nanosecond, 1, rt)
		require.NoError(t, err)

		_, err = hedgedRT.RoundTrip(req)

		require.Error(t, err)
		require.Equal(t, uint64(1), sampleCount(t, "headers", "original", "canceled"))
	})

	t.Run("passes writes through without recording them", func(t *testing.T) {
		readAttemptDuration.Reset()
		rt := observeReadAttempts(log.NewNopLogger())(roundTripFunc(okResponse))
		req, err := http.NewRequest(http.MethodPut, "http://bucket/obj", bytes.NewReader([]byte("x")))
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)

		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 0, testutil.CollectAndCount(readAttemptDuration))
	})

	t.Run("logs an attempt that stalls in its body with its time to headers", func(t *testing.T) {
		var buf bytes.Buffer
		o := &readAttemptObserver{next: roundTripFunc(okResponse), logger: log.NewLogfmtLogger(&buf)}
		req, err := http.NewRequest(http.MethodGet, "http://bucket/obj", nil)
		require.NoError(t, err)
		req.Header.Set("Range", "bytes=0-3")
		body := &observedBody{ReadCloser: io.NopCloser(strings.NewReader("")), observer: o, req: req, attempt: "original",
			start: time.Now().Add(-2 * slowReadAttempt), toHeaders: 10 * time.Millisecond}

		_, err = io.ReadAll(body)

		require.NoError(t, err)
		require.Contains(t, buf.String(), `msg="slow object storage read attempt"`)
		require.Contains(t, buf.String(), `range="bytes=0-3"`)
		require.NotContains(t, buf.String(), "err=")
		require.Contains(t, buf.String(), "time_to_headers=10ms")
		require.Contains(t, buf.String(), "result=ok")
	})

	t.Run("records a body read error as an error", func(t *testing.T) {
		readAttemptDuration.Reset()
		o := &readAttemptObserver{next: roundTripFunc(okResponse), logger: log.NewNopLogger()}
		req, err := http.NewRequest(http.MethodGet, "http://bucket/obj", nil)
		require.NoError(t, err)
		body := &observedBody{ReadCloser: io.NopCloser(errReader{}), observer: o, req: req, attempt: "hedged", start: time.Now()}

		_, err = io.ReadAll(body)

		require.Error(t, err)
		require.NoError(t, body.Close())
		require.Equal(t, uint64(1), sampleCount(t, "body", "hedged", "error"))
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// sampleCount returns the number of observations of readAttemptDuration with the given labels.
func sampleCount(t *testing.T, phase, attempt, result string) uint64 {
	t.Helper()
	m := &dto.Metric{}
	require.NoError(t, readAttemptDuration.WithLabelValues(phase, attempt, result).(prometheus.Histogram).Write(m))
	return m.GetHistogram().GetSampleCount()
}
