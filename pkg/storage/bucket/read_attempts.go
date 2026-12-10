package bucket

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/cristalhq/hedgedhttp"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/util/constants"
)

// slowReadAttempt is the duration above which a read attempt is logged. It is far above the time a
// read normally takes, so the log holds only stalls.
const slowReadAttempt = 5 * time.Second

// readAttemptDuration measures each HTTP attempt of a read, inside request hedging. The metrics of
// the bucket and of its transport measure a read after hedging, so a stalled attempt that loses to
// its hedge does not show in them.
var readAttemptDuration = prometheus.NewHistogramVec(
	prometheus.HistogramOpts{
		Namespace:                       constants.Loki,
		Name:                            "objstore_bucket_read_attempt_duration_seconds",
		Help:                            "Duration of each HTTP attempt of an object-storage read, before request hedging. phase=headers is the time to the response headers; phase=body is the time to the end of the body.",
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: time.Hour,
	},
	[]string{"phase", "attempt", "result"},
)

func init() {
	prometheus.MustRegister(readAttemptDuration)
}

// observeReadAttempts returns a transport wrapper that records readAttemptDuration for each GET
// and HEAD request, and logs attempts slower than slowReadAttempt. It passes other requests
// through.
//
// Put it inside request hedging, so that it sees every attempt. An attempt that hedging cancels
// counts with result=canceled.
func observeReadAttempts(logger log.Logger) func(http.RoundTripper) http.RoundTripper {
	return func(next http.RoundTripper) http.RoundTripper {
		return &readAttemptObserver{next: next, logger: logger}
	}
}

type readAttemptObserver struct {
	next   http.RoundTripper
	logger log.Logger
}

func (o *readAttemptObserver) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return o.next.RoundTrip(req)
	}

	attempt := "original"
	if hedgedhttp.IsHedgedRequest(req) {
		attempt = "hedged"
	}
	start := time.Now()
	resp, err := o.next.RoundTrip(req)
	toHeaders := time.Since(start)

	if err != nil {
		result := attemptResult(req, err)
		readAttemptDuration.WithLabelValues("headers", attempt, result).Observe(toHeaders.Seconds())
		if toHeaders > slowReadAttempt && result != "canceled" {
			o.logSlow(req, attempt, result, toHeaders, 0, err)
		}
		return nil, err
	}

	readAttemptDuration.WithLabelValues("headers", attempt, "ok").Observe(toHeaders.Seconds())
	resp.Body = &observedBody{ReadCloser: resp.Body, observer: o, req: req, attempt: attempt, start: start, toHeaders: toHeaders}
	return resp, nil
}

// logSlow logs one slow attempt. A total of 0 means the attempt never got response headers.
func (o *readAttemptObserver) logSlow(req *http.Request, attempt, result string, toHeaders, total time.Duration, err error) {
	keyvals := []any{
		"msg", "slow object storage read attempt",
		"method", req.Method,
		"path", req.URL.Path,
		"range", req.Header.Get("Range"),
		"attempt", attempt,
		"result", result,
		"time_to_headers", toHeaders,
		"total", total,
	}
	if err != nil {
		keyvals = append(keyvals, "err", err)
	}
	level.Warn(o.logger).Log(keyvals...)
}

// attemptResult labels a failed attempt. An attempt whose context ended was canceled, by hedging
// or by the caller.
func attemptResult(req *http.Request, err error) string {
	if req.Context().Err() != nil || errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "error"
}

// observedBody records the time to the end of the body: the first read that returns io.EOF or an
// error, or Close, whichever comes first.
type observedBody struct {
	io.ReadCloser
	observer  *readAttemptObserver
	req       *http.Request
	attempt   string
	start     time.Time
	toHeaders time.Duration
	done      sync.Once
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *observedBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish(nil)
	return err
}

func (b *observedBody) finish(readErr error) {
	b.done.Do(func() {
		total := time.Since(b.start)
		result := "ok"
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			result = attemptResult(b.req, readErr)
		}
		readAttemptDuration.WithLabelValues("body", b.attempt, result).Observe(total.Seconds())
		if total > slowReadAttempt && result != "canceled" {
			if errors.Is(readErr, io.EOF) {
				readErr = nil
			}
			b.observer.logSlow(b.req, b.attempt, result, b.toHeaders, total, readErr)
		}
	})
}
