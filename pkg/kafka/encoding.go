// Package kafka provides encoding and decoding functionality for Loki's Kafka integration.
package kafka

import (
	"errors"
	"fmt"
	math_bits "math/bits"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// Decoder decodes nested Kafka records into flat logproto.Stream values.
// It caches parsed labels for efficiency.
type Decoder struct {
	stream         *logproto.Stream
	cache          *lru.Cache[string, labels.Labels]
	consumer       string
	decodeFailures *prometheus.CounterVec
}

// NewDecoder creates a decoder whose failures are labeled by consumer and reason.
// Decoders sharing a registerer also share the failure counter; nil leaves it unregistered.
func NewDecoder(consumer string, reg prometheus.Registerer) (*Decoder, error) {
	cache, err := lru.New[string, labels.Labels](5000)
	if err != nil {
		return nil, fmt.Errorf("failed to create LRU cache: %w", err)
	}
	failures := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "loki_kafka_decode_failures_total",
		Help: "Number of Kafka records that failed decoding, by consumer and reason.",
	}, []string{"consumer", "reason"})
	if reg != nil {
		if err := reg.Register(failures); err != nil {
			var registered prometheus.AlreadyRegisteredError
			if !errors.As(err, &registered) {
				return nil, fmt.Errorf("register decode failures: %w", err)
			}
			var ok bool
			failures, ok = registered.ExistingCollector.(*prometheus.CounterVec)
			if !ok {
				return nil, fmt.Errorf("unexpected collector for decode failures: %T", registered.ExistingCollector)
			}
		}
	}
	return &Decoder{
		consumer:       consumer,
		decodeFailures: failures,
		stream:         &logproto.Stream{},
		cache:          cache,
	}, nil
}

// Decode converts a Kafka record's byte data back into a logproto.Stream and labels.Labels.
// The decoding process works as follows:
// 1. Decode the nested stream and expand its shared attributes into logproto.Stream.
// 2. Parse and cache the labels for efficiency in future decodes.
//
// Returns the decoded logproto.Stream, parsed labels, and any error encountered.
func (d *Decoder) Decode(data []byte) (logproto.Stream, labels.Labels, error) {
	if err := decodeStream(data, d.stream); err != nil {
		d.recordDecodeFailure(err)
		return logproto.Stream{}, labels.EmptyLabels(), err
	}

	var ls labels.Labels
	if cachedLabels, ok := d.cache.Get(d.stream.Labels); ok {
		ls = cachedLabels
	} else {
		var err error
		ls, err = syntax.ParseLabels(d.stream.Labels)
		if err != nil {
			d.decodeFailures.WithLabelValues(d.consumer, "invalid_labels").Inc()
			return logproto.Stream{}, labels.EmptyLabels(), fmt.Errorf("failed to parse labels: %w", err)
		}
		d.cache.Add(d.stream.Labels, ls)
	}

	return *d.stream, ls, nil
}

// DecodeWithoutLabels converts a Kafka record's byte data back into a logproto.Stream without parsing labels.
func (d *Decoder) DecodeWithoutLabels(data []byte) (logproto.Stream, error) {
	if len(data) == 0 {
		err := errors.New("empty data received")
		d.recordDecodeFailure(err)
		return logproto.Stream{}, err
	}

	stream := logproto.Stream{}
	if err := decodeStream(data, &stream); err != nil {
		d.recordDecodeFailure(err)
		return logproto.Stream{}, err
	}

	return stream, nil
}

// LegacyRecordError identifies a valid flat record that the nested-only decoder rejects.
type LegacyRecordError struct {
	cause error
}

func (e *LegacyRecordError) Error() string {
	return fmt.Sprintf("legacy flat Kafka record is no longer supported: %v", e.cause)
}

func (e *LegacyRecordError) Unwrap() error { return e.cause }

func (d *Decoder) recordDecodeFailure(err error) {
	reason := "invalid_record"
	var legacy *LegacyRecordError
	if errors.As(err, &legacy) {
		reason = "legacy_format"
	}
	d.decodeFailures.WithLabelValues(d.consumer, reason).Inc()
}

// StreamLabels returns the labels of the stream a record carries, without decoding its entries.
// The returned slice aliases data; the rest of the record is not validated.
func StreamLabels(data []byte) ([]byte, error) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		data = data[n:]
		if num == 1 && typ == protowire.BytesType {
			labels, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			return labels, nil
		}
		n = protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		data = data[n:]
	}
	return nil, errors.New("record has no stream labels")
}

// decodeStream decodes a nested record and expands its shared attributes into the destination stream.
func decodeStream(data []byte, into *logproto.Stream) error {
	var nested logproto.InternalStreamAdapter
	if err := nested.Unmarshal(data); err != nil {
		// Classify legacy records only on failure; they are never returned to consumers.
		var flat logproto.Stream
		if flat.Unmarshal(data) == nil && (len(flat.Entries) > 0 || flat.Hash != 0) {
			return &LegacyRecordError{cause: err}
		}
		return fmt.Errorf("failed to unmarshal nested stream: %w", err)
	}
	nested.ToStream(into)
	return nil
}

// sovPush calculates the size of varint-encoded uint64.
// It is used to determine the number of bytes needed to encode a uint64 value
// in Protocol Buffers' variable-length integer format.
func sovPush(x uint64) (n int) {
	return (math_bits.Len64(x|1) + 6) / 7
}
