package aggregation

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/go-logfmt/logfmt"
	"github.com/golang/snappy"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/loki/v4/pkg/logproto"
	"github.com/grafana/loki/v4/pkg/logql/syntax"
	"github.com/grafana/loki/v4/pkg/util"
	"github.com/grafana/loki/v4/pkg/util/build"
	"github.com/grafana/loki/v4/pkg/util/constants"

	"github.com/grafana/dskit/backoff"

	"github.com/gogo/protobuf/proto"
)

var tracer = otel.Tracer("pkg/pattern/aggregation")

const (
	defaultContentType         = "application/x-protobuf"
	defaultMaxReponseBufferLen = 1024

	pushEndpoint = "/loki/api/v1/push"
)

var defaultUserAgent = fmt.Sprintf("pattern-ingester-push/%s", build.GetVersion().Version)

type EntryWriter interface {
	// WriteEntry handles sending the log to the output
	// To maintain consistent log timing, Write is expected to be non-blocking
	WriteEntry(ts time.Time, e string, lbls labels.Labels, structuredMetadata []logproto.LabelAdapter)
	Stop()
}

// Push is a io.Writer, that writes given log entries by pushing
// directly to the given loki server URL. Each `Push` instance handles for a single tenant.
// No batching of log lines happens when sending to Loki.
type Push struct {
	lokiURL     string
	tenantID    string
	httpClient  *http.Client
	userAgent   string
	contentType string
	logger      log.Logger

	running  sync.WaitGroup
	quit     chan struct{}
	quitOnce sync.Once

	// auth
	username, password string

	// push retry and backoff
	backoff *backoff.Config

	entries entries

	metrics *Metrics
}

type entry struct {
	ts                 time.Time
	entry              string
	labels             labels.Labels
	structuredMetadata []logproto.LabelAdapter
}

type entries struct {
	lock    sync.Mutex
	entries []entry
}

func (e *entries) add(entry entry) {
	e.lock.Lock()
	defer e.lock.Unlock()
	e.entries = append(e.entries, entry)
}

func (e *entries) reset() []entry {
	e.lock.Lock()
	defer e.lock.Unlock()
	entries := e.entries
	e.entries = make([]entry, 0, len(entries))
	return entries
}

// NewPush creates an instance of `Push` which writes logs directly to given `lokiAddr`
func NewPush(
	lokiAddr, tenantID string,
	timeout time.Duration,
	pushPeriod time.Duration,
	cfg config.HTTPClientConfig,
	username, password string,
	useTLS bool,
	backoffCfg *backoff.Config,
	logger log.Logger,
	metrics *Metrics,
) (*Push, error) {
	client, err := config.NewClientFromConfig(cfg, "pattern-ingester-push", config.WithHTTP2Disabled())
	if err != nil {
		return nil, err
	}

	client.Timeout = timeout
	scheme := "http"

	// setup tls transport
	if useTLS {
		scheme = "https"
	}

	u := url.URL{
		Scheme: scheme,
		Host:   lokiAddr,
		Path:   pushEndpoint,
	}

	p := &Push{
		lokiURL:     u.String(),
		tenantID:    tenantID,
		httpClient:  client,
		userAgent:   defaultUserAgent,
		contentType: defaultContentType,
		username:    username,
		password:    password,
		logger:      logger,
		quit:        make(chan struct{}),
		backoff:     backoffCfg,
		entries: entries{
			entries: make([]entry, 0),
		},
		metrics: metrics,
	}

	p.running.Add(1)
	go p.run(pushPeriod)

	level.Debug(p.logger).Log("msg", "started pushing aggregation entries")
	return p, nil
}

// WriteEntry implements EntryWriter
func (p *Push) WriteEntry(ts time.Time, e string, lbls labels.Labels, structuredMetadata []logproto.LabelAdapter) {
	p.entries.add(entry{ts: ts, entry: e, labels: lbls, structuredMetadata: structuredMetadata})
}

// Stop pushes any entries still buffered, then stops the goroutine pushing
// entries. The final push ensures entries written during shutdown (for
// example by the ingester's pattern flush, which runs before the writers are
// stopped) are delivered instead of being silently dropped. Stop is safe to
// call more than once.
func (p *Push) Stop() {
	p.quitOnce.Do(func() {
		close(p.quit)
	})
	p.running.Wait()
}

// buildPayload creates the snappy compressed protobuf to send to Loki
func (p *Push) buildPayload(ctx context.Context) ([]byte, error) {
	_, sp := tracer.Start(ctx, "patternIngester.aggregation.Push.buildPayload")
	defer sp.End()

	entries := p.entries.reset()
	if len(entries) == 0 {
		return nil, nil
	}

	entriesByStream := make(map[string][]logproto.Entry)
	for _, e := range entries {
		stream := e.labels.String()
		entries, ok := entriesByStream[stream]
		if !ok {
			entries = make([]logproto.Entry, 0)
		}

		entries = append(entries, logproto.Entry{
			Timestamp:          e.ts,
			Line:               e.entry,
			StructuredMetadata: e.structuredMetadata,
		})
		entriesByStream[stream] = entries
	}

	streams := make([]logproto.Stream, 0, len(entriesByStream))

	// limit the number of services to log to 1000
	serviceLimit := len(entriesByStream)
	if serviceLimit > 1000 {
		serviceLimit = 1000
	}

	for s, entries := range entriesByStream {
		lbls, err := syntax.ParseLabels(s)
		if err != nil {
			continue
		}

		streams = append(streams, logproto.Stream{
			Labels:  s,
			Entries: entries,
			Hash:    labels.StableHash(lbls),
		})
	}

	if len(streams) == 0 {
		return nil, nil
	}

	req := &logproto.PushRequest{
		Streams: streams,
	}
	payload, err := proto.Marshal(req)
	if err != nil {
		return []byte{}, fmt.Errorf("failed to marshal payload to json: %w", err)
	}

	payload = snappy.Encode(nil, payload)

	p.metrics.streamsPerPush.WithLabelValues(p.tenantID).Observe(float64(len(streams)))
	p.metrics.entriesPerPush.WithLabelValues(p.tenantID).Observe(float64(len(entries)))
	p.metrics.servicesTracked.WithLabelValues(p.tenantID).Set(float64(serviceLimit))

	sp.AddEvent("build aggregated metrics payload", trace.WithAttributes(
		attribute.Int("num_service", len(entriesByStream)),
		attribute.Int("num_streams", len(streams)),
		attribute.Int("num_entries", len(entries)),
	))

	level.Debug(p.logger).Log(
		"msg", "built aggregation payload",
		"num_service", len(entriesByStream),
		"num_streams", len(streams),
		"num_entries", len(entries),
	)

	return payload, nil
}

// run pulls lines out of the channel and sends them to Loki
func (p *Push) run(pushPeriod time.Duration) {
	defer p.running.Done()

	ctx, cancel := context.WithCancel(context.Background())
	pushTicker := time.NewTimer(pushPeriod)
	defer pushTicker.Stop()

	defer func() {
		pushTicker.Stop()
	}()

	for {
		select {
		case <-p.quit:
			p.push(ctx)
			cancel()
			return
		case <-pushTicker.C:
			pushTicker.Reset(pushPeriod)
			p.push(ctx)
		}
	}
}

// push builds a payload from the entries buffered so far and sends it to
// Loki, retrying transient failures according to the configured backoff. It
// is a no-op when no entries are buffered.
func (p *Push) push(ctx context.Context) {
	payload, err := p.buildPayload(ctx)
	if err != nil {
		level.Error(p.logger).Log("msg", "failed to build payload", "err", err)
		return
	}

	if len(payload) == 0 {
		level.Warn(p.logger).Log("msg", "skipping aggregation push, payload is empty")
		return
	}

	// We will use a timeout within each attempt to send
	backoff := backoff.New(context.Background(), *p.backoff)

	// send log with retry
	for {
		status := 0
		status, err = p.send(ctx, payload)
		if err == nil {
			level.Info(p.logger).Log("msg", "successfully pushed aggregation entry", "status", status)
			break
		}

		if status > 0 && !util.IsRateLimited(status) && !util.IsServerError(status) {
			level.Error(p.logger).Log("msg", "failed to send entry, server rejected push with a non-retryable status code", "status", status, "err", err)
			break
		}

		if !backoff.Ongoing() {
			level.Error(p.logger).Log("msg", "failed to send entry, retries exhausted, entry will be dropped", "status", status, "error", err)
			break
		}
		level.Warn(p.logger).
			Log("msg", "failed to send entry, retrying", "status", status, "error", err)
		backoff.Wait()
	}
}

// send makes one attempt to send the payload to Loki
func (p *Push) send(ctx context.Context, payload []byte) (int, error) {
	var (
		err  error
		resp *http.Response
	)

	// Set a timeout for the request
	ctx, cancel := context.WithTimeout(ctx, p.httpClient.Timeout)
	defer cancel()

	ctx, sp := tracer.Start(ctx, "patternIngester.aggregation.Push.send")
	defer sp.End()

	req, err := http.NewRequestWithContext(ctx, "POST", p.lokiURL, bytes.NewReader(payload))
	p.metrics.payloadSize.WithLabelValues(p.tenantID).Observe(float64(len(payload)))

	if err != nil {
		return -1, fmt.Errorf("failed to create push request: %w", err)
	}
	req.Header.Set("Content-Type", p.contentType)
	req.Header.Set("User-Agent", p.userAgent)

	// set org-id
	if p.tenantID != "" {
		req.Header.Set("X-Scope-OrgID", p.tenantID)
	}

	// basic auth if provided
	if p.username != "" {
		req.SetBasicAuth(p.username, p.password)
	}

	resp, err = p.httpClient.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.metrics.writeTimeout.WithLabelValues(p.tenantID).Inc()
		}
		return -1, fmt.Errorf("failed to push payload: %w", err)
	}
	statusCode := resp.StatusCode
	if util.IsError(statusCode) {
		errType := util.ErrorTypeFromHTTPStatus(statusCode)

		scanner := bufio.NewScanner(io.LimitReader(resp.Body, defaultMaxReponseBufferLen))
		line := ""
		if scanner.Scan() {
			line = scanner.Text()
		}
		err = fmt.Errorf("server returned HTTP status %s (%d): %s", resp.Status, statusCode, line)
		p.metrics.pushErrors.WithLabelValues(p.tenantID, errType).Inc()
	}

	if err := resp.Body.Close(); err != nil {
		level.Error(p.logger).Log("msg", "failed to close response body", "error", err)
	}

	return statusCode, err
}

// entryFields are the fields written ahead of the stream labels. A nil pointer omits the field.
type entryFields struct {
	ts      int64
	bytes   *string
	count   int64
	pattern *string
}

func AggregatedMetricEntry(
	ts model.Time,
	totalBytes, totalCount uint64,
	lbls labels.Labels,
) string {
	byteString := util.HumanizeBytes(totalBytes)

	return internalEntry(entryFields{
		ts:    ts.UnixNano(),
		bytes: &byteString,
		count: int64(totalCount),
	}, lbls)
}

func PatternEntry(
	ts time.Time,
	count int64,
	pattern string,
	lbls labels.Labels,
) string {
	escaped := url.QueryEscape(pattern)

	return internalEntry(entryFields{
		ts:      ts.UnixNano(),
		count:   count,
		pattern: &escaped,
	}, lbls)
}

// internalEntry encodes base followed by the stream labels as a logfmt line.
func internalEntry(
	base entryFields,
	lbls labels.Labels,
) string {
	keyvals := []any{"ts", base.ts}
	keyvals = append(keyvals, "count", base.count)
	if base.bytes != nil {
		keyvals = append(keyvals, "bytes", *base.bytes)
	}
	if base.pattern != nil {
		keyvals = append(keyvals, "detected_pattern", *base.pattern)
	}

	lbls.Range(func(l labels.Label) {
		// Labels named like a base field are kept, so LBAC policies on them still apply. They are
		// written after the base fields, so the first occurrence of a key is always the base field.
		switch l.Name {
		case constants.AggregatedMetricLabel, constants.PatternLabel:
			return
		}

		if !model.LegacyValidation.IsValidLabelName(l.Name) {
			return
		}

		keyvals = append(keyvals, l.Name, l.Value)
	})

	var buf bytes.Buffer
	enc := logfmt.NewEncoder(&buf)
	for i := 0; i < len(keyvals); i += 2 {
		_ = enc.EncodeKeyval(keyvals[i], keyvals[i+1])
	}

	return buf.String()
}
