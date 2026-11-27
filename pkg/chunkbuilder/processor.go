package chunkbuilder

import (
	"context"
	"errors"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	dslog "github.com/grafana/dskit/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// The rate of decode failure logs. A topic in another format fails every
// record, and the metric counts them all.
const (
	decodeFailureLogsPerSecond = 1
	decodeFailureLogsBurst     = 5
)

var (
	// errNoTenant means a record has no key, which holds the tenant.
	errNoTenant = errors.New("the record has no tenant")
	// errNoLabels means the stream of a record has no labels. An empty record
	// decodes to such a stream.
	errNoLabels = errors.New("the stream of the record has no labels")
)

// A processor decodes the records of one partition, builds chunks from them
// and uploads the finalized chunks. It is not safe for concurrent use.
type processor struct {
	decoder  *kafka.Decoder
	builder  *builder
	uploader *uploader
	metrics  *metrics
	// failureLogger logs decode failures at a limited rate.
	failureLogger log.Logger
}

func newProcessor(builder *builder, uploader *uploader, metrics *metrics, logger log.Logger) *processor {
	decoder, err := kafka.NewDecoder()
	if err != nil {
		// NewDecoder fails only if the size of its label cache is not positive.
		panic(err)
	}
	return &processor{
		decoder:       decoder,
		builder:       builder,
		uploader:      uploader,
		metrics:       metrics,
		failureLogger: dslog.NewRateLimitedLogger(logger, decodeFailureLogsPerSecond, decodeFailureLogsBurst, nil),
	}
}

// process builds chunks from rec, which the service consumed at now, and
// uploads the chunks it finalizes. It skips a record that fails to decode,
// since reading the record again cannot fix it. It returns an error if a chunk
// fails to build, or if ctx ends before the upload succeeds.
func (p *processor) process(ctx context.Context, rec *kgo.Record, now time.Time) error {
	p.metrics.records.Inc()
	p.metrics.receivedBytes.Add(float64(len(rec.Value)))
	p.metrics.lastOffset.Set(float64(rec.Offset))
	p.metrics.consumptionLag.Set(now.Sub(rec.Timestamp).Seconds())

	// Every record counts towards idleness, even one that fails to decode, so
	// idleness depends only on the records.
	if err := p.builder.advance(uint64(len(rec.Value))); err != nil {
		return err
	}
	tenant, stream, ls, err := p.decode(rec)
	if err != nil {
		p.metrics.decodeFailures.Inc()
		level.Warn(p.failureLogger).Log("msg", "skipping a record that failed to decode", "offset", rec.Offset, "err", err)
	} else if err := p.builder.push(tenant, stream.Entries, ls, rec.Timestamp); err != nil {
		return err
	}
	// Upload in this goroutine, so a slow upload slows consumption down
	// rather than piling up chunks.
	return p.uploader.upload(ctx, p.builder.takeFinalized())
}

// decode decodes the stream in rec, in either record encoding, and parses its
// labels. The entries of the stream are only valid until the next decode.
func (p *processor) decode(rec *kgo.Record) (string, logproto.Stream, labels.Labels, error) {
	if len(rec.Key) == 0 {
		return "", logproto.Stream{}, labels.EmptyLabels(), errNoTenant
	}
	stream, ls, err := p.decoder.Decode(rec.Value)
	if err != nil {
		return "", logproto.Stream{}, labels.EmptyLabels(), err
	}
	if ls.IsEmpty() {
		return "", logproto.Stream{}, labels.EmptyLabels(), errNoLabels
	}
	return string(rec.Key), stream, ls, nil
}
