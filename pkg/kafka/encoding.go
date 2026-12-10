// Package kafka provides encoding and decoding functionality for Loki's Kafka integration.
package kafka

import (
	"errors"
	"fmt"
	math_bits "math/bits"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protowire"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// Encode encodes a flat stream into nested Kafka records, splitting between entries
// when necessary to keep each record within maxSize.
func Encode(partitionID int32, tenantID string, stream logproto.Stream, maxSize int) ([]*kgo.Record, error) {
	return EncodeWithTopic("", partitionID, tenantID, stream, maxSize)
}

// EncodeWithTopic is Encode for a caller that names the topic. An empty topic
// leaves it to the client's default.
func EncodeWithTopic(topic string, partitionID int32, tenantID string, stream logproto.Stream, maxSize int) ([]*kgo.Record, error) {
	nested := logproto.FromStream(stream)
	if len(stream.Entries) == 0 {
		nested.ResourceLogs = nil
	}
	return EncodeInternalWithTopic(topic, partitionID, tenantID, *nested, maxSize)
}

// Decoder decodes nested Kafka records into flat logproto.Stream values.
// It caches parsed labels for efficiency.
type Decoder struct {
	stream *logproto.Stream
	cache  *lru.Cache[string, labels.Labels]
}

func NewDecoder() (*Decoder, error) {
	cache, err := lru.New[string, labels.Labels](5000)
	if err != nil {
		return nil, fmt.Errorf("failed to create LRU cache: %w", err)
	}
	return &Decoder{
		stream: &logproto.Stream{},
		cache:  cache,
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
		return logproto.Stream{}, labels.EmptyLabels(), err
	}

	var ls labels.Labels
	if cachedLabels, ok := d.cache.Get(d.stream.Labels); ok {
		ls = cachedLabels
	} else {
		var err error
		ls, err = syntax.ParseLabels(d.stream.Labels)
		if err != nil {
			return logproto.Stream{}, labels.EmptyLabels(), fmt.Errorf("failed to parse labels: %w", err)
		}
		d.cache.Add(d.stream.Labels, ls)
	}

	return *d.stream, ls, nil
}

// DecodeWithoutLabels converts a Kafka record's byte data back into a logproto.Stream without parsing labels.
func (d *Decoder) DecodeWithoutLabels(data []byte) (logproto.Stream, error) {
	if len(data) == 0 {
		return logproto.Stream{}, errors.New("empty data received")
	}

	stream := logproto.Stream{}
	if err := decodeStream(data, &stream); err != nil {
		return logproto.Stream{}, err
	}

	return stream, nil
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
