package chunkbuilder

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unsafe"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logql/syntax"

	"github.com/grafana/loki/pkg/push"
)

// A streamDecoder decodes the stream of a Kafka record, in either record
// encoding, as kafka.Decoder does. It is not safe for concurrent use.
type streamDecoder interface {
	// decode returns the entries of the stream in data, a record's content,
	// and its parsed labels. The entries are valid until release, and may
	// point into data, which must not change until then.
	decode(data []byte) ([]push.Entry, labels.Labels, error)
	// release drops the entries that decode returned.
	release()
}

// newStreamDecoder returns the decoder of one consumer worker: a viewDecoder
// with zeroCopy, and otherwise a kafka.Decoder, as partition ingesters use.
func newStreamDecoder(zeroCopy bool, copies prometheus.Counter) streamDecoder {
	fallback, err := kafka.NewDecoder()
	if err != nil {
		// NewDecoder fails only if the size of its label cache is not
		// positive.
		panic(err)
	}
	if !zeroCopy {
		return copyingDecoder{fallback}
	}
	cache, err := lru.New[string, labels.Labels](labelCacheSize)
	if err != nil {
		panic(err)
	}
	return &viewDecoder{cache: cache, fallback: fallback, copies: copies}
}

// labelCacheSize is the number of parsed stream labels that a viewDecoder
// keeps, as many as a kafka.Decoder does.
const labelCacheSize = 5000

// A copyingDecoder is a kafka.Decoder: its entries are copies.
type copyingDecoder struct {
	d *kafka.Decoder
}

func (c copyingDecoder) decode(data []byte) ([]push.Entry, labels.Labels, error) {
	stream, ls, err := c.d.Decode(data)
	return stream.Entries, ls, err
}

func (copyingDecoder) release() {}

// errNotCanonical means a record is not in the form that distributors write:
// it has a field twice, a field that the decoder does not read, or it may not
// be valid protobuf at all. A viewDecoder decodes it with a kafka.Decoder,
// which reads any form that protobuf allows and fails on the others, so it
// gets the same result.
var errNotCanonical = errors.New("the record is not in the form that the zero-copy decoder reads")

// A viewDecoder decodes records without copying them: the lines of the
// entries, the names and values of their structured metadata, and the labels
// of the stream point into the record. A Kafka client gives each fetched batch
// a buffer of its own and never reuses it, so they stay valid for as long as
// anything points to them, which the garbage collector tracks. Whatever keeps
// an entry's strings past the append must copy them, or it keeps the whole
// batch's buffer from being freed: the stream's last entry, a head on the heap
// and the label cache do. The chunks copy what they keep: the head in the
// chunk's file, the symbolizer and the conversion of metadata to labels.
//
// It returns the same entries as a kafka.Decoder, which ToStream builds for
// the nested encoding: each entry's metadata, then its scope's attributes and
// its resource's that the entry does not have, the first of a name winning
// (TestViewDecoder_*). It reads both record encodings in one pass, with
// protowire: their fields 2 and 3 have other wire types, by design, so the
// first of them tells which encoding a record has, as a kafka.Decoder finds
// out by trying the nested one first. It decodes a record in any other form
// with a kafka.Decoder, which copies, and counts it in copies.
//
// Its slices are reused from record to record, so a warm decode allocates
// nothing but the copy of a stream's labels that the label cache keeps.
type viewDecoder struct {
	entries []push.Entry
	// metadata holds the structured metadata of every entry, which spans
	// locates: entry i's is metadata[spans[i]:spans[i+1]].
	metadata []push.LabelAdapter
	spans    []int
	// resource, scope and shared hold the attributes of the group being
	// decoded: its resource's, its scope's, and those that its entries
	// inherit.
	resource, scope, shared []push.LabelAdapter

	cache    *lru.Cache[string, labels.Labels]
	fallback *kafka.Decoder
	copies   prometheus.Counter
}

func (d *viewDecoder) decode(data []byte) ([]push.Entry, labels.Labels, error) {
	view, err := d.decodeViews(data)
	if err != nil {
		d.release()
		d.copies.Inc()
		stream, ls, err := d.fallback.Decode(data)
		return stream.Entries, ls, err
	}
	ls, err := d.labels(view)
	if err != nil {
		d.release()
		return nil, labels.EmptyLabels(), err
	}
	return d.entries, ls, nil
}

// labels returns the parsed labels of a stream, view, which points into its
// record. The cache keeps a copy of view, and the parsed labels are of the
// copy, since parsing may keep parts of what it parses.
func (d *viewDecoder) labels(view string) (labels.Labels, error) {
	if ls, ok := d.cache.Get(view); ok {
		return ls, nil
	}
	key := strings.Clone(view)
	ls, err := syntax.ParseLabels(key)
	if err != nil {
		return labels.EmptyLabels(), fmt.Errorf("failed to parse labels: %w", err)
	}
	d.cache.Add(key, ls)
	return ls, nil
}

// release implements streamDecoder. It clears what points into the record, so
// the decoder keeps no record's buffer alive until its next decode.
func (d *viewDecoder) release() {
	clear(d.entries)
	d.entries = d.entries[:0]
	clear(d.metadata)
	d.metadata = d.metadata[:0]
	d.spans = d.spans[:0]
	clear(d.resource)
	clear(d.scope)
	clear(d.shared)
	d.resource, d.scope, d.shared = d.resource[:0], d.scope[:0], d.shared[:0]
}

// The two record encodings: StreamAdapter, flat, with the entries in field 2
// and the hash in field 3, and InternalStreamAdapter, nested, with the hash in
// field 2 and the resources in field 3.
const (
	encodingUnknown = iota
	encodingFlat
	encodingNested
)

// decodeViews decodes data into d's entries, and returns the labels of its
// stream, which point into data.
func (d *viewDecoder) decodeViews(data []byte) (string, error) {
	d.release()
	var (
		view      string
		hasLabels bool
		encoding  = encodingUnknown
	)
	setEncoding := func(e int) error {
		if encoding != encodingUnknown && encoding != e {
			return errNotCanonical
		}
		encoding = e
		return nil
	}
	for b := data; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", errNotCanonical
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			if hasLabels {
				return "", errNotCanonical
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return "", errNotCanonical
			}
			view, hasLabels, b = viewOf(v), true, b[n:]
		case num == 2 && typ == protowire.BytesType:
			if err := setEncoding(encodingFlat); err != nil {
				return "", err
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return "", errNotCanonical
			}
			if err := d.entry(v, nil); err != nil {
				return "", err
			}
			b = b[n:]
		case (num == 2 || num == 3) && typ == protowire.VarintType:
			// The hash, which the chunk-builder does not use: field 2 of the
			// nested encoding, field 3 of the flat one.
			e := encodingFlat
			if num == 2 {
				e = encodingNested
			}
			if err := setEncoding(e); err != nil {
				return "", err
			}
			_, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return "", errNotCanonical
			}
			b = b[n:]
		case num == 3 && typ == protowire.BytesType:
			if err := setEncoding(encodingNested); err != nil {
				return "", err
			}
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return "", errNotCanonical
			}
			if err := d.resourceLogs(v); err != nil {
				return "", err
			}
			b = b[n:]
		default:
			return "", errNotCanonical
		}
	}
	d.spans = append(d.spans, len(d.metadata))
	for i := range d.entries {
		if start, end := d.spans[i], d.spans[i+1]; end > start {
			d.entries[i].StructuredMetadata = d.metadata[start:end:end]
		}
	}
	return view, nil
}

// resourceLogs decodes the scopes of a resource. Its attributes apply to every
// scope, wherever they are in it.
func (d *viewDecoder) resourceLogs(data []byte) error {
	clear(d.resource)
	d.resource = d.resource[:0]
	if err := eachField(data, func(num protowire.Number, v []byte) error {
		switch num {
		case 1:
			name, value, err := labelPair(v)
			if err != nil {
				return err
			}
			d.resource = append(d.resource, push.LabelAdapter{Name: name, Value: value})
		case 2:
		default:
			return errNotCanonical
		}
		return nil
	}); err != nil {
		return err
	}
	return eachField(data, func(num protowire.Number, v []byte) error {
		if num == 2 {
			return d.scopeLogs(v)
		}
		return nil
	})
}

// scopeLogs decodes the entries of a scope. Its attributes apply to every
// entry, wherever they are in it. An entry inherits the scope's attributes,
// then the resource's that the scope does not have, as ToStream does.
func (d *viewDecoder) scopeLogs(data []byte) error {
	clear(d.scope)
	d.scope = d.scope[:0]
	if err := eachField(data, func(num protowire.Number, v []byte) error {
		switch num {
		case 1:
			name, value, err := labelPair(v)
			if err != nil {
				return err
			}
			d.scope = append(d.scope, push.LabelAdapter{Name: name, Value: value})
		case 2:
		default:
			return errNotCanonical
		}
		return nil
	}); err != nil {
		return err
	}
	clear(d.shared)
	d.shared = append(d.shared[:0], d.scope...)
	for _, a := range d.resource {
		if !hasName(d.shared, a.Name) {
			d.shared = append(d.shared, a)
		}
	}
	return eachField(data, func(num protowire.Number, v []byte) error {
		if num == 2 {
			return d.entry(v, d.shared)
		}
		return nil
	})
}

// entry decodes an entry, and appends to its structured metadata the
// attributes of shared that it does not have.
func (d *viewDecoder) entry(data []byte, shared []push.LabelAdapter) error {
	var (
		e                push.Entry
		gotTime, gotLine bool
		start            = len(d.metadata)
	)
	for b := data; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ != protowire.BytesType {
			return errNotCanonical
		}
		b = b[n:]
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return errNotCanonical
		}
		b = b[n:]
		switch {
		case num == 1 && !gotTime:
			ts, err := decodeTimestamp(v)
			if err != nil {
				return err
			}
			e.Timestamp, gotTime = ts, true
		case num == 2 && !gotLine:
			e.Line, gotLine = viewOf(v), true
		case num == 3:
			name, value, err := labelPair(v)
			if err != nil {
				return err
			}
			d.metadata = append(d.metadata, push.LabelAdapter{Name: name, Value: value})
		default:
			// A field twice, Parsed, which only queries fill, or a field
			// this does not read.
			return errNotCanonical
		}
	}
	for _, a := range shared {
		if !hasName(d.metadata[start:], a.Name) {
			d.metadata = append(d.metadata, a)
		}
	}
	d.entries = append(d.entries, e)
	d.spans = append(d.spans, start)
	return nil
}

// decodeTimestamp decodes a google.protobuf.Timestamp as push.StdTimeUnmarshal
// does, in UTC. One that is out of range is not canonical, so the copying
// decoder fails on it.
func decodeTimestamp(data []byte) (time.Time, error) {
	var (
		seconds, nanos   int64
		hasSec, hasNanos bool
	)
	for b := data; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ != protowire.VarintType {
			return time.Time{}, errNotCanonical
		}
		b = b[n:]
		v, n := protowire.ConsumeVarint(b)
		if n < 0 {
			return time.Time{}, errNotCanonical
		}
		b = b[n:]
		switch {
		case num == 1 && !hasSec:
			seconds, hasSec = int64(v), true
		case num == 2 && !hasNanos:
			nanos, hasNanos = int64(int32(v)), true
		default:
			return time.Time{}, errNotCanonical
		}
	}
	// push.validateTimestamp's range: years 1 to 9999.
	if seconds < minTimestampSeconds || seconds >= maxTimestampSeconds || nanos < 0 || nanos >= 1e9 {
		return time.Time{}, errNotCanonical
	}
	return time.Unix(seconds, nanos).UTC(), nil
}

// The range of seconds of a valid google.protobuf.Timestamp, from
// 0001-01-01T00:00:00Z to 9999-12-31T23:59:59Z, as push.validateTimestamp
// checks it.
const (
	minTimestampSeconds = -62135596800
	maxTimestampSeconds = 253402300800
)

// labelPair decodes a LabelPairAdapter, whose name and value point into data.
func labelPair(data []byte) (name, value string, err error) {
	var gotName, gotValue bool
	err = eachField(data, func(num protowire.Number, v []byte) error {
		switch {
		case num == 1 && !gotName:
			name, gotName = viewOf(v), true
		case num == 2 && !gotValue:
			value, gotValue = viewOf(v), true
		default:
			return errNotCanonical
		}
		return nil
	})
	return name, value, err
}

// eachField calls fn with the number and the bytes of each field of data,
// which must all be length-delimited.
func eachField(data []byte, fn func(num protowire.Number, v []byte) error) error {
	for b := data; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ != protowire.BytesType {
			return errNotCanonical
		}
		b = b[n:]
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return errNotCanonical
		}
		b = b[n:]
		if err := fn(num, v); err != nil {
			return err
		}
	}
	return nil
}

// hasName reports whether attrs has an attribute named name.
func hasName(attrs []push.LabelAdapter, name string) bool {
	for _, a := range attrs {
		if a.Name == name {
			return true
		}
	}
	return false
}

// viewOf returns b as a string that shares its bytes, which must not change
// while the string is in use.
func viewOf(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}
